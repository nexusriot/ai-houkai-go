package mcpserver

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestEraseScopeTool(t *testing.T) {
	store := newTestStoreWith(t, func(cfg *memory.StoreConfig) {
		cfg.JournalPath = filepath.Join(filepath.Dir(cfg.Path), "journal.log")
	})
	ctx := t.Context()
	for who, text := range map[string]string{"alice": "ZEBRAQUARTZ alice keeps the harbour ledger", "bob": "bob keeps the lighthouse log"} {
		view, err := store.Scoped(memory.Scope{OwnerID: who})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := view.Remember(ctx, text, memory.RememberOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	s := New(store, store.Config().Path, "test")
	plan := callToolObject(t, s, "erase_scope", map[string]any{"owner_id": "alice"})
	if plan["applied"] != false || plan["memories"] != 1.0 {
		t.Fatalf("plan = %v", plan)
	}
	refused := callToolObject(t, s, "erase_scope", map[string]any{"owner_id": "alice", "apply": true})
	if refused["applied"] != false || refused["error"] != `refusing to erase: pass confirm="ERASE"` {
		t.Fatalf("no confirm = %v", refused)
	}
	if said, _ := callToolObject(t, s, "erase_scope", map[string]any{})["error"].(string); !strings.Contains(said, "needs a scope") {
		t.Errorf("no scope = %q", said)
	}
	done := callToolObject(t, s, "erase_scope", map[string]any{"owner_id": "alice", "apply": true, "confirm": "ERASE"})
	if done["applied"] != true || done["complete"] != true || done["memories"] != 1.0 {
		t.Fatalf("erase = %v", done)
	}
	if n, _ := store.Count(ctx); n != 1 {
		t.Errorf("%d memories left", n)
	}
	left, err := memory.FindResidue(filepath.Dir(store.Config().Path), [][]byte{[]byte("ZEBRAQUARTZ")})
	if err != nil || len(left) != 0 {
		t.Errorf("still on disk: %v, %v", left, err)
	}
}

// A server bound to a scope may not reach past it.
func TestEraseScopeToolWithinAScope(t *testing.T) {
	store := newTestStoreWith(t, func(cfg *memory.StoreConfig) { cfg.Scope = memory.Scope{OwnerID: "alice"} })
	s := New(store, store.Config().Path, "test")
	got := callToolObject(t, s, "erase_scope", map[string]any{"owner_id": "alice", "apply": true, "confirm": "ERASE"})
	if said, _ := got["error"].(string); !strings.Contains(said, "cannot be run within a scope") {
		t.Errorf("erase = %v", got)
	}
}
