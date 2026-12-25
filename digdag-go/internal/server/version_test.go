package server

import (
	"net/url"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func (f fixture) expectVersionCheck(t *testing.T, query string, upgrade, compatible bool) {
	t.Helper()
	got := decode[map[string]any](t, f.request("version/check?client="+query, nil), 200)
	if got["serverVersion"] != config.Version || got["upgradeRecommended"] != upgrade || got["apiCompatible"] != compatible {
		t.Fatalf("client=%s: %v, want upgrade=%t compatible=%t", query, got, upgrade, compatible)
	}
}

func TestVersionCheckWithoutThresholds(t *testing.T) {
	f := startFixture(t)
	f.expectVersionCheck(t, "0", false, true)
	f.expectVersionCheck(t, "2147483647.0-rc_1.2-build", false, true)
	decode[apiError](t, f.request("version/check", nil), 500)
	for _, v := range []string{"", "01", "10.02", "0..1", "-SNAPSHOT", "1-", "1-a+b", "1-ß", "1.2\n", "1.2147483648"} {
		got := decode[apiError](t, f.request("version/check?client="+url.QueryEscape(v), nil), 400)
		want := "Invalid version string: " + v
		if v == "1.2147483648" {
			want = "Too big version number: " + v
		}
		if got.Status != 400 || got.Message != want {
			t.Fatalf("client=%q: %+v, want %q", v, got, want)
		}
	}
}

func TestVersionPolicyAcrossRestart(t *testing.T) {
	const upgrade = "server.client-version-check.upgrade-recommended-if-older="
	const incompatible = "server.client-version-check.api-incompatible-if-older="
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", upgrade+"3\n"+incompatible+"4.0.0\n")
	dir := t.TempDir()
	open := func(in config.Inputs, use func(fixture)) {
		t.Helper()
		settings, err := in.Load("server")
		if err != nil {
			t.Fatal(err)
		}
		settings.DatabaseDir = dir
		withStore(t, settings, use)
	}
	// VersionIT cutoffs. The first value wins when the query repeats client.
	in := config.Inputs{Properties: []string{upgrade + "4.5.0"}}
	open(in, func(f fixture) {
		f.push(t, "demo", "v1", "+task: {echo>: ready}\n")
		if got := decode[map[string]string](t, f.request("version", nil), 200); got["version"] != config.Version {
			t.Fatalf("server version: %v", got)
		}
		f.expectVersionCheck(t, "3.9&client=4.5", true, false)
		f.expectVersionCheck(t, "4.0.0-rc1", true, false)
		f.expectVersionCheck(t, "4", true, true)
		f.expectVersionCheck(t, "4.4.3", true, true)
		f.expectVersionCheck(t, "4.5.0-go", true, true)
		f.expectVersionCheck(t, "4.5&client=3.9", false, true)
		f.expectVersionCheck(t, "4.5.0.0", false, true)
		f.expectVersionCheck(t, "4.10", false, true)
	})
	// A stricter API threshold must not implicitly recommend an upgrade.
	in.ConfigPath = localFile(t, t.TempDir(), "config", upgrade+"4.5.0-SNAPSHOT\n"+incompatible+"4.5-rc2\n")
	open(in, func(f fixture) {
		f.expectVersionCheck(t, "4.5-SNAPSHOT", false, false)
		f.expectVersionCheck(t, "4.5.0-rc10", false, false)
		f.expectVersionCheck(t, "4.5-rc2", false, true)
		f.expectVersionCheck(t, "4.5", false, true)
	})
	for _, bad := range []string{upgrade + "PRIVATE_VALUE", incompatible, incompatible + "2147483648"} {
		key, _, _ := strings.Cut(bad, "=")
		open(config.Inputs{Properties: []string{bad}}, func(f fixture) {
			for _, path := range []string{"version", "version/check?client=4"} {
				got := decode[apiError](t, f.request(path, nil), 500)
				if !strings.Contains(got.Message, key) || strings.Contains(got.Message, "PRIVATE_VALUE") {
					t.Fatalf("%s: %v", path, got)
				}
			}
			if p := decode[projectInfo](t, f.request("projects/1", nil), 200); p.Name != "demo" {
				t.Fatalf("lost project on policy change: %+v", p)
			}
		})
	}
}
