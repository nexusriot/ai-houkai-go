package installer

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/hooks"
)

// Session hooks for the clients that are not Claude Code.

func cursorHooks(path string) CursorInstaller {
	return CursorInstaller{HooksPath: path, MemoryPath: "/mem", Collection: "cursor",
		HookBinaryPath: "/bin/ai-houkai-hook"}
}

func parseJSON(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return out
}

func TestCursorHooksAreRepeatableAndRemovable(t *testing.T) {
	for _, original := range []string{
		`{"version": 1}`,
		`{"version": 1, "hooks": {"stop": [{"command": "notify-send done"}], "afterFileEdit": [{"command": "fmt"}]}}`,
	} {
		path := writeSettings(t, original)
		inst := cursorHooks(path)
		if got, err := inst.InstallHooks(); err != nil || got != path {
			t.Fatal(got, err)
		}
		once := readText(t, path)
		if _, err := inst.InstallHooks(); err != nil || readText(t, path) != once {
			t.Fatalf("a second install changed the file: %v\n%s", err, readText(t, path))
		}
		installed := parseJSON(t, once)["hooks"].(map[string]any)
		for _, e := range cursorHookEvents {
			entries := installed[e.event].([]any)
			ours := entries[len(entries)-1].(map[string]any)
			if !strings.Contains(ours["command"].(string), "--event "+e.name+" --harness cursor") ||
				ours["timeout"] != float64(e.timeout) {
				t.Errorf("%s: %v", e.event, ours)
			}
		}
		theirs, _ := parseJSON(t, original)["hooks"].(map[string]any)
		for event, entries := range theirs {
			if got := installed[event].([]any); !reflect.DeepEqual(got[:len(entries.([]any))], entries) {
				t.Errorf("%s: their entries moved: %v", event, got)
			}
		}
		if removed, err := inst.RemoveHooks(); err != nil || !removed {
			t.Fatal(removed, err)
		}
		if !reflect.DeepEqual(parseJSON(t, readText(t, path)), parseJSON(t, original)) {
			t.Errorf("after removal: %s", readText(t, path))
		}
		if removed, err := inst.RemoveHooks(); err != nil || removed {
			t.Fatal("removed twice", err)
		}
	}
}

func TestANewCursorFileHasAVersionAndQuotedCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".cursor", "hooks.json")
	inst := cursorHooks(path)
	inst.MemoryPath, inst.Collection = "/my data/it's", "docs"
	if _, err := inst.InstallHooks(); err != nil {
		t.Fatal(err)
	}
	text := readText(t, path)
	if !strings.HasPrefix(text, "{\n  \"version\": 1,\n  \"hooks\": {\n    \"beforeSubmitPrompt\"") {
		t.Fatalf("layout: %s", text)
	}
	entry := parseJSON(t, text)["hooks"].(map[string]any)["beforeSubmitPrompt"].([]any)[0].(map[string]any)
	want := `/bin/ai-houkai-hook --event prompt --harness cursor --store '/my data/it'"'"'s' --collection docs`
	if entry["command"] != want || entry["timeout"] != float64(5) || len(entry) != 2 {
		t.Fatalf("entry: %v", entry)
	}
	// A shell reads the store's path back as it was given.
	if sh, err := exec.LookPath("sh"); err == nil {
		out, err := exec.Command(sh, "-c", "printf '%s\\n' "+strings.TrimPrefix(want, "/bin/ai-houkai-hook ")).Output()
		if lines := strings.Split(string(out), "\n"); err != nil || lines[5] != "/my data/it's" {
			t.Fatalf("%v: %q", err, out)
		}
	}
	// A version the user chose is theirs.
	other := writeSettings(t, `{"hooks": {}, "version": 2}`)
	if _, err := cursorHooks(other).InstallHooks(); err != nil || parseJSON(t, readText(t, other))["version"] != float64(2) {
		t.Fatal(err, readText(t, other))
	}
}

