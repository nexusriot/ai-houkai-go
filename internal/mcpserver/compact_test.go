package mcpserver

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestCompactJournalTool(t *testing.T) {
	store := newJournaledStore(t)
	s := New(store, "/p", "test")
	callToolObject(t, s, "remember", map[string]any{"text": "first"})
	time.Sleep(2 * time.Millisecond)
	if got := callToolObject(t, s, "compact_journal", map[string]any{"keep_days": 0}); got["snapshots"] != 1.0 {
		t.Fatalf("%v", got)
	}
	if again := callToolObject(t, s, "compact_journal", map[string]any{"keep_days": 0}); again["folded"] != 0.0 {
		t.Fatalf("%v", again)
	}
	if kept := callToolObject(t, s, "compact_journal", map[string]any{}); kept["folded"] != 0.0 {
		t.Fatalf("the default keeps 30 days: %v", kept)
	}
	if bad := callToolObject(t, s, "compact_journal", map[string]any{"keep_days": -1}); bad["error"] == nil {
		t.Errorf("keep_days below zero: %v", bad)
	}
	if report := store.Journal().Verify(); !report.OK {
		t.Fatalf("%+v", report)
	}
}

func TestCompactJournalIsMaintenanceOfTheFullProfile(t *testing.T) {
	store := newTestStore(t)
	tool, ok := listTools(t, store)["compact_journal"]
	if !ok {
		t.Fatal("not offered")
	}
	a := tool.Annotations
	if a.ReadOnlyHint == nil || *a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint ||
		a.IdempotentHint == nil || !*a.IdempotentHint {
		t.Errorf("annotations = %+v", a)
	}
	for _, profile := range []string{"core", "standard"} {
		s := New(store, "/p", "test", WithProfile(profile))
		if got := callTool(t, s, "compact_journal", nil); got["error"] == nil {
			t.Errorf("%s offers it: %v", profile, got)
		}
	}
	store.EnterReadOnly()
	if _, ok := listTools(t, store)["compact_journal"]; ok {
		t.Error("a read-only server offers it")
	}
}

// A server opened with a key: its journal is sealed on disk and its tools
// read it as usual.
func TestAServerWithAKeySealsItsJournal(t *testing.T) {
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.EncryptionKey = encrypt.GenerateKey() })
	s := New(store, store.Config().Path, "test")
	stored := callToolObject(t, s, "remember", map[string]any{"text": "ZEBRAQUARTZ lives behind the sealed door"})
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(store.Config().Path), "journal.log"))
	if err != nil || bytes.Contains(raw, []byte("ZEBRAQUARTZ")) || !bytes.Contains(raw, []byte(`"enc":"`)) {
		t.Fatalf("%s %v", raw, err)
	}
	if page := callToolObject(t, s, "changes", map[string]any{"since": 0}); len(page["changes"].([]any)) != 1 {
		t.Fatalf("%v", page)
	}
	time.Sleep(2 * time.Millisecond)
	if got := callToolObject(t, s, "compact_journal", map[string]any{"keep_days": 0}); got["snapshots"] != 1.0 {
		t.Fatalf("%v", got)
	}
	if undone := callToolObject(t, s, "forget", map[string]any{"memory_id": stored["id"]}); undone["error"] != nil {
		t.Fatalf("%v", undone)
	}
	if report := store.Journal().Verify(); !report.OK {
		t.Fatalf("%+v", report)
	}
}
