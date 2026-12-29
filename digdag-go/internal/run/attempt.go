package run

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// A task row is a snapshot. Config and results are immutable after publication.
type TaskState struct {
	ID              string         `json:"id"`
	FullName        string         `json:"fullName"`
	ParentID        *string        `json:"parentId"`
	Config          *config.Object `json:"config"`
	Upstreams       []string       `json:"upstreams"`
	Group           bool           `json:"isGroup"`
	State           string         `json:"state"`
	CancelRequested bool           `json:"cancelRequested"`
	Export          *config.Object `json:"exportParams"`
	Store           *config.Object `json:"storeParams"`
	StateParams     RetryState     `json:"stateParams"`
	UpdatedAt       time.Time      `json:"updatedAt"`
	StartedAt       *time.Time     `json:"startedAt"`
	RetryAt         *time.Time     `json:"retryAt"`
	Error           *config.Object `json:"error"`
}

type RetryState struct {
	Count int `json:"retry_count,omitempty"`
	*PollState
}

type record struct {
	TaskState
	index        int
	task         *workflow.Task
	parent       *record
	staticExport *config.Object
	result       taskResult
	followups    []*workflow.Task
	handlers     []*workflow.Task // root failure alert and/or _error
	copied       bool             // new generation, not eligible for manual resume
}

// Reuse contains only completed, eligible results from one source attempt.
type Reuse map[string]*record

// Attempt is separate from the local disk journal. The scheduler owns the
// graph. Workers commit starts after getting a slot; snapshots share the lock.
type Attempt struct {
	mu       sync.Mutex
	Initial  RootBlock
	save     func(TaskEvent) error
	flow     workflow.Workflow
	ids      *atomic.Int64
	rows     map[*workflow.Task]*record
	order    []*record
	reuse    Reuse
	slaFired bool
	unknown  bool
	canceled bool // guarded by mu, also fences starts and generated work
}

// TaskBlock fixes a contiguous ID range and creation time for one static
// tree or expansion. Different attempts can register trees concurrently.
type TaskBlock struct {
	Base  int64
	Count int
	At    time.Time
}

// RootBlock pins the deadline to the admission, not a process lifetime.
// Older journals lack both fields; never introduce new effects on replay.
type RootBlock struct {
	TaskBlock
	SLAAt        *time.Time `json:",omitempty"`
	FailureAlert bool       `json:",omitempty"`
	// Older attempts copied spent operator retries into the next generation.
	// Reopening one must not authorize an additional execution.
	FreshOperatorRetries bool `json:",omitempty"`
}

func (a *Attempt) allocate(count int) TaskBlock {
	return TaskBlock{a.ids.Add(int64(count)) - int64(count), count, time.Now().UTC().Truncate(time.Second)}
}

func NewAttempt(flow workflow.Workflow, reuse Reuse, ids *atomic.Int64, initial RootBlock) *Attempt {
	a := &Attempt{flow: flow, ids: ids, reuse: reuse, rows: make(map[*workflow.Task]*record)}
	if initial.Count == 0 {
		initial.TaskBlock = a.allocate(flow.Root.Size())
		initial.FailureAlert = true
		initial.FreshOperatorRetries = true
	}
	a.Initial = initial
	a.register(flow.Root, nil, nil, initial.Base, initial.At, false)
	return a
}

func (a *Attempt) register(t *workflow.Task, parent *record, siblings []*workflow.Task, base int64, at time.Time, copied bool) {
	r := &record{index: len(a.order), task: t, TaskState: TaskState{ID: strconv.FormatInt(base+int64(len(a.order))+1, 10), FullName: t.FullName, Group: t.Local == nil,
		Config: config.Merge(t.Local, t.Controls), Export: config.Merge(t.Export), Store: &config.Object{}, Error: &config.Object{},
		Upstreams: make([]string, len(t.Upstream)), State: "blocked", UpdatedAt: at}, staticExport: t.Export}
	if parent != nil {
		r.parent = parent
		r.ParentID = &parent.ID
		for i, j := range t.Upstream {
			r.Upstreams[i] = a.rows[siblings[j]].ID
		}
	} else if r.Group {
		// Admission plans the root even when the executor loop is disabled.
		r.State = "planned"
	}
	if t.Export != nil {
		r.Config.Set("_export", t.Export)
	}
	// A fetched definition exposes its schedule and SLA on ^sub, not on
	// the caller or its check. Only the independent root runs those rules.
	var definition *config.Object
	if parent == nil {
		definition = a.flow.Config
	} else if parent.task.Operator == "http_call" && strings.HasSuffix(t.FullName, "^sub") {
		definition = parent.result.subtasks
	}
	if definition != nil {
		for _, key := range []string{"schedule", "sla"} {
			if definition.Has(key) {
				r.Config.Set(key, definition.Get(key))
			}
		}
	}
	r.copied = copied
	if previous := a.rows[t]; previous != nil {
		// A copied group keeps its consumed budget. A new invocation of
		// an operator starts fresh, even if it previously generated tasks.
		if r.Group || !a.Initial.FreshOperatorRetries {
			r.StateParams.Count = previous.StateParams.Count
		}
	} else if old := a.reuse[t.FullName]; old != nil && !copied {
		r.Config, r.staticExport = old.Config, old.staticExport
		r.Export, r.Store = old.Export, old.Store
		r.result = old.result
		// Server-side reuse copies a completed producer, not an instruction
		// to insert its generated subtree again. Local resume is different.
		r.result.subtasks = nil
		if !r.Group {
			r.State = "success"
		}
	}
	a.rows[t] = r
	a.order = append(a.order, r)
	for _, child := range t.Children {
		a.register(child, r, t.Children, base, at, copied)
	}
}

