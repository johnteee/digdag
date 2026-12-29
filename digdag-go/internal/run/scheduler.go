package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// Only the scheduler mutates the graph. A step first waits for upstream
// siblings, then for any children (including those returned by an operator).
type step struct {
	task       *workflow.Task
	parent     *step
	children   []step
	waiting    int // upstreams before dispatch; runnable or active children afterwards
	downstream []*step
	params     *config.Object // incoming scope, before this step's export or store
	result     taskResult
	started    bool // local operator started; polls continue the same invocation
	retryAt    time.Time
	poll       PollState
	direct     error  // operator failure, as opposed to a failed descendant
	failure    error  // retained while an error handler runs
	message    string // error.message for an enclosing handler
}

type scheduler struct {
	host      Host
	session   *session
	attempt   *Attempt // nil for a local run
	ready     []*step
	monitor   []step                 // separate storage: running workers hold pointers into root.children
	delayed   []*step                // latest deadline first
	retries   map[*workflow.Task]int // local session only
	revision  string
	remaining int
	failures  []error
	stateErr  error
}

// Only stores leave a subtree. Keep updates separate until they meet the
// incoming scope: object -> scalar -> object is not an associative merge.
func (n *step) appendStores(layers []*config.Object) []*config.Object {
	if len(n.result.reset) != 0 {
		// A reset applies to the visible prefix only, never to parallel
		// siblings or an earlier snapshot shared with another attempt.
		base := layers[0]
		if len(layers) > 1 {
			base = config.Merge(layers...)
		}
		layers = append(layers[:0], n.result.resetParams(base))
	}
	if n.result.store != nil {
		layers = append(layers, n.result.store)
	}
	for i := range n.children {
		layers = n.children[i].appendStores(layers)
	}
	return layers
}

// At each level Java's TaskTree visits upstreams recursively in declaration
// order, once per sibling, then walks each sibling's subtree in preorder.
// A single edge can reuse its predecessor's incoming scope directly.
func (n *step) collectStores() {
	up := n.task.Upstream
	if len(up) == 0 {
		return
	}
	siblings := n.parent.children
	layers := []*config.Object{n.params}
	if len(up) == 1 {
		prev := &siblings[up[0]]
		layers[0] = prev.params
		layers = prev.appendStores(layers)
	} else {
		seen := make([]bool, len(siblings))
		var visit func(int)
		visit = func(i int) {
			if seen[i] {
				return
			}
			seen[i] = true
			for _, earlier := range siblings[i].task.Upstream {
				visit(earlier)
			}
			layers = siblings[i].appendStores(layers)
		}
		for _, i := range up {
			visit(i)
		}
	}
	if len(layers) == 1 {
		n.params = layers[0]
	} else {
		n.params = config.Merge(layers...)
	}
}

func (q *scheduler) childParams(n *step) *config.Object {
	params := n.params
	export := n.task.Export
	if q.attempt != nil {
		export = q.attempt.rows[n.task].staticExport
	}
	if n.result.export != nil {
		export = config.Merge(export, n.result.export)
	}
	if n.task.Operator == "http" && len(n.result.reset) != 0 {
		// A check sees the same replacement order as a downstream consumer.
		if export != nil {
			params = config.Merge(params, export)
		}
		params = config.Merge(n.result.resetParams(params), n.result.store)
	} else if export != nil || n.result.store != nil {
		params = config.Merge(params, export, n.result.store)
	}
	return params
}

func (q *scheduler) expand(n *step, tasks []*workflow.Task) []step {
	params := q.childParams(n)
	// Count only children that can still make progress. A failed dependency
	// never wakes its downstream, but independent branches still have to drain.
	children := make([]step, len(tasks))
	for i, task := range tasks {
		child := &children[i]
		*child = step{task: task, params: params, parent: n, waiting: len(task.Upstream)}
		if child.waiting == 0 {
			n.waiting++
			q.ready = append(q.ready, child)
		}
		for _, index := range task.Upstream {
			up := &children[index]
			up.downstream = append(up.downstream, child)
		}
	}
	return children
}

func (q *scheduler) reserve(tasks []*workflow.Task) error {
	size := treeSize(tasks)
	if size > 0 && size > q.remaining {
		return fmt.Errorf("Too many tasks. Remaining: %d, Adding: %d", q.remaining, size)
	}
	q.remaining -= size
	return nil
}

