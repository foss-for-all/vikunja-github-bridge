package sync

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OctopusET/ghvk/internal/gh"
)

// M5 completion condition: a change made while the bridge was down is picked
// up on the next run without any webhook.
func TestReconcileAppliesMissedGitHubChange(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)

	// The bridge is down. Someone renames and closes the issue on GitHub, so
	// no webhook is ever delivered.
	issue := r.gh.issues[42]
	issue.Number = 42
	issue.Title = "Renamed while the bridge was down"
	issue.State = "closed"
	issue.HTMLURL = "https://github.com/example-org/example-repo/issues/42"

	if err := r.engine.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}

	if task.Title != "Renamed while the bridge was down" {
		t.Errorf("title = %q, reconcile did not apply the rename", task.Title)
	}
	if !task.Done {
		t.Error("reconcile did not apply the close")
	}
}

// The cursor only moves when everything succeeded, otherwise the same window
// would never be examined again (SPEC 10).
func TestReconcileCursorOnlyAdvancesOnSuccess(t *testing.T) {
	r := newRig(t, withBuckets)
	linked(t, r)

	if _, ok, _ := r.store.GetKV(KVReconcileCursor); ok {
		t.Fatal("a cursor exists before the first run")
	}
	if err := r.engine.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	first, ok, err := r.store.GetKV(KVReconcileCursor)
	if err != nil || !ok {
		t.Fatalf("cursor was not stored: ok=%v err=%v", ok, err)
	}

	r.gh.err = errors.New("github is down")
	if err := r.engine.Reconcile(context.Background()); err == nil {
		t.Fatal("want an error when a side is unreachable")
	}
	second, _, _ := r.store.GetKV(KVReconcileCursor)
	if second != first {
		t.Fatalf("cursor advanced past a failed run: %q then %q", first, second)
	}
}

func TestReconcileLooksBackBeforeTheCursor(t *testing.T) {
	r := newRig(t, withBuckets)
	linked(t, r)

	cursor := time.Now().UTC().Add(-time.Hour)
	if err := r.store.SetKV(KVReconcileCursor, cursor.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	r.gh.calls = nil
	if err := r.engine.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}

	var since string
	for _, c := range r.gh.calls {
		if i := strings.Index(c, "since="); i >= 0 && strings.HasPrefix(c, "ListIssuesSince") {
			since = c[i+len("since="):]
			break
		}
	}
	if since == "" {
		t.Fatalf("no listing call was made: %v", r.gh.calls)
	}
	got, err := time.Parse(time.RFC3339, since)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Before(cursor) {
		t.Errorf("since = %v, want earlier than the cursor %v", got, cursor)
	}
}

// Reconciliation reapplies everything, so a drifted label is repaired even
// though no event named it.
func TestReconcileRepairsLabels(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)

	issue := r.gh.issues[42]
	issue.Title = "unchanged"
	issue.State = "open"
	issue.Labels = append(issue.Labels, struct {
		Name string `json:"name"`
	}{"bug"})

	if err := r.engine.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(task.Labels) != 1 || task.Labels[0].ID != 5 {
		t.Errorf("labels = %+v, want the mapped bug label", task.Labels)
	}
}

// An issue that has no link yet is created, which is how the bridge adopts a
// repository that already had issues.
func TestReconcileCreatesMissingTask(t *testing.T) {
	r := newRig(t, withBuckets)
	r.gh.issues[7] = &gh.RemoteIssue{
		Number: 7, Title: "predates the bridge", State: "open",
		HTMLURL: "https://github.com/example-org/example-repo/issues/7",
	}

	if err := r.engine.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	link, err := r.store.LinkByIssue("example-org/example-repo", 7)
	if err != nil {
		t.Fatalf("reconcile did not link the pre-existing issue: %v", err)
	}
	if r.vk.tasks[link.TaskID].Title != "predates the bridge" {
		t.Errorf("task = %+v", r.vk.tasks[link.TaskID])
	}
}

// Running twice in a row must not write anything the second time.
func TestReconcileIsIdempotent(t *testing.T) {
	r := newRig(t, withBuckets)
	linked(t, r)
	r.gh.issues[42].Title = "settled"
	r.gh.issues[42].State = "open"

	if err := r.engine.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.vk.calls, r.gh.calls = nil, nil
	if err := r.engine.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}

	for _, c := range r.vk.calls {
		if wantsWrite(c) {
			t.Errorf("a settled reconcile wrote to vikunja: %s", c)
		}
	}
	for _, c := range r.gh.calls {
		if wantsWrite(c) {
			t.Errorf("a settled reconcile wrote to github: %s", c)
		}
	}
}

func wantsWrite(call string) bool {
	for _, w := range []string{"CreateTask", "UpdateTask", "AddComment", "AddLabel",
		"RemoveLabel", "Assign", "Unassign", "MoveToBucket", "PatchIssue", "AddLabels"} {
		if len(call) >= len(w) && call[:len(w)] == w {
			return true
		}
	}
	return false
}
