package main

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBasicAuthConfiguration(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+a: {echo>: ok}\n")
	const prefix = "server.authenticator.basic."
	const valid = prefix + "username=fixture\n" + prefix + "password=PRIVATE\n"
	for _, text := range []string{
		"server.authenticator.type=basic", "server.authenticator.type=PRIVATE", prefix + "username=PRIVATE", prefix + "password=PRIVATE",
		valid + prefix + "password=", valid + prefix + "username=", valid + prefix + "username=bad:name", valid + prefix + "password=PRIVATE\\n",
		valid + "basicauth.username=old", valid + prefix + "admin=true", valid + prefix + "admin=PRIVATE", "server.http.headers.aUthOrization=PRIVATE",
	} {
		write(t, "bad", text)
		for _, mode := range []string{"server", "sched"} {
			_, stderr, err := streams(t, "", mode, "-c", "bad", "-o", "store", "--port", "0", "--bind", "0.0.0.0")
			if err == nil || strings.Contains(err.Error(), "loopback") || strings.Contains(stderr+err.Error(), "PRIVATE") {
				t.Fatalf("%s: invalid authentication not rejected before bind or exposed a credential", mode)
			}
		}
		expectIssues(t, compatibility(t, true, "check", "--compat", "-c", "bad"), "ISSUE server:")
	}
	expectMissing(t, "store")
	write(t, "good", "server.authenticator.type=basic\n"+valid+prefix+"admin=false\n")
	expectIssues(t, compatibility(t, false, "check", "--compat", "-c", "good"), "0 static issues")
	for _, args := range [][]string{{"server", "-m", "-H", "Authorization=PRIVATE"}, {"sched", "-H", "Proxy-Authorization=PRIVATE"}, {"server", "-m", "--basic-auth", "a:PRIVATE"}} {
		_, _, err := streams(t, "", append(args, "--bind", "0.0.0.0")...)
		if err == nil || strings.Contains(err.Error(), "PRIVATE") || strings.Contains(err.Error(), "loopback") {
			t.Fatal("accepted a client credential as a server option")
		}
	}
}

func TestClientHeaderOrigins(t *testing.T) {
	t.Chdir(project(t))
	const pair = "fixture:PRIVATE:tail"
	token := "Basic " + base64.StdEncoding.EncodeToString([]byte(pair))
	var calls atomic.Int32
	trusted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if auth := r.Header.Values("Authorization"); len(auth) != 1 || auth[0] != token {
			t.Error("wrong credential or duplicate header")
		}
		switch r.URL.Path {
		case "/api/version/check":
			fmt.Fprint(w, `{"serverVersion":"4.5.6","apiCompatible":true,"upgradeRecommended":false}`)
		case "/api/projects":
			fmt.Fprint(w, `{"projects":[]}`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer trusted.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("an endpoint override retargeted a stored credential")
	}))
	defer other.Close()
	const endpoint = "client.http.endpoint="
	const auth = "client.http.headers.Authorization="
	cfg := endpoint + trusted.URL + "\n" + auth + token + "\n"
	write(t, "client", cfg)
	write(t, "other", endpoint+other.URL)
	write(t, "only", auth+token)
	write(t, "dupe", cfg+"client.http.headers.authorization=PRIVATE")
	write(t, "cookie", endpoint+trusted.URL+"\nclient.http.headers.Cookie=PRIVATE")
	write(t, "overridden", endpoint+other.URL+"\nclient.http.headers.AUTHORIZATION=PRIVATE")
	t.Setenv("DIGDAG_CONFIG", cfg)
	for _, args := range [][]string{
		{"version", "-e", other.URL}, {"secrets", "--project", "demo", "-e", other.URL, "--set", "key=@missing"},
		{"projects", "-c", "other", "--disable-version-check"}, {"projects", "-X" + endpoint + other.URL},
		{"projects", "-c", "only"}, {"projects", "-c", "dupe"}, {"projects", "-c", "cookie", "-e", other.URL, "--basic-auth", pair},
		{"projects", "-H", "authorization=PRIVATE", "--basic-auth", pair}, {"projects", "--basic-auth", "PRIVATE"},
		{"secret", "--project", "demo", "--basic-auth=" + pair}, {"projects", "--basic-auth", pair, "--basic-auth", pair},
		{"projects", "-H", "Host=PRIVATE"}, {"projects", "-H", "Idempotency-Key=PRIVATE"}, {"projects", "-H", "X=PRIVATE\r\nX:foo"},
		{"projects", "-X" + endpoint}, {"projects", "-X" + auth + token}, {"projects", "-e", "https://PRIVATE@localhost"},
	} {
		out, stderr, err := streams(t, "", args...)
		if err == nil || calls.Load() != 0 {
			t.Fatal("ambiguous or invalid headers not rejected before preflight")
		}
		text := out + stderr + err.Error()
		if strings.Contains(text, "PRIVATE") || strings.Contains(text, token[6:]) || strings.Contains(text, "missing") {
			t.Fatal("credential revealed or project secret read before authentication")
		}
	}
	for _, args := range [][]string{
		{"projects", "-e", trusted.URL + "/"}, {"projects", "-c", "client", "-X" + auth + "PRIVATE"},
		{"projects", "-c", "overridden", "-e", trusted.URL, "--basic-auth", pair}, {"projects", "-c", "only", "-H", "aUthorization=" + token},
		{"projects", "-X" + endpoint + trusted.URL, "-X" + auth + token},
	} {
		before := calls.Load()
		out, _, err := streams(t, "", args...)
		if err != nil || calls.Load() != before+2 || out != "{\"projects\":[]}\n" {
			t.Fatalf("expected authenticated preflight and project list: %v", err)
		}
	}
}

