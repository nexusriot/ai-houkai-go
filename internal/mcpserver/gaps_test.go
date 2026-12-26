package mcpserver

import (
	"context"
	"reflect"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const gapQuestion = "where does the staging cluster run"

func TestGapTools(t *testing.T) {
	store := newTestStore(t)
	s := New(store, "/p", "test")
	opened := callTool(t, s, "gap_open", map[string]any{"question": gapQuestion, "tags": []string{"infra"}})
	if opened["ok"] != true || opened["new"] != true || opened["status"] != "open" ||
		!reflect.DeepEqual(opened["tags"], []any{"infra"}) || opened["asked"] != 1.0 {
		t.Fatalf("gap_open = %v", opened)
	}
	if again := callTool(t, s, "gap_open", map[string]any{"question": gapQuestion}); again["new"] != false || again["id"] != opened["id"] {
		t.Errorf("asked again = %v", again)
	}
	if blank := callTool(t, s, "gap_open", map[string]any{"question": "  "}); blank["ok"] != false || blank["error"] == nil {
		t.Errorf("a blank question = %v", blank)
	}
	listed := callTool(t, s, "gap_list", nil)
	gaps, _ := listed["gaps"].([]any)
	if first, _ := gaps[0].(map[string]any); len(gaps) != 1 || first["id"] != opened["id"] || listed["open"] != 1.0 ||
		listed["auto_resolve"] != false || listed["threshold"] != nil {
		t.Fatalf("gap_list = %v", listed)
	}
	if auto, _ := listed["auto_opened"].(map[string]any); auto["open"] != 0.0 || auto["resolved"] != 0.0 || listed["auto_open"] != false {
		t.Errorf("gap_list = %v", listed)
	}
	if bad := callTool(t, s, "gap_list", map[string]any{"status": "closed"}); bad["ok"] != false {
		t.Errorf("status closed = %v", bad)
	}
	answer := callTool(t, s, "remember", map[string]any{"text": "it runs in Frankfurt"})["id"]
	want := map[string]any{"ok": false, "error": "no gap 'nobody'"}
	if got := callTool(t, s, "gap_resolve", map[string]any{"gap_id": "nobody", "answer_id": answer}); !reflect.DeepEqual(got, want) {
		t.Errorf("an unknown gap = %v", got)
	}
	closed := callTool(t, s, "gap_resolve", map[string]any{"gap_id": opened["id"], "answer_id": answer})
	if closed["ok"] != true || closed["answered_by"] != answer || closed["status"] != "resolved" {
		t.Fatalf("gap_resolve = %v", closed)
	}
	if left, _ := callTool(t, s, "gap_list", nil)["gaps"].([]any); len(left) != 0 {
		t.Errorf("open after closing = %v", left)
	}
	if done := callTool(t, s, "gap_list", map[string]any{"status": "resolved"}); done["resolved"] != 1.0 {
		t.Errorf("resolved = %v", done)
	}
}

func TestGapToolsAndTheGate(t *testing.T) {
	store := newTestStore(t)
	store.EnterReadOnly()
	offered := listTools(t, store)
	if _, ok := offered["gap_list"]; !ok {
		t.Error("a read-only server does not offer gap_list")
	}
	for _, name := range []string{"gap_open", "gap_resolve"} {
		if _, ok := offered[name]; ok {
			t.Errorf("a read-only server offers %s", name)
		}
	}
	core := listTools(t, newTestStore(t), WithProfile("core"))
	for _, name := range []string{"gap_open", "gap_list", "gap_resolve"} {
		if _, ok := core[name]; ok {
			t.Errorf("the core profile offers %s", name)
		}
	}
}

func TestARecallThatFindsNothingOpensAGap(t *testing.T) {
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.GapOnMiss = memory.GapMiss })
	s := New(store, store.Config().Path, "test")
	open := func() int {
		t.Helper()
		gaps, err := store.GapList(context.Background(), "open", 50)
		if err != nil {
			t.Fatal(err)
		}
		return len(gaps)
	}
	callToolArray(t, s, "recall", map[string]any{"query": gapQuestion, "touch": false})
	callToolArray(t, s, "recall", map[string]any{"query": gapQuestion, "tag": "infra"})
	callTool(t, s, "recall_pack", map[string]any{"query": gapQuestion, "source": "docs"})
	callTool(t, s, "auto_context", map[string]any{"task": gapQuestion})
	if n := open(); n != 0 {
		t.Fatalf("%d gap(s) opened by a silent, a narrowed read or a task", n)
	}
	callToolArray(t, s, "recall", map[string]any{"query": gapQuestion})
	listed := callTool(t, s, "gap_list", nil)
	if auto, _ := listed["auto_opened"].(map[string]any); open() != 1 || auto["open"] != 1.0 || listed["miss"] != memory.GapMiss {
		t.Errorf("gap_list = %v", listed)
	}
}
