package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

const historicalStart = `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`

func TestSLAScheduledRunVsManualAndBackfill(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{4, 8, 9} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			t.Parallel()
			scheduledSLA(t, limit)
		})
	}
}

func scheduledSLA(t *testing.T, limit int) {
	settings := directorySettings(t)
	settings.MaxWorkflowTasks, settings.MaxTaskThreads = limit, 1
	// Three static rows, four SLA rows and the guaranteed failure alert.
	// Only the ninth row, the root _error command, needs a free slot.
	count := 8
	want := "root 2016-01-03T00:00:00+00:00 +job^sla+mark\n"
	if limit == 9 {
		count++
		want += "SLA violation\n"
	}
	out := filepath.Join(t.TempDir(), "result")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one&schedule_from=2016-01-03T00:00:00Z", fmt.Sprintf(`schedule: {daily>: '07:00:00'}
_export: {scope: root}
sla:
  duration: '01:00'
  fail: true
  +mark: {sh>: 'echo "$scope $session_time $task_name" >> "%s"'}
_error: {sh>: 'echo "${error.message}" >> "%s"'}
+first: {echo>: start}
+last: {echo>: done}
`, out, out))
		at := f.schedule(t).NextRunTime
		f.s.tick(at)
		f.s.workers.Wait()
		if a := f.attempts(t)[0]; a.Status != "error" || a.CancelRequested || a.SessionTime != "2016-01-03T00:00:00+00:00" {
			t.Fatalf("SLA did not fail scheduled run: %+v", a)
		}
		if due := f.s.attempts[0].tasks.Initial.SLAAt; due == nil || !due.Equal(at.Add(time.Hour)) {
			t.Fatalf("deadline %v not based on delayed run %v", due, at)
		}
		rows := f.taskRows(t, "1")
		if len(rows) != count || rows[2].State != "success" || rows[3].FullName != "+job^sla^alert" || rows[3].State != "success" ||
			rows[4].FullName != "+job^sla^fail" || rows[4].State != "error" || rows[5].FullName != "+job^sla" ||
			*rows[6].ParentID != rows[5].ID || rows[7].FullName != "+job^failure-alert" || rows[7].State != "success" ||
			count == 9 && (rows[8].FullName != "+job^error" || rows[8].State != "success") {
			t.Fatalf("missing or misordered monitor tasks: %+v", rows)
		}
		for i := 3; i < count; i++ {
			if i == 6 { // +mark belongs to ^sla
				continue
			}
			if *rows[i].ParentID != rows[0].ID || len(rows[i].Upstreams) != 0 {
				t.Fatal("alert or handler gated by ordinary work", rows[i])
			}
		}
		manual := decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
		f.finished(t, manual, true)
		decode[backfillResult](t, f.post("1/backfill", `{"fromTime":"2016-01-02T00:00:00Z","count":1,"attemptName":"past","dryRun":false}`), 200)
		f.s.workers.Wait()
		if len(f.taskRows(t, manual.ID)) != 3 || !f.s.attempts[2].info.Success || f.s.attempts[2].tasks.Initial.SLAAt != nil {
			t.Fatal("used logical time or armed a delayed backfill")
		}
	})
	withStore(t, settings, func(f fixture) {
		if len(f.attempts(t)) != 3 || len(f.taskRows(t, "1")) != count {
			t.Fatal("monitor graph changed on recovery")
		}
		checkEffects(t, out, want)
	})
	// Restart just after the monitor is committed, before dispatch. Its
	// rows must still count exactly once when deciding to admit _error.
	cut := forkHistory(t, settings, func(c change) bool { return c.Task != nil && c.Task.Event.State == "sla" })
	withStore(t, cut, func(f fixture) {
		f.s.workers.Wait()
		rows := f.taskRows(t, "1")
		if len(rows) != count || rows[7].FullName != "+job^failure-alert" || rows[7].State != "success" {
			t.Fatalf("changed handler budget after restart: %+v", rows)
		}
		checkEffects(t, out, want+want)
	})
}

func TestSLADuringRetryWait(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.DisableScheduler = true
	var first attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `_retry: {limit: 1, interval: 2}
sla: {duration: '00:00:01', alert: false, fail: true}
+go: {fail>: stop}
`)
		first = decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
		waiting := f.awaitTask(t, first.ID, "+job", "group_retry_waiting")
		f.awaitTask(t, first.ID, "+job^sla^fail", "error")
		root := f.taskRows(t, first.ID)[0]
		if root.State != "group_retry_waiting" || root.RetryAt == nil || !root.RetryAt.Equal(*waiting.RetryAt) {
			t.Fatalf("SLA replaced a pending retry: %+v", root)
		}
		f.finished(t, first, false)
	})
	cut := forkHistory(t, settings, func(c change) bool { return c.Task != nil && c.Task.Event.State == "sla" })
	for range 2 {
		withStore(t, cut, func(f fixture) {
			f.finished(t, first, false)
			rows := f.taskRows(t, first.ID)
			if len(rows) != 6 || rows[0].StateParams.Count != 1 || rows[2].FullName != "+job+go" || rows[2].State != "error" ||
				rows[3].FullName != "+job^sla^fail" || rows[5].FullName != "+job^failure-alert" {
				t.Fatalf("rearmed SLA or lost second generation: %+v", rows)
			}
		})
	}
}

func TestLostSLAReplyStopsPendingRetry(t *testing.T) {
	t.Parallel()
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["task_name"] != "+job^sla^alert" {
			t.Errorf("unexpected alert %v (%v)", body, err)
		}
		sends.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer sink.Close()
	settings := directorySettings(t)
	settings.Timeouts = map[string]string{"notification.type": "http", "notification.http.url": sink.URL}
	var first attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `_retry: {limit: 1, interval: 2}
sla: {duration: '00:00:01'}
+go: {fail>: stop}
`)
		first = decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
		f.awaitTask(t, first.ID, "+job", "group_retry_waiting")
		f.finished(t, first, false)
	})
	withStore(t, settings, func(f fixture) {
		rows := f.taskRows(t, first.ID)
		if sends.Load() != 1 || len(rows) != 5 || rows[0].State != "group_error" || rows[0].RetryAt != nil ||
			rows[1].State != "error" || rows[2].State != "blocked" || rows[2].StartedAt != nil ||
			rows[3].Error.Get("code") != "OUTCOME_UNKNOWN" || f.attempts(t)[0].Status != "error" {
			t.Fatalf("lost reply did not fence the retry: %d %+v", sends.Load(), rows)
		}
	})
}

func TestNotificationCommitBoundaries(t *testing.T) {
	t.Parallel()
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || r.Method != "PUT" || r.Header.Get("X-Example") != "test" ||
			body["session_time"] != "2016-01-01T00:00:00+00:00" || body["timezone"] != "UTC" || body["project_name"] != "demo" ||
			body["session_uuid"] == nil || body["revision"] != "one" || body["attempt_id"] != 1.0 || body["workflow_definition_id"] != 1.0 ||
			!(body["task_name"] == "+job^sla^alert" && body["message"] == "SLA violation" ||
				body["task_name"] == "+job^failure-alert" && body["message"] == "Workflow session attempt failed") {
			t.Errorf("unexpected task notification: %v", body)
		}
		if sends.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer sink.Close()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	settings.Timeouts = map[string]string{"notification.type": "http", "notification.http.url": sink.URL,
		"notification.http.method": "PUT", "notification.http.headers.X-Example": "test", "notification.retries": "1", "notification.min_retry_wait": "0"}
	var first attemptInfo
	var rows []run.TaskState
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "sla: {duration: '00:00', fail: true}\n+go: {echo>: ok}\n")
		first = decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
		f.finished(t, first, false)
		rows = f.taskRows(t, first.ID)
		second := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"again","resume":{"mode":"failed","attemptId":"1"}}`)), 200)
		f.finished(t, second, false)
		got := f.taskRows(t, second.ID)
		if sends.Load() != 3 || len(got) != 6 || got[2].StartedAt != nil || got[5].StartedAt != nil || got[3].State != "error" {
			t.Fatalf("resume resent successes or skipped a failed task: %d %+v", sends.Load(), got)
		}
	})
	for _, tc := range []struct {
		task, state string
		extra       int32
	}{
		{"+job", "sla", 2}, {"+job^sla^alert", "running", 0}, {"+job^sla^alert", "success", 1},
		{"+job", "failing", 1}, {"+job^failure-alert", "running", 0}, {"+job^failure-alert", "success", 0},
	} {
		cut, index := forkTask(t, settings, rows, tc.task, tc.state)
		before := sends.Load()
		for range 2 {
			withStore(t, cut, func(f fixture) {
				f.finished(t, first, false)
				got := f.taskRows(t, first.ID)
				if got[index].ID != rows[index].ID || sends.Load() != before+tc.extra ||
					(tc.state == "running") != (got[index].Error.Get("code") == "OUTCOME_UNKNOWN") {
					t.Fatalf("cut %+v: %d new sends, %+v", tc, sends.Load()-before, got)
				}
			})
		}
	}
}

