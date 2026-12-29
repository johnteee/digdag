package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

const defaultNotificationBody = `Digdag Notification

Message: ${message}
Date: ${timestamp}

Site Id: ${site_id}
Project Name: ${project_name}
Project Id: ${project_id}
Workflow Name: ${workflow_name}
Revision: ${revision}
Attempt Id: ${attempt_id}
Session Id: ${session_id}
Task Name: ${task_name}
Time Zone: ${timezone}
Session Uuid: ${session_uuid}
Session Time: ${session_time}`

type mailNotifier struct {
	smtp     smtpOptions
	message  mailMessage
	template string
	extended bool
}

func mailNotificationKey(name string) bool {
	switch name {
	case "from", "to", "cc", "bcc", "subject", "html", "body_template_file", "debug":
		return true
	}
	return config.MailSecret(name)
}

// Unlike mail>, this sender never consults project credentials, task fields,
// config.mail.* or a task workspace. A message cannot choose its destination.
func newMailNotifier(values map[string]string, extended bool, allowed config.Endpoints) (*mailNotifier, error) {
	for _, key := range []string{"from", "to", "host", "port"} {
		if _, ok := values[key]; !ok {
			return nil, fmt.Errorf("notification.mail.%s is required", key)
		}
	}
	smtp, err := parseSMTP(values, allowed)
	if err != nil {
		return nil, fmt.Errorf("notification.mail: %w", err)
	}
	m := &mailNotifier{smtp: smtp, template: defaultNotificationBody, extended: extended}
	headers := &config.Object{}
	headers.Set("from", values["from"])
	subject, ok := values["subject"]
	if !ok {
		subject = "Digdag Notification"
	}
	headers.Set("subject", subject)
	if html, ok := values["html"]; ok {
		headers.Set("html", html)
	}
	// A properties value is a single mailbox, not a comma-separated list.
	for _, key := range []string{"to", "cc", "bcc"} {
		var list []any
		if addr := strings.TrimSpace(values[key]); addr != "" {
			list = []any{addr}
		}
		headers.Set(key, list)
	}
	if err := m.message.prepareHeaders(headers, nil); err != nil {
		return nil, fmt.Errorf("notification.mail: %w", err)
	}
	return m, nil
}

func (m *mailNotifier) loadTemplate(path string) error {
	const invalid = "notification.mail.body_template_file requires a readable regular UTF-8 file"
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New(invalid)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New(invalid)
	}
	data, err := io.ReadAll(f)
	if err != nil || !utf8.Valid(data) {
		return errors.New(invalid)
	}
	m.template = string(data)
	// MailNotificationSender.selfCheck renders once at startup without
	// connecting. Use the same notification fields as a real task.
	sample := attempt{def: &definition{Revision: "revision"}}
	sample.def.flow.Location = time.UTC
	sample.info.Project, sample.info.Workflow = ref{"2", "project"}, ref{"5", "workflow"}
	sample.info.ID, sample.info.SessionID = "3", "4"
	sample.info.SessionUUID, sample.info.SessionTime = uuid(), now().Format(stamp)
	event := sample.notification("task", "message")
	event.fields.Set("site_id", 1)
	event.fields.Set("timezone", "Z")
	if _, err := m.render(context.Background(), event); err != nil {
		return errors.New("notification.mail.body_template_file failed template evaluation")
	}
	return nil
}

func (m *mailNotifier) render(ctx context.Context, event notification) (string, error) {
	return run.RenderTemplate(ctx, event.zone, "body", m.template, event.fields, m.extended)
}
