package httpapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/vk"
)

const (
	ghSecret = "gh-webhook-secret"
	vkSecret = "vk-webhook-secret"
)

type spySink struct {
	github  []*gh.Event
	vikunja []*vk.Event
}

func (s *spySink) GitHub(e *gh.Event)  { s.github = append(s.github, e) }
func (s *spySink) Vikunja(e *vk.Event) { s.vikunja = append(s.vikunja, e) }

type memDeliveries struct {
	seen map[string]bool
	err  error
}

func (m *memDeliveries) SeenDelivery(id string) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	if m.seen == nil {
		m.seen = map[string]bool{}
	}
	if m.seen[id] {
		return true, nil
	}
	m.seen[id] = true
	return false, nil
}

type harness struct {
	srv        *Server
	sink       *spySink
	deliveries *memDeliveries
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{sink: &spySink{}, deliveries: &memDeliveries{}}
	h.srv = New(Options{
		Config: &config.Config{
			GitHub:   config.GitHub{BotLogin: "example-bot"},
			Vikunja:  config.Vikunja{BotUsername: "gh-bridge"},
			Mappings: []config.Mapping{{Repo: "example-org/example-repo", ProjectID: 12}},
		},
		Secrets:    &config.Secrets{GitHubWebhook: ghSecret, VikunjaWebhook: vkSecret},
		Deliveries: h.deliveries,
		Sink:       h.sink,
		Status:     stubStatus{},
		Log:        slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	return h
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (h *harness) post(path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, r)
	return w
}

func (h *harness) postGitHub(body []byte, event, delivery, sig string) *httptest.ResponseRecorder {
	return h.post("/gh", body, map[string]string{
		"X-GitHub-Event":      event,
		"X-GitHub-Delivery":   delivery,
		"X-Hub-Signature-256": sig,
		"Content-Type":        "application/json",
	})
}

// SPEC 14 test 2.
func TestGitHubHMAC(t *testing.T) {
	body := fixture(t, "gh-issues-opened.json")
	good := "sha256=" + sign(ghSecret, body)

	t.Run("valid signature is accepted", func(t *testing.T) {
		h := newHarness(t)
		if got := h.postGitHub(body, "issues", "d-1", good).Code; got != http.StatusOK {
			t.Fatalf("status = %d, want 200", got)
		}
		if len(h.sink.github) != 1 {
			t.Fatalf("sink got %d events, want 1", len(h.sink.github))
		}
	})

	// One flipped byte must invalidate the signature: this is what catches a
	// body rewritten in transit, and what breaks if the handler ever verifies
	// re-encoded JSON instead of the raw bytes.
	t.Run("tampered body is rejected", func(t *testing.T) {
		h := newHarness(t)
		tampered := bytes.Replace(body, []byte("Crash when"), []byte("crash when"), 1)
		if bytes.Equal(tampered, body) {
			t.Fatal("fixture did not change, test is vacuous")
		}
		if got := h.postGitHub(tampered, "issues", "d-2", good).Code; got != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", got)
		}
		if len(h.sink.github) != 0 {
			t.Fatal("tampered body reached the sink")
		}
	})

	t.Run("wrong secret is rejected", func(t *testing.T) {
		h := newHarness(t)
		bad := "sha256=" + sign("not-the-secret", body)
		if got := h.postGitHub(body, "issues", "d-3", bad).Code; got != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", got)
		}
		if len(h.sink.github) != 0 {
			t.Fatal("wrongly signed body reached the sink")
		}
	})

	t.Run("missing and malformed headers are rejected", func(t *testing.T) {
		for _, sig := range []string{"", sign(ghSecret, body), "sha256=zzzz", "sha256="} {
			h := newHarness(t)
			if got := h.postGitHub(body, "issues", "d-4", sig).Code; got != http.StatusUnauthorized {
				t.Errorf("signature %q: status = %d, want 401", sig, got)
			}
		}
	})
}

