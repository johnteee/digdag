package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Tests call execute directly. Non-UTC tasks re-exec this test binary as
// the same isolated evaluator used by the CLI.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "__evaluate" {
		main()
		return
	}
	time.Local = time.UTC
	// Many Linux accounts use 002, but logs reject a group-writable TempDir.
	syscall.Umask(0022)
	os.Exit(m.Run())
}

func project(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DIGDAG_CONFIG_HOME", filepath.Join(dir, "home"))
	t.Setenv("DIGDAG_CONFIG", "")
	return dir
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func expectFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s: got %q (%v), want %q", path, got, err, want)
	}
}

func expectMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be absent, got %v", path, err)
	}
}

func invoke(t *testing.T, wantError string, args ...string) {
	t.Helper()
	err := execute(append([]string{"run"}, args...))
	if wantError == "" {
		if err != nil {
			t.Fatalf("run %q: %v", args, err)
		}
	} else if err == nil || !strings.Contains(err.Error(), wantError) {
		t.Fatalf("run %q: got %v, want error containing %q", args, err, wantError)
	}
}

func TestBasicResume(t *testing.T) {
	data, err := os.ReadFile("../../../digdag-tests/src/test/resources/acceptance/basic.dig")
	if err != nil {
		t.Fatal(err)
	}
	dir := project(t)
	write(t, filepath.Join(dir, "basic.dig"), string(data))
	args := []string{"--project", dir, "--session", "2016-01-01", "-o", "state", "basic.dig"}
	invoke(t, "", args...)
	markers := []string{filepath.Join(dir, "foo.out"), filepath.Join(dir, "bar.out")}
	for _, path := range markers {
		expectFile(t, path, "")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	invoke(t, "", "basic", "--project", dir, "--save", "state")
	for _, path := range markers {
		expectMissing(t, path)
	}
	invoke(t, "", append(args, "--rerun")...)
	for _, path := range markers {
		expectFile(t, path, "")
	}
}

func TestOrderAndSessionIdentity(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "default.dig", `timezone: UTC
+z:
  sh>: |
    printf '%s=%s;' "$task_name" "$session_time" >> trace
+a:
  _type: sh
  _command: printf a >> trace
`)
	write(t, "other.dig", "+z:\n  sh>: printf b >> trace\n")
	invoke(t, "", "./default.dig", "--session", "2020-02-29 10:11:12")
	invoke(t, "", "--session", "2016-01-01", "default")
	invoke(t, "", "other.dig", "-t", "2016-01-01")
	invoke(t, "", "--save", "separate", "default", "--session", "2016-01-01")
	write(t, "default.dig", "+z:\n  sh>: printf BAD >> trace\n+new:\n  sh>: printf '%s' \"$session_date\" >> trace\n")
	invoke(t, "", "default.dig")
	const day = "+default+z=2016-01-01T00:00:00+00:00;a"
	expectFile(t, "trace", "+default+z=2020-02-29T10:11:12+00:00;a"+day+"b"+day+"2020-02-29")
}

func TestResumeAfterFailure(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "retry.dig", `+before:
  sh>: printf X >> trace
+gate:
  sh>: test -f ready || exit 7
+after:
  sh>: printf Y >> trace
`)
	invoke(t, "+retry+gate: Command failed with code 7", "retry", "--session", "2016-01-01")
	expectFile(t, "trace", "X")
	write(t, "ready", "")
	invoke(t, "", "retry")
	expectFile(t, "trace", "XY")
	if err := os.Remove("ready"); err != nil {
		t.Fatal(err)
	}
	invoke(t, "+retry+gate", "retry", "--rerun")
	invoke(t, "", "retry")
	expectFile(t, "trace", "XYX")
}

