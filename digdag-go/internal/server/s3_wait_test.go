package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoopbackS3WaitAcceptance(t *testing.T) {
	var present atomic.Bool
	var heads atomic.Int32
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heads.Add(1)
		if r.Method != http.MethodHead || !strings.Contains(r.Header.Get("Authorization"), "Credential=synthetic/") {
			t.Errorf("expected a signed HEAD, got %s", r.Method)
		}
		if r.URL.Query().Get("versionId") == "old" {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("ETag", `"149603e6c03516362a8da23f624db945"`)
			w.Header().Set("Content-Length", "3")
			return
		}
		if !present.Load() || r.URL.Path != "/fixture/dir/ready.txt" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("ETag", `"5eb63bbbe01eeed093cb22bb8f5acdc3"`)
		w.Header().Set("Last-Modified", "Sun, 27 Dec 2026 13:54:13 GMT")
		w.Header().Set("X-Amz-Meta-Label", "blue")
		w.Header().Set("Content-Length", "11")
	}))
	defer objects.Close()
	dir := t.TempDir()
	f := startFixture(t)
	flow := func(name, body string) id {
		return f.push(t, name, "v1", body)
	}
	waitID := flow("wait", "+wait:\n  s3_wait>: fixture/dir/ready.txt\n  path_style_access: false\n+read:\n  sh>: echo '${s3.last_object.metadata[\"Content-Length\"]} ${s3.last_object.metadata.ETag} ${s3.last_object.user_metadata.label}' > '"+filepath.Join(dir, "ready.out")+"'\n")
	versionID := flow("version", "+wait:\n  s3_wait>:\n  bucket: fixture\n  key: versioned\n  version_id: old\n  timeout: 8s\n+read:\n  sh>: echo '${s3.last_object.metadata[\"Content-Length\"]}' > '"+filepath.Join(dir, "version.out")+"'\n")
	timeoutID := flow("timeout", "+wait:\n  s3_wait>: fixture/dir/missing.txt\n  timeout: 1s\n")
	continueID := flow("cont", "+wait:\n  s3_wait>: fixture/dir/missing.txt\n  timeout: 1s\n  continue_on_timeout: true\n+check:\n  if>: ${s3.last_object}\n  _do:\n    sh>: echo bad > '"+filepath.Join(dir, "cont.out")+"'\n  _else_do:\n    sh>: echo empty > '"+filepath.Join(dir, "cont.out")+"'\n")
	remoteID := flow("remote", "+wait:\n  s3_wait>: fixture/dir/ready.txt\n  timeout: 1s\n")
	for _, key := range []string{"access_key_id", "secret_access_key"} {
		decode[struct{}](t, f.request("projects/1/secrets/aws.s3."+key, []byte(`{"value":"synthetic"}`)), 200)
		decode[struct{}](t, f.request("projects/2/secrets/aws.s3."+key, []byte(`{"value":"synthetic"}`)), 200)
		decode[struct{}](t, f.request("projects/3/secrets/aws.s3."+key, []byte(`{"value":"synthetic"}`)), 200)
		decode[struct{}](t, f.request("projects/4/secrets/aws.s3."+key, []byte(`{"value":"synthetic"}`)), 200)
		decode[struct{}](t, f.request("projects/5/secrets/aws.s3."+key, []byte(`{"value":"synthetic"}`)), 200)
	}
	decode[struct{}](t, f.request("projects/1/secrets/aws.s3.endpoint", []byte(fmt.Sprintf(`{"value":%q}`, objects.URL))), 200)
	decode[struct{}](t, f.request("projects/2/secrets/aws.s3.endpoint", []byte(fmt.Sprintf(`{"value":%q}`, objects.URL))), 200)
	decode[struct{}](t, f.request("projects/3/secrets/aws.s3.endpoint", []byte(fmt.Sprintf(`{"value":%q}`, objects.URL))), 200)
	decode[struct{}](t, f.request("projects/4/secrets/aws.s3.endpoint", []byte(fmt.Sprintf(`{"value":%q}`, objects.URL))), 200)
	decode[struct{}](t, f.request("projects/5/secrets/aws.s3.endpoint", []byte(`{"value":"http://example.invalid"}`)), 200)

	start := func(wid id, session string) attemptInfo {
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":%q,"params":{}}`, wid, session)
		return decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
	}
	waiting := start(waitID, "2016-01-01T00:00:00Z")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rows := decode[struct {
			Tasks []struct{ FullName, State string }
		}](t, f.request("attempts/"+string(waiting.ID)+"/tasks", nil), 200)
		for _, task := range rows.Tasks {
			if strings.HasSuffix(task.FullName, "+wait") && task.State == "retry_waiting" {
				deadline = time.Time{}
			}
		}
		if deadline.IsZero() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rows := decode[struct {
		Tasks []struct{ FullName, State string }
	}](t, f.request("attempts/"+string(waiting.ID)+"/tasks", nil), 200)
	waitingTask := false
	for _, task := range rows.Tasks {
		if strings.HasSuffix(task.FullName, "+wait") && task.State == "retry_waiting" {
			waitingTask = true
		}
	}
	if !waitingTask {
		t.Fatalf("missing object did not wait: %+v", rows.Tasks)
	}
	if _, err := os.Stat(filepath.Join(dir, "ready.out")); err == nil {
		t.Fatal("downstream ran before the object existed")
	}
	present.Store(true)
	awaitAttempt(t, f, waiting.ID, true)
	if got, err := os.ReadFile(filepath.Join(dir, "ready.out")); err != nil || string(got) != "11 5eb63bbbe01eeed093cb22bb8f5acdc3 blue\n" {
		t.Fatalf("metadata: %q (%v)", got, err)
	}

	awaitAttempt(t, f, start(versionID, "2016-01-02T00:00:00Z").ID, true)
	if got, err := os.ReadFile(filepath.Join(dir, "version.out")); err != nil || string(got) != "3\n" {
		t.Fatalf("version metadata: %q (%v)", got, err)
	}
	awaitAttempt(t, f, start(timeoutID, "2016-01-03T00:00:00Z").ID, false)
	awaitAttempt(t, f, start(continueID, "2016-01-04T00:00:00Z").ID, true)
	if got, err := os.ReadFile(filepath.Join(dir, "cont.out")); err != nil || string(got) != "empty\n" {
		t.Fatalf("continue output: %q (%v)", got, err)
	}
	remote := start(remoteID, "2016-01-05T00:00:00Z")
	awaitAttempt(t, f, remote.ID, false)
	tasks := f.request("attempts/"+string(remote.ID)+"/tasks", nil)
	if tasks.Code != 200 || strings.Contains(tasks.Body.String(), "example.invalid") || strings.Contains(tasks.Body.String(), "synthetic") {
		t.Fatalf("remote endpoint leaked: %s", tasks.Body.String())
	}
	if heads.Load() == 0 {
		t.Fatal("no metadata request")
	}
}

