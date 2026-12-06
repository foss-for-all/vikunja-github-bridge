package sync

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/metrics"
	"github.com/OctopusET/ghvk/internal/store"
	"github.com/OctopusET/ghvk/internal/vk"
)

// handleGitHub applies the inbound rules of SPEC 7 and returns the link it
// resolved, so the caller can log the fields SPEC 13 requires.
func (e *Engine) handleGitHub(ctx context.Context, ev *gh.Event) (*store.Link, error) {
	m, ok := e.mapping(ev.Repo)
	if !ok {
		return nil, fmt.Errorf("no mapping for repository %s", ev.Repo)
	}

	// A deleted issue drops the link and nothing else. Removing the task would
	// destroy work that cannot be recovered (SPEC 7).
	if ev.Type == "issues" && ev.Action == "deleted" {
		return nil, e.store.DeleteLink(ev.Repo, ev.Issue.Number)
	}

	link, created, err := e.ensureTask(ctx, m, ev)
	if err != nil {
		return nil, err
	}

	// A comment is appended, never compared: it is new content every time and
	// is not part of the projected state.
	if ev.Type == "issue_comment" {
		return link, e.vk.AddComment(ctx, link.TaskID, commentHTML(ev.Comment))
	}

	// Loop guard 3 of 3 (SPEC 9). If the issue now says exactly what the
	// bridge last projected onto the task, this event is the bridge's own
	// write coming back.
	h := issueContent(ev).Hash()
	if !e.guards.hashOff && !created && link.VKHash == h {
		e.metrics.Dropped(metrics.ReasonHash)
		e.log.Debug("event dropped", "source", "github", "reason", "hash",
			"repo", ev.Repo, "issue", ev.Issue.Number, "action", ev.Action)
		return link, nil
	}

	if err := e.applyAll(ctx, m, link, ev, created); err != nil {
		return link, e.healIfTaskGone(ctx, ev, link, err)
	}

	// The hash is stored only now. Storing it before the write would make a
	// failed sync permanently invisible to every later comparison (SPEC 9).
	link.VKHash = h
	return link, e.store.SaveLink(link)
}

// applyAll reapplies everything the bridge owns on the Vikunja side.
//
// Acting on only the field the event names would be cheaper and is wrong: the
// stored hash covers the whole issue, so anything the handler skipped would be
// recorded as applied and never repaired. Two events coalescing inside the
// debounce window is enough to trigger it, and every later reconcile then
// agrees with the hash and drops the repair.
//
// Every step below is an idempotent set reconciliation, and the hash guard
// above has already dropped events that change nothing.
func (e *Engine) applyAll(ctx context.Context, m *config.Mapping, link *store.Link, ev *gh.Event, created bool) error {
	if !created {
		if err := e.applyContent(ctx, link, ev); err != nil {
			return err
		}
	}
	// A task the bridge just created is open, so only touch done when the
	// issue says otherwise.
	done := ev.Issue.State == "closed"
	if !created || done {
		if err := e.setDone(ctx, link, done); err != nil {
			return err
		}
	}

	wantLabels, wantAssignees := len(m.Labels) > 0, len(e.cfg.Users) > 0
	if !wantLabels && !wantAssignees {
		return nil
	}
	// One read serves both reconciliations.
	task, err := e.vk.GetTask(ctx, link.TaskID)
	if err != nil {
		return err
	}
	if wantLabels {
		if err := e.applyLabels(ctx, m, link, ev, task); err != nil {
			return err
		}
	}
	if wantAssignees {
		return e.applyAssignees(ctx, m, link, ev, task)
	}
	return nil
}

