package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func recordEmbulk(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	if err := os.Mkdir(out, 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/usr/bin/env python3
import json, os, pathlib, sys
out = pathlib.Path(os.environ["EMBULK_TEST_OUT"])
n = len(list(out.glob("run-*.json")))
rec = {"argv": sys.argv, "cwd": os.getcwd(), "FOO": os.environ.get("FOO")}
if len(sys.argv) >= 3:
    rec["load"] = pathlib.Path(sys.argv[2]).read_text()
(out / f"run-{n}.json").write_text(json.dumps(rec))
raise SystemExit(int(os.environ.get("EMBULK_TEST_EXIT", "0")))
`
	path := filepath.Join(dir, "embulk")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EMBULK_TEST_OUT", out)
	return out
}

func embulkRuns(t *testing.T, dir string) []map[string]any {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var runs []map[string]any
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var rec map[string]any
		if err := json.Unmarshal(data, &rec); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, rec)
	}
	return runs
}

// Java writes JSON for a YAML file and YAML for config:, and resolves
// secrets only in the file form.
func TestEmbulkRecordsJavaCommand(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	out := recordEmbulk(t)
	if err := os.MkdirAll(filepath.Join(dir, "home", "secrets"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "home", "secrets", "pw"), "SECRET")
	write(t, "load.yml", "in:\n  type: file\n  path_prefix: ${path}\n  password: ${secret:pw}\nout:\n  type: stdout\n")
	write(t, "job.dig", "+file:\n  embulk>: load.yml\n  path: /data\n")
	stdout, stderr, err := streams(t, "", "run", "job", "-E", "-O", "logs", "-t", "2016-01-01")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout+stderr, "SECRET") {
		t.Fatalf("secret leaked in run output: %q %q", stdout, stderr)
	}
	for path, text := range tree(t, dir) {
		if strings.Contains(text, "SECRET") && !strings.Contains(path, string(filepath.Separator)+"secrets"+string(filepath.Separator)) && !strings.Contains(path, string(filepath.Separator)+"out"+string(filepath.Separator)) {
			t.Fatalf("secret leaked in %s", path)
		}
	}
	runs := embulkRuns(t, out)
	if len(runs) != 1 {
		t.Fatalf("got %d embulk runs", len(runs))
	}
	argv, _ := runs[0]["argv"].([]any)
	if len(argv) != 3 || argv[1] != "run" || !strings.HasSuffix(argv[2].(string), string(filepath.Separator)+"load.yml") || !strings.Contains(argv[2].(string), ".digdag") {
		t.Fatalf("argv %v", argv)
	}
	if runs[0]["load"] != `{"in":{"type":"file","path_prefix":"/data","password":"SECRET"},"out":{"type":"stdout"}}` {
		t.Fatalf("file load.yml %q", runs[0]["load"])
	}

	write(t, "job.dig", "+config:\n  embulk>:\n  config:\n    in: {type: file, password: '${secret:pw}'}\n    out: {type: stdout}\n")
	invoke(t, "", "job", "--rerun")
	runs = embulkRuns(t, out)
	if len(runs) != 2 {
		t.Fatalf("got %d embulk runs", len(runs))
	}
	var configLoad string
	for _, rec := range runs {
		if text, _ := rec["load"].(string); strings.Contains(text, "password:") {
			configLoad = text
		}
	}
	want := "in:\n  type: \"file\"\n  password: \"${secret:pw}\"\nout:\n  type: \"stdout\"\n"
	if configLoad != want {
		t.Fatalf("config load.yml %q, want %q", configLoad, want)
	}
}

func TestEmbulkWorkdirEnvAndFailures(t *testing.T) {
	t.Chdir(project(t))
	out := recordEmbulk(t)
	if err := os.Mkdir("sub", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "sub/load.yml", "in:\n  type: file\nout:\n  type: stdout\n")
	write(t, "job.dig", "+t:\n  _workdir: sub\n  embulk>: load.yml\n  _env: {FOO: bar}\n")
	invoke(t, "", "job")
	runs := embulkRuns(t, out)
	if len(runs) != 1 || runs[0]["FOO"] != "bar" {
		t.Fatalf("workdir/_env run %#v", runs)
	}
	cwd, _ := runs[0]["cwd"].(string)
	argv, _ := runs[0]["argv"].([]any)
	if !strings.HasSuffix(cwd, string(filepath.Separator)+"sub") || !strings.HasPrefix(argv[2].(string), ".."+string(filepath.Separator)) {
		t.Fatalf("cwd %q argv %v", cwd, argv)
	}

	write(t, "job.dig", "+t:\n  embulk>: missing.yml\n")
	invoke(t, "embulk", "job", "--rerun")
	write(t, "job.dig", "+t:\n  embulk>:\n")
	invoke(t, "config", "job", "--rerun")
	write(t, "load.yml", ": :\n")
	write(t, "job.dig", "+t:\n  embulk>: load.yml\n")
	invoke(t, "yaml", "job", "--rerun")
	write(t, "load.yml", "in:\n  type: file\nout:\n  type: stdout\n")
	write(t, "job.dig", "+t:\n  embulk>: load.yml\n")
	t.Setenv("EMBULK_TEST_EXIT", "7")
	invoke(t, "code 7", "job", "--rerun")
	t.Setenv("PATH", t.TempDir())
	invoke(t, "embulk", "job", "--rerun")
	write(t, "job.dig", "+t:\n  embulk>: load.yml\n  docker: embulk\n")
	invoke(t, "docker", "job", "--rerun")
}

// Java 0.10.6-SNAPSHOT local run of embulk> with docker: invokes
// `docker run ... embulk run <load.yml>` and does not start host embulk.
// Unlike Java, the container receives _env rather than the host environment,
// so DIGDAG_CONFIG is not copied onto the docker command line.
func TestEmbulkDockerRunsEmbulkInContainer(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	out := recordEmbulk(t)
	dockerBin, mark := recordDocker(t, true)
	t.Setenv("EMBULK_SENTINEL", "HOST_SENTINEL")
	write(t, "load.yml", "in:\n  type: file\nout:\n  type: stdout\n")
	write(t, "job.dig", "+t:\n  embulk>: load.yml\n  _env: {FOO: bar}\n  docker: {image: embulk, docker: "+dockerBin+"}\n")
	invoke(t, "", "job", "--session", "2016-01-01", "--rerun")

	got, err := os.ReadFile(mark)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "embulk") || !strings.Contains(text, "run") || !strings.Contains(text, "load.yml") {
		t.Fatalf("docker command %q", text)
	}
	if strings.Contains(text, "HOST_SENTINEL") || strings.Contains(text, "EMBULK_SENTINEL=") || strings.Contains(text, "HOME=") {
		t.Fatalf("host environment leaked into docker: %q", text)
	}
	if !strings.Contains(text, "FOO=bar") {
		t.Fatalf("missing _env in docker command: %q", text)
	}
	runs := embulkRuns(t, out)
	if len(runs) != 1 || runs[0]["FOO"] != "bar" {
		t.Fatalf("embulk docker run %#v", runs)
	}
}

func TestEmbulkDockerDoesNotNeedHostEmbulk(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	dockerBin, mark := recordDocker(t, false)
	t.Setenv("PATH", filepath.Dir(dockerBin)+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	write(t, "load.yml", "in:\n  type: file\nout:\n  type: stdout\n")
	write(t, "job.dig", "+t:\n  embulk>: load.yml\n  docker: {image: embulk, docker: "+dockerBin+"}\n")
	invoke(t, "", "job", "--session", "2016-01-01", "--rerun")
	if _, err := os.Stat(mark); err != nil {
		t.Fatalf("docker was not invoked: %v", err)
	}
}

func TestEmbulkDockerKeepsHostPathWithoutDocker(t *testing.T) {
	t.Chdir(project(t))
	dockerBin, mark := recordDocker(t, false)
	t.Setenv("PATH", filepath.Dir(dockerBin))
	write(t, "load.yml", "in:\n  type: file\nout:\n  type: stdout\n")
	write(t, "job.dig", "+t:\n  embulk>: load.yml\n")
	invoke(t, "embulk", "job", "--rerun")
	if _, err := os.Stat(mark); !os.IsNotExist(err) {
		t.Fatalf("host embulk used docker: %v", err)
	}
}

func TestEmbulkDockerAlpineDoesNotRunHostEmbulk(t *testing.T) {
	dockerReady(t)
	dockerImage(t, "alpine:latest")
	dir := project(t)
	t.Chdir(dir)
	out := recordEmbulk(t)
	if err := os.Mkdir("bin", 0700); err != nil {
		t.Fatal(err)
	}
	// Alpine has no embulk. A missing container command exits 127, and
	// Docker's diagnostic stays on stderr, so the task error is
	// "Command failed with code 127 (runtime)". Put a probe on the
	// container PATH instead: it must read the rendered load.yml.
	probe := `#!/bin/sh
set -eu
test "$1" = run
body=$(cat "$2")
case "$body" in
  *'"type":"file"'*) ;;
  *) echo "unexpected load.yml: $body" >&2; exit 1 ;;
