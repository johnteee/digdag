package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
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

// Java matches the filename, so a prefix can extend past the task into
// the timestamp. Also match the original task when Go shortened its name.
func (h *logFile) matches(prefix string, tasks *run.Attempt, longNames *map[string]string) bool {
	if h.TaskName[0] != '!' {
		return strings.HasPrefix(h.FileName, prefix)
	}
	if *longNames == nil {
		*longNames = make(map[string]string)
		if tasks != nil {
			for _, row := range tasks.Snapshot() {
				(*longNames)[logStem(row.FullName)] = row.FullName
			}
		}
	}
	h.TaskName = (*longNames)[h.TaskName]
	return h.TaskName != "" && (strings.HasPrefix(h.TaskName, prefix) || strings.HasPrefix(h.FileName, prefix))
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
		if !h.matches(prefix, tasks, &longNames) {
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
	if !bindPathID(r, 64) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	name := r.PathValue("name")
	if strings.Contains(name, ";") {
		path := r.URL.EscapedPath()
		name = pathSegment(path[strings.LastIndexByte(path, '/')+1:])
		if name == "" { // A parameter without a filename is not a list request.
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}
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
		writeResponse(w, nil, missing("session attempt id="+r.PathValue("id")))
		return
	}
	if name != "" && !validLogName(name) {
		writeResponse(w, nil, errors.New("invalid log file name"))
		return
	}
	var q url.Values
	var err error
	if name == "" {
		q, err = lookupQuery(r)
		if err != nil {
			writeResponse(w, nil, err)
			return
		}
	}
	unavailable := &apiError{500, "cannot read task logs"}
	notFound := &apiError{404, "Log file not found"}
	if s.logStore != nil {
		s.serveRemoteLogs(w, q, a, tasks, name, unavailable, notFound)
		return
	}
	var dir *os.Root
	if s.logRoot != nil && tasks != nil {
		dir, err = s.logDirectory(a, false)
	}
	if dir != nil {
		defer dir.Close()
	}
	if err != nil && !os.IsNotExist(err) {
		writeResponse(w, nil, unavailable)
		return
	}
	if name == "" {
		list := logList{Files: []logFile{}}
		if dir != nil {
			list, err = listLogs(dir, tasks, q.Get("task"))
			if err != nil {
				writeResponse(w, nil, unavailable)
				return
			}
		}
		writeResponse(w, list, nil)
		return
	}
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

func (s *server) serveRemoteLogs(w http.ResponseWriter, q url.Values, a *attempt, tasks *run.Attempt, name string, unavailable, notFound *apiError) {
	if tasks == nil {
		if name == "" {
			writeResponse(w, logList{Files: []logFile{}}, nil)
			return
		}
		writeResponse(w, nil, notFound)
		return
	}
	prefix := s.logPrefix(a)
	if name == "" {
		objects, err := s.logStore.list(prefix)
		if err != nil {
			writeResponse(w, nil, unavailable)
			return
		}
		list := logList{Files: []logFile{}}
		direct := s.logDirect && (!q.Has("direct_download") || strings.EqualFold(q.Get("direct_download"), "true"))
		taskPrefix := q.Get("task")
		var longNames map[string]string
		for _, object := range objects {
			file, ok := strings.CutPrefix(object.Key, prefix)
			if !ok || !validLogName(file) {
				continue
			}
			h, ok := parseLogName(file)
			if !ok {
				continue
			}
			if !h.matches(taskPrefix, tasks, &longNames) {
				continue
			}
			h.FileSize = object.Size
			if direct {
				link, err := s.logStore.presignGet(object.Key, s.logExpiration)
				if err != nil {
					writeResponse(w, nil, unavailable)
					return
				}
				raw, err := json.Marshal(link)
				if err != nil {
					writeResponse(w, nil, unavailable)
					return
				}
				h.Direct = raw
			}
			list.Files = append(list.Files, h)
		}
		writeResponse(w, list, nil)
		return
	}
	if _, ok := parseLogName(name); !ok {
		writeResponse(w, nil, notFound)
		return
	}
	data, err := s.logStore.get(prefix + name)
	if errors.Is(err, errObjectMissing) {
		writeResponse(w, nil, notFound)
		return
	}
	if err != nil {
		writeResponse(w, nil, unavailable)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}
