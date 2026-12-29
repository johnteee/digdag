package main

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// streams runs the CLI with a regular file (never a terminal) as stdin.
func streams(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "stdin"), stdin)
	in, err := os.Open(filepath.Join(dir, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(dir, "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	errs, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	prev := [3]*os.File{os.Stdin, os.Stdout, os.Stderr}
	os.Stdin, os.Stdout, os.Stderr = in, out, errs
	runErr := execute(args)
	os.Stdin, os.Stdout, os.Stderr = prev[0], prev[1], prev[2]
	out.Close()
	errs.Close()
	stdout, _ := os.ReadFile(out.Name())
	stderr, _ := os.ReadFile(errs.Name())
	return string(stdout), string(stderr), runErr
}

func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			data, _ := os.ReadFile(path)
			files[path] = info.Mode().String() + " " + string(data)
		}
		return nil
	})
	return files
}

func TestLocalSecretsCommand(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	store := filepath.Join(dir, "home", "secrets")
	if out, _, err := streams(t, "", "secrets", "--local"); err != nil || out != "" {
		t.Fatalf("missing store: %q %v", out, err)
	}
	write(t, "value.txt", "file value\nwith newline\n")
	write(t, "map.json", `{"k5": "v5", "k6": 6}`)
	write(t, "exact.txt", strings.Repeat("y", 16<<10))
	write(t, "empty.txt", "")
	for _, step := range []struct {
		stdin string
		args  []string
		want  string
	}{
		{"", []string{"--set", "k1=v1", "k2=@value.txt", "k0=a=b"}, "Secret 'k1' set\nSecret 'k2' set\nSecret 'k0' set\n"},
		{"stdin value", []string{"--set", "k3=-"}, "Secret 'k3' set\n"},
		{"k4: four\n", []string{"--set", "@-"}, "Secret 'k4' set\n"},
		{"", []string{"--set", "@map.json", "exact=@exact.txt"}, "Secret 'k5' set\nSecret 'k6' set\nSecret 'exact' set\n"},
		{"", []string{"--set", "k7=@empty.txt"}, "Secret 'k7' set\n"},
	} {
		out, stderr, err := streams(t, step.stdin, append([]string{"secrets", "--local"}, step.args...)...)
		if err != nil || out != "" || stderr != step.want {
			t.Fatalf("%q: %v stdout=%q stderr=%q", step.args, err, out, stderr)
		}
	}
	if out, _, err := streams(t, "", "secret", "--local"); err != nil || out != "exact\nk0\nk1\nk2\nk3\nk4\nk5\nk6\nk7\n" {
		t.Fatalf("list: %q %v", out, err)
	}
	for key, want := range map[string]string{"k0": "a=b", "k2": "file value\nwith newline\n", "k3": "stdin value", "k6": "6", "k7": ""} {
		expectFile(t, filepath.Join(store, key), want)
	}
	if info, err := os.Stat(store); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("store mode: %v %v", info, err)
	}
	if info, err := os.Stat(filepath.Join(store, "k1")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("secret mode: %v %v", info, err)
	}
	// A replacement never writes through a link.
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, outside, "keep")
	os.Remove(filepath.Join(store, "k1"))
	if err := os.Symlink(outside, filepath.Join(store, "k1")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := streams(t, "", "secrets", "--local", "--set", "k1=new"); err != nil {
		t.Fatal(err)
	}
	expectFile(t, outside, "keep")
	expectFile(t, filepath.Join(store, "k1"), "new")
	_, stderr, err := streams(t, "", "secrets", "--local", "--delete", "k1", "--delete", "k2", "k9")
	if err != nil || stderr != "Secret 'k1' deleted\nSecret 'k2' deleted\nSecret 'k9' deleted\n" {
		t.Fatalf("delete: %v %q", err, stderr)
	}
	if out, _, err := streams(t, "", "secrets", "--local"); err != nil || out != "exact\nk0\nk3\nk4\nk5\nk6\nk7\n" {
		t.Fatalf("list after delete: %q %v", out, err)
	}
	if temps, _ := filepath.Glob(filepath.Join(store, ".*")); len(temps) != 0 {
		t.Fatalf("temporary files remain: %v", temps)
	}
}

