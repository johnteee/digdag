package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

func TestGCSWaitTarget(t *testing.T) {
	for _, tc := range []struct{ params, bucket, object string }{
		{`{"_command":"gs://my_bucket/dir//part%2F+?#"}`, "my_bucket", "dir//part%2F+?#"},
		{`{"_command":"my_bucket//objects/台北"}`, "my_bucket", "/objects/台北"},
		{`{"_command":null,"bucket":"my_bucket","object":"dir/part"}`, "my_bucket", "dir/part"},
		{`{"gcs":{"bucket":"my_bucket","object":true},"object":0}`, "my_bucket", "0"},
		{`{"gcs":{"object":"other"},"object":null,"_command":"my_bucket/file"}`, "my_bucket", "file"},
		{`{"gcs":null,"_command":"my_bucket/file"}`, "my_bucket", "file"},
	} {
		var params config.Object
		if err := json.Unmarshal([]byte(tc.params), &params); err != nil {
			t.Fatal(err)
		}
		bucket, object, err := gcsWaitTarget(&params)
		if err != nil || bucket != tc.bucket || object != tc.object {
			t.Errorf("%s: bucket=%q object=%q error=%v", tc.params, bucket, object, err)
		}
	}
	for _, input := range []string{
		`{"_command":"my_bucket/file","gcs":{"bucket":""}}`,
		`{"_command":"my_bucket/file","object":false}`,
		`{"_command":"","bucket":"my_bucket","object":"file"}`,
		`{"bucket":"my_bucket"}`, `{"object":"file"}`, `{"gcs":[]}`,
		`{"bucket":"my_bucket","object":[1]}`, `{"bucket":"bad/name","object":"file"}`,
		`{"_command":"gs:///file"}`, `{"_command":"gs://my_bucket/"}`, `{"_command":"https://example.invalid/file"}`,
		`{"_command":"my_bucket/dir/../file"}`, `{"_command":"my_bucket/file\n"}`,
		`{"_command":"my_bucket/file","timeout":"10s"}`,
		`{"_command":"my_bucket/file","gcs":{"continue_on_timeout":false}}`,
		`{"_command":"my_bucket/file","endpoint":"https://sentinel.invalid"}`,
		`{"_command":"my_bucket/file","gcs":{"credential":"sentinel"}}`,
	} {
		var params config.Object
		if err := json.Unmarshal([]byte(input), &params); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gcsWaitTarget(&params); err == nil || strings.Contains(err.Error(), "sentinel") {
			t.Errorf("%s: expected a sanitized rejection, got %v", input, err)
		}
	}
}

func TestGCSWaitProjectCredential(t *testing.T) {
	cipher, err := secretCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	secrets := make(map[string][]byte)
	s := &server{secrets: cipher, projects: []*project{{secrets: secrets}}}
	s.settings.GCSWait = "https://127.0.0.1:1"
	params := &config.Object{}
	params.Set("_command", "fixture/file")
	poll := run.PollState{Retry: 1, WaitStart: 1, Interval: 5}
	for _, tc := range []struct{ credential, want string }{
		{"", "requires the gcp.credential"},
		{`{"type":"service_account","private_key":"sentinel"}`, "invalid gcp.credential"},
		{"", "requires the gcp.credential"},
	} {
		if tc.credential == "" {
			delete(secrets, "gcp.credential")
		} else {
			secrets["gcp.credential"] = cipher.Seal(nil, nil, []byte(tc.credential), []byte("1:gcp.credential"))
		}
		store, next, err := s.gcsMetadata(t.Context(), "1", params, poll)
		if store != nil || next != nil || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "sentinel") {
			t.Fatalf("credential failure: store=%v poll=%v error=%v", store, next, err)
		}
	}
}

