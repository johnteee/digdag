package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestAccessLogMatchesJavaPatterns(t *testing.T) {
	common := regexp.MustCompile(`^127\.0\.0\.1 - - \[[0-9]{2}/[A-Z][a-z]{2}/[0-9]{4}:[0-9]{2}:[0-9]{2}:[0-9]{2} [+-][0-9]{4}\] "GET /api/attempts\?page_size=1 HTTP/1\.1" 200 [0-9]+$`)
	combined := regexp.MustCompile(`^127\.0\.0\.1 - - \[[0-9]{2}/[A-Z][a-z]{2}/[0-9]{4}:[0-9]{2}:[0-9]{2}:[0-9]{2} [+-][0-9]{4}\] "GET /api/attempts\?page_size=1 HTTP/1\.1" 200 [0-9]+ "http://example.invalid/from" "probe-agent"$`)
	for _, pattern := range []string{"json", "common", "combined"} {
		t.Run(pattern, func(t *testing.T) {
			dir := privateAccessDir(t)
			s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: pattern})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.closeServices(); s.workers.Wait() })
			r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/attempts?page_size=1", nil)
			r.RemoteAddr = "127.0.0.1:54321"
			r.Header.Set("User-Agent", "probe-agent")
			r.Header.Set("Referer", "http://example.invalid/from")
			r.Header.Set("X-Forwarded-For", "203.0.113.9")
			w := httptest.NewRecorder()
			s.handler().ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			text, err := os.ReadFile(filepath.Join(dir, "access.log"))
			if err != nil {
				t.Fatal(err)
			}
			line := strings.TrimSpace(string(text))
			if strings.Contains(line, `\u0026`) {
				t.Fatalf("query ampersand was HTML-escaped: %s", line)
			}
			switch pattern {
			case "json":
				var got map[string]any
				if err := json.Unmarshal([]byte(line), &got); err != nil {
					t.Fatal(err, line)
				}
				if got["method"] != "GET" || got["uri"] != "/api/attempts?page_size=1" || got["status"] != "200" || got["ua"] != "probe-agent" || got["referer"] != "http://example.invalid/from" || got["forwardedfor"] != "203.0.113.9" || got["host"] != "127.0.0.1" {
					t.Fatalf("json line %s", line)
				}
			case "common":
				if !common.MatchString(line) {
					t.Fatalf("common line %s", line)
				}
			case "combined":
				if !combined.MatchString(line) {
					t.Fatalf("combined line %s", line)
				}
			}
		})
	}
}

func TestAccessLogJSONNullsAndEmptySize(t *testing.T) {
	dir := privateAccessDir(t)
	s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: "json"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.closeServices(); s.workers.Wait() })
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/version", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	text, err := os.ReadFile(filepath.Join(dir, "access.log"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(bytesTrim(text), &got); err != nil {
		t.Fatal(err, string(text))
	}
	if got["forwardedfor"] != nil || got["referer"] != nil || got["ua"] != nil {
		t.Fatalf("missing headers should be null: %s", text)
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	w = httptest.NewRecorder()
	s.handler().ServeHTTP(w, r)
	if w.Code != 404 || w.Body.Len() != 0 {
		t.Fatalf("unmatched path: HTTP %d body %q", w.Code, w.Body.String())
	}
	if got := formatAccessLog("json", defaultAccessFields, req, 404, 0, 0); !strings.Contains(got, `"size":"0"`) {
		t.Fatalf("json empty size: %s", got)
	}
	if got := formatAccessLog("common", nil, req, 404, 0, 0); !strings.HasSuffix(got, ` 404 -`) {
		t.Fatalf("common empty size: %s", got)
	}
	if got := formatAccessLog("combined", nil, req, 404, 0, 0); !strings.Contains(got, ` 404 - "-" "-"`) {
		t.Fatalf("combined empty size: %s", got)
	}
}

