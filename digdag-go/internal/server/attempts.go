package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

type workflowKey struct {
	project  id
	workflow string
}

type sessionKey struct {
	workflowKey
	second int64
}

func (d *definition) key(when time.Time) sessionKey {
	return sessionKey{workflowKey{d.Project.ID, d.Name}, when.Unix()}
}

type session struct {
	id       id
	uuid     string
	attempts []*attempt
	byName   map[string]*attempt
	active   int
	waiting  []*attempt // backfills waiting for every attempt of this session
}

func (s *session) last() *attempt { return s.attempts[len(s.attempts)-1] }

// An ordinary start conflicts only if the ordinary attempt exists, but
// then reports the latest attempt. Named starts always match by name.
func (s *session) conflict(name string) *attempt {
	if s == nil || s.byName[name] == nil {
		return nil
	}
	if name == "" {
		return s.last()
	}
	return s.byName[name]
}

func (s *server) capacity(n int) error {
	if limit := s.settings.MaxAttempts; n > limit-s.running {
		return fmt.Errorf("Too many attempts running. Limit: %d, Current: %d", limit, s.running)
	}
	return nil
}

type resume struct {
	Mode      string `json:"mode"`
	AttemptID id     `json:"attemptId"`
	From      string `json:"from,omitempty"`
}

type request struct {
	WorkflowID  id             `json:"workflowId"`
	SessionTime apiInstant     `json:"sessionTime"`
	RetryName   *string        `json:"retryAttemptName,omitempty"`
	Params      *config.Object `json:"params"`
	Resume      *resume        `json:"resume,omitempty"`
}

const retryPreviewPath = "attempts/preview"

type retryPreview struct {
	WorkflowID      id     `json:"workflowId"`
	Revision        string `json:"revision"`
	Mode            string `json:"mode"`
	SourceAttemptID id     `json:"sourceAttemptId,omitempty"`
	SourceRevision  string `json:"sourceRevision,omitempty"`
	From            string `json:"from,omitempty"`
	run.RetryPlan
}

type attemptSummary struct {
	ID              id             `json:"id"`
	RetryName       *string        `json:"retryAttemptName"`
	Done            bool           `json:"done"`
	Success         bool           `json:"success"`
	CancelRequested bool           `json:"cancelRequested"`
	Params          *config.Object `json:"params"`
	CreatedAt       time.Time      `json:"createdAt"`
	FinishedAt      *time.Time     `json:"finishedAt"`
}

type attemptInfo struct {
	attemptSummary
	Status      string `json:"status"`
	Index       int    `json:"index"`
	Project     ref    `json:"project"`
	Workflow    ref    `json:"workflow"`
	SessionID   id     `json:"sessionId"`
	SessionUUID string `json:"sessionUuid"`
	SessionTime string `json:"sessionTime"`
}

type attempt struct {
	info            attemptInfo
	session         *session
	def             *definition
	when            time.Time
	tasks           *run.Attempt // nil until a delayed attempt becomes runnable
	waitFor         *session
	changedSettings bool
}

