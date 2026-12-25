package run

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

const (
	storeName = ".digdag-go-v1"
	timeKey   = "20060102T150405Z"
)

type session struct {
	file  *os.File
	time  time.Time
	saved map[string]savedTask // last reusable result by local task key
}

type savedTask struct {
	event  string
	result taskResult
}

// Reading the last logical time needs only directory entries, never the
// contents of a task journal. Validate the layout before writing there too.
func lastSessionTime(project, save, dir string) (*time.Time, error) {
	entries, err := os.ReadDir(save)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Name() == storeName && entry.IsDir() {
			continue
		}
		// RunIT also uses the project itself as -o. Allow project files but
		// never initialize Go state alongside Java's session directories.
		_, parseErr := time.Parse("20060102T150405-0700", entry.Name())
		if save != project || parseErr == nil || strings.HasPrefix(entry.Name(), ".digdag-go") {
			return nil, fmt.Errorf("unrecognized or Java state in %s; use a separate --save directory", save)
		}
	}

	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return nil, fmt.Errorf("invalid workflow state directory: %s", dir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	// ReadDir orders the UTC keys by logical time, not modification time.
	var last time.Time
	for _, file := range files {
		last, err = time.Parse(timeKey, file.Name())
		if err != nil || len(file.Name()) != len(timeKey) || !file.Type().IsRegular() {
			return nil, fmt.Errorf("unrecognized session state: %s", filepath.Join(dir, file.Name()))
		}
	}
	return &last, nil
}

func (opts *Options) openSession(project string, flow workflow.Workflow) (*session, error) {
	dir := filepath.Join(opts.Save, storeName, flow.Name)
	var last *time.Time
	if !opts.NoSave || opts.Session == "last" {
		var err error
		last, err = lastSessionTime(project, opts.Save, dir)
		if err != nil {
			return nil, err
		}
	}
	t, err := sessionTime(opts.Session, last, flow)
	if err != nil {
		return nil, err
	}
	if opts.NoSave {
		return &session{time: t}, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, t.UTC().Format(timeKey))
	if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || info.Size() == 0) {
		return nil, fmt.Errorf("invalid session state: %s", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("cannot lock session %s: %w", path, err)
	}
	s := &session{file: f, time: t, saved: make(map[string]savedTask)}
	if err := s.restore(flow.Name); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func sessionTime(requested string, last *time.Time, flow workflow.Workflow) (time.Time, error) {
	zone := flow.Location
	switch requested {
	case "last", "schedule":
		if requested == "last" && last != nil {
			return last.In(zone), nil
		}
		if flow.Schedule != nil {
			return flow.Schedule.Previous(time.Now()), nil
		}
		if requested == "schedule" {
			return time.Time{}, errors.New("--session schedule requires a workflow schedule")
		}
		fallthrough
	case "daily":
		requested = time.Now().In(zone).Format(time.DateOnly)
	case "hourly":
		now := time.Now().In(zone)
		return now.Truncate(time.Second).Add(-time.Duration(now.Minute()*60+now.Second()) * time.Second), nil
	}
	for _, format := range []string{time.DateOnly, time.DateTime} {
		if wall, err := time.Parse(format, requested); err == nil && wall.Format(format) == requested {
			return schedule.LocalTime(wall, zone), nil
		}
	}
	return time.Time{}, errors.New(`--session must be last, schedule, daily, hourly, "yyyy-MM-dd" or "yyyy-MM-dd HH:mm:ss"`)
}

// Persist intent before starting an operator. An interrupted start without an
// observed exit must not silently turn into a retry, even under --rerun.
func (s *session) record(event, task string) error {
	if s.file == nil {
		return nil
	}
	if _, err := fmt.Fprintln(s.file, event, task); err != nil {
		return err
	}
	return s.file.Sync()
}

// Keep empty successes compatible with prior Go sessions. A result and its
// success are a single durable event; a torn payload cannot become a skip.
func (s *session) publish(task string, result taskResult) error {
	payload, err := result.encode()
	if err != nil {
		return err
	}
	if payload == "" {
		return s.record("success", task)
	}
	return s.record("result", task+"\t"+payload)
}

func validPath(suffix string) bool {
	// Only a workflow root can own a session monitor or failure alert.
	if suffix == "^failure-alert" || suffix == "^sla^alert" || suffix == "^sla^fail" {
		return true
	}
	path := strings.TrimPrefix(suffix, "^sla")
	for path != "" {
		// LocalKey quotes a complete declared key, never a generated edge.
		// Don't reinterpret malformed legacy paths like ++a or +a^other.
		if path[0] == '~' {
			key, rest, ok := strings.Cut(path[1:], "~")
			if !ok || !workflow.ValidTaskName(key) {
				return false
			}
			if key != "+" && (len(path) == len(suffix) || !strings.Contains(key, "^")) {
				return false // only nested keys can contain a literal caret
			}
			path = rest
			continue
		}
		n := strings.IndexAny(path[1:], "+^~") + 1
		if n == 0 {
			n = len(path)
		}
		key := path[:n]
		if key != "^sub" && key != "^check" && key != "^error" && (key == "+" || !workflow.ValidTaskName(key)) {
			return false
		}
		path = path[n:]
	}
	return true
}

func (s *session) restore(name string) error {
	reader := bufio.NewReader(s.file)
	root := "+" + name
	pending := make(map[string]bool)
	for {
		line, err := reader.ReadString('\n')
		if err == io.EOF && line == "" {
			break
		}
		if err != nil {
			return fmt.Errorf("incomplete session state: %w", err)
		}
		event, task, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		var payload string
		if event == "result" {
			task, payload, _ = strings.Cut(task, "\t")
		}
		suffix, ok := strings.CutPrefix(task, root)
		if !ok || suffix == "" && event != "group" || !validPath(suffix) {
			return errors.New("invalid task in session state")
		}
		switch {
		case event == "wait" && !pending[task]:
			continue // neither a reusable result nor an unresolved command
		case event == "start" && !pending[task]:
			pending[task] = true
		case event == "result" && pending[task]:
			result, err := decodeResult(strings.NewReader(payload))
			if err != nil || (result.export == nil && result.store == nil && result.subtasks == nil) {
				return fmt.Errorf("invalid result in session state for %s", strings.ReplaceAll(task, "~", ""))
			}
			s.saved[task] = savedTask{event: "success", result: result}
			delete(pending, task)
		case (event == "success" || event == "failed") && pending[task]:
			delete(pending, task)
			// A failed forced rerun does not revoke an earlier result.
			if event == "success" {
				s.saved[task] = savedTask{event: event}
			}
		case (event == "empty" || event == "group") && !pending[task]:
			s.saved[task] = savedTask{event: event}
		default:
			return errors.New("invalid sequence in session state")
		}
	}
	if len(pending) > 0 {
		tasks := strings.Join(slices.Sorted(maps.Keys(pending)), ", ")
		return fmt.Errorf("%s: outcome unknown; inspect the task's effects before recovery", strings.ReplaceAll(tasks, "~", ""))
	}
	return nil
}
