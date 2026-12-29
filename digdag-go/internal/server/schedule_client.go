package server

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const instantFormat = "2006-01-02 15:04:05 -0700"

func parseInstant(text, option string) (time.Time, error) {
	if n, err := strconv.ParseInt(text, 10, 64); err == nil && n >= -62135596800 && n <= 253402300799 {
		return time.Unix(n, 0).UTC(), nil
	}
	// Validate the original offset before UTC conversion loses it.
	if prefix, ok := strings.CutSuffix(text, " -0000"); ok {
		text = prefix + " +0000"
	}
	t, err := time.Parse(instantFormat, text)
	_, offset := t.Zone()
	if err != nil || offset < -18*3600 || offset > 18*3600 || t.Format(instantFormat) != text {
		return time.Time{}, fmt.Errorf(`%s expects "yyyy-MM-dd HH:mm:ss Z" or a Unix timestamp`, option)
	}
	return t.UTC(), nil
}

func (o Command) validateSchedule(action string, args []string) error {
	if len(args) == 1 && (action == "backfill" || action == "reschedule") {
		if n, err := strconv.ParseUint(args[0], 10, 32); err != nil || n == 0 {
			return errors.New("expected a positive schedule ID or PROJECT WORKFLOW")
		}
	}
	if action == "reschedule" && (o.Count == "") == (o.SkipTo == "") {
		return errors.New("choose one of --skip and --skip-to")
	}
	if action == "backfill" {
		if o.From == "" {
			return errors.New("--from option is required")
		}
		if o.From == "now" || o.From == "hourly" || o.From == "daily" {
			return errors.New("--from expects a local date or date and time")
		}
	}
	if o.Count != "" {
		n, err := strconv.ParseUint(o.Count, 10, 31)
		if err != nil || action == "reschedule" && n == 0 {
			return errors.New("invalid schedule count")
		}
	}
	return nil
}

// Java's client uses a numeric argument as a schedule ID. A lone project
// name is a bulk operation only for enable and disable.
func (o Command) schedules(c client, action string, args []string) error {
	path := "schedules"
	q := url.Values{}
	if len(args) == 1 {
		if n, err := strconv.ParseUint(args[0], 10, 32); err == nil {
			var row scheduleInfo
			if err := c.get("schedules/"+strconv.FormatUint(n, 10), &row); err != nil {
				return err
			}
			return o.changeSchedule(c, action, row)
		}
	}
	if len(args) > 0 {
		p, err := c.project(args[0])
		if err != nil {
			return err
		}
		path = "projects/" + string(p.ID) + "/schedules"
		if len(args) == 2 {
			q.Set("workflow", args[1])
		}
	} else {
		fmt.Println("Schedules:")
	}
	count := 0
	for {
		var page scheduleList
		if err := c.get(path+"?"+q.Encode(), &page); err != nil {
			return err
		}
		if len(args) == 2 {
			if len(page.Schedules) != 1 || page.Schedules[0].Workflow.Name != args[1] {
				return fmt.Errorf("schedule not found: %s %s", args[0], args[1])
			}
			return o.changeSchedule(c, action, page.Schedules[0])
		}
		for _, row := range page.Schedules {
			if action == "schedules" {
				if err := printSchedule(row, true); err != nil {
					return err
				}
			} else if err := o.changeSchedule(c, action, row); err != nil {
				return err
			}
			count++
		}
		if len(page.Schedules) < 100 {
			break
		}
		last := string(page.Schedules[len(page.Schedules)-1].ID)
		if last == q.Get("last_id") {
			return errors.New("schedule page did not advance")
		}
		q.Set("last_id", last)
	}
	if action == "schedules" {
		fmt.Printf("%d entries.\n", count)
	}
	return nil
}

