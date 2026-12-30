package server

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

type publication struct {
	from     time.Time
	clear    map[string]bool
	clearAll bool
}

func publicationOptions(q url.Values) (publication, error) {
	p := publication{from: time.Now()}
	for key, values := range q {
		if key != "clear_schedule" && len(values) != 1 {
			return p, fmt.Errorf("expected one %s", key)
		}
		switch key {
		case "project", "revision":
		case "schedule_from":
			if values[0] != "" {
				t, err := schedule.ParseISOTime(values[0], schedule.UploadInstant)
				if err != nil {
					return p, errors.New("invalid schedule_from: expected an ISO instant")
				}
				p.from = t.Clock
			}
		case "clear_schedule":
			p.clear = make(map[string]bool, len(values))
			for _, name := range values {
				p.clear[name] = true
			}
		case "clear_schedule_all":
			switch values[0] {
			case "true":
				p.clearAll = true
			case "false":
			default:
				return p, errors.New("clear_schedule_all expects true or false")
			}
		default:
			return p, fmt.Errorf("unsupported project option %q", key)
		}
	}
	return p, nil
}

func (p publication) validate(flows []workflow.Workflow) error {
	if len(p.clear) == 0 {
		return nil
	}
	found := 0
	for _, flow := range flows {
		if p.clear[flow.Name] {
			found++
		}
	}
	if found != len(p.clear) {
		return errors.New("clear_schedule workflow does not exist in the new revision")
	}
	return nil
}

// The cursor belongs to a workflow name, not to any particular revision.
// Only a timer admission (including an existing ordinary attempt) moves last.
type scheduled struct {
	id       id
	def      *definition
	next     schedule.Slot
	last     time.Time
	disabled *time.Time
	created  time.Time
}

// Publish together with the new definitions under mu. A removed schedule's
// ID can never address a different schedule, even if the name is reused.
func (s *server) publishSchedules(p *project, r *revision, opts publication, saved []cursor) error {
	old := p.schedules
	p.schedules = make(map[string]*scheduled)
	for _, d := range r.flows {
		cal := d.flow.Schedule
		if cal == nil {
			continue
		}
		row := old[d.Name]
		if row == nil {
			row = &scheduled{id: nextID(len(s.schedules)), created: r.CreatedAt}
			s.schedules = append(s.schedules, row)
		} else {
			delete(old, d.Name)
			if opts.clearAll || opts.clear[d.Name] {
				row.last = time.Time{}
			}
		}
		row.def = d
		if saved != nil {
			if len(saved) == 0 || row.id != saved[0].ID {
				return errHistory
			}
			row.restore(saved[0])
			saved = saved[1:]
		} else if row.last.IsZero() {
			row.next = cal.First(opts.from)
		} else {
			row.next = cal.Next(row.last)
		}
		p.schedules[d.Name] = row
	}
	for _, removed := range old {
		s.dropSchedule(removed)
	}
	if len(saved) > 0 {
		return errHistory
	}
	return nil
}

// A dropped schedule never fires again and its ID is never reassigned.
func (s *server) dropSchedule(row *scheduled) {
	index, _ := strconv.Atoi(string(row.id))
	s.schedules[index-1] = nil
}

// Give other workflows and control requests a turn even for a long backlog.
// Never drop overdue periods just because a batch ended.
func (s *server) tick(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.schedules {
		if row == nil || row.disabled != nil {
			continue
		}
		for n := 0; n < 100 && !row.next.Finished() && !row.next.Run.After(at); n++ {
			if s.journal.broken() || s.fire(row, at) != nil {
				return
			}
		}
	}
}

func (s *server) fire(row *scheduled, at time.Time) error {
	var admitted *attempt
	d, slot := row.def, row.next
	cal := d.flow.Schedule
	key := d.key(slot.Time)
	switch {
	case cal.SkipDelayedBy != nil && at.After(slot.Run.Add(*cal.SkipDelayedBy)):
		// Skipped periods are not executions.
	case cal.SkipOnOvertime && s.active[key.workflowKey] > 0:
	case d.flow.Root.Size() > s.settings.MaxWorkflowTasks || s.capacity(1) != nil:
		row.next.Run = at.UTC().Truncate(time.Second).Add(10 * time.Minute)
		return s.journal.commit(change{Cursor: row.cursor()})
	default:
		if sess := s.byKey[key]; sess == nil || sess.byName[""] == nil {
			admitted = s.reserve(d, slot.Time, "", &config.Object{}, row.last)
		}
		row.last = slot.Time
	}
	row.next = cal.Next(slot.Time)
	if admitted != nil {
		return s.admit(admitted, nil, nil, row.cursor(), slot.Run)
	}
	return s.journal.commit(change{Cursor: row.cursor()})
}