// Java inserts SLA monitor and failure-alert rows without a limit check, but
// every later generated task counts them. The count may go negative.
func (q *scheduler) charge(tasks []*workflow.Task) {
	q.remaining -= treeSize(tasks)
}

// A successful command is not yet a successful producer. Commit its output
// and both generated roots together before dispatching either of them.
func (q *scheduler) finish(n *step, result taskResult, err error) {
	if result.poll != nil {
		if q.attempt == nil && result.poll.State.Request != nil {
			// This exchange has a known outcome. A local interruption during
			// backoff is not an open request; record a fresh start on dispatch.
			if q.stateErr = q.session.record("failed", n.task.LocalKey()); q.stateErr != nil {
				return
			}
			n.started = false
		}
		n.poll = result.poll.State
		q.delay(n, result.poll.At)
		return
	}
	if err == nil {
		var tasks []*workflow.Task
		tasks, err = n.task.Followups(result.subtasks)
		if err == nil && len(tasks) != 0 {
			if err = q.reserve(tasks); err == nil {
				n.result = result
				if q.attempt != nil {
					q.stateErr = q.attempt.transition(n.task, resultEvent("planned", result), tasks)
					if q.stateErr != nil {
						return
					}
				}
				n.children = q.expand(n, tasks)
				return
			}
		}
	}
	if err != nil {
		if retry, ok := err.(retryable); ok && q.retry(n, retry.policy, err) {
			return
		}
		n.direct, n.message = err, err.Error()
		n.failure = fmt.Errorf("%s: %w", n.task.FullName, err)
		if q.attempt == nil {
			// Local Run reports every terminal ERROR row, including an
			// earlier generation of a group that ultimately succeeds.
			q.failures = append(q.failures, n.failure)
		}
		if q.handle(n) {
			return
		}
	} else {
		n.result = result
	}
	q.complete(n)
}

func (q *scheduler) delay(n *step, at time.Time) {
	n.retryAt = at
	if !at.After(time.Now()) {
		q.ready = append(q.ready, n)
		return
	}
	i, _ := slices.BinarySearchFunc(q.delayed, at, func(other *step, target time.Time) int {
		return target.Compare(other.retryAt)
	})
	q.delayed = slices.Insert(q.delayed, i, n)
}

// A wait never occupies an execution slot. A server records the deadline
// before retiring the failed execution, so a restart cannot reset the delay.
func (q *scheduler) retry(n *step, policy workflow.Retry, direct error) bool {
	if policy.Limit == 0 || errors.Is(n.failure, ErrUnknown) {
		return false
	}
	count := q.retries[n.task]
	if q.attempt != nil {
		row := q.attempt.rows[n.task]
		if row.handlers != nil || row.State == "group_error" {
			return false // the error decision was already committed
		}
		count = row.StateParams.Count
	}
	if count >= policy.Limit {
		return false
	}
	// Reserve static copies with the wait itself. Otherwise another branch
	// could consume the last slots during a delay or across a restart.
	if n.task.Local == nil {
		if err := q.reserve(n.task.Children); err != nil {
			n.failure = errors.Join(n.failure, err)
			if q.attempt == nil {
				q.failures = append(q.failures, err)
			}
			return false
		}
	}
	at := time.Now().UTC().Add(policy.Delay(count))
	if q.attempt != nil {
		e := TaskEvent{State: "group_retry_waiting", RetryAt: &at}
		if direct != nil {
			e.State, e.Message = "retry_waiting", direct.Error()
		}
		q.stateErr = q.attempt.transition(n.task, e, n.task.Children)
	} else {
		if n.started {
			q.stateErr = q.session.record("failed", n.task.LocalKey())
			n.started = false
		}
		if q.retries == nil {
			q.retries = make(map[*workflow.Task]int)
		}
		q.retries[n.task] = count + 1
	}
	if q.stateErr == nil {
		if direct == nil {
			n.poll = PollState{}
		}
		n.children, n.result, n.failure, n.message = nil, taskResult{}, nil, ""
		q.delay(n, at)
	}
	return true
}

