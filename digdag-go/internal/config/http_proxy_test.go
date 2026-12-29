package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHTTPTaskProxySettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DIGDAG_CONFIG_HOME", home)
	t.Setenv("DIGDAG_CONFIG", "")
	const key = "config.http.allowed_proxies="
	const entries = "http://127.0.0.1:3128,https://[::1]:8443"
	const grant = key + entries
	const allow = "config.http.allow_user_proxy=true"
	reject := func(cmd, reason string, props ...string) {
		t.Helper()
		if _, err := (Inputs{Properties: props}).Load(cmd); err == nil || !strings.Contains(err.Error(), reason) || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s: expected safe rejection for %s, got %v", cmd, reason, err)
		}
	}
	for _, bad := range []string{
		"", "127.0.0.1:80", "http://localhost:80", "https://PRIVATE:pw@127.0.0.1:80",
		"http://127.1:80", "https://[::ffff:127.0.0.1]:443", "https://[::1%lo0]:443",
		"http://127.0.0.1", "https://127.0.0.1:0", "http://127.0.0.1:65536", "socks://127.0.0.1:80",
		"http://127.0.0.1:80/", "http://127.0.0.1:80?", "https://127.0.0.1:443#PRIVATE",
		"https://10.0.0.1:8443", "https://[fd00::1]:443", "https://1.1.1.1:443", "https://proxy.example:443",
	} {
		reject("run", httpAllowedProxies, grant+","+bad)
	}
	for _, conflict := range []string{"config.http.allow_user_proxy=false", "config.http.proxy.enabled=true", "config.http.proxy.from_env=true"} {
		reject("server", httpAllowedProxies, grant, conflict)
		reject("scheduler", httpAllowedProxies, conflict, grant)
	}
	reject("server", httpCallProxyEnabled, grant, "config.http_call.proxy.enabled=true")
	cfg := filepath.Join(home, "config")
	if err := os.WriteFile(cfg, []byte(grant), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		for _, raw := range []string{key, grant, allow} {
			t.Setenv("DIGDAG_CONFIG", raw)
			reject(cmd, "DIGDAG_CONFIG")
		}
		t.Setenv("DIGDAG_CONFIG", key+"PRIVATE")
		for _, in := range []Inputs{{Properties: []string{grant, allow}}, {ConfigPath: cfg, Properties: []string{key}}} {
			s, err := in.Load(cmd)
			if err != nil || s.HTTP == nil || s.HTTP.Origins == nil || strings.Join(s.HTTP.Origins.TaskProxies, ",") != entries || s.HTTP.Proxy != "" {
				t.Fatalf("%s lost or required the explicitly listed proxies: %+v %v", cmd, s.HTTP, err)
			}
		}
	}
}

func TestHTTPPrivateTaskProxySettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DIGDAG_CONFIG_HOME", home)
	t.Setenv("DIGDAG_CONFIG", "")
	const key = "config.http.allowed_private_proxies="
	const grant = key + "https://Proxy.Example:08443,https://10.0.0.1:443,https://[fd00::1]:65535"
	const local = "config.http.allowed_proxies=http://127.0.0.1:3128"
	reject := func(cmd, reason string, props ...string) {
		t.Helper()
		_, err := (Inputs{Properties: props}).Load(cmd)
		if err == nil || !strings.Contains(err.Error(), reason) || strings.Contains(err.Error(), "PRIVATE") {
			t.Fatalf("%s: expected safe refusal for %s, got %v", cmd, reason, err)
		}
	}
	for _, bad := range []string{
		"", "http://10.0.0.1:443", "http://proxy.example:443", "HTTPS://proxy.example:443",
		"https://127.0.0.1:443", "https://[::1]:443", "https://localhost:443", "https://proxy.local:443",
		"https://1.1.1.1:443", "https://[2606:4700::1]:443", "https://169.254.169.254:443",
		"https://[fd00::1%25lo0]:443", "https://[::ffff:10.0.0.1]:443", "https://fd00::1:443",
		"https://proxy.example", "https://10.0.0.1:0", "https://proxy.example:65536", "https://proxy:443",
		"https://*.example:443", "https://proxy.example.:443", "https://PRIVATE:pw@proxy.example:443",
		"https://proxy.example:443/", "https://proxy.example:443?", "https://proxy.example:443#PRIVATE",
	} {
		reject("run", httpAllowedPrivateProxies, local, grant+","+bad)
	}
	for _, conflict := range []string{"config.http.allow_user_proxy=false", "config.http.proxy.enabled=true", "config.http.proxy.from_env=private_tls", "config.http.proxy.from_env=public_tls", "config.http.proxy.from_env=true"} {
		reject("server", httpAllowedPrivateProxies, grant, conflict)
		reject("scheduler", httpAllowedPrivateProxies, conflict, grant)
	}
	reject("run", httpCallProxyEnabled, grant, "config.http_call.proxy.enabled=true")
	cfg := filepath.Join(home, "config")
	if err := os.WriteFile(cfg, []byte(grant), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		for _, raw := range []string{key, grant, "config.http.allow_user_proxy=true"} {
			t.Setenv("DIGDAG_CONFIG", raw)
			reject(cmd, "DIGDAG_CONFIG")
		}
		t.Setenv("DIGDAG_CONFIG", key+"PRIVATE")
		for _, in := range []Inputs{{Properties: []string{grant, local}}, {ConfigPath: cfg, Properties: []string{local, key}}} {
			settings, err := in.Load(cmd)
			if err != nil {
				t.Fatal(err)
			}
			h := settings.HTTP
			selectProxy := func(host string, port any, tls bool) (*HTTPSettings, error) {
				p := &Object{}
				p.Set("host", host)
				p.Set("port", port)
				p.Set("tls", tls)
				return h.WithTaskProxy(p, false)
			}
			for _, tc := range []struct {
				host string
				port any
				tls  bool
				want string
			}{
				{"PROXY.example", int64(8443), true, "proxy.example:8443"},
				{"10.0.0.1", "0443", true, "10.0.0.1:443"},
				{"FD00:0::1", int64(65535), true, "[fd00::1]:65535"},
				{"127.0.0.1", int64(3128), false, "127.0.0.1:3128"},
			} {
				got, err := selectProxy(tc.host, tc.port, tc.tls)
				if err != nil || got.Proxy != tc.want || got.ProxyTLS != tc.tls || got.ProxyCalls || got.ProxyPublic || h.Proxy != "" || h.ProxyTLS {
					t.Fatalf("%s: wrong or shared route for %s: %+v %v", cmd, tc.host, got, err)
				}
			}
			for _, host := range []string{"PRIVATE.example", "proxy.example.", "proxy", "10.0.0.1", "127.0.0.1", "${PRIVATE}", ""} {
				if _, err := selectProxy(host, "8443", true); err == nil || strings.Contains(err.Error(), "PRIVATE") {
					t.Fatalf("%s: unlisted tuple accepted or disclosed: %v", cmd, err)
				}
			}
			if _, err := selectProxy("proxy.example", "8443", false); err == nil {
				t.Fatal("allowed plaintext CONNECT to a private proxy")
			}
		}
	}
}

func TestHTTPPublicTaskProxySettings(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	const key = "config.http.allowed_public_proxies="
	const grant = key + "https://Proxy.Example:08443,https://8.8.8.8:443,https://[2606:4700::1]:8443"
	const private = "config.http.allowed_private_proxies=https://internal.example:8443"
	const overlap = "config.http.allowed_private_proxies=https://proxy.example:8443"
	reject := func(props ...string) {
		t.Helper()
		if _, err := (Inputs{Properties: props}).Load("server"); err == nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Fatalf("expected safe rejection, got %v", err)
		}
	}
	for _, bad := range []string{"http://proxy.example:443", "https://localhost:443", "https://10.0.0.1:443",
		"https://[fd00::1]:443", "https://127.0.0.1:443", "https://169.254.169.254:443",
		"https://[::ffff:8.8.8.8]:443", "https://proxy.example", "https://proxy.example:443/",
		"https://PRIVATE:pw@proxy.example:443", "https://proxy.example:443?PRIVATE", "https://proxy.example:0"} {
		reject(grant + "," + bad)
	}
	for _, conflict := range []string{overlap, "config.http.allow_user_proxy=false", "config.http.proxy.enabled=true",
		"config.http.proxy.from_env=public_tls", "config.http_call.proxy.enabled=true"} {
		reject(conflict, grant)
		reject(grant, conflict)
	}
	t.Setenv("DIGDAG_CONFIG", grant)
	reject()
	for _, cmd := range []string{"run", "server", "scheduler"} {
		s, err := (Inputs{Properties: []string{grant, private}}).Load(cmd)
		if err != nil {
			t.Fatal(err)
		}
		p := &Object{}
		p.Set("tls", true)
		p.Set("port", "8443")
		for _, host := range []string{"PROXY.example", "2606:4700::1", "internal.example"} {
			p.Set("host", host)
			h, err := s.HTTP.WithTaskProxy(p, false)
			if err != nil || !h.ProxyTLS || h.ProxyPublic != (host != "internal.example") || s.HTTP.Proxy != "" {
				t.Fatalf("%s: wrong route for %s: %+v %v", cmd, host, h, err)
			}
			if _, err := s.HTTP.WithTaskProxy(p, true); err == nil {
				t.Fatal("task-selected executable download")
			}
		}
	}
}

func TestHTTPEnvironmentProxySettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DIGDAG_CONFIG_HOME", home)
	t.Setenv("DIGDAG_CONFIG", "")
	const on = "config.http.proxy.from_env=true"
	const off = "config.http.proxy.from_env=false"
	const share = "config.http_call.proxy.enabled=true"
	const local = "http://127.0.0.2:3128"
	in := Inputs{Properties: []string{on}}
	t.Setenv("https_proxy", " https://[0:0:0:0:0:0:0:1]:08443/ ")
	t.Setenv("HTTPS_PROXY", local)
	t.Setenv("http_proxy", "https://127.0.0.3:65535")
	t.Setenv("HTTP_PROXY", "http://127.0.0.4:1")
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")
	for _, tc := range []struct {
		key, address string
		tls          bool
	}{
		{"https_proxy", "[::1]:8443", true},
		{"HTTPS_PROXY", "127.0.0.2:3128", false},
		{"http_proxy", "127.0.0.3:65535", true},
		{"HTTP_PROXY", "127.0.0.4:1", false},
	} {
		s, err := in.Load("run")
		if err != nil || s.HTTP == nil || s.HTTP.Proxy != tc.address || s.HTTP.ProxyTLS != tc.tls || s.HTTP.ProxyCalls || s.HTTP.ProxyPublic {
			t.Fatalf("%s selected the wrong policy: %+v %v", tc.key, s.HTTP, err)
		}
		t.Setenv(tc.key, "  ")
	}

	reject := func(in Inputs, cmd, reason string) {
		t.Helper()
		if _, err := in.Load(cmd); err == nil || !strings.Contains(err.Error(), reason) || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s: expected a safe %s rejection, got %v", cmd, reason, err)
		}
	}
	reject(in, "run", httpProxyFromEnv)
	if s, err := (Inputs{Properties: []string{on, share}}).Load("client"); err != nil || s.HTTP != nil && s.HTTP.Proxy != "" {
		t.Fatalf("submitting client depended on the worker's environment: %v", err)
	}
	t.Setenv("HTTPS_PROXY", local)
	for _, bad := range []string{
		"PRIVATE", "127.0.0.1:3128", "socks5://127.0.0.1:3128", "http://localhost:80", "https://proxy.example:443",
		"http://127.1:80", "https://10.0.0.1:443", "https://[fd00::1]:443", "https://1.1.1.1:443", "http://0.0.0.0:80",
		"http://[::ffff:127.0.0.1]:80", "https://[::1%25lo0]:443", "http://::1:80", "http://[127.0.0.1]:80",
		"http://127.0.0.1", "http://127.0.0.1:0", "http://127.0.0.1:65536", "http://127.0.0.1:PRIVATE",
		"https://PRIVATE:pw@127.0.0.1:443", "http://@127.0.0.1:80", local + "/PRIVATE", local + "//", local + "?", local + "#",
	} {
		t.Setenv("https_proxy", bad)
		reject(in, "run", httpProxyFromEnv) // the valid second choice must not be used
	}
	t.Setenv("https_proxy", "")
	for _, conflict := range []string{"enabled=false", "enabled=true", "host=127.0.0.1", "port=3128", "tls=true", "public=false", "public=true"} {
		reject(Inputs{Properties: []string{"config.http.proxy." + conflict, on}}, "server", httpProxyFromEnv)
	}
	reject(Inputs{Properties: []string{"config.http.proxy.from_env=PRIVATE"}}, "run", httpProxyFromEnv)
	for _, properties := range [][]string{nil, {off}} {
		s, err := (Inputs{Properties: properties, Params: []string{on}}).Load("run")
		if err != nil || s.HTTP != nil && s.HTTP.Proxy != "" {
			t.Fatalf("enabled ambient proxy without administrator opt-in: %v", err)
		}
	}

	cfg := filepath.Join(home, "config")
	if err := os.WriteFile(cfg, []byte(on+"\n"+share), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		t.Setenv("DIGDAG_CONFIG", on)
		reject(Inputs{}, cmd, "DIGDAG_CONFIG")
		t.Setenv("DIGDAG_CONFIG", off)
		reject(Inputs{}, cmd, "DIGDAG_CONFIG")
		for _, override := range []Inputs{in, {ConfigPath: cfg, Properties: []string{off}}} {
			s, err := override.Load(cmd)
			if err != nil || s.HTTP == nil || !s.HTTP.ProxyCalls || s.HTTP.Proxy != "127.0.0.2:3128" || s.HTTP.ProxyTLS {
				t.Fatalf("%s lost the explicit policy: %+v %v", cmd, s.HTTP, err)
			}
		}
	}
}

func TestHTTPPrivateEnvironmentProxySettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DIGDAG_CONFIG_HOME", home)
	t.Setenv("DIGDAG_CONFIG", "")
	const mode = "config.http.proxy.from_env=private_tls"
	const local = "config.http.proxy.from_env=true"
	in := Inputs{Properties: []string{mode}}
	t.Setenv("https_proxy", " ")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	if _, err := in.Load("run"); err == nil || !strings.Contains(err.Error(), httpProxyFromEnv) {
		t.Fatalf("missing proxy did not stop startup: %v", err)
	}
	if _, err := in.Load("client"); err != nil {
		t.Fatalf("client required the worker's environment: %v", err)
	}

	t.Setenv("HTTP_PROXY", "https://10.0.0.1:443")
	for raw, want := range map[string]string{
		"  https://Proxy.Corp.Example:08443/ ": "proxy.corp.example:8443",
		"https://10.20.30.40:1":                "10.20.30.40:1",
		"https://172.31.0.1:65535":             "172.31.0.1:65535",
		"https://192.168.0.2:443":              "192.168.0.2:443",
		"https://[FD00:0::1]:443":              "[fd00::1]:443",
	} {
		t.Setenv("https_proxy", raw)
		s, err := in.Load("run")
		if err != nil || s.HTTP == nil || s.HTTP.Proxy != want || !s.HTTP.ProxyTLS || s.HTTP.ProxyPublic || s.HTTP.ProxyCalls {
			t.Fatalf("wrong private proxy policy: %+v %v", s.HTTP, err)
		}
		if _, err := (Inputs{Properties: []string{local}, Params: []string{mode}}).Load("run"); err == nil {
			t.Fatal("a workflow parameter widened the local proxy grant")
		}
	}
	for _, bad := range []string{
		"http://proxy.example:443", "http://10.1.2.3:443", "HTTPS://proxy.example:443", "proxy.example:443",
		"https://localhost:443", "https://proxy.local:443", "https://p.localhost:443", "https://proxy:443",
		"https://proxy.example.:443", "https://*.example:443", "https://[proxy.example]:443",
		"https://127.0.0.1:443", "https://[::1]:443", "https://169.254.1.1:443", "https://1.1.1.1:443",
		"https://[2606:4700::1]:443", "https://[::ffff:10.0.0.1]:443", "https://[fd00::1%25lo0]:443",
		"https://[10.0.0.1]:443", "https://fd00::1:443", "https://10.0.0.1", "https://proxy.example",
		"https://proxy.example:0", "https://proxy.example:65536", "https://proxy.example:443:8443",
		"https://PRIVATE:pw@proxy.example:443", "https://@10.0.0.1:443", "https://proxy%2eexample:443",
		"https://proxy.example:443/PRIVATE", "https://proxy.example:443//", "https://proxy.example:443?", "https://proxy.example:443#",
	} {
		t.Setenv("https_proxy", bad)
		if _, err := in.Load("server"); err == nil || !strings.Contains(err.Error(), httpProxyFromEnv) || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("invalid first proxy accepted, bypassed or disclosed for %q: %v", bad, err)
		}
	}

	t.Setenv("https_proxy", "https://proxy.example:8443")
	for _, conflict := range []string{"enabled=false", "host=proxy.example", "port=8443", "tls=true", "public=true"} {
		if _, err := (Inputs{Properties: []string{mode, "config.http.proxy." + conflict}}).Load("server"); err == nil || !strings.Contains(err.Error(), httpProxyFromEnv) {
			t.Errorf("conflicting proxy setting %s: %v", conflict, err)
		}
	}
	cfg := filepath.Join(home, "config")
	if err := os.WriteFile(cfg, []byte(mode), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		for _, override := range []string{mode, local, "config.http.proxy.from_env=false"} {
			t.Setenv("DIGDAG_CONFIG", override)
			if _, err := (Inputs{}).Load(cmd); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
				t.Errorf("%s allowed the environment to change proxy policy: %v", cmd, err)
			}
		}
		for _, inputs := range []Inputs{in, {ConfigPath: cfg, Properties: []string{local}}} {
			s, err := inputs.Load(cmd)
			if err != nil || s.HTTP == nil || s.HTTP.Proxy != "proxy.example:8443" || !s.HTTP.ProxyTLS {
				t.Fatalf("%s lost the administrator's proxy policy: %+v %v", cmd, s.HTTP, err)
			}
		}
	}
}

func TestHTTPPublicEnvironmentProxySettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DIGDAG_CONFIG_HOME", home)
	t.Setenv("DIGDAG_CONFIG", "")
	const mode = "config.http.proxy.from_env=public_tls"
	const private = "config.http.proxy.from_env=private_tls"
	in := Inputs{Properties: []string{mode}}
	for _, key := range []string{"https_proxy", "HTTPS_PROXY", "http_proxy", "HTTP_PROXY"} {
		t.Setenv(key, "")
	}
	if _, err := in.Load("run"); err == nil || !strings.Contains(err.Error(), httpProxyFromEnv) {
		t.Fatalf("missing public proxy did not stop startup: %v", err)
	}
	if _, err := in.Load("client"); err != nil {
		t.Fatalf("submitting client required the worker's environment: %v", err)
	}

	t.Setenv("HTTP_PROXY", "https://proxy.example:8443")
	for raw, want := range map[string]string{
		"  https://Proxy.Example:08443/ ": "proxy.example:8443",
		"https://1.1.1.1:1":               "1.1.1.1:1",
		"https://[2606:4700:0::1]:65535":  "[2606:4700::1]:65535",
	} {
		t.Setenv("https_proxy", raw)
		s, err := in.Load("run")
		if err != nil || s.HTTP == nil || s.HTTP.Proxy != want || !s.HTTP.ProxyTLS || !s.HTTP.ProxyPublic || s.HTTP.ProxyCalls {
			t.Fatalf("wrong public proxy policy: %+v %v", s.HTTP, err)
		}
	}
	for _, bad := range []string{
		"http://proxy.example:443", "HTTPS://proxy.example:443", "https://proxy.example", "https://proxy.example:0",
		"https://proxy.example:65536", "https://localhost:443", "https://proxy.local:443", "https://proxy:443",
		"https://127.0.0.1:443", "https://[::1]:443", "https://10.0.0.1:443", "https://[fd00::1]:443",
		"https://169.254.169.254:443", "https://100.64.0.1:443", "https://192.0.2.1:443", "https://[2001:db8::1]:443",
		"https://[::ffff:1.1.1.1]:443", "https://[2606:4700::1%25en0]:443", "https://[1.1.1.1]:443",
		"https://PRIVATE:pw@proxy.example:443", "https://@proxy.example:443", "https://proxy%2eexample:443",
		"https://proxy.example:443/PRIVATE", "https://proxy.example:443//", "https://proxy.example:443?", "https://proxy.example:443#",
	} {
		t.Setenv("https_proxy", bad)
		if _, err := in.Load("server"); err == nil || !strings.Contains(err.Error(), httpProxyFromEnv) || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("invalid first proxy accepted, bypassed or disclosed for %q: %v", bad, err)
		}
	}

	t.Setenv("https_proxy", " ")
	for _, conflict := range []string{"enabled=false", "host=proxy.example", "port=8443", "tls=true", "public=false", "public=true"} {
		if _, err := (Inputs{Properties: []string{"config.http.proxy." + conflict, mode}}).Load("run"); err == nil || !strings.Contains(err.Error(), httpProxyFromEnv) {
			t.Errorf("conflicting proxy setting %s: %v", conflict, err)
		}
	}
	cfg := filepath.Join(home, "config")
	if err := os.WriteFile(cfg, []byte(private), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		t.Setenv("DIGDAG_CONFIG", mode)
		if _, err := (Inputs{}).Load(cmd); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
			t.Fatalf("%s allowed environment self-authorization: %v", cmd, err)
		}
		s, err := in.Load(cmd)
		if err != nil || s.HTTP == nil || !s.HTTP.ProxyPublic || !s.HTTP.ProxyTLS || s.HTTP.Proxy != "proxy.example:8443" {
			t.Fatalf("%s lost the -X public proxy grant: %+v %v", cmd, s.HTTP, err)
		}
		s, err = (Inputs{ConfigPath: cfg, Properties: []string{mode}, Params: []string{mode}}).Load(cmd)
		if err != nil || s.HTTP == nil || s.HTTP.ProxyPublic || !s.HTTP.ProxyTLS || s.HTTP.Proxy != "proxy.example:8443" {
			t.Fatalf("%s widened the explicit file's private grant: %+v %v", cmd, s.HTTP, err)
		}
	}
}

