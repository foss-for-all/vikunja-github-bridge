package store

import (
	"path/filepath"
	"testing"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenMigratesAndIsIdempotent(t *testing.T) {
	// Nested path: Open must create the directory, as /data does on a fresh volume.
	path := filepath.Join(t.TempDir(), "nested", "ghvk.db")

	s := open(t, path)
	v, err := s.Version()
	if err != nil {
		t.Fatal(err)
	}
	if v != len(migrations) {
		t.Fatalf("version = %d, want %d", v, len(migrations))
	}
	for _, table := range []string{"link", "seen_delivery", "kv", "dead_letter"} {
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("table %s missing", table)
		}
	}
	var mode string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	s.Close()

	// Reopening must not rerun a migration.
	s2 := open(t, path)
	if v2, err := s2.Version(); err != nil || v2 != v {
		t.Fatalf("reopen version = %d (%v), want %d", v2, err, v)
	}
}

func TestKV(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "ghvk.db"))

	if _, ok, err := s.GetKV("absent"); err != nil || ok {
		t.Fatalf("absent key: ok=%v err=%v", ok, err)
	}
	if err := s.SetKV("cursor", "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKV("cursor", "b"); err != nil {
		t.Fatal(err)
	}
	v, ok, err := s.GetKV("cursor")
	if err != nil || !ok || v != "b" {
		t.Fatalf("got %q ok=%v err=%v, want \"b\"", v, ok, err)
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ghvk.db")
	s := open(t, path)
	if _, err := s.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	if _, err := Open(path); err == nil {
		t.Fatal("want error when the database is newer than the binary")
	}
}