func (s *server) submit(r *http.Request) (any, error) {
	// Only PUT /attempts may admit work. Preview uses a separate POST path,
	// never a query flag that an older server could ignore.
	preview := r.Method != http.MethodPut
	var req request
	if err := readJSON(r, &req); err != nil {
		return nil, err
	}
	if req.Params == nil || req.SessionTime.Time == nil || req.SessionTime.Time.IsZero() || req.WorkflowID == "" {
		return nil, errors.New("workflowId, sessionTime and params are required")
	}
	if err := workflow.ValidateAttemptParams(req.Params); err != nil {
		return nil, err
	}
	var name string
	if req.RetryName != nil {
		name = *req.RetryName
		if name == "" || len(name) > 255 {
			return nil, errors.New("invalid retry attempt name")
		}
	}

	// The session key intentionally excludes the revision, params and zone.
	// Claim a name, assign its index and publish its running snapshot together.
	s.mu.Lock()
	defer s.mu.Unlock()
	d := get(s.definitions, string(req.WorkflowID))
	if d == nil {
		return nil, missing("workflow id=" + string(req.WorkflowID))
	}
	// Like WorkflowExecutor, the definition stays readable but cannot start.
	if p := get(s.projects, string(d.Project.ID)); p != nil && p.deletedAt != nil {
		return nil, &apiError{404, fmt.Sprintf("Project id=%s name=%s is already deleted", p.ID, p.Name)}
	}
	when := req.SessionTime.Truncate(time.Second).In(d.flow.Location)
	sess := s.byKey[d.key(when)]
	var source *attempt
	var reuse run.Reuse
	if selection := req.Resume; selection != nil {
		if selection.AttemptID == "" {
			return nil, errors.New("resume requires an attemptId")
		}
		source = get(s.attempts, string(selection.AttemptID))
		if source == nil {
			return nil, missing("source attempt")
		}
		if source.session != sess || !source.info.Done {
			return nil, errors.New("resume requires a finished attempt of this session")
		}
		switch selection.Mode {
		case "failed":
			if selection.From != "" || source.info.Success {
				return nil, errors.New("resuming successfully completed attempts is not supported")
			}
		case "from":
			if selection.From == "" {
				return nil, errors.New("resume from requires a task pattern")
			}
		default:
			return nil, errors.New("unsupported resume mode")
		}
		var err error
		reuse, err = source.tasks.Select(selection.From)
		if errors.Is(err, run.ErrDuplicateResume) || errors.Is(err, workflow.ErrPatternSyntax) {
			// Java maps a broken source index or pattern syntax to 500;
			// a well-formed missing or ambiguous target is a 400.
			return nil, &apiError{http.StatusInternalServerError, err.Error()}
		}
		if err != nil {
			return nil, err
		}
	}
	if d.flow.Root.Size() > s.settings.MaxWorkflowTasks {
		return nil, errors.New("too many workflow tasks")
	}
	if err := s.capacity(1); err != nil {
		return nil, err
	}
	if preview && (name == "" || sess == nil) {
		return nil, errors.New("retry preview requires a retryAttemptName and an existing session")
	}
	if previous := sess.conflict(name); previous != nil {
		conflict := &apiError{409, "attempt conflict"}
		if preview {
			return nil, conflict // Don't return the conflicting attempt's parameters.
		}
		return previous.info, conflict
	}
	if preview {
		result := retryPreview{WorkflowID: d.ID, Revision: d.Revision, Mode: "all"}
		var tasks *run.Attempt
		if source != nil {
			result.SourceAttemptID, result.SourceRevision = source.info.ID, source.def.Revision
			result.Mode, result.From = req.Resume.Mode, req.Resume.From
			tasks = source.tasks
		}
		result.RetryPlan = reuse.Preview(tasks, &d.flow)
		return result, nil
	}
	a := s.reserve(d, when, name, req.Params, time.Time{})
	return a.info, s.admit(a, reuse, req.Resume, nil, time.Now())
}

// Callers hold mu from the conflict and resource checks through publication.
// A backfill reserves its entire sequence before launching the first task.
func (s *server) reserve(d *definition, when time.Time, name string, params *config.Object, executed time.Time) *attempt {
	if d.flow.Schedule != nil {
		d.flow.Schedule.SetParams(params, when, executed)
	}
	info := attemptInfo{attemptSummary: attemptSummary{ID: nextID(len(s.attempts)), Params: params, CreatedAt: now()},
		Status: "running", Project: d.Project, Workflow: d.ref, SessionTime: when.Format(stamp)}
	if name != "" {
		info.RetryName = &name
	}
	return s.addAttempt(d, when, name, info)
}

func (s *server) addAttempt(d *definition, when time.Time, name string, info attemptInfo) *attempt {
	key := d.key(when)
	sess := s.byKey[key]
	if sess == nil {
		if info.SessionUUID == "" {
			info.SessionUUID = uuid()
		}
		sess = &session{id: nextID(len(s.sessions)), uuid: info.SessionUUID, byName: make(map[string]*attempt)}
		s.byKey[key] = sess
		s.sessions = append(s.sessions, sess)
	}
	info.SessionID, info.SessionUUID, info.Index = sess.id, sess.uuid, len(sess.attempts)+1
	a := &attempt{info: info, session: sess, def: d, when: when}
	sess.byName[name] = a
	sess.attempts = append(sess.attempts, a)
	sess.active++
	s.running++
	s.active[key.workflowKey]++
	s.attempts = append(s.attempts, a)
	return a
}

