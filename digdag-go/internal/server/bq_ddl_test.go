package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

type bqDDLRecord struct {
	method, uri, body string
}

func bqDDLParams(t *testing.T, src string) *config.Object {
	t.Helper()
	v, err := config.DecodeJSON(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	o, ok := v.(*config.Object)
	if !ok {
		t.Fatal("params must be an object")
	}
	return o
}

func bqDDLTestAuth(front *httptest.Server) *googleAuth {
	return &googleAuth{
		host:    strings.TrimPrefix(front.URL, "https://"),
		scope:   bqScope,
		ddl:     true,
		token:   "PRIVATE",
		expires: time.Now().Add(time.Hour),
		client:  front.Client(),
	}
}

// A full ordered run: exists checks, table listing with pagination, deletes,
// re-creates and inserts in Java's fixed order.
func TestBigQueryDDLOrder(t *testing.T) {
	var mu sync.Mutex
	var got []bqDDLRecord
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer PRIVATE" {
			t.Error("missing BigQuery authorization")
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, bqDDLRecord{r.Method, r.URL.RequestURI(), string(body)})
		mu.Unlock()
		base := "/bigquery/v2/projects/pj"
		switch {
		case r.Method == "GET" && r.URL.Path == base+"/datasets/gone":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == "GET" && r.URL.Path == base+"/datasets/full":
			io.WriteString(w, `{"datasetReference":{"projectId":"pj","datasetId":"full"}}`)
		case r.Method == "GET" && r.URL.Path == base+"/datasets/full/tables":
			switch r.URL.Query().Get("pageToken") {
			case "":
				io.WriteString(w, `{"tables":[{"tableReference":{"projectId":"pj","datasetId":"full","tableId":"x1"}}],"nextPageToken":"N2"}`)
			case "N2":
				io.WriteString(w, `{"tables":[{"tableReference":{"projectId":"pj","datasetId":"full","tableId":"x2"}}]}`)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case r.Method == "GET" && r.URL.Path == base+"/datasets/ed":
			io.WriteString(w, `{"datasetReference":{"projectId":"pj","datasetId":"ed"}}`)
		case r.Method == "GET" && r.URL.Path == base+"/datasets/ed/tables":
			io.WriteString(w, `{"tables":[]}`)
		case r.Method == "POST":
			w.Write(body)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer front.Close()

	params := bqDDLParams(t, `{
		"dataset": "d0",
		"delete_datasets": ["gone", "full"],
		"empty_datasets": [{"id": "ed", "friendly_name": "ED", "location": "US", "default_table_expiration": "7d", "labels": {"k": "v"}}],
		"create_datasets": ["cds"],
		"delete_tables": ["d0.t1"],
		"empty_tables": ["et"],
		"create_tables": [{"id": "ct", "expiration_time": "2017-01-02T01:02:03Z",
			"schema": {"fields": [
				{"name": "f1", "type": "DATE"},
				{"name": "r", "type": "RECORD", "mode": "REPEATED", "fields": [{"name": "nf", "type": "INTEGER"}]}]},
			"time_partitioning": {"type": "DAY", "field": "f1", "expirationMs": "3600000", "requirePartitionFilter": true}}]
	}`)
	if err := bqDDL(t.Context(), bqDDLTestAuth(front), front.URL, "pj", params); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()

	base := "/bigquery/v2/projects/pj"
	want := []bqDDLRecord{
		{"GET", base + "/datasets/gone", ""},
		{"GET", base + "/datasets/full", ""},
		{"GET", base + "/datasets/full/tables", ""},
		{"GET", base + "/datasets/full/tables?pageToken=N2", ""},
		{"DELETE", base + "/datasets/full/tables/x1", ""},
		{"DELETE", base + "/datasets/full/tables/x2", ""},
		{"DELETE", base + "/datasets/full", ""},
		{"GET", base + "/datasets/ed", ""},
		{"GET", base + "/datasets/ed/tables", ""},
		{"DELETE", base + "/datasets/ed", ""},
		{"POST", base + "/datasets", `{"datasetReference":{"datasetId":"ed","projectId":"pj"},"defaultTableExpirationMs":"604800000","friendlyName":"ED","labels":{"k":"v"},"location":"US"}`},
		{"POST", base + "/datasets", `{"datasetReference":{"datasetId":"cds","projectId":"pj"}}`},
		{"DELETE", base + "/datasets/d0/tables/t1", ""},
		{"DELETE", base + "/datasets/d0/tables/et", ""},
		{"POST", base + "/datasets/d0/tables", `{"tableReference":{"datasetId":"d0","projectId":"pj","tableId":"et"}}`},
		{"POST", base + "/datasets/d0/tables", `{"expirationTime":"1483318923000","schema":{"fields":[{"name":"f1","type":"DATE"},{"name":"r","type":"RECORD","mode":"REPEATED","fields":[{"name":"nf","type":"INTEGER"}]}]},"tableReference":{"datasetId":"d0","projectId":"pj","tableId":"ct"},"timePartitioning":{"expirationMs":"3600000","field":"f1","requirePartitionFilter":true,"type":"DAY"}}`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requests mismatch:\n got %v\nwant %v", got, want)
	}
}

// Validation happens before any effect: each bad batch must fail with zero
// requests sent.
func TestBigQueryDDLValidation(t *testing.T) {
	cases := []struct {
		name   string
		params string
		static bool // checkBQDDL alone must also reject
	}{
		{"unknown action", `{"delete_dataset":["x"]}`, true},
		{"object delete dataset", `{"delete_datasets":[{"id":"x"}]}`, true},
		{"object delete table", `{"delete_tables":[{"id":"x","dataset":"d"}]}`, true},
		{"cross project table", `{"delete_tables":["other:ds.t"]}`, false},
		{"cross project dataset", `{"delete_datasets":["other:ds"]}`, false},
		{"cross project default", `{"dataset":"other:d0","delete_tables":["t"]}`, false},
		{"partition decorator", `{"dataset":"d0","create_tables":["t$20240101"]}`, true},
		{"bad dataset charset", `{"create_datasets":[{"id":"a/b"}]}`, true},
		{"bad ref charset", `{"delete_datasets":["a/b"]}`, true},
		{"missing dataset", `{"delete_tables":["t"]}`, true},
		{"access dataset", `{"create_datasets":[{"id":"x","access":[{"role":"READER"}]}]}`, true},
		{"access table", `{"dataset":"d0","create_tables":[{"id":"t","access":[]}]}`, true},
		{"table labels", `{"dataset":"d0","create_tables":[{"id":"t","labels":{"k":"v"}}]}`, true},
		{"table description", `{"dataset":"d0","create_tables":[{"id":"t","description":"d"}]}`, true},
		{"unknown option", `{"create_datasets":[{"id":"x","nonsense":1}]}`, true},
		{"bad duration", `{"create_datasets":[{"id":"x","default_table_expiration":"soon"}]}`, true},
		{"local expiration", `{"dataset":"d0","create_tables":[{"id":"t","expiration_time":"2017-01-02T01:02:03"}]}`, true},
		{"bad schema field", `{"dataset":"d0","create_tables":[{"id":"t","schema":{"fields":[{"name":"f"}]}}]}`, true},
		{"bad list", `{"create_datasets":"x"}`, true},
		{"bad entry", `{"create_datasets":[3]}`, true},
		{"bad partition", `{"dataset":"d0","create_tables":[{"id":"t","time_partitioning":{"field":"f"}}]}`, true},
		{"view", `{"dataset":"d0","create_tables":[{"id":"t","view":{"query":"SELECT 1"}}]}`, true},
		{"late invalid field", `{"delete_datasets":["live"],"create_tables":[{"dataset":"d","id":"t","schema":{"fields":[{"name":"a","type":"PRIVATE"}]}}]}`, true},
		{"bad label key", `{"empty_datasets":[{"id":"live","labels":{"PRIVATE":"x"}}]}`, true},
		{"authority", `{"credential":"PRIVATE","delete_datasets":["live"]}`, true},
		{"bad project", `{"empty_datasets":[{"id":"d","project":"PRIVATE"}]}`, false},
		{"explicit empty dataset", `{"dataset":"d","empty_tables":[{"dataset":"","id":"t"}]}`, true},
		{"unknown private key", `{"empty_datasets":[{"id":"d","PRIVATE":"x"}]}`, true},
		{"oversize table", `{"delete_tables":["d.` + strings.Repeat("x", 1025) + `"]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params := bqDDLParams(t, tc.params)
			staticErr := checkBQDDL(params)
			if strings.Contains(fmt.Sprint(staticErr), "PRIVATE") {
				t.Fatal("compatibility diagnostic leaked input")
			}
			if tc.static && staticErr == nil {
				t.Fatal("checkBQDDL accepted invalid params")
			}
			var count int
			var mu sync.Mutex
			front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				count++
				mu.Unlock()
				w.WriteHeader(500)
			}))
			defer front.Close()
			err := bqDDL(t.Context(), bqDDLTestAuth(front), front.URL, "pj", params)
			if err == nil {
				t.Fatal("invalid batch ran")
			}
			if strings.Contains(err.Error(), "PRIVATE") {
				t.Fatal("validation diagnostic leaked input")
			}
			if errors.Is(err, run.ErrUnknown) {
				t.Fatal("validation failure reported unknown")
			}
			mu.Lock()
			defer mu.Unlock()
			if count != 0 {
				t.Fatalf("validation sent %d requests", count)
			}
		})
	}
}

// Confirmed outcomes and failure boundaries: no write is ever replayed, and
// any failure after a confirmed mutation is run.ErrUnknown.
func TestBigQueryDDLBoundaries(t *testing.T) {
	reject := `{"dataset":"d0","delete_tables":["t1"]}`
	two := `{"dataset":"d0","delete_tables":["t1","t2"]}`
	cases := []struct {
		name      string
		params    string
		respond   func(string) (int, string)
		abort     bool
		wantCalls int
		unknown   bool
	}{
		{"first write rejected", reject, func(string) (int, string) { return 403, "" }, false, 1, false},
		{"partial invalidation", two, func(path string) (int, string) {
			if strings.HasSuffix(path, "/t1") {
				return 200, ""
			}
			return 500, ""
		}, false, 2, true},
		{"dropped delete", reject, nil, true, 1, true},
		{"timeout", reject, func(string) (int, string) { return 408, "PRIVATE" }, false, 1, true},
		{"partial with rejection", `{"empty_tables":["ds.t"]}`, func(path string) (int, string) {
			if strings.HasSuffix(path, "/t") {
				return 204, ""
			}
			return 403, "PRIVATE"
		}, false, 2, true},
		{"wrong receipt", `{"create_tables":["ds.t"]}`, func(string) (int, string) {
			return 200, `{"tableReference":{"projectId":"pj","datasetId":"ds","tableId":"PRIVATE"}}`
		}, false, 1, true},
		{"redirected read", `{"delete_datasets":["ds"]}`, func(string) (int, string) { return 307, "PRIVATE" }, false, 1, false},
		{"wrong project in listing", `{"delete_datasets":["ds"]}`, func(path string) (int, string) {
			if strings.HasSuffix(path, "/tables") {
				return 200, `{"tables":[{"tableReference":{"projectId":"PRIVATE","datasetId":"ds","tableId":"t"}}]}`
			}
			return 200, `{"datasetReference":{"projectId":"pj","datasetId":"ds"}}`
		}, false, 2, false},
		{"invalid id in listing", `{"delete_datasets":["ds"]}`, func(path string) (int, string) {
			if strings.HasSuffix(path, "/tables") {
				return 200, `{"tables":[{"tableReference":{"projectId":"pj","datasetId":"ds","tableId":".."}}]}`
			}
			return 200, `{"datasetReference":{"projectId":"pj","datasetId":"ds"}}`
		}, false, 2, false},
		{"cyclic pagination", `{"delete_datasets":["ds"]}`, func(path string) (int, string) {
			if strings.HasSuffix(path, "/tables") {
				return 200, `{"nextPageToken":"PRIVATE"}`
			}
			return 200, `{"datasetReference":{"projectId":"pj","datasetId":"ds"}}`
		}, false, 3, false},
		{"redirect not followed", reject, func(string) (int, string) { return 307, "" }, false, 1, true},
		{"create conflict is done", `{"dataset":"d0","create_tables":["t1"]}`, func(string) (int, string) { return 409, "" }, false, 1, false},
		{"delete missing is done", reject, func(string) (int, string) { return 404, "" }, false, 1, false},
		{"read before change fails plainly", `{"delete_datasets":["ds"]}`, func(string) (int, string) { return 503, "" }, false, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls int
			front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls++
				mu.Unlock()
				if strings.HasSuffix(r.URL.Path, "/redirect") {
					w.WriteHeader(400)
					return
				}
				if tc.abort {
					panic(http.ErrAbortHandler)
				}
				code, body := tc.respond(r.URL.Path)
				if code == 307 {
					w.Header().Set("Location", "/redirect")
				}
				w.WriteHeader(code)
				io.WriteString(w, body)
			}))
			defer front.Close()
			err := bqDDL(t.Context(), bqDDLTestAuth(front), front.URL, "pj", bqDDLParams(t, tc.params))
			mu.Lock()
			defer mu.Unlock()
			if calls != tc.wantCalls {
				t.Fatalf("%d requests, want %d", calls, tc.wantCalls)
			}
			if tc.unknown {
				if !errors.Is(err, run.ErrUnknown) {
					t.Fatalf("want ErrUnknown, got %v", err)
				}
			} else if tc.name == "create conflict is done" || tc.name == "delete missing is done" {
				if err != nil {
					t.Fatalf("already-done outcome failed: %v", err)
				}
			} else if err == nil || errors.Is(err, run.ErrUnknown) {
				t.Fatalf("want plain error, got %v", err)
			}
			if strings.Contains(fmt.Sprint(err), "PRIVATE") {
				t.Fatal("token leaked into error")
			}
		})
	}
}

func TestBigQueryDDLIdempotentAndAuth(t *testing.T) {
	var mu sync.Mutex
	var got []string
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.WriteHeader(404)
	}))
	defer front.Close()
	params := bqDDLParams(t, `{"delete_datasets":["gone"]}`)
	if err := bqDDL(t.Context(), bqDDLTestAuth(front), front.URL, "pj", params); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if !reflect.DeepEqual(got, []string{"GET /bigquery/v2/projects/pj/datasets/gone"}) {
		t.Fatalf("unexpected requests: %v", got)
	}
	got = nil
	mu.Unlock()

	// Without ddl authorization no request is ever sent.
	auth := bqDDLTestAuth(front)
	auth.ddl = false
	err := bqDDL(t.Context(), auth, front.URL, "pj", bqDDLParams(t, `{"delete_datasets":["x"]}`))
	if err == nil {
		t.Fatal("unauthorized ddl ran")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("unauthorized run sent %v", got)
	}
}
