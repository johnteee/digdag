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

func TestWorkflowSessionTime(t *testing.T) {
	f := startFixture(t)
	for i, zone := range []string{"Australia/Lord_Howe", "America/Los_Angeles", "America/Havana", "Asia/Taipei"} {
		f.push(t, fmt.Sprintf("p%d", i), "v1", "timezone: "+zone+"\n+task: {echo>: test}\n")
	}
	f.push(t, "daily", "v1&schedule_from=2291-02-06T00:00:00Z", "timezone: UTC\nschedule: {daily>: '10:00:00'}\n+task: {echo>: test}\n")
	for _, tc := range []struct{ key, query, want string }{
		{"1", "2024-10-06T02:47&mode=hour", "2024-10-06T02:30:00+11:00"},
		{"1", "2024-04-07T01:45:00%2B10:30&mode=hour", "2024-04-07T01:00:00+11:00"},
		{"2", "2024-11-03T01:20:00-08:00&mode=hour", "2024-11-03T01:00:00-08:00"},
		{"2", "2024-03-10T02:15", "2024-03-10T03:15:00-07:00"},
		{"3", "2024-11-03T00:30:00-05:00&mode=day", "2024-11-03T00:00:00-05:00"},
		{"3", "2024-03-10T03:30:00&mode=day", "2024-03-10T01:00:00-04:00"},
		{"4;v", "2025-05-06t10:34z", "2025-05-06T18:34:00+08:00"},
		{"4", "2025-05-06T10:34:56.%2B01:00:30", "2025-05-06T17:34:26+08:00"},
		{"4", "2025-05-06T10:34-08&session_time=bad", "2025-05-07T02:34:00+08:00"},
		{"5", "2016-01-01T10:00Z&mode=schedule", "2016-01-01T00:00:00+00:00"},
		{"5", "2016-01-01T10:00:00.000000001Z&mode=schedule", "2016-01-02T00:00:00+00:00"},
		{"5", "2016-01-01T10:00Z&mode=next_schedule", "2016-01-02T00:00:00+00:00"},
	} {
		path := "workflows/" + tc.key + "/truncated_session_time?session_time=" + tc.query
		got := decode[struct{ SessionTime string }](t, f.request(path, nil), 200)
		if got.SessionTime != tc.want {
			t.Errorf("%s: got %s, want %s", path, got.SessionTime, tc.want)
		}
	}
	if len(f.attempts(t)) != 0 {
		t.Fatal("time lookup created an attempt")
	}
}

func TestWorkflowSessionTimeBinding(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "v1", "+task: {echo>: test}\n")
	const path = "workflows/1/truncated_session_time?"
	for _, suffix := range []string{"", "bad", "2025-01-01T9:00:00", "2025-01-01T10:00:00,4", "2025-01-01T10:00:00.1234567890", "2025-01-01T10:00%2B18:00:01", "2025-01-01T10:00-08:60", "2025-01-01T10:00%2B0830", "2025-01-01T10:00&mode=", "2025-01-01T10:00&mode=DAY", "2025-01-01T10:00&mode=minute"} {
		if w := f.request(path+"session_time="+suffix, nil); w.Code != 404 || w.Body.Len() != 0 {
			t.Errorf("%s: got %d %s, want empty 404", suffix, w.Code, w.Body)
		}
	}
	for target, want := range map[string]string{
		"workflows/999/truncated_session_time":               "session_time= is required",
		path + "session_time=2025-01-01T10:00&mode=schedule": "session_time_truncate=schedule is set but schedule is not set to this workflow",
	} {
		if got := decode[apiError](t, f.request(target, nil), 400); got.Message != want {
			t.Errorf("%s: %v", target, got)
		}
	}
	if w := f.request(path+"session_time=2025-01-01T10:00&mode=%ZZ", nil); w.Code != 400 {
		t.Fatalf("ignored malformed mode: HTTP %d", w.Code)
	}
}

