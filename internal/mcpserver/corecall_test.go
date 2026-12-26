package mcpserver

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

func newTestStoreWith(t *testing.T, mod func(*memory.StoreConfig)) *memory.MemoryStore {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "s")
	backend, err := vector.NewChromem(path, "test", 16)
	if err != nil {
		t.Fatalf("NewChromem: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(path, "test")
	mod(&cfg)
	return memory.NewMemoryStore(backend, &hashEmbedder{dim: 16}, cfg)
}

// callToolObject invokes a tool whose payload is a JSON object.
func callToolObject(t *testing.T, s interface {
	HandleMessage(context.Context, json.RawMessage) mcp.JSONRPCMessage
}, name string, args map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	rb, _ := json.Marshal(s.HandleMessage(context.Background(), raw))
	var envelope struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rb, &envelope); err != nil || len(envelope.Result.Content) == 0 {
		t.Fatalf("tool %s: %v in %s", name, err, rb)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(envelope.Result.Content[0].Text), &out); err != nil {
		t.Fatalf("tool %s returned %q: %v", name, envelope.Result.Content[0].Text, err)
	}
	return out
}

func TestSuggestLinksFromUse(t *testing.T) {
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.Corecall = true })
	s := New(store, store.Config().Path, "test")
	for _, text := range []string{"memory number 0 about topic 0", "memory number 1 about topic 1", "memory number 2 about topic 2"} {
		callToolObject(t, s, "remember", map[string]any{"text": text})
	}
	for range 3 {
		callToolArray(t, s, "recall", map[string]any{"query": "memory", "k": 3})
	}
	plan := callToolObject(t, s, "suggest_links", map[string]any{"basis": "corecall"})
	if links, _ := plan["links"].([]any); plan["kind"] != "corecall" || len(links) != 3 {
		t.Fatalf("plan = %v", plan)
	}
	if few := callToolObject(t, s, "suggest_links", map[string]any{"basis": "corecall", "min_count": 4}); len(few["links"].([]any)) != 0 {
		t.Fatalf("min_count: %v", few)
	}
	if res := callToolObject(t, s, "apply_links", map[string]any{"plan": plan}); res["applied"] != 3.0 || res["skipped"] != 0.0 {
		t.Fatalf("apply = %v", res)
	}
	if bad := callToolObject(t, s, "suggest_links", map[string]any{"basis": "vibes"}); bad["error"] == nil {
		t.Fatalf("a bad basis: %v", bad)
	}
	if byName := callToolObject(t, s, "suggest_links", map[string]any{}); byName["kind"] != "autolinks" {
		t.Fatalf("default basis: %v", byName)
	}
}

func TestRecallPackSurfacesConflicts(t *testing.T) {
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.ConflictThreshold = -1 })
	s := New(store, store.Config().Path, "test")
	callToolObject(t, s, "remember", map[string]any{"text": "We deploy on Fridays."})
	callToolObject(t, s, "remember", map[string]any{"text": "We do not deploy on Fridays."})
	plain := callToolObject(t, s, "recall_pack", map[string]any{"query": "deploy", "touch": false})
	if _, has := plain["conflicts"]; has {
		t.Fatalf("a response says something about conflicts unasked: %v", plain)
	}
	pack := callToolObject(t, s, "recall_pack", map[string]any{"query": "deploy", "touch": false, "surface_conflicts": true})
	found, _ := pack["conflicts"].([]any)
	if len(found) != 1 || pack["conflicts_noted"] != 1.0 || found[0].(map[string]any)["reason"] != "negation_diff" {
		t.Fatalf("pack = %v", pack)
	}
	if text := pack["text"].(string); !strings.HasPrefix(text, plain["text"].(string)) || !strings.Contains(text, "- (conflict) ") {
		t.Fatalf("text = %q", text)
	}
	auto := callToolObject(t, s, "auto_context", map[string]any{"task": "deploy on Fridays", "surface_conflicts": true})
	if _, has := auto["conflicts"]; has {
		t.Fatalf("auto_context offers it: %v", auto)
	}
}
