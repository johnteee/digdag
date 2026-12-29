package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf16"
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
	var surrogate strings.Builder
	if err := binary.Write(&surrogate, binary.BigEndian, append([]rune(work+"# "), 0xdc00)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind, body, message string
	}{
		{"missing", "", work, "Content-Type must be set"},
		{"plain", "text/plain", work, "Unsupported Content-Type"},
		{"charset", yaml + "; charset=unknown", work, "unsupported HTTP response charset"},
		{"invalid-code-page", yaml + "; charset=windows1252", work, "unsupported HTTP response charset"},
		{"invalid-sjis", yaml + "; charset=shiftjis", work, "unsupported HTTP response charset"},
		{"invalid-euc", yaml + "; charset=EUC-JP-Open", work, "unsupported HTTP response charset"},
		// The closing quote is the third byte of a malformed EUC-JP unit.
		{"euc-json-quote", json + "; charset=EUC-JP", `{"+work":{"sh>":"touch wrong #` + "\x8f\xa1" + `"}}`, "Failed to parse response as JSON"},
		{"utf32-surrogate", yaml + "; charset=UTF-32", surrogate.String(), "invalid surrogate"},
		{"kelvin-sign", json + `; profile="charset=KOI8-U;v=1"`, `{"+work":{"sh>":"touch wrong"}}`, "unsupported HTTP response charset"},
		{"dotted-i", yaml + `; profile="ChArSeT=WİNDOWS-1252;v=1"; charset=UTF-8`, work, "unsupported HTTP response charset"},
		{"unicode-type", "applİcation/json", `{"+work":{"sh>":"touch wrong"}}`, "Unsupported Content-Type"},
		{"non-breaking-space", yaml + "\u00a0; charset=UTF-8", work, "Unsupported Content-Type"},
		{"invalid-mime-parameter", yaml + "; charset=ISO_8859-2:1987", work, "Unsupported Content-Type"},
		{"empty-charset", json + `; profile="charset= ;v=1"`, `{"+work":{"sh>":"touch wrong"}}`, "unsupported HTTP response charset"},
		{"empty-first-charset", yaml + `; profile="CHARSET=;v=1"; charset=UTF-8`, work, "unsupported HTTP response charset"},
		{"final-charset-space", yaml + "; charset= UTF-8", work, "unsupported HTTP response charset"},
		{"conflicting-charsets", yaml + "; charset=UTF-8 ; charset=US-ASCII", work, "Unsupported Content-Type"},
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

func TestHTTPCallCharsetPrecedence(t *testing.T) {
	t.Chdir(project(t))
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := "application/json"
		if r.URL.Path == "/first" {
			kind += "; charset=UTF-8"
		}
		w.Header().Set("Content-Type", kind+`; profile="charset= ;v=1"`)
		io.WriteString(w, `{"+work":{"sh>":"echo café >> trace"}}`)
	}))
	defer sink.Close()
	write(t, "job.dig", `_export:
  http: {content_type_override: application/json}
+override: {http_call>: '${url}'}
+first: {http_call>: '${url}/first', content_type_override: null}
+reset: {http_call>: '${url}', content_type_override: ''}
+after: {sh>: touch after}
`)
	invoke(t, "unsupported HTTP response charset", "job", "-p", "url="+sink.URL)
	expectFile(t, "trace", "café\ncafé\n")
	expectMissing(t, "after")
}

func TestHTTPCallASCIICharsetMatching(t *testing.T) {
	t.Chdir(project(t))
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := "APPLICATION/JSON \t" + `; profile="İK"; ChArSeT=kOi8-U`
		if r.URL.Path == "/override" {
			kind = `application/json; profile="charset=KOI8-U;v=1"`
		}
		w.Header().Set("Content-Type", kind)
		io.WriteString(w, "{\"+work\":{\"sh>\":\"echo \xa4 >> trace\"}}")
	}))
	defer sink.Close()
	write(t, "job.dig", `+header: {http_call>: '${url}'}
+override:
  http_call>: ${url}/override
  content_type_override: application/json; charset=Latin9
`)
	invoke(t, "", "job", "-p", "url="+sink.URL)
	expectFile(t, "trace", "є\n€\n")
}

func TestHTTPCallMediaTypeOverride(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.Header().Set("Content-Type", "application/json ; charset= ISO-8859-1 \t; version=1")
		io.WriteString(w, "{\"+child\":{\"sh>\":\"echo caf\xe9 >> trace\"}}")
	}))
	defer sink.Close()

	for _, override := range []string{"application/json ", " application/x-yaml", "application/json ; charset=utf-8"} {
		write(t, "bad.dig", fmt.Sprintf(`_export:
  http: {content_type_override: %q}
+fetch: {http_call>: '${url}', _retry: 1}
+after: {sh>: touch after}
`, override))
		invoke(t, "Unsupported Content-Type", "bad", "--rerun", "-p", "url="+sink.URL)
	}
	if count.Load() != 6 {
		t.Fatalf("expected two fetches per rejected override, got %d", count.Load())
	}
	expectMissing(t, "trace")
	expectMissing(t, "after")

	// Empty and null overrides restore the response type and encoding.
	write(t, "job.dig", `_export:
  http: {content_type_override: 'application/json '}
+empty: {http_call>: '${url}', content_type_override: ''}
+reset: {http_call>: '${url}', content_type_override: null}
+explicit: {http_call>: '${url}', content_type_override: 'application/json; charset=ISO-8859-1'}
`)
	invoke(t, "", "job", "-p", "url="+sink.URL)
	expectFile(t, "trace", "café\ncafé\ncafé\n")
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

