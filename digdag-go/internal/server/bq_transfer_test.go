package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func bqTransferFromJSON(t *testing.T, op, input, project string) (map[string]any, error) {
	t.Helper()
	var all config.Object
	if err := all.UnmarshalJSON([]byte(input)); err != nil {
		t.Fatal(err)
	}
	return bqTransfer(op, &all, project)
}

func bqTransferAsJSON(t *testing.T, cfg map[string]any) any {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestBigQueryTransferLoadMapping(t *testing.T) {
	input := `{"_command":["gs://src-bucket/a/*.csv","gs://src-bucket/b.csv"],
		"schema":{"fields":[{"name":"foo","type":"STRING","mode":"NULLABLE"},{"name":"rec","type":"RECORD","fields":[{"name":"x","type":"INTEGER","description":"d"}]}]},
		"dataset":"shared:sample","destination_table":"out$20241231",
		"create_disposition":"CREATE_IF_NEEDED","write_disposition":"WRITE_APPEND","source_format":"CSV",
		"field_delimiter":"\t","skip_leading_rows":1,"encoding":"UTF-8","quote":"","max_bad_records":"3",
		"allow_quoted_newlines":true,"allow_jagged_rows":"false","ignore_unknown_values":1,
		"projection_fields":["a","b"],"autodetect":false,"schema_update_options":["ALLOW_FIELD_ADDITION"]}`
	got, err := bqTransferFromJSON(t, "bq_load", input, "billing")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"sourceUris":["gs://src-bucket/a/*.csv","gs://src-bucket/b.csv"],
		"schema":{"fields":[{"name":"foo","type":"STRING","mode":"NULLABLE"},{"name":"rec","type":"RECORD","fields":[{"name":"x","type":"INTEGER","description":"d"}]}]},
		"destinationTable":{"projectId":"shared","datasetId":"sample","tableId":"out$20241231"},
		"createDisposition":"CREATE_IF_NEEDED","writeDisposition":"WRITE_APPEND","sourceFormat":"CSV",
		"fieldDelimiter":"\t","skipLeadingRows":1,"encoding":"UTF-8","quote":"","maxBadRecords":3,
		"allowQuotedNewlines":true,"allowJaggedRows":false,"ignoreUnknownValues":true,
		"projectionFields":["a","b"],"autodetect":false,"schemaUpdateOptions":["ALLOW_FIELD_ADDITION"]}`
	assertBQTransferJSON(t, got, want)
}

func TestBigQueryTransferExtractMapping(t *testing.T) {
	got, err := bqTransferFromJSON(t, "bq_extract", `{"_command":"src.tbl","dataset":"ds","destination":"gs://dst-bucket/out-*.csv",
		"print_header":false,"field_delimiter":",","destination_format":"CSV","compression":"GZIP"}`, "billing")
	if err != nil {
		t.Fatal(err)
	}
	assertBQTransferJSON(t, got, `{"destinationUri":"gs://dst-bucket/out-*.csv",
		"sourceTable":{"projectId":"billing","datasetId":"src","tableId":"tbl"},
		"printHeader":false,"fieldDelimiter":",","destinationFormat":"CSV","compression":"GZIP"}`)

	got, err = bqTransferFromJSON(t, "bq_extract", `{"_command":"t","dataset":"p2:d","destination":["gs://bkt/x.csv","gs://bkt/y.csv"]}`, "billing")
	if err != nil {
		t.Fatal(err)
	}
	assertBQTransferJSON(t, got, `{"destinationUris":["gs://bkt/x.csv","gs://bkt/y.csv"],"sourceTable":{"projectId":"p2","datasetId":"d","tableId":"t"}}`)
}

func TestBigQueryTransferTableDefaults(t *testing.T) {
	cases := []struct{ op, command, dataset, table, want string }{
		{"bq_load", "", "", "d2.t", `{"projectId":"billing","datasetId":"d2","tableId":"t"}`},
		{"bq_load", "", "p2:d", "t", `{"projectId":"p2","datasetId":"d","tableId":"t"}`},
		{"bq_load", "", "p2:d", "p3:t", `{"projectId":"p3","datasetId":"d","tableId":"t"}`},
		{"bq_load", "", "p2:d", "d2.t", `{"projectId":"p2","datasetId":"d2","tableId":"t"}`},
		{"bq_load", "", "", "p3:d2.t$20241231", `{"projectId":"p3","datasetId":"d2","tableId":"t$20241231"}`},
		{"bq_extract", "t", "p2:d", "", `{"projectId":"p2","datasetId":"d","tableId":"t"}`},
		{"bq_extract", "d2.t", "", "", `{"projectId":"billing","datasetId":"d2","tableId":"t"}`},
		{"bq_extract", "p3:d2.t", "p2:d", "", `{"projectId":"p3","datasetId":"d2","tableId":"t"}`},
	}
	for _, c := range cases {
		var input string
		var key string
		if c.op == "bq_load" {
			input = `{"_command":"gs://bkt/x","destination_table":"` + c.table + `"`
			key = "destinationTable"
		} else {
			input = `{"_command":"` + c.command + `","destination":"gs://bkt/x"`
			key = "sourceTable"
		}
		if c.dataset != "" {
			input += `,"dataset":"` + c.dataset + `"`
		}
		got, err := bqTransferFromJSON(t, c.op, input+"}", "billing")
		if err != nil {
			t.Fatalf("%s %s: %v", c.op, input, err)
		}
		var want any
		if err := json.Unmarshal([]byte(c.want), &want); err != nil {
			t.Fatal(err)
		}
		if gotRef := bqTransferAsJSON(t, got).(map[string]any)[key]; !reflect.DeepEqual(gotRef, want) {
			t.Errorf("%s %s: got %v, want %v", c.op, input, gotRef, want)
		}
	}
}

func TestBigQueryTransferLoadEmptyLists(t *testing.T) {
	got, err := bqTransferFromJSON(t, "bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","projection_fields":[]}`, "billing")
	if err != nil {
		t.Fatal(err)
	}
	assertBQTransferJSON(t, got, `{"sourceUris":["gs://bkt/x"],"destinationTable":{"projectId":"billing","datasetId":"d","tableId":"t"},"projectionFields":[],"schemaUpdateOptions":[]}`)
}

func TestBigQueryTransferRejections(t *testing.T) {
	// Each input carries the marker PRIVATE. An error that echoes it would leak a value.
	cases := []struct{ op, input string }{
		{"bq_ddl", `{"_command":"gs://bkt/x","destination_table":"d.t"}`},
		{"bq_load", `{"_command":"http://PRIVATE/x","destination_table":"d.t"}`},
		{"bq_load", `{"_command":"gs://Bucket/x","destination_table":"d.t"}`},
		{"bq_load", `{"_command":"gs://bkt/","destination_table":"d.t"}`},
		{"bq_load", `{"_command":"gs://bkt/../PRIVATE","destination_table":"d.t"}`},
		{"bq_load", `{"_command":"gs://bkt/x\nPRIVATE","destination_table":"d.t"}`},
		{"bq_load", `{"_command":[],"destination_table":"d.t"}`},
		{"bq_load", `{"_command":["gs://bkt/x",3],"destination_table":"d.t"}`},
		{"bq_load", `{"_command":"gs://bkt/x"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"t"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t$PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","dataset":"a.b"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","schema":"PRIVATE.json"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","schema":{"fields":[{"type":"STRING"}]}}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","schema":{"fields":[{"name":"a","type":"STRING","fields":"PRIVATE"}]}}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","skip_leading_rows":"PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","skip_leading_rows":2147483648}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","max_bad_records":1.5}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","autodetect":{"PRIVATE":1}}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","projection_fields":"PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","schema_update_options":["PRIVATE",1]}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","source_format":["PRIVATE"]}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","endpoint":"PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","token_uri":"PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","credentials":"PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","access_token":"PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","job_id":"PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","maximum_bytes_billed":"PRIVATE"}`},
		{"bq_load", `{"_command":"gs://bkt/x","destination_table":"d.t","dry_run":true}`},
		{"bq_extract", `{"_command":"d.t PRIVATE","destination":"gs://bkt/x"}`},
		{"bq_extract", `{"_command":"d.t"}`},
		{"bq_extract", `{"_command":"d.t","destination":"PRIVATE"}`},
		{"bq_extract", `{"_command":"d.t","destination":"s3://b/x"}`},
		{"bq_extract", `{"_command":"d.t","destination":[]}`},
		{"bq_extract", `{"_command":"d.t","destination":["gs://bkt/x","http://PRIVATE"]}`},
		{"bq_extract", `{"_command":["d.t"],"destination":"gs://bkt/x"}`},
		{"bq_extract", `{"_command":"gs://bkt/x","destination":"gs://bkt/y"}`},
		{"bq_extract", `{"_command":"t","destination":"gs://bkt/x","print_header":"PRIVATE"}`},
		{"bq_extract", `{"_command":"t","destination":"gs://bkt/x","compression":7}`},
		{"bq_extract", `{"_command":"t","destination":"gs://bkt/x","endpoint":"PRIVATE"}`},
		{"bq_extract", `{"_command":"t","destination":"gs://bkt/x","dry_run":true}`},
	}
	for _, c := range cases {
		got, err := bqTransferFromJSON(t, c.op, c.input, "billing")
		if err == nil {
			t.Errorf("%s accepted %s: %v", c.op, c.input, got)
			continue
		}
		if strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s error leaks input: %v", c.op, err)
		}
		if got != nil {
			t.Errorf("%s returned a partial config with error: %s", c.op, c.input)
		}
	}
}

func assertBQTransferJSON(t *testing.T, got map[string]any, want string) {
	t.Helper()
	var wantValue any
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatal(err)
	}
	if gotValue := bqTransferAsJSON(t, got); !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("got %v\nwant %v", gotValue, wantValue)
	}
}
