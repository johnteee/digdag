package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelectionUsesDependenciesNotDeclarationRange(t *testing.T) {
	t.Chdir(project(t))
	write(t, "dag.dig", `+prepare: {sh>: printf P >> trace}
+group:
  _parallel: true
  +a: {sh>: printf A >> trace}
  +unrelated:
    sh>: echo '${needed}' >> other
  +b:
    _after: [+a, +a]
    +one: {sh>: printf B >> trace}
    +two: {sh>: printf C >> trace}
  +c: {_after: [+b], sh>: printf D >> trace}
+join: {sh>: printf J >> trace}
`)
	// A cold goal needs its transitive prerequisites, but not the unrelated
	// sibling's missing input. A subsequent plain run reuses even empty results.
	invoke(t, "", "-g", "+group+b+two", "dag", "-t", "2016-01-01")
	expectFile(t, "trace", "PABC")
	invoke(t, "", "dag")
	expectFile(t, "trace", "PABC")
	expectMissing(t, "other")
	invoke(t, "", "dag", "--start", "+b", "--end", "+c")
	expectFile(t, "trace", "PABCBC")
	invoke(t, "", "dag", "--rerun", "-e", "+two")
	expectFile(t, "trace", "PABCBCPAB")
	// A parallel start forces independent siblings, not just later tasks.
	invoke(t, "", "dag", "-s", "+c", "-p", "needed=ready")
	expectFile(t, "trace", "PABCBCPABDJ")
	expectFile(t, "other", "ready\n")
}

func TestOrderedTaskMappings(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", "+emit: [{sh>: touch wrong}, {sh>: printf C >> trace}]\n")
	write(t, "job.dig", `+before: [{sh>: touch wrong}, {sh>: printf A >> trace}]
+group:
  - +first: {wrong>: replaced}
    +second: {call>: child}
  - +first:
      - _export: {discard: stale}
        sh>: printf '${typeof discard}' >> trace
      - _export: {keep: B}
        sh>: printf '${keep}:${typeof discard}' >> trace
+empty: []
+last:
  if>: true
  _do:
    +generated: [{sh>: touch wrong}, {sh>: printf D >> trace}]
`)
	expectIssues(t, compatibility(t, false, "check", "--compat"), "0 static issues")
	invoke(t, "", "job", "-d", "--no-save", "-t", "2016-01-01")
	expectMissing(t, "trace")
	invoke(t, "", "job", "-t", "2016-01-01")
	expectFile(t, "trace", "AB:undefinedCD")
	invoke(t, "", "job")
	expectFile(t, "trace", "AB:undefinedCD")
	expectMissing(t, "wrong")

	write(t, "child.dig", "+emit:\n  - td>: old\n  - td>: PRIVATE\n")
	out := compatibility(t, true, "check", "--compat")
	expectIssues(t, out, "child.dig:3 +child+emit: unsupported operator td>",
		"child.dig:3 +job+group+second/call+emit: unsupported operator td>")
}

func TestNestedTimezoneDoesNotChangeTheSession(t *testing.T) {
	t.Chdir(project(t))
	for _, zone := range []string{"Asia/Tokyo", "Not/AZone", "{a: b}", ""} {
		write(t, "job.dig", `timezone: America/New_York
+group:
  timezone: `+zone+`
  +show: {sh>: 'echo "group ${timezone} ${session_local_time}" >> trace'}
+check:
  sh>: "true"
  _check:
    timezone: `+zone+`
    +show: {sh>: 'echo "check ${timezone}" >> trace'}
+do:
  if>: true
  _do:
    timezone: `+zone+`
    +show: {sh>: 'echo "do ${timezone}" >> trace'}
+fail:
  fail>: expected
  _error:
    timezone: `+zone+`
    +show: {sh>: 'echo "error ${timezone}" >> trace'}
`)
		invoke(t, "expected", "job", "-t", "2016-01-01", "--rerun")
		expectFile(t, "trace", "group America/New_York 2016-01-01 00:00:00\ncheck America/New_York\ndo America/New_York\nerror America/New_York\n")
		if err := os.Remove("trace"); err != nil {
			t.Fatal(err)
		}
	}
}

