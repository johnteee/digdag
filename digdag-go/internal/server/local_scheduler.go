package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// Pin the expanded definitions, not a copy of the working directory. Commands
// and call> still see live files, including on a retry of an old revision.
type localRevision struct {
	Dir       string
	Defaults  *config.Object
	Workflows []localDefinition
}

type localDefinition struct {
	Name, Timezone string
	Config         *config.Object
}

func (v *localRevision) restore() ([]workflow.Workflow, error) {
	if v.Defaults == nil || workflow.ValidateParams(v.Defaults) != nil || v.Workflows == nil {
		return nil, errHistory
	}
	flows := make([]workflow.Workflow, len(v.Workflows))
	for i, d := range v.Workflows {
		// os.ReadDir orders complete filenames: a-.dig precedes a.dig.
		if i > 0 && v.Workflows[i-1].Name+".dig" >= d.Name+".dig" {
			return nil, errHistory
		}
		w, err := workflow.RestoreDefinition(d.Name, d.Timezone, d.Config)
		if err != nil {
			return nil, errHistory
		}
		flows[i] = w
	}
	return flows, nil
}

// Validate the entire initial project before creating logs or opening a store.
func prepareScheduler(settings *config.Settings) ([]workflow.Workflow, error) {
	watch := *settings.Scheduler
	watch.Defaults = config.Merge(watch.Defaults)
	path, err := (run.Options{Project: watch.Dir}).ProjectDir(watch.Defaults)
	if err != nil {
		return nil, err
	}
	if err := workflow.ValidateParams(watch.Defaults); err != nil {
		return nil, err
	}
	watch.Dir, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{settings.DatabaseDir, settings.TaskLog} {
		if dir != "" {
			if err := separateDirs(watch.Dir, dir); err != nil {
				return nil, fmt.Errorf("scheduler project and storage: %w", err)
			}
		}
	}
	settings.Scheduler = &watch
	return workflow.LoadProject(watch.Dir)
}

// Java's ArchiveMetadata compares object contents, not source locations or
// mapping order. Arrays remain ordered. On a real change we publish the new
// ordered objects as-is, so task and expression order are not canonicalized.
func sameValue(a, b any) bool {
	switch x := a.(type) {
	case *config.Object:
		y, ok := b.(*config.Object)
		if !ok || len(x.Fields) != len(y.Fields) {
			return false
		}
		if x == y {
			return true
		}
		for _, f := range x.Fields {
			if f.Value == nil && !y.Has(f.Key) || !sameValue(f.Value, y.Get(f.Key)) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, sameValue)
	default:
		return a == b
	}
}

func (r *revision) matches(flows []workflow.Workflow, defaults *config.Object) bool {
	if len(r.flows) != len(flows) || !sameValue(r.defaults, defaults) {
		return false
	}
	for i, w := range flows {
		d := r.flows[i]
		if d.Name != w.Name || d.Timezone != w.Location.String() || !sameValue(d.Config, w.Config) {
			return false
		}
	}
	return true
}

// A scheduler store contains only publications of the watched directory.
// Its sequence continues across deletions, including on replay.
func (s *server) nextLocalRevision() string {
	return strconv.FormatInt(s.revisionCount+1, 10)
}

func (s *server) publishLocal(flows []workflow.Workflow) error {
	watch := s.settings.Scheduler
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.journal.broken() {
		return errWrite
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	// Compare even a deleted project's last definition: as in Java sched,
	// only a change to the watched project should publish it again.
	if n := len(s.projects); n > 0 && s.projects[n-1].revision("").matches(flows, watch.Defaults) {
		return nil
	}
	local := &localRevision{Dir: watch.Dir, Defaults: watch.Defaults}
	if s.journal.store != nil {
		local.Workflows = make([]localDefinition, len(flows))
		for i, w := range flows {
			local.Workflows[i] = localDefinition{w.Name, w.Location.String(), w.Config}
		}
	}
	at := time.Now().UTC()
	v := &published{Project: "default", Revision: s.nextLocalRevision(), Created: at.Truncate(time.Second), Local: local}
	_, err := s.publish(v, flows, publication{from: at})
	if err == nil {
		fmt.Fprintln(os.Stderr, "Added new revision", v.Revision)
	}
	return err
}

func (s *server) reloadProject() error {
	flows, err := workflow.LoadProject(s.settings.Scheduler.Dir)
	if err != nil {
		return err
	}
	return s.publishLocal(flows)
}

func (s *server) watchProject() {
	defer s.workers.Done()
	const delay = 5 * time.Second
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
			if err := s.reloadProject(); err != nil {
				if errors.Is(err, errWrite) || s.ctx.Err() != nil {
					return
				}
				fmt.Fprintln(os.Stderr, "Failed to reload; keeping previous revision:", err)
			}
			timer.Reset(delay)
		}
	}
}
