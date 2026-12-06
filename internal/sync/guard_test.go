package sync

import (
	"context"
	"errors"
	"testing"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/vk"
)

// echo builds the Vikunja event that the instance would emit for a task the
// bridge has just written, which is exactly the shape a loop starts with.
func echo(task *vk.Task, doer string) *vk.Event {
	return &vk.Event{Name: vk.EventTaskUpdated, Doer: doer, Task: *task}
}

// SPEC 14 test 1. A GitHub event causes a Vikunja write; when that write comes
// back as a Vikunja event, no GitHub write may follow.
//
// Each guard is disabled in turn to prove the remaining ones hold on their own.
// The invariant asserted is the one SPEC 14 states: zero GitHub writes. The
// guard that reports the skip differs by case, and with the actor filter off
// there is no skip at all here: GHHash records only what the bridge itself
// wrote to GitHub, and this change originated on GitHub, so nothing was.
// What stops the write is writeOutbound reading the issue first and finding
// nothing to change. See docs/design-notes.md 6.
func TestLoopPrevention(t *testing.T) {
	cases := []struct {
		name        string
		actorOff    bool
		hashOff     bool
		debounceOff bool
		doer        string
		wantReason  string
	}{
		{name: "all guards on", doer: "gh-bridge", wantReason: "actor"},
		// The bridge's write is attributed to a human, which happens when
		// someone works with the bot token.
		{name: "actor guard disabled", actorOff: true, doer: "gh-bridge", wantReason: ""},
		// The hash is unavailable, for instance right after a database loss.
		{name: "hash guard disabled", hashOff: true, doer: "gh-bridge", wantReason: "actor"},
		// Debouncing is about coalescing, not attribution; the loop must stay
		// closed without it.
		{name: "debounce disabled", debounceOff: true, doer: "gh-bridge", wantReason: "actor"},
		{name: "every guard disabled", actorOff: true, hashOff: true,
			doer: "gh-bridge", wantReason: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, func(c *config.Config) {
				if tc.debounceOff {
					c.Debounce = 0
				}
			})

			// A human closes the issue on GitHub. Inbound projects it onto the
			// task and records both hashes.
			if _, err := r.engine.handleGitHub(context.Background(), issueEvent("closed")); err != nil {
				t.Fatal(err)
			}
			link, err := r.store.LinkByIssue("example-org/example-repo", 42)
			if err != nil {
				t.Fatal(err)
			}
			task := r.vk.tasks[link.TaskID]
			if !task.Done {
				t.Fatal("inbound did not close the task")
			}
			ghCallsBefore := r.gh.count("PatchIssue") + r.gh.count("AddLabels") + r.gh.count("RemoveLabel")

			r.engine.guards = guards{actorOff: tc.actorOff, hashOff: tc.hashOff}

			out, err := r.engine.decideOutbound(context.Background(), echo(task, tc.doer))
			if err != nil {
				t.Fatal(err)
			}
			if out.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", out.Reason, tc.wantReason)
			}

			if _, err := r.engine.handleVikunja(context.Background(), echo(task, tc.doer)); err != nil {
				t.Fatal(err)
			}
			if tc.wantReason != "" && r.gh.count("PatchIssue") != ghCallsBefore {
				t.Fatalf("a guarded echo still produced a github write: %v", r.gh.calls)
			}
		})
	}
}

