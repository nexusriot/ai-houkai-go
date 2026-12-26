package mcpserver

import (
	"context"
	"fmt"
	"math"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() { registerTools(addFeedback) }

const utilityWeightDoc = "Rank memories by the feedback on them, too (hybrid mode; try 0.05; see `feedback`)"

func round4(f float64) float64 { return math.Round(f*1e4) / 1e4 }

// utilityWeight sets the feedback channel on w, starting from the defaults
// when w is unset.
func utilityWeight(w memory.HybridWeights, utility *float32) memory.HybridWeights {
	if utility == nil {
		return w
	}
	if w == (memory.HybridWeights{}) {
		w = memory.DefaultWeights()
	}
	w.Utility = *utility
	return w
}

func addFeedback(s *server.MCPServer, store *memory.MemoryStore) {
	tool := mcp.NewTool("feedback",
		mcp.WithDescription("Say whether recalled memories helped, once you have used them. "+
			"The evidence fades over months. It changes ranking and decay only where those are "+
			"set to use it (recall's utility_weight). Nothing is removed by feedback alone."),
		mcp.WithArray("ids", mcp.Required(), mcp.Description("The memories, at most 50"),
			mcp.Items(map[string]any{"type": "string"})),
		mcp.WithString("signal", mcp.Required(),
			mcp.Description("helpful | unhelpful | wrong (what it says is not so)")),
		mcp.WithNumber("weight", mcp.Description("0 to 1, for a weaker signal (default: 1)")),
		mcp.WithString("query", mcp.Description("What was asked when they were recalled; kept only by a server configured to (feedback_log_queries)")),
	)
	s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		refuse := func(err error) (*mcp.CallToolResult, error) {
			return jsonText(map[string]any{"ok": false, "error": err.Error()}), nil
		}
		raw, isList := req.GetArguments()["ids"].([]any)
		if !isList {
			return refuse(fmt.Errorf("ids must be a list of ids, not one string"))
		}
		ids := make([]string, len(raw))
		for i, v := range raw {
			id, ok := v.(string)
			if !ok {
				return refuse(fmt.Errorf("ids must be a list of strings"))
			}
			ids[i] = id
		}
		signal := memory.FeedbackSignal(req.GetString("signal", ""))
		opts := memory.FeedbackOpts{Query: req.GetString("query", "")}
		if raw := req.GetArguments()["weight"]; raw != nil {
			w, ok := raw.(float64)
			if !ok {
				return refuse(fmt.Errorf("weight must be a number"))
			}
			opts.Weight = &w
		}
		rated, err := store.Feedback(ctx, ids, signal, opts)
		if memory.IsValidationError(err) {
			return refuse(err)
		}
		if err != nil {
			return errResult(err), nil
		}
		out := memory.FeedbackReport(ids, rated, signal)
		out["ok"] = true
		return jsonText(out), nil
	})
}
