package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

func TestPostgresOperatorLocal(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	pg, db := parameterDB(t)
	if _, err := db.Exec(`CREATE TABLE public.src_tbl (id integer, name text, score real);
		INSERT INTO public.src_tbl VALUES (0,'foo',3.14),(1,'bar',1.23),(2,'baz',5.0);
		CREATE TABLE public.dest_tbl (LIKE public.src_tbl); INSERT INTO public.dest_tbl VALUES (9)`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const src = "../../../digdag-tests/src/test/resources/acceptance/pg"
	for _, name := range []string{"select_table.sql", "select_download.dig", "select_download_with_password_override.dig", "select_store_last_results.dig", "select_store_last_results_first.dig", "create_table.dig", "insert_into.dig", "insert_into_wo_st.dig"} {
		data, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		write(name, string(data))
	}
	opts := run.Options{Project: dir, Session: "2016-01-01", Save: t.TempDir()}
	opts.Inputs.Params = []string{"pg_host=localhost", "pg_database=postgres", "pg_user=fixture", "outfile=out"}
	opts.Inputs.Properties = []string{"secrets.pg.port=" + pg["port"], "secrets.pg.password=" + pg["password"], "secrets.pg.another_password=" + pg["password"], "secrets.pg.socket_timeout=5s"}
	invoke := func(name, want string, extra ...string) {
		t.Helper()
		o := opts
		o.Workflow = name
		o.Inputs.Properties = append(o.Inputs.Properties, extra...)
		err := runLocalFixture(o)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%s: expected %q, got %v", name, want, err)
		}
	}
	invoke("select_download_with_password_override", "", "secrets.pg.password=wrong")
	checkEffects(t, filepath.Join(dir, "pg_test.csv"), "id,name,score\r\n0,foo,3.14\r\n1,bar,1.23\r\n2,baz,5.0\r\n")
	invoke("select_store_last_results", "", "config.jdbc.max_store_last_results_rows=2", "config.pg.max_store_last_results_rows=3")
	invoke("select_store_last_results_first", "", "config.pg.max_store_last_results_rows=0")
	checkEffects(t, filepath.Join(dir, "out"), "foo\nbar\nbaz\nfoo\n")
	for _, name := range []string{"insert_into", "insert_into", "create_table", "insert_into_wo_st"} {
		invoke(name, "")
	}
	var ok bool
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM public.dest_tbl)=6 AND (SELECT count(*) FROM public.__digdag_status WHERE completed_at IS NOT NULL)=2`).Scan(&ok); err != nil || !ok {
		t.Fatalf("replaced table, local skip or opt-out mismatch: %v", err)
	}
	if _, err := db.Exec(`TRUNCATE public.src_tbl; INSERT INTO public.src_tbl VALUES (0,NULL,NULL),(NULL,'bar',NULL),(NULL,NULL,5)`); err != nil {
		t.Fatal(err)
	}
	invoke("select_download", "")
	checkEffects(t, filepath.Join(dir, "pg_test.csv"), "id,name,score\r\n0,,\r\n,bar,\r\n,,5.0\r\n")
	write("query.sql", `SELECT '${session_date}' d, '${prefix}' AS value, '' AS empty, E'a\rb\r\nc\nd' AS lines, 'abc,"z"' AS q, 5.00::numeric AS n`)
	write("report.dig", "+get: {pg>: query.sql, prefix: good, download_file: report.csv}\n")
	invoke("report", "", "secrets.pg.user=fixture", "secrets.pg.host=localhost", "secrets.pg.database=postgres")
	checkEffects(t, filepath.Join(dir, "report.csv"), "d,value,empty,lines,q,n\r\n2016-01-01,good,\"\",\"a\nb\nc\nd\",\"abc,\"\"z\"\"\",5.00\r\n")
	write("old.csv", "previous")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, options, want string }{
		{"select id from src_tbl", "store_last_results: all", "rows exceeded"},
		{"select 1 x, 2 y", "store_last_results: first", "columns exceeded"},
		{"select chr(128512) s", "store_last_results: first", "2 > 1"},
		{"insert into dest_tbl values (21) returning id", "store_last_results: first", "read-only"},
		{"select 1; select 2", "download_file: old.csv", "single"},
		{"select 10 / (3-x) from generate_series(1,3) x", "download_file: old.csv", "pg>"},
		{"select 1", "download_file: link", "regular file"},
		{"insert into dest_tbl values (23); COMMIT; select 1/0", "strict_transaction: true", "SQL script"},
		{"insert into dest_tbl values (24); select 1/0", "strict_transaction: false", "SQL script"},
	} {
		write("rejected.dig", "_export: {pg: {host: localhost, user: fixture, database: postgres}}\n+op: {pg>: {data: '"+tc.query+"'}, "+tc.options+"}\n+after: {sh>: touch unexpected}\n")
		invoke("rejected", tc.want, "config.jdbc.max_store_last_results_rows=2", "config.pg.max_store_last_results_columns=1", "config.pg.max_store_last_results_value_size=1", "config.jdbc.max_store_last_results_columns=8")
	}
	checkEffects(t, filepath.Join(dir, "old.csv"), "previous")
	for _, path := range []string{outside, filepath.Join(dir, "unexpected")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected output %s", path)
		}
	}
	if err := db.QueryRow(`SELECT count(*)=6 FROM public.dest_tbl`).Scan(&ok); err != nil || !ok {
		t.Fatalf("failed task left a write: %v", err)
	}
}

func TestPostgresNumericHistory(t *testing.T) {
	pg, _ := parameterDB(t)
	settings := directorySettings(t)
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	var attempt attemptInfo
	check := func(f fixture) {
		t.Helper()
		row := f.taskRows(t, attempt.ID)[1]
		results, err := row.Store.Nested("pg")
		if err != nil || results == nil {
			t.Fatalf("missing pg results: %v", err)
		}
		first, err := results.Nested("last_results")
		if err != nil || first == nil || first.Get("large") != int64(9007199254740993) ||
			first.Get("wide") != json.Number("-9223372036854775809") || first.Get("scaled") != 5.0 {
			t.Fatalf("numeric store: %v (%v)", first, err)
		}
	}
	withStore(t, settings, func(f fixture) {
		f.push(t, "numbers", "v1", `+read:
  pg>: {data: 'select 9007199254740993::numeric as large, -9223372036854775809::numeric as wide, 5.00::numeric as scaled'}
  store_last_results: first
