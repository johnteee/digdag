package server

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func (f fixture) remove(path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("DELETE", "http://127.0.0.1/api/"+path, nil)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

func (f fixture) secretKeys(t *testing.T, project string) []string {
	t.Helper()
	var keys []string
	for _, row := range decode[struct{ Secrets []map[string]any }](t, f.request("projects/"+project+"/secrets", nil), 200).Secrets {
		if len(row) != 1 {
			t.Fatalf("listed more than a key: %v", row)
		}
		keys = append(keys, row["key"].(string))
	}
	return keys
}

func TestProjectSecretsAPI(t *testing.T) {
	settings := directorySettings(t)
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	value := "PRIVATE_" + rand.Text()
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", "+t: {sh>: 'true'}\n")
		put := func(key, body string, status int) {
			t.Helper()
			w := f.request("projects/1/secrets/"+key, []byte(body))
			if status != 200 {
				decode[apiError](t, w, status)
				return
			}
			if got := decode[secretInfo](t, w, 200); got != (secretInfo{key, ref{"1", "demo"}}) {
				t.Fatalf("PUT %s: %+v", key, got)
			}
		}
		put("zeta", `{"value":"`+value+`"}`, 200)
		put("alpha", `{"value":"a"}`, 200)
		put("empty", `{"value":""}`, 200)
		put("multi", `{"value":"line1\nline2"}`, 200)
		put("mail.debug", `{"value":"true"}`, 200)
		put("exact", `{"value":"`+strings.Repeat("y", 16<<10)+`"}`, 200)
		for key, body := range map[string]string{
			"a..b": `{"value":"x"}`, "a%2Fb": `{"value":"x"}`, "my_key_": `{"value":"x"}`,
			"big": `{"value":"` + strings.Repeat("x", 16<<10+1) + `"}`, "nul": `{"value":"a\u0000b"}`,
			"missing": `{}`, "null": `{"value":null}`, "number": `{"value":5}`,
			"pg.password": `{"value":"a\nb"}`, "mail.password": `{"value":""}`,
		} {
			put(key, body, 400)
		}
		decode[apiError](t, f.request("projects/9/secrets", nil), 404)
		decode[apiError](t, f.request("projects/9/secrets/key", []byte(`{"value":"x"}`)), 404)
		decode[apiError](t, f.remove("projects/9/secrets/key"), 404)
		decode[apiError](t, f.remove("projects/1/secrets/a..b"), 400)
		if keys := f.secretKeys(t, "1"); !slices.Equal(keys, []string{"alpha", "empty", "exact", "mail.debug", "multi", "zeta"}) {
			t.Fatalf("keys: %v", keys)
		}
		for _, key := range []string{"alpha", "never-set"} {
			if got := decode[secretInfo](t, f.remove("projects/1/secrets/"+key), 200); got.Key != key || got.Project.Name != "demo" {
				t.Fatalf("DELETE %s: %+v", key, got)
			}
		}
	})
	withStore(t, settings, func(f fixture) {
		if keys := f.secretKeys(t, "1"); !slices.Equal(keys, []string{"empty", "exact", "mail.debug", "multi", "zeta"}) {
			t.Fatalf("replayed keys: %v", keys)
		}
	})
	data, err := os.ReadFile(filepath.Join(settings.DatabaseDir, logName))
	if err != nil || bytes.Contains(data, []byte(value)) {
		t.Fatal("history contains a plaintext secret")
	}
	// A deletion cannot be replayed without the sealed records it removes.
	settings.EncryptionKey = ""
	refuseStore(t, settings, "digdag.secret-encryption-key")
}

