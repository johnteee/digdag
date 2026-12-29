package run

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// ProjectDir resolves the workspace and, like Arguments.loadProject, supplies
// _project_path only for an external project.
func (opts Options) ProjectDir(params *config.Object) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	project := filepath.Clean(opts.Project)
	if !filepath.IsAbs(project) {
		project = filepath.Join(cwd, project)
	}
	if project != cwd {
		params.Set("_project_path", project)
	}
	return project, nil
}

// CheckProject resolves check's optional argument without filtering the project.
func (opts Options) CheckProject(params *config.Object) (string, error) {
	project, err := opts.ProjectDir(params)
	if err != nil {
		return "", err
	}
	if name := opts.Workflow; strings.HasSuffix(name, ".dig") {
		if filepath.IsAbs(name) {
			name, err = filepath.Rel(project, name)
			if err != nil {
				return "", err
			}
		}
		if !filepath.IsLocal(name) {
			return "", fmt.Errorf("given path %q is outside of project directory %q", opts.Workflow, project)
		}
	}
	return project, nil
}

// Check reports the entire project. Java normalizes an optional filename,
// but doesn't use it to filter or look up a definition.
func Check(opts Options) error {
	settings, err := opts.Inputs.Load("check")
	if err != nil {
		return err
	}
	zone := time.Local.String()
	if zone == "Local" {
		zone, _ = time.Now().Zone()
	}
	if _, err := fmt.Fprintf(os.Stdout, "  System default timezone: %s\n\n", zone); err != nil {
		return err
	}
	project, err := opts.CheckProject(settings.Params)
	if err != nil {
		return err
	}
	flows, err := workflow.InspectProject(project)
	if err != nil {
		return err
	}
	// As in Java, a failed section doesn't erase the completed sections.
	var out strings.Builder
	fmt.Fprintf(&out, "  Definitions (%d workflows):\n", len(flows))
	for _, flow := range flows {
		fmt.Fprintf(&out, "    %s (%d tasks)\n", flow.Name, flow.Root.Size())
		if err := printRequirements(&out, flow.Root, make(map[string]bool)); err != nil {
			return err
		}
	}
	params, err := config.YAML(settings.Params, "    ")
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(os.Stdout, "%s\n  Parameters:\n%s\n\n", out.String(), params); err != nil {
		return err
	}
	out.Reset()
	const layout = "2006-01-02 15:04:05 -0700"
	schedules := 0
	for _, flow := range flows {
		spec, err := flow.Config.Nested("schedule")
		if err != nil {
			return fmt.Errorf("%s.dig: %w", flow.Name, err)
		}
		if spec == nil {
			continue
		}
		calendar, err := schedule.Parse(spec, flow.Location, false)
		if err != nil {
			return fmt.Errorf("%s.dig: schedule: %w", flow.Name, err)
		}
		text, err := config.YAML(spec, "      ")
		if err != nil {
			return err
		}
		schedules++
		now := time.Now()
		first := calendar.First(now)
		fmt.Fprintf(&out, "    %s:\n%s\n", flow.Name, text)
		fmt.Fprintf(&out, "      first session time: %s\n", first.Time.Local().Format(layout))
		fmt.Fprintf(&out, "      first scheduled to run at: %s (%s)\n", first.Run.Local().Format(layout), timeDiff(now, first.Run))
	}
	_, err = fmt.Fprintf(os.Stdout, "  Schedules (%d entries):\n%s\n", schedules, out.String())
	return err
}

func printRequirements(out *strings.Builder, task *workflow.Task, seen map[string]bool) error {
	if task.Local != nil {
		if value := task.Local.Get("require>"); value != nil {
			switch value.(type) {
			case *config.Object, []any:
				return fmt.Errorf("%s: require> expects a scalar workflow name", task.FullName)
			}
			target := fmt.Sprint(value)
			if !seen[target] {
				fmt.Fprintf(out, "      -> %s\n", target)
				seen[target] = true
			}
		}
	}
	for _, child := range task.Children {
		if err := printRequirements(out, child, seen); err != nil {
			return err
		}
	}
	return nil
}

// A finished schedule uses the year 9999, beyond the range of time.Duration.
func timeDiff(now, at time.Time) string {
	future := at.After(now)
	if !future {
		now, at = at, now
	}
	s := at.Unix() - now.Unix()
	if at.Nanosecond() < now.Nanosecond() {
		s--
	}
	var diff string
	switch {
	case s >= 3600:
		diff = fmt.Sprintf("%dh %dm %ds", s/3600, s/60%60, s%60)
	case s >= 60:
		diff = fmt.Sprintf("%dm %ds", s/60, s%60)
	default:
		diff = fmt.Sprintf("%ds", s)
	}
	if future {
		return "in " + diff
	}
	return diff + " ago"
}
