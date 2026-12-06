package vk

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestParseTaskUpdated(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "vk-task-updated.json"))
	if err != nil {
		t.Fatal(err)
	}
	ev, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Name != EventTaskUpdated || ev.Doer != "octo" {
		t.Fatalf("got %+v", ev)
	}
	if ev.Task.ID != 42 || ev.Task.BucketID != 102 || ev.Task.ProjectID != 12 || ev.Task.Done {
		t.Errorf("task = %+v", ev.Task)
	}
}

func TestParseRejects(t *testing.T) {
	cases := []struct {
		name, body string
		want       error
	}{
		{"other event", `{"event_name":"task.created","data":{"task":{"id":1}}}`, ErrUnsupportedEvent},
		{"no event name", `{"data":{"task":{"id":1}}}`, ErrUnsupportedEvent},
		{"no task", `{"event_name":"task.updated","data":{}}`, ErrMalformed},
		{"task without id", `{"event_name":"task.updated","data":{"task":{"title":"x"}}}`, ErrMalformed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A payload without a doer parses, but leaves Doer empty so the caller can
// fail closed rather than let the bridge's own writes back in.
func TestParseWithoutDoer(t *testing.T) {
	ev, err := Parse([]byte(`{"event_name":"task.updated","data":{"task":{"id":7}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Doer != "" {
		t.Errorf("doer = %q, want empty", ev.Doer)
	}
}
