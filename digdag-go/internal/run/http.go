package run

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
	"golang.org/x/text/encoding/charmap"
)

const httpBodyLimit = 2 << 20 // Jetty's buffering limit, independent of store_content

// httpRequest reports its exchange without its secrets.
type httpRequest struct {
	workflow.HTTPRequest
	secrets *requestSecrets
}

func newHTTPRequest(all *config.Object, agent string, lookup func(string) (string, error)) (*httpRequest, error) {
	secrets := &requestSecrets{lookup: lookup}
	req, err := workflow.HTTP(all, agent, secrets)
	if err != nil {
		return nil, errors.New(secrets.redact(err.Error()))
	}
	// A server often repeats the target of a failed request.
	if req.SecretURL {
		secrets.hide(req.URL.Host)
		for _, part := range []string{requestTarget(req.URL), req.URL.RequestURI(), req.URL.RawPath, req.URL.EscapedPath(), req.URL.Path} {
			if part != "/" {
				secrets.hide(part)
			}
		}
	}
	if req.SecretURL || req.SecretQuery {
		secrets.hide(req.URL.RawQuery)
	}
	// Also cover a header that a workflow builds from a parameter.
	secrets.hide(req.Authorization)
	if _, token, ok := strings.Cut(req.Authorization, " "); ok {
		secrets.hide(token)
	}
	return &httpRequest{req, secrets}, nil
}

func (r *httpRequest) show(u *url.URL) string {
	if r.SecretURL {
		return u.Scheme + "://***"
	}
	if r.SecretQuery && u.RawQuery != "" {
		hidden := *u
		hidden.RawQuery = "***"
		u = &hidden
	}
	return r.secrets.redact(u.String())
}

func (r *httpRequest) networkError(err error) string {
	// The socket reports a canonical IP:port, which need not match the
	// spelling of a secret authority (or even be present in a DNS URL).
	var op *net.OpError
	if r.SecretURL && errors.As(err, &op) && op.Addr != nil {
		r.secrets.hide(op.Addr.String())
	}
	return r.secrets.redact(err.Error())
}

func (q *scheduler) runHTTP(ctx context.Context, n *step, all *config.Object, opts *config.HTTPSettings, mounts *config.Object, log TaskLog) (taskResult, error) {
	if opts == nil {
		opts = config.DefaultHTTPSettings()
	}
	req, err := newHTTPRequest(all, opts.UserAgent, func(key string) (string, error) { return q.secret(key, mounts, log) })
	if err != nil {
		return taskResult{}, err
	}
	if req.Proxy != nil {
		opts, err = opts.WithTaskProxy(req.Proxy, req.Call)
		if err != nil {
			return taskResult{}, fmt.Errorf("%s> %w", n.task.Operator, err)
		}
	}
	if len(req.Body) > httpBodyLimit {
		return taskResult{}, errors.New("http> request exceeds 2 MiB")
	}
	var override string
	if req.Call {
		if v := all.Get("content_type_override"); v != nil {
			var ok bool
			if override, ok = v.(string); !ok {
				return taskResult{}, errors.New("http_call> content_type_override must be a string")
			}
		}
	}
	deadline, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	reply, retry, err := sendHTTP(deadline, req, opts, log)
	if ctx.Err() != nil {
		return taskResult{}, ctx.Err()
	}
	if err == nil {
		var result taskResult
		if req.Call {
			result, err = q.httpCall(reply, all, override, opts.MaxCallContent)
		} else {
			result, err = reply.store(req.StoreContent, opts.MaxStoredContent)
		}
		if err != nil {
			err = errors.New(req.secrets.redact(err.Error())) // it can quote the response
		}
		return result, err
	}
	if !retry {
		return taskResult{}, err
	}
	// PollingRetryExecutor is independent of BaseOperator's _retry. Even
	// a hard failure followed by _retry keeps the HTTP backoff counter.
	count := n.poll.httpRetries()
	seconds := min(30, 1<<min(count, 5))
	p := &Poll{State: PollState{Request: &HTTPPoll{Retry: count + 1}}, At: time.Now().UTC().Add(time.Duration(seconds) * time.Second)}
	if log != nil {
		log.Message("WARN", fmt.Sprintf("HTTP request failed. %v; retrying in %d seconds", err, seconds))
	}
	if a := q.attempt; a != nil {
		if err := a.SavePoll(n.task, p, a.save); err != nil {
			return taskResult{}, err
		}
	}
	return taskResult{poll: p}, nil
}

type httpReply struct {
	status      int
	contentType string
	body        []byte
}

