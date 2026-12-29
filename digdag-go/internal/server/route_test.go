package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMalformedQueryDoesNotDispatch(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "v1;tag&schedule_from=2291-02-06T00:00:00Z", "schedule: {daily>: '10:00:00'}\n+task: {echo>: test}\n")
	for _, path := range []string{
		"version?q=%", "missing?q=%2", "schedules?%ZZ=1", "projects/1/schedules?workflow=%XZ",
		"projects/1/schedules?workflow=job&last_id=0&last_id=%ZZ", "logs/1/files?task=%GG",
	} {
		if w := f.request(path, nil); w.Code != 400 || w.Body.Len() != 0 {
			t.Errorf("%s: want empty 400, got %d %s", path, w.Code, w.Body)
		}
	}
	if w := f.post("1/disable?bad=%ZZ", ""); w.Code != 400 || f.schedule(t).DisabledAt != nil {
		t.Fatal("bad query disabled schedule")
	}
	body := []byte(`{"workflowId":"1","sessionTime":"2025-05-01T10:00:00Z","params":{}}`)
	if w := f.request("attempts?x=%ZZ", body); w.Code != 400 || len(f.attempts(t)) != 0 {
		t.Fatal("bad query created an attempt")
	}
	f.expectPage(t, "projects/1/workflows?revision=v1;tag&name=job&extra=%25ZZ", "workflows", "1")
	f.expectPage(t, "projects?name=demo;other=x", "projects")
}

func TestTrailingSlashAndEmptyNotFound(t *testing.T) {
	f := startFixture(t)
	f.publishFiles(t, "demo", "v1", "job")
	for _, path := range []string{
		"/api/version/",
		"/api/projects/",
		"/api/projects/1/",
		"/api/projects/1/workflows/",
		"/api/projects/1/revisions/",
		"/api/workflows/",
		"/api/attempts/",
		"/api/sessions/",
		"/api/schedules/",
		"/api/project/?name=demo",
		"/api/projects/1/workflows/job/",
	} {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Errorf("%s: HTTP %d, body %s", path, w.Code, w.Body)
		}
	}
	for _, path := range []string{"/", "/nope", "/index.html", "/api/unknown", "/api/version//", "/api/admin/attempts/1/userinfo", "/api/projects/1/workflows/job%2F"} {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if path == "/api/projects/1/workflows/job%2F" {
			if w.Code != 404 {
				t.Errorf("%s: HTTP %d body %s, want 404 for encoded slash name", path, w.Code, w.Body)
			}
			continue
		}
		if w.Code != 404 || w.Body.Len() != 0 {
			t.Errorf("%s: HTTP %d body %q, want empty 404", path, w.Code, w.Body.String())
		}
	}
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/version", nil)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 405 || w.Body.Len() != 0 || w.Header().Get("Allow") != "HEAD, GET, OPTIONS" {
		t.Errorf("POST /api/version: HTTP %d Allow %q body %q, want empty 405", w.Code, w.Header().Get("Allow"), w.Body.String())
	}
	for path, allow := range map[string]string{
		"/api/projects":        "HEAD, GET, OPTIONS, PUT",
		"/api/projects/1":      "HEAD, DELETE, GET, OPTIONS",
		"/api/attempts/1/kill": "POST, OPTIONS",
	} {
		method := http.MethodPost
		if path == "/api/attempts/1/kill" {
			method = http.MethodGet
		}
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, nil)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != 405 || w.Body.Len() != 0 || w.Header().Get("Allow") != allow {
			t.Errorf("%s %s: HTTP %d Allow %q body %q, want %q", method, path, w.Code, w.Header().Get("Allow"), w.Body.String(), allow)
		}
	}
	for path, allow := range map[string]string{
		"/api/version":              "HEAD, GET, OPTIONS",
		"/api/version/":             "HEAD, GET, OPTIONS",
		"/api/projects":             "HEAD, GET, OPTIONS, PUT",
		"/api/projects/1":           "HEAD, DELETE, GET, OPTIONS",
		"/api/projects/1/secrets/k": "DELETE, OPTIONS, PUT",
		"/api/attempts/1/kill":      "POST, OPTIONS",
	} {
		r := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1"+path, nil)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != 200 || w.Body.String() != allow || w.Header().Get("Allow") != allow {
			t.Errorf("OPTIONS %s: HTTP %d Allow %q body %q, want %q", path, w.Code, w.Header().Get("Allow"), w.Body.String(), allow)
		}
	}
	for _, path := range []string{"/", "/nope", "/nope/", "/apiary", "/assets/app.js"} {
		r := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1"+path, nil)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != 200 || w.Body.String() != "HEAD, GET, OPTIONS" || w.Header().Get("Allow") != "HEAD, GET, OPTIONS" {
			t.Errorf("OPTIONS %s: HTTP %d Allow %q body %q, want UI methods", path, w.Code, w.Header().Get("Allow"), w.Body.String())
		}
	}
	for _, path := range []string{"/api", "/api/", "/api/unknown", "/api/version//"} {
		r := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1"+path, nil)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != 404 || w.Body.Len() != 0 {
			t.Errorf("OPTIONS %s: HTTP %d body %q, want empty 404", path, w.Code, w.Body.String())
		}
	}
	r = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/nope", nil)
	w = httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 405 || w.Body.Len() != 0 || w.Header().Get("Allow") != "HEAD, GET, OPTIONS" {
		t.Errorf("POST /nope: HTTP %d Allow %q body %q, want empty 405", w.Code, w.Header().Get("Allow"), w.Body.String())
	}
	r = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/unknown", nil)
	w = httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 404 || w.Body.Len() != 0 {
		t.Errorf("POST /api/unknown: HTTP %d body %q, want empty 404", w.Code, w.Body.String())
	}
	for path, message := range map[string]string{
		"/api/attempts/999":  "Resource does not exist: session attempt id=999",
		"/api/sessions/999":  "Resource does not exist: session id=999",
		"/api/projects/999":  "Resource does not exist: project id=999",
		"/api/workflows/999": "Resource does not exist: workflow id=999",
	} {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		got := decode[apiError](t, w, 404)
		if got.Message != message {
			t.Errorf("%s: %+v, want %q", path, got, message)
		}
		if body := w.Body.String(); body != `{"message":"`+message+`","status":404}` {
			t.Errorf("%s: body %q, want Java field order", path, body)
		}
	}
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/attempts/abc", nil)
	w = httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 404 || w.Body.Len() != 0 {
		t.Errorf("GET /api/attempts/abc: HTTP %d body %q, want empty 404", w.Code, w.Body.String())
	}
}