// healIfTaskGone drops the link when Vikunja reports the task no longer exists.
//
// Without it a single card deleted by hand fails forever: the item fails every
// reconcile, the cursor never advances past it, and a duplicate dead letter is
// appended each interval. Dropping the link lets the next pass recreate the
// card and lets the cursor move again.
func (e *Engine) healIfTaskGone(ctx context.Context, ev *gh.Event, link *store.Link, cause error) error {
	var apiErr *vk.APIError
	if !errors.As(cause, &apiErr) || apiErr.Status != http.StatusNotFound {
		return cause
	}
	e.log.Warn("vikunja task is gone, dropping the link so the next pass recreates it",
		"repo", ev.Repo, "issue", ev.Issue.Number, "task_id", link.TaskID)
	if err := e.store.DeleteLink(ev.Repo, ev.Issue.Number); err != nil {
		e.log.Error("dropping the stale link failed",
			"repo", ev.Repo, "issue", ev.Issue.Number, "err", err)
	}
	delete(e.markers, link.ProjectID)
	return cause
}

// ensureTask resolves the issue to a task, creating one when needed.
//
// The order matters and is explained in docs/design-notes.md 2: an existing
// link wins, then a marker already present in the issue body, then a marker
// found in the project's task descriptions, and only then a create. Skipping
// any of those produces a duplicate card.
func (e *Engine) ensureTask(ctx context.Context, m *config.Mapping, ev *gh.Event) (*store.Link, bool, error) {
	link, err := e.store.LinkByIssue(ev.Repo, ev.Issue.Number)
	if err == nil {
		return link, false, nil
	}
	if !errors.Is(err, store.ErrNoLink) {
		return nil, false, err
	}

	if taskID, ok := GitHubMarker(ev.Issue.Body); ok {
		if adopted, err := e.adopt(ctx, m, ev, taskID); err == nil {
			return adopted, false, nil
		} else {
			e.log.Warn("the task named by the issue marker cannot be adopted",
				"repo", ev.Repo, "issue", ev.Issue.Number, "task_id", taskID, "err", err)
		}
	}

	// The description marker goes in with the create call, so it exists even
	// when the create response was lost and nothing was written back to the
	// issue. This is the only thing that closes that window
	// (docs/design-notes.md 2).
	if taskID, found, err := e.taskByIssueMarker(ctx, m, ev.Issue.Number); err != nil {
		e.log.Error("scanning vikunja for the issue marker failed",
			"repo", ev.Repo, "issue", ev.Issue.Number, "err", err)
		return nil, false, err
	} else if found {
		if adopted, err := e.adopt(ctx, m, ev, taskID); err == nil {
			e.log.Info("adopting the task whose description references this issue",
				"repo", ev.Repo, "issue", ev.Issue.Number, "task_id", taskID)
			return adopted, false, nil
		} else {
			e.log.Warn("the task referencing this issue cannot be adopted",
				"repo", ev.Repo, "issue", ev.Issue.Number, "task_id", taskID, "err", err)
		}
	}

	task, err := e.vk.CreateTask(ctx, m.ProjectID, vk.Task{
		Title:       ev.Issue.Title,
		Description: SetVikunjaMarker(ev.Issue.Body, ev.Issue.HTMLURL, ev.Issue.Number),
	})
	if err != nil {
		return nil, false, err
	}
	if task.ID == 0 {
		return nil, false, fmt.Errorf("vikunja returned a task without an id")
	}

	link = &store.Link{Repo: ev.Repo, IssueNumber: ev.Issue.Number,
		ProjectID: m.ProjectID, TaskID: task.ID}
	if err := e.store.SaveLink(link); err != nil {
		return nil, false, err
	}
	if idx, ok := e.markers[m.ProjectID]; ok {
		idx.byIssue[ev.Issue.Number] = task.ID
	}

	if err := e.placeInDefaultBucket(ctx, m, task.ID); err != nil {
		// The card exists and is linked; only its column is wrong.
		e.log.Error("placing the new task in the default bucket failed",
			"repo", ev.Repo, "issue", ev.Issue.Number, "task_id", task.ID, "err", err)
	}
	e.writeIssueMarker(ctx, ev, task.ID)
	return link, true, nil
}

