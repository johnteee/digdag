package run

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// MailTask exposes evaluated workflow inputs to the SMTP worker. The worker
// resolves private settings only after the body has been rendered.
type MailTask struct {
	Params *config.Object
	Body   string
	Log    TaskLog
	files  workspace
}

func (m MailTask) OpenAttachment(path string) (*os.File, error) {
	return m.files.open(path, "attachment")
}

type workspace struct {
	project, dir, operator string
}

func (w workspace) path(value any) (string, error) {
	name, ok := value.(string)
	path := filepath.Join(w.dir, name)
	if !ok || name == "" || filepath.IsAbs(name) || !filepath.IsLocal(path) {
		return "", fmt.Errorf("%s> expects a file inside the project", w.operator)
	}
	if err := workflow.CheckCommand(name); err != nil {
		return "", err
	}
	return path, nil
}

func (w workspace) open(value any, kind string) (*os.File, error) {
	path, err := w.path(value)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(w.project)
	if err != nil {
		return nil, fmt.Errorf("%s> cannot open project", w.operator)
	}
	defer root.Close()
	// Check the opened file, not an earlier path lookup. Don't block on a FIFO.
	file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%s> cannot open %s file in project", w.operator, kind)
	}
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("%s> expected a regular %s file", w.operator, kind)
	}
	return file, nil
}

func (q *scheduler) templateCommand(ctx context.Context, w workspace, all *config.Object, key, kind string, extended bool) (string, error) {
	// Inline data and the named alternative were evaluated with the task.
	switch cmd := all.Get("_command").(type) {
	case nil:
		text, ok := all.Get(key).(string)
		if !ok {
			return "", fmt.Errorf("%s> requires a %s template or %s", w.operator, kind, key)
		}
		return text, nil
	case *config.Object:
		return cmd.Get("data").(string), nil // validated by Task.action
	}
	return q.templateFile(ctx, w, all, all.Get("_command"), key, kind, extended)
}

func (q *scheduler) templateFile(ctx context.Context, w workspace, all *config.Object, name any, key, kind string, extended bool) (string, error) {
	file, err := w.open(name, kind)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil || !utf8.Valid(data) {
		return "", fmt.Errorf("%s> cannot read UTF-8 %s file", w.operator, kind)
	}
	text := string(data)
	if err := workflow.CheckCommand(text); err != nil {
		return "", err
	}
	body, err := RenderTemplate(ctx, q.session.time.Location(), key, text, all, extended)
	if err != nil {
		return "", fmt.Errorf("%s> %s template: %w", w.operator, kind, err)
	}
	return body, nil
}

// RenderTemplate evaluates one template against only the supplied scope.
// Like ConfigEvalEngine.template, literal content needs no workflow zone.
func RenderTemplate(ctx context.Context, zone *time.Location, key, text string, params *config.Object, extended bool) (string, error) {
	if zone == nil && strings.Contains(text, "$") {
		return "", fmt.Errorf("template requires a timezone")
	}
	if !strings.Contains(text, "${") {
		return strings.ReplaceAll(text, "$$", "$"), nil
	}
	input := &config.Object{}
	input.Set(key, text)
	e := evaluation{Input: input, Params: params, Extended: extended}
	result, err := e.inZone(ctx, zone)
	if err != nil {
		return "", err
	}
	return result.Get(key).(string), nil
}