func TestSecretsCommandRejectsBeforeWriting(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	if _, _, err := streams(t, "", "secrets", "--local", "--set", "kept=PRIVATE_KEPT"); err != nil {
		t.Fatal(err)
	}
	write(t, "big.txt", strings.Repeat("x", 16<<10+1))
	write(t, "nul.txt", "a\x00b")
	before := tree(t, filepath.Join(dir, "home"))
	for _, tc := range []struct {
		stdin string
		args  []string
		want  string
	}{
		{"", []string{"--local", "--set", "a=1", "--delete", "b"}, "only one of --set or --delete"},
		{"", nil, "either --project or --local"},
		{"", []string{"--local", "--project", "p"}, "only one of --local or --project"},
		{"", []string{"--local", "extra"}, "positional"},
		{"", []string{"--local", "--set"}, "Expected a value after parameter --set"},
		{"", []string{"--local", "--set", "-"}, "Expected a value after parameter --set"},
		{"", []string{"--local", "--set", "a=1", "a=2"}, "Duplicate --set secret key: 'a'"},
		{"", []string{"--local", "--set", "good=1", "a..b=1"}, "Invalid secret key: a..b"},
		{"", []string{"--local", "--set", "a/b=1"}, "Invalid secret key: a/b"},
		{"", []string{"--local", "--set", "my_key_=1"}, "Invalid secret key: my_key_"},
		{"", []string{"--local", "--set", "a="}, "Expected a value for secret key 'a'"},
		{"", []string{"--local", "--set", "a"}, "no terminal to read secret 'a'"},
		{"x", []string{"--local", "--set", "a=-", "b=-"}, "Can only read once from stdin"},
		{"c: d", []string{"--local", "--set", "@-", "b"}, "Stdin already read"},
		{"", []string{"--local", "--set", "a=@big.txt"}, "Invalid secret value for key: a"},
		{"", []string{"--local", "--set", "a=@nul.txt"}, "Invalid secret value for key: a"},
		{"", []string{"--local", "--set", "a=@missing.txt"}, "missing.txt"},
		{"[1, 2]", []string{"--local", "--set", "@-"}, "Invalid key/value in stdin"},
		{"a: {b: PRIVATE_NESTED}", []string{"--local", "--set", "@-"}, "Invalid key/value in stdin"},
		{"a: null", []string{"--local", "--set", "@-"}, "Invalid key/value in stdin"},
		{"a: 1\na: 2\n", []string{"--local", "--set", "@-"}, "Duplicate secret key: 'a' in stdin"},
		{"a: 2", []string{"--local", "--set", "a=1", "@-"}, "Duplicate secret key: 'a' in stdin"},
		{"", []string{"--local", "--delete", "bad..key"}, "Invalid secret key: bad..key"},
		{"", []string{"--local", "--delete", "k", "k"}, "Duplicate --delete secret key: 'k'"},
	} {
		out, stderr, err := streams(t, tc.stdin, append([]string{"secrets"}, tc.args...)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(out+stderr+err.Error(), "PRIVATE_") {
			t.Fatalf("%q: got %v, want %q", tc.args, err, tc.want)
		}
	}
	after := tree(t, filepath.Join(dir, "home"))
	if len(after) != len(before) {
		t.Fatalf("rejected input changed the store: %v", after)
	}
	for path, entry := range before {
		if after[path] != entry {
			t.Fatalf("rejected input changed %s", path)
		}
	}
}

func acceptance(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "digdag-tests", "src", "test", "resources", "acceptance", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// SecretsIT.testUseProjectSecret (local), verifyInvalidSecretUseFails,
// verifyAccessIsGrantedToUserSecretTemplateKeys and ShIT, as in Java.
func TestLocalSecretsInRun(t *testing.T) {
	fixtures := make(map[string]string)
	for _, name := range []string{"secrets/echo_secret.dig", "secrets/echo_secret_parameterized.dig", "secrets/invalid_secret_use.dig",
		"secrets/user_secret_template.dig", "sh/env.dig", "sh/env_secret_only_reject.dig"} {
		fixtures[filepath.Base(name)] = acceptance(t, name)
	}
	t.Chdir(project(t))
	for name, text := range fixtures {
		write(t, name, text)
	}
	run := func(want string, args ...string) {
		t.Helper()
		invoke(t, want, append(args, "-o", t.TempDir())...)
	}
	if _, _, err := streams(t, "", "secrets", "--local", "--set", "key1=value1", "key2=!#$%*+-=?@^_$"); err != nil {
		t.Fatal(err)
	}
	run("", "echo_secret", "-p", "OUTFILE=one")
	expectFile(t, "one", "value1\n")
	run("", "echo_secret_parameterized", "-p", "OUTFILE=param", "-p", "secret_key=key2")
	expectFile(t, "param", "!#$%*+-=?@^_$\n")
	if _, _, err := streams(t, "", "secrets", "--local", "--set", "key1=123"); err != nil {
		t.Fatal(err)
	}
	run("", "echo_secret", "-p", "OUTFILE=two")
	expectFile(t, "two", "123\n")
	if _, _, err := streams(t, "", "secrets", "--local", "--delete", "key1"); err != nil {
		t.Fatal(err)
	}
	run("Secret not found for key: 'key1'", "echo_secret", "-p", "OUTFILE=three")
	expectMissing(t, "three")
	run("key1 is not defined", "invalid_secret_use")

	// secrets.* properties take precedence over files.
	cfg := filepath.Join(t.TempDir(), "private.properties")
	write(t, cfg, "secrets.foo=foo_value\nsecrets.nested.bar=bar_value\nsecrets.my_secrets.d=secret-shared\nsecrets.my_secrets.e=secret-only\nsecrets.key2=property\n")
	run("", "user_secret_template", "-c", cfg, "-p", "OUTFILE=template")
	expectFile(t, "template", "foo=foo_value bar=bar_value\n")
	run("", "echo_secret_parameterized", "-c", cfg, "-p", "OUTFILE=property", "-p", "secret_key=key2")
	expectFile(t, "property", "property\n")
	run("", "env", "-c", cfg, "-p", "cmd=command-line", "-p", "outfile=outfile")
	expectFile(t, "outfile", "exported 1 command-line secret-shared secret-only\n")
	run("Secret not found for key: 'my_params.a'", "env_secret_only_reject", "-c", cfg)
}

func TestSecretReferenceRules(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	store := filepath.Join(dir, "home", "secrets")
	if err := os.MkdirAll(filepath.Join(store, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"key1": "V1", "nested.bar": "NB", "tricky": "x${secret:key2}y", "key2": "Z",
		"special": "a$b\\c}d'e\"f$1\nline", "sub/k": "SUB", "pg.password": "PG"} {
		write(t, filepath.Join(store, key), value)
	}
	write(t, filepath.Join(dir, "escape"), "OUTSIDE")
	const print = `printf '%s' `
	for _, tc := range []struct {
		name, task, want string
		args             []string
	}{
		{"mount", "_secrets: {a: key1}\n  sh>: " + print + "'${secret:a}' > out", "V1", nil},
		{"nested mount", "_secrets: {a: nested}\n  sh>: " + print + "'${secret:a.bar}' > out", "NB", nil},
		{"granted", "_secrets: {key1: true}\n  sh>: " + print + "'${secret:key1}' > out", "V1", nil},
		{"param mount", "sh>: " + print + "'${secret:a}' > out", "V1", []string{"-p", "_secrets.a=key1"}},
		{"illegal mount", "_secrets: {key1: 1}\n  sh>: " + print + "'${secret:key1}' > out", "Illegal value in _secrets: 1", nil},
		{"false mount", "_secrets: {key1: false}\n  sh>: " + print + "'${secret:key1}' > out", "Illegal value in _secrets: false", nil},
		{"unused mount", "_secrets: {other: 3}\n  sh>: " + print + "'${secret:key1}' > out", "V1", nil},
		{"env ignores mounts", "_secrets: {a: key1}\n  _env: {V: '${secret:a}'}\n  sh>: " + print + `"$V" > out`, "Secret not found for key: 'a'", nil},
		{"pg mount", "_secrets: {pg: other}\n  pg>: q.sql", "does not support _secrets mounts", nil},
		{"no rescan", "sh>: " + print + "'${secret:tricky}-${secret:key2}' > out", "x${secret:key2}y-Z", nil},
		{"literal value", "_env: {V: '${secret:special}'}\n  sh>: " + print + `"$V" > out`, "a$b\\c}d'e\"f$1\nline", nil},
		{"data reference", "sh>: " + print + "'${secret:${obj.k}}' > out", "V1", []string{"-p", "obj.k=key1"}},
		{"operator secret", "_env: {V: '${secret:pg.password}'}\n  sh>: " + print + `"$V" > out`, "PG", nil},
		{"empty reference", "sh>: " + print + "'${secret:}' > out", "${secret:}", nil},
		{"illegal key", "sh>: " + print + "'${secret:a..b}' > out", "Illegal key: 'a..b'", nil},
		{"wildcard", "sh>: " + print + "'${secret:a*}' > out", "Illegal key: 'a*'", nil},
		{"parent path", "sh>: " + print + "'${secret:../escape}' > out", "Illegal key: '../escape'", nil},
		// Unlike Java, a reference never names a path below or outside the store.
		{"subdirectory", "sh>: " + print + "'${secret:sub/k}' > out", "Secret not found for key: 'sub/k'", nil},
		// Parameters are evaluated too: JavaScript rejects a spaced reference.
		{"spaced parameter", "sh>: " + print + "'${obj.x}' > out", "SyntaxError", []string{"-p", "obj.x=${ secret : key1 }"}},
		{"produced spaced", "sh>: |\n    " + print + "'${'$'}{ secret : key1 }' > out", "V1", nil},
		{"produced env", "_env: {V: \"${'$'}{ secret :key1}\"}\n  sh>: " + print + `"$V" > out`, "V1", nil},
		{"produced template", "sh>: |\n    " + print + "'${'$'}{ foo : key1 }' > out", "Invalid parametrization: '${foo:...}'", nil},
		{"parameter reference", "sh>: " + print + "'${x}' > out", "V1", []string{"-p", "x=${secret:key1}"}},
		{"exported reference", "_export: {password: '${secret:key1}'}\n  _env: {V: '${password}'}\n  sh>: " + print + `"$V" > out`, "V1", nil},
		{"http reference", "_export: {u: 'http://127.0.0.1:1/${secret:absent}'}\n  http>: '${u}'", "Secret not found for key: 'absent'", nil},
		{"fail reference", "fail>: 'bad ${secret:key1}'", "bad ${secret:key1}", nil},
		{"notify reference", "notify>: 'hi ${secret:key1}'", "unsupported secret", nil},
		{"evaluated template", "sh>: " + print + "'${obj.x}' > out", "Invalid parametrization: '${foo:...}'", []string{"-p", "obj.x=PRIVATE_${foo:bar}"}},
		{"raw template", "sh>: " + print + "'${foo:bar}' > out", "only ${secret:KEY}", nil},
		{"scalars", "_env: {N: 1, F: 1.5, B: true, E: ''}\n  sh>: " + print + `"$N|$F|$B|$E" > out`, "1|1.5|true|", nil},
		{"null env", "_env: {V: null}\n  sh>: touch out", "_env variable 'V' is required but null", nil},
		{"object env", "_env: {V: {a: 1}}\n  sh>: touch out", "_env variable 'V' must be a string", nil},
		{"env name", "_env: {'1A': x}\n  sh>: touch out", "Invalid _env key name: 1A", nil},
		{"env override", "_env: {V: env}\n  sh>: " + print + `"$V|$_env" > out`, `env|{"V":"env"}`, []string{"-p", "V=param"}},
		{"env template", "_env: {V: '${secret:key1}'}\n  sh>: " + print + `"$_env" > out`, `{"V":"${secret:key1}"}`, nil},
		{"env on echo", "_env: {V: x}\n  echo>: hi", "_env is only supported", nil},
		{"exported env", "sh>: touch out", `"_env"`, []string{"-p", "_env.V=x"}},
		{"group mount", "_secrets: {a: key1}\n  +child: {sh>: touch out}", "_secrets", nil},
		{"defaults mount", "sh: {_secrets: {a: key1}}\n  sh>: touch out", "_secrets", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Remove("out")
			write(t, "job.dig", "+t:\n  "+tc.task+"\n")
			out, err := captureLocal(t, append([]string{"run", "job", "--no-save", "--session", "2016-01-01"}, tc.args...)...)
			got, readErr := os.ReadFile("out")
			switch {
			case err != nil:
				if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "PRIVATE_") {
					t.Fatalf("got error %v, want %q", err, tc.want)
				}
				if readErr == nil {
					t.Fatal("a rejected task started")
				}
			case readErr != nil || string(got) != tc.want:
				t.Fatalf("got %q (%v), want %q\n%s", got, readErr, tc.want, out)
			}
		})
	}
}

// Values exist only in the started process: never in previews, task logs or
// saved state. A dry run never reads the store.
func TestSecretsStayOutOfHistory(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	if _, _, err := streams(t, "", "secrets", "--local", "--set", "key1=PRIVATE_FILE"); err != nil {
		t.Fatal(err)
	}
	write(t, "job.dig", `timezone: Asia/Tokyo
+t:
  _env: {V: '${secret:key1}'}
  sh>: printf '%s|%s' "$V" '${secret:key1}' > out; echo done
+missing:
  _env: {V: '${secret:absent}'}
  sh>: echo "$V"
  _error: {sh>: echo handled >> handled}
`)
	logs := t.TempDir()
	out, err := captureLocal(t, "run", "job", "-E", "-O", logs, "-o", "state", "--session", "2016-01-01")
	if err == nil || !strings.Contains(err.Error(), "Secret not found for key: 'absent'") {
		t.Fatalf("expected a missing secret: %v", err)
	}
	expectFile(t, "out", "PRIVATE_FILE|PRIVATE_FILE")
	expectFile(t, "handled", "handled\n")
	if !strings.Contains(out, `V: "${secret:key1}"`) || strings.Contains(out, "PRIVATE_") {
		t.Fatalf("preview resolved a secret:\n%s", out)
	}
	files, _ := filepath.Glob(filepath.Join(logs, "*", "*.log.gz"))
	if len(files) == 0 {
		t.Fatal("missing task logs")
	}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		z, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(z)
		f.Close()
		if strings.Contains(string(data), "PRIVATE_") {
			t.Fatalf("task log %s contains a secret", path)
		}
	}
	for path, entry := range tree(t, "state") {
		if strings.Contains(entry, "PRIVATE_") {
			t.Fatalf("saved state %s contains a secret", path)
		}
	}
	if paths, _ := filepath.Glob(".digdag-sh-*"); len(paths) != 0 {
		t.Fatalf("runner files remain: %v", paths)
	}
	os.Remove("out")
	out, err = captureLocal(t, "run", "job", "-dE", "--no-save", "--session", "2016-01-01")
	if err != nil || strings.Contains(out, "PRIVATE_") {
		t.Fatalf("dry run resolved secrets: %v\n%s", err, out)
	}
	expectMissing(t, "out")
}

