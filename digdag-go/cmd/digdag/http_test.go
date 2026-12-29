package main

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHTTPDefaultsBodyAndRedirect(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		got := fmt.Sprintf("%s %s %s %s", r.Method, r.RequestURI, r.Header.Get("Content-Type"), body)
		var want string
		switch count.Add(1) {
		case 1:
			want = `POST /start?before=x%20y&b=a+b%2B*%7E&a=42 plain/text 01:30-08:00`
			if strings.Join(r.Header.Values("X-Word"), "/") != "one/two" || r.UserAgent() != "example" {
				t.Errorf("wrong HTTP headers: %v", r.Header)
			}
			w.Header().Set("Location", "next?new=y")
			w.WriteHeader(302)
		case 2:
			want = `GET /next?new=y plain/text 01:30-08:00`
		case 3:
			want = `PUT /json?x=one+two&x=3 application/json {"z":[1,false,"<&>"],"a":2}`
		case 4:
			want = `PUT /form?a=42 application/x-www-form-urlencoded z=1&a+b=*%7E%26&empty=null`
		}
		if got != want {
			t.Errorf("request %q, want %q", got, want)
		}
	}))
	defer sink.Close()
	write(t, "job.dig", `timezone: America/Los_Angeles
_export:
  http:
    method: PUT
    query: {a: 42}
+post:
  http>: ${url}/start?before=x%20y
  query: {b: 'a b+*~'}
  method: post
  content: ${moment(session_time).subtract(1,"hours").format("HH:mmZ")}
  headers: [{X-Word: one}, {Other: value}, {X-Word: two}, {X-Word: one}]
+json:
  _type: http
  _command: ${url}/json
  query: x=one%20two&x=3
  content: {z: [1, false, '<&>'], a: 2}
+form:
  http>: ${url}/form
  content_format: FORM
  content_type: ignored
  content: {z: 1, 'a b': '*~&', empty: null}
`)
	invoke(t, "", "job", "-t", "2016-03-13 03:30:00", "-p", "url="+sink.URL, "-Xconfig.http.user_agent=example")
	if count.Load() != 4 {
		t.Fatalf("got %d requests", count.Load())
	}
}

func TestHTTPContentOptions(t *testing.T) {
	t.Chdir(project(t))
	want := []string{
		`/empty [] text`, `/default ["application/json"] [1]`, `/scalar ["false"] text`,
		`/number ["1.0E7"] [1]`, `/explicit ["text/custom"] text`,
	}
	var requests atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		got := fmt.Sprintf("%s %q %s", r.URL.Path, r.Header.Values("Content-Type"), body)
		if i := int(requests.Add(1)) - 1; i >= len(want) || got != want[i] {
			t.Errorf("unexpected request %d: %s", i+1, got)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"+child":{"sh>":"echo ran >> trace"}}`)
	}))
	defer sink.Close()

	write(t, "params.yml", "http: {content_type: []}\n")
	for _, op := range []string{"http", "http_call"} {
		for _, tc := range []struct{ options, key string }{
			{"", "content_type"},
			{"content_type: null\n  content_format: {bad: value}", "content_format"},
			{"content_format: form\n  content: {x: 1}\n  content_type: {}", "content_type"},
		} {
			write(t, "bad.dig", "+send:\n  "+op+">: ${url}\n  method: POST\n  "+tc.options+"\n+after: {sh>: touch after}\n")
			invoke(t, tc.key, "bad", "--rerun", "-P", "params.yml", "-p", "url="+sink.URL)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid content options reached the receiver")
	}
	expectMissing(t, "trace")
	expectMissing(t, "after")

	write(t, "job.dig", `+empty:
  http>: ${url}/empty
  content: text
  content_type: ''
+default:
  http>: ${url}/default
  content: [1]
  content_type: null
+scalar:
  http>: ${url}/scalar
  content: text
  content_type: false
+number:
  http_call>: ${url}/number
  content: [1]
  content_type: 10000000.0
+explicit:
  http>: ${url}/explicit
  content: text
  content_type: ''
  headers: [{Content-Type: text/custom}]
`)
	invoke(t, "", "job", "-P", "params.yml", "-p", "url="+sink.URL)
	if int(requests.Load()) != len(want) {
		t.Fatalf("got %d requests, want %d", requests.Load(), len(want))
	}
	expectFile(t, "trace", "ran\n")
}

func TestHTTPScalarMethod(t *testing.T) {
	t.Chdir(project(t))
	want := []string{"FALSE /default", "9007199254740993 /call", "0.000001 /decimal", "1.0E-6 /exponent", "GET /reset", "FALSE /once"}
	var requests atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(requests.Add(1)) - 1
		if got := r.Method + " " + r.RequestURI; i >= len(want) || got != want[i] {
			t.Errorf("unexpected request %d: %s", i+1, got)
		}
		if r.URL.Path == "/once" && i == len(want)-1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"+child":{"sh>":"touch child"}}`)
	}))
	defer sink.Close()

	write(t, "params.yml", "http: {method: false}\n")
	write(t, "job.dig", `+default:
  http>: ${url}/default
+number:
  http_call>: ${url}/call
  method: 9007199254740993
+decimal:
  http>: ${url}/decimal
  method: 0.000001
+exponent:
  http>: ${url}/exponent
  method: 1e-06
+reset:
  http>: ${url}/reset
  method: null
+once:
  http>: ${url}/once
`)
	invoke(t, "503", "job", "-P", "params.yml", "-p", "url="+sink.URL)
	expectFile(t, "child", "")
	if int(requests.Load()) != len(want) {
		t.Fatalf("got %d requests, want %d", requests.Load(), len(want))
	}
}

