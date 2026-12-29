package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

func directorySettings(t *testing.T) config.Settings {
	return config.Settings{DatabaseDir: t.TempDir(), Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true}
}

func withStore(t *testing.T, settings config.Settings, use func(fixture)) {
	t.Helper()
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	defer s.journal.store.Close()
	defer s.closeServices()
	defer s.workers.Wait()
	s.restart()
	use(fixture{s, s.handler()})
}

func refuseStore(t *testing.T, settings config.Settings, reason string) {
	t.Helper()
	s, err := newServer(t.Context(), settings)
	if err == nil {
		s.journal.store.Close()
		s.closeServices()
		t.Fatalf("opened store despite %s", reason)
	}
	if !strings.Contains(err.Error(), reason) {
		t.Fatalf("expected %q, got %v", reason, err)
	}
}

func checkEffects(t *testing.T, file, want string) {
	t.Helper()
	if got, err := os.ReadFile(file); err != nil || string(got) != want {
		t.Fatalf("effects %q, want %q: %v", got, want, err)
	}
}

func TestPendingBackfillKeepsRevisionAndTimer(t *testing.T) {
	settings := directorySettings(t)
	settings.DisableScheduler = true
	out := filepath.Join(t.TempDir(), "trace")
	const from = "&schedule_from=2030-01-05T00:00:00Z"
	flow := fmt.Sprintf(`schedule: {daily>: '00:00:00'}
+write:
  sh>: |
    echo "old $session_date_compact $last_executed_session_date_compact" >> %q
    test "$session_date_compact" != 20300102
`, out)
	const backfill = `{"fromTime":"2030-01-01T00:00:00Z","count":3,"attemptName":"jan","dryRun":false}`
	var first attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1"+from, flow)
		decode[scheduleSummary](t, f.post("1/disable", ""), 200)
		first = decode[backfillResult](t, f.post("1/backfill", backfill), 200).Attempts[0]
		f.push(t, "demo", "v2"+from, strings.Replace(flow, "old", "new", 1))
	})
	changed := settings
	changed.Params = &config.Object{}
	changed.Params.Set("destination", "changed")
	refuseStore(t, changed, "unfinished attempts")
	withStore(t, settings, func(f fixture) {
		if f.schedule(t).DisabledAt == nil || len(f.attempts(t)) != 3 {
			t.Fatal("lost schedule or delayed chain")
		}
		decode[apiError](t, f.post("1/backfill", backfill), 409)
		if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("disabled scheduler ran delayed work")
		}
	})
	settings.DisableScheduler = false
	const old = "old 20300101 \nold 20300102 20300101\nold 20300103 20300102\n"
	withStore(t, settings, func(f fixture) {
		f.s.workers.Wait()
		rows := f.attempts(t)
		if len(rows) != 3 || !rows[0].Success || !rows[1].Done || rows[1].Success || !rows[2].Success || rows[2].SessionUUID != first.SessionUUID || rows[2].Workflow != first.Workflow {
			t.Fatalf("wrong recovered chain: %+v", rows)
		}
		checkEffects(t, out, old)
		decode[scheduleSummary](t, f.post("1/enable", ""), 200)
		f.s.tick(f.schedule(t).NextRunTime)
	})
	withStore(t, settings, func(f fixture) {
		row := f.schedule(t)
		if row.DisabledAt != nil || row.NextScheduleTime != "2030-01-06T00:00:00+00:00" || len(f.attempts(t)) != 4 {
			t.Fatalf("timer lost its admission: %+v", row)
		}
		f.s.tick(row.NextRunTime)
		f.s.workers.Wait()
		checkEffects(t, out, old+"new 20300105 \nnew 20300106 20300105\n")
	})
}

// Preserve the actual serialized bytes and ID allocations up to a crash
// boundary. Restarting the copy must not require another task invocation
// to reconstruct the prefix.
func forkTask(t *testing.T, settings config.Settings, rows []run.TaskState, task, state string) (config.Settings, int) {
	t.Helper()
	cut := -1
	dst := forkHistory(t, settings, func(c change) bool {
		if c.Task == nil || c.Task.Event.State != state || rows[c.Task.Event.Index].FullName != task {
			return false
		}
		cut = c.Task.Event.Index
		return true
	})
	return dst, cut
}

