package server

import (
	"context"
	"maps"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestServiceDNS(t *testing.T) {
	for _, bad := range []string{"", "127.0.0.1", "::1", "0.0.0.0", "::", "::ffff:127.0.0.1", "169.254.169.254", "100.64.1.2", "fe80::1", "ff02::1", "192.0.2.1", "2001:db8::1", "240.0.0.1", "fd00::1%en0"} {
		calls := 0
		ips, err := serviceIPs(t.Context(), "db.example", func(_ context.Context, network, name string) ([]netip.Addr, error) {
			calls++
			if name != "db.example." || network != "ip" {
				t.Fatal("lookup used a search suffix or a single address family")
			}
			answers := []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("fd00::1"), netip.MustParseAddr("8.8.8.8")}
			if bad != "" {
				answers = append(answers, netip.MustParseAddr(bad))
			}
			return answers, nil
		})
		if calls != 1 || bad == "" && (err != nil || len(ips) != 3) || bad != "" && (err == nil || len(ips) != 0) {
			t.Errorf("mixed answer %q: %v, %v", bad, ips, err)
		}
	}
}

func TestPostgresServiceTLS(t *testing.T) {
	const host = "db.example"
	allowed := config.Endpoints{host + ":5432"}
	for _, prefix := range []string{"pg", "database", "param_server"} {
		db := map[string]string{"host": host, "database": "demo", "user": "fixture", "ssl": "true"}
		for _, root := range []string{"", "/fixture/ca.pem"} {
			if root != "" {
				db["sslrootcert"] = root
			}
			dsn, _, err := postgresOptions(db, prefix, allowed)
			if err != nil || !strings.Contains(dsn, "sslmode='verify-full'") || !strings.Contains(dsn, "host='db.example'") || root != "" && !strings.Contains(dsn, "sslrootcert='/fixture/ca.pem'") {
				t.Fatalf("%s lost TLS identity or trust roots: %v", prefix, err)
			}
		}
		delete(db, "sslrootcert")
		for _, extra := range []map[string]string{{"ssl": "false"}, {"sslmode": "require"}, {"sslmode": "verify-ca"}, {"sslmode": "disable"}, {"sslmode": "prefer"}, {"sslfactory": "org.postgresql.ssl.NonValidatingFactory", "sslmode": "verify-full"}, {"port": "5433"}, {"sslrootcert": ""}} {
			bad := maps.Clone(db)
			maps.Copy(bad, extra)
			if _, _, err := postgresSettings(bad, prefix, allowed); err == nil {
				t.Errorf("%s accepted %v", prefix, extra)
			}
		}
		if _, _, err := postgresSettings(db, prefix, nil); err == nil {
			t.Errorf("%s allowed without a grant", prefix)
		}
	}
}

func TestServiceGrantsByPurpose(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	const endpoint = "db.example:5432"
	opts := config.Inputs{Properties: []string{"database.allowed_endpoints=" + endpoint, "param_server.redis.allowed_endpoints=cache.example:6379"}}
	s, err := opts.Load("server")
	if err != nil {
		t.Fatal(err)
	}
	db := map[string]string{"type": "postgresql", "host": "db.example", "database": "history", "user": "fixture", "ssl": "true"}
	if _, _, err := postgresSettings(db, "database", s.Services.Database); err != nil {
		t.Fatal(err)
	}
	if _, err := newParamServer(db, s.Services); err == nil || !strings.Contains(err.Error(), "param_server.host") {
		t.Fatal("history database grant authorized a parameter store")
	}
	if _, _, err := postgresSettings(db, "pg", s.Services.PG); err == nil {
		t.Fatal("history database grant authorized a workflow")
	}
	redis := map[string]string{"type": "redis", "host": "cache.example"}
	if _, err := newParamServer(redis, s.Services); err == nil || !strings.Contains(err.Error(), "ssl=true") {
		t.Fatal("Redis grant allowed a plaintext connection")
	}
	redis["ssl"] = "true"
	redis["port"] = "6380"
	if _, err := newParamServer(redis, s.Services); err == nil {
		t.Fatal("Redis grant allowed a different port")
	}
	delete(redis, "port")
	if p, err := newParamServer(redis, s.Services); err != nil || p.redis.tls == nil || p.redis.tls.ServerName != "cache.example" || p.redis.tls.InsecureSkipVerify {
		t.Fatal("Redis did not require the configured TLS identity")
	}
}

func TestPostgresCancellationPeer(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	d := paramDialer{login: func(net.Conn) {}}
	first, err := d.DialContext(ctx, "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	d.login = nil
	// Even a changed address must not receive this session's cancellation key.
	second, err := d.DialContext(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if second.RemoteAddr().String() != first.RemoteAddr().String() {
		t.Fatal("cancel switched peers")
	}
}

func TestServicePolicyRecovery(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	policy := func(grants string) config.ServiceAccess {
		t.Helper()
		settings, err := (config.Inputs{Properties: []string{"notification.mail.allowed_endpoints=" + grants, "config.pg.allowed_endpoints=db.example:5432"}}).Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return settings.Services
	}
	s := directorySettings(t)
	s.DisableExecutor = true
	s.Services = policy("a.example:25,b.example:25")
	s.Timeouts = map[string]string{"notification.type": "mail", "notification.mail.from": "a@example.org", "notification.mail.to": "b@example.org", "notification.mail.host": "a.example", "notification.mail.port": "25"}
	var a attemptInfo
	withStore(t, s, func(f fixture) {
		f.push(t, "demo", "one", "+read: {echo>: ok}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	s.DisableExecutor = false
	for _, change := range []func(*config.Settings){
		func(c *config.Settings) { c.Services.PG = nil },
		func(c *config.Settings) { c.Services.Mail = c.Services.Notification },
		func(c *config.Settings) { c.Timeouts["notification.mail.host"] = "b.example" },
		func(c *config.Settings) { c.Timeouts["notification.mail.ssl"] = "true" },
	} {
		different := s
		different.Timeouts = maps.Clone(s.Timeouts)
		change(&different)
		refuseStore(t, different, "service endpoint policy")
	}
	s.Services = policy("B.EXAMPLE:25,a.example:25,b.example:25")
	s.Timeouts["notification.mail.password"] = "rotated"
	withStore(t, s, func(f fixture) { f.finished(t, a, true) })
	s.Services, s.Timeouts = config.ServiceAccess{}, nil
	withStore(t, s, func(f fixture) { f.finished(t, a, true) })
}
