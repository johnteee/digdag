package server

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (f fixture) logs(t *testing.T, attempt, prefix string) []logFile {
	t.Helper()
	path := "logs/" + attempt + "/files?direct_download=false&task=" + url.QueryEscape(prefix)
	return decode[logList](t, f.request(path, nil), 200).Files
}

func (f fixture) logText(t *testing.T, attempt string, h logFile, live bool) string {
	t.Helper()
	w := f.request("logs/"+attempt+"/files/"+url.PathEscape(h.FileName), nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/gzip" || !live && int64(w.Body.Len()) != h.FileSize {
		t.Fatalf("unexpected download %d %v, size %d, listed %+v", w.Code, w.Header(), w.Body.Len(), h)
	}
	z, err := gzip.NewReader(w.Body)
	if live && (err == io.EOF || err == io.ErrUnexpectedEOF) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	data, err := io.ReadAll(z)
	if err != nil && !(live && err == io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	return string(data)
}

func checkLogFileBinding(t *testing.T, f fixture, h logFile) {
	t.Helper()
	for _, prefix := range []string{h.FileName[:len(h.FileName)-len(logSuffix)], h.FileName} {
		files := f.logs(t, "1", prefix)
		if len(files) != 1 || files[0].FileName != h.FileName || files[0].TaskName != h.TaskName {
			t.Fatalf("log prefix %q returned %+v", prefix, files)
		}
	}
	path := "logs/1/files/" + url.PathEscape(h.FileName)
	original := f.request(path, nil)
	for _, suffix := range []string{";", ";tag=1;v=%2F/"} {
		w := f.request(path+suffix, nil)
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), original.Body.Bytes()) {
			t.Errorf("%s: HTTP %d or different gzip", suffix, w.Code)
		}
	}
	decode[apiError](t, f.request(path+"%3Btag=1;v", nil), 404)
	for _, id := range []string{"1", "999"} {
		w := f.request("logs/"+id+"/files/;v=%2F", nil)
		if w.Code != 404 || w.Body.Len() != 0 {
			t.Errorf("missing filename: HTTP %d, %q", w.Code, w.Body.String())
		}
	}
	decode[apiError](t, f.request("logs/1/files/..;v", nil), 400)
}

func TestTaskLogsByAttemptAndRestart(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.TaskLog, settings.LogSplitSize = t.TempDir(), 1
	var original logFile
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `_parallel: true
+a: {echo>: '${marker}'}
+ab: {sh>: 'printf stdout; printf stderr >&2'}
+other: {echo>: not-matched}
`)
		for _, fields := range []string{`"params":{"marker":"old"}`, `"params":{"marker":"new"},"retryAttemptName":"again"`} {
			body := `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z",` + fields + `}`
			a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
			f.finished(t, a, true)
		}
	})
	withStore(t, settings, func(f fixture) {
		for _, tc := range []struct{ id, marker string }{{"1", "old"}, {"2", "new"}} {
			files := f.logs(t, tc.id, "+job+a")
			var prev string
			var shell strings.Builder
			var echo []string
			for _, h := range files {
				if h.FileName <= prev || !strings.HasPrefix(h.FileName, h.TaskName+"@") || h.FileTime.IsZero() || h.FileTime.Nanosecond() != 0 || h.AgentID == "" || string(h.Direct) != "null" {
					t.Fatalf("bad handle or order after %q: %+v", prev, h)
				}
				prev = h.FileName
				text := f.logText(t, tc.id, h, false)
				switch h.TaskName {
				case "+job+a":
					echo = append(echo, text)
				case "+job+ab":
					shell.WriteString(text)
				default:
					t.Fatalf("wrong prefix: %+v", h)
				}
			}
			if len(echo) != 2 || !strings.Contains(echo[0], "[0:demo:1:"+tc.id+"]+job+a") || echo[1] != tc.marker || !strings.HasSuffix(shell.String(), "\nstdoutstderr") || strings.Contains(shell.String(), tc.marker) {
				t.Fatalf("wrong rotation or mixed streams: %q, %q", echo, shell.String())
			}
			if tc.id == "1" {
				original = files[0]
			}
		}
		checkLogFileBinding(t, f, original)
		files := f.logs(t, "01;v", "+job+a")
		if len(files) < 2 || files[0].FileName != original.FileName || f.logText(t, "01;v", files[1], false) != "old" {
			t.Fatalf("wrong original logs for parameterized ID: %+v", files)
		}
		for _, task := range []string{"%2Bjob%2Ba;v", "%2Bjob%2Ba%3Bv"} {
			got := decode[logList](t, f.request("logs/1/files?task="+task, nil), 200)
			if len(got.Files) != 0 {
				t.Errorf("task filter %s returned unrelated files: %+v", task, got.Files)
			}
		}
		decode[apiError](t, f.request("logs/2/files/"+url.PathEscape(original.FileName), nil), 404)
		decode[apiError](t, f.request("logs/1/files/%2Ffoo", nil), 400)
		decode[apiError](t, f.request("logs/1/files/%2e%2e%2fsecret", nil), 400)
		decode[apiError](t, f.request("logs/999/files", nil), 404)
	})
	settings.TaskLog = ""
	withStore(t, settings, func(f fixture) {
		if files := f.logs(t, "1", ""); files == nil || len(files) != 0 {
			t.Fatalf("disabled logs must return an empty array: %#v", files)
		}
		decode[apiError](t, f.request("logs/1/files/"+url.PathEscape(original.FileName), nil), 404)
	})
}

