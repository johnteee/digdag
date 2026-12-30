package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

func (f fixture) taskRows(t *testing.T, attempt id) []run.TaskState {
	t.Helper()
	return decode[struct{ Tasks []run.TaskState }](t, f.request("attempts/"+string(attempt)+"/tasks", nil), 200).Tasks
}

func TestRequireSharedAttempt(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	out := filepath.Join(t.TempDir(), "effects")
	var parent attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "other", "old", "+bad: {fail>: obsolete}\n")
		workflowID := f.push(t, "caller", "old", `_export: {hidden: private}
+both:
  _parallel: true
  +one:
    require>: job
    project_name: ${destination}
    params: {sent: '${source}'}
  +two:
    require>: job
    project_id: ${pid}
    session_time: '2016-01-01T02:00:00.500+02:00'
    params: {sent: '${source}'}
+after: {sh>: 'echo after >> "$out"'}
`)
		f.push(t, "other", "new", fmt.Sprintf(`+run:
  sh>: echo "$sent ${typeof source} ${typeof hidden} $session_time $project_id ${typeof retry_attempt_name}" >> %q
`, out))
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","retryAttemptName":"parent-only","params":{"out":%q,"source":"value","pid":1,"destination":"other","project_id":-1,"project_name":"wrong"}}`, workflowID, out)
		parent = decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, parent, true)
	})
	withStore(t, settings, func(f fixture) {
		history := f.attempts(t)
		if len(history) != 2 || !history[0].Success || history[0].Workflow.ID != "3" || history[0].SessionID == parent.SessionID || history[0].RetryName != nil {
			t.Fatal(history)
		}
		rows := f.taskRows(t, parent.ID)
		a, b := rows[2].StateParams, rows[3].StateParams
		for _, st := range []run.RetryState{a, b} {
			if st.PollState == nil || st.SessionID != 2 || st.AttemptID != 2 || st.Count != 0 || st.Finished == nil || !*st.Finished {
				t.Fatalf("lost dependency identity: %+v", st)
			}
		}
		if a.Kicked == b.Kicked {
			t.Fatal("exactly one require must have started the child")
		}
		checkEffects(t, out, "value undefined undefined 2016-01-01T00:00:00+00:00 1 undefined\nafter\n")
	})
}

func TestRequireSessionTimeSelectsExistingAttempt(t *testing.T) {
	t.Parallel()
	f := startFixture(t)
	child := f.push(t, "child", "one", "+run: {echo>: child}\n")
	parent := f.push(t, "caller", "one", `+dep: {require>: job, project_name: child, session_time: '${clock}'}
+after: {echo>: after}
`)
	seed := decode[attemptInfo](t, f.request("attempts", []byte(fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{}}`, child))), 200)
	f.finished(t, seed, true)
	for i, tc := range []struct {
		clock string
		valid bool
	}{
		{"2016-01-01T00:00Z", true},
		{"2016-01-01T02:00:00.500+02:00", true},
		{"2016-01-01T00:00:00+19:00", false},
		{"2016-01-01T00:00:00+08:60", false},
	} {
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-02T00:00:0%dZ","params":{"clock":%q}}`, parent, i, tc.clock)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, tc.valid)
		rows := f.taskRows(t, a.ID)
		p := rows[1].StateParams.PollState
		if tc.valid {
			if p == nil || p.Kicked || p.SessionID != seed.SessionID.number() || p.AttemptID != seed.ID.number() || rows[2].State != "success" {
				t.Fatalf("%s did not reuse the original child: %+v", tc.clock, rows)
			}
		} else if p != nil || rows[1].State != "error" || rows[2].State != "blocked" {
			t.Fatalf("%s selected a child or continued after rejection: %+v", tc.clock, rows)
		}
		if len(f.attempts(t)) != i+2 {
			t.Fatalf("%s started another child", tc.clock)
		}
	}
}

