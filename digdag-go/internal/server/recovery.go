package server

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// Publication includes every replacement cursor. A timer moves one cursor
// and optionally admits an attempt in the same record. A backfill reserves
// its entire chain in one record, separate from each delayed dispatch.
type change struct {
	Sequence int64
	Revision *published `json:",omitempty"`
	Secret   *sealed    `json:",omitempty"`
	// A separate record: an older binary rejects it instead of keeping
	// the deleted value.
	SecretDeleted *secretRef `json:",omitempty"`
	// Also separate: an older binary must not resurrect a deleted project.
	ProjectDeleted *deletion     `json:",omitempty"`
	Cursor         *cursor       `json:",omitempty"`
	Admit          []reservation `json:",omitempty"`
	Execution      string        `json:",omitempty"`
	Begin          *dispatch     `json:",omitempty"`
	Task           *progress     `json:",omitempty"`
	Cancel         id            `json:",omitempty"`
	Finish         *completion   `json:",omitempty"`
}

type published struct {
	Project, Revision string
	Created           time.Time
	Archive           []byte
	ArchiveType       string         `json:",omitempty"`
	ArchivePath       string         `json:",omitempty"`
	ArchiveMD5        []byte         `json:",omitempty"`
	Local             *localRevision `json:",omitempty"`
	Schedules         []cursor
	// StrictZones marks a revision published under the current timezone
	// rules. Older journal records omit it, so archive call> can still
	// restore a previously accepted host name such as EST.
	StrictZones bool `json:",omitempty"`
}

type sealed struct {
	Project    id
	Key        string
	Ciphertext []byte
}

type secretRef struct {
	Project id
	Key     string
}

type deletion struct {
	Project id
	At      time.Time
}

type cursor struct {
	ID       id
	Next     schedule.Slot
	Last     time.Time
	Disabled *time.Time
}

func (row *scheduled) cursor() *cursor {
	return &cursor{row.id, row.next, row.last, row.disabled}
}

func (row *scheduled) restore(c cursor) {
	row.next, row.last, row.disabled = c.Next, c.Last, c.Disabled
	// JSON preserves the offset, not the IANA rules for the next transition.
	row.next.Time = row.next.Time.In(row.def.flow.Location)
}

type reservation struct {
	Info    attemptInfo
	Initial *run.RootBlock `json:",omitempty"` // nil for a delayed backfill
	Resume  *resume        `json:",omitempty"`
	WaitFor id             `json:",omitempty"`
}

type dispatch struct {
	Attempt id
	Initial run.RootBlock
}

type progress struct {
	Attempt id
	Event   run.TaskEvent
}

type completion struct {
	Attempt id
	At      time.Time
	Success bool
}

