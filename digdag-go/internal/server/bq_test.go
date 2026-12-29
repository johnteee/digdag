package server

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

func TestBigQueryOptions(t *testing.T) {
	var all config.Object
	if err := all.UnmarshalJSON([]byte(`{"dataset":"shared:sample","use_legacy_sql":true,"use_query_cache":false,"allow_large_results":true,"flatten_results":false,"maximum_billing_tier":"2","table_definitions":{"x":{"sourceFormat":"CSV"}},"user_defined_function_resources":[{"inlineCode":"js"}]}`)); err != nil {
		t.Fatal(err)
	}
	for dest, want := range map[string]string{"output": "shared:sample.output", "other.part$20241231": "shared:other.part$20241231", "third:out": "third:sample.out", "third:d.t": "third:d.t"} {
		all.Set("destination_table", dest)
		q, err := bqQuery(&all, "SELECT 1", "billing")
		if err != nil {
			t.Fatal(err)
		}
		ref := q["destinationTable"].(map[string]string)
		if ref["projectId"]+":"+ref["datasetId"]+"."+ref["tableId"] != want || q["defaultDataset"].(map[string]string)["projectId"] != "shared" ||
			q["useLegacySql"] != true || q["flattenResults"] != false || q["useQueryCache"] != false || q["allowLargeResults"] != true || q["maximumBillingTier"] != int64(2) ||
			q["tableDefinitions"].(*config.Object).Get("x").(*config.Object).Get("sourceFormat") != "CSV" || q["userDefinedFunctionResources"].([]any)[0].(*config.Object).Get("inlineCode") != "js" {
			t.Fatalf("%s: unexpected query: %v", dest, q)
		}
	}
	for _, rejected := range []string{`{"destination_table":"t"}`, `{"destination_table":"d.t$2024"}`, `{"dataset":"a.b"}`, `{"maximum_billing_tier":"PRIVATE"}`, `{"maximum_bytes_billed":123}`, `{"endpoint":"PRIVATE"}`, `{"credential":"PRIVATE"}`, `{"table_definitions":{"x":false}}`, `{"user_defined_function_resources":[null]}`} {
		if err := all.UnmarshalJSON([]byte(rejected)); err != nil {
			t.Fatal(err)
		}
		if _, err := bqQuery(&all, "SELECT 1", "billing"); err == nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("unsafe option: %s, %v", rejected, err)
		}
	}
}

