package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// Capture the CLI's stdout, including real operator output, without a pipe
// buffer limit. Local commands drain their workers before returning.
func captureLocal(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = prev }()
	runErr := execute(args)
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(data), runErr
}

func localOutput(t *testing.T, args ...string) string {
	t.Helper()
	out, err := captureLocal(t, args...)
	if err != nil {
		t.Fatalf("%q: %v", args, err)
	}
	return out
}

func TestCheckInspectsWholeProjectWithoutExecution(t *testing.T) {
	t.Chdir(project(t))
	write(t, ".digdagignore", "ignore.dig\n")
	write(t, "ignore.dig", "[bad\n")
	write(t, "other.dig", "+one: {sh>: touch wrong}\n")
	write(t, "part.yml", "+first: {require>: '${target}'}\n")
	write(t, "job.dig", `timezone: Asia/Taipei
schedule: {daily>: "10:00:00", start: 2291-02-06}
_export: {target: local}
!include : part.yml
+group:
  +again: {require>: '${target}'}
  +numeric: {require>: 123}
  +explicit: {_type: require, _command: indirect}
+disabled: {_disable: true, +hidden: {require>: hidden}}
+custom: {plugin>: '${missing}', _do: {require>: dynamic}}
`)
	write(t, "inputs.yml", "nested: {key: yaml, sibling: 4}\n")
	write(t, "cfg", "params.target=file\nlog-server.type=local\nlog-server.local.path=logs\n")
	out := localOutput(t, "c", "missing.dig", "-p", "nested.key=cli", "-P", "inputs.yml", "-c", "cfg", "-Xparams.target=system")
	const layout = "2006-01-02 15:04:05 -0700"
	session := time.Date(2291, 2, 5, 16, 0, 0, 0, time.UTC)
	for _, want := range []string{"Definitions (2 workflows)", "job (8 tasks)", "other (2 tasks)", "-> ${target}", "-> 123", `target: "file"`, `key: "cli"`, "sibling: 4", "Schedules (1 entries)",
		"first session time: " + session.Local().Format(layout), "first scheduled to run at: " + session.Add(10*time.Hour).Local().Format(layout)} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %s", want, out)
		}
	}
	if strings.Count(out, "-> ") != 2 || strings.Contains(out, `target: "local"`) {
		t.Fatalf("unexpected dependency or export: %s", out)
	}
	for _, args := range [][]string{{"check", "../outside.dig"}, {"check", "-d"}, {"c", "--session", "last"}, {"c", "--no-save"}} {
		if err := execute(args); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
	for _, body := range []string{"+bad: {require>: [a, b]}", "+bad: {echo>: hi, _error: {sh>: a, echo>: b}}", "schedule: {bogus>: bad}\n+one: {sh>: true}"} {
		write(t, "job.dig", body+"\n")
		if err := execute([]string{"check", "other"}); err == nil {
			t.Fatalf("failed to check other definitions for %s", body)
		}
	}
	expectMissing(t, "wrong")
	expectMissing(t, "logs")
	expectMissing(t, ".digdag")
}

func TestCheckKeepsCompletedSectionsOnError(t *testing.T) {
	t.Chdir(project(t))
	write(t, "a.dig", "schedule: {daily>: '09:00:00'}\n+one: {sh>: touch wrong}\n")
	write(t, "b.dig", "schedule: {hourly>: '15'}\n+two: {require>: a}\n")
	out, err := captureLocal(t, "check", "a", "-p", "name=value")
	if err == nil || !strings.Contains(err.Error(), "hourly") || !strings.Contains(out, "b (2 tasks)\n      -> a") ||
		!strings.Contains(out, `name: "value"`) || strings.Contains(out, "Schedules (") || strings.Contains(out, "first session time:") {
		t.Fatalf("wrong output on schedule failure: %v\n%s", err, out)
	}
	write(t, "b.dig", "+two: {require>: [a]}\n")
	out, err = captureLocal(t, "c")
	if err == nil || !strings.Contains(out, "System default timezone:") || strings.Contains(out, "Definitions (") {
		t.Fatalf("partial definitions on failure: %v\n%s", err, out)
	}
	expectMissing(t, "wrong")
	expectMissing(t, ".digdag")
}

func TestDryRunSkipsOperatorsButSavesSuccess(t *testing.T) {
	t.Chdir(project(t))
	var sent atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer sink.Close()
	write(t, "job.dig", `+first:
  sh>: touch wrong
  _check: {sh>: touch checked}
+loop: {loop>: 2, _do: {sh>: 'touch item-${i}'}}
+note: {notify>: message}
+dep: {require>: missing}
+call: {call>: missing}
+py: {py>: missing.fn}
+bad: {fail>: stop}
+last: {sh>: touch last}
`)
	out := localOutput(t, "run", "-dE", "job", "-t", "2016-01-01", "-Xnotification.type=http", "-Xnotification.http.url="+sink.URL)
	if sent.Load() != 0 || !strings.Contains(out, `task_name: "+job+first^check"`) || !strings.Contains(out, `task_name: "+job+last"`) || strings.Contains(out, "^sub") || !strings.Contains(out, "item-${i}") {
		t.Fatalf("unexpected dispatch, check or expansion: %s", out)
	}
	if got := localOutput(t, "run", "job", "--show-params"); got != "" {
		t.Fatalf("saved tasks were evaluated again: %s", got)
	}
	for _, file := range []string{"wrong", "checked", "item-0", "item-1", "last"} {
		expectMissing(t, file)
	}
}

