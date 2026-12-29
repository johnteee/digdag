package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pythonProject(t *testing.T) {
	t.Helper()
	t.Chdir(project(t))
	t.Setenv("PYTHONPATH", "")
	t.Setenv("PYTHONNOUSERSITE", "1")
	t.Setenv("DIGDAG_CONFIG", "params.python=python3")
}

func TestLocalNamesakeResults(t *testing.T) {
	pythonProject(t)
	write(t, "jobs.py", `import digdag, os

def check(task_name):
    with open('trace', 'a') as f: print('check', task_name, file=f)
    digdag.env.store(v='checked')

def literal(task_name, v):
    with open('trace', 'a') as f: print(v, task_name, file=f)
    if not os.path.exists('ready'): raise ValueError('not ready')
    digdag.env.store(v='literal')
`)
	write(t, "job.dig", `+g:
  +b:
    echo>: producer
    _check: {py>: jobs.check}
  +b^check: {py>: jobs.literal}
+read: {sh>: 'echo "$v" >> result'}
`)
	// The goal uses the public name, so it admits both the generated
	// check and the literal sibling. Only the former succeeds.
	invoke(t, "not ready", "job", "--goal", "+b^check")
	const check = "check +job+g+b^check\n"
	const literal = "checked +job+g+b^check\n"
	expectFile(t, "trace", check+literal)
	expectMissing(t, "result")
	write(t, "ready", "")
	invoke(t, "", "job")
	invoke(t, "", "job", "--start", "+read")
	expectFile(t, "trace", check+literal+literal)
	expectFile(t, "result", "literal\nliteral\n")
}

func TestStoredResultAfterFailure(t *testing.T) {
	pythonProject(t)
	t.Setenv("DIGDAG_CONFIG", "")
	write(t, "jobs.py", `import digdag, sys

def produce(value):
    with open('calls', 'a') as f: print(value, file=f)
    digdag.env.store(v=value, nested={'b': [1.0, None, True, 9007199254740993]}, items=[3])
    digdag.env.export(private='inside')
    if value == 'fail': raise ValueError('failed producer')

class Consumer:
    def __init__(self, v): self.v = v
    def read(self, nested, items, task_name, private='none', **kw):
        assert sys.dont_write_bytecode and kw['_type'] == 'py'
        assert kw['_command'] == kw['py>'] == 'jobs.Consumer.read'
        with open('seen', 'a') as f:
            print(self.v, nested, items, task_name, private, file=f)
`)
	write(t, "job.dig", `_export:
  py: {python: [python3, -B]}
  nested: {z: kept, b: old}
  items: [1, 2]
+put:
  _type: py
  _command: jobs.produce
  value: ${input}
+gate: {sh>: test -e ready || exit 12}
+read: {py>: jobs.Consumer.read}
`)
	invoke(t, "code 12", "job", "-p", "input=old")
	expectMissing(t, "seen")
	write(t, "ready", "")
	// Missing input must not re-evaluate a restored producer. Force only the
	// reader again, then verify a failed rerun cannot publish its store.
	invoke(t, "", "job")
	invoke(t, "", "job", "--goal", "+read", "-p", "input=changed")
	invoke(t, "failed producer (ValueError)", "job", "--rerun", "-p", "input=fail")
	invoke(t, "", "job", "--start", "+read")
	invoke(t, "", "job", "--rerun", "-p", "input=new")
	expectFile(t, "calls", "old\nfail\nnew\n")
	const suffix = " {'z': 'kept', 'b': [1.0, None, True, 9007199254740993]} [3] +job+read none\n"
	expectFile(t, "seen", strings.Repeat("old"+suffix, 3)+"new"+suffix)
}

func TestStoreTraversalAndExclusion(t *testing.T) {
	pythonProject(t)
	write(t, "tasks.py", `import digdag
def put(value): digdag.env.store(v=value)
`)
	write(t, "job.dig", `_export: {v: root}
+begin: {sh>: true}
+fork:
  _parallel: true
  +a: {py>: tasks.put, value: a}
  +b: {py>: tasks.put, value: b}
  +c: {py>: tasks.put, value: c, _after: [+b]}
  +d: {_after: [+a], sh>: true}
  +e:
    _after: [+d, +c, +d]
    sh>: echo '${v}' >> inner
  +f:
    _after: [+b, +a, +b]
    sh>: echo '${v}' >> sibling
+read:
  sh>: echo '${v}' >> outer
`)
	invoke(t, "", "job", "--max-task-threads", "2")
	invoke(t, "", "job", "--start", "+read")
	// The join inside the fork walks b,c,a,d. Outside the fork the whole
	// subtree is visited in declaration order. Exclusion replaces old stores.
	invoke(t, "", "job", "--goal", "+begin")
	invoke(t, "", "job", "--goal", "+read")
	expectFile(t, "inner", "a\n")
	expectFile(t, "sibling", "b\n")
	expectFile(t, "outer", "c\nc\nroot\n")
}

