package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
