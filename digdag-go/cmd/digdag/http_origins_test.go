package main

import (
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHTTPAllowedOrigins(t *testing.T) {
	t.Chdir(project(t))
	var requests atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !strings.HasPrefix(r.Host, "localhost:") || r.URL.RequestURI() != "/item%2Fone?k=v" {
			t.Errorf("wrong authority or target: %s %s", r.Host, r.RequestURI)
		}
		io.WriteString(w, "delivered")
	}))
	defer sink.Close()
	origin := strings.Replace(sink.URL, "127.0.0.1", "localhost", 1)
	write(t, "job.dig", `+get:
  http>: ${url}/item%2Fone?k=v
  allowed_origins: ${url}
  store_content: true
  retry: false
+read: {sh>: 'echo ${http.last_status}-${http.last_content} >> trace'}
`)
	key := "config.http.allowed_origins="
	args := []string{"job", "-t", "2016-01-01", "-p", "url=" + origin, "-p", key + origin}
	invoke(t, "numeric loopback", args...)
	t.Setenv("DIGDAG_CONFIG", key+origin)
	invoke(t, "numeric loopback", append(args, "-X"+key)...)
	write(t, "strict", key+"https://localhost:443\n")
	invoke(t, "numeric loopback", append(args, "-X"+key+origin, "-c", "strict")...)
	if requests.Load() != 0 {
		t.Fatal("parameter or a lower precedence grant enabled HTTP")
	}
	write(t, "bad", key+origin+",https://PRIVATE@api.example\n")
	if _, err := captureLocal(t, "run", "job", "-c", "bad", "-p", "url="+origin); err == nil || !strings.Contains(err.Error(), "config.http.allowed_origins") || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("malformed grant not rejected safely: %v", err)
	}
	t.Setenv("HTTP_PROXY", sink.URL+"/unwanted")
	invoke(t, "", args...)
	invoke(t, "", append(args, "--start", "+read")...)
	expectFile(t, "trace", "200-delivered\n200-delivered\n")
	if requests.Load() != 1 {
		t.Fatal("resume refetched a stored result")
	}
	invoke(t, "notification.http.url", append(args, "-Xnotification.type=http", "-Xnotification.http.url="+origin)...)
}

