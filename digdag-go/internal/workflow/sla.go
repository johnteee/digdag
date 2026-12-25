package workflow

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

// The monitor is attempt-scoped. Its independent roots aren't part of the
// workflow's static children: a group retry must not copy or re-arm them.
type SLA struct {
	Tasks  []*Task
	clock  bool
	offset time.Duration
}

func (t *Task) builtin(suffix, op, message string) *Task {
	body := &config.Object{}
	body.Set("_type", op)
	body.Set("_command", message)
	return &Task{FullName: t.FullName + suffix, Operator: op, Local: body, parent: t, mode: t.mode}
}

func (t *Task) FailureAlert() *Task {
	return t.builtin("^failure-alert", "notify", "Workflow session attempt failed")
}

func (t *Task) compileSLA(spec *config.Object) (*SLA, error) {
	s := &SLA{clock: spec.Has("time")}
	if s.clock == spec.Has("duration") {
		return nil, errors.New("specify exactly one of time or duration")
	}
	key := "duration"
	if s.clock {
		key = "time"
	}
	text, _ := spec.Get(key).(string)
	parts := strings.Split(text, ":")
	invalid := func() error { return fmt.Errorf("%s requires HH:MM or HH:MM:SS", key) }
	if len(parts) < 2 || len(parts) > 3 {
		return nil, invalid()
	}
	var seconds uint64
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil || i == 0 && s.clock && n > 23 || i > 0 && n > 59 {
			return nil, invalid()
		}
		seconds += n * [3]uint64{3600, 60, 1}[i]
	}
	if seconds > (1<<63-1)/uint64(time.Second) {
		return nil, invalid()
	}
	s.offset = time.Duration(seconds) * time.Second
	alert, fail := true, false
	body := &config.Object{}
	for _, f := range spec.Fields {
		switch f.Key {
		case key:
		case "alert", "fail":
			v, err := boolean(f.Value)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.Key, err)
			}
			if f.Key == "alert" {
				alert = v
			} else {
				fail = v
			}
		default:
			body.Set(f.Key, f.Value)
		}
	}
	if alert {
		s.Tasks = append(s.Tasks, t.builtin("^sla^alert", "notify", "SLA violation"))
	}
	if fail {
		s.Tasks = append(s.Tasks, t.builtin("^sla^fail", "fail", "SLA violation"))
	}
	custom, err := t.generated("^sla", body)
	if err != nil {
		return nil, err
	}
	s.Tasks = append(s.Tasks, custom) // even an empty group has a task ID
	return s, nil
}

// Deadline takes the run instant in the workflow zone, not session_time.
func (s *SLA) Deadline(runAt time.Time) *time.Time {
	if s == nil {
		return nil
	}
	if !s.clock {
		at := runAt.UTC().Add(s.offset)
		return &at
	}
	// SlaCalculator uses Calendar, not LocalDateTime: it preserves the
	// millisecond, shifts gaps forward and prefers the later repeated hour.
	y, m, d := runAt.Date()
	wall := time.Date(y, m, d, 0, 0, 0, runAt.Nanosecond(), time.UTC).Truncate(time.Millisecond).Add(s.offset)
	at := schedule.LocalTime(wall, runAt.Location())
	if _, end := at.ZoneBounds(); !end.IsZero() {
		_, before := at.Zone()
		_, after := end.Zone()
		if later := at.Add(time.Duration(before-after) * time.Second); after < before && !later.Before(end) {
			at = later
		}
	}
	if at.Before(runAt) {
		at = at.Add(24 * time.Hour)
	}
	at = at.UTC()
	return &at
}