func TestRejectBeforeExecution(t *testing.T) {
	for _, tc := range []struct{ name, tail, message string }{
		{"duplicate task", "+first: {sh>: true}", "Duplicated keys"},
		{"duplicate command", "+next: {sh>: true, sh>: false}", "Duplicated keys"},
		{"duplicate alias key", "_export: {key: &key x, obj: {x: one, *key : two}}", "Duplicated keys"},
		{"duplicate merge", "+next: {<<: {}, <<: {}}", "Duplicated keys"},
		{"quoted duplicate merge", `+next: {<<: {}, "<<": {}}`, "Duplicated keys"},
		{"duplicate in merge source", "+next: {<<: {sh>: true, sh>: false}}", "Duplicated keys"},
		{"undefined alias", "+next: *missing", "unknown anchor"},
		{"forward alias", "+next: *later\n+last: &later {sh>: true}", "unknown anchor"},
		{"recursive alias", "_export: {obj: &obj {key: *obj}}", "recursive YAML alias"},
		{"recursive sequence", "_export: {items: &items [*items]}", "recursive YAML alias"},
		{"recursive merge", "+next: &task {<<: [*task]}", "recursive YAML alias"},
		{"scalar merge", "_export: {v: &v scalar}\n+next: {<<: *v}", "expected a mapping"},
		{"invalid merge list", "+next: {<<: [{sh>: true}, bad]}", "expected a mapping"},
		{"multiple merged operators", "+next: {<<: {sh>: true}, echo>: hi}", "more than one operator"},
		{"multiple operators", "+next: {sh>: true, echo>: hello}", "more than one operator"},
		{"distinct array operators", "+next: [{sh>: true}, {echo>: hello}]", "more than one operator"},
		{"duplicate within array member", "+next: [{sh>: true, sh>: false}]", "Duplicated keys"},
		{"mixed array", "+next: [{sh>: true}, 3]", "expected a mapping"},
		{"nested array member", "+next: {+bad: [[{sh>: true}]]}", "expected a mapping"},
		{"array export", "+next: [{_export: [{a: 1}]}, {echo>: hi}]", "_export must be a mapping"},
		{"other operator", "+next: {unknown>: x.run}", "unknown>"},
		{"invalid ruby method", "+next: {rb>: [x.run]}", "rb>"},
		{"invalid ruby argument", `+next: {_type: rb, _command: "x.\0run"}`, "NUL"},
		{"unsupported ruby executor", "+next: {rb>: x.run, rb: {docker: image}}", "docker"},
		{"invalid python method", "+next: {py>: [x.run]}", "py>"},
		{"invalid python argument", `+next: {py>: "x.\0run"}`, "NUL"},
		{"unsupported python executor", "+next: {py>: x.run, py: {docker: image}}", "docker"},
		{"missing retry limit", "+next: {sh>: true, _retry: {interval: 2}}", "_retry"},
		{"negative retry", "+next: {sh>: true, _retry: -1}", "_retry"},
		{"invalid interval", "+next: {sh>: true, _retry: {limit: 1, interval_type: bogus}}", "_retry"},
		{"unknown retry key", "+next: {sh>: true, _retry: {limit: 1, intervl: 1}}", "_retry"},
		{"disabled root", "_disable: true", "_disable"},
		{"disabled child shape", "+next: {_disable: true, +bad: 3}", "expected a mapping"},
		{"disabled mixed array", "+next: {_disable: true, +bad: [{sh>: true}, 3]}", "expected a mapping"},
		{"disabled expression", `+next: {_disable: '${false}', sh>: true}`, "_disable"},
		{"false on group", "+next: {_disable: false, +child: {sh>: true}}", "_disable"},
		{"exported handler", "+next: {sh>: true, _export: {_error: {unknown>: x}}}", "unknown>"},
		{"merged handler", "+next: {sh>: true, _export: {_error: {sh>: true}}, _error: {echo>: ok}}", "more than one operator"},
		{"exported retry", "+next: {sh>: true, _export: {_retry: {limit: -1}}}", "_retry"},
		{"invalid leaf handler", "+next: {sh>: true, _error: {echo>: ok, sh>: false}}", "more than one operator"},
		{"invalid group handler", "+next: {_error: {echo>: ok, sh>: false}, +child: {sh>: true}}", "more than one operator"},
		{"unsupported leaf handler", "+next: {sh>: true, _error: {td_ddl>: null}}", `unsupported operator "td_ddl>"`},
		{"unsupported group handler", "_error: {+cleanup: {_type: td_ddl}}", `unsupported operator "td_ddl>"`},
		{"nested schedule", "+next: {schedule: {daily>: '01:00:00'}, +child: {sh>: true}}", "schedule is only supported at workflow level"},
		{"nested sla", "+next: {sla: {duration: '00:01'}, +child: {sh>: true}}", "sla is only supported at workflow level"},
		{"ignored credential", "+next: {http>: 'http://127.0.0.1:1', authorization: Bearer x}", "unsupported http> setting authorization"},
		{"missing dependency name", "+next: {require>: null}", "require>"},
		{"identity outside dependency", "+next: {sh>: true, project_id: 2}", "project_id"},
		{"operator with children", "+next: {sh>: true, +nested: {sh>: true}}", "subtasks"},
		{"invalid nested task", "+next: {+nested: {unknown>: x.run}}", "unknown>"},
		{"invalid nested name", "+next: {+bad name: {sh>: true}}", "bad name"},
		{"invalid group key", "+next: {oops: true, +child: {sh>: true}}", "oops"},
		{"parallel", "_parallel: yes", "_parallel"},
		{"missing limit", "_parallel: {}", "_parallel"},
		{"zero limit", "_parallel: {limit: 0}", "_parallel"},
		{"fractional limit", "_parallel: {limit: 1.5}", "_parallel"},
		{"extra limit key", "_parallel: {limit: 1, limt: 1}", "_parallel"},
		{"after outside parallel", "+next: {_after: [+first], sh>: true}", "_after"},
		{"after scalar", "_parallel: true\n+next: {_after: +first, sh>: true}", "_after"},
		{"forward edge", "_parallel: true\n+next: {_after: [+later], sh>: true}\n+later: {}", "+later"},
		{"background parallel", "_parallel: true\n+next: {_background: true, sh>: true}", "_background"},
		{"non-secret template", "+next:\n  sh>: echo ${foo:key}", "only ${secret:KEY}"},
		{"env template", "+next: {sh>: true, _env: {V: '${foo:key}'}}", "only ${secret:KEY}"},
		{"env outside commands", "+next: {echo>: hi, _env: {V: x}}", "_env"},
		{"exported env", "_export: {_env: {V: x}}", "_env"},
		{"group secrets", "+next: {_secrets: {a: b}, +child: {sh>: true}}", "_secrets"},
		{"shell argument NUL", `+next: {sh>: true, shell: [sh, "bad\0arg"]}`, "NUL"},
		{"inherited shell secret", `_export: {sh: {shell: [sh, '${secret:key}']}}`, "secret"},
		{"unsupported shell executor", `_export: {sh: {shell: [sh], command_executor: docker}}`, "command_executor"},
		{"ECS task definition", "+next: {sh>: true, ecs: {task_definition_arn: example}}", "ecs"},
		{"ECS task config", "+next: {py>: main.run, agent.command_executor.ecs: {cluster_name: example}}", "agent.command_executor"},
		{"Kubernetes exported", "_export: {kubernetes: {pod: {}}}\n+next: {sh>: true}", "kubernetes"},
		{"Ruby defaults", "_export: {rb: {ecs: {task_definition_arn: example}}}\n+next: {rb>: Main.run}", "rb.ecs"},
		{"Embulk defaults", "+next: {embulk>: job.yml, embulk: {kubernetes: {}}}", "embulk.kubernetes"},
		{"remote handler", "+next: {echo>: ok, _error: {sh>: true, agent: {command_executor: {type: kubernetes}}}}", "agent.command_executor"},
		{"double command", "+next: {sh>: true, _command: false}", "_command"},
		{"include", "!include : other.yml", "!include"},
		{"missing command", "+next:\n  sh>:", "command"},
		{"invalid shell argument", `+next: {sh>: "echo \0"}`, "NUL"},
		{"null group", "+next:", "mapping"},
		{"second document", "---\n+next: {sh>: true}", "single YAML"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := project(t)
			write(t, filepath.Join(dir, "sample.dig"), "+first:\n  sh>: touch unexpected\n"+tc.tail+"\n")
			invoke(t, tc.message, "--project", dir, "sample.dig")
			expectMissing(t, filepath.Join(dir, "unexpected"))
			expectMissing(t, filepath.Join(dir, ".digdag"))
		})
	}
}

