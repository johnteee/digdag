package server

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

type mailMessage struct {
	from        string
	recipients  []string
	headers     []byte
	body        string
	contentType string
	attachments []mailAttachment
}

type mailAttachment struct {
	file   *os.File
	header textproto.MIMEHeader
}

func (m *mailMessage) close() {
	for _, part := range m.attachments {
		part.file.Close()
	}
}

func mailbox(value any) (*mail.Address, error) {
	text, ok := value.(string)
	if ok && !strings.ContainsAny(text, "\r\n\x00") {
		a, err := mail.ParseAddress(text)
		if err == nil && !strings.ContainsAny(a.Name, "\r\n\x00") && !strings.ContainsAny(a.Address, "\r\n\x00<> \t") && len(a.Address) <= 254 && len(a.String()) <= 980 {
			return a, nil
		}
	}
	return nil, errors.New("expected a single mail address")
}

// Only the envelope and MIME headers are shared with process notifications.
// They are immutable after preparation, including across concurrent sends.
func (m *mailMessage) prepareHeaders(params *config.Object, defaults map[string]string) error {
	messageField := func(key string) any {
		if v := params.Get(key); v != nil {
			return v
		}
		if v, ok := defaults[key]; ok {
			return v
		}
		return nil
	}
	from, err := mailbox(messageField("from"))
	if err != nil {
		return fmt.Errorf("mail> from: %w", err)
	}
	m.from = from.Address
	subject, ok := messageField("subject").(string)
	if !ok || strings.ContainsAny(subject, "\r\n\x00") {
		return errors.New("mail> requires a single-line subject")
	}
	encoded := mime.BEncoding.Encode("utf-8", subject)
	if encoded != subject {
		encoded = strings.ReplaceAll(encoded, " ", "\r\n ")
	} else if len(subject) > 989 {
		return errors.New("mail> subject exceeds SMTP line limit")
	}
	var headers bytes.Buffer
	fmt.Fprintf(&headers, "From: %[1]s\r\nSender: %[1]s\r\nSubject: %[2]s\r\n", from.String(), encoded)
	for _, key := range []string{"to", "cc", "bcc"} {
		value := params.Get(key)
		if value == nil && key != "to" {
			continue
		}
		list, ok := value.([]any)
		if !ok {
			if key != "to" {
				return fmt.Errorf("mail> %s expects an array", key)
			}
			list = []any{value}
		}
		for i, v := range list {
			a, err := mailbox(v)
			if err != nil {
				return fmt.Errorf("mail> %s: %w", key, err)
			}
			m.recipients = append(m.recipients, a.Address)
			if key == "bcc" {
				continue // envelope only
			}
			if i == 0 {
				headers.WriteString(textproto.CanonicalMIMEHeaderKey(key) + ": ")
			} else {
				headers.WriteString(",\r\n ")
			}
			headers.WriteString(a.String())
		}
		if len(list) > 0 && key != "bcc" {
			headers.WriteString("\r\n")
		}
	}
	if len(m.recipients) == 0 {
		return errors.New("mail> requires at least one recipient")
	}
	html, err := mailBool("html", params.Get("html"))
	if err != nil {
		return err
	}
	m.contentType = "text/plain; charset=utf-8"
	if html {
		m.contentType = "text/html; charset=utf-8"
	}
	m.headers = headers.Bytes()
	return nil
}

func (m *mailMessage) prepare(job run.MailTask, defaults map[string]string) error {
	params := job.Params
	if err := m.prepareHeaders(params, defaults); err != nil {
		return err
	}
	m.body = job.Body
	list, ok := params.Get("attach_files").([]any)
	if !ok && params.Get("attach_files") != nil {
		return errors.New("mail> attach_files expects an array")
	}
	for _, v := range list {
		part, ok := v.(*config.Object)
		if !ok {
			return errors.New("mail> expected an attachment mapping")
		}
		if err := m.attach(job, part); err != nil {
			return err
		}
	}
	return nil
}

