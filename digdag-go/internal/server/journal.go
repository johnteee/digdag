package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

var (
	errHistory            = errors.New("unrecognized or damaged Digdag Go history; use a separate empty store or restore a backup")
	errWrite              = &apiError{503, "storage unavailable; outcome unknown, inspect history and effects before retrying"}
	errStoreUninitialized = errors.New("database.migrate=false: Go database is not initialized")
)

// Each record is one atomic change, not a snapshot of all preceding history.
// The writer owns the store until Close. It must never reconnect and carry on
// with stale indexes after losing ownership, even after a failed acknowledgment.
type storage interface {
	replay(func([]byte) error) error
	append(sequence int64, data []byte) error
	Close() error
}

type journal struct {
	mu        sync.Mutex // task writers use this without acquiring server.mu
	store     storage
	sequence  int64
	execution string
	failed    chan struct{}
}

func (j *journal) broken() bool {
	select {
	case <-j.failed:
		return true
	default:
		return false
	}
}

func (j *journal) commit(c change) error {
	if j.store == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.broken() {
		return errWrite
	}
	c.Sequence = j.sequence + 1
	if len(c.Admit) > 0 {
		c.Execution = j.execution
	}
	data, err := json.Marshal(c)
	if err == nil {
		h := sha256.Sum256(data)
		err = j.store.append(c.Sequence, append(data, h[:]...))
	}
	if err != nil {
		close(j.failed)
		return errWrite
	}
	j.sequence++
	return nil
}

// Validate the contiguous sequence and its committed end on both SQL stores.
func replaySQL(ctx context.Context, conn *sql.Conn, query string, end int64, apply func([]byte) error) error {
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return errHistory
	}
	defer rows.Close()
	var count int64
	for rows.Next() {
		var pos int64
		var data sql.RawBytes
		count++
		if rows.Scan(&pos, &data) != nil || pos != count {
			return errHistory
		}
		if err := apply(data); err != nil {
			return err
		}
	}
	if rows.Err() != nil || count != end {
		return errHistory
	}
	return nil
}

func historyDir(settings config.Settings) string {
	if settings.Database["type"] == "sqlite" {
		return settings.Database["path"]
	}
	return settings.DatabaseDir
}

