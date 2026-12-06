package sync

import (
	"context"
	"fmt"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/vk"
)

const (
	// KVReconcileCursor is the kv key holding the RFC3339 start time of the
	// last fully successful run.
	KVReconcileCursor = "reconcile_cursor"

	// firstRunWindow is how far back the very first run looks (SPEC 10).
	firstRunWindow = 24 * time.Hour

	// actionReconcile is a synthetic action meaning "apply everything". A real
	// event names one change; a reconcile has no idea which field drifted.
	actionReconcile = "ghvk:reconcile"

	// reconcileDoer keeps reconciliation clear of the actor guard. It is not
	// an echo of a bridge write, so only the content hash may stop it
	// (SPEC 10).
	reconcileDoer = "ghvk:reconcile"

	maxPages = 100
)

// Reconcile pulls both sides for changes since the cursor and pushes whatever
// disagrees with the link table through the ordinary rules.
//
// Webhooks are lost: during a restart, a network partition, a GitHub incident.
// Without this the bridge drifts and needs manual repair. In this
// implementation it is stronger than a safety net; see docs/design-notes.md 3.
func (e *Engine) Reconcile(ctx context.Context) error {
	start := time.Now().UTC()
	cursor, err := e.cursor()
	if err != nil {
		// Guessing here would look back only the first run window and then
		// advance the cursor over everything older, losing it silently.
		return fmt.Errorf("reading the reconcile cursor: %w", err)
	}
	// The window is widened on purpose: clocks drift and an item updated in
	// the same second as the cursor would otherwise fall between two runs.
	since := cursor.Add(-e.cfg.ReconcileLookback.D())

	var total, failed int
	for i := range e.cfg.Mappings {
		m := &e.cfg.Mappings[i]

		n, bad := e.reconcileGitHub(ctx, m, since)
		total, failed = total+n, failed+bad
		n, bad = e.reconcileVikunja(ctx, m, since)
		total, failed = total+n, failed+bad
	}

	if failed > 0 {
		// The cursor stays put so the next run sees the same window again.
		// Advancing it here would turn a transient failure into permanent
		// drift (SPEC 10).
		e.log.Warn("reconcile finished with failures, cursor not advanced",
			"checked", total, "failed", failed, "since", since)
		return fmt.Errorf("reconcile: %d of %d items failed", failed, total)
	}

	if err := e.store.SetKV(KVReconcileCursor, start.Format(time.RFC3339)); err != nil {
		return err
	}
	e.status.SetLastReconcile(start)
	e.metrics.SetLastReconcile(start)
	e.log.Info("reconcile complete", "checked", total, "since", since,
		"took", time.Since(start).Round(time.Millisecond))
	return nil
}

func (e *Engine) cursor() (time.Time, error) {
	v, ok, err := e.store.GetKV(KVReconcileCursor)
	if err != nil {
		return time.Time{}, err
	}
	if !ok {
		return time.Now().UTC().Add(-firstRunWindow), nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		// A value that cannot be parsed is not a value; start the window over
		// rather than skipping it.
		e.log.Warn("stored reconcile cursor is unparseable, starting over",
			"value", v, "err", err)
		return time.Now().UTC().Add(-firstRunWindow), nil
	}
	return t, nil
}

func (e *Engine) reconcileGitHub(ctx context.Context, m *config.Mapping, since time.Time) (checked, failed int) {
	for page := 1; page <= maxPages; page++ {
		// sent is the count before pull requests were filtered out. Paging on
		// the filtered count reads a full page as the last one.
		issues, sent, err := e.gh.ListIssuesSince(ctx, m.Repo, since, page)
		if err != nil {
			e.log.Error("listing github issues failed",
				"repo", m.Repo, "page", page, "err", err)
			return checked, failed + 1
		}
		if sent == 0 {
			return checked, failed
		}

		for i := range issues {
			checked++
			ev := issueEventFrom(m.Repo, &issues[i])
			if _, err := e.handleGitHub(ctx, ev); err != nil {
				failed++
				e.log.Error("reconciling an issue failed",
					"repo", m.Repo, "issue", ev.Issue.Number, "err", err)
				e.fail(ctx, "reconcile-github", ev, err)
			}
		}
		if sent < gh.PageSize() {
			return checked, failed
		}
	}
	e.log.Warn("stopped paging github issues at the page limit",
		"repo", m.Repo, "max_pages", maxPages)
	return checked, failed
}

func (e *Engine) reconcileVikunja(ctx context.Context, m *config.Mapping, since time.Time) (checked, failed int) {
	view, err := e.kanbanView(ctx, m)
	if err != nil {
		e.log.Error("resolving the kanban view failed",
			"repo", m.Repo, "project_id", m.ProjectID, "err", err)
		return 0, 1
	}

	filter := vk.UpdatedSinceFilter(since)
	for page := 1; page <= maxPages; page++ {
		tasks, err := e.vk.ViewTasks(ctx, m.ProjectID, view.ID, filter, page)
		if err != nil {
			e.log.Error("listing vikunja tasks failed",
				"project_id", m.ProjectID, "page", page, "err", err)
			return checked, failed + 1
		}
		if len(tasks) == 0 {
			return checked, failed
		}

		for i := range tasks {
			checked++
			ev := &vk.Event{Name: vk.EventTaskUpdated, Doer: reconcileDoer, Task: tasks[i]}
			if _, err := e.handleVikunja(ctx, ev); err != nil {
				failed++
				e.log.Error("reconciling a task failed",
					"project_id", m.ProjectID, "task_id", tasks[i].ID, "err", err)
				e.fail(ctx, "reconcile-vikunja", ev, err)
			}
		}
		// Do not infer the page size: the instance may cap per_page below what
		// was asked for, and a short first page would then end the walk.
		// Stop only on an empty page.
	}
	e.log.Warn("stopped paging vikunja tasks at the page limit",
		"project_id", m.ProjectID, "max_pages", maxPages)
	return checked, failed
}

// issueEventFrom turns a listed issue into the event shape the inbound rules
// expect.
func issueEventFrom(repo string, i *gh.RemoteIssue) *gh.Event {
	return &gh.Event{
		Type:   "issues",
		Action: actionReconcile,
		Repo:   repo,
		Issue: gh.Issue{
			Number:    i.Number,
			Title:     i.Title,
			Body:      i.Body,
			State:     i.State,
			HTMLURL:   i.HTMLURL,
			Labels:    i.LabelNames(),
			Assignees: i.AssigneeLogins(),
		},
	}
}
