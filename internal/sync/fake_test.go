package sync

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/store"
	"github.com/OctopusET/ghvk/internal/vk"
)

type fakeVK struct {
	// The worker calls these from its own goroutine while a test inspects
	// them from the test goroutine, so the fakes have to be safe to share.
	mu sync.Mutex

	tasks  map[int64]*vk.Task
	nextID int64
	views  []vk.View
	users  map[string]int64
	calls  []string

	createErr      error
	projectUserErr error
	getErr         map[int64]error
}

func newFakeVK() *fakeVK {
	return &fakeVK{
		tasks:  map[int64]*vk.Task{},
		nextID: 100,
		views: []vk.View{
			{ID: 1, Kind: "list"},
			{ID: 4, Kind: vk.ViewKindKanban, DefaultBucketID: 101, DoneBucketID: 104},
		},
		users:  map[string]int64{"octo": 2, "exdev": 3},
		getErr: map[int64]error{},
	}
}

func (f *fakeVK) record(format string, a ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

func (f *fakeVK) did(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func (f *fakeVK) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeVK) CreateTask(_ context.Context, projectID int64, t vk.Task) (*vk.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("CreateTask project=%d title=%q desc=%q", projectID, t.Title, t.Description)
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.nextID++
	out := t
	out.ID = f.nextID
	out.ProjectID = projectID
	f.tasks[out.ID] = &out
	return &out, nil
}

func (f *fakeVK) UpdateTask(_ context.Context, taskID int64, p vk.TaskPatch) (*vk.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("UpdateTask task=%d title=%v done=%v desc=%v",
		taskID, deref(p.Title), derefBool(p.Done), deref(p.Description))
	t, ok := f.tasks[taskID]
	if !ok {
		return nil, notFound(taskID)
	}
	if p.Title != nil {
		t.Title = *p.Title
	}
	if p.Description != nil {
		t.Description = *p.Description
	}
	if p.Done != nil {
		t.Done = *p.Done
	}
	return t, nil
}

func (f *fakeVK) GetTask(_ context.Context, taskID int64) (*vk.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("GetTask task=%d", taskID)
	if err := f.getErr[taskID]; err != nil {
		return nil, err
	}
	t, ok := f.tasks[taskID]
	if !ok {
		return nil, notFound(taskID)
	}
	return t, nil
}

func notFound(taskID int64) error {
	return &vk.APIError{Method: "GET", Path: fmt.Sprintf("/tasks/%d", taskID),
		Status: 404, Body: `{"message":"task does not exist"}`}
}

func (f *fakeVK) AddComment(_ context.Context, taskID int64, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("AddComment task=%d comment=%q", taskID, comment)
	return nil
}

func (f *fakeVK) AddLabel(_ context.Context, taskID, labelID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("AddLabel task=%d label=%d", taskID, labelID)
	if t, ok := f.tasks[taskID]; ok {
		t.Labels = append(t.Labels, vk.Label{ID: labelID})
	}
	return nil
}

func (f *fakeVK) RemoveLabel(_ context.Context, taskID, labelID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("RemoveLabel task=%d label=%d", taskID, labelID)
	if t, ok := f.tasks[taskID]; ok {
		t.Labels = slices.DeleteFunc(t.Labels, func(l vk.Label) bool { return l.ID == labelID })
	}
	return nil
}

func (f *fakeVK) Assign(_ context.Context, taskID, userID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Assign task=%d user=%d", taskID, userID)
	if t, ok := f.tasks[taskID]; ok {
		t.Assignees = append(t.Assignees, vk.User{ID: userID})
	}
	return nil
}

func (f *fakeVK) Unassign(_ context.Context, taskID, userID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Unassign task=%d user=%d", taskID, userID)
	if t, ok := f.tasks[taskID]; ok {
		t.Assignees = slices.DeleteFunc(t.Assignees, func(u vk.User) bool { return u.ID == userID })
	}
	return nil
}

func (f *fakeVK) MoveToBucket(_ context.Context, projectID, viewID, bucketID, taskID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("MoveToBucket project=%d view=%d bucket=%d task=%d", projectID, viewID, bucketID, taskID)
	if t, ok := f.tasks[taskID]; ok {
		t.BucketID = bucketID
	}
	return nil
}

func (f *fakeVK) Views(_ context.Context, projectID int64) ([]vk.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Views project=%d", projectID)
	return f.views, nil
}

func (f *fakeVK) KanbanView(ctx context.Context, projectID int64) (*vk.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.views {
		if f.views[i].Kind == vk.ViewKindKanban {
			return &f.views[i], nil
		}
	}
	return nil, fmt.Errorf("no kanban view")
}

func (f *fakeVK) ProjectUser(_ context.Context, projectID int64, username string) (*vk.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("ProjectUser project=%d username=%s", projectID, username)
	if f.projectUserErr != nil {
		return nil, f.projectUserErr
	}
	id, ok := f.users[username]
	if !ok {
		// Mirror the client: a genuine absence is distinguishable from a
		// failed lookup.
		return nil, fmt.Errorf("%w: %q", vk.ErrUserNotFound, username)
	}
	return &vk.User{ID: id, Username: username}, nil
}

func (f *fakeVK) ViewTasks(_ context.Context, projectID, viewID int64, filter string, page int) ([]vk.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("ViewTasks project=%d view=%d page=%d filter=%q", projectID, viewID, page, filter)
	if page > 1 {
		return nil, nil
	}
	out := make([]vk.Task, 0, len(f.tasks))
	for _, t := range f.tasks {
		out = append(out, *t)
	}
	slices.SortFunc(out, func(a, b vk.Task) int { return int(a.ID - b.ID) })
	return out, nil
}

func (f *fakeVK) CurrentUser(context.Context) (*vk.User, error) {
	return &vk.User{ID: 9, Username: "gh-bridge"}, nil
}

type fakeGH struct {
	mu sync.Mutex

	pullRequestsPerPage int

	issues map[int64]*gh.RemoteIssue
	calls  []string
	err    error
}

func newFakeGH() *fakeGH { return &fakeGH{issues: map[int64]*gh.RemoteIssue{}} }

func (f *fakeGH) record(format string, a ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

func (f *fakeGH) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeGH) GetIssue(_ context.Context, repo string, number int64) (*gh.RemoteIssue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("GetIssue repo=%s issue=%d", repo, number)
	if f.err != nil {
		return nil, f.err
	}
	return f.issue(number), nil
}

func (f *fakeGH) PatchIssue(_ context.Context, repo string, number int64, p gh.IssuePatch) (*gh.RemoteIssue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("PatchIssue repo=%s issue=%d body=%v state=%v", repo, number, deref(p.Body), deref(p.State))
	if f.err != nil {
		return nil, f.err
	}
	i := f.issue(number)
	if p.Body != nil {
		i.Body = *p.Body
	}
	if p.State != nil {
		i.State = *p.State
	}
	return i, nil
}

func (f *fakeGH) AddLabels(_ context.Context, repo string, number int64, labels []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(labels) == 0 {
		return nil // the real client sends no request for an empty set
	}
	f.record("AddLabels repo=%s issue=%d labels=%v", repo, number, labels)
	if f.err != nil {
		return f.err
	}
	i := f.issue(number)
	for _, l := range labels {
		if !slices.ContainsFunc(i.Labels, func(x struct {
			Name string `json:"name"`
		}) bool {
			return x.Name == l
		}) {
			i.Labels = append(i.Labels, struct {
				Name string `json:"name"`
			}{l})
		}
	}
	return nil
}

func (f *fakeGH) RemoveLabel(_ context.Context, repo string, number int64, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("RemoveLabel repo=%s issue=%d label=%s", repo, number, label)
	if f.err != nil {
		return f.err
	}
	i := f.issue(number)
	i.Labels = slices.DeleteFunc(i.Labels, func(x struct {
		Name string `json:"name"`
	}) bool {
		return x.Name == label
	})
	return nil
}

func (f *fakeGH) issue(number int64) *gh.RemoteIssue {
	i, ok := f.issues[number]
	if !ok {
		i = &gh.RemoteIssue{Number: number, State: "open"}
		f.issues[number] = i
	}
	return i
}

func (f *fakeGH) did(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

// pullRequestsPerPage is how many pull requests the API mixes into each page.
// They are filtered out before the caller sees them, which is exactly the
// condition that made paging stop one page early.
func (f *fakeGH) ListIssuesSince(_ context.Context, repo string, since time.Time, page int) ([]gh.RemoteIssue, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("ListIssuesSince repo=%s page=%d since=%s", repo, page, since.UTC().Format(time.RFC3339))
	if f.err != nil {
		return nil, 0, f.err
	}

	all := make([]gh.RemoteIssue, 0, len(f.issues))
	for _, i := range f.issues {
		all = append(all, *i)
	}
	slices.SortFunc(all, func(a, b gh.RemoteIssue) int { return int(a.Number - b.Number) })

	size := gh.PageSize() - f.pullRequestsPerPage
	if size < 1 {
		size = 1
	}
	start := (page - 1) * size
	if start >= len(all) {
		return nil, 0, nil
	}
	end := min(start+size, len(all))
	out := all[start:end]
	// The API sent the issues plus the pull requests it mixed in.
	sent := len(out)
	if end < len(all) || f.pullRequestsPerPage > 0 {
		sent = len(out) + f.pullRequestsPerPage
	}
	return out, sent, nil
}

func (f *fakeGH) CurrentUser(context.Context) (string, error) { return "example-bot", nil }

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func derefBool(p *bool) string {
	if p == nil {
		return "<nil>"
	}
	return fmt.Sprint(*p)
}

type rig struct {
	engine *Engine
	vk     *fakeVK
	gh     *fakeGH
	store  *store.Store
	cfg    *config.Config
}

func testConfig() *config.Config {
	return &config.Config{
		QueueMax: 100,
		GitHub:   config.GitHub{BotLogin: "example-bot"},
		Vikunja:  config.Vikunja{BotUsername: "gh-bridge"},
		Mappings: []config.Mapping{{
			Repo:      "example-org/example-repo",
			ProjectID: 12,
			Buckets: map[string]config.Bucket{
				"todo": {ID: 101},
				"done": {ID: 104},
			},
			DefaultBucket: "todo",
			Labels:        map[string]int64{"bug": 5, "enhancement": 6},
		}},
		Users: []config.User{
			{GitHub: "octocat", Vikunja: "octo"},
			{GitHub: "example-dev", Vikunja: "exdev"},
		},
	}
}

func newRig(t *testing.T, tweak ...func(*config.Config)) *rig {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ghvk.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := testConfig()
	for _, f := range tweak {
		f(cfg)
	}
	r := &rig{vk: newFakeVK(), gh: newFakeGH(), store: st, cfg: cfg}
	r.engine = NewEngine(Options{
		Config: cfg, Store: st, Vikunja: r.vk, GitHub: r.gh,
		Log:    slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Status: NewStatus(time.Time{}, nil),
	})
	return r
}

func issueEvent(action string, mutate ...func(*gh.Event)) *gh.Event {
	ev := &gh.Event{
		Delivery: "d", Type: "issues", Action: action,
		Repo: "example-org/example-repo", Sender: "example-dev",
		Issue: gh.Issue{
			Number: 42, Title: "Crash when parsing empty config",
			Body:    "Starting the daemon with an empty config.yaml panics.",
			State:   "open",
			HTMLURL: "https://github.com/example-org/example-repo/issues/42",
		},
	}
	// GitHub reports the resulting state on the payload, so a closed event
	// carries state closed. Getting this wrong in a fixture hides the content
	// hash guard.
	if action == "closed" {
		ev.Issue.State = "closed"
	}
	for _, m := range mutate {
		m(ev)
	}
	return ev
}

func configBucket(id int64, label string) config.Bucket {
	return config.Bucket{ID: id, Label: label}
}
