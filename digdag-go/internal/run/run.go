// Package run executes trusted local workflows and server attempts.
package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

type Options struct {
	Project  string
	Workflow string
	Save     string
	NoSave   bool
	Session  string
	Inputs   config.Inputs
	workflow.Selection
}

// TaskLog belongs to one operator invocation, not to the scheduler or the
// process. A failed log sink reports a diagnostic, never an operator failure.
type TaskLog interface {
	io.Writer
	Message(level, text string)
	Close()
}

// Host supplies the attempt services shared by local and server workflows.
// run and scheduler have a live Project. An archive server instead supplies
// a disposable Workspace for each command from its pinned revision.
type Host struct {
	Project   string
	Slots     chan struct{}
	Workspace func() (string, error)
	Metadata  func(context.Context, string, *config.Object, PollState) (*config.Object, *Poll, error)
	Param     func(context.Context, *workflow.Task, *config.Object) (*config.Object, error)
	PG        func(context.Context, PGTask) (*config.Object, *Poll, error)
	BQ        func(context.Context, BQTask) (*config.Object, *Poll, error)
	Mail      func(context.Context, MailTask) error
	Notify    func(context.Context, string, string) error
	Log       func(task string) TaskLog
	Require   func(*workflow.Task, workflow.Requirement, PollState) (*Poll, error)
	Save      func(TaskEvent) error
	// Secret reads the project's or local store for each reference. The
	// value is used only for the process being started, never as a parameter.
	Secret func(key string) (string, bool, error)
	// StoredZones restores call> timezone names from a revision an earlier
	// binary already accepted. Fresh archives leave this false.
	StoredZones bool
}

