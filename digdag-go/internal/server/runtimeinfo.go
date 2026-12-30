package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// writeRuntimeInfo records the bound API address in Java's JSON shape.
// Unlike Java, the path must be a single-link regular file: a symlink or
// hard link is refused so the write cannot replace another file.
func writeRuntimeInfo(path string, addr net.Addr) error {
	host, portText, err := net.SplitHostPort(addr.String())
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return err
	}
	hostJSON, err := json.Marshal(host)
	if err != nil {
		return err
	}
	body := fmt.Sprintf(`{"local_addresses":[{"host":%s,"port":%d}],"local_admin_addresses":[]}`, hostJSON, port)

	f, err := openOutputFile(path, 0, 0644)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return err
	}
	_, err = f.WriteString(body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// OpenProcessLog applies the runtime-info exclusions before creating a file.
// The process log also has to stay separate from the runtime info itself,
// command inputs and output, and local secrets and resume state.
func OpenProcessLog(path string, settings config.Settings, protected ...string) (*os.File, error) {
	file, err := runtimeInfoTarget(path, settings)
	if err != nil {
		return nil, err
	}
	if settings.RuntimeInfo != "" {
		target, err := resolvedRuntimeFile(settings.RuntimeInfo)
		if err != nil {
			return nil, errors.New("cannot resolve runtime info path")
		}
		protected = append(protected, target)
	}
	for _, name := range protected {
		if name == "" {
			continue
		}
		if err := separateDirs(file, name); err != nil {
			return nil, errors.New("log file conflicts with a protected path")
		}
	}
	return openOutputFile(file, os.O_APPEND, 0600)
}

// Never truncate or append until the opened file's identity is known.
func openOutputFile(path string, flags int, mode os.FileMode) (*os.File, error) {
	info, err := os.Lstat(path)
	switch {
	case os.IsNotExist(err):
		flags |= os.O_CREATE | os.O_EXCL
		info = nil
	case err != nil:
		return nil, err
	case !regularRuntimeFile(info):
		return nil, errors.New("output requires a regular file, not a link")
	}
	f, err := os.OpenFile(path, flags|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, mode)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !regularRuntimeFile(opened) || info != nil && !os.SameFile(info, opened) {
		f.Close()
		return nil, errors.New("output file changed while opening it")
	}
	return f, nil
}

func regularRuntimeFile(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

// History is already open when Serve writes runtime info. A path inside the
// store, logs or scheduler project would truncate the journal or leave a
// file that the next directory.open rejects. Resolve the original parent
// before Abs/Clean: filepath.Abs collapses alias/../db to db, while the
// kernel follows the symlink first. Serve writes the returned path.
func runtimeInfoTarget(path string, settings config.Settings) (string, error) {
	if path == "" {
		return "", nil
	}
	file, err := resolvedRuntimeFile(path)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(file); err == nil {
		for _, private := range settings.PrivateFiles {
			if os.SameFile(info, private) {
				return "", errors.New("runtime info would overwrite the active credential file")
			}
		}
	}
	// A file in place of a not-yet-created parent also blocks startup.
	target := strings.ToLower(file) + "/"
	dirs := []string{historyDir(settings), settings.TaskLog, settings.AccessLog}
	if settings.Scheduler != nil {
		dirs = append(dirs, settings.Scheduler.Dir)
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		root, err := resolvedDir(dir)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(target, root) || strings.HasPrefix(root, target) {
			return "", errors.New("output path conflicts with server storage")
		}
	}
	return file, nil
}

func runtimeInfoOutside(path string, settings config.Settings) error {
	_, err := runtimeInfoTarget(path, settings)
	return err
}

func resolvedRuntimeFile(path string) (string, error) {
	parent, base := filepath.Split(path)
	if base == "" || base == "." || base == ".." {
		return "", errors.New("runtime info path requires a file name")
	}
	// Resolve aliases in the working directory too (e.g. /var on macOS).
	// Join/Abs would collapse alias/.. before following the symlink.
	if !filepath.IsAbs(parent) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		parent = cwd + "/" + parent
	}
	dir, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, base), nil
}
