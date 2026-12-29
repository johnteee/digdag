package main

import (
	"bufio"
	"context"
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

func dockerReady(t *testing.T) {
	t.Helper()
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker daemon is not available")
	}
}

func dockerImage(t *testing.T, name string) {
	t.Helper()
	if exec.Command("docker", "image", "inspect", name).Run() == nil {
		return
	}
	if out, err := exec.Command("docker", "pull", name).CombinedOutput(); err != nil {
		t.Skipf("cannot pull %s: %s", name, out)
	}
}

// Java 0.10.6-SNAPSHOT local run: alpine sees the project path, container
// HOME and image PATH, and writes through the bind mount.
func TestDockerShell(t *testing.T) {
	dockerReady(t)
	dockerImage(t, "alpine:latest")
	t.Chdir(project(t))
	write(t, "job.dig", `_export:
  docker: {image: alpine:latest}
+show:
  sh>: echo HOME=$HOME; echo PATH=$PATH; pwd; echo FOO=$FOO; echo from-container > written.txt
  _env: {FOO: from-env}
`)
	out := localOutput(t, "run", "job", "--session", "2016-01-01", "--rerun")
	if !strings.Contains(out, "HOME=/root") || strings.Contains(out, "HOME="+os.Getenv("HOME")) && os.Getenv("HOME") != "/root" {
		t.Fatalf("container HOME leaked the host:\n%s", out)
	}
	if strings.Contains(out, os.Getenv("HOME")) && os.Getenv("HOME") != "/root" && strings.Contains(out, "PATH="+os.Getenv("PATH")) {
		t.Fatalf("container PATH leaked the host:\n%s", out)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, cwd) {
		t.Fatalf("pwd is not the project path:\n%s", out)
	}
	if !strings.Contains(out, "FOO=from-env") {
		t.Fatalf("missing _env:\n%s", out)
	}
	expectFile(t, "written.txt", "from-container\n")
}

func TestDockerWorkdirAndOptions(t *testing.T) {
	dockerReady(t)
	dockerImage(t, "alpine:latest")
	t.Chdir(project(t))
	if err := os.Mkdir("sub", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "job.dig", `_export:
  docker:
    image: alpine:latest
    run_options: ["--ulimit", "nofile=65536:65536"]
+t:
  _workdir: sub
  sh>: pwd; ulimit -n
`)
	out := localOutput(t, "run", "job", "--session", "2016-01-01", "--rerun")
	if !strings.Contains(out, filepath.Join(mustGetwd(t), "sub")) || !strings.Contains(out, "65536") {
		t.Fatalf("workdir or run_options missed:\n%s", out)
	}
}

func TestDockerBuildAndPull(t *testing.T) {
	dockerReady(t)
	dockerImage(t, "alpine:latest")
	t.Chdir(project(t))
	write(t, "build.dig", `_export:
  docker:
    image: alpine:latest
    build: ["echo built > /built.txt"]
+t:
  sh>: cat /built.txt
`)
	out := localOutput(t, "run", "build", "--session", "2016-01-01", "--rerun")
	if !strings.Contains(out, "built") {
		t.Fatalf("build missed:\n%s", out)
	}
	write(t, "pull.dig", `_export:
  docker: {image: alpine:latest, pull_always: true}
+t:
  sh>: echo PULLED
`)
	out = localOutput(t, "run", "pull", "--session", "2016-01-01", "--rerun")
	if !strings.Contains(out, "PULLED") {
		t.Fatalf("pull_always missed:\n%s", out)
	}
}

