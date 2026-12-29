package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

func gcsWaitTarget(params *config.Object) (string, string, error) {
	// BaseGcsOperator fills only absent keys. Explicit null masks a default.
	defaults, ok := params.Get("gcs").(*config.Object)
	if !ok && params.Get("gcs") != nil {
		return "", "", errors.New("gcs must be a mapping")
	}
	get := func(key string) any {
		if defaults != nil && !params.Has(key) {
			return defaults.Get(key)
		}
		return params.Get(key)
	}
	for _, key := range []string{"timeout", "continue_on_timeout", "endpoint", "credential"} {
		if get(key) != nil {
			return "", "", fmt.Errorf("gcs_wait> %s is unsupported", key)
		}
	}
	cmd, b, o := get("_command"), get("bucket"), get("object")
	var bucket, object string
	switch {
	case cmd != nil && b == nil && o == nil:
		path, _ := cmd.(string)
		bucket, object, _ = strings.Cut(strings.TrimPrefix(path, "gs://"), "/")
	case cmd == nil && b != nil && o != nil:
		var err error
		if bucket, err = workflow.HTTPScalar(b); err != nil {
			return "", "", errors.New("gcs_wait> bucket must be a scalar")
		}
		if object, err = workflow.HTTPScalar(o); err != nil {
			return "", "", errors.New("gcs_wait> object must be a scalar")
		}
	default:
		return "", "", errors.New("gcs_wait> expects either a path or both bucket and object")
	}
	if !config.ValidStorageBucket(bucket) || object == "" || len(object) > 1024 || strings.ContainsAny(object, "\x00\r\n") {
		return "", "", errors.New("invalid gcs_wait> bucket or object")
	}
	for part := range strings.SplitSeq(object, "/") {
		if part == "." || part == ".." {
			return "", "", errors.New("invalid gcs_wait> object path")
		}
	}
	return bucket, object, nil
}

func (s *server) gcsMetadata(ctx context.Context, project id, params *config.Object, poll run.PollState) (*config.Object, *run.Poll, error) {
	endpoint := s.settings.GCSWait
	if endpoint == "" {
		return nil, nil, errors.New("gcs_wait> requires config.gcs_wait.endpoint")
	}
	bucket, object, err := gcsWaitTarget(params)
	if err != nil {
		return nil, nil, err
	}
	// A project can rotate or revoke its credential while a poll is pending.
	secret, ok, err := s.projectSecret(project, "gcp.credential")
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, errors.New("gcs_wait> requires the gcp.credential project secret")
	}
	auth, err := newGCSAuth(endpoint, []byte(secret), true)
	if err != nil {
		return nil, nil, errors.New("gcs_wait> invalid gcp.credential project secret")
	}
	if auth.projectID == "" {
		projectID, ok, err := s.projectSecret(project, "gcp.project")
		if err != nil {
			return nil, nil, err
		}
		if !ok || projectID == "" {
			return nil, nil, errors.New("gcs_wait> requires gcp.project or project_id in gcp.credential")
		}
	}
	if poll.WaitStart == 0 {
		poll.WaitStart = time.Now().UnixMilli()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gcsObjectURL(endpoint, bucket, object), nil)
	if err != nil {
		return nil, nil, errors.New("invalid gcs_wait> metadata request")
	}
	if err := auth.authorize(req); err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, errors.New("gcs_wait> authorization failed")
	}
	resp, err := objectHTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, errors.New("gcs_wait> metadata request failed")
	}
	defer resp.Body.Close()
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	return gcsWaitResponse(resp, bucket, object, token, poll)
}

func gcsWaitResponse(resp *http.Response, bucket, object, token string, poll run.PollState) (*config.Object, *run.Poll, error) {
	status := resp.StatusCode
	if status != http.StatusOK {
		now := time.Now().UTC()
		if next := retryCloudRead(status, poll, now); next != nil {
			return nil, next, nil
		}
		if status != http.StatusNotFound {
			return nil, nil, fmt.Errorf("gcs_wait> metadata returned HTTP %d", status)
		}
		poll.Interval = max(5, min(30, 1<<min(poll.Retry, 5)))
		poll.Retry++
		poll.Transient = 0
		return nil, &run.Poll{State: poll, At: now.Add(time.Duration(poll.Interval) * time.Second)}, nil
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || !utf8.Valid(data) {
		return nil, nil, errors.New("gcs_wait> cannot read object metadata")
	}
	v, err := config.DecodeJSON(bytes.NewReader(data))
	meta, ok := v.(*config.Object)
	if err != nil || !ok || meta.Get("bucket") != bucket || meta.Get("name") != object || meta.Has("error") ||
		meta.Has("kind") && meta.Get("kind") != "storage#object" || !meta.Has("size") ||
		!normalizeGCSMetadata(meta) || token != "" && containsGCSBearer(meta, token) {
		return nil, nil, errors.New("gcs_wait> invalid object metadata")
	}
	store, wait, last := &config.Object{}, &config.Object{}, &config.Object{}
	last.Set("metadata", meta)
	wait.Set("last_object", last)
	store.Set("gcs_wait", wait)
	return store, nil, nil
}

// StorageObject converts JSON strings into integer and DateTime values before
// Digdag serializes the result. Custom metadata, even a key named size, is text.
func normalizeGCSMetadata(meta *config.Object) bool {
	for i := range meta.Fields {
		f := &meta.Fields[i]
		s, text := f.Value.(string)
		switch f.Key {
		case "size", "generation", "metageneration", "componentCount":
			n, ok := f.Value.(int64)
			if text {
				var err error
				n, err = strconv.ParseInt(s, 10, 64)
				ok = err == nil
			}
			if !ok || n < 0 {
				return false
			}
			f.Value = n
		case "timeCreated", "timeDeleted", "timeStorageClassUpdated", "updated", "retentionExpirationTime":
			dateOnly := len(s) == len(time.DateOnly)
			layout := time.RFC3339Nano
			if dateOnly {
				layout = time.DateOnly
			}
			at, err := time.Parse(layout, s)
			if err != nil {
				return false
			}
			_, offset := at.Zone()
			timestamp := &config.Object{}
			timestamp.Set("value", at.UnixMilli())
			timestamp.Set("dateOnly", dateOnly)
			timestamp.Set("timeZoneShift", int64(offset/60))
			f.Value = timestamp
		case "metadata":
			user, ok := f.Value.(*config.Object)
			if !ok {
				return false
			}
			for _, entry := range user.Fields {
				if _, ok := entry.Value.(string); !ok {
					return false
				}
			}
		}
	}
	return true
}

// Check decoded strings, including escaped JSON keys, before journal publication.
func containsGCSBearer(value any, token string) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, token)
	case *config.Object:
		for _, f := range v.Fields {
			if strings.Contains(f.Key, token) || containsGCSBearer(f.Value, token) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if containsGCSBearer(item, token) {
				return true
			}
		}
	}
	return false
}
