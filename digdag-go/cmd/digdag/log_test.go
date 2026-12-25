package main

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalTaskLogsAndSavedResults(t *testing.T) {
	pythonProject(t)
	write(t, "task.py", `import digdag, sys

def run():
    print('first', flush=True)
    print('second', file=sys.stderr, flush=True)
    digdag.env.store(result='stored')
`)
	write(t, "job.dig", "+produce: {py>: task.run}\n+use: {echo>: '${result}'}\n")
	write(t, "shared.properties", "log-server.type=null\nlog-server.local.path=unused\n")
	invoke(t, "separate", "job", "-O", ".digdag/status/logs")
	invoke(t, "once", "job", "-O", "one", "--task-log", "two")
	expectMissing(t, ".digdag")
	logs := t.TempDir()
	invoke(t, "", "job", "-c", "shared.properties", "-O", logs)
	invoke(t, "", "--task-log", logs, "job", "--start", "+use")
	invoke(t, "", "job", "--rerun", "-Xlog-server.type=local", "-Xlog-server.local.path="+logs)
	expectMissing(t, "unused")
	files, err := filepath.Glob(filepath.Join(logs, "*", "*.log.gz"))
	if err != nil {
		t.Fatal(err)
	}
	var produce, use int
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		z, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(z)
		z.Close()
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case strings.HasSuffix(string(data), "py>: task.run\nfirst\nsecond\n"):
			produce++
		case strings.HasSuffix(string(data), "echo>: stored\nstored"):
			use++
		default:
			t.Fatalf("mixed streams or lost result in %s: %q", path, data)
		}
	}
	if produce != 2 || use != 3 {
		t.Fatalf("expected only executed tasks: produce=%d use=%d", produce, use)
	}
}
