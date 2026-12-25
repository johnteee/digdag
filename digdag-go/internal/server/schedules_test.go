package server

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func (f fixture) post(path, body string) *httptest.ResponseRecorder {
	return f.sendPost("schedules/"+path, body)
}

func (f fixture) sendPost(path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://127.0.0.1/api/"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

func (f fixture) schedule(t *testing.T) scheduleInfo {
	t.Helper()
	return decode[scheduleInfo](t, f.request("schedules/1", nil), 200)
}

func (f fixture) attempts(t *testing.T) []attemptInfo {
	t.Helper()
	return decode[struct{ Attempts []attemptInfo }](t, f.request("attempts?include_retried=true", nil), 200).Attempts
}

func TestScheduleRevisionAndControls(t *testing.T) {
	f := startFixture(t)
	const from = "&schedule_from=2291-02-06T10:00:00Z"
	dir := t.TempDir()
	push := func(label, contents string, status int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		data, err := pack(dir)
		if err != nil {
			t.Fatal(err)
		}
		w := f.request("projects?project=p&revision="+label, data)
		if w.Code != status {
			t.Fatalf("push %s: %d %s", label, w.Code, w.Body)
		}
	}
	fixtureFile := func(name string) string {
		b, err := os.ReadFile("../../../digdag-tests/src/test/resources/acceptance/schedule/" + name + ".dig")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	push("v1"+from, fixtureFile("daily10"), 200)
	first := f.schedule(t)
	if first.NextScheduleTime != "2291-02-06T00:00:00+00:00" || first.NextRunTime.Format(time.RFC3339) != "2291-02-06T10:00:00Z" {
		t.Fatalf("wrong first slot %+v", first)
	}
	push("bad&schedule_from=tomorrow", fixtureFile("hourly9"), 400)
	push("bad&clear_schedule=missing", fixtureFile("hourly9"), 400)
	push("bad", fixtureFile("invalid_schedule"), 400)
	if got := f.schedule(t); got != first {
		t.Fatalf("failed push changed schedule %+v", got)
	}
	off := decode[scheduleSummary](t, f.post("1/disable", ""), 200)
	push("v2&schedule_from=2291-02-09T00:00:00Z", fixtureFile("hourly9"), 200)
	row := f.schedule(t)
	if row.DisabledAt == nil || off.DisabledAt == nil || !row.DisabledAt.Equal(*off.DisabledAt) || row.Workflow.ID == first.Workflow.ID || row.NextRunTime.Format(time.RFC3339) != "2291-02-09T00:09:00Z" {
		t.Fatalf("invalid revision update: %+v", row)
	}
	f.s.tick(row.NextRunTime)
	decode[apiError](t, f.post("1/enable", `{"skipSchedule":true,"nextTime":"2291-02-09T00:00:00"}`), 409)
	if len(f.attempts(t)) != 0 || f.schedule(t).DisabledAt == nil {
		t.Fatal("disabled schedule fired or failed skip enabled it")
	}
	on := decode[scheduleSummary](t, f.post("1/enable", `{"skipSchedule":true,"nextTime":"2291-02-10T00:01:00"}`), 200)
	if on.DisabledAt != nil || on.NextScheduleTime != "2291-02-10T00:00:00+00:00" {
		t.Fatal(on)
	}
	const skip = `{"fromTime":"2291-02-10T00:00:00Z","count":3,"nextRunTime":"2291-02-10T05:00:00Z","dryRun":true}`
	dry := decode[scheduleSummary](t, f.post("1/skip", skip), 200)
	if dry.NextRunTime.Hour() != 5 || dry.NextScheduleTime != "2291-02-10T03:00:00+00:00" || f.schedule(t) != on.scheduleInfo {
		t.Fatalf("dry skip: %+v", dry)
	}
	decode[scheduleSummary](t, f.post("1/skip", strings.Replace(skip, "true", "false", 1)), 200)
	if f.schedule(t) != dry.scheduleInfo {
		t.Fatal("skip did not apply preview")
	}
	push("v3", "+go: {sh>: true}\n", 200)
	decode[apiError](t, f.request("schedules/1", nil), 404)
	push("v4"+from, fixtureFile("daily10"), 200)
	list := decode[scheduleList](t, f.request("projects/1/schedules?last_id=1", nil), 200)
	if len(list.Schedules) != 1 || list.Schedules[0].ID == first.ID {
		t.Fatalf("removed ID reused: %+v", list)
	}
	exact := decode[scheduleList](t, f.request("projects/1/schedules?workflow=job&last_id=2", nil), 200)
	if len(exact.Schedules) != 1 || exact.Schedules[0] != list.Schedules[0] {
		t.Fatalf("exact lookup used pagination: %+v", exact)
	}
	for _, path := range []string{"schedules?last_id=2", "projects/1/schedules?workflow=other"} {
		if got := decode[scheduleList](t, f.request(path, nil), 200); len(got.Schedules) != 0 {
			t.Fatalf("%s: unexpected schedules: %+v", path, got)
		}
	}
}

func TestTimerLagDuplicateAndRevisionAnchor(t *testing.T) {
	f := startFixture(t)
	out := filepath.Join(t.TempDir(), "runs")
	flow := fmt.Sprintf(`schedule:
  seconds_interval>: 10
  skip_delayed_by: 2s
+log:
  sh>: echo "$session_unixtime|$last_session_unixtime|$last_executed_session_unixtime" >> %q
`, out)
	const from = "&schedule_from=2030-01-01T00:00:00Z"
	f.push(t, "demo", "one"+from, flow)
	at := f.schedule(t).NextRunTime
	f.s.tick(at.Add(-time.Nanosecond))
	if len(f.attempts(t)) != 0 {
		t.Fatal("early admission")
	}
	f.s.tick(at.Add(2 * time.Second))
	f.s.workers.Wait()
	f.s.tick(at.Add(12*time.Second + 1))
	f.s.tick(at.Add(20 * time.Second))
	f.s.workers.Wait()
	want := fmt.Sprintf("%d|%d|\n%d|%d|%d\n", at.Unix(), at.Unix()-10, at.Unix()+20, at.Unix()+10, at.Unix())
	if got, err := os.ReadFile(out); err != nil || string(got) != want {
		t.Fatalf("skips changed execution history: got %q, want %q (%v)", got, want, err)
	}
	manual := fmt.Sprintf(`{"workflowId":"1","sessionTime":%q,"params":{}}`, at.Add(30*time.Second).Format(time.RFC3339))
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); f.s.tick(at.Add(30 * time.Second)) }()
	}
	w := f.request("attempts", []byte(manual))
	if w.Code != 200 && w.Code != 409 {
		t.Fatalf("manual admission: %d %s", w.Code, w.Body)
	}
	wg.Wait()
	f.s.workers.Wait()
	if len(f.attempts(t)) != 3 {
		t.Fatal("timer and manual request did not share a single attempt")
	}
	decode[apiError](t, f.post("1/skip", `{"nextTime":"2030-01-01T00:00:40Z","dryRun":false}`), 409)
	f.push(t, "demo", "two"+from, flow)
	if got := f.schedule(t); !got.NextRunTime.Equal(at.Add(40*time.Second)) || got.Workflow.ID != "2" {
		t.Fatalf("lost schedule anchor on revision: %+v", got)
	}
	f.push(t, "demo", "three"+from+"&clear_schedule=job", flow)
	if got := f.schedule(t); !got.NextRunTime.Equal(at) {
		t.Fatalf("clear failed: %+v", got)
	}
	f.s.tick(at)
	if len(f.attempts(t)) != 3 {
		t.Fatal("clearing a cursor replayed an existing attempt")
	}
	f.push(t, "demo", "four&schedule_from=2035-01-01T00:00:00Z", flow)
	if !f.schedule(t).NextRunTime.Equal(at.Add(10 * time.Second)) {
		t.Fatal("duplicate timer did not advance last admitted session")
	}
}

