package mcpserver

import (
	"slices"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// One server, one scope: the scope is the process's (AI_HOUKAI_OWNER_ID and
// its siblings, read into the store's configuration), never a tool argument.
func TestTheServerWorksWithinTheStoresScope(t *testing.T) {
	store := newTestStoreWith(t, func(cfg *memory.StoreConfig) {
		cfg.Scope = memory.Scope{OwnerID: "alice", AgentID: "planner"}
	})
	s := New(store, store.Config().Path, "test")
	made := callToolObject(t, s, "remember", map[string]any{"text": "ALICECANARY through a tool"})
	id, _ := made["id"].(string)
	m, err := store.GetByID(t.Context(), id)
	if err != nil || m.OwnerID != "alice" || m.AgentID != "planner" {
		t.Fatalf("stored as %v, %v", m.Scope(), err)
	}
	if got := callToolObject(t, s, "get", map[string]any{"memory_id": id}); got["owner_id"] != "alice" || got["agent_id"] != "planner" {
		t.Errorf("get = %v", got)
	}
	if _, has := callToolObject(t, s, "get", map[string]any{"memory_id": id})["session_id"]; has {
		t.Error("a level that is not set is in the record")
	}
	stats := callToolObject(t, s, "stats", map[string]any{})
	within, _ := stats["scope"].(map[string]any)
	if len(within) != 2 || within["owner_id"] != "alice" || within["agent_id"] != "planner" {
		t.Errorf("stats scope = %v", stats["scope"])
	}
	// No tool takes a scope of its own.
	for _, tool := range s.ListTools() {
		for _, level := range memory.ScopeFields {
			if _, takes := tool.Tool.InputSchema.Properties[level]; takes && tool.Tool.Name != "erase_scope" {
				t.Errorf("tool %s takes %s", tool.Tool.Name, level)
			}
		}
	}
}

func TestAnUnscopedServerSaysNothingOfScopes(t *testing.T) {
	store := newTestStoreWith(t, func(*memory.StoreConfig) {})
	s := New(store, store.Config().Path, "test")
	made := callToolObject(t, s, "remember", map[string]any{"text": "nobody's in particular"})
	got := callToolObject(t, s, "get", map[string]any{"memory_id": made["id"]})
	for _, level := range memory.ScopeFields {
		if _, has := got[level]; has {
			t.Errorf("an unscoped record has %s", level)
		}
	}
	if _, has := callToolObject(t, s, "stats", map[string]any{})["scope"]; has {
		t.Error("unscoped stats name a scope")
	}
}

func TestWatcherAScopeHearsOfItsOwnOnly(t *testing.T) {
	store := storeAt(t, t.TempDir(), "test", true)
	alice, err := store.Scoped(memory.Scope{OwnerID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := store.Scoped(memory.Scope{OwnerID: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	var w changeWatcher
	looked(t, &w, alice)
	noted(t, bob, "bob's, which alice must not hear of", memory.RememberOpts{})
	if got := looked(t, &w, alice); len(got) != 0 {
		t.Fatalf("alice heard of bob's: %v", got)
	}
	mine := noted(t, alice, "alice's own", memory.RememberOpts{})
	if got := looked(t, &w, alice); !slices.Contains(got, "houkai://memory/"+mine.ID) {
		t.Fatalf("alice did not hear of her own: %v", got)
	}
}
