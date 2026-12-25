package run

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

const httpBodyLimit = 2 << 20 // Jetty's buffering limit, independent of store_content

func (q *scheduler) runHTTP(ctx context.Context, n *step, all *config.Object, opts *config.HTTPSettings, log TaskLog) (taskResult, error) {
	if opts == nil {
		opts = config.DefaultHTTPSettings()
	}
	req, err := workflow.HTTP(all, opts.UserAgent)
	if err != nil {
		return taskResult{}, err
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
	reply, retry, err := sendHTTP(deadline, &req, opts, log)
	if ctx.Err() != nil {
		return taskResult{}, ctx.Err()
	}
	if err == nil {
		if req.Call {
			return q.httpCall(reply, all, override, opts.MaxCallContent)
		}
		return reply.store(req.StoreContent, opts.MaxStoredContent)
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

func sendHTTP(ctx context.Context, req *workflow.HTTPRequest, opts *config.HTTPSettings, log TaskLog) (httpReply, bool, error) {
	method, target := req.Method, req.URL
	for redirects := 0; ; redirects++ {
		addr, err := httpAddress(target)
		if err != nil {
			return httpReply{}, false, err
		}
		if log != nil {
			log.Message("INFO", "Sending HTTP request: "+method+" "+target.String())
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr.String())
		if err != nil {
			// A failed dial to the initial destination sent no request.
			return httpReply{}, redirects == 0 && req.Retry, fmt.Errorf("http> connection failed: %w", err)
		}
		resp, body, err := exchangeHTTP(ctx, conn, method, target, req)
		if err != nil {
			// No complete receipt. Never let retry, _retry, a group retry or
			// recovery repeat an exchange the peer may already have applied.
			return httpReply{}, false, fmt.Errorf("http> %s: %w (%v)", method, ErrUnknown, err)
		}
		code := resp.StatusCode
		if log != nil {
			log.Message("INFO", fmt.Sprintf("Received HTTP response: %s %s: %d", method, target, code))
		}
		if req.FollowRedirects && (code == 301 || code == 302 || code == 303 || code == 307 || code == 308) {
			location := resp.Header.Get("Location")
			if location == "" || redirects >= opts.MaxRedirects {
				return httpReply{}, false, fmt.Errorf("Unexpected HTTP status: %s %s - %d %s", req.Method, req.URL, code, http.StatusText(code))
			}
			target, err = target.Parse(location)
			if err != nil || strings.Contains(location, "#") {
				return httpReply{}, false, errors.New("invalid HTTP redirect")
			}
			// Jetty retains the body and its headers even on a switch to GET.
			if (code == 301 || code == 302) && method == "POST" || code == 303 && method != "HEAD" {
				method = "GET"
			}
			continue
		}
		if code < 200 || code >= 400 {
			return httpFailure(req, resp, body, opts.MaxStoredContent)
		}
		return httpReply{code, resp.Header.Get("Content-Type"), body}, false, nil
	}
}

func (r httpReply) store(content bool, limit int) (taskResult, error) {
	store, values := &config.Object{}, &config.Object{}
	store.Set("http", values)
	values.Set("last_status", int64(r.status))
	reset := []string{"http", "last_status"}
	if content {
		_, params, _ := mime.ParseMediaType(r.contentType)
		text, err := r.text(params["charset"], limit)
		if err != nil {
			return taskResult{}, err
		}
		values.Set("last_content", text)
		reset = append(reset, "last_content")
	}
	return taskResult{store: store, reset: reset}, nil
}

func (q *scheduler) httpCall(r httpReply, all *config.Object, override string, limit int) (taskResult, error) {
	header := r.contentType
	if override != "" {
		header = override
	}
	// Unlike an ordinary response, an override uses the entire suffix
	// after charset=, and defaults to UTF-8 even if the server disagrees.
	_, charset, _ := strings.Cut(strings.ToLower(header), "charset=")
	if override == "" {
		charset, _, _ = strings.Cut(charset, ";")
	}
	text, err := r.text(charset, limit)
	if err != nil {
		return taskResult{}, err
	}
	if header == "" {
		return taskResult{}, errors.New("Content-Type must be set in the HTTP response but not set")
	}
	kind, _, err := mime.ParseMediaType(header)
	// Jetty canonicalizes the known application/json response type. The
	// operator compares overrides and custom media types case-sensitively.
	if override != "" || kind != "application/json" {
		raw, _, _ := strings.Cut(header, ";")
		kind = strings.TrimSpace(raw)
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
	text, err := httpText(charset, r.body)
	if err != nil {
		return "", err
	}
	if size, _ := utf16Length(text); size > limit {
		return "", fmt.Errorf("Response content too large: %d > %d", size, limit)
	}
	return text, nil
}

func httpAddress(u *url.URL) (netip.AddrPort, error) {
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.IsLoopback() || ip.Zone() != "" || u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return netip.AddrPort{}, errors.New("http> requires HTTP on a numeric loopback address without credentials or fragment")
	}
	port := uint64(80)
	if u.Port() != "" {
		port, err = strconv.ParseUint(u.Port(), 10, 16)
	}
	if err != nil || port == 0 || strings.HasSuffix(u.Host, ":") || strings.IndexFunc(u.RequestURI(), func(r rune) bool { return r <= ' ' || r == 127 || r == '#' }) >= 0 {
		return netip.AddrPort{}, errors.New("invalid HTTP port or request target")
	}
	// Dial the validated numeric address, never an environment proxy or DNS.
	return netip.AddrPortFrom(ip, uint16(port)), nil
}

// net/http's writer sorts and groups headers. HttpIT requires interleaved
// duplicates with their original case, so write one validated HTTP/1.1 request
// per connection. Only this writer controls authority, framing and connection.
func exchangeHTTP(ctx context.Context, conn net.Conn, method string, u *url.URL, req *workflow.HTTPRequest) (*http.Response, []byte, error) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()
	w := bufio.NewWriter(conn)
	fmt.Fprintf(w, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", method, u.RequestURI(), u.Host)
	for _, pair := range req.Headers {
		fmt.Fprintf(w, "%s: %s\r\n", pair[0], pair[1])
	}
	if req.Body != "" || method == "POST" || method == "PUT" || method == "PATCH" {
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
		if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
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

func httpText(charset string, body []byte) (string, error) {
	var text strings.Builder
	charset = strings.ToLower(charset)
	switch charset {
	case "", "utf-8", "utf8":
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
	case "us-ascii", "iso-8859-1", "latin1":
		text.Grow(len(body))
		for _, b := range body {
			if charset == "us-ascii" && b >= utf8.RuneSelf {
				text.WriteRune(utf8.RuneError)
			} else {
				text.WriteRune(rune(b))
			}
		}
	default:
		return "", errors.New("unsupported HTTP response charset")
	}
	return text.String(), nil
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

func httpFailure(req *workflow.HTTPRequest, resp *http.Response, body []byte, limit int) (httpReply, bool, error) {
	code := resp.StatusCode
	kind, retry := "Unexpected HTTP status", req.Retry
	switch {
	case code == 408 || code == 429:
		kind, retry = "Failed HTTP request", true
	case code >= 400 && code < 500:
		kind, retry = "HTTP 4XX Client Error", false
	case code >= 500 && code < 600:
		kind = "HTTP 5XX Server Error"
	}
	message := http.StatusText(code)
	if code == 500 {
		message = "Server Error"
	}
	summary := "(too long response body)"
	if resp.ContentLength <= int64(limit) {
		_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		text, err := httpText(params["charset"], body)
		if err != nil {
			summary = err.Error()
		} else if size, cut := utf16Length(text); size > 200 {
			summary = text[:cut] + "..."
		} else {
			summary = text
		}
	}
	return httpReply{}, retry, fmt.Errorf("%s: %s %s - %d %s: %s", kind, req.Method, req.URL, code, message, summary)
}