func TestS3WaitObjectSelection(t *testing.T) {
	verifier := verifyingS3{access: "test", secret: "test", region: "us-east-1"}
	var heads atomic.Int32
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heads.Add(1)
		if r.Method != http.MethodHead {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if err := verifier.verify(r, nil); err != nil {
			t.Errorf("HEAD %s: %v", r.RequestURI, err)
		}
		w.Header().Set("X-Amz-Meta-Target", r.RequestURI)
	}))
	defer objects.Close()
	f := startFixture(t)
	dir := t.TempDir()
	for i, tc := range []struct{ task, target string }{
		{`s3_wait>: fixture/dir//a`, "/fixture/dir/%2Fa"},
		{`s3_wait>: fixture/dir/%2Fa`, "/fixture/dir/%252Fa"},
		{`s3_wait>: fixture//dir///b/`, "/fixture/%2Fdir/%2F/b/"},
		{`s3_wait>: "fixture/a +台北", version_id: "a+b*~ c"`, "/fixture/a%20%2B%E5%8F%B0%E5%8C%97?versionId=a%2Bb*%7E+c"},
		{`s3_wait>: null, bucket: fixture, key: 0, version_id: false`, "/fixture/0?versionId=false"},
		{`s3_wait>: null, aws: {s3: {bucket: fixture, key: true, version_id: 42}}`, "/fixture/true?versionId=42"},
		{`s3_wait>: fixture/file, key: null, version_id: null`, "/fixture/file"},
		{`s3_wait>: fixture/file, version_id: ""`, "/fixture/file?versionId="},
		{`s3_wait>: fixture/file, key: 0`, ""},
		{`s3_wait>: fixture/file, aws: {s3: {bucket: ""}}`, ""},
		{`s3_wait>: "", bucket: fixture, key: other`, ""},
		{`s3_wait>: fixture/file, version_id: [1]`, ""},
		{`s3_wait>: fixture/dir//../file`, ""},
		{`s3_wait>: fixture/./file`, ""},
		{`s3_wait>: fixture/`, ""},
		{`s3_wait>: null, bucket: a/b, key: file`, ""},
	} {
		output := filepath.Join(dir, fmt.Sprint(i))
		wid := f.push(t, "demo", fmt.Sprint(i), "+wait: {"+tc.task+"}\n+read:\n  sh>: echo '${s3.last_object.user_metadata.target}' > \"$output\"\n")
		if i == 0 {
			for key, value := range map[string]string{"access_key_id": "test", "secret_access_key": "test", "endpoint": objects.URL} {
				decode[struct{}](t, f.request("projects/1/secrets/aws.s3."+key, []byte(fmt.Sprintf(`{"value":%q}`, value))), 200)
			}
		}
		heads.Store(0)
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:%02dZ","params":{"output":%q}}`, wid, i, output)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, tc.target != "")
		data, err := os.ReadFile(output)
		if tc.target == "" {
			if heads.Load() != 0 || !os.IsNotExist(err) {
				t.Fatalf("%s: rejected selection sent %d requests, output %q (%v)", tc.task, heads.Load(), data, err)
			}
		} else if heads.Load() != 1 || err != nil || string(data) != tc.target+"\n" {
			t.Fatalf("%s: %d requests, target %q, want %q (%v)", tc.task, heads.Load(), data, tc.target, err)
		}
	}
}

