package schedule

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ISOFormat selects the Java parser for a time field. Only WorkflowTime
// allows a local clock or +hh; instants require Z or at least +hh:mm.
type ISOFormat int

const (
	WorkflowTime   ISOFormat = iota // LocalTimeOrInstant (nextTime and time queries)
	JacksonInstant                  // ISO_DATE_TIME (require> and JSON requests)
	UploadInstant                   // Instant.parse (schedule_from)
)

var isoSessionTime = regexp.MustCompile(`^(\d{4}-\d\d-\d\d[Tt]\d\d:\d\d(?::\d\d(?:\.\d{0,9})?)?)([Zz]|[+-]\d\d(?::[0-5]\d(?::[0-5]\d)?)?)?$`)
var errISOTime = errors.New("expected an ISO local time or instant")

// LocalOrInstant holds a wall clock awaiting a workflow zone, or a UTC instant.
type LocalOrInstant struct {
	Clock time.Time
	Local bool
}

func (v LocalOrInstant) In(zone *time.Location) time.Time {
	if v.Local {
		return LocalTime(v.Clock, zone)
	}
	return v.Clock.In(zone)
}

// ParseISOTime checks the field's grammar before parsing. Go's RFC3339
// parser accepts commas, excess precision and offsets beyond ±18 hours,
// which can change which session a request selects.
func ParseISOTime(raw string, format ISOFormat) (LocalOrInstant, error) {
	if format == JacksonInstant {
		// A bracketed zone must exist, but the explicit offset determines
		// the instant even when it differs from the zone's offset.
		if prefix, rest, ok := strings.Cut(raw, "["); ok {
			zone, closed := strings.CutSuffix(rest, "]")
			if !closed || !validInstantZone(zone) {
				return LocalOrInstant{}, errISOTime
			}
			raw = prefix
		}
	}
	m := isoSessionTime.FindStringSubmatch(raw)
	if m == nil {
		return LocalOrInstant{}, errISOTime
	}
	clock, suffix := strings.TrimSuffix(m[1], "."), m[2]
	if format != WorkflowTime && (suffix == "" || len(suffix) == 3) {
		return LocalOrInstant{}, errISOTime
	}
	layout := "2006-01-02T15:04:05"
	if clock[10] == 't' {
		layout = "2006-01-02t15:04:05"
	}
	var rollover bool
	if len(clock) == 16 {
		if format == UploadInstant {
			return LocalOrInstant{}, errISOTime
		}
		layout = layout[:16]
	} else if format == UploadInstant {
		// Instant.parse alone accepts end-of-day and leap-second notation.
		switch clock[11:19] {
		case "24:00:00":
			rollover = true
			clock = clock[:11] + "00" + clock[13:]
		case "23:59:60":
			clock = clock[:17] + "59" + clock[19:]
		}
	}
	t, err := time.Parse(layout, clock)
	if err != nil || rollover && t.Nanosecond() != 0 {
		return LocalOrInstant{}, errISOTime
	}
	if rollover {
		t = t.Add(24 * time.Hour)
	}
	if len(suffix) > 1 {
		offset, ok := isoOffset(suffix)
		if !ok {
			return LocalOrInstant{}, errISOTime
		}
		t = t.Add(-offset)
	}
	if format != WorkflowTime && (t.Year() < 0 || t.Year() > 9999) {
		return LocalOrInstant{}, errISOTime
	}
	return LocalOrInstant{t, suffix == ""}, nil
}

// The caller has checked the shape and the minute and second ranges.
func isoOffset(suffix string) (time.Duration, bool) {
	var offset time.Duration
	unit := time.Hour
	for i := 1; i < len(suffix); i += 3 {
		n, _ := strconv.Atoi(suffix[i : i+2])
		offset += time.Duration(n) * unit
		unit /= 60
	}
	if offset > 18*time.Hour {
		return 0, false
	}
	if suffix[0] == '-' {
		offset = -offset
	}
	return offset, true
}

var instantZoneOffset = regexp.MustCompile(`^[+-]\d\d:[0-5]\d(?::[0-5]\d)?$`)

func validInstantZone(zone string) bool {
	if i := strings.IndexAny(zone, "+-"); i >= 0 {
		switch zone[:i] {
		case "", "UT", "UTC", "GMT":
			if !instantZoneOffset.MatchString(zone[i:]) {
				return false
			}
			_, ok := isoOffset(zone[i:])
			return ok
		}
	}
	_, err := Location(zone)
	return err == nil
}
