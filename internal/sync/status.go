package sync

import (
	"sync/atomic"
	"time"
)

// Status answers /healthz from memory.
//
// The database is behind a single connection, so a health probe that read from
// it would queue behind whatever the worker is writing. The container health
// check allows five seconds and the busy timeout is five seconds, which leaves
// no margin before Docker restarts a process that is merely busy.
type Status struct {
	// Unix seconds of the last successful reconcile, 0 when there has been
	// none. Reconciliation also persists this so a restart can seed it.
	lastReconcile atomic.Int64
	depth         func() int
}

// NewStatus seeds the last reconcile time, usually from the kv table, and takes
// a queue depth function. depth may be nil before the queue exists.
func NewStatus(lastReconcile time.Time, depth func() int) *Status {
	s := &Status{depth: depth}
	if !lastReconcile.IsZero() {
		s.lastReconcile.Store(lastReconcile.UTC().Unix())
	}
	return s
}

func (s *Status) QueueDepth() int {
	if s.depth == nil {
		return 0
	}
	return s.depth()
}

func (s *Status) LastReconcile() time.Time {
	sec := s.lastReconcile.Load()
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

// SetQueueDepth installs the queue accessor once the engine exists. The status
// is built first so it can seed itself from the store before anything else
// starts.
func (s *Status) SetQueueDepth(depth func() int) { s.depth = depth }

// SetLastReconcile records a successful reconcile.
func (s *Status) SetLastReconcile(t time.Time) {
	s.lastReconcile.Store(t.UTC().Unix())
}
