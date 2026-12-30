package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIfStringConditions(t *testing.T) {
	for _, tc := range []struct{ condition, want string }{
		{"' true '", "TA"},
		{"' false '", "FA"},
		{"'null'", "FA"},
		{"${enabled}", "TA"},
		{"${disabled}", "FA"},
	} {
		t.Run(tc.condition, func(t *testing.T) {
			t.Chdir(project(t))
			write(t, "job.dig", `+choose:
  _export: {enabled: ' true ', disabled: ' false '}
  if>: `+tc.condition+`
  _do: {sh>: printf T >> trace}
  _else_do: {sh>: printf F >> trace}
+after: {sh>: printf A >> trace}
`)
			compatibility(t, false, "check", "--compat")
			invoke(t, "", "job")
			expectFile(t, "trace", tc.want)
		})
	}
}

func TestIfNullCommandRejectedBeforeEffects(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+before: {sh>: touch wrong}
+choose: {if>: null, _else_do: {sh>: touch wrong}}
`)
	invoke(t, "if> requires a command", "job")
	expectMissing(t, "wrong")
}

func TestIterationScopeAndResume(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `_export: {i: outer}
+none: {loop>: -1, _do: {fail>: unexpected}}
+empty: {for_range>: {from: 2, to: 1, slices: 2}, _do: {fail>: unexpected}}
+repeat:
  loop>: ${n}
  count: 2
  _parallel: {limit: 1}
  _do:
    _export: {i: shadowed, keep: ok}
    sh>: echo "$task_name $i $keep" >> trace
+range:
  for_range>: {from: -2, to: 5, slices: 3}
  _do:
    sh>: echo "$task_name ${range.index} ${range.from} ${range.to} $i" >> trace
+last:
  for_range>: '{"from":2,"to":6,"step":3}'
  _do: {sh>: 'echo "$task_name ${range.index}" >> trace'}
  _check: {sh>: 'echo "$task_name ${typeof range}" >> trace'}
`)
	invoke(t, "", "job", "-p", "n=4")
	invoke(t, "", "job") // n is no longer available; replay the committed expansions
	expectFile(t, "trace", `+job+repeat^sub+loop-0 0 ok
+job+repeat^sub+loop-1 1 ok
+job+range^sub+range-from=-2&to=1 0 -2 1 outer
+job+range^sub+range-from=1&to=4 1 1 4 outer
+job+range^sub+range-from=4&to=5 2 4 5 outer
+job+last^sub+range-from=2&to=5 0
+job+last^sub+range-from=5&to=6 1
+job+last^check undefined
`)
}

func TestControlBoundsBeforeChildEffects(t *testing.T) {
	for _, tc := range []struct{ operator, want string }{
		{"loop>: 1.5", "integer"},
		{"loop>: 2147483647", "Too many loop"},
		{"loop>: 4", "Too many tasks"}, // root, producer and ^sub also count
		{"for_range>: {from: 0, to: 1}", "step or slices"},
		{"for_range>: {from: 0, to: 1, step: 1, slices: 1}", "step or slices"},
		{"for_range>: {from: 0, to: 1, step: 0}", "positive"},
		{"for_range>: {from: 0, to: 1, slices: -1}", "positive"},
		{"for_range>: {from: -9223372036854775808, to: 9223372036854775807, step: 1}", "Too many for_range"},
	} {
		t.Run(tc.operator, func(t *testing.T) {
			t.Chdir(project(t))
			write(t, "job.dig", "+run:\n  "+tc.operator+"\n  _do: {sh>: touch wrong}\n")
			invoke(t, tc.want, "job", "-Xexecutor.task_max_run=6")
			expectMissing(t, "wrong")
		})
	}
}

func TestNestedCallScopeAndCheck(t *testing.T) {
	pythonProject(t)
	if err := os.MkdirAll("sub/deeper", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "job.dig", `_export: {tag: parent}
+run:
  call>: ${file}
  _export: {tag: caller}
  private_val: hidden
  _check: {sh>: 'echo "$task_name $tag $stored ${typeof _workdir}" >> trace'}
+after: {sh>: 'echo "$tag $stored ${typeof _workdir}" >> trace'}
`)
	write(t, "sub/child.dig", "timezone: Asia/Tokyo\n!include : tasks.yml\n")
	write(t, "sub/tasks.yml", `+say:
  sh>: echo "$task_name $tag ${typeof private_val} $_workdir $timezone" >> ../trace
+next: {call>: deeper/part}
`)
	write(t, "sub/deeper/part.dig", "_export: {tag: deep}\n+save: {py>: jobs.save}\n")
	write(t, "sub/deeper/jobs.py", `import digdag

def save(tag, _workdir):
    with open('../../trace', 'a') as f: print(tag, _workdir, file=f)
    digdag.env.store(stored='visible')
`)
	invoke(t, "", "job", "-p", "file=sub/child.dig")
	const trace = "+job+run^sub+say caller undefined sub UTC\ndeep sub/deeper\n+job+run^check caller visible undefined\nparent visible undefined\n"
	expectFile(t, "trace", trace)
	write(t, "sub/child.dig", "+wrong: {fail>: changed}\n")
	invoke(t, "", "job", "--start", "+after")
	expectFile(t, "trace", trace+trace)
	invoke(t, "changed", "job", "-p", "file=sub/child", "--rerun")
	expectFile(t, "trace", trace+trace)
}

func TestCallPathAndRecursionLimits(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	outside := filepath.Join(t.TempDir(), "other.dig")
	write(t, outside, fmt.Sprintf("+escape: {sh>: 'touch %q'}\n", filepath.Join(dir, "wrong")))
	if err := os.Mkdir("sub", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, "sub/link.dig"); err != nil {
		t.Fatal(err)
	}
	write(t, "sub/include.dig", "!include : link.dig\n")
	write(t, "job.dig", "+call: {call>: '${file}'}\n")
	for _, name := range []string{outside, "../other.dig", "sub/link", "sub/include"} {
		invoke(t, "call>", "job", "-p", "file="+name)
	}
	write(t, "job.dig", "+call: {call>: job}\n")
	invoke(t, "Too many tasks", "job", "-Xexecutor.task_max_run=7")
	write(t, "job.dig", fmt.Sprintf("+run: {_workdir: '${dir}', sh>: 'touch %q'}\n", filepath.Join(dir, "wrong")))
	invoke(t, "_workdir", "job", "-p", "dir=..")
	expectMissing(t, "wrong")
}

// Java counts the root failure-alert row against later _error generation.
// At limit 3 the alert takes a slot, so the handler must not run; at 4 it must.
func TestFailureAlertChargesErrorHandler(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+bad: {fail>: boom}\n_error: {sh>: 'echo err >> trace'}\n")
	invoke(t, "Too many tasks", "job", "-Xexecutor.task_max_run=3")
	expectMissing(t, "trace")
	invoke(t, "boom", "job", "-Xexecutor.task_max_run=4")
	expectFile(t, "trace", "err\n")
}

func TestDisabledTasksAndSavedNames(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+off:
  _disable: " TRUE "
  _after: [+missing]
  _background: true
  _error: {unknown>: ignored}
  +hidden: {sh>: touch wrong}
+choose:
  if>: true
  _do: {_disable: 1, unknown>: ignored}
  _check: {_disable: true, fail>: ignored}
+loop:
  loop>: 2
  _do: {_disable: true, sh>: touch wrong}
+last: {_disable: false, sh>: 'echo "${_disable}" >> trace'}
`)
	if out := localOutput(t, "check"); !strings.Contains(out, "job (5 tasks)") {
		t.Fatal(out)
	}
	invoke(t, "doesn't match", "job", "--goal", "+hidden")
	invoke(t, "", "job", "-t", "2016-01-01")
	expectFile(t, "trace", "false\n")
	expectMissing(t, "wrong")
	// A disabled group was a successful prerequisite, not a missing task.
	write(t, "job.dig", "+off: {sh>: echo enabled >> trace}\n")
	invoke(t, "", "job")
	expectFile(t, "trace", "false\n")
	invoke(t, "", "job", "--rerun")
	expectFile(t, "trace", "false\nenabled\n")
}