func TestRejectUnsupportedInputs(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "local.dig", "+step:\n  sh>: touch unexpected\n")
	invoke(t, "--session", "local", "--session", "2016-02-30")
	invoke(t, "--save", "local", "--save")
	invoke(t, "--start", "local", "--start")
	invoke(t, "once", "--no-save", "local", "--no-save")
	invoke(t, "--max-task-threads", "local", "--max-task-threads", "two")
	invoke(t, "agent.max-task-threads", "local", "-X", "agent.max-task-threads=bad")
	invoke(t, "top-level", "../local.dig")
	invoke(t, "does not exist", "absent.dig")
	invoke(t, "KEY=VALUE", "local", "-p", "missing-equals")
	invoke(t, "KEY=VALUE", "local", "-X", "missing-equals")
	invoke(t, "missing.properties", "local", "-c", "missing.properties")
	invoke(t, "missing.yml", "-P", "missing.yml", "local")
	invoke(t, "once", "-P", "first.yml", "local", "--params-file", "last.yml")
	t.Setenv("DIGDAG_CONFIG", `params.value=\uQQQQ`)
	invoke(t, "DIGDAG_CONFIG", "local")
	expectMissing(t, "unexpected")
	expectMissing(t, ".digdag")
}

func TestNoSaveUsesLastTimeNotResults(t *testing.T) {
	pythonProject(t)
	write(t, "jobs.py", `import digdag
def produce(tag):
    digdag.env.store(value=tag)
`)
	write(t, "job.dig", `timezone: Asia/Taipei
+put: {py>: jobs.produce}
+use: {sh>: 'echo "$session_time $value" >> trace'}
`)
	invoke(t, "", "job", "-o", "state", "-t", "2016-01-01 02:03:04", "-p", "tag=saved")
	localOutput(t, "r", "--no-save", "job.dig", "--save", "state", "-p", "tag=fresh", "--start", "+use")
	invoke(t, "", "job", "--no-save", "-o", "state", "-t", "2017-01-01", "-p", "tag=later")
	// Neither the stored value nor which session is latest may have changed.
	invoke(t, "", "job", "-o", "state", "--start", "+use")
	const first = "2016-01-01T02:03:04+08:00 "
	expectFile(t, "trace", first+"saved\n"+first+"fresh\n2017-01-01T00:00:00+08:00 later\n"+first+"saved\n")
	expectMissing(t, ".digdag")
}

