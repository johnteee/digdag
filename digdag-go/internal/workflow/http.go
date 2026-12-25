package workflow

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// A Header map cannot represent foo, bar, foo in the given order.
type HTTPRequest struct {
	URL             *url.URL
	Method, Body    string
	Headers         [][2]string
	Timeout         time.Duration
	Retry           bool
	FollowRedirects bool
	StoreContent    bool
	Call            bool
}

// Java's mergeDefault appends missing fields after the explicit ones. This
// matters for query and body order. Only the private evaluated input is edited.
func httpDefaults(dst, defaults *config.Object) {
	for _, f := range defaults.Fields {
		if !dst.Has(f.Key) {
			dst.Set(f.Key, f.Value)
		} else if sub, ok := dst.Get(f.Key).(*config.Object); ok {
			if base, ok := f.Value.(*config.Object); ok {
				httpDefaults(sub, base)
			}
		}
	}
}

var httpToken = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
var badHeaderValue = regexp.MustCompile(`[\x00-\x08\x0a-\x1f\x7f]`)

func HTTP(all *config.Object, agent string) (HTTPRequest, error) {
	var req HTTPRequest
	defaults, err := all.Nested("http")
	if err != nil {
		return req, err
	}
	if defaults != nil {
		if err := ValidateDefaults(defaults); err != nil {
			return req, fmt.Errorf("http: %w", err)
		}
		for _, name := range []string{"uri", "user", "password", "authorization"} {
			if defaults.Has(name) {
				return req, fmt.Errorf("unsupported http.%s", name)
			}
		}
		httpDefaults(all, defaults)
	}
	for _, name := range []string{"proxy", "insecure", "authorization", "secrets"} {
		if all.Has(name) {
			return req, fmt.Errorf("unsupported http> setting %s", name)
		}
	}
	uri, _ := all.Get("_command").(string)
	if err := CheckCommand(uri); err != nil {
		return req, err
	}
	req.URL, err = url.Parse(uri)
	if err != nil || strings.Contains(uri, "#") {
		return req, errors.New("invalid http> URL")
	}
	req.Method = "GET"
	if v := all.Get("method"); v != nil {
		text, _ := v.(string)
		if !httpToken.MatchString(text) || strings.EqualFold(text, "CONNECT") {
			return req, errors.New("invalid HTTP method")
		}
		req.Method = strings.ToUpper(text)
	}
	switch req.Method {
	case "GET", "HEAD", "OPTIONS", "TRACE":
		req.Retry = true
	}
	req.FollowRedirects = true
	req.Call = all.Get("_type") == "http_call"
	for _, option := range []struct {
		key string
		dst *bool
	}{
		{"retry", &req.Retry}, {"store_content", &req.StoreContent}, {"follow_redirects", &req.FollowRedirects},
	} {
		if req.Call && option.key == "store_content" {
			continue // http_call> consumes the definition, never the http> store option
		}
		if v := all.Get(option.key); v != nil {
			*option.dst, err = boolean(v)
			if err != nil {
				return req, fmt.Errorf("http> %s: %w", option.key, err)
			}
		}
	}
	req.Timeout = 30 * time.Second
	if v := all.Get("timeout"); v != nil {
		seconds, err := integer(v, 32)
		if err != nil || seconds <= 0 {
			return req, errors.New("http> timeout must be a positive number of seconds")
		}
		req.Timeout = time.Duration(seconds) * time.Second
	}
	if v := all.Get("query"); v != nil {
		query, err := httpQuery(v)
		if err != nil {
			return req, err
		}
		if req.URL.RawQuery != "" && query != "" {
			req.URL.RawQuery += "&"
		}
		req.URL.RawQuery += query
	}
	body, contentType, err := httpBody(all)
	if err != nil {
		return req, err
	}
	req.Body = body
	err = req.addHeaders(all.Get("headers"), contentType, agent)
	return req, err
}

// Jetty uses Java form encoding for values: space is '+', '*' is literal
// and '~' is escaped. Neither Go's url.Values nor a map retains field order.
var formEscapes = strings.NewReplacer("%2A", "*", "~", "%7E")

func formEscape(text string) string { return formEscapes.Replace(url.QueryEscape(text)) }

func httpFields(obj *config.Object, form bool) (string, error) {
	var out strings.Builder
	for _, f := range obj.Fields {
		value, err := httpScalar(f.Value)
		if err != nil || !form && f.Value == nil {
			return "", errors.New("invalid HTTP query or form field: expected a scalar")
		}
		if err := CheckCommand(f.Key); err != nil {
			return "", err
		}
		if err := CheckCommand(value); err != nil {
			return "", err
		}
		if out.Len() != 0 {
			out.WriteByte('&')
		}
		if form {
			out.WriteString(formEscape(f.Key))
		} else {
			out.WriteString(strings.ReplaceAll(url.QueryEscape(f.Key), "%2A", "*"))
		}
		out.WriteByte('=')
		out.WriteString(formEscape(value))
	}
	return out.String(), nil
}

