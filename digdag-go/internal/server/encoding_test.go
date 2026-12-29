package server

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// The three HttpContentEncodingIT scenarios plus missing, repeated and
// weighted alternatives, empty responses, and bodyless HEAD.
func TestResponseContentEncoding(t *testing.T) {
	f := startFixture(t)
	plain := f.request("version", nil).Body.Bytes()
	for _, tc := range []struct {
		accept, want string
	}{
		{"deflate", "deflate"}, {"deflate,gzip", "gzip"}, {"gzip", "gzip"},
		{"br", ""}, {"*", "identity"}, {"identity", "identity"},
		{"gzip;q=0", ""}, {"gzip;q=0.2, deflate;q=0.7", "deflate"},
		{"gzip;q=0.8, identity", "identity"}, {"gzip, *;q=0", "gzip"},
		{"deflate\ngzip", "gzip"},
	} {
		r := httptest.NewRequest("GET", "http://127.0.0.1/api/version", nil)
		r.Header["Accept-Encoding"] = strings.Split(tc.accept, "\n")
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != 200 || w.Header().Get("Content-Encoding") != tc.want {
			t.Fatalf("%q: %d %v", tc.accept, w.Code, w.Header())
		}
		var body io.Reader = w.Body
		switch tc.want {
		case "gzip":
			z, err := gzip.NewReader(body)
			if err != nil {
				t.Fatal(err)
			}
			defer z.Close()
			body = z
		case "deflate":
			z := flate.NewReader(body)
			defer z.Close()
			body = z
		}
		if data, err := io.ReadAll(body); err != nil || !bytes.Equal(data, plain) {
			t.Fatalf("%q: version %q: %v", tc.accept, data, err)
		}
	}
	for _, tc := range []struct {
		method, path, accept, want string
		status                     int
	}{
		{"GET", "version", "*;q=0", "", 406},
		{"GET", "unknown", "gzip", "", 404},
		{"POST", "version", "gzip", "", 405},
		{"HEAD", "version", "gzip", "gzip", 200},
	} {
		r := httptest.NewRequest(tc.method, "http://127.0.0.1/api/"+tc.path, nil)
		r.Header.Set("Accept-Encoding", tc.accept)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != tc.status || w.Body.Len() != 0 || w.Header().Get("Content-Encoding") != tc.want {
			t.Fatalf("%+v: %d %v body %q", tc, w.Code, w.Header(), w.Body)
		}
	}
}