func TestNoSaveSelectionBeforeEffects(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+first: {sh>: printf A >> trace}\n+middle: {sh>: printf B >> trace}\n+last: {sh>: printf C >> trace}\n")
	for _, flag := range []string{"--goal", "-g", "--end", "-e"} {
		invoke(t, "--no-save", "job", flag, "+middle", "--no-save", "-O", "logs")
	}
	invoke(t, "doesn't match", "job", "--no-save", "-s", "+missing")
	invoke(t, "don't work together", "job", "--no-save", "-a", "-s", "+middle")
	expectMissing(t, "logs")
	expectMissing(t, "trace")
	invoke(t, "", "job", "+middle", "--no-save")
	expectFile(t, "trace", "B")
	expectMissing(t, ".digdag")
}

func TestProtectExistingState(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "local.dig", "+first:\n  sh>: touch unexpected\n")
	if err := os.Mkdir("20160101T000000+0000", 0700); err != nil {
		t.Fatal(err)
	}
	const saved = "20160101T000000+0000/+local+first.yml"
	write(t, saved, "state: SUCCESS\n")
	invoke(t, "Java state", "local", "-o", dir, "--rerun")
	invoke(t, "Java state", "local", "-o", dir, "--no-save")
	expectFile(t, saved, "state: SUCCESS\n")
	invoke(t, "unrecognized", "local", "-o", filepath.Dir(saved))
	expectFile(t, saved, "state: SUCCESS\n")
	expectMissing(t, "unexpected")
}

func TestInterruptedTaskIsNotRetried(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	// Digdag's template pass turns $$$$ into the shell's $$ (its PID).
	write(t, "uncertain.dig", "+one:\n  sh>: printf X >> trace; kill -TERM $$$$\n")
	invoke(t, "outcome unknown", "uncertain")
	invoke(t, "outcome unknown", "uncertain", "--rerun")
	expectFile(t, "trace", "X")
}

