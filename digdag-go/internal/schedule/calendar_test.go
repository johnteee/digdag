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

// ZoneId.of, with the ID and offset observed from Java. Etc/GMT+8 is a region.
func TestLocation(t *testing.T) {
	for _, tc := range []struct{ name, id, offset string }{
		{"UTC", "UTC", "+0000"}, {"UT", "UT", "+0000"}, {"GMT", "GMT", "+0000"}, {"GMT0", "GMT0", "+0000"}, {"GMT+0", "GMT", "+0000"},
		{"UTC-00:00", "UTC", "+0000"}, {"Z", "Z", "+0000"}, {"+00:00", "Z", "+0000"}, {"-0", "Z", "+0000"},
		{"GMT+8", "GMT+08:00", "+0800"}, {"GMT+08", "GMT+08:00", "+0800"}, {"GMT+0800", "GMT+08:00", "+0800"}, {"UTC+8", "UTC+08:00", "+0800"},
		{"UT-5", "UT-05:00", "-0500"}, {"GMT-03:30", "GMT-03:30", "-0330"}, {"GMT+18", "GMT+18:00", "+1800"}, {"+8", "+08:00", "+0800"},
		{"-0930", "-09:30", "-0930"}, {"Etc/GMT+8", "Etc/GMT+8", "-0800"}, {"Asia/Tokyo", "Asia/Tokyo", "+0900"},
		{"Asia/Taipei", "Asia/Taipei", "+0800"}, {"Japan", "Japan", "+0900"}, {"CET", "CET", "+0100"},
		{"US/Pacific", "US/Pacific", "-0800"}, {"Europe/Kyiv", "Europe/Kyiv", "+0200"},
		{"SystemV/AST4", "SystemV/AST4", "-0400"}, {"SystemV/AST4ADT", "SystemV/AST4ADT", "-0400"},
		{"SystemV/CST6", "SystemV/CST6", "-0600"}, {"SystemV/CST6CDT", "SystemV/CST6CDT", "-0600"},
		{"SystemV/EST5", "SystemV/EST5", "-0500"}, {"SystemV/EST5EDT", "SystemV/EST5EDT", "-0500"},
		{"SystemV/HST10", "SystemV/HST10", "-1000"}, {"SystemV/MST7", "SystemV/MST7", "-0700"},
		{"SystemV/MST7MDT", "SystemV/MST7MDT", "-0700"}, {"SystemV/PST8", "SystemV/PST8", "-0800"},
		{"SystemV/PST8PDT", "SystemV/PST8PDT", "-0800"}, {"SystemV/YST9", "SystemV/YST9", "-0900"},
		{"SystemV/YST9YDT", "SystemV/YST9YDT", "-0900"},
		{"EST5EDT", "EST5EDT", "-0500"}, {"CST6CDT", "CST6CDT", "-0600"},
		{"MST7MDT", "MST7MDT", "-0700"}, {"PST8PDT", "PST8PDT", "-0800"},
	} {
		z, err := Location(tc.name)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got := time.Unix(1451606400, 0).In(z).Format("-0700"); z.String() != tc.id || got != tc.offset {
			t.Errorf("%s: got %s %s, want %s %s", tc.name, z, got, tc.id, tc.offset)
		}
		// A stored name and the evaluator process read the ID back.
		if again, err := Location(z.String()); err != nil || again.String() != tc.id {
			t.Errorf("%s: %s is not stable: %v %v", tc.name, z, again, err)
		}
	}
	for _, name := range []string{"", "Local", "GMT+19", "GMT+18:01", "+18:00:01", "+080030", "GMT-3:30", "+330", "GMT+", "GMT8", "gmt+8", "z", "+08:60", "GMT+8 ", "No/Where",
		"EST", "MST", "HST", "ROC", "Factory", "posixrules", "asia/tokyo", "utc", "est", "JST",
		"systemv/est5edt", "SystemV/est5edt", "SystemV/GMT", "SystemV/EST", "AST4ADT", "YST9YDT"} {
		if z, err := Location(name); err == nil {
			t.Errorf("accepted %q as %s", name, z)
		}
	}
	if z, _ := Location("UTC+0"); z != time.UTC {
		t.Error("UTC+0 is not UTC") // evaluated without another process
	}
}

