package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func packStored(t *testing.T, dir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body, err := os.ReadFile(filepath.Join(dir, "job.dig"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "job.dig", Mode: 0600, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func appendRevision(t *testing.T, dir string, v *published) {
	t.Helper()
	store, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var seq int64
	if err := store.replay(func([]byte) error {
		seq++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := change{Sequence: seq + 1, Revision: v}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if err := store.append(c.Sequence, append(data, sum[:]...)); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreHostTimezoneArchiveAndScheduler(t *testing.T) {
	if _, err := time.LoadLocation("EST"); err != nil {
		t.Skip(err)
	}
	archive := directorySettings(t)
	archive.DisableScheduler = true
	withStore(t, archive, func(f fixture) {
		f.push(t, "keep", "v1", "timezone: Asia/Taipei\n+show: {echo>: keep}\n")
	})
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "job.dig"), []byte("timezone: EST\n+show: {echo>: '${timezone} ${session_tz_offset}'}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	data := packStored(t, src)
	appendRevision(t, archive.DatabaseDir, &published{
		Project: "est", Revision: "v1", Created: time.Date(2016, 7, 1, 0, 0, 0, 0, time.UTC), Archive: data,
	})
	withStore(t, archive, func(f fixture) {
		projects := decode[struct{ Projects []projectInfo }](t, f.request("projects", nil), 200)
		if len(projects.Projects) != 2 {
			t.Fatalf("lost history: %+v", projects.Projects)
		}
		d := decode[definition](t, f.request("projects/2/workflows/job", nil), 200)
		if d.Timezone != "EST" {
			t.Fatalf("archive timezone %q", d.Timezone)
		}
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"`+string(d.ID)+`","sessionTime":"2016-07-01T12:00:00-05:00","params":{}}`)), 200)
		f.finished(t, a, true)
	})
	live := t.TempDir()
	if err := os.WriteFile(filepath.Join(live, "job.dig"), []byte("timezone: EST\n+show: {echo>: no}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fresh := directorySettings(t)
	withStore(t, fresh, func(f fixture) {
		if w := f.request("projects?project=est&revision=v1", packStored(t, live)); w.Code == 200 {
			t.Fatal("new publication accepted EST")
		}
	})

	schedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(schedDir, "job.dig"), []byte("timezone: EST\n+show: {echo>: '${timezone}'}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sched := directorySettings(t)
	sched.DisableScheduler = true
	sched.Scheduler = &config.Scheduler{Dir: schedDir, Defaults: &config.Object{}}
	refuseStore(t, sched, "unknown time zone EST")
	prepared := sched
	prepared.Scheduler = &config.Scheduler{Dir: schedDir, Defaults: &config.Object{}}
	if err := prepareScheduler(&prepared); err != nil {
		t.Fatal(err)
	}
	appendRevision(t, sched.DatabaseDir, &published{
		Project: "default", Revision: "1", Created: time.Date(2016, 7, 1, 0, 0, 0, 0, time.UTC),
		Local: &localRevision{
			Dir: prepared.Scheduler.Dir, Defaults: prepared.Scheduler.Defaults,
			Workflows: []localDefinition{{Name: "job", Timezone: "EST", Config: liveConfig(t, schedDir)}},
		},
		Schedules: []cursor{},
	})
	withStore(t, sched, func(f fixture) {
		d := decode[definition](t, f.request("projects/1/workflows/job", nil), 200)
		if d.Timezone != "EST" || d.Revision != "1" {
			t.Fatalf("scheduler restore: %+v", d)
		}
	})
	if err := os.WriteFile(filepath.Join(schedDir, "job.dig"), []byte("timezone: EST\n+show: {echo>: changed}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, sched, "unknown time zone EST")
	if err := os.WriteFile(filepath.Join(schedDir, "job.dig"), []byte("timezone: Asia/Taipei\n+show: {echo>: new}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	withStore(t, sched, func(f fixture) {
		p := decode[projectInfo](t, f.request("projects/1", nil), 200)
		if p.Revision != "2" {
			t.Fatalf("valid live files did not publish: %+v", p)
		}
		old := decode[definition](t, f.request("projects/1/workflows/job?revision=1", nil), 200)
		if old.Timezone != "EST" {
			t.Fatalf("lost stored EST revision: %+v", old)
		}
	})
}

func appendPostgresRevision(t *testing.T, db map[string]string, v *published) {
	t.Helper()
	store, err := openPostgres(t.Context(), db, nil, postgresPrimary)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var seq int64
	if err := store.replay(func([]byte) error {
		seq++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := change{Sequence: seq + 1, Revision: v}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if err := store.append(c.Sequence, append(data, sum[:]...)); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresSchedulerColdStartKeepsEmptyDatabase(t *testing.T) {
	if _, err := time.LoadLocation("EST"); err != nil {
		t.Skip(err)
	}
	settings := temporaryPostgres(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("timezone: EST\n+show: {echo>: '${timezone}'}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	settings.Scheduler = &config.Scheduler{Dir: dir, Defaults: &config.Object{}}
	refuseStore(t, settings, "unknown time zone EST")
	if settings.Database["migrate"] != "" {
		t.Fatalf("probe mutated migrate: %q", settings.Database["migrate"])
	}
	if goSchemaExists(t, settings.Database) {
		t.Fatal("invalid first start created a Go schema")
	}
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("bad: [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, settings, "did not find expected node content")
	if goSchemaExists(t, settings.Database) {
		t.Fatal("malformed first start created a Go schema")
	}
	dead := settings
	dead.Scheduler = &config.Scheduler{Dir: dir, Defaults: &config.Object{}}
	dead.Database = maps.Clone(settings.Database)
	dead.Database["port"] = "1"
	refuseStore(t, dead, "did not find expected node content")
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("timezone: EST\n+show: {echo>: '${timezone}'}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	empty := settings
	empty.Scheduler = nil
	empty.Database = maps.Clone(settings.Database)
	empty.Database["migrate"] = "false"
	refuseStore(t, empty, "migrate=false")

	prepared := settings
	prepared.Scheduler = &config.Scheduler{Dir: dir, Defaults: &config.Object{}}
	if err := prepareScheduler(&prepared); err != nil {
		t.Fatal(err)
	}
	appendPostgresRevision(t, settings.Database, &published{
		Project: "default", Revision: "1", Created: time.Date(2016, 7, 1, 0, 0, 0, 0, time.UTC),
		Local: &localRevision{
			Dir: prepared.Scheduler.Dir, Defaults: prepared.Scheduler.Defaults,
			Workflows: []localDefinition{{Name: "job", Timezone: "EST", Config: liveConfig(t, dir)}},
		},
		Schedules: []cursor{},
	})
	withStore(t, settings, func(f fixture) {
		d := decode[definition](t, f.request("projects/1/workflows/job", nil), 200)
		if d.Timezone != "EST" || d.Revision != "1" {
			t.Fatalf("scheduler restore: %+v", d)
		}
	})
	typo := settings
	typo.Scheduler = &config.Scheduler{Dir: dir, Defaults: &config.Object{}}
	typo.Database = maps.Clone(settings.Database)
	typo.Database["migrate"] = "typo"
	refuseStore(t, typo, "database.migrate expects true or false")
}

func goSchemaExists(t *testing.T, db map[string]string) bool {
	t.Helper()
	dsn, _, err := postgresOptions(db, "database", nil)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var exists bool
	if err := conn.QueryRow(`SELECT to_regnamespace('digdag_go') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

// Fail the first TCP handshake, then forward later connections to the
// private cluster. An invalid first start must not create a Go schema
// even when that first connection fails and a later one would succeed.
func failFirstPostgresProxy(t *testing.T, backend string) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			if accepted.Add(1) == 1 {
				client.Close()
				continue
			}
			go func() {
				defer client.Close()
				server, err := net.Dial("tcp4", backend)
				if err != nil {
					return
				}
				defer server.Close()
				go io.Copy(server, client)
				io.Copy(client, server)
			}()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestPostgresSchedulerColdStartDoesNotCreateAfterProbeFailure(t *testing.T) {
	if _, err := time.LoadLocation("EST"); err != nil {
		t.Skip(err)
	}
	settings := temporaryPostgres(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("timezone: EST\n+show: {echo>: '${timezone}'}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	settings.Scheduler = &config.Scheduler{Dir: dir, Defaults: &config.Object{}}
	backend := maps.Clone(settings.Database)
	settings.Database = maps.Clone(settings.Database)
	settings.Database["port"] = failFirstPostgresProxy(t, net.JoinHostPort(backend["host"], backend["port"]))
	s, err := newServer(t.Context(), settings)
	if err == nil {
		s.journal.store.Close()
		s.closeServices()
		t.Fatal("opened store despite unknown time zone EST")
	}
	if goSchemaExists(t, backend) {
		t.Fatal("invalid first start created a Go schema")
	}
	refuseStore(t, config.Settings{
		Params: settings.Params, MaxWorkflowTasks: settings.MaxWorkflowTasks, ExtendedSyntax: settings.ExtendedSyntax,
		Scheduler: settings.Scheduler, Database: backend,
	}, "unknown time zone EST")
	if goSchemaExists(t, backend) {
		t.Fatal("retry of the invalid first start created a Go schema")
	}
}

func packFiles(t *testing.T, files map[string]string) []byte {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func nestedCallArchive() map[string]string {
	return map[string]string{
		"job.dig":        "+call: {call>: sub/helper}\n",
		"sub/helper.dig": "timezone: EST\n+show: {echo>: '${timezone}'}\n",
	}
}

func startJob(t *testing.T, f fixture, workflow id, session string) attemptInfo {
	t.Helper()
	return decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"`+string(workflow)+`","sessionTime":"`+session+`","params":{}}`)), 200)
}

func taskErrorContains(t *testing.T, f fixture, attempt id, want string) {
	t.Helper()
	body := f.request("attempts/"+string(attempt)+"/tasks", nil).Body.String()
	if !strings.Contains(body, want) {
		t.Fatalf("attempt %s tasks missing %q: %s", attempt, want, body)
	}
}

// Fresh archives are new input: nested call> files must reject EST the same
// way local run does, including after a restart. Only a revision stored
// without the current timezone stamp may keep a previously accepted helper.
func TestFreshArchiveCallRejectsNestedHostTimezone(t *testing.T) {
	if _, err := time.LoadLocation("EST"); err != nil {
		t.Skip(err)
	}
	files := nestedCallArchive()
	settings := directorySettings(t)
	settings.DisableScheduler = true
	var workflow id
	withStore(t, settings, func(f fixture) {
		data := packFiles(t, files)
		p := decode[projectInfo](t, f.request("projects?project=nested&revision=v1", data), 200)
		rows := decode[struct{ Workflows []ref }](t, f.request("projects/"+string(p.ID)+"/workflows?revision=v1", nil), 200)
		workflow = rows.Workflows[0].ID
		a := startJob(t, f, workflow, "2016-07-01T00:00:00Z")
		f.finished(t, a, false)
		taskErrorContains(t, f, a.ID, "unknown time zone")

		ok := packFiles(t, map[string]string{
			"job.dig":        "+call: {call>: sub/helper}\n",
			"sub/helper.dig": "timezone: Asia/Taipei\n+show: {echo>: '${timezone}'}\n",
		})
		okProject := decode[projectInfo](t, f.request("projects?project=ok&revision=v1", ok), 200)
		okRows := decode[struct{ Workflows []ref }](t, f.request("projects/"+string(okProject.ID)+"/workflows?revision=v1", nil), 200)
		good := startJob(t, f, okRows.Workflows[0].ID, "2016-07-01T00:00:00Z")
		f.finished(t, good, true)
	})
	withStore(t, settings, func(f fixture) {
		a := startJob(t, f, workflow, "2016-07-02T00:00:00Z")
		f.finished(t, a, false)
		taskErrorContains(t, f, a.ID, "unknown time zone")
	})

	legacy := directorySettings(t)
	legacy.DisableScheduler = true
	appendRevision(t, legacy.DatabaseDir, &published{
		Project: "nested", Revision: "v1", Created: time.Date(2016, 7, 1, 0, 0, 0, 0, time.UTC),
		Archive: packFiles(t, files),
	})
	withStore(t, legacy, func(f fixture) {
		d := decode[definition](t, f.request("projects/1/workflows/job", nil), 200)
		a := startJob(t, f, d.ID, "2016-07-01T00:00:00Z")
		f.finished(t, a, true)
	})
}

func echoConfig(t *testing.T) *config.Object {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("+show: {echo>: hi}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return liveConfig(t, dir)
}

func liveConfig(t *testing.T, dir string) *config.Object {
	t.Helper()
	root, err := config.LoadProjectFile(dir, "job.dig")
	if err != nil {
		t.Fatal(err)
	}
	return root.Without("timezone")
}
