package main

import (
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
		{"http: {password: unused}", "unsupported http.password"},
		{"timeout: 0", "timeout"}, {"method: 'GET /bad'", "method"},
		{"headers: [{Host: example}]", "unsupported HTTP header"},
		{"headers: [{Content-Length: 1}]", "unsupported HTTP header"},
		{"headers: [{Transfer-Encoding: chunked}]", "unsupported HTTP header"},
		{"headers: [{authorization: no}]", "unsupported HTTP header"},
		{`headers: [{X: "a\r\nY: b"}]`, "invalid HTTP header"},
		{"headers: [{a: b, c: d}]", "invalid HTTP header"},
		{"query: {x: [a]}", "scalar"}, {"content: [a]\n  content_format: text", "scalar"},
		{"content: {a: [x]}\n  content_format: form", "scalar"},
		{`content: {key: '${String.fromCharCode(36)}{secret:x}'}`, "secret"},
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
