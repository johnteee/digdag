package schedule

import (
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func calendar(t *testing.T, zone string, fields ...string) *Calendar {
	t.Helper()
	z, err := Location(zone)
	if err != nil {
		t.Fatal(err)
	}
	obj := &config.Object{}
	for i := 0; i < len(fields); i += 2 {
		obj.Set(fields[i], fields[i+1])
	}
	c, err := Parse(obj, z, true)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func instant(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestFirstRunAndLogicalPeriod(t *testing.T) {
	for _, tc := range []struct{ zone, kind, command, from, session, run string }{
		{"UTC", "daily>", "10:00:00", "2291-02-06T10:00:00Z", "2291-02-06T00:00:00Z", "2291-02-06T10:00:00Z"},
		{"UTC", "daily>", "10:00:00", "2291-02-06T10:00:00.000000001Z", "2291-02-07T00:00:00Z", "2291-02-07T10:00:00Z"},
		{"+09:00", "hourly>", "09:00", "2291-02-06T00:01:00Z", "2291-02-06T09:00:00+09:00", "2291-02-06T00:09:00Z"},
		{"Asia/Taipei", "weekly>", "Sun,09:10:11", "2030-03-10T08:00:00Z", "2030-03-17T00:00:00+08:00", "2030-03-17T01:10:11Z"},
		{"UTC", "weekly>", "7,05:00:00", "2291-02-06T10:00:00Z", "2291-02-08T00:00:00Z", "2291-02-08T05:00:00Z"},
		{"UTC", "monthly>", "31,12:00:00", "2030-02-01T09:00:00Z", "2030-03-31T00:00:00Z", "2030-03-31T12:00:00Z"},
		{"UTC", "cron>", "0 0 1 * mon", "2030-03-10T08:00:00Z", "2030-04-01T00:00:00Z", "2030-04-01T00:00:00Z"},
		{"UTC", "cron>", "0 0 L feb * | 10,20-29/2 3 * mar fri-mon", "2024-02-01T00:00:00Z", "2024-02-29T00:00:00Z", "2024-02-29T00:00:00Z"},
		{"Asia/Kathmandu", "minutes_interval>", "17", "2030-03-10T08:00:00Z", "2030-03-10T13:51:00+05:45", "2030-03-10T08:06:00Z"},
		{"UTC", "seconds_interval>", "7", "2030-03-10T08:00:00Z", "2030-03-10T08:00:01Z", "2030-03-10T08:00:01Z"},
	} {
		c := calendar(t, tc.zone, tc.kind, tc.command)
		got := c.First(instant(t, tc.from))
		if got.Time.Format(time.RFC3339) != tc.session || got.Run.Format(time.RFC3339) != tc.run {
			t.Errorf("%+v: got %+v", tc, got)
		}
	}
}

func TestScheduleTransitions(t *testing.T) {
	const la = "America/Los_Angeles"
	for _, tc := range []struct{ zone, kind, command, after, session, run string }{
		{la, "daily>", "10:00:00", "2030-03-09T08:00:00Z", "2030-03-10T00:00:00-08:00", "2030-03-10T11:00:00-07:00"},
		{la, "daily>", "10:00:00", "2030-11-02T07:00:00Z", "2030-11-03T00:00:00-07:00", "2030-11-03T09:00:00-08:00"},
		{la, "hourly>", "09:00", "2030-03-10T09:00:00Z", "2030-03-10T03:00:00-07:00", "2030-03-10T03:09:00-07:00"},
		{la, "cron>", "30 2 * * *", "2030-03-10T08:00:00Z", "2030-03-10T03:30:00-07:00", "2030-03-10T03:30:00-07:00"},
		{la, "cron>", "30 1 * * *", "2030-11-03T07:00:00Z", "2030-11-03T01:30:00-08:00", "2030-11-03T01:30:00-08:00"},
		{la, "cron>", "30 1 * * *", "2030-11-03T08:29:59Z", "2030-11-03T01:30:00-07:00", "2030-11-03T01:30:00-07:00"},
		{"Australia/Lord_Howe", "cron>", "15 2 * * *", "2016-10-01T14:00:00Z", "2016-10-02T02:45:00+11:00", "2016-10-02T02:45:00+11:00"},
		{"Australia/Lord_Howe", "cron>", "45 1 * * *", "2016-04-02T14:00:00Z", "2016-04-03T01:45:00+10:30", "2016-04-03T01:45:00+10:30"},
		{"America/Havana", "daily>", "00:00:00", "2016-11-05T04:00:00Z", "2016-11-06T00:00:00-05:00", "2016-11-06T00:00:00-05:00"},
		{"Pacific/Apia", "daily>", "00:00:00", "2011-12-29T10:00:00Z", "2011-12-31T00:00:00+14:00", "2011-12-31T00:00:00+14:00"},
	} {
		c := calendar(t, tc.zone, tc.kind, tc.command)
		got := c.Next(instant(t, tc.after))
		if got.Time.Format(time.RFC3339) != tc.session || got.Run.In(c.zone).Format(time.RFC3339) != tc.run {
			t.Errorf("%+v: got %+v", tc, got)
		}
	}
	hourly := calendar(t, la, "hourly>", "09:00")
	if prev := hourly.Previous(instant(t, "2030-11-03T10:00:00Z")); prev.Format(time.RFC3339) != "2030-11-03T01:00:00-07:00" {
		t.Fatalf("previous in fold: %s", prev)
	}
}

func TestBoundedDatesAndIntervals(t *testing.T) {
	c := calendar(t, "Asia/Taipei", "daily>", "16:00:00", "start", "2030-03-10", "end", "2030-03-10")
	first := c.First(instant(t, "2030-01-01T00:00:00Z"))
	if first.Run.Format(time.RFC3339) != "2030-03-10T08:00:00Z" || c.Previous(first.Time).Day() != 9 {
		t.Fatalf("wrong first session: %+v", first)
	}
	if end := c.Next(first.Time); end.Run.Format(time.RFC3339) != "9999-01-01T00:00:00Z" || !end.Time.Equal(end.Run) {
		t.Fatalf("wrong end: %+v", end)
	}
	c = calendar(t, "UTC", "seconds_interval>", "10")
	at := instant(t, "2030-01-01T00:00:00Z")
	if !c.First(at).Time.Equal(at) || !c.Next(at).Time.Equal(at.Add(10*time.Second)) || !c.Previous(at).Equal(at.Add(-10*time.Second)) {
		t.Fatal("wrong interval boundary")
	}
}

func TestNominalNeighborsAreNotExecutionHistory(t *testing.T) {
	c := calendar(t, "UTC", "cron>", "0 9 * * 1-5")
	params := &config.Object{}
	c.SetParams(params, instant(t, "2030-04-01T09:00:00Z"), instant(t, "2030-03-29T09:00:00Z"))
	// Java estimates back two future intervals: this Monday's nominal
	// predecessor is Saturday, even when Friday was the last actual run.
	if params.Get("last_session_time") != "2030-03-30T09:00:00+00:00" || params.Get("last_executed_session_time") != "2030-03-29T09:00:00+00:00" || params.Get("next_session_time") != "2030-04-02T09:00:00+00:00" {
		t.Fatal(params)
	}
}

func TestInvalidScheduleRejected(t *testing.T) {
	for _, fields := range [][]string{
		{}, {"hourly>", "10:11:12"}, {"daily>", "10:00:00", "monthly>", "1,10:00:00"}, {"weekly>", "-1,00:00:00"}, {"monthly>", "32,00:00:00"},
		{"cron>", "0 0 31 feb *"}, {"cron>", "*/0 * * * *"}, {"cron>", "0 0 0 * *"}, {"cron>", "* * * * *", "delay", "15"},
		{"seconds_interval>", "0"}, {"minutes_interval>", "-1"}, {"daily>", "00:00:00", "start", "2025-02-29"},
		{"daily>", "00:00:00", "start", "2024-03-02", "end", "2024-03-01"}, {"daily>", "00:00:00", "skip_delayed_by", "-1s"},
		{"daily>", "00:00:00", "skip_on_over_time", "true"}, {"unknown>", "1"},
	} {
		obj := &config.Object{}
		for i := 0; i < len(fields); i += 2 {
			obj.Set(fields[i], fields[i+1])
		}
		if _, err := Parse(obj, time.UTC, true); err == nil {
			t.Errorf("accepted %v", fields)
		}
	}
}
