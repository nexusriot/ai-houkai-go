package mcpserver

import (
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func quotaDocument(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "# line " + string(rune('a'+i)) + "\n\nThis is a line of the document, long enough to keep."
	}
	return strings.Join(parts, "\n\n")
}

func TestAFullStoreOverMCP(t *testing.T) {
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.MaxMemories, c.QuotaPolicy = 2, "reject" })
	s := New(store, store.Config().Path, "test")
	if got := callToolObject(t, s, "remember", map[string]any{"text": "one"}); got["stored"] != true {
		t.Fatalf("remember = %v", got)
	}
	callToolObject(t, s, "remember", map[string]any{"text": "two"})
	for name, args := range map[string]map[string]any{
		"remember":      {"text": "three"},
		"remember_many": {"items": []any{map[string]any{"text": "three"}}},
		"ingest":        {"text": quotaDocument(2), "source": "text:a"},
		"checkpoint":    {"items": []any{map[string]any{"text": "a thing that was learned today"}}},
	} {
		got := callToolObject(t, s, name, args)
		if got["stored"] != false || got["code"] != "quota_exceeded" || got["max"] != 2.0 || got["used"] != 2.0 {
			t.Errorf("%s on a full store = %v", name, got)
		}
	}
	stats := callToolObject(t, s, "stats", nil)
	if quota, _ := stats["quota"].(map[string]any); quota["used"] != 2.0 {
		t.Errorf("stats.quota = %v", stats["quota"])
	}
	if links, _ := stats["links"].(map[string]any); links["indexed"] != true {
		t.Errorf("stats.links = %v", stats["links"])
	}
}

func TestAWriteSaysWhatItEvictedOverMCP(t *testing.T) {
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.MaxMemories, c.QuotaPolicy = 2, "decay" })
	s := New(store, store.Config().Path, "test")
	for _, text := range []string{"one", "two"} {
		if got := callToolObject(t, s, "remember", map[string]any{"text": text}); got["evicted"] != nil {
			t.Fatalf("remember = %v", got)
		}
	}
	if got := callToolObject(t, s, "remember", map[string]any{"text": "three"}); got["stored"] != true || got["evicted"] != 2.0 {
		t.Errorf("a write that made room = %v", got)
	}
	got := callToolObject(t, s, "remember_many", map[string]any{"items": []any{
		map[string]any{"text": "four"}, map[string]any{"text": "five"}}})
	if got["stored"] != 2.0 || got["evicted"] != 1.0 {
		t.Errorf("a batch that made room = %v", got)
	}
}

func TestMaintenanceTickReportsIndexAndQuota(t *testing.T) {
	store := newTestStoreWith(t, func(*memory.StoreConfig) {})
	s := New(store, store.Config().Path, "test")
	callToolObject(t, s, "remember", map[string]any{"text": "one"})
	got := callToolObject(t, s, "maintenance_tick", nil)
	for _, key := range []string{"links_indexed", "links_error", "evicted", "quota_error"} {
		if _, has := got[key]; !has {
			t.Errorf("maintenance_tick lacks %q: %v", key, got)
		}
	}
	if got["links_indexed"] != nil || got["evicted"] != 0.0 {
		t.Errorf("an indexed store without a cap: %v", got)
	}
}