func forkHistory(t *testing.T, settings config.Settings, stop func(change) bool) config.Settings {
	t.Helper()
	source, err := openDirectory(settings.DatabaseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	settings.DatabaseDir = t.TempDir()
	copyTo, err := openDirectory(settings.DatabaseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer copyTo.Close()
	found := false
	err = source.replay(func(data []byte) error {
		if found {
			return nil
		}
		var c change
		if err := json.Unmarshal(data[:len(data)-sha256.Size], &c); err != nil {
			return err
		}
		found = stop(c)
		return copyTo.append(c.Sequence, data)
	})
	if err != nil || !found {
		t.Fatalf("missing history checkpoint: %v", err)
	}
	return settings
}

// Fork a real journal at each side of a generated task's result commit.
// This exercises the crash boundary without depending on a scheduling race.
func TestInterruptedGeneratedTask(t *testing.T) {
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "effects")
	body := func(extra string) []byte {
		return []byte(fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}%s}`, out, extra))
	}
	var rows []run.TaskState
	var original attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", `+choice:
  if>: true
  _do:
    +write:
      sh>: echo first >> "$out"
+after:
  sh>: echo last >> "$out"
`)
		original = decode[attemptInfo](t, f.request("attempts", body("")), 200)
		f.finished(t, original, true)
		rows = f.s.attempts[0].tasks.Snapshot()
	})
	checkEffects(t, out, "first\nlast\n")
	for _, state := range []string{"running", "success"} {
		dst, cut := forkTask(t, settings, rows, "+job+choice^sub+write", state)
		for range 2 {
			withStore(t, dst, func(f fixture) {
				f.finished(t, original, state == "success")
				dup := decode[attemptInfo](t, f.request("attempts", body("")), 409)
				got := decode[struct{ Tasks []run.TaskState }](t, f.request("attempts/1/tasks", nil), 200).Tasks
				if dup.SessionUUID != original.SessionUUID || len(got) != len(rows) || got[cut].ID != rows[cut].ID || *got[cut].ParentID != *rows[cut].ParentID {
					t.Fatal("recovery changed task or session identity")
				}
				if state == "running" {
					if got[cut].State != "error" || got[cut].Error.Get("code") != "OUTCOME_UNKNOWN" || got[2].State != "blocked" {
						t.Fatalf("ambiguous task: %+v", got)
					}
					for _, selection := range []string{`"mode":"failed"`, `"mode":"from","from":"+after"`} {
						req := body(`,"retryAttemptName":"unsafe","resume":{"attemptId":"1",` + selection + `}`)
						decode[apiError](t, f.sendPost("attempts/preview", string(req)), 400)
						rejection := decode[apiError](t, f.request("attempts", req), 400)
						if !strings.Contains(rejection.Message, "outcome unknown") {
							t.Fatal(rejection)
						}
					}
					checkEffects(t, out, "first\nlast\n")
				} else {
					checkEffects(t, out, "first\nlast\nlast\n")
				}
			})
		}
	}
}

func TestRemoteExecutorHistoryReadableButNotRunnable(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "wrong")
	flow := fmt.Sprintf("+task: {sh>: 'touch %s', ecs: {task_definition_arn: example}}\n", out)
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte(flow), 0600); err != nil {
		t.Fatal(err)
	}
	data := packStored(t, dir)
	withStore(t, settings, func(f fixture) {
		w := f.request("projects?project=new&revision=v1", data)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "ecs") {
			t.Fatalf("accepted remote command: %d %s", w.Code, w.Body)
		}
	})
	// Simulate an archive published before the guard. Replay must not
	// invalidate older history, but it must never authorize a new dispatch.
	appendRevision(t, settings.DatabaseDir, &published{Project: "old", Revision: "v1", Created: now(), Archive: data})
	withStore(t, settings, func(f fixture) {
		d := decode[definition](t, f.request("projects/1/workflows/job", nil), 200)
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"`+string(d.ID)+`","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, false)
		rows := f.taskRows(t, a.ID)
		if rows[1].State != "error" || !strings.Contains(fmt.Sprint(rows[1].Error.Get("message")), "ecs") {
			t.Fatal(rows)
		}
	})
	withStore(t, settings, func(f fixture) {
		if rows := f.attempts(t); len(rows) != 1 || !rows[0].Done || rows[0].Success {
			t.Fatal(rows)
		}
	})
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("executed command from older archive: %v", err)
	}
}

func TestRetryAndHookRecovery(t *testing.T) {
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "trace")
	body := []byte(fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}}`, out))
	var original attemptInfo
	var rows []run.TaskState
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", `_error: {sh>: 'printf E >> "$out"'}
+g:
  _retry: 1
  +first: {sh>: 'printf A >> "$out"'}
  +choose:
    if>: true
    _do: {sh>: 'printf B >> "$out"'}
    _check: {sh>: 'printf C >> "$out"; exit 4', _retry: 1}
    _error: {sh>: 'printf D >> "$out"'}
  +blocked: {sh>: 'printf X >> "$out"'}