func TestDockerBuildLabelRebuilds(t *testing.T) {
	dockerReady(t)
	dockerImage(t, "alpine:latest")
	dir := project(t)
	t.Chdir(dir)
	owner := dockerTestOwner(t)
	t.Cleanup(func() { removeDockerOwnerImages(t, owner) })
	run := func(label string) {
		t.Helper()
		write(t, "build.dig", `_export:
  docker:
    image: alpine:latest
    build: ["true"]
    build_options: ["--label", "owner=`+owner+`", "--label", "v=`+label+`"]
+t:
  sh>: echo BUILT
`)
		out := localOutput(t, "run", "build", "--session", "2016-01-01", "--rerun")
		if !strings.Contains(out, "BUILT") {
			t.Fatalf("build did not run:\n%s", out)
		}
	}
	run("test1")
	first := dockerOwnerImages(t, owner)
	if dockerOwnerImageWithLabel(t, first, "v", "test1") == "" {
		t.Fatalf("first build produced no owned image with label test1: %v", first)
	}
	run("test2")
	second := dockerOwnerImages(t, owner)
	if dockerOwnerImageWithLabel(t, second, "v", "test2") == "" {
		t.Fatalf("changing only the label reused the old image: %v", second)
	}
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
		if dockerImageLabel(t, image, key) == want {
			return image
		}
	}
	return ""
}

