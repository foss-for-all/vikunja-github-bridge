package sync

import (
	"context"
	"log/slog"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/metrics"
	"github.com/OctopusET/ghvk/internal/store"
	"github.com/OctopusET/ghvk/internal/vk"
)

// drainTimeout bounds how long a shutdown waits for queued work. The overall
// budget is 30 seconds (DEPLOY 4.5); anything still pending after this is
// recovered by reconciliation.
const drainTimeout = 20 * time.Second

// VikunjaAPI and GitHubAPI are the surfaces the rules use, narrowed so tests
// can supply fakes without a network.
type VikunjaAPI interface {
	CreateTask(ctx context.Context, projectID int64, t vk.Task) (*vk.Task, error)
	UpdateTask(ctx context.Context, taskID int64, patch vk.TaskPatch) (*vk.Task, error)
	GetTask(ctx context.Context, taskID int64) (*vk.Task, error)
	AddComment(ctx context.Context, taskID int64, comment string) error
	AddLabel(ctx context.Context, taskID, labelID int64) error
	RemoveLabel(ctx context.Context, taskID, labelID int64) error
	Assign(ctx context.Context, taskID, userID int64) error
	Unassign(ctx context.Context, taskID, userID int64) error
	MoveToBucket(ctx context.Context, projectID, viewID, bucketID, taskID int64) error
	Views(ctx context.Context, projectID int64) ([]vk.View, error)
	KanbanView(ctx context.Context, projectID int64) (*vk.View, error)
	ProjectUser(ctx context.Context, projectID int64, username string) (*vk.User, error)
	ViewTasks(ctx context.Context, projectID, viewID int64, filter string, page int) ([]vk.Task, error)
	CurrentUser(ctx context.Context) (*vk.User, error)
}

type GitHubAPI interface {
	GetIssue(ctx context.Context, repo string, number int64) (*gh.RemoteIssue, error)
	PatchIssue(ctx context.Context, repo string, number int64, patch gh.IssuePatch) (*gh.RemoteIssue, error)
	AddLabels(ctx context.Context, repo string, number int64, labels []string) error
	RemoveLabel(ctx context.Context, repo string, number int64, label string) error
	ListIssuesSince(ctx context.Context, repo string, since time.Time, page int) ([]gh.RemoteIssue, int, error)
	CurrentUser(ctx context.Context) (string, error)
}

// Engine owns the worker goroutine and the synchronisation rules. It
// implements httpapi.Sink.
//
// Every mutation runs on one goroutine (SPEC 3). Serial execution is not a
// throughput compromise here: it removes the possibility of two events racing
// on the same link row, and the load is a few events per second at most.
type Engine struct {
	cfg     *config.Config
	store   *store.Store
	vk      VikunjaAPI
	gh      GitHubAPI
	log     *slog.Logger
	status  *Status
	metrics *metrics.Metrics

	repos map[string]*config.Mapping
	views map[int64]*vk.View // project id to its kanban view
	users map[userKey]int64  // vikunja username to id, per project
	// markers indexes tasks by the issue their description references, so a
	// create whose response was lost does not become a duplicate card.
	markers map[int64]*markerIndex
	queue   *Queue

	// reconcileC carries a request to reconcile. It has room for one, so a
	// tick arriving while a run is in progress coalesces instead of queueing.
	reconcileC chan struct{}

	// guards disables individual loop protections. Only tests set this, to
	// prove that each remaining guard is sufficient on its own (SPEC 14.1).
	guards guards
}

// guards mirrors the three defences of SPEC 9.
type guards struct {
	actorOff bool
	hashOff  bool
}

type userKey struct {
	projectID int64
	username  string
}

type item struct {
	github  *gh.Event
	vikunja *vk.Event
}

type Options struct {
	Config  *config.Config
	Store   *store.Store
	Vikunja VikunjaAPI
	GitHub  GitHubAPI
	Log     *slog.Logger
	Status  *Status
	Metrics *metrics.Metrics
}

func NewEngine(o Options) *Engine {
	if o.Metrics == nil {
		o.Metrics = metrics.New()
	}
	e := &Engine{
		cfg: o.Config, store: o.Store, vk: o.Vikunja, gh: o.GitHub,
		log: o.Log, status: o.Status, metrics: o.Metrics,
		repos:   make(map[string]*config.Mapping, len(o.Config.Mappings)),
		views:   map[int64]*vk.View{},
		users:   map[userKey]int64{},
		markers: map[int64]*markerIndex{},
		queue:   NewQueue(o.Config.Debounce.D(), o.Config.QueueMax, o.Log),

		reconcileC: make(chan struct{}, 1),
	}
	for i := range o.Config.Mappings {
		m := &o.Config.Mappings[i]
		e.repos[m.Repo] = m
	}
	return e
}

// GitHub and Vikunja implement httpapi.Sink. They must never block: the
// receiver has to answer inside GitHub's ten second webhook timeout (SPEC 3).
func (e *Engine) GitHub(ev *gh.Event)  { e.queue.Push(githubKey(ev), item{github: ev}) }
func (e *Engine) Vikunja(ev *vk.Event) { e.queue.Push(vikunjaKey(ev), item{vikunja: ev}) }

