package workflow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Workdir is relative to the project, not to a previous worker's directory.
// Check the evaluated value too: an expression may produce an absolute path.
func Workdir(project string, params *config.Object) (string, error) {
	if !params.Has("_workdir") {
		return "", nil
	}
	if err := validateWorkdir(params.Get("_workdir")); err != nil {
		return "", err
	}
	dir := filepath.Clean(params.Get("_workdir").(string))
	f, err := os.OpenInRoot(project, dir)
	if err != nil {
		return "", fmt.Errorf("_workdir: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		return "", errors.New("_workdir must be a project directory")
	}
	return dir, nil
}

// Call loads a definition, not a new session. Keep the unevaluated task
// bodies in the result so recovery never consults a later project revision.
func Call(project, dir string, params *config.Object) (*config.Object, error) {
	return call(project, dir, params, false)
}

// CallStored reads a callee from an archive revision accepted before the
// current timezone rules. Fresh publications still use Call.
func CallStored(project, dir string, params *config.Object) (*config.Object, error) {
	return call(project, dir, params, true)
}

func call(project, dir string, params *config.Object, stored bool) (*config.Object, error) {
	name, ok := params.Get("_command").(string)
	if !ok || name == "" || filepath.IsAbs(name) || !filepath.IsLocal(filepath.Join(dir, name)) {
		return nil, errors.New("call> expects a workflow inside the project")
	}
	if err := CheckCommand(name); err != nil {
		return nil, err
	}
	if !strings.HasSuffix(name, ".dig") {
		name += ".dig"
	}
	file := filepath.Join(dir, name)
	body, err := config.LoadProjectFile(project, file)
	if err != nil {
		return nil, fmt.Errorf("call>: %w", err)
	}
	if err := validateFile(body, false); err != nil {
		return nil, err
	}
	base := filepath.Dir(file)
	if base == "." && dir == "" {
		base = ""
	}
	return callBody(body.Without("schedule").Without("sla"), base, stored)
}

// HTTPCall resolves includes as if the response lived in the caller's
// workspace. The result, not that workspace, survives a server restart.
func HTTPCall(project string, params *config.Object, content string, isJSON bool) (*config.Object, error) {
	dir, err := Workdir(project, params)
	if err != nil {
		return nil, err
	}
	body, err := config.LoadWorkflowSource(strings.NewReader(content), filepath.Join(project, dir, "http_call.dig"), isJSON)
	if err != nil {
		return nil, err
	}
	// As in WorkflowFile, check root keys now. Invalid child definitions
	// fail later at compilation, outside the HTTP operator's direct _retry.
	if err := validateFile(body, true); err != nil {
		return nil, err
	}
	if dir == "." {
		dir = ""
	}
	return callBody(body, dir, false)
}

func callBody(body *config.Object, base string, stored bool) (*config.Object, error) {
	if _, err := timezone(body.Get("timezone"), stored); err != nil {
		return nil, err
	}
	// A callee never changes the clock of the enclosing session.
	body = body.Without("timezone")
	export, err := taskExport(body)
	if err != nil {
		return nil, err
	}
	if export == nil {
		body = body.Without("_export")
	}
	if base != "" {
		export = config.Merge(export)
		if export.Has("_workdir") {
			extra, ok := export.Get("_workdir").(string)
			if !ok || filepath.IsAbs(extra) {
				return nil, errors.New("call> expects a relative _workdir")
			}
			base = filepath.Join(base, extra)
		}
		export.Set("_workdir", base)
		body.Set("_export", export)
	}
	return body, nil
}