func TestACursorFileWeDoNotUnderstandIsLeftAlone(t *testing.T) {
	for _, text := range []string{"{bad", `{"hooks": []}`, `{"hooks": {"stop": {}}}`} {
		path := writeSettings(t, text)
		if _, err := cursorHooks(path).InstallHooks(); err == nil {
			t.Errorf("%s was accepted", text)
		}
		if _, err := cursorHooks(path).RemoveHooks(); err == nil {
			t.Errorf("%s was accepted for removal", text)
		}
		if st := cursorHooks(path).VerifyHooks(); st.OK() || len(st.Installed) != 0 {
			t.Errorf("%s verified", text)
		}
		if readText(t, path) != text {
			t.Errorf("%s was changed to %s", text, readText(t, path))
		}
	}
}

func TestOnlyOurCursorEntriesAreRemoved(t *testing.T) {
	path := writeSettings(t, `{"version": 1, "hooks": {"stop": [
		{"command": "ai-houkai-hook --event stop --harness cursor", "timeout": 1},
		{"command": "theirs"}, "odd", {"hooks": [{"command": "ai-houkai-hook nested"}]}]}}`)
	if removed, err := cursorHooks(path).RemoveHooks(); err != nil || !removed {
		t.Fatal(removed, err)
	}
	want := `{"version": 1, "hooks": {"stop": [{"command": "theirs"}, "odd", {"hooks": [{"command": "ai-houkai-hook nested"}]}]}}`
	if !reflect.DeepEqual(parseJSON(t, readText(t, path)), parseJSON(t, want)) {
		t.Fatal(readText(t, path))
	}
}

func TestInstallerEventsAgreeWithTheRunner(t *testing.T) {
	for harness, events := range map[string][]hookEvent{"cursor": cursorHookEvents, "claude-code": hookEvents} {
		ours := map[string]string{}
		for _, e := range events {
			ours[e.event] = e.name
		}
		if runner := hooks.HostEvents(harness); !reflect.DeepEqual(ours, runner) {
			t.Errorf("%s: the installer writes %v, the runner knows %v", harness, ours, runner)
		}
	}
}

