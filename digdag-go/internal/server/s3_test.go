package server

import (
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestS3ArchiveAndLogs(t *testing.T) {
	if resp, err := http.Get("http://127.0.0.1:4566/_localstack/health"); err != nil {
		t.Skip("loopback S3 emulator is not available")
	} else {
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Skip("loopback S3 emulator is not available")
		}
	}
	archiveBucket := "go-archive-" + strings.ReplaceAll(uuid(), "-", "")
	logBucket := "go-log-" + strings.ReplaceAll(uuid(), "-", "")
	for _, bucket := range []string{archiveBucket, logBucket} {
		req, _ := http.NewRequest(http.MethodPut, "http://127.0.0.1:4566/"+bucket, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode/100 != 2 {
			t.Fatalf("create bucket %s: %v", bucket, err)
		}
		resp.Body.Close()
	}
	settings := config.Settings{
		Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, EncryptionKey: "AAAAAAAAAAAAAAAAAAAAAA==",
		Archive: &config.ObjectStorage{Endpoint: "http://127.0.0.1:4566", Bucket: archiveBucket, AccessKey: "test", SecretKey: "test"},
		Logs:    &config.ObjectStorage{Endpoint: "http://127.0.0.1:4566", Bucket: logBucket, Path: "storage-log-test", AccessKey: "test", SecretKey: "test", DirectDownload: true},
	}
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	f := fixture{s, s.handler()}
	dir := t.TempDir()
	if err := writeProject(dir); err != nil {
		t.Fatal(err)
	}
	archive, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	info := decode[projectInfo](t, f.request("projects?project=foobar&revision=s3rev", archive), 200)
	if info.ArchiveType != "s3" {
		t.Fatalf("archive type %q", info.ArchiveType)
	}
	got := f.request("projects/1/archive?revision=s3rev", nil)
	if got.Code != 200 || !bytes.Equal(got.Body.Bytes(), archive) {
		t.Fatalf("archive download mismatch: %d", got.Code)
	}
	objects, err := s.archiveStore.list("")
	if err != nil || len(objects) != 1 || !strings.Contains(objects[0].Key, "/s3rev.") {
		t.Fatalf("archive object: %v %v", objects, err)
	}
	started := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, started, true)
	listed := decode[logList](t, f.request("logs/1/files", nil), 200)
	if len(listed.Files) == 0 {
		t.Fatal("S3 logs were not listed")
	}
	var direct string
	if err := json.Unmarshal(listed.Files[0].Direct, &direct); err != nil || !strings.Contains(direct, logBucket) {
		t.Fatalf("direct download URL: %s (%v)", listed.Files[0].Direct, err)
	}
	resp, err := http.Get(direct)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("presigned log download: %v %v", resp, err)
	}
	resp.Body.Close()
	body := f.request("logs/1/files/"+url.PathEscape(listed.Files[0].FileName), nil)
	if body.Code != 200 {
		t.Fatalf("log download %d", body.Code)
	}
	zr, err := gzip.NewReader(body.Body)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := io.ReadAll(zr)
	if len(text) == 0 {
		t.Fatal("empty task log")
	}
}

