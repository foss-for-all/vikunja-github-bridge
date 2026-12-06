package sync

import (
	"context"
	"testing"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
)

// runEngine starts the worker and returns a stop function that waits for it.
func runEngine(t *testing.T, r *rig) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.engine.Run(ctx)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not stop")
		}
	}
}

// SPEC 14 test 5, end to end: five events for one issue reach the API once.
func TestEngineCoalescesRepeatedEvents(t *testing.T) {
	r := newRig(t, func(c *config.Config) { c.Debounce = config.Duration(testDebounce) })
	stop := runEngine(t, r)

	for i := range 5 {
		ev := issueEvent("edited", func(e *gh.Event) {
			e.Issue.Title = "edit " + string(rune('a'+i))
		})
		r.engine.GitHub(ev)
		time.Sleep(testDebounce / 5)
	}
	time.Sleep(testSettle)
	stop()

	if n := r.vk.count("CreateTask"); n != 1 {
		t.Fatalf("CreateTask called %d times, want 1: %v", n, r.vk.calls)
	}
	link, err := r.store.LinkByIssue("example-org/example-repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	// Only the final edit survives the quiet period.
	if title := r.vk.tasks[link.TaskID].Title; title != "edit e" {
		t.Errorf("task title = %q, want the last edit", title)
	}
}

// Two different issues are independent.
func TestEngineKeepsIssuesSeparate(t *testing.T) {
	r := newRig(t, func(c *config.Config) { c.Debounce = config.Duration(testDebounce) })
	stop := runEngine(t, r)

	r.engine.GitHub(issueEvent("opened"))
	r.engine.GitHub(issueEvent("opened", func(e *gh.Event) { e.Issue.Number = 43 }))
	time.Sleep(testSettle)
	stop()

	if n := r.vk.count("CreateTask"); n != 2 {
		t.Fatalf("CreateTask called %d times, want 2: %v", n, r.vk.calls)
	}
}

// Shutdown releases work still held by a debounce timer (DEPLOY 4.5).
func TestEngineDrainsOnShutdown(t *testing.T) {
	r := newRig(t, func(c *config.Config) { c.Debounce = config.Duration(time.Hour) })
	stop := runEngine(t, r)

	r.engine.GitHub(issueEvent("opened"))
	if n := r.vk.count("CreateTask"); n != 0 {
		t.Fatalf("the event was processed before its quiet period elapsed")
	}
	stop()

	if n := r.vk.count("CreateTask"); n != 1 {
		t.Fatalf("shutdown lost a pending event: CreateTask called %d times", n)
	}
}

// A failure that will not be retried is recorded rather than lost.
func TestFailureBecomesDeadLetter(t *testing.T) {
	r := newRig(t)
	ev := issueEvent("opened", func(e *gh.Event) { e.Repo = "someone/else" })
	r.engine.runGitHub(context.Background(), ev)

	n, err := r.store.DeadLetterCount()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("dead letter count = %d, want 1", n)
	}
}

func TestQueueDepthIsReported(t *testing.T) {
	r := newRig(t, func(c *config.Config) { c.Debounce = config.Duration(time.Hour) })
	if d := r.engine.QueueDepth(); d != 0 {
		t.Fatalf("depth = %d, want 0", d)
	}
	r.engine.GitHub(issueEvent("opened"))
	if d := r.engine.QueueDepth(); d != 1 {
		t.Fatalf("depth = %d, want 1", d)
	}
}
