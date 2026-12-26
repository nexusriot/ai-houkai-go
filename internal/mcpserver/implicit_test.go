package mcpserver

import (
	"context"
	"reflect"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// drawn is the via of every piece of feedback in the journal, in order.
func drawn(t *testing.T, store *memory.MemoryStore) []string {
	t.Helper()
	entries, err := store.Journal().Read(memory.ReadOpts{Op: "feedback"})
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range entries {
		via, _ := e.Meta["via"].(string)
		if e.Actor != memory.ImplicitActor {
			t.Errorf("actor = %q", e.Actor)
		}
		out = append(out, via)
	}
	return out
}

func TestToolsTellTheStoreWhatWasUsed(t *testing.T) {
	ctx := context.Background()
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.ImplicitFeedback = true })
	s := New(store, store.Config().Path, "test")
	var ids []string
	for _, text := range []string{"the deploy runbook", "the rollback steps", "an old runbook", "a stale note"} {
		m, _, _, err := store.Remember(ctx, text, memory.RememberOpts{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	if got := callTool(t, s, "get", map[string]any{"memory_id": ids[0]}); got["found"] != true || len(drawn(t, store)) != 0 {
		t.Fatalf("a memory opened before any recall is credited: %v", got)
	}
	callToolArray(t, s, "recall", map[string]any{"query": "deploy runbook rollback steps", "k": 4, "touch": false})
	callTool(t, s, "get", map[string]any{"memory_id": ids[0]})
	if got := drawn(t, store); len(got) != 0 {
		t.Fatalf("a silent read is taken for an agent at work: %v", got)
	}
	if shown := callToolArray(t, s, "recall", map[string]any{"query": "deploy runbook rollback steps", "k": 4}); len(shown) != 4 {
		t.Fatalf("recall = %v", shown)
	}
	if got := callTool(t, s, "get", map[string]any{"memory_id": ids[0][:8]}); got["utility"] != 0.5 {
		t.Errorf("get = %v", got)
	}
	callTool(t, s, "get", map[string]any{"memory_id": ids[0]})
	callTool(t, s, "link", map[string]any{"src_id": ids[0], "dst_id": ids[1]})
	callTool(t, s, "supersede", map[string]any{"old_id": ids[2], "new_id": ids[0]})
	callTool(t, s, "forget", map[string]any{"memory_id": ids[3]})
	want := []string{"implicit:opened", "implicit:linked", "implicit:superseded", "implicit:forgotten"}
	if got := drawn(t, store); !reflect.DeepEqual(got, want) {
		t.Errorf("drawn = %v", got)
	}
	if st := store.ImplicitStatus(); st.Signals["opened"] != 1 || st.Signals["linked"] != 1 || st.Recalls != 1 {
		t.Errorf("status = %+v", st)
	}
	if m, err := store.GetByID(ctx, ids[0]); err != nil || m.Utility() <= 0.5 {
		t.Errorf("utility = %v, %v", m.Utility(), err)
	}

	// A pack is one more showing; a write that builds on a result echoes it.
	callTool(t, s, "recall_pack", map[string]any{"query": "the rollback steps"})
	callTool(t, s, "remember", map[string]any{"text": "the rollback steps"})
	callTool(t, s, "remember_many", map[string]any{"items": []map[string]any{{"text": "the rollback steps, again"}}})
	if st := store.ImplicitStatus(); st.Recalls != 2 {
		t.Errorf("status = %+v", st)
	}
}

func TestToolsSayNothingWhenItIsOff(t *testing.T) {
	store := newTestStoreWith(t, func(*memory.StoreConfig) {})
	s := New(store, "/p", "test")
	id := callTool(t, s, "remember", map[string]any{"text": "the deploy runbook"})["id"]
	callToolArray(t, s, "recall", map[string]any{"query": "deploy runbook", "k": 1})
	callTool(t, s, "get", map[string]any{"memory_id": id})
	if got := callTool(t, s, "get", map[string]any{"memory_id": id}); len(drawn(t, store)) != 0 || got["utility"] != 0.5 {
		t.Errorf("get = %v, drawn %v", got, drawn(t, store))
	}
}

// A resource is attached by the client, not opened by the agent: reading one
// after a recall is not a use of what the recall showed.
func TestReadingAResourceIsNotAUse(t *testing.T) {
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.ImplicitFeedback = true })
	s := New(store, store.Config().Path, "test")
	id, _ := callTool(t, s, "remember", map[string]any{"text": "the deploy runbook", "pinned": true})["id"].(string)
	if shown := callToolArray(t, s, "recall", map[string]any{"query": "deploy runbook", "k": 1}); len(shown) != 1 {
		t.Fatalf("recall = %v", shown)
	}
	for _, uri := range []string{"houkai://memory/" + id, uriPinned, uriRecent, uriWakeup, uriStats} {
		readResource(t, s, uri)
	}
	if got := drawn(t, store); len(got) != 0 {
		t.Errorf("reading resources was taken for use: %v", got)
	}
	if st := store.ImplicitStatus(); st.Recalls != 1 {
		t.Errorf("a resource read was counted as a recall: %+v", st)
	}
	// The tool that does the same reading is one.
	callTool(t, s, "get", map[string]any{"memory_id": id})
	if got := drawn(t, store); !reflect.DeepEqual(got, []string{"implicit:opened"}) {
		t.Errorf("drawn = %v", got)
	}
}