`)
		original = decode[attemptInfo](t, f.request("attempts", body), 200)
		f.finished(t, original, false)
		rows = f.s.attempts[0].tasks.Snapshot()
	})
	const trace = "ABCCDABCCDE"
	checkEffects(t, out, trace)
	for _, tc := range []struct{ name, state, remaining string }{
		{"+g+choose", "planned", "BCCDABCCDE"},
		{"+g+choose^check", "retry_waiting", "CDABCCDE"},
		{"+g+choose", "handling", "DABCCDE"},
		{"+g+choose^error", "success", "ABCCDE"},
		{"+g", "group_retry_waiting", "ABCCDE"},
		{"+g", "planned", "ABCCDE"},
		{"+g+choose^check", "running", ""},
		{"+g+choose^error", "running", ""},
	} {
		t.Run(tc.name+"/"+tc.state, func(t *testing.T) {
			dst, cut := forkTask(t, settings, rows, "+job"+tc.name, tc.state)
			before, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				withStore(t, dst, func(f fixture) {
					f.finished(t, original, false)
					got := decode[struct{ Tasks []run.TaskState }](t, f.request("attempts/1/tasks", nil), 200).Tasks
					checkEffects(t, out, string(before)+tc.remaining)
					if tc.state == "running" {
						if got[cut].Error.Get("code") != "OUTCOME_UNKNOWN" || got[1].StateParams.Count != 0 || got[0].State != "group_error" {
							t.Fatalf("retried an interrupted hook: %+v", got)
						}
						return
					}
					if len(got) != len(rows) || got[1].StateParams.Count != 1 {
						t.Fatalf("lost a generation: %+v", got)
					}
					for i, r := range got {
						want := rows[i]
						if r.ID != want.ID || r.FullName != want.FullName || r.State != want.State || r.StateParams != want.StateParams || r.RetryAt != nil {
							t.Fatalf("task %d: %+v, want %+v", i, r, want)
						}
					}
				})
			}
		})
	}
}

func TestDisabledEdgesAndHookHistory(t *testing.T) {
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "trace")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `+a: {echo>: A}
+b: {_background: true, echo>: B}
+d: {_disable: true, _background: true, _export: {v: hidden}, fail>: ignored}
+g:
  _parallel: {limit: 2}
  +first: {echo>: first}
  +off: {_disable: 1, _after: [+missing], +hidden: {fail>: ignored}}
  +last:
    _after: [+off]
    _export: {_check: {+one: {sh>: 'printf A >> "$out"'}}}
    _check: {+two: {sh>: 'printf B >> "$out"'}}
    sh>: printf X >> "$out"
