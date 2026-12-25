package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRejectUnsafeOrInvalidRevisions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	f := startFixture(t)
	f.push(t, "demo", "original", "+first: {sh>: true}\n")
	original := f.request("projects/1/archive", nil).Body.Bytes()
	decode[apiError](t, f.request("projects?project=demo&revision=original", original), 409)
	for _, tc := range []struct {
		name    string
		kind    byte
		content string
	}{
		{"../outside", tar.TypeReg, "invalid"},
		{"link", tar.TypeSymlink, ""},
		{"huge", tar.TypeReg, strings.Repeat("x", archiveLimit)},
		{"job.dig", tar.TypeReg, "+duplicate: {}\n"},
		{"second.dig", tar.TypeReg, "+invalid: {unknown>: x}\n"},
		{"bad.dig", tar.TypeReg, "!include : ../outside.yml\n"},
		{"file name.dig", tar.TypeReg, "+run: {echo>: x}\n"},
		{"你好.dig", tar.TypeReg, "+run: {echo>: x}\n"},
		{"mid;tail.dig", tar.TypeReg, "+run: {echo>: x}\n"},
		{"hash#name.dig", tar.TypeReg, "+run: {echo>: x}\n"},
		{"test;v=1.dig", tar.TypeReg, "+run: {echo>: x}\n"},
		{"a+b.dig", tar.TypeReg, "+run: {echo>: x}\n"},
		{"^first.dig", tar.TypeReg, "+run: {echo>: x}\n"},
		{"@first.dig", tar.TypeReg, "+run: {echo>: x}\n"},
	} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		add := func(name string, kind byte, data string) {
			h := tar.Header{Name: name, Typeflag: kind, Size: int64(len(data))}
			if kind == tar.TypeSymlink {
				h.Linkname = "../outside"
			}
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(data)); err != nil {
				t.Fatal(err)
			}
		}
		add("job.dig", tar.TypeReg, "+first: {sh>: false}\n")
		add(tc.name, tc.kind, tc.content)
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if w := f.request("projects?project=demo&revision=bad", buf.Bytes()); w.Code != 400 {
			t.Fatalf("%s: HTTP %d: %s", tc.name, w.Code, w.Body)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected files after failed upload: %v (%v)", entries, err)
	}
	decode[apiError](t, f.request("projects/1/workflows?revision=bad", nil), 404)
	if w := f.request("projects/1/archive", nil); w.Code != 200 || !bytes.Equal(original, w.Body.Bytes()) {
		t.Fatal("failed publication replaced the latest archive")
	}
}

func TestPublicationNamesAcrossRestart(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	localFile(t, dir, "a@b^c.dig", "+z: {echo>: first}\n+a: {echo>: last}\n")
	data, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The last code point occupies a UTF-16 surrogate pair.
	revision := strings.Repeat("界", 253) + "𐐷"
	const project = "team%2Bops@site^one"
	withStore(t, settings, func(f fixture) {
		for _, name := range []string{"@bad", "0bad", "bad.dig", "bad%2Fpath", "bad%5Cpath", "bad%FF", "bad%00"} {
			decode[apiError](t, f.request("projects?project="+name+"&revision=one", data), 400)
		}
		path := "projects?project=" + project + "&revision=" + revision
		decode[apiError](t, f.request(path+"x", data), 400)
		decode[projectInfo](t, f.request(path, data), 200)
	})
	withStore(t, settings, func(f fixture) {
		p := decode[projectInfo](t, f.request("project?name="+project, nil), 200)
		w := decode[definition](t, f.request("projects/1/workflows/a@b%5Ec?revision="+revision, nil), 200)
		if p.Name != "team+ops@site^one" || p.Revision != revision || w.Project != p.ref || w.Name != "a@b^c" {
			t.Fatalf("changed project or workflow: %+v, %+v", p, w)
		}
	})
}

func TestPreviouslyAcceptedWorkflowName(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	localFile(t, dir, "file name.dig", "+run: {echo>: previous}\n")
	data, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Seed the same archive record a server without root validation wrote.
	withStore(t, settings, func(f fixture) {
		v := &published{Project: "demo", Revision: "first", Created: now(), Archive: data, Schedules: []cursor{}}
		if err := f.s.journal.commit(change{Revision: v}); err != nil {
			t.Fatal(err)
		}
	})
	withStore(t, settings, func(f fixture) {
		decode[apiError](t, f.request("projects?project=demo&revision=again", data), 400)
		w := decode[definition](t, f.request("projects/1/workflows/file%20name?revision=first", nil), 200)
		if w.ID != "1" || w.Name != "file name" || !bytes.Equal(f.request("projects/1/archive", nil).Body.Bytes(), data) {
			t.Fatal("lost original revision")
		}
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
	})
}

