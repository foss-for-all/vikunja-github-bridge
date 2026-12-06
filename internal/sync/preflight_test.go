package sync

import (
	"context"
	"testing"
)

func TestPreflightResolvesKanbanView(t *testing.T) {
	r := newRig(t)
	r.engine.Preflight(context.Background())

	v, ok := r.engine.views[12]
	if !ok {
		t.Fatal("the kanban view was not resolved at startup")
	}
	if v.ID != 4 || v.Kind != "kanban" {
		t.Errorf("resolved view = %+v", v)
	}
}

// A configured view id that does not exist must be reported, not silently
// replaced by a guess.
func TestKanbanViewHonoursConfiguredID(t *testing.T) {
	r := newRig(t)
	r.cfg.Mappings[0].KanbanViewID = 999

	if _, err := r.engine.kanbanView(context.Background(), &r.cfg.Mappings[0]); err == nil {
		t.Fatal("want an error for a view id that does not exist")
	}
}

// Pointing kanban_view_id at a list view is a configuration error worth
// failing on rather than writing buckets into a view that has none.
func TestKanbanViewRejectsNonKanban(t *testing.T) {
	r := newRig(t)
	r.cfg.Mappings[0].KanbanViewID = 1 // the list view

	_, err := r.engine.kanbanView(context.Background(), &r.cfg.Mappings[0])
	if err == nil {
		t.Fatal("want an error when the configured view is not a kanban view")
	}
}
