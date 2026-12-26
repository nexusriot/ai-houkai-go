package mcpserver

// Port of the MCP part of upstream's tests/test_rough_input.py, and of the
// metrics/ready tools' share of test_metrics.py and test_doctor.py.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
)

// toolText calls a tool with the arguments as raw JSON and returns its answer
// as text, so a test can send what a client's encoder would not.
func toolText(t *testing.T, s interface {
	HandleMessage(context.Context, json.RawMessage) mcp.JSONRPCMessage
}, name, args string) string {
	t.Helper()
	raw := `{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "` + name + `", "arguments": ` + args + `}}`
	rb, err := json.Marshal(s.HandleMessage(context.Background(), json.RawMessage(raw)))
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rb, &envelope); err != nil || len(envelope.Result.Content) == 0 {
		return string(rb)
	}
	return envelope.Result.Content[0].Text
}

func TestToolsSayWhatIsWrong(t *testing.T) {
	store := newTestStore(t)
	s := New(store, "p", "test")
	for _, c := range []struct{ tool, args, says string }{
		{"recall", `{"query": "x", "min_importance": "nan"}`, "min_importance"},
		{"recall", `{"query": "x", "min_importance": "inf"}`, "min_importance"},
		{"recall_pack", `{"query": "x", "min_importance": "nan"}`, "min_importance"},
		{"recall", `{"query": "x", "since": "nan"}`, "invalid timestamp"},
		{"recall", `{"query": "x", "until": "1e999"}`, "invalid timestamp"},
		{"recall", `{"query": "x", "as_of": "inf"}`, "as_of"},
		{"remember", `{"text": "x", "importance": "nan"}`, "importance"},
		{"remember", `{"text": "x", "ttl_seconds": "inf"}`, "ttl_seconds"},
		{"remember", `{"text": "x", "valid_from": "nan"}`, "valid_from"},
	} {
		got := toolText(t, s, c.tool, c.args)
		var answer map[string]any
		if err := json.Unmarshal([]byte(got), &answer); err != nil || answer["error"] == nil ||
			!strings.Contains(got, c.says) {
			t.Errorf("%s %s: answer %s; want an error naming %q", c.tool, c.args, got, c.says)
		}
	}
	if n, err := store.Count(context.Background()); err != nil || n != 0 {
		t.Errorf("count = %d, %v; nothing may be written", n, err)
	}
}

// Half a character cannot reach the store over MCP: the JSON decoder puts
// U+FFFD in its place, so what is stored is text, and its hash and its vector
// are of that same text. (Upstream's decoder passes the half on, and its store
// refuses it; the HTTP server here refuses it too, having the raw body.)
func TestHalfACharacterArrivesAsText(t *testing.T) {
	store := newTestStore(t)
	s := New(store, "p", "test")
	for _, args := range []string{"{\"text\": \"cut in two \xf0\x9f\"}", `{"text": "cut in two \ud83d"}`} {
		var answer map[string]any
		if err := json.Unmarshal([]byte(toolText(t, s, "remember", args)), &answer); err != nil || answer["stored"] != true {
			t.Fatalf("%s: %v, %v", args, answer, err)
		}
		m, err := store.GetByID(context.Background(), answer["id"].(string))
		if err != nil || !utf8.ValidString(m.Text) || !strings.HasPrefix(m.Text, "cut in two \ufffd") {
			t.Errorf("%s: stored %q, %v", args, m.Text, err)
		}
	}
}

func TestMetricsToolReportsRecallStages(t *testing.T) {
	store := newTestStore(t)
	s := New(store, "p", "test")
	callTool(t, s, "remember", map[string]any{"text": "the depot opens at seven"})
	callToolArray(t, s, "recall", map[string]any{"query": "depot"})
	m := callTool(t, s, "metrics", map[string]any{})
	stages, _ := m["recall_stage_ms"].(map[string]any)
	query, _ := stages["query"].(map[string]any)
	if query["count"] != float64(1) || query["sum"] == nil || query["avg"] == nil || query["max"] == nil {
		t.Errorf("recall_stage_ms = %v", m["recall_stage_ms"])
	}
	if _, ok := m["recall_latency_ms"].(map[string]any)["sum"]; !ok {
		t.Errorf("recall_latency_ms has no sum: %v", m["recall_latency_ms"])
	}
}
