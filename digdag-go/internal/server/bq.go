package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

var (
	bqProject    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,254}$`)
	bqUnsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]`)
)

func bqJobName(a *attempt, task string) string {
	name := func(s string) string {
		s = bqUnsafeName.ReplaceAllString(s, "_")
		return s[:min(256, len(s))]
	}
	return fmt.Sprintf("digdag_s0_p_%s_w_%s_t_%s_a_%s_%s", name(a.def.Project.Name), name(a.def.Name), task, a.info.ID, uuid())
}

func (s *server) bqAccount(project id) (*googleAuth, string, error) {
	if s.settings.BQ == "" {
		return nil, "", errors.New("bq> requires config.bq.endpoint on the server")
	}
	secret, ok, err := s.projectSecret(project, "gcp.credential")
	if err != nil || !ok {
		return nil, "", errors.New("bq> requires the gcp.credential project secret")
	}
	auth, err := newGoogleAuth(s.settings.BQ, []byte(secret), bqScope)
	if err != nil {
		return nil, "", errors.New("bq> invalid gcp.credential project secret")
	}
	billing, ok, err := s.projectSecret(project, "gcp.project")
	if !ok {
		billing = auth.projectID
	}
	if err != nil || !bqProject.MatchString(billing) {
		return nil, "", errors.New("bq> requires a valid gcp.project or project_id in gcp.credential")
	}
	return auth, billing, nil
}

