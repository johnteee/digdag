package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

const (
	defaultAttemptTTL   = 7 * 24 * time.Hour
	defaultTaskTTL      = 24 * time.Hour
	defaultReapInterval = 5 * time.Second
)

type timeoutPolicy struct {
	attempt, task, interval time.Duration
	notify                  *notifier
}

type notifier struct {
	retries          int
	minWait, maxWait time.Duration
	http             httpNotifier
	mail             *mailNotifier
	command          string
	timeout          time.Duration
}

type httpNotifier struct {
	url, method string
	headers     http.Header
}

func parseTimeouts(props map[string]string, extended bool, allowed config.Endpoints) (timeoutPolicy, error) {
	p, err := timeoutSettings(props, extended, allowed)
	if err == nil && p.notify != nil && p.notify.mail != nil {
		if path, ok := props["notification.mail.body_template_file"]; ok {
			err = p.notify.mail.loadTemplate(path)
		}
	}
	return p, err
}

// Validate sender settings without opening or evaluating the mail template.
func timeoutSettings(props map[string]string, extended bool, allowed config.Endpoints) (timeoutPolicy, error) {
	p := timeoutPolicy{attempt: defaultAttemptTTL, task: defaultTaskTTL, interval: defaultReapInterval}
	kind := props["notification.type"]
	n := notifier{retries: 10, minWait: time.Second, maxWait: 30 * time.Second, timeout: 30 * time.Second}
	n.http.method = http.MethodPost
	var mail map[string]string
	for key, value := range props {
		if strings.HasPrefix(key, "notification.") {
			p.notify = &n
		}
		switch key {
		case "executor.attempt_ttl", "executor.task_ttl", "executor.ttl_reaping_interval":
			d, err := schedule.ParseDuration(key, value)
			if err != nil {
				return p, err
			}
			switch key {
			case "executor.attempt_ttl":
				p.attempt = d
			case "executor.task_ttl":
				p.task = d
			default:
				if d == 0 {
					return p, errors.New("executor.ttl_reaping_interval must be positive")
				}
				p.interval = d
			}
		case "notification.type":
			continue
		case "notification.retries", "notification.min_retry_wait", "notification.max_retry_wait":
			v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
			if err != nil || v < 0 {
				return p, fmt.Errorf("%s expects a nonnegative integer", key)
			}
			switch key {
			case "notification.retries":
				n.retries = int(v)
			case "notification.min_retry_wait":
				n.minWait = time.Duration(v) * time.Millisecond
			default:
				n.maxWait = time.Duration(v) * time.Millisecond
			}
		case "notification.shell.command":
			if kind == "shell" {
				n.command = value
			}
		case "notification.shell.timeout":
			if kind == "shell" {
				v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
				if err != nil || v <= 0 {
					return p, errors.New("notification.shell.timeout expects positive milliseconds")
				}
				n.timeout = time.Duration(v) * time.Millisecond
			}
		default:
			// A shared properties file may configure several senders. Only
			// the selected one can open files, connect or launch commands.
			if name, ok := strings.CutPrefix(key, "notification.mail."); ok && mailNotificationKey(name) {
				if kind != "mail" {
					continue
				}
				if strings.ContainsAny(value, "\r\n\x00") {
					return p, fmt.Errorf("invalid %s setting", key)
				}
				if mail == nil {
					mail = make(map[string]string)
				}
				mail[name] = value
				continue
			}
			if key != "notification.http.url" && key != "notification.http.method" && !strings.HasPrefix(key, "notification.http.headers.") {
				return p, fmt.Errorf("unsupported property %q", key)
			}
			// Keep field diagnostics for standalone HTTP options. They
			// still require an explicit sender type below.
			if kind == "" || kind == "http" {
				if err := n.http.set(key, value); err != nil {
					return p, err
				}
			}
		}
	}
	if p.notify == nil {
		return p, nil
	}
	switch kind {
	case "http":
		if n.http.url == "" {
			return p, errors.New("HTTP notifications require notification.http.url")
		}
	case "mail":
		m, err := newMailNotifier(mail, extended, allowed)
		if err != nil {
			return p, err
		}
		n.mail = m
	case "shell":
		if strings.TrimSpace(n.command) == "" || strings.ContainsRune(n.command, 0) {
			return p, errors.New("notification.shell.command must be a nonempty command without NUL")
		}
	default:
		return p, errors.New("notification.type must be http, mail or shell")
	}
	return p, nil
}

