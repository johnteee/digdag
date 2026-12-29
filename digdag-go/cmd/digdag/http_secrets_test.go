package main

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// secretStore writes the local store and returns a clean project directory.
func secretStore(t *testing.T, secrets map[string]string) {
	t.Helper()
	dir := project(t)
	t.Chdir(dir)
	store := filepath.Join(dir, "home", "secrets")
	if err := os.MkdirAll(store, 0700); err != nil {
		t.Fatal(err)
	}
	for key, value := range secrets {
		write(t, filepath.Join(store, key), value)
	}
}

// HttpIT: the same workflow files and secrets, and the same bytes received.
func TestHTTPSecretFixtures(t *testing.T) {
	const query = "?foo=bar&plain_arg_name_1=secret_arg_value_1&secret_arg_name_2=secret_arg_value_2"
	secrets := make(map[string]string)
	for _, kind := range []string{"arg", "header", "content"} {
		for _, part := range []string{"value_1", "name_2", "value_2"} {
			secrets[kind+"_"+part] = "secret_" + kind + "_" + part
		}
	}
	array, object, form := acceptance(t, "http/array.json"), acceptance(t, "http/object.json"), acceptance(t, "http/flat_object.form")
	for _, tc := range []struct{ name, uri, body string }{
		{"http_query", "/" + query + " /" + query + " /" + query, ""},
		{"http_headers", "/", ""},
		{"http_content_scalar", "/", "hello foo_secret_content_value_1_bar"},
		{"http_content_array", "/", array},
		{"http_content_object", "/", object},
		{"http_content_flat_object", "/", form},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dig := acceptance(t, "http/"+tc.name+".dig")
			secretStore(t, secrets)
			write(t, "job.dig", dig)
			var uris []string
			var body []byte
			var header http.Header
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				uris, header = append(uris, r.RequestURI), r.Header
				body, _ = io.ReadAll(r.Body)
			}))
			defer sink.Close()
			invoke(t, "", "job", "-p", "test_uri="+sink.URL+"/")
			if got := strings.Join(uris, " "); got != tc.uri {
				t.Errorf("requested %s, want %s", got, tc.uri)
			}
			if tc.name == "http_headers" && (header.Get("plain_header_name_1") != "secret_header_value_1" || header.Get("secret_header_name_2") != "secret_header_value_2") {
				t.Errorf("wrong headers: %v", header)
			}
			var got, want any
			if json.Unmarshal([]byte(tc.body), &want) == nil {
				if err := json.Unmarshal(body, &got); err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("sent %s (%v), want %s", body, err, tc.body)
				}
			} else if string(body) != tc.body {
				t.Errorf("sent %q, want %q", body, tc.body)
			}
		})
	}
}

func basic(text string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(text)) }

