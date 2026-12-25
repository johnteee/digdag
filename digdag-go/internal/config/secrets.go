package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"unicode/utf8"
)

// SecretValidation in digdag-client: dotted segments, at most 255 characters,
// and values up to 16 KiB of UTF-8.
var secretKey = regexp.MustCompile(`^([a-zA-Z]|[a-zA-Z][a-zA-Z0-9_\-]*[a-zA-Z0-9])(\.([a-zA-Z]|[a-zA-Z][a-zA-Z0-9_\-]*[a-zA-Z0-9]))*$`)

const MaxSecretValue = 16 << 10

func ValidSecretKey(key string) bool {
	return len(key) <= 255 && secretKey.MatchString(key)
}

func ValidSecretValue(value string) bool {
	return len(value) <= MaxSecretValue && utf8.ValidString(value)
}

// ConfigHome is ConfigUtil.digdagConfigHome: the parent of the default
// config file and of the local secrets directory.
func ConfigHome() string {
	if home, ok := os.LookupEnv("DIGDAG_CONFIG_HOME"); ok {
		return home
	}
	base, ok := os.LookupEnv("XDG_CONFIG_HOME")
	if !ok {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(base, "digdag")
}

func SecretsDir() string { return filepath.Join(ConfigHome(), "secrets") }

// LocalSecrets is LocalSecretStoreManager for run: secrets.* properties
// first, then one file per key. Unlike Java, a file key must be a valid
// secret key, so a reference can never name a path outside the directory.
type LocalSecrets struct {
	Properties map[string]string
	Dir        string
}

func (l *LocalSecrets) Get(key string) (string, bool, error) {
	if l == nil {
		return "", false, nil
	}
	if value, ok := l.Properties[key]; ok {
		return value, true, nil
	}
	if !ValidSecretKey(key) {
		return "", false, nil
	}
	// Never block on a FIFO; require a regular file after following links.
	f, err := os.OpenFile(filepath.Join(l.Dir, key), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cannot read local secret '%s'", key)
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("local secret '%s' is not a regular file", key)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSecretValue+1))
	if err != nil {
		return "", false, fmt.Errorf("cannot read local secret '%s'", key)
	}
	if !ValidSecretValue(string(data)) {
		return "", false, fmt.Errorf("local secret '%s' must be UTF-8 text of at most 16 KiB", key)
	}
	return string(data), true, nil
}

// ListLocalSecrets returns valid keys in name order. A missing directory
// has no secrets.
func ListLocalSecrets(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if ValidSecretKey(e.Name()) && (e.Type().IsRegular() || e.Type()&os.ModeSymlink != 0) {
			keys = append(keys, e.Name())
		}
	}
	return keys, nil
}

// SetLocalSecret replaces the file atomically with mode 0600. A temporary
// name starts with a dot, which is never a valid key.
func SetLocalSecret(dir, key, value string) error {
	if !ValidSecretKey(key) {
		return fmt.Errorf("Invalid secret key: %s", key)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	var suffix [8]byte
	rand.Read(suffix[:])
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%x.tmp", key, suffix))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, value)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, key))
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// DeleteLocalSecret ignores a missing file, like Files.deleteIfExists.
func DeleteLocalSecret(dir, key string) error {
	if !ValidSecretKey(key) {
		return fmt.Errorf("Invalid secret key: %s", key)
	}
	err := os.Remove(filepath.Join(dir, key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