func TestRejectBrowserAndNonLocalRequests(t *testing.T) {
	f := startFixture(t)
	for _, header := range []string{"Host", "Origin", "Sec-Fetch-Site"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1/api/projects", nil)
		switch header {
		case "Host":
			r.Host = "example.invalid:65432"
		case "Origin":
			r.Header.Set(header, "https://example.invalid")
		case "Sec-Fetch-Site":
			r.Header.Set(header, "cross-site")
		}
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("accepted %s: HTTP %d", header, w.Code)
		}
	}
}

// Java loses the reset when it copies a successful task and shows the old
// child again. Go keeps it, so a resumed task reads what a fresh one would.
func TestResumeKeepsParameterReset(t *testing.T) {
	var reads atomic.Int32
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		w.Header().Set("Content-Length", "9")
	}))
	defer objects.Close()
	settings := directorySettings(t)
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	trace := filepath.Join(t.TempDir(), "trace")
	body := func(stop, extra string) []byte {
		return []byte(fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"trace":%q,"target":%q,"stop":%q}%s}`, trace, objects.URL, stop, extra))
	}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `_export:
  s3: {sibling: kept, last_object: {old: previous}}
+wait:
  s3_wait>: bucket/file
  endpoint: ${target}
  timeout: 5s
  path_style_access: true
+read:
  sh>: |
    echo '${s3.sibling} ${s3.last_object.metadata["Content-Length"]} ${typeof s3.last_object.old}' >> "$trace"
    test "$stop" = no
`)
		for _, k := range []string{"access_key_id", "secret_access_key"} {
			decode[struct{}](t, f.request("projects/1/secrets/aws.s3."+k, []byte(`{"value":"synthetic"}`)), 200)
		}
		f.finished(t, decode[attemptInfo](t, f.request("attempts", body("yes", "")), 200), false)
	})
	// Reopen the store: the reset must survive in history, not just in memory.
	withStore(t, settings, func(f fixture) {
		next := f.request("attempts", body("no", `,"retryAttemptName":"later","resume":{"mode":"failed","attemptId":"1"}`))
		f.finished(t, decode[attemptInfo](t, next, 200), true)
	})
	checkEffects(t, trace, "kept 9 undefined\nkept 9 undefined\n")
	if n := reads.Load(); n != 1 {
		t.Fatalf("resume repeated the metadata read: %d HEADs", n)
	}
}

func TestProjectMetadataScope(t *testing.T) {
	var reads atomic.Int32
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if r.Method != "HEAD" || !strings.Contains(r.Header.Get("Authorization"), "Credential=synthetic/") {
			t.Error("expected a signed HEAD")
		}
		switch r.URL.Path {
		case "/bucket/redirect":
			http.Redirect(w, r, "/bucket/file", 302)
		case "/bucket/file":
			w.Header().Set("X-Amz-Meta-Label", "blue")
			w.Header().Set("Content-Length", "9")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer objects.Close()
	dir := t.TempDir()
	f := startFixture(t)
	const flow = `_export:
  s3:
    sibling: kept
    last_object: {old: gone}
+wait:
  s3_wait>: bucket/${file}
  endpoint: ${target}
  timeout: 5s
  path_style_access: true
+read:
  sh>: echo '${s3.sibling} ${s3.last_object.metadata["Content-Length"]} ${s3.last_object.user_metadata.label} ${typeof s3.last_object.old}' >> "$dir/trace"
`
	one, two := f.push(t, "one", "v1", flow), f.push(t, "two", "v1", flow)
	for k, v := range map[string]string{"access_key_id": "synthetic", "secret_access_key": "private-material"} {
		decode[struct{}](t, f.request("projects/1/secrets/aws.s3."+k, []byte(fmt.Sprintf(`{"value":%q}`, v))), 200)
	}
	for i, tc := range []struct {
		wid          id
		target, file string
		success      bool
		heads        int32
	}{
		{two, objects.URL, "file", false, 0},
		{one, "http://example.invalid", "file", false, 0},
		{one, objects.URL, "redirect", false, 1},
		{one, objects.URL, "file", true, 2},
	} {
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:0%dZ","params":{"dir":%q,"target":%q,"file":%q}}`, tc.wid, i, dir, tc.target, tc.file)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, tc.success)
		if n := reads.Load(); n != tc.heads {
			t.Fatalf("case %d: %d HEADs, expected %d", i, n, tc.heads)
		}
		for _, path := range []string{"attempts/" + string(a.ID), "attempts/" + string(a.ID) + "/tasks"} {
			w := f.request(path, nil)
			if w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte("private-material")) {
				t.Errorf("unexpected status or secret in %s", path)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "trace")); err != nil || string(b) != "kept 9 blue undefined\n" {
		t.Fatalf("metadata trace: %q (%v)", b, err)
	}
}