// Each expected request is as observed from Java 0.10.6-SNAPSHOT.
func TestHTTPCredentials(t *testing.T) {
	login := map[string]string{"http.user": "USER", "http.password": "PASS"}
	for _, tc := range []struct {
		name    string
		secrets map[string]string
		task    string
		want    []string // METHOD URI AUTHORIZATION
	}{
		{"basic", login, "http>: ${url}/ok", []string{"GET /ok " + basic("USER:PASS")}},
		{"no password", map[string]string{"http.user": "USER"}, "http>: ${url}/ok", []string{"GET /ok " + basic("USER:")}},
		{"no user", map[string]string{"http.password": "PASS"}, "http>: ${url}/ok", []string{"GET /ok "}},
		{"latin1", map[string]string{"http.user": "\u00e9"}, "http>: ${url}/ok", []string{"GET /ok " + basic("\xe9:")}},
		{"basic below", login, "http>: ${url}/dir", []string{"GET /dir " + basic("USER:PASS"), "GET /dir/next " + basic("USER:PASS")}},
		{"basic elsewhere", login, "http>: ${url}/away", []string{"GET /away " + basic("USER:PASS"), "GET /ok "}},
		{"basic other server", login, "http>: ${url}/other", []string{"GET /other " + basic("USER:PASS"), "GET /other/next "}},
		{"parameter in header", nil, "http>: ${url}/ok\n  headers: [{Authorization: '${authorization}'}]", []string{"GET /ok Bearer P"}},
		{"token first", map[string]string{"http.authorization": "Bearer T", "http.user": "USER"}, "http>: ${url}/dir", []string{"GET /dir Bearer T", "GET /dir/next "}},
		{"own header", map[string]string{"token": "T"}, "http>: ${url}/dir\n  headers: [{authorization: 'Bearer ${secret:token}'}]", []string{"GET /dir Bearer T", "GET /dir/next "}},
		{"secret url", map[string]string{"http.uri": "URL/hook/x?k=v"}, "http>: ${url}/ok\n  query: {q: 1}", []string{"GET /hook/x?k=v&q=1 "}},
		{"only secret url", map[string]string{"http.uri": "URL/hook"}, "http>:\n  method: post", []string{"POST /hook "}},
		{"typed secret url", map[string]string{"http.uri": "URL/hook"}, "_type: http", []string{"GET /hook "}},
		{"mounts", map[string]string{"my.auth": "Bearer M", "my.q": "Q", "http.authorization": "Bearer WRONG"},
			"_secrets: {http: {authorization: my.auth}, a: my.q}\n  http>: '${url}/ok?a=${secret:a}'", []string{"GET /ok?a=Q Bearer M"}},
		{"mounted away", map[string]string{"http.authorization": "Bearer WRONG"}, "_secrets: {http: {authorization: gone}}\n  http>: ${url}/ok", []string{"GET /ok "}},
		{"http_call", map[string]string{"http.uri": "URL/hook", "http.user": "USER", "s": "S"}, "http_call>: '${url}/workflow?s=${secret:s}'", []string{"GET /workflow?s=S " + basic("USER:")}},
		{"http_call mount", map[string]string{"my.auth": "Bearer M"}, "_secrets: {http: {authorization: my.auth}}\n  http_call>: ${url}/workflow", []string{"GET /workflow Bearer M"}},
		{"inserted once", map[string]string{"a": "${secret:b}", "b": "WRONG"}, "http>: ${url}/ok\n  query: {q: '${secret:a}'}", []string{"GET /ok?q=%24%7Bsecret%3Ab%7D "}},
		{"mapping escapes", map[string]string{"a": "1&c=3"}, "http>: ${url}/ok\n  query: {q: '${secret:a}', '${secret:a}': 2}", []string{"GET /ok?q=1%26c%3D3&1%26c%3D3=2 "}},
		{"string splits", map[string]string{"a": "1&c=3"}, "http>: ${url}/ok\n  query: 'q=${secret:a}&d=4'", []string{"GET /ok?q=1&c=3&d=4 "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			record := func(r *http.Request) {
				got = append(got, r.Method+" "+r.RequestURI+" "+strings.Join(r.Header.Values("Authorization"), "|"))
			}
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { record(r) }))
			defer other.Close()
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				record(r)
				switch r.URL.Path {
				case "/dir":
					w.Header().Set("Location", "/dir/next")
					w.WriteHeader(302)
				case "/away":
					w.Header().Set("Location", "/ok")
					w.WriteHeader(307)
				case "/other":
					w.Header().Set("Location", other.URL+"/other/next")
					w.WriteHeader(302)
				case "/workflow":
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"+x":{"sh>":"touch called"}}`)
				}
			}))
			defer sink.Close()
			secrets := make(map[string]string)
			for key, value := range tc.secrets {
				secrets[key] = strings.Replace(value, "URL", sink.URL, 1)
			}
			secretStore(t, secrets)
			write(t, "job.dig", "+t:\n  "+tc.task+"\n")
			invoke(t, "", "job", "-p", "url="+sink.URL, "-p", "authorization=Bearer P")
			if !slices.Equal(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
			if tc.name == "http_call" {
				expectFile(t, "called", "")
			}
		})
	}
}

// No request leaves before every reference and credential is valid, and no
// message repeats a value.
func TestHTTPSecretsRejectedBeforeSending(t *testing.T) {
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("sent %s %s", r.Method, r.RequestURI)
	}))
	defer sink.Close()
	for _, tc := range []struct {
		name          string
		secrets       map[string]string
		task, message string
	}{
		{"missing", nil, "http>: ${url}\n  headers: [{X: '${secret:absent}'}]\n  _retry: 1", "Secret not found for key: 'absent'"},
		{"missing in body", nil, "http>: ${url}\n  method: POST\n  content: {a: [b, '${secret:absent}']}", "Secret not found for key: 'absent'"},
		{"missing scalar", nil, "http>: ${url}\n  method: POST\n  content: '${secret:absent}'\n  _retry: 1", "Secret not found for key: 'absent'"},
		{"missing JSON scalar", map[string]string{"s": "PRIVATE"}, "http_call>: ${url}\n  method: POST\n  content_format: json\n  content: '${secret:s} ${secret:absent}'", "Secret not found for key: 'absent'"},
		{"missing default", nil, "http>: ${url}\n  http: {content: '${secret:absent}'}", "Secret not found for key: 'absent'"},
		{"invalid scalar", nil, "http>: ${url}\n  content: \"PRIVATE\\0\"", "NUL byte"},
		{"no url", nil, "_type: http", "requires a URL or the secret http.uri"},
		{"header lines", map[string]string{"s": "PRIVATE\r\nX: y"}, "http>: ${url}\n  headers: [{X: '${secret:s}'}]", "line break"},
		{"header name", map[string]string{"s": "PRIVATE NAME"}, "http>: ${url}\n  headers: [{'${secret:s}': x}]", "invalid HTTP header name"},
		{"reserved header", map[string]string{"s": "host"}, "http>: ${url}\n  headers: [{'${secret:s}': x}]", "unsupported HTTP header"},
		{"token line", map[string]string{"http.authorization": "Bearer PRIVATE\n"}, "http>: ${url}", "'http.authorization' contains a line break"},
		{"url line", map[string]string{"http.uri": "http://127.0.0.1/PRIVATE\n"}, "http>: ${url}", "'http.uri' is not a valid URL"},
		{"url host", map[string]string{"http.uri": "http://PRIVATE.example/"}, "http>: ${url}", "numeric loopback address"},
		{"url login", map[string]string{"http.uri": "http://u:PRIVATE@127.0.0.1/"}, "http>: ${url}", "without credentials"},
		{"url space", map[string]string{"s": "PRIVATE VALUE"}, "http>: '${url}/?a=${secret:s}'", "invalid http> URL"},
		{"unencodable", map[string]string{"http.user": "\u3042PRIVATE"}, "http>: ${url}", "ISO-8859-1"},
		{"two credentials", map[string]string{"http.user": "PRIVATE"}, "http>: ${url}\n  headers: [{Authorization: Bearer PRIVATE}]", "conflicting credentials"},
		{"password parameter", nil, "http>: ${url}\n  http: {password: PRIVATE}", "http.password must be a secret"},
		{"other template", nil, "http>: ${url}\n  query: {q: \"${'$'}{other:PRIVATE}\"}", "only ${secret:KEY} is supported"},
		{"nul", nil, "http>: ${url}\n  query: {q: \"PRIVATE\\0\"}", "NUL byte"},
		{"content type", map[string]string{"s": "PRIVATE"}, "http>: ${url}\n  content: x\n  content_type: '${secret:s}'", "content_type"},
		{"illegal mount", nil, "_secrets: {http: 5}\n  http>: ${url}", "Illegal value in _secrets: 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secretStore(t, tc.secrets)
			write(t, "job.dig", "+t:\n  "+tc.task+"\n")
			out, stderr, err := streams(t, "", "run", "job", "-p", "url="+sink.URL)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("got %v, want %q", err, tc.message)
			}
			reported := err.Error() + out + stderr
			if strings.Contains(reported, "PRIVATE") {
				t.Fatalf("reported a secret: %v\n%s%s", err, out, stderr)
			}
			for _, value := range tc.secrets {
				if value != "" && strings.Contains(reported, value) {
					t.Fatalf("reported a secret: %v\n%s%s", err, out, stderr)
				}
			}
		})
	}
}

// Java hides only the URL, and only when the reference is in the URL. Its log
// and history contain every other value that a query or response repeats.
func TestHTTPSecretsStayOutOfHistory(t *testing.T) {
	const value = `PRIVATE a*b~c&d="é'"/<PRIVATE>`
	for _, tc := range []struct{ name, task, want string }{
		{"url", "http>: '${url}/hook/${secret:path}?x=${secret:path}'\n  headers: [{X: \"${'$'}{secret:value}\"}]", "GET http://*** - 400 Bad Request: *** *** ***"},
		{"query", "http>: ${url}\n  query: {q: '${secret:value}', '${secret:value}': 1}", "?*** - 400 Bad Request: /?*** ***"},
		{"query string", "http>: ${url}\n  query: 'q=${secret:value}&r=2'", "?*** - 400 Bad Request: /?*** ***"},
		{"query string name", "http>: ${url}/name\n  query: '${secret:qname}=1'", "400 Bad Request: ***"},
		{"decoded query", "http>: ${url}/decoded\n  query: 'q=${secret:encoded}'", "400 Bad Request: ***"},
		{"UTF-16 echo", "http>: ${url}/utf16\n  headers: [{X: '${secret:path}'}]", "400 Bad Request: echo ***"},
		{"UTF-32 echo", "http>: ${url}/utf32\n  headers: [{X: '${secret:path}'}]", "400 Bad Request: echo ***"},
		{"Windows-1252 echo", "http>: ${url}/cp1252\n  query: {q: '${secret:price}'}", "400 Bad Request: price ***"},
		{"Big5 echo", "http>: ${url}/big5\n  query: {q: '${secret:city}'}", "400 Bad Request: city ***"},
		{"SJIS echo", "http>: ${url}/sjis\n  query: {q: '${secret:tokyo}'}", "400 Bad Request: city ***"},
		{"EUC-JP echo", "http>: ${url}/eucjp\n  query: {q: '${secret:tokyo}'}", "400 Bad Request: city ***"},
		{"content", "http>: ${url}\n  method: POST\n  content: {k: '${secret:value}'}", ` - 400 Bad Request: / ***  {"k":"***"}`},
		{"JSON escapes", "http>: ${url}/json\n  method: POST\n  content: {k: '${secret:control}'}", `400 Bad Request: {"k":"***"} {"k":"***"}`},
		{"form", "http>: ${url}\n  method: POST\n  content: {'${secret:value}': '${secret:value}'}\n  content_format: form", " - 400 Bad Request: / ***  ***=***"},
		{"redirect", "http>: ${url}/redirect\n  query: 'q=${secret:value}'", "/redirect?*** - 400 Bad Request: moved"},
		{"parameter token", "http>: ${url}\n  headers: [{Authorization: 'Bearer ${token}'}]\n  _export: {token: '${secret:path}'}", " - 400 Bad Request: / ***"},
		{"refused", "http>: 'http://127.0.0.1:1/${secret:path}'\n  retry: false", "dial tcp ***: connect"},
		// The user name is a prefix of the token and is read before it.
		{"longest first", "_secrets: {http: {user: token.start, password: token}}\n  http>: ${url}\n  headers: [{X: '${secret:token}'}]", " - 400 Bad Request: / *** *** \n"},
		{"html", "http>: ${url}/html\n  headers: [{X: '${secret:quotes}'}]", ` - 400 Bad Request: "***" "***" "***"`},
		{"definition", "http_call>: ${url}/definition", `unsupported key "***"`},
		{"definition type", "http_call>: ${url}/type", "Unsupported Content-Type (expected application/json or application/x-yaml): text/***"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/redirect":
					// Reordered and escaped again: no longer the query as sent.
					w.Header().Set("Location", "/copy?"+r.URL.Query().Encode())
					w.WriteHeader(302)
					return
				case "/definition":
					w.Header().Set("Content-Type", "application/x-yaml")
					fmt.Fprintf(w, "%s: 1\n", r.Header.Get("Authorization"))
					return
				case "/html":
					x := html.EscapeString(r.Header.Get("X")) // &#34; and &#39;
					named := strings.ReplaceAll(x, "&#34;", "&quot;")
					w.WriteHeader(400)
					fmt.Fprintf(w, `"%s" "%s" "%s"`, x, named, strings.ReplaceAll(named, "&#39;", "&#x27;"))
					return
				case "/type":
					w.Header().Set("Content-Type", "text/"+strings.TrimPrefix(r.Header.Get("Authorization"), "Basic "))
					return
				case "/copy":
					w.WriteHeader(400)
					io.WriteString(w, "moved")
					return
				case "/sjis", "/eucjp":
					charset, city := "SJIS", "\x93\x8c\x8b\x9e"
					if r.URL.Path == "/eucjp" {
						charset, city = "EUC-JP", "\xc5\xec\xb5\xfe"
					}
					w.Header().Set("Content-Type", "text/plain; charset="+charset)
					w.WriteHeader(400)
					io.WriteString(w, "city "+strings.ReplaceAll(r.URL.Query().Get("q"), "東京", city))
					return
				case "/big5":
					w.Header().Set("Content-Type", "text/plain; charset=Big5")
					w.WriteHeader(400)
					io.WriteString(w, "city "+strings.ReplaceAll(r.URL.Query().Get("q"), "台北", "\xa5\x78\xa5\x5f"))
					return
				case "/cp1252":
					w.Header().Set("Content-Type", "text/plain; charset=cp1252")
					w.WriteHeader(400)
					io.WriteString(w, "price "+strings.ReplaceAll(r.URL.Query().Get("q"), "€", "\x80"))
					return
				case "/utf16", "/utf32":
					width := 2
					if r.URL.Path == "/utf32" {
						width = 4
					}
					w.Header().Set("Content-Type", fmt.Sprintf("text/plain; charset=UTF-%dBE", width*8))
					w.WriteHeader(400)
					for _, b := range []byte("echo " + r.Header.Get("X")) {
						w.Write([]byte{0, 0, 0, b}[4-width:])
					}
					return
				case "/json":
					body, _ := io.ReadAll(r.Body)
					w.WriteHeader(400)
					fmt.Fprintf(w, `%s {"k":"PRIVATE\u001f\u2028end"}`, body)
					return
				case "/decoded":
					// A server may repeat the query after decoding it.
					w.WriteHeader(400)
					io.WriteString(w, r.URL.Query().Get("q"))
					return
				case "/name":
					// A server may repeat only the first query name, not RawQuery.
					name, _, _ := strings.Cut(r.URL.RawQuery, "=")
					w.WriteHeader(400)
					io.WriteString(w, name)
					return
				}
				body, _ := io.ReadAll(r.Body)
				w.WriteHeader(400)
				fmt.Fprintf(w, "%s %s %s %s\n", r.RequestURI, r.Header.Get("Authorization"), r.Header.Get("X"), body)
			}))
			defer sink.Close()
			secrets := map[string]string{"value": value, "encoded": "PRIVATE%20VALUE", "path": "PRIVATE_PATH", "http.password": "PRIVATE_PASSWORD",
				"control": "PRIVATE\x1f\u2028end", "price": "PRIVATE€42", "city": "PRIVATE台北", "tokyo": "PRIVATE東京",
				"quotes": `PRIVATE "a" & 'b'`, "token.start": "PRIVATE_", "token": "PRIVATE_LONGTAIL", "qname": `PRIVATE!"x`}
			if tc.name != "parameter token" {
				secrets["http.user"] = "PRIVATE_USER"
			}
			secretStore(t, secrets)
			write(t, "job.dig", "+t:\n  "+strings.ReplaceAll(tc.task, "${url}", sink.URL)+"\n  _error: {sh>: 'echo \"$error\" > handled'}\n")
			out, stderr, err := streams(t, "", "run", "job", "-E", "-O", "logs", "-o", "state", "-t", "2016-01-01")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			all := tree(t, "state")
			all["error"], all["stdout"], all["stderr"] = err.Error(), out, stderr
			for path := range tree(t, "logs") {
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				z, err := gzip.NewReader(f)
				if err != nil {
					t.Fatal(err)
				}
				data, _ := io.ReadAll(z)
				f.Close()
				all[path] = string(data)
			}
			handled, err := os.ReadFile("handled")
			if err != nil {
				t.Fatal(err)
			}
			all["handled"] = string(handled)
			login := strings.TrimPrefix(basic("PRIVATE_USER:PRIVATE_PASSWORD"), "Basic ")
			for path, text := range all {
				if strings.Contains(text, "PRIVATE") || strings.Contains(text, "LONGTAIL") || strings.Contains(text, "PRIVATE VALUE") || strings.Contains(text, "PRIVATE+VALUE") || strings.Contains(text, login) {
					t.Errorf("%s contains a secret:\n%s", path, text)
				}
			}
			if len(all) < 6 {
				t.Fatalf("missing logs or state: %d files", len(all))
			}
		})
	}
}

// A preview neither reads a secret nor sends a request, and accepts a task
// whose URL comes from the secret http.uri.
func TestHTTPSecretsPreview(t *testing.T) {
	secretStore(t, map[string]string{"s": "PRIVATE", "http.uri": "http://127.0.0.1:1/PRIVATE"})
	write(t, "job.dig", "+a: {_type: http}\n+b: {http>: null}\n+c: {http>: 'http://127.0.0.1:1/${secret:s}', query: {q: '${secret:absent}'}}\n+d: {http_call>: 'http://127.0.0.1:1/${secret:s}'}\n")
	out := localOutput(t, "run", "job", "-dE", "--no-save", "-t", "2016-01-01")
	if strings.Contains(out, "PRIVATE") || !strings.Contains(out, "http>: http://127.0.0.1:1/${secret:s}") {
		t.Fatal(out)
	}
	localOutput(t, "check", "job")
}