func TestS3WaitObjectMetadata(t *testing.T) {
	var heads atomic.Int32
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("unexpected method: %s", r.Method)
		}
		heads.Add(1)
		h := w.Header()
		h.Set("Content-Length", "9")
		h.Set("Content-MD5", "abc")
		h.Set("Accept-Ranges", "bytes")
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Content-Language", "en")
		h.Set("Content-Range", "bytes 0-8/9")
		h.Set("Last-Modified", "not a date")
		h.Set("X-Amz-Expiration", `expiry-date="Sun, 30 May 2027 00:00:00 GMT", rule-id="id"`)
		h.Set("X-Amz-Restore", `ongoing-request="true"`)
		h.Set("X-Amz-Request-Charged", "requester")
		h.Set("X-Amz-Tagging-Count", "012")
		h.Set("X-Amz-Mp-Parts-Count", strings.TrimPrefix(r.URL.Path, "/fixture/"))
		h.Add("X-Amz-Meta-Label", "first")
		h.Add("X-Amz-Meta-Label", "second")
		h.Add("X-Amz-Version-Id", "v1")
		h.Add("X-Amz-Version-Id", "v2")
	}))
	defer objects.Close()
	f := startFixture(t)
	dir := t.TempDir()
	f.push(t, "demo", "one", `+wait:
  s3_wait>: fixture/${parts}
+read:
  sh>: |
    echo '${s3.last_object}' > "$dir/$parts"
`)
	for key, value := range map[string]string{"access_key_id": "synthetic", "secret_access_key": "synthetic", "endpoint": objects.URL} {
		decode[struct{}](t, f.request("projects/1/secrets/aws.s3."+key, []byte(fmt.Sprintf(`{"value":%q}`, value))), 200)
	}
	for i, tc := range []struct {
		parts string
		want  any
	}{
		{"003", 3.0},
		{"+3", 3.0},
		{"-2147483648", -2147483648.0},
		{"2147483647", 2147483647.0},
		{"abc", "abc"},
		{"2147483648", "2147483648"},
		{"-2147483649", "-2147483649"},
	} {
		body := fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:%02dZ","params":{"dir":%q,"parts":%q}}`, i, dir, tc.parts)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, true)
		if n := heads.Swap(0); n != 1 {
			t.Fatalf("part count %q: got %d requests, want one HEAD", tc.parts, n)
		}
		data, err := os.ReadFile(filepath.Join(dir, tc.parts))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]map[string]any
		want := map[string]map[string]any{
			"metadata": {
				"Accept-Ranges": "bytes", "Access-Control-Allow-Origin": "*",
				"Content-Language": "en", "Content-Length": 9.0, "Content-MD5": "abc",
				"Content-Range": "bytes 0-8/9", "x-amz-mp-parts-count": tc.want,
				"x-amz-request-charged": "requester", "x-amz-tagging-count": "012", "x-amz-version-id": "v2",
			},
			"user_metadata": {"label": "second"},
		}
		if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("part count %q: downstream metadata: %s (%v)", tc.parts, data, err)
		}
	}
}