func (o Command) changeSchedule(c client, action string, row scheduleInfo) error {
	if row.ID == "" || row.Workflow.ID == "" {
		return errors.New("invalid schedule response")
	}
	path := "schedules/" + string(row.ID) + "/"
	var updated scheduleSummary
	if action == "enable" || action == "disable" {
		if err := c.post(path+action, struct{}{}, &updated); err != nil {
			return err
		}
		if updated.ID != row.ID {
			return errors.New("schedule update outcome unknown; check schedules")
		}
		label := "Enabled"
		if action == "disable" {
			label = "Disabled"
		}
		fmt.Printf("%s schedule id: %s\n", label, row.ID)
		return nil
	}
	var count *int
	if o.Count != "" {
		n, _ := strconv.Atoi(o.Count)
		count = &n
	}
	if action == "backfill" {
		at, err := c.sessionTime(row.Workflow.ID, o.From)
		if err != nil {
			return err
		}
		if o.Name == "" {
			o.Name = uuid()
		}
		var result backfillResult
		if err := c.post(path+"backfill", backfillRequest{apiInstant{&at}, &o.Name, count, &o.DryRun}, &result); err != nil {
			return err
		}
		if result.ID != row.ID || result.Attempts == nil {
			return errors.New("backfill outcome unknown; check session history")
		}
		fmt.Println("Session attempts:")
		for _, a := range result.Attempts {
			t, err := time.Parse(time.RFC3339, a.SessionTime)
			if err != nil || a.ID == "" || a.RetryName == nil {
				return errors.New("backfill outcome unknown; check session history")
			}
			params, err := a.Params.MarshalJSON()
			if err != nil {
				return err
			}
			fmt.Printf("  id: %s\n  uuid: %s\n  project: %s\n  workflow: %s\n  session time: %s\n  retry attempt name: %s\n  params: %s\n  created at: %s\n\n", a.ID, a.SessionUUID, a.Project.Name, a.Workflow.Name, t.Format(instantFormat), *a.RetryName, params, a.CreatedAt.Local().Format(instantFormat))
		}
		if o.DryRun || len(result.Attempts) == 0 {
			fmt.Fprintln(os.Stderr, "No session attempts started.")
		} else {
			fmt.Fprintln(os.Stderr, "Backfill session attempts started.")
		}
		return nil
	}
	req := skipRequest{Count: count, DryRun: &o.DryRun}
	at := time.Now().UTC()
	if o.SkipTo == "" {
		req.FromTime = apiInstant{&at}
	} else {
		if o.SkipTo != "now" {
			var err error
			at, err = parseInstant(o.SkipTo, "--skip-to")
			if err != nil {
				return err
			}
		}
		text := at.Format(time.RFC3339Nano)
		req.NextTime = &text
	}
	if o.RunAt != "" {
		runAt, err := parseInstant(o.RunAt, "--run-at")
		if err != nil {
			return err
		}
		if runAt.IsZero() {
			return errors.New("--run-at cannot be the zero time")
		}
		req.NextRunTime = apiInstant{&runAt}
	}
	if err := c.post(path+"skip", req, &updated); err != nil {
		return err
	}
	if updated.ID != row.ID {
		return errors.New("schedule update outcome unknown; check schedules")
	}
	if o.DryRun {
		fmt.Fprintln(os.Stderr, "Schedule is not updated.")
	}
	return printSchedule(updated.scheduleInfo, false)
}

func printSchedule(row scheduleInfo, showProject bool) error {
	t, err := time.Parse(time.RFC3339, row.NextScheduleTime)
	if err != nil || row.NextRunTime.IsZero() {
		return errors.New("invalid schedule time response")
	}
	disabled := ""
	if row.DisabledAt != nil {
		disabled = row.DisabledAt.Local().Format(instantFormat)
	}
	fmt.Printf("  id: %s\n", row.ID)
	if showProject {
		fmt.Printf("  project: %s\n", row.Project.Name)
	}
	fmt.Printf("  workflow: %s\n  disabled at: %s\n  next session time: %s\n  next scheduled to run at: %s\n\n", row.Workflow.Name, disabled, t.Format(instantFormat), row.NextRunTime.Local().Format(instantFormat))
	return nil
}
