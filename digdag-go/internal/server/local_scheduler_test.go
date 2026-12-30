package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

// Like the CLI, this test binary is also the evaluator for non-UTC tasks.
// Running the tests again in a worker would recursively spawn more workers.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "__evaluate" {
		if err := run.EvaluateWorker(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// Many Linux accounts use 002, but logs reject a group-writable TempDir.
	syscall.Umask(0022)
	os.Exit(m.Run())
}

func localFile(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOrderedTaskRevisionReplay(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	settings.Scheduler = &config.Scheduler{Dir: dir}
	localFile(t, dir, "job.dig", "+step: [{sh>: echo old >> trace}, {sh>: echo chosen >> trace}]\n")
	withStore(t, settings, func(f fixture) {
		localFile(t, dir, "job.dig", "+step: {sh>: echo newer >> trace}\n")
		if err := f.s.reloadProject(); err != nil {
			t.Fatal(err)
		}
	})
	withStore(t, settings, func(f fixture) {
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
		checkEffects(t, filepath.Join(dir, "trace"), "chosen\n")
	})
}

func TestLocalSchedulerReloadAndRevisionScope(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG", "")
	dir, private := t.TempDir(), t.TempDir()
	inputs := config.Inputs{
		ConfigPath: localFile(t, private, "config", "params.prop=system\nparams.obj.base=base\n"),
		ParamsFile: localFile(t, private, "vars.yml", "obj: {nested: {x: file}}\n"),
		Params:     []string{"prop=cli,obj.nested.x=cli,obj.nested.y=added,obj.extra=extra"},
	}
	settings, err := inputs.Load("scheduler")
	if err != nil {
		t.Fatal(err)
	}
	settings.Scheduler.Dir = dir
	settings.DatabaseDir = t.TempDir()
	localFile(t, dir, "job.dig", "timezone: Asia/Taipei\nschedule: {daily>: '10:00:00'}\n!include : ops.yml\n")
	localFile(t, dir, ".digdagignore", "ignored.dig\n")
	localFile(t, dir, "ignored.dig", "invalid: [")
	localFile(t, dir, "live", "A\n")
	const record = `+record:
  sh>: test -f "${_project_path}/live" && echo one ${prop} ${obj.base} ${obj.nested.x} ${obj.nested.y} ${obj.extra} >> trace
`
	const read = "+read: {sh>: cat live >> trace}\n"
	localFile(t, dir, "ops.yml", record+read)
	trace := filepath.Join(dir, "trace")
	var first attemptInfo
	withStore(t, settings, func(f fixture) {
		p := decode[projectInfo](t, f.request("projects/1", nil), 200)
		if p.Name != "default" || p.Revision != "1" || p.ArchiveType != "none" || p.ArchiveMD5 != nil {
			t.Fatalf("not a local revision: %+v", p)
		}
		decode[apiError](t, f.request("projects/1/archive", nil), 404)
		archive, err := pack(dir)
		if err != nil {
			t.Fatal(err)
		}
		if w := f.request("projects?project=default&revision=next", archive); w.Code != 405 {
			t.Fatalf("unexpected scheduler upload status: %d", w.Code)
		}
		row := f.schedule(t)
		f.s.tick(row.NextRunTime)
		f.s.workers.Wait()
		runs := f.attempts(t)
		if len(runs) != 1 || !runs[0].Success || runs[0].SessionTime != row.NextScheduleTime || !strings.HasSuffix(row.NextScheduleTime, "T00:00:00+08:00") {
			t.Fatalf("wrong timer admission: %+v, %+v", runs, row)
		}
		first = runs[0]
		checkEffects(t, trace, "one system base file added extra\nA\n")
		decode[scheduleSummary](t, f.post("1/disable", `{}`), 200)
		decode[scheduleSummary](t, f.post("1/skip", `{"nextTime":"2280-01-01T00:00:00Z","dryRun":false}`), 200)
		localFile(t, dir, "live", "B\n")
		localFile(t, dir, "ops.yml", "# reordered\n"+read+record)
		if err := f.s.reloadProject(); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, invalid := range []string{"bad: [", "!include : pipe\n", "+bad: {unknown>: x}\n", "+bad: &x {<<: *x}\n"} {
			localFile(t, dir, "ops.yml", invalid)
			if err := f.s.reloadProject(); err == nil {
				t.Fatal("accepted invalid reload")
			}
		}
		if after := f.schedule(t); after.Workflow != row.Workflow || after.DisabledAt == nil || after.NextRunTime.Year() != 2280 {
			t.Fatalf("no-op or failed reload moved timer: %+v", after)
		}
		localFile(t, dir, "ops.yml", read+strings.Replace(record, "echo one", "echo two", 1))
		if err := f.s.reloadProject(); err != nil {
			t.Fatal(err)
		}
		after := f.schedule(t)
		if after.Workflow.ID == row.Workflow.ID || after.DisabledAt == nil || !after.NextRunTime.Equal(row.NextRunTime.Add(24*time.Hour)) {
			t.Fatalf("lost disabled timer or logical anchor: %+v", after)
		}
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":%q,"params":{"prop":"request"},"retryAttemptName":"new"}`, after.Workflow.ID, first.SessionTime)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, true)
		if a.SessionUUID != first.SessionUUID || a.Index != 2 {
			t.Fatal("revision split the session")
		}
		checkEffects(t, trace, "one system base file added extra\nA\nB\ntwo request base file added extra\n")
	})
	// New revision defaults must not change a retry's pinned defaults. The
	// old commands nevertheless read today's helper file, not a snapshot.
	localFile(t, private, "vars.yml", "obj: {nested: {x: changed}}\n")
	updated, err := inputs.Load("scheduler")
	if err != nil {
		t.Fatal(err)
	}
	updated.DatabaseDir, updated.Scheduler.Dir = settings.DatabaseDir, dir
	withStore(t, updated, func(f fixture) {
		if p := decode[projectInfo](t, f.request("projects/1", nil), 200); p.Revision != "3" || f.schedule(t).DisabledAt == nil {
			t.Fatalf("unexpected restart revision: %+v", p)
		}
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":%q,"params":{},"retryAttemptName":"old"}`, first.Workflow.ID, first.SessionTime)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, true)
		if a.SessionUUID != first.SessionUUID || a.Index != 3 {
			t.Fatal("restart split the session")
		}
		checkEffects(t, trace, "one system base file added extra\nA\nB\ntwo request base file added extra\none system base file added extra\nB\n")
	})
}

func TestLocalSchedulerColdStartRejectsBadLiveFiles(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	settings.Scheduler = &config.Scheduler{Dir: dir, Defaults: &config.Object{}}
	localFile(t, dir, "job.dig", "!include : ops.yml\n")
	localFile(t, dir, "ops.yml", "+show: {echo>: hi}\n")
	withStore(t, settings, func(f fixture) {
		if p := decode[projectInfo](t, f.request("projects/1", nil), 200); p.Revision != "1" {
			t.Fatalf("initial revision: %+v", p)
		}
	})
	localFile(t, dir, "job.dig", "bad: [\n")
	refuseStore(t, settings, "did not find expected node content")
	localFile(t, dir, "job.dig", "!include : ops.yml\n")
	if err := os.Remove(filepath.Join(dir, "ops.yml")); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, settings, "no such file or directory")
	localFile(t, dir, "ops.yml", "+show: {echo>: changed}\n")
	withStore(t, settings, func(f fixture) {
		if p := decode[projectInfo](t, f.request("projects/1", nil), 200); p.Revision != "2" {
			t.Fatalf("changed valid files did not publish: %+v", p)
		}
	})
}

