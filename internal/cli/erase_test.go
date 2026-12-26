package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const erCanary = "ZEBRAQUARTZ"

// erSeed is a store with two owners' memories, and the directory everything
// of it is in.
func erSeed(t *testing.T) (*memory.MemoryStore, string) {
	t.Helper()
	store := newCmdTestStoreWith(t, func(*memory.StoreConfig) {})
	ctx := context.Background()
	for who, text := range map[string]string{"alice": "alice " + erCanary + " 0 keeps the harbour ledger", "bob": "bob keeps the lighthouse log"} {
		view, err := store.Scoped(memory.Scope{OwnerID: who})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := view.Remember(ctx, text, memory.RememberOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	return store, filepath.Dir(store.Config().Path)
}

func erOnDisk(t *testing.T, dir string) bool {
	t.Helper()
	left, err := memory.FindResidue(dir, [][]byte{[]byte(erCanary)})
	if err != nil {
		t.Fatal(err)
	}
	return len(left) > 0
}

func TestPrivacyEraseCountsFirst(t *testing.T) {
	store, dir := erSeed(t)
	out, err := runOut(t, store, newPrivacyEraseCmd(), "--owner", "alice")
	if err != nil || !strings.Contains(out, "Would erase 1 memories, 0 in the trash and 1 journal entries. Run again with --apply.") {
		t.Fatalf("%q, %v", out, err)
	}
	if !erOnDisk(t, dir) {
		t.Fatal("counting erased")
	}
}

func TestPrivacyEraseApply(t *testing.T) {
	store, dir := erSeed(t)
	out, err := runOut(t, store, newPrivacyEraseCmd(), "--owner", "alice", "--apply", "--yes", "--format", "json")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var receipt map[string]any
	if err := json.Unmarshal([]byte(out), &receipt); err != nil {
		t.Fatalf("%v in %s", err, out)
	}
	if receipt["complete"] != true {
		t.Errorf("receipt = %s", out)
	}
	if _, err := os.Stat(receipt["receipt"].(string)); err != nil {
		t.Error(err)
	}
	if erOnDisk(t, dir) {
		t.Error("the scope is still on disk")
	}
	if n, _ := store.Count(context.Background()); n != 1 {
		t.Errorf("%d memories left", n)
	}
}

func TestPrivacyEraseInWords(t *testing.T) {
	store, _ := erSeed(t)
	out, err := runOut(t, store, newPrivacyEraseCmd(), "--owner", "alice", "--apply", "-y", "--no-verify")
	if err != nil || !strings.Contains(out, "Erased 1 memories, 0 in the trash and 1 journal entries.") ||
		!strings.Contains(out, "Receipt: ") {
		t.Fatalf("%q, %v", out, err)
	}
}

func TestPrivacyEraseAsksBeforeErasing(t *testing.T) {
	store, dir := erSeed(t)
	out, err := runOut(t, store, newPrivacyEraseCmd(), "--owner", "alice", "--apply")
	if err != nil || !strings.Contains(out, "Aborted.") || !erOnDisk(t, dir) {
		t.Fatalf("%q, %v", out, err)
	}
}

func TestPrivacyEraseFailsWhenSomethingIsLeft(t *testing.T) {
	store, dir := erSeed(t)
	if err := os.WriteFile(filepath.Join(dir, "old.rebuild.ahkai"),
		[]byte("alice "+erCanary+" 0 keeps the harbour ledger"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runOut(t, store, newPrivacyEraseCmd(), "--owner", "alice", "--apply", "--yes")
	if err == nil || !strings.Contains(out, "still found in old.rebuild.ahkai (1 place(s))") {
		t.Fatalf("%q, %v", out, err)
	}
}

func TestPrivacyEraseNeedsAScope(t *testing.T) {
	store, _ := erSeed(t)
	if _, err := runOut(t, store, newPrivacyEraseCmd(), "--apply", "--yes"); err == nil || !strings.Contains(err.Error(), "needs a scope") {
		t.Fatalf("no scope: %v", err)
	}
	alice, _ := store.Scoped(memory.Scope{OwnerID: "alice"})
	if _, err := runOut(t, alice, newPrivacyEraseCmd(), "--owner", "alice"); err == nil {
		t.Fatal("erased from within a scope")
	}
}

// --owner after `privacy erase` says whom to erase; it does not also put the
// store within that scope, where an erasure is refused.
func TestPrivacyEraseFlagsAreItsOwn(t *testing.T) {
	root := NewRootCmd()
	cmd, _, err := root.Find([]string{"privacy", "erase"})
	if err != nil || cmd.Name() != "erase" {
		t.Fatalf("%v, %v", cmd, err)
	}
	if err := cmd.ParseFlags([]string{"--owner", "alice", "--agent", "a1", "--session", "s1"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"owner", "agent", "session"} {
		if got := root.PersistentFlags().Lookup(name).Value.String(); got != "" {
			t.Errorf("the store would be opened with --%s %s", name, got)
		}
		if cmd.Flags().Lookup(name).Value.String() == "" {
			t.Errorf("--%s did not reach the command", name)
		}
	}
}