func TestExportedHookScopeAndResume(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `_export:
  _check: {sh>: 'echo ${missing} >> trace'}
  _error: {sh>: 'echo ${missing} >> trace'}
+work:
  _export:
    _retry: 1
    _check:
      +first: {sh>: printf A >> trace}
  _check:
    +second: {sh>: printf B >> trace}
  sh>: printf '${_retry}-${typeof _check}-${typeof _error}:' >> trace
+clear:
  _export: {_check: {fail>: wrong}}
  _check: null
  sh>: printf C >> trace
+end: {sh>: printf Z >> trace}
`)
	out := localOutput(t, "run", "job", "-dE", "--no-save")
	if !strings.Contains(out, `task_name: "+job+work^check+second"`) || strings.Contains(out, "${missing}") {
		t.Fatal(out)
	}
	expectMissing(t, "trace")
	invoke(t, "", "job")
	invoke(t, "", "job")
	expectFile(t, "trace", "1-undefined-undefined:ABCZ")
	invoke(t, "", "job", "--start", "+end")
	expectFile(t, "trace", "1-undefined-undefined:ABCZABZ")
}

func TestExportedRetryBoundaries(t *testing.T) {
	for _, tc := range []struct{ name, flow, trace string }{
		{"owner and child", `+g:
  _export: {_retry: 1, _error: {+one: {sh>: printf A >> trace}}}
  _error: {+two: {sh>: printf B >> trace}}
  +x: {sh>: printf X >> trace; exit 7}`, "XXXXAB"},
		{"local group override", `+g:
  _export: {_retry: {limit: 1}}
  _retry: 0
  +x: {_retry: {interval: 0}, sh>: printf X >> trace; exit 7}`, "XX"},
		{"nested groups", `+g:
  _export: {_retry: 1}
  +h:
    _retry: 1
    +x: {sh>: printf X >> trace; exit 7}`, "XXXXXX"},
		{"generated check", `+x:
  _export: {_retry: 1, _check: {sh>: printf C >> trace; exit 7}}
  sh>: printf X >> trace`, "XCCXCC"},
		{"local override", `+x:
  _export: {_retry: 2, _error: {sh>: touch wrong}}
  _retry: 0
  _error: {sh>: printf E >> trace}
  sh>: printf X >> trace; exit 7`, "XE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(project(t))
			write(t, "job.dig", tc.flow+"\n+after: {sh>: touch wrong}\n")
			invoke(t, "code 7", "job", "--no-save")
			expectFile(t, "trace", tc.trace)
			expectMissing(t, "wrong")
		})
	}
}

