package server

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

func TestObjectStorageDNS(t *testing.T) {
	public := netip.MustParseAddr("8.8.8.8")
	for _, raw := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "::1", "::ffff:10.0.0.1", "fd00::1", "2001:db8::1", "8.8.4.4"} {
		ips, err := objectIPs(t.Context(), "bucket.example", func(_ context.Context, network, host string) ([]netip.Addr, error) {
			if network != "ip" || host != "bucket.example." {
				t.Fatalf("unqualified lookup: %s %s", network, host)
			}
			return []netip.Addr{public, netip.MustParseAddr(raw)}, nil
		})
		if raw == "8.8.4.4" {
			if err != nil || len(ips) != 2 || ips[0] != public {
				t.Fatalf("lost validated peers: %v %v", ips, err)
			}
		} else if err == nil || len(ips) != 0 {
			t.Errorf("accepted mixed DNS answer including %s", raw)
		}
	}
}

// x509.SetFallbackRoots is process-wide and can only be called once.
func cloudTLSChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv("DIGDAG_TEST_STORAGE_CHILD") == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "DIGDAG_TEST_STORAGE_CHILD=1", "GODEBUG=x509usefallbackroots=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cloud TLS: %v\n%s", err, out)
		}
		return false
	}
	return true
}

func TestObjectStorageTLSAndRecovery(t *testing.T) {
	if !cloudTLSChild(t) {
		return
	}
	trap := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("storage followed a redirect or used the proxy") }))
	defer trap.Close()
	t.Setenv("HTTPS_PROXY", trap.URL)
	var requests, grants, heads atomic.Int32
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			grants.Add(1)
			io.WriteString(w, `{"access_token":"PRIVATE-bearer","expires_in":3600,"token_type":"Bearer"}`)
		case "/storage/v1/b/fixture/o/dir/file":
			if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer PRIVATE-bearer" {
				t.Error("missing metadata authorization")
			}
			if requests.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			io.WriteString(w, `{"bucket":"fixture","name":"dir/file","size":"3"}`)
		case "/fixture/ready":
			if r.Method != "HEAD" || !strings.Contains(r.Header.Get("Authorization"), "/us-west-2/s3/aws4_request") {
				t.Error("wrong S3 method or signing region")
			}
			if heads.Add(1) == 1 {
				w.WriteHeader(429)
				return
			}
			w.Header().Set("Content-Length", "4")
		case "/fixture/reflect":
			w.Header().Set("X-Amz-Meta-Leak", r.Header.Get("Authorization"))
		default:
			http.Redirect(w, r, trap.URL+"/PRIVATE", http.StatusTemporaryRedirect)
		}
	}))
	defer front.Close()
	store, err := openS3(&config.ObjectStorage{Endpoint: front.URL, Bucket: "fixture", AccessKey: "test", SecretKey: "PRIVATE"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.get("redirect"); err == nil || !strings.Contains(err.Error(), "download failed") || strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("accepted untrusted issuer: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(front.Certificate())
	x509.SetFallbackRoots(roots)
	if err := store.put("redirect", []byte("archive")); err == nil || !strings.Contains(err.Error(), "HTTP 307") || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("unsafe redirect: %v", err)
	}

	settings := directorySettings(t)
	settings.GCSWait, settings.S3Wait = front.URL, front.URL
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	settings.MaxTaskThreads = 1
	cred, _ := gcsTestCredentials(t)
	out := filepath.Join(t.TempDir(), "trace")
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "v1", fmt.Sprintf(`_export:
  gcs_wait: {last_object: {old: stale}, sibling: kept}
+fetch: {gcs_wait>: 'gs://fixture/dir/file'}
+head: {s3_wait>: fixture/ready, region: us-west-2}
+read:
  sh>: echo '${gcs_wait.last_object.metadata.size} ${typeof gcs_wait.last_object.old} ${gcs_wait.sibling} ${s3.last_object.metadata["Content-Length"]}' >> %q
`, out))
		for key, value := range map[string]string{"gcp.credential": string(cred), "aws.access_key_id": "test", "aws.secret_access_key": "PRIVATE-secret"} {
			data, _ := json.Marshal(map[string]string{"value": value})
			decode[secretInfo](t, f.request("projects/1/secrets/"+key, data), 200)
		}
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
		checkEffects(t, out, "3 undefined kept 4\n")
		if requests.Load() != 2 || grants.Load() != 2 || heads.Load() != 2 {
			t.Fatal("each transient read must retry with fresh project authorization")
		}
		params := &config.Object{}
		params.Set("_command", "fixture/reflect")
		if value, next, err := f.s.metadata(t.Context(), "1", params, run.PollState{}); value != nil || next != nil || err == nil || strings.Contains(err.Error(), "Credential=") {
			t.Fatal("reflected authorization entered task results")
		}
	})
	journal, err := os.ReadFile(filepath.Join(settings.DatabaseDir, logName))
	if err != nil || bytes.Contains(journal, []byte("PRIVATE")) || bytes.Contains(journal, []byte("signer@example.invalid")) {
		t.Fatal("missing or unprotected history")
	}
	cut := forkHistory(t, settings, func(c change) bool {
		return c.Task != nil && c.Task.Event.Poll != nil && c.Task.Event.Poll.Transient == 1
	})
	for _, field := range []string{"gcs", "s3", "logs"} {
		changed := cut
		switch field {
		case "gcs":
			changed.GCSWait = ""
		case "s3":
			changed.S3Wait = "https://other.example"
		case "logs":
			changed.Logs = &config.ObjectStorage{Provider: "gcs", Endpoint: front.URL, Bucket: "fixture", CredentialsContent: string(cred)}
		}
		refuseStore(t, changed, "service endpoint policy")
	}
	for range 2 {
		withStore(t, cut, func(f fixture) {
			f.finished(t, a, true)
			checkEffects(t, out, "3 undefined kept 4\n3 undefined kept 4\n")
			if requests.Load() != 3 || grants.Load() != 3 || heads.Load() != 3 {
				t.Fatal("poll replay lost or repeated an exchange")
			}
		})
	}
}

