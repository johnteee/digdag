package server

import (
	"bytes"
	"encoding/base64"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestRuntimeInfoProtectsBasicAuth(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG", "")
	dir := t.TempDir()
	file := filepath.Join(dir, "server.properties")
	if err := os.WriteFile(file, []byte("basicauth.username=user\nbasicauth.password=PRIVATE\n"), 0600); err != nil {
		t.Fatal(err)
	}
	settings, err := (config.Inputs{ConfigPath: file}).Load("server")
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeInfoTarget(filepath.Join(alias, "server.properties"), settings); err == nil {
		t.Fatal("runtime info would truncate the active password file")
	}
}

func TestBasicAuthDispatch(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "server.authenticator.basic.username=使用者\nserver.authenticator.basic.password=PRIVATE:ü\nserver.http.headers.X-Sample=fixture")
	settings, err := (config.Inputs{AccessLog: privateAccessDir(t)}).Load("server")
	if err != nil {
		t.Fatal(err)
	}
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeServices)
	h := s.handler()
	encoded := base64.StdEncoding.EncodeToString([]byte("使用者:PRIVATE:ü"))
	valid := "Basic " + encoded
	request := func(method, path string, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, nil)
		for _, value := range headers {
			r.Header.Add("Authorization", value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, values := range [][]string{nil, {""}, {"Bearer PRIVATE"}, {"Basic !!!"}, {"Basic dXNlcg=="}, {"Basic dXNlcjpwdw=="}, {"Baſic " + encoded}, {valid, valid}, {valid + ", " + valid}, {valid + "="}} {
		w := request("GET", "/api/projects", values...)
		want := "unauthorized"
		if values == nil {
			want = "Missing Authorization header"
		}
		if got := decode[apiError](t, w, 401); got.Status != 401 || got.Message != want || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Sample") != "fixture" || w.Header().Get("WWW-Authenticate") != "" {
			t.Fatal("wrong denial or challenge")
		}
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/api/version?x=1", 200}, {"HEAD", "/api/version", 200}, {"POST", "/api/version", 405}, {"OPTIONS", "/api/projects", 200}, {"GET", "/", 404},
		{"GET", "/api/version/", 401}, {"GET", "/api/version/check?client=1", 401}, {"GET", "/api/%76ersion", 401}, {"GET", "/%61pi/projects", 401},
		{"GET", "/api/unknown", 401}, {"TRACE", "/api/projects", 401}, {"HEAD", "/api/logs/1/files", 401}, {"GET", "/api/logs/1/files/x", 401},
		{"GET", "/api/projects/1/archive", 401}, {"GET", "/api/projects/1/secrets", 401}, {"PUT", "/api/projects/1/secrets/a", 401}, {"DELETE", "/api/projects/1", 401},
		{"PUT", "/api/attempts", 401}, {"POST", "/api/" + retryPreviewPath, 401}, {"POST", "/api/schedules/1/disable", 401}, {"GET", "/api/projects?x=%XX", 400},
	} {
		if w := request(tc.method, tc.path); w.Code != tc.status {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.path, w.Code, tc.status)
		}
	}
	for _, header := range []string{"Host", "Origin", "Sec-Fetch-Site"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1/api/projects", nil)
		r.Header.Set("Authorization", valid)
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		if header == "Host" {
			r.Host = "other.example"
		} else {
			r.Header.Set(header, "cross-site")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("valid auth bypassed %s guard", header)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("+task: {echo>: ready}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, authorized := range []bool{false, true} {
		body := bytes.NewReader(data)
		r := httptest.NewRequest("PUT", "http://127.0.0.1/api/projects?project=test&revision=one", body)
		r.Header.Set("Content-Type", "application/gzip")
		if authorized {
			r.Header.Set("Authorization", "basic  "+encoded)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if !authorized && (w.Code != 401 || body.Len() != len(data)) {
			t.Fatal("processed unauthorized upload")
		}
		if authorized && w.Code != 200 {
			t.Fatalf("authorized upload: HTTP %d", w.Code)
		}
		list := decode[struct{ Projects []projectInfo }](t, request("GET", "/api/projects", valid), 200)
		if !authorized && len(list.Projects) != 0 || authorized && (len(list.Projects) != 1 || list.Projects[0].Revision != "one") {
			t.Fatal("wrong publication state")
		}
	}
	log, err := os.ReadFile(filepath.Join(settings.AccessLog, "access.log"))
	if err != nil || bytes.Contains(log, []byte(encoded)) || bytes.Contains(log, []byte("PRIVATE")) {
		t.Fatal("missing access log or exposed credential")
	}
	for _, status := range []string{"401", "403", "200"} {
		if !strings.Contains(string(log), `"status":"`+status+`"`) {
			t.Errorf("missing status %s in access log", status)
		}
	}
}
