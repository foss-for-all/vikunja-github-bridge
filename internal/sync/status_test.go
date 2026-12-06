package sync

import (
	"testing"
	"time"
)

func TestStatus(t *testing.T) {
	s := NewStatus(time.Time{}, nil)
	if !s.LastReconcile().IsZero() {
		t.Error("a fresh status reported a reconcile")
	}
	if s.QueueDepth() != 0 {
		t.Error("a nil depth function did not report 0")
	}

	seeded := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)
	s = NewStatus(seeded, func() int { return 7 })
	if !s.LastReconcile().Equal(seeded) {
		t.Errorf("last reconcile = %v, want %v", s.LastReconcile(), seeded)
	}
	if s.QueueDepth() != 7 {
		t.Errorf("queue depth = %d, want 7", s.QueueDepth())
	}

	later := seeded.Add(15 * time.Minute)
	s.SetLastReconcile(later)
	if !s.LastReconcile().Equal(later) {
		t.Errorf("last reconcile = %v, want %v", s.LastReconcile(), later)
	}
	if s.LastReconcile().Location() != time.UTC {
		t.Error("last reconcile is not UTC")
	}
}

func TestStatusIsConcurrencySafe(t *testing.T) {
	s := NewStatus(time.Time{}, nil)
	done := make(chan struct{})
	go func() {
		for i := range 1000 {
			s.SetLastReconcile(time.Unix(int64(i)+1, 0))
		}
		close(done)
	}()
	for range 1000 {
		s.LastReconcile()
	}
	<-done
}