func (s *server) admit(a *attempt, reuse run.Reuse, selection *resume, cur *cursor, runAt time.Time) error {
	flow := a.def.flow
	initial := run.RootBlock{SLAAt: flow.SLA.Deadline(runAt.In(flow.Location))}
	a.tasks = run.NewAttempt(flow, reuse, &s.taskID, initial)
	if s.journal.store != nil {
		batch := []reservation{{Info: a.info, Initial: &a.tasks.Initial, Resume: selection}}
		if err := s.journal.commit(change{Cursor: cur, Admit: batch}); err != nil {
			return err
		}
	}
	s.launch(a, false)
	return nil
}

func (s *server) executionSettings(info attemptInfo, d *definition) config.Settings {
	settings := s.settings
	var defaults *config.Object
	if d.archive != nil {
		defaults = d.archive.defaults
	}
	settings.Params = config.Merge(settings.Params, defaults, info.Params)
	// IDs are strings on the wire, numbers in task parameters.
	settings.Params.Set("project_id", info.Project.ID.number())
	settings.Params.Set("session_id", info.SessionID.number())
	settings.Params.Set("attempt_id", info.ID.number())
	settings.Params.Set("session_uuid", info.SessionUUID)
	settings.Revision = d.Revision
	if info.RetryName != nil {
		settings.Params.Set("retry_attempt_name", *info.RetryName)
	} else {
		settings.Params = settings.Params.Without("retry_attempt_name")
	}
	return settings
}

func (s *server) launch(a *attempt, checkDeadline bool) {
	if s.journal.broken() || s.ctx.Err() != nil {
		return
	}
	d, info := a.def, a.info
	if a.tasks == nil {
		// Java dispatches delayed backfills without session monitors.
		a.tasks = run.NewAttempt(d.flow, nil, &s.taskID, run.RootBlock{})
		if err := s.journal.commit(change{Begin: &dispatch{info.ID, a.tasks.Initial}}); err != nil {
			return
		}
	}
	if s.settings.DisableExecutor {
		// Java still records the attempt and its initial tasks, but the
		// workflow executor loop never queues or finishes that work.
		return
	}
	ctx, stop := context.WithCancel(s.ctx)
	s.executing[a] = stop
	if info.CancelRequested && !s.settings.DisableLocalAgent {
		stop() // crash after the cancel record, before Finish
	} else if checkDeadline {
		// Only delayed dispatches and restarts may already be overdue.
		// A new attempt, even with a zero TTL, waits for the first sweep.
		s.expire(a, time.Now())
	}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		defer stop()
		err := ctx.Err()
		if err == nil && !s.journal.broken() {
			err = a.tasks.Execute(ctx, s.executionSettings(info, d), a.when, s.host(a))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.executing, a)
		if s.settings.DisableLocalAgent {
			// Java leaves the attempt running: the agent never reports a
			// result, even after a kill or timeout request.
			return
		}
		if err == context.Canceled && !a.info.CancelRequested {
			return // server shutdown, not a durable user cancellation
		}
		end := completion{info.ID, now(), err == nil && !a.info.CancelRequested}
		if err := s.journal.commit(change{Finish: &end}); err != nil {
			return
		}
		s.complete(a, end)
		sess := a.session
		// Java gates on DONE, not success. The WaitGroup still owns this
		// worker while the next attempts are registered, including on drain.
		if sess.active == 0 {
			for _, next := range sess.waiting {
				s.launch(next, true)
			}
			sess.waiting = nil
		}
	}()
}

func (s *server) complete(a *attempt, end completion) {
	a.info.Done = true
	a.info.FinishedAt = &end.At
	a.info.Success = end.Success
	a.info.Status = "error"
	if end.Success {
		a.info.Status = "success"
	} else if a.info.CancelRequested {
		a.info.Status = "killed"
	}
	if a.info.CancelRequested || a.tasks.OutcomeUnknown() {
		a.tasks.FinishInterrupted(end.At)
	}
	s.active[a.def.key(a.when).workflowKey]--
	a.session.active--
	s.running--
}

