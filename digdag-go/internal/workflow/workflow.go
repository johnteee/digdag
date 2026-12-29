// Package workflow loads top-level Digdag workflows without executing them.
package workflow

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

type Workflow struct {
	Name     string
	Location *time.Location
	Schedule *schedule.Calendar
	SLA      *SLA
	Root     *Task
	Config   *config.Object
}

// Inspection compiles the graph without binding operators. A dry run also
// needs the local task settings for evaluation, but not an installed plugin.
type compileMode uint8

const (
	localMode compileMode = iota
	serverMode
	inspectMode
	dryRunMode
	siblingMode // Java project registration, not execution or check
)

type Task struct {
	FullName string
	Operator string
	Export   *config.Object
	Local    *config.Object // nil for a group, including an empty one
	OnError  *config.Object
	Check    *config.Object
	Controls *config.Object // declared controls omitted from Local, for server history
	Retry    Retry
	Children []*Task
	Upstream []int // indexes of earlier siblings, not positions in a flattened workflow
	parent   *Task
	mode     compileMode
	stored   bool   // replay must reconstruct previously accepted tasks without dispatching them
	localKey string // only set when the local journal path differs from FullName
}

var invalidTaskChar = regexp.MustCompile("[^a-zA-Z_0-9=\\[\\]{}%&@`,.^-]")

// ValidTaskName checks a declared key, including its leading '+'. Java's
// raw name limit includes the prefix; even '+' alone is a valid key.
func ValidTaskName(key string) bool {
	return strings.HasPrefix(key, "+") && len(key) <= 255 && !invalidTaskChar.MatchString(key[1:])
}

// CheckWorkflowRoot checks the implicit "+name" task after the file model
// has accepted the stem. Unlike a file-level task key, it may contain '^'.
func CheckWorkflowRoot(name string) error {
	if bad := invalidTaskChar.FindString(name); bad != "" {
		return fmt.Errorf("Validating workflow task failed\nname must not contain character '%s': %q", bad, "+"+name)
	}
	if len(name) >= 255 {
		return fmt.Errorf("Validating workflow task failed\nname must not be longer than 255 characters: %q", "+"+name)
	}
	return nil
}

// Older Go revisions admitted file stems directly, without a root task
// check. Accept those exact names on replay, never on a fresh publication.
func checkStoredRoot(name string) error {
	if len(name) <= 255 && !strings.ContainsAny(name, "+^@:*?\"<>|") {
		return nil
	}
	return CheckWorkflowRoot(name)
}

// Load checks the static structure of every visible workflow. Only the
// selected one needs executable operators, schedules and runtime controls.
func Load(project, arg string, params *config.Object, dryRun bool) (Workflow, error) {
	if err := ValidateParams(params); err != nil {
		return Workflow{}, err
	}
	name := arg
	if strings.HasSuffix(arg, ".dig") {
		if filepath.IsAbs(arg) {
			rel, err := filepath.Rel(project, arg)
			if err != nil {
				return Workflow{}, err
			}
			arg = rel
		}
		name = strings.TrimSuffix(filepath.Clean(arg), ".dig")
	}
	if name == "" || filepath.Base(name) != name || strings.HasPrefix(name, ".") {
		return Workflow{}, errors.New("expected a top-level workflow in the project directory")
	}
	w, err := LoadNamed(project, name, dryRun)
	if err == nil && w.Root == nil {
		return Workflow{}, fmt.Errorf("Workflow '%s' does not exist in project directory '%s'", name, project)
	}
	return w, err
}

// LoadNamed looks up an exact local workflow name, not a filename or path.
// A missing definition has no root, distinct from an invalid project.
func LoadNamed(project, name string, dryRun bool) (Workflow, error) {
	if name == "" {
		return Workflow{}, nil
	}
	mode := localMode
	if dryRun {
		mode = dryRunMode
	}
	flows, err := load(project, name, mode, CheckWorkflowRoot, false)
	if err != nil || len(flows) == 0 {
		return Workflow{}, err
	}
	return flows[0], nil
}

// LoadProject validates every workflow before publishing a server revision.
func LoadProject(project string) ([]Workflow, error) {
	return load(project, "", serverMode, CheckWorkflowRoot, false)
}

// LoadStoredProject validates live files with the timezone rules used to
// restore a revision an earlier binary already accepted. New publications
// still go through LoadProject.
func LoadStoredProject(project string) ([]Workflow, error) {
	return load(project, "", serverMode, CheckWorkflowRoot, true)
}

// RestoreProject reconstructs an already accepted archive in its original
// filename order. Its definition IDs are referenced by saved attempts.
func RestoreProject(project string) ([]Workflow, error) {
	return load(project, "", serverMode, checkStoredRoot, true)
}

// RestoreDefinition compiles a scheduler revision from its expanded
// definition. Never read today's files to reconstruct an older task graph.
func RestoreDefinition(name, zone string, body *config.Object) (Workflow, error) {
	if !ValidProjectName(name) || checkStoredRoot(name) != nil || body == nil || body.Has("timezone") {
		return Workflow{}, errors.New("invalid saved workflow")
	}
	if err := validateFile(body, false); err != nil {
		return Workflow{}, err
	}
	body.Set("timezone", zone)
	return compile(name, body, serverMode, true)
}

