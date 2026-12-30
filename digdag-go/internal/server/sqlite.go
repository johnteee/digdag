package server

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const (
	sqliteName    = "digdag-go.sqlite"
	sqliteHead    = `CREATE TABLE digdag_go_head (version INTEGER PRIMARY KEY CHECK(version=1), position INTEGER NOT NULL) STRICT`
	sqliteJournal = `CREATE TABLE digdag_go_journal (position INTEGER PRIMARY KEY, entry BLOB NOT NULL) STRICT`
)

func sqliteSettings(db map[string]string) error {
	if strings.TrimSpace(db["path"]) == "" || strings.ContainsRune(db["path"], 0) {
		return errors.New("database.type=sqlite requires database.path pointing to a private directory")
	}
	if v, ok := db["migrate"]; ok && v != "true" && v != "false" {
		return errors.New("database.migrate expects true or false")
	}
	for key := range db {
		if key != "type" && key != "path" && key != "migrate" {
			return errors.New("SQLite accepts only database.type, database.path and database.migrate")
		}
	}
	return nil
}

// The directory lock also excludes the flat-file backend during first use.
// Keep SQLite's exclusive lock on one connection until the writer shuts down.
type sqliteStore struct {
	dir  *os.File
	conn *sql.Conn
}

func openSQLite(path string, create bool) (storage, error) {
	dir, err := lockDirectory(path, create)
	if err != nil {
		return nil, err
	}
	s := &sqliteStore{dir: dir}
	if err := s.open(create); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *sqliteStore) open(create bool) error {
	info, err := s.dir.Stat()
	if err != nil || info.Mode().Perm()&0077 != 0 {
		return errors.New("SQLite requires a private database directory (0700)")
	}
	entries, err := s.dir.ReadDir(-1)
	if err != nil {
		return err
	}
	// A crash can leave a rollback journal. Only SQLite may recover it.
	found := false
	for _, entry := range entries {
		if entry.Name() != sqliteName && entry.Name() != sqliteName+"-journal" {
			return errHistory
		}
		info, err := entry.Info()
		if err != nil || !regularAccessFile(info) {
			return errHistory
		}
		if entry.Name() == sqliteName {
			found = true
		}
	}
	path, err := filepath.Abs(filepath.Join(s.dir.Name(), sqliteName))
	if err != nil {
		return err
	}
	if !found {
		if len(entries) != 0 {
			return errHistory
		}
		if !create {
			return errStoreUninitialized
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}

	// The path is always a literal filename, never a user-supplied DSN.
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_txlock=exclusive&_pragma=locking_mode(EXCLUSIVE)&_pragma=trusted_schema(OFF)&_synchronous=EXTRA&_defensive=true"}
	pool, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	pool.SetMaxIdleConns(0)
	defer pool.Close()
	ctx := context.Background()
	s.conn, err = pool.Conn(ctx)
	if err != nil {
		return errors.New("cannot open SQLite history")
	}
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("cannot lock SQLite history; check database integrity and writer ownership")
	}
	defer tx.Rollback()
	if !found {
		if _, err := tx.Exec(sqliteHead + `; INSERT INTO digdag_go_head VALUES (1,0); ` + sqliteJournal); err != nil {
			return errors.New("cannot initialize SQLite history")
		}
	} else {
		// Never repair an existing file by recreating missing tables or rows.
		var valid bool
		if err := tx.QueryRow(`SELECT count(*)=2 AND sum(sql=?)=1 AND sum(sql=?)=1 FROM sqlite_schema`, sqliteHead, sqliteJournal).Scan(&valid); err != nil || !valid {
			return errHistory
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !found {
		return s.dir.Sync()
	}
	return nil
}

func (s *sqliteStore) replay(apply func([]byte) error) error {
	ctx := context.Background()
	var end int64
	if err := s.conn.QueryRowContext(ctx, `SELECT position FROM digdag_go_head WHERE version=1`).Scan(&end); err != nil {
		return errHistory
	}
	return replaySQL(ctx, s.conn, `SELECT position,entry FROM digdag_go_journal ORDER BY position`, end, apply)
}

func (s *sqliteStore) append(seq int64, data []byte) error {
	tx, err := s.conn.BeginTx(context.Background(), nil)
	if err != nil {
		return errWrite
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE digdag_go_head SET position=? WHERE version=1 AND position=?`, seq, seq-1)
	if err != nil {
		return errWrite
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errWrite
	}
	if _, err := tx.Exec(`INSERT INTO digdag_go_journal VALUES (?,?)`, seq, data); err != nil {
		return errWrite
	}
	return tx.Commit()
}

func (s *sqliteStore) Close() error {
	var err error
	if s.conn != nil {
		err = s.conn.Close()
	}
	return errors.Join(err, unlockDirectory(s.dir))
}
