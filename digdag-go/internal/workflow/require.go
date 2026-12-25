package workflow

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

// Requirement describes a separate session, not a subtree of this attempt.
// An empty project selector means the current project.
type Requirement struct {
	Workflow, ProjectID, ProjectName, RetryName string
	Time                                        time.Time
	Params                                      *config.Object
	RerunOn                                     string
	IgnoreFailure                               bool
}

func Require(all, local *config.Object) (Requirement, error) {
	var req Requirement
	req.Workflow, _ = all.Get("_command").(string)
	if req.Workflow == "" {
		return req, errors.New("require> needs a workflow name")
	}
	when, _ := all.Get("session_time").(string)
	instant, err := time.Parse(time.RFC3339, when)
	if err != nil || instant.IsZero() {
		return req, errors.New("require> session_time must be an ISO timestamp with a timezone")
	}
	req.Time = instant.Truncate(time.Second)
	if all.Has("ignore_failure") {
		req.IgnoreFailure, err = boolean(all.Get("ignore_failure"))
		if err != nil {
			return req, fmt.Errorf("ignore_failure: %w", err)
		}
	}
	if all.Has("rerun_on") {
		switch all.Get("rerun_on") {
		case "none", "failed", "all":
			req.RerunOn = all.Get("rerun_on").(string)
		default:
			return req, errors.New("invalid rerun_on option: expected none, failed or all")
		}
	}
	// Check presence in the task itself, but use the evaluated value. In
	// particular a manual retry of the parent must not retry its children.
	if local.Has("project_id") && local.Has("project_name") {
		return req, errors.New("Both project_id and project_name can't be set")
	}
	if local.Has("project_id") {
		n, err := integer(all.Get("project_id"), 32)
		if err != nil {
			return req, fmt.Errorf("project_id: %w", err)
		}
		req.ProjectID = strconv.FormatInt(n, 10)
	}
	if local.Has("project_name") {
		req.ProjectName, _ = all.Get("project_name").(string)
		if req.ProjectName == "" {
			return req, errors.New("project_name requires a project name")
		}
	}
	if local.Has("retry_attempt_name") {
		req.RetryName, _ = all.Get("retry_attempt_name").(string)
		if req.RetryName == "" || len(req.RetryName) > 255 {
			return req, errors.New("invalid retry attempt name")
		}
	}
	req.Params, err = all.Nested("params")
	if err != nil {
		return req, err
	}
	if req.Params == nil {
		req.Params = &config.Object{}
	}
	return req, ValidateAttemptParams(req.Params)
}

// Wait returns the duration and, for nonblocking waits, the polling interval.
func Wait(all *config.Object) (duration, interval time.Duration, blocking bool, err error) {
	duration, err = schedule.ParseDuration("wait>", fmt.Sprint(all.Get("_command")))
	if err != nil {
		return
	}
	if all.Has("blocking") {
		blocking, err = boolean(all.Get("blocking"))
		if err != nil {
			return 0, 0, false, fmt.Errorf("blocking: %w", err)
		}
	}
	if all.Has("poll_interval") {
		if blocking {
			return 0, 0, false, errors.New("poll_interval can't be specified with blocking:true")
		}
		interval, err = schedule.ParseDuration("poll_interval", fmt.Sprint(all.Get("poll_interval")))
		interval = max(time.Second, interval)
	}
	return
}
