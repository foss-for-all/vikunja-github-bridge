package sync

import (
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/vk"
)

type Source string

const (
	SourceGitHub  Source = "github"
	SourceVikunja Source = "vikunja"
)

// Key identifies the object an event is about. Coalescing stays within a
// source; see docs/design-notes.md 7 for why the two directions are not merged.
type Key struct {
	Source Source
	ID     string
}

func githubKey(ev *gh.Event) Key {
	id := ev.Repo + "#" + strconv.FormatInt(ev.Issue.Number, 10)
	// A comment is new content, not a new version of the issue. Sharing the
	// issue's slot would let a state event replace a comment that has nowhere
	// else to come from: reconciliation compares issue state, never comments.
	if ev.Type == "issue_comment" && ev.Comment != nil {
		id += "/c" + strconv.FormatInt(ev.Comment.ID, 10)
	}
	return Key{SourceGitHub, id}
}

func vikunjaKey(ev *vk.Event) Key {
	return Key{SourceVikunja, strconv.FormatInt(ev.Task.ID, 10)}
}

type pending struct {
	it  item
	gen int
	// timer fires with the generation it was created for. A timer that has
	// already fired cannot be cancelled by Stop, and Reset restarts it
	// immediately, so an entry could be released with no quiet period at all.
	// Comparing generations makes the stale firing a no-op instead.
	timer *time.Timer
}

// Queue coalesces events per key and releases the last one after a quiet
// period.
//
// This is a correctness requirement, not a performance tweak (SPEC 9). The
// Vikunja editor saves while the user types and emits a task.updated for each
// save; without coalescing, half typed text is projected onto GitHub.
type Queue struct {
	mu       sync.Mutex
	pending  map[Key]*pending
	order    []Key
	out      chan item
	debounce time.Duration
	max      int
	log      *slog.Logger
}

func NewQueue(debounce time.Duration, max int, log *slog.Logger) *Queue {
	if max <= 0 {
		max = 1
	}
	return &Queue{
		pending:  make(map[Key]*pending, 16),
		out:      make(chan item, max),
		debounce: debounce,
		max:      max,
		log:      log,
	}
}

// C is the stream of coalesced events.
func (q *Queue) C() <-chan item { return q.out }

// Push adds or replaces the event for a key and restarts its quiet period.
// It never blocks: the caller is an HTTP handler that must answer inside
// GitHub's ten second timeout.
func (q *Queue) Push(k Key, it item) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if p, ok := q.pending[k]; ok {
		// Keep the newest payload and start a fresh quiet period under a new
		// generation, so a firing already in flight cannot deliver early.
		p.it = it
		p.timer.Stop()
		p.gen++
		gen := p.gen
		p.timer = time.AfterFunc(q.debounce, func() { q.fire(k, gen) })
		return
	}

	if len(q.pending) >= q.max {
		q.dropOldestLocked()
	}
	p := &pending{it: it}
	p.timer = time.AfterFunc(q.debounce, func() { q.fire(k, 0) })
	q.pending[k] = p
	q.order = append(q.order, k)
}

// dropOldestLocked discards the least recently added key (SPEC 9).
func (q *Queue) dropOldestLocked() {
	if len(q.order) == 0 {
		return
	}
	k := q.order[0]
	q.order = q.order[1:]
	if p, ok := q.pending[k]; ok {
		p.timer.Stop()
		delete(q.pending, k)
		q.log.Warn("event queue is full, dropping the oldest entry",
			"queue_max", q.max, "source", k.Source, "id", k.ID)
	}
}

func (q *Queue) fire(k Key, gen int) {
	q.mu.Lock()
	p, ok := q.pending[k]
	if !ok || p.gen != gen {
		// Either it was already delivered, or a newer push superseded this
		// timer and started its own quiet period.
		q.mu.Unlock()
		return
	}
	delete(q.pending, k)
	q.removeOrderLocked(k)
	it := p.it
	q.mu.Unlock()

	select {
	case q.out <- it:
	default:
		q.log.Warn("worker is not keeping up, dropping event",
			"source", k.Source, "id", k.ID)
	}
}

func (q *Queue) removeOrderLocked(k Key) {
	if i := slices.Index(q.order, k); i >= 0 {
		q.order = slices.Delete(q.order, i, i+1)
	}
}

// Depth reports everything not yet processed, both waiting out its quiet
// period and already released.
func (q *Queue) Depth() int {
	q.mu.Lock()
	n := len(q.pending)
	q.mu.Unlock()
	return n + len(q.out)
}

// Flush releases every pending event at once. Shutdown uses it so that changes
// held only by a debounce timer are not lost (DEPLOY 4.5).
func (q *Queue) Flush() {
	type ref struct {
		k   Key
		gen int
	}
	q.mu.Lock()
	refs := make([]ref, 0, len(q.order))
	for _, k := range q.order {
		if p, ok := q.pending[k]; ok {
			refs = append(refs, ref{k, p.gen})
		}
	}
	q.mu.Unlock()
	for _, r := range refs {
		q.fire(r.k, r.gen)
	}
}
