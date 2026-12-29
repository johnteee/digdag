package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ObjectStorage is scoped to one server sink. Never merge it into task parameters.
type ObjectStorage struct {
	Provider, Endpoint, Bucket, Path    string
	AccessKey, SecretKey, Region        string
	CredentialsPath, CredentialsContent string
	DirectDownload                      bool
	Expiration                          time.Duration
	virtualHost                         bool
}

func (s *ObjectStorage) set(key, value string) error {
	kind, field, _ := strings.Cut(key, ".")
	if s.Provider != "" && s.Provider != kind {
		return errors.New("cannot mix s3 and gcs settings for the same store")
	}
	s.Provider = kind
	if strings.ContainsRune(value, 0) {
		return errors.New("invalid object storage property")
	}
	switch field {
	case "endpoint":
		s.Endpoint = value
	case "bucket":
		s.Bucket = value
	case "path":
		s.Path = value
	case "direct_download":
		on, err := propertyBool(key, value)
		if err != nil {
			return err
		}
		s.DirectDownload = on
	case "direct_download_expiration":
		seconds, err := strconv.ParseUint(value, 10, 32)
		if err != nil || seconds < 1 || seconds > 604800 {
			return errors.New("direct_download_expiration requires 1 to 604800 seconds")
		}
		s.Expiration = time.Duration(seconds) * time.Second
	default:
		switch key {
		case "s3.credentials.access-key-id":
			s.AccessKey = value
		case "s3.credentials.secret-access-key":
			s.SecretKey = value
		case "s3.region":
			s.Region = value
		case "s3.path-style-access":
			on, err := propertyBool(key, value)
			if err != nil {
				return err
			}
			s.virtualHost = !on
		case "gcs.credentials.json.path":
			s.CredentialsPath = value
		case "gcs.credentials.json.content":
			s.CredentialsContent = value
		default:
			return fmt.Errorf("unsupported %s storage property", kind)
		}
	}
	return nil
}

var storageBucket = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

func ValidStorageBucket(bucket string) bool {
	return storageBucket.MatchString(bucket) && bucket != "." && bucket != ".."
}

func (s *ObjectStorage) finish(kind, purpose string) error {
	if s.Provider != "" && kind != s.Provider {
		return fmt.Errorf("%s.%s settings require %s.type=%s", purpose, s.Provider, purpose, s.Provider)
	}
	s.Provider = kind
	prefix := purpose + "." + kind
	if purpose == "archive" && (s.DirectDownload || s.Expiration != 0) {
		return fmt.Errorf("%s.direct_download is unsupported; download the published revision through the server", prefix)
	}
	if !ValidStorageBucket(s.Bucket) || strings.ContainsAny(s.Path, "\\\r\n") {
		return fmt.Errorf("%s requires a valid bucket and path", prefix)
	}
	for part := range strings.SplitSeq(s.Path, "/") {
		if part == "." || part == ".." {
			return fmt.Errorf("invalid %s.path", prefix)
		}
	}
	if kind == "gcs" {
		if strings.Contains(s.Path, "//") || strings.IndexFunc(s.Path, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return fmt.Errorf("invalid %s.path", prefix)
		}
		if (s.CredentialsPath == "") == (s.CredentialsContent == "") {
			return fmt.Errorf("%s requires exactly one of credentials.json.path or credentials.json.content", prefix)
		}
	} else {
		if s.AccessKey == "" || s.SecretKey == "" || strings.ContainsAny(s.AccessKey, "\r\n") || strings.ContainsAny(s.SecretKey, "\r\n") || !ValidS3Region(s.Region) {
			return fmt.Errorf("%s requires static credentials and a valid signing region", prefix)
		}
		if !strings.Contains(s.Endpoint, "://") {
			s.Endpoint = "http://" + s.Endpoint
		}
	}
	base, err := ObjectEndpoint(s.Endpoint, kind == "gcs")
	if err != nil {
		return fmt.Errorf("%s.endpoint: %w", prefix, err)
	}
	if s.virtualHost {
		u, _ := url.Parse(base)
		if _, err := netip.ParseAddr(u.Hostname()); err != nil {
			return fmt.Errorf("%s.path-style-access=false would change the authorized host", prefix)
		}
	}
	s.Endpoint = base
	return nil
}

// ObjectEndpoint returns a canonical origin, never a prefix for arbitrary URLs.
// Only the Google API can receive a Google bearer token outside an emulator.
func ObjectEndpoint(raw string, gcs bool) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.EscapedPath() != "" && u.EscapedPath() != "/" || strings.ContainsAny(raw, "?#") {
		return "", errors.New("expected an exact object storage origin")
	}
	o, ok := parseHTTPOrigin(u)
	if !ok || o.Host == "localhost" || o.Scheme != "https" && !o.LoopbackHTTP() {
		return "", errors.New("expected public HTTPS or numeric loopback storage endpoint")
	}
	if gcs && (o.Scheme != "https" || !o.IP.IsLoopback() && (o.Host != "storage.googleapis.com" || o.Port != "443")) {
		return "", errors.New("GCS requires https://storage.googleapis.com or HTTPS on numeric loopback")
	}
	if o.Scheme == "https" && o.Port == "443" || o.Scheme == "http" && o.Port == "80" {
		host := o.Host
		if o.IP.Is6() {
			host = "[" + host + "]"
		}
		return o.Scheme + "://" + host, nil
	}
	return o.key(), nil
}

// Only called on a canonical origin. A storage grant never enables jobs.
func validBQEndpoint(base string) bool {
	if base == "https://bigquery.googleapis.com" {
		return true
	}
	u, _ := url.Parse(base)
	ip, err := netip.ParseAddr(u.Hostname())
	return u.Scheme == "https" && err == nil && ip.IsLoopback()
}

func ValidS3Region(region string) bool {
	for _, c := range region {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return len(region) <= 63
}

// With an explicit grant even a project secret cannot change the origin.
// Without one preserve the original numeric loopback HTTP behavior.
func (s Settings) S3WaitTarget(raw string) (string, error) {
	if raw == "" && s.S3Wait != "" {
		return s.S3Wait, nil
	}
	base, err := ObjectEndpoint(raw, false)
	if err != nil || s.S3Wait != "" && s.S3Wait != base || s.S3Wait == "" && !strings.HasPrefix(base, "http://") {
		return "", errors.New("s3_wait> endpoint requires HTTP on numeric loopback or the configured config.s3_wait.endpoint")
	}
	return base, nil
}
