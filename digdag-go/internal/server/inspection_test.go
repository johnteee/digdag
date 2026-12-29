package server

import (
	"fmt"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func (f fixture) publishFiles(t *testing.T, project, label string, names ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		localFile(t, dir, name+".dig", "+record: {echo>: "+label+"}\n")
	}
	data, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	decode[projectInfo](t, f.request("projects?project="+project+"&revision="+label, data), 200)
}

func (f fixture) expectPage(t *testing.T, path, key string, want ...id) {
	t.Helper()
	rows := decode[map[string][]ref](t, f.request(path, nil), 200)[key]
	if rows == nil || len(rows) != len(want) {
		t.Fatalf("%s: got %#v, want %v", path, rows, want)
	}
	for i, row := range rows {
		if row.ID != want[i] {
			t.Fatalf("%s: got %v, want %v", path, rows, want)
		}
	}
}

func TestCatalogPagesAcrossRevisions(t *testing.T) {
	settings := directorySettings(t)
	withStore(t, settings, func(f fixture) {
		for _, name := range []string{"prj1foo", "prj2bar"} {
			f.publishFiles(t, name, "v1", "wf1abc", "wf2def")
		}
		f.expectPage(t, "workflows?order=desc&count=2", "workflows", "4", "3")
		f.expectPage(t, "workflows?order=desc&last_id=3", "workflows", "2", "1")
		f.expectPage(t, "workflows?order=desc&count=2&name_pattern=f1a", "workflows", "3", "1")
		f.publishFiles(t, "prj1foo", "v2", "prj2task", "wf1abc", "wf3_ghi")
	})
	withStore(t, settings, func(f fixture) {
		f.expectPage(t, "projects?name_pattern=bar&count=1", "projects", "2")
		f.expectPage(t, "projects?last_id=1&count=1", "projects", "2")
		f.expectPage(t, "projects?name=prj1foo&name_pattern=bar&last_id=2", "projects", "1")
		f.expectPage(t, "projects?name=", "projects")
		f.expectPage(t, "workflows?count=2", "workflows", "3", "4")
		f.expectPage(t, "workflows?last_id=4", "workflows", "5", "6", "7")
		f.expectPage(t, "workflows?order=desc&last_id=3", "workflows")
		f.expectPage(t, "workflows?order=desc&last_id=0", "workflows")
		f.expectPage(t, "workflows?name_pattern=prj2&search_project_name=true", "workflows", "3", "4", "5")
		f.expectPage(t, "workflows?name_pattern=prj2", "workflows", "5")
		f.expectPage(t, "workflows?name_pattern=_", "workflows", "7")
		f.expectPage(t, "workflows?name_pattern=%25", "workflows")
		f.expectPage(t, "workflows?name_pattern=ABC", "workflows")
		f.expectPage(t, "projects/1/workflows?name=wf2def", "workflows")
		f.expectPage(t, "projects/1/workflows?name=wf2def&revision=v1", "workflows", "2")
		old := decode[definition](t, f.request("workflows/2", nil), 200)
		if old.Project.Name != "prj1foo" || old.Name != "wf2def" || old.Revision != "v1" || old.Config == nil {
			t.Fatalf("lost original definition: %+v", old)
		}
		if task, err := old.Config.Nested("+record"); err != nil || task == nil || task.Get("echo>") != "v1" {
			t.Fatalf("wrong original task: %+v, %v", task, err)
		}
		for _, filter := range []string{"last_id=3", "name=v1"} {
			rows := decode[struct{ Revisions []revision }](t, f.request("projects/1/revisions?"+filter, nil), 200).Revisions
			if len(rows) != 1 || rows[0].Revision != "v1" {
				t.Fatalf("%s: wrong revisions: %+v", filter, rows)
			}
		}
		f.expectPage(t, "projects/1/revisions?name=missing", "revisions")
		for path, status := range map[string]int{
			"workflows?order=ASC": 400, "workflows?count=-1": 400, "projects?name=%ZZ": 400,
			"projects?last_id=2147483648": 404, "workflows?count=": 404, "workflows?last_id=bad": 404,
			"projects/1/workflows?revision=": 404, "projects/1/archive?revision=": 404,
		} {
			if w := f.request(path, nil); w.Code != status {
				t.Errorf("%s: HTTP %d, want %d", path, w.Code, status)
			}
		}
	})
}

