package workflow

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"
)

// ProjectFilter applies to discovery and packaging, not explicit file reads.
// Callers visit parents first and never descend into an excluded directory.
type ProjectFilter []ignoreRule

type ignoreRule struct {
	pattern            *regexp.Regexp
	base, dir, include bool
}

func ReadProjectFilter(project string) (ProjectFilter, error) {
	file, err := os.OpenFile(filepath.Join(project, ".digdagignore"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New(".digdagignore must be a regular file")
	}
	var rules ProjectFilter
	s := bufio.NewScanner(file)
	for line := 1; s.Scan(); line++ {
		text := s.Text()
		for strings.HasSuffix(text, " ") && !strings.HasSuffix(text, `\ `) {
			text = text[:len(text)-1]
		}
		if text == "" || text[0] == '#' {
			continue
		}
		text, include := strings.CutPrefix(text, "!")
		text, dir := strings.CutSuffix(text, "/")
		base := !strings.Contains(text, "/")
		re := ignorePattern(strings.TrimPrefix(text, "/"))
		if re == nil {
			return nil, fmt.Errorf(".digdagignore:%d: unsupported ignore pattern", line)
		}
		rules = append(rules, ignoreRule{re, base, dir, include})
	}
	if err := s.Err(); err != nil {
		return nil, fmt.Errorf(".digdagignore: %w", err)
	}
	return rules, nil
}

func (rules ProjectFilter) Include(name string, dir bool) bool {
	base := path.Base(name)
	if strings.HasPrefix(base, ".") {
		return false
	}
	for i := len(rules) - 1; i >= 0; i-- {
		rule := rules[i]
		target := name
		if rule.base {
			target = base
		}
		if (!rule.dir || dir) && rule.pattern.MatchString(target) {
			return rule.include
		}
	}
	return true
}

// Keep ranges within letters or digits so a bracket expression cannot span '/'.
var simpleSet = regexp.MustCompile(`^-?([a-z]-[a-z]|[A-Z]-[A-Z]|[0-9]-[0-9]|[a-zA-Z0-9_. ])*-?$`)

// Only a whole ** component crosses directories. Reject syntax outside the
// supported subset rather than accidentally packaging an excluded file.
func ignorePattern(pattern string) *regexp.Regexp {
	if !utf8.ValidString(pattern) || strings.ContainsAny(pattern, "\x00\r") {
		return nil
	}
	var re strings.Builder
	re.WriteByte('^')
	for {
		part, rest, more := strings.Cut(pattern, "/")
		if part == "" {
			return nil
		}
		if part == "**" {
			if more {
				re.WriteString(`(?:[^/]+/)*`)
				pattern = rest
				continue
			}
			re.WriteString(`.*`)
			break
		}
		for len(part) > 0 {
			switch part[0] {
			case '*':
				if strings.HasPrefix(part, "**") {
					return nil
				}
				re.WriteString(`[^/]*`)
				part = part[1:]
			case '?':
				re.WriteString(`[^/]`)
				part = part[1:]
			case '[':
				set, tail, ok := strings.Cut(part[1:], "]")
				set, negate := strings.CutPrefix(set, "!")
				if !ok || set == "" || !simpleSet.MatchString(set) {
					return nil
				}
				re.WriteByte('[')
				if negate {
					re.WriteByte('^')
					if set[0] == '-' {
						re.WriteByte('-')
						set = set[1:]
					}
					re.WriteByte('/')
				}
				re.WriteString(set)
				re.WriteByte(']')
				part = tail
			case '\\':
				if len(part) < 2 || !strings.ContainsRune(` #![]*?`, rune(part[1])) {
					return nil
				}
				re.WriteString(regexp.QuoteMeta(part[1:2]))
				part = part[2:]
			default:
				n := strings.IndexAny(part, `*?[\`)
				if n < 0 {
					n = len(part)
				}
				re.WriteString(regexp.QuoteMeta(part[:n]))
				part = part[n:]
			}
		}
		if !more {
			break
		}
		re.WriteByte('/')
		pattern = rest
	}
	re.WriteByte('$')
	compiled, _ := regexp.Compile(re.String())
	return compiled
}
