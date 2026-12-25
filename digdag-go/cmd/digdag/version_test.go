package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestVersionCommand(t *testing.T) {
	t.Chdir(project(t))
	const client = "Client version: " + config.Version + "\n"
	const failure = client + "An error happened during getting Server version.\n"
	for _, args := range [][]string{{"--version"}, {"invalid", "--version"}, {"-c", "absent", "delete", "demo", "--force", "--version"}} {
		if out, stderr, err := streams(t, "", args...); err != nil || out != config.Version+"\n" || stderr != "" {
			t.Fatalf("%v: %q %q %v", args, out, stderr, err)
		}
	}
	if out, _, err := streams(t, "", "version", "-c", "absent"); err == nil || out != failure || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("missing config: %q %v", out, err)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.RequestURI != "/api/version" {
			t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
			http.Error(w, "unexpected", 400)
			return
		}
		switch r.Header.Get("X-Probe") {
		case "file":
			fmt.Fprint(w, `{"version":"4.5.6"}`)
		case "cli":
			fmt.Fprint(w, `{}`)
		default:
			http.Error(w, "unavailable", 503)
		}
	}))
	defer s.Close()
	write(t, "client", "client.http.endpoint="+s.URL+"\nclient.http.headers.X-Probe=file\n")
	out, stderr, err := streams(t, "", "--config", "client", "version", "-Xclient.http.headers.X-Probe=x")
	if err != nil || out != client+"Server version: 4.5.6\n" || stderr != "" {
		t.Fatalf("global config: %q %q %v", out, stderr, err)
	}
	out, _, err = streams(t, "", "-c", "absent", "version", "extra", "-c", "client", "-H", "X-Probe=cli", "--disable-version-check")
	if err != nil || out != client+"Server version: \n" {
		t.Fatalf("command config: %q %v", out, err)
	}
	out, _, err = streams(t, "", "version", "-e", s.URL)
	if err == nil || !strings.Contains(err.Error(), "503") || out != failure {
		t.Fatalf("HTTP error: %q %v", out, err)
	}
}

func TestVersionPreflight(t *testing.T) {
	t.Chdir(project(t))
	const mode = "io.digdag.cli.versionCheckMode="
	const check = "GET /api/version/check?client=" + config.Version
	const list = "GET /api/projects"
	const lookup = "GET /api/projects?name=p"
	const ok = `{"serverVersion":"4.5.6","apiCompatible":true,"upgradeRecommended":false}`
	const soft = `{"serverVersion":"4.5.6","apiCompatible":true,"upgradeRecommended":true}`
	const hard = `{"serverVersion":"4.5.6","apiCompatible":false,"upgradeRecommended":true}`
	const abort = "not API compatible to the server (client: " + config.Version + ", server: 4.5.6)"
	const obsolete = "obsoleted. It is recommended to upgrade"
	const projects = "{\"projects\":[]}\n"
	t.Setenv("DIGDAG_CONFIG", mode+"interactive")
	write(t, "mode", mode+"interactive\nclient.http.headers.X-Probe=file\n")
	for _, tc := range []struct {
		args, reply, calls, stdout, failure string
		warn                                bool
	}{
		{"projects", soft, check + "," + list, projects, "", true},
		{"project -c mode -X" + mode + "batch", soft, check + "," + list, projects, "", true},
		{"projects -c mode", soft, check + "," + list, projects, "", true},
		{"projects -X" + mode + "interactive", soft, check, "", obsolete, false},
		{"projects -X" + mode + "other", soft, check, "", "must be batch or interactive", false},
		{"projects -X" + mode + "other", ok, check + "," + list, projects, "", false},
		{"kill 1 -X" + mode + "other", hard, check, "", abort, false},
		{"start p job --session 2016-01-01", hard, check, "", abort, false},
		{"delete p --force", hard, check, "", abort, false},
		{"secret --project p --set key", hard, check, "", abort, false},
		{"secrets --project p --set key=@absent", ok, check + "," + lookup, "", "project not found", false},
		{"secrets --project p --delete bad..key --disable-version-check", hard, lookup, "", "project not found", false},
		{"projects --disable-version-check", hard, list, projects, "", false},
		{"projects --disable-version-check --disable-version-check", hard, "", "", "once", false},
		{"projects", `{"apiCompatible":true,"serverVersion":"4"}`, check, "", "invalid server version", false},
		{"projects", `{"apiCompatible":true,"upgradeRecommended":false}`, check, "", "invalid server version", false},
		{"projects", `{"serverVersion":"4","upgradeRecommended":false}`, check, "", "invalid server version", false},
		{"projects", `{"serverVersion":"4","apiCompatible":true,"upgradeRecommended":null}`, check, "", "invalid server version", false},
		{"projects", `{"serverVersion":"4","apiCompatible":"true","upgradeRecommended":false}`, check, "", "cannot unmarshal", false},
		{"projects", "", check, "", "HTTP 500", false},
	} {
		t.Run(tc.args, func(t *testing.T) {
			var calls []string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.RequestURI)
				if r.Header.Get("X-Probe") != "cli" {
					t.Error("missing client header on " + r.RequestURI)
				}
				if r.URL.Path == "/api/version/check" {
					if tc.reply == "" {
						w.WriteHeader(500)
					}
					fmt.Fprint(w, tc.reply)
					return
				}
				fmt.Fprint(w, projects)
			}))
			args := append(strings.Fields(tc.args), "-e", s.URL, "-H", "X-Probe=cli")
			out, stderr, err := streams(t, "", args...)
			s.Close()
			if got := strings.Join(calls, ","); got != tc.calls {
				t.Errorf("requests: %q, want %q", got, tc.calls)
			}
			if out != tc.stdout || (err != nil) != (tc.failure != "") || err != nil && !strings.Contains(err.Error(), tc.failure) {
				t.Errorf("stdout=%q err=%v, want %q and %q", out, err, tc.stdout, tc.failure)
			}
			if tc.warn {
				if !strings.Contains(stderr, "WARN: This client version is obsoleted") {
					t.Errorf("expected upgrade warning, got %q", stderr)
				}
			} else if stderr != "" {
				t.Errorf("unexpected stderr: %q", stderr)
			}
		})
	}
}
