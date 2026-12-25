package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

// All statements, including the lock acquisition, use this exact session.
// No pool checkout, implicit reconnect or retry after a lost COMMIT response.
type postgres struct {
	conn    *sql.Conn
	timeout time.Duration
}

// The journal, parameter service and pg> share connection safeguards only.
// Only a workflow query uses the application schema search path.
func postgresOptions(db map[string]string, prefix string) (string, time.Duration, error) {
	for key, value := range db {
		switch key {
		case "type", "host", "port", "database", "user", "password", "loginTimeout", "socketTimeout",
			"ssl", "sslfactory", "sslmode", "sslrootcert", "sslcert", "sslkey":
		case "migrate":
			if prefix != "database" {
				return "", 0, fmt.Errorf("unsupported %s.migrate", prefix)
			}
		default:
			return "", 0, fmt.Errorf("unsupported %s.%s", prefix, key)
		}
		if strings.IndexByte(value, 0) >= 0 {
			return "", 0, fmt.Errorf("invalid %s.%s", prefix, key)
		}
	}
	for _, key := range []string{"host", "database", "user"} {
		if db[key] == "" {
			return "", 0, fmt.Errorf("%s.%s is required", prefix, key)
		}
	}
	if !loopback(db["host"]) && db["host"] != "localhost" {
		return "", 0, fmt.Errorf("%s.host must be loopback or localhost", prefix)
	}
	for _, key := range []string{"ssl", "migrate"} {
		if v, ok := db[key]; ok && v != "true" && v != "false" {
			return "", 0, fmt.Errorf("%s.%s expects true or false", prefix, key)
		}
	}
	numbers := map[string]int{"port": 5432, "loginTimeout": 30, "socketTimeout": 1800}
	for key := range numbers {
		if raw, ok := db[key]; ok {
			n, err := strconv.ParseInt(raw, 10, 32)
			if err != nil || n <= 0 || key == "port" && n > 65535 {
				return "", 0, fmt.Errorf("invalid %s.%s", prefix, key)
			}
			numbers[key] = int(n)
		}
	}
	mode := "disable"
	if db["ssl"] != "true" {
		for k := range db {
			if k != "ssl" && strings.HasPrefix(k, "ssl") && !(k == "sslmode" && db[k] == "disable") {
				return "", 0, fmt.Errorf("%s.%s requires %s.ssl=true", prefix, k, prefix)
			}
		}
	} else {
		switch db["sslfactory"] {
		case "", "org.postgresql.ssl.NonValidatingFactory":
			mode = "require"
		case "org.postgresql.ssl.LibPQFactory":
			mode = "verify-full"
		default:
			return "", 0, fmt.Errorf("unsupported %s.sslfactory", prefix)
		}
		if m, ok := db["sslmode"]; ok {
			mode = m
		}
		switch mode {
		case "require":
			if db["sslrootcert"] != "" {
				return "", 0, fmt.Errorf("%s.sslrootcert requires verify-ca or verify-full", prefix)
			}
		case "verify-ca", "verify-full":
			if db["sslrootcert"] == "" {
				return "", 0, fmt.Errorf("%s.sslrootcert is required for verification", prefix)
			}
		default:
			return "", 0, fmt.Errorf("unsupported %s.sslmode: use require, verify-ca or verify-full", prefix)
		}
		if (db["sslcert"] != "") != (db["sslkey"] != "") {
			return "", 0, fmt.Errorf("set %s.sslcert and %s.sslkey together", prefix, prefix)
		}
		// lib/pq silently ignores a missing client certificate and otherwise
		// looks in the OS account's home, even with an isolated HOME.
		if db["sslcert"] != "" {
			if fi, err := os.Stat(db["sslcert"]); err != nil || !fi.Mode().IsRegular() {
				return "", 0, fmt.Errorf("invalid %s.sslcert", prefix)
			}
		} else if u, err := user.Current(); err == nil {
			if _, err := os.Stat(filepath.Join(u.HomeDir, ".postgresql", "postgresql.crt")); !errors.Is(err, os.ErrNotExist) {
				return "", 0, fmt.Errorf("set %s.sslcert and %s.sslkey explicitly; implicit PostgreSQL client certificates are unsupported", prefix, prefix)
			}
		}
	}
	// lib/pq imports ambient PG* settings, including options and certificate
	// paths, and panics for some of them. Never merge them with Digdag config.
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "PG") {
			return "", 0, fmt.Errorf("unset PG* environment variables; use %s.* properties", prefix)
		}
	}
	var dsn strings.Builder
	quote := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	set := func(key, value string) {
		dsn.WriteString(key + "='")
		quote.WriteString(&dsn, value)
		dsn.WriteString("' ")
	}
	set("host", db["host"])
	set("port", strconv.Itoa(numbers["port"]))
	set("dbname", db["database"])
	set("user", db["user"])
	set("password", db["password"])
	set("connect_timeout", strconv.Itoa(numbers["loginTimeout"]))
	set("sslmode", mode)
	if mode == "verify-ca" {
		set("sslsni", "0")
	} // CA only, no hostname check
	for _, key := range []string{"sslrootcert", "sslcert", "sslkey"} {
		if db[key] != "" {
			set(key, db[key])
		}
	}
	if prefix == "pg" {
		set("TimeZone", "UTC")
		set("standard_conforming_strings", "on")
	} else {
		set("search_path", "pg_catalog")
	}
	set("synchronous_commit", "on")
	set("application_name", "digdag-go")
	return dsn.String(), time.Duration(numbers["socketTimeout"]) * time.Second, nil
}

