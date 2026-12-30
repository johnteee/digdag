package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShellScriptAndArguments(t *testing.T) {
	t.Chdir(project(t))
	if err := os.Mkdir("work dir", 0700); err != nil {
		t.Fatal(err)
	}
	// Record the actual argument boundaries before passing the file to sh.
	if err := os.WriteFile("work dir/run me", []byte(`#!/bin/sh -e
printf '[%s]\n' "$@" > args
printf '%s\n' "$shell" "$sh" > env
test "$#" -eq 8
exec /bin/sh "$8"
`), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "job.dig", `+default:
  sh>: test "$#" = 0 && cat "$0" > source
+custom:
  _type: sh
  _workdir: work dir
  _command: |-
    cat "$0" > source
    echo "${value} → 成功" > result
  sh: {shell: [false]}
  shell: ["./run me", "${value}", '', '$(touch wrong)', '*', 9007199254740993, true, 1.0]
`)
	invoke(t, "", "job", "-p", "value=two words")
	expectFile(t, "source", `test "$#" = 0 && cat "$0" > source`)
	expectFile(t, "work dir/source", "cat \"$0\" > source\necho \"two words → 成功\" > result")
	expectFile(t, "work dir/result", "two words → 成功\n")
	expectFile(t, "work dir/env", `["./run me","two words","","$(touch wrong)","*",9007199254740993,true,1.0]
{"shell":[false]}
`)
	expectMissing(t, "work dir/wrong")
	args, err := os.ReadFile("work dir/args")
	if err != nil {
		t.Fatal(err)
	}
	prefix := "[two words]\n[]\n[$(touch wrong)]\n[*]\n[9007199254740993]\n[true]\n[1.0]\n["
	path, ok := strings.CutPrefix(string(args), prefix)
	path, end := strings.CutSuffix(path, "]\n")
	if !ok || !end || filepath.IsAbs(path) || filepath.Base(path) != "runner.sh" {
		t.Fatalf("unexpected interpreter arguments: %s", args)
	}
	expectMissing(t, filepath.Join("work dir", filepath.Dir(path)))
}

