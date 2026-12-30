package run

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// Unmodified runners from digdag-standards/src/main/resources/digdag/standards/{py,rb}.
// Keep method binding, imports and each language's Digdag API in its runner.
//
//go:embed runner.py
var pythonRunner []byte

//go:embed runner.rb
var rubyRunner []byte

func interpreterArgs(params *config.Object, name string) ([]string, error) {
	spec := params.Get(name)
	if !params.Has(name) {
		spec = name
	}
	var argv []string
	switch v := spec.(type) {
	case string:
		argv = []string{v}
	case []any:
		argv = make([]string, len(v))
		for i, arg := range v {
			s, ok := arg.(string)
			if !ok {
				return nil, fmt.Errorf("%s arguments must be strings", name)
			}
			argv[i] = s
		}
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("%s expects an executable or argument list", name)
	}
	return argv, nil
}

func (q *scheduler) runScript(ctx context.Context, operator, project, workdir string, params *config.Object, secrets taskSecrets, log TaskLog) (taskResult, error) {
	name, label, script := "python", "Python command", pythonRunner
	if operator == "rb" {
		name, label, script = "ruby", "Ruby command", rubyRunner
	}
	argv, err := interpreterArgs(params, name)
	if err != nil {
		return taskResult{}, err
	}
	if operator == "rb" {
		for _, arg := range argv {
			if err := workflow.CheckCommand(arg); err != nil {
				return taskResult{}, err
			}
		}
		// -r loads the feature before runner.rb can set its own load path.
		argv = append(argv, "-I", workdir)
		if v := params.Get("require"); v != nil {
			feature, ok := v.(string)
			if !ok {
				return taskResult{}, errors.New("require expects a Ruby feature name")
			}
			if err := workflow.CheckCommand(feature); err != nil {
				return taskResult{}, err
			}
			argv = append(argv, "-r", feature)
		}
		argv = append(argv, "--")
	}

	// Like Java, only the task's _env reaches the interpreter's environment;
	// input.json keeps the unresolved templates.
	env, err := q.privilegedEnv(secrets.env)
	if err != nil {
		return taskResult{}, err
	}
	// Keep paths relative to the task's working directory, with private
	// input and output files for each invocation, including parallel retries.
	dir, err := os.MkdirTemp(project, ".digdag-"+operator+"-")
	if err != nil {
		return taskResult{}, err
	}
	defer os.RemoveAll(dir)
	base, err := relativeScriptDir(project, workdir, dir)
	if err != nil {
		return taskResult{}, err
	}
	runner := "runner." + operator
	argv = append(argv, filepath.Join(base, runner))
	if params.Has("_command") {
		method, ok := params.Get("_command").(string)
		if !ok || method == "" {
			return taskResult{}, fmt.Errorf("%s> requires a method name", operator)
		}
		if err := workflow.CheckCommand(method); err != nil {
			return taskResult{}, err
		}
		argv = append(argv, method)
	} else {
		text, ok := params.Get("script").(string)
		if !ok {
			return taskResult{}, fmt.Errorf("%s requires a command or script", operator)
		}
		if operator == "rb" {
			if err := workflow.CheckCommand(text); err != nil {
				return taskResult{}, err
			}
		}
		script = []byte(text)
	}
	argv = append(argv, filepath.Join(base, "input.json"), filepath.Join(base, "output.json"))
	input := &config.Object{}
	input.Set("params", params)
	data, err := input.MarshalJSON()
	if err != nil {
		return taskResult{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, runner), script, 0600); err != nil {
		return taskResult{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "input.json"), data, 0600); err != nil {
		return taskResult{}, err
	}
	output := filepath.Join(dir, "output.json")
	cmd, release, err := q.command(ctx, project, workdir, params, argv, env)
	if err != nil {
		return taskResult{}, err
	}
	defer release()
	if err := q.runCommand(cmd, label, log); err != nil {
		if ctx.Err() != nil {
			return taskResult{}, ctx.Err()
		}
		if cmd.ProcessState == nil || errors.Is(err, ErrUnknown) {
			return taskResult{}, err
		}
		return taskResult{}, scriptFailure(operator, output, err)
	}
	f, err := os.Open(output)
	if errors.Is(err, os.ErrNotExist) {
		return taskResult{}, errors.New("output.json does not exist")
	}
	if err != nil {
		return taskResult{}, err
	}
	defer f.Close()
	result, err := decodeResult(f)
	if err != nil {
		return taskResult{}, fmt.Errorf("output.json: %w", err)
	}
	return result, nil
}

// Both runners write partial results before raising. Only diagnostics may
// escape a failed invocation, never a store, export or generated task.
func scriptFailure(operator, output string, cause error) error {
	var report struct {
		Error struct {
			Class     string
			Message   *string
			Backtrace []string
		}
	}
	data, err := os.ReadFile(output)
	if errors.Is(err, os.ErrNotExist) {
		if operator == "py" {
			return fmt.Errorf("%w (runtime)", cause)
		}
		// Loading a feature or binding arguments can fail before the rescue.
		return fmt.Errorf("%w: missing output.json (runtime)", cause)
	}
	if err != nil || json.Unmarshal(data, &report) != nil {
		return cause
	}
	e := report.Error
	var detail strings.Builder
	if operator == "py" {
		detail.WriteString("\nError messages from python")
	}
	if e.Message != nil && (operator == "py" || *e.Message != "") {
		detail.WriteString(": ")
		detail.WriteString(*e.Message)
	}
	if e.Class != "" {
		detail.WriteString(" (" + e.Class + ")")
	}
	for _, frame := range e.Backtrace {
		detail.WriteString("\n\tfrom ")
		detail.WriteString(frame)
	}
	return fmt.Errorf("%w%s (runtime)", cause, detail.String())
}