func httpQuery(v any) (string, error) {
	if text, ok := v.(string); ok && !strings.HasPrefix(strings.TrimSpace(text), "{") {
		var out strings.Builder
		for field := range strings.SplitSeq(strings.ReplaceAll(text, ";", "&"), "&") {
			key, raw, _ := strings.Cut(field, "=")
			if key == "" {
				continue
			}
			name, err := url.QueryUnescape(key)
			value, valueErr := url.QueryUnescape(raw)
			if err != nil || valueErr != nil || CheckCommand(name) != nil || CheckCommand(value) != nil {
				return "", errors.New("invalid HTTP query")
			}
			if out.Len() != 0 {
				out.WriteByte('&')
			}
			out.WriteString(name)
			out.WriteByte('=')
			out.WriteString(formEscape(value))
		}
		return out.String(), nil
	}
	obj, err := decoded(v)
	query, ok := obj.(*config.Object)
	if err != nil || !ok {
		return "", errors.New("http> query must be a mapping or query string")
	}
	return httpFields(query, false)
}

func httpScalar(v any) (string, error) {
	switch x := v.(type) {
	case *config.Object, []any:
		return "", errors.New("expected a scalar HTTP value")
	case string:
		return x, nil
	}
	return config.JSON(v)
}

func httpBody(all *config.Object) (string, string, error) {
	content := all.Get("content")
	if content == nil {
		return "", "", nil
	}
	format, ok := all.Get("content_format").(string)
	if all.Get("content_format") == nil {
		switch content.(type) {
		case *config.Object, []any:
			format = "json"
		default:
			format = "text"
		}
	} else if !ok {
		return "", "", errors.New("invalid content_format")
	}
	var body, kind string
	var err error
	switch strings.ToLower(format) {
	case "form":
		obj, ok := content.(*config.Object)
		if !ok {
			return "", "", errors.New("form content must be a flat mapping")
		}
		body, err = httpFields(obj, true)
		return body, "application/x-www-form-urlencoded", err
	case "text":
		kind = "plain/text" // HttpIT.testContentScalar, despite the manual
		body, err = httpScalar(content)
	case "json":
		kind = "application/json"
		body, err = config.JSON(content)
	default:
		return "", "", errors.New("http> content_format must be text, json or form")
	}
	if err != nil {
		return "", "", err
	}
	if v := all.Get("content_type"); v != nil {
		kind, _ = v.(string)
		if kind == "" {
			return "", "", errors.New("invalid http> content_type")
		}
	}
	return body, kind, CheckCommand(body)
}

func (r *HTTPRequest) addHeaders(value any, kind, agent string) error {
	var entries []any
	if value != nil {
		v, err := decoded(value)
		var ok bool
		entries, ok = v.([]any)
		if err != nil || !ok {
			return errors.New("http> headers must be a list of single-key mappings")
		}
	}
	// Jetty puts the encoding and agent defaults before custom fields,
	// but the inferred content type after them. Reserve space for both
	// defaults until we know which ones the workflow supplied.
	r.Headers = make([][2]string, 2, len(entries)+3)
	seen := make(map[[2]string]bool, len(entries))
	encoding := "gzip"
	for _, entry := range entries {
		obj, ok := entry.(*config.Object)
		if !ok || len(obj.Fields) != 1 {
			return errors.New("invalid HTTP header: expected a single-key mapping")
		}
		f := obj.Fields[0]
		if !httpToken.MatchString(f.Key) {
			return errors.New("invalid HTTP header name")
		}
		switch strings.ToLower(f.Key) {
		case "host", "connection", "keep-alive", "proxy-connection", "transfer-encoding", "content-length", "te", "trailer", "upgrade", "expect", "authorization", "proxy-authorization", "cookie":
			return fmt.Errorf("unsupported HTTP header %s", f.Key)
		case "content-type":
			kind = ""
		case "user-agent":
			agent = ""
		case "accept-encoding":
			encoding = ""
		}
		// Jackson's asText() on a container yields the empty string;
		// Jetty omits the field in that case.
		text, _ := httpScalar(f.Value)
		pair := [2]string{f.Key, text}
		if text != "" && !seen[pair] {
			r.Headers = append(r.Headers, pair)
			seen[pair] = true
		}
	}
	start := 2
	if agent != "" {
		start--
		r.Headers[start] = [2]string{"User-Agent", agent}
	}
	if encoding != "" {
		start--
		r.Headers[start] = [2]string{"Accept-Encoding", encoding}
	}
	r.Headers = r.Headers[start:]
	if kind != "" {
		r.Headers = append(r.Headers, [2]string{"Content-Type", kind})
	}
	for _, field := range r.Headers {
		if badHeaderValue.MatchString(field[1]) || CheckCommand(field[1]) != nil {
			return errors.New("invalid HTTP header value or unsupported template")
		}
	}
	return nil
}