func TestShellInReadOnlyWorkdir(t *testing.T) {
	t.Chdir(project(t))
	if err := os.MkdirAll("sub/read-only", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "sub/read-only/input", "from workdir\n")
	if err := os.Chmod("sub/read-only", 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod("sub/read-only", 0755)
	if err := os.Symlink("sub/read-only", "link"); err != nil {
		t.Fatal(err)
	}
	write(t, "job.dig", `+read:
  _workdir: link
  shell: [/bin/sh, -e]
  sh>: cat input
+direct:
  _workdir: sub/read-only
  shell: [/bin/sh, -e]
  sh>: cat input
`)
	if got := localOutput(t, "run", "job"); got != "from workdir\nfrom workdir\n" {
		t.Fatalf("wrong working directory or script: %q", got)
	}
}

func expectNoScriptFiles(t *testing.T) {
	t.Helper()
	for _, pattern := range []string{".digdag-py-*", ".digdag-rb-*", "sub/read-only/.digdag-*"} {
		if paths, err := filepath.Glob(pattern); err != nil || len(paths) != 0 {
			t.Fatalf("temporary script inputs remain: %v (%v)", paths, err)
		}
	}
}

// A privileged test process could write even with mode 0555. Also check
// the runner path: it must resolve outside the working directory.
func TestScriptOperatorsInReadOnlyWorkdir(t *testing.T) {
	pythonProject(t)
	if err := os.MkdirAll("sub/read-only", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "sub/read-only/input", "from workdir\n")
	write(t, "sub/read-only/jobs.py", `import digdag, os, sys

def observe():
    cwd = os.path.realpath(os.getcwd())
    runner = os.path.realpath(sys.argv[0])
    if os.stat('.').st_mode & 0o222:
        raise AssertionError('workdir still has write bits')
    if os.path.isabs(sys.argv[0]) or runner.startswith(cwd + os.sep):
        raise AssertionError('wrong runner path: ' + sys.argv[0])
    digdag.env.store(seen=os.path.basename(cwd) + ':' + open('input').read().strip())
    digdag.env.export(mark='py')
    digdag.env.add_subtask({'sh>': 'echo "$mark" > exported'})
`)
	write(t, "sub/read-only/jobs.rb", `def observe
  cwd = File.realpath(Dir.pwd)
  runner = File.realpath($0)
  raise 'workdir still has write bits' if (File.stat('.').mode & 0222) != 0
  raise "wrong runner path: #{$0}" if $0.start_with?('/') || runner.start_with?(cwd + '/')
  Digdag.env.store(seen3: File.basename(cwd) + ':' + File.read('input').strip)
  Digdag.env.export(mark3: 'rb')
  Digdag.env.add_subtask({'sh>' => 'echo "$mark3" > exported-rb'})
end
`)
	if err := os.Chmod("sub/read-only", 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod("sub/read-only", 0755)
	if err := os.Symlink("sub/read-only", "link"); err != nil {
		t.Fatal(err)
	}
	write(t, "job.dig", `+python:
  _workdir: link
  py>: jobs.observe
+python_inline:
  _workdir: sub/read-only
  _type: py
  script: |
    import json, os, sys
    assert all(p.startswith('../') for p in sys.argv)
    assert not os.stat('.').st_mode & 0o222
    assert json.load(open(sys.argv[1]))['params']['seen'] == 'read-only:from workdir'
    out = {'store_params': {'seen2': open('input').read().strip()},
           'export_params': {'mark2': 'py-inline'},
           'subtask_config': {'+export': {'sh>': 'echo "$mark2" > exported-inline'}}}
    json.dump(out, open(sys.argv[2], 'w'))
+ruby:
  _workdir: link
  rb>: observe
  require: jobs
+ruby_inline:
  _workdir: sub/read-only
  _type: rb
  script: |
    require 'json'
    raise unless ([$0] + ARGV).all? { |p| p.start_with?('../') }
    raise unless (File.stat('.').mode & 0222) == 0
    raise unless JSON.parse(File.read(ARGV[0]))['params']['seen3'] == 'read-only:from workdir'
    File.write(ARGV[1], JSON.generate(
      store_params: {seen4: File.read('input').strip},
      export_params: {mark4: 'rb-inline'},
      subtask_config: {'+export' => {'sh>' => 'echo "$mark4" > exported-rb-inline'}}
    ))
+after:
  sh>: echo "${seen}|${seen2}|${seen3}|${seen4}" > downstream
`)
	invoke(t, "", "job")
	expectFile(t, "downstream", "read-only:from workdir|from workdir|read-only:from workdir|from workdir\n")
	expectFile(t, "exported", "py\n")
	expectFile(t, "exported-inline", "py-inline\n")
	expectFile(t, "exported-rb", "rb\n")
	expectFile(t, "exported-rb-inline", "rb-inline\n")
	expectNoScriptFiles(t)
}

func TestScriptOperatorsCleanReadOnlyWorkdir(t *testing.T) {
	pythonProject(t)
	if err := os.MkdirAll("sub/read-only", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "sub/read-only/jobs.py", "def fail():\n    raise ValueError('py boom')\n")
	write(t, "sub/read-only/jobs.rb", "def fail\n  raise 'rb boom'\nend\n")
	if err := os.Chmod("sub/read-only", 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod("sub/read-only", 0755)
	write(t, "job.dig", `+fail:
  _parallel: true
  +py: {_workdir: sub/read-only, py>: jobs.fail}
  +rb: {_workdir: sub/read-only, rb>: fail, require: jobs}
+after: {sh>: touch wrong}
`)
	invoke(t, "boom", "job")
	expectMissing(t, "wrong")
	expectNoScriptFiles(t)
}

func TestShellDefaultsRetryAndResume(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `_export: {sh: {shell: [env, MARK=inherited, /bin/sh, -e]}}
+first:
  sh>: |
    echo "$MARK" >> trace
    if test ! -f ready; then touch ready; false; fi
    echo ok >> trace
  _retry: 1
  _check: {sh>: 'echo "check:$MARK" >> trace'}
+next:
  sh>: echo "$MARK" >> trace
  shell: [env, "MARK=${tag}", /bin/sh]
`)
	const first = "inherited\ninherited\nok\ncheck:inherited\nlocal\n"
	invoke(t, "", "job", "-p", "tag=local")
	expectFile(t, "trace", first)
	invoke(t, "", "job") // Saved successes don't need tag or a new runner.
	expectFile(t, "trace", first)
	// --start restores the static prerequisite, not its generated check.
	invoke(t, "", "job", "--start", "+next", "-p", "tag=again")
	expectFile(t, "trace", first+"check:inherited\nagain\n")
}

func TestShellParameterScope(t *testing.T) {
	t.Chdir(project(t))
	write(t, "options.yml", "shell: [env, MARK=parent, /bin/sh]\n")
	write(t, "parent.dig", `_export: {sh: {shell: invalid}}
+data: {shell: ordinary, echo>: "${shell}"}
+dep: {require>: child, params: {shell: [env, MARK=child, /bin/sh]}}
+after: {sh>: echo "$MARK" >> trace}
`)
	write(t, "child.dig", "+emit: {sh>: echo \"$MARK\" >> trace}\n")
	invoke(t, "", "parent", "-P", "options.yml")
	expectFile(t, "trace", "child\nparent\n")
}

func TestShellInvalidArgumentsNeverFallBack(t *testing.T) {
	for _, tc := range []struct{ spec, message string }{
		{"/bin/sh", "shell"}, {"null", "shell"}, {"[]", "shell"}, {"['']", "shell"},
		{"[/bin/sh, null]", "shell"}, {"[/bin/sh, []]", "shell"}, {"[/bin/sh, {k: v}]", "shell"},
		{"[./missing-interpreter]", "missing-interpreter"},
		{`[/bin/sh, '${String.fromCharCode(0)}']`, "NUL"},
		{`[/bin/sh, '${String.fromCharCode(36,123)}secret:key}']`, "secret"},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			t.Chdir(project(t))
			write(t, "job.dig", `+before: {sh>: echo before >> trace}
+bad:
  sh>: touch wrong
  shell: `+tc.spec+`
  _error: {sh>: echo handled >> trace}
+after: {sh>: touch wrong}
`)
			invoke(t, tc.message, "job")
			expectFile(t, "trace", "before\nhandled\n")
			expectMissing(t, "wrong")
			if paths, err := filepath.Glob(".digdag-sh-*"); err != nil || len(paths) != 0 {
				t.Fatalf("temporary shell inputs remain: %v (%v)", paths, err)
			}
		})
	}
}