`)
		body := fmt.Appendf(nil, `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}}`, out)
		f.finished(t, decode[attemptInfo](t, f.request("attempts", body), 200), true)
	})
	withStore(t, settings, func(f fixture) {
		rows := decode[struct{ Tasks []run.TaskState }](t, f.request("attempts/1/tasks", nil), 200).Tasks
		checkEffects(t, out, "XAB")
		if len(rows) != 11 || rows[3].FullName != "+job+d" || rows[6].FullName != "+job+g+off" {
			t.Fatalf("unexpected graph: %+v", rows)
		}
		for _, r := range []run.TaskState{rows[3], rows[6]} {
			if !r.Group || r.State != "success" || r.StartedAt != nil || r.Config.Get("_disable") != true || len(r.Config.Fields) != 1 || len(r.Export.Fields) != 0 {
				t.Fatalf("disabled node was executed or retained hidden settings: %+v", r)
			}
		}
		for _, edge := range []struct {
			index int
			want  string
		}{
			{3, rows[1].ID + "," + rows[2].ID}, {4, rows[3].ID}, {6, ""}, {7, rows[5].ID + "," + rows[6].ID}, {10, rows[9].ID},
		} {
			if strings.Join(rows[edge.index].Upstreams, ",") != edge.want {
				t.Fatalf("wrong dependencies: %+v", rows[edge.index])
			}
		}
		local, _ := rows[7].Config.Nested("_check")
		exported, _ := rows[7].Export.Nested("_check")
		if local == nil || exported == nil || !local.Has("+two") || local.Has("+one") || !exported.Has("+one") || exported.Has("+two") {
			t.Fatal("the effective check replaced its source declarations")
		}
	})
}

func TestExportedRetryRecovery(t *testing.T) {
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "trace")
	var a attemptInfo
	var rows []run.TaskState
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `+g:
  _export: {_retry: 1, _error: {sh>: 'printf H >> "$out"'}}
  +write: {sh>: 'printf T >> "$out"; exit 7'}
+after: {sh>: 'printf X >> "$out"'}
`)
		body := fmt.Appendf(nil, `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}}`, out)
		a = decode[attemptInfo](t, f.request("attempts", body), 200)
		f.finished(t, a, false)
		rows = f.s.attempts[0].tasks.Snapshot()
	})
	checkEffects(t, out, "TTTTH")
	if len(rows) != 7 || rows[1].StateParams.Count != 1 || rows[2].StateParams.Count != 1 || rows[4].StateParams.Count != 1 ||
		rows[2].Config.Has("_retry") || rows[4].ID == rows[2].ID || rows[3].State != "blocked" {
		t.Fatalf("incorrect retry generations: %+v", rows)
	}
	for _, tc := range []struct{ task, state, suffix string }{
		{"+job+g+write", "retry_waiting", "TTTH"},
		{"+job+g", "group_retry_waiting", "TTH"},
		{"+job+g+write", "running", ""},
	} {
		t.Run(tc.state, func(t *testing.T) {
			dst, cut := forkTask(t, settings, rows, tc.task, tc.state)
			before, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				withStore(t, dst, func(f fixture) {
					f.finished(t, a, false)
					checkEffects(t, out, string(before)+tc.suffix)
					got := f.s.attempts[0].tasks.Snapshot()
					if tc.state == "running" && got[cut].Error.Get("code") != "OUTCOME_UNKNOWN" {
						t.Fatalf("lost ambiguous effect: %+v", got[cut])
					}
				})
			}
		})
	}
}

func TestGroupRetryHistoryAndResume(t *testing.T) {
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "trace")
	body := func(extra string) []byte {
		return []byte(fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}%s}`, out, extra))
	}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `+g:
  _retry: 1
  +first: {sh>: 'printf A >> "$out"'}
  +gate:
    sh>: printf B >> "$out"; test -f "$out.ready" || { touch "$out.ready"; exit 3; }
    _error: {sh>: 'printf E >> "$out"'}
+after: {sh>: 'printf C >> "$out"'}
`)
		first := decode[attemptInfo](t, f.request("attempts", body("")), 200)
		f.finished(t, first, true)
		checkEffects(t, out, "ABEABC")
	})
	withStore(t, settings, func(f fixture) {
		rows := f.s.attempts[0].tasks.Snapshot()
		if len(rows) != 8 || rows[1].StateParams.Count != 1 || rows[3].State != "error" || rows[7].State != "success" ||
			rows[3].FullName != rows[7].FullName || rows[3].ID == rows[7].ID || rows[3].Upstreams[0] != rows[2].ID ||
			rows[7].Upstreams[0] != rows[6].ID || *rows[5].ParentID != rows[3].ID {
			t.Fatalf("lost old task or reused its dependency edges: %+v", rows)
		}
		for _, pattern := range []string{"+gate", "+after"} {
			// Even a unique target needs an unambiguous source graph.
			req := body(fmt.Sprintf(`,"retryAttemptName":"later","resume":{"mode":"from","attemptId":"1","from":%q}`, pattern))
			decode[apiError](t, f.request("attempts", req), 500)
		}
		checkEffects(t, out, "ABEABC")
		next := decode[attemptInfo](t, f.request("attempts", body(`,"retryAttemptName":"later"`)), 200)
		f.finished(t, next, true)
		checkEffects(t, out, "ABEABCABC")
	})
	withStore(t, settings, func(f fixture) {
		if len(f.attempts(t)) != 2 || f.s.attempts[1].tasks.Snapshot()[2].StartedAt == nil {
			t.Fatal("rejected selection reserved an attempt or changed the full retry")
		}
		checkEffects(t, out, "ABEABCABC")
	})
}

