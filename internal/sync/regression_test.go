package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/store"
	"github.com/OctopusET/ghvk/internal/vk"
)

// The stored hash covers the whole issue, so the handler must apply the whole
// issue. Two events coalescing into one is enough to expose a partial apply,
// and the hash then makes the gap permanent.
func TestCoalescedEventAppliesEveryField(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	r.vk.calls = nil

	// The user labels and closes the issue inside one debounce window, so only
	// the closed event survives, carrying both changes in its payload.
	ev := issueEvent("closed", func(e *gh.Event) { e.Issue.Labels = []string{"bug"} })
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}

	task := r.vk.tasks[link.TaskID]
	if !task.Done {
		t.Error("the close was not applied")
	}
	if len(task.Labels) != 1 || task.Labels[0].ID != 5 {
		t.Errorf("the label was not applied: %+v", task.Labels)
	}

	// And the hash must now agree, so a reconcile does not redo the work.
	r.vk.calls = nil
	rec := issueEvent(actionReconcile, func(e *gh.Event) {
		e.Issue.State = "closed"
		e.Issue.Labels = []string{"bug"}
	})
	if _, err := r.engine.handleGitHub(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if len(r.vk.calls) != 0 {
		t.Errorf("a settled issue was rewritten: %v", r.vk.calls)
	}
}

// A webhook payload is a snapshot from when the event fired, which can predate
// the bridge's own outbound write. It must not be allowed to reset GHHash and
// suppress the user's next move.
func TestStaleInboundEventDoesNotSuppressBucketMove(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)

	// The card moves to in_progress; the issue gets that bucket's label.
	task.BucketID = 102
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if !hasLabel(r, "in-progress") {
		t.Fatalf("the move was not applied: %v", r.gh.calls)
	}

	// A GitHub event captured before that write is processed now.
	stale := issueEvent("edited", func(e *gh.Event) {
		e.Issue.Title = "edited while the move was in flight"
		e.Issue.Labels = []string{"needs-review"}
	})
	if _, err := r.engine.handleGitHub(context.Background(), stale); err != nil {
		t.Fatal(err)
	}

	// The user moves the card back. This must reach GitHub.
	task.BucketID = 101
	r.gh.calls = nil
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if hasLabel(r, "in-progress") {
		t.Fatalf("the corrective move was skipped, github still says %v", r.gh.issues[42].LabelNames())
	}
}

// A lookup that failed is not the same as a user the project does not have.
// Swallowing it would store a hash claiming the assignment was applied.
func TestAssigneeLookupFailureFailsTheEvent(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	before, _ := r.store.LinkByIssue("example-org/example-repo", 42)

	// A fresh process has no cached ids, which is when a lookup failure is
	// actually reachable.
	r.engine.users = map[userKey]int64{}
	r.vk.projectUserErr = errors.New("vikunja is restarting")
	ev := issueEvent("assigned", func(e *gh.Event) { e.Issue.Assignees = []string{"octocat"} })
	if _, err := r.engine.handleGitHub(context.Background(), ev); err == nil {
		t.Fatal("a failed lookup was reported as success")
	}

	after, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	if after.VKHash != before.VKHash {
		t.Fatal("the hash advanced despite the assignment never being applied")
	}

	// Once Vikunja recovers the same event must go through.
	r.vk.projectUserErr = nil
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if !r.vk.did("Assign") {
		t.Errorf("the retry did not assign: %v", r.vk.calls)
	}
}

// A user the project genuinely does not have is skipped, not failed (SPEC 7).
func TestUnknownProjectUserIsSkipped(t *testing.T) {
	r := newRig(t)
	r.cfg.Users = append(r.cfg.Users, config.User{GitHub: "ghost", Vikunja: "nobody"})
	ev := issueEvent("opened", func(e *gh.Event) { e.Issue.Assignees = []string{"ghost"} })
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatalf("an unmapped project user failed the event: %v", err)
	}
}

// Comments are new content with no other recovery path, so they must never
// share a queue slot with each other or with issue state.
func TestCommentsDoNotCoalesce(t *testing.T) {
	q := NewQueue(testDebounce, 100, quietLog())

	comment := func(id int64) *gh.Event {
		return issueEvent("created", func(e *gh.Event) {
			e.Type = "issue_comment"
			e.Comment = &gh.Comment{ID: id, Body: fmt.Sprintf("comment %d", id), Author: "octocat"}
		})
	}
	for _, ev := range []*gh.Event{comment(1), comment(2), issueEvent("closed")} {
		q.Push(githubKey(ev), item{github: ev})
	}

	got := drainQueue(q, testSettle)
	if len(got) != 3 {
		t.Fatalf("got %d events, want 3 (two comments and the state change)", len(got))
	}
}

