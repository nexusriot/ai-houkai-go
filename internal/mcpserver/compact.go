package mcpserver

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() { registerTools(addCompactJournal) }

func addCompactJournal(s *server.MCPServer, store *memory.MemoryStore) {
	tool := mcp.NewTool("compact_journal",
		mcp.WithDescription("Fold journal history older than keep_days into one snapshot per memory. "+
			"History from then on is kept as it is; older entries can no longer be undone or "+
			"inspected one by one. Returns what was folded."),
		mcp.WithNumber("keep_days", mcp.Description("Keep this many days of history as it is (default: 30)")),
	)
	s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		keep := req.GetFloat("keep_days", 30)
		summary, err := store.CompactJournal(ctx, memory.CompactOpts{KeepDays: &keep})
		if err != nil {
			return errResult(err), nil
		}
		return jsonText(summary), nil
	})
}