func TestOvertimeAndResourceDeferral(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "v1&schedule_from=2030-01-01T00:00:00Z", "schedule: {seconds_interval>: 2, skip_on_overtime: true}\n+go: {echo>: ok}\n")
	at := f.schedule(t).NextRunTime
	f.s.settings.MaxWorkflowTasks = 1
	f.s.tick(at)
	pending := f.schedule(t)
	if !pending.NextRunTime.Equal(at.Add(10*time.Minute)) || pending.NextScheduleTime != "2030-01-01T00:00:00+00:00" || len(f.attempts(t)) != 0 {
		t.Fatal(pending)
	}
	f.s.settings.MaxWorkflowTasks = 100
	f.push(t, "demo", "v2&schedule_from=2030-01-01T00:00:00Z", "schedule: {seconds_interval>: 2, skip_on_overtime: true}\n+go: {echo>: ok}\n")
	f.s.tick(at.Add(6 * time.Second))
	f.s.workers.Wait()
	if !f.schedule(t).NextRunTime.Equal(at.Add(8*time.Second)) || len(f.attempts(t)) != 1 {
		t.Fatal("overlap admitted or cursor held")
	}
	f.s.tick(at.Add(8 * time.Second))
	f.s.workers.Wait()
	a := f.attempts(t)[0]
	if a.Params.Get("last_executed_session_time") != "2030-01-01T00:00:00+00:00" || a.Params.Get("last_session_time") != "2030-01-01T00:00:06+00:00" {
		t.Fatal(a.Params)
	}
}

