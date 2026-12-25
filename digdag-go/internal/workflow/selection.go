package workflow

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"unicode/utf8"
)

type Selection struct {
	Subtree, Start, Goal, End string
	Rerun                     bool
}

// Run.java selects by full name, even when a generated task has the same
// name as a selected static task. Server selection rejects duplicate names
// in the source graph before traversing it.
type taskSet map[string]bool

// A nil set is unrestricted. An empty set selects nothing.
type Plan struct {
	runnable, restorable taskSet
}

func (p Plan) CanRun(t *Task) bool     { return p.runnable == nil || p.runnable[t.FullName] }
func (p Plan) CanRestore(t *Task) bool { return p.restorable == nil || p.restorable[t.FullName] }

// Select extracts the positional subtree first, then resolves range flags
// against that tree. Runtime and journal names retain their original paths.
func (w *Workflow) Select(s Selection) (Plan, error) {
	var p Plan
	switch {
	case s.Start != "" && s.Goal != "":
		return p, errors.New("--start and --goal don't work together")
	case s.Goal != "" && s.End != "":
		return p, errors.New("--goal and --end don't work together")
	case s.Rerun && s.Start != "":
		return p, errors.New("--rerun and --start don't work together")
	case s.Rerun && s.Goal != "":
		return p, errors.New("--rerun and --goal don't work together")
	}
	var rebase string
	if s.Subtree != "" {
		t, err := w.Root.find(s.Subtree, "", nil)
		if err != nil {
			return p, err
		}
		if t != w.Root {
			rebase = t.parent.FullName
			t.parent, t.Upstream = w.Root, nil
			w.Root.Children = []*Task{t}
		}
	}
	if s.Rerun {
		p.restorable = taskSet{}
	}
	if start := cmp.Or(s.Start, s.Goal); start != "" {
		t, err := w.Root.find(start, rebase, nil)
		if err != nil {
			return p, err
		}
		p.restorable = prerequisites(t, nil)
		if s.Goal != "" {
			p.runnable = maps.Clone(p.restorable)
			p.runnable.includeTree(t)
		}
	}
	if s.End != "" {
		t, err := w.Root.find(s.End, rebase, nil)
		if err != nil {
			return p, err
		}
		p.runnable = prerequisites(t, nil)
	}
	return p, nil
}

// Take the upstream sibling closure at every level of the path. Depending
// on a group means waiting for its entire subtree, not just its last leaf.
func prerequisites(t *Task, generated map[*Task][]*Task) taskSet {
	set := taskSet{}
	for t.parent != nil {
		set.includeUpstream(t, generated)
		t = t.parent
		set[t.FullName] = true
	}
	return set
}

func (set taskSet) includeUpstream(t *Task, generated map[*Task][]*Task) {
	siblings := t.parent.Children
	if len(siblings) == 0 {
		siblings = generated[t.parent] // ^check can depend on ^sub
	}
	for _, index := range t.Upstream {
		sibling := siblings[index]
		if !set[sibling.FullName] {
			set.includeUpstream(sibling, generated)
			set.includeTree(sibling)
		}
	}
}

func (set taskSet) includeTree(t *Task) {
	set[t.FullName] = true
	for _, child := range t.Children {
		set.includeTree(child)
	}
}

// TaskMatchPattern splits before delimiters and rejects single-character
// fragments (such as the first '+' in '++'). Matching itself is literal.
var delimiter = regexp.MustCompile(`[^\pL\pM\pN\p{Pc}=\[\]{}%&@,.\-]`)

// ErrPatternSyntax is distinct from a valid pattern matching zero or many tasks.
var ErrPatternSyntax = errors.New("Match patterns excepting direct child (+name+name) is not supported")

// Predecessors uses the source attempt's graph, including generated tasks.
// Unlike a local --start, a server retry must not resume the target's parents.
func (w *Workflow) Predecessors(pattern string, generated map[*Task][]*Task) (map[string]bool, error) {
	t, err := w.Root.find(pattern, "", generated)
	if err != nil {
		return nil, err
	}
	before := prerequisites(t, generated)
	for p := t.parent; p != nil; p = p.parent {
		delete(before, p.FullName)
	}
	// includeTree follows static links. Also include generated descendants
	// of each predecessor (including nested producers), in graph order.
	var descend func(*Task)
	descend = func(parent *Task) {
		for _, child := range generated[parent] {
			if before[parent.FullName] {
				before.includeTree(child)
			}
			descend(child)
		}
		for _, child := range parent.Children {
			descend(child)
		}
	}
	if len(generated) != 0 {
		descend(w.Root)
	}
	return before, nil
}

func (root *Task) find(pattern, rebase string, generated map[*Task][]*Task) (*Task, error) {
	start := 0
	for _, loc := range delimiter.FindAllStringIndex(pattern, -1) {
		if utf8.RuneCountInString(pattern[start:loc[0]]) == 1 {
			return nil, fmt.Errorf("%w: %s", ErrPatternSyntax, pattern)
		}
		start = loc[0]
	}
	if utf8.RuneCountInString(pattern[start:]) == 1 {
		return nil, fmt.Errorf("%w: %s", ErrPatternSyntax, pattern)
	}
	var match *Task
	var names []string
	var visit func(*Task)
	visit = func(t *Task) {
		name := t.FullName
		if rebase != "" && t != root {
			name = root.FullName + name[len(rebase):]
		}
		if strings.HasSuffix(name, pattern) {
			match = t
			names = append(names, name)
		}
		for _, child := range t.Children {
			visit(child)
		}
		for _, child := range generated[t] {
			visit(child)
		}
	}
	visit(root)
	switch len(names) {
	case 0:
		return nil, fmt.Errorf("Task pattern '%s' doesn't match with any tasks", pattern)
	case 1:
		return match, nil
	default:
		return nil, fmt.Errorf("Task pattern '%s' is ambiguous. Matching candidates are [%s]", pattern, strings.Join(names, ", "))
	}
}