// SecretsIT.testUseProjectSecret and verifyAccessIsGrantedToUserSecretTemplateKeys
// on the server, including a require> child in another project.
func TestProjectSecretsInAttempts(t *testing.T) {
	settings := directorySettings(t)
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	out := t.TempDir()
	value, symbols, other := "PRIVATE_"+rand.Text(), "!#$%*+-=?@^_$", "PRIVATE_OTHER_"+rand.Text()
	var failed attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "other", "v1", "+child:\n  _env: {V: '${secret:key1}'}\n  sh>: echo \"$V\" > ${outdir}/child\n")
		workflow := f.push(t, "demo", "v1", `+env:
  _env: {FOO: '${secret:key1}'}
  sh>: echo "$FOO" > ${outdir}/env
+param:
  _env: {VALUE: '${secret:${secret_key}}'}
  sh>: echo "$VALUE" > ${outdir}/param
+script:
  sh>: echo '${secret:foo} ${secret:nested.bar}' > ${outdir}/script
+dep:
  require>: job
  project_name: other
  params: {outdir: '${outdir}'}
`)
		for key, v := range map[string]string{"key1": value, "key2": symbols, "foo": "foo_value", "nested.bar": "bar_value"} {
			decode[secretInfo](t, f.request("projects/2/secrets/"+key, []byte(fmt.Sprintf(`{"value":%q}`, v))), 200)
		}
		decode[secretInfo](t, f.request("projects/1/secrets/key1", []byte(fmt.Sprintf(`{"value":%q}`, other))), 200)
		start := func(day string) attemptInfo {
			body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-%sT00:00:00Z","params":{"outdir":%q,"secret_key":"key2"}}`, workflow, day, out)
			return decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		}
		a := start("01")
		f.finished(t, a, true)
		checkEffects(t, filepath.Join(out, "env"), value+"\n")
		checkEffects(t, filepath.Join(out, "param"), symbols+"\n")
		checkEffects(t, filepath.Join(out, "script"), "foo_value bar_value\n")
		checkEffects(t, filepath.Join(out, "child"), other+"\n")
		decode[secretInfo](t, f.remove("projects/2/secrets/key1"), 200)
		failed = start("02")
		f.finished(t, failed, false)
	})
	withStore(t, settings, func(f fixture) {
		rows := f.request("attempts/"+string(failed.ID)+"/tasks", nil).Body.String()
		if !strings.Contains(rows, "Secret not found for key: 'key1'") || strings.Contains(rows, value) || strings.Contains(rows, other) {
			t.Fatalf("unexpected task history: %s", rows)
		}
	})
	data, err := os.ReadFile(filepath.Join(settings.DatabaseDir, logName))
	if err != nil || bytes.Contains(data, []byte(value)) || bytes.Contains(data, []byte(other)) {
		t.Fatal("history contains a plaintext secret")
	}
}

// s3_wait> never reads remapped credentials: a mount for aws.* fails the
// task before any request.
func TestCredentialMountRejected(t *testing.T) {
	settings := directorySettings(t)
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	withStore(t, settings, func(f fixture) {
		workflow := f.push(t, "demo", "v1", "+t:\n  _secrets: {aws: other}\n  s3_wait>: bucket/key\n")
		body := fmt.Sprintf(`{"workflowId":%q,"sessionTime":"2016-01-01T00:00:00Z","params":{}}`, workflow)
		a := decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		f.finished(t, a, false)
		if rows := f.request("attempts/"+string(a.ID)+"/tasks", nil).Body.String(); !strings.Contains(rows, "does not support _secrets mounts for aws.* secrets") {
			t.Fatal(rows)
		}
	})
}

// The Go CLI against the Go API: one request per key, keys on stdout.
func TestSecretsClient(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "v1", "+t: {sh>: 'true'}\n")
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	settings := config.Settings{Endpoint: ts.URL}
	run := func(o Command, project string) (string, string, error) {
		t.Helper()
		dir := t.TempDir()
		stdout, _ := os.Create(filepath.Join(dir, "out"))
		stderr, _ := os.Create(filepath.Join(dir, "err"))
		prevOut, prevErr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = stdout, stderr
		err := o.Execute("secrets", []string{project}, settings)
		os.Stdout, os.Stderr = prevOut, prevErr
		stdout.Close()
		stderr.Close()
		a, _ := os.ReadFile(stdout.Name())
		b, _ := os.ReadFile(stderr.Name())
		return string(a), string(b), err
	}
	set := Command{ReadSecrets: func() ([]Secret, []string, error) {
		return []Secret{{"key1", "PRIVATE_ONE"}, {"nested.bar", "line\n"}}, nil, nil
	}}
	if _, stderr, err := run(set, "demo"); err != nil ||
		stderr != "Secret 'key1' set\nSecret 'nested.bar' set\n" {
		t.Fatalf("set: %v %q", err, stderr)
	}
	if out, _, err := run(Command{}, "demo"); err != nil || out != "key1\nnested.bar\n" {
		t.Fatalf("list: %v %q", err, out)
	}
	del := Command{ReadSecrets: func() ([]Secret, []string, error) {
		return nil, []string{"key1", "absent"}, nil
	}}
	if _, stderr, err := run(del, "demo"); err != nil ||
		stderr != "Secret 'key1' deleted\nSecret 'absent' deleted\n" {
		t.Fatalf("delete: %v %q", err, stderr)
	}
	if _, _, err := run(Command{}, "missing"); err == nil || !strings.Contains(err.Error(), "project not found: missing") {
		t.Fatalf("expected a missing project: %v", err)
	}
	if keys := f.secretKeys(t, "1"); !slices.Equal(keys, []string{"nested.bar"}) {
		t.Fatalf("keys: %v", keys)
	}
}
