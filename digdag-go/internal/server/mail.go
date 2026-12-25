package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

type mailService struct {
	system    map[string]string
	transport smtpOptions
}

type smtpOptions struct {
	host, address      string
	username, password string
	secure             *tls.Config
	ssl, debug         bool
}

func mailBool(name string, value any) (bool, error) {
	switch v := value.(type) {
	case nil:
		return false, nil
	case bool:
		return v, nil
	case string:
		if strings.EqualFold(v, "true") || strings.EqualFold(v, "false") {
			return strings.EqualFold(v, "true"), nil
		}
	}
	return false, fmt.Errorf("mail> %s expects true or false", name)
}

func parseSMTP(values map[string]string) (smtpOptions, error) {
	o := smtpOptions{host: values["host"], username: values["username"], password: values["password"]}
	if !loopback(o.host) {
		return o, errors.New("mail> host must be a numeric loopback address")
	}
	port, err := strconv.ParseUint(values["port"], 10, 16)
	if err != nil || port == 0 {
		return o, errors.New("mail> requires a valid SMTP port")
	}
	o.address = net.JoinHostPort(o.host, strconv.FormatUint(port, 10))
	if user, ok := values["username"]; ok && (user == "" || strings.ContainsAny(user, "\x00\r\n")) {
		return o, errors.New("mail> invalid username")
	}
	start := true
	for _, flag := range []struct {
		key string
		dst *bool
	}{{"tls", &start}, {"ssl", &o.ssl}, {"debug", &o.debug}} {
		if value, ok := values[flag.key]; ok {
			*flag.dst, err = mailBool(flag.key, value)
			if err != nil {
				return o, err
			}
		}
	}
	if start || o.ssl {
		o.secure = &tls.Config{ServerName: o.host, MinVersion: tls.VersionTLS12}
	}
	return o, nil
}

// A user-selected endpoint is a different trust domain. Never merge system
// connection options into it, even if it names the very same host.
func (s *server) mailSettings(project id, params *config.Object) (smtpOptions, error) {
	var sealed map[string][]byte
	if s.localProject == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		sealed = get(s.projects, string(project)).secrets
	}
	_, localHost, err := s.localConnectionSecret("mail.host")
	if err != nil {
		return smtpOptions{}, err
	}
	if !localHost && sealed["mail.host"] == nil && params.Get("host") == nil {
		if s.mail.transport.host == "" {
			return smtpOptions{}, errors.New("missing SMTP configuration for mail>")
		}
		return s.mail.transport, nil
	}
	// Java evaluates the integer parameter before applying the secret override.
	if _, err := strconv.ParseInt(fmt.Sprint(params.Get("port")), 10, 32); err != nil {
		return smtpOptions{}, errors.New("mail> requires an integer port parameter")
	}
	values := make(map[string]string)
	for _, key := range []string{"host", "port", "tls", "ssl", "username", "password", "debug"} {
		// Like MailOperatorFactory, debug is never read from a secret.
		local, ok := "", false
		if config.MailSecret(key) {
			local, ok, err = s.localConnectionSecret("mail." + key)
			if err != nil {
				return smtpOptions{}, err
			}
		}
		if data := sealed["mail."+key]; data != nil && config.MailSecret(key) {
			plain, err := s.secrets.Open(nil, nil, data, []byte(string(project)+":mail."+key))
			if err != nil {
				return smtpOptions{}, errors.New("mail> cannot open project secret")
			}
			values[key] = string(plain)
			clear(plain)
		} else if ok {
			values[key] = local
		} else if value := params.Get(key); key != "password" && value != nil {
			switch value.(type) {
			case string, int64, bool:
				values[key] = fmt.Sprint(value)
			default:
				return smtpOptions{}, fmt.Errorf("mail> invalid %s", key)
			}
		}
	}
	return parseSMTP(values)
}

func (s *server) runMail(ctx context.Context, project id, job run.MailTask) error {
	var msg mailMessage
	defer msg.close()
	if err := msg.prepare(job, s.mail.system); err != nil {
		return err
	}
	opts, err := s.mailSettings(project, job.Params)
	if err != nil {
		return err
	}
	return opts.send(ctx, &msg, job.Log)
}

// Never put server-controlled replies, AUTH, addresses or DATA in diagnostics.
func (o smtpOptions) send(ctx context.Context, msg *mailMessage, log run.TaskLog) error {
	debug := func(stage string) {
		if !o.debug {
			return
		}
		if log != nil {
			log.Message("DEBUG", "SMTP: "+stage)
		} else {
			fmt.Fprintln(os.Stderr, "DEBUG SMTP:", stage)
		}
	}
	debug("connecting")
	dialer := net.Dialer{Timeout: 10 * time.Second}
	socket, err := dialer.DialContext(ctx, "tcp", o.address)
	if err != nil {
		return errors.New("mail> SMTP connection failed")
	}
	defer socket.Close()
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	if err := socket.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		return errors.New("mail> cannot set SMTP deadline")
	}
	conn := socket
	if o.ssl {
		conn = tls.Client(socket, o.secure)
	}
	client, err := smtp.NewClient(conn, o.host)
	if err != nil || client.Hello("localhost") != nil {
		return errors.New("mail> SMTP greeting failed; check connection and TLS settings")
	}
	if o.secure != nil && !o.ssl {
		if ok, _ := client.Extension("STARTTLS"); !ok || client.StartTLS(o.secure) != nil {
			return errors.New("mail> SMTP STARTTLS required but unavailable or untrusted")
		}
	}
	if o.username != "" {
		debug("authenticating")
		ok, mechanisms := client.Extension("AUTH")
		if !ok || !slices.Contains(strings.Fields(mechanisms), "PLAIN") ||
			client.Auth(smtp.PlainAuth(o.username, o.username, o.password, o.host)) != nil {
			return errors.New("mail> SMTP authentication failed")
		}
	}
	debug("sending envelope")
	if client.Mail(msg.from) != nil {
		return errors.New("mail> SMTP sender rejected or disconnected")
	}
	for _, addr := range msg.recipients {
		if client.Rcpt(addr) != nil {
			return errors.New("mail> SMTP recipient rejected or disconnected")
		}
	}
	data, err := client.Data()
	if err != nil {
		return errors.New("mail> SMTP DATA command failed")
	}
	if err := msg.write(data); err != nil {
		// Abort the socket, never close DATA and submit a partial message.
		return errors.New("mail> cannot write SMTP message")
	}
	// Close writes the terminator. Only an explicit negative reply rules
	// out acceptance now; a lost or malformed reply must not cause a resend.
	if err := data.Close(); err != nil {
		var reply *textproto.Error
		if errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 {
			return fmt.Errorf("mail> SMTP DATA rejected (%d)", reply.Code)
		}
		return fmt.Errorf("mail> SMTP DATA not acknowledged: %w", run.ErrUnknown)
	}
	debug("accepted")
	// Don't wait for a QUIT reply to commit a known 250 outcome.
	client.Text.PrintfLine("QUIT")
	return nil
}