// An empty timezone is UTC, in a called workflow too.
func TestEmptyTimezone(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", "timezone:\n+show: {sh>: 'echo \"${task_name} ${timezone}\" >> trace'}\n")
	for _, zone := range []string{"", "null", `""`, `" "`} {
		write(t, "job.dig", "timezone: "+zone+"\n+show: {sh>: 'echo \"${timezone} ${session_time}\" >> trace'}\n+call: {call>: child}\n")
		invoke(t, "", "job", "-t", "2016-01-01", "--rerun")
		expectFile(t, "trace", "UTC 2016-01-01T00:00:00+00:00\n+job+call^sub+show UTC\n")
		if err := os.Remove("trace"); err != nil {
			t.Fatal(err)
		}
	}
	for _, zone := range []string{"8", "true", "{a: b}", "Local"} {
		write(t, "job.dig", "timezone: "+zone+"\n+show: {sh>: touch trace}\n")
		invoke(t, "expected a timezone name", "job", "-t", "2016-01-01")
		expectMissing(t, "trace")
	}
}

// Region names come from the embedded database, not the host. Java rejects
// these abbreviations; a Mac currently accepts them from /usr/share/zoneinfo.
func TestEmbeddedTimezoneNames(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "timezone: Asia/Taipei\n+show: {sh>: 'echo ${timezone} >> trace'}\n")
	invoke(t, "", "job", "-t", "2016-01-01", "--rerun")
	expectFile(t, "trace", "Asia/Taipei\n")
	for _, zone := range []string{"EST", "MST", "ROC", "posixrules", "asia/tokyo", "Factory"} {
		write(t, "job.dig", "timezone: "+zone+"\n+show: {sh>: touch trace}\n")
		invoke(t, "unknown time zone", "job", "-t", "2016-01-01", "--rerun")
	}
}

// Nested call> files are not top-level workflows, but a new run still
// rejects a host abbreviation that GO-40 no longer accepts as input.
func TestCallRejectsNestedHostTimezone(t *testing.T) {
	t.Chdir(project(t))
	if err := os.Mkdir("sub", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "sub/helper.dig", "timezone: EST\n+show: {sh>: 'echo ran >> trace'}\n")
	write(t, "job.dig", "+call: {call>: sub/helper}\n")
	invoke(t, "unknown time zone", "job", "-t", "2016-01-01")
	expectMissing(t, "trace")
}

// Java SystemV keeps standard time on the modern US spring-forward date.
// EST5EDT follows federal US rules, including no DST in 1920.
func TestSystemVAndUSAliasSessions(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `timezone: SystemV/EST5EDT
+show:
  sh>: echo '${timezone}|${session_time}|${session_tz_offset}' >> trace
`)
	invoke(t, "", "job", "-t", "2016-03-13 02:30:00")
	invoke(t, "", "job", "-t", "2016-04-24 02:30:00")
	invoke(t, "", "job", "-t", "2016-10-30 01:30:00")
	expectFile(t, "trace", "SystemV/EST5EDT|2016-03-13T02:30:00-05:00|-0500\n"+
		"SystemV/EST5EDT|2016-04-24T03:30:00-04:00|-0400\n"+
		"SystemV/EST5EDT|2016-10-30T01:30:00-04:00|-0400\n")
	write(t, "est.dig", `timezone: EST5EDT
+show:
  sh>: echo '${timezone}|${session_time}|${session_tz_offset}' >> trace
`)
	invoke(t, "", "est", "-t", "2016-03-13 02:30:00")
	invoke(t, "", "est", "-t", "1920-07-01 12:00:00")
	invoke(t, "", "est", "-t", "1943-07-01 12:00:00")
	expectFile(t, "trace", "SystemV/EST5EDT|2016-03-13T02:30:00-05:00|-0500\n"+
		"SystemV/EST5EDT|2016-04-24T03:30:00-04:00|-0400\n"+
		"SystemV/EST5EDT|2016-10-30T01:30:00-04:00|-0400\n"+
		"EST5EDT|2016-03-13T03:30:00-04:00|-0400\n"+
		"EST5EDT|1920-07-01T12:00:00-05:00|-0500\n"+
		"EST5EDT|1943-07-01T12:00:00-04:00|-0400\n")
}

