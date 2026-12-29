package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecutorAndAgentFlags(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.properties")
	if err := os.WriteFile(path, []byte("agent.enabled=false\nserver.executor.enabled=FALSE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"server", "scheduler"} {
		s, err := Inputs{ConfigPath: path}.Load(command)
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		if !s.DisableLocalAgent || !s.DisableExecutor {
			t.Fatalf("%s flags: %+v", command, s)
		}
	}
	on := filepath.Join(dir, "on.properties")
	if err := os.WriteFile(on, []byte("agent.enabled=true\nserver.executor.enabled=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Inputs{ConfigPath: on}.Load("server")
	if err != nil || s.DisableLocalAgent || s.DisableExecutor {
		t.Fatalf("enabled defaults: %+v %v", s, err)
	}
	for _, tc := range []struct{ command, prop, want string }{
		{"server", "agent.enabled=nope", "agent.enabled"},
		{"server", "agent.enabled=", "agent.enabled"},
		{"server", "server.executor.enabled=maybe", "server.executor.enabled"},
		{"server", "server.executor.enabled=", "server.executor.enabled"},
		{"server", "server.standby=1", "server.standby"},
		{"server", "server.standby=true", "database.type=postgresql"},
		{"server", "server.standby=FALSE", ""},
		{"run", "server.standby=true", ""},
		{"client", "server.standby=true", ""},
		{"run", "agent.enabled=false", "agent.enabled"},
		{"client", "server.executor.enabled=false", ""},
	} {
		_, err := Inputs{Properties: []string{tc.prop}}.Load(tc.command)
		if tc.want == "" {
			if err != nil {
				t.Fatalf("%s %s: %v", tc.command, tc.prop, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s %s: got %v, want %q", tc.command, tc.prop, err, tc.want)
		}
	}
}
