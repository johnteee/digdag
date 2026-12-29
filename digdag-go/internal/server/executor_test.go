package server

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func stopHeld(f fixture) {
	f.s.mu.Lock()
	for _, stop := range f.s.executing {
		stop()
	}
	f.s.mu.Unlock()
	f.s.workers.Wait()
}

func TestHeldGroupStates(t *testing.T) {
	const flow = `+first:
  +inner:
    +leaf: {echo>: running}
+later:
  +second: {echo>: blocked}
`
	for _, tc := range []struct {
		name, branch, leaf string
	}{
		{"agent disabled", "planned", "running"},
		{"executor disabled", "blocked", "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := directorySettings(t)
			settings.DisableLocalAgent = tc.leaf == "running"
			settings.DisableExecutor = !settings.DisableLocalAgent
			var started attemptInfo
			check := func(f fixture, canceled bool) {
				t.Helper()
				rows := f.taskRows(t, started.ID)
				want := []string{"planned", tc.branch, tc.branch, tc.leaf, "blocked", "blocked"}
				if len(rows) != len(want) {
					t.Fatalf("held tasks: %+v", rows)
				}
				for i, row := range rows {
					if row.State != want[i] || row.CancelRequested != canceled || (row.StartedAt != nil) != (want[i] == "running") {
						t.Fatalf("%s: got %+v, want %s, cancelRequested=%t", row.FullName, row, want[i], canceled)
					}
				}
			}
			withStore(t, settings, func(f fixture) {
				defer stopHeld(f)
				f.push(t, "demo", "one", flow)
				started = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
				f.awaitTask(t, started.ID, "+job+first+inner+leaf", tc.leaf)
				check(f, false)
				f.kill(t, started.ID)
				check(f, true)
			})
			withStore(t, settings, func(f fixture) {
				defer stopHeld(f)
				check(f, true)
			})
		})
	}
}

func TestDisableLocalAgentHoldsQueuedWork(t *testing.T) {
	settings := directorySettings(t)
	settings.DisableScheduler = true
	settings.DisableLocalAgent = true
	out := filepath.Join(t.TempDir(), "marker")
	flow := fmt.Sprintf("+mark:\n  sh>: echo ran > %q\n", out)
	var started attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", flow)
		started = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		row := f.awaitTask(t, started.ID, "+job+mark", "running")
		if row.StartedAt == nil {
			t.Fatal("queued task has no start time")
		}
		got := decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200)
		if got.Done || got.Status != "running" {
			t.Fatalf("attempt finished without an agent: %+v", got)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("disabled agent ran the command")
		}
		f.kill(t, started.ID)
		got = decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200)
		if got.Done || !got.CancelRequested || got.Status != "running" {
			t.Fatalf("kill finished a held attempt: %+v", got)
		}
		if row = f.taskRows(t, started.ID)[1]; row.State != "running" || !row.CancelRequested {
			t.Fatalf("held task after kill: %+v", row)
		}
		stopHeld(f)
	})
	withStore(t, settings, func(f fixture) {
		got := decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200)
		if got.Done || !got.CancelRequested {
			t.Fatalf("restart lost the held kill: %+v", got)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("restart with a disabled agent ran the command")
		}
		stopHeld(f)
	})
	settings.DisableLocalAgent = false
	withStore(t, settings, func(f fixture) {
		f.s.workers.Wait()
		got := decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200)
		if !got.Done || got.Success || got.Status != "killed" || !got.CancelRequested {
			t.Fatalf("restart with an agent did not honor the kill: %+v", got)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("killed recovery ran the command")
		}
	})
}

func TestDisableLocalAgentRestartRunsHeldWork(t *testing.T) {
	settings := directorySettings(t)
	settings.DisableScheduler = true
	settings.DisableLocalAgent = true
	out := filepath.Join(t.TempDir(), "marker")
	flow := fmt.Sprintf("+mark:\n  sh>: echo ran > %q\n", out)
	var started attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", flow)
		started = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.awaitTask(t, started.ID, "+job+mark", "running")
		stopHeld(f)
	})
	settings.DisableLocalAgent = false
	withStore(t, settings, func(f fixture) {
		f.finished(t, started, true)
		data, err := os.ReadFile(out)
		if err != nil || string(data) != "ran\n" {
			t.Fatalf("restart did not run held work: %q %v", data, err)
		}
	})
}

