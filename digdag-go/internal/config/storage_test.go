package config

import (
	"strings"
	"testing"
	"time"
)

func TestObjectStorageOrigins(t *testing.T) {
	for raw, want := range map[string]string{
		"https://S3.Example.com:443/": "https://s3.example.com",
		"http://127.0.0.1:4566":       "http://127.0.0.1:4566",
		"https://[::1]:443":           "https://[::1]",
		"https://[2001:4860::1]:4443": "https://[2001:4860::1]:4443",
	} {
		if got, err := ObjectEndpoint(raw, false); err != nil || got != want {
			t.Errorf("%s: got %q, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "https://localhost", "https://127.1", "http://public.example", "http://8.8.8.8", "https://169.254.169.254", "https://10.0.0.1", "https://[fc00::1]", "https://s3.example:0", "https://s3.example./", "https://PRIVATE@s3.example", "https://s3.example/%2f", "https://s3.example?", "https://s3.example#"} {
		if _, err := ObjectEndpoint(raw, false); err == nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("accepted unsafe origin %s or exposed a credential", raw)
		}
	}
	for _, raw := range []string{"https://storage.googleapis.com:4443", "https://storage.googleapis.com.other.example", "https://8.8.8.8", "http://127.0.0.1"} {
		if _, err := ObjectEndpoint(raw, true); err == nil {
			t.Errorf("accepted GCS bearer token destination %s", raw)
		}
	}
}

func TestBigQueryEndpoint(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	for raw, want := range map[string]string{
		"https://BigQuery.googleapis.com:443/": "https://bigquery.googleapis.com",
		"https://127.0.0.1:8090":               "https://127.0.0.1:8090",
		"https://[::1]":                        "https://[::1]",
	} {
		s, err := (Inputs{Properties: []string{"config.bq.endpoint=" + raw}}).Load("server")
		if err != nil || s.BQ != want || s.GCSWait != "" || len(s.Params.Fields) != 0 {
			t.Errorf("unexpected BigQuery grant for %s: %q, %v", raw, s.BQ, err)
		}
	}
	for _, raw := range []string{"http://127.0.0.1", "https://localhost", "https://storage.googleapis.com", "https://bigquery.googleapis.com:8443", "https://bigquery.googleapis.com.example", "https://PRIVATE@bigquery.googleapis.com", "https://127.0.0.1/token", "https://127.0.0.1?x"} {
		if _, err := (Inputs{Properties: []string{"config.bq.endpoint=" + raw}}).Load("server"); err == nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("not safely rejected: %s", raw)
		}
	}
}

func TestBigQueryActionGrants(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	const endpoint = "config.bq.endpoint=https://127.0.0.1:4443"
	for _, op := range []string{"load", "extract", "ddl"} {
		grant := "config.bq." + op + ".enabled=true"
		t.Setenv("DIGDAG_CONFIG", "")
		for _, props := range [][]string{{grant}, {endpoint, "config.bq." + op + ".enabled=PRIVATE"}} {
			if _, err := (Inputs{Properties: props}).Load("server"); err == nil || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("invalid grant: %v", err)
			}
		}
		for _, pair := range [][2]string{{endpoint, grant}, {grant, endpoint}} {
			t.Setenv("DIGDAG_CONFIG", pair[0])
			if _, err := (Inputs{Properties: []string{pair[1]}}).Load("server"); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
				t.Fatalf("environment granted %s: %v", op, err)
			}
		}
		for _, mode := range []string{"server", "scheduler"} {
			s, err := (Inputs{Properties: []string{grant, endpoint}}).Load(mode)
			if err != nil || len(s.BQActions) != 1 || !s.BQActions["bq_"+op] || len(s.Params.Fields) != 0 {
				t.Fatalf("%s: mis-scoped grant %s: %v", mode, op, err)
			}
		}
	}
}

func TestObjectStoragePurposeAndSettings(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	in := Inputs{Properties: []string{
		"archive.type=s3", "archive.s3.endpoint=https://s3.example", "archive.s3.bucket=history", "archive.s3.region=us-west-2",
		"archive.s3.credentials.access-key-id=fixture", "archive.s3.credentials.secret-access-key=PRIVATE",
		"log-server.type=gcs", "log-server.gcs.endpoint=https://storage.googleapis.com", "log-server.gcs.bucket=logs",
		"log-server.gcs.credentials.json.content=PRIVATE", "log-server.gcs.direct_download=true", "log-server.gcs.direct_download_expiration=90",
		"config.gcs_wait.endpoint=https://127.0.0.1:4443",
	}}
	s, err := in.Load("server")
	if err != nil {
		t.Fatal(err)
	}
	if s.Archive.Region != "us-west-2" || s.Logs.Expiration != 90*time.Second || !s.Logs.DirectDownload || s.GCSWait != "https://127.0.0.1:4443" || s.BQ != "" || len(s.Params.Fields) != 0 {
		t.Fatal("storage settings ignored or merged into task parameters")
	}
	if _, err := s.S3WaitTarget(s.Archive.Endpoint); err == nil {
		t.Fatal("archive grant escaped into a workflow")
	}
	in.Properties = append(in.Properties, "config.s3_wait.endpoint=https://Wait.example:443/")
	s, err = in.Load("scheduler")
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"", "https://wait.example", "https://WAIT.example:443"} {
		if got, err := s.S3WaitTarget(raw); err != nil || got != "https://wait.example" {
			t.Fatalf("target %s: %s %v", raw, got, err)
		}
	}
	for _, raw := range []string{s.Archive.Endpoint, s.GCSWait, "http://127.0.0.1:4566", "https://wait.example:4433"} {
		if _, err := s.S3WaitTarget(raw); err == nil {
			t.Errorf("project changed authorized origin to %s", raw)
		}
	}
	for _, extra := range []string{"archive.gcs.bucket=other", "archive.s3.path-style-access=false", "archive.s3.region=PRIVATE/other", "archive.s3.path=dir/..", "archive.s3.bucket=..", "archive.s3.direct_download=true", "log-server.gcs.credentials.json.path=PRIVATE", "log-server.gcs.direct_download_expiration=604801", "log-server.gcs.direct_download_expiration=0", "config.gcs_wait.endpoint=http://127.0.0.1"} {
		bad := in
		bad.Properties = append(bad.Properties, extra)
		if _, err := bad.Load("server"); err == nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("not safely rejected: %s", extra)
		}
	}
}
