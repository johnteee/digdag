package server

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

// Java uses three different ISO parsers. In particular, LocalTimeOrInstant
// allows a local clock or +hh; Instant fields require Z or at least +hh:mm.
// Go's RFC3339 parser also accepts commas, excess precision and offsets
// beyond ±18 hours, which can change which session a request selects.
type isoFormat int

const (
	workflowTime  isoFormat = iota // LocalTimeOrInstant (nextTime and time queries)
	jsonInstant                    // JacksonTimeModule: ISO_DATE_TIME
	uploadInstant                  // schedule_from: Instant.parse
)

var isoSessionTime = regexp.MustCompile(`^(\d{4}-\d\d-\d\d[Tt]\d\d:\d\d(?::\d\d(?:\.\d{0,9})?)?)([Zz]|[+-]\d\d(?::[0-5]\d(?::[0-5]\d)?)?)?$`)
var errISOTime = errors.New("expected an ISO local time or instant")

type localOrInstant struct {
	clock time.Time
	local bool
}

func (v localOrInstant) in(zone *time.Location) time.Time {
	if v.local {
		return schedule.LocalTime(v.clock, zone)
	}
	return v.clock.In(zone)
}

// Request fields only. Responses and history retain their existing codecs.
type apiInstant struct{ *time.Time }

// An absent override keeps the calendar run time. An explicit year-one
// instant is a real override, even though time.Time.IsZero reports true.
func (v apiInstant) IsZero() bool { return v.Time == nil }

func (v *apiInstant) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	// Jackson trims strings and treats an empty optional instant as absent.
	raw = strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' })
	if raw == "" {
		v.Time = nil
		return nil
	}
	parsed, err := parseISOTime(raw, jsonInstant)
	if err != nil {
		return err
	}
	v.Time = &parsed.clock
	return nil
}

func parseISOTime(raw string, format isoFormat) (localOrInstant, error) {
	if format == jsonInstant {
		// A bracketed zone must exist, but the explicit offset determines
		// the instant even when it differs from the zone's offset.
		if prefix, rest, ok := strings.Cut(raw, "["); ok {
			zone, closed := strings.CutSuffix(rest, "]")
			if !closed || !validInstantZone(zone) {
				return localOrInstant{}, errISOTime
			}
			raw = prefix
		}
	}
	m := isoSessionTime.FindStringSubmatch(raw)
	if m == nil {
		return localOrInstant{}, errISOTime
	}
	clock, suffix := strings.TrimSuffix(m[1], "."), m[2]
	if format != workflowTime && (suffix == "" || len(suffix) == 3) {
		return localOrInstant{}, errISOTime
	}
	layout := "2006-01-02T15:04:05"
	if clock[10] == 't' {
		layout = "2006-01-02t15:04:05"
	}
	var rollover bool
	if len(clock) == 16 {
		if format == uploadInstant {
			return localOrInstant{}, errISOTime
		}
		layout = layout[:16]
	} else if format == uploadInstant {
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
		return localOrInstant{}, errISOTime
	}
	if rollover {
		t = t.Add(24 * time.Hour)
	}
	if len(suffix) > 1 {
		offset, ok := isoOffset(suffix)
		if !ok {
			return localOrInstant{}, errISOTime
		}
		t = t.Add(-offset)
	}
	if format != workflowTime && (t.Year() < 0 || t.Year() > 9999) {
		return localOrInstant{}, errISOTime
	}
	return localOrInstant{t, suffix == ""}, nil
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
	_, err := schedule.Location(zone)
	return err == nil
}