func TestCatalogNamedReads(t *testing.T) {
	f := startFixture(t)
	const old = "old%20%2B%20A"
	past := f.push(t, "demo", old, "timezone: Asia/Taipei\n+z: {echo>: old}\n+a: {echo>: done}\n")
	peer := f.push(t, "other", "v2", "+peer: {echo>: other}\n")
	f.publishFiles(t, "demo", "v2", "fish&chips", "x%20y")

	p := decode[projectInfo](t, f.request("project?name=demo&name=other&revision="+old, nil), 200)
	if p.ref != (ref{"1", "demo"}) || p.Revision != "v2" || p.ArchiveType != "db" || len(p.ArchiveMD5) == 0 {
		t.Fatalf("wrong latest project: %+v", p)
	}
	for _, path := range []string{
		"projects/1/workflows/job?name=other&revision=" + old,
		"projects/1/workflow?name=job&revision=" + old,
		"workflow?project=demo&name=job&revision=" + old + "&revision=v2",
	} {
		d := decode[definition](t, f.request(path, nil), 200)
		if d.ID != past || d.Project != p.ref || d.Name != "job" || d.Revision != "old + A" || d.Timezone != "Asia/Taipei" || d.Config == nil {
			t.Fatalf("%s: wrong archived definition: %+v", path, d)
		}
		if task, err := d.Config.Nested("+z"); err != nil || task == nil || task.Get("echo>") != "old" {
			t.Fatalf("%s: lost task: %+v, %v", path, task, err)
		}
	}
	for path, name := range map[string]string{
		"projects/001/workflows/fish%26chips/?name=job": "fish&chips",
		"projects/1;v=a/workflows/fish%26chips;x=b":     "fish&chips",
		"projects/1/workflow?name=x%2520y&name=job":     "x%20y",
		"workflow?project=demo&name=fish%26chips":       "fish&chips",
	} {
		d := decode[definition](t, f.request(path, nil), 200)
		if d.Name != name || d.Revision != "v2" || d.Project != p.ref {
			t.Fatalf("%s: wrong current definition: %+v", path, d)
		}
	}
	if d := decode[definition](t, f.request("workflow?project=other&name=job", nil), 200); d.ID != peer {
		t.Fatalf("crossed projects: %+v", d)
	}
	f.expectPage(t, "projects/1/workflows?name=job", "workflows")
	f.expectPage(t, "projects/1/workflows/?name=job&revision="+old, "workflows", past)
	if rows := f.attempts(t); len(rows) != 0 {
		t.Fatalf("reads created attempts: %+v", rows)
	}
}

func TestCatalogLookupErrors(t *testing.T) {
	f := startFixture(t)
	f.publishFiles(t, "demo", "first", "gone")
	f.publishFiles(t, "other", "first", "job")
	f.publishFiles(t, "demo", "latest", "job")
	for path, want := range map[string]apiError{
		"project":                                            {400, "name= is required"},
		"project?name=":                                      {404, "Resource does not exist: project name="},
		"workflow?name=job":                                  {400, "project= is required"},
		"workflow?project=absent":                            {400, "name= is required"},
		"workflow?project=&name=job":                         {404, "Resource does not exist: project name="},
		"projects/999/workflow":                              {400, "name= is required"},
		"projects/999/workflows/job?revision=first":          {404, "Resource does not exist: project id=999"},
		"projects/1/workflow?name=":                          {404, "Resource does not exist: workflow name= in revision id=3"},
		"projects/1/workflows/gone":                          {404, "Resource does not exist: workflow name=gone in revision id=3"},
		"projects/1/workflows/JOB":                           {404, "Resource does not exist: workflow name=JOB in revision id=3"},
		"projects/1/workflows/%2f?name=job":                  {404, "Resource does not exist: workflow name=/ in revision id=3"},
		"projects/1/workflows/%2F/?revision=first":           {404, "Resource does not exist: workflow name=/ in revision id=1"},
		"projects/1/workflows/job%2F":                        {404, "Resource does not exist: workflow name=job/ in revision id=3"},
		"projects/1/workflows/.":                             {404, "Resource does not exist: workflow name=. in revision id=3"},
		"projects/1/workflows/../":                           {404, "Resource does not exist: workflow name=.. in revision id=3"},
		"projects/1/workflows/job%3Bv=a;b=c":                 {404, "Resource does not exist: workflow name=job;v=a in revision id=3"},
		"projects/1/workflows/job?revision=first;v=a":        {404, "Resource does not exist: revision name=first;v=a in project id=1"},
		"projects/1/workflows/job?revision=&revision=latest": {404, "Resource does not exist: revision name= in project id=1"},
		"workflow?project=demo&name=gone&revision=missing":   {404, "Resource does not exist: revision name=missing in project id=1"},
	} {
		if got := decode[apiError](t, f.request(path, nil), want.Status); got != want {
			t.Errorf("%s: got %+v, want %+v", path, got, want)
		}
	}
	for path, status := range map[string]int{
		"project?name=demo&bad=%ZZ": 400, "projects/1/workflows/job?revision=%ZZ": 400,
		"projects/1/workflows/%FF": 400, "projects/2147483648/workflow": 404, "projects/abc/workflow": 404,
		"projects/1/workflows/job/extra": 404, "admin/attempts/1/userinfo": 404,
	} {
		if w := f.request(path, nil); w.Code != status {
			t.Errorf("%s: HTTP %d, want %d", path, w.Code, status)
		}
	}
}