// hooksHome is a home whose [hooks] table is body.
func hooksHome(t *testing.T, body string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AI_HOUKAI_CONFIG", filepath.Join(home, "config.toml"))
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[hooks]\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestCursorVerifySaysWhereHooksDoNotRun(t *testing.T) {
	home := hooksHome(t, "ingest_transcript = true\n")
	inst := cursorHooks(filepath.Join(home, "hooks.json"))
	// Ours are known by the name of the command they run.
	inst.HookBinaryPath = filepath.Join(home, HookBinary)
	if err := os.WriteFile(inst.HookBinaryPath, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if st := inst.VerifyHooks(); st.OK() || len(st.Installed) != 0 || len(st.Notes) != 0 || st.Err != nil {
		t.Fatalf("before: %+v", st)
	}
	if _, err := inst.InstallHooks(); err != nil {
		t.Fatal(err)
	}
	st := inst.VerifyHooks()
	notes := strings.Join(st.Notes, "\n")
	if !st.OK() || len(st.Installed) != 5 || !strings.Contains(notes, "info sessions that Cursor runs") ||
		!strings.Contains(notes, "cloud agents") ||
		!strings.Contains(notes, "warn [hooks] ingest_transcript has no effect in Cursor") {
		t.Fatalf("after: %+v", st)
	}
	hooksHome(t, "save_interval = \"x\"\n")
	if notes := strings.Join(inst.VerifyHooks().Notes, "\n"); !strings.Contains(notes, "warn [hooks] save_interval") {
		t.Fatalf("a bad config: %s", notes)
	}
}

func openCodeHooks(path, collection string) OpenCodeInstaller {
	return OpenCodeInstaller{HooksPath: path, MemoryPath: "/mem", Collection: collection,
		HookBinaryPath: "ai-houkai-hook"}
}

func TestOpenCodePluginInstallReplaceAndRemove(t *testing.T) {
	hooksHome(t, "ingest_transcript = true\n")
	path := filepath.Join(t.TempDir(), "plugins", "ai-houkai.js")
	inst := openCodeHooks(path, "one")
	inst.HookBinaryPath, _ = os.Executable()
	if removed, err := inst.RemoveHooks(); err != nil || removed {
		t.Fatal(removed, err)
	}
	if st := inst.VerifyHooks(); st.OK() || len(st.Installed) != 0 || st.Err != nil || !st.Plugin {
		t.Fatalf("%+v", st)
	}
	if got, err := inst.InstallHooks(); err != nil || got != path {
		t.Fatal(got, err)
	}
	text := readText(t, path)
	if !strings.HasPrefix(text, pluginMarker+"1 ") || !strings.Contains(text, `"collection": "one"`) ||
		strings.Contains(text, "/*config*/") {
		t.Fatalf("plugin: %.300s", text)
	}
	st := inst.VerifyHooks()
	if !st.OK() || st.Stale || !strings.Contains(strings.Join(st.Notes, "\n"), "no effect in OpenCode") {
		t.Fatalf("%+v", st)
	}
	other := inst
	other.Collection = "two"
	if st := other.VerifyHooks(); st.OK() || !st.Stale {
		t.Fatalf("a plugin for another store: %+v", st)
	}
	if _, err := other.InstallHooks(); err != nil || !strings.Contains(readText(t, path), `"collection": "two"`) {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(filepath.Dir(path)); len(left) != 1 {
		t.Fatalf("left behind: %v", left)
	}
	if removed, err := other.RemoveHooks(); err != nil || !removed {
		t.Fatal(removed, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the plugin is still there")
	}
}

func TestSomeoneElsesPluginIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ai-houkai.js")
	if err := os.WriteFile(path, []byte("export default {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	inst := openCodeHooks(path, "docs")
	if _, err := inst.InstallHooks(); err == nil || !strings.Contains(err.Error(), "was not written by this installer") {
		t.Fatal(err)
	}
	if _, err := inst.RemoveHooks(); err == nil {
		t.Fatal("removed a plugin that is not ours")
	}
	if st := inst.VerifyHooks(); st.Err == nil || st.OK() {
		t.Fatalf("%+v", st)
	}
	if readText(t, path) != "export default {}" {
		t.Fatal(readText(t, path))
	}
}

func TestAnyPathIsQuotedInThePlugin(t *testing.T) {
	for _, store := range []string{`/a"b`, `/back\slash`, "/new\nline", "/it's/*end*/", "/line\u2028sep", "/</script>&"} {
		inst := openCodeHooks("x.js", "docs")
		inst.MemoryPath = store
		const start = "const CONFIG = "
		var config map[string]string
		for _, line := range strings.Split(inst.BuildPlugin(), "\n") {
			if strings.HasPrefix(line, start) {
				if err := json.Unmarshal([]byte(strings.TrimSuffix(line[len(start):], ";")), &config); err != nil {
					t.Fatalf("%q: %v in %s", store, err, line)
				}
			}
		}
		if config["store"] != store || config["collection"] != "docs" || config["command"] != "ai-houkai-hook" {
			t.Errorf("%q: %v", store, config)
		}
	}
}

func TestThePluginTemplateIsOurs(t *testing.T) {
	if !strings.HasPrefix(pluginTemplate, pluginMarker) || len(pluginConfig.FindAllString(pluginTemplate, -1)) != 1 {
		t.Fatal("the template has no marker, or not exactly one place for its settings")
	}
}

func node(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	return path
}

func TestThePluginIsValidJavaScript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ai-houkai.mjs")
	inst := openCodeHooks(path, "docs")
	inst.MemoryPath = `/a"b\`
	if _, err := inst.InstallHooks(); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node(t), "--check", path).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// The module the installer writes, driven by a stand-in for OpenCode.

const pluginHost = `
import plugin from "./ai-houkai.js";
const listeners = {}, events = [], wait = (ms) => new Promise((r) => setTimeout(r, ms));
let wake;
const push = (e) => { events.push(e); wake?.(); };
const ctx = {
  location: { directory: "/work/app" },
  session: {
    hook: async (name, fn) => { listeners[name] = fn; },
    get: async ({ sessionID }) => (sessionID === "child" ? { parentID: "s1" } : {}),
  },
  event: { subscribe: async function* () {
    for (;;) { while (events.length) yield events.shift(); await new Promise((r) => { wake = r; }); }
  } },
};
const close = await plugin.setup(ctx);
const done = (type, id) => push({ type, data: { sessionID: id } });
`

type hookCall struct {
	event   string
	payload map[string]any
	args    []string
}

// runPlugin installs the plugin beside script and runs both under node. The
// hook it calls is a stand-in that writes down what it was given.
func runPlugin(t *testing.T, script string, missing bool) ([]hookCall, string) {
	t.Helper()
	nodePath := node(t)
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.jsonl")
	command := "/nowhere/ai-houkai-hook"
	if !missing {
		// In a directory of its own, outside the host's ES module scope.
		command = filepath.Join(t.TempDir(), `my "hook" \ dir`, "ai-houkai-hook")
		if err := os.MkdirAll(filepath.Dir(command), 0o755); err != nil {
			t.Fatal(err)
		}
		standIn := fmt.Sprintf(`#!%s
const fs = require("fs");
const args = process.argv.slice(2);
const event = args[args.indexOf("--event") + 1];
fs.appendFileSync(%q, JSON.stringify([event, JSON.parse(fs.readFileSync(0, "utf8")), args]) + "\n");
console.log(JSON.stringify(event === "session-start" ? { context: "REMEMBERED" } : {}));
`, nodePath, calls)
		if err := os.WriteFile(command, []byte(standIn), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	inst := OpenCodeInstaller{HooksPath: filepath.Join(dir, "ai-houkai.js"), MemoryPath: `/data/a"b\c`,
		Collection: "docs", HookBinaryPath: command}
	if _, err := inst.InstallHooks(); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"package.json": `{"type": "module"}`,
		"host.js":      pluginHost + script + "\nprocess.exit(0);\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(nodePath, "host.js")
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	var made []hookCall
	data, _ := os.ReadFile(calls)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var raw []json.RawMessage
		var call hookCall
		if err := json.Unmarshal([]byte(line), &raw); err != nil || len(raw) != 3 ||
			json.Unmarshal(raw[0], &call.event) != nil || json.Unmarshal(raw[1], &call.payload) != nil ||
			json.Unmarshal(raw[2], &call.args) != nil {
			t.Fatalf("call: %s", line)
		}
		made = append(made, call)
	}
	return made, string(out)
}

func events(calls []hookCall) string {
	var names []string
	for _, c := range calls {
		names = append(names, c.event)
	}
	return strings.Join(names, " ")
}

func TestPluginPromptsTurnsAndTheEnd(t *testing.T) {
	prompt, err := os.ReadFile(filepath.Join("..", "hooks", "testdata", "hooks", "opencode", "prompt.json"))
	if err != nil {
		t.Fatal(err)
	}
	sid := parseJSON(t, string(prompt))["sessionID"].(string)
	calls, _ := runPlugin(t, fmt.Sprintf(`
await listeners.prompt(%s);
done("session.execution.succeeded", %q);
done("session.execution.succeeded", "someone-elses");
await wait(50);
await close();
`, prompt, sid), false)
	if events(calls) != "prompt stop session-end" {
		t.Fatal(events(calls))
	}
	for _, c := range calls {
		if c.payload["session_id"] != sid {
			t.Errorf("%s for %v", c.event, c.payload["session_id"])
		}
	}
	want := map[string]any{"session_id": sid, "cwd": "/work/app", "prompt": `"remember that we use tabs"`}
	if !reflect.DeepEqual(calls[0].payload, want) {
		t.Errorf("payload: %v", calls[0].payload)
	}
	args := calls[0].args
	if !reflect.DeepEqual(args, []string{"--harness", "opencode", "--event", "prompt",
		"--collection", "docs", "--store", `/data/a"b\c`}) {
		t.Errorf("args: %q", args)
	}
}

func TestPluginFetchesContextOnceAndAddsItEveryTurn(t *testing.T) {
	calls, out := runPlugin(t, `
for (let i = 0; i < 2; i++) {
  const e = { sessionID: "s1", system: [] };
  await listeners.context(e);
  console.log(JSON.stringify(e.system));
}
`, false)
	line := `[{"type":"text","text":"REMEMBERED"}]`
	if events(calls) != "session-start" || strings.TrimSpace(out) != line+"\n"+line {
		t.Fatal(events(calls), out)
	}
}

func TestPluginLeavesASubagentAlone(t *testing.T) {
	calls, out := runPlugin(t, `
await listeners.prompt({ sessionID: "child", prompt: { text: "do it" } });
const e = { sessionID: "child", system: [] };
await listeners.context(e);
console.log(e.system.length);
await close();
`, false)
	if len(calls) != 0 || strings.TrimSpace(out) != "0" {
		t.Fatal(events(calls), out)
	}
}

func TestPluginThrowsNothingWithoutTheCommand(t *testing.T) {
	calls, out := runPlugin(t, `
await listeners.prompt({});
await listeners.prompt({ sessionID: "s1", prompt: { text: "hello" } });
await listeners.context({ sessionID: "s1" });
await listeners.compaction({ sessionID: "s1", system: [] });
await close();
console.log(await plugin.setup({}) === undefined, "fine");
`, true)
	if len(calls) != 0 || !strings.HasSuffix(strings.TrimSpace(out), "fine") {
		t.Fatal(events(calls), out)
	}
}

func TestPluginVersionOneHooks(t *testing.T) {
	calls, out := runPlugin(t, `
const h = await plugin.server({ directory: "/work/app", client: { session: { get: async () => ({ data: {} }) } } });
await h["chat.message"]({ sessionID: "s1" }, { parts: [
  { type: "text", text: "hello" }, { type: "text", text: "noise", synthetic: true }] });
await h.event({ event: { type: "session.idle", properties: { sessionID: "s1" } } });
const output = { system: [] };
await h["experimental.chat.system.transform"]({ sessionID: "s1" }, output);
await h["experimental.session.compacting"]({ sessionID: "s1" }, { context: [] });
await h.event({ event: { type: "session.deleted", properties: { info: { id: "s1" } } } });
console.log(output.system);
`, false)
	if events(calls) != "prompt stop session-start pre-compact session-end" {
		t.Fatal(events(calls))
	}
	if calls[0].payload["prompt"] != "hello" || !strings.Contains(out, "REMEMBERED") {
		t.Fatal(calls[0].payload, out)
	}
}

func TestTheGuideChangesWithHooks(t *testing.T) {
	for name, pair := range map[string][2]string{
		"cursor":   {CursorRuleSnippet, CursorRuleHooksSnippet},
		"opencode": {OpenCodeAgentsSnippet, OpenCodeAgentsHooksSnippet},
		"claude":   {ClaudeMDSnippet(), ClaudeMDHooksSnippet()},
	} {
		if strings.Contains(pair[0], "no `checkpoint` call") || !strings.Contains(pair[1], "no `checkpoint` call") ||
			!strings.Contains(pair[0], MemoryGuide) || !strings.Contains(pair[1], MemoryGuideHooks) {
			t.Errorf("%s: the snippets do not wrap the one guide", name)
		}
	}
}

func TestWindowsQuote(t *testing.T) {
	for in, want := range map[string]string{
		`C:\bin\hook.exe`: `C:\bin\hook.exe`,
		`C:\my dir\`:      `"C:\my dir\\"`,
		`say "hi"`:        `"say \"hi\""`,
		`a\"b`:            `"a\\\"b"`,
		``:                `""`,
	} {
		if got := windowsQuote(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}
