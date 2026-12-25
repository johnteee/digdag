package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSecretValidation(t *testing.T) {
	for _, key := range []string{"a", "A", "a1", "a-b", "a_b", "nested.bar", "pg.password", strings.Repeat("k", 255)} {
		if !ValidSecretKey(key) {
			t.Errorf("rejected %q", key)
		}
	}
	for _, key := range []string{"", "1a", "a_", "a-", "a..b", ".a", "a.", "a/b", "a b", "a*", strings.Repeat("k", 256)} {
		if ValidSecretKey(key) {
			t.Errorf("accepted %q", key)
		}
	}
	if !ValidSecretValue("") || !ValidSecretValue(strings.Repeat("y", 16<<10)) || ValidSecretValue(strings.Repeat("y", 16<<10+1)) || ValidSecretValue("\xff") {
		t.Error("wrong value limits")
	}
}

func TestLocalSecretsLookup(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	for name, text := range map[string]string{"file": "from file", "both": "file", "big": strings.Repeat("x", 16<<10+1), "binary": "\xff", outside: "linked"} {
		path := name
		if !filepath.IsAbs(name) {
			path = filepath.Join(dir, name)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	l := &LocalSecrets{Properties: map[string]string{"both": "property", "my_key_": "any name"}, Dir: dir}
	for key, want := range map[string]string{"file": "from file", "both": "property", "my_key_": "any name", "link": "linked"} {
		if got, ok, err := l.Get(key); err != nil || !ok || got != want {
			t.Errorf("%s: %q %v %v", key, got, ok, err)
		}
	}
	// Only valid keys name files: never a path below or outside the store.
	for _, key := range []string{"absent", "../outside", outside, "folder/x"} {
		if _, ok, err := l.Get(key); ok || err != nil {
			t.Errorf("%s: %v %v", key, ok, err)
		}
	}
	for _, key := range []string{"big", "binary", "folder", "fifo"} {
		if _, _, err := l.Get(key); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s: %v", key, err)
		}
	}
	var none *LocalSecrets
	if _, ok, err := none.Get("file"); ok || err != nil {
		t.Error("no store must have no secrets")
	}
}
