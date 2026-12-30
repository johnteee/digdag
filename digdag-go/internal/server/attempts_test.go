package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

type fixture struct {
	s *server
	h http.Handler
}

func runLocalFixture(opts run.Options) error {
	settings, err := opts.Inputs.Load("run")
	if err != nil {
		return err
	}
	return Local(opts, settings)
}

func startFixture(t *testing.T) fixture {
	t.Helper()
	s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, EncryptionKey: "AAAAAAAAAAAAAAAAAAAAAA=="})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	return fixture{s, s.handler()}
}

func (f fixture) request(path string, body []byte) *httptest.ResponseRecorder {
	method := "GET"
	if body != nil {
		method = "PUT"
	}
	r := httptest.NewRequest(method, "http://127.0.0.1/api/"+path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "projects?") {
		r.Header.Set("Content-Type", "application/gzip")
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var out T
	if w.Code != status {
		t.Fatalf("HTTP %d, want %d: %s", w.Code, status, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f fixture) push(t *testing.T, project, revision, flow string) id {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte(flow), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := decode[projectInfo](t, f.request("projects?project="+project+"&revision="+revision, data), 200)
	rows := decode[struct{ Workflows []ref }](t, f.request("projects/"+string(p.ID)+"/workflows?revision="+revision, nil), 200)
	return rows.Workflows[0].ID
}

func (f fixture) finished(t *testing.T, a attemptInfo, success bool) {
	t.Helper()
	f.s.workers.Wait()
	got := decode[attemptInfo](t, f.request("attempts/"+string(a.ID), nil), 200)
	if !got.Done || got.FinishedAt == nil || got.Success != success || got.SessionUUID != a.SessionUUID {
		t.Fatalf("unexpected terminal attempt: %+v", got)
	}
}

func TestAttemptInstantBinding(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "v1", "timezone: Asia/Taipei\n+task: {echo>: test}\n")
	submit := func(when string) *httptest.ResponseRecorder {
		return f.request("attempts", []byte(fmt.Sprintf(`{"workflowId":"1","sessionTime":%q,"params":{}}`, when)))
	}
	for _, ts := range []string{
		"10:15", "10:15+08", "10:15:30+08:60", "10:15:30+19:00", "10:15:30-18:00:01",
		"10:15:30.1234567890Z", "10:15:30,1Z", "10:15:30Z[Not/Here]", "10:15:30Z[GMT+8]",
		"10:15:30[Asia/Taipei]", "24:00:00Z", "23:59:60Z",
	} {
		if w := submit("2024-02-29T" + ts); w.Code != 400 {
			t.Errorf("accepted invalid sessionTime %s: %d", ts, w.Code)
		}
	}
	if rows := f.attempts(t); len(rows) != 0 {
		t.Fatalf("invalid submissions created attempts: %+v", rows)
	}
	a := decode[attemptInfo](t, submit("2024-02-29T10:15+08:00[America/Los_Angeles]"), 200)
	if a.SessionTime != "2024-02-29T10:15:00+08:00" {
		t.Fatalf("zone displaced explicit offset: %+v", a)
	}
	f.finished(t, a, true)
	for _, ts := range []string{
		" 2024-02-29t02:15z ", "2024-02-29T02:15:00.999999999Z", "2024-02-29T10:16:02+08:01:02",
		"2024-02-29T20:15:00+18:00", "2024-02-28T08:15:00-18:00", "2024-02-29T02:15:00.Z[UTC+00:00:10]",
	} {
		got := decode[attemptInfo](t, submit(ts), 409)
		if got.ID != a.ID || got.SessionUUID != a.SessionUUID {
			t.Errorf("%s returned a different attempt: %+v", ts, got)
		}
	}
}

func TestConcurrentAdmissionAndHistory(t *testing.T) {
	out := filepath.Join(t.TempDir(), "trace")
	f := startFixture(t)
	flow := "+write:\n  sh>: printf '%s' \"$letter\" >> \"$out\"\n"
	ids := []id{f.push(t, "demo", "a", flow), f.push(t, "demo", "b", flow)}
	times := []string{"2016-01-01T00:00:00Z", "2016-01-01T01:00:00.999+01:00"}
	body := func(i int, name string) []byte {
		return []byte(fmt.Sprintf(`{"workflowId":%q,"sessionTime":%q,"params":{"out":%q,"letter":%q}%s}`, ids[i%2], times[i%2], out, string(rune('a'+i)), name))
	}
	const named = `,"retryAttemptName":"named"`
	var first, latest attemptInfo
	var trace string
	for _, name := range []string{"", named, `,"retryAttemptName":"other"`} {
		const count = 12
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, count)
		for i := range count {
			go func() { <-start; results <- f.request("attempts", body(i, name)) }()
		}
		close(start)
		var winners int
		var current id
		for range count {
			w := <-results
			if w.Code != 200 && w.Code != 409 {
				t.Fatalf("unexpected admission result %d: %s", w.Code, w.Body)
			}
			a := decode[attemptInfo](t, w, w.Code)
			if current != "" && a.ID != current {
				t.Fatalf("different winners for one name: %s and %s", current, a.ID)
			}
			current = a.ID
			if w.Code == 200 {
				winners++
				latest = a
			}
		}
		if winners != 1 {
			t.Fatalf("%d of %d admitted", winners, count)
		}
		if name == named {
			first = latest
		}
		trace += latest.Params.Get("letter").(string)
		f.finished(t, latest, true)
	}
	for name, want := range map[string]attemptInfo{"": latest, named: first} {
		conflict := decode[attemptInfo](t, f.request("attempts", body(0, name)), 409)
		if conflict.ID != want.ID || conflict.SessionID != want.SessionID || !conflict.Success {
			t.Fatalf("wrong conflict body: %+v", conflict)
		}
	}
	type history struct{ Attempts []attemptInfo }
	list := decode[history](t, f.request("attempts?include_retried=true", nil), 200).Attempts
	if len(list) != 3 || list[0].ID != latest.ID || list[1].ID != first.ID || list[2].ID == first.ID {
		t.Fatalf("wrong history: %+v", list)
	}
	for i, a := range list {
		if a.SessionID != latest.SessionID || a.SessionUUID != latest.SessionUUID || a.Index != 3-i || a.SessionTime != "2016-01-01T00:00:00+00:00" {
			t.Fatalf("split session: %+v", a)
		}
	}
	page := decode[history](t, f.request("sessions/"+string(latest.SessionID)+"/attempts?last_id="+string(latest.ID)+"&page_size=1", nil), 200).Attempts
	if len(page) != 1 || page[0].ID != first.ID {
		t.Fatalf("wrong page: %+v", page)
	}
	current := decode[history](t, f.request("attempts", nil), 200).Attempts
	if len(current) != 1 || current[0].ID != latest.ID {
		t.Fatalf("wrong latest: %+v", current)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != trace {
		t.Fatalf("effects %q, want %q: %v", b, trace, err)
	}
}

func TestResumeChecksNewChildrenOfGeneratedGroup(t *testing.T) {
	t.Parallel()
	f := startFixture(t)
	out := filepath.Join(t.TempDir(), "trace")
	const flow = `+branch:
  if>: true
  _do:
    +prep:
      +save: {sh>: 'printf S >> "$out"'}
    +gate: {sh>: 'printf G >> "$out"; test -f "$out.ready"'}
  _check: {sh>: 'printf C >> "$out"'}
+after: {sh>: 'printf A >> "$out"'}
`
	submit := func(w id, extra string) attemptInfo {
		t.Helper()
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}%s}`, w, out, extra)
		return decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
	}
	first := submit(f.push(t, "demo", "one", flow), "")
	f.finished(t, first, false)
	checkEffects(t, out, "SG")

	// The original gate can now pass. Only the new child can stop it.
	if err := os.WriteFile(out+".ready", nil, 0600); err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(flow, "    +gate:", `      +extra: {sh>: 'printf X >> "$out"; exit 23'}
    +gate:`, 1)
	retry := fmt.Sprintf(`,"retryAttemptName":"again","resume":{"mode":"failed","attemptId":%q}`, first.ID)
	next := submit(f.push(t, "demo", "two", changed), retry)
	f.finished(t, next, false)
	checkEffects(t, out, "SGX")
	states := make(map[string]string)
	for _, row := range f.taskRows(t, next.ID) {
		states[row.FullName] = row.State
	}
	const sub = "+job+branch^sub"
	if states[sub+"+prep+save"] != "success" || states[sub+"+prep+extra"] != "error" || states[sub+"+prep"] != "group_error" ||
		states[sub+"+gate"] != "blocked" || states["+job+branch^check"] != "blocked" || states["+job+after"] != "blocked" {
		t.Fatalf("new child failure did not block downstream work: %v", states)
	}
}

func TestResumeFromUsesOriginalGraph(t *testing.T) {
	dir := t.TempDir()
	f := startFixture(t)
	old := f.push(t, "demo", "old", `+fork:
  _parallel: true
  +a:
    sh>: echo old >> "$dir/a"
  +b:
    sh>: echo old >> "$dir/b"
  +gate:
    _after: [+a]
    fail>: stop
+downstream:
  sh>: echo wrong >> "$dir/result"
`)
	body := func(w id, extra string) []byte {
		return []byte(fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{"dir":%q}%s}`, w, dir, extra))
	}
	source := decode[attemptInfo](t, f.request("attempts", body(old, "")), 200)
	f.finished(t, source, false)
	newID := f.push(t, "demo", "new", `+fork:
  _parallel: true
  +a:
    sh>: echo new >> "$dir/a"
  +b:
    sh>: echo new >> "$dir/b"
  +gate:
    _after: [+b]
    sh>: echo gate >> "$dir/result"
+downstream:
  sh>: echo done >> "$dir/result"
`)
	from := func(w, src id, pattern string) *httptest.ResponseRecorder {
		return f.request("attempts", body(w, fmt.Sprintf(`,"retryAttemptName":"fix","resume":{"mode":"from","attemptId":%q,"from":%q}`, src, pattern)))
	}
	decode[apiError](t, from(newID, source.ID, "+missing"), 400)
	decode[apiError](t, from(newID, source.ID, "+downstream"), 400)
	decode[apiError](t, from(newID, "999", "+gate"), 404)
	other := f.push(t, "different", "old", "+gate: {sh>: true}\n")
	decode[apiError](t, from(other, source.ID, "+gate"), 400)
	preview := f.sendPost("attempts/preview", string(body(newID, `,"retryAttemptName":"fix","resume":{"mode":"from","attemptId":"1","from":"+gate"}`)))
	plan := decode[retryPreview](t, preview, 200)
	if plan.SourceRevision != "old" || plan.Revision != "new" || plan.From != "+gate" ||
		len(plan.Candidates) != 1 || plan.Candidates[0].FullName != "+job+fork+a" || plan.Candidates[0].TargetType != "sh" {
		t.Fatalf("preview did not use the source dependencies: %+v", plan)
	}
	fixed := decode[attemptInfo](t, from(newID, source.ID, "+gate"), 200)
	f.finished(t, fixed, true)
	if fixed.Index != 2 || fixed.Workflow.ID != newID || fixed.SessionID != source.SessionID {
		t.Fatalf("wrong retry: %+v", fixed)
	}
	for file, want := range map[string]string{"a": "old\n", "b": "old\nnew\n", "result": "gate\ndone\n"} {
		if b, err := os.ReadFile(filepath.Join(dir, file)); err != nil || string(b) != want {
			t.Fatalf("%s = %q, want %q: %v", file, b, want, err)
		}
	}
	type tasks struct {
		Tasks []struct {
			FullName, State string
			StartedAt       *string
		}
	}
	before := decode[tasks](t, f.request("attempts/"+string(source.ID)+"/tasks", nil), 200).Tasks
	after := decode[tasks](t, f.request("attempts/"+string(fixed.ID)+"/tasks", nil), 200).Tasks
	if before[4].State != "error" || before[5].State != "blocked" || after[2].FullName != "+job+fork+a" || after[2].StartedAt != nil || after[2].State != "success" || after[3].StartedAt == nil {
		t.Fatalf("before=%+v after=%+v", before, after)
	}
}
