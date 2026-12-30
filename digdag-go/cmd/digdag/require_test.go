package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestInterruptedFirstWait(t *testing.T) {
	// Signal only the child running the CLI, never the shared test process.
	if os.Getenv("DIGDAG_TEST_WAIT_CHILD") == "1" {
		invoke(t, "run interrupted", "job", "--session", "2016-01-01", "-p", "duration=1h")
		return
	}
	t.Chdir(project(t))
	write(t, "job.dig", "+pause: {wait>: '${duration}', blocking: true}\n+after: {sh>: printf X >> trace}\n")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestInterruptedFirstWait$")
	cmd.Env = append(os.Environ(), "DIGDAG_TEST_WAIT_CHILD=1")
	cmd.Stdout = os.Stdout
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stderr)
	for lines.Scan() {
		if strings.Contains(lines.Text(), "+job+pause: wait>") {
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Error(err)
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	expectMissing(t, "trace")
	invoke(t, "", "job", "-p", "duration=1s")
	expectFile(t, "trace", "X")
}

func TestLocalRequireScopeAndResume(t *testing.T) {
	t.Chdir(project(t))
	write(t, "parent.dig", `_export: {private_value: hidden}
+deps:
  _parallel: true
  +one: {require>: child, project_name: default, params: {value: '${source}'}}
  +two: {_type: require, _command: child, project_id: 1, params: {value: '${source}'}}
+after: {sh>: 'echo "$task_name $session_id $attempt_id ${typeof value}" >> trace'}
`)
	write(t, "child.dig", `schedule: {hourly>: '00:00'}
+emit:
  sh>: echo "$task_name $session_id $attempt_id $project_id $source $value ${typeof private_value} $last_session_time $next_session_time" >> trace
`)
	args := []string{"parent", "--session", "2016-01-01", "--max-task-threads", "1", "-p", "source=cli"}
	invoke(t, "", args...)
	const trace = "+child+emit 2 2 1 cli cli undefined 2015-12-31T23:00:00+00:00 2016-01-01T01:00:00+00:00\n+parent+after 1 1 undefined\n"
	expectFile(t, "trace", trace)
	invoke(t, "", "parent") // saved require tasks do not even need the original inputs
	expectFile(t, "trace", trace)
	invoke(t, "", append(args, "--rerun")...)
	expectFile(t, "trace", trace+trace)
}

func TestLocalRequireSessionTime(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", "+emit: {sh>: 'echo \"$session_time\" >> trace'}\n")
	write(t, "parent.dig", `_export: {clock: ' 2016-01-01t00:00z '}
+seed: {require>: child}
+short: {require>: child, session_time: '2016-01-01T00:00Z'}
+evaluated: {require>: child, session_time: '${clock}'}
+zone: {require>: child, session_time: '2016-01-01T08:00+08:00[America/Los_Angeles]'}
+edge: {require>: child, session_time: '2016-01-01T18:00:00.999999999+18:00'}
+after: {sh>: echo after >> trace}
`)
	expectIssues(t, compatibility(t, false, "check", "--compat", "--target", "local", "-p", "session_time=PRIVATE"), "0 static issues")
	expectMissing(t, "trace")
	invoke(t, "", "parent", "-t", "2016-01-01")
	expectFile(t, "trace", "2016-01-01T00:00:00+00:00\nafter\n")
}

func TestRequireSessionTimeCompat(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", "+emit: {sh>: touch wrong}\n")
	write(t, "parent.dig", `+wide: {require>: child, session_time: '2016-01-01T00:00:00+19:00'}
+zone: {require>: child, session_time: '2016-01-01T00:00Z[PRIVATE]'}
+missing: {require>: child, session_time: null}
`)
	for _, target := range []string{"local", "server", "scheduler"} {
		out := compatibility(t, true, "check", "--compat", "--target", target)
		for _, task := range []string{"wide", "zone", "missing"} {
			expectIssues(t, out, "+parent+"+task+": invalid require> session_time")
		}
	}
	expectMissing(t, "wrong")
}

func TestRequireNullOptions(t *testing.T) {
	for _, key := range []string{"params", "rerun_on", "project_name", "retry_attempt_name"} {
		t.Run(key, func(t *testing.T) {
			t.Chdir(project(t))
			write(t, "child.dig", "+emit: {sh>: 'echo ${typeof probe_value} >> trace'}\n")
			write(t, "parent.dig", "+dep: {require>: child, "+key+": null}\n+after: {sh>: echo after >> trace}\n")
			invoke(t, "", "parent", "-t", "2016-01-01")
			expectFile(t, "trace", "undefined\nafter\n")
		})
	}
}

func TestRequireNullOptionsCompat(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", "+emit: {sh>: echo child}\n")
	write(t, "parent.dig", "+params: {require>: child, params: null}\n+rerun: {require>: child, rerun_on: null}\n")
	expectIssues(t, compatibility(t, false, "check", "--compat", "--target", "local"), "0 static issues")
	write(t, "parent.dig", "+dep: {require>: child, rerun_on: 'null'}\n")
	expectIssues(t, compatibility(t, true, "check", "--compat", "--target", "local"), "invalid require> rerun_on")
}

func TestRequireNullProjectCompat(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", "+emit: {echo>: child}\n")
	write(t, "parent.dig", "+dep: {require>: child, project_name: null}\n")
	for _, target := range []string{"local", "server", "scheduler"} {
		out := compatibility(t, false, "check", "--compat", "--target", target)
		if strings.Contains(out, "REVIEW") {
			t.Fatal(out)
		}
	}
	write(t, "parent.dig", "+dep: {require>: child, project_name: null, project_id: 1}\n")
	expectIssues(t, compatibility(t, false, "check", "--compat", "--target", "local"), "0 static issues")
	expectIssues(t, compatibility(t, false, "check", "--compat", "--target", "server"), "REVIEW", "external project")
	write(t, "parent.dig", "+dep: {require>: child, project_id: null, project_name: default}\n")
	for _, target := range []string{"local", "server", "scheduler"} {
		expectIssues(t, compatibility(t, true, "check", "--compat", "--target", target), "invalid require> project_id")
	}
}

func TestDependencyErrorsCannotBeIgnored(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", "+effect: {sh>: touch wrong}\n")
	for _, tc := range []struct{ action, want string }{
		{"require>: missing", "Dependent workflow does not exist"},
		{"require>: child.dig", "Dependent workflow does not exist"},
		{"require>: child, project_name: other", "projectName: other"},
		{"require>: child, project_name: 'null'", "projectName: null"},
		{"require>: child, project_id: null", "project_id: expected an integer"},
		{"require>: child, project_id: null, project_name: default", "project_id: expected an integer"},
		{"require>: child, project_name: default, project_id: 1", "Both project_id and project_name"},
		{"require>: child, session_time: 2016-01-01", "session_time"},
		{"require>: child, session_time: '2016-01-01T00:00:00+19:00'", "session_time"},
		{"require>: child, session_time: '2016-01-01T00:00:00+08:60'", "session_time"},
		{"require>: child, session_time: '2016-01-01T00:00:00+18:00:01'", "session_time"},
		{"require>: child, session_time: '2016-01-01T00:00:00+08'", "session_time"},
		{"require>: child, session_time: '2016-01-01T00:00:00'", "session_time"},
		{"require>: child, session_time: '2016-01-01T00:00:00,5Z'", "session_time"},
		{"require>: child, session_time: '2016-01-01T00:00:00.1234567890Z'", "session_time"},
		{"require>: child, session_time: '2016-01-01T00:00:00Z[Not/Here]'", "session_time"},
		{"require>: child, params: [bad]", "params"},
		{"require>: child, params: {command_executor: docker}", "command_executor"},
		{"require>: child, rerun_on: always", "rerun_on"},
		{"wait>: 1s, blocking: true, poll_interval: 1s", "poll_interval"},
		{"wait>: -1s", "duration"},
		{"wait>: 0ſ", "duration"},
		{"wait>: 9223372037s", "duration"},
	} {
		write(t, "parent.dig", "+dep: {"+tc.action+", ignore_failure: true}\n+after: {sh>: touch wrong}\n")
		invoke(t, tc.want, "parent")
		expectMissing(t, "wrong")
	}
	write(t, "parent.dig", "+dep: {require>: child, ignore_failure: true}\n+after: {sh>: touch wrong}\n")
	invoke(t, "Too many attempts running", "parent", "-Xexecutor.attempt_max_run=1")
	invoke(t, "positive integer", "parent", "-Xexecutor.attempt_max_run=0")
	expectMissing(t, "wrong")
}

func TestRequireIgnoreFailureMatrix(t *testing.T) {
	// C records dispatch before the child fails. A records continuation.
	for _, tc := range []struct{ name, option, wantErr, trace string }{
		{"omitted", "", "Dependent workflow failed.", "C"},
		{"true", ", ignore_failure: true", "", "CA"},
		{"false", ", ignore_failure: false", "Dependent workflow failed.", "C"},
		{"one", ", ignore_failure: 1", "", "CA"},
		{"zero", ", ignore_failure: 0", "Dependent workflow failed.", "C"},
		{"quoted", `, ignore_failure: "1"`, "ignore_failure: expected true or false", ""},
		{"null", ", ignore_failure: null", "Dependent workflow failed.", "C"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(project(t))
			write(t, "child.dig", "+effect: {sh>: printf C >> trace}\n+fail: {fail>: expected failure}\n")
			write(t, "parent.dig", "+require: {require>: child"+tc.option+"}\n+after: {sh>: printf A >> trace}\n")
			invoke(t, tc.wantErr, "parent", "-t", "2016-01-01")
			if tc.trace == "" {
				expectMissing(t, "trace")
			} else {
				expectFile(t, "trace", tc.trace)
			}
		})
	}
}

func TestRequireIgnoreFailureCompat(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", "+run: {fail>: expected failure}\n")
	write(t, "parent.dig", `+ignore: {require>: child, ignore_failure: 1}
+strict: {require>: child, ignore_failure: 0}
+default: {require>: child, ignore_failure: null}
+dynamic: {require>: child, ignore_failure: '${ignore}'}
`)
	expectIssues(t, compatibility(t, false, "check", "--compat", "--target", "local"), "0 static issues")
	write(t, "parent.dig", "+dep: {require>: child, ignore_failure: '1'}\n")
	out := compatibility(t, true, "check", "--compat", "--target", "local")
	expectIssues(t, out, "invalid require> ignore_failure")
}