func TestGeneratedChildFailureAndReplay(t *testing.T) {
	pythonProject(t)
	write(t, "jobs.py", `import digdag

def parent():
    with open('parents', 'a') as f: f.write('P')
    digdag.env.export(only='inside', v='export')
    digdag.env.store(v='parent')
    digdag.env.add_subtask(child, number=7)
    digdag.env.add_subtask({'sh>': 'test -f ready || exit 7'})

def child(number, task_name, only, v, local='none'):
    with open('children', 'a') as f: print(number, task_name, only, v, local, file=f)
    digdag.env.store(v='child')
    digdag.env.add_subtask({'sh>': "echo '${task_name}|${v}|${only}' >> nested"})
`)
	write(t, "job.dig", `+parent: {py>: jobs.parent, local: private}
+read:
  sh>: echo '${v}|${typeof only}' >> read
`)
	invoke(t, "doesn't match", "job", "-g", "+subtask0")
	expectMissing(t, "parents")
	invoke(t, "+job+parent^sub+subtask1: Command failed with code 7", "job", "--max-task-threads", "1")
	expectMissing(t, "read")
	write(t, "ready", "")
	invoke(t, "", "job")
	invoke(t, "", "job")
	expectFile(t, "read", "child|undefined\n")
	// Static selectors do not contain generated names. Start regenerates the
	// saved parent's children; a goal excludes them, even when already saved.
	invoke(t, "", "job", "--start", "+read")
	invoke(t, "", "job", "--goal", "+read")
	expectFile(t, "parents", "PP")
	expectFile(t, "children", strings.Repeat("7 +job+parent^sub+subtask0 inside parent none\n", 2))
	expectFile(t, "nested", strings.Repeat("+job+parent^sub+subtask0^sub+subtask0|child|inside\n", 2))
	expectFile(t, "read", "child|undefined\nchild|undefined\nparent|undefined\n")
}

func TestDynamicIterationIsolation(t *testing.T) {
	fixtures, err := filepath.Abs("../../../digdag-tests/src/test/resources/acceptance/params_visibility")
	if err != nil {
		t.Fatal(err)
	}
	pythonProject(t)
	for _, name := range []string{"dynamic_tasks_visibility.dig", "helper.py"} {
		data, err := os.ReadFile(filepath.Join(fixtures, name))
		if err != nil {
			t.Fatal(err)
		}
		write(t, name, string(data))
	}
	invoke(t, "", "dynamic_tasks_visibility", "--max-task-threads", "4")
	for i := 1; i <= 5; i++ {
		for j := 1; j <= 5; j++ {
			pair := fmt.Sprintf("%d_%d", i, j)
			expectFile(t, "parallel_get_first_"+pair+".out", "initial\n")
			expectFile(t, "parallel_override_"+pair+".out", "override_"+pair+"\n")
		}
	}
}

func TestGeneratedOrderAndLimits(t *testing.T) {
	pythonProject(t)
	write(t, "job.dig", `+items:
  _type: py
  script: |
    import json,sys
    json.dump({'store_params': {'values': ['a b', 'a b']}}, open(sys.argv[2], 'w'))
+loop:
  for_each>: {value: '${values}', x: '[1,2]'}
  _do:
    if>: ${x == 1}
    _do:
      sh>: echo '${task_name}' >> trace
    _else_do: {sh>: echo else >> trace}
+skip:
  if>: false
  _do: {sh>: 'echo ${missing} >> trace'}
`)
	invoke(t, "Too many tasks", "job", "-Xexecutor.task_max_run=8")
	expectMissing(t, "trace")
	invoke(t, "", "job")
	invoke(t, "", "job")
	expectFile(t, "trace", "+job+loop^sub+for-0=value=0=a%20b&1=x=0=1^sub\nelse\n+job+loop^sub+for-0=value=1=a%20b&1=x=0=1^sub\nelse\n")
}

func TestPythonFailuresBlockDownstream(t *testing.T) {
	for _, tc := range []struct{ name, code, message string }{
		{"no output", "pass", "output.json does not exist"},
		{"torn", `out.write('{')`, "invalid result JSON"},
		{"duplicate", `out.write('{"store_params":{},"store_params":{}}')`, "duplicate JSON key"},
		{"trailing", `out.write('{}{}')`, "expected one JSON value"},
		{"wrong section", `out.write('{"store_params":3}')`, "store_params"},
		{"stored retry", `out.write('{"store_params":{"_retry":2}}')`, "unsupported execution parameter"},
		{"exported handler", `out.write('{"export_params":{"_error":{"sh>":"touch wrong"}}}')`, "unsupported execution parameter"},
		{"unsupported child", `out.write('{"subtask_config":{"+a":{"sh>":"touch wrong"},"+b":{"unknown>":"x"}}}')`, "unknown>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pythonProject(t)
			write(t, "job.dig", "+test:\n  _type: py\n  script: |\n    import sys\n    "+strings.ReplaceAll(tc.code, "out.write", "open(sys.argv[2], 'w').write")+"\n+after: {sh>: touch wrong}\n")
			invoke(t, tc.message, "job")
			expectMissing(t, "wrong")
		})
	}
}