// A handler receives descendant stores in graph order, not completion order.
// It has no dependency edge from the failed task and cannot turn it green.
func (q *scheduler) handle(n *step) bool {
	alert := n.parent == nil && (q.attempt == nil || q.attempt.Initial.FailureAlert)
	if !alert && n.task.OnError == nil || errors.Is(n.failure, ErrUnknown) {
		return false
	}
	var tasks []*workflow.Task
	if q.attempt != nil {
		r := q.attempt.rows[n.task]
		tasks = r.handlers
		if tasks == nil && (r.State == "error" || r.State == "group_error") {
			return false
		}
	}
	if tasks == nil {
		e := TaskEvent{State: "handling"}
		if alert {
			e.State = "failing"
			tasks = append(tasks, n.task.FailureAlert())
			q.charge(tasks)
		}
		if n.task.OnError != nil {
			base, _ := n.task.OnError.Nested("_export") // validated during compilation
			layers := []*config.Object{config.Merge(base)}
			for i := range n.children {
				layers = n.children[i].appendStores(layers)
			}
			if n.parent == nil {
				for i := range q.monitor {
					layers = q.monitor[i].appendStores(layers)
				}
			}
			export := config.Merge(layers...)
			detail := &config.Object{}
			detail.Set("message", n.message)
			export.Set("error", detail)
			handler, err := n.task.ErrorTask(export)
			if err == nil {
				err = q.reserve([]*workflow.Task{handler})
				if err != nil && q.attempt != nil {
					Logf(LogWarn, "Failed to add error tasks because of task limit: %v", err)
				}
			}
			if err != nil {
				n.failure = errors.Join(n.failure, err)
				if q.attempt == nil {
					q.failures = append(q.failures, err)
				}
				if !alert {
					return false
				}
			} else {
				e.Export = export
				tasks = append(tasks, handler)
			}
		}
		if q.attempt != nil {
			if n.direct != nil {
				e.Message = n.direct.Error()
			}
			q.stateErr = q.attempt.transition(n.task, e, tasks)
			if q.stateErr != nil {
				return true
			}
		}
	}
	if n.parent == nil {
		// No caller consumes stores from the root. Its ordinary children
		// have drained; run the alert and _error independently.
		n.children = q.expand(n, tasks)
	} else {
		// Retain this subtree for an enclosing handler's store collection.
		n.waiting = 1
		n.children = append(n.children, step{task: tasks[0], parent: n, params: q.childParams(n)})
		q.ready = append(q.ready, &n.children[len(n.children)-1])
	}
	return true
}

func (q *scheduler) publish(n *step) error {
	if q.attempt != nil {
		e := TaskEvent{State: "success"}
		if n.direct != nil {
			e = TaskEvent{State: "error", Message: n.direct.Error(), Unknown: errors.Is(n.direct, ErrUnknown)}
		} else if n.failure != nil {
			e.State = "group_error"
		} else if len(n.children) == 0 {
			e = resultEvent("success", n.result)
		}
		return q.attempt.transition(n.task, e, nil)
	}
	if q.session.file == nil {
		// --no-save must not cache successes even within a group retry.
		return nil
	}
	name := n.task.LocalKey()
	if n.started {
		if errors.Is(n.failure, ErrUnknown) {
			return nil // leave the start open, including under --rerun
		}
		if n.failure != nil {
			return q.session.record("failed", name)
		}
		if err := q.session.publish(name, n.result); err != nil {
			return err
		}
		q.session.saved[name] = savedTask{event: "success", result: n.result}
	} else if n.failure == nil && n.task.Local == nil && q.session.saved[name].event != "group" {
		return q.session.record("group", name)
	}
	return nil
}

func (q *scheduler) complete(n *step) {
	for {
		if q.stateErr = q.publish(n); q.stateErr != nil {
			return
		}
		if q.retries != nil && n.task.Local != nil {
			// A later group generation gets a fresh operator invocation.
			delete(q.retries, n.task)
		}
		parent := n.parent
		if parent == nil {
			if q.attempt != nil && n.failure != nil {
				q.failures = append(q.failures, n.failure)
			}
			return
		}
		if n.failure == nil {
			for _, next := range n.downstream {
				next.waiting--
				if next.waiting == 0 {
					parent.waiting++
					q.ready = append(q.ready, next)
				}
			}
		}
		if parent.failure != nil && n.failure != nil {
			parent.failure = errors.Join(parent.failure, n.failure)
			parent.message = n.message
		}
		parent.waiting--
		if parent.waiting != 0 || parent.parent == nil && parent.children == nil {
			return // the monitor can finish while the root is waiting to retry
		}
		n = parent
		if n.failure != nil {
			continue // handlers have drained; never schedule them twice
		}
		n.collectFailures(n.children)
		if n.parent == nil {
			n.collectFailures(q.monitor)
		}
		if n.failure != nil && (q.retry(n, n.task.Retry, nil) || q.handle(n)) {
			return
		}
	}
}

