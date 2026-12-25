package server

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

type delivery struct {
	auth, from string
	to         []string
	data       []byte
	secure     bool
}

// A loopback-only receiver. Record DATA before sending its final reply, so
// losing the reply and losing the message are distinguishable in tests.
type mailSink struct {
	port     string
	messages chan delivery
	count    atomic.Int32
}

func receiveMail(t *testing.T, secure *tls.Config, implicit bool, replies ...int) *mailSink {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &mailSink{port: strconv.Itoa(l.Addr().(*net.TCPAddr).Port), messages: make(chan delivery, 16)}
	done := make(chan struct{})
	t.Cleanup(func() { l.Close(); <-done })
	go func() {
		defer close(done)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			index := int(s.count.Add(1)) - 1
			reply := 250
			if index < len(replies) {
				reply = replies[index]
			}
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			if implicit {
				conn = tls.Server(conn, secure)
			}
			s.receive(conn, secure, implicit, reply)
			conn.Close()
		}
	}()
	return s
}

func (s *mailSink) receive(conn net.Conn, secure *tls.Config, implicit bool, reply int) {
	c := textproto.NewConn(conn)
	c.PrintfLine("220 fixture")
	msg := delivery{secure: implicit}
	for {
		line, err := c.ReadLine()
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(line, "EHLO "):
			c.PrintfLine("250-fixture")
			if secure != nil && !msg.secure {
				c.PrintfLine("250 STARTTLS")
			} else {
				c.PrintfLine("250 AUTH PLAIN")
			}
		case line == "STARTTLS" && secure != nil && !msg.secure:
			c.PrintfLine("220 ready")
			c = textproto.NewConn(tls.Server(conn, secure))
			msg.secure = true
		case strings.HasPrefix(line, "AUTH PLAIN "):
			msg.auth = strings.TrimPrefix(line, "AUTH PLAIN ")
			c.PrintfLine("235 authenticated")
		case strings.HasPrefix(line, "MAIL FROM:"):
			msg.from = strings.TrimPrefix(line, "MAIL FROM:")
			c.PrintfLine("250 ok")
		case strings.HasPrefix(line, "RCPT TO:"):
			msg.to = append(msg.to, strings.TrimPrefix(line, "RCPT TO:"))
			c.PrintfLine("250 ok")
		case line == "DATA":
			c.PrintfLine("354 ready")
			lines, err := c.ReadDotLines()
			if err != nil {
				return
			}
			msg.data = []byte(strings.Join(lines, "\r\n") + "\r\n")
			s.messages <- msg
			switch reply {
			case 0: // drop the acknowledgement
				return
			case -1: // wait for cancellation
				c.ReadLine()
				return
			default:
				c.PrintfLine("%d fixture", reply)
			}
		case line == "QUIT":
			c.PrintfLine("221 bye")
			return
		default:
			c.PrintfLine("500 unsupported")
		}
	}
}

func (s *mailSink) next(t *testing.T, username, password string) delivery {
	t.Helper()
	select {
	case msg := <-s.messages:
		var auth string
		if username != "" {
			auth = base64.StdEncoding.EncodeToString([]byte(username + "\x00" + username + "\x00" + password))
		}
		if msg.auth != auth || auth != "" && bytes.Contains(msg.data, []byte(auth)) || password != "" && bytes.Contains(msg.data, []byte(password)) {
			t.Fatal("wrong SMTP credentials or exposed in DATA")
		}
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("did not receive DATA")
		return delivery{}
	}
}