func (s *server) runBQ(ctx context.Context, a *attempt, task run.BQTask) (*config.Object, *run.Poll, error) {
	state := task.State
	submitted := state.Job != nil && state.Job.Submitted
	if task.Operator != "bq" && !s.settings.BQActions[task.Operator] {
		if submitted {
			return nil, nil, run.ErrUnknown
		}
		return nil, nil, fmt.Errorf("%s> requires config.bq.%s.enabled=true on the server", task.Operator, strings.TrimPrefix(task.Operator, "bq_"))
	}
	auth, project, err := s.bqAccount(a.def.Project.ID)
	if err != nil {
		if submitted {
			return nil, nil, run.ErrUnknown
		}
		return nil, nil, err
	}
	if task.Operator == "bq_ddl" {
		auth.ddl = true
		return nil, nil, bqDDL(ctx, auth, s.settings.BQ, project, task.Params)
	}
	if state.Job == nil {
		state.JobID = bqJobName(a, task.TaskID)
	}
	// Allow key rotation, never a different principal or billing project.
	target := fmt.Sprintf("%x", sha256.Sum256([]byte(state.JobID+"\x00"+auth.host+"\x00"+project+"\x00"+auth.email)))
	path := s.settings.BQ + "/bigquery/v2/projects/" + project + "/jobs"
	if submitted {
		if state.Job.Target != target {
			return nil, nil, run.ErrUnknown
		}
		path += "/" + state.JobID
		if state.Job.Location != "" {
			path += "?location=" + state.Job.Location
		}
		return bqRequest(ctx, auth, project, path, state, nil)
	}
	kind := "query"
	var spec map[string]any
	if task.Operator == "bq" {
		spec, err = bqQuery(task.Params, task.SQL, project)
	} else {
		kind = strings.TrimPrefix(task.Operator, "bq_")
		spec, err = bqTransfer(task.Operator, task.Params, project)
	}
	if err != nil {
		return nil, nil, err
	}
	location, _ := task.Params.Get("location").(string)
	if task.Params.Get("location") != nil && !bqLocation.MatchString(location) {
		return nil, nil, errors.New("bq> invalid location")
	}
	body, err := json.Marshal(map[string]any{
		"jobReference":  map[string]string{"projectId": project, "jobId": state.JobID},
		"configuration": map[string]any{kind: spec},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%s> invalid job configuration", task.Operator)
	}
	job := run.BQState{Target: target, Location: location, Spec: fmt.Sprintf("%x", sha256.Sum256(body))}
	if state.Job == nil {
		// Make the identity durable before any possible external write.
		state.Job = &job
		return nil, &run.Poll{State: state, At: time.Now().UTC()}, nil
	}
	if *state.Job != job {
		return nil, nil, fmt.Errorf("%s> job or destination changed before submission", task.Operator)
	}
	return bqRequest(ctx, auth, project, path, state, body)
}

// Only the initial insert can write. An ambiguous insert or an uncheckable
// job must fence every retry, including retries of an enclosing group.
func bqRequest(ctx context.Context, auth *googleAuth, project, path string, state run.PollState, body []byte) (*config.Object, *run.Poll, error) {
	method := http.MethodGet
	var data io.Reader
	if body != nil {
		method, data = http.MethodPost, bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, path, data)
	if err != nil || auth.authorize(req) != nil {
		if body == nil {
			return nil, nil, run.ErrUnknown
		}
		return nil, nil, errors.New("bq> authorization failed")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.GetBody = nil
	}
	resp, err := auth.client.Do(req)
	if err != nil {
		return nil, nil, run.ErrUnknown
	}
	defer resp.Body.Close()
	now := time.Now().UTC()
	if code := resp.StatusCode; code != http.StatusOK {
		if body == nil {
			if next := retryCloudRead(code, state, now); next != nil {
				return nil, next, nil
			}
		} else if code >= 400 && code < 500 && code != 408 && code != 409 && code != 429 {
			return nil, nil, fmt.Errorf("bq> job submission rejected: HTTP %d", code)
		}
		return nil, nil, run.ErrUnknown
	}
	limited := &io.LimitedReader{R: resp.Body, N: (4 << 20) + 1}
	value, err := config.DecodeJSON(limited)
	result, ok := value.(*config.Object)
	if err != nil || !ok || limited.N == 0 || result.Has("error") {
		return nil, nil, run.ErrUnknown
	}
	ref, _ := result.Get("jobReference").(*config.Object)
	status, _ := result.Get("status").(*config.Object)
	if ref == nil || ref.Get("projectId") != project || ref.Get("jobId") != state.JobID || status == nil {
		return nil, nil, run.ErrUnknown
	}
	job := *state.Job
	if region, ok := ref.Get("location").(string); ref.Has("location") && (!ok || !bqLocation.MatchString(region) || job.Location != "" && !strings.EqualFold(job.Location, region)) {
		return nil, nil, run.ErrUnknown
	}
	job.Submitted = true
	state.Job, state.Transient, state.Interval = &job, 0, 0
	switch status.Get("state") {
	case "DONE":
		// An insert can already report a terminal error. A later status
		// response omitting that error must never turn the task green.
		job.Failed = status.Get("errorResult") != nil
		if body == nil && !job.Failed {
			return bqResult(result, ref, state, project)
		}
	case "PENDING", "RUNNING":
		if status.Get("errorResult") != nil {
			return nil, nil, run.ErrUnknown
		}
		if body == nil {
			state.Interval = max(5, min(30, 1<<min(state.Retry, 5)))
			state.Retry++
		}
	default:
		return nil, nil, run.ErrUnknown
	}
	return nil, &run.Poll{State: state, At: now.Add(time.Duration(state.Interval) * time.Second)}, nil
}

// Expose only the service's job.id, never arbitrary response fields, query
// text or error details. A missing id clears both aliases as in Java.
func bqResult(result, ref *config.Object, state run.PollState, project string) (*config.Object, *run.Poll, error) {
	store, bq := &config.Object{}, &config.Object{}
	if result.Get("id") != nil {
		id, _ := result.Get("id").(string)
		location, _ := ref.Get("location").(string)
		if location == "" {
			location = state.Job.Location
		}
		if id != project+":"+state.JobID && (location == "" || id != project+":"+location+"."+state.JobID) {
			return nil, nil, run.ErrUnknown
		}
		bq.Set("last_job_id", id)
		bq.Set("last_jobid", id)
	}
	store.Set("bq", bq)
	return store, nil, nil
}
