package server

import (
	"net/http"
	"strings"
	"time"
)

func (s *server) kill(r *http.Request) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := get(s.attempts, r.PathValue("id"))
	if a == nil {
		return nil, missing("session attempt id=" + r.PathValue("id"))
	}
	// Like AttemptResource, return the snapshot from before the request.
	// Another request during drain sees the flag but need not write again.
	before := a.info
	if !before.Done && before.CancelRequested {
		return before, nil
	}
	_, ok, err := s.cancel(a, time.Time{})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &apiError{409, "Session attempt already killed or finished"}
	}
	return before, nil
}

// Lock order is site -> attempt -> journal, also used by require>. A delayed
// backfill has no tasks to flag. Never signal a dependent or a whole session.
func (s *server) cancel(a *attempt, cutoff time.Time) ([]string, bool, error) {
	if a.tasks == nil {
		return nil, false, nil
	}
	stop := s.executing[a]
	// A disabled executor never starts the attempt, and a disabled local
	// agent never finishes a queued task. Java still records the kill
	// request and leaves the attempt running.
	hold := s.settings.DisableExecutor || s.settings.DisableLocalAgent
	if stop == nil && !hold {
		return nil, false, nil
	}
	ids, ok, err := a.tasks.RequestCancel(cutoff, func() error {
		return s.journal.commit(change{Cancel: a.info.ID})
	})
	if ok {
		a.info.CancelRequested = true
		if stop != nil && !s.settings.DisableLocalAgent {
			stop()
		}
	}
	return ids, ok, err
}

func (s *server) reap(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for a := range s.executing {
		if s.journal.broken() || s.ctx.Err() != nil {
			return
		}
		s.expire(a, at)
	}
}

func (s *server) expire(a *attempt, at time.Time) {
	if a.info.CancelRequested {
		return
	}
	var cutoff time.Time
	if !a.info.CreatedAt.Before(at.Add(-s.timeouts.attempt)) {
		cutoff = at.Add(-s.timeouts.task)
		if a.info.CreatedAt.After(cutoff) {
			return // no task can have started before admission
		}
	}
	ids, ok, err := s.cancel(a, cutoff)
	if err != nil || !ok {
		return // a failed commit trips the journal's shutdown fence
	}
	message := "Workflow execution timeout"
	if len(ids) != 0 {
		message = "Task execution timeout: " + strings.Join(ids, ",")
	}
	s.notifyTimeout(a, message)
}