// Local resume keys the UTC instant. A GO-40 zip mapping stored 1920-07-01
// 12:00 EST5EDT as 16:00Z; the current federal rules store 17:00Z. Repeating
// the same wall clock therefore misses the old file. --session last reopens
// the saved instant and skips, even though that instant is now 11:00-05:00.
func TestUSAliasLocalResumeKeysUTCInstant(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `timezone: EST5EDT
+mark:
  sh>: echo "run ${session_time} ${session_tz_offset}" >> marker
`)
	invoke(t, "", "job", "-t", "1920-07-01 12:00:00", "-o", "state")
	expectFile(t, "marker", "run 1920-07-01T12:00:00-05:00 -0500\n")
	current := "state/.digdag-go-v1/job/19200701T170000Z"
	legacy := "state/.digdag-go-v1/job/19200701T160000Z"
	if _, err := os.Stat(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(current, legacy); err != nil {
		t.Fatal(err)
	}
	invoke(t, "", "job", "-t", "1920-07-01 12:00:00", "-o", "state")
	expectFile(t, "marker", "run 1920-07-01T12:00:00-05:00 -0500\n"+
		"run 1920-07-01T12:00:00-05:00 -0500\n")
	if _, err := os.Stat(legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(current); err != nil {
		t.Fatal(err)
	}

	dir := project(t)
	t.Chdir(dir)
	write(t, "job.dig", `timezone: EST5EDT
+mark:
  sh>: echo "run ${session_time} ${session_tz_offset}" >> marker
`)
	invoke(t, "", "job", "-t", "1920-07-01 12:00:00", "-o", "state")
	if err := os.Rename("state/.digdag-go-v1/job/19200701T170000Z",
		"state/.digdag-go-v1/job/19200701T160000Z"); err != nil {
		t.Fatal(err)
	}
	invoke(t, "", "job", "--session", "last", "-o", "state")
	expectFile(t, "marker", "run 1920-07-01T12:00:00-05:00 -0500\n")
	if _, err := os.Stat("state/.digdag-go-v1/job/19200701T160000Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("state/.digdag-go-v1/job/19200701T170000Z"); err == nil {
		t.Fatal("--session last opened a new UTC key")
	}
}

// Java registers every static graph but only runs the selected workflow.
func TestRunChecksOtherTimezones(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+t: {sh>: touch done}\n")
	for _, tc := range []struct{ body, message string }{
		{"timezone: Not/AZone\n+x: {sh>: 'true'}", "other.dig:1"},
		{"timezone: EST\n+x: {sh>: 'true'}", "other.dig:1"},
		{"timezone: ROC\n+x: {sh>: 'true'}", "other.dig:1"},
		{"_export: 2\n+x: {echo>: ok}", "_export must be a mapping"},
		{"+invalid: {sh>: echo first, echo>: second}", "more than one operator"},
		{"+g: {+a: {td>: x, +b: {sh>: x}}}", "can't have subtasks"},
		{"+g: {+a: {td>: x, _error: {echo>: x, sh>: y}}}", "more than one operator"},
		{"_error: {echo>: x, sh>: y}\n+x: {td>: x}", "more than one operator"},
		{"+g: {unknown: true, +x: {td>: x}}", "unsupported group key"},
		{"+g: {_parallel: true, +a: {_after: [+b], td>: x}, +b: {td>: x}}", "does not exist"},
		{"+g: {+a: {td>: x, _after: [+b]}}", "requires a parallel parent"},
		{"_parallel: true\n+x: {td>: x, _background: 1}", "invalid under _parallel"},
		{"+g: {+a: [{sh>: x}, {echo>: y}]}", "more than one operator"},
		{"+g: [{+a: {td>: x}}, {+a: {echo>: y}}]", ""},
		{"+g: {_parallel: {limit: 0}, +a: {td>: x}, +b: {td>: y, _after: [+a]}}", ""},
		{"+x: {_disable: true, sh>: echo, echo>: ignored}", ""},
		{"+x: {_type: plugin, td>: x, _export: 2, _retry: bad, _check: {echo>: x, sh>: y}}", ""},
		{"+x: {loop>: 1, _do: {sh>: x, echo>: y}}", ""},
		{"timezone:\n+x: {sh>: 'true'}", ""},
		{"+x: {td>: query.sql, docker: {image: a}, _error: {td_ddl>: null}}", ""},
		{"_export:\n+g: {sla: {duration: '00:01'}, _secrets: {a: b}, _error: null, +x: {sh>: 'true', _disable: 0}}", ""},
		{"schedule: {daily>: nope}\nsla: 5\n+x: {sh>: 'true'}", ""},
	} {
		write(t, "other.dig", tc.body+"\n")
		for _, args := range [][]string{{"job", "-d"}, {"job"}} {
			invoke(t, tc.message, append(args, "-t", "2016-01-01", "--rerun")...)
		}
		if tc.message != "" {
			expectMissing(t, "done")
			continue
		}
		expectFile(t, "done", "")
		if err := os.Remove("done"); err != nil {
			t.Fatal(err)
		}
	}
}

// The behavior contract names this example. Both included files declare a
// timezone of their own.
func TestIncludeExample(t *testing.T) {
	examples, err := filepath.Abs("../../../examples")
	if err != nil {
		t.Fatal(err)
	}
	pythonProject(t)
	if err := os.CopyFS("tasks", os.DirFS(filepath.Join(examples, "tasks"))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"include.dig", "basic.dig", "conditions.dig"} {
		data, err := os.ReadFile(filepath.Join(examples, name))
		if err != nil {
			t.Fatal(err)
		}
		write(t, name, string(data))
	}
	out := localOutput(t, "run", "include", "-t", "2016-01-01")
	first, last := "this task runs first.\nthis task runs next.\n", "\nusing file: output.bz2\n"
	if !strings.HasPrefix(out, first) || !strings.HasSuffix(out, last) {
		t.Errorf("expected basic.dig, then the choice from conditions.dig: %q", out)
	}
}

func TestPositionalSubtreeAndScopedExports(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `_export:
  v: root
  label: ${v + '-job'}
  obj: {x: root, keep: yes}
+before: {sh>: touch before}
+outer:
  _export: {v: outer, obj: {x: outer}}
  +inner:
    _export: {visible: inner}
    +show:
      sh>: echo '${task_name}|${label}|${obj}|${visible}' >> trace
  +show:
    _export: {v: leaf}
    sh>: echo '${label}|${obj.x}|${typeof visible}' >> trace
+after:
  sh>: echo '${label}|${obj.x}|${typeof visible}' >> trace
`)
	invoke(t, "", "job", "+inner", "--goal", "+job+inner+show")
	expectMissing(t, "before")
	const first = "+job+outer+inner+show|root-job|{\"x\":\"root\",\"keep\":\"yes\"}|inner\n"
	expectFile(t, "trace", first)
	// The full original name is also the key used on the next full run.
	invoke(t, "", "job")
	expectFile(t, "before", "")
	const rest = "leaf-job|outer|undefined\nroot-job|root|undefined\n"
	expectFile(t, "trace", first+rest)
	invoke(t, "", "job", "-g", "+inner")
	expectFile(t, "trace", first+rest+"+job+outer+inner+show|outer-job|{\"x\":\"outer\",\"keep\":\"yes\"}|inner\n")
}