func TestCompatHTTPOrigins(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+get: {http>: 'https://API.example:443/${PRIVATE}'}
+code: {_type: http_call, _command: 'https://api.example/definition'}
+ip: {http>: 'http://[2606:4700:4700::1111]/data'}
`)
	check := []string{"check", "--compat", "-Xconfig.http.allowed_origins=https://api.example, http://[2606:4700:4700::1111]:80"}
	out := compatibility(t, true, check...)
	expectIssues(t, out, "+job+code: http_call> URL", "config.http_call.allowed_origins", "1 static issues")
	call := "-Xconfig.http_call.allowed_origins=https://api.example"
	out = compatibility(t, false, append(check, call)...)
	expectIssues(t, out, "0 static issues", "REVIEW +job+get:")
	out = compatibility(t, true, "check", "--compat", call)
	expectIssues(t, out, "+job+get: http> URL", "+job+ip: http> URL", "2 static issues")
	for _, bad := range []string{
		"https://PRIVATE@api.example", "https://api.example/", "https://api.example?", "https://api.example#", "https://api.example:",
		"https://*.example", "https://api.example.", "https://api..example", "https://intranet", "https://api.local", "https://測試.example",
		"https://[api.example]", "https://api.example:0", "https://api.example:65536", "ftp://api.example", "https://api.example,",
		"https://10.1.1.1", "https://169.254.169.254", "http://[fd00::1]", "http://[::1%25lo0]", "https://127.1", "http://2130706433",
	} {
		out := compatibility(t, true, "check", "--compat", "-Xconfig.http.allowed_origins=https://api.example,"+bad)
		expectIssues(t, out, "invalid or unsupported config.http.allowed_origins", "+job+get: http> URL")
	}
	out = compatibility(t, true, "check", "--compat", "-Xconfig.http_call.allowed_origins=http://api.example")
	expectIssues(t, out, "invalid or unsupported config.http_call.allowed_origins")
	write(t, "job.dig", `+get: {http>: 'http://api.example/users', headers: [{Authorization: PRIVATE}]}
+other: {http>: 'http://api.example:81/users'}
+child: {http>: 'http://child.api.example/users'}
`)
	out = compatibility(t, true, "check", "--compat", "-Xconfig.http.allowed_origins=http://api.example")
	expectIssues(t, out, "+job+get: http> use HTTPS", "+job+other: http> URL", "+job+child: http> URL")
}

func TestCompatHTTPProxy(t *testing.T) {
	t.Chdir(project(t))
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("static inspection contacted the proxy")
	}))
	defer proxy.Close()
	_, port, _ := net.SplitHostPort(proxy.Listener.Addr().String())
	write(t, "cfg", "config.http.proxy.enabled=true\nconfig.http.proxy.host=127.0.0.1\nconfig.http.proxy.port="+port+`
config.http.allowed_origins=https://api.example,http://api.example
config.http.allowed_private_origins=https://orders.example
config.http_call.allowed_origins=https://api.example
`)
	write(t, "job.dig", `+public: {http>: 'https://api.example/data'}
+private: {http>: 'https://orders.example/data'}
+plain: {http>: 'http://api.example/${PRIVATE}'}
+local: {http>: 'http://127.0.0.1/'}
+call: {http_call>: 'https://api.example/workflow'}
+dynamic: {http_call>: '${PRIVATE}'}
+user: {http>: 'https://api.example/data', proxy: {enabled: true}}
+denied: {http>: 'https://PRIVATE.example'}
`)
	out := compatibility(t, true, "check", "--compat", "-c", "cfg", "-Xconfig.http.proxy.enabled=false")
	expectIssues(t, out, "6 static issues", "+job+plain: http> requires HTTPS", "+job+local: http> requires HTTPS",
		"+job+call: http_call> not supported with config.http.proxy.enabled", "+job+dynamic: http_call> not supported",
		"+job+user: http> unsupported proxy.enabled", "+job+denied: http> URL requires an HTTPS origin")

	write(t, "job.dig", `+call: {http_call>: 'https://api.example/workflow'}
+private: {http_call>: 'https://flows.example/${PRIVATE}'}
+data: {http_call>: 'https://orders.example/workflow'}
+plain: {http_call>: 'http://127.0.0.1/${PRIVATE}'}
+dynamic: {http_call>: '${PRIVATE}'}
`)
	const share = "-Xconfig.http_call.proxy.enabled=true"
	out = compatibility(t, true, "check", "--compat", "-c", "cfg", share, "-Xconfig.http.proxy.tls=true", "-Xconfig.http_call.allowed_private_origins=https://flows.example")
	expectIssues(t, out, "2 static issues", "+job+data: http_call> URL requires an HTTPS origin in config.http_call.allowed_origins",
		"+job+plain: http_call> requires HTTPS", "REVIEW +job+dynamic:")
	out = compatibility(t, true, "check", "--compat", share)
	expectIssues(t, out, "local: invalid or unsupported config.http_call.proxy.enabled", "server: invalid or unsupported config.http_call.proxy.enabled")
}

func TestCompatHTTPTaskProxy(t *testing.T) {
	t.Chdir(project(t))
	write(t, "cfg", `config.http.allowed_proxies=https://[::1]:8443,http://127.0.0.1:3128
config.http.allowed_origins=https://api.example
config.http.allowed_private_origins=https://orders.example
config.http_call.allowed_origins=https://api.example
`)
	write(t, "job.dig", `_export:
  http: {proxy: {enabled: true, host: '::1', port: 8443, tls: true}}
+data: {http>: 'https://api.example/data'}
+private: {http>: 'https://orders.example/data', proxy: {host: 127.0.0.1, port: '3128', tls: false}}
+disabled: {http>: 'http://127.0.0.1/', proxy: {enabled: false}}
+dynamic: {http>: 'https://api.example/data', proxy: {port: '${PRIVATE}'}}
+switch: {http>: 'https://api.example/data', proxy: {enabled: '${PRIVATE}'}}
+call: {http_call>: 'https://api.example/workflow'}
+plain: {http>: 'http://127.0.0.1/${PRIVATE}'}
+unlisted: {http>: 'https://api.example/data', proxy: {tls: false}}
+invalid: {http>: 'https://api.example/data', proxy: {host: PRIVATE}}
+credential: {http>: 'https://api.example/data', proxy: {user: PRIVATE}}
+denied: {http>: 'https://PRIVATE.example'}
`)
	out := compatibility(t, true, "check", "--compat", "-c", "cfg")
	expectIssues(t, out, "6 static issues", "REVIEW +job+dynamic:", "REVIEW +job+switch:", "+job+call: http_call> unsupported proxy.enabled",
		"+job+plain: http> requires HTTPS", "+job+unlisted: http> proxy host, port and tls",
		"+job+invalid: http> proxy requires a numeric loopback", "+job+credential: http> unsupported proxy option",
		"+job+denied: http> URL requires an HTTPS origin")
	write(t, "job.dig", "+before: {sh>: touch wrong}\n")
	const bad = "-Xconfig.http.allowed_proxies=https://PRIVATE:pw@127.0.0.1:443"
	out = compatibility(t, true, "check", "--compat", bad)
	expectIssues(t, out, "local: invalid or unsupported config.http.allowed_proxies", "server: invalid or unsupported config.http.allowed_proxies")
	invoke(t, "config.http.allowed_proxies", "job", "--no-save", bad)
	expectMissing(t, "wrong")
}

func TestCompatHTTPPrivateTaskProxy(t *testing.T) {
	t.Chdir(project(t))
	const key = "config.http.allowed_private_proxies"
	const list = key + "=https://Proxy.Example:8443,https://[fd00::1]:443"
	write(t, "cfg", list+`
config.http.allowed_origins=https://api.example,https://localhost,https://[::1]
config.http.allowed_private_origins=https://orders.example
config.http_call.allowed_origins=https://api.example
`)
	write(t, "job.dig", `_export:
  http: {proxy: {enabled: true, host: PROXY.example, port: 8443, tls: true}}
+data: {http>: 'https://api.example/read'}
+orders: {http>: 'https://orders.example/', proxy: {host: 'fd00::1', port: 443}}
+call: {http_call>: 'https://api.example/code'}
+disabled: {http>: 'http://127.0.0.1/', proxy: {enabled: false}}
+dynamic: {http>: 'https://api.example/read', proxy: {port: '${PRIVATE}'}}
+name: {http>: 'https://localhost/${PRIVATE}', proxy: {host: '${PRIVATE}'}}
+loop: {http>: 'https://[::1]'}
+plain: {http>: 'http://api.example/'}
+tls: {http>: 'https://api.example/', proxy: {host: '${PRIVATE}', tls: false}}
+other: {http>: 'https://orders.example/', proxy: {host: PRIVATE.example}}
+missing: {http>: 'https://PRIVATE.example/'}
`)
	out := compatibility(t, true, "check", "--compat", "-c", "cfg")
	expectIssues(t, out, "7 static issues", "REVIEW +job+dynamic:", "REVIEW +job+name:",
		"+job+call: http_call> unsupported proxy.enabled", "+job+name: http> loopback destinations",
		"+job+loop: http> loopback destinations", "+job+plain: http> requires HTTPS",
		"+job+tls: http> proxy host, port and tls", "+job+other: http> proxy host, port and tls",
		"+job+missing: http> URL requires an HTTPS origin")
	write(t, "job.dig", "+fetch: {http>: 'https://localhost/', proxy: {enabled: true, host: '${PRIVATE}', port: 8443, tls: true}}\n")
	out = compatibility(t, false, "check", "--compat", "-c", "cfg", "-Xconfig.http.allowed_proxies=https://[::1]:8443")
	expectIssues(t, out, "0 static issues", "REVIEW +job+fetch:")
	write(t, "job.dig", "+before: {sh>: touch wrong}\n")
	bad := "-X" + key + "=https://PRIVATE:pw@proxy.example:443"
	out = compatibility(t, true, "check", "--compat", bad)
	expectIssues(t, out, "local: invalid or unsupported "+key, "server: invalid or unsupported "+key)
	invoke(t, key, "job", "--no-save", bad)
	expectMissing(t, "wrong")

	write(t, "job.dig", "+fetch: {http>: 'https://localhost/', proxy: {enabled: true, host: '${chosen}', port: 8443, tls: true}}\n")
	invoke(t, "unsupported proxy.enabled", "job", "--no-save", "-p", list, "-p", "chosen=proxy.example")
	invoke(t, "loopback destinations", "job", "--no-save", "-c", "cfg", "-p", "chosen=proxy.example")
	invoke(t, "must match", "job", "--no-save", "-c", "cfg", "-p", "chosen=other.example")
}

func TestCompatHTTPPublicTaskProxy(t *testing.T) {
	t.Chdir(project(t))
	write(t, "cfg", `config.http.allowed_public_proxies=https://proxy.example:8443
config.http.allowed_private_proxies=https://internal.example:8443
config.http.allowed_origins=https://api.example,https://localhost
config.http.allowed_private_origins=https://orders.example
config.http_call.allowed_origins=https://api.example
`)
	write(t, "job.dig", `_export:
  http: {proxy: {enabled: true, host: PROXY.example, port: 8443, tls: true}}
+data: {http>: 'https://api.example/read'}
+internal: {http>: 'https://orders.example/', proxy: {host: internal.example}}
+private: {http>: 'https://orders.example/'}
+loop: {http>: 'https://localhost/'}
+call: {http_call>: 'https://api.example/code'}
+switch: {http>: 'https://orders.example/', proxy: {host: '${PRIVATE}'}}
+dynamic: {http>: 'https://orders.example/', proxy: {port: '${PRIVATE}'}}
+plain: {http>: 'https://api.example/', proxy: {tls: false}}
`)
	out := compatibility(t, true, "check", "--compat", "-c", "cfg")
	expectIssues(t, out, "5 static issues", "+job+private: http> URL requires a public HTTPS origin",
		"+job+loop: http> loopback destinations", "+job+call: http_call> unsupported proxy.enabled",
		"REVIEW +job+switch:", "REVIEW +job+dynamic:", "+job+dynamic: http> URL requires a public HTTPS origin",
		"+job+plain: http> proxy host, port and tls")
}

func TestCompatHTTPEnvironmentProxy(t *testing.T) {
	t.Chdir(project(t))
	const env = "-Xconfig.http.proxy.from_env=true"
	write(t, "job.dig", "+before: {sh>: touch wrong}\n")
	t.Setenv("https_proxy", "https://PRIVATE:pw@127.0.0.1:8443")
	out := compatibility(t, true, "check", "--compat", env)
	expectIssues(t, out, "local: invalid or unsupported config.http.proxy.from_env", "server: invalid or unsupported config.http.proxy.from_env")
	invoke(t, "config.http.proxy.from_env", "job", "--no-save", env)
	expectMissing(t, "wrong")

	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("static inspection contacted the proxy")
	}))
	defer proxy.Close()
	t.Setenv("https_proxy", proxy.URL)
	write(t, "job.dig", `+data: {http>: 'https://api.example/data'}
+code: {http_call>: 'https://api.example/child'}
+plain: {http>: 'http://127.0.0.1/'}
`)
	args := []string{"check", "--compat", env, "-Xconfig.http.allowed_origins=https://api.example"}
	out = compatibility(t, true, args...)
	expectIssues(t, out, "2 static issues", "+job+code: http_call> not supported", "+job+plain: http> requires HTTPS")
	out = compatibility(t, true, append(args, "-Xconfig.http_call.proxy.enabled=true")...)
	expectIssues(t, out, "2 static issues", "+job+code: http_call> URL requires an HTTPS origin in config.http_call.allowed_origins")

	const private = "-Xconfig.http.proxy.from_env=private_tls"
	t.Setenv("https_proxy", "https://PRIVATE:pw@proxy.example:8443")
	write(t, "job.dig", "+before: {sh>: touch wrong}\n")
	out = compatibility(t, true, "check", "--compat", private)
	expectIssues(t, out, "local: invalid or unsupported config.http.proxy.from_env", "server: invalid or unsupported config.http.proxy.from_env")
	invoke(t, "config.http.proxy.from_env", "job", "--no-save", private)
	expectMissing(t, "wrong")

	t.Setenv("https_proxy", "https://proxy.example:8443")
	write(t, "job.dig", `+data: {http>: 'https://orders.example/data'}
+code: {http_call>: 'https://flows.example/run'}
+local: {http>: 'https://127.0.0.1/'}
`)
	args = []string{"check", "--compat", private, "-Xconfig.http.allowed_private_origins=https://orders.example",
		"-Xconfig.http_call.allowed_private_origins=https://flows.example", "-Xconfig.http.allowed_origins=https://127.0.0.1"}
	out = compatibility(t, true, args...)
	expectIssues(t, out, "2 static issues", "+job+code: http_call> not supported", "+job+local: http> loopback destinations")
	out = compatibility(t, true, append(args, "-Xconfig.http_call.proxy.enabled=true")...)
	expectIssues(t, out, "1 static issues", "+job+local: http> loopback destinations")
}

func TestCompatHTTPPrivateProxy(t *testing.T) {
	t.Chdir(project(t))
	const cfg = `config.http.proxy.enabled=true
config.http.proxy.port=3128
config.http.allowed_origins=https://localhost,https://[::1],https://api.example
config.http_call.allowed_origins=https://127.0.0.2,https://[::ffff:127.0.0.1]
config.http_call.allowed_private_origins=https://flows.example
config.http.proxy.host=`
	write(t, "job.dig", `+before: {sh>: touch wrong}
+data: {http>: 'https://api.example/read'}
+code: {http_call>: 'https://flows.example/run'}
+name: {http>: 'https://LOCALHOST/${PRIVATE}'}
+v6: {http>: 'https://[::1]'}
+v4: {http_call>: 'https://127.0.0.2'}
+mapped: {http_call>: 'https://[::ffff:127.0.0.1]'}
`)
	for _, host := range []string{"fd00::1", "Proxy.Corp.Example"} {
		write(t, "cfg", cfg+host+"\n")
		invoke(t, "config.http.proxy.tls=true", "job", "--no-save", "-c", "cfg", "-p", "config.http.proxy.tls=true")
		expectMissing(t, "wrong")
		args := []string{"check", "--compat", "-c", "cfg", "-Xconfig.http.proxy.tls=true"}
		out := compatibility(t, true, args...)
		expectIssues(t, out, "+job+code: http_call> not supported with config.http.proxy.enabled")
		out = compatibility(t, true, append(args, "-Xconfig.http_call.proxy.enabled=true")...)
		expectIssues(t, out, "4 static issues", "+job+name: http> loopback destinations", "+job+v6: http> loopback destinations",
			"+job+v4: http_call> loopback destinations", "+job+mapped: http_call> loopback destinations")
		expectMissing(t, "wrong")
	}
}

func TestCompatHTTPPublicProxy(t *testing.T) {
	t.Chdir(project(t))
	const public = "-Xconfig.http.proxy.public=true"
	const env = "-Xconfig.http.proxy.from_env=public_tls"
	const grants = `config.http.allowed_origins=https://api.example,https://localhost,https://[::1]
config.http.allowed_private_origins=https://orders.example,https://10.0.0.1
config.http_call.allowed_origins=https://flows.example,https://[::ffff:127.0.0.1]
config.http_call.allowed_private_origins=https://code.example,https://[fd00::1]
`
	write(t, "cfg", `config.http.proxy.enabled=true
config.http.proxy.host=proxy.example
config.http.proxy.port=8443
`+grants)
	write(t, "grants", grants)
	write(t, "job.dig", "+before: {sh>: touch wrong}\n")
	invoke(t, "config.http.proxy.tls=true", "job", "--no-save", "-c", "cfg", public)
	expectMissing(t, "wrong")
	t.Setenv("https_proxy", "https://PRIVATE:pw@proxy.example:8443")
	out := compatibility(t, true, "check", "--compat", env)
	expectIssues(t, out, "local: invalid or unsupported config.http.proxy.from_env", "server: invalid or unsupported config.http.proxy.from_env")
	invoke(t, "config.http.proxy.from_env", "job", "--no-save", env)
	expectMissing(t, "wrong")
	t.Setenv("https_proxy", "https://proxy.example:8443")
	write(t, "job.dig", `+read: {http>: 'https://api.example/data'}
+run: {http_call>: 'https://flows.example/child'}
+local: {http>: 'https://localhost/data'}
+loop: {http>: 'https://[::1]'}
+mapped: {http_call>: 'https://[::ffff:127.0.0.1]'}
+private: {http>: 'https://orders.example/${PRIVATE}'}
+ip: {http>: 'https://10.0.0.1/'}
+code: {http_call>: 'https://code.example/run'}
+ula: {http_call>: 'https://[fd00::1]/'}
+onlydata: {http_call>: 'https://api.example/data'}
`)
	for _, args := range [][]string{
		{"check", "--compat", "-c", "cfg", public, "-Xconfig.http.proxy.tls=true"},
		{"check", "--compat", "-c", "grants", env},
	} {
		out := compatibility(t, true, args...)
		expectIssues(t, out, "+job+run: http_call> not supported with config.http.proxy.enabled")
		out = compatibility(t, true, append(args, "-Xconfig.http_call.proxy.enabled=true")...)
		expectIssues(t, out, "8 static issues", "+job+local: http> loopback destinations", "+job+loop: http> loopback destinations",
			"+job+mapped: http_call> loopback destinations", "+job+private: http> URL requires a public HTTPS origin in config.http.allowed_origins",
			"+job+ip: http> URL requires a public HTTPS origin", "+job+code: http_call> URL requires a public HTTPS origin in config.http_call.allowed_origins",
			"+job+ula: http_call> URL requires a public HTTPS origin", "+job+onlydata: http_call> URL requires a public HTTPS origin")
		if strings.Contains(out, "allowed_private_origins") {
			t.Error("public proxy recommended a private grant")
		}
	}
	out = compatibility(t, true, "check", "--compat", public, "-Xconfig.http_call.proxy.enabled=true")
	expectIssues(t, out, "local: invalid or unsupported config.http.proxy.public", "server: invalid or unsupported config.http.proxy.public",
		"local: invalid or unsupported config.http_call.proxy.enabled", "server: invalid or unsupported config.http_call.proxy.enabled")
}

func TestCompatHTTPPrivateOrigins(t *testing.T) {
	t.Chdir(project(t))
	const key = "config.http.allowed_private_origins="
	const grants = "https://api.example,https://10.1.2.3:8443,https://[fd00::1]"
	write(t, "job.dig", `+name: {http>: 'https://API.example:443/data'}
+ip: {http>: 'https://10.1.2.3:8443/path'}
+v6: {http>: 'https://[fd00:0::1]/path'}
`)
	check := []string{"check", "--compat"}
	out := compatibility(t, true, append(check, "-p", key+"https://api.example")...)
	expectIssues(t, out, "config.http.allowed_private_origins", "3 static issues")
	t.Setenv("DIGDAG_CONFIG", key+grants)
	compatibility(t, false, check...)
	out = compatibility(t, true, append(check, "-X"+key)...)
	expectIssues(t, out, "3 static issues")
	write(t, "cfg", key+grants+"\n")
	compatibility(t, false, append(check, "-X"+key, "-c", "cfg")...)

	write(t, "job.dig", `+code: {http_call>: 'https://api.example/definition'}
+plain: {http>: 'http://api.example:443/data'}
+port: {http>: 'https://10.1.2.3/data'}
+alias: {http>: 'https://child.api.example/data'}
`)
	out = compatibility(t, true, check...)
	expectIssues(t, out, "+job+code: http_call> URL", "config.http_call.allowed_origins", "+job+plain: http> URL",
		"+job+port: http> URL", "+job+alias: http> URL", "4 static issues")
	t.Setenv("DIGDAG_CONFIG", "")
	write(t, "job.dig", "+first: {sh>: touch wrong}\n+get: {http>: 'https://api.example/path', retry: false}\n")
	for _, bad := range []string{
		"http://10.1.2.3", "http://api.example", "https://1.1.1.1", "https://127.0.0.1", "https://localhost",
		"https://[::1]", "https://[::ffff:10.1.2.3]", "https://[fd00::1%25en0]", "https://[fe80::1]",
		"https://169.254.169.254", "https://100.64.1.1", "https://*.example", "https://intranet", "https://api.example.",
		"https://PRIVATE@api.example", "https://api.example/", "https://api.example?", "https://api.example#",
		"https://api.example:0", "https://api.example:65536", "",
	} {
		arg := "-X" + key + "https://api.example," + bad
		out := compatibility(t, true, append(check, arg)...)
		expectIssues(t, out, "invalid or unsupported config.http.allowed_private_origins", "+job+get: http> URL")
		invoke(t, "config.http.allowed_private_origins", "job", arg, "--no-save")
	}
	private, public := "-X"+key+grants, "-Xconfig.http.allowed_origins=https://API.example:443"
	invoke(t, "must not overlap", "job", private, public, "--no-save")
	invoke(t, "must not overlap", "job", public, private, "--no-save")
	expectMissing(t, "wrong")
}

func TestCompatHTTPCallPrivateOrigins(t *testing.T) {
	t.Chdir(project(t))
	const key = "config.http_call.allowed_private_origins"
	const grants = "https://flow.example,https://10.1.2.3:8443,https://[fd00::1]"
	const data = "-Xconfig.http.allowed_private_origins=" + grants
	const code = "-X" + key + "=" + grants
	write(t, "job.dig", `+read: {http>: 'https://flow.example/data'}
+fetch: {http_call>: 'https://FLOW.example:443/task'}
+ip: {_type: http_call, _command: 'https://10.1.2.3:8443/task'}
+v6: {http_call>: 'https://[fd00:0::1]/task'}
`)
	check := []string{"check", "--compat"}
	out := compatibility(t, true, append(check, data, "-p", key+"=https://flow.example")...)
	expectIssues(t, out, "+job+fetch: http_call> URL", key, "+job+ip: http_call> URL", "+job+v6: http_call> URL", "3 static issues")
	out = compatibility(t, true, append(check, code)...)
	expectIssues(t, out, "+job+read: http> URL", "1 static issues")
	compatibility(t, false, append(check, data, code)...)
	write(t, "revoked", key+"=\n")
	out = compatibility(t, true, append(check, data, code, "-c", "revoked")...)
	expectIssues(t, out, "3 static issues")

	write(t, "job.dig", `+plain: {http_call>: 'http://flow.example:443/task'}
+port: {http_call>: 'https://10.1.2.3/task'}
+alias: {http_call>: 'https://child.flow.example/task'}
`)
	out = compatibility(t, true, append(check, code)...)
	expectIssues(t, out, "+job+plain: http_call> URL", "+job+port: http_call> URL", "+job+alias: http_call> URL")
	write(t, "job.dig", "+first: {sh>: touch wrong}\n")
	for _, bad := range []string{
		"http://flow.example", "http://10.1.2.3", "https://1.1.1.1", "https://localhost", "https://127.0.0.1",
		"https://[::1]", "https://[::ffff:10.1.2.3]", "https://[fd00::1%25en0]", "https://169.254.169.254",
		"https://*.example", "https://PRIVATE@flow.example", "https://flow.example/task", "",
	} {
		arg := code + "," + bad
		out := compatibility(t, true, append(check, arg)...)
		expectIssues(t, out, "invalid or unsupported "+key)
		invoke(t, key, "job", arg, "--no-save")
	}
	public := "-Xconfig.http_call.allowed_origins=https://FLOW.example:443"
	invoke(t, key+" must not overlap", "job", public, code, "--no-save")
	invoke(t, key+" must not overlap", "job", code, public, "--no-save")
	invoke(t, "invalid config.http_call.allowed_origins", "job", "-Xconfig.http_call.allowed_origins=https://10.1.2.3", "--no-save")
	expectMissing(t, "wrong")
}

func TestHTTPOriginRefusesPlaintextCredentials(t *testing.T) {
	for _, tc := range []struct{ key, option string }{
		{"http.authorization", ""}, {"http.user", ""}, {"test", "headers: [{X-Test: '${secret:test}'}]"},
		{"test", "headers: [{Authorization: Bearer}]"},
		{"test", "content: '${secret:test}'"}, {"test", "query: {x: '${secret:test}'}"}, {"test", "headers: [{Cookie: session=one}]"},
	} {
		t.Run(tc.key+tc.option, func(t *testing.T) {
			secretStore(t, map[string]string{tc.key: "PRIVATE"})
			write(t, "job.dig", "+send:\n  http>: http://api.invalid/data\n  retry: false\n  "+tc.option+"\n")
			invoke(t, "use HTTPS", "job", "-Xconfig.http.allowed_origins=http://api.invalid")
		})
	}
}

func TestHTTPRedirectChecksOriginNotSocket(t *testing.T) {
	t.Chdir(project(t))
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		host := "localhost"
		if strings.HasPrefix(r.Host, "localhost:") {
			host = "127.0.0.1"
		}
		http.Redirect(w, r, "http://"+host+":"+strings.Split(r.Host, ":")[1]+"/next", 307)
	}))
	defer sink.Close()
	origin := strings.Replace(sink.URL, "127.0.0.1", "localhost", 1)
	write(t, "job.dig", "+send: {http>: '${url}/start', retry: false}\n")
	for _, first := range []string{sink.URL, origin} {
		invoke(t, "cross-origin redirect", "job", "--no-save", "-p", "url="+first, "-Xconfig.http.allowed_origins="+origin)
	}
	if count.Load() != 2 {
		t.Fatal("a redirect crossed between a named and numeric origin on the same socket")
	}
}

func TestHTTPSecretOriginCannotWidenPolicy(t *testing.T) {
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
	}))
	defer sink.Close()
	secret := strings.Replace(sink.URL, "127.0.0.1", "localhost", 1)
	secretStore(t, map[string]string{"http.uri": secret + "/PRIVATE"})
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/allowed', retry: false}\n")
	out, err := captureLocal(t, "run", "job", "--no-save")
	if err == nil || !strings.Contains(err.Error(), "numeric loopback") || strings.Contains(out+err.Error(), "PRIVATE") || count.Load() != 0 {
		t.Fatalf("secret override was not refused safely: %q %v", out, err)
	}
	invoke(t, "", "job", "--no-save", "-Xconfig.http.allowed_origins="+secret)
	if count.Load() != 1 {
		t.Fatal("approved final URI did not reach receiver")
	}
}

// SetFallbackRoots is process-wide and may be called only once. Isolate the
// test CA, including on platforms where the OS normally verifies certificates.
func TestHTTPVerifiedTLS(t *testing.T) {
	if os.Getenv("DIGDAG_TEST_TLS_CHILD") == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestHTTPVerifiedTLS$")
		cmd.Env = append(os.Environ(), "DIGDAG_TEST_TLS_CHILD=1", "GODEBUG=x509usefallbackroots=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("TLS client: %v\n%s", err, out)
		}
		return
	}
	secretStore(t, map[string]string{"http.authorization": "Bearer PRIVATE"})
	var calls atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("cross-origin redirect reached another trusted port")
	}))
	defer other.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("downgrade or proxy received a request")
	}))
	defer plain.Close()
	t.Setenv("HTTPS_PROXY", plain.URL)
	sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/next" && r.Header.Get("Authorization") != "Bearer PRIVATE" {
			t.Error("missing credentials on initial request")
		}
		switch r.URL.Path {
		case "/begin":
			w.Header().Set("Set-Cookie", "flag=ok; Secure; Path=/")
			w.Header().Set("Location", "/next")
			w.WriteHeader(307)
		case "/next":
			body, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || string(body) != "demo" || r.Header.Get("Cookie") != "flag=ok" || r.Header.Get("Authorization") != "" {
				t.Error("HTTPS redirect lost body/secure cookie or forwarded authorization")
			}
			io.WriteString(w, "trusted")
		case "/call":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"+child":{"sh>":"echo called >> trace"}}`)
		case "/nested":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"+next":{"http_call>":"https://`+r.Host+`/call","retry":false}}`)
		case "/partial":
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "partial")
		case "/change":
			http.Redirect(w, r, other.URL, 307)
		case "/down":
			http.Redirect(w, r, plain.URL, 302)
		default:
			t.Error("unexpected path")
		}
	}))
	defer sink.Close()
	wrongName := strings.Replace(sink.URL, "127.0.0.1", "localhost", 1)
	read := "-Xconfig.http.allowed_origins=" + sink.URL + "," + other.URL + "," + wrongName
	code := "-Xconfig.http_call.allowed_origins=" + sink.URL + "," + other.URL
	proxyArgs := func(proxy *httptest.Server) []string {
		_, port, _ := net.SplitHostPort(proxy.Listener.Addr().String())
		return []string{"job", "--no-save", read, code, "-Xconfig.http.proxy.enabled=true", "-Xconfig.http.proxy.host=127.0.0.1", "-Xconfig.http.proxy.port=" + port}
	}
	const proxyTLS = "-Xconfig.http.proxy.tls=true"
	// Before installing the test root, a default GET must stop at the
	// untrusted proxy, without polling or trying the origin directly.
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/begin'}\n")
	invoke(t, "proxy TLS certificate verification failed", append(proxyArgs(other), proxyTLS)...)
	roots := x509.NewCertPool()
	roots.AddCert(sink.Certificate())
	x509.SetFallbackRoots(roots)
	write(t, "job.dig", `+send: {http>: '${url}/begin', method: POST, content: demo, store_content: true}