func dockerImageLabel(t *testing.T, image, key string) string {
	t.Helper()
	out, err := exec.Command("docker", "inspect", "-f", "{{index .Config.Labels \""+key+"\"}}", image).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func removeDockerOwnerImages(t *testing.T, owner string) {
	t.Helper()
	for _, image := range dockerOwnerImages(t, owner) {
		if out, err := exec.Command("docker", "rmi", image).CombinedOutput(); err != nil {
			t.Errorf("docker rmi %s: %s", image, out)
		}
	}
}

func TestDockerPythonAndRuby(t *testing.T) {
	dockerReady(t)
	dockerImage(t, "python:3.12-slim")
	dockerImage(t, "ruby:3.3-slim")
	t.Chdir(project(t))
	if err := os.Mkdir("probe", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "probe/__init__.py", "")
	write(t, "probe/main.py", "import os\ndef main():\n    open('py.out','w').write(os.getcwd())\n")
	write(t, "probe/main.rb", "class Probe\n  def self.main\n    File.write('rb.out', Dir.pwd)\n  end\nend\n")
	write(t, "py.dig", "_export:\n  docker: {image: python:3.12-slim}\n+t:\n  py>: probe.main.main\n")
	invoke(t, "", "py", "--session", "2016-01-01", "--rerun")
	expectFile(t, "py.out", mustGetwd(t))
	write(t, "rb.dig", "_export:\n  docker: {image: ruby:3.3-slim}\n+t:\n  rb>: Probe.main\n  require: probe/main\n")
	invoke(t, "", "rb", "--session", "2016-01-01", "--rerun")
	expectFile(t, "rb.out", mustGetwd(t))
}

func TestDockerRejectedInputs(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+t:\n  sh>: echo SHOULD_NOT\n  docker: alpine:latest\n")
	invoke(t, "docker", "job", "--rerun")
	expectMissing(t, "SHOULD_NOT")
	write(t, "job.dig", "+t:\n  sh>: echo SHOULD_NOT\n  docker: {}\n")
	invoke(t, "image", "job", "--rerun")
	write(t, "job.dig", "+t:\n  sh>: echo CMD\n  command_executor: docker\n")
	invoke(t, "command_executor", "job", "--rerun")
}

func TestRemoteExecutorNeverFallsBack(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+work: {sh>: touch wrong}\n")
	for _, param := range []string{"ecs.task_definition_arn", "agent.command_executor.ecs.region", "sh.kubernetes.pod", "sh.agent.command_executor.type"} {
		invoke(t, "refusing local or Docker fallback", "job", "--no-save", "-p", param+"=example")
		expectMissing(t, "wrong")
	}
	// An executable chosen as the Docker CLI must not even be launched.
	cli := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\ntouch "+filepath.Join(mustGetwd(t), "wrong")+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "job.dig", "+work:\n  sh>: touch wrong\n  docker: {image: example, docker: '"+cli+"'}\n")
	invoke(t, "refusing local or Docker fallback", "job", "--no-save", "-Xparams.agent.command_executor.type=kubernetes")
	expectMissing(t, "wrong")
	write(t, "job.dig", "+branch:\n  if>: true\n  _do:\n    +task: {sh>: touch wrong, kubernetes: {}}\n")
	invoke(t, "kubernetes", "job", "--no-save")
	expectMissing(t, "wrong")
	write(t, "job.dig", "+task: {sh>: touch worked, data: {ecs: ordinary, kubernetes: ordinary}}\n")
	invoke(t, "", "job", "--no-save")
	expectFile(t, "worked", "")
}

func TestDockerMissingImage(t *testing.T) {
	dockerReady(t)
	t.Chdir(project(t))
	write(t, "job.dig", "+t:\n  docker: {image: digdag-missing-image-xyz:never}\n  sh>: echo SHOULD_NOT\n")
	invoke(t, "125", "job", "--rerun")
}

func TestDockerCancelStopsContainer(t *testing.T) {
	if os.Getenv("DIGDAG_TEST_DOCKER_CANCEL") == "1" {
		invoke(t, "run interrupted", "job", "--session", "2016-01-01", "--rerun")
		return
	}
	dockerReady(t)
	dockerImage(t, "alpine:latest")
	dir := project(t)
	t.Chdir(dir)
	write(t, "job.dig", `_export:
  docker: {image: alpine:latest}
+t:
  sh>: echo started > started; sleep 8; echo leaked > marker
`)
	interruptDockerRun(t, dir, "started")
	time.Sleep(9 * time.Second)
	expectMissing(t, "marker")
	if ids := dockerProjectContainers(t, dir); len(ids) != 0 {
		t.Fatalf("container still running after cancel: %v", ids)
	}
}

func TestDockerCancelBeforeContainerID(t *testing.T) {
	if os.Getenv("DIGDAG_TEST_DOCKER_CANCEL") == "before-id" {
		invoke(t, "run interrupted", "job", "--session", "2016-01-01", "--rerun")
		return
	}
	dockerReady(t)
	dockerImage(t, "alpine:latest")
	dir := project(t)
	t.Chdir(dir)
	dockerBin, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(dir, "slow-docker")
	write(t, wrapper, `#!/usr/bin/env python3
import os, sys, time
if len(sys.argv) < 2 or sys.argv[1] != "run":
    os.execv("`+dockerBin+`", ["docker"] + sys.argv[1:])
if os.fork() == 0:
    os.setsid()
    open("forked", "w").write("1")
    time.sleep(1)
    os.execv("`+dockerBin+`", ["docker"] + sys.argv[1:])
    os._exit(127)
os.wait()
`)
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "job.dig", "_export:\n  docker: {image: alpine:latest, docker: "+wrapper+"}\n+t:\n  sh>: echo started > started; sleep 8; echo leaked > marker\n")
	interruptDockerRun(t, dir, "forked")
	deadline := time.Now().Add(9 * time.Second)
	for time.Now().Before(deadline) {
		if ids := dockerProjectContainers(t, dir); len(ids) != 0 {
			t.Fatalf("container appeared after cancel: %v", ids)
		}
		if _, err := os.Stat("marker"); err == nil {
			t.Fatal("canceled container wrote marker")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func interruptDockerRun(t *testing.T, dir, ready string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	name := "^TestDockerCancelStopsContainer$"
	env := "DIGDAG_TEST_DOCKER_CANCEL=1"
	if ready == "forked" {
		name = "^TestDockerCancelBeforeContainerID$"
		env = "DIGDAG_TEST_DOCKER_CANCEL=before-id"
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run="+name)
	cmd.Env = append(os.Environ(), env)
	cmd.Stdout = nil
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		lines := bufio.NewScanner(stderr)
		for lines.Scan() {
		}
	}()
	readyToCancel := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, ready)); err == nil {
			readyToCancel = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !readyToCancel {
		t.Fatal("docker task did not start")
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func dockerProjectContainers(t *testing.T, project string) []string {
	t.Helper()
	root, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("docker", "ps", "-q").Output()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, id := range strings.Fields(string(out)) {
		insp, err := exec.Command("docker", "inspect", "-f", "{{range .Mounts}}{{.Source}}\n{{end}}", id).Output()
		if err != nil {
			continue
		}
		for _, src := range strings.Split(string(insp), "\n") {
			if src == "" {
				continue
			}
			if dockerMountRoot(src) == root {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func dockerMountRoot(src string) string {
	src = strings.TrimPrefix(src, "/host_mnt")
	got, err := filepath.EvalSymlinks(src)
	if err != nil {
		return src
	}
	return got
}

func mustGetwd(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return cwd
}