func TestScheduleNextTime(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "v1&schedule_from=2291-02-06T00:00:00Z", "timezone: Asia/Taipei\nschedule: {daily>: '10:00:00'}\n+task: {echo>: test}\n")
	before := decode[scheduleSummary](t, f.post("1/disable", ""), 200)
	decode[apiError](t, f.post("1/enable", `{"skipSchedule":true,"nextTime":"2291-02-10T10:00:00+19:00"}`), 400)
	decode[apiError](t, f.post("1/skip", `{"nextTime":"2291-02-08T10:00:00,7","dryRun":false}`), 400)
	decode[apiError](t, f.post("999/skip", `{"nextTime":"bad","dryRun":true}`), 400)
	dry := decode[scheduleSummary](t, f.post("1/skip", `{"nextTime":"2291-02-08T10:00+08","dryRun":true}`), 200)
	if got := f.schedule(t); got.DisabledAt == nil || got.NextScheduleTime != before.NextScheduleTime || dry.NextScheduleTime != "2291-02-08T00:00:00+08:00" {
		t.Fatalf("unexpected schedule after errors and preview: %+v, preview %+v", got, dry)
	}
	decode[scheduleSummary](t, f.post("1/enable", `{"skipSchedule":true,"nextTime":"2291-02-11T02:00Z"}`), 200)
	if got := f.schedule(t); got.DisabledAt != nil || got.NextScheduleTime != "2291-02-11T00:00:00+08:00" {
		t.Fatalf("wrong schedule after enable: %+v", got)
	}
}

func TestScheduleInstantBinding(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "v1&schedule_from=2291-02-06T00:00:00Z", "timezone: Asia/Taipei\nschedule: {daily>: '10:00:00'}\n+task: {echo>: test}\n")
	before := f.schedule(t)
	for _, body := range []string{
		`{"fromTime":"2291-02-09T10:00:00+19:00","count":1,"dryRun":false}`,
		`{"nextTime":"2291-02-10T10:00","nextRunTime":"2291-02-10T10:00:00+08:60","dryRun":false}`,
		`{"nextTime":"2291-02-10T10:00","fromTime":"2291-02-09T10:00+08","dryRun":false}`,
	} {
		decode[apiError](t, f.post("1/skip", body), 400)
	}
	decode[apiError](t, f.post("1/backfill", `{"fromTime":"2021-03-09T01:02:03,2Z","count":1,"attemptName":"bad","dryRun":false}`), 400)
	if got := f.schedule(t); got != before || len(f.attempts(t)) != 0 {
		t.Fatalf("invalid instant changed state: %+v", got)
	}
	early := decode[scheduleSummary](t, f.post("1/skip", `{"nextTime":"2291-02-20T10:00","nextRunTime":"0001-01-01T00:00:00Z","dryRun":true}`), 200)
	if !early.NextRunTime.IsZero() {
		t.Fatalf("explicit run time was treated as absent: %+v", early)
	}
	skip := decode[scheduleSummary](t, f.post("1/skip", `{"fromTime":"2291-02-09T02:00:00.000000001Z","count":1,"nextRunTime":"","dryRun":true}`), 200)
	if skip.NextScheduleTime != "2291-02-11T00:00:00+08:00" || skip.NextRunTime.Format(time.RFC3339) != "2291-02-11T02:00:00Z" {
		t.Fatalf("rounded down at schedule boundary: %+v", skip)
	}
	decode[scheduleSummary](t, f.post("1/skip", `{"fromTime":"2291-02-20T10:00+08:00","count":1,"nextRunTime":"2291-02-21T02:15Z","dryRun":false}`), 200)
	if got := f.schedule(t); got.NextScheduleTime != "2291-02-21T00:00:00+08:00" || got.NextRunTime.Format(time.RFC3339) != "2291-02-21T02:15:00Z" {
		t.Fatalf("wrong committed schedule: %+v", got)
	}
	result := decode[backfillResult](t, f.post("1/backfill", `{"fromTime":"2021-03-11T10:00+08:00[Asia/Taipei]","count":1,"attemptName":"good","dryRun":false}`), 200)
	if len(result.Attempts) != 1 || result.Attempts[0].SessionTime != "2021-03-11T00:00:00+08:00" {
		t.Fatalf("wrong backfill period: %+v", result)
	}
	f.finished(t, result.Attempts[0], true)
}

func TestScheduleClientOffsets(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "v1&schedule_from=2291-02-06T00:00:00Z", "schedule: {daily>: '10:00:00'}\n+task: {echo>: test}\n")
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	c := client{base: srv.URL}
	before := f.schedule(t)
	const target = "2291-03-01 10:00:00 "
	for _, cmd := range []Command{
		{SkipTo: target + "+1900"},
		{SkipTo: target + "-1801"},
		{SkipTo: target + "+0000", RunAt: target + "-1900"},
		{SkipTo: target + "+0000", RunAt: "-62135596800"},
	} {
		if err := cmd.changeSchedule(c, "reschedule", before); err == nil || f.schedule(t) != before {
			t.Fatalf("invalid reschedule: %+v, %v", cmd, err)
		}
	}
	archive := f.request("projects/1/archive", nil).Body.Bytes()
	bad := Command{Revision: "v2", ScheduleFrom: target + "+1900"}
	if err := bad.publish(c, "demo", archive); err == nil || f.schedule(t) != before {
		t.Fatalf("invalid publication: %v", err)
	}
	good := Command{SkipTo: target + "-0000", RunAt: "2291-03-02 05:00:00 +1800"}
	if err := good.changeSchedule(c, "reschedule", before); err != nil {
		t.Fatal(err)
	}
	if got := f.schedule(t); got.NextScheduleTime != "2291-03-01T00:00:00+00:00" || got.NextRunTime.Format(time.RFC3339) != "2291-03-01T11:00:00Z" {
		t.Fatalf("wrong client offset conversion: %+v", got)
	}
}