func TestKillDuringSLANotification(t *testing.T) {
	t.Parallel()
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["task_name"] != "+job^sla^alert" {
			t.Errorf("unexpected alert %v (%v)", body, err)
		}
		sends.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("kill failed to interrupt delivery")
		}
	}))
	defer sink.Close()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	settings.Timeouts = map[string]string{"notification.type": "http", "notification.http.url": sink.URL}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "sla: {duration: '00:00'}\n+wait: {wait>: 30s}\n")
		a := decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
		awaitState(t, func() bool { return sends.Load() > 0 })
		f.awaitTask(t, a.ID, "+job+wait", "running") // queued behind the held request
		f.kill(t, a.ID)
		f.finished(t, a, false)
	})
	withStore(t, settings, func(f fixture) {
		rows := f.taskRows(t, "1")
		if sends.Load() != 1 || len(rows) != 4 || rows[2].State != "canceled" || rows[2].Error.Get("code") != "OUTCOME_UNKNOWN" ||
			f.attempts(t)[0].Status != "killed" {
			t.Fatalf("ambiguous delivery replayed or treated as safe: %d %+v", sends.Load(), rows)
		}
	})

	// A crash before kill was committed is a failure, not a user kill.
	var queued, running bool
	cut := forkHistory(t, settings, func(c change) bool {
		if c.Task != nil {
			queued = queued || c.Task.Event.State == "queued"
			running = running || c.Task.Event.State == "running"
		}
		return queued && running
	})
	for range 2 {
		withStore(t, cut, func(f fixture) {
			f.s.workers.Wait()
			a := f.attempts(t)[0]
			rows := f.taskRows(t, a.ID)
			if !a.Done || a.Status != "error" || a.CancelRequested || sends.Load() != 1 ||
				rows[1].State != "canceled" || rows[1].CancelRequested || rows[2].Error.Get("code") != "OUTCOME_UNKNOWN" {
				t.Fatalf("phantom worker or repeat delivery: %+v %+v", a, rows)
			}
		})
	}
}

func TestUnacknowledgedNotificationIsNotRetried(t *testing.T) {
	t.Parallel()
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["message"] != "report +job+send" {
			t.Errorf("unexpected notification %v (%v)", body, err)
		}
		sends.Add(1)
		panic(http.ErrAbortHandler) // request applied, reply lost
	}))
	defer sink.Close()
	settings := directorySettings(t)
	settings.Timeouts = map[string]string{"notification.type": "http", "notification.http.url": sink.URL, "notification.retries": "2", "notification.min_retry_wait": "0"}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "_retry: 1\n+send: {notify>: 'report ${task_name}', _retry: 1}\n+after: {echo>: wrong}\n")
		f.finished(t, decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200), false)
	})
	withStore(t, settings, func(f fixture) {
		rows := f.taskRows(t, "1")
		if sends.Load() != 1 || len(rows) != 3 || rows[1].Error.Get("code") != "OUTCOME_UNKNOWN" || rows[2].State != "blocked" {
			t.Fatalf("lost reply triggered other work: %d %+v", sends.Load(), rows)
		}
		decode[apiError](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"again","resume":{"mode":"failed","attemptId":"1"}}`)), 400)
	})
}
