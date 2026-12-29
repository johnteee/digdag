package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// Local uses an invocation-private session registry. The CLI alone owns
// the root's resume file. Child attempts use the same project and worker
// limit, but neither read nor write another workflow's local resume file.
func Local(opts run.Options, settings config.Settings) error {
	policy, err := parseTimeouts(settings.Timeouts, settings.ExtendedSyntax, settings.Services.Notification)
	if err != nil {
		return err // reject bad destinations before creating a session file
	}
	settings.Timeouts = nil
	s, err := newSite(settings)
	if err != nil {
		return err
	}
	defer s.closeServices()
	s.timeouts = policy
	if settings.TaskLog != "" {
		save := opts.Save
		if !filepath.IsAbs(save) {
			save = filepath.Join(opts.Project, save)
		}
		if err := s.openLogs(save); err != nil {
			return err
		}
	}
	return run.Execute(opts, s.settings, s.localHost)
}

func (s *server) localHost(ctx context.Context, project string, w workflow.Workflow, when time.Time, settings *config.Settings) (run.Host, func()) {
	s.ctx, s.localProject = ctx, project
	d := &definition{ref: ref{"1", w.Name}, Project: ref{"1", "default"}, flow: w, Revision: time.Now().UTC().Format(time.RFC3339Nano)}
	s.definitions = []*definition{d}
	a := s.reserve(d, when, "", &config.Object{}, time.Time{})
	*settings = s.executionSettings(a.info, d)
	return s.host(a), s.workers.Wait
}

func (s *server) host(a *attempt) run.Host {
	h := run.Host{Project: s.localProject, Slots: s.slots}
	h.PG = func(ctx context.Context, job run.PGTask) (*config.Object, *run.Poll, error) {
		return s.runPG(ctx, a.def.Project.ID, job)
	}
	h.Mail = func(ctx context.Context, job run.MailTask) error {
		return s.runMail(ctx, a.def.Project.ID, job)
	}
	if s.params != nil {
		h.Param = s.params.operate
	}
	if s.logRoot != nil || s.logStore != nil {
		h.Log = func(task string) run.TaskLog { return s.taskLogger(a, task) }
	}
	if n := s.timeouts.notify; n != nil {
		h.Notify = func(ctx context.Context, task, message string) error {
			return n.send(ctx, a.notification(task, message))
		}
	}
	h.Require = func(task *workflow.Task, req workflow.Requirement, state run.PollState) (*run.Poll, error) {
		return s.require(a, task, req, state)
	}
	// Bind to this attempt's project, including require> children of
	// another project. Local runs share the invocation's local store.
	if s.localProject != "" {
		h.Secret = s.local.Get
	} else {
		project := a.def.Project.ID
		h.Secret = func(key string) (string, bool, error) { return s.projectSecret(project, key) }
	}
	if s.localProject == "" {
		if watch := s.settings.Scheduler; watch != nil {
			// Never return a live directory from Workspace: its caller
			// removes temporary workspaces when the operator finishes.
			h.Project = watch.Dir
		} else {
			h.Workspace = func() (string, error) { return workspace(a.def.archive.data) }
			h.StoredZones = a.def.archive != nil && !a.def.archive.strictZones
		}
		h.BQ = func(ctx context.Context, job run.BQTask) (*config.Object, *run.Poll, error) {
			return s.runBQ(ctx, a, job)
		}
		h.Metadata = func(ctx context.Context, operator string, params *config.Object, poll run.PollState) (*config.Object, *run.Poll, error) {
			if operator == "gcs_wait" {
				return s.gcsMetadata(ctx, a.def.Project.ID, params, poll)
			}
			return s.metadata(ctx, a.def.Project.ID, params, poll)
		}
	}
	if s.journal.store != nil {
		h.Save = func(e run.TaskEvent) error { return s.journal.commit(change{Task: &progress{a.info.ID, e}}) }
	}
	return h
}

