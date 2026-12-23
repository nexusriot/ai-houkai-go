package mcpserver

import (
	"context"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// An argument of the wrong type used to be read as absent. For a cutoff, a
// dry-run flag or a target that means destroying what the caller did not name.
func TestMistypedArgumentsDoNotWidenACall(t *testing.T) {
	ctx, store := context.Background(), newJournaledStore(t)
	s := New(store, "/p", "test")
	keep, _, _, _ := store.Remember(ctx, "keep me", memory.RememberOpts{Tags: []string{"infra"}})
	gone, _, _, _ := store.Remember(ctx, "trash me", memory.RememberOpts{})
	if ok, err := store.Trash(ctx, gone.ID); !ok || err != nil {
		t.Fatal(ok, err)
	}

	if out := callTool(t, s, "trash_purge", map[string]any{"older_than_days": "30"}); out["purged"] != 0.0 {
		t.Errorf(`older_than_days "30" purged: %v`, out)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"trash_purge", map[string]any{"older_than_days": "a month"}},
		{"trash_purge", map[string]any{"memory_id": []string{gone.ID}}},
		{"undo", map[string]any{"ts": "yesterday"}},
		{"undo", map[string]any{"memory_id": []string{keep.ID}}},
		{"purge_expired", map[string]any{"dry_run": "yes"}},
		{"edit", map[string]any{"memory_id": keep.ID, "tags": "infra"}},
		{"edit", map[string]any{"memory_id": keep.ID, "tags": []any{1}}},
		{"recall", map[string]any{"query": "keep", "min_cosine": "NaN"}},
		{"maintenance_tick", map[string]any{"consolidate": "gently"}},
		{"remember_many", map[string]any{"items": []any{map[string]any{"text": "x", "importance": "high"}}}},
	} {
		if out := callTool(t, s, c.tool, c.args); out["error"] == nil {
			t.Errorf("%s %v was accepted: %v", c.tool, c.args, out)
		}
	}
	if entries, _ := store.TrashList(); len(entries) != 1 {
		t.Errorf("%d entries left in the trash, want 1", len(entries))
	}
	callTool(t, s, "edit", map[string]any{"memory_id": keep.ID, "tags": nil, "source": "chat"})
	if m, err := store.GetByID(ctx, keep.ID); err != nil || len(m.Tags) != 1 || m.Source != "chat" {
		t.Errorf("after an edit with null tags: %+v, %v", m, err)
	}
}

func TestPlainlyMeantArgumentsAreConverted(t *testing.T) {
	ctx, store := context.Background(), newJournaledStore(t)
	s := New(store, "/p", "test")
	out := callTool(t, s, "remember", map[string]any{"text": "alpha", "importance": "0.9",
		"pinned": "true", "tags": `["a","b"]`, "entities": []string{"Billing"}})
	id, _ := out["id"].(string)
	m, err := store.GetByID(ctx, id)
	if err != nil || m.Importance != 0.9 || !m.Pinned || len(m.Tags) != 2 {
		t.Errorf("stored %+v, %v", m, err)
	}
	if rec := callTool(t, s, "get", map[string]any{"memory_id": id}); rec["entities"] == nil {
		t.Errorf("get does not show the entities: %v", rec)
	}
	// Epoch seconds as a number where a span is also allowed.
	if hits := callToolArray(t, s, "recall", map[string]any{"query": "alpha", "since": m.CreatedAt + 60}); len(hits) != 0 {
		t.Errorf("a numeric since was ignored: %v", hits)
	}
	if at := callTool(t, s, "get_at", map[string]any{"memory_id": id[:8], "ts": m.CreatedAt + 60}); at["error"] != nil {
		t.Errorf("get_at by prefix: %v", at)
	}
}

func TestUndoTakesAPrefixOfAForgottenMemory(t *testing.T) {
	ctx, store := context.Background(), newJournaledStore(t)
	s := New(store, "/p", "test")
	m, _, _, _ := store.Remember(ctx, "alpha", memory.RememberOpts{})
	if out := callTool(t, s, "forget", map[string]any{"memory_id": m.ID[:8]}); out["error"] != nil {
		t.Fatal(out)
	}
	if _, err := store.GetByID(ctx, m.ID); err == nil {
		t.Fatal("forget by prefix deleted nothing")
	}
	store.Remember(ctx, "bravo", memory.RememberOpts{})
	if out := callTool(t, s, "undo", map[string]any{"memory_id": m.ID[:8]}); out["ok"] != true || out["id"] != m.ID {
		t.Errorf("undo = %v", out)
	}
	if _, err := store.GetByID(ctx, m.ID); err != nil {
		t.Errorf("not restored: %v", err)
	}
}
