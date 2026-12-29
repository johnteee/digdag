package workflow

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// A Header map cannot represent foo, bar, foo in the given order.
type HTTPRequest struct {
	URL             *url.URL
	Method, Body    string
	HasBody         bool // an explicit empty body still has a Content-Length
	Headers         [][2]string
	Authorization   string // separate from Headers: a redirect drops it
	Basic           bool   // Authorization has http.user and http.password
	Timeout         time.Duration
	Retry           bool
	FollowRedirects bool
	StoreContent    bool
	Call            bool
	Proxy           *config.Object // enabled task selection, not a grant
	SecretURL       bool           // report only its scheme
	SecretQuery     bool           // never report the query
}

// Secrets reads the task's secrets while a request is built.
type Secrets interface {
	// Format replaces ${secret:KEY} references and rejects other ${word:...}
	// templates. It never scans an inserted value again.
	Format(text string) (string, error)
	Optional(key string) (value string, ok bool, err error)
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

var httpSecretOptions = [...]string{"uri", "user", "password", "authorization"}

func validHTTPMethod(method string) bool {
	return httpToken.MatchString(method) && !strings.EqualFold(method, "CONNECT")
}

func reservedHeader(name string) bool {
	switch strings.ToLower(name) {
	case "host", "connection", "keep-alive", "proxy-connection", "transfer-encoding", "content-length", "te", "trailer", "upgrade", "expect", "proxy-authorization":
		return true
	}
	return false
}

func HTTP(all *config.Object, agent string, secrets Secrets) (HTTPRequest, error) {
	var req HTTPRequest
	defaults, err := all.Nested("http")
	if err != nil {
		return req, err
	}
	if defaults != nil {
		if err := ValidateDefaults(defaults); err != nil {
			return req, fmt.Errorf("http: %w", err)
		}
		for _, name := range httpSecretOptions {
			if defaults.Has(name) {
				return req, fmt.Errorf("http.%s must be a secret, not a parameter", name)
			}
		}
		httpDefaults(all, defaults)
	}
	req.Call = all.Get("_type") == "http_call"
	if err := req.readTransport(all); err != nil {
		return req, err
	}
	if err := req.setURL(all.Get("_command"), secrets); err != nil {
		return req, err
	}
	req.Method = "GET"
	if v := all.Get("method"); v != nil {
		text, err := HTTPScalar(v)
		if err != nil || !validHTTPMethod(text) {
			return req, errors.New("invalid HTTP method")
		}
		req.Method = strings.ToUpper(text)
	}
	switch req.Method {
	case "GET", "HEAD", "OPTIONS", "TRACE":
		req.Retry = true
	}
	req.FollowRedirects = true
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
			*option.dst, err = config.Boolean(v)
			if err != nil {
				return req, fmt.Errorf("http> %s: %w", option.key, err)
			}
		}
	}
	req.Timeout, err = httpTimeout(all.Get("timeout"))
	if err != nil {
		return req, err
	}
	if v := all.Get("query"); v != nil {
		query, secret, err := httpQuery(v, secrets, req.URL.RawQuery != "" || req.URL.ForceQuery)
		if err != nil {
			return req, err
		}
		req.SecretQuery = secret
		if query != "" {
			// Java URI keeps a trailing '?' as an empty query, so the first
			// added field is appended after '&'.
			if req.URL.RawQuery != "" || req.URL.ForceQuery {
				req.URL.RawQuery += "&"
			}
			req.URL.RawQuery += query
		}
	}
	body, contentType, err := httpBody(all, secrets)
	if err != nil {
		return req, err
	}
	req.Body = body
	req.HasBody = all.Get("content") != nil
	if err := req.authorize(secrets); err != nil {
		return req, err
	}
	err = req.addHeaders(all.Get("headers"), contentType, agent, secrets)
	return req, err
}

// Jackson truncates numeric values to long, but strings must be integers.
// Never let truncation or duration overflow disable the request deadline.
func httpTimeout(value any) (time.Duration, error) {
	const maxSeconds = (1<<63 - 1) / int64(time.Second)
	var seconds int64
	switch v := value.(type) {
	case nil:
		return 30 * time.Second, nil
	case int64:
		seconds = v
	case float64:
		if v >= 1 && v < float64(maxSeconds+1) {
			seconds = int64(v)
		}
	case string:
		v = strings.TrimFunc(v, func(r rune) bool { return r <= ' ' })
		n, err := strconv.ParseInt(strings.Map(httpTimeoutDigit, v), 10, 64)
		if err == nil {
			seconds = n
		}
	}
	if seconds <= 0 || seconds > maxSeconds {
		return 0, errors.New("http> timeout must be a positive number of seconds that fits in a duration")
	}
	return time.Duration(seconds) * time.Second, nil
}