func TestSelectionErrorsPrecedeEffects(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+left: {+same: {sh>: touch wrong}}\n+right: {+same: {sh>: touch wrong}}\n")
	invoke(t, "[+job+left+same, +job+right+same]", "job", "-g", "+same")
	invoke(t, "doesn't match", "job", "+left", "--end", "+right")
	invoke(t, "pattern", "job", "-s", "+left++same")
	invoke(t, "pattern", "job", "-g", "e")
	invoke(t, "don't work together", "job", "--start", "+left", "-g", "+right")
	invoke(t, "don't work together", "job", "--goal", "+left", "-e", "+right")
	invoke(t, "don't work together", "job", "-a", "-g", "+left")
	invoke(t, "don't work together", "job", "--all", "-s", "+left")
	invoke(t, "once", "job", "-g", "+left", "--goal", "+right")
	invoke(t, "once", "job", "--max-task-threads", "1", "--max-task-threads", "2")
	expectMissing(t, "wrong")
	expectMissing(t, ".digdag")
}

func TestLiteralTaskSelectionAndReplay(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+before: {sh>: printf A >> trace}
+outer:
  _parallel: true
  +b^c: {sh>: 'printf "$task_name" >> trace'}
  +next: {_after: ['+b^c'], sh>: printf B >> trace}
+other:
  +b^c: {sh>: printf C >> trace}
`)
	invoke(t, "[+job+outer+b^c, +job+other+b^c]", "job", "--start", "^c")
	for _, pattern := range []string{"b^c", "+b^", "+^c"} {
		invoke(t, "pattern", "job", pattern)
	}
	expectMissing(t, ".digdag")
	expectMissing(t, "trace")
	invoke(t, "", "job", "+outer+b^c", "--goal", "+job+b^c")
	invoke(t, "", "job", "--goal", "+next")
	invoke(t, "", "job") // the excluded +other+b^c has an empty result
	expectFile(t, "trace", "+job+outer+b^cAB")
	invoke(t, "", "job", "--start", "+outer+b^c", "--end", "+other+b^c")
	expectFile(t, "trace", "+job+outer+b^cAB+job+outer+b^cB")
}

func TestLiteralTaskGeneratedDescendants(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+g:
  +b^c:
    if>: ${enabled}
    _do:
      +d^e: {sh>: 'echo "$task_name" >> trace'}
    _check: {sh>: 'echo "$task_name" >> trace'}
  +end: {sh>: printf Z >> trace}
`)
	invoke(t, "", "job", "^c", "-p", "enabled=true")
	const children = "+job+g+b^c^sub+d^e\n+job+g+b^c^check\n"
	expectFile(t, "trace", children)
	// No enabled parameter: both the saved expansion and the child keys
	// must survive extraction and a subsequent full invocation.
	invoke(t, "", "job")
	expectFile(t, "trace", children+"Z")
	invoke(t, "", "job", "--start", "+end")
	expectFile(t, "trace", children+"Z"+children+"Z")
}

