package workflow

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

// Compatibility reports declarations, not a prediction of one selected run.
// Only identifiers and fixed diagnostics may cross the reporting boundary.
type Compatibility struct {
	Problems, Review []string
}

type scanner struct {
	*Compatibility
	project   string
	names     []string
	calls     map[string]bool
	remaining int
	target    string // "" keeps both runners' restrictions; otherwise local, server or scheduler
	inspect   func(op string, all *config.Object, issue, review func(string))
}

// Scan uses the execution validators, but unlike compilation it can continue
// past a bad sibling and visit potential generated definitions without running
// their producers. inspect checks restrictions owned by the runner and server.
func (c *Compatibility) Scan(target, project string, params *config.Object, inspect func(string, *config.Object, func(string), func(string))) int {
	s := scanner{Compatibility: c, project: project, target: target, calls: make(map[string]bool), inspect: inspect}
	s.parameters("inputs", params, false)
	names, err := workflowNames(project)
	if err != nil || len(names) == 0 {
		c.Problems = append(c.Problems, "project: cannot discover workflows or no top-level .dig files")
		return 0
	}
	s.names = names
	for _, name := range names {
		if !ValidProjectName(name) || CheckWorkflowRoot(name) != nil {
			c.Problems = append(c.Problems, "project: invalid workflow name")
			continue
		}
		file := name + ".dig"
		body, err := readWorkflow(project, name, false)
		if err != nil {
			c.Problems = append(c.Problems, file+": invalid workflow file or include")
			if body == nil {
				continue
			}
		}
		root := &Task{FullName: "+" + name, mode: serverMode}
		s.remaining = 1000 // bound repeated static calls independently of loop sizes
		s.calls[file] = true
		loc, err := workflowLocation(body, false)
		if err != nil {
			c.Problems = append(c.Problems, file+": invalid timezone")
		}
		if spec, err := body.Nested("schedule"); err != nil {
			c.Problems = append(c.Problems, file+": invalid schedule")
		} else if spec != nil && loc != nil {
			if err := schedule.Validate(spec, loc, target != "local"); err != nil {
				mode := "server"
				if target == "local" {
					mode = "local"
				}
				c.Problems = append(c.Problems, file+": invalid or unsupported "+mode+" schedule")
			}
		}
		s.task(root, body, params, config.Field{File: filepath.Join(project, file)}, false, nil)
		delete(s.calls, file)
	}
	return len(names)
}

