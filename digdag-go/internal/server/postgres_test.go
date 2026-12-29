package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Never borrow an existing database or take a DSN from the test environment.
// DIGDAG_TEST_PG_BIN must name the directory containing initdb and pg_ctl.
func temporaryPostgres(t *testing.T) config.Settings {
	t.Helper()
	bin := os.Getenv("DIGDAG_TEST_PG_BIN")
	if bin == "" {
		t.Skip("set DIGDAG_TEST_PG_BIN to run the private PostgreSQL test")
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	password := rand.Text() + "'\\"
	pw := filepath.Join(dir, "password")
	if err := os.WriteFile(pw, []byte(password+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	execute := func(name string, args ...string) {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, name), args...)
		cmd.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", name, err, b)
		}
	}
	execute("initdb", "-D", data, "--username=fixture", "--pwfile="+pw, "--auth=scram-sha-256", "--encoding=UTF8", "--locale=C")
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	execute("pg_ctl", "start", "-w", "-t", "10", "-D", data, "-l", filepath.Join(dir, "server.log"), "-o", "-h 127.0.0.1 -p "+port+" -c unix_socket_directories='' -c shared_buffers=12MB -c max_connections=12")
	t.Cleanup(func() { execute("pg_ctl", "stop", "-w", "-t", "10", "-D", data, "-m", "fast") })
	return config.Settings{Params: &config.Object{}, MaxWorkflowTasks: 100, ExtendedSyntax: true, Database: map[string]string{
		"type": "postgresql", "host": "127.0.0.1", "port": port, "user": "fixture", "password": password, "database": "postgres", "socketTimeout": "5",
	}}
}

func TestPostgresStandbyHandover(t *testing.T) {
	settings := temporaryPostgres(t)
	settings.Standby = true
	refuseStore(t, settings, "initialized Go PostgreSQL")
	if goSchemaExists(t, settings.Database) {
		t.Fatal("standby initialized an empty store")
	}
	primary := settings
	primary.Standby, primary.DisableExecutor = false, true
	out := filepath.Join(t.TempDir(), "effects")
	body := []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)
	var pending attemptInfo
	withStore(t, primary, func(old fixture) {
		refuseStore(t, primary, "cannot lock")
		conn := old.s.journal.store.(*postgres).conn
		// This cluster is private. Observe a second, idle backend after
		// its first probe instead of assuming a startup delay.
		waiter := func(ctx context.Context) (<-chan *server, <-chan error) {
			t.Helper()
			joined, failed := make(chan *server, 1), make(chan error, 1)
			go func() {
				s, err := newServer(ctx, settings)
				if err != nil {
					failed <- err
					return
				}
				joined <- s
			}()
			awaitState(t, func() bool {
				select {
				case <-joined:
					t.Fatal("standby started while primary still owned the store")
				case err := <-failed:
					t.Fatal(err)
				default:
				}
				var idle bool
				err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity
					WHERE pid<>pg_backend_pid() AND application_name='digdag-go'
					AND state='idle' AND query LIKE '%pg_try_advisory_lock%')`).Scan(&idle)
				if err != nil {
					t.Fatal(err)
				}
				return idle
			})
			return joined, failed
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, failed := waiter(ctx)
		cancel()
		select {
		case err := <-failed:
			if err != context.Canceled {
				t.Fatalf("standby cancellation: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("standby ignored cancellation")
		}

		// A failed probe is not a busy lock. Never reconnect and promote
		// through a new session after losing contact with the database.
		_, failed = waiter(t.Context())
		var disconnected bool
		if err := conn.QueryRowContext(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
			WHERE pid<>pg_backend_pid() AND application_name='digdag-go'`).Scan(&disconnected); err != nil || !disconnected {
			t.Fatalf("failed to disconnect waiting backend: %v", err)
		}
		select {
		case err := <-failed:
			if err.Error() != "cannot check PostgreSQL writer lock" {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("standby kept waiting after losing the session")
		}

		joined, failed := waiter(t.Context())
		// The revision and reservation only exist AFTER the standby starts.
		old.push(t, "demo", "v1", fmt.Sprintf("+write: {sh>: 'echo once >> %s'}\n", out))
		pending = decode[attemptInfo](t, old.request("attempts", body), 200)
		if _, err := conn.ExecContext(t.Context(), "SELECT pg_advisory_unlock_all()"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-failed:
			t.Fatal(err)
		case <-time.After(5 * time.Second):
			t.Fatal("standby did not acquire the released lock")
		case s := <-joined:
			defer s.journal.store.Close()
			defer s.closeServices()
			defer s.workers.Wait()
			current := fixture{s, s.handler()}
			decode[apiError](t, old.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-02T00:00:00Z","params":{}}`)), 503)
			s.restart()
			current.finished(t, pending, true)
			refuseStore(t, primary, "cannot lock")
		}
	})
	withStore(t, settings, func(f fixture) {
		conflict := decode[attemptInfo](t, f.request("attempts", body), 409)
		if !conflict.Success || conflict.ID != pending.ID || conflict.SessionUUID != pending.SessionUUID || len(f.attempts(t)) != 1 {
			t.Fatal(conflict)
		}
		checkEffects(t, out, "once\n")
	})
}

func TestPostgresStandbyRefusesChangedSettings(t *testing.T) {
	settings := temporaryPostgres(t)
	settings.DisableExecutor = true
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", "+held: {echo>: value}\n")
		decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	settings.Standby = true
	settings.MaxWorkflowTasks++
	refuseStore(t, settings, "unfinished attempts require")
	settings.MaxWorkflowTasks--
	settings.DisableExecutor = false
	withStore(t, settings, func(f fixture) {
		f.s.workers.Wait()
		if rows := f.attempts(t); len(rows) != 1 || !rows[0].Success {
			t.Fatalf("failed promotion lost work: %+v", rows)
		}
	})
}

func TestPostgresWriterFencingAndReplay(t *testing.T) {
	settings := temporaryPostgres(t)
	settings.Database["migrate"] = "false"
	refuseStore(t, settings, "migrate=false")
	settings.Database["migrate"] = "true"
	out := filepath.Join(t.TempDir(), "trace")
	const body = `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`
	withStore(t, settings, func(old fixture) {
		refuseStore(t, settings, "lock")
		old.push(t, "demo", "v1", fmt.Sprintf("+write:\n  sh>: echo once >> %q\n", out))
		// Release the lock without closing the old session. A check of the
		// journal position alone can't detect this stale writer yet.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := old.s.journal.store.(*postgres).conn.ExecContext(ctx, "SELECT pg_advisory_unlock_all()"); err != nil {
			t.Fatal(err)
		}
		settings.Database["migrate"] = "false"
		withStore(t, settings, func(current fixture) {
			decode[apiError](t, old.request("attempts", []byte(body)), 503)
			first := decode[attemptInfo](t, current.request("attempts", []byte(body)), 200)
			current.finished(t, first, true)
		})
	})
	withStore(t, settings, func(f fixture) {
		dup := decode[attemptInfo](t, f.request("attempts", []byte(body)), 409)
		if !dup.Done || !dup.Success || dup.Index != 1 || len(f.attempts(t)) != 1 {
			t.Fatal(dup)
		}
		checkEffects(t, out, "once\n")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := f.s.journal.store.(*postgres).conn.ExecContext(ctx, "DELETE FROM digdag_go.journal WHERE position=(SELECT max(position) FROM digdag_go.journal)"); err != nil {
			t.Fatal(err)
		}
	})
	refuseStore(t, settings, "damaged")
}