// Each submission resolves a workflow by name in the latest revision,
// even when the requiring attempt itself is pinned to an older revision.
func (s *server) dependency(parent ref, req workflow.Requirement) (*definition, error) {
	var defs []*definition
	if req.ProjectName == "" && req.ProjectID == "" {
		req.ProjectID = string(parent.ID)
	}
	selector := "projectId: " + req.ProjectID
	if req.ProjectName != "" {
		selector = "projectName: " + req.ProjectName
	}
	if s.localProject != "" {
		if req.ProjectID == string(parent.ID) || req.ProjectName == parent.Name {
			defs = s.definitions
		}
	} else {
		var p *project
		if req.ProjectName != "" {
			p = s.byName[req.ProjectName]
		} else {
			p = get(s.projects, req.ProjectID)
		}
		// A deleted project, even the caller's own, has no workflows to start.
		if p != nil && p.deletedAt == nil {
			defs = p.revision("").flows
		}
	}
	for _, d := range defs {
		if d.Name == req.Workflow {
			return d, nil
		}
	}
	if s.localProject != "" && defs != nil {
		w, err := workflow.LoadNamed(s.localProject, req.Workflow, false)
		if err != nil {
			return nil, err
		}
		if w.Root != nil {
			d := &definition{ref: ref{nextID(len(defs)), w.Name}, Project: parent, flow: w, Revision: defs[0].Revision}
			s.definitions = append(s.definitions, d)
			return d, nil
		}
	}
	return nil, fmt.Errorf("Dependent workflow does not exist. %s, workflowName:%s", selector, req.Workflow)
}

// The site lock serializes this decision with manual starts, retries,
// schedules and completion. No slot or lock is held between polls.
func (s *server) require(parent *attempt, task *workflow.Task, req workflow.Requirement, state run.PollState) (*run.Poll, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.journal.broken() {
		return nil, errWrite
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if parent.info.CancelRequested {
		return nil, context.Canceled // do not reserve a child after the cancel commit
	}
	d, err := s.dependency(parent.def.Project, req)
	if err != nil {
		return nil, err
	}
	if err := s.capacity(1); err != nil {
		return nil, fmt.Errorf("%w (attempt limit exceeded)", err)
	}
	when := req.Time.In(d.flow.Location)
	name := req.RetryName
	if state.Rerun != "" {
		name = state.Rerun
	}
	sess := s.byKey[d.key(when)]
	target := sess.conflict(name)
	var child *attempt
	if target == nil {
		if state.Kicked {
			// Java resolves project_name again on each poll. Only a new
			// owner of that name may get another kick for this same run.
			previous := s.attempts[state.AttemptID-1]
			if previous.def.Project.Name != req.ProjectName || previous.def.Project.ID == d.Project.ID ||
				previous.def.Name != d.Name || !previous.when.Equal(when) {
				return nil, errors.New("require> target changed while waiting")
			}
		}
		if d.flow.Root.Size() > s.settings.MaxWorkflowTasks {
			return nil, errors.New("too many workflow tasks")
		}
		child = s.reserve(d, when, name, req.Params, time.Time{})
		child.tasks = run.NewAttempt(d.flow, nil, &s.taskID, run.RootBlock{SLAAt: d.flow.SLA.Deadline(time.Now().In(d.flow.Location))})
		target = child
		state.Kicked = true
	}

	seconds := min(10, 1<<min(state.Retry, 4))
	if target.info.Done && target.tasks.OutcomeUnknown() {
		return nil, fmt.Errorf("Dependent workflow session %s, attempt %s: %w", target.info.SessionID, target.info.ID, run.ErrUnknown)
	}
	if target.info.Done && !state.Kicked && (req.RerunOn == "all" || req.RerunOn == "failed" && !target.info.Success) {
		// Commit the unique name before trying it. A crash here must not
		// turn the next conflict into another independently named retry.
		state.Rerun = uuid()
	} else {
		state.SessionID = target.info.SessionID.number()
		state.AttemptID = target.info.ID.number()
		if target.info.Done {
			success := target.info.Success || req.IgnoreFailure
			state.Finished = &success
			seconds = 1
		}
	}
	state.Retry++
	poll := &run.Poll{State: state, At: time.Now().UTC().Add(time.Duration(seconds) * time.Second)}
	if parent.tasks != nil {
		var save func(run.TaskEvent) error
		if s.journal.store != nil {
			save = func(e run.TaskEvent) error {
				c := change{Task: &progress{parent.info.ID, e}}
				if child != nil {
					c.Admit = []reservation{{Info: child.info, Initial: &child.tasks.Initial}}
				}
				return s.journal.commit(c)
			}
		}
		if err := parent.tasks.SavePoll(task, poll, save); err != nil {
			return nil, err
		}
	}
	if child != nil {
		s.launch(child, false)
	}
	return poll, nil
}

func (v id) number() int64 {
	n, _ := strconv.ParseInt(string(v), 10, 64)
	return n
}
