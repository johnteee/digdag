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

// Synchronize on an observable effect or HTTP state, not a dispatch delay.
func awaitState(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("did not reach expected execution state")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f fixture) awaitTask(t *testing.T, attempt id, name, state string) run.TaskState {
	t.Helper()
	var got run.TaskState
	awaitState(t, func() bool {
		for _, r := range f.taskRows(t, attempt) {
			if r.FullName == name && r.State == state {
				got = r
				return true
			}
		}
		return false
	})
	return got
}

func (f fixture) kill(t *testing.T, a id) {
	t.Helper()
	before := decode[attemptInfo](t, f.sendPost("attempts/"+string(a)+"/kill", "{}"), 200)
	if before.ID != a || before.Status != "running" || before.Done || before.CancelRequested {
		t.Fatalf("expected pre-request attempt, got %+v", before)
	}
}

func TestKillAttemptPathBinding(t *testing.T) {
	settings := directorySettings(t)
	settings.DisableExecutor = true
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", "+task: {echo>: test}\n")
		for day := 1; day <= 2; day++ {
			body := fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-%02dT00:00:00Z","params":{}}`, day)
			decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		}
		for _, key := range []string{"1%3Btag=2", "9223372036854775808"} {
			if w := f.sendPost("attempts/"+key+"/kill", "{}"); w.Code != 404 || w.Body.Len() != 0 {
				t.Fatalf("%s: want empty 404, got %d %s", key, w.Code, w.Body)
			}
		}
		before := decode[attemptInfo](t, f.sendPost("attempts/01;tag=2/kill", "{}"), 200)
		rows := f.attempts(t)
		if before.ID != "1" || before.CancelRequested || len(rows) != 2 || rows[0].CancelRequested || !rows[1].CancelRequested {
			t.Fatalf("wrong cancellation: before=%+v after=%+v", before, rows)
		}
	})
}

func TestKillCommandRecovery(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.MaxAttempts = 1
	out := filepath.Join(t.TempDir(), "trace")
	var original attemptInfo
	check := func(f fixture) {
		f.finished(t, original, false)
		if a := f.attempts(t)[0]; a.Status != "killed" || !a.CancelRequested || a.ID != original.ID {
			t.Fatal(a)
		}
		rows := f.taskRows(t, original.ID)
		if len(rows) != 4 || rows[0].State != "canceled" || !rows[0].CancelRequested ||
			rows[1].State != "success" || rows[1].CancelRequested || rows[2].State != "canceled" ||
			!rows[2].CancelRequested || rows[2].Error.Get("code") != "OUTCOME_UNKNOWN" ||
			rows[3].State != "blocked" || !rows[3].CancelRequested || rows[3].StartedAt != nil {
			t.Fatalf("wrong cancellation boundary: %+v", rows)
		}
		decode[apiError](t, f.sendPost("attempts/1/kill", "{}"), 409)
		for _, selection := range []string{`"mode":"failed"`, `"mode":"from","from":"+work"`} {
			body := `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"again","resume":{"attemptId":"1",` + selection + `}}`
			if msg := decode[apiError](t, f.request("attempts", []byte(body)), 400).Message; !strings.Contains(msg, "outcome unknown") {
				t.Fatal(msg)
			}
		}
		checkEffects(t, out, "AB")
	}
	withStore(t, settings, func(f fixture) {
		decode[apiError](t, f.sendPost("attempts/1/kill", "{}"), 404)
		f.push(t, "demo", "one", fmt.Sprintf(`_export: {out: %q}
_retry: 2
_error: {sh>: 'printf X >> "$out"'}
+first: {sh>: 'printf A >> "$out"'}
+work:
  sh>: if [ -z "$retry_attempt_name" ]; then printf B >> "$out"; sleep 15; printf X >> "$out"; fi
  _retry: 2
  _check: {sh>: 'printf C >> "$out"'}
  _error: {sh>: 'printf X >> "$out"'}
+after: {sh>: 'printf D >> "$out"'}
`, out))
		original = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		awaitState(t, func() bool { b, _ := os.ReadFile(out); return string(b) == "AB" })
		f.kill(t, original.ID)
		check(f)
	})
	// Crash between the cancel commit and worker drain, then reopen the
	// recovered Finish. Neither restart may execute, forget or redo the kill.
	cut := forkHistory(t, settings, func(c change) bool { return c.Cancel == original.ID })
	cut.Timeouts = map[string]string{"executor.task_ttl": "12h"} // cannot undo a committed kill
	withStore(t, cut, check)
	withStore(t, cut, check)
	withStore(t, settings, func(f fixture) {
		check(f)
		body := `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"again"}`
		next := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		if next.Index != 2 || next.SessionUUID != original.SessionUUID {
			t.Fatal(next)
		}
		f.finished(t, next, true)
		checkEffects(t, out, "ABACD")
	})
}

