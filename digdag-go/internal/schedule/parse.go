package schedule

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Parse preserves the server's stricter unused-key check. Java's local run
// also accepts explicit factory arguments which a project push rejects.
func Parse(obj *config.Object, zone *time.Location, server bool) (*Calendar, error) {
	return parse(obj, zone, server, true)
}

// Validate applies the same rules without printing user-supplied keys in
// the compatibility report.
func Validate(obj *config.Object, zone *time.Location, server bool) error {
	_, err := parse(obj, zone, server, false)
	return err
}

func parse(obj *config.Object, zone *time.Location, server, warn bool) (*Calendar, error) {
	c := &Calendar{zone: zone}
	var kind string
	var command any
	for _, f := range obj.Fields {
		switch f.Key {
		case "skip_on_overtime":
			switch fmt.Sprint(f.Value) {
			case "true":
				c.SkipOnOvertime = true
			case "false":
			default:
				return nil, errors.New("skip_on_overtime expects true or false")
			}
		case "skip_delayed_by":
			d, err := ParseDuration(f.Key, fmt.Sprint(f.Value))
			if err != nil {
				return nil, err
			}
			c.SkipDelayedBy = &d
		case "start", "end":
			date, err := time.Parse(time.DateOnly, fmt.Sprint(f.Value))
			if err != nil {
				return nil, fmt.Errorf("invalid %s date", f.Key)
			}
			if f.Key == "start" {
				c.start = LocalTime(date, zone)
			} else {
				c.end = LocalTime(date.AddDate(0, 0, 1), zone)
			}
		case "_type":
			kind, _ = f.Value.(string)
			command = obj.Get("_command")
			if command == nil {
				command = obj.Get("at")
			}
		default:
			// SchedulerManager prefers _type, otherwise the first shorthand.
			// It checks unused keys before the scheduler reads its options.
			if strings.HasSuffix(f.Key, ">") && kind == "" && !obj.Has("_type") {
				kind, command = strings.TrimSuffix(f.Key, ">"), f.Value
				continue
			}
			if server {
				return nil, unusedKey(f.Key, obj)
			}
			if warn {
				fmt.Fprintf(os.Stderr, "Parameter '%s' is not used at schedule.\n", f.Key)
			}
		}
	}
	if kind == "" || command == nil {
		return nil, errors.New("schedule requires a type>: value")
	}
	if !c.end.IsZero() && !c.start.Before(c.end) {
		return nil, errors.New("schedule end is earlier than start")
	}
	if obj.Has("delay") {
		d, err := strconv.ParseInt(fmt.Sprint(obj.Get("delay")), 10, 32)
		if err != nil || kind != "cron" && kind != "minutes_interval" && kind != "seconds_interval" {
			return nil, errors.New("invalid schedule delay")
		}
		c.delay = time.Duration(d) * time.Second
	}
	text := fmt.Sprint(command)
	var cron string
	switch kind {
	case "seconds_interval", "minutes_interval":
		n, err := strconv.ParseInt(text, 10, 32)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%s requires a positive interval", kind)
		}
		if kind == "seconds_interval" {
			if obj.Has("start") || obj.Has("end") {
				return nil, errors.New("seconds_interval does not support start or end")
			}
			c.seconds = n
			return c, nil
		}
		cron = fmt.Sprintf("*/%d * * * *", n)
	case "cron":
		cron = text
	case "hourly", "daily", "weekly", "monthly":
		cron = "0 0 * * *"
		if kind == "hourly" {
			cron = "0 * * * *"
		}
		if kind == "weekly" || kind == "monthly" {
			day, clock, ok := strings.Cut(text, ",")
			text = clock
			if kind == "weekly" {
				day, text = strings.TrimSpace(day), strings.TrimSpace(clock)
			}
			if !ok || day == "" || strings.ContainsAny(day, " \t\n|") {
				return nil, fmt.Errorf("%s requires day,hh:mm:ss", kind)
			}
			if kind == "weekly" {
				cron = "0 0 * * " + day
			} else {
				n, err := strconv.Atoi(day)
				if err != nil || n < 1 || n > 31 {
					return nil, errors.New("monthly requires a day from 1 to 31")
				}
				cron = "0 0 " + day + " * *"
			}
		}
		// The clock is an elapsed delay from the start of the period, not
		// a second wall-time match. A daily delay can span a DST change.
		parts := strings.Split(text, ":")
		if kind == "hourly" && len(parts) != 2 || kind != "hourly" && len(parts) != 3 {
			return nil, fmt.Errorf("invalid %s schedule time", kind)
		}
		var seconds int64
		for _, part := range parts {
			n, err := strconv.ParseInt(part, 10, 32)
			if err != nil || n < 0 || seconds*60+n > 1<<31-1 {
				return nil, fmt.Errorf("invalid %s schedule time", kind)
			}
			seconds = seconds*60 + n
		}
		c.delay = time.Duration(seconds) * time.Second
	default:
		return nil, fmt.Errorf("Unknown scheduler type: %s", kind)
	}
	for part := range strings.SplitSeq(cron, "|") {
		p, err := parsePattern(part)
		if err != nil {
			return nil, fmt.Errorf("%s schedule: %w", kind, err)
		}
		c.cron = append(c.cron, p)
	}
	return c, nil
}

