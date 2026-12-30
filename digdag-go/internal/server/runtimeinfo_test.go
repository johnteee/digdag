package server

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestRuntimeInfoMatchesJavaShape(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	path := filepath.Join(t.TempDir(), "runtime-info")
	if err := os.WriteFile(path, []byte(strings.Repeat("OLD_PADDED_DATA_", 20)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeRuntimeInfo(path, ln.Addr()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, portText, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"local_addresses":[{"host":"127.0.0.1","port":` + portText + `}],"local_admin_addresses":[]}`
	if string(data) != want {
		t.Fatalf("runtime info %s, want %s", data, want)
	}
	var got struct {
		Local []struct {
			Host string `json:"host"`
			Port int    `json:"port"`
		} `json:"local_addresses"`
		Admin []any `json:"local_admin_addresses"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Local) != 1 || got.Local[0].Host != "127.0.0.1" || strconv.Itoa(got.Local[0].Port) != portText || len(got.Admin) != 0 {
		t.Fatalf("runtime info %s, listen %s", data, ln.Addr())
	}
}

func TestRuntimeInfoLeavesLinksUntouched(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dir := t.TempDir()
	canary := filepath.Join(dir, "canary")
	want := strings.Repeat("CANARY_PADDED_", 20)
	if err := os.WriteFile(canary, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "runtime-info")
	if err := os.Symlink(canary, link); err != nil {
		t.Fatal(err)
	}
	if err := writeRuntimeInfo(link, ln.Addr()); err == nil {
		t.Fatal("wrote runtime info through a symlink")
	}
	got, err := os.ReadFile(canary)
	if err != nil || string(got) != want {
		t.Fatalf("symlink target changed: %q %v", got, err)
	}

	hard := filepath.Join(dir, "hard-info")
	if err := os.Link(canary, hard); err != nil {
		t.Fatal(err)
	}
	if err := writeRuntimeInfo(hard, ln.Addr()); err == nil {
		t.Fatal("wrote runtime info through a hard link")
	}
	got, err = os.ReadFile(canary)
	if err != nil || string(got) != want {
		t.Fatalf("hard link target changed: %q %v", got, err)
	}
}

func TestRuntimeInfoRefusesDirectoryAndMissingParent(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dir := t.TempDir()
	asDir := filepath.Join(dir, "runtime-info")
	if err := os.Mkdir(asDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(asDir, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRuntimeInfo(asDir, ln.Addr()); err == nil {
		t.Fatal("replaced a directory with runtime info")
	}
	got, err := os.ReadFile(sentinel)
	if err != nil || string(got) != "keep\n" {
		t.Fatalf("directory sentinel changed: %q %v", got, err)
	}
	missing := filepath.Join(dir, "missing", "runtime-info")
	if err := writeRuntimeInfo(missing, ln.Addr()); err == nil {
		t.Fatal("created a missing runtime info parent")
	}
	if _, err := os.Stat(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
		t.Fatalf("created parent directory: %v", err)
	}
}

func TestRuntimeInfoOutsideStorage(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(root, "db")
	logs := filepath.Join(root, "logs")
	access := filepath.Join(root, "access")
	project := filepath.Join(root, "project")
	for _, dir := range []string{db, logs, access, project} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(db, alias); err != nil {
		t.Fatal(err)
	}
	settings := config.Settings{
		DatabaseDir: db,
		TaskLog:     logs,
		AccessLog:   access,
		Scheduler:   &config.Scheduler{Dir: project},
	}
	for _, path := range []string{
		filepath.Join(db, "info"),
		filepath.Join(db, "digdag-go-v1.log"),
		filepath.Join(alias, "info"),
		filepath.Join(logs, "info"),
		filepath.Join(access, "info"),
		filepath.Join(project, "info"),
		db,
	} {
		if err := runtimeInfoOutside(path, settings); err == nil {
			t.Fatalf("allowed runtime info inside storage: %s", path)
		}
	}
	sqlite := config.Settings{Database: map[string]string{"type": "sqlite", "path": db}}
	if err := runtimeInfoOutside(filepath.Join(alias, sqliteName), sqlite); err == nil {
		t.Fatal("allowed runtime info to overwrite SQLite through an alias")
	}
	if err := runtimeInfoOutside(filepath.Join(root, "runtime-info"), settings); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "db2"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := runtimeInfoOutside(filepath.Join(root, "db2", "info"), settings); err != nil {
		t.Fatal(err)
	}

	// filepath.Join and filepath.Abs clean `..` before the kernel would.
	// alias/../db/info must follow alias -> data/other, then into data/db.
	data := filepath.Join(root, "data")
	other := filepath.Join(data, "other")
	nestedDB := filepath.Join(data, "db")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(nestedDB, 0o700); err != nil {
		t.Fatal(err)
	}
	dotAlias := filepath.Join(root, "dot-alias")
	if err := os.Symlink(filepath.Join("data", "other"), dotAlias); err != nil {
		t.Fatal(err)
	}
	nested := settings
	nested.DatabaseDir = nestedDB
	inside := dotAlias + "/../db/info"
	if err := runtimeInfoOutside(inside, nested); err == nil {
		t.Fatalf("allowed runtime info through parent .. : %s", inside)
	}
	outside := dotAlias + "/../runtime-info"
	if err := runtimeInfoOutside(outside, nested); err != nil {
		t.Fatal(err)
	}
}