func TestMailLocalTemplatesAndAttachments(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	sink := receiveMail(t, nil, false)
	pass := rand.Text()
	dir := t.TempDir()
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"mail_config.dig", "mail_body.txt"} {
		data, err := os.ReadFile(filepath.Join("../../../digdag-tests/src/test/resources/acceptance/mail_config", name))
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(dir, name), data)
	}
	cfg := filepath.Join(t.TempDir(), "private.properties")
	write(cfg, []byte("params.mail.host=127.0.0.1\nparams.mail.port="+sink.port+"\nparams.mail.from=alert@digdag.io\nparams.mail.username=fixture\nsecrets.mail.password="+pass+"\nparams.mail.tls=false\n"))
	opts := run.Options{Project: dir, Workflow: "mail_config", Session: "2016-01-02 03:04:05", Save: t.TempDir()}
	opts.Inputs.ConfigPath = cfg
	for _, rerun := range []bool{false, false, true} {
		opts.Rerun = rerun
		if err := Local(opts); err != nil {
			t.Fatal(err)
		}
	}
	if sink.count.Load() != 2 {
		t.Fatal("local resume repeated or lost mail")
	}
	for range 2 {
		msg := sink.next(t, "fixture", pass)
		if msg.from != "<alert@digdag.io>" || !slices.Equal(msg.to, []string{"<test@digdag.io>"}) || !bytes.HasSuffix(msg.data, []byte("\r\n\r\nhello world 2016-01-02T03:04:05+00:00\r\n")) {
			t.Fatal("original LocalModeMailIT envelope or body changed")
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0, 1, '\r', '\n', '.', 255}, 2000)
	write(filepath.Join(dir, "docs", "data.bin"), payload)
	write(filepath.Join(dir, "docs", "body.txt"), []byte("<b>${session_date}</b>\n.\n..line"))
	write(filepath.Join(dir, "report.dig"), []byte(`+report:
  mail>: body.txt
  _workdir: docs
  subject: '結果 ${session_date}'
  to: ['One <one@fixture.invalid>', two@fixture.invalid]
  cc: [copy@fixture.invalid]
  bcc: [blind@fixture.invalid]
  html: true
  attach_files:
    - {path: data.bin, filename: 二.bin}
    - {path: ../mail_body.txt, content_type: text/plain}
`))
	opts.Workflow = "report"
	opts.Inputs.Params = []string{"mail.port=0", "mail.tls=true"}
	opts.Inputs.Properties = []string{"secrets.mail.port=" + sink.port, "secrets.mail.tls=false", "secrets.mail.username=override"}
	if err := Local(opts); err != nil {
		t.Fatal(err)
	}
	msg := sink.next(t, "override", pass)
	if !slices.Equal(msg.to, []string{"<one@fixture.invalid>", "<two@fixture.invalid>", "<copy@fixture.invalid>", "<blind@fixture.invalid>"}) || bytes.Contains(msg.data, []byte("blind@")) {
		t.Fatal("incorrect recipients or leaked Bcc")
	}
	m, err := mail.ReadMessage(bufio.NewReader(bytes.NewReader(msg.data)))
	if err != nil {
		t.Fatal(err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if err != nil || subject != "結果 2016-01-02" || m.Header.Get("Bcc") != "" || m.Header.Get("Sender") != m.Header.Get("From") || !strings.Contains(m.Header.Get("To"), "One") {
		t.Fatal("unexpected message headers")
	}
	typ, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || typ != "multipart/mixed" {
		t.Fatal("expected multipart/mixed")
	}
	parts := multipart.NewReader(m.Body, params["boundary"])
	for _, want := range []struct {
		typ, name string
		data      []byte
	}{
		{"text/html", "", []byte("<b>2016-01-02</b>\r\n.\r\n..line")},
		{"application/octet-stream", "二.bin", payload},
		{"text/plain", "mail_body.txt", []byte("hello world ${session_time}")},
	} {
		p, err := parts.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		content, _, err := mime.ParseMediaType(p.Header.Get("Content-Type"))
		if err != nil || content != want.typ || p.FileName() != want.name {
			t.Fatalf("unexpected MIME part %s %q", content, p.FileName())
		}
		var reader io.Reader = p
		if p.Header.Get("Content-Transfer-Encoding") == "base64" {
			reader = base64.NewDecoder(base64.StdEncoding, p)
		}
		if got, err := io.ReadAll(reader); err != nil || !bytes.Equal(got, want.data) {
			t.Fatalf("corrupt content in %q: %v", want.name, err)
		}
	}
	if _, err := parts.NextPart(); err != io.EOF {
		t.Fatal("unexpected trailing part")
	}
}

func TestMailSystemAndProjectSettings(t *testing.T) {
	t.Parallel()
	system := receiveMail(t, nil, false)
	user := receiveMail(t, nil, false, 450, 250)
	admin, secret := rand.Text(), rand.Text()
	settings := directorySettings(t)
	settings.TaskLog = t.TempDir()
	settings.EncryptionKey = base64.StdEncoding.EncodeToString([]byte(rand.Text()[:16]))
	settings.Mail = map[string]string{"host": "127.0.0.1", "port": system.port, "username": "admin", "password": admin, "tls": "false", "from": "sender@fixture.invalid", "subject": "report", "debug": "true"}
	start := func(f fixture, day, params string) attemptInfo {
		body := fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-%sT00:00:00Z","params":%s}`, day, params)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, true)
		return a
	}
	const flow = "+send: {mail>: {data: 'date=${session_date}'}, to: reader@fixture.invalid, _retry: 1}\n"
	override := `{"mail":{"host":"127.0.0.1","port":` + user.port + `,"username":"user","tls":false}}`
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", flow)
		a := start(f, "01", `{"mail":{"port":0,"username":"unrelated"}}`)
		msg := system.next(t, "admin", admin)
		m, err := mail.ReadMessage(bufio.NewReader(bytes.NewReader(msg.data)))
		if err != nil || m.Header.Get("Subject") != "report" || msg.from != "<sender@fixture.invalid>" {
			t.Fatal("lost system defaults")
		}
		body, err := io.ReadAll(quotedprintable.NewReader(m.Body))
		if err != nil || string(body) != "date=2016-01-01\r\n" {
			t.Fatal("unexpected inline body")
		}
		files := f.logs(t, string(a.ID), "+job+send")
		if len(files) != 1 {
			t.Fatal("missing mail task log")
		}
		log := f.logText(t, string(a.ID), files[0], false)
		if !strings.Contains(log, "SMTP: accepted") || strings.Contains(log, admin) || strings.Contains(log, msg.auth) {
			t.Fatal("missing redacted SMTP stages or leaked credentials")
		}
		a = start(f, "02", override)
		for range 2 {
			user.next(t, "user", "") // neither attempt may use the system password
		}
		if f.taskRows(t, a.ID)[1].StateParams.Count != 1 {
			t.Fatal("SMTP 450 did not consume exactly one retry")
		}
		// A valid key, as in Java, but mail> never reads debug from a secret.
		decode[secretInfo](t, f.request("projects/1/secrets/mail.debug", []byte(`{"value":"true"}`)), 200)
		data, _ := json.Marshal(map[string]string{"value": secret})
		decode[struct{}](t, f.request("projects/1/secrets/mail.password", data), 200)
	})
	withStore(t, settings, func(f fixture) {
		a := start(f, "03", override)
		user.next(t, "user", secret)
		if strings.Contains(f.request("attempts/"+string(a.ID)+"/tasks", nil).Body.String(), secret) {
			t.Fatal("task history revealed project secret")
		}
	})
	data, err := os.ReadFile(filepath.Join(settings.DatabaseDir, logName))
	if err != nil || bytes.Contains(data, []byte(secret)) || bytes.Contains(data, []byte(admin)) || user.count.Load() != 3 || system.count.Load() != 1 {
		t.Fatal("replayed mail or unsealed credential")
	}
}