func TestLocalSchedulerFilenameOrderAndRejectedReload(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	settings.Scheduler = &config.Scheduler{Dir: dir}
	localFile(t, dir, "a.dig", "+run: {echo>: second}\n")
	localFile(t, dir, "a-.dig", "schedule: {daily>: '10:00:00'}\n+run: {echo>: first}\n")
	var before scheduleInfo
	withStore(t, settings, func(f fixture) {
		before = f.schedule(t)
		bad := localFile(t, dir, "bad;name.dig", "+run: {echo>: invalid}\n")
		if err := f.s.reloadProject(); err == nil || !strings.Contains(err.Error(), "+bad;name") {
			t.Fatalf("unexpected reload result: %v", err)
		}
		if err := os.Remove(bad); err != nil {
			t.Fatal(err)
		}
	})
	withStore(t, settings, func(f fixture) {
		after := f.schedule(t)
		if after.Workflow != (ref{"1", "a-"}) || after.Workflow != before.Workflow || !after.NextRunTime.Equal(before.NextRunTime) {
			t.Fatalf("changed timer: %+v -> %+v", before, after)
		}
		w := decode[definition](t, f.request("workflows/2", nil), 200)
		if w.Name != "a" || w.Revision != "1" || decode[projectInfo](t, f.request("projects/1", nil), 200).Revision != "1" {
			t.Fatalf("changed publication: %+v", w)
		}
	})
}

