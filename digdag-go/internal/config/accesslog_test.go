package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccessLogSettings(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "server.properties")
	if err := os.WriteFile(path, []byte("server.access-log.path="+filepath.Join(dir, "logs")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Inputs{ConfigPath: path}.Load("server")
	if err != nil {
		t.Fatal(err)
	}
	if s.AccessLog != filepath.Join(dir, "logs") || s.AccessLogPattern != "json" {
		t.Fatalf("got path %q pattern %q", s.AccessLog, s.AccessLogPattern)
	}
	s, err = Inputs{ConfigPath: path, AccessLog: filepath.Join(dir, "cli")}.Load("scheduler")
	if err != nil {
		t.Fatal(err)
	}
	if s.AccessLog != filepath.Join(dir, "cli") {
		t.Fatalf("-A did not override path: %q", s.AccessLog)
	}
	_, err = Inputs{ConfigPath: path, Properties: []string{"server.access-log.pattern=nope"}}.Load("server")
	if err == nil || !strings.Contains(err.Error(), "access-log.pattern") {
		t.Fatalf("unknown pattern: %v", err)
	}
	s, err = Inputs{ConfigPath: path, Properties: []string{"server.access-log.pattern=json{method:%m}"}}.Load("scheduler")
	if err != nil || s.AccessLogFields == nil || s.AccessLogFields.Get("method") != "%m" {
		t.Fatalf("scheduler custom JSON: %v (%v)", s.AccessLogFields, err)
	}
	for _, bad := range []string{"json{}", "json{method:%m", "json{invalid}", "json{method:%m  code:%s}", "json{bad:%{i,Authorization}}", "json{bad:%{i,Cookie}}", "json{bad:%{i,X-Other}}", "json{bad:%Z}"} {
		_, err := Inputs{ConfigPath: path, Properties: []string{"server.access-log.pattern=" + bad}}.Load("server")
		if err == nil || !strings.Contains(err.Error(), "access-log.pattern") || strings.Contains(err.Error(), bad) {
			t.Fatalf("pattern %q: %v", bad, err)
		}
	}
}