// Older Go binaries accepted host names such as EST. Restore those IDs with
// the host rules they already used; do not remap EST to America/New_York.
// Case-sensitive hosts omit lowercase files such as asia/tokyo; restoration
// then fails with the host instead of inventing another zone.
func TestStoredLocationKeepsPreviousHostZones(t *testing.T) {
	july := time.Date(2016, 7, 1, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{"EST", "MST", "HST", "ROC", "Factory", "posixrules", "asia/tokyo", "utc", "est"} {
		if _, err := Location(name); err == nil {
			t.Errorf("new input accepted %q", name)
		}
		host, err := time.LoadLocation(name)
		got, storedErr := StoredLocation(name)
		if err != nil {
			if storedErr == nil {
				t.Errorf("stored %q succeeded as %s without a host zone", name, got)
			}
			continue
		}
		if storedErr != nil {
			t.Errorf("stored %q: %v", name, storedErr)
			continue
		}
		if got.String() != host.String() {
			t.Errorf("stored %q remapped to %s, want %s", name, got, host)
		}
		_, goff := july.In(got).Zone()
		_, hoff := july.In(host).Zone()
		if goff != hoff {
			t.Errorf("stored %q offset %d, host %d", name, goff, hoff)
		}
	}
	if z, err := StoredLocation("UTC"); err != nil || z != time.UTC {
		t.Errorf("stored UTC: %v %v", z, err)
	}
	if z, err := StoredLocation("Asia/Tokyo"); err != nil || z.String() != "Asia/Tokyo" {
		t.Errorf("stored Asia/Tokyo: %v %v", z, err)
	}
	ny, err := Location("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	est, err := StoredLocation("EST")
	if err != nil {
		t.Fatal(err)
	}
	_, estOff := july.In(est).Zone()
	_, nyOff := july.In(ny).Zone()
	if estOff == nyOff {
		t.Fatal("stored EST was remapped to America/New_York")
	}
	for _, name := range []string{"", "Local", "No/Where"} {
		if z, err := StoredLocation(name); err == nil {
			t.Errorf("stored accepted %q as %s", name, z)
		}
	}
}

// Java SystemV DST is the old US rule: last Sunday of April and October,
// except 1974 and 1975. EST5EDT is a different Java ID with federal US rules.
func TestSystemVAndUSAliasOffsets(t *testing.T) {
	for _, tc := range []struct{ zone, at, offset string }{
		{"SystemV/EST5EDT", "1899-07-01T00:00:00Z", "-0500"},
		{"SystemV/EST5EDT", "1918-04-28T07:00:00Z", "-0400"},
		{"SystemV/EST5EDT", "2016-03-13T07:00:00Z", "-0500"},
		{"SystemV/EST5EDT", "2016-04-24T07:00:00Z", "-0400"},
		{"SystemV/EST5EDT", "1974-01-06T07:00:00Z", "-0400"},
		{"SystemV/EST5EDT", "1974-11-24T06:00:00Z", "-0500"},
		{"SystemV/EST5EDT", "1975-02-23T07:00:00Z", "-0400"},
		{"SystemV/EST5EDT", "1987-04-05T07:00:00Z", "-0500"},
		{"SystemV/EST5EDT", "2007-03-11T07:00:00Z", "-0500"},
		{"SystemV/EST5EDT", "2100-07-01T00:00:00Z", "-0400"},
		{"SystemV/EST5", "2016-07-01T00:00:00Z", "-0500"},
		{"SystemV/PST8PDT", "2016-04-24T10:00:00Z", "-0700"},
		{"EST5EDT", "1920-07-01T16:00:00Z", "-0500"},
		{"EST5EDT", "1943-07-01T16:00:00Z", "-0400"},
		{"EST5EDT", "2016-03-13T07:00:00Z", "-0400"},
		{"EST5EDT", "1974-01-06T07:00:00Z", "-0400"},
		{"PST8PDT", "1920-07-01T19:00:00Z", "-0800"},
		{"PST8PDT", "2016-03-13T10:00:00Z", "-0700"},
	} {
		z, err := Location(tc.zone)
		if err != nil {
			t.Errorf("%s: %v", tc.zone, err)
			continue
		}
		if got := instant(t, tc.at).In(z).Format("-0700"); got != tc.offset {
			t.Errorf("%s at %s: got %s, want %s", tc.zone, tc.at, got, tc.offset)
		}
	}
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