func TestRubyFailureLogAndHandler(t *testing.T) {
	t.Parallel()
	archive, err := pack("../../../digdag-tests/src/test/resources/acceptance/rb")
	if err != nil {
		t.Fatal(err)
	}
	settings := directorySettings(t)
	settings.TaskLog = t.TempDir()
	withStore(t, settings, func(f fixture) {
		decode[projectInfo](t, f.request("projects?project=rb&revision=one", archive), 200)
		flows := decode[struct{ Workflows []ref }](t, f.request("projects/1/workflows", nil), 200)
		var workflow id
		for _, w := range flows.Workflows {
			if w.Name == "stacktrace_ruby" {
				workflow = w.ID
			}
		}
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{}}`, workflow)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, false)
		const reason = "Ruby command failed with code 1: my error message (StacktraceRuby::MyErrorClass)"
		var logs strings.Builder
		for _, file := range f.logs(t, string(a.ID), "") {
			logs.WriteString(f.logText(t, string(a.ID), file, false))
		}
		for _, want := range []string{"Task failed with unexpected error: " + reason, "ERROR_MESSAGE_BEGIN " + reason, "\n\tfrom ", "private_run", "runner.rb:", "(runtime) ERROR_MESSAGE_END"} {
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("missing %q in task logs: %s", want, logs.String())
			}
		}
	})
}

func TestLiveTaskLogCancellation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, task string }{
		{"shell", `sh>: 'printf "part%s" ial; sleep 15'`},
		{"custom shell", `shell: [env, FRAGMENT=ial, /bin/sh, -eu], sh>: 'printf "part%s" "$FRAGMENT"; sleep 15 & wait'`},
		{"ruby", `_type: rb, script: 'STDOUT.syswrite("part" + "ial"); sleep 15'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := directorySettings(t)
			settings.TaskLog = t.TempDir()
			withStore(t, settings, func(f fixture) {
				f.push(t, "demo", "one", "+work: {"+tc.task+", _retry: 2}\n+after: {echo>: wrong}\n")
				a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
				awaitState(t, func() bool {
					files := f.logs(t, "1", "")
					return len(files) == 1 && strings.HasSuffix(f.logText(t, "1", files[0], true), "partial")
				})
				f.kill(t, a.ID)
				f.finished(t, a, false)
				files := f.logs(t, "1", "")
				row := f.taskRows(t, a.ID)[1]
				if row.State != "canceled" || row.Error.Get("code") != "OUTCOME_UNKNOWN" || len(files) != 1 || !strings.Contains(f.logText(t, "1", files[0], false), "partial") {
					t.Fatalf("lost bytes, reran work or changed cancellation: %+v %+v", files, row)
				}
			})
		})
	}
}

