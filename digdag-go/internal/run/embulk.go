package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// Java writes a rendered load.yml, then runs `embulk run` with a path
// relative to the task working directory. File form resolves secrets;
// the config mapping does not. A docker: mapping uses the same local
// container runner as sh>, py> and rb>. Unlike Java, that container
// receives _env rather than the host environment.
func (q *scheduler) runEmbulk(ctx context.Context, project, workdir string, all *config.Object, secrets taskSecrets, extended bool, log TaskLog) error {
	files := workspace{project, workdir, "embulk"}
	body, fileForm, err := q.embulkConfig(ctx, files, all, extended)
	if err != nil {
		return err
	}
	if fileForm {
		if body, err = resolveEmbulkSecrets(body, func(key string) (string, error) { return q.secret(key, nil, log) }); err != nil {
			return err
		}
	}
	root := filepath.Join(project, ".digdag", "tmp")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(root, "digdag-embulk-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "load.yml")
	var text string
	if fileForm {
		text, err = config.JSON(body)
	} else {
		text, err = embulkYAML(body)
	}
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		return err
	}
	rel, err := filepath.Rel(filepath.Join(project, workdir), path)
	if err != nil {
		return err
	}
	privileged, err := q.privilegedEnv(secrets.env)
	if err != nil {
		return err
	}
	argv := []string{"embulk", "run", rel}
	if !all.Has("docker") {
		bin, err := exec.LookPath("embulk")
		if err != nil {
			return fmt.Errorf("Cannot run program \"embulk\": %w", err)
		}
		argv[0] = bin
	}
	cmd, release, err := q.command(ctx, project, filepath.Join(project, workdir), all, argv, privileged)
	if err != nil {
		return err
	}
	defer release()
	err = q.runCommand(cmd, "Command", log)
	if err != nil && err != context.Canceled {
		return fmt.Errorf("%w (runtime)", err)
	}
	return err
}

func (q *scheduler) embulkConfig(ctx context.Context, files workspace, all *config.Object, extended bool) (any, bool, error) {
	switch cmd := all.Get("_command").(type) {
	case nil:
		cfg, err := all.Nested("config")
		if err != nil {
			return nil, false, err
		}
		if cfg == nil {
			return nil, false, errors.New("Parameter 'config' is required but not set")
		}
		return cfg, false, nil
	case string:
		file, err := files.open(cmd, "embulk")
		if err != nil {
			return nil, false, err
		}
		data, err := io.ReadAll(file)
		file.Close()
		if err != nil || !utf8.Valid(data) {
			return nil, false, errors.New("embulk> cannot read UTF-8 embulk file")
		}
		if err := workflow.CheckScript(string(data)); err != nil {
			return nil, false, err
		}
		text, err := RenderTemplate(ctx, q.session.time.Location(), "embulk", string(data), all, extended)
		if err != nil {
			return nil, false, fmt.Errorf("embulk> embulk template: %w", err)
		}
		obj, err := config.LoadWorkflowSource(strings.NewReader(text), cmd, false)
		if err != nil {
			return nil, false, fmt.Errorf("Failed to parse yaml file: %w", err)
		}
		return obj, true, nil
	default:
		return nil, false, errors.New("embulk> requires a YAML filename")
	}
}

func resolveEmbulkSecrets(value any, lookup func(string) (string, error)) (any, error) {
	switch v := value.(type) {
	case *config.Object:
		out := &config.Object{}
		for _, f := range v.Fields {
			key, err := formatSecrets(f.Key, lookup)
			if err != nil {
				return nil, err
			}
			item, err := resolveEmbulkSecrets(f.Value, lookup)
			if err != nil {
				return nil, err
			}
			out.Set(key, item)
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			resolved, err := resolveEmbulkSecrets(item, lookup)
			if err != nil {
				return nil, err
			}
			out[i] = resolved
		}
		return out, nil
	case string:
		return formatSecrets(v, lookup)
	default:
		return value, nil
	}
}

// Jackson YAML quotes strings and YAML 1.1 boolean-like keys.
func embulkYAML(value any) (string, error) {
	var b strings.Builder
	if err := writeEmbulkYAML(&b, value, 0, false); err != nil {
		return "", err
	}
	return b.String(), nil
}

func writeEmbulkYAML(b *strings.Builder, value any, indent int, seq bool) error {
	pad := strings.Repeat("  ", indent)
	switch v := value.(type) {
	case *config.Object:
		if seq {
			b.WriteString(pad + "-\n")
			indent++
			pad = strings.Repeat("  ", indent)
		}
		for _, f := range v.Fields {
			b.WriteString(pad)
			b.WriteString(embulkYAMLKey(f.Key))
			b.WriteByte(':')
			switch f.Value.(type) {
			case *config.Object:
				b.WriteByte('\n')
				if err := writeEmbulkYAML(b, f.Value, indent+1, false); err != nil {
					return err
				}
			case []any:
				b.WriteByte('\n')
				if err := writeEmbulkYAML(b, f.Value, indent, false); err != nil {
					return err
				}
			default:
				b.WriteByte(' ')
				if err := writeEmbulkYAML(b, f.Value, 0, false); err != nil {
					return err
				}
				b.WriteByte('\n')
			}
		}
	case []any:
		for _, item := range v {
			switch item.(type) {
			case *config.Object, []any:
				if err := writeEmbulkYAML(b, item, indent, true); err != nil {
					return err
				}
			default:
				b.WriteString(pad + "- ")
				if err := writeEmbulkYAML(b, item, 0, false); err != nil {
					return err
				}
				b.WriteByte('\n')
			}
		}
	case string:
		b.WriteString(strconv.Quote(v))
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case float64:
		text, err := config.JSON(v)
		if err != nil {
			return err
		}
		b.WriteString(text)
	default:
		return fmt.Errorf("unsupported embulk config value")
	}
	return nil
}

func embulkYAMLKey(key string) string {
	if key == "" {
		return strconv.Quote(key)
	}
	switch strings.ToLower(key) {
	case "y", "yes", "n", "no", "true", "false", "on", "off", "null":
		return strconv.Quote(key)
	}
	for i, c := range key {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' || i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return strconv.Quote(key)
	}
	return key
}