func Execute(opts Options, settings config.Settings, local func(context.Context, string, workflow.Workflow, time.Time, *config.Settings) (Host, func())) error {
	project, err := opts.ProjectDir(settings.Params)
	if err != nil {
		return err
	}
	w, err := workflow.Load(project, opts.Workflow, settings.Params, settings.DryRun)
	if err != nil {
		return err
	}
	plan, err := w.Select(opts.Selection)
	if err != nil {
		return err
	}
	remaining := settings.MaxWorkflowTasks - w.Root.Size()
	if remaining < 0 {
		return fmt.Errorf("Too many tasks. Limit: %d", settings.MaxWorkflowTasks)
	}
	if filepath.IsAbs(opts.Save) {
		opts.Save = filepath.Clean(opts.Save)
	} else {
		opts.Save = filepath.Join(project, opts.Save)
	}
	if settings.DryRun {
		message := "Dry run: operators are not executed."
		if !opts.NoSave {
			message += " Saved successes can skip tasks on later runs; use --no-save or a separate -o DIR."
		}
		Logf(LogInfo, "%s", message)
	}
	s, err := opts.openSession(project, w)
	if err != nil {
		return err
	}
	if s.file != nil {
		defer s.file.Close()
	} else if !settings.DryRun {
		Logf(LogWarn, "--no-save: previous task outcomes are not checked and this run cannot be resumed.")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	host, drain := local(ctx, project, w, s.time, &settings)
	defer drain()
	Logf(LogInfo, "session_time: %s", s.time.Format(timestamp))
	q := scheduler{host: host, session: s, revision: settings.Revision, ready: []*step{{task: w.Root, params: settings.Params}}, remaining: remaining}
	runAt := time.Now().In(w.Location)
	deadline := w.SLA.Deadline(runAt)
	if settings.DryRun && deadline != nil {
		// Java's session monitor first checks after one second. A preview
		// that finishes before that tick must not save unvisited SLA tasks.
		if first := runAt.Add(time.Second); deadline.Before(first) {
			deadline = &first
		}
	}
	if err := q.run(ctx, plan, settings, w.SLA, deadline); err != nil {
		if errors.Is(err, context.Canceled) {
			return fmt.Errorf("run interrupted; inspect task effects before recovery: %w", err)
		}
		return err
	}
	if s.file == nil {
		fmt.Fprintln(os.Stderr, "Success.")
	} else {
		fmt.Fprintf(os.Stderr, "Success. Task state is saved at %s.\n", s.file.Name())
	}
	return nil
}

func (q *scheduler) execute(ctx context.Context, n *step, settings config.Settings) (result taskResult, err error) {
	task := n.task
	if ctx.Err() != nil {
		return taskResult{}, ctx.Err()
	}
	if a := q.attempt; a != nil {
		if settings.DisableLocalAgent {
			// Snapshot reports a queued task as running, matching Java
			// after the executor loop takes it. The operator never starts,
			// so recovery can still run the task later.
			if err := a.transition(task, TaskEvent{State: "queued"}, nil); err != nil {
				return taskResult{}, err
			}
			<-ctx.Done()
			return taskResult{}, ctx.Err()
		}
		if err := a.transition(task, TaskEvent{State: "running"}, nil); err != nil {
			return taskResult{}, err
		}
	}
	var log TaskLog
	if q.host.Log != nil {
		log = q.host.Log(task.FullName)
		defer func() {
			switch {
			case ctx.Err() != nil:
				log.Message("WARN", "Task "+task.FullName+" interrupted.")
			case err != nil && task.Operator == "py":
				// OperatorManager logs the exception reason. Only the
				// task error (including _error) gets its runtime suffix.
				log.Message("ERROR", "Task failed with unexpected error: "+strings.TrimSuffix(err.Error(), " (runtime)"))
			case err != nil && task.Operator == "rb":
				log.Message("ERROR", "Task failed with unexpected error: "+err.Error())
			case err != nil:
				log.Message("ERROR", "Task "+task.FullName+" failed.\n"+err.Error())
			case task.Operator == "wait" && result.poll == nil && n.poll.WaitStart != 0:
				log.Message("INFO", "wait finished. start:"+time.UnixMilli(n.poll.WaitStart).UTC().Format(time.RFC3339Nano))
			}
			log.Close()
		}()
	}
	// Acknowledged jobs need only their recorded identity. Don't render
	// templates again or let a changed workspace turn a poll into a retry.
	if job := n.poll.Job; job != nil && job.Submitted && !job.Failed {
		return q.runBQ(ctx, n, nil, "")
	}
	// Hooks are definitions consumed by the scheduler, never expressions
	// or operator parameters. An exported retry, in contrast, is evaluated.
	params := config.Merge(settings.Params, task.Export).Without("_check").Without("_error")
	switch task.Operator {
	case "if", "loop", "for_each", "for_range":
		// Do not let parameter data add controls to a generated branch.
		if params.Has("_do") || params.Has("_else_do") {
			return taskResult{}, errors.New("_do and _else_do must be declared on the task")
		}
	}
	setRuntimeParams(params, q.session.time, task.FullName)
	input := config.Merge(params, task.Local)
	e := evaluation{Input: input, Params: params, Extended: settings.ExtendedSyntax, DryRun: settings.DryRun}
	all, err := e.inZone(ctx, q.session.time.Location())
	if ctx.Err() != nil {
		return taskResult{}, ctx.Err()
	}
	if err != nil {
		return taskResult{}, err
	}
	if err := task.CheckExecutor(all); err != nil {
		return taskResult{}, err
	}
	if !task.Local.Has("_type") {
		all.Set("_type", task.Operator)
		if command := all.Get(task.Operator + ">"); command != nil || !settings.DryRun {
			all.Set("_command", command)
		}
	}
	namespace := task.Operator
	if bqJobOperator(namespace) || namespace == "bq_ddl" {
		namespace = "bq"
	}
	if namespace == "pg" || namespace == "mail" || namespace == "bq" {
		defaults, err := all.Nested(namespace)
		if err != nil {
			return taskResult{}, err
		}
		if defaults != nil {
			if err := workflow.ValidateDefaults(defaults); err != nil {
				return taskResult{}, fmt.Errorf("%s: %w", task.Operator, err)
			}
			all = config.Merge(defaults, all)
		}
		if all.Has("password") {
			return taskResult{}, fmt.Errorf("%s> requires a secret, not a password parameter", task.Operator)
		}
	}
	if (log != nil || settings.DryRun || settings.ShowParams) && n.retryAt.IsZero() {
		var message string
		if task.Local.Has("_type") {
			message = fmt.Sprint("type: ", all.Get("_type"))
		} else {
			cmd := all.Get("_command")
			var text string
			if v, ok := cmd.(string); ok {
				text = v
			} else if cmd != nil {
				text, _ = config.JSON(cmd)
			}
			message = task.Operator + ">: " + text
		}
		if log != nil {
			log.Message("INFO", message)
		}
		if settings.DryRun || settings.ShowParams {
			if _, err := fmt.Fprintf(os.Stdout, "%s: %s\n", task.FullName, message); err != nil {
				return taskResult{}, err
			}
		}
	}
	if settings.ShowParams {
		doc, err := config.YAML(all, "  ")
		if err != nil {
			return taskResult{}, err
		}
		// One write keeps parallel task dumps separate, including child attempts.
		if _, err := fmt.Fprintf(os.Stdout, "%s: parameters:\n%s\n\n", task.FullName, doc); err != nil {
			return taskResult{}, err
		}
		if log != nil {
			log.Message("WARN", "\n"+doc)
		}
	}
	// Preserve selection, evaluation and completion (including _check and
	// saved successes). Only the operator call and its retry policy are skipped.
	if settings.DryRun {
		return taskResult{}, nil
	}
	var retry workflow.Retry
	if all.Has("_retry") {
		retry, err = workflow.ParseRetry(all.Get("_retry"))
		if err != nil {
			return taskResult{}, err
		}
	}
	secrets, all, err := prepareSecrets(task, all)
	if err != nil {
		return taskResult{}, err
	}
	result, err = q.operate(ctx, n, all, &settings, secrets, log)
	// Direct operator failures use BaseOperator semantics. Failures of a
	// generated tree instead use the owner's group policy in the scheduler.
	if err != nil && err != context.Canceled && retry.Limit > 0 && !errors.Is(err, ErrUnknown) {
		switch task.Operator {
		case "sh", "py", "rb", "call", "require", "http", "http_call", "param_set", "param_get", "pg", "mail", "embulk", "bq", "bq_load", "bq_extract", "bq_ddl":
			err = retryable{err, retry}
		}
	}
	return result, err
}

type retryable struct {
	error
	policy workflow.Retry
}

func (q *scheduler) operate(ctx context.Context, n *step, all *config.Object, settings *config.Settings, secrets taskSecrets, log TaskLog) (taskResult, error) {
	operator := n.task.Operator
	if job := n.poll.Job; job != nil && job.Failed {
		return taskResult{}, errors.New("BigQuery job failed")
	}
	switch operator {
	case "param_set", "param_get":
		if q.host.Param == nil {
			return taskResult{}, errors.New("param_server.type is required to use this operator")
		}
		store, err := q.host.Param(ctx, n.task, all)
		return taskResult{store: store}, err
	case "http", "http_call":
		return q.runHTTP(ctx, n, all, settings.HTTP, secrets.mounts, log)
	case "require":
		if done := n.poll.Finished; done != nil {
			if !*done {
				return taskResult{}, fmt.Errorf("Dependent workflow failed. Session id: %d, attempt id: %d", n.poll.SessionID, n.poll.AttemptID)
			}
			return taskResult{}, nil
		}
		req, err := workflow.Require(all, n.task.Local)
		if err != nil {
			return taskResult{}, err
		}
		poll, err := q.host.Require(n.task, req, n.poll)
		return taskResult{poll: poll}, err
	case "wait":
		poll, err := q.wait(ctx, n, all)
		return taskResult{poll: poll}, err
	case "notify":
		message := fmt.Sprint(all.Get("_command"))
		if err := workflow.CheckCommand(message); err != nil {
			return taskResult{}, err
		}
		// Like DefaultNotifier, an unconfigured sender accepts the task.
		if q.host.Notify == nil {
			return taskResult{}, nil
		}
		return taskResult{}, q.host.Notify(ctx, n.task.FullName, message)
	case "echo":
		if log != nil {
			fmt.Fprint(log, all.Get("_command"))
		}
		_, err := fmt.Fprintln(os.Stdout, all.Get("_command"))
		return taskResult{}, err
	case "fail":
		return taskResult{}, errors.New(fmt.Sprint(all.Get("_command")))
	case "s3_wait", "gcs_wait":
		store, poll, err := q.host.Metadata(ctx, operator, all, n.poll)
		if err != nil {
			return taskResult{}, err
		}
		if poll != nil && q.attempt != nil {
			if err := q.attempt.SavePoll(n.task, poll, q.attempt.save); err != nil {
				return taskResult{}, err
			}
		}
		if poll != nil {
			return taskResult{poll: poll}, nil
		}
		namespace := "s3"
		if operator == "gcs_wait" {
			namespace = "gcs_wait"
		}
		return taskResult{store: store, reset: []string{namespace, "last_object"}}, nil
	case "if":
		body, err := workflow.Conditional(all)
		return taskResult{subtasks: body}, err
	case "for_each":
		body, err := workflow.ForEach(all, settings.MaxWorkflowTasks)
		return taskResult{subtasks: body}, err
	case "loop":
		body, err := workflow.Loop(all, settings.MaxWorkflowTasks)
		return taskResult{subtasks: body}, err
	case "for_range":
		body, err := workflow.ForRange(all, settings.MaxWorkflowTasks)
		return taskResult{subtasks: body}, err
	case "bq_ddl", "bq_extract":
		return q.runBQ(ctx, n, all, "")
	case "sh", "py", "rb", "call", "pg", "mail", "embulk", "bq", "bq_load":
		project := q.host.Project
		if project == "" {
			var err error
			project, err = q.host.Workspace()
			if err != nil {
				return taskResult{}, err
			}
			defer os.RemoveAll(project)
		}
		dir, err := workflow.Workdir(project, all)
		if err != nil {
			return taskResult{}, err
		}
		files := workspace{project, dir, operator}
		if operator == "bq_load" {
			if name, ok := all.Get("schema").(string); ok {
				if err := q.loadBQSchema(ctx, files, all, name, settings.ExtendedSyntax); err != nil {
					return taskResult{}, err
				}
			}
			return q.runBQ(ctx, n, all, "")
		}
		if operator == "pg" || operator == "bq" {
			query, err := q.templateCommand(ctx, files, all, "query", "SQL", settings.ExtendedSyntax)
			if err != nil {
				return taskResult{}, err
			}
			if strings.TrimSpace(query) == "" {
				return taskResult{}, fmt.Errorf("%s> requires a SQL template or query", operator)
			}
			if err := workflow.CheckCommand(query); err != nil {
				return taskResult{}, err
			}
			if operator == "bq" {
				return q.runBQ(ctx, n, all, query)
			}
			return q.runPG(ctx, n, all, files, query, log)
		}
		if operator == "mail" {
			body, err := q.templateCommand(ctx, files, all, "body", "body", settings.ExtendedSyntax)
			if err != nil {
				return taskResult{}, err
			}
			if err := workflow.CheckCommand(body); err != nil {
				return taskResult{}, err
			}
			return taskResult{}, q.host.Mail(ctx, MailTask{all, body, log, files})
		}
		if operator == "call" {
			load := workflow.Call
			if q.host.StoredZones {
				load = workflow.CallStored
			}
			body, err := load(project, dir, all)
			return taskResult{subtasks: body}, err
		}
		defaults, err := all.Nested(operator)
		if err != nil {
			return taskResult{}, err
		}
		if defaults != nil {
			// Unlike sh and py, rb can be ordinary data in existing projects.
			// Validate inherited defaults only where they become executable.
			if operator == "rb" || operator == "embulk" {
				if err := workflow.ValidateDefaults(defaults); err != nil {
					return taskResult{}, fmt.Errorf("%s: %w", operator, err)
				}
			}
			all = config.Merge(defaults, all)
		}
		workdir := filepath.Join(project, dir)
		if operator == "py" || operator == "rb" {
			return q.runScript(ctx, operator, project, workdir, all, secrets, log)
		}
		if operator == "embulk" {
			return taskResult{}, q.runEmbulk(ctx, project, dir, all, secrets, settings.ExtendedSyntax, log)
		}
		return taskResult{}, q.runShell(ctx, project, workdir, all, secrets, log)
	default:
		return taskResult{}, fmt.Errorf("unsupported operator %q", operator)
	}
}

// An unobserved exit has no terminal event: the durable start must keep
// blocking future attempts, including forced reruns.
var ErrUnknown = errors.New("outcome unknown")

// The raw properties can contain credentials. Filter inherited
// settings without changing the process environment of an embedded run.
func taskEnv(cmd *exec.Cmd) []string {
	return slices.DeleteFunc(cmd.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "DIGDAG_CONFIG=")
	})
}

