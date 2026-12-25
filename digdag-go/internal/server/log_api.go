package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

type logFile struct {
	FileName string          `json:"fileName"`
	FileSize int64           `json:"fileSize"`
	TaskName string          `json:"taskName"`
	FileTime time.Time       `json:"fileTime"`
	AgentID  string          `json:"agentId"`
	Direct   json.RawMessage `json:"direct"` // always null for a local file
}

type logList struct {
	Files []logFile `json:"files"`
}

func validLogName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00\r\n")
}

func parseLogName(name string) (logFile, bool) {
	base, ok := strings.CutSuffix(name, logSuffix)
	i := len(base) - 17
	if !ok || i < 1 || base[i] != '@' || base[0] != '+' && base[0] != '!' {
		return logFile{}, false
	}
	sec, err := strconv.ParseUint(base[i+1:i+9], 16, 32)
	ns, nsErr := strconv.ParseUint(base[i+9:], 16, 32)
	if err != nil || nsErr != nil || ns >= 1e9 {
		return logFile{}, false
	}
	// Java retains nanoseconds in the filename, not in the JSON timestamp.
	return logFile{FileName: name, TaskName: base[:i], FileTime: time.Unix(int64(sec), 0).UTC(), AgentID: "go"}, true
}

func regularLog(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}

func listLogs(dir *os.Root, tasks *run.Attempt, prefix string) (logList, error) {
	list := logList{Files: []logFile{}}
	f, err := dir.Open(".")
	if err != nil {
		return list, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return list, err
	}
	var longNames map[string]string
	for _, entry := range entries {
		h, ok := parseLogName(entry.Name())
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		if h.TaskName[0] == '!' {
			if longNames == nil {
				longNames = make(map[string]string)
				for _, row := range tasks.Snapshot() {
					longNames[logStem(row.FullName)] = row.FullName
				}
			}
			h.TaskName = longNames[h.TaskName]
		}
		if h.TaskName == "" || !strings.HasPrefix(h.TaskName, prefix) {
			continue
		}
		info, err := dir.Lstat(entry.Name())
		if err != nil || !regularLog(info) {
			continue
		}
		h.FileSize = info.Size()
		list.Files = append(list.Files, h)
	}
	slices.SortFunc(list.Files, func(a, b logFile) int { return strings.Compare(a.FileName, b.FileName) })
	return list, nil
}

func (s *server) serveLogs(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	a := get(s.attempts, r.PathValue("id"))
	var tasks *run.Attempt
	if a != nil {
		tasks = a.tasks
	}
	s.mu.Unlock()
	if s.journal.broken() {
		writeResponse(w, nil, errWrite)
		return
	}
	if a == nil {
		writeResponse(w, nil, missing("session attempt"))
		return
	}
	name := r.PathValue("name")
	if name != "" && !validLogName(name) {
		writeResponse(w, nil, errors.New("invalid log file name"))
		return
	}
	var dir *os.Root
	var err error
	if s.logRoot != nil && tasks != nil {
		dir, err = s.logDirectory(a, false)
	}
	if dir != nil {
		defer dir.Close()
	}
	unavailable := &apiError{500, "cannot read task logs"}
	if err != nil && !os.IsNotExist(err) {
		writeResponse(w, nil, unavailable)
		return
	}
	if name == "" {
		list := logList{Files: []logFile{}}
		if dir != nil {
			list, err = listLogs(dir, tasks, r.URL.Query().Get("task"))
			if err != nil {
				writeResponse(w, nil, unavailable)
				return
			}
		}
		writeResponse(w, list, nil)
		return
	}
	notFound := &apiError{404, "Log file not found"}
	if _, ok := parseLogName(name); !ok || dir == nil {
		writeResponse(w, nil, notFound)
		return
	}
	info, err := dir.Lstat(name)
	if err != nil || !regularLog(info) {
		writeResponse(w, nil, notFound)
		return
	}
	file, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		writeResponse(w, nil, unavailable)
		return
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		writeResponse(w, nil, notFound)
		return
	}
	// A running file can grow: serve a finite snapshot without buffering it.
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	io.CopyN(w, file, info.Size())
}