func TestHTTPCallProxySettings(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	const share = "config.http_call.proxy.enabled=true"
	const enabled = "config.http.proxy.enabled=true"
	const host = "config.http.proxy.host=127.0.0.1"
	const port = "config.http.proxy.port=3128"
	for _, keys := range [][]string{
		{share}, {host, port, share, "config.http.proxy.enabled=false"},
		{enabled, host, port, "config.http_call.proxy.enabled=PRIVATE"},
		{enabled, host, port, share, "config.http_call.proxy.host=127.0.0.2"},
	} {
		if _, err := (Inputs{Properties: keys}).Load("run"); err == nil || !strings.Contains(err.Error(), "config.http_call.proxy.") || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("invalid call proxy accepted or disclosed: %v", err)
		}
	}
	cfg := filepath.Join(t.TempDir(), "shared.properties")
	if err := os.WriteFile(cfg, []byte(share+"\n"+enabled+"\n"+host+"\n"+port), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		t.Setenv("DIGDAG_CONFIG", share)
		in := Inputs{Properties: []string{enabled, host, port}}
		if _, err := in.Load(cmd); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
			t.Errorf("%s let the environment enable executable downloads: %v", cmd, err)
		}
		in.Properties = append(in.Properties, "config.http_call.proxy.enabled=false")
		s, err := in.Load(cmd)
		if err != nil || s.HTTP == nil || s.HTTP.ProxyCalls || s.HTTP.Proxy != "127.0.0.1:3128" {
			t.Fatalf("%s lost the data-only route: %+v %v", cmd, s.HTTP, err)
		}
		in.ConfigPath = cfg
		s, err = in.Load(cmd)
		if err != nil || s.HTTP == nil || !s.HTTP.ProxyCalls || s.HTTP.Proxy != "127.0.0.1:3128" {
			t.Fatalf("%s did not apply the explicit file: %+v %v", cmd, s.HTTP, err)
		}
	}
}

func TestHTTPProxyTLSSettings(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	const key = "config.http.proxy.tls"
	const enabled = "config.http.proxy.enabled=true"
	cfg := filepath.Join(t.TempDir(), "proxy.properties")
	if err := os.WriteFile(cfg, []byte("config.http.proxy.host=::1\nconfig.http.proxy.port=3128\n"+key+"=true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		t.Setenv("DIGDAG_CONFIG", key+"=false")
		in := Inputs{Properties: []string{enabled, "config.http.proxy.host=127.0.0.1", "config.http.proxy.port=3128"}}
		if _, err := in.Load(cmd); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
			t.Fatalf("%s allowed the environment to select plaintext CONNECT", cmd)
		}
		in.ConfigPath = cfg
		in.Params = []string{key + "=false"}
		s, err := in.Load(cmd)
		if err != nil || s.HTTP == nil || s.HTTP.Proxy != "[::1]:3128" || !s.HTTP.ProxyTLS || s.HTTP.ProxyCalls {
			t.Fatalf("%s failed to enforce the file's TLS data-only route: %+v %v", cmd, s.HTTP, err)
		}
		in.Properties = nil
		s, err = in.Load(cmd)
		if err != nil || s.HTTP != nil && (s.HTTP.Proxy != "" || s.HTTP.ProxyTLS) {
			t.Fatalf("%s enabled a proxy from tls alone: %+v %v", cmd, s.HTTP, err)
		}
	}
}