// A card created directly in Vikunja is never pushed to GitHub (SPEC 8).
func TestUnlinkedTaskIsNotPushed(t *testing.T) {
	r := newRig(t)
	task := &vk.Task{ID: 777, Title: "made in vikunja", Done: true}

	out, err := r.engine.decideOutbound(context.Background(), echo(task, "someone"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Reason != "unmapped" {
		t.Fatalf("reason = %q, want unmapped", out.Reason)
	}
}

// A real workflow change must survive every guard.
func TestGenuineBucketMoveIsNotSkipped(t *testing.T) {
	r := newRig(t)
	r.cfg.Mappings[0].Buckets["in_progress"] = configBucket(102, "in-progress")

	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	link, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	task := r.vk.tasks[link.TaskID]
	task.BucketID = 102

	out, err := r.engine.decideOutbound(context.Background(), echo(task, "a-human"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Skip() {
		t.Fatalf("a genuine bucket move was skipped as %q", out.Reason)
	}
	if len(out.Content.Labels) != 1 || out.Content.Labels[0] != "in-progress" {
		t.Errorf("labels = %v, want [in-progress]", out.Content.Labels)
	}
	if out.State != "open" {
		t.Errorf("state = %q, want open", out.State)
	}
}

// SPEC 14 test 7. A failed API call must leave the stored hashes untouched, or
// the failure becomes permanent: every later comparison would match and skip.
func TestHashIsStoredOnlyAfterSuccess(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}
	before, err := r.store.LinkByIssue("example-org/example-repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	if before.VKHash == "" {
		t.Fatal("a successful sync did not store the vikunja hash")
	}
	// Inbound never touches GHHash: it records what the bridge wrote to
	// GitHub, and an inbound sync writes to Vikunja.
	if before.GHHash != "" {
		t.Fatalf("inbound stored a github hash: %q", before.GHHash)
	}

	// The next event genuinely changes the content, and the write fails.
	r.vk.getErr[before.TaskID] = errors.New("vikunja is down")
	ev := issueEvent("labeled", func(e *gh.Event) { e.Issue.Labels = []string{"bug"} })
	if _, err := r.engine.handleGitHub(context.Background(), ev); err == nil {
		t.Fatal("want an error from the injected failure")
	}

	after, err := r.store.LinkByIssue("example-org/example-repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	if after.VKHash != before.VKHash || after.GHHash != before.GHHash {
		t.Fatalf("hashes moved on a failed write:\n before %+v\n after  %+v", before, after)
	}

	// Once the API recovers, the same event must go through rather than being
	// skipped as already applied.
	delete(r.vk.getErr, before.TaskID)
	if _, err := r.engine.handleGitHub(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	final, _ := r.store.LinkByIssue("example-org/example-repo", 42)
	if final.VKHash == before.VKHash {
		t.Error("the retry did not update the hash")
	}
	if !r.vk.did("AddLabel") {
		t.Errorf("the retry did not apply the label: %v", r.vk.calls)
	}
}

// A change is written once no matter how often the same event arrives, and an
// event that changes nothing is not written at all.
func TestRepeatedIdenticalEventIsSkipped(t *testing.T) {
	r := newRig(t)
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("opened")); err != nil {
		t.Fatal(err)
	}

	// Re-sending the very same content must not touch the API again.
	r.vk.calls = nil
	if _, err := r.engine.handleGitHub(context.Background(), issueEvent("edited")); err != nil {
		t.Fatal(err)
	}
	if len(r.vk.calls) != 0 {
		t.Fatalf("an unchanged issue produced writes: %v", r.vk.calls)
	}

	// A real edit is applied once, however many times it is redelivered.
	edited := issueEvent("edited", func(e *gh.Event) { e.Issue.Title = "New title" })
	if _, err := r.engine.handleGitHub(context.Background(), edited); err != nil {
		t.Fatal(err)
	}
	applied := len(r.vk.calls)
	if applied == 0 {
		t.Fatal("the edit was not applied")
	}
	for range 3 {
		if _, err := r.engine.handleGitHub(context.Background(), edited); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(r.vk.calls); n != applied {
		t.Fatalf("redelivery produced %d extra calls: %v", n-applied, r.vk.calls[applied:])
	}
}

// The content hash is what stops an echo of the bridge's own outbound write,
// where GHHash genuinely records what was written.
func TestOutboundEchoIsStoppedByTheHash(t *testing.T) {
	r := newRig(t, withBuckets)
	task := linked(t, r)

	task.BucketID = 102 // in_progress, label in-progress
	if _, err := r.engine.handleVikunja(context.Background(), echo(task, "a-human")); err != nil {
		t.Fatal(err)
	}
	if !r.gh.did("AddLabels") {
		t.Fatalf("the genuine move was not applied: %v", r.gh.calls)
	}

	r.engine.guards = guards{actorOff: true}
	out, err := r.engine.decideOutbound(context.Background(), echo(task, "gh-bridge"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Reason != "hash" {
		t.Fatalf("reason = %q, want hash", out.Reason)
	}
}
