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
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// The server default matches Java's api.max_archive_total_size_limit.
// Packing itself does not apply that limit: Java builds the archive first
// and lets the receiving server reject an oversized upload.
const archiveLimit = 2 << 20

var errArchiveLimit = errors.New("project archive exceeds size limit")

func pack(dir string) ([]byte, error) {
	return packProject(dir, false, nil)
}

type projectWriter struct {
	*tar.Writer
	private []os.FileInfo
}

// Compare file identities, not spellings: an alias or a copied external
// link can otherwise publish a reusable credential in an immutable revision.
func (w projectWriter) copyFile(f *os.File, info os.FileInfo) error {
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("project file changed while packing")
	}
	for _, private := range w.private {
		if os.SameFile(private, opened) {
			return errors.New("project includes the active credential file; move it outside the project")
		}
	}
	_, err = io.Copy(w, f)
	return err
}

func packProject(dir string, copyOutgoing bool, private []os.FileInfo) ([]byte, error) {
	filter, err := workflow.ReadProjectFilter(dir)
	if err != nil {
		return nil, err
	}
	project, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(project)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := projectWriter{tar.NewWriter(gz), private}
	visited := map[string]bool{}
	err = filepath.WalkDir(project, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == project {
			if !d.IsDir() {
				return errors.New("--project must be a directory")
			}
			return nil
		}
		rel, err := filepath.Rel(project, path)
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
		if info.Mode()&os.ModeSymlink != 0 {
			return packSymlink(tw, project, path, name, filter, copyOutgoing, visited)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported link or special file: %s", path)
		}
		return packRegular(tw, root, project, path, name, rel, info)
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
	return buf.Bytes(), nil
}

func packRegular(tw projectWriter, root *os.Root, dir, path, name, rel string, info fs.FileInfo) error {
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
	return tw.copyFile(f, info)
}

func packSymlink(tw projectWriter, project, path, name string, filter workflow.ProjectFilter, copyOutgoing bool, visited map[string]bool) error {
	dest, err := os.Readlink(path)
	if err != nil {
		return err
	}
	if strings.ContainsAny(dest, "\\\r\n\x00") {
		return fmt.Errorf("unsupported link or special file: %s", path)
	}
	target := dest
	if dest != "" && !filepath.IsAbs(dest) {
		target = filepath.Join(filepath.Dir(path), dest)
	} else if dest == "" {
		target = filepath.Dir(path)
	}
	target = filepath.Clean(target)
	if insideDir(project, target) {
		link, err := filepath.Rel(filepath.Dir(path), target)
		if err != nil {
			return err
		}
		link = filepath.ToSlash(link)
		if link == "." {
			// Java Path.relativize of a directory to itself is empty.
			link = ""
		}
		if strings.ContainsAny(link, "\\\r\n") {
			return fmt.Errorf("unsupported link or special file: %s", path)
		}
		if stem, ok := strings.CutSuffix(name, ".dig"); ok && !strings.Contains(name, "/") {
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				if err := workflow.CheckArchiveWorkflow(project, stem); err != nil {
					return fmt.Errorf("Validating project failed: %s: %w", name, err)
				}
			}
		}
		return tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: link, Mode: 0777})
	}
	if !copyOutgoing {
		return fmt.Errorf("Invalid symbolic link: Given path '%s' is outside of project directory '%s'. Consider to add --copy-outgoing-symlinks option", target, project)
	}
	return copyOutgoingTarget(tw, project, path, name, filter, visited)
}

func copyOutgoingTarget(tw projectWriter, project, path, name string, filter workflow.ProjectFilter, visited map[string]bool) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		if !filter.Include(name, false) {
			return nil
		}
		return writeCopiedFile(tw, project, path, name, info)
	}
	if !info.IsDir() {
		return fmt.Errorf("unsupported link or special file: %s", path)
	}
	return copyOutgoingDir(tw, project, path, name, filter, visited)
}

