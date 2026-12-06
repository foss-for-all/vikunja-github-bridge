package sync

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/store"
	"github.com/OctopusET/ghvk/internal/vk"
)

func TestOpenedCreatesTaskAndLink(t *testing.T) {
	r := newRig(t)
	ev := issueEvent("opened")

	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}

	link, err := r.store.LinkByIssue(ev.Repo, 42)
	if err != nil {
		t.Fatalf("no link was created: %v", err)
	}
	if link.ProjectID != 12 {
		t.Errorf("link project = %d, want 12", link.ProjectID)
	}

	task := r.vk.tasks[link.TaskID]
	if task == nil {
		t.Fatal("task was not created")
	}
	if task.Title != ev.Issue.Title {
		t.Errorf("title = %q", task.Title)
	}
	// The Vikunja side back reference must exist from the create call itself,
	// never from a follow up that can fail (docs/design-notes.md 2).
	if n, ok := VikunjaMarker(task.Description); !ok || n != 42 {
		t.Errorf("description carries no issue marker: %q", task.Description)
	}
	if !strings.Contains(task.Description, ev.Issue.Body) {
		t.Errorf("description lost the issue body: %q", task.Description)
	}

	if !r.vk.did("MoveToBucket project=12 view=4 bucket=101") {
		t.Errorf("task was not placed in the default bucket: %v", r.vk.calls)
	}
	if r.gh.count("PatchIssue") != 1 {
		t.Errorf("issue marker was not written: %v", r.gh.calls)
	}
	if id, ok := GitHubMarker(r.gh.issues[42].Body); !ok || id != link.TaskID {
		t.Errorf("issue body marker = %q, want task %d", r.gh.issues[42].Body, link.TaskID)
	}
}

// SPEC 7: a redelivered opened event must behave like edited, never create a
// second card.
func TestOpenedTwiceCreatesOneTask(t *testing.T) {
	r := newRig(t)
	ev := issueEvent("opened")

	for range 3 {
		if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.vk.count("CreateTask"); n != 1 {
		t.Fatalf("CreateTask called %d times, want 1", n)
	}
}

// A marker in the issue body is enough to recover from a lost database
// (docs/design-notes.md 2).
func TestOpenedAdoptsTaskNamedByMarker(t *testing.T) {
	r := newRig(t)
	// A task that already exists, as if the bridge had created it before.
	r.vk.tasks[101] = &vk.Task{ID: 101, Title: "old title", ProjectID: 12}

	ev := issueEvent("opened", func(e *gh.Event) {
		e.Issue.Body = SetGitHubMarker("original body", 101)
	})

	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if n := r.vk.count("CreateTask"); n != 0 {
		t.Fatalf("CreateTask called %d times, want 0: %v", n, r.vk.calls)
	}
	link, err := r.store.LinkByIssue(ev.Repo, 42)
	if err != nil {
		t.Fatal(err)
	}
	if link.TaskID != 101 {
		t.Errorf("adopted task = %d, want 101", link.TaskID)
	}
}

// A marker naming a task that is gone must not block creation.
func TestOpenedRecreatesWhenMarkedTaskIsMissing(t *testing.T) {
	r := newRig(t)
	ev := issueEvent("opened", func(e *gh.Event) {
		e.Issue.Body = SetGitHubMarker("original body", 999)
	})

	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if n := r.vk.count("CreateTask"); n != 1 {
		t.Fatalf("CreateTask called %d times, want 1", n)
	}
	link, _ := r.store.LinkByIssue(ev.Repo, 42)
	if link.TaskID == 999 {
		t.Error("linked to the missing task")
	}
}

// SPEC 7: an event for an issue that predates the bridge creates the task
// first, then applies the action.
func TestClosedWithoutLinkCreatesThenCloses(t *testing.T) {
	r := newRig(t)
	ev := issueEvent("closed")

	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	link, err := r.store.LinkByIssue(ev.Repo, 42)
	if err != nil {
		t.Fatal(err)
	}
	if !r.vk.tasks[link.TaskID].Done {
		t.Error("task was created but not closed")
	}
}

func TestClosedAndReopened(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)

	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("closed")); err != nil {
		t.Fatal(err)
	}
	if !r.vk.tasks[link.TaskID].Done {
		t.Fatal("closed did not set done")
	}
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("reopened")); err != nil {
		t.Fatal(err)
	}
	if r.vk.tasks[link.TaskID].Done {
		t.Fatal("reopened did not clear done")
	}
}

func TestEditedUpdatesTitleAndDescription(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)

	ev := issueEvent("edited", func(e *gh.Event) {
		e.Issue.Title = "New title"
		e.Issue.Body = "New body"
	})
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	task := r.vk.tasks[link.TaskID]
	if task.Title != "New title" {
		t.Errorf("title = %q", task.Title)
	}
	if !strings.Contains(task.Description, "New body") {
		t.Errorf("description = %q", task.Description)
	}
	if n, ok := VikunjaMarker(task.Description); !ok || n != 42 {
		t.Error("edit dropped the description marker")
	}
}