func TestHTTPSingleByteResponseLimits(t *testing.T) {
	t.Chdir(project(t))
	const definition = "+child:\n  sh>: echo \xa4 >> trace\n"
	var reads atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/text" {
			reads.Add(1)
			w.Header().Set("Content-Type", "text/plain; charset=Windows-1252")
			io.WriteString(w, "\x93\x80\x94")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		io.WriteString(w, definition)
	}))
	defer sink.Close()
	write(t, "job.dig", `+read:
  http>: ${url}/text
  store_content: true
+fetch:
  http_call>: ${url}/workflow
  content_type_override: application/x-yaml; charset=Latin9
+after:
  sh>: echo '${http.last_content}' >> trace
`)
	limit := "-Xconfig.http_call.max_response_content_size="
	invoke(t, "Response content too large", "job", "-p", "url="+sink.URL,
		"-Xconfig.http.max_stored_response_content_size=3", limit+fmt.Sprint(len(definition)-1))
	expectMissing(t, "trace")
	invoke(t, "", "job", "-p", "url="+sink.URL, limit+fmt.Sprint(len(definition)))
	expectFile(t, "trace", "€\n“€”\n")
	if reads.Load() != 1 {
		t.Fatal("did not reuse the decoded response")
	}
}

func TestHTTPEUCJPResponseLimits(t *testing.T) {
	t.Chdir(project(t))
	const prefix = "+child:\n  sh>: echo "
	const suffix = " >> trace\n"
	const units = len(prefix) + 2 + len(suffix)
	var reads atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/text" {
			reads.Add(1)
			w.Header().Set("Content-Type", "text/plain; charset=EUC_JP_Solaris")
			io.WriteString(w, "\x8f\xb0\xa1\x8f\xf4\xfe")
			return
		}
		w.Header().Set("Content-Type", "application/x-yaml; charset=EUC-JP-LINUX")
		io.WriteString(w, prefix+"\x8f\xb0\xa1\x8e\xc3"+suffix)
	}))
	defer sink.Close()
	write(t, "job.dig", `+read:
  http>: ${url}/text
  store_content: true
+fetch:
  http_call>: ${url}/child
  content_type_override: application/x-yaml; charset=EUC-JP
+after:
  sh>: echo '${http.last_content}' >> trace
`)
	limit := "-Xconfig.http_call.max_response_content_size="
	invoke(t, "Response content too large", "job", "-p", "url="+sink.URL,
		"-Xconfig.http.max_stored_response_content_size=2", limit+fmt.Sprint(units-1))
	expectMissing(t, "trace")
	invoke(t, "", "job", "-p", "url="+sink.URL, limit+fmt.Sprint(units))
	expectFile(t, "trace", "丂ﾃ\n丂黑\n")
	if reads.Load() != 1 {
		t.Fatal("did not reuse the decoded response")
	}
}

func TestHTTPJapaneseResponseLimits(t *testing.T) {
	t.Chdir(project(t))
	// Both pairs end in 5C. They must be decoded before parsing JSON.
	const definition = `{"+child":{"sh>":"echo ` + "\x95\\\x83\\" + ` >> trace"}}`
	var reads atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/child" {
			w.Header().Set("Content-Type", "text/plain; charset=US-ASCII")
			io.WriteString(w, definition)
			return
		}
		reads.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset="+r.URL.Path[1:])
		io.WriteString(w, "\x88\xb1\x81\x60")
	}))
	defer sink.Close()
	write(t, "job.dig", `+windows:
  http>: ${url}/MS932
  store_content: true
+first:
  sh>: echo '${http.last_content}' >> trace
+ibm:
  http>: ${url}/CP932
  store_content: true
+fetch:
  http_call>: ${url}/child
  content_type_override: application/json; charset=Shift_JIS
+after:
  sh>: echo '${http.last_content}' >> trace
`)
	limit := "-Xconfig.http_call.max_response_content_size="
	invoke(t, "Response content too large", "job", "-p", "url="+sink.URL,
		"-Xconfig.http.max_stored_response_content_size=2", limit+fmt.Sprint(len(definition)-3))
	expectFile(t, "trace", "鯵～\n")
	invoke(t, "", "job", "-p", "url="+sink.URL, limit+fmt.Sprint(len(definition)-2))
	expectFile(t, "trace", "鯵～\n表ソ\n鰺〜\n")
	if reads.Load() != 2 {
		t.Fatal("did not reuse the decoded responses")
	}
}