func TestConfigPrecedence(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	for _, subdir := range []string{"home", "flows"} {
		if err := os.Mkdir(subdir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, "home/config", "params.home: caf\xe9\\u4e00\\\n  more\nparams.x=home\nparams.y=home\n")
	t.Setenv("DIGDAG_CONFIG", "params.x=env\nparams.y=環境\nparams.greet=${user.toUpperCase()}")
	write(t, "other.properties", "params.x=file\nparams.user=from-file\nclient.http.endpoint=unused\n")
	write(t, "attrs.json", `{"user":"json","obj":{"id":7,"keep":true},"data":["yes",3]}`)
	write(t, "flows/show.dig", `+task:
  sh>: |
    echo '${typeof home === "undefined" ? "missing" : home}|${x}|${y}|${greet}|${obj}|${typeof obj.id}' > result
    echo "$user|$data" >> result
`)
	invoke(t, "", "-Xparams.x=system", "-p", "user=a=b", "--project", "flows", "show", "-P", "attrs.json")
	expectFile(t, "flows/result", "café一more|system|環境|A=B|{\"id\":7,\"keep\":true}|number\na=b|[\"yes\",3]\n")
	// An invalid home file must not even be parsed under -c.
	write(t, "home/config", `params.home=\uQQQQ`)
	invoke(t, "", "--project", "flows", "--param", "obj.id=001", "show.dig", "-X", "params.x=system",
		"-c", "other.properties", "--params-file", "attrs.json", "--rerun")
	expectFile(t, "flows/result", "missing|file|環境|JSON|{\"id\":\"001\",\"keep\":true}|string\njson|[\"yes\",3]\n")
}

func TestIncludeOrderAndTypes(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	if err := os.Mkdir("defs", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "main.dig", `_export:
  obj: {z: base, sibling: kept}
!include : defs/jobs.yml
+middle: {sh>: printf M >> trace}
!include : defs/more.yml
+z: {sh>: printf Z >> trace}
+last:
  !include : defs/body.yml
`)
	write(t, "defs/jobs.yml", `+z: {sh>: printf BAD >> trace}
!include : nested.yml
_export: {obj: {z: win, a: yes}}
`)
	write(t, "defs/nested.yml", "+a: {sh>: printf A >> trace}\n")
	write(t, "defs/more.yml", "+b: {sh>: printf B >> trace}\n")
	write(t, "defs/body.yml", `sh>: echo '|${obj}|${array}|${typeof array[2]}|${typeof array[4]}' >> trace`)
	write(t, "params.yml", "!include : defs/values.yml\n")
	write(t, "defs/values.yml", "array: [yes, 10:00:00, 2016-01-01, TRUE, True, 0.25, 1.25, 0123, 009, null]\n")
	invoke(t, "", "main", "-P", "params.yml")
	expectFile(t, "trace", `ZAMB|{"z":"win","sibling":"kept","a":"yes"}|["yes","10:00:00","2016-01-01","TRUE",true,"0.25",1.25,83,"009",null]|string|boolean`+"\n")
}

func TestYAMLAliasesAndResume(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `!include : blocks.yml
+last:
  sh>: echo '|${obj}|${copy}|${selected}|${again}' >> trace
`)
	write(t, "blocks.yml", `+first: &batch
  +one: {sh>: 'printf A >> trace'}
  +two: {sh>: 'printf B >> trace'}
+second:
  +pre: {sh>: 'printf P >> trace'}
  <<: *batch
  +one: {sh>: 'printf C >> trace'}
  +end: {sh>: 'printf E >> trace'}
+third: *batch
`)
	write(t, "params.yml", `obj: &defaults {x: first, nested: {old: 1, sibling: yes}}
copy: *defaults
other: &more {x: last, y: ok}
selected: {before: start, <<: [*defaults, *more], nested: {explicit: 2}, after: end}
typed: &typed [0123, yes, 0.25, True, 10:00:00, 2016-01-01, null]
again: *typed
`)
	args := []string{"job", "-P", "params.yml", "-p", "copy.nested.old=changed", "--session", "2016-01-01"}
	const trace = `ABPCBEAB|{"x":"first","nested":{"old":1,"sibling":"yes"}}|{"x":"first","nested":{"old":"changed","sibling":"yes"}}|{"before":"start","x":"first","nested":{"explicit":2},"y":"ok","after":"end"}|[83,"yes","0.25",true,"10:00:00","2016-01-01",null]` + "\n"
	invoke(t, "", args...)
	expectFile(t, "trace", trace)
	invoke(t, "", args...)
	expectFile(t, "trace", trace)
	invoke(t, "", append(args, "--goal", "+second")...)
	expectFile(t, "trace", trace+"PCBE")
}

func TestRejectedInputsHaveNoEffects(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "show.dig", "+first: {sh>: touch unexpected}\n")
	write(t, "child.yml", "obj: {id: 1, id: 2}\n")
	write(t, "fields.yml", "!include : child.yml\n")
	invoke(t, "Duplicated keys", "show", "-P", "fields.yml")
	write(t, "child.yml", "!include : fields.yml\n")
	invoke(t, "recursive !include", "show", "-P", "fields.yml")
	write(t, "child.yml", "obj: &obj {key: value}\n")
	write(t, "fields.yml", "!include : child.yml\ncopy: *obj\n")
	invoke(t, "unknown anchor", "show", "-P", "fields.yml")
	write(t, "fields.yml", "obj: &obj {key: value}\n!include : child.yml\n")
	write(t, "child.yml", "copy: *obj\n")
	invoke(t, "unknown anchor", "show", "-P", "fields.yml")
	outside := filepath.Join(t.TempDir(), "values.yml")
	write(t, outside, "value: outside\n")
	if err := os.Symlink(outside, "outside.yml"); err != nil {
		t.Fatal(err)
	}
	write(t, "fields.yml", "!include : outside.yml\n")
	invoke(t, "!include", "show", "-P", "fields.yml")
	write(t, "fields.yml", "nest: private_value\n")
	err := execute([]string{"run", "-p", "nest.key=leaf", "show", "-P", "fields.yml"})
	if err == nil || !strings.Contains(err.Error(), "nest.key") || strings.Contains(err.Error(), "private_value") {
		t.Fatalf("expected a redacted scalar conflict: %v", err)
	}
	invoke(t, "database.type", "show", "-X", "database.type=h2")
	expectMissing(t, "unexpected")
	expectMissing(t, ".digdag")
}