// adopt links an existing task to this issue.
func (e *Engine) adopt(ctx context.Context, m *config.Mapping, ev *gh.Event, taskID int64) (*store.Link, error) {
	if _, err := e.vk.GetTask(ctx, taskID); err != nil {
		return nil, err
	}
	// A task belongs to exactly one issue: link.task_id is unique, and saving
	// a second claim would fail this issue on every later attempt.
	if other, err := e.store.LinkByTask(taskID); err == nil &&
		(other.Repo != ev.Repo || other.IssueNumber != ev.Issue.Number) {
		return nil, fmt.Errorf("task %d already belongs to %s#%d",
			taskID, other.Repo, other.IssueNumber)
	}
	link := &store.Link{Repo: ev.Repo, IssueNumber: ev.Issue.Number,
		ProjectID: m.ProjectID, TaskID: taskID}
	if err := e.store.SaveLink(link); err != nil {
		return nil, err
	}
	return link, nil
}

// markerIndexTTL bounds how stale the description scan may be. Adoption always
// re-reads the task, so a stale entry costs one failed read, not a wrong link.
const markerIndexTTL = 5 * time.Minute

type markerIndex struct {
	built   time.Time
	byIssue map[int64]int64
}

// taskByIssueMarker finds the task whose description points at an issue.
func (e *Engine) taskByIssueMarker(ctx context.Context, m *config.Mapping, issueNumber int64) (int64, bool, error) {
	idx, ok := e.markers[m.ProjectID]
	if !ok || time.Since(idx.built) > markerIndexTTL {
		view, err := e.kanbanView(ctx, m)
		if err != nil {
			return 0, false, err
		}
		idx = &markerIndex{built: time.Now(), byIssue: map[int64]int64{}}
		for page := 1; page <= maxPages; page++ {
			tasks, err := e.vk.ViewTasks(ctx, m.ProjectID, view.ID, "", page)
			if err != nil {
				return 0, false, err
			}
			if len(tasks) == 0 {
				break
			}
			for i := range tasks {
				if n, ok := VikunjaMarker(tasks[i].Description); ok {
					idx.byIssue[n] = tasks[i].ID
				}
			}
		}
		e.markers[m.ProjectID] = idx
	}
	id, found := idx.byIssue[issueNumber]
	return id, found, nil
}

func (e *Engine) placeInDefaultBucket(ctx context.Context, m *config.Mapping, taskID int64) error {
	view, err := e.kanbanView(ctx, m)
	if err != nil {
		return err
	}
	bucket, ok := m.Buckets[m.DefaultBucket]
	if !ok {
		return fmt.Errorf("default bucket %q is not configured", m.DefaultBucket)
	}
	return e.vk.MoveToBucket(ctx, m.ProjectID, view.ID, bucket.ID, taskID)
}

// writeIssueMarker appends the task reference to the issue body. Best effort:
// the link table already holds the mapping, and the description marker is the
// authoritative back reference.
func (e *Engine) writeIssueMarker(ctx context.Context, ev *gh.Event, taskID int64) {
	if id, ok := GitHubMarker(ev.Issue.Body); ok && id == taskID {
		return
	}
	body := SetGitHubMarker(ev.Issue.Body, taskID)
	if _, err := e.gh.PatchIssue(ctx, ev.Repo, ev.Issue.Number, gh.IssuePatch{Body: &body}); err != nil {
		e.log.Error("writing the issue marker failed",
			"repo", ev.Repo, "issue", ev.Issue.Number, "task_id", taskID, "err", err)
	}
}