func (s *server) restore(c change) error {
	switch {
	case c.Revision != nil:
		v := c.Revision
		var flows []workflow.Workflow
		if v.Local != nil {
			if s.settings.Scheduler == nil || s.settings.Scheduler.Dir != v.Local.Dir {
				return errors.New("scheduler history requires the original --project directory and scheduler mode")
			}
			if v.Project != "default" || v.Revision != s.nextLocalRevision() || v.Archive != nil || v.Schedules == nil {
				return errHistory
			}
			var err error
			flows, err = v.Local.restore()
			if err != nil {
				return errHistory
			}
		} else {
			if s.settings.Scheduler != nil {
				return errors.New("archive server history cannot be opened by scheduler")
			}
			if v.ArchiveType != "" {
				if s.archiveStore == nil || s.archiveKind != v.ArchiveType || v.ArchivePath == "" {
					return errors.New("object archive history requires the original archive settings")
				}
				if v.ArchiveType == "gcs" && len(v.ArchiveMD5) != md5.Size {
					return errHistory
				}
				data, err := s.archiveStore.get(v.ArchivePath)
				if err != nil {
					return fmt.Errorf("%s archive: %w", s.archiveKind, err)
				}
				// New publications pin the uploaded bytes. A record from
				// before that digest still restores whatever the key returns.
				if len(v.ArchiveMD5) > 0 {
					sum := md5.Sum(data)
					if !bytes.Equal(sum[:], v.ArchiveMD5) {
						return errHistory
					}
				}
				v.Archive = data
			}
			dir, err := workspace(v.Archive)
			if err != nil {
				return errHistory
			}
			defer os.RemoveAll(dir)
			flows, err = workflow.RestoreProject(dir)
			if err != nil || len(flows) == 0 {
				return errHistory
			}
		}
		p, r, err := s.addRevision(v, flows)
		if err != nil {
			return errHistory
		}
		return s.publishSchedules(p, r, publication{}, v.Schedules)
	case c.Secret != nil:
		v := c.Secret
		p := get(s.projects, string(v.Project))
		if p == nil || p.deletedAt != nil {
			return errHistory
		}
		if s.secrets == nil {
			return errors.New("digdag.secret-encryption-key required for saved project secrets")
		}
		plain, err := s.secrets.Open(nil, nil, v.Ciphertext, []byte(string(p.ID)+":"+v.Key))
		if err != nil {
			return errors.New("check digdag.secret-encryption-key and stored project secrets")
		}
		clear(plain)
		p.secrets[v.Key] = v.Ciphertext
	case c.SecretDeleted != nil:
		v := c.SecretDeleted
		p := get(s.projects, string(v.Project))
		if p == nil || p.deletedAt != nil || p.secrets[v.Key] == nil {
			return errHistory
		}
		delete(p.secrets, v.Key)
	case c.ProjectDeleted != nil:
		v := c.ProjectDeleted
		p := get(s.projects, string(v.Project))
		if p == nil || p.deletedAt != nil {
			return errHistory
		}
		s.removeProject(p, v.At)
	case c.Begin != nil:
		a := get(s.attempts, string(c.Begin.Attempt))
		if a == nil || a.info.Done || a.tasks != nil || c.Begin.Initial.SLAAt != nil {
			return errHistory
		}
		return s.restoreTasks(a, c.Begin.Initial, nil)
	case c.Cancel != "":
		a := get(s.attempts, string(c.Cancel))
		if a == nil || a.info.Done || a.info.CancelRequested || a.tasks == nil || c.Task != nil || c.Finish != nil || len(c.Admit) != 0 {
			return errHistory
		}
		if _, ok, err := a.tasks.RequestCancel(time.Time{}, nil); err != nil || !ok {
			return errHistory
		}
		a.info.CancelRequested = true
	case c.Task != nil:
		a := get(s.attempts, string(c.Task.Attempt))
		if a == nil || a.info.Done || a.info.CancelRequested || a.tasks == nil {
			return errHistory
		}
		// A require> kick is one record, not a child submission followed
		// by an independently crashable update to the waiting parent.
		poll := c.Task.Event.Poll
		if len(c.Admit) != 0 {
			v := c.Admit[0]
			if len(c.Admit) != 1 || v.Initial == nil || v.WaitFor != "" || v.Resume != nil ||
				poll == nil || !poll.Kicked || poll.Finished != nil || v.Info.ID.number() != poll.AttemptID {
				return errHistory
			}
			if err := s.restoreAdmission(v, c.Execution); err != nil {
				return err
			}
		}
		if poll != nil && poll.AttemptID != 0 {
			target := get(s.attempts, strconv.FormatInt(poll.AttemptID, 10))
			if target == nil || target.info.SessionID.number() != poll.SessionID ||
				poll.Finished != nil && (!target.info.Done || target.tasks.OutcomeUnknown()) {
				return errHistory
			}
		}
		if b := c.Task.Event.Block; b != nil {
			s.observeIDs(*b)
		}
		return a.tasks.Restore(c.Task.Event)
	case c.Finish != nil:
		a := get(s.attempts, string(c.Finish.Attempt))
		if a == nil || a.info.Done || a.tasks == nil || a.info.CancelRequested && c.Finish.Success {
			return errHistory
		}
		s.complete(a, *c.Finish)
	case c.Cursor != nil || len(c.Admit) > 0:
		if c.Cursor != nil {
			row := get(s.schedules, string(c.Cursor.ID))
			if row == nil {
				return errHistory
			}
			row.restore(*c.Cursor)
		}
		for _, v := range c.Admit {
			if err := s.restoreAdmission(v, c.Execution); err != nil {
				return err
			}
		}
	default:
		return errHistory
	}
	return nil
}

