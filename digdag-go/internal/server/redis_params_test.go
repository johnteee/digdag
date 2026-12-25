package server

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

// Start a private instance. Never accept a test endpoint or clear an
// existing key space. The observer is independent of the task connections.
func temporaryRedis(t *testing.T) (map[string]string, redis.Conn) {
	t.Helper()
	bin := os.Getenv("DIGDAG_TEST_REDIS_BIN")
	if bin == "" {
		t.Skip("set DIGDAG_TEST_REDIS_BIN to run the private Redis test")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	password := rand.Text()
	cmd := exec.Command(filepath.Join(bin, "redis-server"), "-")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"HOME=" + cmd.Dir, "PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
	cmd.Stdin = strings.NewReader("bind 127.0.0.1\nport " + port + "\nsave \"\"\nappendonly no\nrequirepass " + password + "\n")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	var c redis.Conn
	awaitState(t, func() bool {
		c, err = redis.Dial("tcp", "127.0.0.1:"+port, redis.DialPassword(password),
			redis.DialConnectTimeout(time.Second), redis.DialReadTimeout(time.Second), redis.DialWriteTimeout(time.Second))
		return err == nil
	})
	t.Cleanup(func() { c.Close() })
	info, err := redis.String(c.Do("INFO", "server"))
	if err != nil || !strings.Contains(info, fmt.Sprintf("\r\nprocess_id:%d\r\n", cmd.Process.Pid)) {
		t.Fatal("could not identify private Redis server")
	}
	return map[string]string{"type": "redis", "host": "127.0.0.1", "port": port, "password": password}, c
}

func TestRedisParamLocalFixtures(t *testing.T) {
	settings, db := temporaryRedis(t)
	opts, invoke := paramFixtures(t, settings)
	opts.Inputs.DryRun = true
	invoke("set")
	if n, err := redis.Int(db.Do("DBSIZE")); err != nil || n != 0 {
		t.Fatalf("dry run: %d keys, %v", n, err)
	}
	opts.Inputs.DryRun = false
	opts.Save = t.TempDir()
	for _, name := range []string{"set", "parallel_set"} {
		invoke(name)
		if n, err := redis.Int(db.Do("DBSIZE")); err != nil || n != 2 {
			t.Fatalf("%s: %d keys, %v", name, n, err)
		}
		for _, suffix := range []string{"1", "2"} {
			key := "0:key" + suffix
			want := `{"value_type":0,"value":{"value":"value` + suffix + `"}}`
			if got, err := redis.String(db.Do("GET", key)); err != nil || got != want {
				t.Fatalf("%s: %s = %q, %v", name, key, got, err)
			}
			if ttl, err := redis.Int(db.Do("TTL", key)); err != nil || ttl <= 89*86400 || ttl > 90*86400 {
				t.Fatalf("%s: %s TTL %d, %v", name, key, ttl, err)
			}
			if _, err := db.Do("EXPIRE", key, 60); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Do("PEXPIREAT", "0:key1", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Do("SET", "1:key1", `{"value_type":0,"value":{"value":"other"}}`); err != nil {
		t.Fatal(err)
	}
	invoke("get")
	out := filepath.Join(opts.Project, "out")
	checkEffects(t, out, " value2\n")
	// External records can have a different member order and no expiry.
	if _, err := db.Do("SET", "0:key1", `{"value":{"value":"value1"}, "value_type":0}`); err != nil {
		t.Fatal(err)
	}
	invoke("parallel_get")
	checkEffects(t, out, "value1 value2\n")
}

func TestRedisParamStoreAndRecovery(t *testing.T) {
	params, db := temporaryRedis(t)
	settings := directorySettings(t)
	settings.ParamServer = params
	out := filepath.Join(t.TempDir(), "out")
	var rows []run.TaskState
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", `_export: {outer: original}
+save: {param_set>: null, k: '${outer}', _retry: 2, skip: null}
+get:
  param_get>:
  k: seen
  outer: not_saved
  _check: {sh>: 'echo "$seen:$not_saved" >> "$out"'}
`)
		body := fmt.Appendf(nil, `{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}}`, out)
		a = decode[attemptInfo](t, f.request("attempts", body), 200)
		f.finished(t, a, true)
		rows = f.taskRows(t, a.ID)
		if rows[2].Store.Get("seen") != "original" || rows[2].Store.Get("not_saved") != "" {
			t.Fatalf("unexpected stored results: %+v", rows[2].Store)
		}
	})
	checkEffects(t, out, "original:\n")
	if keys, err := redis.Int(db.Do("EXISTS", "0:_retry", "0:skip", "0:outer")); err != nil || keys != 1 {
		t.Fatalf("wrong local keys: %d, %v", keys, err)
	}
	if v, err := redis.String(db.Do("GET", "0:_retry")); err != nil || v != `{"value_type":0,"value":{"value":"2"}}` {
		t.Fatalf("scalar retry: %q, %v", v, err)
	}
	if _, err := db.Do("SET", "0:k", "changed"); err != nil {
		t.Fatal(err)
	}
	planned, _ := forkTask(t, settings, rows, "+job+get", "planned")
	planned.ParamServer = maps.Clone(params)
	planned.ParamServer["ssl"] = "true"
	refuseStore(t, planned, "param_server")
	delete(planned.ParamServer, "ssl")
	planned.ParamServer["password"] = rand.Text()
	withStore(t, planned, func(f fixture) { f.finished(t, a, true) })
	for _, name := range []string{"+job+save", "+job+get"} {
		cut, index := forkTask(t, settings, rows, name, "running")
		for range 2 {
			withStore(t, cut, func(f fixture) {
				f.finished(t, a, false)
				task := f.taskRows(t, a.ID)[index]
				if task.State != "error" || task.Error.Get("code") != "OUTCOME_UNKNOWN" || task.StateParams.Count != 0 {
					t.Fatalf("unresolved Redis operation: %+v", task)
				}
			})
		}
	}
	checkEffects(t, out, "original:\noriginal:\n")
	if v, err := redis.String(db.Do("GET", "0:k")); err != nil || v != "changed" {
		t.Fatalf("write replayed: %q, %v", v, err)
	}
}

func TestRedisParamTransactionFailures(t *testing.T) {
	params, db := temporaryRedis(t)
	settings := directorySettings(t)
	settings.ParamServer = params
	withStore(t, settings, func(f fixture) {
		job := func(project, op string, success bool) run.TaskState {
			t.Helper()
			id := f.push(t, project, "v1", "+op: {"+op+"}\n+after: {echo>: done}\n")
			body := fmt.Appendf(nil, `{"workflowId":"%s","sessionTime":"2016-01-01T00:00:00Z","params":{}}`, id)
			a := decode[attemptInfo](t, f.request("attempts", body), 200)
			f.finished(t, a, success)
			rows := f.taskRows(t, a.ID)
			if !success && (len(rows[1].Store.Fields) != 0 || rows[2].State != "blocked") {
				t.Fatalf("published partial results: %+v", rows)
			}
			return rows[1]
		}
		job("save", "param_set>: null, k: original", true)
		row := job("bad", "param_set>: null, k: changed, leak: unsafe, invalid: [1], _retry: 1", false)
		if row.StateParams.Count != 1 {
			t.Fatalf("expected a pre-commit retry: %+v", row)
		}
		if _, err := db.Do("MSET", "0:explicit", `{"value_type":0,"value":{"value":null}}`,
			"0:absent", `{"value_type":0,"value":{}}`, "0:array", `{"value_type":"1","value":{"value":[123]}}`); err != nil {
			t.Fatal(err)
		}
		row = job("read", "param_get>: null, k: seen, leak: missing, explicit: n, absent: removed, array: a", true)
		store := row.Store
		if store.Get("seen") != "original" || store.Get("missing") != "" || !store.Has("n") || store.Get("n") != nil || store.Has("removed") || store.Get("a").([]any)[0] != int64(123) {
			t.Fatalf("partial write or incorrect store: %+v", store)
		}
		for i, raw := range []string{"not json", `{"value":{}}`, `{"value_type":0}`, `{"value_type":9,"value":{}}`,
			`{"value_type":0,"value":{},"value":{}}`, `{"value_type":0,"value":{}} true`} {
			if _, err := db.Do("SET", "0:broken", raw); err != nil {
				t.Fatal(err)
			}
			job("broken"+strconv.Itoa(i), "param_get>: null, k: valid, broken: result", false)
		}
		job("reserved", "param_get>: null, k: session_id", false)
		// A refused MULTI must never turn later SETEXs into plain writes.
		if _, err := db.Do("ACL", "SETUSER", "default", "-multi"); err != nil {
			t.Fatal(err)
		}
		job("refused", "param_set>: null, k: overwritten", false)
		if v, err := redis.String(db.Do("GET", "0:k")); err != nil || v != `{"value_type":0,"value":{"value":"original"}}` {
			t.Fatalf("write escaped rejected transaction: %q, %v", v, err)
		}
	})
}

func TestRedisParamExecOutcomes(t *testing.T) {
	const rejected = redis.Error("ERR private server detail")
	for _, tc := range []struct {
		reply   any
		err     error
		unknown bool
	}{
		{nil, io.ErrUnexpectedEOF, true},
		{nil, nil, true},
		{[]any{"OK"}, nil, true},
		{[]any{"OK", rejected}, nil, true},
		{[]any{rejected, "OK"}, nil, true},
		{[]any{rejected, rejected}, nil, false},
		{nil, rejected, false},
	} {
		err := redisCommitResult(2, tc.reply, tc.err)
		if err == nil || errors.Is(err, run.ErrUnknown) != tc.unknown || strings.Contains(err.Error(), "private") {
			t.Fatalf("EXEC %v (%v) should fail with unknown=%t: %v", tc.reply, tc.err, tc.unknown, err)
		}
	}
}