func TestScheduleFromInstant(t *testing.T) {
	f := startFixture(t)
	const flow = "timezone: Asia/Taipei\nschedule: {daily>: '10:00:00'}\n+task: {echo>: test}\n"
	f.push(t, "demo", "v1&schedule_from=2291-02-06T02:00:00Z", flow)
	before := f.schedule(t)
	archive := f.request("projects/1/archive", nil).Body.Bytes()
	for _, value := range []string{
		"02:00Z", "02:00:00Z[UTC]", "02:00:00%2B19:00", "02:00:00-00:60",
		"02:00:00,2Z", "24:00:00.001Z", "22:59:60Z",
	} {
		decode[apiError](t, f.request("projects?project=demo&revision=bad&schedule_from=2291-02-07T"+value, archive), 400)
	}
	if got := f.schedule(t); got != before {
		t.Fatalf("invalid publication replaced the schedule: %+v", got)
	}
	for i, tc := range []struct{ from, day string }{
		{"05T24:00:00-02:00", "06"}, {"05T23:59:60-02:00:01", "06"}, {"05T23:59:60-02:00:02", "07"},
		{"06t02:00:00.000000001z", "07"}, {"06T02:00:00%2B00:00:01", "06"},
	} {
		f.push(t, "demo", fmt.Sprintf("ok%d&schedule_from=2291-02-%s", i, tc.from), flow)
		if got := f.schedule(t); got.NextScheduleTime != "2291-02-"+tc.day+"T00:00:00+08:00" {
			t.Errorf("%s: wrong first period: %+v", tc.from, got)
		}
	}
}

func TestScheduleFiltersAndIDs(t *testing.T) {
	f := startFixture(t)
	for _, name := range []string{"first", "other"} {
		f.push(t, name, "v1&schedule_from=2291-02-06T00:00:00Z", "schedule: {daily>: '10:00:00'}\n+task: {echo>: test}\n")
	}
	f.expectPage(t, "schedules?last_id=-2147483648", "schedules", "1", "2")
	f.expectPage(t, "schedules?last_id=1&last_id=0", "schedules", "2")
	f.expectPage(t, "projects/01/schedules", "schedules", "1")
	f.expectPage(t, "projects/+2/schedules?last_id=1", "schedules", "2")
	f.expectPage(t, "projects/1;v/schedules?workflow=job&last_id=2", "schedules", "1")
	f.expectPage(t, "projects/1/schedules?workflow=job;v", "schedules")
	for _, path := range []string{
		"schedules?last_id=", "schedules?last_id=2147483648", "schedules?last_id=1;v",
		"projects/1/schedules?workflow=job&last_id=bad", "projects/1%3Bv/schedules",
		"projects/2147483648/schedules", "schedules/1%3Bv",
	} {
		if w := f.request(path, nil); w.Code != 404 || w.Body.Len() != 0 {
			t.Errorf("%s: want empty 404, got %d %s", path, w.Code, w.Body)
		}
	}
	if got := decode[apiError](t, f.request("schedules/099", nil), 404); got.Message != "Resource does not exist: schedule id=99" {
		t.Fatal(got)
	}
	for _, path := range []string{"1%3Bv/disable", "2147483648/skip", "2147483648/backfill"} {
		if w := f.post(path, "{}"); w.Code != 404 || w.Body.Len() != 0 {
			t.Errorf("%s: want binding failure, got %d %s", path, w.Code, w.Body)
		}
	}
	if f.schedule(t).DisabledAt != nil {
		t.Fatal("encoded semicolon selected a schedule")
	}
	decode[scheduleSummary](t, f.post("01;v/disable", ""), 200)
	if f.schedule(t).DisabledAt == nil || decode[scheduleInfo](t, f.request("schedules/2", nil), 200).DisabledAt != nil {
		t.Fatal("matrix parameter disabled the wrong schedule")
	}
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
