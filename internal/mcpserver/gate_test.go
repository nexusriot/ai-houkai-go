package mcpserver

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func listTools(t *testing.T, store *memory.MemoryStore, opts ...Option) map[string]mcp.Tool {
	t.Helper()
	s := New(store, "/p", "test", opts...)
	raw, err := json.Marshal(s.HandleMessage(context.Background(),
		json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Result struct {
			Tools []mcp.Tool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	out := map[string]mcp.Tool{}
	for _, tool := range reply.Result.Tools {
		out[tool.Name] = tool
	}
	return out
}

func TestProfilesNest(t *testing.T) {
	store := newTestStore(t)
	core := listTools(t, store, WithProfile("core"))
	standard := listTools(t, store, WithProfile("standard"))
	full := listTools(t, store)
	if len(core) != 13 || len(full) != len(capabilities.Names()) {
		t.Errorf("core offers %d tools, full %d", len(core), len(full))
	}
	if !(len(core) < len(standard) && len(standard) < len(full)) {
		t.Errorf("sizes %d, %d, %d do not grow", len(core), len(standard), len(full))
	}
	for name := range core {
		if _, ok := standard[name]; !ok {
			t.Errorf("%s is in core but not in standard", name)
		}
	}
	size := func(tools map[string]mcp.Tool) int {
		b, _ := json.Marshal(tools)
		return len(b)
	}
	if share := float64(size(core)) / float64(size(full)); share > 0.35 {
		t.Errorf("core costs %.0f%% of full, want at most 35%%", share*100)
	}
}

func TestToolsMatchTheirCapabilities(t *testing.T) {
	full := listTools(t, newTestStore(t))
	for _, name := range capabilities.Names() {
		c, _ := capabilities.For(name)
		tool := full[name]
		if tool.Annotations.ReadOnlyHint == nil || *tool.Annotations.ReadOnlyHint != c.ReadOnly() {
			t.Errorf("%s: readOnlyHint = %v", name, tool.Annotations.ReadOnlyHint)
		}
		for _, p := range c.CoreParams {
			if _, ok := tool.InputSchema.Properties[p]; !ok {
				t.Errorf("%s has no parameter %q", name, p)
			}
		}
		if len(c.CoreParams) == 0 {
			continue
		}
		for _, p := range tool.InputSchema.Required {
			if !slices.Contains(c.CoreParams, p) {
				t.Errorf("%s: core hides the required parameter %q", name, p)
			}
		}
	}
}

func TestReadOnlyServer(t *testing.T) {
	store := newTestStore(t)
	store.EnterReadOnly()
	offered := listTools(t, store)
	for name := range offered {
		if c, _ := capabilities.For(name); !c.ReadOnly() {
			t.Errorf("a read-only server offers %s", name)
		}
	}
	s := New(store, "/p", "test")
	if got := callTool(t, s, "remember", map[string]any{"text": "x"}); got["code"] != "read_only" {
		t.Errorf("remember = %v", got)
	}
	if got := callTool(t, s, "recall_pack", map[string]any{"query": "x"}); got["code"] != nil {
		t.Errorf("recall_pack = %v", got)
	}
}

func TestCoreAcceptsHiddenParameters(t *testing.T) {
	store := newTestStore(t)
	core := listTools(t, store, WithProfile("core"))
	if _, shown := core["remember"].InputSchema.Properties["polarity"]; shown {
		t.Fatal("pick another parameter: core shows polarity")
	}
	got := callTool(t, New(store, "/p", "test", WithProfile("core")), "remember",
		map[string]any{"text": "keep this in mind", "polarity": -1})
	id, _ := got["id"].(string)
	m, err := store.GetByID(context.Background(), id)
	if err != nil || m.Polarity != -1 {
		t.Errorf("stored %+v, %v; want polarity -1", m, err)
	}
}

func TestFactTools(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	assert := func(object string) map[string]any {
		return callTool(t, s, "fact_assert", map[string]any{"subject": "api", "predicate": "owner", "object": object})
	}
	if got := assert("Ana"); got["action"] != "created" {
		t.Fatalf("first = %v", got)
	}
	if got := assert("Ana"); got["action"] != "unchanged" {
		t.Errorf("again = %v", got)
	}
	got := callTool(t, s, "fact_query", map[string]any{"subject": "api"})
	if active, _ := got["active"].([]any); len(active) != 1 {
		t.Errorf("query = %v", got)
	}
	callTool(t, s, "fact_retract", map[string]any{"subject": "api", "predicate": "owner"})
	got = callTool(t, s, "fact_query", map[string]any{"subject": "api"})
	if active, _ := got["active"].([]any); len(active) != 0 {
		t.Errorf("after retracting = %v", got)
	}
}

func TestCheckpointTool(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	got := callTool(t, s, "checkpoint", map[string]any{
		"items": []any{map[string]any{"text": "redis holds the sessions"},
			map[string]any{"text": "x", "bogus": 1}},
		"diary": map[string]any{"agent": "me", "entry": "wrapped up"}})
	errs, _ := got["errors"].([]any)
	if got["added"] != 1.0 || len(errs) != 1 || got["diary_id"] == nil {
		t.Errorf("checkpoint = %v", got)
	}
	if entries := callToolArray(t, s, "diary_read", map[string]any{"agent": "me"}); len(entries) != 1 {
		t.Errorf("diary = %v", entries)
	}
}

func TestSourceTools(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	args := map[string]any{"text": "A paragraph long enough to be kept as a chunk.", "source": "text:a"}
	if got := callTool(t, s, "ingest", args); got["added"] != 1.0 {
		t.Fatalf("ingest = %v", got)
	}
	if got := callTool(t, s, "ingest", args); got["status"] != "unchanged" {
		t.Errorf("again = %v", got)
	}
	if got := callToolArray(t, s, "list_sources", nil); len(got) != 1 {
		t.Errorf("sources = %v", got)
	}
	if got := callTool(t, s, "forget_source", map[string]any{"source": "text:a"}); got["would_remove"] != 1.0 {
		t.Errorf("a dry run is the default; got %v", got)
	}
	got := callTool(t, s, "forget_source", map[string]any{"source": "text:a", "dry_run": false})
	if got["removed"] != 1.0 {
		t.Errorf("forget = %v", got)
	}
}
