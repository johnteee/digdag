package server

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

// Use a separate connection to observe committed effects, not the worker pool.
func parameterDB(t *testing.T) (map[string]string, *sql.DB) {
	t.Helper()
	settings := temporaryPostgres(t).Database
	dsn, _, err := postgresOptions(settings, "param_server", nil)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	settings["maximumPoolSize"] = "2"
	return settings, db
}

func paramFixtures(t *testing.T, settings map[string]string) (*run.Options, func(string)) {
	t.Helper()
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	project := t.TempDir()
	opts := run.Options{Project: project, Save: t.TempDir(), Session: "2016-01-01"}
	opts.Inputs.MaxTaskThreads = "4"
	settings["host"] = "localhost"
	for k, v := range settings {
		opts.Inputs.Properties = append(opts.Inputs.Properties, "param_server."+k+"="+v)
	}
	invoke := func(name string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("../../../digdag-tests/src/test/resources/acceptance/params", name+".dig"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, name+".dig"), data, 0600); err != nil {
			t.Fatal(err)
		}
		opts.Workflow = name
		if err := runLocalFixture(opts); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	return &opts, invoke
}

func TestPostgresParamLocalFixtures(t *testing.T) {
	settings, db := parameterDB(t)
	opts, invoke := paramFixtures(t, settings)
	opts.Inputs.DryRun = true
	invoke("set")
	var empty bool
	if err := db.QueryRow(`SELECT to_regclass('public.params') IS NULL`).Scan(&empty); err != nil || !empty {
		t.Fatalf("dry run touched the database: %v", err)
	}
	opts.Inputs.DryRun = false
	opts.Save = t.TempDir()
	invoke("parallel_set")
	var valid bool
	if err := db.QueryRow(`SELECT count(*)=2 AND bool_and(site_id=0 AND value_type=0 AND value::json->>'value'='value'||right(key,1)
		AND created_at<updated_at) FROM public.params`).Scan(&valid); err != nil || !valid {
		t.Fatalf("expected two updated string records at site 0: %v", err)
	}
	if _, err := db.Exec(`UPDATE public.params SET updated_at=now()-interval '7776001 seconds' WHERE key='key1';
		INSERT INTO public.params VALUES ('key1','{"value":"other"}',0,1,now(),now())`); err != nil {
		t.Fatal(err)
	}
	invoke("get")
	out := filepath.Join(opts.Project, "out")
	checkEffects(t, out, " value2\n")
	invoke("set")
	invoke("parallel_get")
	checkEffects(t, out, "value1 value2\n")
	// The database clock is stable within a transaction, including at the
	// exact inclusive TTL boundary. Use seconds, not calendar days.
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE public.params SET updated_at=now()-interval '7776000 seconds' WHERE site_id=0`); err != nil {
		t.Fatal(err)
	}
	store, err := getParam(t.Context(), tx, "key1", "dest", &config.Object{})
	if err != nil || store.Get("dest") != "value1" {
		t.Fatalf("value at TTL boundary: %+v, %v", store, err)
	}
}

func TestPostgresParamStoreAndRecovery(t *testing.T) {
	settings := directorySettings(t)
	params, db := parameterDB(t)
	settings.ParamServer = params
	out := filepath.Join(t.TempDir(), "effects")
	body := fmt.Appendf(nil, `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}}`, out)
	var attempt attemptInfo
	var rows []run.TaskState
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", `_export: {inherited: outer}
+save:
  _export: {inside: inner}
  param_set>:
  k: ${inherited}-${inside}
  count: 123
  flag: false
  empty: null
  _retry: 2
+get:
  param_get>:
  k: seen
  count: n
  flag: on_off
  empty: unset
  inherited: absent
  missing: value.with.dot
  _check: {sh>: 'echo "${seen}:$n:$on_off:$unset:$absent" >> "$out"'}
+finish: {sh>: 'echo "$seen" >> "$out"'}
`)
		attempt = decode[attemptInfo](t, f.request("attempts", body), 200)
		f.finished(t, attempt, true)
		rows = f.taskRows(t, attempt.ID)
		store := rows[2].Store
		if len(rows[1].Store.Fields) != 0 || len(store.Fields) != 6 || store.Get("value.with.dot") != "" || store.Get("n") != "123" || store.Get("on_off") != "false" {
			t.Fatalf("unexpected stores: %+v", rows)
		}
	})
	const trace = "outer-inner:123:false::\nouter-inner\n"
	checkEffects(t, out, trace)
	var keys string
	if err := db.QueryRow(`SELECT string_agg(key,',' ORDER BY key) FROM public.params`).Scan(&keys); err != nil || keys != "_retry,count,flag,k" {
		t.Fatalf("wrong local keys: %s, %v", keys, err)
	}
	if _, err := db.Exec(`UPDATE public.params SET value='{"value":"edited"}' WHERE key='k'`); err != nil {
		t.Fatal(err)
	}
	planned, _ := forkTask(t, settings, rows, "+job+get", "planned")
	changed := planned
	changed.ParamServer = maps.Clone(params)
	changed.ParamServer["database"] = "other"
	refuseStore(t, changed, "param_server")
	// Password rotation must not prevent replay or require a new lookup.
	planned.ParamServer = maps.Clone(params)
	planned.ParamServer["password"] = "rotated"
	for range 2 {
		withStore(t, planned, func(f fixture) { f.finished(t, attempt, true) })
	}
	for _, name := range []string{"+job+save", "+job+get"} {
		cut, index := forkTask(t, settings, rows, name, "running")
		for range 2 {
			withStore(t, cut, func(f fixture) {
				f.finished(t, attempt, false)
				task := f.taskRows(t, attempt.ID)[index]
				if task.State != "error" || task.Error.Get("code") != "OUTCOME_UNKNOWN" || task.StateParams.Count != 0 {
					t.Fatalf("replayed unresolved operation: %+v", task)
				}
				decode[apiError](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"again","resume":{"attemptId":"1","mode":"failed"}}`)), 400)
			})
		}
	}
	checkEffects(t, out, trace+trace)
	var value string
	if err := db.QueryRow(`SELECT value FROM public.params WHERE key='k'`).Scan(&value); err != nil || value != `{"value":"edited"}` {
		t.Fatalf("write replayed: %s, %v", value, err)
	}
}