func TestRequireConflictNameAndFinalResult(t *testing.T) {
	t.Parallel()
	f := startFixture(t)
	f.push(t, "child", "one", "+run: {sh>: 'test \"$result\" = ok'}\n")
	f.push(t, "parent", "one", `_parallel: true
+latest: {require>: job, project_name: child}
+first: {require>: job, project_name: child, retry_attempt_name: first, _retry: 1}
+ignore: {require>: job, project_name: child, retry_attempt_name: first, ignore_failure: true}
`)
	for i, extra := range []string{"", `,"retryAttemptName":"first"`, `,"retryAttemptName":"last"`} {
		body := fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"result":%q}%s}`, []string{"bad", "bad", "ok"}[i], extra)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, i == 2)
	}
	a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"2","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, a, false)
	rows := f.taskRows(t, a.ID)
	for i, want := range []struct {
		id    int64
		state string
	}{{3, "success"}, {2, "error"}, {2, "success"}} {
		r := rows[i+1]
		if r.State != want.state || r.StateParams.PollState == nil || r.StateParams.Kicked || r.StateParams.AttemptID != want.id {
			t.Fatalf("wrong conflict: %+v", r)
		}
	}
	if len(f.attempts(t)) != 4 || rows[2].StateParams.Count != 1 || rows[2].Error.Get("message") != "Dependent workflow failed. Session id: 1, attempt id: 2" {
		t.Fatal("retry must report the recorded failure without another submission", rows[2])
	}
}

func TestRequireNullNamesSelectLatestByID(t *testing.T) {
	t.Parallel()
	f := startFixture(t)
	child := f.push(t, "other", "one", "+run: {echo>: child}\n")
	caller := packFiles(t, map[string]string{
		"parent.dig": "+dep: {require>: job, project_id: 1, project_name: null, retry_attempt_name: null}\n",
	})
	decode[projectInfo](t, f.request("projects?project=caller&revision=one", caller), 200)
	start := func(workflow id, retry string) attemptInfo {
		t.Helper()
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{}%s}`, workflow, retry)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, true)
		return a
	}
	start(child, "")
	start(child, `,"retryAttemptName":"null"`)
	latest := start(child, `,"retryAttemptName":"latest"`)
	parent := start("2", `,"retryAttemptName":"parent-only"`)
	p := f.taskRows(t, parent.ID)[1].StateParams.PollState
	if p == nil || p.Kicked || p.SessionID != latest.SessionID.number() || p.AttemptID != latest.ID.number() || len(f.attempts(t)) != 4 {
		t.Fatalf("expected the latest attempt in the selected project without a new child: %+v", p)
	}
}

func TestRequireNullRerunReusesFailure(t *testing.T) {
	t.Parallel()
	f := startFixture(t)
	child := f.push(t, "child", "one", "+stop: {fail>: original}\n")
	parent := f.push(t, "parent", "one", `+dep: {require>: job, project_name: child, rerun_on: null}
+after: {echo>: unreachable}
`)
	start := func(workflow id) attemptInfo {
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{}}`, workflow)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, false)
		return a
	}
	failed := start(child)
	caller := start(parent)
	rows := f.taskRows(t, caller.ID)
	p := rows[1].StateParams.PollState
	if p == nil || p.Kicked || p.AttemptID != failed.ID.number() || p.SessionID != failed.SessionID.number() ||
		p.Finished == nil || *p.Finished || rows[1].State != "error" || rows[2].State != "blocked" || len(f.attempts(t)) != 2 {
		t.Fatalf("expected the original child failure without another attempt: %+v", rows)
	}
}

func TestRequireRerunAndCrashBoundaries(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	out := filepath.Join(t.TempDir(), "trace")
	var parent attemptInfo
	var name string
	withStore(t, settings, func(f fixture) {
		f.push(t, "child", "one", fmt.Sprintf("+run: {sh>: 'printf C >> %q; exit 2'}\n", out))
		f.push(t, "caller", "one", fmt.Sprintf(`_retry: 1
+req: {require>: job, project_name: child, rerun_on: failed, ignore_failure: true, _retry: 1}
+after: {sh>: 'printf P >> %q'}
`, out))
		child := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, child, false)
		parent = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"2","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, parent, true)
		checkEffects(t, out, "CCP")
		p := f.taskRows(t, parent.ID)[1].StateParams.PollState
		if p == nil || p.Rerun == "" || !p.Kicked || p.AttemptID != 3 || p.Finished == nil || !*p.Finished {
			t.Fatalf("expected one named rerun and final ignore: %+v", p)
		}
		name = p.Rerun
	})
	for _, tc := range []struct {
		at, extra string
		stop      func(change) bool
	}{
		{"name reserved", "CP", func(c change) bool {
			return c.Task != nil && c.Task.Event.Poll != nil && c.Task.Event.Poll.Rerun != "" && !c.Task.Event.Poll.Kicked
		}},
		{"child admitted", "CP", func(c change) bool { return c.Task != nil && len(c.Admit) == 1 }},
		{"child interrupted", "", func(c change) bool { return c.Task != nil && c.Task.Attempt == "3" && c.Task.Event.State == "running" }},
		{"child finished", "P", func(c change) bool { return c.Finish != nil && c.Finish.Attempt == "3" }},
		{"result latched", "P", func(c change) bool {
			return c.Task != nil && c.Task.Event.Poll != nil && c.Task.Event.Poll.Finished != nil
		}},
	} {
		t.Run(tc.at, func(t *testing.T) {
			dst := forkHistory(t, settings, tc.stop)
			changed := dst
			changed.MaxAttempts = 12
			refuseStore(t, changed, "executor.attempt_max_run")
			before, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				withStore(t, dst, func(f fixture) {
					f.finished(t, parent, tc.extra != "")
					history := f.attempts(t)
					if len(history) != 3 || history[0].SessionID != "1" || history[0].RetryName == nil || *history[0].RetryName != name || history[0].Success {
						t.Fatalf("lost or repeated retry: %+v", history)
					}
					checkEffects(t, out, string(before)+tc.extra)
					if tc.extra == "" {
						rows := f.taskRows(t, parent.ID)
						if rows[1].Error.Get("code") != "OUTCOME_UNKNOWN" || rows[0].StateParams.Count != 0 || rows[2].State != "blocked" {
							t.Fatalf("unknown child was ignored or retried: %+v", rows)
						}
					}
				})
			}
		})
	}
}

func TestWaitBlockingModes(t *testing.T) {
	t.Parallel()
	f := startFixture(t)
	out := filepath.Join(t.TempDir(), "effects")
	workflowID := f.push(t, "demo", "one", fmt.Sprintf(`+timers:
  _parallel: true
  +hold: {wait>: 1s, blocking: 1, poll_interval: null}
  +poll: {wait>: 1s, blocking: 0, poll_interval: 1s}
  +default: {wait>: 1s, blocking: null}
+after: {sh>: 'printf done >> %q'}
`, out))
	body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{}}`, workflowID)
	a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
	f.finished(t, a, true)
	checkEffects(t, out, "done")
	var polled []string
	for _, row := range f.taskRows(t, a.ID) {
		if row.StateParams.PollState != nil && row.StateParams.WaitStart != 0 {
			polled = append(polled, row.FullName)
		}
	}
	if strings.Join(polled, ",") != "+job+timers+poll,+job+timers+default" {
		t.Fatalf("unexpected polling tasks: %v", polled)
	}
}