func TestLiteralTaskRetryAfterRestart(t *testing.T) {
	settings := directorySettings(t)
	settings.TaskLog, settings.LogSplitSize = t.TempDir(), 4096
	out := filepath.Join(t.TempDir(), "trace")
	body := func(extra string) []byte {
		return fmt.Appendf(nil, `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}%s}`, out, extra)
	}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `+g:
  _parallel: true
  +first: {sh>: 'printf A >> "$out"'}
  +b^c: {_after: ['+first'], sh>: 'printf B >> "$out"'}
+other:
  +b^c: {sh>: 'printf C >> "$out"'}
`)
		f.finished(t, decode[attemptInfo](t, f.request("attempts", body("")), 200), true)
		checkEffects(t, out, "ABC")
	})
	withStore(t, settings, func(f fixture) {
		from := func(pattern string) []byte {
			return body(fmt.Sprintf(`,"retryAttemptName":"again","resume":{"mode":"from","attemptId":"1","from":%q}`, pattern))
		}
		for pattern, status := range map[string]int{"+": 500, "b^c": 500, "+b^": 500, "+b^c": 400, "^c": 400, "+missing": 400} {
			decode[apiError](t, f.request("attempts", from(pattern)), status)
		}
		a := decode[attemptInfo](t, f.request("attempts", from("+g+b^c")), 200)
		f.finished(t, a, true)
		if a.Index != 2 {
			t.Fatalf("failed selections reserved an attempt: %+v", a)
		}
		checkEffects(t, out, "ABCBC")
	})
	withStore(t, settings, func(f fixture) {
		const name = "+job+g+b^c"
		rows := f.s.attempts[1].tasks.Snapshot()
		if rows[2].StartedAt != nil || rows[3].StartedAt == nil || rows[3].FullName != name ||
			*rows[3].ParentID != rows[1].ID || len(rows[3].Upstreams) != 1 || rows[3].Upstreams[0] != rows[2].ID {
			t.Fatalf("wrong reuse or dependencies: %+v", rows)
		}
		files := f.logs(t, "2", name)
		if len(files) != 1 || files[0].TaskName != name || !strings.Contains(f.logText(t, "2", files[0], false), name) {
			t.Fatalf("wrong task log: %+v", files)
		}
		checkEffects(t, out, "ABCBC")
	})
}

func TestDeclaredAndGeneratedNamesakeHistory(t *testing.T) {
	settings := directorySettings(t)
	const base = `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}`
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `+g:
  +b:
    echo>: producer
    _check: {echo>: generated}
  +b^check: {echo>: declared}
+gate: {fail>: stop}
`)
		f.finished(t, decode[attemptInfo](t, f.request("attempts", []byte(base+`}`)), 200), false)
	})
	withStore(t, settings, func(f fixture) {
		rows := f.s.attempts[0].tasks.Snapshot()
		declared, generated := rows[3], rows[5]
		if declared.FullName != "+job+g+b^check" || generated.FullName != declared.FullName || declared.ID == generated.ID ||
			*declared.ParentID != rows[1].ID || *generated.ParentID != rows[2].ID || declared.State != "success" || generated.State != "success" {
			t.Fatalf("lost namesake: %+v", rows)
		}
		for _, resume := range []string{`{"mode":"failed","attemptId":"1"}`, `{"mode":"from","attemptId":"1","from":"+gate"}`} {
			decode[apiError](t, f.request("attempts", []byte(base+`,"retryAttemptName":"again","resume":`+resume+`}`)), 500)
		}
		if len(f.attempts(t)) != 1 {
			t.Fatal("ambiguous source started a retry")
		}
	})
}