func TestTaskLogPathIsolation(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(settings.DatabaseDir, link); err != nil {
		t.Fatal(err)
	}
	settings.TaskLog = filepath.Join(link, "logs")
	refuseStore(t, settings, "separate")
	settings.TaskLog = t.TempDir()
	task := "+" + strings.Repeat("a", 238)
	long := "+job" + task
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", task+": {echo>: readable}\n")
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
		files := f.logs(t, "1", long)
		if len(files) != 1 || files[0].TaskName != long || !strings.HasSuffix(f.logText(t, "1", files[0], false), "\nreadable") {
			t.Fatalf("lost full task name: %+v", files)
		}
		file := filepath.Join(settings.TaskLog, f.s.attempts[0].logDir(), files[0].FileName)
		if info, err := os.Stat(file); err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatalf("expected private log file: %v %v", info, err)
		}
		outside := filepath.Join(t.TempDir(), "external")
		if err := os.Rename(file, outside); err != nil {
			t.Fatal(err)
		}
		for _, link := range []func(string, string) error{os.Symlink, os.Link} {
			if err := link(outside, file); err != nil {
				t.Fatal(err)
			}
			if got := f.logs(t, "1", ""); len(got) != 0 {
				t.Fatalf("listed linked files: %+v", got)
			}
			decode[apiError](t, f.request("logs/1/files/"+url.PathEscape(files[0].FileName), nil), 404)
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestTaskLogFailureDoesNotRepeatEffects(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.TaskLog = t.TempDir()
	trace := filepath.Join(t.TempDir(), "trace")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", fmt.Sprintf("+write:\n  sh>: printf X >> %q; echo output\n  _retry: 2\n", trace))
		if err := f.s.logRoot.Close(); err != nil { // sink unavailable after startup
			t.Fatal(err)
		}
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
	})
	checkEffects(t, trace, "X")
}

func TestClosedLogDoesNotReleaseWorkAfterUnknownExit(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.TaskLog, settings.MaxTaskThreads = t.TempDir(), 1
	trace := filepath.Join(t.TempDir(), "trace")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", fmt.Sprintf(`_parallel: true
+first: {sh>: 'printf A >> "%s"; echo started; kill -TERM $$$$'}
+queued: {sh>: 'printf B >> "%s"'}
`, trace, trace))
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, false)
		files := f.logs(t, "1", "")
		rows := f.taskRows(t, a.ID)
		if rows[1].Error.Get("code") != "OUTCOME_UNKNOWN" || rows[2].State != "canceled" ||
			len(files) != 1 || !strings.Contains(f.logText(t, "1", files[0], false), "\nstarted\n") {
			t.Fatalf("wrong handoff after unknown exit: %+v %+v", files, rows)
		}
	})
	checkEffects(t, trace, "A")
}

func TestTaskLogReaderGrowingMember(t *testing.T) {
	var data, out bytes.Buffer
	z := gzip.NewWriter(&data)
	var pos logPosition
	long := strings.Repeat("x", 9000)
	for _, tc := range []struct{ add, want string }{
		{"hello\n[DE", "hello\n"},
		{"BUG] hidden\ncontinued\n[INFO] visible\n" + long, "hello\n[INFO] visible\n" + long},
		{"tail", "hello\n[INFO] visible\n" + long + "tail\n"},
	} {
		io.WriteString(z, tc.add)
		if tc.add == "tail" {
			z.Close()
		} else {
			z.Flush()
		}
		if err := pos.show(bytes.NewReader(data.Bytes()), &out, false); err != nil || out.String() != tc.want {
			t.Fatalf("wrong incremental output: got %d bytes, want %d (%v)", out.Len(), len(tc.want), err)
		}
	}
	var verbose logPosition
	out.Reset()
	if err := verbose.show(&data, &out, true); err != nil || !strings.Contains(out.String(), "[DEBUG] hidden\ncontinued\n") {
		t.Fatalf("verbose lost continuation: %v", err)
	}
}

func TestTaskLogReaderDoesNotFollowDirectURL(t *testing.T) {
	const task = "+job+a[0]%2F"
	const file = task + "@1234567800000000.agent.log.gz"
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	io.WriteString(z, "proxied")
	z.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/logs/1/files":
			q := r.URL.Query()
			if q.Get("task") != task || q.Get("direct_download") != "false" {
				t.Errorf("wrong query %q", r.URL.RawQuery)
			}
			fmt.Fprintf(w, `{"files":[{"fileName":%q,"fileSize":%d,"taskName":%q,"fileTime":"2016-01-01T00:00:00Z","agentId":"agent","direct":{"url":"http://%s/direct"}}]}`, file, data.Len(), task, r.Host)
		case "/api/logs/1/files/" + file:
			w.Write(data.Bytes())
		default:
			t.Errorf("unexpected request to %q", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	var out bytes.Buffer
	if err := (Command{}).logs(client{base: srv.URL}, []string{"1", task}, true, &out); err != nil || out.String() != "proxied\n" {
		t.Fatalf("expected server download, got %q (%v)", out.String(), err)
	}
}