func TestCatalogLookupDoesNotRedirectOrBroaden(t *testing.T) {
	f := startFixture(t)
	f.publishFiles(t, "demo", "first", "job")
	for _, path := range []string{
		"projects/1/workflows/%2F", "projects/1/workflows/%2f?name=job",
		"projects/1/workflows/job/%2F", "projects/1/workflows//job",
		"projects/1/workflows/job//", "projects/1/workflows/.", "projects/1/workflows/..",
		"projects/1/workflows/foo/../job", "projects/1/workflow/%2F?name=job",
		"project//?name=demo", "workflow/%2F?project=demo&name=job",
	} {
		if w := f.request(path, nil); w.Code != 404 || w.Header().Get("Location") != "" {
			t.Errorf("%s: HTTP %d, location %q, body %s", path, w.Code, w.Header().Get("Location"), w.Body)
		}
	}
}

func TestCatalogPageBoundaries(t *testing.T) {
	f := startFixture(t)
	names := make([]string, 101)
	for i := range names {
		names[i] = fmt.Sprintf("task%03d", i)
	}
	f.publishFiles(t, "many", "v1", names...)
	for path, count := range map[string]int{"workflows": 100, "workflows?count=101": 101, "projects/1/workflows": 101} {
		rows := decode[struct{ Workflows []ref }](t, f.request(path, nil), 200).Workflows
		if len(rows) != count || rows[0].Name != names[0] || rows[count-1].Name != names[count-1] {
			t.Fatalf("%s: incomplete or unordered page: %v", path, rows)
		}
	}
	f.expectPage(t, "workflows?last_id=100", "workflows", "101")
	f.expectPage(t, "workflows?last_id=9223372036854775807", "workflows")
	f.expectPage(t, "workflows?order=desc&last_id=-9223372036854775808", "workflows")
	f.expectPage(t, "workflows?count=0", "workflows")
}

func TestNumericRouteBinding(t *testing.T) {
	f := startFixture(t)
	f.publishFiles(t, "demo", "v1", "job")
	f.expectPage(t, "projects/01;v/workflows", "workflows", "1")
	if d := decode[definition](t, f.request("workflows/+1;v", nil), 200); d.Name != "job" {
		t.Fatalf("wrong workflow: %+v", d)
	}
	for _, path := range []string{
		"projects/2147483648/sessions", "projects/1%3Bv/workflows", "workflows/1%3Bv",
		"sessions/1%3Bv;x=2/attempts", "attempts/9223372036854775808/tasks", "logs/1%3Bv/files",
		"attempts?last_id=", "sessions?page_size=2147483648", "projects/999/sessions?last_id=bad",
		"sessions/999/attempts?page_size=bad", "projects/999/revisions?last_id=bad",
		"workflows?order=no&count=x", "workflows?order=no&last_id=x", "projects?name=demo&count=x",
	} {
		if w := f.request(path, nil); w.Code != 404 || w.Body.Len() != 0 {
			t.Errorf("%s: want empty 404, got %d %s", path, w.Code, w.Body)
		}
	}
	for path, want := range map[string]string{
		"attempts/0009;v":       "session attempt id=9",
		"sessions/0009":         "session id=9",
		"logs/2147483648/files": "session attempt id=2147483648",
		"projects/0009":         "project id=9",
	} {
		if got := decode[apiError](t, f.request(path, nil), 404); got.Message != "Resource does not exist: "+want {
			t.Errorf("%s: wrong lookup: %+v", path, got)
		}
	}
}

func TestProjectWritesRequirePlainID(t *testing.T) {
	f := startFixture(t)
	f.publishFiles(t, "demo", "v1", "job")
	decode[secretInfo](t, f.request("projects/1/secrets/keep", []byte(`{"value":"fixture"}`)), 200)
	for _, path := range []string{"projects/1;v", "projects/1%3Bv"} {
		if w := f.request(path+"/secrets/add", []byte(`{"value":"fixture"}`)); w.Code != 404 {
			t.Fatalf("unexpected secret write: %s: %d", path, w.Code)
		}
		for _, target := range []string{path + "/secrets/keep", path} {
			if w := f.remove(target); w.Code != 404 {
				t.Fatalf("unexpected deletion: %s: %d", target, w.Code)
			}
		}
	}
	if keys := f.secretKeys(t, "01;v"); len(keys) != 1 || keys[0] != "keep" {
		t.Fatalf("changed secret keys: %v", keys)
	}
}