func TestHTTPRedirectMethodsAndBodyPresence(t *testing.T) {
	for _, tc := range []struct {
		method, options string
		code            int
		first, next     string // method, Content-Length and body on the wire
	}{
		{"POST", "", 302, "POST:0:", "GET::"},
		{"POST", "content: ''", 302, "POST:0:", "GET:0:"},
		{"PATCH", "", 302, "PATCH::", "GET::"},
		{"PATCH", "content: {}", 301, "PATCH:2:{}", ""},
		{"DELETE", "content: x", 301, "DELETE:1:x", ""},
		{"DELETE", "content: x", 302, "DELETE:1:x", "GET:1:x"},
		{"PUT", "content: x", 302, "PUT:1:x", "PUT:1:x"},
		{"PUT", "content: x", 303, "PUT:1:x", "GET:1:x"},
		{"HEAD", "", 303, "HEAD::", "HEAD::"},
		{"GET", "content: {}\n  content_format: form", 307, "GET:0:", "GET:0:"},
		{"DELETE", "content: x", 308, "DELETE:1:x", "DELETE:1:x"},
	} {
		t.Run(fmt.Sprintf("%s-%d", tc.method, tc.code), func(t *testing.T) {
			t.Chdir(project(t))
			var count atomic.Int32
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				got := r.Method + ":" + r.Header.Get("Content-Length") + ":" + string(body)
				want := tc.next
				if count.Add(1) == 1 {
					want = tc.first
					w.Header().Set("Location", "/next")
					w.WriteHeader(tc.code)
				}
				if err != nil || got != want {
					t.Errorf("request %q, %v; want %q", got, err, want)
				}
			}))
			defer sink.Close()
			write(t, "job.dig", "+send:\n  http>: ${url}\n  retry: false\n  method: "+tc.method+"\n  "+tc.options+"\n")
			message, sends := "", int32(2)
			if tc.next == "" {
				message, sends = "Unexpected HTTP status", 1
			}
			invoke(t, message, "job", "-p", "url="+sink.URL)
			if n := count.Load(); n != sends {
				t.Fatalf("got %d requests, want %d", n, sends)
			}
		})
	}
}

