package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSeenDelivery(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "ghvk.db"))

	seen, err := s.SeenDelivery("abc")
	if err != nil || seen {
		t.Fatalf("first call: seen=%v err=%v, want false", seen, err)
	}
	for i := range 2 {
		seen, err = s.SeenDelivery("abc")
		if err != nil || !seen {
			t.Fatalf("repeat %d: seen=%v err=%v, want true", i, seen, err)
		}
	}
	if seen, err := s.SeenDelivery("def"); err != nil || seen {
		t.Fatalf("different id: seen=%v err=%v, want false", seen, err)
	}
}

func TestPurgeDeliveries(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "ghvk.db"))

	if _, err := s.SeenDelivery("recent"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-48 * time.Hour).Unix()
	if _, err := s.db.Exec(`INSERT INTO seen_delivery (id, seen_at) VALUES (?, ?)`, "stale", old); err != nil {
		t.Fatal(err)
	}

	n, err := s.PurgeDeliveries(time.Now().UTC().Add(-24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("purged %d rows, want 1", n)
	}
	if seen, _ := s.SeenDelivery("recent"); !seen {
		t.Error("purge removed a row inside the retention window")
	}
	if seen, _ := s.SeenDelivery("stale"); seen {
		t.Error("stale row survived the purge")
	}
}
