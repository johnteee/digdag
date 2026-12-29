package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"errors"
	"io"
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

func gzipProject(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArchiveSizeLimit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("+t: {echo>: hi}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), bytes.Repeat([]byte("x"), archiveLimit+100), 0600); err != nil {
		t.Fatal(err)
	}
	packed, err := pack(dir)
	if err != nil {
		t.Fatalf("pack still applied the server limit: %v", err)
	}

	f := startFixture(t)
	if w := f.request("projects?project=big&revision=one", packed); w.Code != 400 {
		t.Fatalf("default limit accepted a large archive: HTTP %d: %s", w.Code, w.Body)
	}

	small := gzipProject(t, map[string]string{"job.dig": "+t: {echo>: hi}\n"})
	limited, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, EncryptionKey: "AAAAAAAAAAAAAAAAAAAAAA==", MaxArchiveSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(limited.workers.Wait)
	lf := fixture{limited, limited.handler()}
	if w := lf.request("projects?project=tiny&revision=one", small); w.Code != 400 {
		t.Fatalf("limit 1 accepted an upload: HTTP %d: %s", w.Code, w.Body)
	}

	raised, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, EncryptionKey: "AAAAAAAAAAAAAAAAAAAAAA==", MaxArchiveSize: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(raised.workers.Wait)
	rf := fixture{raised, raised.handler()}
	decode[projectInfo](t, rf.request("projects?project=big&revision=one", packed), 200)
	if got := rf.request("projects/1/archive", nil); got.Code != 200 || !bytes.Equal(got.Body.Bytes(), packed) {
		t.Fatal("raised limit did not keep the uploaded archive")
	}
}

func tarMembers(t *testing.T, data []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return got
		}
		if err != nil {
			t.Fatal(err)
		}
		switch h.Typeflag {
		case tar.TypeSymlink:
			got[h.Name] = "->" + h.Linkname
		case tar.TypeReg:
			body, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			got[h.Name] = string(body)
		}
	}
}

func TestArchiveKeepsInProjectSymlinks(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(src, "real"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("job.dig", "+t: {echo>: hi}\n")
	write("target.txt", "data\n")
	write("real/file", "x\n")
	for _, link := range [][2]string{{"filelink", "target.txt"}, {"alias", "real"}, {"dangling", "missing.txt"}, {"abslink", filepath.Join(src, "target.txt")}, {"sub/from1", "../target.txt"}} {
		if err := os.Symlink(link[1], filepath.Join(src, link[0])); err != nil {
			t.Fatal(err)
		}
	}
	packed, err := pack(src)
	if err != nil {
		t.Fatal(err)
	}
	got := tarMembers(t, packed)
	want := map[string]string{
		"job.dig":    "+t: {echo>: hi}\n",
		"target.txt": "data\n",
		"real/file":  "x\n",
		"filelink":   "->target.txt",
		"alias":      "->real",
		"dangling":   "->missing.txt",
		"abslink":    "->target.txt",
		"sub/from1":  "->../target.txt",
	}
	if len(got) != len(want) {
		t.Fatalf("archive members %v, want %v", got, want)
	}
	for name, body := range want {
		if got[name] != body {
			t.Fatalf("%s: got %q, want %q", name, got[name], body)
		}
	}
	dir, err := workspace(packed)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"filelink", "alias", "dangling", "abslink", "sub/from1"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s was not restored as a symlink: %v", name, err)
		}
	}
	if got, err := os.Readlink(filepath.Join(dir, "abslink")); err != nil || got != "target.txt" {
		t.Fatalf("absolute link stored as %q (%v)", got, err)
	}

	f := startFixture(t)
	decode[projectInfo](t, f.request("projects?project=links&revision=one", packed), 200)
	download := filepath.Join(root, "download")
	if err := extractDownload(f.request("projects/1/archive", nil).Body, download); err != nil {
		t.Fatal(err)
	}
	checkEffects(t, filepath.Join(download, "sub/from1"), "data\n")

	if err := os.Symlink("../../outside", filepath.Join(src, "sub/from2")); err != nil {
		t.Fatal(err)
	}
	if _, err := pack(src); err == nil || !strings.Contains(err.Error(), "outside of project directory") {
		t.Fatalf("packed an outgoing symlink: %v", err)
	}
}

func TestArchiveCopiesOutgoingSymlinks(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "proj")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "job.dig"), []byte("+t: {echo>: hi}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data.txt"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../data.txt", filepath.Join(src, "outlink")); err != nil {
		t.Fatal(err)
	}
	if _, err := pack(src); err == nil || !strings.Contains(err.Error(), "--copy-outgoing-symlinks") {
		t.Fatalf("packed outgoing file without the flag: %v", err)
	}
	packed, err := packProject(src, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := tarMembers(t, packed)
	if got["outlink"] != "secret\n" {
		t.Fatalf("copied outgoing file: %v", got)
	}

	tree := filepath.Join(root, "tree", "nested")
	if err := os.MkdirAll(tree, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "file"), []byte("inside\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../tree", filepath.Join(src, "outdir")); err != nil {
		t.Fatal(err)
	}
	packed, err = packProject(src, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	got = tarMembers(t, packed)
	if got["outdir/nested/file"] != "inside\n" || strings.HasPrefix(got["outdir"], "->") {
		t.Fatalf("copied outgoing directory: %v", got)
	}

	if err := os.Symlink("../no-such", filepath.Join(src, "broken")); err != nil {
		t.Fatal(err)
	}
	if _, err := packProject(src, true, nil); err == nil {
		t.Fatal("copied a dangling outgoing symlink")
	}
}

func TestUploadRejectsEscapingSymlinkArchive(t *testing.T) {
	for _, tc := range []struct{ name, target string }{
		{"escape", "../outside"},
		{"sub/read", "alias/../../job.dig"},
		{"sub/read", "../sub/alias/.."},
	} {
		t.Run(tc.target, func(t *testing.T) {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			const job = "+t: {echo>: hi}\n"
			if err := tw.WriteHeader(&tar.Header{Name: "job.dig", Size: int64(len(job)), Mode: 0600}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(job)); err != nil {
				t.Fatal(err)
			}
			for _, h := range []tar.Header{
				{Name: "sub/alias", Typeflag: tar.TypeSymlink, Linkname: "real", Mode: 0777},
				{Name: tc.name, Typeflag: tar.TypeSymlink, Linkname: tc.target, Mode: 0777},
			} {
				if err := tw.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
			}
			if err := errors.Join(tw.Close(), gz.Close()); err != nil {
				t.Fatal(err)
			}
			if dir, err := workspace(buf.Bytes()); err == nil {
				os.RemoveAll(dir)
				t.Fatal("extracted an unsafe symlink")
			} else if !strings.Contains(err.Error(), "invalid symlink") {
				t.Fatal(err)
			}
			f := startFixture(t)
			decode[apiError](t, f.request("projects?project=escape&revision=one", buf.Bytes()), 400)
			parent := t.TempDir()
			if err := extractDownload(bytes.NewReader(buf.Bytes()), filepath.Join(parent, "dest")); err == nil || !strings.Contains(err.Error(), "invalid symlink") {
				t.Fatalf("download: %v", err)
			}
			if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
				t.Fatalf("partial download: %v (%v)", entries, err)
			}
		})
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
