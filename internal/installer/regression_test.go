package installer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type client interface {
	Install() (string, error)
	RegisteredCommand() string
}

func clients(path string, extra map[string]string) map[string]client {
	return map[string]client{
		"claude":   ClaudeCodeInstaller{SettingsPath: path, ServerName: "ai-houkai", BinaryPath: "/bin/mcp", MemoryPath: "/new", ExtraEnv: extra},
		"cursor":   CursorInstaller{SettingsPath: path, ServerName: "ai-houkai", BinaryPath: "/bin/mcp", MemoryPath: "/new", ExtraEnv: extra},
		"opencode": OpenCodeInstaller{SettingsPath: path, ServerName: "ai-houkai", BinaryPath: "/bin/mcp", MemoryPath: "/new", ExtraEnv: extra},
	}
}

func put(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// These files hold every other server of the user, and Cursor and OpenCode
// accept comments that JSON does not.
func TestInstallLeavesAConfigItCannotRead(t *testing.T) {
	for _, text := range []string{
		"{not json",
		"{\n  // my servers\n  \"mcpServers\": {}\n}",
		`{"a": 1} {"b": 2}`,
		`{"mcpServers": ["x"], "mcp": ["x"]}`,
	} {
		for name, c := range clients("", nil) {
			path := put(t, text)
			c = clients(path, nil)[name]
			if _, err := c.Install(); err == nil {
				t.Errorf("%s wrote over %q", name, text)
			}
			if got, _ := os.ReadFile(path); string(got) != text {
				t.Errorf("%s changed %q to %q", name, text, got)
			}
		}
	}
}

func TestReinstallKeepsWhatTheUserAdded(t *testing.T) {
	path := put(t, `{"mcpServers": {"ai-houkai": {"command": "/old", "timeout": 9, "env": {
		"AI_HOUKAI_PATH": "/old", "OPENAI_API_KEY": "k", "AI_HOUKAI_MCP_PROFILE": "core"}}}}`)
	c := clients(path, nil)["cursor"]
	if _, err := c.Install(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var got struct {
		Servers map[string]struct {
			Timeout int
			Env     map[string]string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	s := got.Servers["ai-houkai"]
	if s.Env["OPENAI_API_KEY"] != "k" || s.Timeout != 9 {
		t.Errorf("lost the user's settings: %s", raw)
	}
	if _, set := s.Env[ProfileEnv]; set || s.Env["AI_HOUKAI_PATH"] != "/new" || c.RegisteredCommand() != "/bin/mcp" {
		t.Errorf("our own settings were not updated: %s", raw)
	}
}

func TestInstallWritesThroughALink(t *testing.T) {
	real := put(t, "{}")
	link := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for name, c := range clients(link, nil) {
		if _, err := c.Install(); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s replaced the link with a file", name)
		}
	}
	if raw, _ := os.ReadFile(real); len(raw) < 10 {
		t.Errorf("the linked file was not written: %q", raw)
	}
}
