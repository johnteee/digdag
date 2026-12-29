package run

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// dockerSpec is the task docker: mapping. Java reads the same keys in
// DockerCommandExecutor and ignores any others.
type dockerSpec struct {
	bin, image                      string
	runOptions, build, buildOptions []string
	pullAlways, selinux             bool
}

func readDocker(all *config.Object) (*dockerSpec, error) {
	if !all.Has("docker") {
		return nil, nil
	}
	if _, ok := all.Get("docker").(*config.Object); !ok {
		return nil, errors.New("Parameter 'docker' must be an object")
	}
	image, ok := all.Get("docker").(*config.Object).Get("image").(string)
	if !ok || image == "" {
		return nil, errors.New("Parameter 'image' is required but not set")
	}
	obj := all.Get("docker").(*config.Object)
	spec := &dockerSpec{bin: "docker", image: image}
	if obj.Has("docker") {
		bin, ok := obj.Get("docker").(string)
		if !ok || bin == "" {
			return nil, errors.New("docker.docker must be a command")
		}
		spec.bin = bin
	}
	var err error
	if spec.runOptions, err = dockerList(obj, "run_options"); err != nil {
		return nil, err
	}
	if spec.build, err = dockerList(obj, "build"); err != nil {
		return nil, err
	}
	if spec.buildOptions, err = dockerList(obj, "build_options"); err != nil {
		return nil, err
	}
	if spec.pullAlways, err = dockerFlag(obj, "pull_always"); err != nil {
		return nil, err
	}
	if spec.selinux, err = dockerFlag(obj, "selinux"); err != nil {
		return nil, err
	}
	return spec, nil
}

func dockerList(obj *config.Object, key string) ([]string, error) {
	if !obj.Has(key) {
		return nil, nil
	}
	raw, ok := obj.Get(key).([]any)
	if !ok {
		return nil, fmt.Errorf("docker.%s must be a list of strings", key)
	}
	out := make([]string, len(raw))
	for i, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("docker.%s must be a list of strings", key)
		}
		out[i] = s
	}
	return out, nil
}

func dockerFlag(obj *config.Object, key string) (bool, error) {
	if !obj.Has(key) {
		return false, nil
	}
	switch obj.Get(key) {
	case true, "true", "True", "TRUE":
		return true, nil
	case false, "false", "False", "FALSE":
		return false, nil
	}
	return false, fmt.Errorf("docker.%s expects true or false", key)
}

// command starts argv on the host, or in a container when docker: is set.
// The container sees only env, not the host environment. The caller must
// invoke release after the command has finished or been canceled.
func (q *scheduler) command(ctx context.Context, project, workdir string, all *config.Object, argv, env []string) (*exec.Cmd, func(), error) {
	nop := func() {}
	spec, err := readDocker(all)
	if err != nil {
		return nil, nop, err
	}
	if spec == nil {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = workdir
		cmd.Env = append(taskEnv(cmd), env...)
		return cmd, nop, nil
	}
	project, err = filepath.Abs(project)
	if err != nil {
		return nil, nop, err
	}
	workdir, err = filepath.Abs(workdir)
	if err != nil {
		return nil, nop, err
	}
	image, err := q.prepareDockerImage(ctx, project, all, spec)
	if err != nil {
		return nil, nop, err
	}
	// Cancel runs docker ps/rm from the digdag process, whose cwd is not
	// the task workdir. Resolve a relative CLI before the container starts.
	spec.bin = absDockerBin(spec.bin, workdir)
	dir, err := os.MkdirTemp("", "digdag-docker-")
	if err != nil {
		return nil, nop, err
	}
	release := func() { os.RemoveAll(dir) }
	cidfile := filepath.Join(dir, "cid")
	label, err := dockerRunLabel()
	if err != nil {
		release()
		return nil, nop, err
	}
	args := []string{"run"}
	args = append(args, spec.runOptions...)
	args = append(args, "--rm", "--cidfile", cidfile, "--label", label)
	mount := project + ":" + project + ":rw"
	if spec.selinux {
		mount += ",Z"
	}
	args = append(args, "-v", mount, "-w", workdir)
	for _, pair := range env {
		args = append(args, "-e", pair)
	}
	args = append(args, image)
	args = append(args, argv...)
	cmd := exec.CommandContext(ctx, spec.bin, args...)
	cmd.Dir = workdir
	cmd.Env = taskEnv(cmd)
	cmd.Cancel = func() error {
		return stopTrackedDocker(spec.bin, cidfile, label)
	}
	return cmd, release, nil
}