func TestHTTPPrivateProxySettings(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	const tls = "config.http.proxy.tls=true"
	proxy := func(host string, extra ...string) Inputs {
		return Inputs{Properties: append([]string{"config.http.proxy.enabled=true", "config.http.proxy.port=3128", "config.http.proxy.host=" + host}, extra...)}
	}
	for host, want := range map[string]string{
		"10.0.0.1": "10.0.0.1:3128", "172.16.0.1": "172.16.0.1:3128", "172.31.255.254": "172.31.255.254:3128",
		"192.168.1.1": "192.168.1.1:3128", "fc00::1": "[fc00::1]:3128", "FD00:0::1": "[fd00::1]:3128",
		"PRIVATE.example": "private.example:3128", "Proxy-1.Corp.Example": "proxy-1.corp.example:3128",
	} {
		s, err := proxy(host, tls).Load("run")
		if err != nil || s.HTTP == nil || s.HTTP.Proxy != want || !s.HTTP.ProxyTLS || s.HTTP.ProxyCalls {
			t.Errorf("%s: wrong private proxy policy: %+v %v", host, s.HTTP, err)
		}
		for _, in := range []Inputs{proxy(host), proxy(host, tls, "config.http.proxy.tls=false")} {
			if _, err := in.Load("run"); err == nil || !strings.Contains(err.Error(), tls) {
				t.Errorf("%s: expected a TLS requirement, got %v", host, err)
			}
		}
	}
	for _, host := range []string{
		"PRIVATE", "LOCALHOST", "proxy.localhost", "proxy.local", "proxy.example.", "proxy..example", "proxy.123",
		"*.example", "-proxy.example", "proxy_.example", "https://PRIVATE.example", "PRIVATE.example:443",
		"PRIVATE@10.0.0.1", "10.0.0.1:443", "10.1", "010.0.0.1", "172.15.255.255", "172.32.0.1",
		"100.64.0.1", "169.254.169.254", "1.1.1.1", "192.0.2.1", "2001:db8::1", "fe80::1", "fd00::1%lo0",
		"::ffff:10.0.0.1", "[fd00::1]", "ff02::1", "::",
	} {
		if _, err := proxy(host, tls).Load("server"); err == nil || !strings.Contains(err.Error(), "config.http.proxy.host") || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("unsafe proxy host %q accepted or disclosed: %v", host, err)
		}
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		t.Setenv("DIGDAG_CONFIG", tls)
		if _, err := proxy("10.0.0.1").Load(cmd); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
			t.Errorf("%s allowed the environment to authorize a private proxy: %v", cmd, err)
		}
		for _, host := range []string{"fd00::1", "proxy.example"} {
			t.Setenv("DIGDAG_CONFIG", "config.http.proxy.host="+host)
			in := Inputs{Properties: []string{"config.http.proxy.enabled=true", "config.http.proxy.port=3128", tls}}
			if _, err := in.Load(cmd); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
				t.Errorf("%s allowed the environment to select a private proxy: %v", cmd, err)
			}
		}
	}
}

func TestHTTPPublicProxySettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DIGDAG_CONFIG_HOME", home)
	t.Setenv("DIGDAG_CONFIG", "")
	const public = "config.http.proxy.public=true"
	const off = "config.http.proxy.public=false"
	const enabled = "config.http.proxy.enabled=true"
	const port = "config.http.proxy.port=8443"
	const host = "config.http.proxy.host="
	const tls = "config.http.proxy.tls=true"
	for addr, want := range map[string]string{
		"1.1.1.1": "1.1.1.1:8443", "2606:4700:0::1": "[2606:4700::1]:8443", "Proxy.Example": "proxy.example:8443",
	} {
		for _, keys := range [][]string{{public, host + addr, port, tls, enabled}, {enabled, port, tls, host + addr, public}} {
			s, err := (Inputs{Properties: keys}).Load("run")
			if err != nil || s.HTTP == nil || !s.HTTP.ProxyPublic || !s.HTTP.ProxyTLS || s.HTTP.ProxyCalls || s.HTTP.Proxy != want {
				t.Errorf("wrong public proxy policy for %s: %+v %v", addr, s.HTTP, err)
			}
		}
	}
	for _, addr := range []string{
		"localhost", "127.0.0.1", "::1", "10.0.0.1", "fd00::1", "169.254.169.254", "100.64.0.1", "192.0.2.1",
		"2001:db8::1", "2002:7f00::1", "::ffff:1.1.1.1", "2606:4700::1%lo0", "[2606:4700::1]", "PRIVATE@proxy.example",
	} {
		in := Inputs{Properties: []string{enabled, host + addr, port, tls, public}}
		if _, err := in.Load("server"); err == nil || !strings.Contains(err.Error(), httpProxyHost) || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("unsafe public proxy host %q accepted or disclosed: %v", addr, err)
		}
	}
	for _, keys := range [][]string{
		{public}, {"config.http.proxy.enabled=false", public}, {"config.http.proxy.public=PRIVATE"},
		{enabled, public, port, tls}, {enabled, public, host + "proxy.example", tls},
		{enabled, public, host + "proxy.example", port}, {enabled, public, host + "1.1.1.1", port, "config.http.proxy.tls=false"},
		{enabled, off, host + "1.1.1.1", port, tls},
	} {
		if _, err := (Inputs{Properties: keys, Params: []string{public, tls}}).Load("run"); err == nil || !strings.Contains(err.Error(), "config.http.proxy.") || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("invalid public proxy accepted or disclosed: %v", err)
		}
	}
	cfg := filepath.Join(home, "config")
	if err := os.WriteFile(cfg, []byte(strings.Join([]string{enabled, host + "proxy.example", port, tls, public}, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"run", "server", "scheduler"} {
		for _, value := range []string{off, public} {
			t.Setenv("DIGDAG_CONFIG", value)
			if _, err := (Inputs{}).Load(cmd); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
				t.Errorf("%s allowed environment selection of the proxy class: %v", cmd, err)
			}
		}
		in := Inputs{Properties: []string{off}, Params: []string{public}}
		if s, err := in.Load(cmd); err != nil || s.HTTP == nil || s.HTTP.ProxyPublic || s.HTTP.Proxy != "proxy.example:8443" {
			t.Fatalf("%s lost the private route after -X: %+v %v", cmd, s.HTTP, err)
		}
		in.ConfigPath = cfg
		if s, err := in.Load(cmd); err != nil || s.HTTP == nil || !s.HTTP.ProxyPublic {
			t.Fatalf("%s ignored the explicit file's public route: %+v %v", cmd, s.HTTP, err)
		}
	}
}

