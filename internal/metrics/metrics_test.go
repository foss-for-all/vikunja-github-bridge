package metrics

import (
	"strings"
	"testing"
	"time"
)

func render(m *Metrics, depth int) string {
	var b strings.Builder
	m.Write(&b, depth)
	return b.String()
}

func TestExposition(t *testing.T) {
	m := New()
	m.Received(SourceGitHub)
	m.Received(SourceGitHub)
	m.Received(SourceVikunja)
	m.Dropped(ReasonActor)
	m.Dropped(ReasonHash)
	m.Sync(DirectionInbound, ResultOK)
	m.Sync(DirectionOutbound, ResultError)
	m.SetDeadLetters(3)
	m.DeadLetterAdded()
	m.SetLastReconcile(time.Unix(1755000000, 0))

	out := render(m, 7)
	for _, want := range []string{
		`ghvk_events_received_total{source="github"} 2`,
		`ghvk_events_received_total{source="vikunja"} 1`,
		`ghvk_events_dropped_total{reason="actor"} 1`,
		`ghvk_events_dropped_total{reason="hash"} 1`,
		`ghvk_events_dropped_total{reason="unmapped"} 0`,
		`ghvk_sync_total{direction="gh2vk",result="ok"} 1`,
		`ghvk_sync_total{direction="vk2gh",result="error"} 1`,
		"ghvk_queue_depth 7",
		"ghvk_reconcile_last_success_timestamp_seconds 1755000000",
		"ghvk_dead_letter_total 4",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// Every series needs its HELP and TYPE lines or a scrape rejects the payload.
func TestEverySeriesIsDeclared(t *testing.T) {
	out := render(New(), 0)
	for _, name := range []string{
		"ghvk_events_received_total", "ghvk_events_dropped_total", "ghvk_sync_total",
		"ghvk_queue_depth", "ghvk_reconcile_last_success_timestamp_seconds",
		"ghvk_dead_letter_total",
	} {
		if !strings.Contains(out, "# HELP "+name+" ") {
			t.Errorf("%s has no HELP line", name)
		}
		if !strings.Contains(out, "# TYPE "+name+" ") {
			t.Errorf("%s has no TYPE line", name)
		}
	}
}

// A counter that has never been incremented must still be exposed as zero,
// otherwise a rate query has nothing to work from until the first event.
func TestZeroSeriesArePresent(t *testing.T) {
	out := render(New(), 0)
	if n := strings.Count(out, "ghvk_events_dropped_total{"); n != 4 {
		t.Errorf("dropped series count = %d, want 4", n)
	}
	if n := strings.Count(out, "ghvk_sync_total{"); n != 4 {
		t.Errorf("sync series count = %d, want 4", n)
	}
}

func TestUnknownLabelsAreIgnored(t *testing.T) {
	m := New()
	m.Received("nonsense")
	m.Dropped("nonsense")
	if strings.Contains(render(m, 0), "nonsense") {
		t.Error("an unknown label reached the exposition")
	}
}

// Never having reconciled must expose 0, not the zero time as an epoch.
func TestLastReconcileZeroTime(t *testing.T) {
	m := New()
	m.SetLastReconcile(time.Time{})
	out := render(m, 0)
	if !strings.Contains(out, "ghvk_reconcile_last_success_timestamp_seconds 0\n") {
		t.Errorf("zero time was not exposed as 0:\n%s", out)
	}
}
