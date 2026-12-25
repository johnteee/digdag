package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPGSettingsAndPreview(t *testing.T) {
	t.Chdir(project(t))
	cfg := filepath.Join(t.TempDir(), "private.properties")
	const base = "secrets.pg.host=example.invalid\nsecrets.pg.user=PRIVATE_USER\nsecrets.pg.database=demo\nsecrets.pg.password=PRIVATE_PASSWORD\n"
	write(t, cfg, base)
	write(t, "job.dig", "+op: {pg>: absent.sql, host: localhost, download_file: output.csv}\n")
	for _, args := range [][]string{{"check", "job", "-c", cfg}, {"run", "job", "-c", cfg, "-dE", "-o", "preview"}} {
		if out := localOutput(t, args...); strings.Contains(out, "PRIVATE_") || strings.Contains(out, "example.invalid") {
			t.Fatal("connection settings reached workflow parameters")
		}
	}
	expectMissing(t, "output.csv")
	write(t, "absent.sql", "SELECT 1 AS n")
	for _, tc := range []struct{ extra, want string }{
		{"", "pg.host"},
		{"secrets.pg.host=localhost\nsecrets.pg.port=65536", "pg.port"},
		{"secrets.pg.connect_timeout=PRIVATE_VALUE", "connect_timeout"},
		{"secrets.pg.socket_timeout=0s", "socket_timeout"},
		{"config.jdbc.max_store_last_results_rows=-1", "config.jdbc"},
		{"config.pg.max_store_last_results_columns=x", "config.pg"},
		{"secrets.pg.host=localhost\nparam_server.type=postgresql\nparam_server.host=localhost\nparam_server.user=test\nparam_server.database=demo", "separate database"},
	} {
		write(t, cfg, base+tc.extra+"\n")
		out, err := captureLocal(t, "run", "job", "-E", "-c", cfg, "-o", t.TempDir())
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error()+out, "PRIVATE_") {
			t.Fatalf("expected redacted %q diagnostic", tc.want)
		}
	}
	write(t, cfg, base+"secrets.pg.host=localhost\n")
	t.Setenv("PGPASSWORD", "PRIVATE_ENV")
	invoke(t, "PG*", "job", "-c", cfg)
	if err := execute([]string{"server", "--memory", "-c", cfg}); err == nil || !strings.Contains(err.Error(), "project secrets") {
		t.Fatalf("accepted shared server credentials: %v", err)
	}
	expectMissing(t, "output.csv")
}

func TestPGUnsafeInputs(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	outside := filepath.Join(t.TempDir(), "private.sql")
	write(t, outside, "SELECT 1")
	if err := os.Symlink(outside, "linked.sql"); err != nil {
		t.Fatal(err)
	}
	write(t, "query.sql", "SELECT 1")
	write(t, "secret.sql", "SELECT '${secret:pg.password}'")
	for _, tc := range []struct{ task, want string }{
		{"pg>: linked.sql", "in project"},
		{"pg>: secret.sql", "secret"},
		{"pg>: ../query.sql", "inside the project"},
		{"pg>: query.sql, download_file: ../outside", "inside the project"},
		{"pg>: query.sql, password: p", "secret"},
		{"pg>: query.sql, pg: {password: p}", "secret"},
		{"pg>: query.sql, password_override: missing", "password_override"},
		{"pg>: query.sql, store_last_results: invalid", "store_last_results"},
		{"pg>: query.sql, store_last_results: true, download_file: data", "cannot combine"},
		{"pg>: query.sql, create_table: tab, store_last_results: all", "cannot combine"},
		{"pg>: query.sql, insert_into: tab, download_file: data", "cannot combine"},
		{"pg>: query.sql, insert_into: tab, create_table: tab", "cannot combine"},
		{"pg>: query.sql, status_table: ''", "status_table"},
		{"pg>: query.sql, strict_transaction: maybe", "strict_transaction"},
		{"pg>: SELECT 1", "SQL file"},
	} {
		write(t, "job.dig", "_export: {pg: {host: localhost, user: fixture, database: test}}\n+op: {"+tc.task+"}\n")
		invoke(t, tc.want, "job", "-o", t.TempDir())
	}
	expectMissing(t, "data")
	write(t, "job.dig", "+before: {sh>: touch unexpected}\n+op: {pg>: [query.sql]}\n")
	invoke(t, "pg>", "job")
	expectMissing(t, "unexpected")
}
