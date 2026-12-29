package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// io.digdag.client.Version is not SemVer. Components are nonnegative Java
// ints; there can be any number of them, with an optional ASCII qualifier.
var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*))*(-[a-zA-Z0-9_.-]+)?$`)

type release struct {
	numbers   []int32
	qualifier string
}

func parseRelease(text string) (*release, error) {
	if !versionPattern.MatchString(text) {
		return nil, fmt.Errorf("Invalid version string: %s", text)
	}
	numbers, qualifier, _ := strings.Cut(text, "-")
	v := &release{numbers: make([]int32, 0, 1+strings.Count(numbers, ".")), qualifier: qualifier}
	for part := range strings.SplitSeq(numbers, ".") {
		n, err := strconv.ParseInt(part, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("Too big version number: %s", text)
		}
		v.numbers = append(v.numbers, int32(n))
	}
	// Missing components compare as zero: 1, 1.0 and 1.0.0 have equal order.
	for len(v.numbers) > 0 && v.numbers[len(v.numbers)-1] == 0 {
		v.numbers = v.numbers[:len(v.numbers)-1]
	}
	return v, nil
}

func (v *release) olderThan(threshold *release) bool {
	if threshold == nil {
		return false
	}
	if order := slices.Compare(v.numbers, threshold.numbers); order != 0 {
		return order < 0
	}
	return v.qualifier != "" && (threshold.qualifier == "" || v.qualifier < threshold.qualifier)
}

// The two Java routes share one VersionResource. A malformed threshold
// breaks both routes, not startup or unrelated APIs. Never echo its value.
func (s *server) versionHandlers() (handler, handler) {
	threshold := func(text *string) (*release, error) {
		if text == nil {
			return nil, nil
		}
		return parseRelease(*text)
	}
	upgrade, upgradeErr := threshold(s.settings.UpgradeRecommendedIfOlder)
	incompatible, apiErr := threshold(s.settings.APIIncompatibleIfOlder)
	if upgradeErr != nil || apiErr != nil {
		key := "api-incompatible-if-older"
		if upgradeErr != nil {
			key = "upgrade-recommended-if-older"
		}
		invalid := func(*http.Request) (any, error) {
			return nil, &apiError{500, "invalid server.client-version-check." + key}
		}
		return invalid, invalid
	}
	show := func(*http.Request) (any, error) {
		return map[string]string{"version": config.Version}, nil
	}
	check := withQuery(func(_ string, q url.Values) (any, error) {
		// VersionResource passes null to Version.parse for an absent client,
		// distinct from the empty string (HTTP 400).
		if !q.Has("client") {
			return nil, &apiError{500, "missing client version"}
		}
		v, err := parseRelease(q.Get("client"))
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"serverVersion":      config.Version,
			"upgradeRecommended": v.olderThan(upgrade),
			"apiCompatible":      !v.olderThan(incompatible),
		}, nil
	})
	return show, check
}

func (c client) showVersion() error {
	var response map[string]any
	if err := c.get("version", &response); err != nil {
		return err
	}
	if response == nil {
		return errors.New("invalid server version response")
	}
	text := ""
	if value, ok := response["version"]; ok {
		if value == nil {
			text = "null"
		} else {
			text = fmt.Sprint(value)
		}
	}
	if c.sensitive() && !versionPattern.MatchString(text) {
		return errors.New("invalid server version response")
	}
	fmt.Println("Server version:", text)
	return nil
}

func (c client) checkVersion(mode string) error {
	// All three fields are required. A missing recommendation must not
	// silently turn into permission to run an interactive command.
	var check struct {
		ServerVersion      *string `json:"serverVersion"`
		UpgradeRecommended *bool   `json:"upgradeRecommended"`
		APICompatible      *bool   `json:"apiCompatible"`
	}
	if err := c.get("version/check?client="+url.QueryEscape(config.Version), &check); err != nil {
		return err
	}
	if check.ServerVersion == nil || check.UpgradeRecommended == nil || check.APICompatible == nil ||
		c.sensitive() && !versionPattern.MatchString(*check.ServerVersion) {
		return errors.New("invalid server version check response")
	}
	if !*check.APICompatible {
		return fmt.Errorf("This client version is not API compatible to the server (client: %s, server: %s). Install a compatible client.", config.Version, *check.ServerVersion)
	}
	if !*check.UpgradeRecommended {
		return nil
	}
	message := fmt.Sprintf("This client version is obsoleted. It is recommended to upgrade (client: %s, server: %s).", config.Version, *check.ServerVersion)
	switch mode {
	case "interactive":
		return errors.New(message)
	case "batch", "":
		// Keep machine-readable command output on stdout intact.
		fmt.Fprintln(os.Stderr, "WARN:", message)
		return nil
	default:
		return errors.New("io.digdag.cli.versionCheckMode must be batch or interactive")
	}
}
