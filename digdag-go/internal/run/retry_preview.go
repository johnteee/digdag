package run

import (
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// RetryPlan describes first registration, not reachability or the results of
// executing the workflow. Never expose commands, parameters or stored results.
type RetryPlan struct {
	Candidates   []retryCandidate `json:"candidates"`
	RuntimeRoots []string         `json:"runtimeRoots"`
}

type retryCandidate struct {
	FullName       string         `json:"fullName"`
	TaskID         string         `json:"taskId"`
	ParentID       string         `json:"parentId"`
	SourceType     string         `json:"sourceType"`
	GeneratedRoot  string         `json:"generatedRoot,omitempty"`
	TargetType     string         `json:"targetType,omitempty"`
	OriginChanged  bool           `json:"originChanged,omitempty"`
	Failures       []retryFailure `json:"failures,omitempty"`
	RuntimeMatches []runtimeMatch `json:"runtimeMatches,omitempty"`
}

type runtimeMatch struct {
	Root          string `json:"root"`
	OriginChanged bool   `json:"originChanged,omitempty"`
}

type retryFailure struct {
	TaskID          string `json:"taskId"`
	ParentID        string `json:"parentId"`
	State           string `json:"state"`
	DifferentOrigin bool   `json:"differentOrigin"`
}

func taskType(t *workflow.Task) string {
	if t.Local == nil {
		return "group"
	}
	return t.Operator
}

// Compare the whole path: two leaves can even have identically named parents
// when an earlier edge is a generated ^check rather than a literal +b^check.
// New IDs alone (e.g. a group retry) do not change the path.
func sameOrigin(a, b *record) bool {
	for a != nil && b != nil {
		if a.FullName != b.FullName || taskType(a.task) != taskType(b.task) {
			return false
		}
		a, b = a.parent, b.parent
	}
	return a == b
}

// Preview inspects exactly the successes selected by Select. A nil source and
// empty selection describe --all. Completed source rows and definitions are
// immutable; do not create an Attempt, allocate IDs or expand an operator.
func (reuse Reuse) Preview(source *Attempt, target *workflow.Workflow) RetryPlan {
	plan := RetryPlan{Candidates: make([]retryCandidate, 0, len(reuse))}
	byName := make(map[string]*retryCandidate, len(reuse))
	if len(reuse) != 0 {
		for _, r := range source.order {
			if reuse[r.FullName] != r {
				continue
			}
			c := retryCandidate{FullName: r.FullName, TaskID: r.ID, ParentID: r.parent.ID, SourceType: taskType(r.task)}
			for p := r; p.parent != nil; p = p.parent {
				if p.FullName[len(p.parent.FullName)] == '^' {
					c.GeneratedRoot = p.FullName
				}
			}
			plan.Candidates = append(plan.Candidates, c)
			byName[r.FullName] = &plan.Candidates[len(plan.Candidates)-1]
		}
		for _, r := range source.order {
			if c := byName[r.FullName]; c != nil && (r.State == "error" || r.State == "group_error") {
				c.Failures = append(c.Failures, retryFailure{r.ID, r.parent.ID, r.State, !sameOrigin(r, reuse[r.FullName])})
			}
		}
	}

	// Only a registered operator is skipped. A matched group still visits
	// its children, including new children in a different revision.
	var visit func(*workflow.Task)
	visit = func(t *workflow.Task) {
		if c := byName[t.FullName]; c != nil {
			c.TargetType = taskType(t)
			c.OriginChanged = c.GeneratedRoot != "" || c.SourceType != c.TargetType
			if t.Local != nil {
				return
			}
		}
		if t.OnError != nil {
			plan.RuntimeRoots = append(plan.RuntimeRoots, t.FullName+"^error")
		}
		switch t.Operator {
		case "if", "loop", "for_each", "for_range", "py", "rb", "call", "http_call":
			plan.RuntimeRoots = append(plan.RuntimeRoots, t.FullName+"^sub")
		}
		if t.Local != nil && t.Check != nil && len(t.Check.Fields) != 0 {
			plan.RuntimeRoots = append(plan.RuntimeRoots, t.FullName+"^check")
		}
		for _, child := range t.Children {
			visit(child)
		}
	}
	visit(target.Root)
	if target.SLA != nil {
		for _, t := range target.SLA.Tasks {
			plan.RuntimeRoots = append(plan.RuntimeRoots, t.FullName)
		}
	}
	plan.RuntimeRoots = append(plan.RuntimeRoots, target.Root.FullName+"^failure-alert")

	if len(reuse) == 0 {
		return plan
	}
	// A literal can match a static task AND a future expansion. Check only
	// possible boundaries, not arbitrary prefixes such as ^checklist.
	roots := make(map[string]bool, len(plan.RuntimeRoots))
	for _, name := range plan.RuntimeRoots {
		roots[name] = true
	}
	for i := range plan.Candidates {
		plan.Candidates[i].matchRuntime(roots)
	}
	return plan
}

func (c *retryCandidate) matchRuntime(roots map[string]bool) {
	for name := c.FullName; name != ""; {
		j := strings.LastIndexAny(name, "+^")
		if name[j] == '^' {
			if roots[name] {
				c.RuntimeMatches = append(c.RuntimeMatches, runtimeMatch{name, name != c.GeneratedRoot})
			}
			// Only these edges can be generated inside another expansion.
			// Other carets can still belong to a declared key in that tree.
			switch name[j:] {
			case "^sub", "^check", "^error":
			default:
				j = strings.LastIndexByte(name[:j], '+')
			}
		}
		name = name[:j]
	}
}