func (n *step) collectFailures(children []step) {
	for i := range children {
		child := &children[i]
		if child.failure != nil {
			n.failure = errors.Join(n.failure, child.failure)
			n.message = child.message
		}
	}
}

// prepare returns true only when this step needs a new operator invocation.
func (q *scheduler) prepare(n *step, plan workflow.Plan) bool {
	t := n.task
	if n.retryAt.IsZero() {
		n.collectStores()
	}
	if a := q.attempt; a != nil {
		r := a.rows[t]
		if r.StateParams.PollState != nil {
			n.poll = *r.StateParams.PollState
		}
		switch {
		case r.RetryAt != nil:
			if n.retryAt.IsZero() {
				q.delay(n, *r.RetryAt)
				return false
			}
		case len(r.followups) > 0:
			// Rebuild scopes from the committed expansion, never by
			// reading a live file or re-evaluating the producer.
			n.result = r.result
			n.children = q.expand(n, r.followups)
			return false
		case !r.Group && r.State == "success":
			n.result = r.result
			q.complete(n)
			return false
		case !r.Group && (r.State == "error" || r.handlers != nil):
			q.finish(n, taskResult{}, errors.New(fmt.Sprint(r.Error.Get("message"))))
			return false
		}
	}
	if t.Local == nil {
		if len(t.Children) == 0 {
			q.complete(n)
			return false
		}
		if !n.retryAt.IsZero() && q.attempt != nil {
			q.stateErr = q.attempt.transition(t, TaskEvent{State: "planned"}, nil)
			if q.stateErr != nil {
				return false
			}
		}
		n.children = q.expand(n, t.Children)
		return false
	}
	if q.attempt != nil || n.started || n.poll.WaitStart != 0 {
		return true // a poll continues the original invocation
	}
	key := t.LocalKey()
	saved := q.session.saved[key]
	switch {
	case !plan.CanRun(t):
		fmt.Fprintf(os.Stderr, "%s: Skipped (outside selection)\n", t.FullName)
		if saved.event != "empty" {
			q.stateErr = q.session.record("empty", key)
		}
		if q.stateErr == nil {
			q.complete(n)
		}
	case plan.CanRestore(t) && saved.event != "":
		fmt.Fprintf(os.Stderr, "%s: Skipped (saved %s)\n", t.FullName, saved.event)
		q.finish(n, saved.result, nil)
	default:
		// A first wait must leave a valid journal, but unlike a command
		// it is safe to repeat if interrupted before its hooks.
		event := "start"
		if t.Operator == "wait" {
			event = "wait"
		}
		if q.stateErr = q.session.record(event, key); q.stateErr != nil {
			return false
		}
		n.started = event == "start"
		fmt.Fprintf(os.Stderr, "%s: %s>\n", t.FullName, t.Operator)
		return true
	}
	return false
}