// InspectProject returns static definitions for check. The CLI reports
// these before trying to resolve any of the project's schedules.
func InspectProject(project string) ([]Workflow, error) {
	return load(project, "", inspectMode, CheckWorkflowRoot, false)
}

// ValidIdentifier applies Java's String.length limit to project and
// revision names. A byte limit would reject valid non-ASCII labels.
func ValidIdentifier(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.IndexByte(name, 0) >= 0 {
		return false
	}
	if len(name) <= 255 {
		return true
	}
	n := 0
	for _, r := range name {
		n += utf16.RuneLen(r)
		if n > 255 {
			return false
		}
	}
	return true
}

// Project names and workflow file stems share a first-character rule.
// Keep path separators and line breaks out of the entire name.
func ValidProjectName(name string) bool {
	return ValidIdentifier(name) && !strings.ContainsRune("0123456789+^@:*?\"<>|", rune(name[0])) &&
		!strings.ContainsAny(name, "/\\\r\n") && !strings.HasSuffix(name, ".dig")
}

func workflowNames(project string) ([]string, error) {
	filter, err := ReadProjectFilter(project)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(project)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		file := entry.Name()
		stem, ok := strings.CutSuffix(file, ".dig")
		if !ok || !filter.Include(file, false) {
			continue
		}
		if workflowFile(project, file, entry) {
			names = append(names, stem)
		}
	}
	return names, nil
}

func load(project, name string, mode compileMode, checkRoot func(string) error, stored bool) ([]Workflow, error) {
	names, err := workflowNames(project)
	if err != nil {
		return nil, err
	}
	var flows []Workflow
	for _, stem := range names {
		sibling := name != "" && stem != name
		root, err := readWorkflow(project, stem, sibling)
		if err != nil {
			return nil, err
		}
		// Local run registers the whole project before selecting a workflow.
		if err := checkRoot(stem); err != nil {
			return nil, err
		}
		if sibling {
			if err := checkArchiveRoot(root); err != nil {
				return nil, fmt.Errorf("%s.dig: %w", stem, err)
			}
			task := Task{FullName: "+" + stem, mode: siblingMode}
			if err := task.group(root); err != nil {
				return nil, fmt.Errorf("%s.dig: %w", stem, err)
			}
			continue
		}
		w, err := compile(stem, root, mode, stored)
		if err != nil {
			return nil, err
		}
		flows = append(flows, w)
	}
	return flows, nil
}

// CheckArchiveWorkflow validates the file model, not the operators or the
// schedule. A project can be packaged for a server with different plugins.
func CheckArchiveWorkflow(project, stem string) error {
	root, err := readWorkflow(project, stem, true)
	if err != nil {
		return err
	}
	return checkArchiveRoot(root)
}

// CheckCopiedArchiveWorkflow validates a workflow copied from outside the
// project. Includes still resolve from the archive name, as Java does.
func CheckCopiedArchiveWorkflow(project, name, source string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	root, err := config.LoadWorkflowSource(bytes.NewReader(data), filepath.Join(project, name), false)
	if err != nil {
		return err
	}
	if err := validateFile(root, true); err != nil {
		return err
	}
	return checkArchiveRoot(root)
}

func checkArchiveRoot(root *config.Object) error {
	if _, err := taskExport(root); err != nil {
		return err
	}
	_, err := workflowLocation(root, false)
	return err
}

func workflowFile(project, name string, entry os.DirEntry) bool {
	if entry.Type().IsRegular() {
		return true
	}
	if entry.Type()&os.ModeSymlink == 0 {
		return false
	}
	info, err := os.Stat(filepath.Join(project, name))
	return err == nil && info.Mode().IsRegular()
}

func readWorkflow(project, stem string, archive bool) (*config.Object, error) {
	if !ValidProjectName(stem) {
		return nil, fmt.Errorf("invalid workflow name: %s", stem)
	}
	root, err := config.LoadProjectFile(project, stem+".dig")
	if err != nil {
		return nil, err
	}
	return root, validateFile(root, archive)
}

func validateFile(root *config.Object, archive bool) error {
	for _, f := range root.Fields {
		switch f.Key {
		case "_error", "_check", "_retry":
			if f.Value == nil {
				return atField(f, fmt.Errorf("%s must not be null", f.Key))
			}
			continue
		case "timezone", "schedule", "sla", "_export", "_parallel":
			continue
		}
		if !ValidTaskName(f.Key) {
			return atField(f, fmt.Errorf("invalid task name or unsupported key %q", f.Key))
		}
		// WorkflowFile.check applies this extra rule only to its own keys,
		// including files loaded by call> and http_call>.
		if strings.Contains(f.Key, "^") {
			return atField(f, fmt.Errorf("task name must not contain ^ character: %q", f.Key))
		}
		if _, ok := f.Value.(*config.Object); !archive && !ok {
			return fmt.Errorf("%s:%d: %s: expected a mapping", f.File, f.Line, f.Key)
		}
	}
	return nil
}

