package server

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Java displays Instants in the client's zone but keeps the session offset.
func historyTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Local().Format(instantFormat)
}

func (c client) javaHistory(out io.Writer, action, path string, args []string) error {
	switch action {
	case "attempt":
		var a attemptInfo
		if err := c.get(path, &a); err != nil {
			return err
		}
		return printAttempt(out, &a)
	case "attempts":
		var page struct{ Attempts []attemptInfo }
		if err := c.get(path, &page); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "Session attempts:"); err != nil {
			return err
		}
		if len(page.Attempts) == 0 {
			fmt.Fprintln(os.Stderr, "Use `digdag-go start` to start a session.")
		}
		for i := range slices.Backward(page.Attempts) {
			if err := printAttempt(out, &page.Attempts[i]); err != nil {
				return err
			}
		}
		return nil
	case "sessions":
		// GET /api/sessions/{id} is a single object; lists stay collections.
		if strings.HasPrefix(path, "sessions/") && !strings.Contains(path, "?") {
			var s sessionInfo
			if err := c.get(path, &s); err != nil {
				return err
			}
			return printSession(out, &s)
		}
		var page struct{ Sessions []sessionInfo }
		if err := c.get(path, &page); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "Sessions:"); err != nil {
			return err
		}
		if len(page.Sessions) == 0 {
			fmt.Fprintln(os.Stderr, "Use `digdag-go start` to start a session.")
		}
		for i := range slices.Backward(page.Sessions) {
			if err := printSession(out, &page.Sessions[i]); err != nil {
				return err
			}
		}
		return nil
	}
	// Use the wire data, including arbitrary operator state, not the Go
	// scheduler's narrower retry state. Keep the order of configuration keys.
	var page struct {
		Tasks []struct {
			ID                                             id
			FullName, State                                string
			ParentID                                       *id
			Upstreams                                      []id
			StartedAt, UpdatedAt                           *time.Time
			Config, ExportParams, StoreParams, StateParams config.Object
		}
	}
	if err := c.get(path, &page); err != nil {
		return err
	}
	if len(page.Tasks) == 0 {
		// Some servers return an empty list even for a missing attempt.
		if err := c.get("attempts/"+args[0], &attemptInfo{}); err != nil {
			return err
		}
	}
	for i := range page.Tasks {
		t := &page.Tasks[i]
		if t.ID == "" || t.FullName == "" || t.State == "" || t.UpdatedAt == nil {
			return errors.New("invalid task response")
		}
		parent := id("null")
		if t.ParentID != nil {
			parent = *t.ParentID
		}
		var upstreams strings.Builder
		for j, up := range t.Upstreams {
			if j != 0 {
				upstreams.WriteString(", ")
			}
			upstreams.WriteString(string(up))
		}
		var fields [4]string
		for j, obj := range [...]*config.Object{&t.Config, &t.ExportParams, &t.StoreParams, &t.StateParams} {
			text, err := config.OperatorJSON(obj)
			if err != nil {
				return err
			}
			fields[j] = text
		}
		if _, err := fmt.Fprintf(out, "   id: %s\n   name: %s\n   state: %s\n   started: %s\n   updated: %s\n   config: %s\n   parent: %s\n   upstreams: [%s]\n   export params: %s\n   store params: %s\n   state params: %s\n\n",
			t.ID, t.FullName, t.State, historyTime(t.StartedAt), historyTime(t.UpdatedAt), fields[0], parent, upstreams.String(), fields[1], fields[2], fields[3]); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(out, "%d entries.\n", len(page.Tasks))
	return err
}

func printAttemptHeader(out io.Writer, a *attemptInfo, heading string) error {
	when, err := time.Parse(time.RFC3339, a.SessionTime)
	if err != nil || a.Params == nil || a.ID == "" || a.SessionID == "" || a.CreatedAt.IsZero() {
		return errors.New("invalid attempt response")
	}
	params, err := config.OperatorJSON(a.Params)
	if err != nil {
		return err
	}
	name := ""
	if a.RetryName != nil {
		name = *a.RetryName
	}
	_, err = fmt.Fprintf(out, "%s  session id: %s\n  attempt id: %s\n  uuid: %s\n  project: %s\n  workflow: %s\n  session time: %s\n  retry attempt name: %s\n  params: %s\n  created at: %s\n",
		heading, a.SessionID, a.ID, a.SessionUUID, a.Project.Name, a.Workflow.Name, when.Format(instantFormat), name, params, historyTime(&a.CreatedAt))
	return err
}

func printAttempt(out io.Writer, a *attemptInfo) error {
	if err := printAttemptHeader(out, a, ""); err != nil {
		return err
	}
	status := "running"
	switch {
	case a.Success:
		status = "success"
	case a.Done && a.CancelRequested:
		status = "killed"
	case a.Done:
		status = "error"
	}
	_, err := fmt.Fprintf(out, "  finished at: %s\n  kill requested: %t\n  status: %s\n\n",
		historyTime(a.FinishedAt), a.CancelRequested, status)
	return err
}

type sessionInfo struct {
	ID          id              `json:"id"`
	SessionUUID string          `json:"sessionUuid"`
	Project     ref             `json:"project"`
	Workflow    ref             `json:"workflow"`
	SessionTime string          `json:"sessionTime"`
	LastAttempt *attemptSummary `json:"lastAttempt"`
}

func printSession(out io.Writer, s *sessionInfo) error {
	when, err := time.Parse(time.RFC3339, s.SessionTime)
	if err != nil || s.ID == "" || s.SessionUUID == "" || s.Project.Name == "" || s.Workflow.Name == "" {
		return errors.New("invalid session response")
	}
	attemptID, retry, params, created, status := "", "", "", "", "pending"
	kill := false
	if a := s.LastAttempt; a != nil {
		if a.ID == "" || a.Params == nil || a.CreatedAt.IsZero() {
			return errors.New("invalid session response")
		}
		attemptID = string(a.ID)
		if a.RetryName != nil {
			retry = *a.RetryName
		}
		params, err = config.OperatorJSON(a.Params)
		if err != nil {
			return err
		}
		created = historyTime(&a.CreatedAt)
		kill = a.CancelRequested
		// ShowSession reports a finished failure as error, including a kill.
		switch {
		case a.Success:
			status = "success"
		case a.Done:
			status = "error"
		default:
			status = "running"
		}
	}
	_, err = fmt.Fprintf(out, "  session id: %s\n  attempt id: %s\n  uuid: %s\n  project: %s\n  workflow: %s\n  session time: %s\n  retry attempt name: %s\n  params: %s\n  created at: %s\n  kill requested: %t\n  status: %s\n\n",
		s.ID, attemptID, s.SessionUUID, s.Project.Name, s.Workflow.Name, when.Format(instantFormat), retry, params, created, kill, status)
	return err
}
