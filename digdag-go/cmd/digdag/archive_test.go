package main

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProjectIgnoreDiscoveryAndArchive(t *testing.T) {
	t.Chdir(project(t))
	write(t, ".digdagignore", "# project\r\n*.dig\r\n!job.dig\n!lib/*.dig\n"+`/d1/d2/d3
!d1/d2/d3/secret
f2
/root.txt
**/tmp/**/file?.[ch]
*.log
!important.log
cache/
!cache/keep
lib/*
!lib/helper.dig
!lib/public
\#note
\!note
trailing\ 
!.hidden
`)
	write(t, "job.dig", "+start: {call>: hidden}\n")
	write(t, "hidden.dig", "+write: {sh>: 'printf included > .marker'}\n")
	write(t, "broken.dig", "+invalid: [\n")
	for _, name := range []string{".hidden", "#note", "!note", "trailing ", "f2", "root.txt", "d1/f1", "d1/d2/f2", "d1/d2/f3", "d1/d2/d3/secret", "d1/root.txt", "tmp/file1.c", "d1/tmp/deep/file2.h", "d1/tmp/file10.c", "d1/.private/key", "d1/app.log", "d1/important.log", "d1/.digdagignore", "cache/keep", "lib/helper.dig", "lib/private", "lib/public"} {
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		write(t, name, "*")
	}
	// Discovery does not grant or deny explicit local reads by call>.
	invoke(t, "does not exist", "hidden.dig")
	expectMissing(t, ".marker")
	invoke(t, "", "job", "--session", "2016-01-01")
	expectFile(t, ".marker", "included")
	if err := execute([]string{"archive"}); err != nil {
		t.Fatal(err)
	}
	const archive = "digdag.archive.tar.gz"
	if err := execute([]string{"archive"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("replaced an existing output: %v", err)
	}
	file, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var got []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, h.Name)
	}
	slices.Sort(got)
	want := []string{"d1/d2/f3", "d1/f1", "d1/important.log", "d1/root.txt", "d1/tmp/file10.c", "job.dig", "lib/helper.dig", "lib/public"}
	if !slices.Equal(got, want) {
		t.Fatalf("archive has %q, want %q", got, want)
	}
}

func TestWorkflowRootNamesBeforeExecution(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+action: {sh>: touch wrong}\n")
	write(t, "z bad.dig", "+action: {sh>: touch wrong}\n")
	// File-only validation succeeds. Even an unselected invalid root must
	// stop execution before the first command or local session is created.
	localOutput(t, "archive", "-o", filepath.Join(t.TempDir(), "out.tgz"))
	for _, args := range [][]string{{"run", "job"}, {"run", "z bad.dig", "-d"}, {"check", "job"}} {
		out, err := captureLocal(t, args...)
		if err == nil || !strings.Contains(err.Error(), `name must not contain character ' ': "+z bad"`) || strings.Contains(out, "Definitions (") {
			t.Fatalf("%q: %q, %v", args, out, err)
		}
	}
	expectMissing(t, "wrong")
	expectMissing(t, ".digdag")

	write(t, ".digdagignore", "z bad.dig\n")
	write(t, "a@b^c.dig", "+9first: {sh>: printf z >> trace}\n+@next: {sh>: printf a >> trace}\n")
	invoke(t, "", "a@b^c", "--session", "2016-01-01")
	invoke(t, "", "a@b^c.dig", "--session", "2016-01-01")
	expectFile(t, "trace", "za")
	write(t, "a@b^c.dig", "+bad^key: {sh>: touch wrong}\n")
	invoke(t, "+bad^key", "a@b^c")
	expectMissing(t, "wrong")
}

func TestTaskKeyBoundaries(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+b^c: {sh>: touch wrong}\n")
	archive := filepath.Join(t.TempDir(), "project.tgz")
	for _, args := range [][]string{{"archive", "-o", archive}, {"check"}, {"run", "job"}} {
		if err := execute(args); err == nil || !strings.Contains(err.Error(), `task name must not contain ^ character: "+b^c"`) {
			t.Fatalf("%q: %v", args, err)
		}
	}
	expectMissing(t, archive)
	// The 255-character limit applies to each key, including its '+'.
	key := "+" + strings.Repeat("n", 252) + "^x"
	for _, bad := range []string{key + "x", "+a+b", "^sub", "+a~b", "+中"} {
		write(t, "job.dig", "+start: {sh>: touch wrong}\n+g:\n  '"+bad+"': {echo>: bad}\n")
		invoke(t, bad, "job")
	}
	expectMissing(t, ".digdag")
	expectMissing(t, "wrong")

	write(t, "job.dig", "'+':\n  '+': {sh>: 'echo $task_name >> trace'}\n  "+key+": {sh>: 'echo $task_name >> trace'}\n")
	localOutput(t, "archive", "-o", archive)
	localOutput(t, "check")
	invoke(t, "pattern", "job", "+")
	invoke(t, "", "job")
	invoke(t, "", "job")
	expectFile(t, "trace", "+job++\n+job+"+key+"\n")
}

func TestArchiveCopyOutgoingSymlinks(t *testing.T) {
	root := project(t)
	src := filepath.Join(root, "proj")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(src)
	write(t, "job.dig", "+t: {echo>: hi}\n")
	write(t, filepath.Join(root, "data.txt"), "secret\n")
	if err := os.Symlink("../data.txt", "outlink"); err != nil {
		t.Fatal(err)
	}
	if err := execute([]string{"archive", "-o", filepath.Join(root, "no.tgz")}); err == nil || !strings.Contains(err.Error(), "outside of project directory") {
		t.Fatalf("archived an outgoing symlink: %v", err)
	}
	out := filepath.Join(root, "copy.tgz")
	if err := execute([]string{"archive", "-o", out, "--copy-outgoing-symlinks"}); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "outlink" {
			found = true
			if h.Typeflag == tar.TypeSymlink {
				t.Fatal("copied outgoing link stayed a symlink")
			}
			body, err := io.ReadAll(tr)
			if err != nil || string(body) != "secret\n" {
				t.Fatalf("copied contents %q (%v)", body, err)
			}
		}
	}
	if !found {
		t.Fatal("copied archive omitted outlink")
	}
}

func TestArchiveRefusesUnsafeInputs(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+x: {sh>: 'touch unexpected'}\n")
	for _, rule := range []string{"a/**b", "private[", "[[:digit:]]", "[.-0]", "trailing\\", "x\x00y"} {
		write(t, ".digdagignore", "# comment\n"+rule)
		for _, args := range [][]string{{"archive", "--output", "out.tgz"}, {"run", "job"}} {
			if err := execute(args); err == nil || !strings.Contains(err.Error(), ".digdagignore:2") {
				t.Fatalf("%q accepted %q: %v", args, rule, err)
			}
		}
	}
	expectMissing(t, "unexpected")
	if err := os.Remove(".digdagignore"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("job.dig", ".digdagignore"); err != nil {
		t.Fatal(err)
	}
	if err := execute([]string{"archive", "-o", "out.tgz"}); err == nil || !strings.Contains(err.Error(), ".digdagignore") {
		t.Fatalf("followed a link to the filter: %v", err)
	}
	expectMissing(t, "out.tgz")
}