func TestHTTPStoredTextAndResume(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.URL.Path == "/next" {
			w.WriteHeader(202)
		}
		io.WriteString(w, `[ "red", "blue" ]`)
	}))
	defer sink.Close()
	write(t, "job.dig", `_export: {http: {last_status: 500, last_content: old, sibling: kept}}
+fetch:
  http>: ${url}
  store_content: true
  _check: {sh>: 'echo "$http" > check'}
+next:
  http>: ${url}/next
+read:
  for_each>:
    item: ${http.last_content}
  _do:
    sh>: echo "$item $http" >> seen
`)
	localOutput(t, "check", "job")
	localOutput(t, "run", "job", "-d", "-o", "preview", "-p", "url="+sink.URL)
	if count.Load() != 0 {
		t.Fatal("preview sent a request")
	}
	invoke(t, "", "job", "-p", "url="+sink.URL)
	expectFile(t, "check", `{"sibling":"kept","last_status":200,"last_content":"[ \"red\", \"blue\" ]"}`+"\n")
	const data = ` {"sibling":"kept","last_content":"[ \"red\", \"blue\" ]","last_status":202}` + "\n"
	expectFile(t, "seen", "red"+data+"blue"+data)
	invoke(t, "", "job")
	if count.Load() != 2 {
		t.Fatal("saved producer was sent again")
	}
	invoke(t, "", "job", "--rerun", "-p", "url="+sink.URL)
	if count.Load() != 4 {
		t.Fatal("forced rerun did not repeat the requests")
	}
}

func TestHTTPTimeoutOverrides(t *testing.T) {
	t.Chdir(project(t))
	var requests atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"+child":{"sh>":"echo ran >> trace"}}`)
	}))
	defer sink.Close()

	write(t, "params.yml", "http: {timeout: 1.9}\n")
	write(t, "job.dig", `+default:
  http>: ${url}
+override:
  http_call>: ${url}
  timeout: 9223372036
`)
	invoke(t, "", "job", "-P", "params.yml", "-p", "url="+sink.URL)
	expectFile(t, "trace", "ran\n")
	write(t, "bad.dig", "+call:\n  http_call>: ${url}\n  method: POST\n")
	invoke(t, "timeout", "bad", "-P", "params.yml", "-p", "http.timeout=1.9", "-p", "url="+sink.URL)
	if requests.Load() != 2 {
		t.Fatalf("expected two requests and no POST with a decimal string, got %d", requests.Load())
	}
}

func TestHTTPBooleanOptions(t *testing.T) {
	t.Chdir(project(t))
	var requests atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		switch r.URL.Path {
		case "/redirect":
			w.Header().Set("Location", "/final")
			w.WriteHeader(http.StatusFound)
			io.WriteString(w, "first")
		case "/final":
			io.WriteString(w, "last")
		case "/retry":
			if n == 5 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/call":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", "/final")
			w.WriteHeader(http.StatusFound)
			io.WriteString(w, `{"+child":{"sh>":"echo ran > child"}}`)
		}
	}))
	defer sink.Close()
	write(t, "job.dig", `_export:
  http: {follow_redirects: 0, store_content: -2}
+first:
  http>: ${url}/redirect
+read:
  sh>: echo ${http.last_status} ${http.last_content} > trace
+next:
  http>: ${url}/redirect
  follow_redirects: null
  store_content: 'null'
+again:
  sh>: echo ${http.last_status} ${http.last_content} >> trace
+call:
  http_call>: ${url}/call
  follow_redirects: ''
  store_content: [ignored]
