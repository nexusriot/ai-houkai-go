package installer

// Cursor installer for the AI-Houkai MCP server.
//
// Registers `ai-houkai-mcp` in Cursor's MCP config so the editor's agent
// gains a persistent memory. Cursor uses the same `mcpServers` schema as
// Claude Desktop / Claude Code, but reads it from a different file:
//
//	~/.cursor/mcp.json            global (all projects)
//	<project>/.cursor/mcp.json    project-scoped
//
// Its lifecycle hooks are listed in a hooks.json beside that file.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// CursorProjectConfigPath is the project-scoped Cursor MCP config location.
const CursorProjectConfigPath = ".cursor/mcp.json"

// CursorRuleSnippet is the .cursor/rules/*.mdc content — Markdown with a
// small YAML frontmatter. `alwaysApply: true` keeps the rule in context
// every request.
const CursorRuleSnippet = cursorRuleHead + MemoryGuide

const cursorRuleHead = `---
description: AI-Houkai persistent memory — when and how to use the MCP tools
alwaysApply: true
---

# Memory (AI-Houkai MCP)

`

// CursorRuleHooksSnippet is CursorRuleSnippet for a Cursor whose hooks save
// the session by themselves.
const CursorRuleHooksSnippet = cursorRuleHead + MemoryGuideHooks

// CursorProjectHooksPath is the project-scoped hooks.json location.
var CursorProjectHooksPath = filepath.Join(".cursor", "hooks.json")

// cursorHookEvents are Cursor's events, under the names it gives them.
var cursorHookEvents = []hookEvent{
	{"beforeSubmitPrompt", "prompt", 5},
	{"stop", "stop", 10},
	{"sessionEnd", "session-end", 10},
	{"preCompact", "pre-compact", 30},
	{"sessionStart", "session-start", 5},
}

// CursorInstaller registers the AI-Houkai MCP server with Cursor.
type CursorInstaller struct {
	MemoryPath   string
	Collection   string
	SettingsPath string
	ServerName   string
	BinaryPath   string // path to ai-houkai-mcp; defaults to ResolveMCPCommand()
	ExtraEnv     map[string]string
	// HooksPath is the hooks.json the lifecycle hooks are written to.
	HooksPath string
	// HookBinaryPath is the path to ai-houkai-hook; defaults to ResolveHookCommand().
	HookBinaryPath string
}

// DefaultCursorInstaller targets the global ~/.cursor/mcp.json.
func DefaultCursorInstaller() CursorInstaller {
	home, _ := os.UserHomeDir()
	return CursorInstaller{
		MemoryPath:   filepath.Join(home, ".ai_houkai", ".chroma"),
		Collection:   "cursor",
		SettingsPath: filepath.Join(home, ".cursor", "mcp.json"),
		ServerName:   "ai-houkai",
		HooksPath:    filepath.Join(home, ".cursor", "hooks.json"),
	}
}

func (i CursorInstaller) buildMCPBlock() map[string]any {
	return map[string]any{
		"command": mcpCommand(i.BinaryPath),
		"env":     serverEnv(i.MemoryPath, i.Collection, i.ExtraEnv),
	}
}

// Install patches Cursor's mcp.json with the MCP server block and returns
// the written path.
func (i CursorInstaller) Install() (string, error) {
	return mergeServerBlock(i.SettingsPath, "mcpServers", i.ServerName,
		i.buildMCPBlock(), nil)
}

// Verify returns true if the server entry exists in Cursor's mcp.json.
func (i CursorInstaller) Verify() bool {
	return hasServer(i.SettingsPath, "mcpServers", i.ServerName)
}

// RegisteredCommand is the program the config file starts, "" when none.
func (i CursorInstaller) RegisteredCommand() string {
	return registeredCommand(i.SettingsPath, "mcpServers", i.ServerName)
}

// PrintConfig prints the MCP block for manual pasting.
func (i CursorInstaller) PrintConfig() {
	printPasteBlock(i.SettingsPath,
		map[string]any{"mcpServers": map[string]any{i.ServerName: i.buildMCPBlock()}},
		fmt.Sprintf("Then reload Cursor and open Settings → MCP to confirm %q is listed.", i.ServerName))
}

type cursorHookEntry struct {
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

func (i CursorInstaller) hookCommand() string {
	if i.HookBinaryPath != "" {
		return i.HookBinaryPath
	}
	return ResolveHookCommand()
}

func (i CursorInstaller) hooksFile() hooksFile {
	return hooksFile{path: expandHome(i.HooksPath), defaults: []jsonMember{{"version", json.RawMessage("1")}}}
}

// hookEntryFor is the hooks.json entry that runs one ai-houkai-hook event.
// The store is named on the command line: Cursor runs a command, not a shell
// line that could set its environment.
func (i CursorInstaller) hookEntryFor(e hookEvent) cursorHookEntry {
	return cursorHookEntry{
		Command: joinCommand([]string{i.hookCommand(), "--event", e.name, "--harness", "cursor",
			"--store", expandHome(i.MemoryPath), "--collection", i.Collection}),
		Timeout: e.timeout,
	}
}

// InstallHooks adds the lifecycle hooks to hooks.json. It replaces an earlier
// install and leaves every other hook alone. Returns the file written.
func (i CursorInstaller) InstallHooks() (string, error) {
	f := i.hooksFile()
	return f.path, f.install(cursorHookEvents, func(e hookEvent) any { return i.hookEntryFor(e) })
}

// RemoveHooks undoes InstallHooks; false when there was nothing to remove.
func (i CursorInstaller) RemoveHooks() (bool, error) { return i.hooksFile().remove() }

// PrintHooks prints hooks.json for manual pasting.
func (i CursorInstaller) PrintHooks() {
	var hooks jsonObject
	for _, e := range cursorHookEvents {
		// Plain strings and ints cannot fail to marshal.
		_ = hooks.set(e.event, []cursorHookEntry{i.hookEntryFor(e)})
	}
	fmt.Println(printJSONBlock(map[string]any{"version": 1, "hooks": hooks}))
}

// VerifyHooks checks the hook registrations and that the binary is reachable.
func (i CursorInstaller) VerifyHooks() HookStatus {
	st := i.hooksFile().status(cursorHookEvents, i.hookCommand())
	if len(st.Installed) > 0 {
		st.Notes = append(st.Notes, "info sessions that Cursor runs without its editor or terminal UI "+
			"(cloud agents,\n       ACP, `cursor-agent --print`) may not run these hooks")
		st.Notes = append(st.Notes, unsupportedIngest("Cursor")...)
	}
	return st
}