func absDockerBin(bin, dir string) string {
	if strings.Contains(bin, "/") {
		if filepath.IsAbs(bin) {
			return bin
		}
		return filepath.Join(dir, bin)
	}
	if path, err := exec.LookPath(bin); err == nil {
		return path
	}
	return bin
}

func dockerRunLabel() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "digdag.run=" + hex.EncodeToString(b[:]), nil
}

// stopTrackedDocker kills the container for this invocation. The daemon can
// create it after the CLI is gone, and a custom docker CLI can start after
// the process group is killed, so keep looking until the ID or label appears.
func stopTrackedDocker(bin, cidfile, label string) error {
	deadline := time.Now().Add(5 * time.Second)
	removed := false
	for {
		ids := dockerContainerIDs(bin, cidfile, label)
		for _, id := range ids {
			_ = dockerRemove(bin, id)
			removed = true
		}
		if removed && !dockerContainersPresent(bin, cidfile, label) {
			return nil
		}
		if time.Now().After(deadline) {
			if dockerContainersPresent(bin, cidfile, label) {
				return errors.New("Docker container still running after cancel")
			}
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func dockerContainerIDs(bin, cidfile, label string) []string {
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if data, err := os.ReadFile(cidfile); err == nil {
		add(string(data))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "ps", "-aq", "--filter", "label="+label).Output()
	if err == nil {
		for _, id := range strings.Fields(string(out)) {
			add(id)
		}
	}
	return ids
}

func dockerContainersPresent(bin, cidfile, label string) bool {
	for _, id := range dockerContainerIDs(bin, cidfile, label) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := exec.CommandContext(ctx, bin, "inspect", id).Run()
		cancel()
		if err == nil {
			return true
		}
	}
	return false
}

func dockerRemove(bin, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, bin, "rm", "-f", id).Run()
}

func (q *scheduler) prepareDockerImage(ctx context.Context, project string, all *config.Object, spec *dockerSpec) (string, error) {
	if len(spec.build) == 0 {
		if spec.pullAlways {
			if err := q.dockerTool(ctx, spec.bin, []string{"pull", spec.image}, project, "Docker pull failed"); err != nil {
				return "", err
			}
		}
		return spec.image, nil
	}
	name := dockerImageName(all, spec, q.revision)
	if exec.Command(spec.bin, "image", "inspect", name).Run() == nil {
		return name, nil
	}
	dir := filepath.Join(project, ".digdag", "tmp", "docker")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	file := filepath.Join(dir, "Dockerfile."+strings.ReplaceAll(name, ":", "."))
	var body strings.Builder
	body.WriteString("FROM ")
	body.WriteString(strings.ReplaceAll(spec.image, "\n", ""))
	body.WriteByte('\n')
	for _, command := range spec.build {
		for _, line := range strings.Split(command, "\n") {
			body.WriteString("RUN ")
			body.WriteString(line)
			body.WriteByte('\n')
		}
	}
	if err := os.WriteFile(file, []byte(body.String()), 0600); err != nil {
		return "", err
	}
	args := []string{"build"}
	args = append(args, spec.buildOptions...)
	args = append(args, "-f", file, "--force-rm", "-t", name, project)
	if err := q.dockerTool(ctx, spec.bin, args, project, "Docker build failed"); err != nil {
		return "", err
	}
	return name, nil
}

func dockerImageName(all *config.Object, spec *dockerSpec, revision string) string {
	id := 0
	switch v := all.Get("project_id").(type) {
	case int64:
		id = int(v)
	case string:
		id, _ = strconv.Atoi(v)
	}
	if revision == "" {
		// Java hashes a random revision when the request has none, so a
		// missing name never reuses another build.
		var raw [16]byte
		if _, err := rand.Read(raw[:]); err != nil {
			revision = fmt.Sprintf("%d", time.Now().UnixNano())
		} else {
			revision = hex.EncodeToString(raw[:])
		}
	}
	sum := sha1.Sum([]byte(revision + "\n" + spec.image + "\n" + strings.Join(spec.build, "\n") + "\n" + strings.Join(spec.buildOptions, "\n")))
	return fmt.Sprintf("digdag-project-%d:%s", id, hex.EncodeToString(sum[:]))
}

func (q *scheduler) dockerTool(ctx context.Context, bin string, args []string, dir, fail string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = taskEnv(cmd)
	if err := q.runCommand(cmd, "Command", nil); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New(fail)
	}
	return nil
}