func copyOutgoingDir(tw projectWriter, project, dir, name string, filter workflow.ProjectFilter, visited map[string]bool) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if visited[real] {
		return fmt.Errorf("unsupported link or special file: %s", dir)
	}
	visited[real] = true
	defer delete(visited, real)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		childPath := filepath.Join(dir, entry.Name())
		child := name + "/" + entry.Name()
		info, err := os.Lstat(childPath)
		if err != nil {
			return err
		}
		isDir := info.IsDir()
		if info.Mode()&os.ModeSymlink != 0 {
			followed, err := os.Stat(childPath)
			if err == nil {
				isDir = followed.IsDir()
			}
		}
		if !filter.Include(child, isDir) {
			continue
		}
		if !fs.ValidPath(child) || strings.ContainsAny(child, "\\\r\n") {
			return errors.New("invalid project archive path")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if err := packSymlink(tw, project, childPath, child, filter, true, visited); err != nil {
				return err
			}
			continue
		}
		if info.IsDir() {
			if err := copyOutgoingDir(tw, project, childPath, child, filter, visited); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported link or special file: %s", childPath)
		}
		if err := writeCopiedFile(tw, project, childPath, child, info); err != nil {
			return err
		}
	}
	return nil
}

func writeCopiedFile(tw projectWriter, project, path, name string, info fs.FileInfo) error {
	if _, ok := strings.CutSuffix(name, ".dig"); ok && !strings.Contains(name, "/") {
		if err := workflow.CheckCopiedArchiveWorkflow(project, name, path); err != nil {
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
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(real, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return tw.copyFile(f, info)
}

func insideDir(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

// Extract into a fresh private directory. No directory or file from an
// earlier task is reused. In-project symbolic links are restored, but later
// entries never write through them. A positive limit is the server upload
// bound. Zero skips that bound so a stored or downloaded revision can still
// open after the limit changes.
func workspace(data []byte) (string, error) {
	return workspaceLimit(data, 0)
}

func workspaceLimit(data []byte, limit int64) (string, error) {
	dir, err := os.MkdirTemp("", "digdag-workspace-")
	if err != nil {
		return "", err
	}
	if err := extract(bytes.NewReader(data), dir, limit); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func extract(src io.Reader, dir string, limit int64) error {
	var compressed io.Reader = src
	var compressedLeft *io.LimitedReader
	if limit > 0 {
		compressedLeft = &io.LimitedReader{R: src, N: limit + 1}
		compressed = compressedLeft
	}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	defer gz.Close()
	// Also bound decompression of tar headers, padding and trailing data.
	var body io.Reader = gz
	var tarLeft *io.LimitedReader
	if limit > 0 {
		tarLeft = &io.LimitedReader{R: gz, N: 4 * limit}
		body = tarLeft
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(body)
	remaining := limit
	for {
		h, err := tr.Next()
		if err == io.EOF {
			_, err = io.Copy(io.Discard, body) // verify the gzip checksum
			if limit > 0 && (tarLeft.N == 0 || compressedLeft.N == 0) {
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
		if h.Typeflag == tar.TypeSymlink {
			if err := extractSymlink(root, name, h.Linkname); err != nil {
				return err
			}
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return errors.New("unsupported link or special file in project archive")
		}
		if limit > 0 {
			if h.Size > limit {
				return errArchiveLimit
			}
			remaining -= h.Size
			if remaining < 0 {
				return errArchiveLimit
			}
		}
		if err := mkdirExtractParents(root, name); err != nil {
			return err
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|h.FileInfo().Mode()&0100)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
}

func extractSymlink(root *os.Root, name, link string) error {
	if filepath.IsAbs(link) || strings.ContainsAny(link, "\\\r\n\x00") {
		return errors.New("unsupported link or special file in project archive")
	}
	// Only the link's own parent directories are known to be real directories.
	// Cleaning a named component followed by ".." could erase a symlink hop.
	parents := strings.Count(name, "/")
	for part := range strings.SplitSeq(link, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			if parents == 0 {
				return fmt.Errorf("Archive includes an invalid symlink: %s -> %s", name, link)
			}
			parents--
		default:
			parents = 0
		}
	}
	if err := mkdirExtractParents(root, name); err != nil {
		return err
	}
	return root.Symlink(link, name)
}

func mkdirExtractParents(root *os.Root, name string) error {
	dir := path.Dir(name)
	if dir == "." {
		return nil
	}
	current := ""
	for _, part := range strings.Split(dir, "/") {
		if current == "" {
			current = part
		} else {
			current += "/" + part
		}
		info, err := root.Lstat(current)
		if os.IsNotExist(err) {
			if err := root.Mkdir(current, 0700); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("unsupported link or special file in project archive")
		}
	}
	return nil
}

func (s *server) archiveLimit() int64 {
	if s.settings.MaxArchiveSize > 0 {
		return s.settings.MaxArchiveSize
	}
	return archiveLimit
}