func (e *Engine) applyContent(ctx context.Context, link *store.Link, ev *gh.Event) error {
	title := ev.Issue.Title
	desc := SetVikunjaMarker(ev.Issue.Body, ev.Issue.HTMLURL, ev.Issue.Number)
	if _, err := e.vk.UpdateTask(ctx, link.TaskID, vk.TaskPatch{Title: &title, Description: &desc}); err != nil {
		return err
	}
	// Self healing: someone editing the issue can delete the marker.
	e.writeIssueMarker(ctx, ev, link.TaskID)
	return nil
}

func (e *Engine) setDone(ctx context.Context, link *store.Link, done bool) error {
	_, err := e.vk.UpdateTask(ctx, link.TaskID, vk.TaskPatch{Done: &done})
	return err
}

// applyLabels reconciles the whole mapped label set rather than acting on the
// single label the event names, which makes it idempotent and self correcting
// after a missed event.
//
// Labels outside the mapping are never touched, in either direction. Creating
// Vikunja labels on demand is explicitly out of scope (SPEC 7).
func (e *Engine) applyLabels(ctx context.Context, m *config.Mapping, link *store.Link, ev *gh.Event, task *vk.Task) error {
	managed := make(map[int64]bool, len(m.Labels))
	for _, id := range m.Labels {
		managed[id] = true
	}
	want := make(map[int64]bool, len(ev.Issue.Labels))
	for _, name := range ev.Issue.Labels {
		if id, ok := m.Labels[name]; ok {
			want[id] = true
		}
	}
	have := map[int64]bool{}
	for _, id := range task.LabelIDs() {
		if managed[id] {
			have[id] = true
		}
	}

	for id := range want {
		if !have[id] {
			if err := e.vk.AddLabel(ctx, link.TaskID, id); err != nil {
				return err
			}
		}
	}
	for id := range have {
		if !want[id] {
			if err := e.vk.RemoveLabel(ctx, link.TaskID, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyAssignees mirrors applyLabels. A GitHub user with no mapping is skipped
// with a warning rather than treated as a failure (SPEC 7); a lookup that
// failed is a failure, because the caller would otherwise store a hash saying
// the assignment was applied.
func (e *Engine) applyAssignees(ctx context.Context, m *config.Mapping, link *store.Link, ev *gh.Event, task *vk.Task) error {
	byGitHub := make(map[string]string, len(e.cfg.Users))
	for _, u := range e.cfg.Users {
		byGitHub[u.GitHub] = u.Vikunja
	}

	managed := map[int64]bool{}
	for _, u := range e.cfg.Users {
		id, ok, err := e.vikunjaUserID(ctx, m.ProjectID, u.Vikunja)
		if err != nil {
			return err
		}
		if ok {
			managed[id] = true
		}
	}
	want := map[int64]bool{}
	for _, login := range ev.Issue.Assignees {
		username, ok := byGitHub[login]
		if !ok {
			e.log.Warn("github user has no vikunja mapping, skipping assignment",
				"repo", ev.Repo, "issue", ev.Issue.Number, "github_user", login)
			continue
		}
		id, ok, err := e.vikunjaUserID(ctx, m.ProjectID, username)
		if err != nil {
			return err
		}
		if ok {
			want[id] = true
		}
	}

	have := map[int64]bool{}
	for _, id := range task.AssigneeIDs() {
		if managed[id] {
			have[id] = true
		}
	}

	for id := range want {
		if !have[id] {
			if err := e.vk.Assign(ctx, link.TaskID, id); err != nil {
				return err
			}
		}
	}
	for id := range have {
		if !want[id] {
			if err := e.vk.Unassign(ctx, link.TaskID, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// vikunjaUserID resolves and caches a username.
//
// A user the project genuinely does not have is a configuration fact: cache the
// miss and carry on, which is what SPEC 7 asks for. A lookup that failed is not
// a fact, and must not be cached or swallowed: reporting it as "no such user"
// would let the caller store a hash claiming the assignment was applied, and no
// later event or reconcile would ever retry it.
func (e *Engine) vikunjaUserID(ctx context.Context, projectID int64, username string) (int64, bool, error) {
	k := userKey{projectID, username}
	if id, ok := e.users[k]; ok {
		return id, id != 0, nil
	}
	u, err := e.vk.ProjectUser(ctx, projectID, username)
	if err != nil {
		if errors.Is(err, vk.ErrUserNotFound) {
			e.log.Warn("vikunja project has no such user, skipping assignment",
				"project_id", projectID, "username", username)
			e.users[k] = 0
			return 0, false, nil
		}
		return 0, false, err
	}
	e.users[k] = u.ID
	return u.ID, true, nil
}

// issueContent is the GitHub side of the link, in the canonical shape used for
// loop detection.
func issueContent(ev *gh.Event) Content {
	return Content{
		Title:     ev.Issue.Title,
		Body:      ev.Issue.Body,
		State:     ev.Issue.State,
		Labels:    ev.Issue.Labels,
		Assignees: ev.Issue.Assignees,
	}
}

// kanbanView returns the project's kanban view, detecting it once and caching
// it. Reconciliation needs it too, not just the outbound path
// (docs/api-notes.md 1.1).
func (e *Engine) kanbanView(ctx context.Context, m *config.Mapping) (*vk.View, error) {
	if v, ok := e.views[m.ProjectID]; ok {
		return v, nil
	}
	views, err := e.vk.Views(ctx, m.ProjectID)
	if err != nil {
		return nil, err
	}

	var found *vk.View
	for i := range views {
		v := &views[i]
		if m.KanbanViewID != 0 {
			if v.ID == m.KanbanViewID {
				found = v
				break
			}
			continue
		}
		if v.Kind == vk.ViewKindKanban {
			found = v
			break
		}
	}
	if found == nil {
		if m.KanbanViewID != 0 {
			return nil, fmt.Errorf("project %d has no view %d", m.ProjectID, m.KanbanViewID)
		}
		return nil, fmt.Errorf("project %d has no kanban view", m.ProjectID)
	}
	if found.Kind != vk.ViewKindKanban {
		return nil, fmt.Errorf("view %d of project %d is a %s view, not kanban",
			found.ID, m.ProjectID, found.Kind)
	}
	if m.KanbanViewID == 0 {
		e.log.Info("detected kanban view", "project_id", m.ProjectID, "view_id", found.ID)
	}
	e.checkDoneBucket(m, found)
	e.views[m.ProjectID] = found
	return found, nil
}

// checkDoneBucket warns when the configured done bucket cannot behave as the
// specification assumes. Vikunja marks a task done by itself when it enters the
// view's own done bucket (docs/api-notes.md 4.2); if that is a different bucket,
// or none, a card can sit in the done column while the issue stays open.
func (e *Engine) checkDoneBucket(m *config.Mapping, v *vk.View) {
	done, ok := m.Buckets["done"]
	if !ok {
		return
	}
	switch {
	case v.DoneBucketID == 0:
		e.log.Warn("the kanban view marks no bucket as done, so moving a card there will not close the issue",
			"project_id", m.ProjectID, "view_id", v.ID, "configured", done.ID)
	case v.DoneBucketID != done.ID:
		e.log.Warn("configured done bucket differs from the view done bucket",
			"project_id", m.ProjectID, "view_id", v.ID,
			"configured", done.ID, "view_done_bucket", v.DoneBucketID)
	}
}

// commentHTML renders a GitHub comment for the Vikunja description editor. The
// body stays raw markdown by SPEC 7; only the attribution is markup, because
// every comment the bridge writes is authored by the bridge account and would
// otherwise lose its origin.
func commentHTML(c *gh.Comment) string {
	if c == nil {
		return ""
	}
	var b strings.Builder
	if c.Author != "" {
		fmt.Fprintf(&b, "<p><strong>%s</strong> on GitHub:</p>\n", html.EscapeString(c.Author))
	}
	b.WriteString(c.Body)
	return b.String()
}
