package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Access logs follow Java's json, common and combined patterns.
// Unlike Java, an unknown pattern is rejected instead of being written as
// literal text. Rotation uses the process local clock, which the CLI sets
// to UTC.
type accessCapture struct {
	http.ResponseWriter
	status int
	size   int
}

func (c *accessCapture) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *accessCapture) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(b)
	c.size += n
	return n, err
}

func (s *server) openAccessLog(state string) error {
	if s.settings.AccessLog == "" {
		return nil
	}
	path := filepath.Clean(s.settings.AccessLog)
	for _, other := range []struct{ name, dir string }{
		{"state", state},
		{"task logs", s.settings.TaskLog},
	} {
		if other.dir == "" {
			continue
		}
		if err := separateDirs(other.dir, path); err != nil {
			return fmt.Errorf("access logs and %s: %w", other.name, err)
		}
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("access logs: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("access logs require a private directory, not a link")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return fmt.Errorf("access logs: %w", err)
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		root.Close()
		return errors.New("access log directory changed while opening it")
	}
	s.accessDir, s.accessRoot = path, root
	if _, err := s.inspectAccessFile("access.log"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func regularAccessFile(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

func (s *server) inspectAccessFile(name string) (os.FileInfo, error) {
	info, err := s.accessRoot.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !regularAccessFile(info) {
		return nil, errors.New("access logs require a private regular file, not a link")
	}
	return info, nil
}

func (s *server) withAccessLog(next http.Handler) http.Handler {
	var mu sync.Mutex
	pattern, fields := s.settings.AccessLogPattern, defaultAccessFields
	if s.settings.AccessLogFields != nil {
		fields = s.settings.AccessLogFields.Fields
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		cap := &accessCapture{ResponseWriter: w}
		next.ServeHTTP(cap, r)
		if cap.status == 0 {
			cap.status = http.StatusOK
		}
		line := formatAccessLog(pattern, fields, r, cap.status, cap.size, time.Since(start))
		mu.Lock()
		s.writeAccessLog(line)
		mu.Unlock()
	})
}

func reportAccessLog(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "access log: %v\n", err)
	}
}

func (s *server) writeAccessLog(line string) {
	now := time.Now()
	today := now.Format("2006-01-02")
	if !s.accessReady {
		if info, err := s.inspectAccessFile("access.log"); err == nil && !info.ModTime().After(startOfDay(now)) {
			if err := s.rotateAccessFile(today); err != nil {
				reportAccessLog(err)
				return
			}
		} else if err != nil && !os.IsNotExist(err) {
			reportAccessLog(err)
			return
		}
		if err := s.openAccessFile(); err != nil {
			reportAccessLog(err)
			return
		}
		s.accessDay = today
		s.accessReady = true
	} else if today != s.accessDay {
		if s.accessLog != nil {
			s.accessLog.Close()
			s.accessLog = nil
		}
		if err := s.rotateAccessFile(s.accessDay); err != nil {
			reportAccessLog(err)
			return
		}
		if err := s.openAccessFile(); err != nil {
			reportAccessLog(err)
			return
		}
		s.accessDay = today
	}
	if s.accessLog == nil {
		reportAccessLog(errors.New("access log is not open"))
		return
	}
	if _, err := fmt.Fprintln(s.accessLog, line); err != nil {
		reportAccessLog(err)
	}
}

func (s *server) openAccessFile() error {
	info, err := s.inspectAccessFile("access.log")
	flags := os.O_WRONLY | os.O_APPEND | syscall.O_NOFOLLOW
	if os.IsNotExist(err) {
		flags |= os.O_CREATE | os.O_EXCL
		info = nil
	} else if err != nil {
		return err
	}
	f, err := s.accessRoot.OpenFile("access.log", flags, 0600)
	if err != nil {
		return err
	}
	opened, err := f.Stat()
	if err != nil || !regularAccessFile(opened) || info != nil && !os.SameFile(info, opened) {
		f.Close()
		return errors.New("access log file changed while opening it")
	}
	s.accessLog = f
	return nil
}

func startOfDay(now time.Time) time.Time {
	year, month, day := now.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, now.Location())
}