func TestS3WaitTimeoutOptions(t *testing.T) {
	var heads atomic.Int32
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if heads.Add(1) == 1 && r.URL.Path == "/fixture/missing" {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.Header().Set("Content-Length", "3")
		}
	}))
	defer objects.Close()
	f := startFixture(t)
	f.push(t, "demo", "one", `_export:
  s3: {sibling: keep, last_object: {stale: old}}
+wait:
  s3_wait>:
  bucket: fixture
+read:
  sh>: echo '${s3.sibling} ${typeof s3.last_object}' > "$output"
`)
	for key, value := range map[string]string{"access_key_id": "synthetic", "secret_access_key": "synthetic", "endpoint": objects.URL} {
		decode[struct{}](t, f.request("projects/1/secrets/aws.s3."+key, []byte(fmt.Sprintf(`{"value":%q}`, value))), 200)
	}
	dir := t.TempDir()
	for i, tc := range []struct {
		params string
		heads  int32
		output string
	}{
		{`"key":"ready","timeout":null`, 1, "keep object\n"},
		{`"key":"ready","timeout":"0s"`, 1, ""},
		{`"key":"ready","timeout":"0D 0h 0M 0s","continue_on_timeout":" TRUE "`, 1, "keep undefined\n"},
		{`"key":"missing","timeout":"0s","continue_on_timeout":1`, 1, "keep undefined\n"},
		{`"key":"ready","timeout":"0s","continue_on_timeout":"False"`, 1, ""},
		{`"key":"ready","timeout":"1h+2s"`, 0, ""},
		{`"key":"ready","timeout":"9223372036854775s","path_style_access":"TRUE"`, 1, "keep object\n"},
		{`"key":"ready","timeout":"153722867280912m 56s"`, 0, ""},
		{`"key":"ready","timeout":"9223372036854776s"`, 0, ""},
		{`"key":"ready","continue_on_timeout":"1"`, 0, ""},
		{`"key":"ready","path_style_access":"tRuE"`, 0, ""},
	} {
		output := filepath.Join(dir, fmt.Sprint(i))
		heads.Store(0)
		// Scope options to S3. A top-level null timeout also reaches sh>,
		// which rejects null when exporting the environment.
		body := fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:%02dZ","params":{"output":%q,"aws":{"s3":{%s}}}}`, i, output, tc.params)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, tc.output != "")
		if n := heads.Load(); n != tc.heads {
			t.Fatalf("%s: %d HEAD requests, want %d", tc.params, n, tc.heads)
		}
		data, err := os.ReadFile(output)
		if tc.output == "" {
			if !os.IsNotExist(err) {
				t.Fatalf("%s: expected no output, got %q (%v)", tc.params, data, err)
			}
		} else if err != nil || string(data) != tc.output {
			t.Fatalf("%s: downstream read %q (%v)", tc.params, data, err)
		}
	}
}

// Java records the wait start before the first HEAD, then checks the timeout
// even when a later poll finds the object. A 1s timeout therefore fails if
// the object appears at 2s, because the next check is at least 5s later.
func TestS3WaitTimeoutBeatsLateObject(t *testing.T) {
	var first atomic.Int64
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || !strings.Contains(r.Header.Get("Authorization"), "Credential=synthetic/") {
			t.Errorf("expected a signed HEAD, got %s", r.Method)
		}
		now := time.Now().UnixNano()
		if first.CompareAndSwap(0, now) {
			http.NotFound(w, r)
			return
		}
		if time.Duration(now-first.Load()) < 2*time.Second {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", "3")
	}))
	defer objects.Close()
	dir := t.TempDir()
	f := startFixture(t)
	failID := f.push(t, "late", "v1", "+wait:\n  s3_wait>: fixture/late.txt\n  timeout: 1s\n+end:\n  sh>: echo found > '"+filepath.Join(dir, "late.out")+"'\n")
	contID := f.push(t, "cont", "v1", "+wait:\n  s3_wait>: fixture/late.txt\n  timeout: 1s\n  continue_on_timeout: true\n+end:\n  sh>: echo '${typeof s3.last_object}' > '"+filepath.Join(dir, "cont.out")+"'\n")
	for _, project := range []string{"1", "2"} {
		for _, key := range []string{"access_key_id", "secret_access_key"} {
			decode[struct{}](t, f.request("projects/"+project+"/secrets/aws.s3."+key, []byte(`{"value":"synthetic"}`)), 200)
		}
		decode[struct{}](t, f.request("projects/"+project+"/secrets/aws.s3.endpoint", []byte(fmt.Sprintf(`{"value":%q}`, objects.URL))), 200)
	}
	start := func(wid id, session string) attemptInfo {
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":%q,"params":{}}`, wid, session)
		return decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
	}
	awaitAttempt(t, f, start(failID, "2016-01-01T00:00:00Z").ID, false)
	if _, err := os.Stat(filepath.Join(dir, "late.out")); err == nil {
		t.Fatal("late object succeeded after the timeout")
	}
	first.Store(0)
	awaitAttempt(t, f, start(contID, "2016-01-02T00:00:00Z").ID, true)
	if got, err := os.ReadFile(filepath.Join(dir, "cont.out")); err != nil || string(got) != "undefined\n" {
		t.Fatalf("continue store: %q (%v)", got, err)
	}
}

func awaitAttempt(t *testing.T, f fixture, id id, success bool) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		got := decode[attemptInfo](t, f.request("attempts/"+string(id), nil), 200)
		if got.Done {
			if got.Success != success {
				t.Fatalf("attempt %s success=%v, want %v: %s", id, got.Success, success, f.request("attempts/"+string(id)+"/tasks", nil).Body.String())
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("attempt %s did not finish", id)
}