// NotifyShell runs a process-configured command, never workflow text. The
// notification is data on stdin; nil output streams go to the null device.
// Local runs and timeout hooks have no owning attempt.
func (a *Attempt) NotifyShell(ctx context.Context, command string, payload []byte, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Env = taskEnv(cmd)
	cmd.Stdin = bytes.NewReader(payload)
	cmd.WaitDelay = time.Second // a descendant may keep the read end open
	return a.executeCommand(cmd, "Notification", nil)
}

func (q *scheduler) runCommand(cmd *exec.Cmd, label string, log TaskLog) error {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if log != nil {
		// One pipe preserves the order of writes to stdout and stderr.
		// Don't wait indefinitely for a grandchild holding the pipe open.
		cmd.Stdout = io.MultiWriter(log, os.Stdout)
		cmd.Stderr = cmd.Stdout
		cmd.WaitDelay = time.Second
	}
	return q.attempt.executeCommand(cmd, label, log)
}

func (a *Attempt) executeCommand(cmd *exec.Cmd, label string, log TaskLog) error {
	// A shell can be waiting for a pipeline or children that ignore TERM.
	// Signal only this invocation's group. Never schedule a later escalation
	// against a numeric PID that may have been recycled after Wait.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stop := cmd.Cancel
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if stop != nil {
			if stopErr := stop(); stopErr != nil {
				return stopErr
			}
		}
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	// The running event precedes evaluation and workspace extraction. Fence
	// the actual process start too, but never hold an attempt lock over Wait.
	if a != nil {
		a.mu.Lock()
		if a.canceled {
			a.mu.Unlock()
			return context.Canceled
		}
		err := cmd.Start()
		a.mu.Unlock()
		if err != nil {
			return err
		}
	} else if err := cmd.Start(); err != nil {
		return err
	}
	if err := cmd.Wait(); err != nil {
		if log != nil && cmd.ProcessState.Success() {
			// Wait can report a pipe error after a known successful exit.
			log.Message("WARN", "Command output may be incomplete.")
			return nil
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() < 0 {
			return fmt.Errorf("%w: %w", ErrUnknown, err)
		}
		return fmt.Errorf("%s failed with code %d", label, exit.ExitCode())
	}
	return nil
}

var envKey = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func shellText(value any) (string, error) {
	if text, ok := value.(string); ok {
		return text, nil
	}
	return config.OperatorJSON(value)
}

// Unlike python and ruby, shell is an argv prefix, never a command string.
// Java converts scalar elements to text but exports the original array as JSON.
func shellArgs(all *config.Object, runner string) ([]string, error) {
	if !all.Has("shell") {
		return []string{"/bin/sh", runner}, nil
	}
	args, ok := all.Get("shell").([]any)
	if !ok || len(args) == 0 {
		return nil, errors.New("shell expects a nonempty array of arguments")
	}
	argv := make([]string, len(args)+1)
	for i, arg := range args {
		switch arg.(type) {
		case nil, *config.Object, []any:
			return nil, fmt.Errorf("shell argument %d must be a non-null scalar", i)
		}
		text, err := shellText(arg)
		if err != nil {
			return nil, err
		}
		if err := workflow.CheckCommand(text); err != nil {
			return nil, fmt.Errorf("shell argument %d: %w", i, err)
		}
		argv[i] = text
	}
	if argv[0] == "" {
		return nil, errors.New("shell requires a nonempty executable")
	}
	argv[len(args)] = runner
	return argv, nil
}

// Stage scripts in the project, not in a possibly read-only _workdir.
// A local _workdir symlink can change how many ".." components we need.
func relativeScriptDir(project, workdir, dir string) (string, error) {
	base := filepath.Base(dir)
	if project == workdir {
		return base, nil
	}
	root, err := filepath.EvalSymlinks(project)
	if err != nil {
		return "", err
	}
	cwd, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		return "", err
	}
	return filepath.Rel(cwd, filepath.Join(root, base))
}

