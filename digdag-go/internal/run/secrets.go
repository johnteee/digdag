package run

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// UserSecretTemplate (digdag-plugin-utils): any ${cmd:key} whose cmd trims
// to "secret". The JavaScript evaluator leaves ${word:...} for this step.
var secretTemplate = regexp.MustCompile(`\$\{([\s\S]*?):([\s\S]+?)\}`)

var templateName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)

// Java's String.trim removes every character up to U+0020.
func javaTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

// formatSecrets validates every reference before resolving one, then
// substitutes in a single pass: an inserted value is never scanned again.
func formatSecrets(text string, lookup func(string) (string, error)) (string, error) {
	matches := secretTemplate.FindAllStringSubmatchIndex(text, -1)
	for _, m := range matches {
		if cmd := javaTrim(text[m[2]:m[3]]); cmd != "secret" {
			// Unlike Java, never quote the match: it can span evaluated input.
			if templateName.MatchString(cmd) {
				return "", fmt.Errorf("Invalid parametrization: '${%s:...}'; only ${secret:KEY} is supported", cmd)
			}
			return "", errors.New("Invalid parametrization: only ${secret:KEY} is supported")
		}
	}
	if len(matches) == 0 {
		return text, nil
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		value, err := lookup(javaTrim(text[m[4]:m[5]]))
		if err != nil {
			return "", err
		}
		b.WriteString(text[last:m[0]])
		b.WriteString(value)
		last = m[1]
	}
	b.WriteString(text[last:])
	return b.String(), nil
}

type secretNotFound string

func (key secretNotFound) Error() string { return "Secret not found for key: '" + string(key) + "'" }

// taskSecrets carries what OperatorManager.callExecutor prepares before an
// operator starts. Neither contains a secret value.
type taskSecrets struct {
	mounts *config.Object // _secrets, for the sh> script only
	env    []envTemplate  // the task's own _env, converted to text
}

type envTemplate struct{ name, text string }

var mountNamespace = map[string]string{"pg": "pg", "mail": "mail", "s3_wait": "aws"}

// prepareSecrets removes _secrets from the operator's parameters (and from
// input.json). Like Java, these configuration errors are never retried.
func prepareSecrets(task *workflow.Task, all *config.Object) (taskSecrets, *config.Object, error) {
	var t taskSecrets
	if all.Has("_secrets") {
		mounts, err := all.Nested("_secrets")
		if err != nil {
			return t, nil, err
		}
		all = all.Without("_secrets")
		if task.Operator == "sh" {
			t.mounts = mounts
		} else if ns := mountNamespace[task.Operator]; ns != "" && mounts.Has(ns) {
			return t, nil, fmt.Errorf("%s> does not support _secrets mounts for %s.* secrets", task.Operator, ns)
		}
	}
	if task.Local.Has("_env") {
		env, err := all.Nested("_env")
		if err != nil {
			return t, nil, err
		}
		// GrantedPrivilegedVariables.build converts every value first.
		for _, f := range env.Fields {
			var text string
			switch v := f.Value.(type) {
			case nil:
				return t, nil, fmt.Errorf("_env variable '%s' is required but null", f.Key)
			case string:
				text = v
			case *config.Object, []any:
				return t, nil, fmt.Errorf("_env variable '%s' must be a string, number or boolean", f.Key)
			default:
				if text, err = shellText(v); err != nil {
					return t, nil, err
				}
			}
			t.env = append(t.env, envTemplate{f.Key, text})
		}
	}
	return t, all, nil
}

// secret checks a key like DefaultSecretProvider, applies sh> mounts and
// reads the host's store. The error names the requested key, never a value.
func (q *scheduler) secret(key string, mounts *config.Object, log TaskLog) (string, error) {
	if key == "" || strings.Contains(key, "*") || slices.Contains(strings.Split(key, "."), "") {
		return "", fmt.Errorf("Illegal key: '%s'", key)
	}
	stored := key
	if mounts != nil {
		var err error
		if stored, err = remount(mounts, key, log); err != nil {
			return "", err
		}
	}
	var value string
	var ok bool
	if q.host.Secret != nil {
		var err error
		if value, ok, err = q.host.Secret(stored); err != nil {
			return "", err
		}
	}
	if !ok {
		return "", secretNotFound(key)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return "", fmt.Errorf("secret '%s' contains a NUL byte", key)
	}
	return value, nil
}

// remount walks _secrets like DefaultSecretProvider.remount: a text leaf
// replaces the matched prefix and keeps the remaining segments.
func remount(mounts *config.Object, key string, log TaskLog) (string, error) {
	segments := strings.Split(key, ".")
	scope := mounts
	for i, segment := range segments {
		if !scope.Has(segment) {
			return key, nil
		}
		switch v := scope.Get(segment).(type) {
		case *config.Object:
			if i+1 == len(segments) {
				return key, nil
			}
			scope = v
			continue
		case string:
			return strings.Join(append([]string{v}, segments[i+1:]...), "."), nil
		case bool:
			if v {
				const text = "Granting access to secrets in '_secrets' is deprecated. All secrets are accessible by default."
				if log != nil {
					log.Message("WARN", text)
				} else {
					fmt.Fprintln(os.Stderr, "WARN:", text)
				}
				return key, nil
			}
		}
		text, _ := config.JSON(scope.Get(segment))
		return "", fmt.Errorf("Illegal value in _secrets: %s", text)
	}
	return key, nil
}

// privilegedEnv follows CommandOperators.collectEnvironmentVariables:
// declaration order, a name check, then the store without mounts.
func (q *scheduler) privilegedEnv(vars []envTemplate) ([]string, error) {
	env := make([]string, 0, len(vars))
	for _, v := range vars {
		if !envKey.MatchString(v.name) {
			return nil, fmt.Errorf("Invalid _env key name: %s", v.name)
		}
		value, err := formatSecrets(v.text, func(key string) (string, error) { return q.secret(key, nil, nil) })
		if err != nil {
			return nil, err
		}
		if strings.IndexByte(value, 0) >= 0 {
			return nil, fmt.Errorf("_env variable '%s' contains a NUL byte", v.name)
		}
		env = append(env, v.name+"="+value)
	}
	return env, nil
}
