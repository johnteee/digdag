package server

import (
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (o Command) logs(c client, args []string, disableDirect bool, out io.Writer) error {
	id := args[0]
	var prefix string
	query := url.Values{}
	if len(args) == 2 {
		prefix = args[1]
		query.Set("task", prefix)
	}
	if disableDirect {
		query.Set("direct_download", "false")
	}
	path := "logs/" + id + "/files"
	listPath := path
	if len(query) > 0 {
		listPath += "?" + query.Encode()
	}
	seen := make(map[string]logPosition)
	delay := 500 * time.Millisecond
	for {
		// Check completion first so the last list includes output written
		// between the previous poll and the terminal state transition.
		finished := !o.Follow
		if !finished {
			var err error
			finished, err = c.logsFinished(id, prefix)
			if err != nil {
				return err
			}
		}
		var list logList
		if err := c.get(listPath, &list); err != nil {
			return err
		}
		orderLogs(list.Files)
		for _, h := range list.Files {
			pos, ok := seen[h.FileName]
			if ok && pos.size == h.FileSize {
				continue
			}
			if !validLogName(h.FileName) || h.FileSize < pos.size {
				return errors.New("invalid or replaced task log")
			}
			// Never follow direct.url, even if a different server provides
			// one. Credentials stay on the selected loopback endpoint.
			err := c.get(path+"/"+url.PathEscape(h.FileName), func(r io.Reader) error {
				return pos.show(r, out, o.Verbose)
			})
			if err != nil {
				return err
			}
			pos.size = h.FileSize
			seen[h.FileName] = pos
			delay = 500 * time.Millisecond
		}
		if finished {
			return nil
		}
		time.Sleep(delay)
		delay = min(delay*2, 10*time.Second)
	}
}

func (c client) logsFinished(id, prefix string) (bool, error) {
	var attempt struct{ Done bool }
	if err := c.get("attempts/"+id, &attempt); err != nil {
		return false, err
	}
	if attempt.Done || prefix == "" {
		return attempt.Done, nil
	}
	var list struct {
		Tasks []struct{ FullName, State string }
	}
	if err := c.get("attempts/"+id+"/tasks", &list); err != nil {
		return false, err
	}
	for _, t := range list.Tasks {
		if strings.HasPrefix(t.FullName, prefix) {
			switch t.State {
			case "blocked", "ready", "queued", "retry_waiting", "group_retry_waiting", "running":
				return false, nil
			}
		}
	}
	return true, nil
}

// Like TaskLogWatcher, show all files for a task together, starting with
// the earliest group. Use the filename's finer clock for same-second ties.
func orderLogs(files []logFile) {
	if len(files) < 2 {
		return
	}
	first := make(map[string]time.Time)
	for _, f := range files {
		when := f.FileTime
		if suffix, ok := strings.CutPrefix(f.FileName, f.TaskName+"@"); ok && len(suffix) >= 16 {
			if ns, err := strconv.ParseUint(suffix[8:16], 16, 32); err == nil && ns < 1e9 {
				when = when.Add(time.Duration(ns))
			}
		}
		if old, ok := first[f.TaskName]; !ok || when.Before(old) {
			first[f.TaskName] = when
		}
	}
	slices.SortFunc(files, func(a, b logFile) int {
		if n := first[a.TaskName].Compare(first[b.TaskName]); n != 0 {
			return n
		}
		if n := strings.Compare(a.TaskName, b.TaskName); n != 0 {
			return n
		}
		return strings.Compare(a.FileName, b.FileName)
	})
}

var logLevel = regexp.MustCompile(`^[0-9: +.\-]*\[([A-Za-z]+)\]`)
var unfinishedLevel = regexp.MustCompile(`^[0-9: +.\-]*(?:\[[A-Za-z]*)?$`)

type logPosition struct {
	size, offset    int64 // compressed size at listing; uncompressed bytes already consumed
	hidden, partial bool
}

func (p *logPosition) show(r io.Reader, out io.Writer, verbose bool) error {
	gz, err := gzip.NewReader(r)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return nil // writer has not finished the gzip header yet
	}
	if err != nil {
		return err
	}
	defer gz.Close()
	if p.offset != 0 {
		if _, err := io.CopyN(io.Discard, gz, p.offset); err != nil {
			return err
		}
	}
	// A command can emit arbitrarily long or unterminated lines. Stream
	// fragments and retain the level across continuations and live polls.
	reader := bufio.NewReader(gz)
	for {
		line, err := reader.ReadSlice('\n')
		if len(line) > 0 {
			if !verbose && !p.partial {
				// A poll can end in the middle of "[DEBUG]". Revisit
				// that prefix before deciding whether to show the line.
				if err == io.ErrUnexpectedEOF && unfinishedLevel.Match(line) {
					return nil
				}
				if m := logLevel.FindSubmatch(line); m != nil {
					switch strings.ToUpper(string(m[1])) {
					case "DEBUG", "TRACE":
						p.hidden = true
					case "INFO", "WARN", "ERROR":
						p.hidden = false
					}
				}
			}
			p.offset += int64(len(line))
			p.partial = line[len(line)-1] != '\n'
			if !p.hidden {
				if _, err := out.Write(line); err != nil {
					return err
				}
			}
		}
		switch err {
		case nil, bufio.ErrBufferFull:
			continue
		case io.ErrUnexpectedEOF:
			return nil // a growing or interrupted gzip member
		case io.EOF:
			if p.partial && !p.hidden {
				p.partial = false
				_, err := io.WriteString(out, "\n")
				return err
			}
			return nil
		default:
			return err
		}
	}
}