`)
	invoke(t, "", "job", "-p", "url="+sink.URL)
	expectFile(t, "trace", "302 first\n200 first\n")
	expectFile(t, "child", "ran\n")
	if requests.Load() != 4 {
		t.Fatalf("unexpected redirect count: %d requests", requests.Load())
	}

	// An empty retry string disables the GET default. A second request
	// would be a duplicate, not a configuration error before dispatch.
	write(t, "once.dig", "+get: {http>: '${url}/retry', retry: ''}\n")
	invoke(t, "503", "once", "-p", "url="+sink.URL)
	if requests.Load() != 5 {
		t.Fatalf("expected one GET after the redirects, got %d total requests", requests.Load())
	}
}

func TestHTTPHeadersRequireList(t *testing.T) {
	t.Chdir(project(t))
	var requests atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("X-Example") != "value" {
			t.Errorf("missing evaluated header: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"+child":{"sh>":"touch child"}}`)
	}))
	defer sink.Close()

	for _, op := range []string{"http", "http_call"} {
		for _, options := range []string{
			`headers: '[{"X-Example":"value"}]'`,
			`headers: ${hdr}`,
			`http: {headers: '[]'}`,
		} {
			write(t, "job.dig", `_export: {hdr: [{X-Example: value}]}
+send:
  `+op+`>: ${url}
  method: POST
  `+options+`
+after: {sh>: touch after}
`)
			invoke(t, "headers must be a list", "job", "--rerun", "-p", "url="+sink.URL)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("string headers reached the receiver")
	}
	expectMissing(t, "child")
	expectMissing(t, "after")

	// A real list overrides an invalid default. Its values can be templated.
	write(t, "job.dig", `_export: {http: {headers: '[]'}, word: value}
+send:
  http_call>: ${url}
  method: POST
  headers: [{X-Example: '${word}'}]
`)
	invoke(t, "", "job", "--rerun", "-p", "url="+sink.URL)
	if requests.Load() != 1 {
		t.Fatalf("got %d requests", requests.Load())
	}
	expectFile(t, "child", "")
}

func TestHTTPRefusesUnsafeRequests(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.Header().Set("Location", "http://localhost:"+strings.Split(r.Host, ":")[1]+"/outside")
		w.WriteHeader(302)
	}))
	defer sink.Close()
	for _, tc := range []struct{ option, message string }{
		{"proxy: {enabled: true}", "proxy"}, {"insecure: true", "insecure"},
		{"proxy: {enabled: 'fAlSe'}", "proxy.enabled"}, {"insecure: 'fAlSe'", "insecure"},
		{"retry: '1'", "retry"}, {"store_content: 1.5", "store_content"},
		{"follow_redirects: 'tRuE'", "follow_redirects"},
		{"timeout: 0", "timeout"}, {"timeout: -1", "timeout"},
		{"timeout: 0.5", "timeout"}, {"timeout: 9223372037", "timeout"},
		{"timeout: 9223372037.0", "timeout"}, {"timeout: '9223372036854775808'", "timeout"},
		{"timeout: '\u20032\u2003'", "timeout"}, {"timeout: '𝟐'", "timeout"},
		{"method: 'GET /bad'", "method"}, {"method: cOnNeCt", "method"},
		{"method: [GET]", "method"}, {"method: {}", "method"},
		{"headers: [{Host: example}]", "unsupported HTTP header"},
		{"headers: [{Content-Length: 1}]", "unsupported HTTP header"},
		{"headers: [{Transfer-Encoding: chunked}]", "unsupported HTTP header"},
		{`headers: [{X: "a\r\nY: b"}]`, "invalid HTTP header"},
		{"headers: [{X-Name: 台北}]", "ISO-8859-1"},
		{"headers: [{a: b, c: d}]", "invalid HTTP header"},
		{"query: [a]", "mapping or scalar"}, {"query: {x: null}", "scalar"},
		{"query: {x: [a]}", "scalar"}, {"content: [a]\n  content_format: text", "scalar"},
		{"content: {a: [x]}\n  content_format: form", "scalar"},
	} {
		write(t, "job.dig", "+get:\n  http>: ${url}\n  "+tc.option+"\n")
		invoke(t, tc.message, "job", "-p", "url="+sink.URL)
	}
	write(t, "job.dig", "+get:\n  http>: ${url}\n  retry: false\n")
	for _, uri := range []string{strings.Replace(sink.URL, "127.0.0.1", "localhost", 1), strings.Replace(sink.URL, "//", "//name@", 1), "https://127.0.0.1", "http://192.0.2.1", sink.URL + "#part"} {
		invoke(t, "http>", "job", "-p", "url="+uri)
	}
	if count.Load() != 0 {
		t.Fatal("invalid request reached the receiver")
	}
	invoke(t, "numeric loopback", "job", "-p", "url="+sink.URL)
	if count.Load() != 1 {
		t.Fatal("redirect escaped the numeric loopback restriction")
	}
}