func TestHTTPProxySettings(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	const enabled = "config.http.proxy.enabled=true"
	const host = "config.http.proxy.host=127.0.0.1"
	const port = "config.http.proxy.port=3128"
	for _, bad := range []string{
		"host=", "host=localhost", "host=127.1", "host=PRIVATE@127.0.0.1", "host=127.0.0.1:123",
		"host=::1%lo0", "host=::ffff:127.0.0.1", "host=10.1.2.3", "host=1.1.1.1", "host=0.0.0.0",
		"port=", "port=0", "port=-1", "port=65536", "port=PRIVATE", "tls=1", "tls=PRIVATE", "enabled=1",
	} {
		in := Inputs{Properties: []string{enabled, host, port, "config.http.proxy." + bad}}
		if _, err := in.Load("run"); err == nil || !strings.Contains(err.Error(), "config.http.proxy.") || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("unsafe proxy setting %q accepted or disclosed: %v", bad, err)
		}
	}
	for _, keys := range [][]string{{enabled, host}, {enabled, port}} {
		if _, err := (Inputs{Properties: keys}).Load("server"); err == nil {
			t.Fatal("incomplete proxy configuration enabled the server")
		}
	}
	cfg := filepath.Join(t.TempDir(), "proxy.properties")
	if err := os.WriteFile(cfg, []byte("config.http.proxy.host=0:0:0:0:0:0:0:1\nconfig.http.proxy.port=03128\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIGDAG_CONFIG", "config.http.proxy.enabled=false")
	if s, err := (Inputs{}).Load("run"); err != nil || s.HTTP != nil && s.HTTP.Proxy != "" {
		t.Fatalf("disabled proxy changed direct mode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("DIGDAG_CONFIG_HOME"), "config"), []byte(enabled+"\n"+host+"\n"+port), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Inputs{}).Load("run"); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
		t.Fatal("environment bypassed a required proxy")
	}
	t.Setenv("DIGDAG_CONFIG", enabled+"\n"+host+"\n"+port)
	for _, cmd := range []string{"run", "server", "scheduler"} {
		for _, keys := range [][]string{nil, {enabled, host}, {host, port}, {enabled, port}} {
			if _, err := (Inputs{Properties: keys}).Load(cmd); err == nil || !strings.Contains(err.Error(), "DIGDAG_CONFIG") {
				t.Errorf("%s accepted an environment-selected route: %v", cmd, err)
			}
		}
		s, err := (Inputs{ConfigPath: cfg, Properties: []string{host, enabled, "config.http.proxy.tls=false"}, Params: []string{"config.http.proxy.port=123"}}).Load(cmd)
		if err != nil || s.HTTP == nil || s.HTTP.Proxy != "[::1]:3128" || s.HTTP.ProxyTLS {
			t.Errorf("%s: wrong proxy after overrides: %+v %v", cmd, s.HTTP, err)
		}
	}
}