func (h *httpNotifier) set(key, value string) error {
	switch key {
	case "notification.http.url":
		u, err := url.Parse(value)
		if err != nil || u.Scheme != "http" || !loopback(u.Hostname()) || u.User != nil || u.Fragment != "" {
			return errors.New("notification.http.url requires HTTP on a numeric loopback address")
		}
		h.url = value
	case "notification.http.method":
		if value != http.MethodPost && value != http.MethodPut {
			return errors.New("notification.http.method must be POST or PUT")
		}
		h.method = value
	default:
		name := strings.TrimPrefix(key, "notification.http.headers.")
		if name == "" || strings.ContainsAny(name, " \t\r\n:") || strings.ContainsAny(value, "\r\n") {
			return errors.New("invalid notification.http.headers entry")
		}
		if h.headers == nil {
			h.headers = make(http.Header)
		}
		h.headers.Set(name, value)
	}
	return nil
}

// Timeout notifications are best effort, not part of the cancel transaction.
// Don't block subsequent deadlines, and don't send again on journal replay.
func (s *server) notifyTimeout(a *attempt, message string) {
	id := a.info.ID
	fmt.Fprintf(os.Stderr, "attempt %s: %s\n", id, message)
	n := s.timeouts.notify
	if n == nil {
		return
	}
	event := a.notification("", message)
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		if err := n.send(s.ctx, event); err != nil {
			fmt.Fprintf(os.Stderr, "attempt %s: timeout notification delivery failed\n", id)
		}
	}()
}

type notification struct {
	fields *config.Object
	zone   *time.Location // nil for the timeout hook, which has no task context
	owner  *run.Attempt   // only server tasks have a cancellation fence
}

func (a *attempt) notification(task, message string) notification {
	// Read only immutable identity fields: a kill can set CancelRequested.
	// This object is both the wire payload and the entire mail template scope.
	i := &a.info
	body := &config.Object{}
	body.Set("timestamp", now().Format(time.RFC3339))
	body.Set("message", message)
	body.Set("site_id", 0)
	body.Set("project_id", i.Project.ID.number())
	body.Set("project_name", i.Project.Name)
	body.Set("workflow_name", i.Workflow.Name)
	body.Set("revision", a.def.Revision)
	body.Set("attempt_id", i.ID.number())
	body.Set("session_id", i.SessionID.number())
	event := notification{fields: body}
	if task != "" {
		event.zone, event.owner = a.def.flow.Location, a.tasks
		body.Set("task_name", task)
		body.Set("timezone", event.zone.String())
		body.Set("session_uuid", i.SessionUUID)
		body.Set("session_time", i.SessionTime)
	} else {
		for _, key := range []string{"task_name", "timezone", "session_uuid", "session_time"} {
			body.Set(key, nil)
		}
	}
	body.Set("workflow_definition_id", i.Workflow.ID.number())
	return event
}

var errNotification = errors.New("Sending notification failed (notification)")

func (n *notifier) send(ctx context.Context, event notification) error {
	if n.mail != nil {
		msg := n.mail.message // immutable headers, private body for each event
		body, err := n.mail.render(ctx, event)
		if err != nil {
			return errNotification
		}
		msg.body = body
		return n.retry(ctx, func() error { return n.mail.smtp.send(ctx, &msg, nil) })
	}
	payload, err := json.Marshal(event.fields)
	if err != nil {
		return errNotification
	}
	if n.command != "" {
		return n.retry(ctx, func() error { return event.owner.NotifyShell(ctx, n.command, payload, n.timeout) })
	}
	return n.retry(ctx, func() error { return n.http.send(ctx, payload, event.zone != nil) })
}

func (n *notifier) retry(ctx context.Context, deliver func() error) error {
	delay := min(n.minWait, n.maxWait)
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := deliver()
		if err == nil {
			return nil
		}
		// Never publish command text or receiver diagnostics, or repeat a
		// possibly completed effect (including via _error or a group retry).
		if errors.Is(err, run.ErrUnknown) {
			return fmt.Errorf("notification: %w", run.ErrUnknown)
		}
		if i == n.retries || ctx.Err() != nil {
			return errNotification
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
			delay = min(3*delay, n.maxWait)
		}
	}
}

func (h *httpNotifier) send(ctx context.Context, payload []byte, task bool) error {
	req, err := http.NewRequestWithContext(ctx, h.method, h.url, bytes.NewReader(payload))
	if err != nil {
		return errNotification
	}
	maps.Copy(req.Header, h.headers)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := localHTTP.Do(req); err == nil {
		resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			return nil
		}
	} else if task {
		// A receiver could have applied the request and lost the reply.
		// Unlike the best-effort TTL hook, don't turn that into a retry.
		var op *net.OpError
		if !errors.As(err, &op) || op.Op != "dial" {
			return run.ErrUnknown
		}
	}
	return errNotification
}