func TestMailUnacknowledgedAndCanceled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state string
		reply int
	}{{"error", 0}, {"canceled", -1}} {
		t.Run(tc.state, func(t *testing.T) {
			sink := receiveMail(t, nil, false, tc.reply)
			settings := directorySettings(t)
			settings.Mail = map[string]string{"host": "127.0.0.1", "port": sink.port, "tls": "false", "from": "sender@fixture.invalid"}
			var a attemptInfo
			check := func(f fixture, state string) {
				f.finished(t, a, false)
				rows := f.taskRows(t, a.ID)
				if sink.count.Load() != 1 || len(rows) != 3 || rows[1].State != state || rows[1].Error.Get("code") != "OUTCOME_UNKNOWN" || rows[1].StateParams.Count != 0 || rows[2].State != "blocked" {
					t.Fatalf("ambiguous mail repeated or misclassified: %+v", rows)
				}
				decode[apiError](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"again","resume":{"attemptId":"1","mode":"failed"}}`)), 400)
			}
			withStore(t, settings, func(f fixture) {
				f.push(t, "demo", "one", "+send: {mail>: {data: hi}, to: reader@fixture.invalid, subject: report, _retry: 2, _error: {echo>: wrong}}\n+after: {echo>: wrong}\n")
				a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
				sink.next(t, "", "")
				if tc.reply < 0 {
					f.kill(t, a.ID)
				}
				check(f, tc.state)
			})
			running := forkHistory(t, settings, func(c change) bool { return c.Task != nil && c.Task.Event.State == "running" })
			changed := running
			changed.Mail = maps.Clone(settings.Mail)
			changed.Mail["subject"] = "changed"
			refuseStore(t, changed, "config.mail")
			running.Mail = maps.Clone(settings.Mail)
			running.Mail["password"] = rand.Text()
			for range 2 {
				withStore(t, running, func(f fixture) { check(f, "error") })
				withStore(t, settings, func(f fixture) { check(f, tc.state) })
			}
		})
	}
}

func TestMailTLS(t *testing.T) {
	t.Parallel()
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	roots := x509.NewCertPool()
	roots.AddCert(cert.Certificate())
	for _, implicit := range []bool{false, true} {
		sink := receiveMail(t, cert.TLS, implicit)
		pass := rand.Text()
		o, err := parseSMTP(map[string]string{"host": "127.0.0.1", "port": sink.port, "ssl": strconv.FormatBool(implicit), "username": "fixture", "password": pass})
		if err != nil {
			t.Fatal(err)
		}
		msg := mailMessage{from: "sender@fixture.invalid", recipients: []string{"reader@fixture.invalid"}, body: "hello", contentType: "text/plain"}
		o.secure.RootCAs = x509.NewCertPool()
		if err := o.send(t.Context(), &msg, nil); err == nil {
			t.Fatal("trusted an unknown SMTP certificate")
		}
		o.secure.RootCAs = roots
		if err := o.send(t.Context(), &msg, nil); err != nil {
			t.Fatal(err)
		}
		if !sink.next(t, "fixture", pass).secure || len(sink.messages) != 0 {
			t.Fatal("SMTP was downgraded or delivered twice")
		}
	}
}
