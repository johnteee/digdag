package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

// Session timestamps keep their workflow offset, including +00:00. Run and
// control timestamps are instants. Send snapshots, not pointers to live rows.
type scheduleInfo struct {
	ID               id         `json:"id"`
	Project          ref        `json:"project"`
	Workflow         ref        `json:"workflow"`
	NextRunTime      time.Time  `json:"nextRunTime"`
	NextScheduleTime string     `json:"nextScheduleTime"`
	DisabledAt       *time.Time `json:"disabledAt"`
}

type scheduleSummary struct {
	scheduleInfo
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type scheduleList struct {
	Schedules []scheduleInfo `json:"schedules"`
}

func (row *scheduled) info() scheduleInfo {
	return scheduleInfo{row.id, row.def.Project, row.def.ref, row.next.Run, row.next.Time.Format(stamp), row.disabled}
}

func (row *scheduled) summary() scheduleSummary {
	// RestModels.scheduleSummary exposes createdAt in both fields.
	return scheduleSummary{row.info(), row.created, row.created}
}

func (s *server) lookupSchedule(r *http.Request) (*scheduled, error) {
	key := r.PathValue("id")
	row := get(s.schedules, key)
	if row == nil {
		return nil, missing("schedule id=" + key)
	}
	return row, nil
}

func (s *server) getSchedule(r *http.Request) (any, error) {
	row, err := s.lookupSchedule(r)
	if err != nil {
		return nil, err
	}
	return row.info(), nil
}

func (s *server) listSchedules(r *http.Request) (any, error) {
	q := r.URL.Query()
	var last int
	if raw := q.Get("last_id"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return nil, errors.New("invalid last_id")
		}
		last = n
	}
	project := r.PathValue("id")
	rows := []scheduleInfo{}
	if project != "" {
		p, err := s.liveProject(project)
		if err != nil {
			return nil, err
		}
		// An exact lookup is not a paginated list.
		if q.Has("workflow") {
			if row := p.schedules[q.Get("workflow")]; row != nil {
				rows = append(rows, row.info())
			}
			return scheduleList{rows}, nil
		}
	}
	// Schedule pages are ascending and exclusive, unlike attempt history.
	for i := last; i < len(s.schedules) && len(rows) < 100; i++ {
		row := s.schedules[i]
		if row == nil || project != "" && string(row.def.Project.ID) != project {
			continue
		}
		rows = append(rows, row.info())
	}
	return scheduleList{rows}, nil
}

func localOrInstant(raw string, zone *time.Location) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.In(zone), nil
	}
	if len(raw) == 16 {
		raw += ":00"
	}
	wall, err := time.Parse("2006-01-02T15:04:05", raw)
	if err != nil {
		return time.Time{}, errors.New("expected an ISO local time or instant")
	}
	return schedule.LocalTime(wall, zone), nil
}

func (s *server) disable(r *http.Request) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.lookupSchedule(r)
	if err != nil {
		return nil, err
	}
	t := now()
	row.disabled = &t
	return row.summary(), s.journal.commit(change{Cursor: row.cursor()})
}

func (s *server) enable(r *http.Request) (any, error) {
	var req struct {
		SkipSchedule bool    `json:"skipSchedule"`
		NextTime     *string `json:"nextTime"`
	}
	if r.ContentLength != 0 {
		if err := readJSON(r, &req); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.lookupSchedule(r)
	if err != nil {
		return nil, err
	}
	if req.SkipSchedule {
		at := time.Now()
		if req.NextTime != nil {
			at, err = localOrInstant(*req.NextTime, row.def.flow.Location)
			if err != nil {
				return nil, err
			}
		}
		if err := row.advance(at, 0, nil); err != nil {
			return nil, err
		}
	}
	row.disabled = nil
	return row.summary(), s.journal.commit(change{Cursor: row.cursor()})
}

type skipRequest struct {
	Count       *int       `json:"count,omitempty"`
	FromTime    *time.Time `json:"fromTime,omitempty"`
	NextTime    *string    `json:"nextTime,omitempty"`
	NextRunTime *time.Time `json:"nextRunTime,omitempty"`
	DryRun      *bool      `json:"dryRun"`
}

func (s *server) skip(r *http.Request) (any, error) {
	var req skipRequest
	if err := readJSON(r, &req); err != nil {
		return nil, err
	}
	if req.DryRun == nil || req.NextTime == nil && (req.Count == nil || req.FromTime == nil) {
		return nil, errors.New("dryRun and either nextTime or (fromTime and count) are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.lookupSchedule(r)
	if err != nil {
		return nil, err
	}
	var at time.Time
	var count int
	if req.NextTime != nil {
		at, err = localOrInstant(*req.NextTime, row.def.flow.Location)
		if err != nil {
			return nil, err
		}
	} else {
		at, count = *req.FromTime, *req.Count
	}
	preview := *row
	if err := preview.advance(at, count, req.NextRunTime); err != nil {
		return nil, err
	}
	if !*req.DryRun {
		if err := s.journal.commit(change{Cursor: preview.cursor()}); err != nil {
			return nil, err
		}
		*row = preview
	}
	return preview.summary(), nil
}

// Bound the work done under the publication lock, including dry runs.
const maxScheduleSteps = 10000

func (row *scheduled) advance(at time.Time, count int, runAt *time.Time) error {
	if count < 0 || count > maxScheduleSteps {
		return errors.New("invalid schedule skip count")
	}
	cal := row.def.flow.Schedule
	next := cal.First(at)
	for i := 0; i < count && !next.Finished(); i++ {
		next = cal.Next(next.Time)
	}
	if !next.Time.After(row.next.Time) {
		return &apiError{409, "Specified time to skip schedules is already past"}
	}
	if runAt != nil {
		next.Run = runAt.UTC().Truncate(time.Second)
	}
	row.next = next
	return nil
}