func TestParentChildCollisions(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "show.dig", "+task:\n  sh>: echo '${a}' >> trace\n")
	for _, flag := range []string{"-p", "-X"} {
		prefix := ""
		if flag == "-X" {
			prefix = "params."
		}
		parent, child := prefix+"a=parent", prefix+"a.b.c=child"
		invoke(t, "a.b.c", "show", flag, child, flag, parent)
		invoke(t, "a.b.c", "show", flag, parent, flag, child)
	}
	expectMissing(t, "trace")
	expectMissing(t, ".digdag")

	// Repeated leaves and cross-layer replacement are unambiguous.
	invoke(t, "", "show", "-X", "params.a.keep=old", "-p", "a=first", "-p", "a=last")
	write(t, "obj.yml", "a: {keep: yaml}\n")
	invoke(t, "", "show", "-p", "a=cli", "-P", "obj.yml", "--rerun")
	expectFile(t, "trace", "last\ncli\n")
}

func TestExpressionTimingAndRecovery(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "job.dig", `_export:
  x: top
  derived: ${x + "-d"}
+before:
  _export:
    x: first
  label: ${x + "-task"}
  sh>: |
    echo '${label}|${derived}|${task_name}|${session_time}' >> trace
    echo "$x $label $derived" >> trace
+needs:
  sh>: echo '${x}|${derived}|${typeof label}|${needed}|${typeof later}' >> trace
  later: last
+after:
  sh>: echo done >> trace
`)
	invoke(t, "ReferenceError: needed", "job", "-p", "task_name=spoof", "-p", "session_time=wrong", "-t", "2016-01-01")
	before := "first-task|first-d|+job+before|2016-01-01T00:00:00+00:00\nfirst first-task first-d\n"
	expectFile(t, "trace", before)
	invoke(t, "", "job", "-p", "needed=ready")
	expectFile(t, "trace", before+"top|top-d|undefined|ready|undefined\ndone\n")
	// A saved success must not re-evaluate an expression whose input is gone.
	invoke(t, "", "job")
	expectFile(t, "trace", before+"top|top-d|undefined|ready|undefined\ndone\n")
}

func TestSessionTimeAcrossDST(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "dst.dig", `timezone: America/Los_Angeles
+show:
  sh>: echo '${session_time}|${moment(session_time).subtract(1,"hours").format()}|${session_tz_offset}' >> trace
`)
	invoke(t, "", "dst", "-t", "2016-03-13 02:30:00")
	invoke(t, "", "dst", "-t", "2016-03-13 03:30:00")
	invoke(t, "", "dst", "-t", "2016-11-06 01:30:00")
	invoke(t, "", "dst")
	expectFile(t, "trace", "2016-03-13T03:30:00-07:00|2016-03-13T01:30:00-08:00|-0700\n"+
		"2016-11-06T01:30:00-07:00|2016-11-06T00:30:00-07:00|-0700\n")
}

func TestSystemVSessionTimeAcrossDST(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "dst.dig", `timezone: SystemV/EST5EDT
+show:
  sh>: echo '${session_time}|${moment(session_time).subtract(1,"hours").format()}|${session_tz_offset}' >> trace
`)
	invoke(t, "", "dst", "-t", "2016-04-24 02:30:00")
	invoke(t, "", "dst", "-t", "2016-04-24 03:30:00")
	invoke(t, "", "dst", "-t", "2016-10-30 01:30:00")
	invoke(t, "", "dst")
	expectFile(t, "trace", "2016-04-24T03:30:00-04:00|2016-04-24T01:30:00-05:00|-0400\n"+
		"2016-10-30T01:30:00-04:00|2016-10-30T00:30:00-04:00|-0400\n")
}
