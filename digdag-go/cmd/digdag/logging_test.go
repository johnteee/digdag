package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/server"
)

func TestProcessLogOptions(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+emit: {sh>: 'echo PRIVATE; echo ran >> trace'}\n")
	for _, args := range [][]string{
		{"run", "-l", "INFO"}, {"run", "-l", "foo", "job"}, {"run", "job", "-L"},
		{"run", "-l", "warn", "--log-level", "debug"}, {"run", "-L", "a", "--log", "b"},
		{"run", "-L", ""}, {"run", "-L", "-p"}, {"run", "-p", "-L", "a.log"}, {"run", "-o", "-l"},
		{"tasks", "1", "--format", "-L", "a.log"}, {"check", "--compat", "-L", "a.log"},
	} {
		if err := execute(args); err == nil {
			t.Fatalf("%q: expected error", args)
		}
	}
	expectMissing(t, "a.log")
	expectMissing(t, "trace")
	for _, level := range []string{"info", "warn", "trace"} {
		invoke(t, "", "--log", "process.log", "job", "-o", "warn", "--log-level", level, "--rerun")
	}
	expectFile(t, "trace", "ran\nran\nran\n")
	data, err := os.ReadFile("process.log")
	if err != nil || strings.Count(string(data), "[INFO] session_time:") != 2 || strings.Contains(string(data), "PRIVATE") {
		t.Fatalf("diagnostics not appended, filtered or isolated: %q, %v", data, err)
	}
}

func TestProcessLogProtectsCommandInputs(t *testing.T) {
	t.Chdir(project(t))
	write(t, "cfg", "params.n=42\n")
	write(t, "job.dig", "+work: {sh>: touch wrong}\n")
	for _, args := range []string{
		"run job -c cfg -L cfg", "server -o history -L history", "server -o history/db -L history",
		"server --sqlite history -L history", "server --sqlite history/db -L history",
		"scheduler --project . -L out", "run job -o state -L state", "run job -O tasks -L tasks",
		"server -m -A access -L access", "server -m -Xserver.runtime-info.path=out -L out",
	} {
		if err := execute(strings.Fields(args)); err == nil || !strings.Contains(err.Error(), "-L:") {
			t.Fatalf("%s: %v", args, err)
		}
	}
	for _, value := range []string{"@cfg", "key=@cfg", "key=@missing"} {
		file := strings.SplitN(value, "@", 2)[1]
		if err := execute([]string{"secrets", "--local", "--set", value, "-L", file}); err == nil || !strings.Contains(err.Error(), "-L:") {
			t.Fatalf("did not protect secret input: %v", err)
		}
	}
	expectMissing(t, "missing")
	expectMissing(t, config.SecretsDir())
	expectFile(t, "cfg", "params.n=42\n")
	for _, name := range []string{"history", "out", "state", "tasks", "access", "wrong"} {
		expectMissing(t, name)
	}
}

func TestOpenLogFileRefusesProtectedAndUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	taskLog := filepath.Join(dir, "tasks")
	if err := os.Mkdir(taskLog, 0700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "secret.properties")
	write(t, secret, "key=1\n")
	info, err := os.Stat(secret)
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "digdag.properties")
	write(t, cfg, "")
	link, hard := filepath.Join(dir, "link.log"), filepath.Join(dir, "hard.log")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(cfg, hard); err != nil {
		t.Fatal(err)
	}
	settings := config.Settings{TaskLog: taskLog, PrivateFiles: []os.FileInfo{info}}
	for _, name := range []string{filepath.Join(taskLog, "x.log"), secret, cfg, link, hard, filepath.Join(dir, "missing", "x.log")} {
		if f, err := server.OpenProcessLog(name, settings, cfg); err == nil {
			f.Close()
			t.Fatalf("%s: expected refusal", name)
		}
	}
	expectFile(t, secret, "key=1\n")
	expectMissing(t, filepath.Join(dir, "missing"))
}