func TestParallelBatchesAndNestedScopes(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `_export: {side: outside}
+prepare:
  _parallel: {limit: 2}
  +left:
    _export: {side: left}
    +work:
      sh>: |
        touch left.in
        i=0; until test -f right.in; do i=$((i+1)); test $i -lt 200 || exit 7; sleep .02; done
        echo '${task_name} ${side}' >> order
    +done: {sh>: touch left.done}
  +right:
    _export: {side: right}
    +work:
      sh>: |
        touch right.in
        i=0; until test -f left.done; do i=$((i+1)); test $i -lt 200 || exit 8; sleep .02; done
        echo '${task_name} ${side}' >> order
        touch right.done
  +next:
    sh>: test -f left.done && test -f right.done && echo $side >> order
  +sibling: {sh>: touch sibling}
+join: {sh>: test -f sibling && echo joined >> order}
`)
	// Each branch must enter before either can finish. A parent must never
	// occupy a worker, and the CLI cap must override the lower property.
	invoke(t, "", "job", "--max-task-threads", "2", "-Xagent.max-task-threads=1", "-g", "+next")
	const expected = "+job+prepare+left+work left\n+job+prepare+right+work right\noutside\n"
	expectFile(t, "order", expected)
	expectMissing(t, "sibling")
	invoke(t, "", "job", "--start", "+sibling")
	expectFile(t, "order", expected+"outside\njoined\n")
}