func workflowLocation(selected *config.Object, stored bool) (*time.Location, error) {
	for _, f := range selected.Fields {
		if f.Key == "timezone" {
			loc, err := timezone(f.Value, stored)
			if err != nil {
				return nil, fmt.Errorf("%s:%d: %w", f.File, f.Line, err)
			}
			return loc, nil
		}
	}
	return time.UTC, nil
}

// An empty timezone is the default, as in Java.
func timezone(value any, stored bool) (*time.Location, error) {
	zone, ok := value.(string)
	if !ok && value != nil {
		return nil, errors.New("expected a timezone name")
	}
	if zone = strings.TrimFunc(zone, func(r rune) bool { return r <= ' ' }); zone == "" {
		return time.UTC, nil
	}
	if stored {
		return schedule.StoredLocation(zone)
	}
	return schedule.Location(zone)
}

func compile(name string, selected *config.Object, mode compileMode, stored bool) (Workflow, error) {
	loc, err := workflowLocation(selected, stored)
	if err != nil {
		return Workflow{}, err
	}
	w := Workflow{Name: name, Location: loc, Root: &Task{FullName: "+" + name, mode: mode, stored: stored}}
	switch mode {
	case serverMode:
		w.Config = selected.Without("timezone")
	case inspectMode:
		w.Config = selected
	}
	if mode != inspectMode {
		spec, err := selected.Nested("schedule")
		if err != nil {
			return Workflow{}, fmt.Errorf("%s.dig: %w", name, err)
		}
		if spec != nil {
			w.Schedule, err = schedule.Parse(spec, w.Location, mode == serverMode)
			if err != nil {
				return Workflow{}, fmt.Errorf("%s.dig: schedule: %w", name, err)
			}
		}
		spec, err = selected.Nested("sla")
		if err != nil {
			return Workflow{}, fmt.Errorf("%s.dig: %w", name, err)
		}
		if spec != nil {
			w.SLA, err = w.Root.compileSLA(spec)
			if err != nil {
				return Workflow{}, fmt.Errorf("%s.dig: sla: %w", name, err)
			}
		}
	}
	if err := w.Root.group(selected); err != nil {
		return Workflow{}, fmt.Errorf("%s.dig: %w", name, err)
	}
	return w, nil
}

// LocalKey distinguishes a literal +b^check from +b's generated ^check.
// Compute it before subtree selection can reparent the task. The public
// name, including task_name and the server's retry key, never changes.
func (t *Task) LocalKey() string {
	if t.localKey != "" {
		return t.localKey
	}
	return t.FullName
}

func (t *Task) child(key string) *Task {
	child := &Task{FullName: t.FullName + key, parent: t, mode: t.mode, stored: t.stored}
	if t.mode == localMode || t.mode == dryRunMode {
		// '~' cannot occur in a raw name. Quote only keys that older Go
		// sessions could not represent, leaving generated edges untouched.
		if key == "+" || key[0] == '+' && strings.Contains(key, "^") {
			child.localKey = t.LocalKey() + "~" + key + "~"
		} else if t.localKey != "" {
			child.localKey = t.localKey + key
		}
	}
	return child
}

// Generated trees are separate from the static CLI selection graph.
func (t *Task) generated(suffix string, body *config.Object) (*Task, error) {
	child := t.child(suffix)
	if _, err := child.compile(body, false, nil); err != nil {
		return nil, fmt.Errorf("%s: %w", child.FullName, err)
	}
	return child, nil
}

// Followups compiles both trees before either can have effects. The check
// depends on the entire subtask tree, including its stored parameters.
func (t *Task) Followups(body *config.Object) ([]*Task, error) {
	var tasks []*Task
	if body != nil && len(body.Fields) > 0 {
		if t.Operator == "http_call" {
			// Retain these keys in history, but do not schedule a second
			// workflow or arm a monitor for the generated group.
			body = body.Without("schedule").Without("sla")
		}
		sub, err := t.generated("^sub", body)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, sub)
	}
	if t.Check != nil && len(t.Check.Fields) > 0 {
		check, err := t.generated("^check", t.Check)
		if err != nil {
			return nil, err
		}
		if len(tasks) != 0 {
			check.Upstream = []int{0}
		}
		tasks = append(tasks, check)
	}
	return tasks, nil
}

func (t *Task) ErrorTask(export *config.Object) (*Task, error) {
	body := config.Merge(t.OnError)
	body.Set("_export", export)
	return t.generated("^error", body)
}

// WorkflowFile and TaskConfig read a null or empty _export as absent.
func taskExport(body *config.Object) (*config.Object, error) {
	if body.Get("_export") == nil {
		return nil, nil
	}
	obj, err := body.Nested("_export")
	if obj != nil && len(obj.Fields) == 0 {
		return nil, nil
	}
	return obj, err
}

func controlValue(export, body *config.Object, key string) (any, bool) {
	var value any
	if export != nil {
		value = export.Get(key)
	}
	if !body.Has(key) {
		return value, export != nil && export.Has(key)
	}
	local := body.Get(key)
	base, _ := value.(*config.Object)
	override, _ := local.(*config.Object)
	if base != nil && override != nil {
		return config.Merge(base, override), true
	}
	return local, true
}

