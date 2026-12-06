// Package metrics renders the Prometheus text format for SPEC 13.
//
// No client library: six series do not justify a dependency, and the exposition
// format is a handful of lines.
package metrics

import (
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// Label values, kept as constants so a counter and its exposed label cannot
// drift apart.
const (
	SourceGitHub  = "github"
	SourceVikunja = "vikunja"

	ReasonActor    = "actor"
	ReasonHash     = "hash"
	ReasonUnmapped = "unmapped"
	ReasonFiltered = "filtered"

	DirectionInbound  = "gh2vk"
	DirectionOutbound = "vk2gh"

	ResultOK    = "ok"
	ResultError = "error"
)

type Metrics struct {
	receivedGitHub  atomic.Int64
	receivedVikunja atomic.Int64

	droppedActor    atomic.Int64
	droppedHash     atomic.Int64
	droppedUnmapped atomic.Int64
	droppedFiltered atomic.Int64

	syncInboundOK     atomic.Int64
	syncInboundError  atomic.Int64
	syncOutboundOK    atomic.Int64
	syncOutboundError atomic.Int64

	// Held in memory and seeded at startup so that a scrape never queues
	// behind the worker on the single database connection.
	deadLetters   atomic.Int64
	lastReconcile atomic.Int64 // unix seconds
}

func New() *Metrics { return &Metrics{} }

func (m *Metrics) Received(source string) {
	switch source {
	case SourceGitHub:
		m.receivedGitHub.Add(1)
	case SourceVikunja:
		m.receivedVikunja.Add(1)
	}
}

func (m *Metrics) Dropped(reason string) {
	switch reason {
	case ReasonActor:
		m.droppedActor.Add(1)
	case ReasonHash:
		m.droppedHash.Add(1)
	case ReasonUnmapped:
		m.droppedUnmapped.Add(1)
	case ReasonFiltered:
		m.droppedFiltered.Add(1)
	}
}

func (m *Metrics) Sync(direction, result string) {
	switch {
	case direction == DirectionInbound && result == ResultOK:
		m.syncInboundOK.Add(1)
	case direction == DirectionInbound:
		m.syncInboundError.Add(1)
	case direction == DirectionOutbound && result == ResultOK:
		m.syncOutboundOK.Add(1)
	default:
		m.syncOutboundError.Add(1)
	}
}

// SetDeadLetters seeds the counter from the database at startup.
func (m *Metrics) SetDeadLetters(n int64) { m.deadLetters.Store(n) }

// DeadLetterAdded is called when one is recorded.
func (m *Metrics) DeadLetterAdded() { m.deadLetters.Add(1) }

// SetLastReconcile records a successful run. A zero time stores 0 rather than
// the Unix epoch of year one, which a dashboard would render as a real date in
// the distant past.
func (m *Metrics) SetLastReconcile(t time.Time) {
	if t.IsZero() {
		m.lastReconcile.Store(0)
		return
	}
	m.lastReconcile.Store(t.UTC().Unix())
}

// Write renders the exposition. queueDepth is read at scrape time because it
// is the only value that is meaningless when cached.
func (m *Metrics) Write(w io.Writer, queueDepth int) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }

	p("# HELP ghvk_events_received_total Webhook events accepted for processing.\n")
	p("# TYPE ghvk_events_received_total counter\n")
	p("ghvk_events_received_total{source=\"github\"} %d\n", m.receivedGitHub.Load())
	p("ghvk_events_received_total{source=\"vikunja\"} %d\n", m.receivedVikunja.Load())

	p("# HELP ghvk_events_dropped_total Events discarded, by the guard that discarded them.\n")
	p("# TYPE ghvk_events_dropped_total counter\n")
	p("ghvk_events_dropped_total{reason=\"actor\"} %d\n", m.droppedActor.Load())
	p("ghvk_events_dropped_total{reason=\"hash\"} %d\n", m.droppedHash.Load())
	p("ghvk_events_dropped_total{reason=\"unmapped\"} %d\n", m.droppedUnmapped.Load())
	p("ghvk_events_dropped_total{reason=\"filtered\"} %d\n", m.droppedFiltered.Load())

	p("# HELP ghvk_sync_total Synchronisations attempted, by direction and outcome.\n")
	p("# TYPE ghvk_sync_total counter\n")
	p("ghvk_sync_total{direction=\"gh2vk\",result=\"ok\"} %d\n", m.syncInboundOK.Load())
	p("ghvk_sync_total{direction=\"gh2vk\",result=\"error\"} %d\n", m.syncInboundError.Load())
	p("ghvk_sync_total{direction=\"vk2gh\",result=\"ok\"} %d\n", m.syncOutboundOK.Load())
	p("ghvk_sync_total{direction=\"vk2gh\",result=\"error\"} %d\n", m.syncOutboundError.Load())

	p("# HELP ghvk_queue_depth Events waiting to be processed.\n")
	p("# TYPE ghvk_queue_depth gauge\n")
	p("ghvk_queue_depth %d\n", queueDepth)

	p("# HELP ghvk_reconcile_last_success_timestamp_seconds When reconciliation last completed cleanly.\n")
	p("# TYPE ghvk_reconcile_last_success_timestamp_seconds gauge\n")
	p("ghvk_reconcile_last_success_timestamp_seconds %d\n", m.lastReconcile.Load())

	p("# HELP ghvk_dead_letter_total Work abandoned after retries were exhausted or refused.\n")
	p("# TYPE ghvk_dead_letter_total counter\n")
	p("ghvk_dead_letter_total %d\n", m.deadLetters.Load())
}