func TestRetryPreviewNamesakes(t *testing.T) {
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "trace")
	request := func(w id, extra string) string {
		return fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q,"x":"PRIVATE_PARAM"}%s}`, w, out, extra)
	}
	const retry = `,"retryAttemptName":"fix","resume":{"mode":"failed","attemptId":"1"}`
	const check = "+job+g+b^check"
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "old", `+g:
  +b:
    echo>: PRIVATE_COMMAND
    _check:
      +leaf: {sh>: 'printf C >> "$out"'}
  +b^check:
    +leaf: {sh>: 'printf U >> "$out"; exit 1'}
+after: {fail>: stopped}
`)
		f.finished(t, decode[attemptInfo](t, f.request("attempts", []byte(request("1", ""))), 200), false)
		f.push(t, "demo", "new", `+g:
  +b^check:
    +leaf: {sh>: 'printf U >> "$out"'}
+after: {sh>: 'printf D >> "$out"'}
`)
	})
	withStore(t, settings, func(f fixture) {
		rows := f.taskRows(t, "1")
		// The parent full names also collide. Only the actual edges identify
		// which leaf failed and which result will be copied.
		for _, wid := range []id{"1", "2"} {
			w := f.sendPost("attempts/preview", request(wid, retry))
			plan := decode[retryPreview](t, w, 200)
			if strings.Contains(w.Body.String(), "PRIVATE_") || plan.WorkflowID != wid || plan.SourceAttemptID != "1" {
				t.Fatalf("unexpected preview: %s", w.Body)
			}
			found := false
			for _, c := range plan.Candidates {
				if c.FullName == check+"+leaf" {
					found = true
					if c.TaskID != rows[7].ID || c.ParentID != rows[6].ID || c.GeneratedRoot != check ||
						!c.OriginChanged || c.TargetType != "sh" || len(c.RuntimeMatches) != 0 || len(c.Failures) != 1 ||
						c.Failures[0].TaskID != rows[4].ID || c.Failures[0].ParentID != rows[3].ID ||
						c.Failures[0].State != "error" || !c.Failures[0].DifferentOrigin {
						t.Fatalf("masked failure not identified: %+v", c)
					}
				}
			}
			if !found {
				t.Fatalf("missing leaf in %+v", plan)
			}
		}
		decode[apiError](t, f.sendPost("attempts/preview", request("2", `,"retryAttemptName":"fix","resume":{"mode":"from","attemptId":"1","from":"+after"}`)), 500)
		if len(f.attempts(t)) != 1 {
			t.Fatal("preview admitted work")
		}
		checkEffects(t, out, "CU")
	})
	withStore(t, settings, func(f fixture) {
		// Even across restart the name is free. The real retry retains the
		// full-name rule, skipping U despite its earlier failure.
		body := request("2", retry)
		second := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, second, true)
		if second.ID != "2" || f.taskRows(t, second.ID)[3].StartedAt != nil {
			t.Fatal("preview affected the real retry")
		}
		checkEffects(t, out, "CUD")
		conflict := f.sendPost("attempts/preview", body)
		decode[apiError](t, conflict, 409)
		if strings.Contains(conflict.Body.String(), "PRIVATE_") {
			t.Fatal("preview returned the conflicting attempt's parameters")
		}
	})
}

func TestRetryPreviewRuntimeMatches(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "one", `+g:
  +b^check: {echo>: literal}
  +b^checklist: {echo>: different}
  +p^sub:
    +leaf^x: {echo>: literal}
  +branch: {echo>: leaf}
+stop: {fail>: stopped}
`)
	const base = `{"sessionTime":"2016-01-01T00:00:00Z","params":{},"workflowId":`
	f.finished(t, decode[attemptInfo](t, f.request("attempts", []byte(base+`"1"}`)), 200), false)
	f.push(t, "demo", "two", `+g:
  +b:
    echo>: ${not_evaluated}
    _check: {echo>: generated}
  +b^check: {echo>: retained}
  +p:
    if>: true
    _do:
      +leaf^x: {echo>: generated}
  +branch:
    +added: {echo>: added}