func TestNullDisableReachesExportedErrorHandler(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+x:
  _disable: null
  sh>: touch wrong
  _export:
    _error: {sh>: 'echo "${error.message}" >> trace'}
`)
	invoke(t, "required but null", "job", "--no-save")
	expectFile(t, "trace", "Parameter '_disable' is required but null (config)\n")
	expectMissing(t, "wrong")
}

func TestParametersCannotSupplyTaskControls(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+x: {if>: true, _do: {sh>: touch wrong}}\n")
	for _, key := range []string{"_check", "_error", "_retry"} {
		invoke(t, "unsupported execution parameter", "job", "-p", key+"=1", "--no-save")
		write(t, "data.yml", "axes: {"+key+": [{sh>: touch wrong}]}\n")
		write(t, "loop.dig", "+each: {for_each>: '${axes}', _do: {sh>: touch wrong}}\n")
		invoke(t, "unsupported execution parameter", "loop", "-P", "data.yml", "--no-save")
	}
	write(t, "data.yml", "_do: {_disable: true}\n")
	invoke(t, "must be declared on the task", "job", "-P", "data.yml", "--no-save")
	expectMissing(t, "wrong")
}

func TestErrorHooksWaitForChecksAndStores(t *testing.T) {
	pythonProject(t)
	write(t, "job.dig", `_error: {sh>: 'echo "$task_name $v ${error.message}" >> trace'}
+group:
  _error: {sh>: 'echo "$task_name $v ${error.message}" >> trace'}
  +leaf:
    if>: true
    _do: {py>: jobs.save}
    _check: {sh>: 'echo "$task_name $v" >> trace; exit 3'}
    _error: {sh>: 'echo "$task_name $v ${error.message}" >> trace'}
  +blocked: {sh>: touch wrong}
+after: {sh>: touch wrong}
`)
	write(t, "jobs.py", "import digdag\ndef save(): digdag.env.store(v='stored')\n")
	const trace = "+job+group+leaf^check stored\n+job+group+leaf^error stored Command failed with code 3 (runtime)\n+job+group^error stored Command failed with code 3 (runtime)\n+job^error stored Command failed with code 3 (runtime)\n"
	invoke(t, "^check: Command failed", "job")
	invoke(t, "^check: Command failed", "job") // reuse successful handlers, not the check
	expectFile(t, "trace", trace+"+job+group+leaf^check stored\n")
	invoke(t, "^check: Command failed", "job", "--rerun")
	expectFile(t, "trace", trace+"+job+group+leaf^check stored\n"+trace)
	expectMissing(t, "wrong")
}

func TestNoSaveGroupRetryRepeatsSuccess(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+group:
  _retry: 1
  +first: {sh>: printf F >> trace}
  +gate: {sh>: 'printf G >> trace; test -f ready || { touch ready; exit 7; }'}
+last: {sh>: printf Z >> trace}
`)
	// Local run reports the original error even though the retry succeeded.
	invoke(t, "code 7", "job", "--no-save")
	expectFile(t, "trace", "FGFGZ")
	expectMissing(t, ".digdag")
}