// SPEC 14 test 3.
func TestPullRequestCommentDropped(t *testing.T) {
	h := newHarness(t)
	body := fixture(t, "gh-issue-comment-pull-request.json")
	w := h.postGitHub(body, "issue_comment", "d-pr", "sha256="+sign(ghSecret, body))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if len(h.sink.github) != 0 {
		t.Fatalf("pull request comment reached the sink: %+v", h.sink.github[0])
	}

	// The same payload without the pull_request key must go through, so the
	// drop is attributable to that field and not to something else.
	plain := fixture(t, "gh-issue-comment-created.json")
	h2 := newHarness(t)
	h2.postGitHub(plain, "issue_comment", "d-plain", "sha256="+sign(ghSecret, plain))
	if len(h2.sink.github) != 1 {
		t.Fatalf("issue comment sink got %d events, want 1", len(h2.sink.github))
	}
	if h2.sink.github[0].Comment == nil || h2.sink.github[0].Comment.ID != 900001 {
		t.Errorf("comment not parsed: %+v", h2.sink.github[0].Comment)
	}
}

// SPEC 14 test 4.
func TestDuplicateDeliveryProcessedOnce(t *testing.T) {
	h := newHarness(t)
	body := fixture(t, "gh-issues-opened.json")
	sig := "sha256=" + sign(ghSecret, body)

	for i := range 3 {
		if got := h.postGitHub(body, "issues", "same-delivery", sig).Code; got != http.StatusOK {
			t.Fatalf("delivery %d: status = %d, want 200", i, got)
		}
	}
	if len(h.sink.github) != 1 {
		t.Fatalf("sink got %d events, want 1", len(h.sink.github))
	}

	// A different id is a different delivery.
	h.postGitHub(body, "issues", "other-delivery", sig)
	if len(h.sink.github) != 2 {
		t.Fatalf("sink got %d events, want 2", len(h.sink.github))
	}
}

// A dedup failure must not become a 500: GitHub would retry the same broken
// write forever. Reconcile recovers the skipped event instead (SPEC 12).
func TestDeliveryStoreErrorSkipsWithout500(t *testing.T) {
	h := newHarness(t)
	h.deliveries.err = errors.New("database is locked")
	body := fixture(t, "gh-issues-opened.json")

	w := h.postGitHub(body, "issues", "d-err", "sha256="+sign(ghSecret, body))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if len(h.sink.github) != 0 {
		t.Fatal("event was processed despite an unusable dedup table")
	}
}

// Loop guard 1 of 3 (SPEC 9).
func TestBotActorDropped(t *testing.T) {
	h := newHarness(t)
	body := bytes.ReplaceAll(fixture(t, "gh-issues-opened.json"),
		[]byte(`"sender": { "login": "example-dev"`), []byte(`"sender": { "login": "example-bot"`))
	h.postGitHub(body, "issues", "d-bot", "sha256="+sign(ghSecret, body))
	if len(h.sink.github) != 0 {
		t.Fatal("event from the bridge account was not dropped")
	}
}

func TestUnmappedRepoDropped(t *testing.T) {
	h := newHarness(t)
	body := bytes.ReplaceAll(fixture(t, "gh-issues-opened.json"),
		[]byte("example-org/example-repo"), []byte("someone-else/other-repo"))
	h.postGitHub(body, "issues", "d-unmapped", "sha256="+sign(ghSecret, body))
	if len(h.sink.github) != 0 {
		t.Fatal("event for an unconfigured repo was not dropped")
	}
}

func TestUnsupportedEventDropped(t *testing.T) {
	h := newHarness(t)
	body := fixture(t, "gh-issues-opened.json")
	w := h.postGitHub(body, "push", "d-push", "sha256="+sign(ghSecret, body))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if len(h.sink.github) != 0 {
		t.Fatal("push event was not dropped")
	}
}

