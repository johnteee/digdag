package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

type pgWrite struct {
	prefix, schema, table string
	cleanup               time.Duration
}

func preparePGWrite(job run.PGTask) (pgWrite, error) {
	var w pgWrite
	for _, key := range []string{"insert_into", "create_table"} {
		v := job.Params.Get(key)
		if v == nil {
			continue
		}
		if w.prefix != "" {
			return w, errors.New("pg> cannot combine insert_into and create_table")
		}
		name, _ := v.(string)
		parts := strings.SplitN(name, ".", 2)
		for i, part := range parts {
			if !pgIdentifier(part) {
				return w, fmt.Errorf("pg> invalid %s table", key)
			}
			parts[i] = pq.QuoteIdentifier(part)
		}
		ref := strings.Join(parts, ".")
		if key == "insert_into" {
			w.prefix = "INSERT INTO " + ref + "\n"
		} else {
			w.prefix = "DROP TABLE IF EXISTS " + ref + "; CREATE TABLE " + ref + " AS\n"
		}
	}
	if v := job.Params.Get("strict_transaction"); v != nil {
		switch fmt.Sprint(v) {
		case "false":
			return w, nil
		case "true":
		default:
			return w, errors.New("pg> strict_transaction expects true or false")
		}
	}
	w.table, w.cleanup = "__digdag_status", 24*time.Hour
	if v := job.Params.Get("status_table"); v != nil {
		w.table, _ = v.(string)
		if !pgIdentifier(w.table) {
			return w, errors.New("pg> invalid status_table")
		}
	}
	if v := job.Params.Get("status_table_schema"); v != nil {
		w.schema, _ = v.(string)
		if !pgIdentifier(w.schema) {
			return w, errors.New("pg> invalid status_table_schema")
		}
	}
	if v := job.Params.Get("status_table_cleanup"); v != nil {
		d, err := schedule.ParseDuration("status_table_cleanup", fmt.Sprint(v))
		if err != nil {
			return w, err
		}
		w.cleanup = d
	}
	return w, nil
}

func (w pgWrite) reserve(ctx context.Context, conn *sql.Conn, queryID string) (string, error) {
	// Qualify the status table even when using the default schema. A script
	// may change search_path, but must complete against the original row.
	if w.schema == "" {
		if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&w.schema); err != nil {
			return "", errors.New("pg> cannot resolve status table schema")
		}
	}
	ref := pq.QuoteIdentifier(w.schema) + "." + pq.QuoteIdentifier(w.table)
	// Concurrent first uses of CREATE TABLE IF NOT EXISTS can still race in
	// pg_type. Serialize just the DDL in one implicit transaction, not jobs.
	_, err := conn.ExecContext(ctx, `SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext('digdag:pg:status'));
		CREATE TABLE IF NOT EXISTS `+ref+` (query_id text NOT NULL UNIQUE, created_at timestamptz NOT NULL, completed_at timestamptz)`)
	if err != nil {
		return "", errors.New("pg> cannot create status table; check schema and permissions")
	}
	// Like the JDBC worker, commit an incomplete identity before user SQL.
	_, err = conn.ExecContext(ctx, `INSERT INTO `+ref+` (query_id, created_at) VALUES ($1, CURRENT_TIMESTAMP) ON CONFLICT (query_id) DO NOTHING`, queryID)
	if err != nil {
		return "", errors.New("pg> cannot reserve status row")
	}
	return ref, nil
}

func (w pgWrite) execute(ctx context.Context, conn *sql.Conn, job run.PGTask) (*run.Poll, error) {
	var ref string
	var err error
	if w.table != "" {
		ref, err = w.reserve(ctx, conn, job.State.QueryID)
		if err != nil {
			return nil, err
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.New("pg> cannot begin transaction")
	}
	defer tx.Rollback()
	if ref != "" {
		var done bool
		err := tx.QueryRowContext(ctx, `SELECT completed_at IS NOT NULL FROM `+ref+` WHERE query_id=$1 FOR UPDATE NOWAIT`, job.State.QueryID).Scan(&done)
		var pgErr *pq.Error
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			interval := max(1, job.State.Interval)
			state := job.State
			state.Interval = min(1200, interval*2)
			return &run.Poll{State: state, At: time.Now().UTC().Add(time.Duration(interval) * time.Second)}, nil
		}
		if err != nil {
			return nil, errors.New("pg> cannot lock status row")
		}
		if done {
			return nil, nil
		}
	}
	// Let PostgreSQL parse the entire script, including comments and quoted
	// semicolons. SPI forbids transaction control inside EXECUTE: a COMMIT in
	// the file cannot detach a write from the completion stamp or rollback.
	body := "BEGIN EXECUTE " + pq.QuoteLiteral(w.prefix+job.SQL) + "; END;"
	if _, err := tx.ExecContext(ctx, "DO LANGUAGE plpgsql "+pq.QuoteLiteral(body)); err != nil {
		return nil, errors.New("pg> failed to execute SQL script")
	}
	if ref != "" {
		r, err := tx.ExecContext(ctx, `UPDATE `+ref+` SET completed_at=CURRENT_TIMESTAMP WHERE query_id=$1`, job.State.QueryID)
		if err != nil {
			return nil, errors.New("pg> cannot complete status row")
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			return nil, errors.New("pg> lost status row")
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("pg> COMMIT not acknowledged (queryId %s): %w", job.State.QueryID, run.ErrUnknown)
	}
	if ref != "" {
		// Cleanup is best-effort. A failure here must never retry the action.
		_, err := conn.ExecContext(ctx, `DELETE FROM `+ref+` WHERE completed_at < CURRENT_TIMESTAMP - $1 * INTERVAL '1 second'`, int64(w.cleanup/time.Second))
		if err != nil && job.Log != nil {
			job.Log.Message("WARN", "pg> could not clean up completed status rows")
		}
	}
	return nil, nil
}