func (a *Attempt) Snapshot() []TaskState {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows := make([]TaskState, len(a.order))
	for i, r := range a.order {
		rows[i] = r.TaskState
		if p := r.StateParams.PollState; p != nil && (p.QueryTarget != "" || p.Job != nil) {
			public := *p
			public.QueryTarget, public.Job = "", nil
			rows[i].StateParams.PollState = &public
		}
		// Java exposes a dispatched task as running before an agent takes it.
		if rows[i].State == "queued" {
			rows[i].State = "running"
		}
	}
	return rows
}

// ErrDuplicateResume means the source cannot be indexed by full task name.
var ErrDuplicateResume = errors.New("cannot resume: duplicate task names in the source selection")

// Select is called only after the attempt has finished. Resolve against its
// graph before looking up full names in the independently selected revision.
func (a *Attempt) Select(from string) (Reuse, error) {
	if a.unknown {
		return nil, errors.New("task outcome unknown; inspect effects before recovery")
	}
	// AttemptResource indexes the entire source graph for --resume-from.
	// For --resume, TaskControl indexes only successes. A unique success
	// can predate the latest generation; never silently pick among several.
	out := make(Reuse)
	var generated map[*workflow.Task][]*workflow.Task
	if from != "" {
		generated = make(map[*workflow.Task][]*workflow.Task)
	}
	for _, r := range a.order {
		if r.parent == nil || from == "" && r.State != "success" {
			continue
		}
		if out[r.FullName] != nil {
			return nil, ErrDuplicateResume
		}
		out[r.FullName] = r
		// Generated roots use ^, static children use +. Keep creation
		// order for ^check and include monitor and failure tasks.
		if from != "" && strings.HasPrefix(r.FullName[len(r.parent.FullName):], "^") {
			parent := r.parent.task
			generated[parent] = append(generated[parent], r.task)
		}
	}
	if from == "" {
		return out, nil
	}
	before, err := a.flow.Predecessors(from, generated)
	if err != nil {
		return nil, err
	}
	for _, r := range a.order {
		if !before[r.FullName] {
			delete(out, r.FullName)
		} else if r.State != "success" {
			return nil, fmt.Errorf("resuming non-successful tasks is not allowed: task_id=%s", r.ID)
		}
	}
	return out, nil
}

// TaskEvent records operator output, not evaluated inputs. A generated
// definition is saved once, before any of its children can start.
type TaskEvent struct {
	Index    int
	State    string
	At       time.Time
	Block    *TaskBlock     `json:",omitempty"`
	Export   *config.Object `json:",omitempty"`
	Store    *config.Object `json:",omitempty"`
	Subtasks *config.Object `json:",omitempty"`
	Reset    []string       `json:",omitempty"`
	Message  string         `json:",omitempty"`
	Unknown  bool           `json:",omitempty"`
	RetryAt  *time.Time     `json:",omitempty"`
	Poll     *PollState     `json:",omitempty"`
}

func resultEvent(state string, result taskResult) TaskEvent {
	return TaskEvent{State: state, Export: result.export, Store: result.store, Subtasks: result.subtasks, Reset: result.reset}
}

func treeSize(tasks []*workflow.Task) int {
	size := 0
	for _, t := range tasks {
		size += t.Size()
	}
	return size
}

func (a *Attempt) transition(t *workflow.Task, e TaskEvent, children []*workflow.Task) error {
	return a.commit(t, e, children, a.save)
}