`)
	const payload = base + `"2","retryAttemptName":"new"`
	plan := decode[retryPreview](t, f.sendPost("attempts/preview", payload+`,"resume":{"mode":"failed","attemptId":"1"}}`), 200)
	seen := 0
	for _, c := range plan.Candidates {
		switch c.FullName {
		case "+job+g+b^check":
			if c.GeneratedRoot != "" || c.OriginChanged || c.TargetType != "echo" || len(c.RuntimeMatches) != 1 ||
				c.RuntimeMatches[0].Root != c.FullName || !c.RuntimeMatches[0].OriginChanged {
				t.Fatalf("missed conditional alias alongside static match: %+v", c)
			}
			seen++
		case "+job+g+b^checklist":
			if c.TargetType != "" || len(c.RuntimeMatches) != 0 {
				t.Fatalf("matched a partial task name: %+v", c)
			}
			seen++
		case "+job+g+p^sub+leaf^x":
			if c.TargetType != "" || len(c.RuntimeMatches) != 1 || c.RuntimeMatches[0].Root != "+job+g+p^sub" || !c.RuntimeMatches[0].OriginChanged {
				t.Fatalf("lost literal caret under a possible expansion: %+v", c)
			}
			seen++
		case "+job+g+branch":
			if !c.OriginChanged || c.SourceType != "echo" || c.TargetType != "group" {
				t.Fatalf("missed changed task role: %+v", c)
			}
			seen++
		}
	}
	if seen != 4 {
		t.Fatalf("missing candidates: %+v", plan)
	}
	all := decode[retryPreview](t, f.sendPost("attempts/preview", payload+`}`), 200)
	if all.Mode != "all" || len(all.Candidates) != 0 || len(f.attempts(t)) != 1 {
		t.Fatalf("unexpected full retry: %+v", all)
	}
}

func TestResumeUsesAllSuccessfulGenerations(t *testing.T) {
	for _, tc := range []struct {
		name, first, original, resumed string
		status                         int
	}{
		{"unique earlier success", `test ! -f "$out.once" && touch "$out.once"`, "ABA", "ABABC", 200},
		{"duplicate successes", "true", "ABAB", "ABAB", 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := directorySettings(t)
			out := filepath.Join(t.TempDir(), "trace")
			body := func(extra string) []byte {
				return []byte(fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}%s}`, out, extra))
			}
			withStore(t, settings, func(f fixture) {
				f.push(t, "demo", "one", `+g:
  _retry: 1
  +first: {sh>: 'printf A >> "$out"; `+tc.first+`'}
  +gate: {sh>: 'printf B >> "$out"; test -f "$out.go"'}
+after: {sh>: 'printf C >> "$out"'}
`)
				first := decode[attemptInfo](t, f.request("attempts", body("")), 200)
				f.finished(t, first, false)
				checkEffects(t, out, tc.original)
			})
			if err := os.WriteFile(out+".go", nil, 0600); err != nil {
				t.Fatal(err)
			}
			withStore(t, settings, func(f fixture) {
				req := body(`,"retryAttemptName":"later","resume":{"mode":"failed","attemptId":"1"}`)
				plan := decode[retryPreview](t, f.sendPost("attempts/preview", string(req)), tc.status)
				if tc.status == 200 {
					if len(plan.Candidates) == 0 || plan.Candidates[0].FullName != "+job+g+first" || plan.Candidates[0].OriginChanged ||
						len(plan.Candidates[0].Failures) != 1 || plan.Candidates[0].Failures[0].DifferentOrigin {
						t.Fatalf("group retry mistaken for a different origin: %+v", plan)
					}
				}
				w := f.request("attempts", req)
				if tc.status == 200 {
					f.finished(t, decode[attemptInfo](t, w, 200), true)
				} else {
					decode[apiError](t, w, tc.status)
				}
			})
			withStore(t, settings, func(f fixture) {
				if tc.status == 200 {
					if len(f.attempts(t)) != 2 || f.s.attempts[1].tasks.Snapshot()[2].StartedAt != nil {
						t.Fatal("lost prior success on replay")
					}
				} else if len(f.attempts(t)) != 1 {
					t.Fatal("created an attempt despite ambiguous successes")
				}
				checkEffects(t, out, tc.resumed)
			})
		})
	}
}

