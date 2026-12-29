package server

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

const scheduledFlow = "timezone: UTC\nschedule:\n  daily>: 07:00:00\n+t:\n  sh>: 'true'\n"

func startBody(workflow id, session, retry string) []byte {
	name := ""
	if retry != "" {
		name = fmt.Sprintf(`,"retryAttemptName":%q`, retry)
	}
	return []byte(fmt.Sprintf(`{"workflowId":%q,"sessionTime":%q,"params":{}%s}`, workflow, session, name))
}

func (f fixture) projects(t *testing.T, query string) []projectInfo {
	t.Helper()
	return decode[struct{ Projects []projectInfo }](t, f.request("projects"+query, nil), 200).Projects
}

// DeleteProjectIT and the endpoints Java hides or keeps after a deletion.
func TestDeleteProject(t *testing.T) {
	f := startFixture(t)
	wid := f.push(t, "foobar", "4711", scheduledFlow)
	f.push(t, "other", "v1", "+t: {sh>: 'true'}\n")
	decode[secretInfo](t, f.request("projects/1/secrets/k1", []byte(`{"value":"PRIVATE_old"}`)), 200)
	a := decode[attemptInfo](t, f.request("attempts", startBody(wid, "2016-01-01T00:00:00Z", "")), 200)
	f.finished(t, a, true)
	kept := []string{"attempts/1", "attempts/1/tasks", "attempts/1/retries", "sessions/1", "sessions/1/attempts",
		"workflows/" + string(wid), "workflows/" + string(wid) + "/truncated_session_time?session_time=2016-01-01T01:02:03Z&mode=day"}
	before := make(map[string]string)
	for _, path := range kept {
		before[path] = f.request(path, nil).Body.String()
	}
	deleted := decode[projectInfo](t, f.remove("projects/1"), 200)
	if deleted.ID != "1" || deleted.Name != "foobar" || deleted.Revision != "4711" || deleted.DeletedAt != nil {
		t.Fatalf("expected the project as it was before deletion: %+v", deleted)
	}
	gone := regexp.MustCompile(`^Project id=1 is already deleted at \d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`)
	for _, w := range []*httptest.ResponseRecorder{f.request("projects/1", nil), f.request("projects/1/revisions", nil), f.request("projects/1/archive", nil),
		f.request("projects/1/workflows", nil), f.request("projects/1/workflows?name=job", nil), f.request("projects/1/sessions", nil),
		f.request("projects/1/workflows/job", nil), f.request("projects/1/workflow?name=job&revision=4711", nil),
		f.request("projects/1/schedules", nil), f.request("projects/1/schedules?workflow=job", nil), f.request("projects/1/secrets", nil),
		f.request("projects/1/secrets/k1", []byte(`{"value":"PRIVATE_new"}`)), f.remove("projects/1/secrets/k1"), f.remove("projects/1")} {
		if got := decode[apiError](t, w, 404); !gone.MatchString(got.Message) {
			t.Fatalf("unexpected deletion error: %+v", got)
		}
	}
	if got := decode[apiError](t, f.remove("projects/9"), 404); got.Message != "Resource does not exist: project id=9" {
		t.Fatal(got)
	}
	if w := f.remove("projects/abc"); w.Code != 404 || w.Body.Len() != 0 {
		t.Fatalf("projects/abc: HTTP %d body %q, want empty 404", w.Code, w.Body.String())
	}
	if ps := f.projects(t, ""); len(ps) != 1 || ps[0].Name != "other" || len(f.projects(t, "?name=foobar")) != 0 {
		t.Fatalf("deleted project listed: %+v", ps)
	}
	if rows := decode[struct{ Workflows []ref }](t, f.request("workflows", nil), 200).Workflows; len(rows) != 1 || rows[0].ID == wid {
		t.Fatalf("deleted workflow listed: %+v", rows)
	}
	for _, path := range []string{"project?name=foobar", "workflow?project=foobar&name=job"} {
		if got := decode[apiError](t, f.request(path, nil), 404); got.Message != "Resource does not exist: project name=foobar" {
			t.Fatalf("%s: %+v", path, got)
		}
	}
	if rows := decode[scheduleList](t, f.request("schedules", nil), 200).Schedules; len(rows) != 0 {
		t.Fatalf("deleted schedule listed: %+v", rows)
	}
	decode[apiError](t, f.request("schedules/1", nil), 404)
	decode[apiError](t, f.post("1/backfill", `{"fromTime":"2016-02-01T00:00:00Z","count":1,"attemptName":"late","dryRun":false}`), 404)
	decode[apiError](t, f.request("attempts?project=foobar", nil), 404)
	for path, want := range before {
		if got := f.request(path, nil).Body.String(); got != want {
			t.Fatalf("%s changed after deletion:\n%s\n%s", path, want, got)
		}
	}
	for _, retry := range []string{"", "again"} {
		if got := decode[apiError](t, f.request("attempts", startBody(wid, "2016-01-01T00:00:00Z", retry)), 404); got.Message != "Project id=1 name=foobar is already deleted" {
			t.Fatal(got)
		}
	}
	f.s.tick(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))
	if history := f.attempts(t); len(history) != 1 || history[0].Project != (ref{"1", "foobar"}) {
		t.Fatalf("unexpected history: %+v", history)
	}

	// A new push of the name is a new project with no secrets or schedules
	// of the old one. History stays with the old ID.
	f.push(t, "foobar", "v2", scheduledFlow)
	if ps := f.projects(t, "?name=foobar"); len(ps) != 1 || ps[0].ID != "3" || len(f.secretKeys(t, "3")) != 0 {
		t.Fatalf("name reuse: %+v", ps)
	}
	if rows := decode[scheduleList](t, f.request("schedules", nil), 200).Schedules; len(rows) != 1 || rows[0].ID != "2" || rows[0].Project.ID != "3" {
		t.Fatalf("reused schedule identity: %+v", rows)
	}
	if got := f.request("attempts/1", nil).Body.String(); got != before["attempts/1"] {
		t.Fatal("history moved to the new project")
	}
	if rows := decode[struct{ Attempts []attemptInfo }](t, f.request("attempts?project=foobar", nil), 200).Attempts; len(rows) != 0 {
		t.Fatalf("new project lists old attempts: %+v", rows)
	}
}