func TestHistoryPagesAcrossRetries(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG", "")
	in := config.Inputs{ConfigPath: localFile(t, t.TempDir(), "config", "api.max_sessions_page_size=1\napi.max_attempts_page_size=2\n")}
	settings, err := in.Load("server")
	if err != nil {
		t.Fatal(err)
	}
	settings.DatabaseDir = t.TempDir()
	var first attemptInfo
	withStore(t, settings, func(f fixture) {
		submit := func(flow id, day int, retry string) attemptInfo {
			body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-%02dT00:00:00Z","params":{}%s}`, flow, day, retry)
			a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
			f.finished(t, a, true)
			return a
		}
		first = submit(f.push(t, "alpha", "v1", "+a: {echo>: original}\n"), 1, "")
		submit(f.push(t, "beta", "v1", "+a: {echo>: other}\n"), 1, "")
		newID := f.push(t, "alpha", "v2", "timezone: Asia/Taipei\n+a: {echo>: revised}\n")
		submit(newID, 1, `,"retryAttemptName":"fixed"`)
		submit(newID, 2, "")
		submit(newID, 1, `,"retryAttemptName":"again"`)
		f.publishFiles(t, "alpha", "v3", "replacement")
	})
	withStore(t, settings, func(f fixture) {
		f.expectPage(t, "sessions", "sessions", "3", "2", "1")
		f.expectPage(t, "projects/1/sessions?workflow=job&last_id=3&page_size=1", "sessions", "1")
		f.expectPage(t, "projects/2/sessions", "sessions", "2")
		f.expectPage(t, "projects/1/sessions?workflow=replacement", "sessions")
		f.expectPage(t, "projects/1/sessions?workflow=", "sessions")
		f.expectPage(t, "attempts", "attempts", "5", "4", "2")
		f.expectPage(t, "attempts?last_id=4", "attempts", "2")
		f.expectPage(t, "attempts?project=alpha&workflow=job&include_retried=TRUE", "attempts", "5", "4", "3", "1")
		f.expectPage(t, "attempts?include_retried=1", "attempts", "5", "4", "2")
		f.expectPage(t, "attempts?workflow=missing", "attempts", "5", "4", "2")
		f.expectPage(t, "sessions/1/attempts?last_id=4&page_size=2", "attempts", "3", "1")
		f.expectPage(t, "sessions/1/attempts?last_id=3", "attempts", "1")
		f.expectPage(t, "attempts/3/retries", "attempts", "1", "3", "5")
		f.expectPage(t, "attempts/03;view=old/retries", "attempts", "1", "3", "5")
		f.expectPage(t, "sessions/+1;view=%2F/attempts?last_id=4", "attempts", "3", "1")
		f.expectPage(t, "projects/01;view=a/sessions?workflow=job", "sessions", "3", "1")
		if a := decode[attemptInfo](t, f.request("attempts/01;view=old", nil), 200); a.ID != first.ID || a.SessionUUID != first.SessionUUID {
			t.Fatalf("wrong original attempt: %+v", a)
		}
		f.expectPage(t, "sessions?last_id=0", "sessions")
		f.expectPage(t, "attempts?page_size=0", "attempts")
		row := decode[struct {
			SessionUUID, SessionTime string
			Workflow                 ref
			LastAttempt              attemptSummary
		}](t, f.request("sessions/1", nil), 200)
		if row.SessionUUID != first.SessionUUID || row.Workflow.ID != "3" || row.LastAttempt.ID != "5" || !row.LastAttempt.Success || row.SessionTime != "2016-01-01T08:00:00+08:00" {
			t.Fatalf("wrong latest attempt: %+v", row)
		}
		for path, status := range map[string]int{
			"sessions?page_size=2": 400, "projects/1/sessions?page_size=2": 400,
			"attempts?page_size=3": 400, "sessions/1/attempts?page_size=3": 400, "sessions?page_size=-1": 400,
			"attempts?project=unknown": 404, "sessions/99/attempts": 404, "projects/99/sessions": 404,
			"sessions?page_size=bad": 404, "attempts?last_id=": 404,
		} {
			if w := f.request(path, nil); w.Code != status {
				t.Errorf("%s: HTTP %d, want %d", path, w.Code, status)
			}
		}
	})
}