esac
printf '%s\n' "$body" > embulk.container
`
	if err := os.WriteFile(filepath.Join(dir, "bin", "embulk"), []byte(probe), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "load.yml", "in:\n  type: file\nout:\n  type: stdout\n")
	write(t, "job.dig", fmt.Sprintf("+t:\n  embulk>: load.yml\n  docker: {image: alpine:latest}\n  _env: {PATH: %q}\n", filepath.Join(dir, "bin")+":/bin:/usr/bin"))
	invoke(t, "", "job", "--session", "2016-01-01", "--rerun")
	expectFile(t, "embulk.container", "{\"in\":{\"type\":\"file\"},\"out\":{\"type\":\"stdout\"}}\n")
	if runs := embulkRuns(t, out); len(runs) != 0 {
		t.Fatalf("host embulk ran instead of the container: %#v", runs)
	}
}

func recordDocker(t *testing.T, execInner bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	mark := filepath.Join(dir, "docker.mark")
	python, err := exec.Command("python3", "-c", "import sys; print(sys.executable)").Output()
	if err != nil {
		t.Fatal(err)
	}
	script := `#!` + strings.TrimSpace(string(python)) + `
import os, sys
mark = os.environ["DOCKER_TEST_MARK"]
args = sys.argv[1:]
open(mark, "w").write(" ".join(args) + "\n")
if not args or args[0] != "run":
    raise SystemExit(0)
if os.environ.get("DOCKER_TEST_EXEC") != "1":
    raise SystemExit(0)
env = os.environ.copy()
cmd = []
i = 1
image = None
while i < len(args):
    a = args[i]
    if a == "-e" and i + 1 < len(args):
        key, _, value = args[i + 1].partition("=")
        env[key] = value
        i += 2
        continue
    if a in ("-v", "-w", "--cidfile", "--label") and i + 1 < len(args):
        i += 2
        continue
    if a.startswith("-"):
        i += 1
        continue
    image = a
    cmd = args[i + 1:]
    break
if not cmd:
    raise SystemExit(125)
os.execvpe(cmd[0], cmd, env)
`
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_TEST_MARK", mark)
	if execInner {
		t.Setenv("DOCKER_TEST_EXEC", "1")
	} else {
		t.Setenv("DOCKER_TEST_EXEC", "0")
	}
	return path, mark
}
