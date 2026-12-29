package run

import (
	"cmp"
	"errors"
	"fmt"
	"html"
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
	mounts *config.Object // _secrets, for sh> scripts and HTTP requests only
	env    []envTemplate  // the task's own _env, converted to text
}

type envTemplate struct{ name, text string }

var mountNamespace = map[string]string{
	"pg": "pg", "mail": "mail", "s3_wait": "aws", "gcs_wait": "gcp",
	"bq": "gcp", "bq_load": "gcp", "bq_extract": "gcp", "bq_ddl": "gcp",
}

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
		if op := task.Operator; op == "sh" || op == "http" || op == "http_call" {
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

// requestSecrets reads the secrets of one HTTP request and remembers them, so
// that a log or an error never repeats a value. Java hides only the URL, and
// only if the reference is in the URL itself.
type requestSecrets struct {
	lookup func(key string) (string, error)
	used   bool // Trust decisions must not depend on the set of redaction patterns.
	values []string
	mask   *strings.Replacer
}

func (s *requestSecrets) get(key string) (string, error) {
	value, err := s.lookup(key)
	if err == nil {
		s.used = true
		s.hide(value)
	}
	return value, err
}

func (s *requestSecrets) Format(text string) (string, error) {
	if strings.IndexByte(text, 0) >= 0 {
		return "", errors.New("HTTP request contains a NUL byte")
	}
	return formatSecrets(text, s.get)
}

func (s *requestSecrets) Optional(key string) (string, bool, error) {
	value, err := s.get(key)
	if _, missing := err.(secretNotFound); missing {
		return "", false, nil
	}
	return value, err == nil, err
}

func (s *requestSecrets) hide(value string) {
	if value != "" {
		s.values = append(s.values, value)
		s.mask = nil
	}
}

// redact masks each value as it was sent or as a server usually repeats it:
// plain or escaped for a URL, JSON or HTML. The longest form wins.
func (s *requestSecrets) redact(text string) string {
	if len(s.values) == 0 {
		return text
	}
	if s.mask == nil {
		var forms []string
		for _, v := range s.values {
			quoted, _ := config.JSON(v)
			escaped := html.EscapeString(v)
			forms = append(forms, v, quoted[1:len(quoted)-1], escaped)
			// The peer can echo the exact request or re-encode it as Go JSON.
			if strings.Contains(quoted, `\u`) {
				wire, _ := config.OperatorJSON(v)
				if wire != quoted {
					forms = append(forms, wire[1:len(wire)-1])
				}
			}
			// Most other libraries name the quote; Python numbers the apostrophe in hex.
			escaped = strings.ReplaceAll(escaped, "&#34;", "&quot;")
			forms = append(forms, escaped, strings.ReplaceAll(escaped, "&#39;", "&#x27;"))
			forms = append(forms, workflow.HTTPEscapes(v)...)
			if latin1, ok := latin1Form(v); ok {
				forms = append(forms, latin1)
			}
		}
		slices.SortStableFunc(forms, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
		pairs := make([]string, 0, 2*len(forms))
		for _, form := range forms {
			pairs = append(pairs, form, "***")
		}
		s.mask = strings.NewReplacer(pairs...)
	}
	return s.mask.Replace(text)
}

// latin1Form is the header bytes writeHeader sends for a value that is not
// already those bytes. A server may echo them unchanged.
func latin1Form(text string) (string, bool) {
	var b []byte
	changed := false
	for _, r := range text {
		if r > 0xff {
			return "", false
		}
		if r >= 0x80 {
			changed = true
		}
		b = append(b, byte(r))
	}
	if !changed {
		return "", false
	}
	return string(b), true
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