func TestBackfillBoundariesAndDisabledScheduler(t *testing.T) {
	f := startFixture(t)
	f.s.settings.DisableScheduler = true
	f.push(t, "demo", "one&schedule_from=2030-01-02T00:00:00Z", "schedule: {seconds_interval>: 1}\n+go: {echo>: ok}\n")
	const start = `"fromTime":"2030-01-01T00:00:00Z"`
	decode[apiError](t, f.post("1/backfill", `{`+start+`,"attemptName":"large","dryRun":false}`), 400)
	decode[apiError](t, f.post("1/skip", `{`+start+`,"count":10001,"dryRun":true}`), 400)
	zero := decode[backfillResult](t, f.post("1/backfill", `{`+start+`,"count":0,"attemptName":"empty","dryRun":false}`), 200)
	if len(zero.Attempts) != 0 || len(f.attempts(t)) != 0 {
		t.Fatal("oversize or empty request started work")
	}
	delayed := decode[backfillResult](t, f.post("1/backfill", `{`+start+`,"count":2,"attemptName":"reserved","dryRun":false}`), 200)
	manual := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2030-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, manual, true)
	if len(delayed.Attempts) != 2 || manual.SessionID != delayed.Attempts[0].SessionID || manual.Index != 2 {
		t.Fatal("reserved attempts missing from session history")
	}
	for _, a := range delayed.Attempts {
		tasks := decode[struct{ Tasks []any }](t, f.request("attempts/"+string(a.ID)+"/tasks", nil), 200)
		if len(tasks.Tasks) != 0 || decode[attemptInfo](t, f.request("attempts/"+string(a.ID), nil), 200).Done {
			t.Fatal("disabled scheduler ran delayed attempt")
		}
	}
}

func TestBackfillPreflightOrderAndFailure(t *testing.T) {
	f := startFixture(t)
	file := filepath.Join(t.TempDir(), "effects")
	f.push(t, "demo", "one&schedule_from=2016-01-07T09:00:00Z", fmt.Sprintf(`schedule: {daily>: '09:00:00'}
+report:
  sh>: |
    echo "$session_date_compact|$last_executed_session_date_compact" >> %q
    test "$session_date_compact" != 20160102
`, file))
	row := f.schedule(t)
	post := func(from int, count int, name string, dry bool) *httptest.ResponseRecorder {
		return f.post("1/backfill", fmt.Sprintf(`{"fromTime":"2016-01-%02dT00:00:00Z","count":%d,"attemptName":%q,"dryRun":%t}`, from, count, name, dry))
	}
	preview := decode[backfillResult](t, post(1, 3, "jan", true), 200)
	if len(preview.Attempts) != 3 || preview.Attempts[0].ID != "0" || preview.Attempts[2].SessionTime != "2016-01-03T00:00:00+00:00" {
		t.Fatal(preview)
	}
	decode[apiError](t, post(6, 2, "tooMany", false), 400)
	decode[apiError](t, f.post("1/backfill", `{"fromTime":"2016-01-01T00:00:00Z","attemptName":"jan"}`), 400)
	if len(f.attempts(t)) != 0 {
		t.Fatal("dry-run or invalid count created attempts")
	}
	first := decode[backfillResult](t, post(1, 3, "jan", false), 200)
	f.s.workers.Wait()
	rows := f.attempts(t)
	if len(rows) != 3 || !rows[0].Success || !rows[1].Done || rows[1].Success || !rows[2].Success {
		t.Fatalf("failure failed to release dependent: %+v", rows)
	}
	for _, dry := range []bool{true, false} {
		decode[apiError](t, post(2, 2, "jan", dry), 409)
	}
	decode[apiError](t, f.post("1/backfill", `{"fromTime":"2015-12-31T00:00:00Z","count":2,"attemptName":"jan","dryRun":false}`), 409)
	if len(f.attempts(t)) != 3 {
		t.Fatal("late conflict partially published")
	}
	decode[backfillResult](t, post(6, 1, "gap", false), 200)
	f.s.workers.Wait()
	want := "20160101|\n20160102|20160101\n20160103|20160102\n20160106|20160103\n"
	if got, err := os.ReadFile(file); err != nil || string(got) != want {
		t.Fatalf("unordered backfill or wrong predecessor: %q (%v)", got, err)
	}
	again := decode[backfillResult](t, post(1, 1, "again", false), 200).Attempts[0]
	if again.Index != 2 || again.SessionID != first.Attempts[0].SessionID || again.ID == first.Attempts[0].ID || f.schedule(t) != row {
		t.Fatalf("wrong attempt identity or schedule changed: %+v", again)
	}
}