func (m *mailMessage) attach(job run.MailTask, part *config.Object) error {
	path, _ := part.Get("path").(string)
	name := filepath.Base(path)
	if v := part.Get("filename"); v != nil {
		name, _ = v.(string)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00\r\n") {
		return errors.New("mail> invalid attachment filename")
	}
	typ := "application/octet-stream"
	if v := part.Get("content_type"); v != nil {
		typ, _ = v.(string)
	}
	media, params, err := mime.ParseMediaType(typ)
	if err != nil || !strings.Contains(media, "/") || strings.ContainsAny(typ, "\x00\r\n") || strings.HasPrefix(media, "multipart/") {
		return errors.New("mail> invalid attachment content_type")
	}
	params["name"] = name
	typ = mime.FormatMediaType(media, params)
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if typ == "" || len(typ) > 984 || len(disposition) > 977 {
		return errors.New("mail> invalid or oversized attachment headers")
	}
	file, err := job.OpenAttachment(path)
	if err != nil {
		return err
	}
	m.attachments = append(m.attachments, mailAttachment{file, textproto.MIMEHeader{
		"Content-Type":        {typ},
		"Content-Disposition": {disposition},
	}})
	return nil
}

func (m *mailMessage) write(out io.Writer) error {
	if _, err := out.Write(m.headers); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "Date: %s\r\nMessage-ID: <%s@localhost>\r\nMIME-Version: 1.0\r\n", time.Now().Format(time.RFC1123Z), uuid()); err != nil {
		return err
	}
	encoding, err := transferEncoding(strings.NewReader(m.body), true)
	if err != nil {
		return err
	}
	if len(m.attachments) == 0 {
		if _, err := fmt.Fprintf(out, "Content-Type: %s\r\nContent-Transfer-Encoding: %s\r\n\r\n", m.contentType, encoding); err != nil {
			return err
		}
		return writePart(out, strings.NewReader(m.body), encoding)
	}
	multi := multipart.NewWriter(out)
	if _, err := fmt.Fprintf(out, "Content-Type: multipart/mixed; boundary=%q\r\n\r\n", multi.Boundary()); err != nil {
		return err
	}
	body, err := multi.CreatePart(textproto.MIMEHeader{"Content-Type": {m.contentType}, "Content-Transfer-Encoding": {encoding}})
	if err != nil {
		return err
	}
	if err := writePart(body, strings.NewReader(m.body), encoding); err != nil {
		return err
	}
	for _, a := range m.attachments {
		// Probe independently of the stream position; never buffer entire files.
		scan := io.NewSectionReader(a.file, 0, 1<<63-1)
		encoding, err := transferEncoding(scan, strings.HasPrefix(a.header.Get("Content-Type"), "text/"))
		if err != nil {
			return err
		}
		a.header.Set("Content-Transfer-Encoding", encoding)
		part, err := multi.CreatePart(a.header)
		if err != nil {
			return err
		}
		if err := writePart(part, a.file, encoding); err != nil {
			return err
		}
	}
	return multi.Close()
}

// JavaMail sends mostly-ASCII text with canonical CRLFs. Binary data and
// predominantly non-ASCII text use base64, preserving even the last byte.
func transferEncoding(input io.Reader, text bool) (string, error) {
	var buf [8192]byte
	var ascii, other int64
	for {
		n, err := input.Read(buf[:])
		for _, b := range buf[:n] {
			if b >= ' ' && b < 127 || b == '\t' || b == '\r' || b == '\n' {
				ascii++
			} else if !text {
				return "base64", nil
			} else {
				other++
			}
		}
		if err == io.EOF {
			if other > 0 && other >= ascii {
				return "base64", nil
			}
			return "quoted-printable", nil
		}
		if err != nil {
			return "", err
		}
	}
}

func writePart(out io.Writer, input io.Reader, encoding string) error {
	if encoding == "quoted-printable" {
		w := quotedprintable.NewWriter(out)
		if _, err := io.Copy(w, input); err != nil {
			return err
		}
		return w.Close()
	}
	// MIME base64 uses 76 columns (57 input bytes). Batch file reads.
	var buf [57 * 128]byte
	var line [78]byte
	line[76], line[77] = '\r', '\n'
	for {
		n, err := io.ReadFull(input, buf[:])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		for pos := 0; pos < n; pos += 57 {
			chunk := buf[pos:min(pos+57, n)]
			base64.StdEncoding.Encode(line[:], chunk)
			size := len(line)
			if len(chunk) < 57 {
				size = base64.StdEncoding.EncodedLen(len(chunk))
			}
			if _, err := out.Write(line[:size]); err != nil {
				return err
			}
		}
		if err != nil {
			return nil
		}
	}
}