func TestLocalRetryBoundaries(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+try:
  _retry: ${count}
  sh>: printf T >> trace; test -f ready || { touch ready; exit 5; }
  _check: {sh>: printf C >> trace}
  _error: {sh>: touch wrong}
+group:
  _retry: 1
  +first: {sh>: printf F >> trace}
  +gate: {sh>: 'printf G >> trace; test -f second || { touch second; exit 2; }'}
+after: {sh>: printf A >> trace}
`)
	invoke(t, "code 2", "job", "-p", "count=2")
	invoke(t, "", "job")
	expectFile(t, "trace", "TTCFGGA")
	expectMissing(t, "wrong")
	write(t, "fail.dig", `_error: {sh>: 'echo "$task_name ${error.message}" >> errors'}
+bad:
  sh>: echo bad >> errors; exit 7
  _retry: 2
  _error: {fail>: nested}
`)
	invoke(t, "code 7", "fail")
	expectFile(t, "errors", strings.Repeat("bad\n", 3)+"+fail^error nested\n")
	write(t, "uncertain.dig", `_retry: 2
_error: {sh>: touch wrong}
+step:
  _retry: 2
  sh>: printf X >> interrupted; kill -TERM $$$$
  _error: {sh>: touch wrong}
`)
	invoke(t, "outcome unknown", "uncertain")
	invoke(t, "outcome unknown", "uncertain", "--rerun")
	expectFile(t, "interrupted", "X")
	invoke(t, "outcome unknown", "uncertain", "--no-save", "-o", "separate")
	expectFile(t, "interrupted", "XX")
	expectMissing(t, "separate")
	expectMissing(t, "wrong")
}
