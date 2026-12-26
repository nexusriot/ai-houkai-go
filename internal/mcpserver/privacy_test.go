package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const pvEmail = "zq.canary+77@example.org"

func TestPIIScanTool(t *testing.T) {
	store := newTestStore(t)
	s := New(store, "/p", "test")
	stored := callToolObject(t, s, "remember", map[string]any{"text": "mail " + pvEmail})
	callToolObject(t, s, "remember", map[string]any{"text": "card 4111 1111 1111 1111"})
	report := callToolObject(t, s, "pii_scan", map[string]any{})
	if report["mode"] != "off" || report["scanned"] != 2.0 || report["with_pii"] != 2.0 || report["truncated"] != false {
		t.Fatalf("report = %v", report)
	}
	body, _ := json.Marshal(report)
	if strings.Contains(string(body), pvEmail) || !strings.Contains(string(body), stored["id"].(string)) {
		t.Errorf("ids and kinds, never a value: %s", body)
	}
	short := callToolObject(t, s, "pii_scan", map[string]any{"limit": 1})
	if len(short["memories"].([]any)) != 1 || short["truncated"] != true {
		t.Errorf("limit: %v", short)
	}
	if bad := callToolObject(t, s, "pii_scan", map[string]any{"limit": -1}); bad["error"] == nil {
		t.Errorf("a limit below zero: %v", bad)
	}
}

func TestPIIScanIsAReadOfTheFullProfile(t *testing.T) {
	store := newTestStore(t)
	tool, ok := listTools(t, store)["pii_scan"]
	if !ok {
		t.Fatal("not offered")
	}
	a := tool.Annotations
	if a.ReadOnlyHint == nil || !*a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint ||
		a.IdempotentHint == nil || !*a.IdempotentHint || a.OpenWorldHint == nil || *a.OpenWorldHint {
		t.Errorf("annotations = %+v", a)
	}
	store.EnterReadOnly()
	if _, ok := listTools(t, store)["pii_scan"]; !ok {
		t.Error("a read-only server does not offer it")
	}
	for _, profile := range []string{"core", "standard"} {
		s := New(store, "/p", "test", WithProfile(profile))
		if got := callTool(t, s, "pii_scan", nil); got["error"] == nil {
			t.Errorf("%s offers it: %v", profile, got)
		}
	}
}

func TestARedactingServerStoresPlaceholders(t *testing.T) {
	store := newTestStoreWith(t, func(c *memory.StoreConfig) { c.Privacy = "redact" })
	s := New(store, store.Config().Path, "test")
	id := callToolObject(t, s, "remember", map[string]any{"text": "mail " + pvEmail})["id"]
	stored := callToolObject(t, s, "get", map[string]any{"memory_id": id})
	if body, _ := json.Marshal(stored); strings.Contains(string(body), pvEmail) || !strings.Contains(string(body), "[REDACTED:email]") {
		t.Errorf("stored = %s", body)
	}
	if report := callToolObject(t, s, "pii_scan", map[string]any{}); report["with_pii"] != 0.0 || report["mode"] != "redact" {
		t.Errorf("report = %v", report)
	}
}
