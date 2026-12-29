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
	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
)

// All statements, including the lock acquisition, use this exact session.
// No pool checkout, implicit reconnect or retry after a lost COMMIT response.
type postgres struct {
	conn    *sql.Conn
	timeout time.Duration
}

// The journal, parameter service and pg> share connection safeguards only.
// Only a workflow query uses the application schema search path.
func postgresSettings(db map[string]string, prefix string, allowed config.Endpoints) (string, map[string]int, error) {
	for key, value := range db {
		switch key {
		case "type", "host", "port", "database", "user", "password", "loginTimeout", "socketTimeout",
			"ssl", "sslfactory", "sslmode", "sslrootcert", "sslcert", "sslkey":
		case "migrate":
			if prefix != "database" {
				return "", nil, fmt.Errorf("unsupported %s.migrate", prefix)
			}
		default:
			return "", nil, fmt.Errorf("unsupported %s.%s", prefix, key)
		}
		if strings.IndexByte(value, 0) >= 0 {
			return "", nil, fmt.Errorf("invalid %s.%s", prefix, key)
		}
	}
	for _, key := range []string{"host", "database", "user"} {
		if db[key] == "" {
			return "", nil, fmt.Errorf("%s.%s is required", prefix, key)
		}
	}
	for _, key := range []string{"ssl", "migrate"} {
		if v, ok := db[key]; ok && v != "true" && v != "false" {
			return "", nil, fmt.Errorf("%s.%s expects true or false", prefix, key)
		}
	}
	numbers := map[string]int{"port": 5432, "loginTimeout": 30, "socketTimeout": 1800}
	for key := range numbers {
		if raw, ok := db[key]; ok {
			n, err := strconv.ParseInt(raw, 10, 32)
			if err != nil || n <= 0 || key == "port" && n > 65535 {
				return "", nil, fmt.Errorf("invalid %s.%s", prefix, key)
			}
			numbers[key] = int(n)
		}
	}
	remote := !loopback(db["host"]) && db["host"] != "localhost"
	if remote {
		if !allowed.Allows(db["host"], strconv.Itoa(numbers["port"])) {
			return "", nil, fmt.Errorf("%s.host must be loopback or localhost, or an explicitly allowed endpoint", prefix)
		}
		if db["ssl"] != "true" {
			return "", nil, fmt.Errorf("remote %s requires ssl=true", prefix)
		}
	}
	mode := "disable"
	if db["ssl"] != "true" {
		for k := range db {
			if k != "ssl" && strings.HasPrefix(k, "ssl") && !(k == "sslmode" && db[k] == "disable") {
				return "", nil, fmt.Errorf("%s.%s requires %s.ssl=true", prefix, k, prefix)
			}
		}
	} else {
		switch db["sslfactory"] {
		case "":
			mode = "require"
			if remote {
				mode = "verify-full"
			}
		case "org.postgresql.ssl.NonValidatingFactory":
			if remote {
				return "", nil, fmt.Errorf("remote %s does not allow a non-verifying sslfactory", prefix)
			}
			mode = "require"
		case "org.postgresql.ssl.LibPQFactory":
			mode = "verify-full"
		default:
			return "", nil, fmt.Errorf("unsupported %s.sslfactory", prefix)
		}
		if m, ok := db["sslmode"]; ok {
			mode = m
		}
		if remote && mode != "verify-full" {
			return "", nil, fmt.Errorf("remote %s requires sslmode=verify-full", prefix)
		}
		switch mode {
		case "require":
			if db["sslrootcert"] != "" {
				return "", nil, fmt.Errorf("%s.sslrootcert requires verify-ca or verify-full", prefix)
			}
		case "verify-ca", "verify-full":
			if root, set := db["sslrootcert"]; root == "" && (!remote || set) {
				return "", nil, fmt.Errorf("%s.sslrootcert is required for verification", prefix)
			}
		default:
			return "", nil, fmt.Errorf("unsupported %s.sslmode: use require, verify-ca or verify-full", prefix)
		}
		if (db["sslcert"] != "") != (db["sslkey"] != "") {
			return "", nil, fmt.Errorf("set %s.sslcert and %s.sslkey together", prefix, prefix)
		}
	}
	return mode, numbers, nil
}