// Java accepts a false or empty insecure/proxy as the default request.
func TestHTTPDisabledProxyAndInsecure(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
	}))
	defer sink.Close()
	for _, option := range []string{
		"insecure: false", "insecure: 'FALSE'", "insecure: null", "insecure: 0", "insecure: ''",
		"proxy: {enabled: false}", "proxy: {enabled: false, host: 127.0.0.1, port: 1}",
		"proxy: {}", "proxy: null", "proxy: {enabled: null}",
	} {
		write(t, "job.dig", "+get:\n  http>: ${url}\n  retry: false\n  "+option+"\n")
		invoke(t, "", "job", "--rerun", "-p", "url="+sink.URL)
	}
	for _, defaults := range []string{"{insecure: false, proxy: {enabled: false}}", "{insecure: ' FALSE ', proxy: {enabled: 'null'}}"} {
		write(t, "job.dig", "_export:\n  http: "+defaults+"\n+get:\n  http>: ${url}\n  retry: false\n")
		invoke(t, "", "job", "--rerun", "-p", "url="+sink.URL)
	}
	if count.Load() != 12 {
		t.Fatalf("got %d requests", count.Load())
	}
	write(t, "job.dig", "+get:\n  http>: ${url}\n  retry: false\n  proxy: off\n")
	invoke(t, "mapping", "job", "--rerun", "-p", "url="+sink.URL)
	write(t, "job.dig", "+get:\n  http>: ${url}\n  retry: false\n  insecure: yes\n")
	invoke(t, "true or false", "job", "--rerun", "-p", "url="+sink.URL)
	if count.Load() != 12 {
		t.Fatal("invalid insecure or proxy reached the receiver")
	}
	write(t, "job.dig", "+get:\n  http>: ${url}\n  retry: false\n")
	invoke(t, "", "job", "--rerun", "-p", "url="+sink.URL, "-Xconfig.http.proxy.enabled=false", "-Xconfig.http.allow_user_proxy=false")
	invoke(t, "config.http.proxy.host", "job", "--rerun", "-p", "url="+sink.URL, "-Xconfig.http.proxy.enabled=true")
}

func TestHTTPStorageLimitAndFailure(t *testing.T) {
	t.Chdir(project(t))
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(400)
			io.WriteString(w, strings.Repeat("x", 197)+"tail")
			return
		}
		w.(http.Flusher).Flush()
		io.WriteString(w, "a\U00010000")
	}))
	defer sink.Close()
	write(t, "job.dig", `+get:
  http>: ${url}
  store_content: true
  _error: {sh>: 'echo "$error" >> handled'}
+after: {sh>: 'touch done'}
`)
	invoke(t, "3 > 2", "job", "-p", "url="+sink.URL, "-Xconfig.http.max_stored_response_content_size=2")
	expectMissing(t, "done")
	invoke(t, strings.Repeat("x", 197)+"...", "job", "--rerun", "-p", "url="+sink.URL+"/bad")
	expectMissing(t, "done")
	expectFile(t, "handled", `{"message":"Response content too large: 3 > 2"}`+"\n"+`{"message":"HTTP 4XX Client Error: GET `+sink.URL+`/bad - 400 Bad Request: `+strings.Repeat("x", 197)+`..."}`+"\n")
	invoke(t, "", "job", "-p", "url="+sink.URL, "-Xconfig.http.max_stored_response_content_size=3")
	expectFile(t, "done", "")
}