func TestPostgresParamCanceledLogin(t *testing.T) {
	// Accept the PostgreSQL startup message but never answer it. Cancel
	// after the TCP dial, while lib/pq is waiting for authentication.
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	p, err := newParamServer(map[string]string{
		"type": "postgresql", "host": "127.0.0.1", "port": fmt.Sprint(listener.Addr().(*net.TCPAddr).Port),
		"database": "fixture", "user": "fixture", "loginTimeout": "10",
	}, config.ServiceAccess{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.db.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		conn, err := p.checkout(ctx)
		if err == nil {
			conn.Close()
		}
		done <- err
	}()
	listener.SetDeadline(time.Now().Add(3 * time.Second))
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	var first [1]byte
	if _, err := peer.Read(first[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("checkout succeeded without a login response")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("checkout waited for the login timeout after cancellation")
	}
}

func TestPostgresParamTransactionFailures(t *testing.T) {
	settings := directorySettings(t)
	params, db := parameterDB(t)
	settings.ParamServer = params
	params["maximumPoolSize"] = "1"
	withStore(t, settings, func(f fixture) {
		runJob := func(project, flow string, success bool) run.TaskState {
			t.Helper()
			id := f.push(t, project, "v1", flow+"+after: {echo>: done}\n")
			body := fmt.Sprintf(`{"workflowId":"%s","sessionTime":"2016-01-01T00:00:00Z","params":{}}`, id)
			a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
			f.finished(t, a, success)
			rows := f.taskRows(t, a.ID)
			if !success && (len(rows[1].Store.Fields) != 0 || rows[2].State != "blocked") {
				t.Fatalf("failed operation published a result: %+v", rows)
			}
			return rows[1]
		}
		if _, err := db.Exec(`CREATE TABLE public.unrelated(id int)`); err != nil {
			t.Fatal(err)
		}
		row := runJob("foreign", "+op: {param_set>: null, wrong: value}\n", false)
		if !strings.Contains(fmt.Sprint(row.Error.Get("message")), "dedicated") {
			t.Fatal(row.Error)
		}
		if _, err := db.Exec(`DROP TABLE public.unrelated; CREATE TABLE public.params(key text)`); err != nil {
			t.Fatal(err)
		}
		row = runJob("incompatible", "+op: {param_get>: null, wrong: dest}\n", false)
		if !strings.Contains(fmt.Sprint(row.Error.Get("message")), "incompatible") {
			t.Fatal(row.Error)
		}
		if _, err := db.Exec(`DROP TABLE public.params`); err != nil {
			t.Fatal(err)
		}
		runJob("save", "+op: {param_set>: null, k: original}\n", true)
		// Kill the one idle worker connection, not the observer. The next
		// task has no _retry and must still see the committed value.
		var pid int
		var terminated bool
		if err := db.QueryRow(`SELECT pid, pg_terminate_backend(pid) FROM pg_stat_activity
			WHERE datname=current_database() AND pid<>pg_backend_pid() AND state='idle'`).Scan(&pid, &terminated); err != nil || !terminated {
			t.Fatalf("terminating idle worker: %v", err)
		}
		awaitState(t, func() bool {
			var gone bool
			if err := db.QueryRow(`SELECT NOT EXISTS (SELECT FROM pg_stat_activity WHERE pid=$1)`, pid).Scan(&gone); err != nil {
				t.Fatal(err)
			}
			return gone
		})
		row = runJob("reconnect", "+op: {param_get>: null, k: saved}\n", true)
		if row.Store.Get("saved") != "original" || row.StateParams.Count != 0 {
			t.Fatalf("stale connection affected lookup: %+v", row)
		}
		row = runJob("rollback", "+op: {param_set>: null, k: overwritten, partial: 1, bad: [1], _retry: 1}\n", false)
		if row.StateParams.Count != 1 {
			t.Fatal(row.StateParams)
		}
		runJob("empty", "+op: {param_get>: null}\n", false)
		if _, err := db.Exec(`INSERT INTO public.params VALUES ('bad','invalid',0,0,now(),now()),
			('invalid','{"value":1}',9,0,now(),now()), ('nil','{"value":null}',0,0,now(),now()), ('bare','{}',0,0,now(),now())`); err != nil {
			t.Fatal(err)
		}
		runJob("json", "+op: {param_get>: null, k: valid, bad: dest}\n", false)
		runJob("type", "+op: {param_get>: null, invalid: dest}\n", false)
		runJob("reserved", "+op: {param_get>: null, k: _command}\n", false)
		row = runJob("recover", "+op: {param_get>: null, k: saved, partial: missing, nil: explicit, bare: absent}\n", true)
		if row.Store.Get("saved") != "original" || row.Store.Get("missing") != "" || !row.Store.Has("explicit") || row.Store.Get("explicit") != nil || row.Store.Has("absent") {
			t.Fatalf("partial write or wrong null/missing semantics: %+v", row.Store)
		}
	})
}