func TestGlobalLimitAcrossBranches(t *testing.T) {
	t.Chdir(project(t))
	write(t, "work.yml", `sh>: |
  mkdir busy || exit 9
  echo "$task_name" >> trace
  sleep .03
  rmdir busy
`)
	write(t, "job.dig", `_parallel: true
+branch:
  _parallel: true
  +a:
    !include : work.yml
  +b:
    !include : work.yml
+c:
  !include : work.yml
`)
	write(t, "one.properties", "agent.max-task-threads=1\n")
	invoke(t, "", "job", "-c", "one.properties", "-Xagent.max-task-threads=3")
	invoke(t, "", "job", "--rerun", "-Xagent.max-task-threads=3", "--max-task-threads", "1")
	trace, err := os.ReadFile("trace")
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range []string{"+job+branch+a", "+job+branch+b", "+job+c"} {
		if strings.Count(string(trace), task+"\n") != 2 {
			t.Fatalf("expected two executions of %s, got %s", task, trace)
		}
	}
}

func TestBackgroundAndEmptyGroups(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+first:
  sh>: |
    i=0; until test -f entered; do i=$((i+1)); test $i -lt 200 || exit 7; sleep .02; done
    touch first
+back:
  _background: true
  +child: {sh>: touch entered}
+empty: {}
+join: {sh>: test -f first && test -f entered && printf J >> trace}
`)
	invoke(t, "", "job", "--max-task-threads", "2")
	invoke(t, "", "job")
	expectFile(t, "trace", "J")
	write(t, "empty.dig", "+group: {}\n")
	invoke(t, "", "empty")
	invoke(t, "", "empty", "--goal", "+group")
	write(t, "empty.dig", "+group: {+new: {sh>: printf N >> trace}}\n")
	invoke(t, "", "empty")
	expectFile(t, "trace", "JN")
}

func TestBackgroundIntegerCoercion(t *testing.T) {
	for _, value := range []string{"true", "1", "-1"} {
		t.Run(value, func(t *testing.T) {
			t.Chdir(project(t))
			// Neither task may finish before both have started. The join
			// must see both effects, regardless of their finish order.
			write(t, "job.dig", `+prep: {sh>: touch prepared}
+a:
  sh>: |
    test -f prepared || exit 1
    touch a
    i=0; until test -f b; do i=$((i+1)); test $i -lt 200 || exit 2; sleep .02; done
    touch a.done
+b:
  _background: `+value+`
  sh>: |
    touch b
    i=0; until test -f a; do i=$((i+1)); test $i -lt 200 || exit 3; sleep .02; done
    touch b.done
+c: {sh>: test -f a.done && test -f b.done && printf C >> trace}
`)
			if err := execute([]string{"check", "job"}); err != nil {
				t.Fatal(err)
			}
			invoke(t, "", "job", "-d", "--no-save", "-t", "2016-01-01")
			expectMissing(t, "a")
			invoke(t, "", "job", "--max-task-threads", "2", "-t", "2016-01-01")
			expectFile(t, "trace", "C")
		})
	}
	for _, value := range []string{"false", "0", "''"} {
		t.Run(value, func(t *testing.T) {
			t.Chdir(project(t))
			// A cold goal includes A only if B has a real upstream edge.
			write(t, "job.dig", `+a: {sh>: printf A >> trace}
+b: {_background: `+value+`, sh>: printf B >> trace}
+c: {sh>: printf C >> trace}
`)
			invoke(t, "", "job", "--goal", "+b", "-t", "2016-01-01")
			expectFile(t, "trace", "AB")
			// The goal saved an empty result for C. Only an explicit
			// start at C should run it without repeating its prerequisites.
			invoke(t, "", "job")
			expectFile(t, "trace", "AB")
			invoke(t, "", "job", "--start", "+c")
			expectFile(t, "trace", "ABC")
		})
	}
	t.Chdir(project(t))
	for _, tc := range []struct{ body, message string }{
		{"_parallel: true\n+a: {_background: 1, sh>: touch wrong}", "_background: true is invalid under _parallel"},
		{"+a: {sh>: touch wrong}\n+b: {_background: '1', sh>: touch wrong}", "_background"},
		{"+a: {sh>: touch wrong}\n+b: {_background: 1.0, sh>: touch wrong}", "_background"},
		{"_parallel: 1\n+a: {sh>: touch wrong}", "_parallel"},
	} {
		write(t, "job.dig", tc.body+"\n")
		invoke(t, tc.message, "job", "-d", "--no-save", "-t", "2016-01-01")
		if err := execute([]string{"check", "job"}); err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Fatalf("check %q: %v", tc.body, err)
		}
		invoke(t, tc.message, "job", "--rerun", "-t", "2016-01-01")
		expectMissing(t, "wrong")
	}
}

func TestParallelFailureAndRecovery(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+group:
  _parallel: true
  +fail: {sh>: test -f ready || exit 7}
  +good:
    +one: {sh>: printf A >> safe}
    +two: {sh>: printf B >> safe}
  +blocked: {_after: [+fail], sh>: printf C >> trace}
  +independent: {_after: [+good], sh>: printf D >> safe}
+join: {sh>: printf J >> trace}
`)
	invoke(t, "+job+group+fail: Command failed with code 7", "job", "--max-task-threads", "1")
	expectMissing(t, "trace")
	expectFile(t, "safe", "ABD")
	write(t, "ready", "")
	invoke(t, "", "job")
	expectFile(t, "safe", "ABD")
	expectFile(t, "trace", "CJ")
	write(t, "errors.dig", "_parallel: true\n+a: {sh>: exit 7}\n+b: {sh>: exit 8}\n")
	err := execute([]string{"run", "errors"})
	if err == nil || !strings.Contains(err.Error(), "+errors+a: Command failed with code 7") || !strings.Contains(err.Error(), "+errors+b: Command failed with code 8") {
		t.Fatalf("expected both failures, got %v", err)
	}
}