func (q *scheduler) run(ctx context.Context, plan workflow.Plan, settings config.Settings, sla *workflow.SLA, deadline *time.Time) error {
	type completion struct {
		step   *step
		result taskResult
		err    error
	}
	done := make(chan completion)
	active := 0
	slots := q.host.Slots
	start := func(n *step) {
		active++
		go func() {
			local := settings
			local.Params = n.params
			result, err := q.execute(ctx, n, local)
			done <- completion{n, result, err}
		}()
	}
	root := q.ready[0]
	if q.attempt != nil && q.attempt.rows[root.task].handlers != nil {
		// The error decision already includes the handler's input. Don't
		// make recovery wait on a monitor that fired *during* the handler.
		root.failure = errors.New("workflow failed")
		q.ready = q.ready[:0]
		q.handle(root)
	}
	var alarm <-chan time.Time
	if deadline != nil && len(root.task.Children) > 0 {
		if q.attempt != nil && q.attempt.slaFired {
			q.monitor = q.expand(root, sla.Tasks)
		} else {
			t := time.NewTimer(time.Until(*deadline))
			defer t.Stop()
			alarm = t.C
		}
	}
	var queued []*step
	var timer *time.Timer
	var unknown bool
	for active > 0 || q.stateErr == nil && (len(q.ready) > 0 || len(queued) > 0 || len(q.delayed) > 0) {
		var wake <-chan time.Time
		var stop <-chan struct{}
		var available chan struct{}
		if ctx.Err() != nil || unknown {
			// Stop dispatch, including retries scheduled before an SLA
			// delivery became uncertain. Unlike shutdown, keep recording
			// results from workers already in flight.
			if active == 0 {
				break
			}
		} else if q.stateErr == nil {
			stop = ctx.Done()
			// Don't wait for a free worker to insert the monitor. The
			// generated tasks themselves compete for slots like any others.
			if alarm != nil && !time.Now().Before(*deadline) {
				alarm = nil
				if q.attempt != nil {
					q.stateErr = q.attempt.transition(root.task, TaskEvent{State: "sla"}, sla.Tasks)
					if q.stateErr != nil {
						continue
					}
				}
				q.charge(sla.Tasks)
				q.monitor = q.expand(root, sla.Tasks)
			}
			if len(queued) > 0 {
				available = slots
			}
			if i := len(q.delayed) - 1; i >= 0 {
				wait := time.Until(q.delayed[i].retryAt)
				if wait <= 0 {
					q.ready = append(q.ready, q.delayed[i])
					q.delayed = q.delayed[:i]
				} else if len(q.ready) == 0 {
					if timer == nil {
						timer = time.NewTimer(wait)
						defer timer.Stop()
					} else {
						timer.Reset(wait)
					}
					wake = timer.C
				}
			}
			// Local preparation writes a command start. Server dispatch instead
			// starts the TTL even when all workers are busy, without starting
			// a goroutine or recording an ambiguous effect for queued work.
			if len(q.ready) > 0 && (q.attempt != nil || slots == nil || active+len(queued) < cap(slots)) {
				n := q.ready[0]
				q.ready = q.ready[1:]
				if !q.prepare(n, plan) {
					continue
				}
				if slots == nil {
					start(n)
					continue
				}
				if len(queued) == 0 {
					select {
					case slots <- struct{}{}:
						start(n)
						continue
					default:
					}
				}
				if q.attempt != nil {
					q.stateErr = q.attempt.transition(n.task, TaskEvent{State: "queued"}, nil)
				}
				queued = append(queued, n)
				continue
			}
		}
		// Drain running workers even after a storage failure, but never
		// dispatch or publish further work against a broken journal.
		select {
		case <-stop:
		case <-alarm:
		case <-wake:
		case available <- struct{}{}:
			start(queued[0])
			queued = queued[1:]
		case r := <-done:
			active--
			// A worker closing its log isn't a committed result. Take its
			// completion before this scheduler can reuse the slot, or a
			// queued command can start ahead of an unknown outcome.
			if slots != nil {
				<-slots
			}
			if ctx.Err() != nil || r.err == context.Canceled {
				continue // drain without publishing results or scheduling hooks
			}
			if q.stateErr == nil {
				if q.attempt == nil && r.step.task.Operator == "wait" && r.result.poll == nil {
					// From here a wait can start a check or error handler.
					if q.stateErr = q.session.record("start", r.step.task.LocalKey()); q.stateErr != nil {
						continue
					}
					r.step.started = true
				}
				if errors.Is(r.err, ErrUnknown) {
					unknown = true
				}
				q.finish(r.step, r.result, r.err)
			} else if r.err != nil {
				q.failures = append(q.failures, fmt.Errorf("%s: %w", r.step.task.FullName, r.err))
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if q.stateErr != nil {
		q.failures = append(q.failures, q.stateErr)
	}
	if unknown && len(q.failures) == 0 {
		// The root may still have queued children and never reach complete.
		return ErrUnknown
	}
	return errors.Join(q.failures...)
}
