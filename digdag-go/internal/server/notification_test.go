package server

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

func mailAlerts(sink *mailSink) map[string]string {
	return map[string]string{
		"notification.type": "mail", "notification.mail.host": "127.0.0.1", "notification.mail.port": sink.port,
		"notification.mail.from": "digdag@foo.bar", "notification.mail.to": "alert@foo.bar", "notification.mail.tls": "false",
		"notification.retries": "1", "notification.min_retry_wait": "0",
	}
}

func alertBody(t *testing.T, msg delivery, subject, typ string) string {
	t.Helper()
	m, err := mail.ReadMessage(bufio.NewReader(bytes.NewReader(msg.data)))
	if err != nil || m.Header.Get("Subject") != subject || m.Header.Get("Bcc") != "" ||
		m.Header.Get("Sender") != m.Header.Get("From") || !strings.HasPrefix(m.Header.Get("Content-Type"), typ+";") {
		t.Fatalf("wrong notification headers: %v", err)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(m.Body))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestNotificationMailAlerts(t *testing.T) {
	t.Parallel()
	sink := receiveMail(t, nil, false, 450, 250)
	pass := rand.Text()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	settings.Timeouts = mailAlerts(sink)
	settings.Timeouts["notification.mail.username"] = "mail-user"
	settings.Timeouts["notification.mail.password"] = pass
	settings.Mail = map[string]string{"host": "127.0.0.1", "port": sink.port, "username": "unrelated", "password": rand.Text()}
	withStore(t, settings, func(f fixture) {
		f.push(t, "notification", "4711", "sla: {duration: '00:00', fail: true}\n+work: {echo>: ok}\n")
		a := decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
		f.finished(t, a, false)
		var bodies []string
		for range 3 {
			msg := sink.next(t, "mail-user", pass)
			if msg.from != "<digdag@foo.bar>" || !slices.Equal(msg.to, []string{"<alert@foo.bar>"}) {
				t.Fatal("wrong alert envelope")
			}
			bodies = append(bodies, alertBody(t, msg, "Digdag Notification", "text/plain"))
		}
		if bodies[0] != bodies[1] || !strings.HasPrefix(bodies[0], "Digdag Notification\r\n\r\nMessage: SLA violation\r\nDate: ") ||
			!strings.Contains(bodies[0], "Task Name: +job^sla^alert\r\n") || !strings.Contains(bodies[2], "Message: Workflow session attempt failed\r\n") ||
			!strings.HasSuffix(bodies[2], "Project Name: notification\r\nProject Id: 1\r\nWorkflow Name: job\r\nRevision: 4711\r\nAttempt Id: 1\r\nSession Id: 1\r\nTask Name: +job^failure-alert\r\nTime Zone: UTC\r\nSession Uuid: "+a.SessionUUID+"\r\nSession Time: "+a.SessionTime+"\r\n") {
			t.Fatalf("incorrect alert identity or retry: %q", bodies)
		}
		f.push(t, "notification", "4712", "+work: {echo>: ok}\n")
		f.finished(t, decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"2","sessionTime":"2016-01-02T00:00:00Z","params":{}}`)), 200), true)
	})
	data, err := os.ReadFile(filepath.Join(settings.DatabaseDir, logName))
	if err != nil || bytes.Contains(data, []byte(pass)) || sink.count.Load() != 3 {
		t.Fatal("notification credential persisted or a success sent an alert")
	}
}

func TestNotificationMailTemplate(t *testing.T) {
	t.Parallel()
	sink := receiveMail(t, nil, false)
	settings := directorySettings(t)
	path := filepath.Join(t.TempDir(), "body.txt")
	if err := os.WriteFile(path, []byte(`<p>${message.toUpperCase()}|${task_name}|${workflow_definition_id}|${typeof params}|${typeof config}|${typeof notification}</p>`), 0600); err != nil {
		t.Fatal(err)
	}
	settings.Timeouts = mailAlerts(sink)
	settings.Timeouts["notification.mail.body_template_file"] = path
	settings.Timeouts["notification.mail.subject"] = "literal ${message}"
	settings.Timeouts["notification.mail.html"] = "true"
	settings.Timeouts["notification.mail.to"] = ""
	settings.Timeouts["notification.mail.cc"] = "copy@foo.bar"
	settings.Timeouts["notification.mail.bcc"] = "blind@foo.bar"
	settings.Timeouts["notification.shell.command"] = "exit 1"
	withStore(t, settings, func(f fixture) {
		if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		f.push(t, "demo", "one", "_parallel: true\n+one: {notify>: first}\n+two: {notify>: second}\n")
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"notification":{"mail":{"to":"bad@foo.bar"}},"message":"bad"}}`)), 200)
		f.finished(t, a, true)
	})
	const suffix = "|1|undefined|undefined|undefined</p>\r\n"
	want := map[string]bool{"<p>FIRST|+job+one" + suffix: true, "<p>SECOND|+job+two" + suffix: true}
	for range 2 {
		msg := sink.next(t, "", "")
		if !slices.Equal(msg.to, []string{"<copy@foo.bar>", "<blind@foo.bar>"}) || bytes.Contains(msg.data, []byte("blind@foo.bar")) {
			t.Fatal("workflow changed the recipients or exposed Bcc")
		}
		body := alertBody(t, msg, "literal ${message}", "text/html")
		if !want[body] {
			t.Fatalf("incorrect scope or shared body: %q", body)
		}
		delete(want, body)
	}
}

