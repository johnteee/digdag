package server

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func gcsDataStore(t *testing.T, objects http.HandlerFunc) *gcsStore {
	t.Helper()
	credentials, _ := gcsTestCredentials(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing GCS authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		objects(w, r)
	}))
	t.Cleanup(srv.Close)
	store, err := openGCS(&config.ObjectStorage{
		Endpoint: srv.URL, Bucket: "test-bucket", CredentialsContent: string(credentials), DirectDownload: true,
	}, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	client.Timeout = 5 * time.Second
	client.CheckRedirect = objectHTTP.CheckRedirect
	store.client, store.auth.client = client, client
	return store
}

func TestGCSMediaPreservesCompressedBytes(t *testing.T) {
	const key = "logs/測試 +%?#/+job+task@00.go.log.gz"
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(gz, "task output\n"); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	data := compressed.Bytes()
	store := gcsDataStore(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.Method {
		case http.MethodPost:
			if r.URL.Path != "/upload/storage/v1/b/test-bucket/o" || q.Get("uploadType") != "media" || q.Get("name") != key || r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Errorf("wrong media upload: %s", r.URL)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(body, data) {
				t.Errorf("wrong upload bytes: %v", err)
			}
			sum := md5.Sum(body)
			json.NewEncoder(w).Encode(map[string]string{
				"bucket": "test-bucket", "name": key, "size": fmt.Sprint(len(body)),
				"md5Hash": base64.StdEncoding.EncodeToString(sum[:]),
			})
		case http.MethodGet:
			raw, ok := strings.CutPrefix(r.URL.EscapedPath(), "/storage/v1/b/test-bucket/o/")
			name, err := url.PathUnescape(raw)
			if !ok || err != nil || strings.Contains(raw, "/") || name != key || q.Get("alt") != "media" || r.Header.Get("Accept-Encoding") != "gzip" {
				t.Errorf("wrong media download: %s", r.URL)
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(data)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	})
	if err := store.put(key, data); err != nil {
		t.Fatal(err)
	}
	store.maxGet = int64(len(data))
	if got, err := store.get(key); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("download returned %d bytes, want original %d: %v", len(got), len(data), err)
	}
}

func TestGCSListFollowsOpaquePageTokens(t *testing.T) {
	const prefix = "attempt/+workflow @1/"
	const token = "next/+?&pageToken=x=="
	store := gcsDataStore(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/storage/v1/b/test-bucket/o" || q.Get("prefix") != prefix {
			t.Errorf("wrong list request: %s", r.URL)
		}
		switch q.Get("pageToken") {
		case "":
			fmt.Fprintf(w, `{"items":[{"name":%q,"size":"0"}],"nextPageToken":%q}`, prefix+"+a", token)
		case token:
			io.WriteString(w, `{"nextPageToken":"last"}`)
		case "last":
			fmt.Fprintf(w, `{"items":[{"bucket":"test-bucket","name":%q,"size":"4294967296"}]}`, prefix+"+b")
		default:
			t.Error("corrupt page token")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	want := []storedObject{{Key: prefix + "+a", Size: 0}, {Key: prefix + "+b", Size: 1 << 32}}
	if got, err := store.list(prefix); err != nil || !slices.Equal(got, want) {
		t.Fatalf("list = %v, %v; want %v", got, err, want)
	}
}

func TestGCSListRejectsUntrustedPages(t *testing.T) {
	pages := map[string]string{
		"foreign/":  `{"items":[{"name":"foreign-other/task","size":"1"}]}`,
		"bucket/":   `{"items":[{"bucket":"elsewhere","name":"bucket/task","size":"1"}]}`,
		"dot/":      `{"items":[{"name":"dot/../task","size":"1"}]}`,
		"control/":  `{"items":[{"name":"control/\u0001task","size":"1"}]}`,
		"size/":     `{"items":[{"name":"size/task"}]}`,
		"negative/": `{"items":[{"name":"negative/task","size":"-1"}]}`,
		"invalid/":  `{"items":[]} trailing`,
		"cycle/":    `{"nextPageToken":"A"}`,
	}
	cyclePage := make(chan struct{}, 1)
	store := gcsDataStore(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		prefix := q.Get("prefix")
		switch q.Get("pageToken") {
		case "":
			fmt.Fprintf(w, `{"items":[{"name":%q,"size":"1"}],"nextPageToken":"A"}`, prefix+"first")
		case "A":
			if prefix == "cycle/" {
				select {
				case cyclePage <- struct{}{}:
				default:
					t.Error("requested an already visited page")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			io.WriteString(w, `{"nextPageToken":"B"}`)
		case "B":
			io.WriteString(w, pages[prefix])
		default:
			t.Error("unexpected continuation")
		}
	})
	for prefix := range pages {
		if got, err := store.list(prefix); err == nil || got != nil {
			t.Errorf("%s: accepted partial or unsafe listing %v, %v", prefix, got, err)
		}
	}
}

func TestGCSRejectsWrongStatusSizeAndUploadReceipt(t *testing.T) {
	store := gcsDataStore(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/storage/v1/b/test-bucket/o/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/storage/v1/b/test-bucket/o/partial":
			w.WriteHeader(http.StatusPartialContent)
		case "/storage/v1/b/test-bucket/o/forbidden":
			http.Error(w, "private-error-detail", http.StatusForbidden)
		case "/storage/v1/b/test-bucket/o/chunked":
			w.(http.Flusher).Flush()
			io.WriteString(w, "12345")
		case "/storage/v1/b/test-bucket/o/large":
			io.WriteString(w, "12345")
		case "/storage/v1/b/test-bucket/o":
			w.WriteHeader(http.StatusNotFound)
		case "/upload/storage/v1/b/test-bucket/o":
			key := r.URL.Query().Get("name")
			switch key {
			case "pending":
				w.WriteHeader(http.StatusAccepted)
				io.WriteString(w, `{"bucket":"test-bucket","name":"pending","size":"1"}`)
			case "checksum":
				io.WriteString(w, `{"bucket":"test-bucket","name":"checksum","size":"1","md5Hash":"AAAAAAAAAAAAAAAAAAAAAA=="}`)
			case "wrong":
				io.WriteString(w, `{"bucket":"test-bucket","name":"other","size":"1"}`)
			case "short":
				io.WriteString(w, `{"bucket":"test-bucket","name":"short","size":"0"}`)
			}
		default:
			t.Error("unexpected GCS request")
		}
	})
	store.maxGet = 4
	for _, key := range []string{"missing", "partial", "forbidden", "large", "chunked"} {
		got, err := store.get(key)
		if got != nil || err == nil || errors.Is(err, errObjectMissing) != (key == "missing") || strings.Contains(err.Error(), "private-error-detail") {
			t.Errorf("%s: unsafe download result %q, %v", key, got, err)
		}
	}
	for _, key := range []string{"pending", "wrong", "short", "checksum"} {
		if err := store.put(key, []byte("x")); err == nil {
			t.Errorf("accepted %s upload", key)
		}
	}
	if files, err := store.list(""); err == nil || errors.Is(err, errObjectMissing) || files != nil {
		t.Errorf("missing bucket returned a listing: %v, %v", files, err)
	}
}