func TestBigQueryScope(t *testing.T) {
	credential, pub := gcsTestCredentials(t)
	if _, err := newGoogleAuth("https://storage.googleapis.com", credential, bqScope); err == nil {
		t.Fatal("accepted a storage origin for a query")
	}
	auth, err := newGoogleAuth("https://bigquery.googleapis.com", credential, bqScope)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	auth.client = &http.Client{Transport: gcsAuthTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		checkGCSAssertion(t, pub, req, "https://oauth2.googleapis.com/token", "https://www.googleapis.com/auth/bigquery")
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"PRIVATE","token_type":"Bearer","expires_in":3600}`))}, nil
	})}
	for _, uri := range []string{"https://storage.googleapis.com/bigquery/v2/projects/p/jobs", "https://bigquery.googleapis.com/storage/v1/b/x/o/y"} {
		r, _ := http.NewRequest("GET", uri, nil)
		if auth.authorize(r) == nil || calls != 0 || r.Header.Get("Authorization") != "" {
			t.Fatal("cross-purpose grant")
		}
	}
	r, _ := http.NewRequest("POST", "https://bigquery.googleapis.com/bigquery/v2/projects/p/jobs", nil)
	if err := auth.authorize(r); err != nil || calls != 1 || r.Header.Get("Authorization") != "Bearer PRIVATE" {
		t.Fatal("query authorization failed")
	}
	if _, err := auth.signURL("bucket", "object", time.Minute); err == nil {
		t.Fatal("query credentials signed a storage URL")
	}
}

func TestBigQueryReceipts(t *testing.T) {
	const ref = `"jobReference":{"projectId":"fixture","jobId":"job"}`
	const done = `{"status":{"state":"DONE"},` + ref + `}`
	const failed = `{"status":{"state":"DONE","errorResult":{"message":"PRIVATE"}},` + ref + `}`
	for _, tc := range []struct {
		name           string
		insert         bool
		code           int
		response, want string
	}{
		{"conflict", true, 409, "PRIVATE", "unknown"}, {"lost", true, 503, "PRIVATE", "unknown"},
		{"denied", true, 403, "PRIVATE", "rejected"}, {"redirect", true, 307, "", "unknown"},
		{"wrong receipt", true, 200, strings.Replace(done, `"job"`, `"other"`, 1), "unknown"},
		{"insert error", true, 200, failed, "failed"}, {"missing", false, 404, "", "unknown"},
		{"denied status", false, 403, "", "unknown"}, {"transient", false, 429, "", "transient"},
		{"malformed", false, 200, `{`, "unknown"}, {"status error", false, 200, failed, "failed"},
		{"reflected id", false, 200, `{"id":"PRIVATE",` + done[1:], "unknown"},
		{"missing id", false, 200, done, "empty"}, {"wrong project", false, 200, strings.Replace(done, "fixture", "another", 1), "unknown"},
		{"pending", false, 200, strings.Replace(done, "DONE", "PENDING", 1), "wait"}, {"running", false, 200, strings.Replace(done, "DONE", "RUNNING", 1), "wait"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				io.WriteString(w, tc.response)
			}))
			defer front.Close()
			auth := &googleAuth{host: strings.TrimPrefix(front.URL, "https://"), scope: bqScope, token: "PRIVATE", expires: time.Now().Add(time.Hour), client: front.Client()}
			state := run.PollState{JobID: "job", Job: &run.BQState{Submitted: !tc.insert}}
			var body []byte
			if tc.insert {
				body = []byte(`{}`)
			}
			store, next, err := bqRequest(t.Context(), auth, "fixture", front.URL+"/bigquery/v2/projects/fixture/jobs", state, body)
			if strings.Contains(fmt.Sprint(err), "PRIVATE") {
				t.Fatal("response leaked")
			}
			switch tc.want {
			case "unknown":
				if !errors.Is(err, run.ErrUnknown) || next != nil || store != nil {
					t.Fatalf("unsafe result: %v %v %v", store, next, err)
				}
			case "rejected":
				if err == nil || !strings.Contains(err.Error(), "403") || errors.Is(err, run.ErrUnknown) {
					t.Fatalf("unexpected rejection: %v", err)
				}
			case "failed":
				if err != nil || store != nil || next == nil || !next.State.Job.Failed || !next.State.Job.Submitted {
					t.Fatal("lost terminal failure")
				}
			case "empty":
				if err != nil || next != nil || store == nil || len(store.Get("bq").(*config.Object).Fields) != 0 {
					t.Fatal("invented a job result")
				}
			case "transient":
				if next == nil || next.State.Transient != 1 || next.State.Interval != 1 || !next.State.Job.Submitted {
					t.Fatal("lost read retry")
				}
			case "wait":
				if next == nil || next.State.Retry != 1 || next.State.Interval != 5 || !next.State.Job.Submitted {
					t.Fatal("lost pending job")
				}
			}
		})
	}
}

func TestBigQueryFailureBoundaries(t *testing.T) {
	if !cloudTLSChild(t) {
		return
	}
	var posts, gets atomic.Int32
	var mode atomic.Value
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"PRIVATE-token","expires_in":3600,"token_type":"Bearer"}`)
			return
		}
		var job struct {
			JobReference map[string]string `json:"jobReference"`
		}
		state := "PENDING"
		if r.Method == "POST" {
			posts.Add(1)
			if mode.Load() == "conflict" {
				http.Error(w, "PRIVATE", http.StatusConflict)
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&job); err != nil {
				t.Error(err)
				http.Error(w, "bad request", 400)
				return
			}
		} else {
			gets.Add(1)
			job.JobReference = map[string]string{"projectId": "test-project", "jobId": filepath.Base(r.URL.Path)}
			switch mode.Load() {
			case "missing":
				http.Error(w, "PRIVATE", http.StatusNotFound)
				return
			case "timeout":
				state = "RUNNING"
			default:
				state = "DONE"
			}
		}
		status := map[string]any{"state": state}
		if state == "DONE" {
			status["errorResult"] = map[string]string{"message": "PRIVATE"}
		}
		json.NewEncoder(w).Encode(map[string]any{"jobReference": job.JobReference, "status": status})
	}))
	defer front.Close()
	roots := x509.NewCertPool()
	roots.AddCert(front.Certificate())
	x509.SetFallbackRoots(roots)
	cred, _ := gcsTestCredentials(t)
	for _, tc := range []struct {
		name                 string
		posts, gets, retries int32
		unknown              bool
	}{
		{"disabled", 0, 0, 1, false}, {"no-key", 0, 0, 1, false}, {"conflict", 1, 0, 0, true},
		{"missing", 1, 1, 0, true}, {"failed", 1, 1, 1, false}, {"timeout", 1, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode.Store(tc.name)
			posts.Store(0)
			gets.Store(0)
			settings := directorySettings(t)
			settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
			settings.GCSWait = front.URL
			if tc.name != "disabled" {
				settings.BQ = front.URL
			}
			withStore(t, settings, func(f fixture) {
				f.push(t, "demo", "v1", "+query: {bq>: {data: 'SELECT 1'}, _retry: 1}\n+after: {echo>: wrong}\n")
				if tc.name != "no-key" {
					data, _ := json.Marshal(map[string]string{"value": string(cred)})
					decode[secretInfo](t, f.request("projects/1/secrets/gcp.credential", data), 200)
				}
				a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
				if tc.name == "timeout" {
					awaitState(t, func() bool {
						row := f.taskRows(t, a.ID)[1]
						return row.State == "retry_waiting" && row.StateParams.PollState != nil && row.StateParams.Retry == 1
					})
					f.kill(t, a.ID)
				}
				f.finished(t, a, false)
				rows := f.taskRows(t, a.ID)
				raw, _ := json.Marshal(rows)
				if bytes.Contains(raw, []byte("PRIVATE")) || (rows[1].Error.Get("code") == "OUTCOME_UNKNOWN") != tc.unknown ||
					rows[1].StateParams.Count != int(tc.retries) || rows[2].State == "success" || posts.Load() != tc.posts || gets.Load() != tc.gets {
					t.Fatalf("unsafe result: state=%s retries=%d POST=%d GET=%d", rows[1].State, rows[1].StateParams.Count, posts.Load(), gets.Load())
				}
			})
		})
	}
}