// lib/pq silently ignores a missing client certificate and otherwise looks
// in the OS account's home, even with an isolated HOME.
func checkPGCertificate(cert, prefix string) error {
	if cert != "" {
		if fi, err := os.Stat(cert); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("invalid %s.sslcert", prefix)
		}
	} else if u, err := user.Current(); err == nil {
		if _, err := os.Stat(filepath.Join(u.HomeDir, ".postgresql", "postgresql.crt")); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("set %s.sslcert and %s.sslkey explicitly; implicit PostgreSQL client certificates are unsupported", prefix, prefix)
		}
	}
	return nil
}

func postgresOptions(db map[string]string, prefix string, allowed config.Endpoints) (string, time.Duration, error) {
	mode, numbers, err := postgresSettings(db, prefix, allowed)
	if err != nil {
		return "", 0, err
	}
	if db["ssl"] == "true" {
		if err := checkPGCertificate(db["sslcert"], prefix); err != nil {
			return "", 0, err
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

func newPGConnector(db map[string]string, prefix string, allowed config.Endpoints) (*paramConnector, error) {
	dsn, timeout, err := postgresOptions(db, prefix, allowed)
	if err != nil {
		return nil, err
	}
	c, err := pq.NewConnector(dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection settings")
	}
	return &paramConnector{Connector: *c, timeout: timeout, history: prefix == "database", tls: db["ssl"] == "true", cert: db["sslcert"]}, nil
}

type postgresMode uint8

const (
	postgresPrimary  postgresMode = iota
	postgresExisting              // scheduler checking a previously published definition
	postgresStandby
)

func openPostgres(ctx context.Context, db map[string]string, allowed config.Endpoints, mode postgresMode) (storage, error) {
	connector, err := newPGConnector(db, "database", allowed)
	if err != nil {
		return nil, err
	}
	timeout := connector.timeout
	pool := sql.OpenDB(connector)
	pool.SetMaxIdleConns(0)
	defer pool.Close()
	login, cancel := context.WithTimeout(ctx, timeout)
	conn, err := pool.Conn(login)
	cancel()
	if err != nil {
		return nil, errors.New("PostgreSQL connection failed; check database settings, credentials and TLS")
	}
	p := &postgres{conn, timeout}
	if err := p.lock(ctx, mode == postgresStandby); err != nil {
		p.Close()
		return nil, err
	}
	initCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := p.initialize(initCtx, mode == postgresPrimary && db["migrate"] != "false"); err != nil {
		p.Close()
		if mode == postgresStandby && errors.Is(err, errPostgresUninitialized) {
			return nil, errors.New("server.standby requires an initialized Go PostgreSQL database")
		}
		return nil, err
	}
	return p, nil
}

// Only a definite "busy" permits another try, on this same connection.
// Each round trip has a deadline; a healthy owner can keep the lock indefinitely.
func (p *postgres) lock(ctx context.Context, standby bool) error {
	var tick *time.Ticker
	for {
		probe, cancel := context.WithTimeout(ctx, min(p.timeout, 5*time.Second))
		var owner bool
		err := p.conn.QueryRowContext(probe, `SELECT pg_try_advisory_lock(1684629351,1)`).Scan(&owner)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("cannot check PostgreSQL writer lock")
		}
		if owner {
			return nil
		}
		if !standby {
			return errors.New("cannot lock PostgreSQL database; use one server per store")
		}
		if tick == nil {
			run.Logf(run.LogInfo, "Standby waiting for PostgreSQL writer lock")
			tick = time.NewTicker(time.Second)
			defer tick.Stop()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

var errPostgresUninitialized = errors.New("database.migrate=false: Go database is not initialized")

// Separate, versioned Go data only. Do not create even an empty schema
// beside Java tables, or bootstrap a new log when a marker is missing.
func (p *postgres) initialize(ctx context.Context, create bool) error {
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
		return errPostgresUninitialized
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
