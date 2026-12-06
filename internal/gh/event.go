// Package gh parses GitHub webhook payloads and talks to the GitHub REST API.
package gh

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Events the bridge never acts on. Callers drop these without logging an error.
var (
	ErrUnsupportedEvent = errors.New("unsupported event type")
	ErrPullRequest      = errors.New("comment belongs to a pull request")
	ErrMalformed        = errors.New("payload is missing required fields")
)

// handled lists the actions SPEC 7 maps to a Vikunja operation. Everything
// else is dropped at the receiver so it never occupies a queue slot and never
// appears in the log as accepted.
var handled = map[string]map[string]bool{
	"issues": {
		"opened": true, "edited": true, "closed": true, "reopened": true,
		"labeled": true, "unlabeled": true,
		"assigned": true, "unassigned": true,
		"deleted": true,
	},
	"issue_comment": {"created": true},
}

// Handled reports whether the bridge acts on this event and action.
func (e *Event) Handled() bool { return handled[e.Type][e.Action] }

type Event struct {
	Delivery string
	Type     string // issues or issue_comment
	Action   string
	Repo     string // owner/name
	Sender   string
	Issue    Issue
	Comment  *Comment // set only for issue_comment
}

type Issue struct {
	Number    int64
	Title     string
	Body      string
	State     string // open or closed
	HTMLURL   string
	Labels    []string
	Assignees []string
}

type Comment struct {
	ID     int64
	Body   string
	Author string
}

type payload struct {
	Action     string `json:"action"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Issue *struct {
		Number  int64  `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
		// Present only when the issue is really a pull request. Its contents
		// do not matter, only whether the key exists (SPEC 7).
		PullRequest json.RawMessage `json:"pull_request"`
	} `json:"issue"`
	Comment *struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	} `json:"comment"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
}

// Parse decodes a webhook body. eventType is the X-GitHub-Event header.
func Parse(eventType, delivery string, body []byte) (*Event, error) {
	if eventType != "issues" && eventType != "issue_comment" {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedEvent, eventType)
	}

	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	if p.Issue == nil {
		return nil, fmt.Errorf("%w: no issue", ErrMalformed)
	}
	// issue_comment fires for pull request comments too; issues does not
	// fire for pull requests at all (SPEC 7).
	if len(p.Issue.PullRequest) > 0 && string(p.Issue.PullRequest) != "null" {
		return nil, ErrPullRequest
	}
	if p.Repository.FullName == "" {
		return nil, fmt.Errorf("%w: no repository", ErrMalformed)
	}

	ev := &Event{
		Delivery: delivery,
		Type:     eventType,
		Action:   p.Action,
		Repo:     p.Repository.FullName,
		Sender:   p.Sender.Login,
		Issue: Issue{
			Number:  p.Issue.Number,
			Title:   p.Issue.Title,
			Body:    p.Issue.Body,
			State:   p.Issue.State,
			HTMLURL: p.Issue.HTMLURL,
		},
	}
	for _, l := range p.Issue.Labels {
		ev.Issue.Labels = append(ev.Issue.Labels, l.Name)
	}
	for _, a := range p.Issue.Assignees {
		ev.Issue.Assignees = append(ev.Issue.Assignees, a.Login)
	}
	if eventType == "issue_comment" {
		if p.Comment == nil {
			return nil, fmt.Errorf("%w: no comment", ErrMalformed)
		}
		ev.Comment = &Comment{ID: p.Comment.ID, Body: p.Comment.Body, Author: p.Comment.User.Login}
	}
	return ev, nil
}
