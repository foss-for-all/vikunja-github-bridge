package vk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// SPEC 12 fixes the client timeout and the retry ladder.
const httpTimeout = 30 * time.Second

var backoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

// ErrUserNotFound means the project genuinely has no such member, as opposed to
// the lookup having failed. Callers must not treat the two the same: one is a
// configuration fact, the other is transient.
var ErrUserNotFound = errors.New("no such project user")

// APIError carries a response the API refused. Body is kept for the dead
// letter record; it never contains the token, which only ever travels in a
// request header.
type APIError struct {
	Method string
	Path   string
	Status int
	Body   string

	retryAfterHdr string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("vikunja %s %s: %d %s", e.Method, e.Path, e.Status, e.Body)
}

// Retryable reports whether repeating the request could succeed (SPEC 12).
// A 4xx is a bug in what the bridge sent, so repeating it just burns quota.
func (e *APIError) Retryable() bool {
	return e.Status >= 500 || e.Status == http.StatusTooManyRequests
}

type Client struct {
	base  string
	token string
	hc    *http.Client
	log   *slog.Logger
}

// NewClient takes the API base including /api/v1. Inside compose that is
// http://vikunja:3456/api/v1, never the public domain (DEPLOY 1).
func NewClient(base, token string, log *slog.Logger) *Client {
	return &Client{
		base:  strings.TrimRight(base, "/"),
		token: token,
		hc:    &http.Client{Timeout: httpTimeout},
		log:   log,
	}
}

// idempotency states whether repeating a request is safe.
//
// The HTTP method cannot decide this here: Vikunja creates with PUT and updates
// with POST (SPEC 11), inverting the usual REST reading. Every call site
// therefore says so explicitly.
type idempotency bool

const (
	// Repeating changes nothing: reads, patches that set a value, and set
	// membership operations such as labels and assignees.
	idempotent idempotency = true
	// Repeating creates a second object. Vikunja offers no idempotency key,
	// so after an ambiguous failure the bridge cannot tell whether the first
	// attempt landed. These fail fast and become dead_letter entries;
	// reconciliation is what recovers them.
	nonIdempotent idempotency = false
)