// Long.parseLong reads decimal digits one UTF-16 code unit at a time.
func httpTimeoutDigit(r rune) rune {
	if r > unicode.MaxASCII && r <= 0xffff {
		for _, digits := range unicode.Digit.R16 {
			if uint16(r) >= digits.Lo && uint16(r) <= digits.Hi {
				return '0' + r - rune(digits.Lo)
			}
		}
	}
	return r
}

// A missing or disabled proxy leaves any administrator-required route intact.
func (r *HTTPRequest) readTransport(all *config.Object) error {
	if all.Has("insecure") {
		on, err := config.Boolean(all.Get("insecure"))
		if err != nil {
			return fmt.Errorf("http> insecure: %w", err)
		}
		if on {
			return errors.New("unsupported http> setting insecure")
		}
	}
	if all.Get("proxy") == nil {
		return nil
	}
	proxy, err := all.Nested("proxy")
	if err != nil {
		return err
	}
	on, err := config.Boolean(proxy.Get("enabled"))
	if err != nil {
		return fmt.Errorf("http> proxy.enabled: %w", err)
	}
	if on {
		r.Proxy = proxy
	}
	return nil
}

// The secret http.uri replaces the command, which can then be empty. As in
// Java, http_call> never reads it. Errors must not repeat the URL.
func (r *HTTPRequest) setURL(command any, secrets Secrets) error {
	var uri string
	var err error
	invalid := errors.New("invalid http> URL")
	if !r.Call {
		if uri, r.SecretURL, err = secrets.Optional("http.uri"); err != nil {
			return err
		}
		if r.SecretURL {
			invalid = errors.New("the secret 'http.uri' is not a valid URL: check for spaces and line breaks")
		}
	}
	if !r.SecretURL {
		text, _ := command.(string)
		if text == "" {
			if r.Call {
				return errors.New("http_call> requires a URL")
			}
			return errors.New("http> requires a URL or the secret http.uri")
		}
		if uri, err = secrets.Format(text); err != nil {
			return err
		}
		r.SecretURL = uri != text
	}
	r.URL, err = url.Parse(uri)
	if err != nil || strings.Contains(uri, "#") || invalidHTTPURI(uri) {
		return invalid
	}
	return nil
}

// java.net.URI rejects a malformed escape and characters such as '"' or '{'.
// '[' and ']' are accepted in a query, as observed, but not in a path.
func invalidHTTPURI(uri string) bool {
	path, query, _ := strings.Cut(uri, "?")
	if i := strings.Index(path, "://"); i >= 0 {
		if slash := strings.Index(path[i+3:], "/"); slash >= 0 {
			path = path[i+3+slash:]
		} else {
			path = ""
		}
	}
	return MalformedEscape(path) || MalformedEscape(query) || illegalURIChars(path, false) || illegalURIChars(query, true)
}

// MalformedEscape reports a percent sign without two following hex digits.
func MalformedEscape(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] != '%' {
			continue
		}
		if i+2 >= len(text) || !isHex(text[i+1]) || !isHex(text[i+2]) {
			return true
		}
		i += 2
	}
	return false
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'F' || c >= 'a' && c <= 'f'
}

func illegalURIChars(text string, query bool) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c <= ' ' || c == 127 || strings.ContainsRune("\"<>\\^`{|}", rune(c)) {
			return true
		}
		if !query && (c == '[' || c == ']') {
			return true
		}
	}
	return false
}

// authorize applies http.authorization, or else http.user and http.password.
// Jetty encodes Basic credentials as ISO-8859-1. It would send '?' for any
// other character, so reject one here.
func (r *HTTPRequest) authorize(secrets Secrets) error {
	value, ok, err := secrets.Optional("http.authorization")
	if err != nil {
		return err
	}
	if ok {
		if badHeaderValue.MatchString(value) {
			return errors.New("secret 'http.authorization' contains a line break or control character")
		}
		if err := latin1Header(value); err != nil {
			return err
		}
		r.Authorization = value
		return nil
	}
	user, ok, err := secrets.Optional("http.user")
	if err != nil || !ok {
		return err
	}
	password, _, err := secrets.Optional("http.password")
	if err != nil {
		return err
	}
	var latin1 []byte
	for _, c := range user + ":" + password {
		if c > 0xff {
			return errors.New("secrets 'http.user' and 'http.password' must use ISO-8859-1 characters")
		}
		latin1 = append(latin1, byte(c))
	}
	r.Authorization, r.Basic = "Basic "+base64.StdEncoding.EncodeToString(latin1), true
	return nil
}

