package sync

import (
	"context"
	"strings"
)

// Preflight checks that the tokens belong to the accounts named as bot
// identities.
//
// This is the loop guard nobody notices is broken until it is too late. If the
// GitHub token is not bot_login, the bridge's own issue edits come back as
// events from a stranger and are processed; if it is a human's account, that
// human's real edits are dropped instead. Neither shows up as an error.
//
// A failure here is never fatal: the process must keep running, and
// an API being briefly unreachable at startup is not a configuration problem.
func (e *Engine) Preflight(ctx context.Context) {
	if id, err := e.vk.CurrentUser(ctx); err != nil {
		e.log.Warn("could not verify the vikunja token identity", "err", err)
	} else if !strings.EqualFold(id.Username, e.cfg.Vikunja.BotUsername) {
		e.log.Warn("vikunja token belongs to a different account than bot_username; "+
			"loop protection and human edits will both misbehave",
			"token_user", id.Username, "bot_username", e.cfg.Vikunja.BotUsername)
	}

	if login, err := e.gh.CurrentUser(ctx); err != nil {
		e.log.Warn("could not verify the github token identity", "err", err)
	} else if !strings.EqualFold(login, e.cfg.GitHub.BotLogin) {
		e.log.Warn("github token belongs to a different account than bot_login; "+
			"loop protection and human edits will both misbehave",
			"token_user", login, "bot_login", e.cfg.GitHub.BotLogin)
	}

	// SPEC 5 asks for the kanban view to be resolved and logged at startup
	// rather than on first use. Reconciliation needs it too, not only the
	// outbound path (docs/api-notes.md 1.1).
	for i := range e.cfg.Mappings {
		m := &e.cfg.Mappings[i]
		if _, err := e.kanbanView(ctx, m); err != nil {
			e.log.Error("resolving the kanban view failed",
				"repo", m.Repo, "project_id", m.ProjectID, "err", err)
		}
	}
}