// Secrets are resolved after logging and previews, into this script and the
// child's environment only. Like Java, a reference can come from evaluation.
func (q *scheduler) runShell(ctx context.Context, project, workdir string, all *config.Object, secrets taskSecrets, log TaskLog) error {
	script, err := shellText(all.Get("_command"))
	if err != nil {
		return err
	}
	if strings.IndexByte(script, 0) >= 0 {
		return errors.New("command contains a NUL byte")
	}
	script, err = formatSecrets(script, func(key string) (string, error) { return q.secret(key, secrets.mounts, log) })
	if err != nil {
		return err
	}
	// ShOperatorFactory exports valid parameter names, then _env overrides.
	var env []string
	for _, field := range all.Fields {
		if !envKey.MatchString(field.Key) {
			continue
		}
		if field.Value == nil {
			return fmt.Errorf("Parameter '%s' is required but null (config)", field.Key)
		}
		text, err := shellText(field.Value)
		if err != nil {
			return err
		}
		if strings.IndexByte(text, 0) >= 0 {
			return fmt.Errorf("parameter %q contains a NUL byte", field.Key)
		}
		env = append(env, field.Key+"="+text)
	}
	privileged, err := q.privilegedEnv(secrets.env)
	if err != nil {
		return err
	}
	// Even the default shell receives a file: -c changes $0 and the way
	// interpreter flags and wrappers consume their arguments.
	dir, err := os.MkdirTemp(project, ".digdag-sh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	base, err := relativeScriptDir(project, workdir, dir)
	if err != nil {
		return err
	}
	argv, err := shellArgs(all, filepath.Join(base, "runner.sh"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "runner.sh"), []byte(script), 0600); err != nil {
		return err
	}
	cmd, release, err := q.command(ctx, project, workdir, all, argv, append(env, privileged...))
	if err != nil {
		return err
	}
	defer release()
	err = q.runCommand(cmd, "Command", log)
	if err != nil && !errors.Is(err, ErrUnknown) {
		return fmt.Errorf("%w (runtime)", err)
	}
	return err
}

const timestamp = "2006-01-02T15:04:05-07:00"

func setRuntimeParams(params *config.Object, session time.Time, name string) {
	zone := session.Location()
	params.Set("timezone", zone.String())
	params.Set("task_name", name)
	params.Set("session_time", session.Format(timestamp))
	setTimeParams(params, "session_", session)
	for _, prefix := range []string{"last_session_", "next_session_", "last_executed_session_"} {
		raw := params.Get(prefix + "time")
		if raw == nil && prefix == "last_executed_session_" {
			for _, key := range []string{"time", "date", "date_compact", "local_time", "unixtime"} {
				params.Set(prefix+key, "")
			}
			params.Set(prefix+"tz_offset", time.Unix(0, 0).In(zone).Format("-0700"))
		} else if str, ok := raw.(string); ok {
			if t, err := time.Parse(timestamp, str); err == nil {
				setTimeParams(params, prefix, t.In(zone))
			}
		}
	}
}

func setTimeParams(params *config.Object, prefix string, t time.Time) {
	params.Set(prefix+"date", t.Format(time.DateOnly))
	params.Set(prefix+"date_compact", t.Format("20060102"))
	params.Set(prefix+"local_time", t.Format(time.DateTime))
	params.Set(prefix+"tz_offset", t.Format("-0700"))
	params.Set(prefix+"unixtime", t.Unix())
}