// The owner's hooks and group policy use only its own export and local
// settings. Keep the original declarations, not the merge, in task history.
func (t *Task) controls(body *config.Object) error {
	if t.mode == siblingMode {
		// WorkflowCompiler validates the declared failure handler, not
		// hooks inherited from _export or branches generated on success.
		if body.Get("_error") == nil {
			return nil
		}
		hook, err := body.Nested("_error")
		if err != nil || len(hook.Fields) == 0 {
			return err
		}
		_, err = t.generated("^error", hook)
		return err
	}
	export, err := taskExport(body)
	if err != nil {
		return err
	}
	if t.mode != inspectMode && export != nil {
		for _, f := range export.Fields {
			switch f.Key {
			case "_error", "_check", "_retry":
				continue
			case "_workdir":
				err = validateWorkdir(f.Value)
			default:
				err = validateParam(f)
			}
			if err != nil {
				return atField(f, err)
			}
		}
		t.Export = export
	}
	for _, key := range [...]string{"_retry", "_check", "_error"} {
		if t.mode == inspectMode && key != "_error" || t.mode == dryRunMode && key == "_retry" && t.Local != nil {
			continue
		}
		value, present := controlValue(t.Export, body, key)
		if !present {
			continue
		}
		if t.mode == serverMode && body.Has(key) && (key != "_retry" || t.Local == nil) {
			t.declare(key, body.Get(key))
		}
		if key == "_retry" {
			if err := t.retryPolicy(value); err != nil {
				return err
			}
			continue
		}
		if value == nil {
			continue // a null local hook clears the exported one
		}
		hook, ok := value.(*config.Object)
		if !ok {
			return fmt.Errorf("%s must be a mapping", key)
		}
		if key == "_check" {
			t.Check = hook
		} else if len(hook.Fields) != 0 {
			// An invalid handler cannot report its own compilation failure.
			if _, err := t.generated("^error", hook); err != nil {
				return err
			}
			t.OnError = hook
		}
	}
	return nil
}

func (t *Task) declare(key string, value any) {
	if t.Controls == nil {
		t.Controls = &config.Object{}
	}
	t.Controls.Set(key, value)
}

func (t *Task) Size() int {
	count := 1
	for _, child := range t.Children {
		count += child.Size()
	}
	return count
}

// Generated and restored JSON fields have task names but no YAML location.
func atField(f config.Field, err error) error {
	if f.File == "" {
		return err
	}
	return fmt.Errorf("%s:%d: %w", f.File, f.Line, err)
}

// A group's controls apply only to its direct children. Compile even branches
// that a later selector may exclude before starting any child.
func (t *Task) group(body *config.Object) error {
	if err := t.controls(body); err != nil {
		return err
	}
	var parallel bool
	var limit int
	var err error
	for _, f := range body.Fields {
		switch f.Key {
		case "_parallel":
			if t.mode == siblingMode {
				parallel, err = registrationParallel(f.Value)
			} else {
				parallel, limit, err = parallelism(f.Value)
			}
			if t.mode == serverMode {
				t.declare(f.Key, f.Value)
			}
		case "_export", "_retry", "_error", "_check":
			// Resolved together before descending into children.
		case "_after", "_background":
			// Validated by the parent when adding this group.
		case "timezone":
			// Only the workflow's own timezone counts, and compile has read it.
			// Java ignores any value here, so an included file can carry one.
		case "_secrets":
			if t.mode != siblingMode {
				return atField(f, fmt.Errorf("invalid task name or unsupported group key %q", f.Key))
			}
		case "schedule", "sla":
			if t.parent != nil && t.mode != siblingMode {
				return fmt.Errorf("%s is only supported at workflow level", f.Key)
			}
		default:
			if !ValidTaskName(f.Key) {
				return atField(f, fmt.Errorf("invalid task name or unsupported group key %q", f.Key))
			}
		}
		if err != nil {
			return atField(f, err)
		}
	}

	var previous, batch []int
	names := make(map[string]int)
	for _, f := range body.Fields {
		if !strings.HasPrefix(f.Key, "+") {
			continue
		}
		cfg, ok := f.Value.(*config.Object)
		if !ok && t.mode == siblingMode {
			cfg, ok = orderedTask(f.Value)
		}
		if !ok {
			return atField(f, fmt.Errorf("%s: expected a mapping", f.Key))
		}
		i := len(t.Children)
		child := t.child(f.Key)
		background, err := child.compile(cfg, parallel, names)
		if err != nil {
			return atField(f, fmt.Errorf("%s: %w", child.FullName, err))
		}
		if t.mode == siblingMode {
			if parallel {
				names[f.Key] = i
			}
			continue // no execution graph or dependency batches to retain
		}
		if parallel {
			names[f.Key] = i
			if limit > 0 {
				// Java partitions siblings into batches. Finishing one member
				// does not release a slot in the next batch.
				if len(batch) == limit {
					previous, batch = batch, nil
				}
				if len(child.Upstream) == 0 {
					child.Upstream = previous
				} else {
					child.Upstream = append(child.Upstream, previous...)
				}
				batch = append(batch, i)
			}
			// _after is a set. TaskTree visits these edges by declaration,
			// not by the order of names in the argument.
			if len(child.Upstream) > 1 && cfg.Has("_after") {
				slices.Sort(child.Upstream)
				child.Upstream = slices.Compact(child.Upstream)
			}
		} else {
			// A background task starts independently; the next foreground
			// task waits for it and the preceding foreground task.
			if !background {
				child.Upstream, previous = previous, nil
			}
			previous = append(previous, i)
		}
		t.Children = append(t.Children, child)
	}
	return nil
}