`)
		for _, key := range []string{"host", "user", "database", "port", "password"} {
			data, _ := json.Marshal(map[string]string{"value": pg[key]})
			decode[struct{}](t, f.request("projects/1/secrets/pg."+key, data), 200)
		}
		attempt = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, attempt, true)
		check(f)
	})
	withStore(t, settings, check)
}

func TestPostgresWriteTargetRecovery(t *testing.T) {
	pg, db := parameterDB(t)
	if _, err := db.Exec(`CREATE TABLE public.dest (n int); CREATE SCHEMA other`); err != nil {
		t.Fatal(err)
	}
	settings := directorySettings(t)
	settings.Services.PG = config.Endpoints{"db.example:5432"}
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	var a attemptInfo
	var rows []run.TaskState
	set := func(f fixture, key, value string) {
		t.Helper()
		data, _ := json.Marshal(map[string]string{"value": value})
		decode[struct{}](t, f.request("projects/1/secrets/pg."+key, data), 200)
	}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", "+write: {pg>: {data: 'insert into public.dest values (1)'}}\n")
		for _, key := range []string{"host", "port", "database", "user", "password"} {
			set(f, key, pg[key])
		}
		set(f, "schema", "public")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
		rows = f.taskRows(t, a.ID)
		if p := rows[1].StateParams.PollState; p == nil || p.QueryID == "" || p.QueryTarget != "" {
			t.Fatal("public history lost the query ID or exposed its private binding")
		}
	})
	for _, change := range []bool{true, false} {
		waiting, _ := forkTask(t, settings, rows, "+job+write", "retry_waiting")
		waiting.DisableExecutor = true
		withStore(t, waiting, func(f fixture) {
			if change {
				// The same ID in a different schema would repeat the INSERT.
				set(f, "schema", "other")
			} else {
				set(f, "password", pg["password"])
			}
		})
		waiting.DisableExecutor = false
		withStore(t, waiting, func(f fixture) {
			f.finished(t, a, !change)
			if change && !strings.Contains(f.taskRows(t, a.ID)[1].Error.Get("message").(string), "destination changed") {
				t.Fatal("a pending write did not reject the changed destination")
			}
		})
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM public.dest`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("write executed %d times: %v", n, err)
	}
}