// do sends one request, retrying per SPEC 12. out may be nil when the response
// body is not needed.
//
// A non-idempotent call is retried only when the request provably never
// reached the server, which keeps a Vikunja restart from failing every issue
// creation while still refusing to duplicate work.
func (c *Client) do(ctx context.Context, method, path string, in, out any, idem idempotency) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = encode(in); err != nil {
			return err
		}
	}

	var lastErr error
	for attempt := 0; ; attempt++ {
		err := c.attempt(ctx, method, path, payload, out)
		if err == nil {
			return nil
		}
		lastErr = err

		var apiErr *APIError
		ok := errors.As(err, &apiErr)
		if ok && !apiErr.Retryable() {
			return err
		}
		if idem == nonIdempotent && !neverSent(err) {
			return err
		}
		if attempt >= len(backoff) {
			return lastErr
		}
		wait := backoff[attempt]
		if ok && apiErr.Status == http.StatusTooManyRequests {
			if d := retryAfter(apiErr); d > 0 {
				wait = d
			}
		}
		c.log.Warn("vikunja request failed, retrying",
			"method", method, "path", path, "attempt", attempt+1, "wait", wait, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (c *Client) attempt(ctx context.Context, method, path string, payload []byte, out any) error {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &APIError{Method: method, Path: path, Status: resp.StatusCode,
			Body: strings.TrimSpace(string(msg)), retryAfterHdr: resp.Header.Get("Retry-After")}
	}
	if out == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// CreateTask posts a new task. Vikunja creates with PUT (SPEC 11).
func (c *Client) CreateTask(ctx context.Context, projectID int64, t Task) (*Task, error) {
	var out Task
	err := c.do(ctx, http.MethodPut, fmt.Sprintf("/projects/%d/tasks", projectID), t, &out, nonIdempotent)
	return &out, err
}

// UpdateTask applies a partial change. Vikunja updates with POST (SPEC 11).
func (c *Client) UpdateTask(ctx context.Context, taskID int64, patch TaskPatch) (*Task, error) {
	var out Task
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/tasks/%d", taskID), patch, &out, idempotent)
	return &out, err
}

func (c *Client) GetTask(ctx context.Context, taskID int64) (*Task, error) {
	var out Task
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/tasks/%d", taskID), nil, &out, idempotent)
	return &out, err
}

// AddComment appends a comment. The body field is "comment", not "text"
// (docs/api-notes.md 1.2).
func (c *Client) AddComment(ctx context.Context, taskID int64, comment string) error {
	body := struct {
		Comment string `json:"comment"`
	}{comment}
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/tasks/%d/comments", taskID), body, nil, nonIdempotent)
}

func (c *Client) AddLabel(ctx context.Context, taskID, labelID int64) error {
	body := struct {
		LabelID int64 `json:"label_id"`
	}{labelID}
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/tasks/%d/labels", taskID), body, nil, idempotent)
}

func (c *Client) RemoveLabel(ctx context.Context, taskID, labelID int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/tasks/%d/labels/%d", taskID, labelID), nil, nil, idempotent)
}

func (c *Client) Assign(ctx context.Context, taskID, userID int64) error {
	body := struct {
		UserID int64 `json:"user_id"`
	}{userID}
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/tasks/%d/assignees", taskID), body, nil, idempotent)
}

func (c *Client) Unassign(ctx context.Context, taskID, userID int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/tasks/%d/assignees/%d", taskID, userID), nil, nil, idempotent)
}

func (c *Client) Views(ctx context.Context, projectID int64) ([]View, error) {
	var out []View
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/projects/%d/views", projectID), nil, &out, idempotent)
	return out, err
}

func (c *Client) Buckets(ctx context.Context, projectID, viewID int64) ([]Bucket, error) {
	var out []Bucket
	err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/projects/%d/views/%d/buckets", projectID, viewID), nil, &out, idempotent)
	return out, err
}

// MoveToBucket places a task in a bucket of a kanban view.
func (c *Client) MoveToBucket(ctx context.Context, projectID, viewID, bucketID, taskID int64) error {
	body := struct {
		TaskID        int64 `json:"task_id"`
		BucketID      int64 `json:"bucket_id"`
		ProjectViewID int64 `json:"project_view_id"`
	}{taskID, bucketID, viewID}
	return c.do(ctx, http.MethodPost,
		fmt.Sprintf("/projects/%d/views/%d/buckets/%d/tasks", projectID, viewID, bucketID), body, nil, idempotent)
}

// ProjectUser resolves a username to the id the assignee endpoints need.
// Scoped to the project because a user without access cannot be assigned
// anyway. The API parameter is a search, so the exact username is matched here.
func (c *Client) ProjectUser(ctx context.Context, projectID int64, username string) (*User, error) {
	var out []User
	path := fmt.Sprintf("/projects/%d/projectusers?s=%s", projectID, url.QueryEscape(username))
	if err := c.do(ctx, http.MethodGet, path, nil, &out, idempotent); err != nil {
		return nil, err
	}
	for _, u := range out {
		if strings.EqualFold(u.Username, username) {
			return &u, nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrUserNotFound, username)
}

// KanbanView returns the project's kanban view. Creating a project always
// creates exactly one (docs/api-notes.md 4.1).
func (c *Client) KanbanView(ctx context.Context, projectID int64) (*View, error) {
	views, err := c.Views(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, v := range views {
		if v.Kind == ViewKindKanban {
			return &v, nil
		}
	}
	return nil, fmt.Errorf("project %d has no kanban view", projectID)
}

// neverSent reports whether the request failed before any byte reached the
// server. A dial failure, including DNS resolution, is the only case the
// standard library lets us establish with certainty; once the request is on
// the wire, a timeout or a 5xx is ambiguous.
func neverSent(err error) bool {
	var oe *net.OpError
	return errors.As(err, &oe) && oe.Op == "dial"
}

// encode marshals without HTML escaping. Descriptions and comments are HTML,
// and escaping every angle bracket bloats request bodies and the payloads kept
// in dead_letter for no gain.
func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// maxRetryAfter bounds how long a Retry-After may hold the worker. Every
// mutation runs on one goroutine, so an unbounded header value parks the whole
// bridge, and a value that large means the header is wrong rather than the
// quota genuinely needing hours.
const maxRetryAfter = time.Hour

func retryAfter(e *APIError) time.Duration {
	if e.retryAfterHdr == "" {
		return 0
	}
	secs, err := strconv.Atoi(e.retryAfterHdr)
	if err != nil || secs <= 0 {
		return 0
	}
	return min(time.Duration(secs)*time.Second, maxRetryAfter)
}

// CurrentUser identifies the account the token belongs to.
func (c *Client) CurrentUser(ctx context.Context) (*User, error) {
	var out User
	err := c.do(ctx, http.MethodGet, "/user", nil, &out, idempotent)
	return &out, err
}

// tasksPerPage is the page size for listing. Vikunja caps this server side.
const tasksPerPage = 100

// ViewTasks lists tasks of a kanban view, optionally filtered.
//
// There is no project level task listing; the only route is under a view
// (docs/api-notes.md 1.1), which is why reconciliation needs the view id too.
func (c *Client) ViewTasks(ctx context.Context, projectID, viewID int64, filter string, page int) ([]Task, error) {
	q := url.Values{}
	q.Set("page", strconv.Itoa(page))
	q.Set("per_page", strconv.Itoa(tasksPerPage))
	if filter != "" {
		q.Set("filter", filter)
	}
	var out []Task
	err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/projects/%d/views/%d/tasks?%s", projectID, viewID, q.Encode()),
		nil, &out, idempotent)
	return out, err
}

// UpdatedSinceFilter builds the filter expression for tasks changed after t.
//
// The syntax follows the Vikunja filter documentation.
func UpdatedSinceFilter(t time.Time) string {
	return "updated > '" + t.UTC().Format(time.RFC3339) + "'"
}
