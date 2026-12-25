package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalScheduleClockAndResume(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `timezone: America/Los_Angeles
schedule:
  daily>: 10:00:00
+clock:
  sh>: echo "${last_session_time}|${session_time}|${next_session_time}|${last_executed_session_time}" >> times
`)
	invoke(t, "", "job", "--session", "2030-03-10 11:22:33", "-p", "last_session_time=override,next_session_time=override,session_time=override")
	invoke(t, "", "job")
	expectFile(t, "times", "2030-03-10T00:00:00-08:00|2030-03-10T11:22:33-07:00|2030-03-11T00:00:00-07:00|\n")
	write(t, "monthly.dig", "schedule: {monthly>: '1,09:00:00'}\n+clock: {sh>: 'echo ${session_date} >> months'}\n")
	invoke(t, "", "monthly")
	invoke(t, "", "monthly", "--session", "schedule", "--save", "separate")
	data, err := os.ReadFile("months")
	lines := strings.Fields(string(data))
	if err != nil || len(lines) != 2 || !strings.HasSuffix(lines[0], "-01") || !strings.HasSuffix(lines[1], "-01") {
		t.Fatalf("wrong monthly periods %q: %v", data, err)
	}
}

func TestSchedulerRejectsBeforeOpeningHistory(t *testing.T) {
	dir := project(t)
	state := filepath.Join(t.TempDir(), "history")
	for _, tc := range []struct{ name, want string }{
		{"invalid", "Parameter 'skip_on_over_time' is not used at schedule. > Did you mean '[skip_on_overtime]'?"},
		{"invalid_op", "Parameter 'wrong>' is not used at schedule."},
		{"unknown_type", "Unknown scheduler type: no_such_scheduler"},
	} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "digdag-tests", "src", "test", "resources", "acceptance", "scheduler", tc.name+".dig"))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "test.dig"), string(data))
		err = execute([]string{"scheduler", "--project", dir, "-o", state, "--disable-scheduler", "--port", "0"})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want %q", tc.name, err, tc.want)
		}
		expectMissing(t, state)
		expectMissing(t, filepath.Join(dir, "foo.out"))
	}
}

func TestLocalInvalidScheduleHasNoEffects(t *testing.T) {
	for _, tc := range []struct{ body, session, want string }{
		{"", "schedule", "requires a workflow schedule"},
		{"schedule: {hourly>: '10:11:12'}", "daily", "hourly"},
		{"schedule: {cron>: '0 0 31 2 *'}", "daily", "cron"},
		{"schedule: {seconds_interval>: 0}", "daily", "positive interval"},
		{"schedule: {daily>: '10:00:00', end: '2025-02-29'}", "daily", "invalid end"},
	} {
		dir := project(t)
		write(t, filepath.Join(dir, "job.dig"), tc.body+"\n+go: {sh>: touch wrong}\n")
		invoke(t, tc.want, "job", "--project", dir, "--session", tc.session)
		expectMissing(t, filepath.Join(dir, "wrong"))
	}
}