func TestVikunjaWebhook(t *testing.T) {
	body := fixture(t, "vk-task-updated.json")

	// Both bare hex and sha256=-prefixed signatures are accepted.
	for _, sig := range []string{sign(vkSecret, body), "sha256=" + sign(vkSecret, body)} {
		h := newHarness(t)
		w := h.post("/vk", body, map[string]string{"X-Vikunja-Signature": sig})
		if w.Code != http.StatusOK {
			t.Fatalf("signature %q: status = %d, want 200", sig, w.Code)
		}
		if len(h.sink.vikunja) != 1 {
			t.Fatalf("signature %q: sink got %d events, want 1", sig, len(h.sink.vikunja))
		}
		ev := h.sink.vikunja[0]
		if ev.Task.ID != 42 || ev.Task.BucketID != 102 || ev.Doer != "octo" {
			t.Errorf("parsed event is wrong: %+v", ev)
		}
	}

	t.Run("wrong secret is rejected", func(t *testing.T) {
		h := newHarness(t)
		w := h.post("/vk", body, map[string]string{"X-Vikunja-Signature": sign("nope", body)})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})

	t.Run("bridge account is dropped", func(t *testing.T) {
		h := newHarness(t)
		b := bytes.ReplaceAll(body, []byte(`"username": "octo"`), []byte(`"username": "gh-bridge"`))
		h.post("/vk", b, map[string]string{"X-Vikunja-Signature": sign(vkSecret, b)})
		if len(h.sink.vikunja) != 0 {
			t.Fatal("event from the bridge account was not dropped")
		}
	})

	// Failing open here would let the bridge's own writes back in and loop.
	t.Run("missing doer is dropped", func(t *testing.T) {
		h := newHarness(t)
		b := bytes.ReplaceAll(body, []byte(`"username": "octo"`), []byte(`"username": ""`))
		h.post("/vk", b, map[string]string{"X-Vikunja-Signature": sign(vkSecret, b)})
		if len(h.sink.vikunja) != 0 {
			t.Fatal("event without a doer was not dropped")
		}
	})
}

func TestMethodNotAllowed(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{"/gh", "/vk"} {
		w := httptest.NewRecorder()
		h.srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: status = %d, want 405", path, w.Code)
		}
	}
}

// SPEC 7 maps a fixed set of actions; the rest must not reach the queue.
func TestUnhandledActionDropped(t *testing.T) {
	for _, action := range []string{"pinned", "locked", "milestoned", "transferred"} {
		h := newHarness(t)
		body := bytes.ReplaceAll(fixture(t, "gh-issues-opened.json"),
			[]byte(`"action": "opened"`), []byte(`"action": "`+action+`"`))
		h.postGitHub(body, "issues", "d-"+action, "sha256="+sign(ghSecret, body))
		if len(h.sink.github) != 0 {
			t.Errorf("action %q was not dropped", action)
		}
	}

	// Every mapped action still goes through.
	for _, action := range []string{"opened", "edited", "closed", "reopened",
		"labeled", "unlabeled", "assigned", "unassigned", "deleted"} {
		h := newHarness(t)
		body := bytes.ReplaceAll(fixture(t, "gh-issues-opened.json"),
			[]byte(`"action": "opened"`), []byte(`"action": "`+action+`"`))
		h.postGitHub(body, "issues", "d-"+action, "sha256="+sign(ghSecret, body))
		if len(h.sink.github) != 1 {
			t.Errorf("action %q was dropped", action)
		}
	}

	// issue_comment maps only created.
	for action, want := range map[string]int{"created": 1, "edited": 0, "deleted": 0} {
		h := newHarness(t)
		body := bytes.ReplaceAll(fixture(t, "gh-issue-comment-created.json"),
			[]byte(`"action": "created"`), []byte(`"action": "`+action+`"`))
		h.postGitHub(body, "issue_comment", "dc-"+action, "sha256="+sign(ghSecret, body))
		if len(h.sink.github) != want {
			t.Errorf("issue_comment %q: got %d events, want %d", action, len(h.sink.github), want)
		}
	}
}

// The two systems disagree about how an account name is spelled; the loop
// guard must not.
func TestActorGuardIsCaseInsensitive(t *testing.T) {
	h := newHarness(t)
	body := bytes.ReplaceAll(fixture(t, "gh-issues-opened.json"),
		[]byte(`"sender": { "login": "example-dev"`), []byte(`"sender": { "login": "Example-Bot"`))
	h.postGitHub(body, "issues", "d-case", "sha256="+sign(ghSecret, body))
	if len(h.sink.github) != 0 {
		t.Error("an event from the bridge account was accepted because of its case")
	}

	vkBody := bytes.ReplaceAll(fixture(t, "vk-task-updated.json"),
		[]byte(`"username": "octo"`), []byte(`"username": "GH-Bridge"`))
	h2 := newHarness(t)
	h2.post("/vk", vkBody, map[string]string{"X-Vikunja-Signature": sign(vkSecret, vkBody)})
	if len(h2.sink.vikunja) != 0 {
		t.Error("a vikunja event from the bridge account was accepted because of its case")
	}
}