func TestHTTPScalarQuery(t *testing.T) {
	t.Chdir(project(t))
	want := []string{"/default?false=", "/call?existing=1&9007199254740993=", "/call?1.0E7=", "/call"}
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if i := int(count.Add(1)) - 1; i >= len(want) || r.RequestURI != want[i] {
			t.Errorf("unexpected target on request %d: %s", i+1, r.RequestURI)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"+child":{"sh>":"echo ran >> trace"}}`)
	}))
	defer sink.Close()

	write(t, "params.yml", "http: {query: false}\n")
	write(t, "job.dig", `+default:
  http>: ${url}/default
+integer:
  http_call>: ${url}/call?existing=1
  query: 9007199254740993
+decimal:
  http_call>: ${url}/call
  query: 10000000.0
+omit:
  http_call>: ${url}/call
  query: null
`)
	invoke(t, "", "job", "-P", "params.yml", "-p", "url="+sink.URL)
	if int(count.Load()) != len(want) {
		t.Fatalf("got %d requests, want %d", count.Load(), len(want))
	}
	expectFile(t, "trace", "ran\nran\nran\n")
}

// A query string is parsed like Apache URLEncodedUtils. Later names, and any
// name added to an existing query, are form-encoded like Java. The first name
// is rewritten only where Java can fail or send a space or '#'.
func TestHTTPQueryStringNames(t *testing.T) {
	t.Chdir(project(t))
	var got []string
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.RequestURI)
	}))
	defer sink.Close()
	write(t, "job.dig", `+space:
  http>: ${url}
  query: c=1&a%20b=x
+percent:
  http>: ${url}
  query: a%25b=1
+hash:
  http>: ${url}
  query: a%23b=1
+tilde:
  http>: ${url}
  query: {a~b: 1}
+plain:
  http>: ${url}
  query: x=one%20two&x=3
+bad:
  http>: ${url}
  query: a=x%y&b=100%
+ws:
  http>: ${url}
  query: 'a=1 & b=2'
+empty:
  http>: ${url}
  query: '=1&&b=2& =3'
+semi:
  http>: ${url}
  query: a=1;b=2
+trail:
  http>: ${url}?
  query: {a: 1}
+slash:
  http>: ${url}/a%2fb
+later:
  http>: ${url}
  query: c=1&a~b=2&a!b=3
+maplater:
  http>: ${url}
  query: {c: 1, a~b: 2}
+exist:
  http>: ${url}?z
  query: {a~b: 1}
+quote:
  http>: ${url}
  query: 'a"b=1'
`)
	invoke(t, "", "job", "-p", "url="+sink.URL)
	want := []string{"/?c=1&a+b=x", "/?a%25b=1", "/?a%23b=1", "/?a~b=1", "/?x=one+two&x=3", "/?a=x%25y&b=100%25", "/?a=1&b=2", "/?b=2", "/?a=1&b=2", "/?&a=1", "/a%2fb", "/?c=1&a%7Eb=2&a%21b=3", "/?c=1&a%7Eb=2", "/?z&a%7Eb=1", "/?a%22b=1"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("requested %q, want %q", got, want)
	}
	write(t, "job.dig", "+bad:\n  http>: ${url}/ok?a=x%y\n")
	invoke(t, "invalid http> URL", "job", "--rerun", "-p", "url="+sink.URL)
}

// Java sends a workflow Cookie on the first request, then only Set-Cookie
// values on a redirect. The jar does not carry to the next task. Go also
// requires the cookie Path to match, which Java ignored in one probe.
func TestHTTPCookiesAndLatin1Headers(t *testing.T) {
	t.Chdir(project(t))
	var got []string
	var peer *httptest.Server
	record := func(r *http.Request) {
		got = append(got, r.URL.Path+" cookie="+r.Header.Get("Cookie")+" cafe="+r.Header.Get("X-Cafe"))
	}
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		switch r.URL.Path {
		case "/explicit":
			http.Redirect(w, r, "/after-explicit", http.StatusFound)
		case "/set":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc", Path: "/"})
			http.Redirect(w, r, "/after-set", http.StatusFound)
		case "/pair":
			http.SetCookie(w, &http.Cookie{Name: "a", Value: "1", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "b", Value: "2", Path: "/"})
			http.Redirect(w, r, "/after-pair", http.StatusFound)
		case "/both":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc", Path: "/"})
			http.Redirect(w, r, "/after-both", http.StatusFound)
		case "/secure":
			http.SetCookie(w, &http.Cookie{Name: "hid", Value: "no", Path: "/", Secure: true})
			http.SetCookie(w, &http.Cookie{Name: "seen", Value: "yes", Path: "/", HttpOnly: true})
			http.Redirect(w, r, "/after-secure", http.StatusFound)
		case "/setpath":
			http.SetCookie(w, &http.Cookie{Name: "p", Value: "1", Path: "/setpath"})
			http.Redirect(w, r, "/other", http.StatusFound)
		case "/dir/set":
			http.SetCookie(w, &http.Cookie{Name: "d", Value: "1"})
			http.Redirect(w, r, "/dir/next", http.StatusFound)
		case "/cross":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc", Path: "/"})
			http.Redirect(w, r, peer.URL+"/land", http.StatusFound)
		case "/stay":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc", Path: "/"})
			w.Header().Set("Location", "/after-stay")
			w.WriteHeader(http.StatusFound)
		case "/expire":
			w.Header().Add("Set-Cookie", "a=1; Path=/")
			w.Header().Add("Set-Cookie", "b=2; Path=/")
			http.Redirect(w, r, "/after-expire", http.StatusFound)
		case "/after-expire":
			w.Header().Add("Set-Cookie", "a=gone; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT")
			http.Redirect(w, r, "/end-expire", http.StatusFound)
		case "/comma":
			w.Header().Add("Set-Cookie", "a=x,y; Path=/")
			http.Redirect(w, r, "/after-comma", http.StatusFound)
		case "/drop":
			w.Header().Add("Set-Cookie", "$a=1; Path=/")
			w.Header().Add("Set-Cookie", "b=1; Path=/; Max-Age=x")
			http.Redirect(w, r, "/after-drop", http.StatusFound)
		}
	}))
	defer sink.Close()
	peer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
	}))
	defer peer.Close()
	write(t, "job.dig", `+explicit:
  http>: ${url}/explicit
  headers: [{Cookie: a=1}]
+set:
  http>: ${url}/set
+pair:
  http>: ${url}/pair
+both:
  http>: ${url}/both
  headers: [{Cookie: 'workflow=1'}]
+secure:
  http>: ${url}/secure
+path:
  http>: ${url}/setpath
+dir:
  http>: ${url}/dir/set
+cross:
  http>: ${url}/cross
+stay:
  http>: ${url}/stay
  follow_redirects: false
+later:
  http>: ${url}/later
+cafe:
  http>: ${url}/cafe
  headers: [{X-Cafe: café}]
+expire:
  http>: ${url}/expire
+comma:
  http>: ${url}/comma
+drop:
  http>: ${url}/drop
`)
	invoke(t, "", "job", "-p", "url="+sink.URL)
	want := []string{
		"/explicit cookie=a=1 cafe=",
		"/after-explicit cookie= cafe=",
		"/set cookie= cafe=",
		"/after-set cookie=sid=abc cafe=",
		"/pair cookie= cafe=",
		"/after-pair cookie=a=1; b=2 cafe=",
		"/both cookie=workflow=1 cafe=",
		"/after-both cookie=sid=abc cafe=",
		"/secure cookie= cafe=",
		"/after-secure cookie=seen=yes cafe=",
		"/setpath cookie= cafe=",
		"/other cookie= cafe=",
		"/dir/set cookie= cafe=",
		"/dir/next cookie=d=1 cafe=",
		"/cross cookie= cafe=",
		"/land cookie=sid=abc cafe=",
		"/stay cookie= cafe=",
		"/later cookie= cafe=",
		"/cafe cookie= cafe=caf\xe9",
		"/expire cookie= cafe=",
		"/after-expire cookie=a=1; b=2 cafe=",
		"/end-expire cookie=b=2 cafe=",
		"/comma cookie= cafe=",
		"/after-comma cookie=a=x,y cafe=",
		"/drop cookie= cafe=",
		"/after-drop cookie= cafe=",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestHTTPJSONEscapesAndShellResume(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		body, err := io.ReadAll(r.Body)
		want := `{"k\u001F":["\\u001f","\\\u000B","\\u2028","` + "\u2028\u2029" + `","<&>"]}`
		if err != nil || string(body) != want {
			t.Errorf("got body %q, %v; want %q", body, err, want)
		}
		io.WriteString(w, "a\x1f\\u001f\u2028b\u2029")
	}))
	defer sink.Close()
	write(t, "job.dig", `+send:
  http>: ${url}
  method: POST
  content: {"k\u001f": ['\u001f', "\\\u000b", '\u2028', "\u2028\u2029", "<&>"]}
  store_content: true
+read:
  sh>: printf '%s\n' "$http" >> trace
`)
	invoke(t, "", "job", "-t", "2016-01-01", "-p", "url="+sink.URL)
	invoke(t, "", "job", "-t", "2016-01-01", "--start", "+read")
	line := `{"last_status":200,"last_content":"a\u001F\\u001f` + "\u2028b\u2029\"}\n"
	expectFile(t, "trace", line+line)
	if count.Load() != 1 {
		t.Fatalf("got %d requests, want one POST", count.Load())
	}
}

func TestHTTPResponseGzip(t *testing.T) {
	t.Chdir(project(t))
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/text":
			w.Header().Add("Content-Encoding", "identity")
			w.Header().Add("Content-Encoding", " GZip , gzip")
			body = "café"
		case "/call":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", `identity, "gzip"`)
			body = `{"+child":{"sh>":"echo ${http.last_content} >> trace"}}`
		case "/plain":
			w.Header().Set("Content-Encoding", `"other,gzip,value", x-gzip, gzip;q=0`)
			io.WriteString(w, "plain")
			return
		case "/bad":
			w.Header().Set("Content-Encoding", "gzip, identity")
			w.WriteHeader(400)
			body = "problem"
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			return
		}
		z := gzip.NewWriter(w)
		io.WriteString(z, body)
		if err := z.Close(); err != nil {
			t.Error(err)
		}
	}))
	defer sink.Close()
	write(t, "job.dig", `+get: {http>: '${url}/text', store_content: true}
+fetch: {http_call>: '${url}/call'}
+plain: {http>: '${url}/plain', store_content: true}
+read: {sh>: 'echo ${http.last_content} >> trace'}
+bad: {http>: '${url}/bad'}
`)
	invoke(t, "4 > 3", "job", "-p", "url="+sink.URL, "-Xconfig.http.max_stored_response_content_size=3")
	expectMissing(t, "trace")
	invoke(t, "400 Bad Request: problem", "job", "-p", "url="+sink.URL)
	expectFile(t, "trace", "café\nplain\n")
}

