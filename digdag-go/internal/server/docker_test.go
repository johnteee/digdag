package server

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestDockerBuildOptionsRebuildWithFixedRevision(t *testing.T) {
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker daemon is not available")
	}
	if exec.Command("docker", "image", "inspect", "alpine:latest").Run() != nil {
		if out, err := exec.Command("docker", "pull", "alpine:latest").CombinedOutput(); err != nil {
			t.Skipf("cannot pull alpine:latest: %s", out)
		}
	}
	owner := dockerTestOwner(t)
	t.Cleanup(func() { removeDockerOwnerImages(t, owner) })
	build := func(label string) string {
		t.Helper()
		f := startFixture(t)
		dir := t.TempDir()
		flow := `_export:
  docker:
    image: alpine:latest
    build: ["true"]
    build_options: ["--label", "owner=` + owner + `", "--label", "v=` + label + `"]
+t:
  sh>: echo BUILT
`
		if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte(flow), 0600); err != nil {
			t.Fatal(err)
		}
		data, err := pack(dir)
		if err != nil {
			t.Fatal(err)
		}
		p := decode[projectInfo](t, f.request("projects?project=demo&revision=fixed", data), 200)
		if p.ID != "1" {
			t.Fatalf("project id %s, want 1 so the image tag stays comparable", p.ID)
		}
		rows := decode[struct{ Workflows []ref }](t, f.request("projects/"+string(p.ID)+"/workflows?revision=fixed", nil), 200)
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"`+string(rows.Workflows[0].ID)+`","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
		found := dockerOwnerImageWithLabel(t, dockerOwnerImages(t, owner), "v", label)
		if found == "" {
			t.Fatalf("no rebuilt image with label %s", label)
		}
		return found
	}
	first := build("test1")
	second := build("test2")
	if first == second {
		t.Fatalf("changing only build_options reused %s", first)
	}
}

func TestKillDockerStopsContainer(t *testing.T) {
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker daemon is not available")
	}
	if exec.Command("docker", "image", "inspect", "alpine:latest").Run() != nil {
		if out, err := exec.Command("docker", "pull", "alpine:latest").CombinedOutput(); err != nil {
			t.Skipf("cannot pull alpine:latest: %s", out)
		}
	}
	f := startFixture(t)
	f.push(t, "demo", "one", `_export:
  docker: {image: alpine:latest}
+t:
  sh>: echo started > started; sleep 20; echo leaked > marker
`)
	a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	var workspace, cid string
	awaitState(t, func() bool {
		workspace, cid = dockerWorkspace(t)
		if workspace == "" || cid == "" {
			return false
		}
		_, err := os.Stat(filepath.Join(workspace, "started"))
		return err == nil
	})
	f.kill(t, a.ID)
	f.finished(t, a, false)
	if dockerRunning(t, cid) {
		t.Fatalf("container %s still running after kill", cid)
	}
	time.Sleep(2 * time.Second)
	if dockerRunning(t, cid) {
		t.Fatalf("container %s restarted after kill", cid)
	}
	if _, err := os.Stat(filepath.Join(workspace, "marker")); err == nil {
		t.Fatal("canceled container wrote marker")
	}
}