func TestKillWaitResumeAndBackfill(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "trace")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one&schedule_from=2030-01-04T00:00:00Z", fmt.Sprintf(`schedule: {daily>: '00:00:00'}
+first: {sh>: 'printf A >> %q'}
+branch:
  if>: ${session_date_compact == '20300101'}
  _do: {wait>: 15s}
  _check: {sh>: 'printf C >> %q'}
+after: {sh>: 'printf D >> %q'}
`, out, out, out))
		batch := decode[backfillResult](t, f.post("1/backfill", `{"fromTime":"2030-01-01T00:00:00Z","count":2,"attemptName":"old","dryRun":false}`), 200)
		first, next := batch.Attempts[0], batch.Attempts[1]
		waiting := f.awaitTask(t, first.ID, "+job+branch^sub", "retry_waiting")
		decode[apiError](t, f.sendPost("attempts/"+string(next.ID)+"/kill", "{}"), 409)
		f.kill(t, first.ID)
		f.finished(t, first, false)
		f.finished(t, next, true)
		rows := f.taskRows(t, first.ID)
		if len(rows) != 6 || rows[2].State != "canceled" || rows[3].State != "blocked" || rows[4].State != "canceled" || rows[4].RetryAt != nil ||
			rows[4].StateParams.WaitStart != waiting.StateParams.WaitStart || rows[5].State != "blocked" || !rows[5].CancelRequested {
			t.Fatalf("lost canceled subtree: %+v", rows)
		}
		checkEffects(t, out, "AACD")
		f.push(t, "demo", "two", fmt.Sprintf("+first: {sh>: 'printf X >> %q'}\n+branch: {sh>: 'printf B >> %q'}\n", out, out))
		body := `{"workflowId":"2","sessionTime":"2030-01-01T00:00:00Z","params":{},"retryAttemptName":"fixed","resume":{"mode":"failed","attemptId":"1"}}`
		fixed := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, fixed, true)
		checkEffects(t, out, "AACDB")
	})
	withStore(t, settings, func(f fixture) {
		rows := f.attempts(t)
		if len(rows) != 3 || !rows[0].Success || !rows[1].Success || rows[2].Status != "killed" || rows[0].SessionID != rows[2].SessionID {
			t.Fatal(rows)
		}
		checkEffects(t, out, "AACDB")
	})
}

func TestKillDuringGroupRetry(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "effects")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", fmt.Sprintf(`_error: {sh>: 'printf E >> %q'}
+group:
  _retry: {limit: 1, interval: 15}
  +work: {sh>: 'printf X >> %q; exit 2'}
`, out, out))
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.awaitTask(t, a.ID, "+job+group", "group_retry_waiting")
		f.kill(t, a.ID)
		f.finished(t, a, false)
	})
	withStore(t, settings, func(f fixture) {
		rows := f.taskRows(t, "1")
		if len(rows) != 4 || rows[1].State != "canceled" || rows[1].RetryAt != nil || rows[2].State != "error" ||
			rows[3].StartedAt != nil || !rows[3].CancelRequested || f.attempts(t)[0].Status != "killed" {
			t.Fatal(rows)
		}
		checkEffects(t, out, "X")
	})
}

func TestKillSharedDependency(t *testing.T) {
	t.Parallel()
	f := startFixture(t)
	f.push(t, "child", "one", "+block: {wait>: 15s}\n")
	f.push(t, "caller", "one", "+go: {require>: job, project_name: child, ignore_failure: true}\n+after: {echo>: done}\n")
	owner := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"2","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	if got := f.awaitTask(t, owner.ID, "+job+go", "retry_waiting"); got.StateParams.AttemptID != 2 || !got.StateParams.Kicked {
		t.Fatal(got)
	}
	f.awaitTask(t, "2", "+job+block", "retry_waiting")
	other := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"2","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"other"}`)), 200)
	if got := f.awaitTask(t, other.ID, "+job+go", "retry_waiting"); got.StateParams.AttemptID != 2 || got.StateParams.Kicked {
		t.Fatal(got)
	}
	f.kill(t, owner.ID)
	f.awaitTask(t, owner.ID, "+job+go", "canceled")
	if child := decode[attemptInfo](t, f.request("attempts/2", nil), 200); child.CancelRequested || child.Done {
		t.Fatal("canceled another waiter's target", child)
	}
	f.kill(t, "2")
	f.finished(t, other, true) // known cancellation can be ignored
	rows := f.taskRows(t, owner.ID)
	if len(f.attempts(t)) != 3 || rows[1].StateParams.AttemptID != 2 || rows[2].State != "blocked" {
		t.Fatal(rows)
	}
}
