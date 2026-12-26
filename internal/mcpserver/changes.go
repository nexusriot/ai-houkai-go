package mcpserver

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const changesMaxLimit = 5000

func init() { registerTools(addChanges) }

func addChanges(s *server.MCPServer, store *memory.MemoryStore) {
	tool := mcp.NewTool("changes",
		mcp.WithDescription("What changed in the store after journal number `since`, oldest first. "+
			"For keeping a copy or a cache up to date: call again with the returned `next`. Each change "+
			"has a `kind`: upsert (fetch that id again), delete, link (its edges changed), signal "+
			"(informational) or reset. When the page's `reset` is true, list everything again and carry "+
			"on from `next`."),
		mcp.WithNumber("since", mcp.Description("Journal number to start after (default: 0)")),
		mcp.WithNumber("limit", mcp.Description("Most changes to return (default: 500, at most 5000)")),
		mcp.WithString("include", mcp.Description(
			`"ids" (default), "after" (adds the new state) or "full" (both sides)`)),
	)
	s.AddTool(tool, func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		page, err := store.Changes(int64(req.GetInt("since", 0)),
			min(req.GetInt("limit", 500), changesMaxLimit), req.GetString("include", "ids"))
		if err != nil {
			return errResult(err), nil
		}
		return jsonText(page), nil
	})
}

// seqArg reads the journal number of a tool call; given is false when there
// is none.
func seqArg(req mcp.CallToolRequest) (seq int64, given bool) {
	v, ok := req.GetArguments()["seq"].(float64)
	return int64(v), ok
}