func TestGCSWaitPollIntervals(t *testing.T) {
	state := run.PollState{WaitStart: 1234}
	for _, tc := range []struct{ code, delay, retry, transient int }{
		{408, 1, 0, 1}, {429, 2, 0, 2}, {503, 4, 0, 3}, {500, 8, 0, 4}, {502, 16, 0, 5}, {503, 30, 0, 6},
		{404, 5, 1, 0}, {503, 1, 1, 1}, {404, 5, 2, 0}, {404, 5, 3, 0}, {404, 8, 4, 0},
		{404, 16, 5, 0}, {404, 30, 6, 0}, {404, 30, 7, 0},
	} {
		store, next, err := gcsWaitResponse(&http.Response{StatusCode: tc.code}, "fixture", "file", "", state)
		if err != nil || store != nil || next == nil || next.State != (run.PollState{WaitStart: 1234, Retry: tc.retry, Transient: tc.transient, Interval: tc.delay}) {
			t.Fatalf("after %+v, HTTP %d: store=%v poll=%+v error=%v", state, tc.code, store, next, err)
		}
		state = next.State
	}
	for _, code := range []int{204, 206, 302, 400, 401, 403, 410} {
		store, next, err := gcsWaitResponse(&http.Response{StatusCode: code}, "fixture", "file", "", state)
		if err == nil || store != nil || next != nil {
			t.Errorf("HTTP %d must fail without publishing or polling", code)
		}
	}
}

func TestGCSWaitMetadata(t *testing.T) {
	body := `{"bucket":"fixture","name":"dir/file","kind":"storage#object","size":"0","generation":"9007199254740993","metageneration":2,"contentType":"text/plain","metadata":{"size":"007"},"timeCreated":"1970-01-01T02:30:00.123456+02:30","updated":"1969-12-31T19:00:01-05:00","timeDeleted":"1970-01-02"}`
	resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
	store, next, err := gcsWaitResponse(resp, "fixture", "dir/file", "sentinel", run.PollState{})
	if err != nil || next != nil || store == nil {
		t.Fatalf("store=%v poll=%v error=%v", store, next, err)
	}
	want := `{"gcs_wait":{"last_object":{"metadata":{"bucket":"fixture","name":"dir/file","kind":"storage#object","size":0,"generation":9007199254740993,"metageneration":2,"contentType":"text/plain","metadata":{"size":"007"},"timeCreated":{"value":123,"dateOnly":false,"timeZoneShift":150},"updated":{"value":1000,"dateOnly":false,"timeZoneShift":-300},"timeDeleted":{"value":86400000,"dateOnly":true,"timeZoneShift":0}}}}}`
	if got, err := config.JSON(store); err != nil || got != want {
		t.Fatalf("stored %s (%v), want %s", got, err, want)
	}
}

func TestGCSWaitRejectsMalformedMetadata(t *testing.T) {
	const prefix = `{"bucket":"fixture","name":"file",`
	for _, body := range []string{
		`null`, `[]`, `{}`, `{"error":"sentinel"}`, `{"size":1}`,
		`{"bucket":"other","name":"file","size":1}`, `{"bucket":"fixture","name":"other","size":1}`,
		prefix + `"kind":"storage#bucket","size":1}`, prefix + `"size":1,"error":{}}`,
		prefix + `"size":"1.0"}`, prefix + `"size":-1}`, prefix + `"size":"9223372036854775808"}`,
		prefix + `"size":1,"generation":true}`, prefix + `"size":1,"updated":"sentinel"}`,
		prefix + `"size":1,"metadata":{"a":123}}`, prefix + `"size":1,"size":2}`,
		prefix + `"size":1} {}`, prefix + `"size":1,"etag":"` + "\xff" + `"}`,
		prefix + `"size":1,"metadata":{"authorization":"Bearer s\u0065ntinel"}}`,
		prefix + `"size":1,"metadata":{"sentinel":"other"}}`,
		prefix + `"size":1}` + strings.Repeat(" ", 1<<20),
	} {
		resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
		store, next, err := gcsWaitResponse(resp, "fixture", "file", "sentinel", run.PollState{})
		if err == nil || strings.Contains(err.Error(), "sentinel") || store != nil || next != nil {
			t.Errorf("bad metadata %.100q: store=%v poll=%v error=%v", body, store, next, err)
		}
	}
}