+record: {sh>: 'echo ${http.last_content} >> trace'}
+fetch: {http_call>: '${url}/call'}
`)
	invoke(t, "TLS certificate verification failed", "job", "-p", "url="+wrongName, read)
	invoke(t, "numeric loopback", "job", "-p", "url="+sink.URL, code)
	if calls.Load() != 0 {
		t.Fatal("sent without a grant or without verifying the TLS name")
	}
	invoke(t, "numeric loopback", "job", "-p", "url="+sink.URL, read)
	expectFile(t, "trace", "trusted\n")
	invoke(t, "", "job", "-p", "url="+sink.URL, read, code)
	invoke(t, "", "job", "-p", "url="+sink.URL, read, code)
	expectFile(t, "trace", "trusted\ncalled\n")
	if calls.Load() != 3 {
		t.Fatal("unexpected TLS requests while reusing saved work")
	}
	for _, op := range []string{"http", "http_call"} {
		for _, path := range []string{"/change", "/down"} {
			write(t, "job.dig", "+send: {"+op+">: '"+sink.URL+path+"', retry: false}\n")
			invoke(t, "cross-origin redirect", "job", "--no-save", read, code)
		}
	}
	if calls.Load() != 7 {
		t.Fatal("wrong number of redirect requests")
	}

	// Forward only to this fixture, regardless of what the client requests.
	// A CONNECT to localhost must name the pinned IP but verify localhost.
	address := sink.Listener.Addr().String()
	var tunnels atomic.Int32
	tunnel := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.RequestURI != address || r.Host != address || len(r.Header) != 0 {
			t.Error("CONNECT must contain only the pinned authority and Host")
			w.WriteHeader(403)
			return
		}
		tunnels.Add(1)
		upstream, err := net.Dial("tcp", address)
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go io.Copy(upstream, client)
		io.Copy(client, upstream)
	})
	proxy := httptest.NewServer(tunnel)
	defer proxy.Close()
	args := proxyArgs(proxy)
	write(t, "job.dig", "+fetch: {http_call>: '"+sink.URL+"/call'}\n")
	invoke(t, "http_call> is not supported", args...)
	invoke(t, "http_call> is not supported", append(args, "-p", "config.http_call.proxy.enabled=true")...)
	write(t, "job.dig", "+plain: {http>: '"+plain.URL+"'}\n")
	invoke(t, "requires HTTPS", args...)
	write(t, "job.dig", "+secret: {http>: '"+wrongName+"/begin', retry: false}\n")
	invoke(t, "TLS certificate verification failed", args...)
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/change', retry: false}\n")
	invoke(t, "cross-origin redirect", args...)
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/begin', method: POST, content: demo, store_content: true, proxy: {enabled: false}}\n+record: {sh>: 'echo ${http.last_status}-${http.last_content} > proxied'}\n")
	invoke(t, "", append(args, "-p", "config.http.proxy.enabled=false")...)
	expectFile(t, "proxied", "200-trusted\n")
	if tunnels.Load() != 4 || calls.Load() != 10 {
		t.Fatalf("unexpected proxy or direct requests: %d tunnels, %d total requests", tunnels.Load(), calls.Load())
	}

	shared := append(args, "-Xconfig.http_call.proxy.enabled=true")
	write(t, "job.dig", "+fetch: {http_call>: '${url}', retry: false}\n")
	fetch := func(url, want string, overrides ...string) {
		t.Helper()
		invoke(t, want, append(append(shared, "-p", "url="+url), overrides...)...)
	}
	fetch(plain.URL, "requires HTTPS")
	fetch(sink.URL+"/call", "explicitly allowed HTTPS origin", "-Xconfig.http_call.allowed_origins=")
	fetch(wrongName+"/call", "TLS certificate verification failed", "-Xconfig.http_call.allowed_origins="+wrongName)
	fetch(sink.URL+"/change", "cross-origin redirect")
	fetch(sink.URL+"/nested", "")
	expectFile(t, "trace", "trusted\ncalled\ncalled\n")
	proxy.Close()
	fetch(sink.URL+"/call", "proxy connection failed")
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/begin', retry: false}\n")
	invoke(t, "proxy connection failed", args...)
	if tunnels.Load() != 8 || calls.Load() != 13 {
		t.Fatalf("unexpected call proxy or direct requests: %d tunnels, %d total requests", tunnels.Load(), calls.Load())
	}

	// TLS to the proxy does not grant executable downloads, authorize
	// fallback to plaintext CONNECT, or replace verification inside the tunnel.
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/begin', retry: false, timeout: 1}\n")
	invoke(t, "proxy TLS handshake failed", append(proxyArgs(plain), proxyTLS)...)
	secureProxy := httptest.NewTLSServer(tunnel)
	defer secureProxy.Close()
	secure := append(proxyArgs(secureProxy), proxyTLS)
	write(t, "job.dig", "+fetch: {http_call>: '"+sink.URL+"/nested', retry: false}\n")
	invoke(t, "http_call> is not supported", secure...)
	invoke(t, "", append(secure, "-Xconfig.http_call.proxy.enabled=true")...)
	expectFile(t, "trace", "trusted\ncalled\ncalled\ncalled\n")
	write(t, "job.dig", "+send: {http>: '"+wrongName+"/begin', retry: false}\n")
	invoke(t, "http> TLS certificate verification failed", secure...)
	if tunnels.Load() != 11 || calls.Load() != 15 {
		t.Fatal("wrong origin identity or unauthorized fetch reached the receiver")
	}
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/begin', method: POST, content: demo, store_content: true}\n+record: {sh>: 'echo ${http.last_content} > secure'}\n")
	invoke(t, "", append(secure, "-p", "config.http.proxy.tls=false")...)
	expectFile(t, "secure", "trusted\n")
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/partial', method: POST, retry: true, _retry: 1}\n")
	invoke(t, "outcome unknown", secure...)
	if tunnels.Load() != 14 || calls.Load() != 18 {
		t.Fatal("TLS redirect bypassed the proxy or an ambiguous POST was repeated")
	}

	t.Setenv("https_proxy", secureProxy.URL)
	t.Setenv("NO_PROXY", "*")
	env := []string{"job", "--no-save", read, code, "-Xconfig.http.proxy.from_env=true"}
	write(t, "job.dig", "+fetch: {http_call>: '"+sink.URL+"/nested', retry: false}\n")
	invoke(t, "http_call> is not supported", env...)
	invoke(t, "", append(env, "-Xconfig.http_call.proxy.enabled=true")...)
	expectFile(t, "trace", "trusted\ncalled\ncalled\ncalled\ncalled\n")
	secureProxy.Close()
	write(t, "job.dig", "+send: {http>: '"+sink.URL+"/begin', retry: false}\n")
	invoke(t, "proxy connection failed", env...)
	if tunnels.Load() != 16 || calls.Load() != 20 {
		t.Fatal("environment proxy bypassed or a failed connection fell back to direct")
	}

	t.Run("task-selected", func(t *testing.T) {
		// Count the two proxies independently, including when siblings run together.
		var encrypted, clear atomic.Int32
		listener := func(counter *atomic.Int32) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				counter.Add(1)
				tunnel(w, r)
			}
		}
		a := httptest.NewTLSServer(listener(&encrypted))
		defer a.Close()
		b := httptest.NewServer(listener(&clear))
		defer b.Close()
		_, tlsPort, _ := net.SplitHostPort(a.Listener.Addr().String())
		_, plainPort, _ := net.SplitHostPort(b.Listener.Addr().String())
		const key = "config.http.allowed_proxies="
		list := key + a.URL + "," + b.URL
		selectTLS := "{enabled: true, host: 127.0.0.1, port: " + tlsPort + ", tls: true}"
		start := calls.Load()
		write(t, "job.dig", `_parallel: true
