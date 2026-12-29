package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHTTPWorkerSettings(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "server.http.worker-threads=3\n")
	path := filepath.Join(t.TempDir(), "server.properties")
	if err := os.WriteFile(path, []byte("server.http.worker-threads=1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	in := Inputs{ConfigPath: path, Properties: []string{"server.http.worker-threads=2", "agent.max-task-threads=7"}}
	for mode, want := range map[string]int{"server": 1, "scheduler": 1, "run": 0, "client": 0} {
		s, err := in.Load(mode)
		if err != nil || s.HTTPWorkers != want || s.MaxTaskThreads != 7 {
			t.Fatalf("%s: HTTP=%d, tasks=%d, err=%v", mode, s.HTTPWorkers, s.MaxTaskThreads, err)
		}
	}
}

func TestListenerTimeouts(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "server.http.no-request-timeout=2\nserver.http.request-parse-timeout=3\n")
	path := filepath.Join(t.TempDir(), "server.properties")
	if err := os.WriteFile(path, []byte("server.http.io-idle-timeout=2147483\n"), 0600); err != nil {
		t.Fatal(err)
	}
	in := Inputs{ConfigPath: path, Properties: []string{"server.http.request-parse-timeout=1", "server.http.io-idle-timeout=4"}}
	want := ListenerTimeouts{NoRequest: 2 * time.Second, RequestParse: time.Second, IOIdle: 2147483 * time.Second}
	for _, mode := range []string{"server", "scheduler", "run", "client"} {
		s, err := in.Load(mode)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if mode == "server" || mode == "scheduler" {
			if s.ListenerTimeouts == nil || *s.ListenerTimeouts != want {
				t.Fatalf("%s timeouts: %+v", mode, s.ListenerTimeouts)
			}
		} else if s.ListenerTimeouts != nil {
			t.Fatalf("%s inherited server timeouts", mode)
		}
	}
}