// Pull requests are filtered out of the issues endpoint, so a full page looks
// short. Paging on that count silently truncates the walk and the cursor then
// advances past everything unread.
func TestReconcilePagesPastPullRequests(t *testing.T) {
	r := newRig(t, withBuckets)
	r.gh.pullRequestsPerPage = 30
	total := gh.PageSize()*2 + 5
	for i := 1; i <= total; i++ {
		r.gh.issues[int64(i)] = &gh.RemoteIssue{
			Number: int64(i), Title: fmt.Sprintf("issue %d", i), State: "open",
			HTMLURL: fmt.Sprintf("https://github.com/example-org/example-repo/issues/%d", i),
		}
	}

	if err := r.engine.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{1, int64(total)} {
		if _, err := r.store.LinkByIssue("example-org/example-repo", n); err != nil {
			t.Errorf("issue %d was never reconciled: %v", n, err)
		}
	}
}

// The description marker is written with the create call, so it survives a lost
// create response. Reconciliation must find it instead of creating a second
// card (docs/design-notes.md 2).
func TestCreateAdoptsTaskFoundByDescriptionMarker(t *testing.T) {
	r := newRig(t, withBuckets)
	// A card the bridge created before its response was lost: it carries the
	// marker, but no link and no marker in the issue body.
	r.vk.tasks[500] = &vk.Task{
		ID: 500, ProjectID: 12, Title: "Crash when parsing empty config",
		Description: SetVikunjaMarker("body", "https://github.com/example-org/example-repo/issues/42", 42),
	}

	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	if n := r.vk.count("CreateTask"); n != 0 {
		t.Fatalf("a duplicate card was created: %v", r.vk.calls)
	}
	link, err := r.store.LinkByIssue("example-org/example-repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	if link.TaskID != 500 {
		t.Errorf("linked task = %d, want 500", link.TaskID)
	}
}

// A task already claimed by another issue must not be adopted: link.task_id is
// unique and the constraint error would fail this issue forever.
func TestAdoptRefusesATaskAnotherIssueOwns(t *testing.T) {
	r := newRig(t, withBuckets)
	r.vk.tasks[600] = &vk.Task{ID: 600, ProjectID: 12}
	if err := r.store.SaveLink(&store.Link{
		Repo: "example-org/example-repo", IssueNumber: 7, ProjectID: 12, TaskID: 600,
	}); err != nil {
		t.Fatal(err)
	}

	ev := issueEvent("opened", func(e *gh.Event) {
		e.Issue.Body = SetGitHubMarker("body", 600)
	})
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	link, err := r.store.LinkByIssue("example-org/example-repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	if link.TaskID == 600 {
		t.Fatal("a task owned by another issue was adopted")
	}
}

// Vikunja reporting the task gone must clear the link, or the item fails on
// every reconcile and the cursor never advances again.
func TestMissingTaskHealsTheLink(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)

	// Someone deletes the card in Vikunja.
	delete(r.vk.tasks, link.TaskID)
	ev := issueEvent("edited", func(e *gh.Event) { e.Issue.Title = "changed" })
	if _, err := r.engine.handleGitHub(context.Background(), ev); err == nil {
		t.Fatal("want an error")
	}
	if _, err := r.store.LinkByIssue("example-org/example-repo", 42); !errors.Is(err, store.ErrNoLink) {
		t.Fatalf("the stale link survived: %v", err)
	}
}

// A bucket the configuration does not describe means the bridge cannot decide
// which label belongs on the issue. Removing them all is a destructive guess.
func TestUnknownBucketLeavesLabelsAlone(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)

	task.BucketID = 102
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if !hasLabel(r, "in-progress") {
		t.Fatal("setup failed: the label was not applied")
	}

	for _, bucket := range []int64{0, 999} {
		task.BucketID = bucket
		task.Done = false
		r.gh.calls = nil
		if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
			t.Fatal(err)
		}
		if !hasLabel(r, "in-progress") {
			t.Fatalf("bucket %d stripped a managed label: %v", bucket, r.gh.calls)
		}
		for _, c := range r.gh.calls {
			if strings.HasPrefix(c, "RemoveLabel") || strings.HasPrefix(c, "AddLabels") {
				t.Errorf("bucket %d touched labels: %s", bucket, c)
			}
		}
	}
}

// The two systems disagree about case; the loop guard must not.
func TestActorGuardIsCaseInsensitive(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)
	task.Done = true
	task.BucketID = 104

	out, err := r.engine.decideOutbound(context.Background(), echo(task, "GH-Bridge"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Reason != "actor" {
		t.Fatalf("reason = %q, want actor", out.Reason)
	}
}

// Guessing at a cursor that could not be read narrows the window and then
// advances past the gap.
func TestReconcileRefusesToGuessTheCursor(t *testing.T) {
	r := newRig(t, withBuckets)
	linked(t, r)
	if err := r.store.SetKV(KVReconcileCursor, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	before, _, _ := r.store.GetKV(KVReconcileCursor)

	r.store.Close() // every read now fails
	if err := r.engine.Reconcile(context.Background()); err == nil {
		t.Fatal("want an error when the cursor cannot be read")
	}
	_ = before
}

// An item that fails on every pass must not append a dead letter each time.
func TestRepeatedFailureRecordsOneDeadLetter(t *testing.T) {
	r := newRig(t)
	ev := issueEvent("opened", func(e *gh.Event) { e.Repo = "someone/else" })
	for range 5 {
		r.engine.runGitHub(context.Background(), ev)
	}
	n, err := r.store.DeadLetterCount()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("dead letter count = %d, want 1", n)
	}
}