func TestBigQueryActionIsolation(t *testing.T) {
	// Even an otherwise valid query endpoint and project credential must not
	// authorize a sibling operation. No token request may leave the process.
	front := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unauthorized operation contacted the service")
	}))
	defer front.Close()
	for _, op := range []string{"bq_load", "bq_extract", "bq_ddl"} {
		s := server{settings: config.Settings{BQ: front.URL, BQActions: map[string]bool{"bq_load": op != "bq_load", "bq_extract": op != "bq_extract", "bq_ddl": op != "bq_ddl"}}}
		_, _, err := s.runBQ(t.Context(), nil, run.BQTask{Operator: op})
		if err == nil || !strings.Contains(err.Error(), "config.bq."+strings.TrimPrefix(op, "bq_")+".enabled=true") {
			t.Errorf("%s accepted another operation's grant: %v", op, err)
		}
	}
}

func TestBigQueryTransferRecovery(t *testing.T) {
	if !cloudTLSChild(t) {
		return
	}
	var posts, reads atomic.Int32
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"PRIVATE-bearer","expires_in":3600,"token_type":"Bearer"}`)
			return
		}
		const jobs = "/bigquery/v2/projects/test-project/jobs"
		if r.Header.Get("Authorization") != "Bearer PRIVATE-bearer" {
			t.Error("missing bearer")
		}
		if r.Method == "POST" {
			posts.Add(1)
			var job struct {
				JobReference  struct{ JobID, ProjectID string }
				Configuration struct {
					Load struct {
						SourceUris []string
						Schema     struct{ Fields []struct{ Name, Type string } }
					}
					Extract struct{ DestinationUris []string }
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&job); err != nil || r.URL.Path != jobs || job.JobReference.ProjectID != "test-project" {
				t.Error("invalid transfer request")
				w.WriteHeader(400)
				return
			}
			load, extract := job.Configuration.Load, job.Configuration.Extract
			if len(load.SourceUris) != 0 {
				if load.SourceUris[0] != "gs://input/data.csv" || len(load.Schema.Fields) != 1 || load.Schema.Fields[0].Name != "amount" || load.Schema.Fields[0].Type != "STRING" {
					t.Error("missing or unrendered schema")
				}
			} else if len(extract.DestinationUris) != 1 || extract.DestinationUris[0] != "gs://output/result.csv" {
				t.Error("missing extract destination")
			}
			fmt.Fprintf(w, `{"jobReference":{"projectId":"test-project","jobId":%q},"status":{"state":"PENDING"}}`, job.JobReference.JobID)
			return
		}
		reads.Add(1)
		jobID := strings.TrimPrefix(r.URL.Path, jobs+"/")
		if r.Method != "GET" || !strings.HasPrefix(jobID, "digdag_") {
			t.Error("unexpected polling request")
		}
		fmt.Fprintf(w, `{"id":"test-project:%s","jobReference":{"projectId":"test-project","jobId":%q},"status":{"state":"DONE"}}`, jobID, jobID)
	}))
	defer front.Close()
	roots := x509.NewCertPool()
	roots.AddCert(front.Certificate())
	x509.SetFallbackRoots(roots)
	cred, _ := gcsTestCredentials(t)
	secret, _ := json.Marshal(map[string]string{"value": string(cred)})
	for _, tc := range []struct{ name, op, task, schema string }{
		{"yaml", "bq_load", "bq_load>: gs://input/data.csv\n  schema: schema.yml\n  destination_table: events", "fields: [{name: '${column}', type: STRING}]"},
		{"json", "bq_load", "bq_load>: gs://input/data.csv\n  schema: schema.json\n  destination_table: events", `{"fields":[{"name":"${column}","type":"STRING"}]}`},
		{"extract", "bq_extract", "bq_extract>: events\n  destination: [gs://output/result.csv]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts.Store(0)
			reads.Store(0)
			settings := directorySettings(t)
			settings.BQ, settings.EncryptionKey = front.URL, "AAAAAAAAAAAAAAAAAAAAAA=="
			settings.BQActions = map[string]bool{tc.op: true}
			var a attemptInfo
			withStore(t, settings, func(f fixture) {
				dir := t.TempDir()
				flow := "_export: {bq: {dataset: sample}, column: amount}\n+transfer:\n  " + tc.task + "\n  _retry: 1\n"
				if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte(flow), 0600); err != nil {
					t.Fatal(err)
				}
				if tc.schema != "" {
					name := "schema.yml"
					if tc.name == "json" {
						name = "schema.json"
					}
					if err := os.WriteFile(filepath.Join(dir, name), []byte(tc.schema), 0600); err != nil {
						t.Fatal(err)
					}
				}
				data, err := pack(dir)
				if err != nil {
					t.Fatal(err)
				}
				decode[projectInfo](t, f.request("projects?project=demo&revision=one", data), 200)
				decode[secretInfo](t, f.request("projects/1/secrets/gcp.credential", secret), 200)
				a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
				f.finished(t, a, true)
				row := f.taskRows(t, a.ID)[1]
				bq, err := row.Store.Nested("bq")
				if err != nil || bq == nil || bq.Get("last_job_id") != "test-project:"+row.StateParams.JobID || bq.Get("last_job_id") != bq.Get("last_jobid") {
					t.Error("transfer did not publish both job IDs")
				}
			})
			cut := func(n int) config.Settings {
				return forkHistory(t, settings, func(c change) bool {
					if c.Task != nil && c.Task.Event.Index == 1 && c.Task.Event.State == "running" {
						n--
						return n == 0
					}
					return false
				})
			}
			withStore(t, cut(2), func(f fixture) {
				f.finished(t, a, false)
				if f.taskRows(t, a.ID)[1].Error.Get("code") != "OUTCOME_UNKNOWN" {
					t.Error("uncertain insert was retryable")
				}
			})
			pending := cut(3)
			revoked := pending
			revoked.BQActions = nil
			refuseStore(t, revoked, "service endpoint policy")
			withStore(t, pending, func(f fixture) { f.finished(t, a, true) })
			if posts.Load() != 1 || reads.Load() != 2 {
				t.Errorf("POST %d GET %d", posts.Load(), reads.Load())
			}
		})
	}
}

func TestBigQueryTLSAndRecovery(t *testing.T) {
	if !cloudTLSChild(t) {
		return
	}
	const jobs = "/bigquery/v2/projects/jobs-1/jobs"
	var posts, reads atomic.Int32
	var jobID atomic.Value
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"PRIVATE-bearer","expires_in":3600,"token_type":"Bearer"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer PRIVATE-bearer" {
			t.Error("missing bearer")
		}
		if r.Method == "POST" {
			posts.Add(1)
			var request struct {
				JobReference  struct{ JobID, ProjectID, Location string }
				Configuration struct {
					Query struct {
						Query, Priority  string
						UseLegacySQL     bool
						DestinationTable struct{ DatasetID, ProjectID, TableID string }
					}
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			id, q := request.JobReference, request.Configuration.Query
			if r.URL.RequestURI() != jobs || id.Location != "" || id.ProjectID != "jobs-1" || !strings.HasPrefix(id.JobID, "digdag_s0_p_demo_w_job_t_2_a_1_") || q.Query != "SELECT 42" || q.Priority != "BATCH" || q.UseLegacySQL || q.DestinationTable.ProjectID != "data" || q.DestinationTable.DatasetID != "samples" || q.DestinationTable.TableID != "output" {
				t.Errorf("unexpected job: %+v", request)
			}
			jobID.Store(id.JobID)
			fmt.Fprintf(w, `{"jobReference":{"projectId":"jobs-1","jobId":%q},"status":{"state":"PENDING"}}`, id.JobID)
			return
		}
		id, _ := jobID.Load().(string)
		if r.Method != "GET" || r.URL.RequestURI() != jobs+"/"+id+"?location=asia-northeast1" {
			t.Errorf("wrong status request: %s", r.URL.RequestURI())
		}
		if reads.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		fmt.Fprintf(w, `{"id":"jobs-1:asia-northeast1.%s","jobReference":{"projectId":"jobs-1","jobId":%q,"location":"asia-northeast1"},"status":{"state":"DONE"}}`, id, id)
	}))
	defer front.Close()
	roots := x509.NewCertPool()
	roots.AddCert(front.Certificate())
	x509.SetFallbackRoots(roots)
	settings := directorySettings(t)
	settings.BQ, settings.EncryptionKey = front.URL, "AAAAAAAAAAAAAAAAAAAAAA=="
	cred, _ := gcsTestCredentials(t)
	set := func(f fixture, key, value string) {
		t.Helper()
		data, _ := json.Marshal(map[string]string{"value": value})
		decode[secretInfo](t, f.request("projects/1/secrets/gcp."+key, data), 200)
	}
	out := filepath.Join(t.TempDir(), "trace")
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", fmt.Sprintf(`_export:
  bq: {dataset: 'data:samples', priority: BATCH, last_jobid: stale}
