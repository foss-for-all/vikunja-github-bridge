package sync

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/OctopusET/ghvk/internal/vk"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

const (
	testDebounce = 25 * time.Millisecond
	testSettle   = 10 * testDebounce
)

func vkEvent(taskID int64, title string) *vk.Event {
	return &vk.Event{Name: vk.EventTaskUpdated, Doer: "human",
		Task: vk.Task{ID: taskID, Title: title}}
}

func drainQueue(q *Queue, wait time.Duration) []item {
	deadline := time.After(wait)
	var out []item
	for {
		select {
		case it := <-q.C():
			out = append(out, it)
		case <-deadline:
			return out
		}
	}
}

// SPEC 14 test 5. Five consecutive updates to one task produce one API call.
//
// This is a correctness requirement: the Vikunja editor saves while the user
// types, and without coalescing half typed text reaches GitHub (SPEC 9).
func TestDebounceCoalescesToOne(t *testing.T) {
	q := NewQueue(testDebounce, 100, quietLog())

	k := Key{SourceVikunja, "42"}
	for i := range 5 {
		q.Push(k, item{vikunja: vkEvent(42, string(rune('a'+i)))})
		time.Sleep(testDebounce / 5)
	}

	got := drainQueue(q, testSettle)
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	// The survivor is the last state, not the first.
	if title := got[0].vikunja.Task.Title; title != "e" {
		t.Errorf("kept %q, want the newest payload %q", title, "e")
	}
}

func TestDifferentKeysDoNotCoalesce(t *testing.T) {
	q := NewQueue(testDebounce, 100, quietLog())

	q.Push(Key{SourceVikunja, "1"}, item{vikunja: vkEvent(1, "a")})
	q.Push(Key{SourceVikunja, "2"}, item{vikunja: vkEvent(2, "b")})
	q.Push(Key{SourceGitHub, "1"}, item{vikunja: vkEvent(1, "c")})

	if got := drainQueue(q, testSettle); len(got) != 3 {
		t.Fatalf("got %d events, want 3", len(got))
	}
}

// A quiet period restarts on every push, so a continuous stream is held until
// it stops.
func TestDebounceRestartsOnEachPush(t *testing.T) {
	q := NewQueue(testDebounce, 100, quietLog())
	k := Key{SourceVikunja, "42"}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 6 {
			q.Push(k, item{vikunja: vkEvent(42, "x")})
			time.Sleep(testDebounce / 3)
		}
	}()

	// Halfway through the stream nothing may have been released yet.
	time.Sleep(testDebounce)
	select {
	case it := <-q.C():
		t.Fatalf("an event was released while updates were still arriving: %+v", it)
	default:
	}
	<-done

	if got := drainQueue(q, testSettle); len(got) != 1 {
		t.Fatalf("got %d events after the stream stopped, want 1", len(got))
	}
}

// SPEC 9: over the limit, the oldest entry goes first.
func TestQueueDropsOldestWhenFull(t *testing.T) {
	q := NewQueue(time.Hour, 2, quietLog())

	q.Push(Key{SourceVikunja, "old"}, item{vikunja: vkEvent(1, "old")})
	q.Push(Key{SourceVikunja, "mid"}, item{vikunja: vkEvent(2, "mid")})
	q.Push(Key{SourceVikunja, "new"}, item{vikunja: vkEvent(3, "new")})

	if d := q.Depth(); d != 2 {
		t.Fatalf("depth = %d, want 2", d)
	}
	q.Flush()

	got := drainQueue(q, testSettle)
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2", len(got))
	}
	for _, it := range got {
		if it.vikunja.Task.Title == "old" {
			t.Error("the oldest entry survived instead of being dropped")
		}
	}
}

// Shutdown must release what is still waiting rather than lose it
// (DEPLOY 4.5).
func TestFlushReleasesPendingImmediately(t *testing.T) {
	q := NewQueue(time.Hour, 100, quietLog())
	q.Push(Key{SourceVikunja, "42"}, item{vikunja: vkEvent(42, "pending")})

	select {
	case <-q.C():
		t.Fatal("released before the quiet period elapsed")
	default:
	}

	q.Flush()
	select {
	case it := <-q.C():
		if it.vikunja.Task.Title != "pending" {
			t.Errorf("flushed the wrong payload: %+v", it)
		}
	case <-time.After(testSettle):
		t.Fatal("flush did not release the pending event")
	}
	if d := q.Depth(); d != 0 {
		t.Errorf("depth after flush = %d, want 0", d)
	}
}

func TestQueueDepthCountsBothStages(t *testing.T) {
	q := NewQueue(time.Hour, 100, quietLog())
	if q.Depth() != 0 {
		t.Fatal("a new queue is not empty")
	}
	q.Push(Key{SourceVikunja, "1"}, item{vikunja: vkEvent(1, "a")})
	q.Push(Key{SourceVikunja, "2"}, item{vikunja: vkEvent(2, "b")})
	if d := q.Depth(); d != 2 {
		t.Fatalf("pending depth = %d, want 2", d)
	}
	q.Flush()
	if d := q.Depth(); d != 2 {
		t.Fatalf("released depth = %d, want 2", d)
	}
}

// Concurrent pushes on one key must not lose the queue's invariants.
func TestQueueIsConcurrencySafe(t *testing.T) {
	q := NewQueue(testDebounce, 1000, quietLog())
	done := make(chan struct{})
	for w := range 4 {
		go func(w int) {
			for i := range 50 {
				q.Push(Key{SourceVikunja, string(rune('a' + w))},
					item{vikunja: vkEvent(int64(i), "x")})
			}
			done <- struct{}{}
		}(w)
	}
	for range 4 {
		<-done
	}
	close(done)
	got := drainQueue(q, testSettle)
	if len(got) == 0 || len(got) > 4 {
		t.Fatalf("got %d events, want between 1 and 4", len(got))
	}
}
