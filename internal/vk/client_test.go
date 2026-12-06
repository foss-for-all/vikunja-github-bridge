package vk

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type capture struct {
	method string
	path   string
	auth   string
	body   string
}

// newTestClient serves one canned response and records the request.
func newTestClient(t *testing.T, status int, response string, got *capture) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = capture{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), strings.TrimSpace(string(b))}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, response)
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "test-token", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestCreateTaskUsesPut(t *testing.T) {
	var got capture
	c := newTestClient(t, 201, `{"id":100,"title":"x","project_id":12}`, &got)

	task, err := c.CreateTask(context.Background(), 12, Task{Title: "x", Description: "<p>d</p>"})
	if err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodPut || got.path != "/projects/12/tasks" {
		t.Errorf("%s %s, want PUT /projects/12/tasks", got.method, got.path)
	}
	if got.auth != "Bearer test-token" {
		t.Errorf("auth header = %q", got.auth)
	}
	if task.ID != 100 {
		t.Errorf("task id = %d, want 100", task.ID)
	}
}

func TestUpdateTaskUsesPost(t *testing.T) {
	var got capture
	c := newTestClient(t, 200, `{"id":100,"done":true}`, &got)

	if _, err := c.UpdateTask(context.Background(), 100, TaskPatch{Done: Ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodPost || got.path != "/tasks/100" {
		t.Errorf("%s %s, want POST /tasks/100", got.method, got.path)
	}
	if got.body != `{"done":true}` {
		t.Errorf("body = %s", got.body)
	}
}

// reopened sends done:false, which omitempty on a plain bool would swallow.
func TestUpdateTaskSendsFalse(t *testing.T) {
	var got capture
	c := newTestClient(t, 200, `{"id":100}`, &got)

	if _, err := c.UpdateTask(context.Background(), 100, TaskPatch{Done: Ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if got.body != `{"done":false}` {
		t.Fatalf("body = %s, want {\"done\":false}", got.body)
	}
}

func TestSubResourceCalls(t *testing.T) {
	cases := []struct {
		name         string
		call         func(*Client) error
		method, path string
		body         string
	}{
		{"comment", func(c *Client) error { return c.AddComment(context.Background(), 100, "<p>hi</p>") },
			http.MethodPut, "/tasks/100/comments", `{"comment":"<p>hi</p>"}`},
		{"add label", func(c *Client) error { return c.AddLabel(context.Background(), 100, 5) },
			http.MethodPut, "/tasks/100/labels", `{"label_id":5}`},
		{"remove label", func(c *Client) error { return c.RemoveLabel(context.Background(), 100, 5) },
			http.MethodDelete, "/tasks/100/labels/5", ""},
		{"assign", func(c *Client) error { return c.Assign(context.Background(), 100, 2) },
			http.MethodPut, "/tasks/100/assignees", `{"user_id":2}`},
		{"unassign", func(c *Client) error { return c.Unassign(context.Background(), 100, 2) },
			http.MethodDelete, "/tasks/100/assignees/2", ""},
		{"move to bucket", func(c *Client) error { return c.MoveToBucket(context.Background(), 12, 4, 102, 100) },
			http.MethodPost, "/projects/12/views/4/buckets/102/tasks",
			`{"task_id":100,"bucket_id":102,"project_view_id":4}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got capture
			c := newTestClient(t, 200, `{}`, &got)
			if err := tc.call(c); err != nil {
				t.Fatal(err)
			}
			if got.method != tc.method || got.path != tc.path {
				t.Errorf("%s %s, want %s %s", got.method, got.path, tc.method, tc.path)
			}
			if got.body != tc.body {
				t.Errorf("body = %s, want %s", got.body, tc.body)
			}
		})
	}
}

func TestKanbanView(t *testing.T) {
	var got capture
	c := newTestClient(t, 200, `[
		{"id":1,"view_kind":"list"},
		{"id":4,"view_kind":"kanban","default_bucket_id":1,"done_bucket_id":3}]`, &got)

	v, err := c.KanbanView(context.Background(), 12)
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != 4 || v.DoneBucketID != 3 {
		t.Errorf("view = %+v", v)
	}

	var none capture
	c2 := newTestClient(t, 200, `[{"id":1,"view_kind":"list"}]`, &none)
	if _, err := c2.KanbanView(context.Background(), 12); err == nil {
		t.Error("want an error when the project has no kanban view")
	}
}

// The API parameter is a search, so a prefix match must not be accepted.
func TestProjectUserMatchesExactly(t *testing.T) {
	var got capture
	c := newTestClient(t, 200, `[{"id":9,"username":"octopus"},{"id":2,"username":"octo"}]`, &got)

	u, err := c.ProjectUser(context.Background(), 12, "octo")
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != 2 {
		t.Errorf("user id = %d, want 2", u.ID)
	}
	if !strings.Contains(got.path, "s=octo") {
		t.Errorf("path = %s", got.path)
	}

	var miss capture
	c2 := newTestClient(t, 200, `[{"id":9,"username":"octopus"}]`, &miss)
	if _, err := c2.ProjectUser(context.Background(), 12, "octo"); err == nil {
		t.Error("a prefix match was accepted as the user")
	}
}

// SPEC 12: 4xx is not retried, 5xx is.
func TestRetryPolicy(t *testing.T) {
	old := backoff
	backoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { backoff = old })

	t.Run("4xx is not retried", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(422)
			io.WriteString(w, `{"message":"invalid"}`)
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "t", slog.New(slog.NewTextHandler(io.Discard, nil)))
		_, err := c.CreateTask(context.Background(), 12, Task{Title: "x"})

		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 422 {
			t.Fatalf("err = %v, want APIError 422", err)
		}
		if apiErr.Retryable() {
			t.Error("422 reported as retryable")
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("server called %d times, want 1", n)
		}
		if strings.Contains(err.Error(), "t") && strings.Contains(err.Error(), "Bearer") {
			t.Error("token leaked into the error")
		}
	})

	// Creation has no idempotency key, so an ambiguous 5xx must not be
	// repeated: the first attempt may have created the task already.
	t.Run("creation is not retried on 5xx", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(503)
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "t", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if _, err := c.CreateTask(context.Background(), 12, Task{Title: "x"}); err == nil {
			t.Fatal("want an error")
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("server called %d times, want 1", n)
		}
	})

	t.Run("comment creation is not retried on 5xx", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(500)
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "t", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err := c.AddComment(context.Background(), 1, "hi"); err == nil {
			t.Fatal("want an error")
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("server called %d times, want 1", n)
		}
	})

	t.Run("idempotent 5xx is retried then succeeds", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) < 3 {
				w.WriteHeader(503)
				return
			}
			io.WriteString(w, `{"id":100}`)
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "t", slog.New(slog.NewTextHandler(io.Discard, nil)))
		task, err := c.UpdateTask(context.Background(), 100, TaskPatch{Done: Ptr(true)})
		if err != nil {
			t.Fatal(err)
		}
		if task.ID != 100 || calls.Load() != 3 {
			t.Errorf("task = %+v after %d calls", task, calls.Load())
		}
	})

	t.Run("retries are bounded", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(500)
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "t", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if _, err := c.UpdateTask(context.Background(), 1, TaskPatch{Done: Ptr(true)}); err == nil {
			t.Fatal("want an error after the ladder is exhausted")
		}
		if want := int32(len(backoff) + 1); calls.Load() != want {
			t.Errorf("server called %d times, want %d", calls.Load(), want)
		}
	})
}

func TestContextCancelStopsRetry(t *testing.T) {
	old := backoff
	backoff = []time.Duration{time.Hour}
	t.Cleanup(func() { backoff = old })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()

	c := NewClient(srv.URL, "t", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := c.UpdateTask(ctx, 1, TaskPatch{Done: Ptr(true)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// The description is HTML that has to survive the round trip unescaped.
func TestCreateTaskEncodesDescription(t *testing.T) {
	var got capture
	c := newTestClient(t, 201, `{"id":1}`, &got)
	if _, err := c.CreateTask(context.Background(), 12,
		Task{Title: "t", Description: `<p>a & b</p>`}); err != nil {
		t.Fatal(err)
	}
	var sent Task
	if err := json.Unmarshal([]byte(got.body), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Description != `<p>a & b</p>` {
		t.Errorf("description = %q", sent.Description)
	}
}

// A dial failure is the one error that proves the request never reached the
// server, so even a creation may be repeated after it.
func TestNeverSent(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	_, dialErr := net.Dial("tcp", addr)
	if dialErr == nil {
		t.Skip("the port was reused, cannot produce a dial error")
	}
	if !neverSent(dialErr) {
		t.Errorf("neverSent(%v) = false, want true", dialErr)
	}

	if neverSent(&APIError{Status: 500}) {
		t.Error("a 500 was reported as never sent")
	}
	if neverSent(context.Canceled) {
		t.Error("a cancellation was reported as never sent")
	}
}

func TestCreationRetriesWhenServerUnreachable(t *testing.T) {
	old := backoff
	backoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { backoff = old })

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + l.Addr().String()
	l.Close()

	c := NewClient(url, "t", slog.New(slog.NewTextHandler(io.Discard, nil)))
	start := time.Now()
	if _, err := c.CreateTask(context.Background(), 12, Task{Title: "x"}); err == nil {
		t.Fatal("want an error")
	}
	// Three attempts means the ladder ran rather than failing on the first.
	if elapsed := time.Since(start); elapsed < 2*time.Millisecond {
		t.Errorf("gave up after %v, expected the dial failure to be retried", elapsed)
	}
}
