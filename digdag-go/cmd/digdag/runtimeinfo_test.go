package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestServerWritesRuntimeInfoForPortZero(t *testing.T) {
	bin := buildDigdag(t)
	dir := t.TempDir()
	info := filepath.Join(dir, "runtime-info")
	logged, stop := runUntilListening(t, bin, filepath.Join(dir, "home"), "server", "--memory", "--port", "0", "-Xserver.runtime-info.path="+info)
	defer stop()

	port := waitRuntimePort(t, info)
	resp, err := http.Get("http://127.0.0.1:" + port + "/api/version")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"version"`) {
		t.Fatalf("version %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(logged, "listening on http://127.0.0.1:"+port) {
		t.Fatalf("listen log %q, port %s", logged, port)
	}
}

func TestServerRuntimeInfoLeavesHistoryUntouched(t *testing.T) {
	bin := buildDigdag(t)
	dir := t.TempDir()
	db := filepath.Join(dir, "db")
	home := filepath.Join(dir, "home")

	_, stop := runUntilListening(t, bin, home, "server", "-o", db, "--port", "0")
	stop()
	journal := filepath.Join(db, "digdag-go-v1.log")
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		filepath.Join(db, "info"),
		journal,
	} {
		logged, stop := runUntilListening(t, bin, home, "server", "-o", db, "--port", "0", "-Xserver.runtime-info.path="+path)
		if !strings.Contains(logged, "Failed to write server runtime info") {
			t.Fatalf("runtime info write into history was silent for %s: %q", path, logged)
		}
		stop()
		if path != journal {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("wrote %s into history: %v", path, err)
			}
		}
		got, err := os.ReadFile(journal)
		if err != nil || string(got) != string(before) {
			t.Fatalf("history journal changed after runtime info %s: %q %v", path, got, err)
		}
	}

	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(db, alias); err != nil {
		t.Fatal(err)
	}
	aliased := filepath.Join(alias, "info")
	logged, stop := runUntilListening(t, bin, home, "server", "-o", db, "--port", "0", "-Xserver.runtime-info.path="+aliased)
	if !strings.Contains(logged, "Failed to write server runtime info") {
		t.Fatalf("aliased history write was silent: %q", logged)
	}
	stop()
	if _, err := os.Stat(filepath.Join(db, "info")); !os.IsNotExist(err) {
		t.Fatalf("wrote history through a parent alias: %v", err)
	}

	_, stop = runUntilListening(t, bin, home, "server", "-o", db, "--port", "0")
	stop()
}

func TestServerRuntimeInfoFollowsParentDotDot(t *testing.T) {
	bin := buildDigdag(t)
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	other := filepath.Join(data, "other")
	db := filepath.Join(data, "db")
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(filepath.Join("data", "other"), alias); err != nil {
		t.Fatal(err)
	}

	_, stop := runUntilListening(t, bin, home, "server", "-o", db, "--port", "0")
	stop()
	journal := filepath.Join(db, "digdag-go-v1.log")
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}

	// Keep `..` in the argument. filepath.Join would collapse it first.
	inside := alias + "/../db/info"
	logged, stop := runUntilListening(t, bin, home, "server", "-o", db, "--port", "0", "-Xserver.runtime-info.path="+inside)
	if !strings.Contains(logged, "Failed to write server runtime info") {
		t.Fatalf("parent .. history write was silent: %q", logged)
	}
	stop()
	if _, err := os.Stat(filepath.Join(db, "info")); !os.IsNotExist(err) {
		t.Fatalf("wrote history through alias/../db: %v", err)
	}
	got, err := os.ReadFile(journal)
	if err != nil || string(got) != string(before) {
		t.Fatalf("history journal changed after parent .. runtime info: %q %v", got, err)
	}

	outside := alias + "/../runtime-info"
	_, stop = runUntilListening(t, bin, home, "server", "-o", db, "--port", "0", "-Xserver.runtime-info.path="+outside)
	stop()
	physical := filepath.Join(data, "runtime-info")
	if _, err := os.Stat(physical); err != nil {
		t.Fatalf("runtime info missing at resolved parent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "runtime-info")); !os.IsNotExist(err) {
		t.Fatalf("wrote runtime info at the cleaned path: %v", err)
	}

	_, stop = runUntilListening(t, bin, home, "server", "-o", db, "--port", "0")
	stop()
}

func TestServerRuntimeInfoSkipsLogsAndProject(t *testing.T) {
	bin := buildDigdag(t)
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	logs := filepath.Join(dir, "logs")
	access := filepath.Join(dir, "access")
	project := filepath.Join(dir, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, path, db string
		args           []string
	}{
		{"task logs", filepath.Join(logs, "info"), filepath.Join(dir, "db-logs"), []string{"server", "-O", logs, "--port", "0"}},
		{"access logs", filepath.Join(access, "info"), filepath.Join(dir, "db-access"), []string{"server", "-A", access, "--port", "0"}},
		{"scheduler project", filepath.Join(project, "info"), filepath.Join(dir, "db-project"), []string{"scheduler", "--project", project, "--disable-scheduler", "--port", "0"}},
	} {
		args := append(append([]string{}, tc.args...), "-o", tc.db)
		logged, stop := runUntilListening(t, bin, home, append(args, "-Xserver.runtime-info.path="+tc.path)...)
		if !strings.Contains(logged, "Failed to write server runtime info") {
			t.Fatalf("%s runtime info write was silent: %q", tc.name, logged)
		}
		stop()
		if _, err := os.Stat(tc.path); !os.IsNotExist(err) {
			t.Fatalf("wrote runtime info into %s: %v", tc.name, err)
		}
		_, stop = runUntilListening(t, bin, home, args...)
		stop()
	}
}

func TestServerRuntimeInfoLeavesSymlinkUntouched(t *testing.T) {
	bin := buildDigdag(t)
	dir := t.TempDir()
	canary := filepath.Join(dir, "canary")
	if err := os.WriteFile(canary, []byte("CANARY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "runtime-info")
	if err := os.Symlink(canary, link); err != nil {
		t.Fatal(err)
	}
	logged, stop := runUntilListening(t, bin, filepath.Join(dir, "home"), "server", "--memory", "--port", "0", "-Xserver.runtime-info.path="+link)
	defer stop()

	if !strings.Contains(logged, "Failed to write server runtime info") {
		t.Fatalf("symlink write was silent: %q", logged)
	}
	got, err := os.ReadFile(canary)
	if err != nil || string(got) != "CANARY\n" {
		t.Fatalf("symlink target changed: %q %v", got, err)
	}
}

func buildDigdag(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "digdag-go")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func waitRuntimePort(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			var got struct {
				Local []struct {
					Port int `json:"port"`
				} `json:"local_addresses"`
			}
			if json.Unmarshal(data, &got) == nil && len(got.Local) == 1 && got.Local[0].Port > 0 {
				return strconv.Itoa(got.Local[0].Port)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("runtime info was not written")
	return ""
}

func runUntilListening(t *testing.T, bin, home string, args ...string) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "DIGDAG_CONFIG_HOME="+home, "DIGDAG_CONFIG=")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			stopProcessGroup(cmd)
			cancel()
		})
	}
	t.Cleanup(stop)
	return readUntil(t, stderr, "listening on"), stop
}

func readUntil(t *testing.T, r io.Reader, needle string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var logged strings.Builder
	buf := make([]byte, 256)
	for time.Now().Before(deadline) {
		n, err := r.Read(buf)
		logged.Write(buf[:n])
		if strings.Contains(logged.String(), needle) {
			return logged.String()
		}
		if err != nil {
			break
		}
	}
	t.Fatalf("did not see %q in %q", needle, logged.String())
	return logged.String()
}

func stopProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
}