func TestDisableExecutorLoopHoldsAdmission(t *testing.T) {
	settings := directorySettings(t)
	settings.DisableExecutor = true
	out := filepath.Join(t.TempDir(), "marker")
	flow := fmt.Sprintf("schedule: {daily>: '00:00:00'}\n+mark:\n  sh>: echo ran > %q\n", out)
	var started attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one&schedule_from=2016-01-01T00:00:00Z", flow)
		f.s.tick(time.Date(2016, 1, 1, 0, 0, 0, 0, time.UTC))
		rows := f.attempts(t)
		if len(rows) != 1 || rows[0].Done || rows[0].Status != "running" {
			t.Fatalf("schedule did not admit: %+v", rows)
		}
		started = rows[0]
		tasks := f.taskRows(t, started.ID)
		if len(tasks) != 2 || tasks[1].State != "blocked" || tasks[1].StartedAt != nil {
			t.Fatalf("executor dispatched tasks: %+v", tasks)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("disabled executor ran the command")
		}
		f.kill(t, started.ID)
		got := decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200)
		if got.Done || !got.CancelRequested {
			t.Fatalf("kill finished an undispatched attempt: %+v", got)
		}
		f.s.reap(started.CreatedAt.Add(48 * time.Hour))
		if got = decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200); got.Done {
			t.Fatal("disabled executor applied a timeout")
		}
	})
	withStore(t, settings, func(f fixture) {
		got := decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200)
		if got.Done || !got.CancelRequested {
			t.Fatalf("restart lost the held attempt: %+v", got)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("restart with a disabled executor ran the command")
		}
	})
	settings.DisableExecutor = false
	withStore(t, settings, func(f fixture) {
		f.s.workers.Wait()
		got := decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200)
		if !got.Done || got.Success || got.Status != "killed" {
			t.Fatalf("restart with an executor did not honor the kill: %+v", got)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("killed recovery ran the command")
		}
	})
}

func TestDisableLocalAgentTimeoutRequestsKill(t *testing.T) {
	settings := directorySettings(t)
	settings.DisableScheduler = true
	settings.DisableLocalAgent = true
	settings.Timeouts = map[string]string{"executor.task_ttl": "1s", "executor.attempt_ttl": "1h", "executor.ttl_reaping_interval": "1s"}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+hold:\n  wait>: 30s\n")
		started := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		row := f.awaitTask(t, started.ID, "+job+hold", "running")
		f.s.reap(row.StartedAt.Add(2 * time.Second))
		got := decode[attemptInfo](t, f.request("attempts/"+string(started.ID), nil), 200)
		if got.Done || !got.CancelRequested || got.Status != "running" {
			t.Fatalf("timeout finished a held attempt: %+v", got)
		}
		stopHeld(f)
	})
}

func TestDisableExecutorBackfillKeepsDelayedAttempt(t *testing.T) {
	settings := directorySettings(t)
	settings.DisableExecutor = true
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one&schedule_from=2291-02-06T00:00:00Z", "schedule: {daily>: '00:00:00'}\n+hold: {wait>: 5s}\n")
		result := decode[backfillResult](t, f.post("1/backfill", `{"fromTime":"2016-01-01T00:00:00Z","count":2,"attemptName":"later","dryRun":false}`), 200)
		if len(result.Attempts) != 2 {
			t.Fatalf("backfill: %+v", result)
		}
		first, second := result.Attempts[0], result.Attempts[1]
		if tasks := f.taskRows(t, first.ID); len(tasks) != 2 || tasks[1].State != "blocked" {
			t.Fatalf("first backfill tasks: %+v", tasks)
		}
		if tasks := f.taskRows(t, second.ID); len(tasks) != 0 {
			t.Fatalf("delayed backfill dispatched: %+v", tasks)
		}
		decode[apiError](t, f.sendPost("attempts/"+string(second.ID)+"/kill", "{}"), 409)
	})
}
