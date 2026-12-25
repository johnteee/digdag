package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNotificationShellLocal(t *testing.T) {
	pythonProject(t)
	if err := os.Mkdir("project", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "project/env_check.py", "import os\ndef check():\n    assert 'DIGDAG_CONFIG' not in os.environ\n")
	write(t, "project/env_check.rb", "class EnvCheck\n  def self.check\n    raise if ENV.key?('DIGDAG_CONFIG')\n  end\nend\n")
	write(t, "project/job.dig", `timezone: Asia/Taipei
+before: {sh>: 'test -z "$DIGDAG_CONFIG"'}
+python: {py>: env_check.check, python: python3}
+ruby: {rb>: EnvCheck.check, require: env_check}
+send:
  notify>: '$(touch injected) ${task_name} ${session_time}'
`)
	t.Setenv("DIGDAG_CONFIG", "notification.shell.command=touch inherited\nnotification.mail.password=PRIVATE_VALUE\n")
	write(t, "private.properties", `notification.type=shell
notification.retries=0
notification.shell.command=test -z "$DIGDAG_CONFIG" && cat > message && printf X >> sends && echo PRIVATE_STDOUT && echo PRIVATE_STDERR >&2
`)
	args := []string{"--project", "project", "-c", "private.properties", "-p", "notification.shell.command=touch injected"}
	localOutput(t, append([]string{"check"}, args...)...)
	run := append([]string{"run", "job", "--session", "2016-01-02 03:04:05", "-E"}, args...)
	localOutput(t, append(run, "-d", "-o", "preview")...)
	expectMissing(t, "sends")
	for _, flags := range [][]string{nil, nil, {"--rerun"}} {
		if out := localOutput(t, append(run, flags...)...); strings.Contains(out, "PRIVATE_") {
			t.Fatal("private settings or notification stdout reached the CLI")
		}
	}
	expectFile(t, "sends", "XX")
	expectMissing(t, "injected")
	expectMissing(t, "inherited")
	data, err := os.ReadFile("message")
	var event map[string]any
	if err != nil || json.Unmarshal(data, &event) != nil || len(event) != 14 || event["project_name"] != "default" ||
		event["task_name"] != "+job+send" || event["message"] != "$(touch injected) +job+send 2016-01-02T03:04:05+08:00" ||
		event["session_time"] != "2016-01-02T03:04:05+08:00" || event["timezone"] != "Asia/Taipei" || event["attempt_id"] != 1.0 || event["session_uuid"] == nil {
		t.Fatalf("wrong local notification: %v (%v)", event, err)
	}
}

func TestNotificationSettingsBeforeEffects(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+before: {sh>: touch wrong}\n+send: {notify>: hello}\n")
	cfg := filepath.Join(t.TempDir(), "private.properties")
	const base = `notification.type=mail
notification.mail.from=digdag@foo.bar
notification.mail.to=alert@foo.bar
notification.mail.host=127.0.0.1
notification.mail.port=1025
notification.mail.password=PRIVATE_VALUE
`
	write(t, "secret.txt", "${config.mail.password}")
	write(t, "syntax.txt", "${({a:1}).a}")
	for _, tc := range []struct{ extra, want string }{
		{"notification.mail.host=PRIVATE_VALUE.invalid", "numeric loopback"},
		{"notification.mail.port=65536", "port"},
		{"notification.mail.to=reader@foo.bar, other@foo.bar", "single mail address"},
		{"notification.mail.to=", "at least one recipient"},
		{`notification.mail.subject=PRIVATE_VALUE\r\nBcc: other@foo.bar`, "notification.mail.subject"},
		{"notification.mail.tls=PRIVATE_VALUE", "tls"},
		{"notification.mail.body_template_file=PRIVATE_MISSING", "body_template_file"},
		{"notification.mail.body_template_file=secret.txt", "template evaluation"},
		{"notification.mail.body_template_file=syntax.txt\neval.extended-syntax=false", "template evaluation"},
		{"notification.type=shell\nnotification.shell.command=PRIVATE_VALUE\\u0000", "notification.shell.command"},
	} {
		write(t, cfg, base+tc.extra+"\n")
		out, err := captureLocal(t, "run", "job", "-c", cfg, "-o", "rejected")
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(out+err.Error(), "PRIVATE_") {
			t.Fatalf("expected a redacted %q diagnostic", tc.want)
		}
		expectMissing(t, "wrong")
		expectMissing(t, "rejected")
	}
}
