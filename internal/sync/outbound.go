package sync

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/store"
	"github.com/OctopusET/ghvk/internal/vk"
)

// Outbound is what a Vikunja event would produce on GitHub, and why it will not
// if Reason is set.
//
// SPEC 8 allows exactly two effects: the issue state, and the labels mapped to
// kanban buckets. Title, body and comments are never pushed back.
type Outbound struct {
	Link    *store.Link
	Mapping *config.Mapping
	Content Content
	Hash    string
	State   string // open or closed

	// ManageLabels is false when the task sits in a column the configuration
	// does not describe. The bridge then has no opinion about labels and must
	// leave every one of them alone.
	ManageLabels bool

	// Reason names the guard that stopped this event; empty means proceed.
	Reason string
}

func (o Outbound) Skip() bool { return o.Reason != "" }

// decideOutbound applies the loop guards of SPEC 9 that survive to this layer.
//
// The receiver already dropped events from the bridge account, but the actor
// check is repeated here so that the rule holds even when an event arrives by
// another route, and so the guards can be exercised independently in tests.
func (e *Engine) decideOutbound(_ context.Context, ev *vk.Event) (Outbound, error) {
	// Case insensitive, because the account names come from two systems that
	// each have their own opinion about case, and the preflight check that
	// tells an operator this is configured correctly compares the same way.
	if !e.guards.actorOff && ev.Doer != "" && strings.EqualFold(ev.Doer, e.cfg.Vikunja.BotUsername) {
		return Outbound{Reason: "actor"}, nil
	}

	// A card created directly in Vikunja has no link and is never pushed to
	// GitHub (SPEC 8).
	link, err := e.store.LinkByTask(ev.Task.ID)
	if errors.Is(err, store.ErrNoLink) {
		return Outbound{Reason: "unmapped"}, nil
	}
	if err != nil {
		return Outbound{}, err
	}
	m, ok := e.mapping(link.Repo)
	if !ok {
		return Outbound{Link: link, Reason: "unmapped"}, nil
	}

	content, manageLabels := outboundContent(m, &ev.Task)
	h := content.Hash()
	if !e.guards.hashOff && link.GHHash == h {
		return Outbound{Link: link, Reason: "hash"}, nil
	}
	if !manageLabels {
		e.log.Warn("task is in a column the configuration does not map, leaving labels alone",
			"task_id", ev.Task.ID, "bucket_id", ev.Task.BucketID, "project_id", link.ProjectID)
	}

	return Outbound{Link: link, Mapping: m, Content: content, Hash: h,
		State: content.State, ManageLabels: manageLabels}, nil
}

// outboundContent projects a task onto the only two GitHub fields the bridge
// may write, and reports whether the labels can be decided at all.
//
// A bucket id of zero means the payload did not carry one; an unrecognised id
// means the board has a column the configuration does not describe. In both
// cases the bridge cannot say which bucket label belongs on the issue, and
// removing every managed label would be a destructive guess.
func outboundContent(m *config.Mapping, task *vk.Task) (Content, bool) {
	state := "open"
	if task.Done {
		state = "closed"
	}
	c := Content{State: state, Bucket: strconv.FormatInt(task.BucketID, 10)}

	name, known := bucketNameByID(m, task.BucketID)
	if task.BucketID == 0 || !known {
		return c, false
	}
	if l := m.Buckets[name].Label; l != "" {
		c.Labels = []string{l}
	}
	return c, true
}

// bucketLabels is every label the bridge manages through bucket placement. Any
// GitHub label outside this set is left alone.
func bucketLabels(m *config.Mapping) []string {
	out := make([]string, 0, len(m.Buckets))
	for _, b := range m.Buckets {
		if b.Label != "" {
			out = append(out, b.Label)
		}
	}
	return out
}

func bucketNameByID(m *config.Mapping, id int64) (string, bool) {
	for name, b := range m.Buckets {
		if b.ID == id {
			return name, true
		}
	}
	return "", false
}

func (e *Engine) handleVikunja(ctx context.Context, ev *vk.Event) (*store.Link, error) {
	out, err := e.decideOutbound(ctx, ev)
	if err != nil {
		return nil, err
	}
	if out.Skip() {
		e.metrics.Dropped(out.Reason)
		e.log.Debug("event dropped", "source", "vikunja", "reason", out.Reason,
			"task_id", ev.Task.ID)
		return out.Link, nil
	}
	return out.Link, e.writeOutbound(ctx, ev, out)
}

// writeOutbound applies the only two effects SPEC 8 permits.
//
// The current issue is read first so that nothing is written when nothing
// differs. That costs one request per workflow change, which is rare, and it
// keeps the bridge from producing GitHub events that it then has to filter.
func (e *Engine) writeOutbound(ctx context.Context, ev *vk.Event, out Outbound) error {
	issue, err := e.gh.GetIssue(ctx, out.Link.Repo, out.Link.IssueNumber)
	if err != nil {
		return err
	}

	if issue.State != out.State {
		state := out.State
		if _, err := e.gh.PatchIssue(ctx, out.Link.Repo, out.Link.IssueNumber,
			gh.IssuePatch{State: &state}); err != nil {
			return err
		}
	}

	if out.ManageLabels {
		if err := e.applyIssueLabels(ctx, out, issue); err != nil {
			return err
		}
	}

	// Only now, and only for the side that was written (SPEC 9).
	out.Link.GHHash = out.Hash
	return e.store.SaveLink(out.Link)
}

// applyIssueLabels moves the issue onto the label of the task's bucket and
// removes the labels of the other buckets. Labels the bridge does not manage
// are never touched.
func (e *Engine) applyIssueLabels(ctx context.Context, out Outbound, issue *gh.RemoteIssue) error {
	managed := make(map[string]bool)
	for _, l := range bucketLabels(out.Mapping) {
		managed[l] = true
	}
	if len(managed) == 0 {
		return nil
	}

	want := make(map[string]bool, len(out.Content.Labels))
	for _, l := range out.Content.Labels {
		want[l] = true
	}
	have := map[string]bool{}
	for _, l := range issue.LabelNames() {
		if managed[l] {
			have[l] = true
		}
	}

	var add []string
	for l := range want {
		if !have[l] {
			add = append(add, l)
		}
	}
	if len(add) > 0 {
		slices.Sort(add)
		if err := e.gh.AddLabels(ctx, out.Link.Repo, out.Link.IssueNumber, add); err != nil {
			return err
		}
	}

	var remove []string
	for l := range have {
		if !want[l] {
			remove = append(remove, l)
		}
	}
	slices.Sort(remove)
	for _, l := range remove {
		if err := e.gh.RemoveLabel(ctx, out.Link.Repo, out.Link.IssueNumber, l); err != nil {
			return err
		}
	}
	return nil
}
