package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestLinkCRUD(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "ghvk.db"))

	if _, err := s.LinkByIssue("o/r", 1); !errors.Is(err, ErrNoLink) {
		t.Fatalf("err = %v, want ErrNoLink", err)
	}
	if _, err := s.LinkByTask(99); !errors.Is(err, ErrNoLink) {
		t.Fatalf("err = %v, want ErrNoLink", err)
	}

	want := &Link{
		Repo: "example-org/example-repo", IssueNumber: 42,
		ProjectID: 12, TaskID: 100,
		UpdatedAt: time.Unix(1755000000, 0).UTC(),
	}
	if err := s.SaveLink(want); err != nil {
		t.Fatal(err)
	}

	for _, get := range []func() (*Link, error){
		func() (*Link, error) { return s.LinkByIssue("example-org/example-repo", 42) },
		func() (*Link, error) { return s.LinkByTask(100) },
	} {
		got, err := get()
		if err != nil {
			t.Fatal(err)
		}
		if *got != *want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}

	// Hashes are written only after a successful API call, so they arrive on a
	// later save rather than at creation.
	want.GHHash, want.VKHash = "abc", "def"
	if err := s.SaveLink(want); err != nil {
		t.Fatal(err)
	}
	got, err := s.LinkByIssue("example-org/example-repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	if got.GHHash != "abc" || got.VKHash != "def" {
		t.Errorf("hashes = %q, %q", got.GHHash, got.VKHash)
	}

	if err := s.DeleteLink("example-org/example-repo", 42); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkByIssue("example-org/example-repo", 42); !errors.Is(err, ErrNoLink) {
		t.Fatalf("err = %v, want ErrNoLink after delete", err)
	}
}

// One task must never map to two issues; the unique index enforces it.
func TestLinkTaskIsUnique(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "ghvk.db"))

	if err := s.SaveLink(&Link{Repo: "o/r", IssueNumber: 1, ProjectID: 1, TaskID: 7}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveLink(&Link{Repo: "o/r", IssueNumber: 2, ProjectID: 1, TaskID: 7}); err == nil {
		t.Fatal("a second issue was allowed to claim task 7")
	}
}

func TestSaveLinkDefaultsTimestamp(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "ghvk.db"))
	if err := s.SaveLink(&Link{Repo: "o/r", IssueNumber: 1, ProjectID: 1, TaskID: 1}); err != nil {
		t.Fatal(err)
	}
	got, err := s.LinkByIssue("o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("updated_at was not set")
	}
	if got.UpdatedAt.Location() != time.UTC {
		t.Errorf("updated_at is %v, want UTC", got.UpdatedAt.Location())
	}
}
