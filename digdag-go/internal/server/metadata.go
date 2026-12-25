package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func secretCipher(key string) (cipher.AEAD, error) {
	if key == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return nil, errors.New("invalid secret encryption key")
	}
	block, err := aes.NewCipher(b)
	if err != nil {
		return nil, errors.New("invalid secret encryption key")
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// secretInfo is RestSecret.
type secretInfo struct {
	Key     string `json:"key"`
	Project ref    `json:"project"`
}

type secretKey struct {
	Key string `json:"key"`
}

// connectionSecret reports keys that pg>, mail> and the S3 metadata probe
// put into protocol messages.
func connectionSecret(key string) bool {
	kind, name, _ := strings.Cut(key, ".")
	switch kind {
	case "pg":
		return true
	case "mail":
		return config.MailSecret(name)
	}
	switch key {
	case "aws.s3.access_key_id", "aws.s3.secret_access_key", "aws.access_key_id", "aws.secret_access_key":
		return true
	}
	return false
}

// Project secrets are write-only and never become attempt parameters. Any
// sh>, py> or rb> task in the project can read them, as in Java.
func (s *server) setSecret(r *http.Request) (any, error) {
	if s.secrets == nil {
		return nil, errors.New("digdag.secret-encryption-key is required")
	}
	key := r.PathValue("key")
	var body struct {
		Value *string `json:"value"`
	}
	if err := readJSON(r, &body); err != nil {
		return nil, err
	}
	// SecretValidation. Unlike Java, a NUL byte can never be stored.
	if body.Value == nil || !config.ValidSecretKey(key) || !config.ValidSecretValue(*body.Value) || strings.IndexByte(*body.Value, 0) >= 0 {
		return nil, errors.New("Invalid secret")
	}
	if connectionSecret(key) && (*body.Value == "" || strings.ContainsAny(*body.Value, "\r\n")) {
		return nil, errors.New("invalid secret value")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.liveProject(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	data := s.secrets.Seal(nil, nil, []byte(*body.Value), []byte(string(p.ID)+":"+key))
	if err := s.journal.commit(change{Secret: &sealed{p.ID, key, data}}); err != nil {
		return nil, err
	}
	p.secrets[key] = data
	return secretInfo{key, p.ref}, nil
}

// The handler runs under mu. List keys only, never values or sizes.
func (s *server) listSecrets(r *http.Request) (any, error) {
	p, err := s.liveProject(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	keys := make([]secretKey, 0, len(p.secrets))
	for _, key := range slices.Sorted(maps.Keys(p.secrets)) {
		keys = append(keys, secretKey{key})
	}
	return struct {
		Secrets []secretKey `json:"secrets"`
	}{keys}, nil
}

// Like Java, deleting an absent key succeeds. The deletion is journaled, but
// earlier sealed records remain in the history: rotate a leaked credential.
func (s *server) deleteSecret(r *http.Request) (any, error) {
	key := r.PathValue("key")
	if !config.ValidSecretKey(key) {
		return nil, errors.New("Invalid secret")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.liveProject(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if p.secrets[key] != nil {
		if err := s.journal.commit(change{SecretDeleted: &secretRef{p.ID, key}}); err != nil {
			return nil, err
		}
		delete(p.secrets, key)
	}
	return secretInfo{key, p.ref}, nil
}

// projectSecret opens one value per reference. Callers never hold mu.
func (s *server) projectSecret(project id, key string) (string, bool, error) {
	s.mu.Lock()
	var data []byte
	if p := get(s.projects, string(project)); p != nil {
		data = p.secrets[key]
	}
	s.mu.Unlock()
	if data == nil {
		return "", false, nil
	}
	plain, err := s.secrets.Open(nil, nil, data, []byte(string(project)+":"+key))
	if err != nil {
		return "", false, errors.New("cannot open project secret")
	}
	defer clear(plain)
	return string(plain), true, nil
}

// Local pg> and mail> settings share the store used by ${secret:...}, but
// enter protocol messages: reject line breaks and NUL without the value.
func (s *server) localConnectionSecret(key string) (string, bool, error) {
	value, ok, err := s.local.Get(key)
	if err != nil {
		return "", false, err
	}
	if ok && strings.ContainsAny(value, "\x00\r\n") {
		return "", false, fmt.Errorf("invalid local secret '%s'", key)
	}
	return value, ok, nil
}

func (s *server) credentials(project id) ([]byte, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := get(s.projects, string(project))
	read := func(name string) ([]byte, error) {
		for _, prefix := range []string{"aws.s3.", "aws."} {
			key := prefix + name
			if data := p.secrets[key]; data != nil {
				return s.secrets.Open(nil, nil, data, []byte(string(project)+":"+key))
			}
		}
		return nil, errors.New("missing project S3 credentials")
	}
	access, err := read("access_key_id")
	if err != nil {
		return nil, nil, err
	}
	secret, err := read("secret_access_key")
	return access, secret, err
}

// AWS Signature Version 4, for the restricted path-style HEAD request below.
func signHead(req *http.Request, access, secret []byte, region string, at time.Time) {
	date, instant := at.Format("20060102"), at.Format("20060102T150405Z")
	payload := fmt.Sprintf("%x", sha256.Sum256(nil))
	req.Header.Set("X-Amz-Date", instant)
	req.Header.Set("X-Amz-Content-Sha256", payload)
	const signed = "host;x-amz-content-sha256;x-amz-date"
	headers := "host:" + req.URL.Host + "\nx-amz-content-sha256:" + payload + "\nx-amz-date:" + instant + "\n"
	canonical := strings.Join([]string{"HEAD", req.URL.EscapedPath(), req.URL.RawQuery, headers, signed, payload}, "\n")
	scope := date + "/" + region + "/s3/aws4_request"
	text := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%x", instant, scope, sha256.Sum256([]byte(canonical)))
	mac := func(key []byte, value string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(value))
		return h.Sum(nil)
	}
	key := mac(append([]byte("AWS4"), secret...), date)
	for _, part := range []string{region, "s3", "aws4_request"} {
		key = mac(key, part)
	}
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", access, scope, signed, mac(key, text)))
}

func (s *server) metadata(ctx context.Context, project id, params *config.Object) (*config.Object, error) {
	aws, err := params.Nested("aws")
	if err != nil {
		return nil, err
	}
	if aws != nil {
		s3, err := aws.Nested("s3")
		if err != nil {
			return nil, err
		}
		params = config.Merge(aws, s3, params)
	}
	value := func(key string) string { v, _ := params.Get(key).(string); return v }
	if params.Get("path_style_access") != true && value("path_style_access") != "true" {
		return nil, errors.New("s3_wait requires path_style_access: true")
	}
	base, err := endpoint(value("endpoint"))
	if err != nil {
		return nil, err
	}
	bucket, key := value("bucket"), value("key")
	if command := value("_command"); command != "" {
		if bucket != "" || key != "" {
			return nil, errors.New("s3_wait expects a path or bucket and key, not both")
		}
		bucket, key, _ = strings.Cut(command, "/")
	}
	if bucket == "" || key == "" || strings.Contains(bucket, "/") {
		return nil, errors.New("s3_wait requires bucket/key")
	}
	parts := strings.Split(bucket+"/"+key, "/")
	for i, part := range parts {
		if part == "." || part == ".." || part == "" {
			return nil, errors.New("invalid S3 path")
		}
		parts[i] = strings.ReplaceAll(url.QueryEscape(part), "+", "%20")
	}
	target := base + "/" + strings.Join(parts, "/")
	if params.Has("version_id") {
		return nil, errors.New("s3_wait version_id is unsupported")
	}
	region := value("region")
	if region == "" {
		region = "us-east-1"
	}
	timeout, err := time.ParseDuration(value("timeout"))
	if err != nil || timeout <= 0 {
		return nil, errors.New("s3_wait requires a positive timeout duration")
	}
	cont, ok := params.Get("continue_on_timeout").(bool)
	if !ok && params.Has("continue_on_timeout") {
		return nil, errors.New("continue_on_timeout must be boolean")
	}
	access, secret, err := s.credentials(project)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	store, s3 := &config.Object{}, &config.Object{}
	store.Set("s3", s3)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
		if err != nil {
			return nil, err
		}
		signHead(req, access, secret, region, time.Now().UTC())
		resp, err := localHTTP.Do(req)
		if err == nil {
			resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusOK:
				s3.Set("last_object", objectMetadata(resp))
				return store, nil
			case http.StatusNotFound:
				select {
				case <-time.After(time.Second):
					continue
				case <-ctx.Done():
				}
			default:
				return nil, fmt.Errorf("s3_wait HEAD returned HTTP %d", resp.StatusCode)
			}
		} else if ctx.Err() == nil {
			return nil, errors.New("s3_wait HEAD failed")
		}
		if ctx.Err() == context.Canceled {
			return nil, ctx.Err()
		}
		if cont {
			return store, nil
		}
		return nil, errors.New("s3_wait timed out")
	}
}

func objectMetadata(resp *http.Response) *config.Object {
	obj, meta, user := &config.Object{}, &config.Object{}, &config.Object{}
	keys := make([]string, 0, len(resp.Header))
	for k := range resp.Header {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if name, ok := strings.CutPrefix(strings.ToLower(k), "x-amz-meta-"); ok {
			user.Set(name, resp.Header.Get(k))
		} else {
			meta.Set(k, resp.Header.Get(k))
		}
	}
	if resp.ContentLength >= 0 {
		meta.Set("Content-Length", resp.ContentLength)
	}
	obj.Set("metadata", meta)
	obj.Set("user_metadata", user)
	return obj
}
