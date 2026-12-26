package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureInstall runs `houkai install` and returns what it printed.
func captureInstall(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return captureRun(t, func() error { return installErr(t, args...) })
}

func TestCursorAndOpenCodeHooksFlag(t *testing.T) {
	for client, want := range map[string]string{
		"cursor":   "--event session-start --harness cursor --store /mem --collection docs",
		"opencode": `"store": "/mem", "collection": "docs"`,
	} {
		dir := t.TempDir()
		path, mcp := filepath.Join(dir, "sub", "hooks"), filepath.Join(dir, "mcp.json")
		args := []string{client, "--hooks-path", path, "--settings", mcp, "--memory-path", "/mem", "--collection", "docs"}
		out, err := captureInstall(t, append(args, "--hooks")...)
		if err != nil || !strings.Contains(out, "hooks written: "+path) || !strings.Contains(out, "is restarted") {
			t.Fatalf("%s: %v\n%s", client, err, out)
		}
		text, _ := os.ReadFile(path)
		if !strings.Contains(string(text), want) || !strings.Contains(string(text), "ai-houkai-hook") {
			t.Errorf("%s: hooks not written: %s", client, text)
		}
		if _, err := os.Stat(mcp); !os.IsNotExist(err) {
			t.Errorf("%s: --hooks must not register the MCP server", client)
		}
		if out, err = captureInstall(t, append(args, "--hooks", "--print")...); err != nil || !strings.Contains(out, want) {
			t.Errorf("%s --print: %v\n%s", client, err, out)
		}
		out, err = captureInstall(t, append(args, "--remove-hooks")...)
		if err != nil || !strings.Contains(out, "hooks removed from "+path) {
			t.Fatalf("%s: %v\n%s", client, err, out)
		}
		if out, err = captureInstall(t, append(args, "--remove-hooks")...); err != nil ||
			!strings.Contains(out, "no AI-Houkai hooks in "+path) {
			t.Fatalf("%s: %v\n%s", client, err, out)
		}
		if err := installErr(t, append(args, "--hooks", "--verify")...); err == nil {
			t.Errorf("%s: --hooks --verify must fail when no hooks are installed", client)
		}
		if err := installErr(t, append(args, "--hooks", "--remove-hooks")...); err == nil {
			t.Errorf("%s: --hooks with --remove-hooks must be refused", client)
		}
	}
}

func TestHooksGoToTheClientsOwnPlace(t *testing.T) {
	for client, places := range map[string][2]string{
		"cursor":   {".cursor/hooks.json", ".cursor/hooks.json"},
		"opencode": {".config/opencode/plugins/ai-houkai.js", ".opencode/plugins/ai-houkai.js"},
	} {
		home, project := t.TempDir(), t.TempDir()
		t.Chdir(project)
		for i, args := range [][]string{{client, "--hooks"}, {client, "--hooks", "--project"}} {
			t.Setenv("HOME", home)
			cmd := newInstallCmd()
			cmd.SetArgs(args)
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			if _, err := captureRun(t, func() error { return cmd.ExecuteContext(cfgContext(defaultConfig())) }); err != nil {
				t.Fatal(err)
			}
			base := []string{home, project}[i]
			if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(places[i]))); err != nil {
				t.Errorf("%v: %v", args, err)
			}
		}
	}
}

// captureRun returns what run printed.
func captureRun(t *testing.T, run func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	runErr := run()
	os.Stdout = old
	w.Close()
	return <-done, runErr
}

func TestAFileThatIsNotOursIsRefused(t *testing.T) {
	for client, text := range map[string]string{"cursor": `{"hooks": []}`, "opencode": "export default {}"} {
		path := filepath.Join(t.TempDir(), "hooks")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, flag := range []string{"--hooks", "--remove-hooks"} {
			if err := installErr(t, client, flag, "--hooks-path", path); err == nil {
				t.Errorf("%s %s: accepted", client, flag)
			}
		}
		if got, _ := os.ReadFile(path); string(got) != text {
			t.Errorf("%s: the file was changed: %s", client, got)
		}
	}
}

func TestTheSnippetChangesWithHooks(t *testing.T) {
	for client, flag := range map[string]string{"cursor": "--rule", "opencode": "--agents"} {
		path := filepath.Join(t.TempDir(), "hooks")
		out, err := captureInstall(t, client, flag)
		if err != nil || strings.Contains(out, "no `checkpoint` call") || !strings.Contains(out, "`checkpoint`") {
			t.Errorf("%s %s: %v\n%s", client, flag, err, out)
		}
		out, err = captureInstall(t, client, flag, "--hooks", "--hooks-path", path)
		if err != nil || !strings.Contains(out, "no `checkpoint` call") || !strings.Contains(out, "hooks written") {
			t.Errorf("%s %s --hooks: %v\n%s", client, flag, err, out)
		}
	}
}

func TestVerifyReportsTheHooksToo(t *testing.T) {
	for client, want := range map[string]string{
		"cursor":   "hooks registered in",
		"opencode": "ok   plugin installed",
	} {
		dir := t.TempDir()
		path, mcp := filepath.Join(dir, "hooks"), filepath.Join(dir, "mcp.json")
		out, _ := captureInstall(t, client, "--verify", "--settings", mcp, "--hooks-path", path, "--memory-path", "/mem")
		if !strings.Contains(out, "info hooks not installed (optional): --hooks") {
			t.Errorf("%s: %s", client, out)
		}
		if err := installErr(t, client, "--hooks", "--hooks-path", path, "--memory-path", "/mem"); err != nil {
			t.Fatal(err)
		}
		out, _ = captureInstall(t, client, "--verify", "--settings", mcp, "--hooks-path", path, "--memory-path", "/mem")
		if !strings.Contains(out, want) {
			t.Errorf("%s: %s", client, out)
		}
		if client == "opencode" {
			out, _ = captureInstall(t, client, "--verify", "--settings", mcp, "--hooks-path", path, "--memory-path", "/mem", "--collection", "other")
			if !strings.Contains(out, "from another version or for another store — rerun --hooks") {
				t.Errorf("a stale plugin: %s", out)
			}
		}
	}
}