func TestShowParamsUsesEvaluatedTaskScope(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `timezone: America/Los_Angeles
_export: {msg: parent}
+task:
  msg: child
  sh>: printf '${msg}-${n}' >> trace
  mix: [1, 2.0, true, null, '1', '${n}']
`)
	args := []string{"run", "job", "--session", "2016-03-13 02:30:00", "-p", "n=42"}
	preview := localOutput(t, append(args, "--dry-run", "--show-params", "-o", "preview")...)
	expectMissing(t, "trace")
	expectMissing(t, ".digdag")
	actual := localOutput(t, append(args, "-E")...)
	expectFile(t, "trace", "child-42")
	for _, output := range []string{preview, actual} {
		_, block, ok := strings.Cut(output, "+job+task: parameters:\n")
		var params map[string]any
		if !ok || yaml.Unmarshal([]byte(block), &params) != nil {
			t.Fatalf("missing parameter block: %s", output)
		}
		if params["session_time"] != "2016-03-13T03:30:00-07:00" || params["session_id"] != 1 || params["task_name"] != "+job+task" || params["_type"] != "sh" || params["_command"] != "printf 'child-42' >> trace" || params["sh>"] != params["_command"] || !reflect.DeepEqual(params["mix"], []any{1, 2.0, true, nil, "1", "42"}) {
			t.Fatalf("wrong task scope or types: %s", output)
		}
	}
}

func TestNoSavePreviewLeavesRealRunFresh(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+loop: {loop>: 2, _do: {sh>: 'printf ${i} >> trace'}}
+last: {sh>: printf Z >> trace}
`)
	preview := func() {
		t.Helper()
		out := localOutput(t, "r", "job", "-dE", "--no-save", "-t", "2016-01-01")
		if !strings.Contains(out, `task_name: "+job+loop"`) || !strings.Contains(out, `task_name: "+job+last"`) || strings.Contains(out, "^sub") {
			t.Fatalf("expected fresh preview without restored iterations: %s", out)
		}
	}
	preview()
	expectMissing(t, ".digdag")
	expectMissing(t, "trace")
	invoke(t, "", "job", "-t", "2016-01-01")
	preview()
	invoke(t, "", "job")
	expectFile(t, "trace", "01Z")
}

func TestDryRunRestoresOnlySavedExpansion(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+produce: {loop>: 2, _do: {sh>: 'printf ${i} >> trace'}}
+last: {sh>: printf A >> trace}
`)
	invoke(t, "", "job", "-t", "2016-01-01")
	out := localOutput(t, "run", "job", "-dE", "--start", "+last")
	if !strings.Contains(out, `task_name: "+job+produce^sub+loop-1"`) || strings.Contains(out, `task_name: "+job+produce"`) {
		t.Fatalf("did not reuse the producer: %s", out)
	}
	out = localOutput(t, "run", "job", "-d", "--rerun")
	if strings.Contains(out, "^sub") || strings.Contains(out, "task_name:") || !strings.Contains(out, "loop>: 2") {
		t.Fatalf("not a fresh dry run: %s", out)
	}
	expectFile(t, "trace", "01A")
	invoke(t, "", "job", "--start", "+last")
	expectFile(t, "trace", "01AA")
}

func TestPreviewIsNotExecutionValidation(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+first: {sh>: touch wrong}
+custom: {plug>: '${x}', _retry: invalid}
`)
	out := localOutput(t, "run", "job", "-dE", "-p", "x=preview")
	if !strings.Contains(out, `_command: "preview"`) || !strings.Contains(out, `_retry: "invalid"`) {
		t.Fatal(out)
	}
	invoke(t, "_retry", "job", "-E")
	write(t, "job.dig", "+custom: {plug>: something}\n")
	invoke(t, "unsupported operator", "job", "-E")
	write(t, "job.dig", "+first: {sh>: touch wrong}\n+bad: {echo>: '${missing}', _error: {sh>: touch wrong}}\n")
	invoke(t, "+job+bad^error", "job", "-dE", "--rerun")
	invoke(t, "unsupported run option", "job", "-Ed")
	expectMissing(t, "wrong")
	write(t, "uncertain.dig", "+task: {sh>: 'kill -TERM $$$$'}\n")
	invoke(t, "outcome unknown", "uncertain")
	invoke(t, "outcome unknown", "uncertain", "-d", "--rerun")
}
