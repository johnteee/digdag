package workflow

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

func TestLoadProjectFollowsWorkflowSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "real.dig"), []byte("+t: {echo>: hi}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.dig", filepath.Join(dir, "job.dig")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.dig", filepath.Join(dir, "gone.dig")); err != nil {
		t.Fatal(err)
	}
	flows, err := LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(flows) != 2 || flows[0].Name != "job" && flows[1].Name != "job" {
		t.Fatalf("symlink workflow was skipped: %v", flows)
	}
}

func TestRestoreKeepsStoredHostZones(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("timezone: EST\n+show: {echo>: hi}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProject(dir); err == nil {
		t.Fatal("new publication accepted EST")
	}
	if _, err := LoadStoredProject(dir); err != nil {
		t.Fatalf("stored live files rejected EST: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("bad: [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStoredProject(dir); err == nil {
		t.Fatal("stored live files accepted malformed YAML")
	}
	if err := os.WriteFile(filepath.Join(dir, "job.dig"), []byte("timezone: EST\n+show: {echo>: hi}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	flows, err := RestoreProject(dir)
	if err != nil || len(flows) != 1 {
		t.Fatalf("restore project: %v %#v", err, flows)
	}
	host, err := time.LoadLocation("EST")
	if err != nil {
		t.Fatal(err)
	}
	july := time.Date(2016, 7, 1, 12, 0, 0, 0, time.UTC)
	_, got := july.In(flows[0].Location).Zone()
	_, want := july.In(host).Zone()
	if flows[0].Location.String() != "EST" || got != want {
		t.Fatalf("restored %s offset %d, want EST %d", flows[0].Location, got, want)
	}
	root, err := config.LoadProjectFile(dir, "job.dig")
	if err != nil {
		t.Fatal(err)
	}
	w, err := RestoreDefinition("job", "EST", root.Without("timezone"))
	if err != nil || w.Location.String() != "EST" {
		t.Fatalf("restore definition: %v %+v", err, w)
	}
	if _, err := schedule.Location("EST"); err == nil {
		t.Fatal("strict location accepted EST")
	}
	if err := os.WriteFile(filepath.Join(dir, "other.dig"), []byte("timezone: ROC\n+x: {echo>: no}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreProject(dir); err != nil {
		t.Fatalf("restore other-file ROC: %v", err)
	}
	if _, err := LoadProject(dir); err == nil {
		t.Fatal("new publication accepted other-file ROC")
	}
}

func TestCallTimezoneDependsOnStoredFlag(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "helper.dig"), []byte("timezone: EST\n+show: {echo>: hi}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	params := &config.Object{}
	params.Set("_command", "sub/helper")
	if _, err := Call(dir, "", params); err == nil {
		t.Fatal("new call accepted nested EST")
	}
	if _, err := time.LoadLocation("EST"); err != nil {
		if _, storedErr := CallStored(dir, "", params); storedErr == nil {
			t.Fatal("stored call succeeded without a host EST zone")
		}
		return
	}
	if _, err := CallStored(dir, "", params); err != nil {
		t.Fatalf("stored call rejected nested EST: %v", err)
	}
}
