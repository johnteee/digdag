package schedule

import (
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// Bit zero in the day-of-month field denotes L (last day of the month).
type pattern struct{ minute, hour, day, month, weekday uint64 }

func parsePattern(text string) (pattern, error) {
	fields := strings.Fields(strings.ToLower(text))
	if len(fields) != 5 {
		return pattern{}, errors.New("expected five cron fields")
	}
	var p pattern
	for i, f := range []struct {
		mask   *uint64
		lo, hi int
		names  string
	}{
		{&p.minute, 0, 59, ""}, {&p.hour, 0, 23, ""}, {&p.day, 1, 31, ""},
		{&p.month, 1, 12, "janfebmaraprmayjunjulaugsepoctnovdec"}, {&p.weekday, 0, 7, "sunmontuewedthufrisat"},
	} {
		value := func(s string) int {
			if len(s) == 3 && f.names != "" {
				if pos := strings.Index(f.names, s); pos >= 0 && pos%3 == 0 {
					return f.lo + pos/3
				}
			}
			n, err := strconv.Atoi(s)
			if err != nil || n < f.lo || n > f.hi {
				return -1
			}
			return n
		}
		for item := range strings.SplitSeq(fields[i], ",") {
			if i == 2 && item == "l" {
				p.day |= 1
				continue
			}
			part, stepText, stepped := strings.Cut(item, "/")
			step := 1
			if stepped {
				n, err := strconv.ParseInt(stepText, 10, 32)
				if err != nil || n <= 0 {
					return pattern{}, fmt.Errorf("invalid cron step %q", item)
				}
				step = int(n)
			}
			lo, hi := f.lo, f.hi
			if part != "*" {
				a, b, span := strings.Cut(part, "-")
				lo = value(a)
				hi = lo
				if span {
					hi = value(b)
				}
				if lo < 0 || hi < 0 {
					return pattern{}, fmt.Errorf("invalid cron field %q", item)
				}
			}
			// Ranges may wrap (e.g. fri-mon). Both 0 and 7 denote Sunday.
			width := f.hi - f.lo + 1
			if i == 4 {
				width = 7
				lo %= 7
				hi %= 7
				if part == "*" {
					hi = 6
				}
			}
			if hi < lo {
				hi += width
			}
			for n := lo; n <= hi; n += step {
				*f.mask |= 1 << (f.lo + (n-f.lo)%width)
			}
		}
	}
	// Reject impossible dates once, instead of searching forever at admission.
	for m, days := range [...]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31} {
		if p.month&(1<<m) != 0 && p.day&((1<<(days+1))-1) != 0 {
			return p, nil
		}
	}
	return pattern{}, errors.New("cron has no matching date")
}

func (p pattern) matchesDay(date time.Time) bool {
	return p.month&(1<<date.Month()) != 0 && p.weekday&(1<<date.Weekday()) != 0 &&
		(p.day&(1<<date.Day()) != 0 || p.day&1 != 0 && date.AddDate(0, 0, 1).Day() == 1)
}

func closest(mask uint64, start int) int {
	return bits.TrailingZeros64(mask & (^uint64(0) << start))
}

func (p pattern) match(at time.Time) time.Time {
	// cron4j checks the immediately adjacent minute as an instant first.
	// Otherwise it searches civil fields and Calendar resolves a fold to
	// the later offset, unlike a manually supplied LocalDateTime.
	first := at.Truncate(time.Minute).Add(time.Minute)
	if p.matchesDay(first) && p.hour&(1<<first.Hour()) != 0 && p.minute&(1<<first.Minute()) != 0 {
		return first
	}
	day := time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)
	h, m := first.Hour(), first.Minute()
	for ; ; day = day.AddDate(0, 0, 1) {
		if p.matchesDay(day) {
			for hour := closest(p.hour, h); hour < 24; hour = closest(p.hour, hour+1) {
				if hour != h {
					m = 0
				}
				for minute := closest(p.minute, m); minute < 60; minute = closest(p.minute, minute+1) {
					wall := day.Add(time.Duration(hour*60+minute) * time.Minute)
					if t := cronTime(wall, at.Location()); t.After(at) {
						return t
					}
				}
			}
		}
		h, m = 0, 0
	}
}

func cronTime(wall time.Time, zone *time.Location) time.Time {
	t := LocalTime(wall, zone)
	if _, end := t.ZoneBounds(); !end.IsZero() {
		_, before := t.Zone()
		_, after := end.Zone()
		if before > after {
			later := t.Add(time.Duration(before-after) * time.Second)
			if !later.Before(end) {
				return later
			}
		}
	}
	return t
}
