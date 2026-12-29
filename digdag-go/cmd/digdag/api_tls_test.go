package main

import (
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAPIProxyTLS(t *testing.T) {
	// Never add the temporary CA to the parent process or the machine.
	if os.Getenv("DIGDAG_TEST_API_TLS_CHILD") == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestAPIProxyTLS$")
		cmd.Env = append(os.Environ(), "DIGDAG_TEST_API_TLS_CHILD=1", "GODEBUG=x509usefallbackroots=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("API proxy: %v\n%s", err, out)
		}
		return
	}
	bin := buildDigdag(t)
	dir := project(t)
	t.Chdir(dir)
	info := filepath.Join(dir, "runtime")
	const pair = "fixture:PRIVATE:api"
	token := "Basic " + base64.StdEncoding.EncodeToString([]byte(pair))
	write(t, "server", "server.authenticator.basic.username=fixture\nserver.authenticator.basic.password=PRIVATE:api\ndigdag.secret-encryption-key=AAAAAAAAAAAAAAAAAAAAAA==\n")
	logged, stop := runUntilListening(t, bin, filepath.Join(dir, "home"), "server", "--memory", "--port", "0", "-O", t.TempDir(), "-c", "server", "-Xserver.authenticator.type=basic", "-Xserver.runtime-info.path="+info)
	defer stop()
	if !strings.Contains(logged, "Basic authentication") || strings.Contains(logged, "PRIVATE") {
		t.Fatal("incorrect listener announcement")
	}
	upstream, err := url.Parse("http://127.0.0.1:" + waitRuntimePort(t, info))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) { pr.SetURL(upstream) }, Transport: &http.Transport{}}
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed redirect or used ambient proxy") }))
	defer trap.Close()
	t.Setenv("HTTPS_PROXY", trap.URL)
	var requests, uploads, downloads, logReads atomic.Int32
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.TLS == nil || r.URL.Path != "/api/version" && len(r.Header.Values("Authorization")) != 1 {
			t.Error("missing TLS or ambiguous authorization")
		}
		if r.URL.Path == "/api/projects" && r.Method == "PUT" {
			uploads.Add(1)
		}
		switch r.Header.Get("X-Case") {
		case "redirect":
			http.Redirect(w, r, trap.URL+"/PRIVATE", 307)
			return
		case "echo":
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"status":401,"message":%q}`, r.Header.Get("Authorization"))
			return
		case "bad-location":
			w.Header().Set("Location", "https://%PRIVATE")
			w.WriteHeader(302)
			return
		}
		if r.URL.Query().Get("direct_download") == "false" {
			if strings.HasSuffix(r.URL.Path, "/archive") {
				downloads.Add(1)
			} else if strings.HasSuffix(r.URL.Path, "/files") {
				logReads.Add(1)
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	invokeAPI := func(want string, args ...string) string {
		t.Helper()
		out, stderr, err := streams(t, "", args...)
		text := out + stderr + fmt.Sprint(err)
		if strings.Contains(text, "PRIVATE") || strings.Contains(text, token[6:]) || strings.Contains(text, "absent") {
			t.Fatal("credential, redirect or delayed secret file leaked")
		}
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%s: %v, want %q", args[0], err, want)
		}
		return out
	}
	invokeAPI("TLS", "projects", "-e", front.URL, "--basic-auth", pair)
	roots := x509.NewCertPool()
	roots.AddCert(front.Certificate())
	x509.SetFallbackRoots(roots)
	invokeAPI("TLS", "projects", "-e", strings.Replace(front.URL, "127.0.0.1", "localhost", 1), "--basic-auth", pair)
	invokeAPI("Authorization", "projects", "-e", front.URL, "--disable-version-check")
	if requests.Load() != 0 {
		t.Fatal("sent request without trust, name match or authorization")
	}
	if out := invokeAPI("", "version", "-e", front.URL); !strings.Contains(out, "Server version:") {
		t.Fatal("missing public server version")
	}
	invokeAPI("401", "projects", "-e", upstream.String())
	invokeAPI("401", "secrets", "--project", "demo", "-e", front.URL, "--basic-auth", "wrong:PRIVATE", "--set", "key=@absent", "--disable-version-check")
	write(t, "client", "client.http.endpoint="+front.URL+"\nclient.http.headers.Authorization="+token+"\n")
	invokeAPI("401", "projects", "-c", "client", "-H", "X-Case=echo")
	invokeAPI("connection failed", "projects", "-c", "client", "-H", "X-Case=bad-location")
	src := t.TempDir()
	// --resume requires a failed attempt with completed work to reuse.
	const flow = "+say: {sh>: echo proxy-marker}\n+stop: {fail>: expected}\n"
	write(t, filepath.Join(src, "job.dig"), flow)
	invokeAPI("307", "push", "demo", "--project", src, "-c", "client", "-H", "X-Case=redirect", "--disable-version-check")
	if list := invokeAPI("", "projects", "-c", "client"); list != "{\"projects\":[]}\n" || uploads.Load() != 1 {
		t.Fatal("redirected upload was applied or repeated")
	}
	invokeAPI("", "push", "demo", "--project", src, "-r", "one", "-c", "client")
	invokeAPI("", "download", "demo", "-o", "copy", "-c", "client")
	expectFile(t, "copy/job.dig", flow)
	invokeAPI("", "start", "demo", "job", "--session", "2016-01-01", "-c", "client")
	if out := invokeAPI("", "log", "1", "--follow", "-c", "client"); !strings.Contains(out, "proxy-marker") {
		t.Fatal("missing authenticated log file")
	}
	invokeAPI("session_id=1, attempt_id=1", "start", "demo", "job", "--session", "2016-01-01", "-c", "client")
	before := invokeAPI("", "attempts", "--include-retried", "-c", "client")
	plan := invokeAPI("", "retry", "1", "--keep-revision", "--resume", "--dry-run", "-c", "client")
	if !strings.Contains(plan, `"fullName":"+job+say"`) || strings.Contains(plan, `"fullName":"+job+stop"`) {
		t.Fatal("retry preview did not select just the successful task")
	}
	if after := invokeAPI("", "attempts", "--include-retried", "-c", "client"); before != after {
		t.Fatal("retry preview changed attempt history")
	}
	if downloads.Load() != 1 || logReads.Load() == 0 || uploads.Load() != 2 {
		t.Fatal("expected one successful publication and API-only archive and log requests")
	}
	invokeAPI("", "secret", "--project", "demo", "--set", "key=PRIVATE", "--basic-auth", pair, "-e", front.URL)
	if invokeAPI("", "secrets", "--project", "demo", "-c", "client") != "key\n" {
		t.Fatal("secret key missing")
	}
	invokeAPI("", "secrets", "--project", "demo", "--delete", "key", "-c", "client")
}
