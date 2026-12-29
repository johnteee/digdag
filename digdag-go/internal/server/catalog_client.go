package server

import (
	"errors"
	"fmt"
	"io"
	"os"
)

func printProjects(out io.Writer, projects []projectInfo) error {
	if _, err := fmt.Fprintln(out, "Projects"); err != nil {
		return err
	}
	for i := range projects {
		p := &projects[i]
		if p.ID == "" || p.Name == "" || p.Revision == "" || p.CreatedAt.IsZero() || p.UpdatedAt.IsZero() {
			return errors.New("invalid project response")
		}
		if _, err := fmt.Fprintf(out, "  name: %s\n  id: %s\n  revision: %s\n  archive type: %s\n  project created at: %s\n  revision updated at: %s\n\n",
			p.Name, p.ID, p.Revision, p.ArchiveType, historyTime(&p.CreatedAt), historyTime(&p.UpdatedAt)); err != nil {
			return err
		}
	}
	fmt.Fprintln(os.Stderr, "Use `digdag-go workflows <project-name>` to show details.")
	return nil
}

func (c client) javaWorkflows(out io.Writer, path string, args []string) error {
	var page struct {
		Workflows []struct {
			Name    string
			Project ref
		}
	}
	if err := c.get(path, &page); err != nil {
		return err
	}
	// The scoped command prints a heading even when the project is empty.
	last := ""
	if len(args) != 0 {
		last = args[0]
		if _, err := fmt.Fprintf(out, "  %s\n", last); err != nil {
			return err
		}
	}
	for _, w := range page.Workflows {
		if w.Name == "" || w.Project.Name == "" || len(args) != 0 && w.Project.Name != last {
			return errors.New("invalid workflow response")
		}
		if w.Project.Name != last {
			last = w.Project.Name
			if _, err := fmt.Fprintf(out, "  %s\n", last); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(out, "    %s\n", w.Name); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Use `digdag-go workflows <project-name> <name>` to show details.")
	return nil
}
