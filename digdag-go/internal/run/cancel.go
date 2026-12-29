package run

import (
	"slices"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// RequestCancel serializes the decision with operator starts, generated trees
// and poll commits. A nonzero cutoff makes it conditional on a task timeout.
// Only flags change while the scheduler still owns the graph.
func (a *Attempt) RequestCancel(cutoff time.Time, save func() error) ([]string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var expired []string
	pending := false
	for _, r := range a.order {
		switch r.State {
		case "queued", "running", "retry_waiting", "group_retry_waiting":
			if r.StartedAt != nil && r.StartedAt.Before(cutoff) {
				expired = append(expired, r.ID)
			}
		case "blocked", "planned":
		default:
			continue
		}
		pending = true
	}
	if !pending || !cutoff.IsZero() && len(expired) == 0 {
		return nil, false, nil
	}
	if save != nil {
		if err := save(); err != nil {
			return nil, false, err
		}
	}
	a.canceled = true
	for _, r := range a.order {
		switch r.State {
		case "blocked", "planned", "queued", "running", "retry_waiting", "group_retry_waiting":
			r.CancelRequested = true
		}
	}
	return expired, true, nil
}

// FinishInterrupted runs after worker drain, or during replay of the same Finish.
// A recorded command start without a result cannot establish which external
// effects happened, even when the OS confirms that the process has died.
func (a *Attempt) FinishInterrupted(at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.canceled {
		// Unknown outcomes stop dispatch without a user cancellation.
		// Actual unresolved starts already carry OUTCOME_UNKNOWN. Don't
		// leave queues, polls or pending retries live in a finished attempt.
		for _, r := range a.order {
			switch r.State {
			case "queued", "running", "planned", "retry_waiting", "group_retry_waiting":
				r.State, r.UpdatedAt, r.RetryAt = "canceled", at, nil
			}
		}
		return
	}
	// Rows are in creation order: parents and upstreams precede dependents.
	success := make(map[string]bool)
	for _, r := range a.order {
		if r.State == "success" {
			success[r.ID] = true
		}
		if !r.CancelRequested {
			continue
		}
		if r.State == "blocked" && (r.parent != nil && r.parent.State == "blocked" ||
			slices.ContainsFunc(r.Upstreams, func(id string) bool { return !success[id] })) {
			continue // downstream of a canceled task: flagged but never runnable
		}
		unknown := false
		if bqJobOperator(r.task.Operator) {
			// Stopping a local poll does not cancel the remote job.
			p := r.StateParams.PollState
			unknown = p != nil && !p.Job.Failed && (r.State == "running" ||
				p.Job.Submitted && (r.State == "queued" || r.State == "retry_waiting"))
		} else if r.State == "running" {
			switch r.task.Operator {
			case "sh", "py", "rb", "notify", "http", "http_call", "param_set", "param_get", "pg", "mail", "embulk", "bq_ddl":
				unknown = true
			}
		}
		if unknown {
			a.unknown = true
			r.Error = &config.Object{}
			r.Error.Set("code", "OUTCOME_UNKNOWN")
			r.Error.Set("message", ErrUnknown.Error())
		}
		r.State, r.UpdatedAt, r.RetryAt = "canceled", at, nil
	}
}
