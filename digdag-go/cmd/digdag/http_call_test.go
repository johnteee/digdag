package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHTTPCallJSONScopeAndResume(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.RequestURI != "/test?z=1&a=2" || string(body) != `{"k":"v","foo":"bar"}` {
			t.Errorf("wrong request: %s %s %s: %v", r.Method, r.RequestURI, body, err)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		io.WriteString(w, `{
  "timezone":"Asia/Tokyo",
  "_export":{"label":"inner","n":0.5,"numbers":[0.00075,-1e-7,0.001,-0.0,1.0,1e6,1e7,10110000.0]},
  "+z":{"sh>":"echo ${task_name} ${label} ${typeof n} ${typeof localonly} ${session_time} >> trace"},
  "+a":{"sh>":"echo ${task_name} \"$numbers\" >> trace"}
}`)
	}))
	defer sink.Close()
	write(t, "job.dig", `_export:
  label: outer
  http: {method: POST, last_status: 900, last_content: old}
+fetch:
  _type: http_call
  _command: ${url}/test
  query: {z: 1, a: 2}
  content: {k: v, foo: bar}
  store_content: true
  localonly: local
  _export: {label: caller}
  _check: {sh>: 'echo ${task_name} ${label} >> trace'}
+after: {sh>: 'echo ${label} ${http.last_status} ${http.last_content} >> trace'}
`)
	args := []string{"job", "-t", "2016-01-01", "-p", "url=" + sink.URL, "-Xconfig.http.max_stored_response_content_size=1"}
	invoke(t, "", append(args, "--dry-run", "-o", "preview")...)
	expectMissing(t, "trace")
	invoke(t, "", args...)
	invoke(t, "", "job", "-t", "2016-01-01") // the URL is no longer available
	const trace = `+job+fetch^sub+z inner string undefined 2016-01-01T00:00:00+00:00
+job+fetch^sub+a [7.5E-4,-1.0E-7,"0.001","-0.0",1.0,1000000.0,1.0E7,1.011E7]
+job+fetch^check caller
outer 900 old
`
	expectFile(t, "trace", trace)
	invoke(t, "", append(args, "--rerun")...)
	expectFile(t, "trace", trace+trace)
	expectMissing(t, "http_call.dig")
	if count.Load() != 2 {
		t.Fatalf("dry run or resume issued a request: %d sends", count.Load())
	}
}

func TestHTTPCallParallelIncludes(t *testing.T) {
	t.Chdir(project(t))
	if err := os.Mkdir("sub", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "sub/http_call.dig", "+existing: {echo>: keep}\n")
	write(t, "sub/child.yml", `+run: {sh>: 'echo ${task_name} >> ${mark}'}`)
	write(t, "child.yml", `+wrong: {fail>: wrong-directory}`)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprintf(w, "_export: {mark: %s}\n!include : child.yml\n", strings.TrimPrefix(r.URL.Path, "/"))
	}))
	defer sink.Close()
	write(t, "job.dig", `_parallel: true
_export:
  http: {content_type_override: 'application/x-yaml; charset=utf-8'}
+one: {http_call>: '${url}/a', _workdir: sub}
+two: {http_call>: '${url}/b', _workdir: sub}
`)
	invoke(t, "", "job", "-p", "url="+sink.URL, "--max-task-threads", "2")
	expectFile(t, "sub/a", "+job+one^sub+run\n")
	expectFile(t, "sub/b", "+job+two^sub+run\n")
	expectFile(t, "sub/http_call.dig", "+existing: {echo>: keep}\n")
}

