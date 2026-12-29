package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerEmbulkDockerDoesNotNeedHostEmbulk(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "docker.mark")
	python, err := exec.Command("python3", "-c", "import sys; print(sys.executable)").Output()
	if err != nil {
		t.Fatal(err)
	}
	dockerBin := filepath.Join(dir, "docker")
	script := "#!" + strings.TrimSpace(string(python)) + `
import os, sys
open(os.environ["DOCKER_TEST_MARK"], "w").write(" ".join(sys.argv[1:]) + "\n")
`
	if err := os.WriteFile(dockerBin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_TEST_MARK", mark)
	t.Setenv("PATH", dir)

	f := startFixture(t)
	data := packFiles(t, map[string]string{
		"job.dig":  "+t:\n  embulk>: load.yml\n  docker: {image: embulk, docker: " + dockerBin + "}\n",
		"load.yml": "in:\n  type: file\nout:\n  type: stdout\n",
	})
	p := decode[projectInfo](t, f.request("projects?project=demo&revision=one", data), 200)
	rows := decode[struct{ Workflows []ref }](t, f.request("projects/"+string(p.ID)+"/workflows?revision=one", nil), 200)
	a := startJob(t, f, rows.Workflows[0].ID, "2016-01-01T00:00:00Z")
	f.finished(t, a, true)
	got, err := os.ReadFile(mark)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "embulk") || !strings.Contains(text, "run") || !strings.Contains(text, "load.yml") {
		t.Fatalf("docker command %q", text)
	}
}