func TestAccessLogCustomJSON(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG", "")
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	dir := privateAccessDir(t)
	settings, err := (config.Inputs{AccessLog: dir, Properties: []string{
		"server.access-log.pattern=json{method:%m path:%U status:%s ref:%{i,Referer} ua:%{i,user-agent} via:%{i,X-Forwarded-For} method:%H}",
	}}).Load("server")
	if err != nil {
		t.Fatal(err)
	}
	s, err := newServer(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.closeServices(); s.workers.Wait() })
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/m%20n?omit=private", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("Referer", "")
	r.Header.Add("User-Agent", `one"<&`)
	r.Header.Add("User-Agent", "two")
	s.handler().ServeHTTP(httptest.NewRecorder(), r)
	data, err := os.ReadFile(filepath.Join(dir, "access.log"))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"method":"HTTP/1.1","path":"/m%20n","status":"404","ref":"","ua":"one\"<&","via":null}`
	if string(data) != want+"\n" {
		t.Fatalf("custom log: %s", data)
	}
}

func TestAccessLogRequestAttributes(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG", "")
	const pattern = "json{request:%r query:%q bytes:%B clf:%b secs:%T ms:%D host:%{i,hOsT}}"
	path := localFile(t, t.TempDir(), "config", "server.access-log.pattern="+pattern+"\n")
	settings, err := (config.Inputs{AccessLog: privateAccessDir(t), ConfigPath: path}).Load("server")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "http://localhost/m%2Fn?q=x+y&b=2", nil)
	got := formatAccessLog(settings.AccessLogPattern, settings.AccessLogFields.Fields, r, 404, 0, 1234900*time.Microsecond)
	const want = `{"request":"GET /m%2Fn?q=x+y&b=2 HTTP/1.1","query":"?q=x+y&b=2","bytes":"0","clf":"-","secs":"1.234","ms":"1234","host":"localhost"}`
	if got != want {
		t.Fatalf("custom log: %s", got)
	}
}

func TestAccessLogCombinedKeepsQuotedFields(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/missing", nil)
	req.Header.Set("Referer", `a"b`)
	req.Header.Set("User-Agent", `c"d`)
	got := formatAccessLog("combined", nil, req, 404, 0, 0)
	if !strings.HasSuffix(got, ` 404 - "a\"b" "c\"d"`) {
		t.Fatalf("ambiguous combined log: %s", got)
	}
}

func TestAccessLogEmptyQuery(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/empty?", nil)
	req.Header.Set("User-Agent", "")
	for _, pattern := range []string{"json", "common", "combined"} {
		got := formatAccessLog(pattern, defaultAccessFields, req, 404, 0, 0)
		if !strings.Contains(got, "/empty") || strings.Contains(got, "/empty?") || pattern == "json" && !strings.Contains(got, `"ua":""`) {
			t.Fatalf("%s: %s", pattern, got)
		}
	}
}

func bytesTrim(text []byte) []byte {
	return []byte(strings.TrimSpace(string(text)))
}

func privateAccessDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func accessLogServer(t *testing.T, dir string) *server {
	t.Helper()
	if info, err := os.Lstat(dir); err == nil && info.IsDir() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: "json"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.closeServices(); s.workers.Wait() })
	return s
}

