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
