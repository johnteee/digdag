package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimeInfoSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.properties")
	info := filepath.Join(dir, "runtime-info")
	if err := os.WriteFile(path, []byte("server.runtime-info.path="+info+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"server", "scheduler"} {
		s, err := Inputs{ConfigPath: path}.Load(command)
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		if s.RuntimeInfo != info {
			t.Fatalf("%s runtime info %q", command, s.RuntimeInfo)
		}
	}
	empty := filepath.Join(dir, "empty.properties")
	if err := os.WriteFile(empty, []byte("server.runtime-info.path=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Inputs{ConfigPath: empty}.Load("server")
	if err != nil || !s.RuntimeInfoSet || s.RuntimeInfo != "" {
		t.Fatalf("empty runtime info path: %+v %v", s.RuntimeInfo, err)
	}
}