// echo> prints a reference as text, before or after evaluation, as in Java.
func TestEchoPrintsSecretReferences(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join(dir, "home", "secrets"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "home", "secrets", "key1"), "PRIVATE_ECHO")
	write(t, "job.dig", "_export: {x: '${secret:key1}'}\n+a: {echo>: 'literal ${secret:key1}'}\n+b: {echo>: 'param ${x}'}\n")
	for _, args := range [][]string{{"run", "job", "--no-save", "--session", "2016-01-01"}, {"run", "job", "-dE", "--session", "2016-01-01"}} {
		out, err := captureLocal(t, args...)
		if err != nil || strings.Contains(out, "PRIVATE_") {
			t.Fatalf("%q: %v\n%s", args, err, out)
		}
		if args[2] == "--no-save" && !strings.Contains(out, "literal ${secret:key1}\nparam ${secret:key1}\n") {
			t.Fatalf("echo output:\n%s", out)
		}
	}
}

// BaseOperator retries an operator failure, including a missing secret.
// Converting _env happens before the operator and is never retried.
func TestSecretRetryBoundaries(t *testing.T) {
	t.Chdir(project(t))
	for _, tc := range []struct {
		env, want string
		count     int
	}{{"'${secret:absent}'", "Secret not found", 2}, {"null", "required but null", 1}} {
		logs := t.TempDir()
		write(t, "job.dig", "+t:\n  _retry: 1\n  _env: {V: "+tc.env+"}\n  sh>: touch wrong\n")
		invoke(t, tc.want, "job", "-O", logs, "--no-save", "--session", "2016-01-01")
		if files, _ := filepath.Glob(filepath.Join(logs, "*", "+job+t@*")); len(files) != tc.count {
			t.Fatalf("%s: %d task executions, want %d", tc.env, len(files), tc.count)
		}
		expectMissing(t, "wrong")
	}
}

