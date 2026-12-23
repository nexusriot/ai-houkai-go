package installer

// Claude Code installer for the AI-Houkai MCP server.
//
// Registers `ai-houkai-mcp` under `mcpServers` where Claude Code reads MCP
// servers from: ~/.claude.json for the user scope, or a project-level
// .mcp.json. It does NOT read them from ~/.claude/settings.json, so a block
// written there is silently ignored.
//
// ~/.claude.json also holds Claude Code's own state, so the merge is strict:
// a file that does not parse is left alone and reported.

import (
	"fmt"
	"os"
	"path/filepath"
)

// ClaudeCodeInstaller patches ~/.claude.json (or a project .mcp.json) to
// register the MCP server.
type ClaudeCodeInstaller struct {
	MemoryPath   string
	Collection   string
	SettingsPath string
	ServerName   string
	ExtraEnv     map[string]string
	BinaryPath   string // path to ai-houkai-mcp binary; defaults to ResolveMCPCommand()

	// HooksPath is the settings.json the hooks go in: hooks, unlike MCP
	// servers, do live there.
	HooksPath      string
	HookBinaryPath string // path to ai-houkai-hook; defaults to ResolveHookCommand()
}

func DefaultInstaller() ClaudeCodeInstaller {
	home, _ := os.UserHomeDir()
	return ClaudeCodeInstaller{
		MemoryPath:   filepath.Join(home, ".ai_houkai", ".chroma"),
		Collection:   "ai_houkai",
		SettingsPath: filepath.Join(home, ".claude.json"),
		ServerName:   "ai-houkai",
		BinaryPath:   "ai-houkai-mcp",
		HooksPath:    filepath.Join(home, ".claude", "settings.json"),
	}
}

func (i ClaudeCodeInstaller) buildMCPBlock() map[string]any {
	return map[string]any{
		"command": mcpCommand(i.BinaryPath),
		"args":    []string{},
		"env":     serverEnv(i.MemoryPath, i.Collection, i.ExtraEnv),
	}
}

// Install writes / merges the MCP server entry into the config file.
func (i ClaudeCodeInstaller) Install() (string, error) {
	return mergeServerBlock(i.SettingsPath, "mcpServers", i.ServerName,
		i.buildMCPBlock(), nil)
}

// Verify returns true if the server entry exists in the config file.
func (i ClaudeCodeInstaller) Verify() bool {
	return hasServer(i.SettingsPath, "mcpServers", i.ServerName)
}

// RegisteredCommand is the program the config file starts, "" when none.
func (i ClaudeCodeInstaller) RegisteredCommand() string {
	return registeredCommand(i.SettingsPath, "mcpServers", i.ServerName)
}

// PrintConfig prints the MCP block for manual inspection.
func (i ClaudeCodeInstaller) PrintConfig() {
	fmt.Println(printJSONBlock(map[string]any{
		"mcpServers": map[string]any{i.ServerName: i.buildMCPBlock()},
	}))
}

// ClaudeMDSnippet returns a CLAUDE.md snippet for memory usage instructions.
// It wraps the same client-agnostic MemoryGuide the Cursor and OpenCode
// snippets do — the hand-written variant it replaced listed four tools out of
// forty-one and had drifted from every other copy.
func ClaudeMDSnippet() string {
	return "## Memory (AI-Houkai MCP)\n\n" + MemoryGuide
}

// ClaudeMDHooksSnippet is ClaudeMDSnippet for an install with session hooks.
func ClaudeMDHooksSnippet() string {
	return "## Memory (AI-Houkai MCP)\n\n" + MemoryGuideHooks
}