func TestHTTPInvalidGzipStopsBeforeChild(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.Header().Add("Content-Encoding", "identity")
		w.Header().Add("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"+child":{"sh>":"touch wrong"}}`)
	}))
	defer sink.Close()
	write(t, "job.dig", `+fetch: {http_call>: '${url}', method: POST, retry: true, _retry: 1}
+after: {sh>: touch wrong}
`)
	invoke(t, "outcome unknown", "job", "-p", "url="+sink.URL)
	expectMissing(t, "wrong")
	if count.Load() != 1 {
		t.Fatalf("got %d requests, want one POST", count.Load())
	}
}

func TestHTTPIncompleteResponseIsNotRetried(t *testing.T) {
	for _, op := range []string{"http", "http_call"} {
		t.Run(op, func(t *testing.T) { incompleteResponse(t, op) })
	}
}

func incompleteResponse(t *testing.T, op string) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.Header().Set("Content-Length", "100")
		io.WriteString(w, "partial")
	}))
	defer sink.Close()
	write(t, "job.dig", `_retry: 1
+send:
  `+op+`>: ${url}
  method: POST
  retry: true
  _retry: 1
  _error: {sh>: touch wrong}
+after: {sh>: touch wrong}
`)
	invoke(t, "outcome unknown", "job", "-p", "url="+sink.URL)
	invoke(t, "outcome unknown", "job", "--rerun", "-p", "url="+sink.URL)
	expectMissing(t, "wrong")
	if count.Load() != 1 {
		t.Fatal("repeated request after an incomplete response")
	}
}