func TestGCSRejectsUnsafeObjectKeys(t *testing.T) {
	store := gcsDataStore(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("an unsafe object key reached storage")
	})
	for _, key := range []string{"", ".", "..", "../other", "/other", "a/../b", "a//b", "a/./b", `a\b`, "a\tb", "a\x7fb", "a\xff", strings.Repeat("a", 1025)} {
		if err := store.put(key, nil); err == nil {
			t.Errorf("uploaded %q", key)
		}
		if got, err := store.get(key); err == nil || got != nil {
			t.Errorf("read %q", key)
		}
		if signed, err := store.presignGet(key, time.Minute); err == nil || signed != "" {
			t.Errorf("signed %q", key)
		}
		if key != "" {
			if got, err := store.list(key); err == nil || got != nil {
				t.Errorf("listed %q", key)
			}
		}
	}
}

func TestGCSExplicitPrivateCredentialFile(t *testing.T) {
	credentials, _ := gcsTestCredentials(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "private-account.json")
	if err := os.WriteFile(path, credentials, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.ObjectStorage{Endpoint: "https://127.0.0.1", Bucket: "test-bucket", CredentialsPath: path}
	store, err := openGCS(cfg, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if signed, err := store.presignGet("archive.tar.gz", time.Minute); err == nil || signed != "" {
		t.Fatal("direct download was not enabled")
	}
	reject := func(name, content string) {
		t.Helper()
		cfg.CredentialsPath, cfg.CredentialsContent = name, content
		if _, err := openGCS(cfg, 1024); err == nil || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "private-value") || strings.Contains(err.Error(), "BEGIN PRIVATE KEY") {
			t.Fatal("accepted unsafe credentials or revealed their path or contents")
		}
	}
	reject("", "")
	reject(path, string(credentials))
	reject(dir, "")
	reject(path+"-missing", "")
	reject("", `{"private-value":`)
	reject("", string(credentials)+strings.Repeat(" ", 64<<10))
	link := path + "-symlink"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	reject(link, "")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	reject(path, "")
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, path+"-hardlink"); err != nil {
		t.Fatal(err)
	}
	reject(path, "")
	big := path + "-large"
	if err := os.WriteFile(big, append(credentials, bytes.Repeat([]byte(" "), 64<<10)...), 0600); err != nil {
		t.Fatal(err)
	}
	reject(big, "")
}