func TestObjectStorageUploadFailure(t *testing.T) {
	for _, kind := range []string{"s3", "gcs"} {
		t.Run(kind, func(t *testing.T) {
			f := startFixture(t)
			f.push(t, "demo", "original", "+first: {echo>: original}\n")
			var writes atomic.Int32
			deny := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writes.Add(1)
				http.Error(w, "PRIVATE "+r.Header.Get("Authorization"), http.StatusForbidden)
			})
			f.s.archiveKind = kind
			if kind == "gcs" {
				f.s.archiveStore = gcsDataStore(t, deny)
			} else {
				srv := httptest.NewServer(deny)
				defer srv.Close()
				store, err := openS3(&config.ObjectStorage{Endpoint: srv.URL, Bucket: "fixture", AccessKey: "test", SecretKey: "test"})
				if err != nil {
					t.Fatal(err)
				}
				f.s.archiveStore = store
			}
			dir := t.TempDir()
			localFile(t, dir, "job.dig", "+next: {echo>: unpublished}\n")
			data, err := pack(dir)
			if err != nil {
				t.Fatal(err)
			}
			w := f.request("projects?project=demo&revision=next", data)
			if w.Code != http.StatusInternalServerError || writes.Load() != 1 || strings.Contains(w.Body.String(), "PRIVATE") {
				t.Fatalf("storage denial: HTTP %d, writes %d", w.Code, writes.Load())
			}
			project := decode[projectInfo](t, f.request("projects/1", nil), 200)
			if project.Revision != "original" || f.request("projects/1/archive?revision=next", nil).Code != 404 {
				t.Fatal("failed upload published a revision")
			}
		})
	}
}

func TestObjectStorageUntrustedListing(t *testing.T) {
	for _, reply := range []string{
		`<Error><Message>private</Message></Error>`,
		`<ListBucketResult><Contents><Key>other/file</Key></Contents></ListBucketResult>`,
		`<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, reply) }))
		store, err := openS3(&config.ObjectStorage{Endpoint: srv.URL, Bucket: "fixture", AccessKey: "test", SecretKey: "test"})
		if err != nil {
			t.Fatal(err)
		}
		objects, err := store.list("logs/")
		srv.Close()
		if objects != nil || err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("unsafe list: %v, %v", objects, err)
		}
	}
}
