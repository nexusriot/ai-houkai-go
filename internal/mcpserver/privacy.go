package mcpserver

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() { registerTools(addPIIScan) }

func addPIIScan(s *server.MCPServer, store *memory.MemoryStore) {
	tool := mcp.NewTool("pii_scan",
		mcp.WithDescription("Which memories hold personal data (emails, phone and card numbers, "+
			"IBANs, credentials). Read-only. Returns ids and kinds, never a value."),
		mcp.WithNumber("limit", mcp.Description("Most memories to list (default: 50)")),
	)
	s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		report, err := store.PIIScan(ctx, req.GetInt("limit", 50), nil)
		if err != nil {
			return errResult(err), nil
		}
		return jsonText(report), nil
	})
}
