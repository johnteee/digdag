package workflow

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Limit counts additional executions, not the initial one. Group decisions
// use literal config; an operator may also evaluate expressions at dispatch.
type Retry struct {
	Limit             int
	interval, ceiling int64
	exponential       bool
}

func (r Retry) Delay(count int) time.Duration {
	seconds := r.interval
	if r.exponential && seconds != 0 {
		if count >= 31 || seconds > r.ceiling>>count {
			seconds = r.ceiling
		} else {
			seconds <<= count
		}
	}
	return time.Duration(seconds) * time.Second
}

// Only an operator invocation can fill a missing limit from an ancestor.
// That inherited policy must not also retry a failed check or generated tree.
func (t *Task) retryPolicy(value any) error {
	if policy, ok := value.(*config.Object); ok && !policy.Has("limit") && t.Local != nil {
		for p := t.parent; p != nil; p = p.parent {
			if p.Export == nil || !p.Export.Has("_retry") {
				continue
			}
			if base, ok := p.Export.Get("_retry").(*config.Object); ok {
				_, err := parseRetry(config.Merge(base, policy), true)
				return err
			}
			break
		}
	}
	var err error
	t.Retry, err = parseRetry(value, true)
	return err
}

func ParseRetry(value any) (Retry, error) {
	return parseRetry(value, false)
}

func parseRetry(value any, templates bool) (Retry, error) {
	var policy Retry
	policy.ceiling = math.MaxInt32
	dynamic := false
	number := func(key string, value any) (int64, error) {
		if s, ok := value.(string); templates && ok && strings.Contains(s, "${") {
			dynamic = true
			return 0, nil
		}
		n, err := integer(value, 32)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("_retry %s must be a nonnegative integer", key)
		}
		return n, nil
	}
	if obj, ok := value.(*config.Object); ok {
		value = obj.Get("limit")
		for _, f := range obj.Fields {
			var err error
			switch f.Key {
			case "limit":
			case "interval":
				policy.interval, err = number(f.Key, f.Value)
			case "max_interval":
				policy.ceiling, err = number(f.Key, f.Value)
			case "interval_type":
				s, _ := f.Value.(string)
				switch {
				case strings.EqualFold(s, "exponential"):
					policy.exponential = true
				case templates && strings.Contains(s, "${"):
					dynamic = true
				case !strings.EqualFold(s, "constant"):
					err = errors.New("_retry interval_type must be constant or exponential")
				}
			default:
				return Retry{}, fmt.Errorf("unsupported _retry option %q", f.Key)
			}
			if err != nil {
				return Retry{}, err
			}
		}
	}
	limit, err := number("limit", value)
	if !dynamic {
		policy.Limit = int(limit)
	}
	return policy, err
}
