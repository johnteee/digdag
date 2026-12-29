package server

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

const maxGCSCredentials = 64 << 10

type gcsStore struct {
	endpoint string
	bucket   string
	maxGet   int64
	direct   bool
	auth     *googleAuth
	client   *http.Client
}

func openGCS(cfg *config.ObjectStorage, maxGet int64) (*gcsStore, error) {
	credentials, err := readGCSCredentials(cfg)
	if err != nil {
		return nil, err
	}
	defer clear(credentials)
	auth, err := newGCSAuth(cfg.Endpoint, credentials, false)
	if err != nil {
		return nil, err
	}
	return &gcsStore{
		endpoint: cfg.Endpoint, bucket: cfg.Bucket, maxGet: maxGet,
		direct: cfg.DirectDownload, auth: auth, client: objectHTTP,
	}, nil
}

func readGCSCredentials(cfg *config.ObjectStorage) ([]byte, error) {
	path, content := cfg.CredentialsPath, cfg.CredentialsContent
	if (path == "") == (content == "") {
		return nil, errors.New("GCS requires exactly one of credentials.json.path and credentials.json.content")
	}
	if path == "" {
		if len(content) > maxGCSCredentials {
			return nil, errors.New("GCS credentials.json.content exceeds 64 KiB")
		}
		return []byte(content), nil
	}
	// Never propagate a PathError: the deployment's path is private too.
	invalid := errors.New("GCS credentials.json.path must name a readable private regular file of at most 64 KiB, not a link")
	info, err := os.Lstat(path)
	if err != nil || !regularAccessFile(info) || info.Size() > maxGCSCredentials {
		return nil, invalid
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, invalid
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !regularAccessFile(opened) || !os.SameFile(info, opened) {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGCSCredentials+1))
	if err != nil || len(data) > maxGCSCredentials {
		return nil, invalid
	}
	return data, nil
}

func validGCSKey(key string) bool {
	return len(key) <= 1024 && key != "." && fs.ValidPath(key) && !strings.Contains(key, `\`) && strings.IndexFunc(key, unicode.IsControl) < 0
}

func gcsObjectsPath(bucket string) string {
	return "/storage/v1/b/" + url.PathEscape(bucket) + "/o"
}

// A JSON API object name (including any slashes) is one path component.
func gcsObjectURL(endpoint, bucket, key string) string {
	return endpoint + gcsObjectsPath(bucket) + "/" + url.PathEscape(key)
}

func (c *gcsStore) request(operation, target string, payload []byte, limit int64) ([]byte, error) {
	method := http.MethodGet
	var body io.Reader
	if operation == "upload" {
		method, body = http.MethodPost, bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		return nil, errors.New("invalid GCS request")
	}
	switch operation {
	case "upload":
		req.Header.Set("Content-Type", "application/octet-stream")
	case "download":
		// Ask GCS not to transcode a gzip object and stop net/http from
		// transparently decompressing the archive or task log on receipt.
		req.Header.Set("Accept-Encoding", "gzip")
	}
	if err := c.auth.authorize(req); err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GCS %s failed", operation)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && operation == "download" {
		return nil, errObjectMissing
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GCS %s failed: HTTP %d", operation, resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("GCS %s exceeds size limit", operation)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, min(limit, math.MaxInt64-1)+1))
	if err != nil {
		return nil, fmt.Errorf("GCS %s failed", operation)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("GCS %s exceeds size limit", operation)
	}
	return data, nil
}

type gcsObjectInfo struct {
	Bucket string `json:"bucket"`
	Name   string `json:"name"`
	Size   *int64 `json:"size,string"`
	MD5    string `json:"md5Hash"`
}

func (c *gcsStore) put(key string, body []byte) error {
	if !validGCSKey(key) {
		return errors.New("invalid GCS object key")
	}
	target := c.endpoint + "/upload" + gcsObjectsPath(c.bucket) + "?uploadType=media&name=" + url.QueryEscape(key)
	data, err := c.request("upload", target, body, 1<<20)
	if err != nil {
		return err
	}
	var obj gcsObjectInfo
	if json.Unmarshal(data, &obj) != nil || obj.Bucket != c.bucket || obj.Name != key || obj.Size == nil || *obj.Size != int64(len(body)) {
		return errors.New("GCS upload returned inconsistent object metadata")
	}
	if obj.MD5 != "" {
		sum := md5.Sum(body)
		if obj.MD5 != base64.StdEncoding.EncodeToString(sum[:]) {
			return errors.New("GCS upload returned a different checksum")
		}
	}
	return nil
}

func (c *gcsStore) get(key string) ([]byte, error) {
	if !validGCSKey(key) {
		return nil, errors.New("invalid GCS object key")
	}
	return c.request("download", gcsObjectURL(c.endpoint, c.bucket, key)+"?alt=media", nil, c.maxGet)
}

func (c *gcsStore) list(prefix string) ([]storedObject, error) {
	if prefix != "" && !validGCSKey(strings.TrimSuffix(prefix, "/")) {
		return nil, errors.New("invalid GCS object prefix")
	}
	target := c.endpoint + gcsObjectsPath(c.bucket) + "?"
	query := url.Values{"prefix": {prefix}, "fields": {"nextPageToken,items(bucket,name,size)"}}
	var out []storedObject
	seen := make(map[string]bool)
	// A token can advance even on an empty page. Bound both the number
	// of requests and the aggregate bytes, not only individual responses.
	remaining := int64(64 << 20)
	for len(seen) < 1000 {
		data, err := c.request("list", target+query.Encode(), nil, min(remaining, 8<<20))
		if err != nil {
			return nil, err
		}
		remaining -= int64(len(data))
		var page *struct {
			Items []gcsObjectInfo `json:"items"`
			Next  string          `json:"nextPageToken"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(data, &page) != nil || page == nil || page.Error != nil || len(page.Items) > 1000 {
			return nil, errors.New("invalid GCS list response")
		}
		for _, item := range page.Items {
			if item.Bucket != "" && item.Bucket != c.bucket || !strings.HasPrefix(item.Name, prefix) || !validGCSKey(item.Name) || item.Size == nil || *item.Size < 0 {
				return nil, errors.New("invalid GCS list item")
			}
			out = append(out, storedObject{Key: item.Name, Size: *item.Size})
		}
		if page.Next == "" {
			return out, nil
		}
		if len(page.Next) > 8192 || seen[page.Next] || strings.IndexFunc(page.Next, unicode.IsControl) >= 0 {
			return nil, errors.New("invalid GCS list page token")
		}
		seen[page.Next] = true
		query.Set("pageToken", page.Next)
	}
	return nil, errors.New("GCS list exceeds page limit")
}

func (c *gcsStore) presignGet(key string, expire time.Duration) (string, error) {
	if !c.direct || !validGCSKey(key) {
		return "", errors.New("invalid GCS direct download")
	}
	return c.auth.signURL(c.bucket, key, expire)
}