+sql:
  bq>: {data: 'SELECT ${n}'}
  location: asia-northeast1
  destination_table: output
  _retry: 1
+save:
  sh>: echo '${bq.last_job_id} ${bq.last_jobid} ${bq.dataset}' >> %q
`, out))
		set(f, "credential", string(cred))
		set(f, "project", "jobs-1")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"n":42}}`)), 200)
		f.finished(t, a, true)
		rows := f.taskRows(t, a.ID)
		p := rows[1].StateParams.PollState
		if p == nil || p.Job != nil || p.JobID != jobID.Load() || rows[1].StateParams.Count != 0 {
			t.Fatal("public history lost the job ID or exposed a private binding")
		}
	})
	id := "jobs-1:asia-northeast1." + jobID.Load().(string)
	line := id + " " + id + " data:samples\n"
	checkEffects(t, out, line)
	data, err := os.ReadFile(filepath.Join(settings.DatabaseDir, logName))
	if err != nil || bytes.Contains(data, []byte("PRIVATE")) || bytes.Contains(data, []byte("signer@example.invalid")) {
		t.Fatal("missing or unprotected journal")
	}
	cutRunning := func(n int) config.Settings {
		return forkHistory(t, settings, func(c change) bool {
			if c.Task != nil && c.Task.Event.Index == 1 && c.Task.Event.State == "running" {
				n--
				return n == 0
			}
			return false
		})
	}
	unknown := func(f fixture) {
		f.finished(t, a, false)
		if f.taskRows(t, a.ID)[1].Error.Get("code") != "OUTCOME_UNKNOWN" {
			t.Fatal("unresolved effect was retryable")
		}
	}
	// The second dispatch may have inserted. The third can only be a read.
	withStore(t, cutRunning(2), unknown)
	waiting := cutRunning(3)
	changed := waiting
	changed.BQ = ""
	refuseStore(t, changed, "service endpoint policy")
	changed = waiting
	changed.BQActions = map[string]bool{"bq_load": true}
	refuseStore(t, changed, "service endpoint policy")
	withStore(t, waiting, func(f fixture) { f.finished(t, a, true) })
	checkEffects(t, out, line+line)
	rotated := cutRunning(3)
	rotated.DisableExecutor = true
	withStore(t, rotated, func(f fixture) { set(f, "project", "different") })
	rotated.DisableExecutor = false
	withStore(t, rotated, unknown)
	if posts.Load() != 1 || reads.Load() != 3 {
		t.Fatalf("inserted %d, checked %d", posts.Load(), reads.Load())
	}
}