// QueueDepth feeds /healthz.
func (e *Engine) QueueDepth() int { return e.queue.Depth() }

// Run processes events serially until ctx is cancelled, then drains what is
// left under its own deadline.
//
// Reconciliation runs here too rather than on its own goroutine. It calls the
// same rules and touches the same caches, so giving it a second goroutine would
// be a data race and would reintroduce exactly the concurrent writes to one
// link row that SPEC 3 removes by design.
func (e *Engine) Run(ctx context.Context) {
	e.Preflight(ctx)
	if err := e.Reconcile(ctx); err != nil {
		// A first run that fails is not fatal; the ticker retries.
		e.log.Error("startup reconcile failed", "err", err)
	}

	for {
		select {
		case <-ctx.Done():
			e.drain()
			return
		case <-e.reconcileC:
			if err := e.Reconcile(ctx); err != nil {
				e.log.Error("reconcile failed", "err", err)
			}
		case it := <-e.queue.C():
			// Cancellation and a ready item can be ready at once, and select
			// picks at random. Dispatching under a dead context turns real
			// work into a dead letter that reconciliation then has to undo.
			if ctx.Err() != nil {
				e.drain()
				return
			}
			e.dispatch(ctx, it)
		}
	}
}

// RequestReconcile asks the worker to reconcile. It never blocks: if a request
// is already waiting, this one is the same request.
func (e *Engine) RequestReconcile() {
	select {
	case e.reconcileC <- struct{}{}:
	default:
	}
}

// ReconcileTicker drives the periodic runs (SPEC 10).
func (e *Engine) ReconcileTicker(ctx context.Context) {
	t := time.NewTicker(e.cfg.ReconcileInterval.D())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.RequestReconcile()
		}
	}
}

func (e *Engine) drain() {
	// Release anything still waiting out its quiet period; those are real
	// changes that would otherwise be lost.
	e.queue.Flush()
	if e.queue.Depth() == 0 {
		return
	}
	e.log.Info("draining event queue", "pending", e.queue.Depth())
	// The parent context is already cancelled, so give the drain a fresh one.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), drainTimeout)
	defer cancel()
	for {
		select {
		case it := <-e.queue.C():
			e.dispatch(ctx, it)
		default:
			return
		}
		if ctx.Err() != nil {
			e.log.Warn("drain deadline reached, remaining events left to reconciliation",
				"pending", e.queue.Depth())
			return
		}
	}
}

func (e *Engine) dispatch(ctx context.Context, it item) {
	switch {
	case it.github != nil:
		e.runGitHub(ctx, it.github)
	case it.vikunja != nil:
		e.runVikunja(ctx, it.vikunja)
	}
}

func (e *Engine) runGitHub(ctx context.Context, ev *gh.Event) {
	link, err := e.handleGitHub(ctx, ev)
	result := "ok"
	if err != nil {
		result = "error"
	}
	e.metrics.Sync(metrics.DirectionInbound, result)
	e.log.Info("sync", "direction", "gh2vk", "repo", ev.Repo,
		"issue", ev.Issue.Number, "task_id", taskIDOf(link),
		"action", ev.Action, "result", result)
	if err != nil {
		e.fail(ctx, "github", ev, err)
	}
}

// taskIDOf reports 0 rather than omitting the field, so every sync record has
// the same shape and a log query never has to special case it (SPEC 13).
func taskIDOf(l *store.Link) int64 {
	if l == nil {
		return 0
	}
	return l.TaskID
}

func (e *Engine) runVikunja(ctx context.Context, ev *vk.Event) {
	link, err := e.handleVikunja(ctx, ev)
	result := "ok"
	if err != nil {
		result = "error"
	}
	repo, issue := "", int64(0)
	if link != nil {
		repo, issue = link.Repo, link.IssueNumber
	}
	e.metrics.Sync(metrics.DirectionOutbound, result)
	e.log.Info("sync", "direction", "vk2gh", "repo", repo, "issue", issue,
		"task_id", ev.Task.ID, "action", ev.Name, "result", result)
	if err != nil {
		e.fail(ctx, "vikunja", ev, err)
	}
}

// fail records a terminal failure. Retry of the transport already happened
// inside the API clients; what reaches here is either a 4xx, an exhausted
// ladder, or a non-idempotent call that must not be repeated
// (docs/design-notes.md 1 and 8).
func (e *Engine) fail(ctx context.Context, source string, payload any, cause error) {
	e.log.Error("sync failed", "source", source, "err", cause)
	body, err := encode(payload)
	if err != nil {
		e.log.Error("encoding the dead letter payload failed", "err", err)
		return
	}
	added, err := e.store.AddDeadLetter(source, string(body), cause.Error())
	if err != nil {
		e.log.Error("recording the dead letter failed", "err", err)
		return
	}
	if added {
		e.metrics.DeadLetterAdded()
	}
}

// mapping returns the configuration for a repository.
func (e *Engine) mapping(repo string) (*config.Mapping, bool) {
	m, ok := e.repos[repo]
	return m, ok
}