func (s *server) openStore(dir string, db, paramDB map[string]string, existingOnly bool) error {
	var err error
	j := &s.journal
	switch db["type"] {
	case "postgresql":
		if dir != "" {
			return errors.New("database.type conflicts with --database")
		}
		mode := postgresPrimary
		if s.settings.Standby {
			mode = postgresStandby
		} else if existingOnly {
			mode = postgresExisting
		}
		j.store, err = openPostgres(s.ctx, db, s.settings.Services.Database, mode)
	case "sqlite":
		j.store, err = openSQLite(dir, !existingOnly && db["migrate"] != "false")
	case "", "memory":
		for k := range db {
			if k != "type" {
				return fmt.Errorf("database.%s requires a configured database.type", k)
			}
		}
		if dir == "" {
			return nil
		}
		j.store, err = openDirectory(dir)
	default:
		return errors.New("unsupported database.type: use sqlite, postgresql, memory or --database DIR for Go history")
	}
	if err != nil {
		return err
	}
	// Bind pending work to the ordered defaults and evaluation rules it
	// was admitted with. Never include passwords, headers or the key.
	options := []any{s.settings.Params, s.settings.ExtendedSyntax, s.settings.MaxWorkflowTasks}
	if watch := s.settings.Scheduler; watch != nil {
		options = append(options, watch.Defaults)
	}
	// Preserve the original fingerprint for existing default-config stores.
	if limit := s.settings.MaxAttempts; limit != config.DefaultMaxAttempts {
		options = append(options, limit)
	}
	if h := s.settings.HTTP; h != nil && *h != *config.DefaultHTTPSettings() {
		// Keep the fingerprint of non-default http> settings from before
		// http_call> existed. Only a non-default definition limit adds data.
		options = append(options, struct {
			MaxRedirects, MaxStoredContent int
			UserAgent                      string
		}{h.MaxRedirects, h.MaxStoredContent, h.UserAgent})
		if h.MaxCallContent != config.DefaultHTTPSettings().MaxCallContent {
			options = append(options, h.MaxCallContent)
		}
		// A queued definition must not silently gain new network authority
		// at restart. An absent policy preserves the pre-allowlist fingerprint.
		if h.Origins != nil {
			options = append(options, h.Origins)
		}
		if h.Proxy != "" {
			options = append(options, struct {
				HTTPProxy   string
				ProxyCalls  bool `json:",omitempty"` // preserve GO-93 proxy fingerprints
				ProxyTLS    bool `json:",omitempty"` // preserve plaintext CONNECT fingerprints
				ProxyPublic bool `json:",omitempty"` // preserve private proxy fingerprints
			}{h.Proxy, h.ProxyCalls, h.ProxyTLS, h.ProxyPublic})
		}
	}
	if paramDB != nil {
		identity := maps.Clone(paramDB)
		delete(identity, "password")
		options = append(options, identity)
	}
	if s.pg.limits != config.DefaultPGLimits() {
		options = append(options, s.pg.limits)
	}
	if len(s.mail.system) != 0 {
		identity := maps.Clone(s.mail.system)
		delete(identity, "password")
		if len(identity) != 0 {
			options = append(options, struct{ Mail map[string]string }{identity})
		}
	}
	// Never let a pending task inherit expanded network authority. Preserve
	// the old digest when there are no grants. A notification can switch
	// between two allowed relays without changing the list itself.
	access := s.settings.Services
	if len(access.PG)+len(access.Mail)+len(access.Database)+len(access.PostgresParams)+len(access.RedisParams)+len(access.Notification) != 0 {
		options = append(options, access)
		if n := s.timeouts.notify; n != nil && n.mail != nil && !loopback(n.mail.smtp.host) {
			options = append(options, n.mail.smtp.address, n.mail.smtp.ssl)
		}
	}
	if s.settings.S3Wait != "" || s.settings.GCSWait != "" {
		options = append(options, struct{ S3Wait, GCSWait string }{s.settings.S3Wait, s.settings.GCSWait})
	}
	if s.settings.BQ != "" {
		options = append(options, struct{ BQ string }{s.settings.BQ})
	}
	if len(s.settings.BQActions) != 0 {
		options = append(options, struct{ BQActions map[string]bool }{s.settings.BQActions})
	}
	if s.logOrigin != "" {
		options = append(options, struct{ LogOrigin, Bucket, Path string }{s.logOrigin, s.logBucket, s.logPath})
	}
	opts, err := json.Marshal(options)
	if err != nil {
		j.store.Close()
		return errors.New("cannot persist execution settings")
	}
	j.execution = fmt.Sprintf("%x", sha256.Sum256(opts))
	j.failed = make(chan struct{})
	err = j.store.replay(func(data []byte) error {
		if len(data) <= sha256.Size {
			return errHistory
		}
		body := data[:len(data)-sha256.Size]
		h := sha256.Sum256(body)
		var c change
		if !bytes.Equal(h[:], data[len(body):]) || json.Unmarshal(body, &c) != nil || c.Sequence != j.sequence+1 {
			return errHistory
		}
		j.sequence++
		return s.restore(c)
	})
	if err != nil {
		j.store.Close()
		return err
	}
	for _, a := range s.attempts {
		if !a.info.Done && a.changedSettings {
			j.store.Close()
			return errors.New("unfinished attempts require the original server parameters, eval.extended-syntax, executor.task_max_run, executor.attempt_max_run, config.http, config.http_call, config.mail, param_server, service endpoint policy and pg> result limits")
		}
	}
	return nil
}
