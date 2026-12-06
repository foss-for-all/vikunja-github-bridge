package sync

import "testing"

func TestHashIgnoresMarkersAndLineEndings(t *testing.T) {
	base := Content{Title: "Crash", Body: "line one\nline two", State: "open"}

	same := []Content{
		{Title: "Crash", Body: "line one\r\nline two", State: "open"},
		{Title: " Crash ", Body: "line one\nline two\n\n", State: "open"},
		{Title: "Crash", Body: SetGitHubMarker("line one\nline two", 42), State: "open"},
		{Title: "Crash", Body: SetVikunjaMarker("line one\nline two", "https://x/1", 42), State: "open"},
	}
	for i, c := range same {
		if c.Hash() != base.Hash() {
			t.Errorf("case %d hashed differently from the base content", i)
		}
	}
}

// Marker removal is what keeps the bridge from chasing its own tail: writing a
// marker must not make the next event look like a change.
func TestMarkerDoesNotChangeHash(t *testing.T) {
	body := "some issue text"
	before := Content{Title: "t", Body: body, State: "open"}.Hash()
	after := Content{Title: "t", Body: SetGitHubMarker(body, 7), State: "open"}.Hash()
	if before != after {
		t.Fatal("adding a marker changed the content hash")
	}
}

func TestHashIgnoresLabelOrder(t *testing.T) {
	a := Content{State: "open", Labels: []string{"bug", "enhancement"}}
	b := Content{State: "open", Labels: []string{"enhancement", "bug"}}
	if a.Hash() != b.Hash() {
		t.Fatal("label order changed the hash")
	}
}

func TestHashDoesNotMutateInput(t *testing.T) {
	labels := []string{"z", "a"}
	c := Content{Labels: labels}
	c.Hash()
	if labels[0] != "z" {
		t.Fatalf("hashing sorted the caller's slice: %v", labels)
	}
}

// Assignees are part of the hash; SPEC 9 omits them, and without them an
// assignment-only change would be indistinguishable from no change.
func TestHashCoversAssignees(t *testing.T) {
	a := Content{Title: "t", State: "open"}
	b := Content{Title: "t", State: "open", Assignees: []string{"octocat"}}
	if a.Hash() == b.Hash() {
		t.Fatal("an assignment did not change the hash")
	}
}

func TestHashSeparatesFields(t *testing.T) {
	// Without a separator these two would hash identically.
	a := Content{Title: "ab", Body: ""}
	b := Content{Title: "a", Body: "b"}
	if a.Hash() == b.Hash() {
		t.Fatal("content shifted between fields collides")
	}
}

func TestHashDistinguishesState(t *testing.T) {
	open := Content{Title: "t", State: "open"}
	closed := Content{Title: "t", State: "closed"}
	if open.Hash() == closed.Hash() {
		t.Fatal("state does not affect the hash")
	}
}

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"  padded  ":                   "padded",
		"a\r\nb":                       "a\nb",
		"body\n\n<!-- ghvk:task=1 -->": "body",
		`x<p><a href="u">GH#9</a></p>`: "x",
		"":                             "",
	}
	for in, want := range cases {
		if got := normalize(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
}
