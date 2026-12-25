package workflow

import (
	"math"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestRetryIntervalLimits(t *testing.T) {
	cfg := &config.Object{}
	cfg.Set("limit", int64(60))
	cfg.Set("interval", "2")
	cfg.Set("max_interval", int64(5))
	cfg.Set("interval_type", "EXPONENTIAL")
	policy, err := ParseRetry(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for count, seconds := range map[int]int{0: 2, 1: 4, 2: 5, 59: 5} {
		if got := policy.Delay(count); got != time.Duration(seconds)*time.Second {
			t.Fatalf("retry %d: %v, want %ds", count+1, got, seconds)
		}
	}
	uncapped, err := ParseRetry(cfg.Without("max_interval"))
	if err != nil || uncapped.Delay(59) != math.MaxInt32*time.Second {
		t.Fatalf("overflowed interval: %v (%v)", uncapped.Delay(59), err)
	}
	cfg.Set("interval_type", "constant")
	cfg.Set("max_interval", int64(1))
	constant, err := ParseRetry(cfg)
	if err != nil || constant.Delay(3) != 2*time.Second {
		t.Fatalf("constant interval: %v (%v)", constant.Delay(3), err)
	}
}
