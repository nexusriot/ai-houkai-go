package mcpserver

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestFeedbackTool(t *testing.T) {
	store := newTestStore(t)
	s := New(store, "/p", "test")
	m, _, _, err := store.Remember(context.Background(), "asked about", memory.RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}

	res := callTool(t, s, "feedback", map[string]any{"ids": []string{m.ID, "nobody"}, "signal": "wrong"})
	unknown, _ := res["unknown"].([]any)
	hint, _ := res["hint"].(string)
	if res["ok"] != true || len(unknown) != 1 || unknown[0] != "nobody" || !strings.Contains(hint, "supersede") {
		t.Fatalf("feedback = %v", res)
	}
	rated, _ := res["rated"].([]any)
	if first, _ := rated[0].(map[string]any); len(rated) != 1 || first["id"] != m.ID || first["utility"] != 0.2 {
		t.Fatalf("rated = %v", res["rated"])
	}

	for name, args := range map[string]map[string]any{
		"signal":     {"ids": []string{m.ID}, "signal": "meh"},
		"one string": {"ids": m.ID, "signal": "helpful"},
		"not ids":    {"ids": []any{m.ID, 7}, "signal": "helpful"},
		"weight":     {"ids": []string{m.ID}, "signal": "helpful", "weight": "heavy"},
	} {
		// The signal is refused by the store, the shapes by the argument check before it.
		if got := callTool(t, s, "feedback", args); got["ok"] == true || got["error"] == nil {
			t.Errorf("%s: %v", name, got)
		}
	}

	stats := callTool(t, s, "stats", nil)
	if fb, _ := stats["feedback"].(map[string]any); fb["rated"] != 1.0 || fb["mean_utility"] != 0.2 {
		t.Errorf("stats feedback = %v", stats["feedback"])
	}
	if got := callTool(t, s, "get", map[string]any{"memory_id": m.ID}); got["utility"] != 0.2 {
		t.Errorf("get = %v", got)
	}

	score := func(args map[string]any) float64 {
		args["query"], args["mode"] = "asked about", "hybrid"
		hits := callToolArray(t, s, "recall", args)
		if len(hits) != 1 {
			t.Fatalf("recall %v = %v", args, hits)
		}
		return hits[0]["score"].(float64)
	}
	plain, lowered := score(map[string]any{}), score(map[string]any{"utility_weight": 0.5})
	if math.Abs(lowered-(plain-0.3)) > 0.01 {
		t.Errorf("score %v without the weight, %v with it", plain, lowered)
	}
	if pack := callTool(t, s, "recall_pack", map[string]any{"query": "asked about", "utility_weight": 0.05}); pack["items"] == nil {
		t.Errorf("recall_pack = %v", pack)
	}
	auto := callTool(t, s, "auto_context", map[string]any{"task": "asked about", "utility_weight": 0.05})
	if items, _ := auto["items"].([]any); len(items) == 0 {
		t.Errorf("auto_context = %v", auto)
	}
}

func TestFeedbackToolIsNotOfferedReadOnly(t *testing.T) {
	store := newTestStore(t)
	store.EnterReadOnly()
	if _, offered := listTools(t, store)["feedback"]; offered {
		t.Fatal("a read-only server offers feedback")
	}
	if _, offered := listTools(t, newTestStore(t), WithProfile("core"))["feedback"]; offered {
		t.Fatal("the core profile offers feedback")
	}
	tool, offered := listTools(t, newTestStore(t), WithProfile("standard"))["feedback"]
	if !offered || tool.Annotations.ReadOnlyHint == nil || *tool.Annotations.ReadOnlyHint {
		t.Fatalf("standard: offered %v, annotations %+v", offered, tool.Annotations)
	}
}
