package run

import (
	"context"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// PollState is immutable after publication. Polls are distinct from a
// failed execution: they never consume the operator's _retry budget.
type PollState struct {
	Retry       int       `json:"retry,omitempty"`
	Transient   int       `json:"transient,omitempty"` // Request retries, separate from polling
	SessionID   int64     `json:"target_session_id,omitempty"`
	AttemptID   int64     `json:"target_attempt_id,omitempty"`
	Kicked      bool      `json:"require_kicked,omitempty"`
	Rerun       string    `json:"rerun_on_retry_attempt_name,omitempty"`
	Finished    *bool     `json:"task_finish_success,omitempty"`
	WaitStart   int64     `json:"wait_start_time_millis,omitempty"`
	Request     *HTTPPoll `json:"request,omitempty"`
	JobID       string    `json:"jobId,omitempty"`
	Job         *BQState  `json:"bqJob,omitempty"` // journal only
	QueryID     string    `json:"queryId,omitempty"`
	QueryTarget string    `json:"queryTarget,omitempty"` // journal only
	Interval    int       `json:"pollInterval,omitempty"`
}

type HTTPPoll struct {
	Operation struct{} `json:"operation"`
	Retry     int      `json:"retry"`
}

func (p PollState) httpRetries() int {
	if p.Request == nil {
		return 0
	}
	return p.Request.Retry
}

type Poll struct {
	State PollState
	At    time.Time
}

func (p PollState) valid(r *record) bool {
	var prev PollState
	if old := r.StateParams.PollState; old != nil {
		prev = *old
	}
	switch r.task.Operator {
	case "wait":
		return p.WaitStart > 0 && (prev.WaitStart == 0 || prev.WaitStart == p.WaitStart) && p == (PollState{WaitStart: p.WaitStart})
	case "http", "http_call":
		return p.Request != nil && p.Request.Retry > 0 && p.Request.Retry == prev.httpRetries()+1 &&
			p == (PollState{Request: p.Request})
	case "gcs_wait", "s3_wait":
		if p.WaitStart <= 0 || prev.WaitStart != 0 && p.WaitStart != prev.WaitStart ||
			p != (PollState{WaitStart: p.WaitStart, Retry: p.Retry, Transient: p.Transient, Interval: p.Interval}) {
			return false
		}
		if p.Transient != 0 {
			return p.Transient == prev.Transient+1 && p.Retry == prev.Retry && p.Interval >= 1 && p.Interval <= 30
		}
		return p.Retry == prev.Retry+1 && p.Interval >= 5 && p.Interval <= 300 && (r.task.Operator == "s3_wait" || p.Interval <= 30)
	case "bq", "bq_load", "bq_extract":
		return p.validBQ(prev)
	case "pg":
		if !queryIDPattern.MatchString(p.QueryID) || p != (PollState{QueryID: p.QueryID, QueryTarget: p.QueryTarget, Interval: p.Interval}) {
			return false
		}
		if prev.QueryID == "" {
			return p.Interval == 0
		}
		return prev.QueryID == p.QueryID && prev.QueryTarget == p.QueryTarget && p.Interval == min(1200, 2*max(1, prev.Interval))
	case "require":
		return p.Job == nil && p.JobID == "" && p.QueryID == "" && p.QueryTarget == "" && p.Interval == 0 && p.Request == nil && p.WaitStart == 0 && p.Transient == 0 && p.Retry == prev.Retry+1 && prev.Finished == nil &&
			(!prev.Kicked || p.Kicked) && (prev.Rerun == "" || prev.Rerun == p.Rerun) &&
			(p.SessionID > 0 && p.AttemptID > 0 || p.SessionID == 0 && p.AttemptID == 0 && p.Rerun != "" && !p.Kicked && p.Finished == nil)
	}
	return false
}

// SavePoll lets the admission owner commit the child's reservation and
// the parent's next poll together before either becomes visible.
func (a *Attempt) SavePoll(t *workflow.Task, p *Poll, save func(TaskEvent) error) error {
	return a.commit(t, TaskEvent{State: "retry_waiting", Poll: &p.State, RetryAt: &p.At}, nil, save)
}

func (q *scheduler) wait(ctx context.Context, n *step, all *config.Object) (*Poll, error) {
	duration, interval, blocking, err := workflow.Wait(all)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	start := now
	if n.poll.WaitStart != 0 {
		start = time.UnixMilli(n.poll.WaitStart).UTC()
		if !now.Before(start.Add(duration)) {
			return nil, nil
		}
	}
	if interval == 0 {
		interval = max(time.Second, start.Add(duration).Sub(now).Truncate(time.Second))
	}
	if blocking {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p := &Poll{State: PollState{WaitStart: start.UnixMilli()}, At: now.Add(interval)}
	if a := q.attempt; a != nil {
		if err := a.SavePoll(n.task, p, a.save); err != nil {
			return nil, err
		}
	}
	return p, nil
}
