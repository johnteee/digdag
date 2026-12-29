package workflow

import (
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func (s *scanner) http(t *Task, all *config.Object, issue func(string)) {
	uri, _ := all.Get("_command").(string)
	if uri == "" || dynamic(uri) {
		s.Review = append(s.Review, t.FullName+": runtime HTTP URL not fully inspected")
	} else if invalidHTTPURI(uri) || strings.Contains(uri, "#") {
		issue("invalid literal URL")
	}
	if v := all.Get("method"); v != nil && !dynamic(v) {
		if text, err := HTTPScalar(v); err != nil || !validHTTPMethod(text) {
			issue("invalid method")
		}
	}
	if v := all.Get("timeout"); !dynamic(v) {
		if _, err := httpTimeout(v); err != nil {
			issue("invalid timeout")
		}
	}
	for _, key := range [...]string{"insecure", "retry", "store_content", "follow_redirects"} {
		if dynamic(all.Get(key)) || key == "store_content" && t.Operator == "http_call" {
			continue
		}
		if on, err := config.Boolean(all.Get(key)); err != nil {
			issue("invalid " + key)
		} else if key == "insecure" && on {
			issue("unsupported insecure")
		}
	}
	if v := all.Get("proxy"); v != nil {
		proxy, ok := v.(*config.Object)
		switch {
		case dynamic(v) || ok && dynamic(proxy.Get("enabled")):
			s.Review = append(s.Review, t.FullName+": runtime proxy selection not fully inspected")
		case !ok:
			issue("invalid proxy mapping")
		default:
			if on, err := config.Boolean(proxy.Get("enabled")); err != nil {
				issue("invalid proxy.enabled")
			} else if on && (dynamic(proxy.Get("host")) || dynamic(proxy.Get("port")) || dynamic(proxy.Get("tls"))) {
				s.Review = append(s.Review, t.FullName+": runtime proxy selection not fully inspected")
			}
		}
	}
	if v := all.Get("content_format"); v != nil && !dynamic(v) {
		format, err := HTTPScalar(v)
		content := all.Get("content")
		if err != nil {
			issue("invalid content_format")
		} else if content != nil {
			switch strings.ToLower(format) {
			case "json":
			case "text":
				if _, err := HTTPScalar(content); err != nil {
					issue("text content must be a scalar")
				}
			case "form":
				if !flatHTTPFields(content, true) {
					issue("form content must be a flat mapping")
				}
			default:
				issue("invalid content_format")
			}
		}
	}
	if v := all.Get("content_type"); v != nil && !dynamic(v) {
		if text, err := HTTPScalar(v); err != nil || all.Get("content") != nil && CheckCommand(text) != nil {
			issue("invalid content_type")
		}
	}
	if v := all.Get("query"); v != nil && !dynamic(v) {
		switch x := v.(type) {
		case string:
			if strings.HasPrefix(strings.TrimSpace(x), "{") {
				obj, err := decoded(x)
				if err != nil || !flatHTTPFields(obj, false) {
					issue("invalid query mapping")
				}
			}
		case bool, int64, float64:
			// Single query name.
		default:
			if !flatHTTPFields(v, false) {
				issue("invalid query mapping")
			}
		}
	}
	headers, ok := all.Get("headers").([]any)
	if !ok && all.Get("headers") != nil {
		issue("headers must be a list")
	}
	for _, v := range headers {
		entry, ok := v.(*config.Object)
		if !ok || len(entry.Fields) != 1 {
			issue("invalid header mapping")
			continue
		}
		f := entry.Fields[0]
		if !dynamic(f.Key) {
			if reservedHeader(f.Key) {
				issue("unsupported header " + f.Key)
			} else if !httpToken.MatchString(f.Key) {
				issue("invalid header name")
			}
		}
		if text, ok := f.Value.(string); ok && !dynamic(text) && (badHeaderValue.MatchString(text) || latin1Header(text) != nil) {
			issue("invalid header value")
		}
	}
}

func flatHTTPFields(value any, allowNull bool) bool {
	obj, ok := value.(*config.Object)
	if !ok {
		return false
	}
	for _, f := range obj.Fields {
		if _, err := HTTPScalar(f.Value); err != nil || !allowNull && f.Value == nil {
			return false
		}
	}
	return true
}
