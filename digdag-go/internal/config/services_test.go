package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestServiceEndpoints(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	const key = "config.pg.allowed_endpoints="
	for _, bad := range []string{"db.example", "db.example:0", "db.example:65536", "db.example:5432,", "db.example.:5432", "*.example:5432", "db:5432", "127.1:5432", "[db.example]:5432", "user@db.example:5432", "https://db.example:5432", "127.0.0.1:5432", "localhost:5432", "[::ffff:10.0.0.1]:5432", "[fd00::1%en0]:5432", "169.254.169.254:5432", "192.0.2.2:5432"} {
		_, err := (Inputs{Properties: []string{key + "PRIVATE.example:5432," + bad}}).Load("run")
		if err == nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("invalid grant %q was accepted or disclosed", bad)
		}
	}
	cfg := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(cfg, []byte(key+"db.example:5432, DB.EXAMPLE:05432,10.0.0.1:5432,[fd00:0::1]:5432\nconfig.mail.allowed_endpoints=localhost:25\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIGDAG_CONFIG", key+"ambient.example:5432")
	in := Inputs{ConfigPath: cfg, Properties: []string{key + "override.example:5432"}, Params: []string{key + "workflow.example:5432"}}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		s, err := in.Load(cmd)
		if err != nil {
			t.Fatal(err)
		}
		a := s.Services
		if !slices.Equal(a.PG, []string{"10.0.0.1:5432", "[fd00::1]:5432", "db.example:5432"}) || !a.PG.Allows("DB.example", "5432") || a.PG.Allows("db.example", "5433") || a.PG.Allows("child.db.example", "5432") || !a.Mail.Allows("localhost", "25") || a.Notification.Allows("localhost", "25") {
			t.Fatalf("%s applied the wrong endpoint grants: %+v", cmd, a)
		}
	}
}