func sendHTTP(ctx context.Context, req *httpRequest, opts *config.HTTPSettings, log TaskLog) (httpReply, bool, error) {
	method, target := req.Method, req.URL
	var origin config.HTTPOrigin
	var route httpRoute
	var jar []storedCookie
	for redirects := 0; ; redirects++ {
		dest, err := httpAddress(target, opts, req.Call)
		if err != nil {
			return httpReply{}, false, err
		}
		auth := req.Authorization
		if redirects == 0 {
			origin = dest
			if err := req.checkPlaintext(origin); err != nil {
				return httpReply{}, false, err
			}
			var retry bool
			route, retry, err = resolveHTTPRoute(ctx, origin, opts, net.DefaultResolver.LookupNetIP)
			if err != nil {
				return httpReply{}, retry && req.Retry, err
			}
		} else {
			// Legacy HTTP redirects between numeric loopback services
			// are the only cross-origin hops. Never bridge to a new grant.
			if dest != origin && !(origin.LoopbackHTTP() && dest.LoopbackHTTP()) {
				return httpReply{}, false, errors.New("http> cross-origin redirect is not allowed")
			}
			if origin.LoopbackHTTP() {
				route.peers[0], route.port = dest.IP, dest.Port
			}
			if !req.Basic || dest != origin || !strings.HasPrefix(target.Path, req.URL.Path) {
				auth = ""
			}
		}
		if log != nil {
			log.Message("INFO", "Sending HTTP request: "+method+" "+req.show(target))
		}
		conn, retry, err := dialHTTP(ctx, dest, route, req.Retry)
		if err != nil {
			if dest.LoopbackHTTP() {
				err = fmt.Errorf("http> connection failed: %s", req.networkError(err))
			}
			return httpReply{}, redirects == 0 && retry, err
		}
		resp, body, err := exchangeHTTP(ctx, conn, method, target, auth, hopHeaders(req.Headers, redirects, jar, target), &req.HTTPRequest)
		if err != nil {
			// No complete receipt. Never let retry, _retry, a group retry or
			// recovery repeat an exchange the peer may already have applied.
			return httpReply{}, false, fmt.Errorf("http> %s: %w (%s)", method, ErrUnknown, req.networkError(err))
		}
		code := resp.StatusCode
		if log != nil {
			log.Message("INFO", fmt.Sprintf("Received HTTP response: %s %s: %d", method, req.show(target), code))
		}
		jar = rememberCookies(jar, target, resp)
		if req.FollowRedirects && (code == 301 || code == 302 || code == 303 || code == 307 || code == 308) {
			location := resp.Header.Get("Location")
			method = redirectMethod(code, method)
			if method == "" || location == "" || redirects >= opts.MaxRedirects {
				return httpReply{}, false, fmt.Errorf("Unexpected HTTP status: %s %s - %d %s", req.Method, req.show(req.URL), code, http.StatusText(code))
			}
			target, err = target.Parse(location)
			if err != nil || strings.Contains(location, "#") {
				return httpReply{}, false, errors.New("invalid HTTP redirect")
			}
			continue
		}
		if code < 200 || code >= 400 {
			return httpFailure(req, resp, body, opts.MaxStoredContent)
		}
		return httpReply{code, resp.Header.Get("Content-Type"), body}, false, nil
	}
}

// Jetty retains the body even when changing methods. An empty method
// means the redirect is not allowed, not a request to repeat a write.
func redirectMethod(code int, method string) string {
	switch code {
	case 301, 302:
		switch method {
		case "GET", "HEAD", "PUT":
			return method
		}
		if code == 301 && method != "POST" {
			return ""
		}
		return "GET"
	case 303:
		if method != "HEAD" {
			return "GET"
		}
	}
	return method
}

func (r httpReply) store(content bool, limit int) (taskResult, error) {
	store, values := &config.Object{}, &config.Object{}
	store.Set("http", values)
	values.Set("last_status", int64(r.status))
	reset := []string{"http", "last_status"}
	if content {
		text, err := r.text(responseCharset(r.contentType), limit)
		if err != nil {
			return taskResult{}, err
		}
		values.Set("last_content", text)
		reset = append(reset, "last_content")
	}
	return taskResult{store: store, reset: reset}, nil
}

// Find Jetty's first charset= even in a quoted parameter. Match just the
// ASCII key: lowercasing the whole header can turn KOI8-U into koi8-u.
func httpCallCharset(header string) (string, bool) {
	const key = "charset"
	for {
		before, after, found := strings.Cut(header, "=")
		if !found {
			return "", false
		}
		if i := len(before) - len(key); i >= 0 && strings.EqualFold(before[i:], key) {
			return after, true
		}
		header = after
	}
}

