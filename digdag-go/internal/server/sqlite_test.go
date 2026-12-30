package server

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func sqliteTestSettings(t *testing.T) config.Settings {
	s := directorySettings(t)
	s.Database = map[string]string{"type": "sqlite", "path": filepath.Join(s.DatabaseDir, "history ?mode=memory#%")}
	s.DatabaseDir = ""
	return s
}

func TestSQLiteWriterAndReplay(t *testing.T) {
	settings := sqliteTestSettings(t)
	dir := settings.Database["path"]
	settings.Database["migrate"] = "false"
	refuseStore(t, settings, "migrate=false")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("created a missing store: %v", err)
	}
	settings.Database["migrate"] = "true"
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	flat := settings
	flat.DatabaseDir, flat.Database = dir, nil
	const secret = "private-fixture-value"
	const body = `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`
	out := filepath.Join(t.TempDir(), "trace")
	var first attemptInfo
	withStore(t, settings, func(f fixture) {
		refuseStore(t, settings, "cannot lock")
		refuseStore(t, flat, "cannot lock")
		f.push(t, "demo", "one", fmt.Sprintf("+write:\n  sh>: echo once >> %q\n", out))
		for _, key := range []string{"access_key_id", "secret_access_key"} {
			decode[struct{}](t, f.request("projects/1/secrets/aws.s3."+key, []byte(`{"value":"`+secret+`"}`)), 200)
		}
		first = decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, first, true)
	})
	data, err := os.ReadFile(filepath.Join(dir, sqliteName))
	if err != nil || !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) || bytes.Contains(data, []byte(secret)) || bytes.Contains(data, []byte(settings.EncryptionKey)) {
		t.Fatal("missing SQLite database or unsealed credential")
	}
	refuseStore(t, flat, "unrecognized")
	settings.Database["migrate"] = "false"
	wrong := settings
	wrong.EncryptionKey = "AQAAAAAAAAAAAAAAAAAAAA=="
	refuseStore(t, wrong, "secret-encryption-key")
	withStore(t, settings, func(f fixture) {
		access, key, err := f.s.credentials("1")
		if err != nil || string(access) != secret || string(key) != secret {
			t.Fatal("project credentials not recovered")
		}
		dup := decode[attemptInfo](t, f.request("attempts", []byte(body)), 409)
		if !dup.Success || dup.ID != first.ID || dup.SessionUUID != first.SessionUUID || len(f.attempts(t)) != 1 {
			t.Fatalf("lost session or accepted a duplicate: %+v", dup)
		}
		checkEffects(t, out, "once\n")
	})
}

func TestSQLiteAdmissionRollsBack(t *testing.T) {
	settings := sqliteTestSettings(t)
	out := filepath.Join(t.TempDir(), "unexpected")
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", fmt.Sprintf("+write:\n  sh>: touch %q\n", out))
		// Fail the insert after advancing the head, not before beginning the transaction.
		conn := f.s.journal.store.(*sqliteStore).conn
		if _, err := conn.ExecContext(t.Context(), `CREATE TEMP TRIGGER fail_insert BEFORE INSERT ON digdag_go_journal BEGIN SELECT RAISE(ABORT,'failed'); END`); err != nil {
			t.Fatal(err)
		}
		decode[apiError](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 503)
		decode[apiError](t, f.request("attempts", nil), 503)
	})
	withStore(t, settings, func(f fixture) {
		if len(f.attempts(t)) != 0 {
			t.Fatal("partial admission recovered")
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("command ran without a committed admission")
		}
		f.push(t, "demo", "two", "+ok: {echo>: recovered}\n")
	})
}

func TestSQLiteRefusesDamagedHistory(t *testing.T) {
	for name, statement := range map[string]string{
		"missing head":   `DELETE FROM digdag_go_head`,
		"missing tail":   `DELETE FROM digdag_go_journal WHERE position=2`,
		"missing entry":  `DELETE FROM digdag_go_journal WHERE position=1`,
		"checksum":       `UPDATE digdag_go_journal SET entry=zeroblob(length(entry)) WHERE position=1`,
		"foreign schema": `CREATE TABLE foreign_data(id INTEGER)`,
	} {
		t.Run(name, func(t *testing.T) {
			settings := sqliteTestSettings(t)
			withStore(t, settings, func(f fixture) {
				f.push(t, "demo", "one", "+ok: {echo>: one}\n")
				f.push(t, "demo", "two", "+ok: {echo>: two}\n")
				if _, err := f.s.journal.store.(*sqliteStore).conn.ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			})
			refuseStore(t, settings, "damaged")
		})
	}
}

func TestSQLiteRefusesForeignFiles(t *testing.T) {
	for _, name := range []string{"digdag.mv.db", logName, sqliteName, sqliteName + "-journal"} {
		t.Run(name, func(t *testing.T) {
			settings := sqliteTestSettings(t)
			dir := settings.Database["path"]
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			file := localFile(t, dir, name, "")
			refuseStore(t, settings, "unrecognized")
			checkEffects(t, file, "")
			if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
				t.Fatal("created files beside foreign history")
			}
		})
	}
	settings := sqliteTestSettings(t)
	dir := settings.Database["path"]
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, settings, "private")
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	withStore(t, settings, func(f fixture) { f.push(t, "demo", "one", "+ok: {echo>: one}\n") })
	if err := os.Link(filepath.Join(dir, sqliteName), filepath.Join(t.TempDir(), "alias")); err != nil {
		t.Fatal(err)
	}
	refuseStore(t, settings, "unrecognized")
}

func TestSQLiteSchedulerRestart(t *testing.T) {
	settings := sqliteTestSettings(t)
	dir := t.TempDir()
	settings.Scheduler = &config.Scheduler{Dir: dir}
	localFile(t, dir, "job.dig", "timezone: EST\n+show: {echo>: invalid}\n")
	refuseStore(t, settings, "unknown time zone EST")
	if _, err := os.Stat(settings.Database["path"]); !os.IsNotExist(err) {
		t.Fatalf("bad first revision initialized SQLite: %v", err)
	}
	localFile(t, dir, "job.dig", "schedule: {daily>: '10:00:00'}\n+run: {sh>: echo once >> trace}\n")
	var next string
	withStore(t, settings, func(f fixture) {
		f.s.tick(f.schedule(t).NextRunTime)
		f.s.workers.Wait()
		next = f.schedule(t).NextScheduleTime
	})
	withStore(t, settings, func(f fixture) {
		rows := f.attempts(t)
		if len(rows) != 1 || !rows[0].Success || f.schedule(t).NextScheduleTime != next {
			t.Fatal("lost scheduled attempt or advanced timer on restart")
		}
		checkEffects(t, filepath.Join(dir, "trace"), "once\n")
	})
	settings.Scheduler = nil
	refuseStore(t, settings, "scheduler")
}