var diagnosticName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9.-]{0,127}$`)
var diagnosticFile = regexp.MustCompile(`^[a-zA-Z_0-9./-]+$`)

func settingName(key string) string {
	if diagnosticName.MatchString(key) {
		return key
	}
	return "(invalid key)"
}

// An explicit _type is a value, not a declaration key. Identify public Java
// operators in diagnostics, never arbitrary values or template expressions.
func operatorName(f config.Field, op string) string {
	if f.Key != "_type" && diagnosticName.MatchString(op) {
		return op + ">"
	}
	switch op {
	case "td", "td_ddl", "td_for_each", "td_load", "td_partial_delete", "td_result_export", "td_run", "td_table_export", "td_wait", "td_wait_table",
		"bq", "bq_ddl", "bq_extract", "bq_load", "redshift", "redshift_load", "redshift_unload", "emr", "nop":
		return op + ">"
	}
	return "(see operator declaration)"
}

func (s *scanner) problem(path string, f config.Field, reason string) {
	if file, err := filepath.Rel(s.project, f.File); err == nil && filepath.IsLocal(file) && diagnosticFile.MatchString(file) {
		if f.Line > 0 {
			file += fmt.Sprintf(":%d", f.Line)
		}
		path = file + " " + path
	}
	s.Problems = append(s.Problems, path+": "+reason)
}

func (s *scanner) parameters(path string, obj *config.Object, export bool) {
	for _, f := range obj.Fields {
		var err error
		switch {
		case export && (f.Key == "_retry" || f.Key == "_error" || f.Key == "_check"):
			continue
		case export && f.Key == "_workdir":
			err = validateWorkdir(f.Value)
		default:
			err = validateParam(f)
		}
		if err != nil {
			s.setting(path, f)
		}
	}
}

func (s *scanner) setting(path string, f config.Field) {
	key := settingName(f.Key)
	if obj, ok := f.Value.(*config.Object); ok {
		switch f.Key {
		case "sh", "py", "rb", "embulk", "http", "pg", "mail", "bq":
			if obj.Has("command_executor") {
				key += ".command_executor"
			} else if obj.Has("_secrets") {
				key += "._secrets"
			} else if obj.Has("password") {
				key += ".password"
			}
		}
	}
	s.problem(path, f, "unsupported or invalid setting "+key)
}

func (s *scanner) task(t *Task, body, inherited *config.Object, source config.Field, parallel bool, names map[string]int) {
	path := t.FullName
	var operator config.Field
	if t.parent != nil {
		disabled, err := disabledTask(body)
		if err != nil {
			s.problem(path, source, "invalid _disable or immediate child shape")
			return
		}
		if disabled {
			return
		}
		for _, f := range body.Fields {
			switch {
			case f.Key == "_after" || f.Key == "_background":
				if _, err := t.dependency(f, parallel, names); err != nil {
					s.setting(path, f)
				}
			case f.Key == "_type" || strings.HasSuffix(f.Key, ">"):
				if operator.Key != "" {
					s.problem(path, f, "multiple operators")
					continue
				}
				operator = f
			}
		}
	}
	if operator.Key != "" {
		t.Local = body
	}
	export, err := taskExport(body)
	if err != nil {
		s.problem(path, source, "invalid _export")
	}
	scope := inherited
	if export != nil {
		t.Export = export
		s.parameters(path+"/_export", export, true)
		scope = config.Merge(inherited, export.Without("_check").Without("_error"))
	}
	for _, key := range [...]string{"_retry", "_error", "_check"} {
		value, present := controlValue(export, body, key)
		if !present {
			continue
		}
		if key == "_retry" {
			if t.retryPolicy(value) != nil {
				s.problem(path, source, "invalid _retry policy")
			}
			continue
		}
		if value == nil {
			continue
		}
		hook, ok := value.(*config.Object)
		if !ok {
			s.problem(path, source, "invalid "+key+" mapping")
			continue
		}
		if len(hook.Fields) != 0 && (key == "_error" || t.Local != nil) {
			s.task(t.child("/"+key), hook, scope, source, false, nil)
		}
	}
	if t.Local != nil {
		s.action(t, operator, scope)
		return
	}
	parallel = false
	if body.Has("_parallel") {
		parallel, _, err = parallelism(body.Get("_parallel"))
		if err != nil {
			s.problem(path, source, "invalid _parallel")
		}
	}
	var siblings map[string]int
	if parallel {
		siblings = make(map[string]int)
	}
	for _, f := range body.Fields {
		switch f.Key {
		case "_export", "_retry", "_check", "_error", "_parallel", "_after", "_background", "timezone":
			continue
		case "schedule", "sla":
			if t.parent != nil {
				s.setting(path, f)
			} else if f.Key == "sla" {
				s.sla(t, f, scope)
			}
			continue
		}
		if !ValidTaskName(f.Key) {
			s.setting(path, f)
			continue
		}
		child, ok := config.OrderedMapping(f.Value)
		if !ok {
			s.problem(path+f.Key, f, "expected a mapping or array of mappings")
			continue
		}
		s.task(t.child(f.Key), child, scope, f, parallel, siblings)
		if parallel {
			siblings[f.Key] = len(siblings)
		}
	}
}

func (s *scanner) sla(t *Task, f config.Field, scope *config.Object) {
	spec, ok := f.Value.(*config.Object)
	if !ok {
		s.problem(t.FullName, f, "invalid sla")
		return
	}
	options := &config.Object{}
	custom := spec
	for _, key := range [...]string{"time", "duration", "alert", "fail"} {
		if spec.Has(key) {
			options.Set(key, spec.Get(key))
			custom = custom.Without(key)
		}
	}
	if _, err := t.compileSLA(options); err != nil {
		s.problem(t.FullName, f, "invalid sla options")
	}
	if len(custom.Fields) != 0 {
		s.task(t.child("/sla"), custom, scope, f, false, nil)
	}
}

func (s *scanner) action(t *Task, operator config.Field, scope *config.Object) {
	body, path := t.Local, t.FullName
	op := strings.TrimSuffix(operator.Key, ">")
	command := operator.Value
	if operator.Key == "_type" {
		op, _ = command.(string)
		command = body.Get("_command")
	} else if body.Has("_command") {
		s.problem(path, operator, "cannot combine shorthand and _command")
	}
	t.Operator = op
	// Java's TD iterator also generates tasks from _do. Recognize its
	// declaration without enabling execution or guessing other plugin schemas.
	hasBranches := branchOperator(op) || op == "td_for_each"
	for _, f := range body.Fields {
		switch f.Key {
		case operator.Key, "_export", "_error", "_check", "_retry", "_disable", "_after", "_background":
			continue
		}
		if actionSetting(body, operator.Key, f) != nil || f.Key == "_env" && !commandOperator(op) ||
			f.Key == "_do" && !hasBranches || f.Key == "_else_do" && op != "if" ||
			(op == "http" || op == "http_call") && (f.Key == "authorization" || f.Key == "secrets") {
			s.setting(path, f)
		}
	}
	if err := t.validateOperator(body, operator.Key, command); err != nil {
		if _, unsupported := err.(unsupportedOperator); unsupported {
			s.problem(path, operator, "unsupported operator "+operatorName(operator, op))
			if !hasBranches {
				return
			}
		} else {
			s.problem(path, operator, "invalid "+op+"> command or options")
		}
	}
	all := config.Merge(scope, body.Without("_export").Without("_check").Without("_error"))
	// Only shorthand creates a command. With _type, an absent _command
	// can inherit an operator default, while an explicit null masks it.
	if operator.Key != "_type" {
		all.Set("_command", command)
	}
	defaults := op
	if op == "http_call" {
		defaults = "http"
	} else if op == "bq_load" || op == "bq_extract" || op == "bq_ddl" {
		defaults = "bq"
	}
	if commandOperator(op) || defaults == "http" || op == "mail" || op == "pg" || defaults == "bq" {
		if base, err := all.Nested(defaults); err != nil {
			s.problem(path, operator, "invalid "+defaults+" defaults")
		} else if base != nil {
			if ValidateDefaults(base) != nil {
				s.setting(path, config.Field{Key: defaults, Value: base, File: operator.File, Line: operator.Line})
			}
			if defaults == "http" {
				for _, key := range httpSecretOptions {
					if base.Has(key) {
						s.problem(path, operator, "http."+key+" must be a secret")
					}
				}
			}
			all = config.Merge(base, all)
		}
	}
	if err := t.CheckExecutor(all); err != nil {
		s.problem(path, operator, err.Error())
	}
	issue := func(reason string) { s.problem(path, operator, op+"> "+reason) }
	s.inspect(op, all, issue, func(reason string) {
		s.Review = append(s.Review, path+": "+op+"> "+reason)
	})
	if hasBranches {
		s.branches(t, all, scope, operator, issue)
		return
	}
	switch op {
	case "wait":
		if !dynamic(command) && !dynamic(all.Get("blocking")) && !dynamic(all.Get("poll_interval")) {
			if _, _, _, err := Wait(all); err != nil {
				issue("invalid duration, blocking or poll_interval")
			}
		}
	case "call":
		s.follow(t, all, scope, operator)
	case "require":
		s.require(t, all, operator)
	case "http", "http_call":
		s.http(t, all, issue)
	case "pg", "mail":
		if dynamic(all.Get("host")) || dynamic(all.Get("port")) || dynamic(all.Get("ssl")) || op == "mail" && dynamic(all.Get("tls")) {
			s.Review = append(s.Review, t.FullName+": runtime "+op+"> endpoint or TLS settings not fully inspected")
		}
	case "s3_wait", "gcs_wait", "bq", "bq_load", "bq_extract", "bq_ddl":
		if s.target == "" || s.target == "local" {
			issue("requires a server project; unavailable to local run")
		}
	}
}

// Follow both candidate bodies once, without evaluating expressions or
// allocating iterations. Only a loop adds a group above its body.
func (s *scanner) branches(t *Task, all, scope *config.Object, f config.Field, issue func(string)) {
	if scope.Has("_do") || scope.Has("_else_do") {
		issue("_do and _else_do must be declared on the task")
	}
	yes, _ := t.Local.Nested("_do")
	parallel := false
	if t.Operator == "if" {
		no, _ := t.Local.Nested("_else_do")
		if (yes == nil || len(yes.Fields) == 0) && (no == nil || len(no.Fields) == 0) {
			issue("missing branch body")
		} else if !dynamic(all.Get("_command")) {
			if _, err := Conditional(all); err != nil {
				issue("invalid condition or branch")
			}
		}
		if no != nil {
			s.task(t.child("/_else_do"), no, scope, f, false, nil)
		}
	} else {
		if yes == nil {
			issue("missing _do mapping")
		}
		if all.Has("_parallel") {
			value := all.Get("_parallel")
			limit, _ := value.(*config.Object)
			if !dynamic(value) && (limit == nil || !dynamic(limit.Get("limit"))) {
				var err error
				parallel, _, err = parallelism(value)
				if err != nil {
					issue("invalid _parallel")
				}
			}
		}
		if axes, ok := all.Get("_command").(*config.Object); ok && t.Operator == "for_each" {
			for _, axis := range axes.Fields {
				if axis.Key == "_check" || axis.Key == "_error" || axis.Key == "_retry" {
					issue("unsupported iteration parameter " + axis.Key)
				}
			}
		}
	}
	if yes != nil {
		s.task(t.child("/_do"), yes, scope, f, parallel, nil)
	}
}

func dynamic(v any) bool {
	text, _ := v.(string)
	return strings.Contains(text, "${")
}

func (s *scanner) follow(t *Task, all, scope *config.Object, f config.Field) {
	name, _ := all.Get("_command").(string)
	dir, _ := all.Get("_workdir").(string)
	if dynamic(name) || dynamic(dir) {
		s.Review = append(s.Review, t.FullName+": dynamic call> target not inspected")
		return
	}
	if dir != "" {
		dir = filepath.Clean(dir)
	}
	file := filepath.Join(dir, name)
	if !strings.HasSuffix(file, ".dig") {
		file += ".dig"
	}
	if s.calls[file] || len(s.calls) >= 64 || s.remaining == 0 {
		s.problem(t.FullName, f, "recursive call> or static call limit reached; inspection incomplete")
		return
	}
	s.remaining--
	body, err := Call(s.project, dir, all)
	if err != nil {
		s.problem(t.FullName, f, "cannot load call> definition in project")
		return
	}
	s.calls[file] = true
	s.task(t.child("/call"), body, scope, f, false, nil)
	delete(s.calls, file)
}

func (s *scanner) require(t *Task, all *config.Object, f config.Field) {
	// The runtime clock replaces inherited values, but not task-local ones.
	if v := t.Local.Get("session_time"); t.Local.Has("session_time") && !dynamic(v) {
		if _, err := requireTime(v); err != nil {
			s.problem(t.FullName, f, "invalid require> session_time")
		}
	}
	if v := all.Get("rerun_on"); !dynamic(v) {
		if _, err := requireRerunOn(v); err != nil {
			s.problem(t.FullName, f, "invalid require> rerun_on")
		}
	}
	if v := all.Get("ignore_failure"); v != nil && !dynamic(v) {
		if _, err := config.Boolean(v); err != nil {
			s.problem(t.FullName, f, "invalid require> ignore_failure")
		}
	}
	if _, err := requireParams(all.Get("params")); err != nil {
		s.problem(t.FullName, f, "invalid require> params")
	}
	projectID, name := t.Local.Get("project_id"), t.Local.Get("project_name")
	var id int64
	dynamicID := dynamic(projectID)
	if t.Local.Has("project_id") && !dynamicID {
		var err error
		id, err = integer(projectID, 32)
		if err != nil {
			s.problem(t.FullName, f, "invalid require> project_id")
			return
		}
	}
	if name != nil && projectID != nil {
		s.problem(t.FullName, f, "require> conflicting project selectors")
		return
	}
	target, _ := all.Get("_command").(string)
	if dynamic(target) || dynamicID || dynamic(name) {
		s.Review = append(s.Review, t.FullName+": dynamic require> target not inspected")
		return
	}
	// Only the server has a project catalog. Even "default" or ID 1 need
	// not identify the project being scanned on disk.
	if s.target == "server" && (projectID != nil || name != nil) {
		s.Review = append(s.Review, t.FullName+": require> external project not inspected; resolved on server")
		return
	}
	if projectID != nil && id != 1 || name != nil && name != "default" {
		if s.target == "scheduler" {
			s.problem(t.FullName, f, "require> external project unavailable to scheduler")
		} else {
			s.problem(t.FullName, f, "require> external project unavailable to local run; check server target")
		}
	} else if !slices.Contains(s.names, target) {
		s.problem(t.FullName, f, "require> workflow not found in local project")
	}
}
