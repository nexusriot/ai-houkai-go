package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestMCPFeedAndUndoByNumber(t *testing.T) {
	store := newJournaledStore(t)
	mem, _, _, err := store.Remember(context.Background(), "over mcp", memory.RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(store, "/store", "test")
	page := callTool(t, s, "changes", map[string]any{})
	first := page["changes"].([]any)[0].(map[string]any)
	if first["id"] != mem.ID || first["kind"] != "upsert" || first["seq"] != 1.0 {
		t.Fatalf("change = %v", first)
	}
	if _, has := first["after"]; has || page["next"] != 1.0 || page["head"] != 1.0 || page["reset"] != false {
		t.Fatalf("page = %v", page)
	}
	after := callTool(t, s, "changes", map[string]any{"include": "after"})
	if after["changes"].([]any)[0].(map[string]any)["after"].(map[string]any)["text"] != "over mcp" {
		t.Fatalf("include=after: %v", after)
	}

	var req mcp.CallToolRequest
	res, err := journalTailHandler(store)(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var tail []map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].(mcp.TextContent).Text), &tail); err != nil || tail[0]["seq"] != 1.0 {
		t.Fatalf("journal_tail = %v %v", tail, err)
	}

	if undone := callTool(t, s, "undo", map[string]any{"seq": float64(1)}); undone["ok"] != true || undone["seq"] != 1.0 {
		t.Fatalf("undo = %v", undone)
	}
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "undo", "arguments": map[string]any{"seq": float64(50)}}})
	out, _ := json.Marshal(s.HandleMessage(context.Background(), raw))
	if !strings.Contains(string(out), "no journal entry with seq=50") {
		t.Fatalf("undo of a number never given out: %s", out)
	}
	raw, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "changes", "arguments": map[string]any{"include": "all"}}})
	out, _ = json.Marshal(s.HandleMessage(context.Background(), raw))
	if !strings.Contains(string(out), "include must be one of ids, after, full") {
		t.Fatalf("bad include: %s", out)
	}
}