func openPostgres(db map[string]string) (storage, error) {
	dsn, timeout, err := postgresOptions(db, "database")
	if err != nil {
		return nil, err
	}
	connector, err := pq.NewConnector(dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection settings")
	}
	pool := sql.OpenDB(connector)
	pool.SetMaxIdleConns(0)
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, errors.New("PostgreSQL connection failed; check database settings, credentials and TLS")
	}
	p := &postgres{conn, timeout}
	if err := p.initialize(ctx, db["migrate"] != "false"); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

// Separate, versioned Go data only. Do not create even an empty schema
// beside Java tables, or bootstrap a new log when a marker is missing.
func (p *postgres) initialize(ctx context.Context, create bool) error {
	var owner bool
	if err := p.conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(1684629351,1)`).Scan(&owner); err != nil || !owner {
		return errors.New("cannot lock PostgreSQL database; use one server per store")
	}
	var exists, foreign bool
	err := p.conn.QueryRowContext(ctx, `SELECT to_regnamespace('digdag_go') IS NOT NULL,
		EXISTS (SELECT FROM pg_namespace WHERE nspname !~ '^pg_' AND nspname NOT IN ('information_schema','public','digdag_go'))
		OR EXISTS (SELECT FROM pg_class WHERE relnamespace='public'::regnamespace)
		OR EXISTS (SELECT FROM pg_proc WHERE pronamespace='public'::regnamespace)
		OR EXISTS (SELECT FROM pg_type WHERE typnamespace='public'::regnamespace)
		OR EXISTS (SELECT FROM pg_class WHERE relnamespace=to_regnamespace('digdag_go') AND relkind!='i'
			AND (relkind!='r' OR relpersistence!='p' OR relname NOT IN ('head','journal')) )`).Scan(&exists, &foreign)
	if err != nil || foreign {
		return errHistory
	}
	if exists {
		return nil
	}
	if !create {
		return errors.New("database.migrate=false: Go database is not initialized")
	}
	// One simple-query message is a single PostgreSQL transaction.
	_, err = p.conn.ExecContext(ctx, `CREATE SCHEMA digdag_go;
		CREATE TABLE digdag_go.head (version int PRIMARY KEY CHECK(version=1), position bigint NOT NULL);
		INSERT INTO digdag_go.head VALUES (1,0);
		CREATE TABLE digdag_go.journal (position bigint PRIMARY KEY, entry bytea NOT NULL)`)
	if err != nil {
		return errors.New("cannot initialize dedicated PostgreSQL database")
	}
	return nil
}

const ownsLock = `EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid()
	AND classid=1684629351 AND objid=1 AND objsubid=2 AND granted)`

func (p *postgres) replay(apply func([]byte) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	var end int64
	if err := p.conn.QueryRowContext(ctx, `SELECT position FROM digdag_go.head WHERE version=1 AND `+ownsLock).Scan(&end); err != nil {
		return errHistory
	}
	rows, err := p.conn.QueryContext(ctx, `SELECT position,entry FROM digdag_go.journal ORDER BY position`)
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

func (p *postgres) append(seq int64, data []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	res, err := p.conn.ExecContext(ctx, `WITH advance AS (
		UPDATE digdag_go.head SET position=$1 WHERE version=1 AND position=$1::bigint-1 AND `+ownsLock+` RETURNING position)
		INSERT INTO digdag_go.journal SELECT position,$2 FROM advance`, seq, data)
	if err != nil {
		return errWrite
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errWrite
	}
	return nil
}

// Detect an idle disconnect even with scheduling disabled. Writes test the
// lock again inside their statement; a heartbeat alone is not a fence.
func (j *journal) checkOwner(p *postgres) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.broken() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), min(p.timeout, 5*time.Second))
	defer cancel()
	var owner bool
	if err := p.conn.QueryRowContext(ctx, `SELECT `+ownsLock).Scan(&owner); err != nil || !owner {
		close(j.failed)
	}
}

func (p *postgres) Close() error { return p.conn.Close() }
