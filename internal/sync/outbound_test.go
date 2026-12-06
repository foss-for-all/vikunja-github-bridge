package sync

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/vk"
)

// withBuckets gives the mapping a full four bucket board, two of which carry
// labels.
func withBuckets(c *config.Config) {
	c.Mappings[0].Buckets = map[string]config.Bucket{
		"todo":        {ID: 101},
		"in_progress": {ID: 102, Label: "in-progress"},
		"review":      {ID: 103, Label: "needs-review"},
		"done":        {ID: 104},
	}
}

// linked runs an opened event so the rig has a task, a link and both hashes.
func linked(t *testing.T, r *rig) *vk.Task {
	t.Helper()
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, err := r.store.LinkByIssue("example-org/example-repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	r.vk.calls, r.gh.calls = nil, nil
	return r.vk.tasks[link.TaskID]
}

// M4 completion condition: moving a card to the done bucket closes the issue,
// and the event that comes back produces no further write.
func TestDoneBucketClosesIssueAndDoesNotEcho(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)

	// Vikunja marks the task done itself when it enters the done bucket
	// (docs/api-notes.md 4.2), so a real event carries both changes.
	task.Done = true
	task.BucketID = 104
	ev := echo(task, "a-human")

	if _, err := r.engine.handleVikunja(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if r.gh.issues[42].State != "closed" {
		t.Fatalf("issue state = %q, want closed", r.gh.issues[42].State)
	}

	// The bridge's own write comes back. Nothing more may happen.
	writesBefore := r.gh.count("PatchIssue") + r.gh.count("AddLabels") + r.gh.count("RemoveLabel")
	for range 3 {
		if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
			t.Fatal(err)
		}
	}
	writesAfter := r.gh.count("PatchIssue") + r.gh.count("AddLabels") + r.gh.count("RemoveLabel")
	if writesAfter != writesBefore {
		t.Fatalf("the echo produced %d extra github writes: %v", writesAfter-writesBefore, r.gh.calls)
	}
}

func TestReopenFromVikunja(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)

	task.Done = true
	task.BucketID = 104
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if r.gh.issues[42].State != "closed" {
		t.Fatal("issue was not closed")
	}

	task.Done = false
	task.BucketID = 101
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if r.gh.issues[42].State != "open" {
		t.Fatalf("issue state = %q, want open", r.gh.issues[42].State)
	}
}

// SPEC 8: a bucket move applies that bucket's label and removes the others.
func TestBucketMoveMovesLabels(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)

	task.BucketID = 102
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if !hasLabel(r, "in-progress") {
		t.Fatalf("in-progress was not applied: %v", r.gh.calls)
	}

	task.BucketID = 103
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if !hasLabel(r, "needs-review") {
		t.Errorf("needs-review was not applied: %v", r.gh.calls)
	}
	if hasLabel(r, "in-progress") {
		t.Errorf("the previous bucket label was not removed: %v", r.gh.calls)
	}
}

// Labels the bridge does not manage survive a bucket move untouched.
func TestBucketMoveLeavesForeignLabels(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)
	r.gh.issues[42].Labels = append(r.gh.issues[42].Labels, struct {
		Name string `json:"name"`
	}{"bug"})

	task.BucketID = 102
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if !hasLabel(r, "bug") {
		t.Errorf("an unmanaged label was removed: %v", r.gh.calls)
	}
	for _, c := range r.gh.calls {
		if strings.HasPrefix(c, "RemoveLabel") && strings.Contains(c, "label=bug") {
			t.Errorf("the bridge removed a label it does not manage: %s", c)
		}
	}
}

// SPEC 8 allows state and labels only. Title and description changes in
// Vikunja must never reach GitHub.
func TestTitleChangeIsNeverPushed(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)
	before := r.gh.issues[42].Body

	task.Title = "renamed in vikunja"
	task.Description = "rewritten in vikunja"
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}

	for _, c := range r.gh.calls {
		if strings.Contains(c, "renamed in vikunja") || strings.Contains(c, "rewritten in vikunja") {
			t.Fatalf("vikunja text was pushed to github: %s", c)
		}
	}
	if r.gh.issues[42].Body != before {
		t.Fatal("the issue body changed")
	}
}

// Nothing is written when the task already agrees with the issue.
func TestNoWriteWhenAlreadyInSync(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)
	r.gh.calls = nil

	// Same state, same labels, but the hash guard is off so the decision
	// reaches the writer.
	r.engine.guards = guards{hashOff: true}
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if r.gh.did("PatchIssue") {
		t.Errorf("state was written although it already matched: %v", r.gh.calls)
	}
	if r.gh.did("RemoveLabel") {
		t.Errorf("a label was removed although none was set: %v", r.gh.calls)
	}
}

// A failed GitHub write must not advance the hash, or the change is lost
// forever (SPEC 9).
func TestOutboundHashNotStoredOnFailure(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	before := link.GHHash

	r.gh.err = errors.New("github is down")
	task.Done = true
	task.BucketID = 104
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err == nil {
		t.Fatal("want an error")
	}
	after, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	if after.GHHash != before {
		t.Fatal("the hash advanced despite a failed write")
	}

	r.gh.err = nil
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if r.gh.issues[42].State != "closed" {
		t.Fatal("the retry did not close the issue")
	}
}

func hasLabel(r *rig, name string) bool {
	for _, l := range r.gh.issues[42].Labels {
		if l.Name == name {
			return true
		}
	}
	return false
}