// The journal keeps the deletion; replay never resurrects the project or
// reattaches history or secrets to a new project with the same name.
func TestDeletedProjectSurvivesRestart(t *testing.T) {
	t.Run("directory", func(t *testing.T) { deletionRestart(t, directorySettings(t)) })
	t.Run("postgresql", func(t *testing.T) { deletionRestart(t, temporaryPostgres(t)) })
}

func deletionRestart(t *testing.T, settings config.Settings) {
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	var original attemptInfo
	withStore(t, settings, func(f fixture) {
		wid := f.push(t, "foobar", "v1", scheduledFlow)
		decode[secretInfo](t, f.request("projects/1/secrets/k1", []byte(`{"value":"PRIVATE_old"}`)), 200)
		original = decode[attemptInfo](t, f.request("attempts", startBody(wid, "2016-01-01T00:00:00Z", "")), 200)
		f.finished(t, original, true)
		decode[projectInfo](t, f.remove("projects/1"), 200)
		f.push(t, "foobar", "v2", scheduledFlow)
	})
	withStore(t, settings, func(f fixture) {
		decode[apiError](t, f.request("projects/1", nil), 404)
		if ps := f.projects(t, ""); len(ps) != 1 || ps[0].ID != "2" || ps[0].Revision != "v2" || len(f.secretKeys(t, "2")) != 0 {
			t.Fatalf("unexpected projects: %+v", ps)
		}
		p := decode[projectInfo](t, f.request("project?name=foobar", nil), 200)
		d := decode[definition](t, f.request("workflow?project=foobar&name=job", nil), 200)
		if p.ID != "2" || d.Project != p.ref || d.Revision != "v2" {
			t.Fatalf("lookup crossed deletion: %+v, %+v", p, d)
		}
		decode[apiError](t, f.request("projects/1/workflows/job", nil), 404)
		decode[apiError](t, f.request("workflow?project=foobar&name=job&revision=v1", nil), 404)
		got := decode[attemptInfo](t, f.request("attempts/1", nil), 200)
		if got.Project != (ref{"1", "foobar"}) || !got.Success || got.SessionID != original.SessionID {
			t.Fatalf("history changed: %+v", got)
		}
		decode[apiError](t, f.request("schedules/1", nil), 404)
		if row := decode[scheduleInfo](t, f.request("schedules/2", nil), 200); row.Project.ID != "2" {
			t.Fatal(row)
		}
		decode[projectInfo](t, f.remove("projects/2"), 200)
	})
	withStore(t, settings, func(f fixture) {
		if ps := f.projects(t, ""); len(ps) != 0 {
			t.Fatalf("resurrected: %+v", ps)
		}
		f.s.tick(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))
		if len(f.attempts(t)) != 1 {
			t.Fatal("a deleted schedule fired after restart")
		}
	})
}