// Java's getNestedOrderedOrGetEmpty overlays an array of mappings in
// declaration order. setAll replaces whole values, unlike config.Merge.
func orderedTask(value any) (*config.Object, bool) {
	items, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := &config.Object{}
	for _, item := range items {
		obj, ok := item.(*config.Object)
		if !ok {
			return nil, false
		}
		for _, f := range obj.Fields {
			out.Set(f.Key, f.Value)
		}
	}
	return out, true
}

// Java treats a nonpositive limit as unbounded, ignoring extra keys.
// The selected workflow still requires an explicit positive limit.
func registrationParallel(value any) (bool, error) {
	switch v := value.(type) {
	case *config.Object:
		if _, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(v.Get("limit"))), 10, 32); err == nil {
			return true, nil
		}
	case bool, string:
		return config.Boolean(v)
	}
	return false, errors.New("invalid _parallel format")
}

func boolean(value any) (bool, error) {
	switch value {
	case true, "true", "True", "TRUE":
		return true, nil
	case false, "false", "False", "FALSE":
		return false, nil
	}
	return false, errors.New("expected true or false")
}

func parallelism(value any) (bool, int, error) {
	if obj, ok := value.(*config.Object); ok {
		var n int64
		switch v := obj.Get("limit").(type) {
		case int64:
			n = v
		case string:
			n, _ = strconv.ParseInt(v, 10, 64)
		}
		if len(obj.Fields) != 1 || n < 1 || n > 1<<31-1 {
			return false, 0, errors.New("_parallel expects {limit: positive integer}")
		}
		return true, int(n), nil
	}
	enabled, err := boolean(value)
	if err != nil {
		return false, 0, errors.New("_parallel expects true, false or {limit: positive integer}")
	}
	return enabled, 0, nil
}

func disabledTask(body *config.Object) (bool, error) {
	if body.Has("_disable") {
		disabled, err := config.Boolean(body.Get("_disable"))
		if err != nil {
			return false, fmt.Errorf("_disable: %w", err)
		}
		if disabled {
			// Java reads immediate child mappings before discarding the
			// contents. The named group still occupies a foreground slot.
			for _, f := range body.Fields {
				if strings.HasPrefix(f.Key, "+") && !childMapping(f.Value) {
					return false, atField(f, fmt.Errorf("%s: expected a mapping or array of mappings", f.Key))
				}
			}
			return true, nil
		}
	}
	return false, nil
}

func (t *Task) dependency(f config.Field, parallel bool, names map[string]int) (bool, error) {
	var background bool
	switch f.Key {
	case "_background":
		if f.Value != nil {
			var err error
			if t.mode == siblingMode {
				background, err = config.Boolean(f.Value)
			} else {
				background, err = boolean(f.Value)
			}
			if err != nil {
				return false, fmt.Errorf("_background: %w", err)
			}
		}
		if background && parallel {
			return false, errors.New("_background: true is invalid under _parallel")
		}
	case "_after":
		if !parallel {
			return false, errors.New("_after requires a parallel parent")
		}
		if f.Value == nil {
			return false, nil
		}
		after, ok := f.Value.([]any)
		if !ok {
			return false, errors.New("_after expects an array of earlier sibling names")
		}
		for _, v := range after {
			name, ok := v.(string)
			if !ok {
				return false, errors.New("_after expects sibling names")
			}
			index, found := names[name]
			if !found {
				return false, fmt.Errorf("Dependency task '%s' does not exist", name)
			}
			if t.mode != siblingMode {
				t.Upstream = append(t.Upstream, index)
			}
		}
	}
	return background, nil
}

func (t *Task) compile(body *config.Object, parallel bool, names map[string]int) (bool, error) {
	preview := t.mode == inspectMode || t.mode == dryRunMode || t.mode == siblingMode
	disabled, err := disabledTask(body)
	if err != nil {
		return false, err
	}
	if disabled {
		if t.mode == serverMode {
			t.declare("_disable", true)
		}
		return false, nil
	}
	var background, children bool
	var op string
	for _, f := range body.Fields {
		switch {
		case f.Key == "_background" || f.Key == "_after":
			if t.mode == siblingMode && names == nil {
				continue // root of a separately compiled failure handler
			}
			bg, err := t.dependency(f, parallel, names)
			if err != nil {
				return false, err
			}
			background = background || bg
		case f.Key == "_type" && preview:
			// Java counts only shorthand keys, then prefers an explicit type.
		case f.Key == "_type" || strings.HasSuffix(f.Key, ">"):
			if op != "" {
				return false, errors.New("A task can't have more than one operator")
			}
			op = f.Key
		case strings.HasPrefix(f.Key, "+"):
			children = true
		}
	}
	if preview && body.Has("_type") {
		op = "_type"
	}
	if op == "" {
		return background, t.group(body)
	}
	if children {
		return false, errors.New("A task can't have subtasks")
	}
	if t.mode == inspectMode || t.mode == siblingMode {
		t.Local = body
		return background, t.controls(body)
	}
	return background, t.action(body, parallel, op)
}

