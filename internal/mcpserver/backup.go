package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() { registerTools(addBackup) }

// nilIfEmpty is s, or JSON null for "".
func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// addBackup registers the backup tool. There is no tool to restore one:
// restoring replaces the files under this very server, so it is left to the
// library and the CLI.
func addBackup(s *server.MCPServer, store *memory.MemoryStore) {
	tool := mcp.NewTool("backup",
		mcp.WithDescription("Back up the whole store: all collections, the journal, the trash and "+
			"everything else needed to bring it back with `houkai backup restore`."),
		mcp.WithString("path", mcp.Description("A directory on the server to put it in, or a name ending in "+
			".ahkbak (.ahkbak.tar with tar=true). Default: "+memory.DefaultBackupDir)),
		mcp.WithBoolean("tar", mcp.Description("Write one .ahkbak.tar file instead of a directory")),
	)
	s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path := req.GetString("path", "")
		if path == "" {
			path = memory.DefaultBackupDir
		}
		summary, err := store.Backup(ctx, path, memory.BackupOpts{Tar: req.GetBool("tar", false)})
		if err != nil {
			return jsonText(map[string]any{"ok": false, "error": err.Error()}), nil
		}
		out := map[string]any{"ok": true}
		raw, _ := json.Marshal(summary)
		_ = json.Unmarshal(raw, &out)
		return jsonText(out), nil
	})
}