// Labels are reconciled as a set, so the operation is idempotent and repairs a
// missed event. Labels outside the mapping are never touched.
func TestLabelsReconcileOnlyMappedLabels(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	// A label the bridge does not manage, plus a mapped one to be removed.
	r.vk.tasks[link.TaskID].Labels = []vk.Label{{ID: 99}, {ID: 6}}
	r.vk.calls = nil

	ev := issueEvent("labeled", func(e *gh.Event) {
		e.Issue.Labels = []string{"bug", "wontfix"}
	})
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}

	if !r.vk.did("AddLabel task=") || r.vk.count("AddLabel") != 1 {
		t.Errorf("expected exactly one AddLabel: %v", r.vk.calls)
	}
	if !r.vk.did("AddLabel task=101 label=5") && !r.vk.did("AddLabel task=102 label=5") {
		t.Errorf("mapped label bug was not added: %v", r.vk.calls)
	}
	if r.vk.count("RemoveLabel") != 1 {
		t.Errorf("expected exactly one RemoveLabel: %v", r.vk.calls)
	}
	for _, c := range r.vk.calls {
		if strings.Contains(c, "label=99") {
			t.Errorf("an unmanaged label was touched: %s", c)
		}
	}
	// "wontfix" has no mapping and must not create anything.
	for _, c := range r.vk.calls {
		if strings.Contains(c, "wontfix") {
			t.Errorf("an unmapped github label leaked into a call: %s", c)
		}
	}
}

func TestAssigneesReconcile(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	r.vk.calls = nil

	ev := issueEvent("assigned", func(e *gh.Event) {
		e.Issue.Assignees = []string{"octocat", "stranger"}
	})
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if !r.vk.did("Assign task=") {
		t.Errorf("mapped assignee was not applied: %v", r.vk.calls)
	}
	if r.vk.count("Assign") != 1 {
		t.Errorf("expected exactly one Assign: %v", r.vk.calls)
	}
	_ = link
}

// SPEC 7: a deleted issue drops the link and leaves the task alone.
func TestDeletedRemovesLinkOnly(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	r.vk.calls = nil

	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("deleted")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.LinkByIssue("example-org/example-repo", 42); !errors.Is(err, store.ErrNoLink) {
		t.Errorf("link survived deletion: %v", err)
	}
	if r.vk.tasks[link.TaskID] == nil {
		t.Fatal("the vikunja task was deleted with the issue")
	}
	if len(r.vk.calls) != 0 {
		t.Errorf("deletion touched vikunja: %v", r.vk.calls)
	}
}

func TestCommentIsForwarded(t *testing.T) {
	r := newRig(t)
	ev := issueEvent("created", func(e *gh.Event) {
		e.Type = "issue_comment"
		e.Comment = &gh.Comment{ID: 900001, Body: "Reproduced on 1.26.", Author: "octocat"}
	})
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if !r.vk.did("AddComment task=") {
		t.Fatalf("comment was not forwarded: %v", r.vk.calls)
	}
	var got string
	for _, c := range r.vk.calls {
		if strings.HasPrefix(c, "AddComment") {
			got = c
		}
	}
	if !strings.Contains(got, "Reproduced on 1.26.") || !strings.Contains(got, "octocat") {
		t.Errorf("comment body lost content: %s", got)
	}
}

func TestUnmappedRepoIsAnError(t *testing.T) {
	r := newRig(t)
	ev := issueEvent("opened", func(e *gh.Event) { e.Repo = "someone/else" })
	if _, err := r.engine.handleGitHub(context.Background(), ev); err == nil {
		t.Fatal("want an error for an unmapped repository")
	}
}

// The marker write is best effort: the link is already durable, so a GitHub
// failure must not fail the event.
func TestIssueMarkerFailureIsNotFatal(t *testing.T) {
	r := newRig(t)
	r.gh.err = errors.New("github is down")

	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatalf("marker failure propagated: %v", err)
	}
	if _, err := r.store.LinkByIssue("example-org/example-repo", 42); err != nil {
		t.Errorf("link was not saved: %v", err)
	}
}

// A create that fails must leave nothing behind to be half repaired later.
func TestCreateFailureLeavesNoLink(t *testing.T) {
	r := newRig(t)
	r.vk.createErr = errors.New("vikunja is down")

	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err == nil {
		t.Fatal("want an error")
	}
	if _, err := r.store.LinkByIssue("example-org/example-repo", 42); !errors.Is(err, store.ErrNoLink) {
		t.Errorf("a link was saved despite the failed create: %v", err)
	}
}

// The kanban view is detected once and reused.
func TestKanbanViewIsCachedAndChecked(t *testing.T) {
	r := newRig(t)
	for range 3 {
		if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.vk.count("Views"); n != 1 {
		t.Errorf("Views called %d times, want 1", n)
	}
}
