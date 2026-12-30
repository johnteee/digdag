package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCatalogFormat(t *testing.T) {
	t.Chdir(project(t))
	const projectPage = `{"projects":[{"id":"1","name":"demo","revision":"new","archiveType":"db","createdAt":"2020-01-01T00:00:00Z","updatedAt":"2020-01-02T00:00:00Z"}]}`
	const workflow = `{"id":"2","name":"daily","project":{"id":"1","name":"demo"},"config":{"_export":{"yes":"1","data":[true,1.0,null,1e-8]},"+z":{"echo>":"line\nnext"},"+a":{"echo>":"${yes}"}}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/api/projects?name=demo":
			io.WriteString(w, projectPage)
		case "/api/projects/1/workflows?name=daily&revision=old":
			fmt.Fprintf(w, `{"workflows":[%s]}`, workflow)
		case "/api/projects/1/workflows?name=missing":
			io.WriteString(w, `{"workflows":[]}`)
		case "/api/projects/1/workflows?name=broken":
			io.WriteString(w, `{"workflows":[{"id":"3","name":"broken","config":null}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	args := []string{"workflow", "-e", s.URL, "--disable-version-check", "demo"}
	old := append(args, "daily", "--revision", "old")
	want := `_export:
  "yes": "1"
  data:
  - true
  - 1.0
  - null
  - 1.0E-8
"+z":
  echo>: "line\nnext"
"+a":
  echo>: "${yes}"

`
	if got := localOutput(t, append(old, "--format", "java")...); got != want {
		t.Fatalf("workflow definition: %q", got)
	}
	if got := localOutput(t, old...); !json.Valid([]byte(got)) || got != localOutput(t, append(old, "--format", "json")...) || !strings.Contains(got, `"data":[true,1.0,null,1e-8]`) {
		t.Fatalf("default JSON changed: %s", got)
	}
	for name, reason := range map[string]string{"missing": "workflow not found in the latest revision of project id = 1: missing", "broken": "invalid workflow response"} {
		if out, err := captureLocal(t, append(args, name, "--format", "java")...); err == nil || !strings.Contains(err.Error(), reason) || out != "" {
			t.Fatalf("bad definition: %q %v", out, err)
		}
	}
}

func TestRetryReceiptUsesAcceptedAttempt(t *testing.T) {
	t.Chdir(project(t))
	const source = `{"id":"1","sessionTime":"2016-01-01T08:00:00+08:00","workflow":{"id":"7"},"params":{"value":"old"}}`
	const accepted = `{"id":"2","sessionId":"1","sessionUuid":"uuid","project":{"name":"demo"},"workflow":{"name":"job"},"sessionTime":"2016-01-01T08:00:00+08:00","retryAttemptName":"again","createdAt":"2016-01-02T01:00:00Z","params":{"value":"stored","extra":true}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/attempts/1":
			io.WriteString(w, source)
		case "PUT /api/attempts":
			io.WriteString(w, accepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	args := []string{"retry", "1", "--keep-revision", "--all", "--name", "again", "-p", "value=requested", "-e", s.URL, "--disable-version-check"}
	out := localOutput(t, append(args, "--format", "java")...)
	if !strings.Contains(out, "  session time: 2016-01-01 08:00:00 +0800\n  retry attempt name: again\n  params: {\"value\":\"stored\",\"extra\":true}\n") {
		t.Fatal(out)
	}
	if plain := localOutput(t, args...); strings.Contains(plain, "params:") || strings.Contains(plain, "stored") {
		t.Fatalf("default receipt exposed parameters: %s", plain)
	}
}

func TestHistoryFormat(t *testing.T) {
	t.Chdir(project(t))
	const fields = `"sessionId":"1","sessionUuid":"uuid","project":{"name":"demo"},"workflow":{"name":"job"},"sessionTime":"2016-01-01T08:00:00+08:00","params":{"z":1,"a":"<"},"createdAt":"2016-01-02T01:00:00Z"`
	const first = `{"id":"2","done":true,"cancelRequested":true,` + fields + `}`
	const second = `{"id":"3","retryAttemptName":"again",` + fields + `}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/version/check":
			io.WriteString(w, `{"apiCompatible":true,"upgradeRecommended":false}`)
		case "/api/sessions/1/attempts":
			fmt.Fprintf(w, `{"attempts":[%s,%s]}`, second, first)
		case "/api/attempts/2":
			io.WriteString(w, first)
		case "/api/attempts/2/tasks":
			io.WriteString(w, `{"tasks":[{"id":"4","fullName":"+job+done","state":"blocked","updatedAt":"2016-01-01T00:00:00Z","upstreams":["2","3"],"stateParams":{"k":"v"}}]}`)
		case "/api/attempts/9/tasks":
			io.WriteString(w, `{"tasks":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	show := func(action, id string, flags ...string) string {
		return localOutput(t, append([]string{action, id, "-e", s.URL, "--disable-version-check"}, flags...)...)
	}
	one := show("attempt", "2", "--format", "java")
	if !strings.Contains(one, "  session time: 2016-01-01 08:00:00 +0800\n  retry attempt name: \n  params: {\"z\":1,\"a\":\"<\"}\n") || !strings.HasSuffix(one, "  finished at: \n  kill requested: true\n  status: killed\n\n") {
		t.Fatal(one)
	}
	if page := show("attempts", "1", "--format", "java"); !strings.HasPrefix(page, "Session attempts:\n"+one+"  session id: 1\n  attempt id: 3\n") || !strings.HasSuffix(page, "  status: running\n\n") {
		t.Fatal(page)
	}
	if tasks := show("task", "2", "--format", "java"); !strings.Contains(tasks, "   started: \n") || !strings.Contains(tasks, "   parent: null\n   upstreams: [2, 3]\n") || !strings.HasSuffix(tasks, "   state params: {\"k\":\"v\"}\n\n1 entries.\n") {
		t.Fatal(tasks)
	}
	if got := show("attempts", "1"); !json.Valid([]byte(got)) || !strings.HasPrefix(got, `{"attempts":[{"id":"3"`) || got != show("attempts", "1", "--format", "json") {
		t.Fatal(got)
	}
	if out, err := captureLocal(t, "tasks", "9", "--format", "java", "-e", s.URL, "--disable-version-check"); err == nil || !strings.Contains(err.Error(), "404") || out != "" {
		t.Fatalf("missing attempt: %q %v", out, err)
	}
}

func TestSessionFormat(t *testing.T) {
	t.Chdir(project(t))
	created, err := time.Parse(time.RFC3339, "2016-01-02T01:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	when := created.Local().Format("2006-01-02 15:04:05 -0700")
	old := `{"id":"1","sessionUuid":"uuid-1","project":{"id":"1","name":"demo"},"workflow":{"name":"job"},"sessionTime":"2016-01-01T08:00:00+08:00","lastAttempt":{"id":"2","retryAttemptName":null,"done":true,"success":true,"cancelRequested":false,"params":{"z":1,"a":"<"},"createdAt":"2016-01-02T01:00:00Z"}}`
	retry := `{"id":"1","sessionUuid":"uuid-1","project":{"id":"1","name":"demo"},"workflow":{"name":"job"},"sessionTime":"2016-01-01T08:00:00+08:00","lastAttempt":{"id":"3","retryAttemptName":"again","done":true,"success":true,"cancelRequested":false,"params":{"z":1,"a":"<"},"createdAt":"2016-01-02T01:00:00Z"}}`
	fail := `{"id":"2","sessionUuid":"uuid-2","project":{"id":"1","name":"demo"},"workflow":{"name":"fail"},"sessionTime":"2016-01-02T00:00:00+00:00","lastAttempt":{"id":"4","done":true,"success":false,"cancelRequested":false,"params":{},"createdAt":"2016-01-02T01:00:00Z"}}`
	killed := `{"id":"3","sessionUuid":"uuid-3","project":{"id":"1","name":"demo"},"workflow":{"name":"slow"},"sessionTime":"2016-01-03T00:00:00-05:00","lastAttempt":{"id":"5","done":true,"success":false,"cancelRequested":true,"params":{},"createdAt":"2016-01-02T01:00:00Z"}}`
	running := `{"id":"4","sessionUuid":"uuid-4","project":{"id":"1","name":"demo"},"workflow":{"name":"slow"},"sessionTime":"2016-01-04T00:00:00+00:00","lastAttempt":{"id":"6","done":false,"success":false,"cancelRequested":true,"params":{},"createdAt":"2016-01-02T01:00:00Z"}}`
	var hits []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.RequestURI())
		switch r.URL.Path {
		case "/api/version/check":
			io.WriteString(w, `{"apiCompatible":true,"upgradeRecommended":false}`)
		case "/api/sessions":
			if r.URL.Query().Get("last_id") == "3" {
				fmt.Fprintf(w, `{"sessions":[%s,%s]}`, fail, old)
				return
			}
			if r.URL.Query().Get("page_size") != "" {
				t.Errorf("global sessions sent page_size: %s", r.URL.RawQuery)
			}
			fmt.Fprintf(w, `{"sessions":[%s,%s,%s,%s]}`, running, killed, fail, retry)
		case "/api/projects":
			io.WriteString(w, `{"projects":[{"id":"1","name":"demo"}]}`)
		case "/api/projects/1/sessions":
			if r.URL.Query().Get("workflow") == "job" {
				fmt.Fprintf(w, `{"sessions":[%s]}`, retry)
				return
			}
			if r.URL.Query().Get("page_size") == "1" {
				fmt.Fprintf(w, `{"sessions":[%s]}`, running)
				return
			}
			if r.URL.Query().Get("last_id") == "1" {
				io.WriteString(w, `{"sessions":[]}`)
				return
			}
			fmt.Fprintf(w, `{"sessions":[%s,%s]}`, fail, retry)
		case "/api/sessions/1":
			io.WriteString(w, retry)
		case "/api/sessions/3":
			io.WriteString(w, killed)
		case "/api/sessions/4":
			io.WriteString(w, running)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	show := func(args ...string) string {
		return localOutput(t, append(args, "-e", s.URL, "--disable-version-check")...)
	}
	block := func(id, attempt, uuid, workflow, sessionTime, retryName, params, kill, status string) string {
		return fmt.Sprintf("  session id: %s\n  attempt id: %s\n  uuid: %s\n  project: demo\n  workflow: %s\n  session time: %s\n  retry attempt name: %s\n  params: %s\n  created at: %s\n  kill requested: %s\n  status: %s\n\n",
			id, attempt, uuid, workflow, sessionTime, retryName, params, when, kill, status)
	}
	one := block("1", "3", "uuid-1", "job", "2016-01-01 08:00:00 +0800", "again", `{"z":1,"a":"<"}`, "false", "success")
	if got := show("session", "1", "--format", "java"); got != one {
		t.Fatal(got)
	}
	if got := show("sessions", "01", "--format", "java"); got != one {
		t.Fatal(got)
	}
	if got := show("session", "3", "--format", "java"); got != block("3", "5", "uuid-3", "slow", "2016-01-03 00:00:00 -0500", "", "{}", "true", "error") {
		t.Fatal(got)
	}
	if got := show("session", "4", "--format", "java"); got != block("4", "6", "uuid-4", "slow", "2016-01-04 00:00:00 +0000", "", "{}", "true", "running") {
		t.Fatal(got)
	}
	page := show("sessions", "--format", "java", "-s", "1")
	want := "Sessions:\n" + one + block("2", "4", "uuid-2", "fail", "2016-01-02 00:00:00 +0000", "", "{}", "false", "error") + block("3", "5", "uuid-3", "slow", "2016-01-03 00:00:00 -0500", "", "{}", "true", "error") + block("4", "6", "uuid-4", "slow", "2016-01-04 00:00:00 +0000", "", "{}", "true", "running")
	if page != want {
		t.Fatal(page)
	}
	if got := show("sessions", "--format", "java", "-i", "3"); got != "Sessions:\n"+block("1", "2", "uuid-1", "job", "2016-01-01 08:00:00 +0800", "", `{"z":1,"a":"<"}`, "false", "success")+block("2", "4", "uuid-2", "fail", "2016-01-02 00:00:00 +0000", "", "{}", "false", "error") {
		t.Fatal(got)
	}
	if got := show("sessions", "demo", "--format", "java"); got != "Sessions:\n"+one+block("2", "4", "uuid-2", "fail", "2016-01-02 00:00:00 +0000", "", "{}", "false", "error") {
		t.Fatal(got)
	}
	if got := show("sessions", "demo", "job", "--format", "java"); got != "Sessions:\n"+one {
		t.Fatal(got)
	}
	if got := show("sessions", "demo", "--format", "java", "-s", "1"); got != "Sessions:\n"+block("4", "6", "uuid-4", "slow", "2016-01-04 00:00:00 +0000", "", "{}", "true", "running") {
		t.Fatal(got)
	}
	errFile, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stderr
	os.Stderr = errFile
	empty := show("sessions", "demo", "--format", "java", "-i", "1")
	os.Stderr = prev
	if err := errFile.Close(); err != nil {
		t.Fatal(err)
	}
	hint, err := os.ReadFile(errFile.Name())
	if err != nil {
		t.Fatal(err)
	}
	if empty != "Sessions:\n" || string(hint) != "Use `digdag-go start` to start a session.\n" {
		t.Fatalf("empty: %q %q", empty, hint)
	}
	if got := show("sessions"); !json.Valid([]byte(got)) || !strings.HasPrefix(got, `{"sessions":[{"id":"4"`) || got != show("sessions", "--format", "json") {
		t.Fatal(got)
	}
	if out, err := captureLocal(t, "session", "9", "--format", "java", "-e", s.URL, "--disable-version-check"); err == nil || !strings.Contains(err.Error(), "404") || out != "" {
		t.Fatalf("missing session: %q %v", out, err)
	}
	jsonHits := append([]string(nil), hits...)
	hits = hits[:0]
	_ = show("sessions")
	_ = show("sessions", "demo", "job", "-s", "1")
	_ = show("session", "1")
	jsonSeq := append([]string(nil), hits...)
	hits = hits[:0]
	_ = show("sessions", "--format", "java")
	_ = show("sessions", "demo", "job", "-s", "1", "--format", "java")
	_ = show("session", "1", "--format", "java")
	if strings.Join(jsonSeq, ",") != strings.Join(hits, ",") {
		t.Fatalf("queries json=%v java=%v prior=%v", jsonSeq, hits, jsonHits)
	}
}
