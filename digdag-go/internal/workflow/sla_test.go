package workflow

import (
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestSLADeadline(t *testing.T) {
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ option, value, start, want string }{
		{"time", "02:30", "2024-03-10T09:00:00Z", "2024-03-10T10:30:00Z"},            // missing hour
		{"time", "01:30", "2024-11-03T07:00:00Z", "2024-11-03T09:30:00Z"},            // repeated hour
		{"time", "12:34:56", "2024-03-09T23:00:00.123Z", "2024-03-10T20:34:56.123Z"}, // +24 hours, not tomorrow's wall clock
		{"time", "12:00", "2024-03-09T20:00:00Z", "2024-03-09T20:00:00Z"},
		{"duration", "25:01:02", "2024-03-09T20:00:00Z", "2024-03-10T21:01:02Z"},
	} {
		start, err := time.Parse(time.RFC3339Nano, tc.start)
		if err != nil {
			t.Fatal(err)
		}
		spec := &config.Object{}
		spec.Set(tc.option, tc.value)
		sla, err := (&Task{FullName: "+job"}).compileSLA(spec)
		if err != nil {
			t.Fatal(err)
		}
		if got := sla.Deadline(start.In(zone)); got.Format(time.RFC3339Nano) != tc.want {
			t.Errorf("%+v: deadline %v", tc, got)
		}
	}
}