func TestDeletionReplayIsStrict(t *testing.T) {
	f := startFixture(t)
	wid := f.push(t, "demo", "v1", "+t: {sh>: 'true'}\n")
	at := time.Date(2016, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := f.s.restore(change{ProjectDeleted: &deletion{"9", at}}); !errors.Is(err, errHistory) {
		t.Fatalf("deleted a missing project: %v", err)
	}
	if err := f.s.restore(change{ProjectDeleted: &deletion{"1", at}}); err != nil {
		t.Fatal(err)
	}
	d := get(f.s.definitions, string(wid))
	admit := reservation{Info: attemptInfo{attemptSummary: attemptSummary{ID: "1", Params: &config.Object{}}, Project: d.Project, Workflow: d.ref,
		SessionTime: "2016-01-01T00:00:00+00:00", SessionID: "1", SessionUUID: "uuid", Index: 1}}
	for name, c := range map[string]change{
		"second deletion": {ProjectDeleted: &deletion{"1", at}},
		"secret":          {Secret: &sealed{"1", "k", nil}},
		"secret deletion": {SecretDeleted: &secretRef{"1", "k"}},
		"admission":       {Admit: []reservation{admit}},
	} {
		if err := f.s.restore(c); !errors.Is(err, errHistory) {
			t.Errorf("%s after deletion: %v", name, err)
		}
	}
}

// Like Java, a deletion neither cancels a running attempt nor its reserved
// backfill, and a task can still read the project's secrets.
func TestDeletedProjectFinishesRunningWork(t *testing.T) {
	f := startFixture(t)
	f.s.ctx = t.Context() // stop blocked commands even on an early test failure
	dir := t.TempDir()
	gate, out := filepath.Join(dir, "gate"), filepath.Join(dir, "out")
	wait := fmt.Sprintf(`while [ ! -f %q ]; do sleep 0.02; done`, gate)
	busy := f.push(t, "busy", "v1", fmt.Sprintf("+wait:\n  sh>: '%s'\n+read:\n  sh>: printf '%%s ' \"${secret:k1}\" >> %q\n", wait, out))
	decode[secretInfo](t, f.request("projects/1/secrets/k1", []byte(`{"value":"PRIVATE_kept"}`)), 200)
	stuck := f.push(t, "stuck", "v1", "+wait:\n  sh>: 'while true; do sleep 0.02; done'\n")
	f.push(t, "filled", "v1", fmt.Sprintf("timezone: UTC\nschedule:\n  daily>: 07:00:00\n+t:\n  sh>: '%s; printf x >> %q'\n", wait, out+"-backfill"))
	a := decode[attemptInfo](t, f.request("attempts", startBody(busy, "2016-01-01T00:00:00Z", "")), 200)
	k := decode[attemptInfo](t, f.request("attempts", startBody(stuck, "2016-01-01T00:00:00Z", "")), 200)
	reserved := decode[backfillResult](t, f.post("1/backfill", `{"fromTime":"2016-01-01T00:00:00Z","count":2,"attemptName":"bf","dryRun":false}`), 200)
	f.awaitTask(t, a.ID, "+job+wait", "running")
	f.awaitTask(t, k.ID, "+job+wait", "running")
	f.awaitTask(t, reserved.Attempts[0].ID, "+job+t", "running")
	for _, p := range []string{"1", "2", "3"} {
		decode[projectInfo](t, f.remove("projects/"+p), 200)
	}
	f.kill(t, k.ID)
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	f.finished(t, a, true)
	f.finished(t, k, false)
	for _, b := range reserved.Attempts {
		f.finished(t, b, true)
	}
	checkEffects(t, out, "PRIVATE_kept ")
	checkEffects(t, out+"-backfill", "xx")
}

// require> never starts a workflow of a deleted project, by name or by ID.
func TestRequireDeletedProject(t *testing.T) {
	f := startFixture(t)
	f.push(t, "target", "v1", "+t: {sh>: 'true'}\n")
	byName := f.push(t, "byname", "v1", "+r: {require>: job, project_name: target}\n")
	byID := f.push(t, "byid", "v1", "+r: {require>: job, project_id: 1}\n")
	decode[projectInfo](t, f.remove("projects/1"), 200)
	for workflow, want := range map[id]string{byName: "projectName: target", byID: "projectId: 1"} {
		a := decode[attemptInfo](t, f.request("attempts", startBody(workflow, "2016-01-01T00:00:00Z", "")), 200)
		f.finished(t, a, false)
		msg := f.request("attempts/"+string(a.ID)+"/tasks", nil).Body.String()
		if !strings.Contains(msg, "Dependent workflow does not exist. "+want+", workflowName:job") {
			t.Fatal(msg)
		}
	}
	if len(f.attempts(t)) != 2 {
		t.Fatal("a deleted workflow started")
	}
}

// A require> that is waiting fails on its next poll once the target is
// deleted, but follows the name to a project pushed again in the meantime.
func TestRequireWhileTargetIsDeleted(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 2
	var followed, failed attemptInfo
	withStore(t, settings, func(f fixture) {
		// Let the two original children hold both worker slots. Neither
		// parent can poll between the delete and the second push.
		dir := t.TempDir()
		defer localFile(t, dir, "release", "")
		child := fmt.Sprintf(`+t:
  sh>: |
    cd %q
    touch "$session_date_compact"
    while [ ! -f release ]; do sleep 0.02; done
`, dir)
		f.push(t, "target", "v1", child)
		byName := f.push(t, "byname", "v1", "+r: {require>: job, project_name: target}\n")
		byID := f.push(t, "byid", "v1", "+r: {require>: job, project_id: 1}\n")
		followed = decode[attemptInfo](t, f.request("attempts", startBody(byName, "2016-01-01T00:00:00Z", "")), 200)
		failed = decode[attemptInfo](t, f.request("attempts", startBody(byID, "2016-01-02T00:00:00Z", "")), 200)
		for _, name := range []string{"20160101", "20160102"} {
			awaitState(t, func() bool {
				_, err := os.Stat(filepath.Join(dir, name))
				return err == nil
			})
		}
		decode[projectInfo](t, f.remove("projects/1"), 200)
		f.push(t, "target", "v2", "+t: {sh>: 'true'}\n")
	})
	check := func(f fixture) {
		f.finished(t, followed, true)
		f.finished(t, failed, false)
		if msg := f.request("attempts/"+string(failed.ID)+"/tasks", nil).Body.String(); !strings.Contains(msg, "Dependent workflow does not exist. projectId: 1, workflowName:job") {
			t.Fatal(msg)
		}
		rows := f.attempts(t)
		if len(rows) != 5 || rows[0].Project.ID != "4" || !rows[0].Success || rows[0].SessionTime != followed.SessionTime {
			t.Fatalf("expected one replacement child: %+v", rows)
		}
		poll := f.taskRows(t, followed.ID)[1].StateParams.PollState
		if poll == nil || poll.AttemptID != rows[0].ID.number() || poll.SessionID != rows[0].SessionID.number() {
			t.Fatalf("parent followed the wrong child: %+v", poll)
		}
	}
	withStore(t, settings, check)
	// Crash immediately after the new child's reservation and parent
	// poll are committed together. Recovery must not kick a third time.
	dst := forkHistory(t, settings, func(c change) bool {
		return c.Task != nil && len(c.Admit) == 1 && c.Admit[0].Info.Project.ID == "4"
	})
	withStore(t, dst, check)
}

// Java sched publishes the directory again only after a definition changes,
// as a new project that continues the revision numbers.
func TestSchedulerDeletedProject(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	settings.Scheduler = &config.Scheduler{Dir: dir}
	localFile(t, dir, "job.dig", "timezone: UTC\nschedule: {daily>: '07:00:00'}\n+run: {echo>: one}\n")
	withStore(t, settings, func(f fixture) {
		decode[projectInfo](t, f.remove("projects/1"), 200)
		if err := f.s.reloadProject(); err != nil {
			t.Fatal(err)
		}
		if len(f.projects(t, "")) != 0 || len(decode[scheduleList](t, f.request("schedules", nil), 200).Schedules) != 0 {
			t.Fatal("an unchanged directory came back")
		}
		localFile(t, dir, "job.dig", "timezone: UTC\nschedule: {daily>: '08:00:00'}\n+run: {echo>: two}\n")
		if err := f.s.reloadProject(); err != nil {
			t.Fatal(err)
		}
	})
	withStore(t, settings, func(f fixture) {
		if ps := f.projects(t, ""); len(ps) != 1 || ps[0].ID != "2" || ps[0].Revision != "2" {
			t.Fatalf("unexpected projects: %+v", ps)
		}
		decode[apiError](t, f.request("schedules/1", nil), 404)
		decode[scheduleInfo](t, f.request("schedules/2", nil), 200)
		localFile(t, dir, "job.dig", "timezone: UTC\nschedule: {daily>: '09:00:00'}\n+run: {echo>: three}\n")
		if err := f.s.reloadProject(); err != nil {
			t.Fatal(err)
		}
	})
	withStore(t, settings, func(f fixture) {
		rows := decode[struct{ Revisions []revision }](t, f.request("projects/2/revisions", nil), 200).Revisions
		if len(rows) != 2 || rows[0].Revision != "3" || rows[1].Revision != "2" {
			t.Fatalf("revision numbers: %+v", rows)
		}
	})
}

// The Go CLI follows Delete.java's streams, prompt and messages.
func TestDeleteClient(t *testing.T) {
	f := startFixture(t)
	f.push(t, "foobar", "v1", "+t: {sh>: 'true'}\n")
	f.push(t, "keep", "v1", "+t: {sh>: 'true'}\n")
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	settings := config.Settings{Endpoint: ts.URL}
	run := func(o Command, stdin string, args ...string) (string, string, error) {
		t.Helper()
		dir := t.TempDir()
		in := filepath.Join(dir, "in")
		if err := os.WriteFile(in, []byte(stdin), 0600); err != nil {
			t.Fatal(err)
		}
		stdinFile, _ := os.Open(in)
		stdout, _ := os.Create(filepath.Join(dir, "out"))
		stderr, _ := os.Create(filepath.Join(dir, "err"))
		prevIn, prevOut, prevErr := os.Stdin, os.Stdout, os.Stderr
		os.Stdin, os.Stdout, os.Stderr = stdinFile, stdout, stderr
		err := o.Execute("delete", args, settings)
		os.Stdin, os.Stdout, os.Stderr = prevIn, prevOut, prevErr
		stdinFile.Close()
		stdout.Close()
		stderr.Close()
		a, _ := os.ReadFile(stdout.Name())
		b, _ := os.ReadFile(stderr.Name())
		return string(a), string(b), err
	}
	block := regexp.MustCompile(`^Project:\n  id: 1\n  name: foobar\n  latest revision: v1\n  created at: \d{4}-\d\d-\d\d \d\d:\d\d:\d\d [+-]\d{4}\n  last updated at: \d{4}-\d\d-\d\d \d\d:\d\d:\d\d [+-]\d{4}\n$`)
	const prompt = "Are you sure you want to delete this project? [y/N]: "
	for _, answer := range []string{"n\n", "", "\n", "yes please\n"} {
		out, stderr, err := run(Command{}, answer, "foobar")
		if err == nil || err.Error() != "canceled." || !block.MatchString(out) || stderr != prompt {
			t.Fatalf("%q: %v stdout=%q stderr=%q", answer, err, out, stderr)
		}
	}
	if len(f.projects(t, "")) != 2 {
		t.Fatal("a canceled deletion deleted")
	}
	if out, stderr, err := run(Command{}, " Yes \n", "foobar"); err != nil || !block.MatchString(out) || stderr != prompt+"Project 'foobar' is deleted.\n" {
		t.Fatalf("confirmed: %v stdout=%q stderr=%q", err, out, stderr)
	}
	if out, _, err := run(Command{Force: true}, "", "foobar"); err == nil || err.Error() != "project not found: foobar" || out != "" {
		t.Fatalf("second deletion: %v %q", err, out)
	}
	if _, stderr, err := run(Command{Force: true}, "n\n", "keep"); err != nil || stderr != "Project 'keep' is deleted.\n" {
		t.Fatalf("--force: %v %q", err, stderr)
	}
	for _, args := range [][]string{nil, {"a", "b"}} {
		if _, _, err := run(Command{Force: true}, "", args...); err == nil || err.Error() != "delete requires a project name" {
			t.Fatalf("%q: %v", args, err)
		}
	}
	if len(f.projects(t, "")) != 0 {
		t.Fatal("projects remain")
	}
}
