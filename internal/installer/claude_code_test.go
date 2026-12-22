package installer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallCreatesNewSettings(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, ".claude", "settings.json")

	inst := ClaudeCodeInstaller{
		MemoryPath:   "/tmp/mem",
		Collection:   "ai_houkai",
		SettingsPath: settings,
		ServerName:   "ai-houkai",
		BinaryPath:   "ai-houkai-mcp",
	}
	out, err := inst.Install()
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if out != settings {
		t.Errorf("Install returned %q, want %q", out, settings)
	}

	data, err := os.ReadFile(settings)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	servers, ok := got["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("mcpServers missing or wrong type: %v", got["mcpServers"])
	}
	block, ok := servers["ai-houkai"].(map[string]any)
	if !ok {
		t.Fatalf("ai-houkai entry missing: %v", servers)
	}
	if block["command"] != "ai-houkai-mcp" {
		t.Errorf("command = %v, want ai-houkai-mcp", block["command"])
	}
	env := block["env"].(map[string]any)
	if env["AI_HOUKAI_PATH"] != "/tmp/mem" {
		t.Errorf("env AI_HOUKAI_PATH = %v, want /tmp/mem", env["AI_HOUKAI_PATH"])
	}
	if env["AI_HOUKAI_COLLECTION"] != "ai_houkai" {
		t.Errorf("env AI_HOUKAI_COLLECTION = %v, want ai_houkai", env["AI_HOUKAI_COLLECTION"])
	}
}

func TestInstallPreservesExistingKeys(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")

	// Pre-existing settings with an unrelated MCP server and a top-level key.
	pre := map[string]any{
		"theme": "dark",
		"mcpServers": map[string]any{
			"other-server": map[string]any{"command": "other"},
		},
	}
	preBytes, _ := json.Marshal(pre)
	if err := os.WriteFile(settings, preBytes, 0o600); err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	inst := ClaudeCodeInstaller{
		MemoryPath:   "/m",
		Collection:   "c",
		SettingsPath: settings,
		ServerName:   "ai-houkai",
		BinaryPath:   "ai-houkai-mcp",
	}
	if _, err := inst.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data, _ := os.ReadFile(settings)
	var got map[string]any
	_ = json.Unmarshal(data, &got)

	if got["theme"] != "dark" {
		t.Error("top-level keys should survive merge")
	}
	servers := got["mcpServers"].(map[string]any)
	if _, ok := servers["other-server"]; !ok {
		t.Error("existing mcp server entry was wiped")
	}
	if _, ok := servers["ai-houkai"]; !ok {
		t.Error("our entry was not added")
	}
}

func TestVerify(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	inst := ClaudeCodeInstaller{
		MemoryPath:   "/m",
		Collection:   "c",
		SettingsPath: settings,
		ServerName:   "ai-houkai",
		BinaryPath:   "ai-houkai-mcp",
	}
	if inst.Verify() {
		t.Error("Verify should be false before install")
	}
	if _, err := inst.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !inst.Verify() {
		t.Error("Verify should be true after install")
	}
}

// ~/.claude.json holds Claude Code's own state as well as mcpServers, so the
// installer must not replace a file it cannot parse.
func TestInstallRefusesUnparseableConfig(t *testing.T) {
	settings := filepath.Join(t.TempDir(), ".claude.json")
	original := []byte("{not json")
	if err := os.WriteFile(settings, original, 0o600); err != nil {
		t.Fatal(err)
	}
	inst := ClaudeCodeInstaller{SettingsPath: settings, ServerName: "ai-houkai", BinaryPath: "ai-houkai-mcp"}
	if _, err := inst.Install(); err == nil {
		t.Fatal("Install overwrote an unparseable config instead of refusing")
	}
	got, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Errorf("config was modified: %q", got)
	}
}

// Unrelated keys survive the merge exactly, including numbers float64 cannot
// hold and characters the default encoder would escape.
func TestInstallPreservesUnrelatedState(t *testing.T) {
	settings := filepath.Join(t.TempDir(), ".claude.json")
	original := `{"numStartups": 12345678901234567890, "tip": "a<b && c>d", "mcpServers": {"other": {"command": "x"}}}`
	if err := os.WriteFile(settings, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	inst := ClaudeCodeInstaller{SettingsPath: settings, ServerName: "ai-houkai", BinaryPath: "ai-houkai-mcp"}
	if _, err := inst.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	data, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{"12345678901234567890", "a<b && c>d", `"other"`, `"ai-houkai"`} {
		if !strings.Contains(text, want) {
			t.Errorf("merged config lost %q:\n%s", want, text)
		}
	}
	fi, err := os.Stat(settings)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Errorf("file mode changed to %v", fi.Mode().Perm())
	}
}

func TestDefaultInstallerTargetsWhatClaudeCodeReads(t *testing.T) {
	i := DefaultInstaller()
	if filepath.Base(i.SettingsPath) != ".claude.json" {
		t.Errorf("SettingsPath = %q, want ~/.claude.json", i.SettingsPath)
	}
	if filepath.Base(i.MemoryPath) != ".chroma" {
		t.Errorf("MemoryPath = %q, want the store directory itself", i.MemoryPath)
	}
}