func validateWorkdir(value any) error {
	dir, ok := value.(string)
	if !ok || !filepath.IsLocal(dir) {
		return errors.New("_workdir must be a relative project directory")
	}
	return nil
}

func childMapping(value any) bool {
	switch v := value.(type) {
	case *config.Object:
		return true
	case []any:
		for _, item := range v {
			if _, ok := item.(*config.Object); !ok {
				return false
			}
		}
		return true
	}
	return false
}

var operatorTemplate = regexp.MustCompile(`\$\{([a-z]+):`)

// CheckCommand also runs after evaluation: a template can produce a NUL or
// a secret reference even if neither was present in the original command.
func CheckCommand(command string) error {
	if strings.IndexByte(command, 0) >= 0 {
		return errors.New("command contains a NUL byte")
	}
	if operatorTemplate.MatchString(command) {
		return errors.New("unsupported secret or operator template")
	}
	return nil
}

// CheckScript allows the ${secret:KEY} references that sh> scripts and
// _env values resolve after evaluation. JavaScript skips any ${word:...}.
func CheckScript(command string) error {
	if strings.IndexByte(command, 0) >= 0 {
		return errors.New("command contains a NUL byte")
	}
	return checkTemplates(command)
}

func checkTemplates(text string) error {
	for _, m := range operatorTemplate.FindAllStringSubmatch(text, -1) {
		if m[1] != "secret" {
			return fmt.Errorf("unsupported template ${%s:...}; only ${secret:KEY} is supported", m[1])
		}
	}
	return nil
}

// ValidateDefaults checks operator defaults such as sh: or pg:. Java merges
// them into the operator's own parameters, where _secrets has no effect.
func ValidateDefaults(defaults *config.Object) error {
	if defaults.Has("_secrets") {
		return errors.New(`unsupported execution parameter "_secrets"`)
	}
	return ValidateParams(defaults)
}

// ValidateParams rejects unsupported execution options even when inherited
// through input parameters, operator defaults, exports or stored results.
func ValidateParams(obj *config.Object) error {
	return validateParams(obj, false)
}

// ValidateAttemptParams allows supplied identity fields in the request history.
// They are always replaced by the server before evaluating tasks.
func ValidateAttemptParams(obj *config.Object) error {
	return validateParams(obj, true)
}

func validateParams(obj *config.Object, attempt bool) error {
	for _, f := range obj.Fields {
		if attempt && identityParam(f.Key) {
			continue
		}
		if err := validateParam(f); err != nil {
			return err
		}
	}
	return nil
}

func identityParam(key string) bool {
	switch key {
	case "session_uuid", "session_id", "attempt_id", "project_id", "retry_attempt_name":
		return true
	}
	return false
}

func validateParam(f config.Field) error {
	if strings.HasSuffix(f.Key, ">") || strings.HasPrefix(f.Key, "+") {
		return fmt.Errorf("unsupported operator or subtask %q in parameters", f.Key)
	}
	if identityParam(f.Key) {
		return fmt.Errorf("unsupported execution parameter %q", f.Key)
	}
	switch f.Key {
	// _secrets mounts are merged like other parameters. _env applies only
	// in the task that declares it.
	case "_type", "_command", "_workdir", "_env", "_error", "_check", "_retry", "command_executor":
		return fmt.Errorf("unsupported execution parameter %q", f.Key)
	case "docker":
		// Other operators ignore a mapping, like Java. A scalar is never valid.
		if _, ok := f.Value.(*config.Object); !ok {
			return errors.New("Parameter 'docker' must be an object")
		}
		return nil
	case "shell":
		// The shape matters only to sh>, after overrides. Reject unsupported
		// templates in literal arguments before any task can run.
		args, _ := f.Value.([]any)
		for _, arg := range args {
			if text, ok := arg.(string); ok {
				if err := CheckCommand(text); err != nil {
					return fmt.Errorf("shell: %w", err)
				}
			}
		}
	case "pg", "mail", "bq":
		if defaults, ok := f.Value.(*config.Object); ok && defaults.Has("password") {
			return fmt.Errorf("%s> requires a secret, not a password parameter", f.Key)
		}
	case "sh", "py":
		return validateDefaults(f)
	}
	// As in Java, a parameter can carry ${secret:KEY} into sh> scripts and
	// _env values. Other operators reject the reference after evaluation.
	if text, ok := f.Value.(string); ok {
		return checkTemplates(text)
	}
	return nil
}

// checkEnv rejects an _env that can never run: Java converts the values and
// checks the names only when the task starts, after evaluation.
func checkEnv(value any) error {
	env, ok := value.(*config.Object)
	if !ok {
		return errors.New("_env must be a mapping")
	}
	for _, f := range env.Fields {
		if text, ok := f.Value.(string); ok {
			if err := CheckScript(text); err != nil {
				return fmt.Errorf("_env: %w", err)
			}
		}
	}
	return nil
}

func validateDefaults(f config.Field) error {
	defaults, ok := f.Value.(*config.Object)
	if !ok {
		return fmt.Errorf("%s defaults must be a mapping", f.Key)
	}
	return ValidateDefaults(defaults)
}