func codedBody(t *testing.T, coding string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var z io.WriteCloser
	if coding == "deflate" {
		z, _ = flate.NewWriter(&buf, flate.DefaultCompression)
	} else {
		z = gzip.NewWriter(&buf)
	}
	if _, err := z.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRequestContentEncoding(t *testing.T) {
	f := startFixture(t)
	post := func(id, encoding string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "http://127.0.0.1/api/schedules/"+id+"/backfill", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Content-Encoding", encoding)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		return w
	}
	const dummy = `{"fromTime":"1987-01-01T00:00:00+00:00","dryRun":true,"attemptName":""}`
	for _, encoding := range []string{"gzip", "deflate"} {
		w := post("99999", encoding, codedBody(t, encoding, []byte(dummy)))
		if got := decode[apiError](t, w, 404); !strings.Contains(got.Message, "schedule id=99999") || w.Header().Get("Content-Encoding") != "" {
			t.Fatalf("%s: %s %v", encoding, w.Body, w.Header())
		}
	}
	decode[apiError](t, post("99999", "gzip", codedBody(t, "gzip", []byte(strings.Replace(dummy, `""`, "null", 1)))), 400)
	f.push(t, "demo", "one&schedule_from=2291-02-06T00:00:00Z", "schedule: {daily>: '10:00:00'}\n+run: {echo>: hello}\n")
	decode[apiError](t, post("1", "gzip", codedBody(t, "gzip", []byte(dummy))), 400)
	const valid = `{"fromTime":"2016-01-01T00:00:00Z","count":1,"dryRun":false,"attemptName":"jan"}`
	gz := codedBody(t, "gzip", []byte(valid))
	badCRC := bytes.Clone(gz)
	badCRC[len(badCRC)-8] ^= 1
	for _, data := range [][]byte{[]byte(valid), badCRC, gz[:len(gz)-1], append(bytes.Clone(gz), 'x'), codedBody(t, "gzip", []byte(valid+strings.Repeat(" ", archiveLimit)))} {
		decode[apiError](t, post("1", "gzip", data), 400)
	}
	decode[apiError](t, post("1", "deflate", append(codedBody(t, "deflate", []byte(valid)), 'x')), 400)
	decode[apiError](t, post("1", "br", []byte(valid)), 415)
	decode[apiError](t, post("1", "gzip, deflate", gz), 415)
	if rows := f.attempts(t); len(rows) != 0 {
		t.Fatalf("invalid body created attempts: %+v", rows)
	}
	result := decode[backfillResult](t, post("1", "gzip", gz), 200)
	if len(result.Attempts) != 1 || result.Attempts[0].SessionTime != "2016-01-01T00:00:00+00:00" {
		t.Fatal(result)
	}
	f.finished(t, result.Attempts[0], true)
}

func TestEncodedBodylessActions(t *testing.T) {
	f := startFixture(t)
	f.s.settings.DisableExecutor = true
	f.push(t, "demo", "one&schedule_from=2291-02-06T00:00:00Z", "schedule: {daily>: '10:00:00'}\n+run: {echo>: hello}\n")
	decode[secretInfo](t, f.request("projects/1/secrets/key", []byte(`{"value":"kept"}`)), 200)
	decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	action := func(method, path, coding string, data []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1/api/"+path, bytes.NewReader(data))
		r.Header.Set("Content-Encoding", coding)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		return w
	}
	const disable = "schedules/1/disable"
	gz := codedBody(t, "gzip", []byte("{}"))
	decode[apiError](t, action("POST", disable, "deflate", []byte("invalid deflate")), 400)
	decode[apiError](t, action("POST", "attempts/1/kill", "gzip", gz[:len(gz)-3]), 400)
	decode[apiError](t, action("DELETE", "projects/1/secrets/key", "gzip", append(bytes.Clone(gz), 'x')), 400)
	decode[apiError](t, action("DELETE", "projects/1", "gzip", codedBody(t, "gzip", make([]byte, archiveLimit+1))), 400)
	if f.schedule(t).DisabledAt != nil || f.attempts(t)[0].CancelRequested {
		t.Fatal("bad compressed body changed schedule or attempt")
	}
	if keys := f.secretKeys(t, "1"); len(keys) != 1 || keys[0] != "key" {
		t.Fatalf("lost secret: %v", keys)
	}
	if decode[scheduleSummary](t, action("POST", disable, "gzip", gz), 200).DisabledAt == nil {
		t.Fatal("valid compressed action did not disable schedule")
	}
}

func TestEncodedUploadLimits(t *testing.T) {
	f := startFixture(t)
	f.push(t, "source", "one", "+run: {echo>: hello}\n")
	archive := f.request("projects/1/archive", nil).Body.Bytes()
	f.s.settings.MaxArchiveSize = 4096
	upload := func(data []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest("PUT", "http://127.0.0.1/api/projects?project=demo&revision=one", bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/gzip")
		r.Header.Set("Content-Encoding", "gzip")
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		return w
	}
	// A large optional gzip field exceeds the wire limit even though
	// the decoded archive and its contents would both fit.
	var padded bytes.Buffer
	z := gzip.NewWriter(&padded)
	z.Extra = make([]byte, 4096)
	if _, err := z.Write(archive); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	decode[apiError](t, upload(padded.Bytes()), 400)
	decode[apiError](t, upload(codedBody(t, "gzip", bytes.Repeat([]byte{'x'}, 4097))), 400)
	p := decode[projectInfo](t, upload(codedBody(t, "gzip", archive)), 200)
	if got := f.request("projects/"+string(p.ID)+"/archive", nil); got.Code != 200 || !bytes.Equal(got.Body.Bytes(), archive) {
		t.Fatalf("archive changed after HTTP decoding: HTTP %d", got.Code)
	}
}

func TestEncodedAPIClient(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "one", "+run: {echo>: hello}\n")
	archive := f.request("projects/1/archive", nil).Body.Bytes()
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	for _, encoding := range []string{"", "gzip", "deflate"} {
		c := client{base: srv.URL, headers: map[string]string{"Accept-Encoding": encoding}}
		var version struct{ Version string }
		if err := c.get("version", &version); err != nil || version.Version == "" {
			t.Fatalf("%q: version %q: %v", encoding, version.Version, err)
		}
		if err := c.get("projects/99999", &json.RawMessage{}); err == nil || !strings.Contains(err.Error(), "project id=99999") {
			t.Fatalf("%q: error %v", encoding, err)
		}
		var got bytes.Buffer
		err := c.get("projects/1/archive", func(r io.Reader) error {
			_, err := got.ReadFrom(r)
			return err
		})
		if err != nil || !bytes.Equal(got.Bytes(), archive) {
			t.Fatalf("%q: archive changed: %v", encoding, err)
		}
	}
}
