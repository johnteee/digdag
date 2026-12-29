// Package schedule separates a workflow's logical periods from their run times.
package schedule

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// ZoneId.of: +h, +hh, +hhmm or +hh:mm, each also after UTC, GMT or UT.
// Etc/GMT+8 is a region, with the opposite sign.
var offsetID = regexp.MustCompile(`^(UTC|GMT|UT|)([+-])(\d\d?)(?::?([0-5]\d))?$`)

// Location accepts embedded IANA names, Java SystemV names, and the fixed
// offsets of Java's ZoneId, except those with seconds: a cron minute would
// start twice, and Java schedules them in GMT. Its String is the Java ID,
// which tasks see as ${timezone}. Host files such as EST, ROC and posixrules
// are not consulted. EST5EDT and the other US aliases use Java's federal
// rules, not the city histories stored under those names in Go's zip.
func Location(name string) (*time.Location, error) {
	switch name {
	case "", "Local":
		return nil, errors.New("expected a timezone name")
	case "Z", "UT":
		return time.FixedZone(name, 0), nil
	}
	m := offsetID.FindStringSubmatch(name)
	if m == nil {
		if name[0] == '+' || name[0] == '-' {
			return nil, errors.New("invalid timezone offset")
		}
		return loadRegion(name)
	}
	hours, _ := strconv.Atoi(m[3])
	minutes, _ := strconv.Atoi(m[4])
	offset := hours*60 + minutes
	if offset > 18*60 || len(m[3]) == 1 && m[4] != "" {
		return nil, errors.New("invalid timezone offset")
	}
	if offset == 0 {
		return Location(cmp.Or(m[1], "Z"))
	}
	id := fmt.Sprintf("%s%s%02d:%02d", m[1], m[2], hours, minutes)
	if m[2] == "-" {
		offset = -offset
	}
	return time.FixedZone(id, offset*60), nil
}

// StoredLocation restores a zone name from an already accepted revision.
// Current input still uses Location. Names that only older Go binaries
// accepted keep the host rules those revisions already ran with; they are
// not remapped to another region.
func StoredLocation(name string) (*time.Location, error) {
	loc, err := Location(name)
	if err == nil {
		return loc, nil
	}
	if name == "" || name == "Local" {
		return nil, err
	}
	host, hostErr := time.LoadLocation(name)
	if hostErr != nil {
		return nil, err
	}
	return host, nil
}

// LocalTime resolves a UTC-encoded wall clock like LocalDateTime.atZone:
// shift a gap forward and choose the earlier instant in a repeated hour.
func LocalTime(wall time.Time, zone *time.Location) time.Time {
	t := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), zone)
	_, offset := t.Zone()
	if gap := wall.Unix() - (t.Unix() + int64(offset)); gap > 0 {
		return t.Add(time.Duration(gap) * time.Second)
	}
	if start, _ := t.ZoneBounds(); !start.IsZero() {
		_, before := start.Add(-time.Second).Zone()
		if before > offset {
			earlier := t.Add(time.Duration(offset-before) * time.Second)
			if earlier.Before(start) {
				return earlier
			}
		}
	}
	return t
}

// Calendar is immutable after parsing. A seconds interval follows epoch time;
// cron (including minutes_interval) matches a clock in the workflow's zone.
type Calendar struct {
	zone           *time.Location
	cron           []pattern
	seconds        int64
	delay          time.Duration
	start, end     time.Time
	SkipOnOvertime bool
	SkipDelayedBy  *time.Duration
}

type Slot struct {
	Time time.Time // logical session, in the workflow zone
	Run  time.Time // eligible for execution, in UTC
}

var endOfSchedule = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

func (s Slot) Finished() bool { return !s.Time.Before(endOfSchedule) }

// First includes a run exactly at the supplied instant. Next instead advances
// strictly from a logical session, irrespective of when its tasks started.
func (c *Calendar) First(at time.Time) Slot {
	if c.seconds == 0 {
		at = at.Add(-c.delay)
	}
	return c.Next(at.Add(-time.Nanosecond))
}

func (c *Calendar) Next(after time.Time) Slot {
	t := c.match(after)
	if !c.start.IsZero() && t.Add(c.delay).Before(c.start) {
		t = c.match(c.start.Add(-time.Second))
	}
	run := t.Add(c.delay).UTC()
	if !t.Before(endOfSchedule) || !c.end.IsZero() && !run.Before(c.end) {
		return Slot{endOfSchedule.In(c.zone), endOfSchedule}
	}
	return Slot{t, run}
}

// Previous is the nominal predecessor, independent of start/end and execution
// history. CronScheduler.lastScheduleTime estimates two intervals back, then
// walks forward. A reverse cron search gives different values on irregular
// schedules and in a repeated hour.
func (c *Calendar) Previous(before time.Time) time.Time {
	if c.seconds != 0 {
		return c.floor(before.Add(-time.Nanosecond))
	}
	next := c.match(before)
	interval := c.match(next).Sub(next)
	prev := before.In(c.zone).Add(-2 * interval)
	for t := c.match(prev); t.Before(before); t = c.match(t) {
		prev = t
	}
	return prev
}

func (c *Calendar) floor(at time.Time) time.Time {
	n := at.Unix()
	return time.Unix(n-(n%c.seconds+c.seconds)%c.seconds, 0).In(c.zone)
}

func (c *Calendar) match(at time.Time) time.Time {
	if c.seconds != 0 {
		return c.floor(at).Add(time.Duration(c.seconds) * time.Second)
	}
	at = at.In(c.zone)
	best := c.cron[0].match(at)
	for _, p := range c.cron[1:] {
		if t := p.match(at); t.Before(best) {
			best = t
		}
	}
	return best
}

// SetParams writes into a private attempt parameter layer, never a definition
// or an earlier attempt. Unscheduled workflows retain user-supplied neighbors.
func (c *Calendar) SetParams(params *config.Object, session, executed time.Time) {
	const format = "2006-01-02T15:04:05-07:00"
	params.Set("last_session_time", c.Previous(session).Format(format))
	params.Set("next_session_time", c.Next(session).Time.Format(format))
	if !executed.IsZero() {
		params.Set("last_executed_session_time", executed.In(c.zone).Format(format))
	}
}