func (task *Task) action(body *config.Object, parallel bool, op string) error {
	task.Local = &config.Object{}
	if err := task.controls(body); err != nil {
		return err
	}
	for _, f := range body.Fields {
		switch {
		case f.Key == "_export", f.Key == "_error", f.Key == "_check":
			continue
		case f.Key == "_retry", f.Key == "_disable":
			// Unlike the hooks, these remain visible to the operator.
		case f.Key == "_after" || f.Key == "_background" && !parallel:
			continue
		case f.Key == op || task.mode == dryRunMode && strings.HasSuffix(f.Key, ">"):
			// A shorthand alongside an explicit type is just data in a preview.
		default:
			if err := actionSetting(body, op, f); err != nil {
				return err
			}
		}
		task.Local.Set(f.Key, f.Value)
	}
	command := body.Get(op)
	if op == "_type" {
		task.Operator, _ = command.(string)
		command = body.Get("_command")
	} else {
		if body.Has("_command") {
			return fmt.Errorf("cannot combine %s and _command", op)
		}
		task.Operator = strings.TrimSuffix(op, ">")
	}
	if !task.stored && commandOperator(task.Operator) {
		if err := task.CheckExecutor(task.Local); err != nil {
			return err
		}
		for owner := task; owner != nil; owner = owner.parent {
			if owner.Export != nil {
				if err := task.CheckExecutor(owner.Export); err != nil {
					return err
				}
			}
		}
	}
	if body.Has("_env") && !commandOperator(task.Operator) {
		return errors.New("_env is only supported for sh>, py>, rb> and embulk>")
	}
	if task.Operator == "http" || task.Operator == "http_call" {
		// Java ignores these, and sends the request without the credential.
		for _, name := range []string{"authorization", "secrets"} {
			if body.Has(name) {
				return fmt.Errorf("unsupported http> setting %s: use the secret http.authorization or an Authorization header", name)
			}
		}
	}
	if task.mode == dryRunMode && task.Operator != "" {
		if text, ok := command.(string); ok {
			switch task.Operator {
			case "sh", "echo", "fail", "http", "http_call":
				return CheckScript(text)
			}
			return CheckCommand(text)
		}
		return nil
	}
	if body.Has("_do") && !branchOperator(task.Operator) || body.Has("_else_do") && task.Operator != "if" {
		return errors.New("unsupported _do or _else_do for this operator")
	}
	return task.validateOperator(body, op, command)
}

func commandOperator(op string) bool {
	return op == "sh" || op == "py" || op == "rb" || op == "embulk"
}

// CheckExecutor rejects remote command settings before any local or Docker
// invocation. Check the effective inputs too: a script, expression or stored
// revision can supply settings that were not visible at publication.
func (task *Task) CheckExecutor(params *config.Object) error {
	if !commandOperator(task.Operator) {
		return nil
	}
	if key := executorSetting(params); key != "" {
		return fmt.Errorf("%s> unsupported execution parameter %q; refusing local or Docker fallback", task.Operator, key)
	}
	if defaults, ok := params.Get(task.Operator).(*config.Object); ok {
		if key := executorSetting(defaults); key != "" {
			return fmt.Errorf("%s> unsupported execution parameter %q; refusing local or Docker fallback", task.Operator, task.Operator+"."+key)
		}
	}
	return nil
}

// Java reads a literal agent.command_executor.ecs key. Dotted -p and
// params.* assignments instead create nested objects. Report neither
// user-chosen subkeys (e.g. cluster names) nor their values.
func executorSetting(params *config.Object) string {
	for _, f := range params.Fields {
		switch f.Key {
		case "command_executor", "ecs", "kubernetes":
			return f.Key
		case "agent":
			if agent, ok := f.Value.(*config.Object); ok && agent.Has("command_executor") {
				return "agent.command_executor"
			}
		case "agent.command_executor", "ecs.task_definition_arn":
			return f.Key
		default:
			if strings.HasPrefix(f.Key, "agent.command_executor.") {
				return "agent.command_executor.*"
			}
			if strings.HasPrefix(f.Key, "kubernetes.") {
				return "kubernetes.*"
			}
		}
	}
	return ""
}

func branchOperator(op string) bool {
	return op == "if" || op == "for_each" || op == "loop" || op == "for_range"
}

func actionSetting(body *config.Object, op string, f config.Field) error {
	switch {
	case f.Key == "_workdir":
		return validateWorkdir(f.Value)
	case (f.Key == "project_id" || f.Key == "retry_attempt_name") && (body.Has("require>") || body.Get("_type") == "require"):
		// These select the dependency, not the caller's runtime identity.
		if text, ok := f.Value.(string); ok {
			if err := CheckCommand(text); err != nil {
				return err
			}
		}
	case f.Key == "rb" && (op == "rb>" || body.Get("_type") == "rb"):
		return validateDefaults(f)
	case f.Key == "_command", f.Key == "_do", f.Key == "_else_do":
		// Check against the selected operator below.
	case f.Key == "_secrets":
		// Like Java, any task can declare mounts; they apply when used.
	case f.Key == "_env":
		return checkEnv(f.Value)
	case strings.HasPrefix(f.Key, "_") && f.Key != "_parallel" && f.Key != "_background":
		return fmt.Errorf("unsupported task setting %q", f.Key)
	default:
		return validateParam(f)
	}
	return nil
}