// Jetty uses Java form encoding for values: space is '+', '*' is literal
// and '~' is escaped. Neither Go's url.Values nor a map retains field order.
var formEscapes = strings.NewReplacer("%2A", "*", "~", "%7E")

// FormEscape encodes a query value as Java's form encoder does.
func FormEscape(text string) string { return formEscapes.Replace(url.QueryEscape(text)) }

// The first name in a query mapping keeps '~'. Later names are form-encoded.
func nameEscape(text string) string { return strings.ReplaceAll(url.QueryEscape(text), "%2A", "*") }

// A query string is decoded first. Java leaves the first name raw when the URL
// has no query, then fails or sends a space or '#' in the request line. The
// first name is written again only where the request would otherwise break:
// a space becomes '+', and '%', '#', a control byte or a character Java's URI
// rejects is escaped. Later names, and any name added to an existing query,
// use the same form encoding as Java.
func queryStringName(name string) string {
	var out strings.Builder
	for i := 0; i < len(name); i++ {
		switch c := name[i]; {
		case c == ' ':
			out.WriteByte('+')
		case c == '%' || c == '#' || c < ' ' || c >= 0x80 || strings.ContainsRune("\"<>\\^`{|}", rune(c)):
			fmt.Fprintf(&out, "%%%02X", c)
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}

func queryName(name string, mapping, later bool) string {
	if later {
		return FormEscape(name)
	}
	if mapping {
		return nameEscape(name)
	}
	return queryStringName(name)
}

func httpWhitespace(c uint16) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// Apache TokenParser: skip leading whitespace, collapse an inner run to one
// space, and drop a trailing run. '&', ';' and, for a name, '=' end the token.
func parseHTTPToken(units []uint16, i int, stopEq bool) (string, int) {
	var out []uint16
	pending := false
	for i < len(units) {
		c := units[i]
		if c == '&' || c == ';' || stopEq && c == '=' {
			break
		}
		if httpWhitespace(c) {
			pending = len(out) > 0
			i++
			continue
		}
		if pending {
			out = append(out, ' ')
			pending = false
		}
		out = append(out, c)
		i++
	}
	return string(utf16.Decode(out)), i
}

func hexVal(c uint16) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'A' && c <= 'F':
		return int(c - 'A' + 10)
	case c >= 'a' && c <= 'f':
		return int(c - 'a' + 10)
	}
	return -1
}

// Apache urlDecode: '+' is a space, a valid %HH becomes one byte, any other
// '%' is kept with the next two characters, and each other character is
// truncated to one byte. The bytes are then read as UTF-8 with replacement.
func decodeFormField(text string) string {
	units := utf16.Encode([]rune(text))
	buf := make([]byte, 0, len(units))
	for i := 0; i < len(units); i++ {
		if units[i] == '%' && i+2 < len(units) {
			h1, h2 := hexVal(units[i+1]), hexVal(units[i+2])
			if h1 >= 0 && h2 >= 0 {
				buf = append(buf, byte(h1<<4|h2))
			} else {
				buf = append(buf, '%', byte(units[i+1]), byte(units[i+2]))
			}
			i += 2
			continue
		}
		if units[i] == '+' {
			buf = append(buf, ' ')
			continue
		}
		buf = append(buf, byte(units[i]))
	}
	if utf8.Valid(buf) {
		return string(buf)
	}
	var out strings.Builder
	for len(buf) > 0 {
		r, n := utf8.DecodeRune(buf)
		if r == utf8.RuneError && n == 1 {
			for n < len(buf) && !utf8.FullRune(buf[:n+1]) {
				n++
			}
			if buf[0] == 0xed {
				for n < len(buf) && n < 3 && !utf8.RuneStart(buf[n]) {
					n++
				}
			}
		}
		out.WriteRune(r)
		buf = buf[n:]
	}
	return out.String()
}

