package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRubyBindingAndReplay(t *testing.T) {
	t.Chdir(project(t))
	t.Setenv("TASK_ONLY", "from-environment")
	if err := os.Mkdir("work dir", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "work dir/jobs.rb", `raise 'missing interpreter option' unless defined?(JSON)
def produce(value, task_name)
  File.open('trace','a') { |f| f.puts [task_name, value, ENV['TASK_ONLY']].join(':') }
  Digdag.env.store(saved: [value, 1.0, false, 9007199254740993, nil])
  Digdag.env.export(private_key: 'inside')
  Digdag.env.add_subtask(Step, :child, number: 7)
end
class Step
  def initialize(private_key); @key = private_key; end
  def child(number, task_name)
    File.open('trace','a') { |f| f.puts [task_name, @key, number].join(':') }
    Digdag.env.store(result: 'child')
  end
  def self.read(saved, result, private_key='outside')
    File.open('trace','a') { |f| f.puts [saved.inspect, result, private_key].join(':') }
  end
end
`)
	write(t, "job.dig", `_export:
  _workdir: work dir
  TASK_ONLY: from-task
  rb: {ruby: [ruby, -rjson], require: jobs, value: default}
+put:
  _type: rb
  _command: produce
  value: ${input}
  _check: {sh>: 'echo check:${result} >> trace'}
+read: {rb>: Step.read}
`)
	const children = "+job+put^sub+subtask0:inside:7\ncheck:child\n"
	const read = "[\"old\", 1.0, false, 9007199254740993, nil]:child:outside\n"
	const first = "+job+put:old:from-environment\n" + children + read
	invoke(t, "", "job", "--session", "2016-01-01", "-p", "input=old")
	expectFile(t, "work dir/trace", first)
	// Ordinary resume reuses all successes without evaluating ${input}.
	invoke(t, "", "job", "--session", "2016-01-01")
	expectFile(t, "work dir/trace", first)
	// --start restores the static producer but runs its generated tasks again.
	invoke(t, "", "job", "--session", "2016-01-01", "--start", "+read")
	expectFile(t, "work dir/trace", first+children+read)
}

func TestRubyRetryDiscardsPartialResults(t *testing.T) {
	t.Chdir(project(t))
	write(t, "jobs.rb", `def produce
  File.open('calls','a') { |f| f.print 'P' }
  if File.size('calls') == 1
    Digdag.env.store(ignored: 1)
    Digdag.env.add_subtask({'sh>' => 'touch wrong'})
    raise 'retry me'
  end
  Digdag.env.store(kept: 'ok')
end
`)
	write(t, "job.dig", `_export: {rb: {ruby: missing, require: missing}}
+put: {rb>: produce, require: jobs, ruby: ruby, _retry: 1, _error: {sh>: touch wrong}}
+see: {sh>: 'echo ${kept}:${typeof ignored} > seen'}
`)
	invoke(t, "", "job")
	expectFile(t, "calls", "PP")
	expectFile(t, "seen", "ok:undefined\n")
	expectMissing(t, "wrong")
	if paths, err := filepath.Glob(".digdag-rb-*"); err != nil || len(paths) != 0 {
		t.Fatalf("temporary Ruby inputs remain: %v (%v)", paths, err)
	}
}

func TestRubyDefaultsAndInlineProtocol(t *testing.T) {
	t.Chdir(project(t))
	// rb is ordinary data for other operators, not an unconditional namespace.
	write(t, "data.dig", `_export: {rb: {shell: blue}}
+read: {sh>: 'echo ${rb.shell} > data'}
`)
	invoke(t, "", "data")
	expectFile(t, "data", "blue\n")
	write(t, "job.dig", `_export:
  rb:
    require: json
    script: |
      params = JSON.parse(File.read(ARGV.fetch(0))).fetch('params')
      raise 'invalid arguments' unless ARGV.size == 2 && !params.key?('_command')
      File.write(ARGV.fetch(1), JSON.generate(store_params: {out: params.fetch('value')}))
+put: {_type: rb, value: [1, true, null]}
+read: {sh>: 'echo "$out" > seen'}
`)
	invoke(t, "", "job")
	expectFile(t, "seen", "[1,true,null]\n")
}

func TestRubyFailuresBlockDownstream(t *testing.T) {
	for _, tc := range []struct{ name, task, message string }{
		{"bad defaults", "rb>: run, rb: bad", "mapping"},
		{"invalid executable", "rb>: run, ruby: []", "executable"},
		{"invalid argument", "rb>: run, ruby: [ruby, {}]", "arguments"},
		{"invalid feature", "rb>: run, require: [jobs]", "require"},
		{"missing feature", "rb>: run, require: no_such_fixture", "missing output.json"},
		{"missing script", "_type: rb", "script"},
		{"missing output", "_type: rb, script: 'exit 0'", "output.json does not exist"},
		{"bad output", `_type: rb, script: 'File.write(ARGV[1], %q({"store_params":{},"store_params":{}}))'`, "duplicate JSON key"},
		{"injected command", `_type: rb, script: 'File.write(ARGV[1], %q({"export_params":{"rb>":"run"}}))'`, "rb>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(project(t))
			write(t, "job.dig", "+run: {"+tc.task+"}\n+after: {sh>: touch wrong}\n")
			invoke(t, tc.message, "job")
			expectMissing(t, "wrong")
		})
	}
}

func TestRubyInheritedExecutorRejectedBeforeDispatch(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+run: {_type: rb, script: 'File.write(\"wrong\", \"ran\")'}\n")
	invoke(t, "command_executor", "job", "-p", "rb.command_executor=docker")
	expectMissing(t, "wrong")
	out := localOutput(t, "run", "job", "-dE", "-p", "ruby=missing")
	if !strings.Contains(out, `ruby: "missing"`) {
		t.Fatal(out)
	}
	expectMissing(t, "wrong")
}