func (s *server) rotateAccessFile(date string) error {
	info, err := s.accessRoot.Lstat("access.log")
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !regularAccessFile(info) {
		return errors.New("access logs require a private regular file, not a link")
	}
	dest := "access." + date + ".log"
	for i := 1; ; i++ {
		if _, err := s.accessRoot.Lstat(dest); os.IsNotExist(err) {
			break
		} else if err != nil {
			return err
		}
		dest = fmt.Sprintf("access.%s-%d.log", date, i)
	}
	latest, err := s.accessRoot.Lstat("access.log")
	if err != nil {
		return err
	}
	if !latest.Mode().IsRegular() || !regularAccessFile(latest) || !os.SameFile(info, latest) {
		return errors.New("access log file changed while rotating it")
	}
	return s.accessRoot.Rename("access.log", dest)
}

var defaultAccessFields = []config.Field{
	{Key: "time", Value: "%{time,yyyy-MM-dd'T'HH:mm:ss.SSSZ}"},
	{Key: "host", Value: "%h"},
	{Key: "forwardedfor", Value: "%{i,x-forwarded-for}"},
	{Key: "method", Value: "%m"},
	{Key: "uri", Value: "%U%q"},
	{Key: "protocol", Value: "%H"},
	{Key: "status", Value: "%s"},
	{Key: "size", Value: "%B"},
	{Key: "referer", Value: "%{i,referer}"},
	{Key: "ua", Value: "%{i,user-agent}"},
	{Key: "vhost", Value: "%{i,host}"},
	{Key: "reqtime", Value: "%T"},
}

func formatAccessLog(pattern string, fields []config.Field, r *http.Request, status, size int, elapsed time.Duration) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	uri := func() string {
		if r.URL.RawQuery == "" {
			return r.URL.EscapedPath()
		}
		return r.URL.RequestURI()
	}
	now := time.Now()
	switch pattern {
	case "common":
		return fmt.Sprintf("%s - - [%s] %q %d %s", host, now.Format("02/Jan/2006:15:04:05 -0700"), r.Method+" "+uri()+" "+r.Proto, status, clfSize(size))
	case "combined":
		return fmt.Sprintf("%s - - [%s] %q %d %s %q %q", host, now.Format("02/Jan/2006:15:04:05 -0700"), r.Method+" "+uri()+" "+r.Proto, status, clfSize(size), dash(r.Referer()), dash(r.UserAgent()))
	}
	entry := config.Object{Fields: make([]config.Field, len(fields))}
	for i, field := range fields {
		var value any
		switch field.Value {
		case "%{time,yyyy-MM-dd'T'HH:mm:ss.SSSZ}":
			value = now.Format("2006-01-02T15:04:05.000-0700")
		case "%t":
			value = now.Format("[02/Jan/2006:15:04:05 -0700]")
		case "%h":
			value = host
		case "%m":
			value = r.Method
		case "%U":
			value = r.URL.EscapedPath()
		case "%q":
			value = ""
			if r.URL.RawQuery != "" {
				value = "?" + r.URL.RawQuery
			}
		case "%U%q":
			value = uri()
		case "%H":
			value = r.Proto
		case "%r":
			value = r.Method + " " + uri() + " " + r.Proto
		case "%s":
			value = strconv.Itoa(status)
		case "%B":
			value = strconv.Itoa(size)
		case "%b":
			value = clfSize(size)
		case "%T":
			value = strconv.FormatFloat(elapsed.Truncate(time.Millisecond).Seconds(), 'f', 3, 64)
		case "%D":
			value = strconv.FormatInt(elapsed.Milliseconds(), 10)
		case "%{i,host}":
			value = r.Host
		case "%{i,x-forwarded-for}", "%{i,referer}", "%{i,user-agent}":
			attr := field.Value.(string)
			if values := r.Header.Values(attr[4 : len(attr)-1]); len(values) > 0 {
				value = values[0]
			}
		}
		entry.Fields[i] = config.Field{Key: field.Key, Value: value}
	}
	line, _ := config.JSON(&entry) // only strings and null
	return line
}

func dash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func clfSize(size int) string {
	if size == 0 {
		return "-"
	}
	return strconv.Itoa(size)
}