func parseQueryString(text string) [][2]string {
	units := utf16.Encode([]rune(text))
	var fields [][2]string
	for i := 0; i < len(units); {
		name, next := parseHTTPToken(units, i, true)
		i = next
		value := ""
		if i < len(units) && units[i] == '=' {
			value, i = parseHTTPToken(units, i+1, false)
		}
		if i < len(units) && (units[i] == '&' || units[i] == ';') {
			i++
		}
		if name == "" {
			continue
		}
		fields = append(fields, [2]string{decodeFormField(name), decodeFormField(value)})
	}
	return fields
}

// HTTPEscapes lists each way a value can be escaped in a query or a form:
// as sent, and in Go's own form. A query string is decoded first, so the
// decoded text and the forms written from it are included too.
func HTTPEscapes(text string) []string {
	forms := []string{FormEscape(text), nameEscape(text), queryStringName(text), url.QueryEscape(text), url.PathEscape(text)}
	if decoded := decodeFormField(text); decoded != text {
		forms = append(forms, decoded, queryStringName(decoded), FormEscape(decoded), nameEscape(decoded))
	}
	return forms
}

var errHTTPField = errors.New("invalid HTTP query or form field: expected a scalar")

// addField takes a name in its final form: its escaping depends on the source.
func addField(out *strings.Builder, name, value string) {
	if out.Len() != 0 {
		out.WriteByte('&')
	}
	out.WriteString(name)
	out.WriteByte('=')
	out.WriteString(FormEscape(value))
}

// As in Java, a query string resolves its secrets before it is split. Only a
// mapping can carry a value that contains & or =. The result also tells
// whether it contains a secret: splitting can leave no recognizable value.
func httpQuery(v any, secrets Secrets, hasQuery bool) (string, bool, error) {
	// Java reads non-mapping scalars as query strings. A boolean or number
	// is a single unreserved name with no value, even after an existing query.
	switch v.(type) {
	case bool, int64, float64:
		name, err := HTTPScalar(v)
		if err != nil {
			return "", false, err
		}
		return name + "=", false, nil
	}
	var out strings.Builder
	if raw, ok := v.(string); ok && !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		text, err := secrets.Format(raw)
		if err != nil {
			return "", false, err
		}
		for _, field := range parseQueryString(text) {
			addField(&out, queryName(field[0], false, hasQuery || out.Len() != 0), field[1])
		}
		return out.String(), text != raw, nil
	}
	obj, err := decoded(v)
	query, ok := obj.(*config.Object)
	if err != nil || !ok {
		return "", false, errors.New("http> query must be a mapping or scalar")
	}
	secret := false
	for _, f := range query.Fields {
		text, err := HTTPScalar(f.Value)
		if err != nil || f.Value == nil {
			return "", false, errHTTPField
		}
		name, err := secrets.Format(f.Key)
		if err != nil {
			return "", false, err
		}
		value, err := secrets.Format(text)
		if err != nil {
			return "", false, err
		}
		secret = secret || name != f.Key || value != text
		// Unlike form fields, two names that become equal are both sent.
		addField(&out, queryName(name, true, hasQuery || out.Len() != 0), value)
	}
	return out.String(), secret, nil
}

// resolveSecrets replaces references in the strings and keys of request
// content before it is encoded: a value cannot add JSON or form syntax.
func resolveSecrets(v any, secrets Secrets) (any, error) {
	switch x := v.(type) {
	case string:
		return secrets.Format(x)
	case []any:
		items := make([]any, len(x))
		for i, item := range x {
			var err error
			if items[i], err = resolveSecrets(item, secrets); err != nil {
				return nil, err
			}
		}
		return items, nil
	case *config.Object:
		obj := &config.Object{}
		for _, f := range x.Fields {
			key, err := secrets.Format(f.Key)
			if err != nil {
				return nil, err
			}
			value, err := resolveSecrets(f.Value, secrets)
			if err != nil {
				return nil, err
			}
			obj.Set(key, value)
		}
		return obj, nil
	}
	return v, nil
}

// HTTPScalar returns strings as-is and renders other scalar values as Jackson does.
func HTTPScalar(v any) (string, error) {
	switch x := v.(type) {
	case *config.Object, []any:
		return "", errors.New("expected a scalar HTTP value")
	case string:
		return x, nil
	}
	return config.JSON(v)
}

