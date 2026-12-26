package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestScopeFlagsWinOverTheEnvironment(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AI_HOUKAI_OWNER_ID", " alice ")
	t.Setenv("AI_HOUKAI_SESSION_ID", "s1")
	cfg := ResolveConfig("", "")
	if cfg.Scope != (memory.Scope{OwnerID: "alice", SessionID: "s1"}) {
		t.Fatalf("from the environment: %v", cfg.Scope)
	}
	got, err := withScopeFlags(cfg.Scope, "bob", "planner", "")
	if err != nil || got != (memory.Scope{OwnerID: "bob", AgentID: "planner", SessionID: "s1"}) {
		t.Fatalf("with flags: %v, %v", got, err)
	}
	cfg.Scope = got
	if StoreConfig(cfg, "cli", false).Scope != got {
		t.Error("the scope does not reach the store")
	}
	t.Setenv("AI_HOUKAI_OWNER_ID", "")
	t.Setenv("AI_HOUKAI_SESSION_ID", "")
	if !ResolveConfig("", "").Scope.IsZero() {
		t.Error("no scope in the environment is no scope")
	}
}

func TestScopeFlagsAreOnEveryCommand(t *testing.T) {
	root := NewRootCmd()
	for _, name := range []string{"owner", "agent", "session"} {
		if root.PersistentFlags().Lookup(name) == nil {
			t.Errorf("--%s is not a flag of every command", name)
		}
	}
}

func TestAnUnusableScopeIsReported(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "db", "s")
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--store", store, "--owner", strings.Repeat("x", 300), "list"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "owner_id") {
		t.Fatalf("an owner of 300 characters: %v", err)
	}
	t.Setenv("AI_HOUKAI_AGENT_ID", "tab\tinside")
	root = NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--store", store, "list"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "agent_id") {
		t.Fatalf("a tab in the environment: %v", err)
	}
}

// What a command sees is the scope's; the rows say whose they are.
func TestCommandsWorkWithinTheStoresScope(t *testing.T) {
	root := newCmdTestStore(t)
	ctx := context.Background()
	alice, _ := root.Scoped(memory.Scope{OwnerID: "alice"})
	bob, _ := root.Scoped(memory.Scope{OwnerID: "bob", SessionID: "s1"})
	if err := runCmd(t, alice, newRememberCmd(), "ALICECANARY hers"); err != nil {
		t.Fatal(err)
	}
	if err := runCmd(t, bob, newRememberCmd(), "BOBCANARY his"); err != nil {
		t.Fatal(err)
	}
	listed := func(s *memory.MemoryStore) []map[string]any {
		t.Helper()
		out, err := runOut(t, s, newListCmd())
		if err != nil {
			t.Fatal(err)
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(out[strings.Index(out, "["):]), &rows); err != nil {
			t.Fatalf("%v in %s", err, out)
		}
		return rows
	}
	hers := listed(alice)
	if len(hers) != 1 || hers[0]["owner_id"] != "alice" || !strings.Contains(hers[0]["text"].(string), "ALICECANARY") {
		t.Errorf("alice's listing: %v", hers)
	}
	if _, has := hers[0]["session_id"]; has {
		t.Error("a level that is not set is in the row")
	}
	his := listed(bob)
	if len(his) != 1 || his[0]["owner_id"] != "bob" || his[0]["session_id"] != "s1" {
		t.Errorf("bob's listing: %v", his)
	}
	other, _ := root.Scoped(memory.Scope{OwnerID: "bob", SessionID: "s2"})
	if rows := listed(other); len(rows) != 0 {
		t.Errorf("another session's listing: %v", rows)
	}
	if rows := listed(root); len(rows) != 2 {
		t.Errorf("the listing without a scope: %v", rows)
	}
	if n, _ := root.Count(ctx); n != 2 {
		t.Errorf("count = %d", n)
	}
}
