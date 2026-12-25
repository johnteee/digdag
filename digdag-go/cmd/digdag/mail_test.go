package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestMailSettingsAndPreview(t *testing.T) {
	t.Chdir(project(t))
	cfg := filepath.Join(t.TempDir(), "private.properties")
	const private = "config.mail.from=sender@fixture.invalid\nconfig.mail.username=PRIVATE_USER\nconfig.mail.password=PRIVATE_SYSTEM\nsecrets.mail.password=PRIVATE_LOCAL\n"
	write(t, cfg, private)
	write(t, "job.dig", "+op: {mail>: absent.txt, to: reader@fixture.invalid, subject: report}\n")
	for _, args := range [][]string{{"check", "job", "-c", cfg}, {"run", "job", "-c", cfg, "-dE", "-o", "preview"}} {
		if out := localOutput(t, args...); strings.Contains(out, "PRIVATE_") || strings.Contains(out, "sender@fixture.invalid") {
			t.Fatal("SMTP worker settings reached parameters")
		}
	}
	if err := execute([]string{"server", "--memory", "-c", cfg}); err == nil || !strings.Contains(err.Error(), "project secrets") {
		t.Fatal("server accepted local SMTP credentials")
	}
	write(t, "absent.txt", "${config.mail.password}")
	out, err := captureLocal(t, "run", "job", "-c", cfg, "-E")
	if err == nil || !strings.Contains(err.Error(), "config is not defined") || strings.Contains(out+err.Error(), "PRIVATE_") {
		t.Fatal("mail template could access system configuration or leaked a credential")
	}
	write(t, "absent.txt", "hello")
	for _, tc := range []struct{ prop, want string }{
		{"secrets.mail.host=example.invalid\nparams.mail.port=25", "numeric loopback"},
		{"params.mail.host=localhost\nparams.mail.port=25", "numeric loopback"},
		{"params.mail.host=::1%lo0\nparams.mail.port=25", "numeric loopback"},
		{"secrets.mail.host=127.0.0.1\nsecrets.mail.port=25", "integer port"},
		{"config.mail.host=127.0.0.1\nconfig.mail.port=65536", "SMTP port"},
		{"config.mail.host=127.0.0.1\nconfig.mail.port=25\nparams.mail.host=127.0.0.1", "integer port"},
		{"config.mail.host=127.0.0.1\nconfig.mail.port=25\nconfig.mail.tls=PRIVATE_VALUE", "tls"},
		{"secrets.mail.debug=true", "unsupported property"},
		{"config.mail.other=PRIVATE_VALUE", "unsupported property"},
		{"params.mail.password=PRIVATE_VALUE", "requires a secret"},
		{"notification.type=mail", "notification.mail.from"},
	} {
		write(t, cfg, private+tc.prop+"\n")
		out, err := captureLocal(t, "run", "job", "-c", cfg, "-E", "-o", t.TempDir())
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(out+err.Error(), "PRIVATE_") {
			t.Fatalf("expected a redacted %q diagnostic", tc.want)
		}
	}
}

func TestMailUnsafeInputs(t *testing.T) {
	t.Chdir(project(t))
	outside := filepath.Join(t.TempDir(), "private.txt")
	write(t, outside, "outside")
	if err := os.Symlink(outside, "linked"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo("fifo", 0600); err != nil {
		t.Fatal(err)
	}
	const defaults = "_export: {mail: {from: sender@fixture.invalid, to: reader@fixture.invalid, subject: report}}\n"
	for _, tc := range []struct{ task, want string }{
		{"mail>: ../outside", "inside the project"},
		{"mail>: linked", "in project"},
		{"mail>: fifo", "regular body"},
		{"mail>: {data: hi}, attach_files: [{path: linked}]", "in project"},
		{"mail>: {data: hi}, attach_files: [{path: ../outside}]", "inside the project"},
		{"mail>: {data: hi}, attach_files: [{path: ., filename: folder}]", "regular attachment"},
		{"mail>: {data: hi}, attach_files: [{path: a, filename: ../private}]", "filename"},
		{`mail>: {data: hi}, attach_files: [{path: a, content_type: "text/plain\r\nBcc: a@b"}]`, "content_type"},
		{`mail>: {data: hi}, subject: "report\r\nBcc: a@b"`, "subject"},
		{`mail>: {data: hi}, to: "reader@fixture.invalid\nBcc: a@b"`, "to:"},
		{"mail>: {data: hi}, from: incomplete", "from:"},
		{"mail>: {data: hi}, to: []", "recipient"},
		{"mail>: {data: hi}, cc: copy@fixture.invalid", "cc expects an array"},
		{"mail>: {data: hi}, bcc: blind@fixture.invalid", "bcc expects an array"},
		{"mail>: {data: hi}, html: maybe", "html"},
		{"mail>: {data: hi}, password: insecure", "requires a secret"},
		{"mail>: {data: hi}, mail: {password: insecure}", "requires a secret"},
		{"mail>: {data: '${secret:mail.password}'}", "unsupported secret"},
	} {
		write(t, "job.dig", defaults+"+op: {"+tc.task+"}\n")
		invoke(t, tc.want, "job", "-o", t.TempDir())
	}
	write(t, "job.dig", "+before: {sh>: touch unexpected}\n+op: {mail>: [body.txt]}\n")
	invoke(t, "mail>", "job")
	expectMissing(t, "unexpected")
}