func httpBody(all *config.Object, secrets Secrets) (string, string, error) {
	// Java reads both options before deciding whether to send a body.
	// Even a form, which supplies its own type, rejects a non-scalar option.
	content := all.Get("content")
	var format, kind string
	var err error
	if v := all.Get("content_format"); v != nil {
		format, err = HTTPScalar(v)
		if err != nil {
			return "", "", fmt.Errorf("http> content_format: %w", err)
		}
		format = strings.ToLower(format)
	} else {
		switch content.(type) {
		case *config.Object, []any:
			format = "json"
		default:
			format = "text"
		}
	}
	contentType := all.Get("content_type")
	if contentType != nil {
		kind, err = HTTPScalar(contentType)
		if err != nil {
			return "", "", fmt.Errorf("http> content_type: %w", err)
		}
	}
	if content == nil {
		return "", "", nil
	}
	content, err = resolveSecrets(content, secrets)
	if err != nil {
		return "", "", err
	}
	var body string
	switch format {
	case "form":
		obj, ok := content.(*config.Object)
		if !ok {
			return "", "", errors.New("form content must be a flat mapping")
		}
		var out strings.Builder
		for _, f := range obj.Fields {
			value, err := HTTPScalar(f.Value)
			if err != nil {
				return "", "", errHTTPField
			}
			addField(&out, FormEscape(f.Key), value)
		}
		return out.String(), "application/x-www-form-urlencoded", nil
	case "text":
		if contentType == nil {
			kind = "plain/text" // HttpIT.testContentScalar, despite the manual
		}
		body, err = HTTPScalar(content)
	case "json":
		if contentType == nil {
			kind = "application/json"
		}
		body, err = config.OperatorJSON(content)
	default:
		return "", "", errors.New("http> content_format must be text, json or form")
	}
	if err != nil {
		return "", "", err
	}
	// Java would send a reference here as text.
	if contentType != nil {
		if err := CheckCommand(kind); err != nil {
			return "", "", fmt.Errorf("http> content_type: %w", err)
		}
	}
	return body, kind, nil
}

func (r *HTTPRequest) addHeaders(value any, kind, agent string, secrets Secrets) error {
	// Java reads headers as a list, not as JSON text produced by ${...}.
	entries, ok := value.([]any)
	if value != nil && !ok {
		return errors.New("http> headers must be a list of single-key mappings")
	}
	// Keep Jetty's order, but don't prepend a default that conflicts with
	// a workflow header such as Accept-Encoding: gzip;q=0.
	r.Headers = make([][2]string, 2, len(entries)+3)
	seen := make(map[[2]string]bool, len(entries))
	encoding := "gzip"
	for _, entry := range entries {
		obj, ok := entry.(*config.Object)
		if !ok || len(obj.Fields) != 1 {
			return errors.New("invalid HTTP header: expected a single-key mapping")
		}
		// Jackson's asText() on a container yields the empty string;
		// Jetty omits the field in that case.
		text, _ := HTTPScalar(obj.Fields[0].Value)
		name, err := secrets.Format(obj.Fields[0].Key)
		if err != nil {
			return err
		}
		if text, err = secrets.Format(text); err != nil {
			return err
		}
		if !httpToken.MatchString(name) {
			return errors.New("invalid HTTP header name")
		}
		if badHeaderValue.MatchString(text) {
			return errors.New("invalid HTTP header value: it contains a line break or control character")
		}
		if err := latin1Header(text); err != nil {
			return err
		}
		if reservedHeader(name) {
			return fmt.Errorf("unsupported HTTP header %s", name)
		}
		switch strings.ToLower(name) {
		case "authorization":
			// Java sends all of them and leaves the choice to the server.
			if text != "" && r.Authorization != "" && text != r.Authorization {
				return errors.New("conflicting credentials: use one Authorization header, the secret http.authorization or http.user")
			}
			if text != "" {
				r.Authorization = text
			}
			continue
		case "content-type":
			kind = ""
		case "user-agent":
			agent = ""
		case "accept-encoding":
			encoding = ""
		}
		pair := [2]string{name, text}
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
	for _, text := range []string{kind, agent} {
		if badHeaderValue.MatchString(text) || CheckCommand(text) != nil {
			return errors.New("invalid HTTP header value or unsupported template")
		}
		if err := latin1Header(text); err != nil {
			return err
		}
	}
	return nil
}

// Jetty writes header text as ISO-8859-1 and replaces any other character
// with a space. Reject that character instead of sending a different value.
func latin1Header(text string) error {
	for _, r := range text {
		if r > 0xff {
			return errors.New("HTTP header value must use ISO-8859-1 characters")
		}
	}
	return nil
}
