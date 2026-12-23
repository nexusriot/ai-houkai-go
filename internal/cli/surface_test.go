package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/maintenance"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func add(t *testing.T, store *memory.MemoryStore, text string, tags ...string) string {
	t.Helper()
	m, _, _, err := store.Remember(context.Background(), text, memory.RememberOpts{Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	return m.ID
}

func count(t *testing.T, store *memory.MemoryStore) int {
	t.Helper()
	n, err := store.Count(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTagsCommands(t *testing.T) {
	store := newCmdTestStore(t)
	want(t, store, newTagsCmd(), []string{"list"})
	add(t, store, "first note", "infra", "a")
	add(t, store, "second note", "b")
	want(t, store, newTagsCmd(), []string{"rename", "infra", "ops"}, "1")
	want(t, store, newTagsCmd(), []string{"merge", "c", "a", "b"}, "2")
	want(t, store, newTagsCmd(), []string{"delete", "ops", "-y"}, "1")
	out, err := output(t, store, newTagsCmd(), "list")
	if err != nil || !strings.Contains(out, "c") || strings.Contains(out, "ops") {
		t.Errorf("tags list = %q, %v", out, err)
	}
}

func TestTrashCommands(t *testing.T) {
	store := newCmdTestStore(t)
	id := add(t, store, "throw me away")
	want(t, store, newTrashCmd(), []string{"put", id})
	if count(t, store) != 0 {
		t.Fatal("the memory is still there")
	}
	want(t, store, newTrashCmd(), []string{"list"}, id[:8], "throw me away")
	want(t, store, newTrashCmd(), []string{"restore", id})
	if count(t, store) != 1 {
		t.Fatal("the memory did not come back")
	}
	want(t, store, newTrashCmd(), []string{"put", id})
	want(t, store, newTrashCmd(), []string{"purge", "--older-than", "1", "-y"}, "0")
	want(t, store, newTrashCmd(), []string{"purge", "-y"}, "1")
	if _, err := output(t, store, newTrashCmd(), "restore", id); err == nil {
		t.Error("a purged memory was restored")
	}
}

func TestGraphCommands(t *testing.T) {
	store := newCmdTestStore(t)
	a, b, c := add(t, store, "alpha text"), add(t, store, "beta text"), add(t, store, "gamma text")
	want(t, store, newLinkCmd(), []string{a, b, "--rel", "refines"})
	want(t, store, newLinkCmd(), []string{b, c})
	want(t, store, newNeighborsCmd(), []string{b}, "alpha text", "gamma text")
	want(t, store, newPathCmd(), []string{a, c}, a[:8], b[:8], c[:8])
	for _, format := range []string{"ascii", "dot", "json"} {
		want(t, store, newGraphCmd(), []string{a, "--depth", "2", "--format", format}, a[:8], "refines")
	}
	want(t, store, newUnlinkCmd(), []string{a, b})
	if out, _ := output(t, store, newPathCmd(), a, c); strings.Contains(out, b[:8]) {
		t.Errorf("a path remains after unlinking: %q", out)
	}
}

func TestSupersedeMergeAndHistoryCommands(t *testing.T) {
	store := newCmdTestStore(t)
	old, next := add(t, store, "the limit is ten"), add(t, store, "the limit is twenty")
	want(t, store, newSupersedeCmd(), []string{old, next})
	want(t, store, newRestoreCmd(), []string{old})
	want(t, store, newMergeCmd(), []string{next, old, "-y"})
	if count(t, store) != 1 {
		t.Errorf("%d memories after merging two", count(t, store))
	}
	want(t, store, newShowCmd(), []string{next[:8]}, "the limit is twenty", "the limit is ten")
	want(t, store, newVersionsCmd(), []string{next}, "the limit is twenty")
	want(t, store, newHistoryCmd(), []string{next}, "supersede")
	want(t, store, newJournalCmd(), []string{"tail", "-n", "50"}, "remember", "restore")
	want(t, store, newStateAtCmd(), []string{"1h"}) // before anything was stored
	future := time.Now().Add(time.Hour).Format("2006-01-02T15:04:05")
	want(t, store, newStateAtCmd(), []string{future}, "the limit is twenty")
	if _, err := output(t, store, newStateAtCmd(), "whenever"); err == nil {
		t.Error("an unreadable time was accepted")
	}
	want(t, store, newJournalCmd(), []string{"undo-last", "-y"})
	if count(t, store) != 2 {
		t.Errorf("%d memories after undoing the merge", count(t, store))
	}
}

func TestDestructiveCommandsAsk(t *testing.T) {
	store := newCmdTestStore(t)
	id := add(t, store, "do not lose me")
	stdin := os.Stdin
	defer func() { os.Stdin = stdin }()
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
	}{{newForgetCmd(), []string{id}}, {newNukeCmd(), nil}} {
		empty, err := os.Open(os.DevNull) // nobody to say yes
		if err != nil {
			t.Fatal(err)
		}
		os.Stdin = empty
		_, _ = output(t, store, tc.cmd, tc.args...)
		empty.Close()
		if count(t, store) != 1 {
			t.Fatalf("%s deleted without a yes", tc.cmd.Name())
		}
	}
	want(t, store, newNukeCmd(), []string{"-y"})
	if count(t, store) != 0 {
		t.Error("nuke -y left something")
	}
}

func TestStatsCommand(t *testing.T) {
	store := newCmdTestStore(t)
	add(t, store, "something counted", "infra")
	want(t, store, newStatsCmd(), nil, "Total       1", "semantic")
	want(t, store, newStatsCmd(), []string{"--health"}, "1")
	want(t, store, newMetricsCmd(), nil, "remember")
}

func TestArchiveCommands(t *testing.T) {
	store := newCmdTestStore(t)
	add(t, store, "carry me over")
	path := filepath.Join(t.TempDir(), "x.ahkai")
	want(t, store, newExportCmd(), []string{path}, "1")
	want(t, store, newInfoCmd(), []string{path}, "1")
	other := newCmdTestStore(t)
	want(t, other, newImportCmd(), []string{path, "--dry-run"})
	if count(t, other) != 0 {
		t.Fatal("a dry run imported")
	}
	want(t, other, newImportCmd(), []string{path, "-y"}, "1")
	if count(t, other) != 1 {
		t.Error("nothing was imported")
	}
}

func TestContextCommands(t *testing.T) {
	store := newCmdTestStore(t)
	add(t, store, "invoices live in postgres")
	want(t, store, newPackCmd(), []string{"invoices", "--fence"}, "<stored-memory-", "invoices live in postgres")
	want(t, store, newAutoContextCmd(), []string{"where do invoices live"}, "invoices live in postgres")
	out, err := output(t, store, newAutoContextCmd(), "invoices", "--fence", "-f", "json")
	var got map[string]any
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || got["fenced"] != true {
		t.Errorf("auto-context as JSON = %q, %v", out, err)
	}
}

func TestMaintenanceCommands(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := newCmdTestStore(t)
	want(t, store, newMaintenanceCmd(), []string{"status"}, "stopped", "Last decay:      never")
	want(t, store, newMaintenanceCmd(), []string{"stop"}, "No daemon is running.")
	want(t, store, newMaintenanceCmd(), []string{"tick"}, "Tick complete: decay pruned 0")
	want(t, store, newMaintenanceCmd(), []string{"tick"}, "nothing to do")
	if out, _ := output(t, store, newMaintenanceCmd(), "status"); strings.Contains(out, "Last decay:      never") {
		t.Errorf("status forgot the tick: %q", out)
	}
}

func TestTickSummary(t *testing.T) {
	for _, tc := range []struct {
		res  maintenance.TickResult
		want string
	}{
		{maintenance.TickResult{}, "nothing to do (jobs not due yet)"},
		{maintenance.TickResult{RanPurge: true, Purged: 2, TrashPurged: 1}, "purge removed 2 (+1 past trash retention)"},
		{maintenance.TickResult{RanReflect: true, Reflected: 3, Autolinked: 4, SpoolProcessed: 5},
			"reflect created 3 | auto-link linked 4 | spool filed 5"},
		{maintenance.TickResult{AutolinkErr: errors.New("x"), SpoolErr: errors.New("y")},
			"auto-link FAILED: x | spool FAILED: y"},
	} {
		if got := tickSummary(tc.res); got != tc.want {
			t.Errorf("summary = %q, want %q", got, tc.want)
		}
	}
}

func TestModelIsNeverContactedWithoutConsent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AI_HOUKAI_LLM", "")
	t.Setenv("OPENAI_API_KEY", "test")
	if _, err := (&modelFlags{}).build(100, "something else"); err == nil || !strings.Contains(err.Error(), "something else") {
		t.Errorf("no model: %v", err)
	}
	if _, err := (&modelFlags{spec: "openai:gpt"}).build(100, ""); err == nil {
		t.Error("an external model was accepted without consent")
	}
	if m, err := (&modelFlags{spec: "openai:gpt", acceptExternal: true}).build(100, ""); err != nil || m == nil {
		t.Errorf("with consent: %v", err)
	}
}

// TestRootSkipsTheStoreWhenAsked guards the drain: opening the store early
// would miss what a server still had to write.
func TestRootSkipsTheStoreWhenAsked(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("AI_HOUKAI_CONFIG", "")
	path := filepath.Join(dir, "db", "s")
	for _, args := range [][]string{{"spool", "status"}, {"spool", "drain"}, {"entities", "show"}} {
		root := NewRootCmd()
		root.SetArgs(append([]string{"--store", path}, args...))
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%v opened the store", args)
		}
	}
	root := NewRootCmd()
	root.SetArgs([]string{"--store", path, "list"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("list did not open the store: %v", err)
	}
}

func TestInstallPrintAndVerify(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	for client, part := range map[string]string{"claude-code": "mcpServers", "cursor": "mcpServers", "opencode": "$schema"} {
		want(t, nil, newInstallCmd(), []string{client, "--print"}, part, "ai-houkai-mcp")
	}
	want(t, nil, newInstallCmd(), []string{"--hooks", "--print"}, "SessionStart", "ai-houkai-hook")
	if left, _ := os.ReadDir(home); len(left) != 0 {
		t.Fatalf("--print wrote %v", left)
	}
	if _, err := output(t, nil, newInstallCmd(), "--verify"); err == nil {
		t.Error("--verify passed with nothing installed")
	}
	for _, bin := range []string{"ai-houkai-mcp", "ai-houkai-hook"} {
		if err := os.WriteFile(filepath.Join(home, bin), nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{nil, {"--verify"}, {"--hooks"}, {"--hooks", "--verify"}} {
		want(t, nil, newInstallCmd(), args)
	}
}
