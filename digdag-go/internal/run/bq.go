package run

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// BQTask has no SQL or parameters on a status-only dispatch.
type BQTask struct {
	Operator, TaskID, SQL string
	Params      *config.Object
	State       PollState
}

// BQState binds a reserved ID to one principal, destination and rendered
// job without recording the service account or job body in polling events.
type BQState struct {
	Target    string `json:"target"`
	Spec      string `json:"spec"`
	Location  string `json:"location,omitempty"`
	Submitted bool   `json:"submitted,omitempty"`
	Failed    bool   `json:"failed,omitempty"`
}

var bqJobID = regexp.MustCompile(`^digdag_s0_p_[a-zA-Z0-9_-]+$`)

func (p PollState) validBQ(prev PollState) bool {
	if p.Job == nil || p != (PollState{Job: p.Job, JobID: p.JobID, Retry: p.Retry, Transient: p.Transient, Interval: p.Interval}) {
		return false
	}
	job := *p.Job
	if prev.Job == nil {
		return len(p.JobID) <= 1024 && bqJobID.MatchString(p.JobID) && len(job.Target) == 64 && len(job.Spec) == 64 &&
			!job.Submitted && !job.Failed && p.Retry == 0 && p.Transient == 0 && p.Interval == 0
	}
	old := *prev.Job
	if p.JobID != prev.JobID || old.Failed || !job.Submitted || job.Target != old.Target || job.Spec != old.Spec || job.Location != old.Location {
		return false
	}
	if !old.Submitted || job.Failed {
		return p.Retry == prev.Retry && p.Transient == 0 && p.Interval == 0
	}
	if p.Transient != 0 {
		return p.Transient == prev.Transient+1 && p.Retry == prev.Retry && p.Interval == min(30, 1<<min(prev.Transient, 5))
	}
	return p.Retry == prev.Retry+1 && p.Interval == max(5, min(30, 1<<min(prev.Retry, 5)))
}

func bqJobOperator(op string) bool {
	return op == "bq" || op == "bq_load" || op == "bq_extract"
}

func (q *scheduler) loadBQSchema(ctx context.Context, files workspace, all *config.Object, name string, extended bool) error {
	text, err := q.templateFile(ctx, files, all, name, "schema", "schema", extended)
	if err != nil {
		return errors.New("bq_load> cannot read or render schema file")
	}
	var schema *config.Object
	if filepath.Ext(name) == ".json" {
		schema = &config.Object{}
		err = schema.UnmarshalJSON([]byte(text))
	} else {
		schema, err = config.LoadYAMLData(strings.NewReader(text))
	}
	if err != nil {
		return errors.New("bq_load> invalid schema file")
	}
	all.Set("schema", schema)
	return nil
}

func (q *scheduler) runBQ(ctx context.Context, n *step, all *config.Object, sql string) (taskResult, error) {
	job := BQTask{Operator: n.task.Operator, SQL: sql, Params: all, State: n.poll}
	if job.Operator == "bq_ddl" {
		// DDL returns no job ID and must not reset a previous job's result.
		_, _, err := q.host.BQ(ctx, job)
		return taskResult{}, err
	}
	if n.poll.Job == nil {
		// Another worker may be registering generated tasks.
		q.attempt.mu.Lock()
		job.TaskID = q.attempt.rows[n.task].ID
		q.attempt.mu.Unlock()
	}
	store, poll, err := q.host.BQ(ctx, job)
	if err != nil {
		return taskResult{}, err
	}
	if poll != nil {
		if err := q.attempt.SavePoll(n.task, poll, q.attempt.save); err != nil {
			return taskResult{}, err
		}
		return taskResult{poll: poll}, nil
	}
	return taskResult{store: store, reset: []string{"bq", "last_job_id", "last_jobid"}}, nil
}
