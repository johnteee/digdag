package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Resolve the existing ancestors before creating either tree. In particular,
// creating a log directory in a journal would prevent the next restart.
func resolvedDir(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var tail string
	for {
		base, err := filepath.EvalSymlinks(path)
		if err == nil {
			resolved := filepath.Join(base, tail)
			// Keep a component boundary, including for the filesystem root.
			return strings.TrimSuffix(strings.ToLower(resolved), "/") + "/", nil
		}
		if !os.IsNotExist(err) || filepath.Dir(path) == path {
			return "", err
		}
		tail = filepath.Join(filepath.Base(path), tail)
		path = filepath.Dir(path)
	}
}

func separateDirs(first, second string) error {
	a, err := resolvedDir(first)
	if err != nil {
		return err
	}
	b, err := resolvedDir(second)
	if err != nil {
		return err
	}
	if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
		return errors.New("use separate directories")
	}
	return nil
}

func (s *server) openLogs(state string) error {
	path := filepath.Clean(s.settings.TaskLog)
	if state != "" {
		if err := separateDirs(state, path); err != nil {
			return fmt.Errorf("task logs and state: %w", err)
		}
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("task logs: %w", err)
	}
	info, err := os.Lstat(filepath.Clean(path))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return errors.New("task logs require a private directory, not a link or shared writable directory")
	}
	s.logRoot, err = os.OpenRoot(path)
	if err != nil {
		return fmt.Errorf("task logs: %w", err)
	}
	if opened, err := s.logRoot.Stat("."); err != nil || !os.SameFile(info, opened) {
		return errors.New("task log directory changed while opening it")
	}
	fmt.Fprintf(os.Stderr, "Task logs: %s (gzip; commands and output are not redacted)\n", path)
	return nil
}

// The session UUID survives replay but changes with a fresh memory server or
// local invocation. Never put a user-supplied retry name into a path. Hidden
// directories also keep logs out of project uploads.
func (a *attempt) logDir() string {
	return ".digdag-go-logs-" + a.info.SessionUUID + "-" + string(a.info.ID)
}

func (s *server) logDirectory(a *attempt, create bool) (*os.Root, error) {
	name := a.logDir()
	if filepath.Base(name) != name {
		return nil, os.ErrInvalid
	}
	if create {
		if err := s.logRoot.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	info, err := s.logRoot.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, os.ErrPermission
	}
	dir, err := s.logRoot.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(info, opened) {
		dir.Close()
		return nil, os.ErrPermission
	}
	return dir, nil
}

const logSuffix = ".go.log.gz"

func logStem(task string) string {
	// Nested and generated full names can exceed a filesystem component.
	// The server already has the original names in the attempt graph.
	if len(task)+17+len(logSuffix) > 255 {
		return fmt.Sprintf("!%x", sha256.Sum256([]byte(task)))
	}
	return task
}

// One writer per dispatch. The command uses a single merged pipe; its copy
// goroutine has finished before the worker logs the exit and closes the file.
type taskLogger struct {
	dir                         *os.Root
	stem, label                 string
	split, remoteSplit, written int64
	file                        *os.File
	gz                          *gzip.Writer
	err                         error
	remote                      objectStore
	prefix                      string
	name                        string
	buf                         bytes.Buffer
}

func (s *server) taskLogger(a *attempt, task string) *taskLogger {
	l := &taskLogger{stem: logStem(task), split: s.settings.LogSplitSize,
		label: fmt.Sprintf("[0:%s:%s:%s]%s", a.info.Project.Name, a.info.SessionID, a.info.ID, task)}
	if s.logStore != nil {
		l.remote, l.prefix, l.remoteSplit = s.logStore, s.logPrefix(a), 16<<20
		return l
	}
	l.dir, l.err = s.logDirectory(a, true)
	if l.err == nil {
		l.err = l.open()
	}
	return l
}

