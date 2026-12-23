package installer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func hooksInstaller(path string) ClaudeCodeInstaller {
	return ClaudeCodeInstaller{HooksPath: path, MemoryPath: "/my mem/x", Collection: "col"}
}

func writeSettings(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type settingsHooks struct {
	Hooks map[string][]struct {
		Matcher *string
		Hooks   []struct {
			Type, Command string
			Timeout       int
		}
	}
}

func parseHooks(t *testing.T, text string) settingsHooks {
	t.Helper()
	var s settingsHooks
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// Laid out exactly as writeJSONFile does, so removal can be compared byte for
// byte: key order, a number float64 cannot hold, and shell operators included.
const foreignSettings = `{
  "model": "x",
  "hooks": {
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "a <in && notify-send done"
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "matcher": "Edit",
        "hooks": [
          {
            "type": "command",
            "command": "fmt"
          }
        ]
      }
    ]
  },
  "big": 12345678901234567890,
  "allow": [
    "Bash(ls)"
  ]
}
`

func TestInstallHooksTwiceThenRemoveRestoresTheFile(t *testing.T) {
	for name, original := range map[string]string{
		"empty": "{}\n", "unrelated": "{\n  \"model\": \"x\"\n}\n", "foreign hooks": foreignSettings,
	} {
		t.Run(name, func(t *testing.T) {
			path := writeSettings(t, original)
			inst := hooksInstaller(path)
			if _, err := inst.InstallHooks(); err != nil {
				t.Fatal(err)
			}
			once := readText(t, path)
			if _, err := inst.InstallHooks(); err != nil {
				t.Fatal(err)
			}
			if again := readText(t, path); again != once {
				t.Errorf("second install changed the file:\n%s\nwas\n%s", again, once)
			}
			if n := strings.Count(once, HookBinary); n != 4 {
				t.Errorf("%d hook commands, want 4", n)
			}
			before, after := parseHooks(t, original), parseHooks(t, once)
			for event, groups := range before.Hooks {
				if !reflect.DeepEqual(after.Hooks[event][:len(groups)], groups) {
					t.Errorf("%s: foreign groups changed", event)
				}
			}
			if removed, err := inst.RemoveHooks(); err != nil || !removed {
				t.Fatalf("RemoveHooks = %v, %v", removed, err)
			}
			if got := readText(t, path); got != original {
				t.Errorf("not restored:\n%s", got)
			}
			if removed, err := inst.RemoveHooks(); err != nil || removed {
				t.Errorf("second RemoveHooks = %v, %v", removed, err)
			}
		})
	}
}

func TestInstallHooksCreatesAMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".claude", "settings.json")
	inst := hooksInstaller(path)
	if removed, err := inst.RemoveHooks(); err != nil || removed {
		t.Fatalf("RemoveHooks on a missing file = %v, %v", removed, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("removing nothing must not create the file")
	}
	if _, err := inst.InstallHooks(); err != nil {
		t.Fatal(err)
	}
	got := parseHooks(t, readText(t, path))
	for event, want := range map[string]struct {
		name    string
		timeout int
	}{
		"Stop": {"stop", 10}, "SessionEnd": {"session-end", 10},
		"PreCompact": {"pre-compact", 30}, "SessionStart": {"session-start", 5},
	} {
		groups := got.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 {
			t.Fatalf("%s: groups = %+v", event, groups)
		}
		if groups[0].Matcher != nil {
			t.Errorf("%s: unexpected matcher", event)
		}
		e := groups[0].Hooks[0]
		if e.Type != "command" || e.Timeout != want.timeout {
			t.Errorf("%s: %+v", event, e)
		}
		if !strings.HasPrefix(e.Command, "AI_HOUKAI_PATH='/my mem/x' AI_HOUKAI_COLLECTION=col ") ||
			!strings.HasSuffix(e.Command, HookBinary+" --event "+want.name+" --harness claude-code") {
			t.Errorf("%s: command = %q", event, e.Command)
		}
	}
}

func TestRemoveHooksKeepsTheRestOfASharedGroup(t *testing.T) {
	path := writeSettings(t, `{"hooks": {"Stop": [{"hooks": [
		{"type": "command", "command": "/old/ai-houkai-hook --event stop"},
		{"type": "command", "command": "other"}]}]}}`)
	if removed, err := hooksInstaller(path).RemoveHooks(); err != nil || !removed {
		t.Fatalf("RemoveHooks = %v, %v", removed, err)
	}
	var got, want any
	_ = json.Unmarshal([]byte(readText(t, path)), &got)
	_ = json.Unmarshal([]byte(`{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "other"}]}]}}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
}

func TestHooksLeaveAFileWeDoNotUnderstandAlone(t *testing.T) {
	for _, text := range []string{
		"{bad", "[]", "null", "{} trailing", `{"hooks": []}`, `{"hooks": {"Stop": {}}}`,
		`{"hooks": {"Stop": null}}`,
	} {
		path := writeSettings(t, text)
		inst := hooksInstaller(path)
		if _, err := inst.InstallHooks(); err == nil {
			t.Errorf("%s: InstallHooks accepted it", text)
		}
		if _, err := inst.RemoveHooks(); err == nil {
			t.Errorf("%s: RemoveHooks accepted it", text)
		}
		if got := readText(t, path); got != text {
			t.Errorf("%s: rewritten as %s", text, got)
		}
	}
}

func TestVerifyHooks(t *testing.T) {
	bin := filepath.Join(t.TempDir(), HookBinary)
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	inst := hooksInstaller(filepath.Join(t.TempDir(), "settings.json"))
	inst.HookBinaryPath = bin
	if st := inst.VerifyHooks(); st.OK() || len(st.Installed) != 0 || st.Err != nil {
		t.Errorf("before install: %+v", st)
	}
	if _, err := inst.InstallHooks(); err != nil {
		t.Fatal(err)
	}
	if st := inst.VerifyHooks(); !st.OK() || len(st.Installed) != 4 {
		t.Errorf("after install: %+v", st)
	}
	inst.HookBinaryPath = bin + "-absent"
	if st := inst.VerifyHooks(); st.OK() || st.BinaryFound {
		t.Errorf("missing binary: %+v", st)
	}
	inst.HooksPath = writeSettings(t, `{"hooks": {"Stop": [{"hooks": [{"command": "ai-houkai-hook"}]}]}}`)
	if st := inst.VerifyHooks(); len(st.Installed) != 1 || len(st.Missing) != 3 {
		t.Errorf("partial install: %+v", st)
	}
	inst.HooksPath = writeSettings(t, "{bad")
	if st := inst.VerifyHooks(); st.Err == nil || st.OK() {
		t.Errorf("invalid file: %+v", st)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/a/b-c_1.x": "/a/b-c_1.x", "": "''", "a b": "'a b'", "it's": `'it'"'"'s'`, "$(x)": "'$(x)'",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestProfileEnvFor(t *testing.T) {
	for _, p := range []string{"", "full"} {
		if env, err := ProfileEnvFor(p); err != nil || len(env) != 0 {
			t.Errorf("%q = %v, %v; the default needs no entry", p, env, err)
		}
	}
	if env, err := ProfileEnvFor("core"); err != nil || env[ProfileEnv] != "core" {
		t.Errorf("core = %v, %v", env, err)
	}
	if _, err := ProfileEnvFor("tiny"); err == nil {
		t.Error("an unknown profile must be refused")
	}
}

func TestHooksGuideDiffersOnlyInTheClosingRow(t *testing.T) {
	plain, hooks := strings.Split(MemoryGuide, "\n"), strings.Split(MemoryGuideHooks, "\n")
	if len(plain) != len(hooks) {
		t.Fatalf("%d lines vs %d", len(plain), len(hooks))
	}
	for i := range plain {
		if plain[i] != hooks[i] && !strings.HasPrefix(plain[i], "| You finish substantive work |") {
			t.Errorf("line %d differs: %q vs %q", i, plain[i], hooks[i])
		}
	}
	if !strings.Contains(ClaudeMDHooksSnippet(), "saved for you") ||
		strings.Contains(ClaudeMDSnippet(), "saved for you") {
		t.Error("each snippet must carry its own guide")
	}
}