func writeAccessProbe(t *testing.T, s *server) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/version", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func TestAccessLogCreatesFileOnFirstRequest(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "access")
	s := accessLogServer(t, dir)
	if _, err := os.Stat(filepath.Join(dir, "access.log")); !os.IsNotExist(err) {
		t.Fatalf("access.log exists before the first request: %v", err)
	}
	writeAccessProbe(t, s)
	info, err := os.Stat(filepath.Join(dir, "access.log"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("access.log mode %o", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(dir)
	if err != nil || dirInfo.Mode().Perm()&0o077 != 0 {
		t.Fatalf("access log directory mode %v %v", dirInfo, err)
	}
}

func TestAccessLogRotatesYesterdayFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	if err := os.WriteFile(path, []byte("yesterday-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(path, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	s := accessLogServer(t, dir)
	if got, err := os.ReadFile(path); err != nil || string(got) != "yesterday-line\n" {
		t.Fatalf("startup rotated before the first request: %q %v", got, err)
	}
	writeAccessProbe(t, s)
	today := time.Now().Format("2006-01-02")
	rotated, err := os.ReadFile(filepath.Join(dir, "access."+today+".log"))
	if err != nil || string(rotated) != "yesterday-line\n" {
		t.Fatalf("rotated file: %q %v", rotated, err)
	}
	current, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(current), `"uri":"/api/version"`) {
		t.Fatalf("current log: %q %v", current, err)
	}
}

func TestAccessLogAppendsTodayFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	if err := os.WriteFile(path, []byte("today-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := accessLogServer(t, dir)
	writeAccessProbe(t, s)
	got, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(got), "today-line\n") || !strings.Contains(string(got), `"uri":"/api/version"`) {
		t.Fatalf("today log: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "access."+time.Now().Format("2006-01-02")+".log")); !os.IsNotExist(err) {
		t.Fatal("today's access.log was rotated")
	}
}

func TestAccessLogRotationCollision(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	today := time.Now().Format("2006-01-02")
	if err := os.WriteFile(path, []byte("old-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(path, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "access."+today+".log"), []byte("already-rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := accessLogServer(t, dir)
	writeAccessProbe(t, s)
	got, err := os.ReadFile(filepath.Join(dir, "access."+today+"-1.log"))
	if err != nil || string(got) != "old-line\n" {
		t.Fatalf("collision file: %q %v", got, err)
	}
	kept, err := os.ReadFile(filepath.Join(dir, "access."+today+".log"))
	if err != nil || string(kept) != "already-rotated\n" {
		t.Fatalf("existing rotated file: %q %v", kept, err)
	}
}

func TestAccessLogRotatesAfterDayChange(t *testing.T) {
	dir := t.TempDir()
	s := accessLogServer(t, dir)
	writeAccessProbe(t, s)
	yesterday := time.Now().Add(-24 * time.Hour).Format("2006-01-02")
	s.accessDay = yesterday
	writeAccessProbe(t, s)
	rotated, err := os.ReadFile(filepath.Join(dir, "access."+yesterday+".log"))
	if err != nil || !strings.Contains(string(rotated), `"uri":"/api/version"`) {
		t.Fatalf("day-change file: %q %v", rotated, err)
	}
	current, err := os.ReadFile(filepath.Join(dir, "access.log"))
	if err != nil || strings.Count(string(current), `"uri":"/api/version"`) != 1 {
		t.Fatalf("current log after day change: %q %v", current, err)
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = old }()
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	text, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func staleAccessLogDirectory(t *testing.T, dir string) string {
	t.Helper()
	logdir := filepath.Join(dir, "access.log")
	if err := os.Mkdir(logdir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(logdir, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(logdir, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	return sentinel
}

func assertAccessLogDirectoryUntouched(t *testing.T, dir, sentinel string) {
	t.Helper()
	info, err := os.Lstat(filepath.Join(dir, "access.log"))
	if err != nil || !info.IsDir() {
		t.Fatalf("access.log directory was moved: %v %v", info, err)
	}
	got, err := os.ReadFile(sentinel)
	if err != nil || string(got) != "keep-me\n" {
		t.Fatalf("sentinel changed: %q %v", got, err)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "access.*.log"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("rotated a directory named access.log: %v", matches)
	}
}

func TestAccessLogLeavesStaleDirectoryUntouched(t *testing.T) {
	dir := privateAccessDir(t)
	sentinel := staleAccessLogDirectory(t, dir)
	s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: "json"})
	if err == nil {
		t.Cleanup(func() { s.closeServices(); s.workers.Wait() })
		writeAccessProbe(t, s)
		t.Fatal("opened a directory named access.log")
	}
	assertAccessLogDirectoryUntouched(t, dir, sentinel)
}

func TestAccessLogReportsDirectoryAfterStart(t *testing.T) {
	dir := privateAccessDir(t)
	s := accessLogServer(t, dir)
	sentinel := staleAccessLogDirectory(t, dir)
	var status int
	stderr := captureStderr(t, func() {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/version", nil)
		r.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		s.handler().ServeHTTP(w, r)
		status = w.Code
	})
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	if !strings.Contains(stderr, "access log:") {
		t.Fatalf("directory collision was silent: %q", stderr)
	}
	assertAccessLogDirectoryUntouched(t, dir, sentinel)
}

func TestAccessLogReportsWriteFailure(t *testing.T) {
	dir := privateAccessDir(t)
	s := accessLogServer(t, dir)
	writeAccessProbe(t, s)
	if s.accessLog == nil {
		t.Fatal("access log was not opened")
	}
	if err := s.accessLog.Close(); err != nil {
		t.Fatal(err)
	}
	stderr := captureStderr(t, func() { writeAccessProbe(t, s) })
	if !strings.Contains(stderr, "access log:") {
		t.Fatalf("write failure was silent: %q", stderr)
	}
}

func TestAccessLogLeavesSymlinkTargetUntouched(t *testing.T) {
	dir := privateAccessDir(t)
	canary := filepath.Join(t.TempDir(), "history")
	if err := os.WriteFile(canary, []byte("history-bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canary, filepath.Join(dir, "access.log")); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: "json"})
	if err == nil {
		t.Cleanup(func() { s.closeServices(); s.workers.Wait() })
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/version?secret=PRIVATE_VALUE", nil)
		r.RemoteAddr = "127.0.0.1:54321"
		s.handler().ServeHTTP(httptest.NewRecorder(), r)
	}
	got, readErr := os.ReadFile(canary)
	if readErr != nil || string(got) != "history-bytes\n" {
		t.Fatalf("symlink target changed: %q %v", got, readErr)
	}
	if err == nil {
		t.Fatal("opened access log through a symlink")
	}
}

func TestAccessLogRejectsUnsafeDirectory(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		target := t.TempDir()
		link := filepath.Join(t.TempDir(), "access")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: link, AccessLogPattern: "json"})
		if err == nil {
			s.closeServices()
			s.workers.Wait()
			t.Fatal("opened a linked access log directory")
		}
		if _, err := os.Stat(filepath.Join(target, "access.log")); !os.IsNotExist(err) {
			t.Fatalf("wrote through directory symlink: %v", err)
		}
	})
	t.Run("shared", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: "json"})
		if err == nil {
			s.closeServices()
			s.workers.Wait()
			t.Fatal("opened a shared writable access log directory")
		}
	})
	t.Run("readable", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: "json"})
		if err == nil {
			s.closeServices()
			s.workers.Wait()
			t.Fatal("opened a group-readable access log directory")
		}
	})
}