type unsupportedOperator string

func (op unsupportedOperator) Error() string {
	return fmt.Sprintf("unsupported operator %q", string(op)+">")
}

func (task *Task) validateOperator(body *config.Object, op string, command any) error {
	switch task.Operator {
	case "echo":
		switch v := command.(type) {
		case string:
			// Like Java, echo> and fail> report ${secret:KEY} as text.
			return CheckScript(v)
		case bool, int64, float64:
			return nil
		}
		return errors.New("echo> requires a scalar message")
	case "fail", "notify":
		if message, ok := command.(string); ok {
			if task.Operator == "fail" {
				return CheckScript(message)
			}
			return CheckCommand(message)
		}
		return fmt.Errorf("%s> requires a message", task.Operator)
	case "s3_wait", "gcs_wait":
		if task.mode != serverMode {
			return fmt.Errorf("%s> requires server project credentials", task.Operator)
		}
		if command != nil {
			if _, ok := command.(string); !ok {
				return fmt.Errorf("expected a %s> object path", task.Operator)
			}
		}
		return nil
	case "sh":
		switch v := command.(type) {
		case string:
			return CheckScript(v)
		case bool, int64, float64:
			return nil
		default:
			return errors.New("expected a scalar shell command")
		}
	case "py", "rb":
		if op == "_type" && !body.Has("_command") {
			// Ruby also accepts a script from inherited parameters or rb defaults.
			if task.Operator == "rb" && !body.Has("script") {
				return nil
			}
			if _, ok := body.Get("script").(string); ok {
				return nil
			}
			return fmt.Errorf("%s requires a command or script", task.Operator)
		}
		method, ok := command.(string)
		if !ok || method == "" {
			if task.Operator == "rb" {
				return errors.New("rb> requires a Ruby command")
			}
			return errors.New("py> requires a Python command")
		}
		return CheckCommand(method)
	case "embulk":
		switch v := command.(type) {
		case nil:
			return nil // config can come from operator defaults
		case string:
			if v == "" {
				return errors.New("embulk> requires a YAML filename or config")
			}
			return CheckCommand(v)
		default:
			return errors.New("embulk> requires a YAML filename")
		}
	case "bq_load", "bq_extract", "bq_ddl":
		if task.mode != serverMode {
			return fmt.Errorf("%s> requires server project credentials", task.Operator)
		}
		if body.Has("password") {
			return fmt.Errorf("%s> requires a secret, not a password parameter", task.Operator)
		}
		if task.Operator == "bq_ddl" {
			if command != nil && command != "" {
				return errors.New("bq_ddl> expects an empty command and named actions")
			}
			return nil
		}
		if text, ok := command.(string); ok && text != "" {
			return CheckCommand(text)
		}
		if list, ok := command.([]any); ok && task.Operator == "bq_load" && len(list) > 0 {
			for _, v := range list {
				if text, ok := v.(string); !ok || text == "" || CheckCommand(text) != nil {
					return errors.New("bq_load> expects GCS source URIs")
				}
			}
			return nil
		}
		return fmt.Errorf("%s> expects a nonempty source", task.Operator)
	case "pg", "mail", "bq":
		if task.Operator == "bq" && task.mode != serverMode {
			return errors.New("bq> requires server project credentials")
		}
		if body.Has("password") {
			return fmt.Errorf("%s> requires a secret, not a password parameter", task.Operator)
		}
		switch v := command.(type) {
		case nil:
			return nil // query or body can be inherited from operator defaults
		case string:
			return CheckCommand(v)
		case *config.Object:
			if data, ok := v.Get("data").(string); ok {
				return CheckCommand(data)
			}
		}
		if task.Operator == "mail" {
			return errors.New("mail> expects a body filename or a mapping with data")
		}
		return fmt.Errorf("%s> expects a SQL filename or a mapping with data", task.Operator)
	case "param_set", "param_get":
		// The shorthand normally has a null value. Like other local
		// fields, a supplied command is converted only after evaluation.
		if text, ok := command.(string); ok {
			return CheckCommand(text)
		}
		return nil
	case "require", "wait", "http", "http_call":
		text, ok := command.(string)
		if task.Operator == "http" && (command == nil || ok) {
			return CheckScript(text) // the secret http.uri can supply the URL
		}
		if !ok || text == "" {
			return fmt.Errorf("%s> requires a nonempty string", task.Operator)
		}
		if task.Operator == "http_call" {
			return CheckScript(text)
		}
		return CheckCommand(text)
	case "call":
		file, ok := command.(string)
		if !ok || file == "" {
			return errors.New("call> requires a workflow filename")
		}
		return CheckCommand(file)
	case "if", "for_each", "loop", "for_range":
		if command == nil {
			return fmt.Errorf("%s> requires a command", task.Operator)
		}
		for _, key := range []string{"_do", "_else_do"} {
			if _, err := body.Nested(key); err != nil {
				return err
			}
		}
		return nil
	default:
		return unsupportedOperator(task.Operator)
	}
}
