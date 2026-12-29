package server

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

type backfillRequest struct {
	FromTime    apiInstant `json:"fromTime"`
	AttemptName *string    `json:"attemptName"`
	Count       *int       `json:"count,omitempty"`
	DryRun      *bool      `json:"dryRun"`
}

type backfillResult struct {
	ID       id            `json:"id"`
	Project  ref           `json:"project"`
	Workflow ref           `json:"workflow"`
	Attempts []attemptInfo `json:"attempts"`
}

func (s *server) backfill(r *http.Request) (any, error) {
	var req backfillRequest
	if err := readJSON(r, &req); err != nil {
		return nil, err
	}
	if req.FromTime.Time == nil || req.FromTime.Time.IsZero() || req.DryRun == nil || req.AttemptName == nil {
		return nil, errors.New("fromTime, dryRun and a valid attemptName are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.lookupSchedule(r)
	if err != nil {
		return nil, err
	}
	// Java binds the required fields before lookup, then validates the
	// attempt against the resolved schedule.
	name := *req.AttemptName
	if name == "" || len(name) > 255 {
		return nil, errors.New("fromTime, dryRun and a valid attemptName are required")
	}
	if req.Count != nil && *req.Count < 0 {
		return nil, errors.New("count must be nonnegative")
	}
	d := row.def
	cal := d.flow.Schedule
	var times []time.Time
	for slot := cal.First(*req.FromTime.Time); slot.Time.Before(row.next.Time) && (req.Count == nil || len(times) < *req.Count); slot = cal.Next(slot.Time) {
		if len(times) == maxScheduleSteps {
			return nil, fmt.Errorf("backfill exceeds %d periods; specify a smaller --count", maxScheduleSteps)
		}
		times = append(times, slot.Time)
	}
	if req.Count != nil && len(times) != *req.Count {
		return nil, fmt.Errorf("count is set to %d but there are only %d attempts until the next schedule time", *req.Count, len(times))
	}
	// Check the entire interval, even on a dry run. A conflict on the last
	// day must not allow any earlier commands to escape.
	for _, when := range times {
		if sess := s.byKey[d.key(when)]; sess != nil && sess.byName[name] != nil {
			return nil, &apiError{409, fmt.Sprintf("Attempt of project id=%s workflow=%s instant=%s attempt name=%s already exists", d.Project.ID, d.Name, when.UTC().Format(time.RFC3339), name)}
		}
	}
	result := backfillResult{row.id, d.Project, d.ref, make([]attemptInfo, len(times))}
	if len(times) == 0 {
		return result, nil
	}
	if *req.DryRun {
		for i, when := range times {
			result.Attempts[i] = attemptInfo{attemptSummary: attemptSummary{ID: "0", RetryName: req.AttemptName, Params: &config.Object{}, CreatedAt: now()}, Status: "running", Project: d.Project, Workflow: d.ref, SessionID: "0", SessionUUID: uuid(), SessionTime: when.Format(stamp)}
		}
		return result, nil
	}
	if d.flow.Root.Size() > s.settings.MaxWorkflowTasks {
		return nil, errors.New("too many workflow tasks")
	}
	if err := s.capacity(len(times)); err != nil {
		return nil, err
	}
	// The first predecessor can be manual, failed, or from a different
	// revision. Subsequent periods refer to the preceding reservation.
	firstKey := d.key(times[0])
	var executed time.Time
	for key, sess := range s.byKey {
		if key.workflowKey == firstKey.workflowKey && key.second < firstKey.second && (executed.IsZero() || key.second > executed.Unix()) {
			executed = sess.last().when
		}
	}
	var first, prev *attempt
	var batch []reservation
	if s.journal.store != nil {
		batch = make([]reservation, len(times))
	}
	for i, when := range times {
		a := s.reserve(d, when, name, &config.Object{}, executed)
		if batch != nil {
			batch[i].Info = a.info
		}
		if prev == nil {
			first = a
		} else {
			if batch != nil {
				batch[i].WaitFor = prev.session.id
			}
			prev.session.waiting = append(prev.session.waiting, a)
		}
		result.Attempts[i] = a.info
		prev, executed = a, when
	}
	// schedule.enabled also controls Java's delayed-attempt worker. Disabling
	// a single row, in contrast, only suppresses automatic timer submissions.
	if err := s.journal.commit(change{Admit: batch}); err != nil {
		return nil, err
	}
	if !s.settings.DisableScheduler {
		s.launch(first, false)
	}
	return result, nil
}
