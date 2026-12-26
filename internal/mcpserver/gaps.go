package mcpserver

import (
	"context"
	"errors"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() { registerTools(addGaps) }

// gapRefusal is the {ok: false, error} of a gap tool for what the caller got
// wrong, or nil when err is the store's own failure.
func gapRefusal(err error) *mcp.CallToolResult {
	if memory.IsValidationError(err) || errors.Is(err, memory.ErrNotFound) {
		return jsonText(map[string]any{"ok": false, "error": err.Error()})
	}
	return nil
}

func addGaps(s *server.MCPServer, store *memory.MemoryStore) {
	open := mcp.NewTool("gap_open",
		mcp.WithDescription("Record that you looked for something and memory does not hold it. "+
			"The gap is kept, so the next search for it finds \"this is not known\" instead of "+
			"nothing, and it is closed when the answer arrives (`gap_resolve`). Asking an open one "+
			"again stores nothing and counts as one more asking. Recall first: do not open a gap "+
			"for something memory already answers."),
		mcp.WithString("question", mcp.Required(), mcp.Description("What is not known, as you would ask it")),
		mcp.WithArray("tags", mcp.Description("Topic labels"), stringItems()),
		mcp.WithNumber("importance", mcp.Description("0.0–1.0; omit for the default")),
	)
	s.AddTool(open, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		gap, isNew, err := store.GapOpen(ctx, req.GetString("question", ""),
			req.GetStringSlice("tags", nil), optFloat32(req, "importance"))
		if err != nil {
			if refused := gapRefusal(err); refused != nil {
				return refused, nil
			}
			return errResult(err), nil
		}
		out := memory.GapReport(gap)
		out["ok"], out["new"] = true, isNew
		return jsonText(out), nil
	})

	list := mcp.NewTool("gap_list",
		mcp.WithDescription("List what memory is known not to hold, newest first. A resolved gap "+
			"names the memory that answered it (answered_by)."),
		mcp.WithString("status", mcp.Description("open | resolved | all (default: open)")),
		mcp.WithNumber("limit", mcp.Description("How many to list (default: 50)")),
	)
	s.AddTool(list, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		gaps, err := store.GapList(ctx, req.GetString("status", "open"), req.GetInt("limit", 50))
		if err != nil {
			if refused := gapRefusal(err); refused != nil {
				return refused, nil
			}
			return errResult(err), nil
		}
		state, err := store.GapStatus(ctx)
		if err != nil {
			return errResult(err), nil
		}
		return jsonText(gapListing(gaps, state)), nil
	})

	resolve := mcp.NewTool("gap_resolve",
		mcp.WithDescription("Close a gap: the memory answer_id answers it. Store the answer with "+
			"`remember` first. The gap leaves the working set and points at its answer; `restore` "+
			"reopens it, and it reopens by itself if the answer is forgotten."),
		mcp.WithString("gap_id", mcp.Required(), mcp.Description("The gap")),
		mcp.WithString("answer_id", mcp.Required(), mcp.Description("The memory that answers it")),
	)
	s.AddTool(resolve, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		gap, err := store.GapResolve(ctx, req.GetString("gap_id", ""), req.GetString("answer_id", ""))
		if err != nil {
			if refused := gapRefusal(err); refused != nil {
				return refused, nil
			}
			return errResult(err), nil
		}
		out := memory.GapReport(gap)
		out["ok"] = true
		return jsonText(out), nil
	})
}

// gapListing is {ok, gaps: [...], open, resolved, ...}: the gaps and the state.
func gapListing(gaps []memory.Memory, state memory.GapStatus) map[string]any {
	reports := make([]map[string]any, len(gaps))
	for i, g := range gaps {
		reports[i] = memory.GapReport(g)
	}
	return map[string]any{
		"ok": true, "gaps": reports, "open": state.Open, "resolved": state.Resolved,
		"auto_resolve": state.AutoResolve, "threshold": state.Threshold,
		"auto_open": state.AutoOpen, "miss": state.Miss, "auto_opened": state.AutoOpened,
	}
}
