package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func createArchive(project, output string) error {
	if output == "" {
		output = "digdag.archive.tar.gz"
	}
	if _, err := os.Lstat(output); err == nil {
		return fmt.Errorf("archive output already exists: %s", output)
	} else if !os.IsNotExist(err) {
		return err
	}
	// Finish walking the project before creating any output inside it.
	data, err := pack(project)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(output), ".digdag-archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	// Publish the completed file only if the destination is still absent.
	if err := os.Link(file.Name(), output); err != nil {
		return err
	}
	fmt.Printf("Created %s.\n", output)
	return nil
}

func readArchive(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("upload requires a regular archive file")
	}
	if info.Size() > archiveLimit {
		return nil, errArchiveLimit
	}
	data, err := io.ReadAll(io.LimitReader(f, archiveLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > archiveLimit {
		return nil, errArchiveLimit
	}
	// Preflight with the same extraction policy even when the receiving
	// server isn't Go. Send the validated bytes, never a repacked directory.
	dir, err := workspace(data)
	if err != nil {
		return nil, err
	}
	return data, os.RemoveAll(dir)
}

func (o Command) publish(c client, project string, data []byte) error {
	if o.Revision == "" {
		o.Revision = uuid()
	}
	q := url.Values{"project": {project}, "revision": {o.Revision}}
	if o.ScheduleFrom != "" {
		at, err := parseInstant(o.ScheduleFrom, "--schedule-from")
		if err != nil {
			return err
		}
		q.Set("schedule_from", at.Format(time.RFC3339))
	}
	var p projectInfo
	if err := c.call(http.MethodPut, "projects?"+q.Encode(), data, "application/gzip", &p); err != nil {
		return err
	}
	if p.ID == "" || p.Name != project || p.Revision != o.Revision {
		return errors.New("upload outcome unknown: invalid project response")
	}
	fmt.Printf("Uploaded:\n  id: %s\n  name: %s\n  revision: %s\n  archive type: %s\n  project created at: %s\n  revision updated at: %s\n",
		p.ID, p.Name, p.Revision, p.ArchiveType, p.CreatedAt.Format(time.RFC3339), p.UpdatedAt.Format(time.RFC3339))
	return nil
}

func (o Command) download(c client, project string, disableDirect bool) error {
	p, err := c.project(project)
	if err != nil {
		return err
	}
	if o.Output == "" {
		if !filepath.IsLocal(project) || filepath.Base(project) != project {
			return errors.New("expected a project name, not a path")
		}
		o.Output = project
	}
	// Pin the observed latest revision even if another push wins the race
	// between the name lookup and the archive request.
	if o.Revision == "" {
		o.Revision = p.Revision
		if o.Revision == "" {
			return errors.New("missing project revision in server response")
		}
	}
	q := url.Values{"revision": {o.Revision}}
	if disableDirect {
		q.Set("direct_download", "false")
	}
	err = c.get("projects/"+string(p.ID)+"/archive?"+q.Encode(), func(r io.Reader) error {
		return extractDownload(r, o.Output)
	})
	if err != nil {
		var api *apiError
		if errors.As(err, &api) && api.Status == http.StatusNotFound {
			return fmt.Errorf("Project archive of revision '%s' does not exist.", o.Revision)
		}
		return err
	}
	fmt.Printf("Extracted project '%s' revision '%s' to %s.\n", project, o.Revision, o.Output)
	return nil
}

func extractDownload(src io.Reader, dest string) error {
	dest = filepath.Clean(dest)
	if base := filepath.Base(dest); base == "." || base == ".." || base == "/" {
		return errors.New("download requires a new or empty directory")
	}
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".digdag-download-*")
	if err != nil {
		return err
	}
	if err := extract(src, stage); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	// POSIX directory rename publishes atomically and refuses a file,
	// symlink or nonempty directory. os.Rename also refuses empty directories.
	if err := syscall.Rename(stage, dest); err != nil {
		return errors.Join(fmt.Errorf("download requires a new or empty directory: %w", err), os.RemoveAll(stage))
	}
	return nil
}
