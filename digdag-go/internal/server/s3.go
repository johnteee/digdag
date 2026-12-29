package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Path-style requests keep the bucket out of the authorized authority.
type s3Store struct {
	endpoint *url.URL
	bucket   string
	access   string
	secret   string
	region   string
	maxGet   int64
}

func openS3(cfg *config.ObjectStorage) (*s3Store, error) {
	base, err := config.ObjectEndpoint(cfg.Endpoint, false)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(base)
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	return &s3Store{endpoint: u, bucket: cfg.Bucket, access: cfg.AccessKey, secret: cfg.SecretKey, region: region, maxGet: 64 << 20}, nil
}

func (c *s3Store) objectURL(key string) *url.URL {
	u := *c.endpoint
	u.Path = "/" + c.bucket + "/" + key
	u.RawPath = "/" + awsEscape(c.bucket, true) + "/" + awsEscape(key, false)
	return &u
}

// AWS SigV4 leaves only A-Za-z0-9-_.~ unescaped. PathEscape keeps '+' and
// '@', which every task log key contains.
func awsEscape(s string, slash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || !slash && c == '/' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte("0123456789ABCDEF"[c>>4])
		b.WriteByte("0123456789ABCDEF"[c&15])
	}
	return b.String()
}

func (c *s3Store) put(key string, body []byte) error {
	req, err := http.NewRequest(http.MethodPut, c.objectURL(key).String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if err := c.sign(req, body); err != nil {
		return err
	}
	resp, err := objectHTTP.Do(req)
	if err != nil {
		return errors.New("S3 upload failed")
	}
	defer resp.Body.Close()
	io.CopyN(io.Discard, resp.Body, 4096)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("S3 upload failed: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *s3Store) get(key string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, c.objectURL(key).String(), nil)
	if err != nil {
		return nil, err
	}
	if err := c.sign(req, nil); err != nil {
		return nil, err
	}
	resp, err := objectHTTP.Do(req)
	if err != nil {
		return nil, errors.New("S3 download failed")
	}
	defer resp.Body.Close()
	limit := c.maxGet
	if limit <= 0 {
		limit = 64 << 20
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, errObjectMissing
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("S3 download failed: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, min(limit, math.MaxInt64-1)+1))
	if err != nil {
		return nil, errors.New("S3 download failed")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("S3 object exceeds size limit")
	}
	return data, nil
}

func (c *s3Store) list(prefix string) ([]storedObject, error) {
	var out []storedObject
	token := ""
	remaining := 64 << 20
	for pageNumber := 0; pageNumber < 1000; pageNumber++ {
		u := *c.endpoint
		query := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			query.Set("continuation-token", token)
		}
		u.Path = "/" + c.bucket
		u.RawPath = "/" + awsEscape(c.bucket, true)
		u.RawQuery = canonicalQuery(query)
		req, err := http.NewRequest(http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		if err := c.sign(req, nil); err != nil {
			return nil, err
		}
		resp, err := objectHTTP.Do(req)
		if err != nil {
			return nil, errors.New("S3 list failed")
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
		resp.Body.Close()
		remaining -= len(body)
		if err != nil || resp.StatusCode != http.StatusOK || len(body) > 8<<20 || remaining < 0 {
			return nil, errors.New("S3 list failed")
		}
		var page struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []struct {
				Key  string `xml:"Key"`
				Size int64  `xml:"Size"`
			} `xml:"Contents"`
			Truncated bool   `xml:"IsTruncated"`
			Next      string `xml:"NextContinuationToken"`
		}
		if xml.Unmarshal(body, &page) != nil {
			return nil, errors.New("S3 list failed")
		}
		for _, item := range page.Contents {
			if !strings.HasPrefix(item.Key, prefix) || item.Size < 0 || len(out) > 0 && item.Key <= out[len(out)-1].Key {
				return nil, errors.New("invalid S3 object list")
			}
			out = append(out, storedObject{Key: item.Key, Size: item.Size})
		}
		if !page.Truncated {
			return out, nil
		}
		if page.Next == "" || len(page.Next) > 8192 || page.Next == token || len(page.Contents) == 0 {
			return nil, errors.New("invalid S3 continuation")
		}
		token = page.Next
	}
	return nil, errors.New("S3 list exceeds page limit")
}

func (c *s3Store) presignGet(key string, expire time.Duration) (string, error) {
	now := time.Now().UTC()
	u := c.objectURL(key)
	credential := c.access + "/" + now.Format("20060102") + "/" + c.region + "/s3/aws4_request"
	query := url.Values{
		"X-Amz-Algorithm":     {"AWS4-HMAC-SHA256"},
		"X-Amz-Credential":    {credential},
		"X-Amz-Date":          {now.Format("20060102T150405Z")},
		"X-Amz-Expires":       {fmt.Sprintf("%d", int(expire.Seconds()))},
		"X-Amz-SignedHeaders": {"host"},
	}
	canonicalQuery := canonicalQuery(query)
	host := u.Host
	canonical := strings.Join([]string{
		http.MethodGet,
		u.EscapedPath(),
		canonicalQuery,
		"host:" + host + "\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		now.Format("20060102T150405Z"),
		now.Format("20060102") + "/" + c.region + "/s3/aws4_request",
		hex.EncodeToString(sha256Sum([]byte(canonical))),
	}, "\n")
	query.Set("X-Amz-Signature", hex.EncodeToString(c.signature(now, stringToSign)))
	u.RawQuery = canonicalQuery + "&X-Amz-Signature=" + query.Get("X-Amz-Signature")
	return u.String(), nil
}

func (c *s3Store) sign(req *http.Request, body []byte) error {
	now := time.Now().UTC()
	payload := sha256Sum(body)
	req.Header.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	req.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(payload))
	req.Header.Set("Host", req.URL.Host)
	signed := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	var headers strings.Builder
	for _, name := range signed {
		value := req.URL.Host
		if name != "host" {
			value = req.Header.Get(name)
		}
		headers.WriteString(name)
		headers.WriteByte(':')
		headers.WriteString(value)
		headers.WriteByte('\n')
	}
	canonical := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		canonicalQuery(req.URL.Query()),
		headers.String(),
		strings.Join(signed, ";"),
		hex.EncodeToString(payload),
	}, "\n")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		now.Format("20060102T150405Z"),
		now.Format("20060102") + "/" + c.region + "/s3/aws4_request",
		hex.EncodeToString(sha256Sum([]byte(canonical))),
	}, "\n")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.access+"/"+now.Format("20060102")+"/"+c.region+"/s3/aws4_request, SignedHeaders="+strings.Join(signed, ";")+", Signature="+hex.EncodeToString(c.signature(now, stringToSign)))
	return nil
}