func TestPostgresOperatorRecovery(t *testing.T) {
	pg, db := parameterDB(t)
	if _, err := db.Exec(`CREATE SCHEMA jobs; CREATE SCHEMA audit; CREATE TABLE jobs.dest (n int)`); err != nil {
		t.Fatal(err)
	}
	settings := directorySettings(t)
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	var attempt attemptInfo
	var rows []run.TaskState
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", `_export:
  pg: {host: example.invalid, database: wrong, user: different, schema: jobs, status_table_schema: audit, status_table: history}
+write:
  pg>: {data: 'insert into dest values (1)'}
  _retry: 1
+read:
  _type: pg
  query: select count(*) as n, true as b, null::text as s from dest
  store_last_results: first
+fail:
  pg>: {data: 'insert into dest values (2); select 1/0'}
  _retry: 1
`)
		for _, key := range []string{"host", "user", "database", "port", "password"} {
			data, _ := json.Marshal(map[string]string{"value": pg[key]})
			decode[struct{}](t, f.request("projects/1/secrets/pg."+key, data), 200)
		}
		attempt = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, attempt, false)
		rows = f.taskRows(t, attempt.ID)
		if len(rows) != 5 || rows[1].State != "success" || rows[1].StateParams.PollState == nil ||
			rows[2].State != "success" || rows[2].StateParams.PollState != nil ||
			rows[3].State != "error" || rows[3].StateParams.Count != 1 || rows[3].StateParams.PollState == nil ||
			rows[4].FullName != "+job^failure-alert" || rows[4].State != "success" {
			t.Fatalf("unexpected task history: %+v", rows)
		}
		result, _ := config.JSON(rows[2].Store)
		if result != `{"pg":{"last_results":{"b":true,"s":null,"n":1}}}` {
			t.Fatalf("typed result: %s", result)
		}
	})
	data, err := os.ReadFile(filepath.Join(settings.DatabaseDir, logName))
	if err != nil || bytes.Contains(data, []byte(pg["password"][:12])) {
		t.Fatal("missing journal or unsealed password")
	}
	qid := rows[1].StateParams.QueryID
	var ok bool
	if err := db.QueryRow(`SELECT count(*)=2 AND count(*) FILTER (WHERE query_id=$1 AND completed_at IS NOT NULL)=1 AND count(*) FILTER (WHERE query_id=$2 AND completed_at IS NULL)=1 FROM audit.history`, qid, rows[3].StateParams.QueryID).Scan(&ok); err != nil || !ok {
		t.Fatalf("retry lost its query identity: %v", err)
	}
	// Resume a durable intent while another transaction owns that row. The
	// poll must not consume _retry or repeat the already committed INSERT.
	waiting, index := forkTask(t, settings, rows, "+job+write", "retry_waiting")
	changed := waiting
	changed.PGLimits = &config.PGLimits{Rows: 1, Columns: 3, ValueSize: 100}
	refuseStore(t, changed, "pg>")
	lock, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec(`SELECT * FROM audit.history WHERE query_id=$1 FOR UPDATE`, qid); err != nil {
		t.Fatal(err)
	}
	withStore(t, waiting, func(f fixture) {
		defer lock.Rollback()
		awaitState(t, func() bool {
			r := f.taskRows(t, attempt.ID)[index]
			return r.State == "retry_waiting" && r.StateParams.PollState != nil && r.StateParams.Interval == 2 && r.StateParams.Count == 0 && r.StateParams.QueryID == qid
		})
		if err := lock.Rollback(); err != nil {
			t.Fatal(err)
		}
		f.finished(t, attempt, false)
		if got := f.taskRows(t, attempt.ID)[index]; got.State != "success" || got.StateParams.Count != 0 || got.StateParams.QueryID != qid {
			t.Fatalf("lock poll did not deduplicate: %+v", got)
		}
	})
	// A recorded start *after* the identity poll isn't permission to resend.
	starts := 0
	interrupted := forkHistory(t, settings, func(c change) bool {
		if c.Task != nil && c.Task.Event.Index == index && c.Task.Event.State == "running" {
			starts++
		}
		return starts == 2
	})
	for range 2 {
		withStore(t, interrupted, func(f fixture) {
			f.finished(t, attempt, false)
			got := f.taskRows(t, attempt.ID)[index]
			if got.Error.Get("code") != "OUTCOME_UNKNOWN" || got.StateParams.QueryID != qid || got.StateParams.Count != 0 {
				t.Fatalf("ambiguous database operation: %+v", got)
			}
		})
	}
	if err := db.QueryRow(`SELECT count(*)=1 AND min(n)=1 FROM jobs.dest`).Scan(&ok); err != nil || !ok {
		t.Fatalf("duplicate or partial effects: %v", err)
	}
}