func (q *scheduler) httpCall(r httpReply, all *config.Object, override string, limit int) (taskResult, error) {
	header := r.contentType
	if override != "" {
		header = override
	}
	// Unlike an ordinary response, an override uses the entire suffix
	// after charset=, and defaults to UTF-8 even if the server disagrees.
	charset, specified := httpCallCharset(header)
	if override == "" {
		// Jetty trims the encoding only when another delimiter follows it.
		if value, _, more := strings.Cut(charset, ";"); more {
			charset = strings.Trim(value, " \t")
		}
	}
	// Jetty also finds charset= inside quoted parameters. Only an absent
	// charset may fall back to UTF-8 for an executable response.
	if specified && charset == "" {
		return taskResult{}, errors.New("unsupported HTTP response charset: empty value")
	}
	text, err := r.text(charset, limit)
	if err != nil {
		return taskResult{}, err
	}
	if header == "" {
		return taskResult{}, errors.New("Content-Type must be set in the HTTP response but not set")
	}
	// Validate parameters with mime, but compare the original type: mime
	// trims Unicode whitespace and lowercases non-ASCII letters. Only a
	// response header gets HTTP whitespace trimming and JSON case folding.
	_, _, err = mime.ParseMediaType(header)
	kind, _, _ := strings.Cut(header, ";")
	if override == "" {
		kind = strings.Trim(kind, " \t")
		if len(kind) == len("application/json") && strings.EqualFold(kind, "application/json") {
			kind = "application/json"
		}
	}
	if err != nil || kind != "application/json" && kind != "application/x-yaml" {
		raw, _, _ := strings.Cut(r.contentType, ";")
		return taskResult{}, fmt.Errorf("Unsupported Content-Type (expected application/json or application/x-yaml): %s", raw)
	}
	project := q.host.Project
	if project == "" && (all.Has("_workdir") || kind == "application/x-yaml") {
		// Only YAML can include files from the pinned project.
		project, err = q.host.Workspace()
		if err != nil {
			return taskResult{}, err
		}
		defer os.RemoveAll(project)
	}
	body, err := workflow.HTTPCall(project, all, text, kind == "application/json")
	if err != nil {
		return taskResult{}, fmt.Errorf("http_call>: %w", err)
	}
	return taskResult{subtasks: body}, nil
}

func (r httpReply) text(charset string, limit int) (string, error) {
	text, err := httpText(charset, r.body, nil)
	if err != nil {
		return "", err
	}
	if size, _ := utf16Length(text); size > limit {
		return "", fmt.Errorf("Response content too large: %d > %d", size, limit)
	}
	return text, nil
}

// RequestURI re-encodes a path when RawPath keeps a slash or a raw byte that
// EscapedPath would rewrite. Java sends the original path and query.
func requestTarget(u *url.URL) string {
	path := u.RawPath
	if path == "" {
		path = u.EscapedPath()
	}
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" || u.ForceQuery {
		return path + "?" + u.RawQuery
	}
	return path
}

func httpAddress(u *url.URL, opts *config.HTTPSettings, call bool) (config.HTTPOrigin, error) {
	if strings.IndexFunc(requestTarget(u), func(r rune) bool { return r <= ' ' || r == 127 || r == '#' }) >= 0 {
		return config.HTTPOrigin{}, errors.New("invalid HTTP request target")
	}
	return opts.Destination(u, call)
}