func TestGroupRetryCannotExceedTaskBudget(t *testing.T) {
	settings := directorySettings(t)
	settings.MaxWorkflowTasks = 3
	out := filepath.Join(t.TempDir(), "trace")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", fmt.Sprintf("+g:\n  _retry: 2\n  +write: {sh>: 'printf X >> %q; exit 1'}\n", out))
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, false)
	})
	withStore(t, settings, func(f fixture) {
		rows := f.s.attempts[0].tasks.Snapshot()
		if len(rows) != 4 || rows[1].State != "group_error" || rows[1].RetryAt != nil ||
			rows[3].FullName != "+job^failure-alert" || rows[3].State != "success" {
			t.Fatalf("invalid exhausted group: %+v", rows)
		}
		checkEffects(t, out, "X")
	})
}

func TestDirectoryOwnershipAndIntegrity(t *testing.T) {
	settings := directorySettings(t)
	path := func(name string) string { return filepath.Join(settings.DatabaseDir, name) }
	if err := os.WriteFile(path("digdag.mv.db"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, settings, "unrecognized")
	checkEffects(t, path("digdag.mv.db"), "other")
	if files, err := os.ReadDir(settings.DatabaseDir); err != nil || len(files) != 1 {
		t.Fatal("modified foreign history")
	}
	settings = directorySettings(t)
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	const secret = "private-fixture-value"
	withStore(t, settings, func(f fixture) {
		// Model a child between fork and exec through the subsequent reopens.
		fd, err := syscall.Dup(int(f.s.journal.store.(*directory).dir.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		syscall.CloseOnExec(fd)
		t.Cleanup(func() { syscall.Close(fd) })
		refuseStore(t, settings, "lock")
		f.push(t, "demo", "v1", "+ok: {echo>: ok}\n")
		for _, key := range []string{"access_key_id", "secret_access_key"} {
			decode[struct{}](t, f.request("projects/1/secrets/aws.s3."+key, []byte(`{"value":"`+secret+`"}`)), 200)
		}
	})
	data, err := os.ReadFile(path(logName))
	if err != nil || bytes.Contains(data, []byte(secret)) || bytes.Contains(data, []byte(settings.EncryptionKey)) {
		t.Fatal("missing log or unsealed project credential")
	}
	wrong := settings
	wrong.EncryptionKey = "AQAAAAAAAAAAAAAAAAAAAA=="
	refuseStore(t, wrong, "secret-encryption-key")
	if err := os.WriteFile(path(logName), append(data, []byte("incomplete uncommitted tail")...), 0600); err != nil {
		t.Fatal(err)
	}
	withStore(t, settings, func(f fixture) {
		access, key, err := f.s.credentials("1")
		if err != nil || string(key) != secret || string(access) != secret {
			t.Fatal("project credentials not recovered")
		}
		f.push(t, "demo", "v2", "+ok: {echo>: new}\n")
	})
	withStore(t, settings, func(f fixture) {
		if p := decode[projectInfo](t, f.request("projects/1", nil), 200); p.Revision != "v2" {
			t.Fatal(p)
		}
	})
	data, err = os.ReadFile(path(logName))
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 1
	if err := os.WriteFile(path(logName), data, 0600); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, settings, "damaged")
	if err := os.Truncate(path(logName), int64(len(data)-1)); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, settings, "damaged")
}

func TestStorageFailureStopsDispatch(t *testing.T) {
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "unexpected")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", fmt.Sprintf("+task:\n  sh>: touch %q\n", out))
		if err := f.s.journal.store.(*directory).log.Close(); err != nil {
			t.Fatal(err)
		}
		decode[apiError](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 503)
		decode[apiError](t, f.request("attempts", nil), 503)
	})
	withStore(t, settings, func(f fixture) {
		if len(f.attempts(t)) != 0 {
			t.Fatal("partial admission recovered")
		}
		if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("command ran without a committed admission")
		}
	})
}