func (c *s3Store) signature(now time.Time, stringToSign string) []byte {
	date := hmacSHA256([]byte("AWS4"+c.secret), now.Format("20060102"))
	region := hmacSHA256(date, c.region)
	service := hmacSHA256(region, "s3")
	signing := hmacSHA256(service, "aws4_request")
	return hmacSHA256(signing, stringToSign)
}

func canonicalQuery(query url.Values) string {
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var parts []string
	for _, key := range keys {
		values := append([]string{}, query[key]...)
		sort.Strings(values)
		for _, value := range values {
			parts = append(parts, awsEscape(key, true)+"="+awsEscape(value, true))
		}
	}
	return strings.Join(parts, "&")
}

func sha256Sum(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

// Java strips one leading slash from archive and log prefixes.
func stripObjectPrefix(path string) string {
	return strings.TrimPrefix(path, "/")
}

func archiveObjectKey(prefix, project, revision string) string {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	encoded := strings.TrimRight(base64URL(project), "=")
	// A revision label can contain path separators. Never interpolate
	// a traversal component into an authorized storage request.
	if strings.ContainsAny(revision, "/\\\x00\r\n") {
		revision = base64URL(revision)
	}
	return fmt.Sprintf("%s0/%s/%s.%s.tar.gz", prefix, encoded, revision, uuid())
}

func base64URL(text string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	raw := []byte(text)
	var out strings.Builder
	for i := 0; i < len(raw); i += 3 {
		var n uint32
		remain := len(raw) - i
		n = uint32(raw[i]) << 16
		if remain > 1 {
			n |= uint32(raw[i+1]) << 8
		}
		if remain > 2 {
			n |= uint32(raw[i+2])
		}
		out.WriteByte(alphabet[(n>>18)&63])
		out.WriteByte(alphabet[(n>>12)&63])
		if remain > 1 {
			out.WriteByte(alphabet[(n>>6)&63])
		}
		if remain > 2 {
			out.WriteByte(alphabet[n&63])
		}
	}
	return out.String()
}