func TestLoopbackHeaderTransportError(t *testing.T) {
	t.Chdir(project(t))
	const key = "PRIVATE"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		value := r.Header.Get("X-Api-Key")
		if value != key {
			t.Error("missing custom credential")
		}
		// net/http parses Location before consulting CheckRedirect.
		w.Header().Set("Location", "/%zz/"+value)
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	for _, args := range [][]string{{"projects"}, {"kill", "1", "--disable-version-check"}} {
		before := calls.Load()
		out, stderr, err := streams(t, "", append(args, "-e", srv.URL, "-H", "X-Api-Key="+key)...)
		if calls.Load() != before+1 || err == nil || !strings.Contains(err.Error(), "API connection failed") {
			t.Fatalf("%s: expected a single failed request", args[0])
		}
		if strings.Contains(out+stderr+err.Error(), key) {
			t.Fatal("transport error revealed the custom credential")
		}
		if strings.Contains(err.Error(), "outcome unknown") != (args[0] == "kill") {
			t.Fatalf("%s: incorrect submission warning", args[0])
		}
	}
}

func TestSchedulerBasicAuthRestart(t *testing.T) {
	bin := buildDigdag(t)
	dir := project(t)
	t.Chdir(dir)
	src, history := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "job.dig"), "+say: {echo>: ready}\n")
	write(t, "auth", "basicauth.username=fixture\nbasicauth.password=PRIVATE\n")
	for i, password := range []string{"PRIVATE", "changed"} {
		if i > 0 {
			write(t, "auth", "server.authenticator.basic.username=fixture\nserver.authenticator.basic.password="+password+"\n")
		}
		info := filepath.Join(t.TempDir(), "runtime")
		_, stop := runUntilListening(t, bin, filepath.Join(dir, "home"), "sched", "--project", src,
			"--port", "0", "-o", history, "-c", "auth", "-Xserver.authenticator.type=basic", "-Xserver.runtime-info.path="+info)
		endpoint := "http://127.0.0.1:" + waitRuntimePort(t, info)
		args := []string{"projects", "-e", endpoint, "--disable-version-check"}
		for _, denied := range [][]string{nil, {"--basic-auth", "fixture:wrong"}} {
			if _, _, err := streams(t, "", append(args, denied...)...); err == nil || !strings.Contains(err.Error(), "401") {
				t.Fatal("anonymous or invalid scheduler access")
			}
		}
		if i > 0 {
			if _, _, err := streams(t, "", append(args, "--basic-auth", "fixture:PRIVATE")...); err == nil || !strings.Contains(err.Error(), "401") {
				t.Fatal("old credential accepted after restart")
			}
		}
		out, _, err := streams(t, "", "revisions", "default", "-e", endpoint, "--basic-auth", "fixture:"+password)
		if err != nil || strings.Count(out, `"revision":`) != 1 {
			t.Fatalf("expected one scheduler revision across credential rotation: %v", err)
		}
		stop()
	}
	for _, data := range tree(t, history) {
		if strings.Contains(data, "PRIVATE") || strings.Contains(data, base64.StdEncoding.EncodeToString([]byte("fixture:PRIVATE"))) {
			t.Fatal("authentication credential in durable history")
		}
	}
}

func TestPrivateConfigNotArchived(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	cfg := filepath.Join(dir, "private")
	write(t, cfg, "client.http.headers.Authorization=Basic PRIVATE\n")
	for _, name := range []string{"direct", "hard", "outgoing", "gcs", "inline", "s3"} {
		d := t.TempDir()
		write(t, filepath.Join(d, "job.dig"), "+a: {echo>: ok}\n")
		path := filepath.Join(d, "settings")
		file := cfg
		switch name {
		case "gcs":
			write(t, path, "PRIVATE")
			file = filepath.Join(dir, "server")
			write(t, file, "log-server.gcs.credentials.json.path="+path+"\n")
		case "inline":
			write(t, path, "archive.gcs.credentials.json.content=PRIVATE\n")
			file = path
		case "s3":
			write(t, path, "archive.s3.credentials.secret-access-key=PRIVATE\n")
			file = path
		case "direct":
			write(t, path, "server.authenticator.basic.password=PRIVATE\n")
			file = path
		case "hard":
			if err := os.Link(cfg, path); err != nil {
				t.Fatal(err)
			}
		case "outgoing":
			if err := os.Symlink(cfg, path); err != nil {
				t.Fatal(err)
			}
		}
		_, _, err := streams(t, "", "archive", "-c", file, "--project", d, "--copy-outgoing-symlinks", "-o", "out")
		if err == nil || !strings.Contains(err.Error(), "credential file") {
			t.Fatalf("%s: failed to protect active config: %v", name, err)
		}
		expectMissing(t, "out")
	}
}
