// Package store owns the SQLite state: schema, migrations and link CRUD.
//
// The database is the only writable state (DEPLOY 4.2); the config mount is
// read-only. Timestamps are unix epoch seconds in UTC (DEPLOY 4.7).
package store

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

// migrations is append-only. The applied count is PRAGMA user_version.
var migrations = [][]string{
	{
		`CREATE TABLE link (
			repo          TEXT    NOT NULL,
			issue_number  INTEGER NOT NULL,
			project_id    INTEGER NOT NULL,
			task_id       INTEGER NOT NULL,
			gh_hash       TEXT,
			vk_hash       TEXT,
			updated_at    INTEGER NOT NULL,
			PRIMARY KEY (repo, issue_number)
		)`,
		`CREATE UNIQUE INDEX link_task ON link(task_id)`,
		`CREATE TABLE seen_delivery (
			id      TEXT PRIMARY KEY,
			seen_at INTEGER NOT NULL
		)`,
		`CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT NOT NULL)`,
		`CREATE TABLE dead_letter (
			id        INTEGER PRIMARY KEY AUTOINCREMENT,
			source    TEXT NOT NULL,
			payload   TEXT NOT NULL,
			err       TEXT NOT NULL,
			failed_at INTEGER NOT NULL
		)`,
	},
}

// Open prepares the database at path, creating its directory and applying any
// pending migrations.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// A single worker goroutine serializes writes (SPEC 3); one connection
	// keeps the WAL writer and the busy_timeout pragma consistent.
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate() error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this binary supports (%d)", version, len(migrations))
	}
	for v := version; v < len(migrations); v++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		for _, stmt := range migrations[v] {
			if _, err := tx.Exec(stmt); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %d: %w", v+1, err)
			}
		}
		// PRAGMA takes no bind parameters, and v is loop-bounded.
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
	}
	return nil
}

// Version reports the applied schema version.
func (s *Store) Version() (int, error) {
	var v int
	err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v)
	return v, err
}

// GetKV returns the value for k; ok is false when the key is absent.
func (s *Store) GetKV(k string) (v string, ok bool, err error) {
	err = s.db.QueryRow(`SELECT v FROM kv WHERE k = ?`, k).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// SetKV upserts k.
func (s *Store) SetKV(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)
		ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v)
	return err
}

func (s *Store) Close() error { return s.db.Close() }