// SchedulerManager suggests used keys within half the candidate's length.
// Keep a single edit-distance row; the known scheduler keys are ASCII.
func unusedKey(key string, obj *config.Object) error {
	keys := []string{"skip_on_overtime", "skip_delayed_by", "start", "end"}
	if obj.Has("_type") {
		keys = append(keys, "_type")
	} else {
		for _, f := range obj.Fields {
			if strings.HasSuffix(f.Key, ">") {
				// Only a known factory can supply a suggestion. Never run
				// quadratic work on two arbitrarily long unknown keys.
				switch f.Key {
				case "seconds_interval>", "minutes_interval>", "cron>", "hourly>", "daily>", "weekly>", "monthly>":
					keys = append(keys, f.Key)
				default:
					return fmt.Errorf("Unknown scheduler type: %s", strings.TrimSuffix(f.Key, ">"))
				}
				break
			}
		}
	}
	var suggestions []string
	for _, candidate := range keys {
		limit := len(candidate) / 2
		if len(key) > len(candidate)+limit || len(key)+limit < len(candidate) {
			continue
		}
		row := make([]int, len(candidate)+1)
		for i := range row {
			row[i] = i
		}
		for i := range len(key) {
			diagonal := row[0]
			row[0]++
			for j := range len(candidate) {
				cost := 0
				if key[i] != candidate[j] {
					cost = 1
				}
				diagonal, row[j+1] = row[j+1], min(diagonal+cost, row[j]+1, row[j+1]+1)
			}
		}
		if row[len(candidate)] <= limit {
			suggestions = append(suggestions, candidate)
		}
	}
	message := fmt.Sprintf("Parameter '%s' is not used at schedule.", key)
	if len(suggestions) != 0 {
		message += " > Did you mean '[" + strings.Join(suggestions, ", ") + "]'?"
	}
	return errors.New(message)
}

// Java's CASE_INSENSITIVE and \s are ASCII-only. Go's (?i)s also matches ſ.
var durationPattern = regexp.MustCompile(`^[\s\v]*(?:(\d+)[\s\v]*[dD])?[\s\v]*(?:(\d+)[\s\v]*[hH])?[\s\v]*(?:(\d+)[\s\v]*[mM])?[\s\v]*(?:(\d+)[\s\v]*[sS])?[\s\v]*$`)

// ParseDuration accepts Digdag's ordered whole days, hours, minutes and seconds.
func ParseDuration(key, text string) (time.Duration, error) {
	ms, err := ParseDurationMillis(key, text)
	if err != nil {
		return 0, err
	}
	if ms > (1<<63-1)/int64(time.Millisecond) {
		return 0, invalidDuration(key)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

func invalidDuration(key string) error {
	return fmt.Errorf("%s requires a duration such as 1h 30m", key)
}

// ParseDurationMillis keeps Java's millisecond range for polling deadlines
// that are compared with elapsed time, never scheduled as one Go timer.
func ParseDurationMillis(key, text string) (int64, error) {
	parts := durationPattern.FindStringSubmatch(text)
	if parts == nil || strings.TrimSpace(text) == "" {
		return 0, invalidDuration(key)
	}
	var ms int64
	for i, unit := range [...]int64{86400000, 3600000, 60000, 1000} {
		if parts[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(parts[i+1], 10, 64)
		if err != nil || n > (1<<63-1-ms)/unit {
			return 0, invalidDuration(key)
		}
		ms += n * unit
	}
	return ms, nil
}