func TestLegacyCheckAndNewLiteralSibling(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+outer:
  +b:
    sh>: printf P >> trace
    _check: {sh>: printf C >> trace}
  +b^check: {sh>: printf U >> trace}
`)
	// A saved session from before literal carets were supported. Only
	// the generated check could have written this success.
	const path = "state/.digdag-go-v1/job/20160101T000000Z"
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, path, `start +job+outer+b
start +job+outer+b^check
success +job+outer+b^check
success +job+outer+b
group +job+outer
group +job
`)
	invoke(t, "", "job", "-o", "state")
	invoke(t, "", "job", "-o", "state")
	expectFile(t, "trace", "U")
}

func TestParallelJournalRecovery(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "_parallel: true\n+a: {sh>: printf A >> trace}\n+b: {sh>: printf B >> trace}\n")
	const path = "state/.digdag-go-v1/job/20160101T000000Z"
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const both = "start +job+a\nstart +job+b\n"
	for _, tc := range []struct{ data, message string }{
		{"", "invalid session state"},
		{both + "wait +job+a\n", "invalid sequence"},
		{both, "+job+a, +job+b: outcome unknown"},
		{both + "success +job+b\n", "+job+a: outcome unknown"},
		{both + "start +job+a\n", "invalid sequence"},
		{both + "empty +job+b\n", "invalid sequence"},
		{both + "success +job+c\n", "invalid sequence"},
		{both + "success +job+b", "incomplete"},
		{"start +job++a\n", "invalid task"},
		{"start +job+a^other\n", "invalid task"},
		{"start +job~+a^b~\n", "invalid task"},
		{"start +job+g~+a~\n", "invalid task"},
		{"start +job+g~+a^b\n", "invalid task"},
		{"start +job+g~+a^b~\n", "+job+g+a^b: outcome unknown"},
		{both + "result +job+b\t{\"store_params\":{\"v\":1}}\n", "+job+a: outcome unknown"},
		{both + "result +job+b\t{\"store_params\":", "incomplete"},
		{both + "result +job+b\t{\"store_params\":3}\n", "invalid result"},
		{both + "result +job+b\t{}\n", "invalid result"},
		{"result +job+b\t{\"store_params\":{\"v\":1}}\n", "invalid sequence"},
	} {
		write(t, path, tc.data)
		invoke(t, tc.message, "job", "-o", "state", "--rerun")
		expectMissing(t, "trace")
		expectFile(t, path, tc.data)
	}
	write(t, path, both+"success +job+b\nfailed +job+a\n")
	invoke(t, "", "job", "-o", "state")
	expectFile(t, "trace", "A")
}
