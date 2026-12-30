package workflow

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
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

// For these two require> options, an explicit null selects the default.
func requireRerunOn(value any) (string, error) {
	switch value {
	case nil:
		return "none", nil
	case "none", "failed", "all":
		return value.(string), nil
	default:
		return "", errors.New("invalid rerun_on option: expected none, failed or all")
	}
}

func requireParams(value any) (*config.Object, error) {
	if value == nil {
		return nil, nil
	}
	params, ok := value.(*config.Object)
	if !ok {
		return nil, errors.New("params must be a mapping")
	}
	return params, ValidateAttemptParams(params)
}

func requireTime(value any) (time.Time, error) {
	raw, _ := value.(string)
	raw = strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' })
	instant, err := schedule.ParseISOTime(raw, schedule.JacksonInstant)
	if err != nil || instant.Clock.IsZero() {
		return time.Time{}, errors.New("require> session_time must be an ISO timestamp with a timezone")
	}
	return instant.Clock.Truncate(time.Second), nil
}

func Require(all, local *config.Object) (Requirement, error) {
	var req Requirement
	req.Workflow, _ = all.Get("_command").(string)
	if req.Workflow == "" {
		return req, errors.New("require> needs a workflow name")
	}
	var err error
	req.Time, err = requireTime(all.Get("session_time"))
	if err != nil {
		return req, err
	}
	req.IgnoreFailure, err = config.Boolean(all.Get("ignore_failure"))
	if err != nil {
		return req, fmt.Errorf("ignore_failure: %w", err)
	}
	req.RerunOn, err = requireRerunOn(all.Get("rerun_on"))
	if err != nil {
		return req, err
	}
	// A task-local project_id overrides the required runtime ID, even
	// when null. The two optional names treat null as absent.
	if local.Has("project_id") {
		n, err := integer(all.Get("project_id"), 32)
		if err != nil {
			return req, fmt.Errorf("project_id: %w", err)
		}
		req.ProjectID = strconv.FormatInt(n, 10)
	}
	if local.Get("project_name") != nil {
		if req.ProjectID != "" {
			return req, errors.New("Both project_id and project_name can't be set")
		}
		req.ProjectName, _ = all.Get("project_name").(string)
		if req.ProjectName == "" {
			return req, errors.New("project_name requires a project name")
		}
	}
	// A manual retry of the parent must not retry its children.
	if local.Get("retry_attempt_name") != nil {
		req.RetryName, _ = all.Get("retry_attempt_name").(string)
		if req.RetryName == "" || len(req.RetryName) > 255 {
			return req, errors.New("invalid retry attempt name")
		}
	}
	req.Params, err = requireParams(all.Get("params"))
	if err != nil {
		return req, err
	}
	if req.Params == nil {
		req.Params = &config.Object{}
	}
	return req, nil
}

// Wait returns the duration and, for nonblocking waits, the polling interval.
func Wait(all *config.Object) (duration, interval time.Duration, blocking bool, err error) {
	duration, err = schedule.ParseDuration("wait>", fmt.Sprint(all.Get("_command")))
	if err != nil {
		return
	}
	blocking, err = config.Boolean(all.Get("blocking"))
	if err != nil {
		return 0, 0, false, fmt.Errorf("blocking: %w", err)
	}
	if poll := all.Get("poll_interval"); poll != nil {
		if blocking {
			return 0, 0, false, errors.New("poll_interval can't be specified with blocking:true")
		}
		interval, err = schedule.ParseDuration("poll_interval", fmt.Sprint(poll))
		interval = max(time.Second, interval)
	}
	return
}