// net/http's writer sorts and groups headers. HttpIT requires interleaved
// duplicates with their original case, so write one validated HTTP/1.1 request
// per connection. Only this writer controls authority, framing and connection.
func exchangeHTTP(ctx context.Context, conn net.Conn, method string, u *url.URL, auth string, headers [][2]string, req *workflow.HTTPRequest) (*http.Response, []byte, error) {
	stop := interruptHTTP(ctx, conn)
	defer stop()
	defer conn.Close()
	w := bufio.NewWriter(conn)
	fmt.Fprintf(w, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", method, requestTarget(u), u.Host)
	for _, pair := range headers {
		writeHeader(w, pair[0], pair[1])
	}
	if auth != "" {
		writeHeader(w, "Authorization", auth)
	}
	if req.HasBody || method == "POST" || method == "PUT" {
		fmt.Fprintf(w, "Content-Length: %d\r\n", len(req.Body))
	}
	w.WriteString("\r\n")
	w.WriteString(req.Body)
	if err := w.Flush(); err != nil {
		return nil, nil, err
	}
	// Bound the header parser separately from the decoded body. A single
	// limit includes informational responses; a 101 is not a task result.
	input := &io.LimitedReader{R: conn, N: 1 << 20}
	r := bufio.NewReader(input)
	var resp *http.Response
	for {
		var err error
		resp, err = http.ReadResponse(r, &http.Request{Method: method})
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode >= 200 {
			break
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusSwitchingProtocols {
			return nil, nil, errors.New("unexpected HTTP upgrade")
		}
	}
	input.N = 1<<63 - 1
	var body io.Reader = resp.Body
	if resp.Body != http.NoBody {
		if responseGzip(resp.Header.Values("Content-Encoding")) {
			z, err := gzip.NewReader(body)
			if err != nil {
				return nil, nil, err
			}
			defer z.Close()
			body = z
		} else if resp.ContentLength > httpBodyLimit {
			return nil, nil, errors.New("Buffering capacity exceeded (2 MiB)")
		}
	}
	limited := &io.LimitedReader{R: body, N: httpBodyLimit + 1}
	var data []byte
	var err error
	if req.Call || req.StoreContent || resp.StatusCode >= 400 {
		data, err = io.ReadAll(limited)
	} else {
		_, err = io.Copy(io.Discard, limited)
	}
	if err != nil {
		return nil, nil, err
	}
	if limited.N == 0 {
		return nil, nil, errors.New("Buffering capacity exceeded (2 MiB)")
	}
	return resp, data, resp.Body.Close()
}

// Jetty selects one gzip decoder if any Content-Encoding field lists
// gzip. Quotes group commas and are removed before comparing the token.
func responseGzip(values []string) bool {
	for _, value := range values {
		var token [len("gzip")]byte
		n, quoted := 0, false
		for i := 0; i <= len(value); i++ {
			if i == len(value) || !quoted && value[i] == ',' {
				if n == len(token) && strings.EqualFold(string(token[:]), "gzip") {
					return true
				}
				n = 0
				continue
			}
			c := value[i]
			if c == '"' {
				quoted = !quoted
				continue
			}
			if quoted && c == '\\' && i+1 < len(value) {
				i++
				c = value[i]
			}
			if (c == ' ' || c == '\t') && (n == 0 || n == len(token)) {
				continue
			}
			if n < len(token) {
				token[n] = c
			}
			n++ // count longer tokens without buffering them
		}
	}
	return false
}

func responseCharset(header string) string {
	if _, params, err := mime.ParseMediaType(header); err == nil {
		return params["charset"]
	}
	// A duplicate parameter or an unquoted colon (ISO_8859-1:1987)
	// invalidates the whole MIME parameter map. Jetty still uses the first
	// charset rather than silently decoding these bytes as UTF-8.
	_, params, _ := strings.Cut(header, ";")
	for param := range strings.SplitSeq(params, ";") {
		key, value, ok := strings.Cut(param, "=")
		key = strings.TrimSpace(key)
		if ok && len(key) == len("charset") && strings.EqualFold(key, "charset") {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func httpText(charset string, body []byte, secrets *requestSecrets) (string, error) {
	// Charset names are ASCII. Reject lookalikes before Unicode case folding.
	for i := range len(charset) {
		if charset[i] >= utf8.RuneSelf {
			return "", errors.New("unsupported HTTP response charset")
		}
	}
	charset = strings.ToLower(charset)
	switch charset {
	case "utf-16", "utf16", "utf_16", "unicode", "unicodebig":
		return httpUTF16(body, binary.BigEndian, true), nil
	case "x-utf-16le-bom", "unicodelittle":
		return httpUTF16(body, binary.LittleEndian, true), nil
	case "utf-16be", "utf_16be", "unicodebigunmarked":
		return httpUTF16(body, binary.BigEndian, false), nil
	case "utf-16le", "utf_16le", "unicodelittleunmarked":
		return httpUTF16(body, binary.LittleEndian, false), nil
	case "utf-32", "utf32", "utf_32":
		if len(body) >= 4 && binary.LittleEndian.Uint32(body) == 0xfeff {
			return httpUTF32(body, binary.LittleEndian)
		}
		return httpUTF32(body, binary.BigEndian)
	case "utf-32be", "utf_32be", "x-utf-32be", "x-utf-32be-bom", "utf_32be_bom", "utf-32be-bom":
		return httpUTF32(body, binary.BigEndian)
	case "utf-32le", "utf_32le", "x-utf-32le", "x-utf-32le-bom", "utf_32le_bom", "utf-32le-bom":
		return httpUTF32(body, binary.LittleEndian)
	}

	// Mask an echoed Latin-1 header before UTF-8 or ASCII replacement can
	// destroy it. Never replace bytes inside UTF-16 or UTF-32 units: the error
	// path masks the decoded text for every encoding.
	if secrets != nil && len(secrets.values) != 0 {
		body = []byte(secrets.redact(string(body)))
	}
	var text strings.Builder
	switch charset {
	case "big5", "csbig5":
		return big5.decode(body)
	case "x-big5-solaris", "big5_solaris":
		return big5Solaris.decode(body)
	case "big5-hkscs", "big5hk", "big5_hkscs", "big5hkscs":
		return big5HKSCS.decode(body)
	case "x-windows-950", "ms950", "windows-950":
		return windows950.decode(body)
	case "x-ibm950", "cp950", "ibm950", "950", "ibm-950":
		return ibm950.decode(body)
	case "euc-jp", "cseucpkdfmtjapanese", "x-euc-jp", "eucjis", "extended_unix_code_packed_format_for_japanese",
		"euc_jp", "eucjp", "x-eucjp":
		return eucJP.decode(body)
	case "x-euc-jp-linux", "euc_jp_linux", "euc-jp-linux":
		return eucJPLinux.decode(body)
	case "x-eucjp-open", "eucjp-open", "euc_jp_solaris":
		return eucJPOpen.decode(body)
	case "shift_jis", "x-sjis", "sjis", "shift-jis", "ms_kanji", "csshiftjis":
		return shiftJIS.decode(body)
	case "windows-31j", "ms932", "windows-932", "cswindows31j":
		return windows31J.decode(body)
	case "x-ibm942", "ibm-942", "cp942", "ibm942", "942":
		return ibm942.decode(body)
	case "x-ibm942c", "ibm932", "x-ibm932", "ibm-932", "ibm942c", "ibm-942c", "942c", "cp942c", "cp932", "932":
		return ibm942C.decode(body)
	case "x-ibm943", "ibm943", "943", "ibm-943", "cp943":
		return ibm943.decode(body)
	case "x-ibm943c", "943c", "cp943c", "ibm943c", "ibm-943c":
		return ibm943C.decode(body)
	case "", "utf-8", "utf8", "unicode-1-1-utf-8":
		if utf8.Valid(body) {
			return string(body), nil
		}
		// Java replaces each malformed sequence, not a whole run of bad
		// bytes. A truncated prefix or encoded surrogate counts only once.
		text.Grow(len(body))
		for len(body) > 0 {
			r, n := utf8.DecodeRune(body)
			if r == utf8.RuneError && n == 1 {
				for n < len(body) && !utf8.FullRune(body[:n+1]) {
					n++
				}
				if body[0] == 0xed {
					for n < len(body) && n < 3 && !utf8.RuneStart(body[n]) {
						n++
					}
				}
			}
			text.WriteRune(r)
			body = body[n:]
		}
	case "us-ascii", "ascii", "csascii", "iso646-us", "us", "default", "iso_646.irv:1991",
		"ansi_x3.4-1968", "ansi_x3.4-1986", "iso-ir-6", "ibm367", "cp367", "646":
		text.Grow(len(body))
		for _, b := range body {
			if b >= utf8.RuneSelf {
				text.WriteRune(utf8.RuneError)
			} else {
				text.WriteByte(b)
			}
		}
	case "iso-8859-1", "latin1", "iso8859_1", "iso8859-1", "iso_8859-1", "iso_8859_1",
		"iso_8859-1:1987", "iso-ir-100", "cp819", "ibm819", "csisolatin1", "819", "l1":
		text.Grow(len(body))
		for _, b := range body {
			text.WriteRune(rune(b))
		}
	default:
		table, first := httpCharmap(charset)
		if table == nil {
			return "", errors.New("unsupported HTTP response charset")
		}
		text.Grow(len(body))
		for _, b := range body {
			if b < first {
				text.WriteRune(rune(b))
				continue
			}
			// JDK 15 leaves one Windows-1255 byte undefined and uses
			// box drawing rather than Cyrillic short U in KOI8-U.
			switch {
			case table == charmap.Windows1255 && b == 0xca:
				text.WriteRune(utf8.RuneError)
			case table == charmap.KOI8U && b == 0xae:
				text.WriteRune('╝')
			case table == charmap.KOI8U && b == 0xbe:
				text.WriteRune('╬')
			default:
				text.WriteRune(table.DecodeByte(b))
			}
		}
	}
	return text.String(), nil
}

// httpCharmap accepts JDK charset names, not the broader set of browser
// aliases. The second result is the first byte requiring translation:
// Java preserves the C1 controls (0x80–0x9f) in all ISO-8859 variants.
func httpCharmap(name string) (*charmap.Charmap, byte) {
	switch name {
	case "windows-1250", "cp1250", "cp5346":
		return charmap.Windows1250, 0x80
	case "windows-1251", "cp1251", "cp5347", "ansi-1251":
		return charmap.Windows1251, 0x80
	case "windows-1252", "cp1252", "cp5348", "ibm-1252", "ibm1252":
		return charmap.Windows1252, 0x80
	case "windows-1253", "cp1253", "cp5349":
		return charmap.Windows1253, 0x80
	case "windows-1254", "cp1254", "cp5350":
		return charmap.Windows1254, 0x80
	case "windows-1255", "cp1255":
		return charmap.Windows1255, 0x80
	case "windows-1256", "cp1256":
		return charmap.Windows1256, 0x80
	case "windows-1257", "cp1257", "cp5353":
		return charmap.Windows1257, 0x80
	case "windows-1258", "cp1258":
		return charmap.Windows1258, 0x80
	case "koi8-r", "koi8_r", "koi8", "cskoi8r":
		return charmap.KOI8R, 0x80
	case "koi8-u", "koi8_u":
		return charmap.KOI8U, 0x80
	case "iso-8859-2", "iso8859-2", "iso8859_2", "iso_8859-2", "iso_8859-2:1987", "8859_2",
		"iso-ir-101", "cp912", "ibm-912", "ibm912", "912", "csisolatin2", "l2", "latin2":
		return charmap.ISO8859_2, 0xa0
	case "iso-8859-3", "iso8859-3", "iso8859_3", "iso_8859-3", "iso_8859-3:1988", "8859_3",
		"iso-ir-109", "cp913", "ibm-913", "ibm913", "913", "csisolatin3", "l3", "latin3":
		return charmap.ISO8859_3, 0xa0
	case "iso-8859-4", "iso8859-4", "iso8859_4", "iso_8859-4", "iso_8859-4:1988", "8859_4",
		"iso-ir-110", "cp914", "ibm-914", "ibm914", "914", "csisolatin4", "l4", "latin4":
		return charmap.ISO8859_4, 0xa0
	case "iso-8859-5", "iso8859-5", "iso8859_5", "iso_8859-5", "iso_8859-5:1988", "8859_5",
		"iso-ir-144", "cp915", "ibm-915", "ibm915", "915", "csisolatincyrillic", "cyrillic":
		return charmap.ISO8859_5, 0xa0
	case "iso-8859-6", "iso8859-6", "iso8859_6", "iso_8859-6", "iso_8859-6:1987", "8859_6",
		"iso-ir-127", "cp1089", "ibm-1089", "ibm1089", "1089", "csisolatinarabic", "arabic", "asmo-708", "ecma-114":
		return charmap.ISO8859_6, 0xa0
	case "iso-8859-7", "iso8859-7", "iso8859_7", "iso_8859-7", "iso_8859-7:1987", "8859_7",
		"iso-ir-126", "cp813", "ibm-813", "ibm813", "813", "csisolatingreek", "greek", "greek8", "ecma-118", "elot_928", "sun_eu_greek":
		return charmap.ISO8859_7, 0xa0
	case "iso-8859-8", "iso8859-8", "iso8859_8", "iso_8859-8", "iso_8859-8:1988", "8859_8",
		"iso-ir-138", "cp916", "ibm-916", "ibm916", "916", "csisolatinhebrew", "hebrew":
		return charmap.ISO8859_8, 0xa0
	case "iso-8859-9", "iso8859-9", "iso8859_9", "iso_8859-9", "iso_8859-9:1989", "8859_9",
		"iso-ir-148", "cp920", "ibm-920", "ibm920", "920", "csisolatin5", "l5", "latin5":
		return charmap.ISO8859_9, 0xa0
	case "iso-8859-13", "iso8859-13", "iso8859_13", "iso_8859-13", "8859_13":
		return charmap.ISO8859_13, 0xa0
	case "iso-8859-15", "iso8859-15", "iso8859_15", "iso_8859-15", "8859_15", "iso8859_15_fdis",
		"cp923", "ibm-923", "ibm923", "923", "csiso885915", "csisolatin0", "csisolatin9", "l9", "latin-9", "latin0", "latin9":
		return charmap.ISO8859_15, 0xa0
	case "iso-8859-16", "iso8859_16", "iso_8859-16", "iso_8859-16:2001",
		"iso-ir-226", "csiso885916", "l10", "latin10":
		return charmap.ISO8859_16, 0xa0
	}
	return nil, 0
}

// Java's UTF-16 decoder consumes a leading BOM only for auto-detected
// byte order. With an explicit byte order it is part of the response.
func httpUTF16(body []byte, order binary.ByteOrder, detect bool) string {
	if detect && len(body) >= 2 {
		switch binary.BigEndian.Uint16(body) {
		case 0xfeff:
			order, body = binary.BigEndian, body[2:]
		case 0xfffe:
			order, body = binary.LittleEndian, body[2:]
		}
	}
	var text strings.Builder
	text.Grow(len(body) / 2)
	for len(body) >= 2 {
		r := rune(order.Uint16(body))
		body = body[2:]
		if r >= 0xd800 && r <= 0xdbff {
			// A high surrogate consumes the next unit even for a malformed
			// pair. A truncated pair produces just one replacement.
			if len(body) < 2 {
				text.WriteRune(utf8.RuneError)
				return text.String()
			}
			r = utf16.DecodeRune(r, rune(order.Uint16(body)))
			body = body[2:]
		}
		text.WriteRune(r)
	}
	if len(body) != 0 {
		text.WriteRune(utf8.RuneError)
	}
	return text.String()
}

// Unlike UTF-16, even an explicit UTF-32 byte order consumes a matching BOM.
func httpUTF32(body []byte, order binary.ByteOrder) (string, error) {
	if len(body) >= 4 && order.Uint32(body) == 0xfeff {
		body = body[4:]
	}
	var text strings.Builder
	text.Grow(len(body) / 4)
	for len(body) >= 4 {
		r := rune(order.Uint32(body))
		// Surrogates are not UTF-32 scalars. Don't let the workflow parser
		// or a later serialization decide how to rewrite a command.
		if utf16.IsSurrogate(r) {
			return "", errors.New("invalid surrogate in UTF-32 HTTP response")
		}
		text.WriteRune(r) // replaces out-of-range values with U+FFFD
		body = body[4:]
	}
	if len(body) != 0 {
		text.WriteRune(utf8.RuneError)
	}
	return text.String(), nil
}

// writeHeader writes one field as ISO-8859-1. Callers reject any other character.
func writeHeader(w *bufio.Writer, name, value string) {
	w.WriteString(name)
	w.WriteString(": ")
	for _, r := range value {
		w.WriteByte(byte(r))
	}
	w.WriteString("\r\n")
}

type storedCookie struct {
	name, value, path, domain string
	hostOnly, secure          bool
}

// hopHeaders keeps the workflow headers on the first request. A redirect drops
// those Cookie fields, as Jetty does, and sends only cookies stored from earlier
// responses in this exchange.
func hopHeaders(headers [][2]string, redirects int, jar []storedCookie, target *url.URL) [][2]string {
	if redirects == 0 {
		return headers
	}
	out := make([][2]string, 0, len(headers)+1)
	for _, pair := range headers {
		if !strings.EqualFold(pair[0], "Cookie") {
			out = append(out, pair)
		}
	}
	if cookie := cookieHeader(jar, target); cookie != "" {
		out = append(out, [2]string{"Cookie", cookie})
	}
	return out
}

func rememberCookies(jar []storedCookie, target *url.URL, resp *http.Response) []storedCookie {
	host := strings.ToLower(target.Hostname())
	now := time.Now()
	for _, line := range resp.Header.Values("Set-Cookie") {
		c, ok := parseSetCookie(latin1Text(line), now)
		if !ok || c.Name == "" || strings.HasPrefix(c.Name, "$") || !cookieText(c.Name) || !cookieText(c.Value) {
			continue
		}
		path := c.Path
		if path == "" || path[0] != '/' {
			path = defaultCookiePath(target.Path)
		}
		domain, hostOnly := host, true
		if c.Domain != "" {
			domain, hostOnly = strings.ToLower(strings.TrimPrefix(c.Domain, ".")), false
			if !cookieDomainMatch(host, storedCookie{domain: domain}) {
				continue
			}
		}
		kept := make([]storedCookie, 0, len(jar)+1)
		for _, old := range jar {
			if old.name != c.Name || old.path != path || old.domain != domain {
				kept = append(kept, old)
			}
		}
		if !c.drop {
			kept = append(kept, storedCookie{c.Name, c.Value, path, domain, hostOnly, c.Secure})
		}
		jar = kept
	}
	return jar
}

type parsedCookie struct {
	Name, Value, Path, Domain string
	Secure, drop              bool
}

// parseSetCookie follows Java's CookieManager more closely than net/http:
// a comma or a latin1 byte is kept, Max-Age=-1 is a session cookie, and an
// invalid Max-Age or a past Expires drops the cookie.
func parseSetCookie(line string, now time.Time) (parsedCookie, bool) {
	var c parsedCookie
	parts := strings.Split(line, ";")
	name, value, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
	if !ok {
		return c, false
	}
	c.Name, c.Value = strings.TrimSpace(name), strings.TrimSpace(value)
	if len(c.Value) >= 2 && c.Value[0] == '"' && c.Value[len(c.Value)-1] == '"' {
		c.Value = c.Value[1 : len(c.Value)-1]
	}
	maxAgeSet, expiresSet := false, false
	var expires time.Time
	maxAge := 0
	for _, part := range parts[1:] {
		key, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "path":
			c.Path = strings.TrimSpace(val)
		case "domain":
			c.Domain = strings.TrimSpace(val)
		case "secure":
			c.Secure = true
		case "max-age":
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil {
				return c, false
			}
			maxAgeSet, maxAge = true, n
		case "expires":
			t, err := parseCookieTime(strings.TrimSpace(val))
			if err != nil {
				return c, false
			}
			expiresSet, expires = true, t
		}
	}
	switch {
	case maxAgeSet && maxAge == 0:
		c.drop = true
	case !maxAgeSet && expiresSet && !expires.After(now):
		c.drop = true
	}
	return c, c.Name != ""
}

func parseCookieTime(text string) (time.Time, error) {
	for _, layout := range []string{
		time.RFC1123, "Mon, 02-Jan-2006 15:04:05 MST", "Monday, 02-Jan-06 15:04:05 MST",
		time.RFC1123Z, time.RFC850, time.ANSIC,
	} {
		if t, err := time.Parse(layout, text); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("invalid cookie time")
}

// latin1Text turns the raw header bytes into one rune per byte, so a latin1
// cookie value can be written back unchanged.
func latin1Text(text string) string {
	raw := []byte(text)
	out := make([]rune, len(raw))
	for i, b := range raw {
		out[i] = rune(b)
	}
	return string(out)
}

func cookieText(text string) bool {
	for _, r := range text {
		if r > 0xff || r < 0x20 || r == 0x7f || r == ';' {
			return false
		}
	}
	return true
}

func cookieHeader(jar []storedCookie, target *url.URL) string {
	host, path := strings.ToLower(target.Hostname()), target.Path
	if path == "" {
		path = "/"
	}
	var parts []string
	for _, c := range jar {
		if c.secure && target.Scheme != "https" || !cookieDomainMatch(host, c) || !cookiePathMatch(path, c.path) {
			continue
		}
		parts = append(parts, c.name+"="+c.value)
	}
	return strings.Join(parts, "; ")
}

func cookieDomainMatch(host string, c storedCookie) bool {
	if c.hostOnly {
		return host == c.domain
	}
	return host == c.domain || strings.HasSuffix(host, "."+c.domain)
}

func cookiePathMatch(requestPath, cookiePath string) bool {
	if requestPath == cookiePath {
		return true
	}
	if !strings.HasPrefix(requestPath, cookiePath) {
		return false
	}
	return strings.HasSuffix(cookiePath, "/") || (len(requestPath) > len(cookiePath) && requestPath[len(cookiePath)] == '/')
}

func defaultCookiePath(requestPath string) string {
	if requestPath == "" || requestPath[0] != '/' {
		return "/"
	}
	if i := strings.LastIndex(requestPath, "/"); i > 0 {
		return requestPath[:i]
	}
	return "/"
}

// Java counts UTF-16 code units, not bytes or runes. Remember the last
// complete rune that leaves space for the ellipsis in a 200-unit diagnostic.
func utf16Length(text string) (size, cut int) {
	for i, r := range text {
		if size <= 197 {
			cut = i
		}
		size += utf16.RuneLen(r)
	}
	return size, cut
}

func httpFailureKind(code int, retry bool) (string, bool) {
	switch {
	case code == 408 || code == 429:
		return "Failed HTTP request", true
	case code >= 400 && code < 500:
		return "HTTP 4XX Client Error", false
	case code >= 500 && code < 600:
		return "HTTP 5XX Server Error", retry
	default:
		return "Unexpected HTTP status", retry
	}
}

func httpFailure(req *httpRequest, resp *http.Response, body []byte, limit int) (httpReply, bool, error) {
	code := resp.StatusCode
	kind, retry := httpFailureKind(code, req.Retry)
	message := http.StatusText(code)
	if code == 500 {
		message = "Server Error"
	}
	summary := "(too long response body)"
	if resp.ContentLength <= int64(limit) {
		charset := responseCharset(resp.Header.Get("Content-Type"))
		text, err := httpText(charset, body, req.secrets)
		text = req.secrets.redact(text) // before cutting a value in half
		if err != nil {
			summary = err.Error()
		} else if size, cut := utf16Length(text); size > 200 {
			summary = text[:cut] + "..."
		} else {
			summary = text
		}
	}
	return httpReply{}, retry, fmt.Errorf("%s: %s %s - %d %s: %s", kind, req.Method, req.show(req.URL), code, message, summary)
}