func (a *Attempt) commit(t *workflow.Task, e TaskEvent, children []*workflow.Task, save func(TaskEvent) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.canceled {
		return context.Canceled
	}
	r := a.rows[t]
	if e.State == "queued" && (r.State == "queued" || r.State == "running") {
		return nil // recovered queue entry or safely re-entered poll
	}
	if r.State == e.State && (e.State == "success" || e.State == "error" || e.State == "group_error" || e.State == "running") {
		return nil // durable or reused
	}
	e.Index, e.At = r.index, time.Now().UTC().Truncate(time.Second)
	if len(children) > 0 {
		block := a.allocate(treeSize(children))
		e.Block = &block
	}
	if save != nil {
		if err := save(e); err != nil {
			return err
		}
	}
	a.apply(r, e, children)
	return nil
}

func (a *Attempt) apply(r *record, e TaskEvent, children []*workflow.Task) {
	previous := r.State
	if e.State != "sla" {
		r.State, r.UpdatedAt, r.RetryAt = e.State, e.At, e.RetryAt
	}
	switch e.State {
	case "queued", "running":
		if r.StartedAt == nil {
			at := e.At
			r.StartedAt = &at
			// The first dispatch also plans its enclosing groups. Derive
			// this on replay too, without starting a task timer for a group.
			for p := r.parent; p != nil && p.Group && p.State == "blocked"; p = p.parent {
				p.State, p.UpdatedAt = "planned", e.At
			}
		}
		if previous == "retry_waiting" || previous == "group_retry_waiting" {
			r.followups, r.result = nil, taskResult{}
			r.Error, r.Export, r.Store = &config.Object{}, config.Merge(r.staticExport), &config.Object{}
		}
	case "retry_waiting", "group_retry_waiting":
		if e.Poll != nil {
			r.StateParams.PollState = e.Poll
		} else {
			r.StateParams.Count++
			if e.State == "group_retry_waiting" {
				r.StateParams.PollState = nil
			}
		}
	case "sla":
		// The monitor may fire during a group retry wait or an error
		// handler. It doesn't complete the root or consume its retry.
		a.slaFired = true
	case "handling", "failing":
		r.State, r.handlers = "planned", children
	case "error":
		// Old journals don't have separate group events. Propagate only
		// through ancestors whose outcome is already irrevocable.
		for p := r.parent; p != nil; p = p.parent {
			if !e.Unknown && (p.task.OnError != nil || p.task.Retry.Limit != 0 || p.parent == nil && a.Initial.FailureAlert) {
				break
			}
			p.State, p.UpdatedAt, p.RetryAt = "group_error", e.At, nil
			if p.handlers != nil && p.Error.Has("message") {
				// An interrupted handler does not replace its owner's
				// original direct failure with a descendant failure.
				p.State = "error"
			}
		}
	case "planned", "success":
		if !r.Group && previous != "planned" {
			r.followups = children
			r.result = taskResult{export: e.Export, store: e.Store, subtasks: e.Subtasks, reset: e.Reset}
			if e.Export != nil {
				r.Export = config.Merge(r.staticExport, e.Export)
			}
			if e.Store != nil {
				r.Store = e.Store
			}
		}
	}
	if e.State == "error" || e.State == "retry_waiting" && e.Poll == nil || e.State == "handling" && previous == "running" {
		r.Error = &config.Object{}
		r.Error.Set("message", e.Message)
		if e.Unknown {
			a.unknown = true
			r.Error.Set("code", "OUTCOME_UNKNOWN")
		}
	}
	if e.Block != nil {
		base := e.Block.Base - int64(len(a.order))
		for _, child := range children {
			a.register(child, r, children, base, e.Block.At, r.copied || r.StateParams.Count != 0)
		}
	}
}

// Use the registered export, which can come from a reused group in a
// different revision. Replay must not evaluate a policy expression.
func (r *record) hasRetryPolicy() bool {
	if r.task.Local != nil && r.task.Local.Has("_retry") {
		return true
	}
	for ; r != nil; r = r.parent {
		if r.staticExport != nil && r.staticExport.Has("_retry") {
			return true
		}
	}
	return false
}

