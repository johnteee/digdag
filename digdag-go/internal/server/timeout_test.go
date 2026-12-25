package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestTimeoutDuringRetryAndBlockingWait(t *testing.T) {
	t.Parallel()
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method != "PUT" || r.Header.Get("X-Test") != "marker" || r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body["message"] != "Task execution timeout: 2,3" ||
			body["attempt_id"] != 1.0 || body["session_id"] != 1.0 || body["workflow_definition_id"] != 1.0 ||
			body["project_name"] != "demo" || body["revision"] != "one" || body["workflow_name"] != "job" {
			t.Errorf("unexpected timeout notification: %s %+v", r.Method, body)
		}
		if sends.Add(1) == 1 {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(204)
		}
	}))
	defer sink.Close()
	settings := directorySettings(t)
	settings.DisableScheduler = true
	settings.Timeouts = map[string]string{
		"executor.task_ttl": "1m", "executor.attempt_ttl": "1h 30m",
		"notification.type": "http", "notification.http.url": sink.URL, "notification.http.method": "PUT",
		"notification.http.headers.X-Test": "marker", "notification.retries": "1", "notification.min_retry_wait": "0",
	}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `_parallel: true
+wait: {wait>: 15s, blocking: true}
+retry: {sh>: exit 3, _retry: {limit: 3, interval: 15}}
+fast: {echo>: ok}
`)
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		wait := f.awaitTask(t, a.ID, "+job+wait", "running")
		retry := f.awaitTask(t, a.ID, "+job+retry", "retry_waiting")
		f.awaitTask(t, a.ID, "+job+fast", "success")
		first, last := *wait.StartedAt, *retry.StartedAt
		if first.After(last) {
			first, last = last, first
		}
		f.s.reap(first.Add(time.Minute))
		if got := f.attempts(t)[0]; got.CancelRequested || got.Done {
			t.Fatal("inclusive cutoff or use of logical time", got)
		}
		for range 2 {
			f.s.reap(last.Add(time.Minute + time.Second))
		}
		f.finished(t, a, false)
		rows := f.taskRows(t, a.ID)
		if rows[0].State != "canceled" || rows[1].State != "canceled" || rows[2].State != "canceled" || rows[2].StateParams.Count != 1 ||
			rows[2].RetryAt != nil || rows[2].Error.Has("code") || rows[3].State != "success" || rows[3].CancelRequested {
			t.Fatal(rows)
		}
	})
	cut := forkHistory(t, settings, func(c change) bool { return c.Cancel == "1" })
	withStore(t, cut, func(f fixture) {
		f.s.workers.Wait()
		if a := f.attempts(t)[0]; !a.CancelRequested || a.Status != "killed" {
			t.Fatal(a)
		}
	})
	if sends.Load() != 2 {
		t.Fatal("missed, duplicated or replayed a notification", sends.Load())
	}
}

func TestAttemptTimeoutWithoutTaskStart(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	settings.Timeouts = map[string]string{"executor.attempt_ttl": "2m", "executor.task_ttl": "1h"}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+run: {fail>: should not be executed}\n")
		f.s.slots <- struct{}{} // no worker can start an operator
		defer func() { <-f.s.slots }()
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2030-01-01T00:00:00Z","params":{}}`)), 200)
		f.awaitTask(t, a.ID, "+job+run", "running")
		f.s.reap(a.CreatedAt.Add(2 * time.Minute))
		if got := f.attempts(t)[0]; got.CancelRequested || got.Done {
			t.Fatal("inclusive attempt cutoff", got)
		}
		f.s.reap(a.CreatedAt.Add(2*time.Minute + time.Second))
		f.finished(t, a, false)
		if r := f.taskRows(t, a.ID)[1]; r.State != "canceled" || r.StartedAt == nil || r.Error.Has("message") {
			t.Fatal(r)
		}
	})
}

func TestQueuedTaskTimeoutAndRecovery(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	settings.Timeouts = map[string]string{"executor.task_ttl": "1m"}
	out := filepath.Join(t.TempDir(), "effects")
	var a attemptInfo
	var queued time.Time
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", fmt.Sprintf("_parallel: true\n+hold: {wait>: 15s, blocking: true}\n+work: {sh>: 'printf X >> %q'}\n", out))
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.awaitTask(t, a.ID, "+job+hold", "running")
		queued = *f.awaitTask(t, a.ID, "+job+work", "running").StartedAt
		f.s.reap(queued.Add(time.Minute + time.Second))
		f.finished(t, a, false)
		if r := f.taskRows(t, a.ID)[2]; r.State != "canceled" || r.Error.Has("code") {
			t.Fatalf("queue wait mistaken for a command start: %+v", r)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("queued command ran", err)
		}
	})
	// Cut before the cancel, not after the command's durable start.
	// The first invocation blocked the worker; on restart both may run.
	cut := forkHistory(t, settings, func(c change) bool { return c.Task != nil && c.Task.Event.State == "queued" })
	cut.MaxTaskThreads = 2
	cut.Timeouts = map[string]string{"executor.task_ttl": "1h"}
	withStore(t, cut, func(f fixture) {
		awaitState(t, func() bool { b, _ := os.ReadFile(out); return string(b) == "X" })
		r := f.awaitTask(t, a.ID, "+job+work", "success")
		if !r.StartedAt.Equal(queued) {
			t.Fatal("restart reset the queue clock", r)
		}
		f.kill(t, a.ID)
		f.finished(t, a, false)
		checkEffects(t, out, "X")
	})
}

func TestZeroTTLAndAttemptPrecedence(t *testing.T) {
	t.Parallel()
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Message string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Message != "Workflow execution timeout" {
			t.Errorf("expected only the attempt timeout: %+v (%v)", body, err)
		}
		sends.Add(1)
	}))
	defer sink.Close()
	settings := directorySettings(t)
	settings.Timeouts = map[string]string{"executor.attempt_ttl": "0s", "executor.task_ttl": "0s", "notification.type": "http", "notification.http.url": sink.URL}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+watch: {wait>: 15s}\n")
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		r := f.awaitTask(t, a.ID, "+job+watch", "retry_waiting")
		f.s.reap(r.StartedAt.Add(time.Second))
		f.finished(t, a, false)
		if got := f.attempts(t)[0]; got.Status != "killed" || !got.CancelRequested {
			t.Fatal(got)
		}
	})
	if sends.Load() != 1 {
		t.Fatal("expected one notification", sends.Load())
	}
}
