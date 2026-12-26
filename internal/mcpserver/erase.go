package mcpserver

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() { registerTools(addEraseScope) }

func addEraseScope(s *server.MCPServer, store *memory.MemoryStore) {
	tool := mcp.NewTool("erase_scope",
		mcp.WithDescription("Erase everything written for one owner, agent or session, from every "+
			"file the store keeps: memories, trash, journal history. Irreversible. "+
			"Without apply it only counts what would go. Guarded: applying needs "+
			`confirm="ERASE". Returns a receipt; "complete" is false when something `+
			`could not be cleaned, and "residue" names the files. Best-effort: backups `+
			"and archives made earlier are not touched. Needs a server that is not "+
			"itself bound to a scope."),
		mcp.WithString("owner_id", mcp.Description("Erase this owner's memories")),
		mcp.WithString("agent_id", mcp.Description("… of this agent")),
		mcp.WithString("session_id", mcp.Description("… of this session")),
		mcp.WithBoolean("apply", mcp.Description("Erase; without it, only count (default: false)")),
		mcp.WithString("confirm", mcp.Description(`Must be exactly "ERASE" to apply`)),
	)
	s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		apply := req.GetBool("apply", false)
		if apply && req.GetString("confirm", "") != memory.EraseConfirm {
			return jsonText(map[string]any{"applied": false, "error": `refusing to erase: pass confirm="ERASE"`}), nil
		}
		receipt, err := store.EraseScope(ctx, memory.Scope{
			OwnerID:   req.GetString("owner_id", ""),
			AgentID:   req.GetString("agent_id", ""),
			SessionID: req.GetString("session_id", ""),
		}, memory.EraseOpts{Apply: apply})
		if err != nil {
			return errResult(err), nil
		}
		return jsonText(receipt), nil
	})
}
