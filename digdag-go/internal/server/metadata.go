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
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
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
	// The Java SDK signs the object path with literal slashes and the
	// version with SigV4 escapes, not the transport's form encoding.
	canonical := strings.Join([]string{"HEAD", awsEscape(req.URL.Path, false), canonicalQuery(req.URL.Query()), headers, signed, payload}, "\n")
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

func s3WaitTarget(base string, params *config.Object) (string, error) {
	b, k := params.Get("bucket"), params.Get("key")
	var bucket, key string
	if command := params.Get("_command"); command != nil {
		// An empty string still selects the command form. Never ignore a
		// conflicting option just because it isn't a nonempty string.
		if b != nil || k != nil {
			return "", errors.New("s3_wait expects a path or bucket and key, not both")
		}
		path, ok := command.(string)
		if !ok {
			return "", errors.New("expected an s3_wait> object path")
		}
		bucket, key, _ = strings.Cut(path, "/")
	} else if b != nil && k != nil {
		var err error
		if bucket, err = workflow.HTTPScalar(b); err != nil {
			return "", fmt.Errorf("s3_wait bucket: %w", err)
		}
		if key, err = workflow.HTTPScalar(k); err != nil {
			return "", fmt.Errorf("s3_wait key: %w", err)
		}
	}
	if !config.ValidStorageBucket(bucket) || key == "" {
		return "", errors.New("s3_wait requires bucket/key")
	}
	path := bucket + "/" + key
	for part := range strings.SplitSeq(path, "/") {
		if part == "." || part == ".." {
			return "", errors.New("invalid S3 path")
		}
	}
	// Protect each second slash after escaping literal '%' in the key.
	// The bucket separator participates when the key starts with '/'.
	target := base + "/" + strings.ReplaceAll(awsEscape(path, false), "//", "/%2F")
	if v := params.Get("version_id"); v != nil {
		version, err := workflow.HTTPScalar(v)
		if err != nil {
			return "", fmt.Errorf("s3_wait version_id: %w", err)
		}
		target += "?versionId=" + workflow.FormEscape(version)
	}
	return target, nil
}

// Java's inner PollingRetryExecutor is independent of the wait for a
// missing object or pending job. Never use this for a mutating request.
func retryCloudRead(status int, poll run.PollState, now time.Time) *run.Poll {
	if status != http.StatusRequestTimeout && status != http.StatusTooManyRequests && (status < 500 || status >= 600) {
		return nil
	}
	poll.Interval = min(30, 1<<min(poll.Transient, 5))
	poll.Transient++
	return &run.Poll{State: poll, At: now.Add(time.Duration(poll.Interval) * time.Second)}
}

func (s *server) metadata(ctx context.Context, project id, params *config.Object, poll run.PollState) (*config.Object, *run.Poll, error) {
	aws, err := params.Nested("aws")
	if err != nil {
		return nil, nil, err
	}
	if aws != nil {
		s3, err := aws.Nested("s3")
		if err != nil {
			return nil, nil, err
		}
		params = config.Merge(aws, s3, params)
	}
	value := func(key string) string { v, _ := params.Get(key).(string); return v }
	pathStyle, err := s3Flag(params, "path_style_access")
	if err != nil {
		return nil, nil, err
	}
	endpointText, err := s.awsText(project, params, "endpoint", "aws.s3.endpoint")
	if err != nil {
		return nil, nil, err
	}
	base, err := s.settings.S3WaitTarget(endpointText)
	if err != nil {
		return nil, nil, err
	}
	if !pathStyle && params.Get("path_style_access") != nil {
		u, _ := url.Parse(base)
		if _, err := netip.ParseAddr(u.Hostname()); err != nil {
			return nil, nil, errors.New("s3_wait path_style_access=false would change the authorized host")
		}
	}
	target, err := s3WaitTarget(base, params)
	if err != nil {
		return nil, nil, err
	}
	if secret, ok, err := s.projectSecret(project, "aws.s3.sse_c_key"); err != nil {
		return nil, nil, err
	} else if ok && secret != "" {
		return nil, nil, errors.New("s3_wait sse_c_key is unsupported")
	}
	region, err := s.awsText(project, params, "region", "aws.s3.region", "aws.region")
	if err != nil {
		return nil, nil, err
	}
	if region == "" {
		region = "us-east-1"
	} else if !config.ValidS3Region(region) {
		return nil, nil, errors.New("invalid S3 signing region")
	}
	var timeoutMS int64
	hasTimeout := params.Get("timeout") != nil
	if hasTimeout {
		timeoutMS, err = schedule.ParseDurationMillis("s3_wait timeout", value("timeout"))
		if err != nil {
			return nil, nil, err
		}
	}
	cont, err := s3Flag(params, "continue_on_timeout")
	if err != nil {
		return nil, nil, err
	}
	access, secret, err := s.credentials(project)
	if err != nil {
		return nil, nil, err
	}
	// Java records the start before the first HEAD and keeps it across polls.
	start := time.Now().UTC()
	if poll.WaitStart != 0 {
		start = time.UnixMilli(poll.WaitStart).UTC()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return nil, nil, err
	}
	signHead(req, access, secret, region, time.Now().UTC())
	resp, err := objectHTTP.Do(req)
	now := time.Now().UTC()
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, errors.New("s3_wait HEAD failed")
	}
	resp.Body.Close()
	poll.WaitStart = start.UnixMilli()
	if next := retryCloudRead(resp.StatusCode, poll, now); next != nil {
		return nil, next, nil
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return nil, nil, fmt.Errorf("s3_wait HEAD returned HTTP %d", resp.StatusCode)
	}
	// An explicit zero expires after the first HEAD, even if it found the object.
	elapsedMS := now.UnixMilli() - start.UnixMilli()
	expired := hasTimeout && timeoutMS <= elapsedMS
	if expired && !cont {
		return nil, nil, errors.New("Timeout happened (polling timeout)")
	}
	if !expired && resp.StatusCode == http.StatusNotFound {
		delay := s3Delay(poll.Retry, timeoutMS, elapsedMS)
		next := &run.Poll{State: run.PollState{WaitStart: start.UnixMilli(), Retry: poll.Retry + 1, Interval: int(delay / time.Second)}, At: now.Add(delay)}
		return nil, next, nil
	}
	store, s3 := &config.Object{}, &config.Object{}
	store.Set("s3", s3)
	if !expired {
		for _, values := range resp.Header {
			for _, value := range values {
				if strings.Contains(value, req.Header.Get("Authorization")) {
					return nil, nil, errors.New("s3_wait received reflected authorization")
				}
			}
		}
		s3.Set("last_object", objectMetadata(resp))
	}
	return store, nil, nil
}