func TestAccessLogLeavesHardLinkTargetUntouched(t *testing.T) {
	dir := privateAccessDir(t)
	canary := filepath.Join(t.TempDir(), "history")
	if err := os.WriteFile(canary, []byte("history-bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(canary, filepath.Join(dir, "access.log")); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: "json"})
	if err == nil {
		t.Cleanup(func() { s.closeServices(); s.workers.Wait() })
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/version?secret=PRIVATE_VALUE", nil)
		r.RemoteAddr = "127.0.0.1:54321"
		s.handler().ServeHTTP(httptest.NewRecorder(), r)
	}
	got, readErr := os.ReadFile(canary)
	if readErr != nil || string(got) != "history-bytes\n" {
		t.Fatalf("hard link target changed: %q %v", got, readErr)
	}
	if err == nil {
		t.Fatal("opened access log through a hard link")
	}
}

func TestAccessLogRejectsWorldReadableFile(t *testing.T) {
	dir := privateAccessDir(t)
	path := filepath.Join(dir, "access.log")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(t.Context(), config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, AccessLog: dir, AccessLogPattern: "json"})
	if err == nil {
		s.closeServices()
		s.workers.Wait()
		t.Fatal("opened a world-readable access log")
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || string(got) != "old\n" {
		t.Fatalf("world-readable log changed: %q %v", got, readErr)
	}
}

func TestAccessLogPathIsolation(t *testing.T) {
	settings := directorySettings(t)
	settings.AccessLog = filepath.Join(settings.DatabaseDir, "access")
	refuseStore(t, settings, "separate")
	if _, err := os.Stat(settings.AccessLog); !os.IsNotExist(err) {
		t.Fatalf("created access logs inside history: %v", err)
	}
	settings = directorySettings(t)
	settings.TaskLog = t.TempDir()
	settings.AccessLog = settings.TaskLog
	refuseStore(t, settings, "separate")
}
