package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestProjectArchiveRoundTrip(t *testing.T) {
	f := startFixture(t)
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	run := func(o Command, action string, args ...string) {
		t.Helper()
		if err := o.Execute(action, args, config.Settings{Endpoint: srv.URL}); err != nil {
			t.Fatal(err)
		}
	}
	src, out := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "lib"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("job.dig", "+run: {sh>: ./lib/script}\n", 0600)
	write("lib/script", "#!/bin/sh\ncat lib/data\n", 0700)
	write("lib/data", "red\x00", 0600)
	write(".digdagignore", "private/\n", 0600)
	if err := os.Mkdir(filepath.Join(src, "private"), 0700); err != nil {
		t.Fatal(err)
	}
	write("private/too-big", strings.Repeat("x", archiveLimit), 0600)
	file := filepath.Join(out, "job.tgz")
	run(Command{ProjectDir: src, Output: file}, "archive")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write("lib/data", "blue\x00", 0600)
	const first = "red + one"
	run(Command{Revision: first}, "upload", file, "example")
	run(Command{ProjectDir: src, Revision: "blue"}, "push", "example")
	if got := f.request("projects/1/archive?revision=red+%2B+one", nil); got.Code != 200 || !bytes.Equal(got.Body.Bytes(), data) {
		t.Fatal("original archive was replaced or repacked")
	}
	revs := decode[struct{ Revisions []revision }](t, f.request("projects/1/revisions", nil), 200).Revisions
	sum := md5.Sum(data)
	if len(revs) != 2 || revs[0].Revision != "blue" || revs[1].Revision != first || !bytes.Equal(revs[1].ArchiveMD5, sum[:]) {
		t.Fatalf("unexpected revision history: %v", revs)
	}
	for _, tc := range []struct{ rev, want string }{{first, "red"}, {"", "blue"}} {
		dest := filepath.Join(out, tc.want)
		if tc.rev != "" {
			if err := os.Mkdir(dest, 0700); err != nil {
				t.Fatal(err)
			}
		}
		run(Command{Revision: tc.rev, Output: dest}, "download", "example")
		checkEffects(t, filepath.Join(dest, "lib/data"), tc.want+"\x00")
		if entry, err := os.Stat(filepath.Join(dest, "lib/script")); err != nil || entry.Mode().Perm() != 0700 {
			t.Fatalf("script not executable or not private: %v (%v)", entry, err)
		}
		if _, err := os.Stat(filepath.Join(dest, "private")); !os.IsNotExist(err) {
			t.Fatalf("excluded private tree exists: %v", err)
		}
	}
}

func TestDownloadDoesNotPublishPartialFiles(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "value"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := pack(src)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "dest")
	bad := bytes.Clone(data)
	bad[len(bad)-8] ^= 1 // CRC fails after the file has been written.
	for _, input := range [][]byte{bad, data[:len(data)-3]} {
		if err := extractDownload(bytes.NewReader(input), dest); err == nil {
			t.Fatal("accepted a damaged gzip")
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatalf("partial download: %v (%v)", entries, err)
		}
	}
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "sentinel"), []byte("kept"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(dest, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dest, link, filepath.Join(dest, "sentinel")} {
		if err := extractDownload(bytes.NewReader(data), path); err == nil {
			t.Fatalf("replaced %s", path)
		}
	}
	checkEffects(t, filepath.Join(link, "sentinel"), "kept")
	if _, err := os.Stat(filepath.Join(dest, "value")); !os.IsNotExist(err) {
		t.Fatalf("merged into a nonempty directory: %v", err)
	}
}

func TestUploadedProjectFilterSurvivesRestart(t *testing.T) {
	// Third-party archives may contain the filter itself. Discovery uses it,
	// but the stored and downloaded bytes still include every member.
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, file := range []struct{ name, body string }{{".digdagignore", "bad.dig\n"}, {"bad.dig", "+a: ["}, {"ok.dig", "+x: {echo>: hi}\n"}} {
		if err := tw.WriteHeader(&tar.Header{Name: file.name, Size: int64(len(file.body)), Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	settings := directorySettings(t)
	withStore(t, settings, func(f fixture) {
		decode[projectInfo](t, f.request("projects?project=demo&revision=one", buf.Bytes()), 200)
	})
	withStore(t, settings, func(f fixture) {
		rows := decode[struct{ Workflows []ref }](t, f.request("projects/1/workflows", nil), 200).Workflows
		if len(rows) != 1 || rows[0].Name != "ok" || !bytes.Equal(f.request("projects/1/archive?revision=one", nil).Body.Bytes(), buf.Bytes()) {
			t.Fatalf("recompiled or rewrote filtered revision incorrectly: %v", rows)
		}
	})
}
