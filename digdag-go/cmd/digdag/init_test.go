package main

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func exampleTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := make(map[string]string)
	root := os.DirFS(dir)
	err := fs.WalkDir(root, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			tree[path+"/"] = ""
			return nil
		}
		if !entry.Type().IsRegular() {
			t.Fatalf("unexpected file type: %s", path)
		}
		data, err := fs.ReadFile(root, path)
		tree[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestInitOriginalExamples(t *testing.T) {
	const source = "../../../digdag-cli/src/main/resources/digdag/cli/init_examples/"
	ignore, err := os.ReadFile(source + "gitignore")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"echo", "sh", "python", "ruby", "td", "postgresql"} {
		t.Run(kind, func(t *testing.T) {
			dir := filepath.Join(project(t), "nested", "demo")
			out := localOutput(t, "new", "-c", "missing.properties", dir+"/", "--type", kind, "-Xparams.test=PRIVATE_VALUE")
			want := exampleTree(t, source+kind)
			want[".gitignore"] = string(ignore)
			want["demo.dig"] = want["workflow.dig"]
			delete(want, "workflow.dig")
			got := exampleTree(t, dir)
			if !maps.Equal(got, want) {
				t.Fatalf("generated tree: %q, want %q", got, want)
			}
			if kind == "sh" {
				info, err := os.Stat(filepath.Join(dir, "scripts/myscript.sh"))
				if err != nil || info.Mode()&0111 != 0100 {
					t.Fatalf("expected owner-executable script, got %v (%v)", info, err)
				}
			}
			if strings.Contains(out, "PRIVATE_VALUE") || !strings.Contains(out, "demo.dig") {
				t.Fatalf("unexpected creation message: %s", out)
			}
			if kind == "postgresql" {
				if !strings.Contains(out, "PostgreSQL") || strings.Contains(out, "not supported") {
					t.Fatalf("misleading database instructions: %s", out)
				}
				invoke(t, "", "--project", dir, "demo", "-d", "-o", t.TempDir())
				expectMissing(t, filepath.Join(dir, ".digdag"))
			}
			if kind == "td" {
				if !strings.Contains(out, "not supported") || strings.Contains(out, "digdag-go run") {
					t.Fatalf("misleading instructions: %s", out)
				}
				invoke(t, "unsupported operator", "--project", dir, "demo")
				expectMissing(t, filepath.Join(dir, ".digdag"))
			}
		})
	}
}

func TestInitHereAndRun(t *testing.T) {
	dir := filepath.Join(project(t), "mydag")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	write(t, ".gitignore", "keep\n")
	out := localOutput(t, "init", ".")
	if strings.Contains(out, "`cd ") || !strings.Contains(out, "digdag-go run mydag.dig") {
		t.Fatalf("unexpected next command: %s", out)
	}
	expectFile(t, ".gitignore", "keep\n")
	expectMissing(t, ".digdag")
	out = localOutput(t, "run", "mydag.dig", "--session", "2016-01-01")
	for _, line := range []string{"start 2016-01-01T00:00:00+00:00", "2016-01-01 00:00:00 +00:00", "first dog", "first cat", "second dog", "second cat", "third dog", "third cat", "finish 2016-01-01T00:00:00+00:00"} {
		if strings.Count("\n"+out, "\n"+line+"\n") != 1 {
			t.Fatalf("expected one %q in %q", line, out)
		}
	}
}

func TestInitExistingWorkflowSkipsEverything(t *testing.T) {
	t.Chdir(project(t))
	if err := os.Mkdir("demo", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "demo/demo.dig", "my own workflow\n")
	out := localOutput(t, "init", "-t", "python", "demo")
	if !strings.Contains(out, "demo/demo.dig already exists") {
		t.Fatalf("missing existing workflow notice: %s", out)
	}
	expectFile(t, "demo/demo.dig", "my own workflow\n")
	expectMissing(t, "demo/.gitignore")
	expectMissing(t, "demo/scripts")
}

func TestInitRefusesHelperCollisionsBeforeWriting(t *testing.T) {
	t.Chdir(project(t))
	for _, tc := range []struct{ kind, path string }{
		{"sh", "scripts/myscript.sh"},
		{"python", "scripts/myclass.py"},
		{"postgresql", "queries/summarize_src_table.sql"},
	} {
		path := filepath.Join(tc.kind, tc.path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		write(t, path, "user file")
		before := exampleTree(t, tc.kind)
		err := execute([]string{"init", "-t", tc.kind, tc.kind})
		if err == nil || !strings.Contains(err.Error(), tc.path) || !maps.Equal(before, exampleTree(t, tc.kind)) {
			t.Fatalf("did not preserve %s project on collision: %v", tc.kind, err)
		}
	}
}

func TestInitRefusesLinks(t *testing.T) {
	for _, path := range []string{"demo", "demo/scripts", "demo/scripts/myscript.sh", "demo/demo.dig", "demo/.gitignore"} {
		t.Run(path, func(t *testing.T) {
			t.Chdir(project(t))
			outside := t.TempDir()
			target := outside
			if path != "demo" && path != "demo/scripts" {
				target = filepath.Join(outside, "missing")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			if err := execute([]string{"new", "demo", "-t", "sh"}); err == nil {
				t.Fatalf("accepted link at %s", path)
			}
			if got, err := os.Readlink(path); err != nil || got != target {
				t.Fatalf("replaced link: %q (%v)", got, err)
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("wrote outside project: %v (%v)", entries, err)
			}
			expectMissing(t, "demo/demo.dig")
			expectMissing(t, "demo/scripts/myscript.sh")
		})
	}
}

func TestInitDistinguishesFileAndRootNames(t *testing.T) {
	t.Chdir(project(t))
	for _, name := range []string{"bad+name", "file name"} {
		out := localOutput(t, "init", name)
		if !strings.Contains(out, "Rename") || strings.Contains(out, "digdag-go run") {
			t.Fatalf("misleading instructions: %s", out)
		}
		if _, err := os.Stat(filepath.Join(name, name+".dig")); err != nil {
			t.Fatal(err)
		}
	}
	if out := localOutput(t, "init", "mail@work"); !strings.Contains(out, "digdag-go run 'mail@work.dig'") {
		t.Fatalf("missing run instructions: %s", out)
	}
}

func TestInitRejectsInvalidInputsBeforeCreatingDirectories(t *testing.T) {
	t.Chdir(project(t))
	for _, args := range [][]string{
		{"demo", "-t", "../sh"}, {"-t", "ruby", "demo", "--type", "echo"}, {"demo", "--type"},
		{"--config", "a", "-c", "b", "demo"}, {"-XPRIVATE_VALUE", "demo"}, {"demo", "--unknown=PRIVATE_VALUE"},
		{"nested/3bad"}, {".hidden"}, {"bad.dig"}, {"+bad"}, {"^bad"}, {"@bad"}, {"link/../demo"}, {strings.Repeat("a", 252)},
	} {
		err := execute(append([]string{"init"}, args...))
		if err == nil || strings.Contains(err.Error(), "PRIVATE_VALUE") {
			t.Fatalf("unexpected response for %q: %v", args, err)
		}
	}
	// Java reports usage with exit 0 for the wrong argument count.
	localOutput(t, "init")
	localOutput(t, "new", "one", "two")
	localOutput(t, "init", "demo", "--help")
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("invalid invocation wrote files: %v (%v)", entries, err)
	}
}