// Restore replays only data into the pinned revision. It never evaluates a
// template, starts an operator or publishes an HTTP-visible partial graph.
func (a *Attempt) Restore(e TaskEvent) error {
	invalid := errors.New("invalid stored task transition")
	if e.Index < 0 || e.Index >= len(a.order) {
		return invalid
	}
	r := a.order[e.Index]
	if a.rows[r.task] != r || (e.RetryAt != nil) != (e.State == "retry_waiting" || e.State == "group_retry_waiting") ||
		e.Poll != nil && (e.State != "retry_waiting" || !e.Poll.valid(r)) {
		return invalid
	}
	var children []*workflow.Task
	switch e.State {
	case "queued", "running":
		if r.Group || r.State != "blocked" && r.State != "retry_waiting" && r.State != "group_retry_waiting" &&
			!(e.State == "running" && r.State == "queued") {
			return invalid
		}
	case "planned":
		if r.Group {
			if r.State != "group_retry_waiting" {
				return invalid
			}
		} else if r.State == "running" {
			var err error
			children, err = r.task.Followups(e.Subtasks)
			if err != nil || len(children) == 0 {
				return invalid
			}
		} else {
			return invalid
		}
	case "sla":
		if r.parent != nil || a.Initial.SLAAt == nil || a.slaFired ||
			!(r.State == "blocked" || r.State == "planned" || r.State == "group_retry_waiting") {
			return invalid
		}
		children = a.flow.SLA.Tasks
	case "handling", "failing":
		alert := r.parent == nil && a.Initial.FailureAlert
		if (e.State == "failing") != alert || r.handlers != nil ||
			!(r.State == "running" || r.State == "planned" || r.Group && r.State == "blocked") {
			return invalid
		}
		if alert {
			children = append(children, r.task.FailureAlert())
		}
		if e.Export != nil {
			if r.task.OnError == nil || !e.Export.Has("error") {
				return invalid
			}
			handler, err := r.task.ErrorTask(e.Export)
			if err != nil {
				return invalid
			}
			children = append(children, handler)
		} else if !alert {
			return invalid
		}
	case "retry_waiting":
		if r.State != "running" || e.Poll == nil && !r.hasRetryPolicy() {
			return invalid
		}
	case "group_retry_waiting":
		if !(r.State == "planned" || r.Group && r.State == "blocked") || r.handlers != nil || r.StateParams.Count >= r.task.Retry.Limit {
			return invalid
		}
		if r.Group {
			children = r.task.Children
		}
	case "error":
		if r.State != "running" && !(r.State == "planned" && r.handlers != nil) {
			return invalid
		}
	case "success", "group_error":
		if r.State != "running" && r.State != "planned" && !(r.Group && r.State == "blocked") {
			return invalid
		}
	default:
		return invalid
	}
	if (len(children) > 0) != (e.Block != nil) || e.Block != nil && (e.Block.Base < 0 || treeSize(children) != e.Block.Count) {
		return invalid
	}
	a.apply(r, e, children)
	return nil
}

// An unfinished start may already have crossed an external effect boundary.
// Close all such tasks before any other work can run in a recovered attempt.
func (a *Attempt) interrupted() error {
	for _, r := range a.order {
		// No insert is possible before the reservation. After a receipt
		// only a status GET can be re-entered. Fence the gap between them.
		if bqJobOperator(r.task.Operator) {
			if p := r.StateParams.PollState; p == nil || p.Job.Submitted {
				continue
			}
		}
		// Waits have no external effects and require commits child admission
		// with the parent's next poll. HTTP can already have reached its peer.
		if r.State == "running" && r.task.Operator != "require" && r.task.Operator != "wait" {
			if err := a.transition(r.task, TaskEvent{State: "error", Message: ErrUnknown.Error(), Unknown: true}, nil); err != nil {
				return err
			}
		}
	}
	if a.unknown {
		return ErrUnknown
	}
	return nil
}

// OutcomeUnknown is read after completion, like Select. An ambiguous effect
// is not an ordinary failed dependency that may be ignored or retried.
func (a *Attempt) OutcomeUnknown() bool { return a.unknown }

func (a *Attempt) Execute(ctx context.Context, settings config.Settings, when time.Time, host Host) error {
	a.save = host.Save
	defer func() { a.reuse, a.save = nil, nil }()
	if err := a.interrupted(); err != nil {
		return err
	}
	root := a.flow.Root
	// A crash between a terminal root commit and Finish must not turn a
	// previously early finish into a violation. Legacy roots could report
	// group_error before unrelated siblings had drained.
	if a.Initial.FailureAlert {
		switch a.rows[root].State {
		case "success":
			return nil
		case "group_error":
			return errors.New("workflow failed")
		}
	}
	q := scheduler{host: host, session: &session{time: when}, attempt: a, revision: settings.Revision, ready: []*step{{task: root, params: settings.Params}}, remaining: settings.MaxWorkflowTasks - len(a.order)}
	return q.run(ctx, workflow.Plan{}, settings, a.flow.SLA, a.Initial.SLAAt)
}