func TestHTTPCallRejectsBeforeChildEffects(t *testing.T) {
	const yaml = "application/x-yaml"
	const json = "application/json"
	const work = "+work: {sh>: touch wrong}\n"
	for _, tc := range []struct {
		name, kind, body, message string
	}{
		{"missing", "", work, "Content-Type must be set"},
		{"plain", "text/plain", work, "Unsupported Content-Type"},
		{"charset", yaml + "; charset=unknown", work, "unsupported HTTP response charset"},
		{"not-json", json, work, "Failed to parse response as JSON"},
		{"array", json, `[]`, "expected a JSON workflow object"},
		{"duplicate", json, `{"+a":{},"+a":{"sh>":"touch wrong"}}`, "duplicate JSON key"},
		{"trailing", json, `{"+a":{"sh>":"touch wrong"}} {}`, "expected one JSON value"},
		{"multiple", yaml, work + "---\n{}\n", "single YAML document"},
		{"recursive alias", yaml, work + "+copy: &x {<<: *x}\n", "recursive YAML alias"},
		{"merged escape", yaml, work + "_export: {file: &f ../other.yml}\n<<: {!include : *f}\n", "!include"},
		{"escape", yaml, "!include : ../other.yml\n", "!include"},
		{"symlink", yaml, "!include : link.yml\n", "!include"},
		{"directory", yaml, "_export: {_workdir: ..}\n" + work, "_workdir"},
		{"operator", yaml, work + "+other: {sh>: touch wrong, echo>: bad}\n", "more than one operator"},
		{"task-limit", yaml, work, "Too many tasks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(project(t))
			if tc.name == "symlink" {
				outside := filepath.Join(t.TempDir(), "other.yml")
				write(t, outside, work)
				if err := os.Symlink(outside, "link.yml"); err != nil {
					t.Fatal(err)
				}
			}
			var count atomic.Int32
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				w.Header().Set("Content-Type", tc.kind)
				io.WriteString(w, tc.body)
			}))
			defer sink.Close()
			write(t, "job.dig", "+fetch: {http_call>: '${url}', _retry: 1}\n")
			args := []string{"job", "-p", "url=" + sink.URL}
			if tc.name == "task-limit" {
				args = append(args, "-Xexecutor.task_max_run=3")
			}
			invoke(t, tc.message, args...)
			want := int32(2) // a response parsing failure consumes the direct _retry
			switch tc.name {
			case "directory", "operator", "task-limit":
				want = 1 // child compilation and admission happen after the call
			}
			if count.Load() != want {
				t.Fatalf("got %d requests, want %d", count.Load(), want)
			}
			expectMissing(t, "wrong")
			expectMissing(t, "http_call.dig")
		})
	}
}

func TestHTTPCallRefusesUnsafeFetch(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		http.Redirect(w, r, "http://localhost:"+strings.Split(r.Host, ":")[1]+"/outside", http.StatusFound)
	}))
	defer sink.Close()
	write(t, "job.dig", "+fetch: {http_call>: '${url}', content_type_override: [invalid]}\n")
	invoke(t, "content_type_override", "job", "-p", "url="+sink.URL)
	write(t, "job.dig", "+fetch: {http_call>: '${url}', retry: false}\n")
	invoke(t, "numeric loopback", "job", "-p", "url=https://127.0.0.1")
	invoke(t, "numeric loopback", "job", "-p", "url="+sink.URL)
	if count.Load() != 1 {
		t.Fatalf("expected only the initial redirect request, got %d", count.Load())
	}
}

func TestHTTPCallCharsetBeforeLimit(t *testing.T) {
	t.Chdir(project(t))
	const ascii = "+work:\n  sh>: echo café >> trace\n"
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-yaml; charset=utf-8")
		if r.URL.Path == "/ascii" {
			io.WriteString(w, ascii)
		} else {
			io.WriteString(w, "+work:\n  sh>: echo a\x80\x80b\xe2\x82c\xed\xa0\x80d >> trace\n")
		}
	}))
	defer sink.Close()
	write(t, "job.dig", `+fetch:
  http_call>: ${url}/ascii
  content_type_override: application/x-yaml; charset=US-ASCII
+next: {http_call>: '${url}/utf8'}
`)
	// Each non-ASCII byte becomes a separate replacement character.
	invoke(t, "Response content too large", "job", "-p", "url="+sink.URL, fmt.Sprintf("-Xconfig.http_call.max_response_content_size=%d", len(ascii)-1))
	expectMissing(t, "trace")
	invoke(t, "", "job", "-p", "url="+sink.URL)
	expectFile(t, "trace", "caf\uFFFD\uFFFD\na\uFFFD\uFFFDb\uFFFDc\uFFFDd\n")
}

func TestHTTPCallDefinitionLimit(t *testing.T) {
	t.Chdir(project(t))
	const start = "+work: {sh>: echo ran >> trace}\n#"
	const limit = 64 << 10
	body := start + strings.Repeat("x", limit-len(start)-2) + "\U00010000"
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-yaml")
		io.WriteString(w, body)
		if r.URL.Path == "/over" {
			io.WriteString(w, "x")
		}
	}))
	defer sink.Close()
	write(t, "job.dig", "+fetch: {http_call>: '${url}'}\n")
	invoke(t, "65537 > 65536", "job", "-p", "url="+sink.URL+"/over")
	invoke(t, "65536 > 65535", "job", "-p", "url="+sink.URL, "-Xconfig.http_call.max_response_content_size=65535")
	expectMissing(t, "trace")
	invoke(t, "", "job", "-p", "url="+sink.URL)
	expectFile(t, "trace", "ran\n")
}
