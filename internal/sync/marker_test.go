package sync

import "testing"

const issueURL = "https://github.com/example-org/example-repo/issues/42"

// SPEC 14 test 6.
func TestGitHubMarkerRoundTrip(t *testing.T) {
	const body = "Starting the daemon with an empty config.yaml panics.\n\nSteps:\n1. touch config.yaml"

	marked := SetGitHubMarker(body, 42)
	id, ok := GitHubMarker(marked)
	if !ok || id != 42 {
		t.Fatalf("marker = %d, %v; want 42, true", id, ok)
	}
	if got := StripGitHubMarker(marked); got != body {
		t.Fatalf("strip did not restore the body:\n got %q\nwant %q", got, body)
	}

	// Applying it repeatedly must not accumulate markers.
	repeated := marked
	for range 5 {
		repeated = SetGitHubMarker(repeated, 42)
	}
	if repeated != marked {
		t.Fatalf("marker accumulated:\n got %q\nwant %q", repeated, marked)
	}
	if got := StripGitHubMarker(repeated); got != body {
		t.Errorf("strip after repeats = %q", got)
	}
}

func TestVikunjaMarkerRoundTrip(t *testing.T) {
	const desc = "<p>Starting the daemon with an empty config.yaml panics.</p>"

	marked := SetVikunjaMarker(desc, issueURL, 42)
	n, ok := VikunjaMarker(marked)
	if !ok || n != 42 {
		t.Fatalf("marker = %d, %v; want 42, true", n, ok)
	}
	if got := StripVikunjaMarker(marked); got != desc {
		t.Fatalf("strip did not restore the description:\n got %q\nwant %q", got, desc)
	}

	repeated := marked
	for range 5 {
		repeated = SetVikunjaMarker(repeated, issueURL, 42)
	}
	if repeated != marked {
		t.Fatalf("marker accumulated:\n got %q\nwant %q", repeated, marked)
	}
}

// A task id that changed must replace the old marker, not sit beside it.
func TestMarkerReplacedOnChange(t *testing.T) {
	marked := SetGitHubMarker(SetGitHubMarker("body", 1), 2)
	if id, _ := GitHubMarker(marked); id != 2 {
		t.Fatalf("marker = %d, want 2", id)
	}
	if got := StripGitHubMarker(marked); got != "body" {
		t.Fatalf("strip = %q, want \"body\"", got)
	}
}

func TestMarkerAbsent(t *testing.T) {
	if _, ok := GitHubMarker("no marker here"); ok {
		t.Error("found a marker in plain text")
	}
	if _, ok := VikunjaMarker("<p>no marker here</p>"); ok {
		t.Error("found a marker in plain html")
	}
}

func TestMarkerOnEmptyBody(t *testing.T) {
	// GitHub sends an empty body for an issue with no description.
	marked := SetGitHubMarker("", 7)
	if id, ok := GitHubMarker(marked); !ok || id != 7 {
		t.Fatalf("marker = %d, %v", id, ok)
	}
	if got := StripGitHubMarker(marked); got != "" {
		t.Errorf("strip = %q, want empty", got)
	}
}

// Duplicates written by an earlier version must collapse to one.
func TestMarkerCleansUpDuplicates(t *testing.T) {
	dirty := "body\n\n<!-- ghvk:task=42 -->\n\n<!-- ghvk:task=42 -->"
	if got := StripGitHubMarker(dirty); got != "body" {
		t.Fatalf("strip = %q, want \"body\"", got)
	}
	if got := SetGitHubMarker(dirty, 42); got != "body\n\n<!-- ghvk:task=42 -->" {
		t.Fatalf("set = %q", got)
	}
}