func TestHTTPBig5ResponseLimits(t *testing.T) {
	t.Chdir(project(t))
	// Both Chinese characters have a backslash as their second byte.
	// Decode before parsing JSON and count characters, not wire bytes.
	const definition = `{"+child":{"sh>":"echo ` + "\xb3\\\xa5\\" + ` >> trace"}}`
	var reads atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/text" {
			reads.Add(1)
			w.Header().Set("Content-Type", "text/plain; charset=ms950")
			io.WriteString(w, "\xa3\xe1")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=US-ASCII")
		io.WriteString(w, definition)
	}))
	defer sink.Close()
	write(t, "job.dig", `+read:
  http>: ${url}/text
  store_content: true
+fetch:
  http_call>: ${url}/workflow
  content_type_override: application/json; charset=csBig5
+after:
  sh>: echo '${http.last_content}' >> trace
`)
	limit := "-Xconfig.http_call.max_response_content_size="
	invoke(t, "Response content too large", "job", "-p", "url="+sink.URL,
		"-Xconfig.http.max_stored_response_content_size=1", limit+fmt.Sprint(len(definition)-3))
	expectMissing(t, "trace")
	invoke(t, "", "job", "-p", "url="+sink.URL, limit+fmt.Sprint(len(definition)-2))
	expectFile(t, "trace", "許功\n€\n")
	if reads.Load() != 1 {
		t.Fatal("did not reuse the decoded response")
	}
}

func TestHTTPUTF16ResponseLimits(t *testing.T) {
	t.Chdir(project(t))
	const definition = "+child:\n  sh>: echo 台\U00010000 >> trace\n"
	units := utf16.Encode([]rune(definition))
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/text" {
			w.Header().Set("Content-Type", "text/plain; charset=UTF-16")
			io.WriteString(w, "\xff\xfea\x00\xf0\x53\x00\xd8\x00\xdc\xe9\x00")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if err := binary.Write(w, binary.LittleEndian, units); err != nil {
			t.Error(err)
		}
	}))
	defer sink.Close()
	write(t, "job.dig", `+read:
  http>: ${url}/text
  store_content: true
+fetch:
  http_call>: ${url}/workflow
  content_type_override: application/x-yaml; charset=UTF-16LE
+after:
  sh>: echo '${http.last_content}' >> trace
`)
	invoke(t, "5 > 4", "job", "-p", "url="+sink.URL, "-Xconfig.http.max_stored_response_content_size=4")
	expectMissing(t, "trace")
	invoke(t, "Response content too large", "job", "-p", "url="+sink.URL, "-Xconfig.http.max_stored_response_content_size=5",
		fmt.Sprintf("-Xconfig.http_call.max_response_content_size=%d", len(units)-1))
	expectMissing(t, "trace")
	invoke(t, "", "job", "-p", "url="+sink.URL, fmt.Sprintf("-Xconfig.http_call.max_response_content_size=%d", len(units)))
	expectFile(t, "trace", "台\U00010000\na台\U00010000é\n")
}

func TestHTTPUTF32ResponseLimits(t *testing.T) {
	t.Chdir(project(t))
	const definition = `{"+child":{"sh>":"echo 台𐀀 >> trace"}}`
	limit := len(utf16.Encode([]rune(definition)))
	var reads atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/text" {
			reads.Add(1)
			w.Header().Set("Content-Type", "text/plain; charset=UTF-32")
			io.WriteString(w, "\xff\xfe\x00\x00a\x00\x00\x00\x00\x00\x01\x00")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=US-ASCII")
		if err := binary.Write(w, binary.BigEndian, []rune("\ufeff"+definition)); err != nil {
			t.Error(err)
		}
	}))
	defer sink.Close()
	write(t, "job.dig", `+read:
  http>: ${url}/text
  store_content: true
+fetch:
  http_call>: ${url}/workflow
  content_type_override: application/json; charset=UTF-32BE
+after:
  sh>: echo '${http.last_content}' >> trace
`)
	invoke(t, "3 > 2", "job", "-p", "url="+sink.URL, "-Xconfig.http.max_stored_response_content_size=2")
	expectMissing(t, "trace")
	invoke(t, "Response content too large", "job", "-p", "url="+sink.URL, "-Xconfig.http.max_stored_response_content_size=3",
		fmt.Sprintf("-Xconfig.http_call.max_response_content_size=%d", limit-1))
	expectMissing(t, "trace")
	invoke(t, "", "job", "-p", "url="+sink.URL, fmt.Sprintf("-Xconfig.http_call.max_response_content_size=%d", limit))
	expectFile(t, "trace", "台𐀀\na𐀀\n")
	if reads.Load() != 2 {
		t.Fatal("did not reuse the decoded response")
	}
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