func TestS3ArchiveSurvivesRestart(t *testing.T) {
	if resp, err := http.Get("http://127.0.0.1:4566/_localstack/health"); err != nil {
		t.Skip("loopback S3 emulator is not available")
	} else {
		resp.Body.Close()
	}
	bucket := "go-restart-" + strings.ReplaceAll(uuid(), "-", "")
	req, _ := http.NewRequest(http.MethodPut, "http://127.0.0.1:4566/"+bucket, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode/100 != 2 {
		t.Fatalf("create bucket: %v", err)
	}
	resp.Body.Close()
	store := &config.ObjectStorage{Endpoint: "http://127.0.0.1:4566", Bucket: bucket, AccessKey: "test", SecretKey: "test"}
	settings := config.Settings{DatabaseDir: t.TempDir(), Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, Archive: store}
	dir := t.TempDir()
	if err := writeProject(dir); err != nil {
		t.Fatal(err)
	}
	archive, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	withStore(t, settings, func(f fixture) {
		decode[projectInfo](t, f.request("projects?project=foobar&revision=one", archive), 200)
	})
	settings.Archive = store
	withStore(t, settings, func(f fixture) {
		got := f.request("projects/1/archive?revision=one", nil)
		if got.Code != 200 || !bytes.Equal(got.Body.Bytes(), archive) {
			t.Fatalf("restart lost the S3 archive: %d", got.Code)
		}
	})
}

func writeProject(dir string) error {
	return os.WriteFile(filepath.Join(dir, "job.dig"), []byte("+t:\n  sh>: echo logged\n"), 0600)
}

func packJob(t *testing.T, script string) []byte {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("+t:\n  sh>: "+script+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	archive, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	return archive
}

func s3ArchiveSettings(t *testing.T, endpoint string) config.Settings {
	t.Helper()
	settings := verifyingS3Settings(endpoint)
	settings.DatabaseDir = t.TempDir()
	settings.Logs = nil
	return settings
}

func onlyArchiveObject(t *testing.T, store *config.ObjectStorage) (s3 *s3Store, key string, data []byte) {
	t.Helper()
	s3, err := openS3(store)
	if err != nil {
		t.Fatal(err)
	}
	objects, err := s3.list("")
	if err != nil || len(objects) != 1 {
		t.Fatalf("archive objects: %v %v", objects, err)
	}
	data, err = s3.get(objects[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	return s3, objects[0].Key, data
}

func journalRevision(t *testing.T, dir string) *published {
	t.Helper()
	store, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var found *published
	if err := store.replay(func(data []byte) error {
		if len(data) <= sha256.Size {
			t.Fatal("short journal record")
		}
		var c change
		if err := json.Unmarshal(data[:len(data)-sha256.Size], &c); err != nil {
			t.Fatal(err)
		}
		if c.Revision != nil {
			found = c.Revision
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if found == nil {
		t.Fatal("missing revision record")
	}
	return found
}

func TestS3ReplayRejectsReplacedArchive(t *testing.T) {
	endpoint := startVerifyingS3(t)
	settings := s3ArchiveSettings(t, endpoint)
	original := packJob(t, "echo original")
	replaced := packJob(t, "echo replaced")
	if bytes.Equal(original, replaced) {
		t.Fatal("replacement archive must differ")
	}
	withStore(t, settings, func(f fixture) {
		decode[projectInfo](t, f.request("projects?project=foobar&revision=one", original), 200)
	})
	sum := md5.Sum(original)
	record := journalRevision(t, settings.DatabaseDir)
	if record.ArchiveType != "s3" || record.ArchivePath == "" || record.Archive != nil || !bytes.Equal(record.ArchiveMD5, sum[:]) {
		t.Fatalf("S3 journal pin: %+v", record)
	}
	s3, key, stored := onlyArchiveObject(t, settings.Archive)
	if key != record.ArchivePath || !bytes.Equal(stored, original) {
		t.Fatal("published object does not match the upload")
	}
	withStore(t, settings, func(f fixture) {
		got := f.request("projects/1/archive?revision=one", nil)
		if got.Code != 200 || !bytes.Equal(got.Body.Bytes(), original) {
			t.Fatalf("restart lost the original S3 archive: %d", got.Code)
		}
		info := decode[projectInfo](t, f.request("projects/1", nil), 200)
		if !bytes.Equal(info.ArchiveMD5, sum[:]) {
			t.Fatalf("restart changed archive MD5: %x", info.ArchiveMD5)
		}
	})
	if err := s3.put(key, replaced); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, settings, errHistory.Error())
}

func TestS3ReplayKeepsLegacyRecordWithoutDigest(t *testing.T) {
	endpoint := startVerifyingS3(t)
	settings := s3ArchiveSettings(t, endpoint)
	original := packJob(t, "echo legacy")
	s3, err := openS3(settings.Archive)
	if err != nil {
		t.Fatal(err)
	}
	key := "0/legacy/one.tar.gz"
	if err := s3.put(key, original); err != nil {
		t.Fatal(err)
	}
	appendRevision(t, settings.DatabaseDir, &published{
		Project: "foobar", Revision: "one", Created: time.Now().UTC(),
		ArchiveType: "s3", ArchivePath: key, Schedules: []cursor{},
	})
	withStore(t, settings, func(f fixture) {
		got := f.request("projects/1/archive?revision=one", nil)
		if got.Code != 200 || !bytes.Equal(got.Body.Bytes(), original) {
			t.Fatalf("legacy S3 record did not reopen: %d", got.Code)
		}
	})
}

func TestS3ObjectURLKeepsDecodedPath(t *testing.T) {
	endpoint, err := url.Parse("http://127.0.0.1:4566")
	if err != nil {
		t.Fatal(err)
	}
	store := &s3Store{endpoint: endpoint, bucket: "logs", region: "us-east-1"}
	key := "pre/+job^failure-alert@00aa.go.log.gz"
	u := store.objectURL(key)
	if u.Path != "/logs/"+key {
		t.Fatalf("Path %q", u.Path)
	}
	want := "/logs/pre/%2Bjob%5Efailure-alert%4000aa.go.log.gz"
	if got := u.EscapedPath(); got != want {
		t.Fatalf("EscapedPath %q, want %q", got, want)
	}
	if strings.Contains(u.String(), "%255E") {
		t.Fatalf("double-encoded URL %s", u)
	}
}

func TestCanonicalQueryUsesSigV4Encoding(t *testing.T) {
	got := canonicalQuery(url.Values{"prefix": {"a b+c^d"}, "list-type": {"2"}})
	want := "list-type=2&prefix=a%20b%2Bc%5Ed"
	if got != want {
		t.Fatalf("canonical query %q, want %q", got, want)
	}
}

func TestS3SignatureMatchesAWSGETObjectVector(t *testing.T) {
	store := &s3Store{secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", region: "us-east-1"}
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	stringToSign := "AWS4-HMAC-SHA256\n20130524T000000Z\n20130524/us-east-1/s3/aws4_request\n7344ae5b7ee6c3e7e6b0fe0640412a37625d1fbfff95c48bbb2dc43964946972"
	got := hex.EncodeToString(store.signature(now, stringToSign))
	if got != "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41" {
		t.Fatalf("signature %s", got)
	}
}

func TestS3VerifyingStoreKeepsSpecialKeys(t *testing.T) {
	endpoint := startVerifyingS3(t)
	store, err := openS3(&config.ObjectStorage{Endpoint: endpoint, Bucket: "logs", AccessKey: "test", SecretKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	key := "storage-log-test/2016-01-01/0.1a^b20160101T000000+0000/+job^sub+for-0=i=0=1@00aa.go.log.gz"
	if err := store.put(key, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	got, err := store.get(key)
	if err != nil || string(got) != "payload" {
		t.Fatalf("get %q: %v", got, err)
	}
	objects, err := store.list("storage-log-test/2016-01-01/0.1a^b")
	if err != nil || len(objects) != 1 || objects[0].Key != key {
		t.Fatalf("list %+v %v", objects, err)
	}
	link, err := store.presignGet(key, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(link)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("presign: %v %v", resp, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "payload" {
		t.Fatalf("presigned body %q", body)
	}
}

func TestS3LogsForEachFailureAlertAndCaretWorkflow(t *testing.T) {
	endpoint := startVerifyingS3(t)
	settings := verifyingS3Settings(endpoint)
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	f := fixture{s, s.handler()}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte(`+repeat:
  for_each>: {i: [1]}
  _do:
    echo>: child
+fail:
  fail>: boom
`), 0600); err != nil {
		t.Fatal(err)
	}
	archive, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	decode[projectInfo](t, f.request("projects?project=foreach&revision=one", archive), 200)
	failed := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, failed, false)
	assertS3Log(t, f, "1", "+job+repeat^sub")
	assertS3Log(t, f, "1", "+job^failure-alert")

	caret := t.TempDir()
	if err := os.WriteFile(filepath.Join(caret, "a^b.dig"), []byte("+t:\n  echo>: caret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	archive, err = pack(caret)
	if err != nil {
		t.Fatal(err)
	}
	decode[projectInfo](t, f.request("projects?project=caret&revision=one", archive), 200)
	started := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"2","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, started, true)
	assertS3Log(t, f, string(started.ID), "+a^b+t")
}

func TestS3PrefixStripsLeadingSlash(t *testing.T) {
	endpoint := startVerifyingS3(t)
	settings := verifyingS3Settings(endpoint)
	settings.Archive.Path = "/foo"
	settings.Logs.Path = "/foo"
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	f := fixture{s, s.handler()}
	dir := t.TempDir()
	if err := writeProject(dir); err != nil {
		t.Fatal(err)
	}
	archive, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	decode[projectInfo](t, f.request("projects?project=foobar&revision=slash", archive), 200)
	started := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, started, true)
	archives, err := s.archiveStore.list("")
	if err != nil || len(archives) != 1 || !strings.HasPrefix(archives[0].Key, "foo/0/") || strings.HasPrefix(archives[0].Key, "/foo/") {
		t.Fatalf("archive key %v %v", archives, err)
	}
	logs, err := s.logStore.list("")
	if err != nil || len(logs) == 0 {
		t.Fatalf("log objects %v %v", logs, err)
	}
	for _, object := range logs {
		if !strings.HasPrefix(object.Key, "foo/") || strings.HasPrefix(object.Key, "/foo/") {
			t.Fatalf("log key %q", object.Key)
		}
	}
}

func TestS3LogUploadsAfterCrossingThreshold(t *testing.T) {
	endpoint := startVerifyingS3(t)
	store, err := openS3(&config.ObjectStorage{Endpoint: endpoint, Bucket: "logs", AccessKey: "test", SecretKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// Local split_size must not rotate S3 logs. Java uses a 16 MiB
	// uncompressed threshold on BufferedRemoteTaskLogger instead.
	l := &taskLogger{stem: "+job+t", split: 1, remoteSplit: 20, remote: store, prefix: "logs/"}
	l.Close()
	if l.err != nil {
		t.Fatal(l.err)
	}
	objects, err := store.list("logs/")
	if err != nil || len(objects) != 0 {
		t.Fatalf("logger created objects before the first write: %+v %v", objects, err)
	}

	l = &taskLogger{stem: "+job+t", split: 1, remoteSplit: 20, remote: store, prefix: "logs/"}
	l.Write([]byte("012345678901234567890")) // 21 bytes, crosses 20
	if l.err != nil {
		t.Fatal(l.err)
	}
	objects, err = store.list("logs/")
	if err != nil || len(objects) != 1 {
		t.Fatalf("threshold upload: %+v %v", objects, err)
	}
	l.Close()
	if l.err != nil {
		t.Fatal(l.err)
	}
	objects, err = store.list("logs/")
	if err != nil || len(objects) != 1 {
		t.Fatalf("close opened a second object: %+v %v", objects, err)
	}

	l = &taskLogger{stem: "+job+u", split: 1, remoteSplit: 20, remote: store, prefix: "logs/"}
	l.Write([]byte("012345678901234567890"))
	l.Write([]byte("next"))
	l.Close()
	if l.err != nil {
		t.Fatal(l.err)
	}
	objects, err = store.list("logs/")
	if err != nil {
		t.Fatal(err)
	}
	var next int
	for _, object := range objects {
		if strings.Contains(object.Key, "+job+u@") {
			next++
		}
	}
	if next != 2 {
		t.Fatalf("next write after the threshold produced %d objects, want 2: %+v", next, objects)
	}

	// 21 bytes + "next" + Close still yields two objects even if written is
	// not reset: the following write immediately exceeds the threshold again.
	// Ten 11-byte writes at remoteSplit=20 must rotate every two writes.
	l = &taskLogger{stem: "+job+v", split: 1, remoteSplit: 20, remote: store, prefix: "logs/"}
	var want []byte
	for i := 0; i < 10; i++ {
		chunk := []byte(fmt.Sprintf("%011d", i))
		want = append(want, chunk...)
		l.Write(chunk)
		if l.err != nil {
			t.Fatal(l.err)
		}
	}
	l.Close()
	if l.err != nil {
		t.Fatal(l.err)
	}
	objects, err = store.list("logs/")
	if err != nil {
		t.Fatal(err)
	}
	var rotated []storedObject
	for _, object := range objects {
		if strings.Contains(object.Key, "+job+v@") {
			rotated = append(rotated, object)
		}
	}
	if len(rotated) != 5 {
		t.Fatalf("multi-write threshold reset produced %d objects, want 5: %+v", len(rotated), rotated)
	}
	sort.Slice(rotated, func(i, j int) bool { return rotated[i].Key < rotated[j].Key })
	var got []byte
	for _, object := range rotated {
		data, err := store.get(object.Key)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("unreadable gzip %s: %v", object.Key, err)
		}
		text, err := io.ReadAll(zr)
		zr.Close()
		if err != nil {
			t.Fatalf("gzip %s: %v", object.Key, err)
		}
		got = append(got, text...)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("rotated logs %q, want %q", got, want)
	}

	// Sync-flushing gzip after every write emits an empty DEFLATE block.
	// 4096 one-byte writes then occupy tens of KiB and a 16 MiB log can
	// exceed get's 64 MiB cap. S3 publishes only at threshold or Close.
	l = &taskLogger{stem: "+job+w", split: 1, remoteSplit: 1 << 20, remote: store, prefix: "logs/"}
	for i := 0; i < 4096; i++ {
		l.Write([]byte{'x'})
		if l.err != nil {
			t.Fatal(l.err)
		}
	}
	l.Close()
	if l.err != nil {
		t.Fatal(l.err)
	}
	objects, err = store.list("logs/")
	if err != nil {
		t.Fatal(err)
	}
	var small []storedObject
	for _, object := range objects {
		if strings.Contains(object.Key, "+job+w@") {
			small = append(small, object)
		}
	}
	if len(small) != 1 {
		t.Fatalf("one-byte writes produced %d objects, want 1: %+v", len(small), small)
	}
	data, err := store.get(small[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 1024 {
		t.Fatalf("gzip size %d after 4096 one-byte writes; per-write sync flush inflates empty DEFLATE blocks", len(data))
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	text, err := io.ReadAll(zr)
	zr.Close()
	if err != nil || len(text) != 4096 {
		t.Fatalf("one-byte log %d bytes: %v", len(text), err)
	}
}

func TestS3LogsIgnoreLocalSplitSize(t *testing.T) {
	endpoint := startVerifyingS3(t)
	settings := verifyingS3Settings(endpoint)
	settings.LogSplitSize = 1
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	f := fixture{s, s.handler()}
	dir := t.TempDir()
	if err := writeProject(dir); err != nil {
		t.Fatal(err)
	}
	archive, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	decode[projectInfo](t, f.request("projects?project=foobar&revision=split", archive), 200)
	started := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, started, true)
	files := decode[logList](t, f.request("logs/1/files?task="+url.QueryEscape("+job+t"), nil), 200).Files
	if len(files) != 1 {
		t.Fatalf("S3 logs followed local split_size: %+v", files)
	}
}

func TestS3GetRejectsObjectOverLimit(t *testing.T) {
	endpoint := startVerifyingS3(t)
	store, err := openS3(&config.ObjectStorage{Endpoint: endpoint, Bucket: "logs", AccessKey: "test", SecretKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	store.maxGet = 8
	if err := store.put("big", []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	got, err := store.get("big")
	if err == nil || got != nil {
		t.Fatalf("truncated get returned %q, %v", got, err)
	}
}

func TestS3PathStyleAccessFalseKeepsNumericHost(t *testing.T) {
	endpoint := startVerifyingS3(t)
	cfg := filepath.Join(t.TempDir(), "s3.properties")
	text := fmt.Sprintf(`archive.type=s3
archive.s3.endpoint=%s
archive.s3.bucket=archive
archive.s3.credentials.access-key-id=test
archive.s3.credentials.secret-access-key=test
archive.s3.path-style-access=false
archive.s3.direct_download=false
log-server.type=s3
log-server.s3.endpoint=%s
log-server.s3.bucket=logs
log-server.s3.credentials.access-key-id=test
log-server.s3.credentials.secret-access-key=test
log-server.s3.path-style-access=false
`, endpoint, endpoint)
	if err := os.WriteFile(cfg, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIGDAG_CONFIG", "")
	settings, err := config.Inputs{ConfigPath: cfg}.Load("server")
	if err != nil {
		t.Fatal(err)
	}
	store, err := openS3(settings.Logs)
	if err != nil {
		t.Fatal(err)
	}
	u := store.objectURL("pre/+job@00aa.go.log.gz")
	host, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != host.Host || u.Hostname() != "127.0.0.1" {
		t.Fatalf("virtual-hosted URL %s", u)
	}
	if err := store.put("pre/+job@00aa.go.log.gz", []byte("payload")); err != nil {
		t.Fatal(err)
	}
	got, err := store.get("pre/+job@00aa.go.log.gz")
	if err != nil || string(got) != "payload" {
		t.Fatalf("get %q: %v", got, err)
	}
	objects, err := store.list("pre/")
	if err != nil || len(objects) != 1 {
		t.Fatalf("list %+v %v", objects, err)
	}
}

func TestS3LogDirectDownload(t *testing.T) {
	settings := verifyingS3Settings(startVerifyingS3(t))
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	f := fixture{s, s.handler()}
	f.push(t, "demo", "one", "+a: {echo>: first}\n+ab: {echo>: second}\n")
	a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, a, true)
	files := f.logs(t, "1", "+job+a@")
	if len(files) != 1 || files[0].TaskName != "+job+a" {
		t.Fatalf("expected only the first task: %+v", files)
	}
	checkLogFileBinding(t, f, files[0])
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{"", true}, {"direct_download=TrUe&direct_download=false", true},
		{"direct_download", false}, {"direct_download=&direct_download=true", false},
		{"direct_download=FALSE", false}, {"direct_download=1", false},
		{"direct_download=true%20", false}, {"direct_download=invalid", false},
	} {
		path := "logs/1/files?task=" + url.QueryEscape(files[0].FileName) + "&" + tc.query
		got := decode[logList](t, f.request(path, nil), 200).Files
		if len(got) != 1 || (string(got[0].Direct) != "null") != tc.want {
			t.Errorf("%q: expected one log with direct download %t", tc.query, tc.want)
		}
	}
}

func TestS3LogsResolveLongNestedTaskName(t *testing.T) {
	endpoint := startVerifyingS3(t)
	settings := verifyingS3Settings(endpoint)
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	f := fixture{s, s.handler()}

	parent := "+" + strings.Repeat("p", 120)
	child := "+" + strings.Repeat("c", 120)
	full := "+job" + parent + child
	if len(logStem(full)) == len(full) {
		t.Fatal("test name is not long enough to hash")
	}

	dir := t.TempDir()
	workflow := parent + ":\n  " + child + ":\n    echo>: long-nested\n"
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte(workflow), 0600); err != nil {
		t.Fatal(err)
	}
	archive, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	decode[projectInfo](t, f.request("projects?project=long&revision=one", archive), 200)
	started := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	f.finished(t, started, true)

	files := decode[logList](t, f.request("logs/1/files?task="+url.QueryEscape(full), nil), 200).Files
	if len(files) == 0 {
		listed := decode[logList](t, f.request("logs/1/files", nil), 200)
		t.Fatalf("long nested task logs missing for prefix %s: %+v", full, listed.Files)
	}
	for _, file := range files {
		if file.TaskName != full {
			t.Fatalf("hashed task name leaked: %+v", file)
		}
		if !strings.HasPrefix(file.FileName, "!") {
			t.Fatalf("expected hashed file name: %+v", file)
		}
		checkLogFileBinding(t, f, file)
		if text := f.logText(t, "1", file, false); !strings.Contains(text, "long-nested") {
			t.Fatalf("download %s: %q", file.FileName, text)
		}
	}
	if other := decode[logList](t, f.request("logs/1/files?task="+url.QueryEscape("+job+other"), nil), 200).Files; len(other) != 0 {
		t.Fatalf("unrelated prefix matched: %+v", other)
	}
}

func TestS3LogsPendingBackfillMatchesLocalEmpty(t *testing.T) {
	endpoint := startVerifyingS3(t)
	settings := verifyingS3Settings(endpoint)
	settings.DisableScheduler = true
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	f := fixture{s, s.handler()}
	f.push(t, "pending", "one&schedule_from=2030-01-02T00:00:00Z", "schedule: {daily>: '00:00:00'}\n+go: {echo>: later}\n")
	delayed := decode[backfillResult](t, f.post("1/backfill", `{"fromTime":"2030-01-01T00:00:00Z","count":1,"attemptName":"later","dryRun":false}`), 200)
	if len(delayed.Attempts) != 1 {
		t.Fatalf("backfill: %+v", delayed)
	}
	id := string(delayed.Attempts[0].ID)
	tasks := decode[struct{ Tasks []any }](t, f.request("attempts/"+id+"/tasks", nil), 200)
	if len(tasks.Tasks) != 0 {
		t.Fatal("disabled scheduler dispatched the delayed attempt")
	}

	s.mu.Lock()
	a := get(s.attempts, id)
	if a == nil || a.tasks != nil {
		s.mu.Unlock()
		t.Fatal("delayed attempt already has a task graph")
	}
	prefix := s.logPrefix(a)
	s.mu.Unlock()

	name := "+job+go@0000000000000000.go.log.gz"
	if err := s.logStore.put(prefix+name, []byte("planted")); err != nil {
		t.Fatal(err)
	}
	listed := decode[logList](t, f.request("logs/"+id+"/files", nil), 200)
	if listed.Files == nil || len(listed.Files) != 0 {
		t.Fatalf("pending attempt listed S3 logs: %+v", listed.Files)
	}
	decode[apiError](t, f.request("logs/"+id+"/files/"+url.PathEscape(name), nil), 404)
}

func TestS3LogsListDuringDelayedBackfillLaunch(t *testing.T) {
	endpoint := startVerifyingS3(t)
	s, err := newServer(t.Context(), verifyingS3Settings(endpoint))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.workers.Wait)
	f := fixture{s, s.handler()}
	f.push(t, "race", "one&schedule_from=2030-01-03T00:00:00Z", "schedule: {daily>: '00:00:00'}\n+go: {sh>: 'sleep 0.2; echo launched'}\n")
	delayed := decode[backfillResult](t, f.post("1/backfill", `{"fromTime":"2030-01-01T00:00:00Z","count":2,"attemptName":"chain","dryRun":false}`), 200)
	if len(delayed.Attempts) != 2 {
		t.Fatalf("backfill: %+v", delayed)
	}
	second := string(delayed.Attempts[1].ID)
	stop := make(chan struct{})
	var listing sync.WaitGroup
	listing.Add(1)
	go func() {
		defer listing.Done()
		for {
			select {
			case <-stop:
				return
			default:
				f.request("logs/"+second+"/files", nil)
			}
		}
	}()
	f.finished(t, delayed.Attempts[0], true)
	f.finished(t, delayed.Attempts[1], true)
	close(stop)
	listing.Wait()
	if files := decode[logList](t, f.request("logs/"+second+"/files", nil), 200).Files; len(files) == 0 {
		t.Fatal("delayed attempt produced no S3 logs")
	}
}

func verifyingS3Settings(endpoint string) config.Settings {
	return config.Settings{
		Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, EncryptionKey: "AAAAAAAAAAAAAAAAAAAAAA==",
		Archive: &config.ObjectStorage{Endpoint: endpoint, Bucket: "archive", AccessKey: "test", SecretKey: "test"},
		Logs:    &config.ObjectStorage{Endpoint: endpoint, Bucket: "logs", Path: "storage-log-test", AccessKey: "test", SecretKey: "test", DirectDownload: true},
	}
}

func assertS3Log(t *testing.T, f fixture, attempt, prefix string) {
	t.Helper()
	files := decode[logList](t, f.request("logs/"+attempt+"/files?task="+url.QueryEscape(prefix), nil), 200).Files
	if len(files) == 0 {
		listed := decode[logList](t, f.request("logs/"+attempt+"/files", nil), 200)
		t.Fatalf("no logs for %s: %+v", prefix, listed.Files)
	}
	for _, file := range files {
		if !strings.HasPrefix(file.TaskName, prefix) || strings.Contains(file.FileName, "%5E") || strings.Contains(file.FileName, "%2B") {
			t.Fatalf("encoded log name: %+v", file)
		}
		if text := f.logText(t, attempt, file, false); text == "" {
			t.Fatalf("empty log %s", file.FileName)
		}
		var direct string
		if err := json.Unmarshal(file.Direct, &direct); err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(direct)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("presigned %s: %v %v", file.FileName, resp, err)
		}
		resp.Body.Close()
	}
}

func startVerifyingS3(t *testing.T) string {
	t.Helper()
	store := &verifyingS3{access: "test", secret: "test", region: "us-east-1", buckets: map[string]map[string][]byte{}}
	server := httptest.NewServer(store)
	t.Cleanup(server.Close)
	return server.URL
}

type verifyingS3 struct {
	mu      sync.Mutex
	access  string
	secret  string
	region  string
	buckets map[string]map[string][]byte
}

func (v *verifyingS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read", 400)
		return
	}
	if err := v.verify(r, body); err != nil {
		http.Error(w, err.Error(), 403)
		return
	}
	bucket, key, ok := splitS3Path(r.URL.Path)
	if !ok {
		http.Error(w, "path", 400)
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.buckets[bucket] == nil {
		v.buckets[bucket] = map[string][]byte{}
	}
	switch {
	case r.Method == http.MethodPut && key != "":
		v.buckets[bucket][key] = append([]byte{}, body...)
		w.WriteHeader(200)
	case r.Method == http.MethodGet && key != "":
		data, found := v.buckets[bucket][key]
		if !found {
			http.Error(w, "missing", 404)
			return
		}
		w.Write(data)
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		prefix := r.URL.Query().Get("prefix")
		type object struct {
			Key  string `xml:"Key"`
			Size int64  `xml:"Size"`
		}
		var contents []object
		for name, data := range v.buckets[bucket] {
			if strings.HasPrefix(name, prefix) {
				contents = append(contents, object{Key: name, Size: int64(len(data))})
			}
		}
		sort.Slice(contents, func(i, j int) bool { return contents[i].Key < contents[j].Key })
		xml.NewEncoder(w).Encode(struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []object `xml:"Contents"`
		}{Contents: contents})
	default:
		http.Error(w, "unsupported", 400)
	}
}

func splitS3Path(path string) (bucket, key string, ok bool) {
	path = strings.TrimPrefix(path, "/")
	bucket, key, _ = strings.Cut(path, "/")
	return bucket, key, bucket != ""
}

func (v *verifyingS3) verify(r *http.Request, body []byte) error {
	query := r.URL.Query()
	if query.Get("X-Amz-Signature") != "" {
		return v.verifyPresign(r, query)
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return fmt.Errorf("missing signature")
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[key] = value
	}
	credential := strings.Split(fields["Credential"], "/")
	if len(credential) != 5 || credential[0] != v.access || credential[3] != "s3" {
		return fmt.Errorf("credential")
	}
	signed := strings.Split(fields["SignedHeaders"], ";")
	amzDate := r.Header.Get("X-Amz-Date")
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload != hex.EncodeToString(sha256Sum(body)) {
		return fmt.Errorf("payload hash")
	}
	canonical := strings.Join([]string{
		r.Method,
		sigV4Escape(r.URL.Path, false),
		sigV4Query(query),
		canonicalHeaders(r, signed),
		fields["SignedHeaders"],
		payload,
	}, "\n")
	return v.check(credential[1], amzDate, canonical, fields["Signature"])
}

func (v *verifyingS3) verifyPresign(r *http.Request, query url.Values) error {
	if r.Method != http.MethodGet || query.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		return fmt.Errorf("presign")
	}
	credential := strings.Split(query.Get("X-Amz-Credential"), "/")
	if len(credential) != 5 || credential[0] != v.access || credential[3] != "s3" {
		return fmt.Errorf("credential")
	}
	signed := strings.Split(query.Get("X-Amz-SignedHeaders"), ";")
	filtered := url.Values{}
	for key, values := range query {
		if key != "X-Amz-Signature" {
			filtered[key] = values
		}
	}
	canonical := strings.Join([]string{
		r.Method,
		sigV4Escape(r.URL.Path, false),
		sigV4Query(filtered),
		canonicalHeaders(r, signed),
		query.Get("X-Amz-SignedHeaders"),
		"UNSIGNED-PAYLOAD",
	}, "\n")
	return v.check(credential[1], query.Get("X-Amz-Date"), canonical, query.Get("X-Amz-Signature"))
}

func (v *verifyingS3) check(date, amzDate, canonical, signature string) error {
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		date + "/" + v.region + "/s3/aws4_request",
		hex.EncodeToString(sha256Sum([]byte(canonical))),
	}, "\n")
	key := hmacSHA256([]byte("AWS4"+v.secret), date)
	key = hmacSHA256(key, v.region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	want := hex.EncodeToString(hmacSHA256(key, stringToSign))
	if !hmac.Equal([]byte(want), []byte(signature)) {
		return fmt.Errorf("signature mismatch")
	}
	return nil
}

func canonicalHeaders(r *http.Request, signed []string) string {
	var b strings.Builder
	for _, name := range signed {
		value := r.Header.Get(name)
		if name == "host" {
			value = r.Host
		}
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(value)
		b.WriteByte('\n')
	}
	return b.String()
}

func sigV4Query(query url.Values) string {
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var parts []string
	for _, key := range keys {
		values := append([]string{}, query[key]...)
		sort.Strings(values)
		for _, value := range values {
			parts = append(parts, sigV4Escape(key, true)+"="+sigV4Escape(value, true))
		}
	}
	return strings.Join(parts, "&")
}

func sigV4Escape(s string, slash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || !slash && c == '/' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