func (s *server) attemptInfo(r *http.Request) (any, error) {
	a := get(s.attempts, r.PathValue("id"))
	if a == nil {
		return nil, missing("session attempt id=" + r.PathValue("id"))
	}
	return a.info, nil
}
func (s *server) tasks(r *http.Request) (any, error) {
	a := get(s.attempts, r.PathValue("id"))
	if a == nil {
		return nil, missing("session attempt id=" + r.PathValue("id"))
	}
	if a.tasks == nil {
		return map[string]any{"tasks": []run.TaskState{}}, nil
	}
	return map[string]any{"tasks": a.tasks.Snapshot()}, nil
}
func (s *server) retries(r *http.Request) (any, error) {
	a := get(s.attempts, r.PathValue("id"))
	if a == nil {
		return nil, missing("session attempt id=" + r.PathValue("id"))
	}
	rows := make([]attemptInfo, len(a.session.attempts))
	for i, item := range a.session.attempts {
		rows[i] = item.info
	}
	return map[string]any{"attempts": rows}, nil
}

func historyPage(q url.Values, n, maximum int) (int, int, error) {
	end, err := pageOffset(q, n, 64, true)
	if err != nil {
		return 0, 0, err
	}
	if maximum == 0 {
		maximum = 100
	}
	size, err := pageSize(q, "page_size", maximum)
	return end, size, err
}

// Only a project-scoped history query has a workflow filter. Match the
// recorded name even if a later revision removed the workflow entirely.
func (a *attempt) inScope(p *project, names []string) bool {
	return p == nil || a.info.Project.ID == p.ID && (len(names) == 0 || a.info.Workflow.Name == names[0])
}

func (s *server) history(key string, q url.Values) (any, error) {
	end, limit, err := historyPage(q, len(s.attempts), s.settings.MaxAttemptsPageSize)
	if err != nil {
		return nil, err
	}
	attempts := s.attempts[:end]
	include := strings.EqualFold(q.Get("include_retried"), "true")
	var project *project
	if key != "" {
		sess := get(s.sessions, key)
		if sess == nil {
			return nil, missing("session id=" + key)
		}
		// A session's attempts can interleave with other sessions. Its
		// cursor is an attempt ID, not an index within the session.
		attempts = sess.attempts
		if end < len(s.attempts) {
			attempts = attempts[:sort.Search(len(attempts), func(i int) bool {
				return attempts[i].info.ID.number() > int64(end)
			})]
		}
		include = true
	} else if q.Has("project") {
		project = s.byName[q.Get("project")]
		if project == nil {
			return nil, missing("project name=" + q.Get("project"))
		}
	}
	names := q["workflow"]
	rows := []attemptInfo{}
	for i := len(attempts) - 1; i >= 0 && len(rows) < limit; i-- {
		a := attempts[i]
		if !include && a.session.last() != a {
			continue
		}
		if !a.inScope(project, names) {
			continue
		}
		rows = append(rows, a.info)
	}
	return map[string]any{"attempts": rows}, nil
}
func (s *session) info() map[string]any {
	a := s.last().info
	return map[string]any{"id": s.id, "sessionUuid": s.uuid, "project": a.Project, "workflow": a.Workflow, "sessionTime": a.SessionTime, "lastAttempt": a.attemptSummary}
}
func (s *server) sessionInfo(r *http.Request) (any, error) {
	sess := get(s.sessions, r.PathValue("id"))
	if sess == nil {
		return nil, missing("session id=" + r.PathValue("id"))
	}
	return sess.info(), nil
}
func (s *server) listSessions(key string, q url.Values) (any, error) {
	end, limit, err := historyPage(q, len(s.sessions), s.settings.MaxSessionsPageSize)
	if err != nil {
		return nil, err
	}
	var project *project
	if key != "" {
		if project, err = s.liveProject(key); err != nil {
			return nil, err
		}
	}
	names := q["workflow"]
	rows := []map[string]any{}
	for i := end - 1; i >= 0 && len(rows) < limit; i-- {
		sess := s.sessions[i]
		a := sess.last()
		if !a.inScope(project, names) {
			continue
		}
		rows = append(rows, sess.info())
	}
	return map[string]any{"sessions": rows}, nil
}
