package httpapi

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/metrics"
	"github.com/OctopusET/ghvk/internal/vk"
)

// maxBody caps what the bridge will read from a webhook (SPEC 6).
const maxBody = 1 << 20

// Drop reasons. These are the label values of ghvk_events_dropped_total
// (SPEC 13); the finer cause goes in the log line as detail.
const (
	reasonActor    = "actor"
	reasonUnmapped = "unmapped"
	reasonFiltered = "filtered"
)

func (s *Server) github(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	if !signatureValid(body, r.Header.Get("X-Hub-Signature-256"), s.secrets.GitHubWebhook, true) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.metrics.Received(metrics.SourceGitHub)

	// Dedup only after the signature checks out. Doing it first would let
	// anyone fill seen_delivery with ids the bridge then refuses to process.
	delivery := r.Header.Get("X-GitHub-Delivery")
	if delivery == "" {
		// Without it redeliveries cannot be told apart, so every retry is
		// processed again. A proxy stripping the header must be visible.
		s.log.Warn("github webhook has no delivery id, duplicate protection is off")
	}
	if delivery != "" {
		seen, err := s.deliveries.SeenDelivery(delivery)
		switch {
		case err != nil:
			// Reconcile recovers a skipped event; a 500 makes GitHub retry
			// the same broken write forever (SPEC 12).
			s.log.Error("delivery dedup failed", "source", "github", "delivery", delivery, "err", err)
			s.ok(w)
			return
		case seen:
			s.drop("github", reasonFiltered, "duplicate delivery", "delivery", delivery)
			s.ok(w)
			return
		}
	}

	ev, err := gh.Parse(r.Header.Get("X-GitHub-Event"), delivery, body)
	if err != nil {
		switch {
		case errors.Is(err, gh.ErrUnsupportedEvent):
			s.drop("github", reasonFiltered, "event type not handled", "err", err)
		case errors.Is(err, gh.ErrPullRequest):
			s.drop("github", reasonFiltered, "pull request comment", "delivery", delivery)
		default:
			s.log.Warn("github payload rejected", "delivery", delivery, "err", err)
		}
		s.ok(w)
		return
	}

	// Loop guard 1 of 3 (SPEC 9). Case insensitive: GitHub and Vikunja each
	// have their own opinion about how an account name is spelled, and the
	// startup check that tells an operator this is right compares the same way.
	if ev.Sender != "" && strings.EqualFold(ev.Sender, s.cfg.GitHub.BotLogin) {
		s.drop("github", reasonActor, "sender is the bridge account",
			"repo", ev.Repo, "issue", ev.Issue.Number, "sender", ev.Sender)
		s.ok(w)
		return
	}
	if !s.repos[ev.Repo] {
		s.drop("github", reasonUnmapped, "repo has no mapping", "repo", ev.Repo)
		s.ok(w)
		return
	}
	if !ev.Handled() {
		s.drop("github", reasonFiltered, "action not mapped",
			"repo", ev.Repo, "issue", ev.Issue.Number, "action", ev.Action)
		s.ok(w)
		return
	}

	s.log.Debug("event accepted", "source", "github", "repo", ev.Repo,
		"issue", ev.Issue.Number, "action", ev.Action, "delivery", delivery)
	s.sink.GitHub(ev)
	s.ok(w)
}

func (s *Server) vikunja(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	if !signatureValid(body, r.Header.Get("X-Vikunja-Signature"), s.secrets.VikunjaWebhook, false) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.metrics.Received(metrics.SourceVikunja)

	ev, err := vk.Parse(body)
	if err != nil {
		if errors.Is(err, vk.ErrUnsupportedEvent) {
			s.drop("vikunja", reasonFiltered, "event name not handled", "err", err)
		} else {
			s.log.Warn("vikunja payload rejected", "err", err)
		}
		s.ok(w)
		return
	}

	// Loop guard 1 of 3 (SPEC 9). An absent doer is treated as the bot: the
	// bridge's own writes must never come back in. WARN rather than DEBUG
	// because if the payload has no doer at all this drops everything, and
	// that must be visible.
	if ev.Doer == "" {
		s.log.Warn("vikunja event has no doer, dropping", "task_id", ev.Task.ID, "event", ev.Name)
		s.ok(w)
		return
	}
	if strings.EqualFold(ev.Doer, s.cfg.Vikunja.BotUsername) {
		s.drop("vikunja", reasonActor, "doer is the bridge account",
			"task_id", ev.Task.ID, "doer", ev.Doer)
		s.ok(w)
		return
	}

	s.log.Debug("event accepted", "source", "vikunja", "task_id", ev.Task.ID,
		"action", ev.Name, "done", ev.Task.Done, "bucket_id", ev.Task.BucketID)
	s.sink.Vikunja(ev)
	s.ok(w)
}

// readBody reads at most maxBody bytes. A truncated body fails the signature
// check, which is the outcome we want for an oversized request.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.log.Warn("reading webhook body failed", "err", err)
		w.WriteHeader(http.StatusBadRequest)
		return nil, false
	}
	return body, true
}

// ok answers 200 so the sender does not retry. Everything past signature
// verification is accepted for delivery even when the bridge discards it.
func (s *Server) ok(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }

func (s *Server) drop(source, reason, detail string, attrs ...any) {
	s.metrics.Dropped(reason)
	s.log.Debug("event dropped",
		append([]any{"source", source, "reason", reason, "detail", detail}, attrs...)...)
}