func TestKillDockerBeforeContainerID(t *testing.T) {
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker daemon is not available")
	}
	if exec.Command("docker", "image", "inspect", "alpine:latest").Run() != nil {
		if out, err := exec.Command("docker", "pull", "alpine:latest").CombinedOutput(); err != nil {
			t.Skipf("cannot pull alpine:latest: %s", out)
		}
	}
	dockerBin, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	wrapper := `#!/usr/bin/env python3
import os, sys, time
if len(sys.argv) < 2 or sys.argv[1] != "run":
    os.execv("` + dockerBin + `", ["docker"] + sys.argv[1:])
if os.fork() == 0:
    os.setsid()
    open("forked", "w").write("1")
    time.sleep(1)
    os.execv("` + dockerBin + `", ["docker"] + sys.argv[1:])
    os._exit(127)
os.wait()
`
	if err := os.WriteFile(filepath.Join(dir, "slow-docker"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	flow := `_export:
  docker: {image: alpine:latest, docker: ./slow-docker}
+t:
  sh>: echo started > started; sleep 20; echo leaked > marker
`
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte(flow), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := pack(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := startFixture(t)
	p := decode[projectInfo](t, f.request("projects?project=demo&revision=one", data), 200)
	rows := decode[struct{ Workflows []ref }](t, f.request("projects/"+string(p.ID)+"/workflows?revision=one", nil), 200)
	a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"`+string(rows.Workflows[0].ID)+`","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	var workspace string
	awaitState(t, func() bool {
		workspace = dockerForkedWorkspace(t)
		return workspace != ""
	})
	f.kill(t, a.ID)
	var seen []string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cid := dockerWorkspaceContainer(t); cid != "" {
			seen = append(seen, cid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.finished(t, a, false)
	time.Sleep(2 * time.Second)
	if cid := dockerWorkspaceContainer(t); cid != "" {
		t.Fatalf("container %s still running after kill", cid)
	}
	for _, cid := range seen {
		if dockerRunning(t, cid) {
			t.Fatalf("container %s still running after kill", cid)
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, "marker")); err == nil {
		t.Fatal("canceled container wrote marker")
	}
}

func dockerWorkspace(t *testing.T) (string, string) {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-q").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range strings.Fields(string(out)) {
		insp, err := exec.Command("docker", "inspect", "-f", "{{range .Mounts}}{{.Source}}\n{{end}}", id).Output()
		if err != nil {
			continue
		}
		for _, src := range strings.Split(string(insp), "\n") {
			if strings.Contains(src, "digdag-workspace-") {
				return dockerWorkspacePath(src), id
			}
		}
	}
	return "", ""
}

func dockerWorkspaceContainer(t *testing.T) string {
	t.Helper()
	_, cid := dockerWorkspace(t)
	return cid
}

func dockerForkedWorkspace(t *testing.T) string {
	t.Helper()
	roots := []string{os.TempDir(), "/tmp", "/private/tmp"}
	seen := map[string]bool{}
	for _, root := range roots {
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		matches, err := filepath.Glob(filepath.Join(root, "digdag-workspace-*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range matches {
			if _, err := os.Stat(filepath.Join(dir, "forked")); err == nil {
				return dir
			}
		}
	}
	return ""
}

func dockerWorkspacePath(src string) string {
	src = strings.TrimPrefix(src, "/host_mnt")
	if _, err := os.Stat(src); err == nil {
		return src
	}
	return src
}

func dockerRunning(t *testing.T, id string) bool {
	t.Helper()
	out, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", id).Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func dockerTestOwner(t *testing.T) string {
	t.Helper()
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw[:])
}

func dockerOwnerImages(t *testing.T, owner string) []string {
	t.Helper()
	out, err := exec.Command("docker", "images", "--filter", "label=owner="+owner, "--format", "{{.Repository}}:{{.Tag}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	var images []string
	for _, name := range strings.Fields(string(out)) {
		if name == "<none>:<none>" || strings.HasPrefix(name, "<none>:") || strings.HasSuffix(name, ":<none>") {
			continue
		}
		images = append(images, name)
	}
	sort.Strings(images)
	return images
}

func dockerOwnerImageWithLabel(t *testing.T, images []string, key, want string) string {
	t.Helper()
	for _, image := range images {
		out, err := exec.Command("docker", "inspect", "-f", "{{index .Config.Labels \""+key+"\"}}", image).Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(out)) == want {
			return image
		}
	}
	return ""
}

func removeDockerOwnerImages(t *testing.T, owner string) {
	t.Helper()
	for _, image := range dockerOwnerImages(t, owner) {
		if out, err := exec.Command("docker", "rmi", image).CombinedOutput(); err != nil {
			t.Errorf("docker rmi %s: %s", image, out)
		}
	}
}
