package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// ProjectService limits both the upload and the sum of file sizes to 2 MiB.
const archiveLimit = 2 << 20

var errArchiveLimit = errors.New("project archive exceeds size limit")

// Bound metadata and padding too: even a project of empty files must fit
// through the same decompression limit used by the server and downloader.
type tarWriter struct {
	w    io.Writer
	left int64
}

func (w *tarWriter) Write(p []byte) (int, error) {
	w.left -= int64(len(p))
	if w.left <= 0 {
		return 0, errArchiveLimit
	}
	return w.w.Write(p)
}

func pack(dir string) ([]byte, error) {
	filter, err := workflow.ReadProjectFilter(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(&tarWriter{gz, 4 * archiveLimit})
	remaining := int64(archiveLimit)
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			if !d.IsDir() {
				return errors.New("--project must be a directory")
			}
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if !filter.Include(name, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !fs.ValidPath(name) || strings.ContainsAny(name, "\\\r\n") {
			return errors.New("invalid project archive path")
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported link or special file: %s", path)
		}
		remaining -= info.Size()
		if remaining < 0 || buf.Len() > archiveLimit {
			return errArchiveLimit
		}
		if stem, ok := strings.CutSuffix(name, ".dig"); ok && !strings.Contains(name, "/") {
			if err := workflow.CheckArchiveWorkflow(dir, stem); err != nil {
				return fmt.Errorf("Validating project failed: %s: %w", name, err)
			}
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = name
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) {
			return fmt.Errorf("project file changed while packing: %s", name)
		}
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	if buf.Len() > archiveLimit {
		return nil, errArchiveLimit
	}
	return buf.Bytes(), nil
}

// Extract into a fresh private directory. No directory or file from an
// earlier task is reused, and no link from the archive is ever followed.
func workspace(data []byte) (string, error) {
	dir, err := os.MkdirTemp("", "digdag-workspace-")
	if err != nil {
		return "", err
	}
	if err := extract(bytes.NewReader(data), dir); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func extract(src io.Reader, dir string) error {
	compressed := &io.LimitedReader{R: src, N: archiveLimit + 1}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	defer gz.Close()
	// Also bound decompression of tar headers, padding and trailing data.
	r := &io.LimitedReader{R: gz, N: 4 * archiveLimit}
	tr := tar.NewReader(r)
	remaining := int64(archiveLimit)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			_, err = io.Copy(io.Discard, r) // verify the gzip checksum
			if r.N == 0 || compressed.N == 0 {
				return errArchiveLimit
			}
			return err
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !fs.ValidPath(name) || name == "." || strings.Contains(name, `\`) {
			return errors.New("invalid project archive path")
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return errors.New("unsupported link or special file in project archive")
		}
		remaining -= h.Size
		if remaining < 0 {
			return errArchiveLimit
		}
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|h.FileInfo().Mode()&0100)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
}