func TestSecretsInPythonAndRuby(t *testing.T) {
	pythonProject(t)
	if _, _, err := streams(t, "", "secrets", "--local", "--set", "key1=PRIVATE_PY"); err != nil {
		t.Fatal(err)
	}
	write(t, "tasks.py", `import json, os, digdag
def run():
    p = digdag.env.params
    with open('py.out', 'w') as f:
        f.write('|'.join([os.environ['V'], json.dumps(p['_env']), str('_secrets' in p), str('PRIVATE_' in json.dumps(p))]))
`)
	write(t, "tasks.rb", `class Task
  def run
    File.write('rb.out', [ENV['V'], Digdag.env.params['_env']['V'], Digdag.env.params.key?('_secrets').to_s].join('|'))
  end
end
`)
	write(t, "job.dig", `_export: {_secrets: {a: key1}}
+py:
  _env: {V: '${secret:key1}'}
  py>: tasks.run
+rb:
  _env: {V: '${secret:key1}'}
  rb>: Task.run
  require: tasks
`)
	invoke(t, "", "job", "--no-save", "--session", "2016-01-01")
	expectFile(t, "py.out", `PRIVATE_PY|{"V": "${secret:key1}"}|False|False`)
	expectFile(t, "rb.out", `PRIVATE_PY|${secret:key1}|false`)
}