func TestNotificationShellRetryBudget(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "events")
	settings := directorySettings(t)
	settings.Timeouts = map[string]string{"notification.type": "shell", "notification.retries": "1", "notification.min_retry_wait": "0",
		"notification.shell.command": fmt.Sprintf("cat >> %q; echo PRIVATE_COMMAND >&2; exit 7", path)}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+send: {notify>: hello, _retry: 2}\n+after: {echo>: wrong}\n")
		a := decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
		f.finished(t, a, false)
		rows := f.taskRows(t, a.ID)
		if len(rows) != 4 || rows[1].State != "error" || rows[1].StateParams.Count != 0 || rows[2].State != "blocked" || rows[3].State != "error" ||
			strings.Contains(f.request("attempts/1/tasks", nil).Body.String(), "PRIVATE_COMMAND") {
			t.Fatalf("shell failure bypassed the notification budget: %+v", rows)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		d := json.NewDecoder(bytes.NewReader(data))
		for _, task := range []string{"+job+send", "+job+send", "+job^failure-alert", "+job^failure-alert"} {
			var event map[string]any
			if d.Decode(&event) != nil || event["task_name"] != task || event["session_uuid"] != a.SessionUUID || event["revision"] != "one" {
				t.Fatalf("wrong shell notification for %s: %v", task, event)
			}
		}
		if d.Decode(new(any)) != io.EOF {
			t.Fatal("operator retry repeated a notification")
		}
	})
}

func TestNotificationUnknownOutcome(t *testing.T) {
	for _, mode := range []string{"lost-reply", "timeout", "signal", "kill"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			settings := directorySettings(t)
			path := filepath.Join(t.TempDir(), "effects")
			var sink *mailSink
			if mode == "lost-reply" {
				sink = receiveMail(t, nil, false, 0)
				settings.Timeouts = mailAlerts(sink)
			} else {
				settings.Timeouts = map[string]string{"notification.type": "shell", "notification.retries": "2", "notification.min_retry_wait": "0"}
				end := "sleep 15 & wait"
				if mode == "timeout" {
					settings.Timeouts["notification.shell.timeout"] = "500"
				} else if mode == "signal" {
					end = "kill -TERM $$"
				}
				settings.Timeouts["notification.shell.command"] = fmt.Sprintf("printf X >> %q; %s", path, end)
			}
			var a attemptInfo
			var rows []run.TaskState
			check := func(f fixture, state string) {
				f.finished(t, a, false)
				rows = f.taskRows(t, a.ID)
				if len(rows) != 3 || rows[1].State != state || rows[1].Error.Get("code") != "OUTCOME_UNKNOWN" || rows[2].State != "blocked" {
					t.Fatalf("unresolved notification: %+v", rows)
				}
				decode[apiError](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"again","resume":{"mode":"failed","attemptId":"1"}}`)), 400)
				if sink == nil {
					checkEffects(t, path, "X")
				} else if sink.count.Load() != 1 {
					t.Fatal("unacknowledged DATA was repeated")
				}
			}
			state := "error"
			withStore(t, settings, func(f fixture) {
				f.push(t, "demo", "one", "_retry: 1\n+send: {notify>: report, _retry: 1, _error: {echo>: wrong}}\n+after: {echo>: wrong}\n")
				a = decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
				if mode == "kill" {
					awaitState(t, func() bool { b, _ := os.ReadFile(path); return string(b) == "X" })
					f.kill(t, a.ID)
					state = "canceled"
				}
				check(f, state)
			})
			cut, _ := forkTask(t, settings, rows, "+job+send", "running")
			withStore(t, cut, func(f fixture) { check(f, "error") })
			withStore(t, settings, func(f fixture) { check(f, state) })
		})
	}
}

func TestNotificationTimeoutContext(t *testing.T) {
	for _, mode := range []string{"shell", "default", "literal"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			settings := directorySettings(t)
			path := filepath.Join(t.TempDir(), "payload")
			var sink *mailSink
			if mode == "shell" {
				settings.Timeouts = map[string]string{"notification.type": "shell", "notification.shell.command": fmt.Sprintf("cat >> %q", path)}
			} else {
				sink = receiveMail(t, nil, false)
				settings.Timeouts = mailAlerts(sink)
				if mode == "literal" {
					if err := os.WriteFile(path, []byte("static"), 0600); err != nil {
						t.Fatal(err)
					}
					settings.Timeouts["notification.mail.body_template_file"] = path
				}
			}
			settings.Timeouts["executor.attempt_ttl"] = "0s"
			withStore(t, settings, func(f fixture) {
				f.push(t, "demo", "one", "+work: {wait>: 15s}\n")
				a := decode[attemptInfo](t, f.request("attempts", []byte(historicalStart)), 200)
				f.awaitTask(t, a.ID, "+job+work", "retry_waiting")
				f.s.reap(a.CreatedAt.Add(time.Second))
				f.finished(t, a, false)
			})
			withStore(t, settings, func(f fixture) {
				if f.attempts(t)[0].Status != "killed" {
					t.Fatal("notification changed timeout result")
				}
			})
			switch mode {
			case "shell":
				data, err := os.ReadFile(path)
				var event map[string]any
				if err != nil || json.Unmarshal(data, &event) != nil || event["message"] != "Workflow execution timeout" || event["attempt_id"] != 1.0 {
					t.Fatalf("missing or repeated timeout: %v (%v)", event, err)
				}
				for _, k := range []string{"task_name", "timezone", "session_uuid", "session_time"} {
					if v, ok := event[k]; !ok || v != nil {
						t.Fatalf("expected null %s, got %v", k, event)
					}
				}
			case "default":
				if sink.count.Load() != 0 {
					t.Fatal("default template should fail without a task timezone")
				}
			case "literal":
				if sink.count.Load() != 1 || alertBody(t, sink.next(t, "", ""), "Digdag Notification", "text/plain") != "static\r\n" {
					t.Fatal("missing or repeated literal timeout message")
				}
			}
		})
	}
}