func TestWaitReleasesSlotAndKeepsStart(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	out := filepath.Join(t.TempDir(), "effects")
	var start int64
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", fmt.Sprintf(`_parallel: true
+wait:
  wait>: 1s
  poll_interval: 1s
  _check: {sh>: 'printf W >> %q'}
+other: {sh>: 'printf O >> %q'}
`, out, out))
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
		checkEffects(t, out, "OW")
		r := f.taskRows(t, a.ID)[1]
		if r.StateParams.PollState == nil || r.StateParams.Count != 0 || r.StateParams.WaitStart == 0 {
			t.Fatal(r)
		}
		start = r.StateParams.WaitStart
	})
	dst := forkHistory(t, settings, func(c change) bool {
		return c.Task != nil && c.Task.Event.Poll != nil && c.Task.Event.Poll.WaitStart == start
	})
	withStore(t, dst, func(f fixture) {
		f.finished(t, a, true)
		if r := f.taskRows(t, a.ID)[1]; r.StateParams.PollState == nil || r.StateParams.WaitStart != start {
			t.Fatal("restart reset the wait", r)
		}
		checkEffects(t, out, "OWOW")
	})
}

func TestAttemptCapacityIsShared(t *testing.T) {
	f := startFixture(t)
	f.s.settings.MaxAttempts = 1
	f.s.settings.DisableScheduler = true
	f.push(t, "demo", "one&schedule_from=2030-01-01T00:00:00Z", "schedule: {seconds_interval>: 1}\n+go: {echo>: ok}\n")
	const fill = `{"fromTime":"2029-12-31T23:59:58Z","attemptName":"history","dryRun":false,"count":`
	decode[apiError](t, f.post("1/backfill", fill+"2}"), 400)
	if len(f.attempts(t)) != 0 {
		t.Fatal("partial backfill")
	}
	decode[backfillResult](t, f.post("1/backfill", fill+"1}"), 200)
	w := f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`))
	if msg := decode[apiError](t, w, 400).Message; !strings.Contains(msg, "Too many attempts running") {
		t.Fatal(msg)
	}
	row := f.schedule(t)
	f.s.tick(row.NextRunTime)
	got := f.schedule(t)
	if len(f.attempts(t)) != 1 || got.NextScheduleTime != row.NextScheduleTime || !got.NextRunTime.Equal(row.NextRunTime.Add(10*time.Minute)) {
		t.Fatalf("timer lost a period or exceeded capacity: %+v", got)
	}
}
