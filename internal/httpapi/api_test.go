package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
)

type stubStatus struct {
	depth int
	last  time.Time
}

func (s stubStatus) QueueDepth() int          { return s.depth }
func (s stubStatus) LastReconcile() time.Time { return s.last }

func testServer(st Status) *Server {
	return New(Options{
		Config:  &config.Config{},
		Secrets: &config.Secrets{},
		Status:  st,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func TestHealthz(t *testing.T) {
	last := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(testServer(stubStatus{depth: 3, last: last}))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %s", resp.Status)
	}

	var h health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		t.Fatal(err)
	}
	if !h.OK || h.Queue != 3 || h.LastReconcile != "2026-08-20T10:00:00Z" {
		t.Errorf("got %+v", h)
	}
}

// Before the first reconcile the field must be empty rather than a zero date.
func TestHealthzNeverReconciled(t *testing.T) {
	srv := httptest.NewServer(testServer(stubStatus{}))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var h health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		t.Fatal(err)
	}
	if h.LastReconcile != "" {
		t.Errorf("last_reconcile = %q, want empty", h.LastReconcile)
	}
}

func TestCheck(t *testing.T) {
	srv := httptest.NewServer(testServer(stubStatus{}))
	defer srv.Close()

	if err := Check(srv.Listener.Addr().String()); err != nil {
		t.Errorf("Check on a healthy server: %v", err)
	}
	srv.Close()
	if err := Check(srv.Listener.Addr().String()); err == nil {
		t.Error("Check on a stopped server: want error")
	}
}

func TestDialAddr(t *testing.T) {
	for in, want := range map[string]string{
		"0.0.0.0:8088":   "127.0.0.1:8088",
		":8088":          "127.0.0.1:8088",
		"[::]:8088":      "127.0.0.1:8088",
		"127.0.0.1:8088": "127.0.0.1:8088",
	} {
		if got := dialAddr(in); got != want {
			t.Errorf("dialAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