func (s *server) restoreAdmission(v reservation, execution string) error {
	i := v.Info
	d := get(s.definitions, string(i.Workflow.ID))
	when, err := time.Parse(stamp, i.SessionTime)
	if err != nil || d == nil || d.Project != i.Project || d.ref != i.Workflow || i.ID != nextID(len(s.attempts)) || i.Done || i.CancelRequested || i.Params == nil {
		return errHistory
	}
	// Nothing admits an attempt of a deleted project. Reserved backfills
	// were admitted before the deletion record.
	if p := get(s.projects, string(d.Project.ID)); p == nil || p.deletedAt != nil {
		return errHistory
	}
	when = when.In(d.flow.Location)
	key := d.key(when)
	var name string
	if i.RetryName != nil {
		name = *i.RetryName
	}
	sess := s.byKey[key]
	if sess == nil {
		if i.SessionID != nextID(len(s.sessions)) || i.SessionUUID == "" || i.Index != 1 {
			return errHistory
		}
	} else if sess.id != i.SessionID || sess.uuid != i.SessionUUID || sess.byName[name] != nil || i.Index != len(sess.attempts)+1 {
		return errHistory
	}
	a := s.addAttempt(d, when, name, i)
	a.changedSettings = execution != s.journal.execution
	if v.WaitFor != "" {
		a.waitFor = get(s.sessions, string(v.WaitFor))
		if a.waitFor == nil || a.waitFor == a.session {
			return errHistory
		}
	}
	if v.Initial == nil {
		return nil
	}
	if (v.Initial.SLAAt != nil) != (d.flow.SLA != nil) {
		return errHistory
	}
	var reuse run.Reuse
	if v.Resume != nil {
		source := get(s.attempts, string(v.Resume.AttemptID))
		if source == nil || source.session != a.session || !source.info.Done {
			return errHistory
		}
		reuse, err = source.tasks.Select(v.Resume.From)
		if err != nil {
			return errHistory
		}
	}
	return s.restoreTasks(a, *v.Initial, reuse)
}

// Block allocations in parallel attempts need not commit in ID order.
func (s *server) observeIDs(b run.TaskBlock) {
	s.taskID.Store(max(s.taskID.Load(), b.Base+int64(b.Count)))
}

func (s *server) restoreTasks(a *attempt, b run.RootBlock, reuse run.Reuse) error {
	if b.Count != a.def.flow.Root.Size() || b.Base < 0 || b.SLAAt != nil && (a.def.flow.SLA == nil || b.SLAAt.IsZero()) {
		return errHistory
	}
	s.observeIDs(b.TaskBlock)
	a.tasks = run.NewAttempt(a.def.flow, reuse, &s.taskID, b)
	return nil
}

// Called only after the entire store, keys and listener have been validated.
// Restore active counts before releasing any delayed dependency. Completion
// can have committed just before a crash without committing the next Begin.
func (s *server) restart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.attempts {
		if a.info.Done {
			continue
		}
		if a.tasks == nil {
			if s.settings.DisableScheduler {
				continue
			}
			if a.waitFor != nil && a.waitFor.active > 0 {
				a.waitFor.waiting = append(a.waitFor.waiting, a)
				continue
			}
		}
		s.launch(a, true)
	}
}