func (s *server) logPrefix(a *attempt) string {
	path := s.logPath
	if path != "" && !strings.HasSuffix(path, "/") {
		path += "/"
	}
	when, err := time.Parse(stamp, a.info.SessionTime)
	if err != nil {
		when = a.when
	}
	session := when.Format("20060102T150405-0700")
	attempt := fmt.Sprintf("0.%s%s@%s", a.info.Project.ID, a.def.Name, session)
	if a.info.RetryName != nil {
		// Keep legacy path-safe names. A distinct separator prevents
		// collisions with a literal retry name that looks encoded.
		name := *a.info.RetryName
		if strings.ContainsAny(name, "/\\\x00\r\n") {
			attempt += "!" + base64URL(name)
		} else {
			attempt += "_" + name
		}
	}
	return path + a.info.CreatedAt.UTC().Format("2006-01-02") + "/" + attempt + "/"
}

func (l *taskLogger) open() error {
	for at := time.Now(); ; at = at.Add(time.Nanosecond) {
		name := fmt.Sprintf("%s@%08x%08x%s", l.stem, at.Unix(), at.Nanosecond(), logSuffix)
		if l.remote != nil {
			l.name = name
			l.buf.Reset()
			l.written = 0
			if l.gz == nil {
				l.gz = gzip.NewWriter(&l.buf)
			} else {
				l.gz.Reset(&l.buf)
			}
			return nil
		}
		file, err := l.dir.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if os.IsExist(err) {
			continue // a coarse clock must never overwrite an earlier dispatch
		}
		if err != nil {
			return err
		}
		l.file, l.written = file, 0
		if l.gz == nil {
			l.gz = gzip.NewWriter(file)
		} else {
			l.gz.Reset(file)
		}
		return nil
	}
}

func (l *taskLogger) closeFile() error {
	if l.remote != nil {
		err := l.gz.Close()
		if err == nil {
			err = l.remote.put(l.prefix+l.name, l.buf.Bytes())
		}
		l.gz = nil
		return err
	}
	err := errors.Join(l.gz.Close(), l.file.Close())
	l.file = nil
	return err
}

func (l *taskLogger) Message(level, text string) {
	fmt.Fprintf(l, "%s [%s] (%s) digdag-go: %s\n", time.Now().UTC().Format("2006-01-02 15:04:05.000 -0700"), level, l.label, text)
}

func (l *taskLogger) Write(p []byte) (int, error) {
	if l.remote != nil {
		// BufferedRemoteTaskLogger: create nothing until the first write,
		// upload right after uncompressed size exceeds the threshold, and
		// open the next buffer only on the following write.
		if l.err == nil && l.gz == nil {
			l.err = l.open()
		}
		if l.err == nil {
			if _, l.err = l.gz.Write(p); l.err == nil {
				l.written += int64(len(p))
			}
		}
		threshold := l.remoteSplit
		if threshold <= 0 {
			threshold = 16 << 20
		}
		if l.err == nil && l.written > threshold {
			l.err = l.closeFile()
		}
		return len(p), nil
	}
	// As in LocalFileDirectTaskLogger, rotate before the next write, not
	// in the middle of the chunk that exceeded the uncompressed threshold.
	if l.err == nil && l.split > 0 && l.written > l.split {
		l.err = l.closeFile()
		if l.err == nil {
			l.err = l.open()
		}
	}
	if l.err == nil {
		if _, l.err = l.gz.Write(p); l.err == nil {
			l.written += int64(len(p))
			l.err = l.gz.Flush() // make the running task visible to log -f
		}
	}
	// Keep draining the pipe even on ENOSPC. A log error must not send a
	// command SIGPIPE or turn a completed external effect into a retry.
	return len(p), nil
}

func (l *taskLogger) Close() {
	if l.file != nil || l.remote != nil && l.gz != nil {
		l.err = errors.Join(l.err, l.closeFile())
	}
	if l.dir != nil {
		l.dir.Close()
	}
	if l.err != nil {
		fmt.Fprintf(os.Stderr, "%s: task log incomplete: %v\n", l.label, l.err)
	}
}
