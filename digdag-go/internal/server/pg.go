package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

// pg> executes trusted project SQL, never on the history or parameter pool.
type pgService struct {
	historyDB, paramDB string
	limits             config.PGLimits
}

// Resolve one snapshot of the requested connection settings. Don't expose
// them to expressions, task state, diagnostic messages or child processes.
func (s *server) pgSettings(project id, params *config.Object) (map[string]string, error) {
	password := "password"
	if v := params.Get("password_override"); v != nil {
		name, ok := v.(string)
		if !ok || name == "" {
			return nil, errors.New("pg> invalid password_override")
		}
		password = name
	}
	var sealed map[string][]byte
	if s.localProject == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		sealed = get(s.projects, string(project)).secrets
	}
	db := make(map[string]string)
	for _, key := range []string{"host", "port", "user", "database", "schema", "ssl", "connect_timeout", "socket_timeout", "password"} {
		name := key
		if key == "password" {
			name = password
		}
		value, ok, err := s.localConnectionSecret("pg." + name)
		if err != nil {
			return nil, err
		}
		if data := sealed["pg."+name]; data != nil {
			plain, err := s.secrets.Open(nil, nil, data, []byte(string(project)+":pg."+name))
			if err != nil {
				return nil, errors.New("pg> cannot open project secret")
			}
			value, ok = string(plain), true
		}
		if ok {
			db[key] = value
		} else if key == "password" {
			if params.Get("password_override") != nil {
				return nil, errors.New("pg> password_override secret not found")
			}
		} else if v := params.Get(key); v != nil {
			switch v.(type) {
			case string, int64, bool:
				db[key] = fmt.Sprint(v)
			default:
				return nil, fmt.Errorf("pg> invalid %s", key)
			}
		}
	}
	return db, nil
}

var unsupportedPGOptions = [...]string{"sslmode", "sslfactory", "sslrootcert", "sslcert", "sslkey"}

func (s *server) pgOptions(project id, params *config.Object) (map[string]string, string, error) {
	for _, key := range unsupportedPGOptions {
		if params.Has(key) {
			return nil, "", fmt.Errorf("pg> unsupported %s", key)
		}
	}
	db, err := s.pgSettings(project, params)
	if err != nil {
		return nil, "", err
	}
	if name := db["database"]; name != "" && (name == s.pg.historyDB || name == s.pg.paramDB) {
		return nil, "", errors.New("pg> requires a separate database from history and param_server")
	}
	schema, ok := db["schema"]
	if ok && !pgIdentifier(schema) {
		return nil, "", errors.New("pg> invalid schema")
	}
	delete(db, "schema")
	for key, option := range map[string]string{"connect_timeout": "loginTimeout", "socket_timeout": "socketTimeout"} {
		if raw, ok := db[key]; ok {
			d, err := schedule.ParseDuration(key, raw)
			if err != nil || d <= 0 {
				return nil, "", fmt.Errorf("pg> %s requires a positive duration", key)
			}
			db[option] = strconv.FormatInt(int64(d/time.Second), 10)
			delete(db, key)
		}
	}
	access := s.settings.Services
	if access.PGRootCert != "" && !loopback(db["host"]) && db["host"] != "localhost" {
		db["sslrootcert"] = access.PGRootCert
	}
	return db, schema, nil
}

// A project secret can change between polls, even between two approved hosts.
// A query ID only fences writes within the same database and status table.
// Keep the binding private and allow password rotation.
func (w pgWrite) target(id string, db map[string]string, schema string) string {
	port := db["port"]
	if port == "" {
		port = "5432"
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s", id, strings.ToLower(db["host"]), port,
		db["database"], db["user"], schema, w.schema, w.table)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (s *server) runPG(ctx context.Context, project id, job run.PGTask) (*config.Object, *run.Poll, error) {
	options, schema, err := s.pgOptions(project, job.Params)
	if err != nil {
		return nil, nil, err
	}
	allowed := s.settings.Services.PG
	connector, err := newPGConnector(options, "pg", allowed)
	if err != nil {
		return nil, nil, err
	}
	var write pgWrite
	if job.Read == nil {
		write, err = preparePGWrite(job)
		if err != nil {
			return nil, nil, err
		}
		if job.State.QueryID == "" {
			// The scheduler commits the identity before the first possible
			// effect. Direct retries retain it; a new generation doesn't.
			state := run.PollState{QueryID: uuid()}
			if len(allowed) != 0 {
				state.QueryTarget = write.target(state.QueryID, options, schema)
			}
			return nil, &run.Poll{At: time.Now().UTC(), State: state}, nil
		}
	}
	if len(allowed) != 0 && job.State.QueryID != "" && (job.Read != nil || job.State.QueryTarget != write.target(job.State.QueryID, options, schema)) {
		return nil, nil, errors.New("pg> write destination changed while the query was pending")
	}
	// Keep the exact session, including the schema, until the result is
	// drained or COMMIT acknowledged. Never let sql.DB resend a statement.
	db := sql.OpenDB(connector)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, errors.New("pg> connection failed; check settings, credentials and TLS")
	}
	defer conn.Close()
	if schema != "" {
		if _, err := conn.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path',$1,false)`, pq.QuoteIdentifier(schema)); err != nil {
			return nil, nil, errors.New("pg> cannot set schema")
		}
	}
	if job.Read != nil {
		store, err := pgRead(ctx, conn, job, s.pg.limits)
		return store, nil, err
	}
	poll, err := write.execute(ctx, conn, job)
	return nil, poll, err
}

func pgRead(ctx context.Context, conn *sql.Conn, job run.PGTask, limits config.PGLimits) (*config.Object, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, errors.New("pg> cannot begin read-only transaction")
	}
	defer tx.Rollback()
	// Force the extended protocol: even without bind parameters PostgreSQL
	// must parse exactly one statement, not a script ending in a SELECT.
	stmt, err := tx.PrepareContext(ctx, job.SQL)
	if err != nil {
		return nil, errors.New("pg> expected a single valid read-only query")
	}
	defer stmt.Close()
	rows, err := stmt.QueryContext(ctx)
	if err != nil {
		return nil, errors.New("pg> read-only query failed")
	}
	defer rows.Close()
	return job.Read(rows, limits)
}

// PostgreSQL silently truncates long identifiers. Never let a typo select
// another table, especially the target of a DROP TABLE.
func pgIdentifier(name string) bool {
	return name != "" && len(name) <= 63 && strings.IndexByte(name, 0) < 0
}