// awsText prefers the first present project secret, then the workflow value.
func (s *server) awsText(project id, params *config.Object, key string, secrets ...string) (string, error) {
	for _, name := range secrets {
		value, ok, err := s.projectSecret(project, name)
		if err != nil {
			return "", err
		}
		if ok {
			return value, nil
		}
	}
	value := params.Get(key)
	text, ok := value.(string)
	if !ok && value != nil {
		return "", fmt.Errorf("s3_wait %s must be a string", key)
	}
	return text, nil
}

func s3Flag(params *config.Object, key string) (bool, error) {
	v, err := config.Boolean(params.Get(key))
	if err != nil {
		return false, fmt.Errorf("%s must be boolean", key)
	}
	return v, nil
}

func s3Delay(retry int, timeoutMS, elapsedMS int64) time.Duration {
	msec := int64(5000)
	for i := 0; i < retry && msec < 300000; i++ {
		msec *= 2
	}
	if msec > 300000 {
		msec = 300000
	}
	if timeoutMS > 0 && elapsedMS >= 0 {
		msec = min(msec, timeoutMS-elapsedMS)
	}
	if msec < 5000 {
		msec = 5000
	}
	// Ceiling matches Java: a remaining delay that is not a whole second still
	// gets another check if the sum would not exceed the timeout.
	return time.Duration((msec+999)/1000) * time.Second
}

// The Java SDK exposes raw metadata separately from user metadata. net/http
// canonicalizes names, so keep the documented HTTP spelling and lowercase
// AWS keys. As in Java, the last value wins for repeated response headers.
func objectMetadata(resp *http.Response) *config.Object {
	obj, meta, user := &config.Object{}, &config.Object{}, &config.Object{}
	for _, k := range slices.Sorted(maps.Keys(resp.Header)) {
		values := resp.Header[k]
		value := values[len(values)-1]
		switch k {
		case "Connection", "Date", "Server", "X-Amz-Request-Id", "X-Amz-Id-2", "X-Amz-Expiration", "X-Amz-Restore":
			continue
		case "Content-Length":
			meta.Set(k, resp.ContentLength)
		case "Content-Md5":
			meta.Set("Content-MD5", value)
		case "Etag":
			meta.Set("ETag", strings.Trim(value, `"`))
		case "Last-Modified":
			if at, err := http.ParseTime(value); err == nil {
				meta.Set(k, at.UnixMilli())
			}
		case "X-Amz-Mp-Parts-Count":
			if count, err := strconv.ParseInt(value, 10, 32); err == nil {
				meta.Set("x-amz-mp-parts-count", count)
			} else {
				// A malformed part count is not a reason to repeat a successful HEAD.
				meta.Set("x-amz-mp-parts-count", value)
			}
		case "X-Amz-Request-Charged":
			meta.Set("x-amz-request-charged", "requester")
		default:
			if name, ok := strings.CutPrefix(k, "X-Amz-Meta-"); ok {
				user.Set(strings.ToLower(name), value)
				continue
			}
			if strings.HasPrefix(k, "X-Amz-") || strings.HasPrefix(k, "X-Amzn-") {
				k = strings.ToLower(k)
			}
			meta.Set(k, value)
		}
	}
	obj.Set("metadata", meta)
	obj.Set("user_metadata", user)
	return obj
}
