package gh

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

const (
	httpTimeout = 30 * time.Second
	apiVersion  = "2022-11-28"
	// Below this many calls left, say so before the limit actually bites
	// (SPEC 11).
	rateLimitWarnBelow = 100
	// A reset further away than this means the header is wrong rather than
	// the quota being genuinely exhausted; do not sleep on it.
	maxRateLimitWait = time.Hour
)

var backoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

// idempotency mirrors the Vikunja client: whether repeating a request is safe
// has to be declared, not inferred. See docs/design-notes.md 1.
type idempotency bool

const (
	idempotent    idempotency = true
	nonIdempotent idempotency = false
)

type APIError struct {
	Method string
	Path   string
	Status int
	Body   string

	retryAfter string
	rateReset  string
	rateLeft   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github %s %s: %d %s", e.Method, e.Path, e.Status, e.Body)
}

// RateLimited reports a refusal that will clear on its own once the quota
// window rolls over. GitHub answers 403 rather than 429 for the primary limit.
func (e *APIError) RateLimited() bool {
	if e.Status == http.StatusTooManyRequests {
		return true
	}
	return e.Status == http.StatusForbidden && e.rateLeft == "0"
}

func (e *APIError) Retryable() bool { return e.Status >= 500 || e.RateLimited() }

type Client struct {
	base  string
	token string
	hc    *http.Client
	log   *slog.Logger
}

func NewClient(base, token string, log *slog.Logger) *Client {
	return &Client{
		base:  strings.TrimRight(base, "/"),
		token: token,
		hc:    &http.Client{Timeout: httpTimeout},
		log:   log,
	}
}

// IssuePatch is a partial issue update. Pointers so that a deliberate zero
// value reaches the API and an untouched field does not.
type IssuePatch struct {
	Body        *string `json:"body,omitempty"`
	State       *string `json:"state,omitempty"`
	StateReason *string `json:"state_reason,omitempty"`
}

// RemoteIssue is the subset of the issue representation the bridge reads.
type RemoteIssue struct {
	Number      int64  `json:"number"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	State       string `json:"state"`
	HTMLURL     string `json:"html_url"`
	UpdatedAt   string `json:"updated_at"`
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
}

// LabelNames flattens the label objects.
func (i *RemoteIssue) LabelNames() []string {
	out := make([]string, 0, len(i.Labels))
	for _, l := range i.Labels {
		out = append(out, l.Name)
	}
	return out
}

func (i *RemoteIssue) AssigneeLogins() []string {
	out := make([]string, 0, len(i.Assignees))
	for _, a := range i.Assignees {
		out = append(out, a.Login)
	}
	return out
}

func (c *Client) GetIssue(ctx context.Context, repo string, number int64) (*RemoteIssue, error) {
	var out RemoteIssue
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/issues/%d", repo, number), nil, &out, idempotent)
	return &out, err
}

// PatchIssue updates state or body. Applying the same patch twice leaves the
// same state, so it is safe to repeat.
func (c *Client) PatchIssue(ctx context.Context, repo string, number int64, patch IssuePatch) (*RemoteIssue, error) {
	var out RemoteIssue
	err := c.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/issues/%d", repo, number), patch, &out, idempotent)
	return &out, err
}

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
		if ok && apiErr.RateLimited() {
			if d := apiErr.waitFor(time.Now()); d > 0 {
				wait = d
			}
		}
		c.log.Warn("github request failed, retrying",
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
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if left := resp.Header.Get("X-RateLimit-Remaining"); left != "" {
		if n, convErr := strconv.Atoi(left); convErr == nil && n < rateLimitWarnBelow {
			c.log.Warn("github rate limit is running low", "remaining", n,
				"reset", resp.Header.Get("X-RateLimit-Reset"))
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &APIError{
			Method: method, Path: path, Status: resp.StatusCode,
			Body:       strings.TrimSpace(string(msg)),
			retryAfter: resp.Header.Get("Retry-After"),
			rateReset:  resp.Header.Get("X-RateLimit-Reset"),
			rateLeft:   resp.Header.Get("X-RateLimit-Remaining"),
		}
	}
	if out == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// waitFor reports how long to hold before retrying a rate limited response.
// Retry-After wins when present; otherwise the reset epoch is used, clamped so
// a bogus header cannot park the worker indefinitely.
func (e *APIError) waitFor(now time.Time) time.Duration {
	if e.retryAfter != "" {
		if secs, err := strconv.Atoi(e.retryAfter); err == nil && secs > 0 {
			return capWait(time.Duration(secs) * time.Second)
		}
	}
	if e.rateReset != "" {
		if epoch, err := strconv.ParseInt(e.rateReset, 10, 64); err == nil {
			if d := time.Unix(epoch, 0).Sub(now); d > 0 {
				return capWait(d)
			}
		}
	}
	return 0
}

func capWait(d time.Duration) time.Duration {
	if d > maxRateLimitWait {
		return maxRateLimitWait
	}
	return d
}

func neverSent(err error) bool {
	var oe *net.OpError
	return errors.As(err, &oe) && oe.Op == "dial"
}

// encode marshals without HTML escaping so issue bodies keep their angle
// brackets readable in logs and dead letters.
func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// CurrentUser identifies the account the token belongs to.
func (c *Client) CurrentUser(ctx context.Context) (string, error) {
	var out struct {
		Login string `json:"login"`
	}
	err := c.do(ctx, http.MethodGet, "/user", nil, &out, idempotent)
	return out.Login, err
}

// AddLabels adds labels to an issue. GitHub treats them as a set, so repeating
// the call is safe.
func (c *Client) AddLabels(ctx context.Context, repo string, number int64, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	body := struct {
		Labels []string `json:"labels"`
	}{labels}
	return c.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/issues/%d/labels", repo, number), body, nil, idempotent)
}

// RemoveLabel detaches one label. A label that is already absent answers 404,
// which is the desired end state rather than a failure.
func (c *Client) RemoveLabel(ctx context.Context, repo string, number int64, label string) error {
	err := c.do(ctx, http.MethodDelete,
		fmt.Sprintf("/repos/%s/issues/%d/labels/%s", repo, number, url.PathEscape(label)),
		nil, nil, idempotent)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil
	}
	return err
}

const issuesPerPage = 100

// ListIssuesSince lists issues touched since t, newest activity first.
//
// Pull requests share the issues endpoint and are filtered out here; SPEC 7
// relies on that distinction everywhere else too.
//
// The second return value is how many items the API sent before that filter.
// Callers must page on that number: a repository with pull requests returns
// fewer issues than the page size on a full page, which looks exactly like the
// last page and silently truncates the walk.
func (c *Client) ListIssuesSince(ctx context.Context, repo string, since time.Time, page int) ([]RemoteIssue, int, error) {
	q := url.Values{}
	q.Set("state", "all")
	q.Set("since", since.UTC().Format(time.RFC3339))
	q.Set("per_page", strconv.Itoa(issuesPerPage))
	q.Set("page", strconv.Itoa(page))

	var raw []RemoteIssue
	if err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/issues?%s", repo, q.Encode()), nil, &raw, idempotent); err != nil {
		return nil, 0, err
	}
	sent := len(raw)
	out := raw[:0]
	for _, i := range raw {
		if i.PullRequest != nil {
			continue
		}
		out = append(out, i)
	}
	return out, sent, nil
}

// PageSize is how many items a full page holds, so callers can tell whether to
// ask for another one.
func PageSize() int { return issuesPerPage }