func TestLocalSchedulerEmptyProjectAndModeIsolation(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	settings.Scheduler = &config.Scheduler{Dir: dir}
	const flow = "schedule: {seconds_interval>: 10}\n+run: {sh>: touch unexpected}\n"
	withStore(t, settings, func(f fixture) {
		path := localFile(t, dir, "job.dig", flow)
		if err := f.s.reloadProject(); err != nil {
			t.Fatal(err)
		}
		at := f.schedule(t).NextRunTime
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := f.s.reloadProject(); err != nil {
			t.Fatal(err)
		}
		f.s.tick(at)
		decode[apiError](t, f.request("schedules/1", nil), 404)
		if len(f.attempts(t)) != 0 {
			t.Fatal("deleted workflow still triggered")
		}
	})
	wrong := settings
	wrong.Scheduler = &config.Scheduler{Dir: t.TempDir()}
	refuseStore(t, wrong, "original --project")
	wrong.Scheduler = nil
	refuseStore(t, wrong, "scheduler mode")
	localFile(t, dir, "job.dig", flow)
	withStore(t, settings, func(f fixture) {
		decode[apiError](t, f.request("schedules/1", nil), 404)
		row := decode[scheduleInfo](t, f.request("schedules/2", nil), 200)
		if row.Workflow.Name != "job" || row.Workflow.ID == "1" || decode[projectInfo](t, f.request("projects/1", nil), 200).Revision != "4" {
			t.Fatalf("reused deleted identities: %+v", row)
		}
	})
	wrong.DatabaseDir = t.TempDir()
	withStore(t, wrong, func(f fixture) { f.push(t, "default", "1", flow) })
	wrong.Scheduler = settings.Scheduler
	refuseStore(t, wrong, "archive server history")
	if _, err := os.Stat(filepath.Join(dir, "unexpected")); !os.IsNotExist(err) {
		t.Fatal("unexpected side effect")
	}
}

func TestLocalSchedulerInterruptedRevision(t *testing.T) {
	settings := directorySettings(t)
	dir := t.TempDir()
	settings.Scheduler = &config.Scheduler{Dir: dir}
	localFile(t, dir, "job.dig", "!include : ops.yml\n")
	localFile(t, dir, "ops.yml", "+once: {sh>: printf A >> trace}\n+after: {sh>: cat live >> trace}\n")
	localFile(t, dir, "live", "B")
	var rows []run.TaskState
	var first attemptInfo
	withStore(t, settings, func(f fixture) {
		first = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, first, true)
		rows = f.taskRows(t, first.ID)
	})
	localFile(t, dir, "ops.yml", "+replacement: {sh>: printf X >> trace}\n")
	localFile(t, dir, "live", "C")
	for _, state := range []string{"running", "success"} {
		cut, index := forkTask(t, settings, rows, "+job+once", state)
		trace := localFile(t, dir, "trace", "A")
		changed := cut
		changed.Scheduler = &config.Scheduler{Dir: dir, Defaults: &config.Object{}}
		changed.Scheduler.Defaults.Set("source", "changed")
		refuseStore(t, changed, "original server parameters")
		withStore(t, cut, func(f fixture) {
			f.finished(t, first, state == "success")
			got := f.taskRows(t, first.ID)
			if got[index].ID != rows[index].ID || got[index+1].FullName != "+job+after" {
				t.Fatal("restart replaced the interrupted graph")
			}
			if state == "running" {
				if got[index].Error.Get("code") != "OUTCOME_UNKNOWN" || got[index+1].State != "blocked" {
					t.Fatalf("lost ambiguous command: %+v", got)
				}
				checkEffects(t, trace, "A")
			} else {
				checkEffects(t, trace, "AC")
			}
		})
	}
}
