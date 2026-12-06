package gh

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseIssueOpened(t *testing.T) {
	ev, err := Parse("issues", "d-1", fixture(t, "gh-issues-opened.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Action != "opened" || ev.Repo != "example-org/example-repo" || ev.Issue.Number != 42 {
		t.Fatalf("got %+v", ev)
	}
	if ev.Sender != "example-dev" || ev.Issue.State != "open" {
		t.Errorf("sender/state wrong: %+v", ev)
	}
	if got := strings.Join(ev.Issue.Labels, ","); got != "bug,needs-triage" {
		t.Errorf("labels = %q", got)
	}
	if got := strings.Join(ev.Issue.Assignees, ","); got != "octocat" {
		t.Errorf("assignees = %q", got)
	}
	if ev.Comment != nil {
		t.Error("issues event must not carry a comment")
	}
}

func TestParseIssueComment(t *testing.T) {
	ev, err := Parse("issue_comment", "d-2", fixture(t, "gh-issue-comment-created.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Comment == nil {
		t.Fatal("comment not parsed")
	}
	if ev.Comment.ID != 900001 || !strings.HasPrefix(ev.Comment.Body, "Reproduced") {
		t.Errorf("got %+v", ev.Comment)
	}
}

func TestParsePullRequestComment(t *testing.T) {
	_, err := Parse("issue_comment", "d-3", fixture(t, "gh-issue-comment-pull-request.json"))
	if !errors.Is(err, ErrPullRequest) {
		t.Fatalf("err = %v, want ErrPullRequest", err)
	}
}

// GitHub omits the key for real issues, but a null must not be mistaken for a
// pull request.
func TestParseNullPullRequestField(t *testing.T) {
	body := `{"action":"opened","issue":{"number":1,"pull_request":null},
		"repository":{"full_name":"o/r"},"sender":{"login":"someone"}}`
	if _, err := Parse("issues", "d-4", []byte(body)); err != nil {
		t.Fatalf("null pull_request was treated as a pull request: %v", err)
	}
}

func TestParseRejects(t *testing.T) {
	cases := []struct {
		name, event, body string
		want              error
	}{
		{"push", "push", `{}`, ErrUnsupportedEvent},
		{"pull_request event", "pull_request", `{}`, ErrUnsupportedEvent},
		{"no issue", "issues", `{"action":"opened","repository":{"full_name":"o/r"}}`, ErrMalformed},
		{"no repository", "issues", `{"action":"opened","issue":{"number":1}}`, ErrMalformed},
		{"comment without comment", "issue_comment",
			`{"action":"created","issue":{"number":1},"repository":{"full_name":"o/r"}}`, ErrMalformed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.event, "d", []byte(tc.body)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	if _, err := Parse("issues", "d", []byte("{not json")); err == nil {
		t.Error("malformed json accepted")
	}
}