_export:
  selected: `+plainPort+`
  http: {proxy: `+selectTLS+`}
+post: {http>: '`+sink.URL+`/begin', method: POST, content: demo, retry: false}
+other: {http>: '`+sink.URL+`/call', proxy: {port: '${selected}', tls: false}, retry: false}
+direct: {http>: '`+sink.URL+`/call', proxy: {enabled: false}, retry: false}
`)
		invoke(t, "", "job", "--no-save", read, "-X"+list)
		if encrypted.Load() != 2 || clear.Load() != 1 || calls.Load()-start != 4 {
			t.Fatalf("sibling or redirect changed route: TLS=%d plain=%d origin=%d", encrypted.Load(), clear.Load(), calls.Load()-start)
		}

		// A list authorizes neither executable downloads nor a change to
		// the direct route of an independently authorized nested call.
		write(t, "job.dig", "+fetch: {http_call>: '"+sink.URL+"/nested', retry: false}\n")
		invoke(t, "numeric loopback", "job", "--no-save", read, "-X"+list)
		invoke(t, "", "job", "--no-save", code, "-X"+list)
		expectFile(t, "trace", "trusted\ncalled\ncalled\ncalled\ncalled\ncalled\n")
		if encrypted.Load() != 2 || clear.Load() != 1 || calls.Load()-start != 6 {
			t.Fatal("task proxy grants changed executable download routing")
		}

		write(t, "job.dig", "+send: {http>: '"+sink.URL+"/call', retry: false, proxy: "+selectTLS+"}\n")
		invoke(t, "unsupported proxy.enabled", "job", "--no-save", read, "-p", list, "-Xconfig.http.allow_user_proxy=true")
		invoke(t, "unsupported proxy.enabled", args...)
		invoke(t, "unsupported proxy.enabled", env...)
		invoke(t, "must match", "job", "--no-save", read, "-X"+key+"http://127.0.0.1:"+tlsPort)
		invoke(t, "explicitly allowed HTTPS origin", "job", "--no-save", "-X"+list, code)
		write(t, "job.dig", "+fetch: {http_call>: '"+sink.URL+"/call', retry: false, proxy: "+selectTLS+"}\n")
		invoke(t, "unsupported proxy.enabled", "job", "--no-save", code, "-X"+list)
		write(t, "job.dig", "+send: {http>: '"+plain.URL+"', retry: false, proxy: "+selectTLS+"}\n")
		invoke(t, "requires HTTPS", "job", "--no-save", "-X"+list)
		a.Close()
		write(t, "job.dig", "+send: {http>: '"+sink.URL+"/call', retry: false, proxy: "+selectTLS+"}\n")
		invoke(t, "proxy connection failed", "job", "--no-save", read, "-X"+list)
		if encrypted.Load() != 2 || clear.Load() != 1 || calls.Load()-start != 6 {
			t.Fatal("a denied or unreachable selection used another route")
		}
	})
}
