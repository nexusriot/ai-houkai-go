package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func withStdin(t *testing.T, text string) {
	t.Helper()
	f, err := os.Open(writeFile(t, "stdin", text))
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; f.Close() })
}

func TestRememberKeepsLongLinesFromStdin(t *testing.T) {
	store := newCmdTestStore(t)
	text := "first line\n" + strings.Repeat("x", 200_000) + "\nlast line"
	withStdin(t, text+"\n")
	want(t, store, newRememberCmd(), []string{"--stdin"}, "stored")
	mems, _ := store.ListRecent(context.Background(), 1, false, false)
	if len(mems) != 1 || mems[0].Text != text {
		t.Errorf("stored %d characters, want %d", len(mems[0].Text), len(text))
	}
}

// editor makes a program that runs script with the file in $1.
func editor(t *testing.T, script string) string {
	t.Helper()
	path := writeFile(t, "ed.sh", "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEditKeepsFieldsThatHoldTheSeparator(t *testing.T) {
	ctx, store := context.Background(), newCmdTestStore(t)
	m, _, _, err := store.Remember(ctx, "the body\n---\nits second half", memory.RememberOpts{Source: "a---b", Tags: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	// An editor with an argument, saving with CRLF line ends.
	t.Setenv("EDITOR", editor(t, `[ "$1" = --wait ] || exit 9; sed -i -e 's/^polarity: 0/polarity: 1/' -e 's/$/\r/' "$2"`)+" --wait")
	want(t, store, newEditCmd(), []string{m.ID}, "Updated metadata")
	got, _ := store.GetByID(ctx, m.ID)
	if got.Text != m.Text || got.Source != "a---b" || got.Polarity != 1 || len(got.Tags) != 1 {
		t.Errorf("after the edit: %+v", got)
	}
	t.Setenv("EDITOR", editor(t, "true"))
	want(t, store, newEditCmd(), []string{m.ID}, "No changes")
	t.Setenv("EDITOR", editor(t, `sed -i 's/^importance: .*/importance: lots/' "$1"`))
	if _, err := output(t, store, newEditCmd(), m.ID); err == nil {
		t.Error("an unreadable importance was dropped in silence")
	}
}

func TestFailuresAreReportedInTheExitStatus(t *testing.T) {
	store := newCmdTestStore(t)
	id := add(t, store, "alpha note")
	out, err := output(t, store, newForgetCmd(), "-y", id[:8], "ffffffff")
	if err == nil || !strings.Contains(out, "Deleted 1/2") || count(t, store) != 0 {
		t.Errorf("forget: %q, %v; want the prefix deleted and the other reported", out, err)
	}
	for _, args := range [][]string{{"text", "-i", "NaN"}, {"text", "--ttl", "NaN"}} {
		if _, err := output(t, store, newRememberCmd(), args...); err == nil {
			t.Errorf("remember %v was accepted", args)
		}
	}
	id = add(t, store, "bravo note")
	if _, err := output(t, store, newBumpCmd(), id, "=NaN"); err == nil {
		t.Error("bump =NaN was accepted")
	}
}

func TestPruneFollowsTheConfiguredDecay(t *testing.T) {
	store := newCmdTestStore(t)
	add(t, store, "alpha note")
	cfg := defaultConfig()
	cfg.Maintenance.Decay.MinScore = 0.99
	ctx := context.WithValue(cfgContext(cfg), storeKey, store)
	for _, c := range []struct {
		args []string
		want string
	}{{nil, "1 memories would be pruned"}, {[]string{"--min-score", "0.01"}, "no memories to prune"}} {
		cmd := newPruneCmd()
		cmd.SetArgs(c.args)
		out := captureStdout(t, func() {
			if err := cmd.ExecuteContext(ctx); err != nil {
				t.Error(err)
			}
		})
		if !strings.Contains(out, c.want) {
			t.Errorf("prune %v = %q, want %q", c.args, out, c.want)
		}
	}
}

func TestLaterImportanceReplacesAuto(t *testing.T) {
	d := ImportanceDefault{}
	for _, v := range []any{"auto", 0.7} {
		if err := d.UnmarshalTOML(v); err != nil {
			t.Fatal(err)
		}
	}
	if d.Auto || d.Value != 0.7 {
		t.Errorf("got %+v, want the later number alone", d)
	}
}

func TestRowsStayWhole(t *testing.T) {
	rows := []MemRow{{ID: "a", Text: "one\ntwo\tthree\r\nfour", Source: "chat"}}
	var tsv, js bytes.Buffer
	PrintRows(&tsv, rows, FormatTSV)
	if n := strings.Count(tsv.String(), "\n"); n != 2 {
		t.Errorf("%d TSV lines, want a header and one row:\n%s", n, tsv.String())
	}
	PrintRows(&js, rows, FormatJSON)
	var got []map[string]any
	if err := json.Unmarshal(js.Bytes(), &got); err != nil || got[0]["text"] != rows[0].Text || got[0]["source"] != "chat" {
		t.Errorf("JSON rows = %v, %v; want the documented field names", got, err)
	}
	if s := truncate("ééééé", 3); s != "éé…" {
		t.Errorf("truncate = %q", s)
	}
}

func TestTrashPutTakesAShortID(t *testing.T) {
	store := newCmdTestStore(t)
	path := writeFile(t, "x.ahkai", "")
	os.Remove(path)
	add(t, store, "alpha note")
	if _, err := store.Export(context.Background(), path, memory.ExportOpts{}); err != nil {
		t.Fatal(err)
	}
	m, _ := store.ListRecent(context.Background(), 1, false, false)
	short := m[0]
	short.ID = "m1"
	if err := store.UpdateMemory(context.Background(), short, true); err != nil {
		t.Fatal(err)
	}
	want(t, store, newTrashCmd(), []string{"put", "m1"}, "Trashed m1")
}

func TestIngestRefusesATranscriptAsPlainText(t *testing.T) {
	store := newCmdTestStore(t)
	path := writeFile(t, "s.jsonl", `{"type":"user","sessionId":"s1","uuid":"u1","cwd":"/p","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"my key is sk-abcdefghijklmnopqrstuvwxyz123456"}}
{"type":"assistant","sessionId":"s1","uuid":"u2","cwd":"/p","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":"I will not repeat that key to anyone, thank you."}}
`)
	if _, err := output(t, store, newIngestCmd(), "--source", "chat", "-y", path); err == nil {
		t.Error("a transcript was stored without redaction")
	}
	if count(t, store) != 0 {
		t.Error("something was stored")
	}
}

func TestIngestFollowsALinkToAFolder(t *testing.T) {
	store := newCmdTestStore(t)
	dir := filepath.Dir(writeFile(t, "notes.md", "The first paragraph is long enough to keep.\n"))
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	want(t, store, newIngestCmd(), []string{"-y", link}, "Stored 1 memories")
}

func TestInstallUsesTheStoreOfThisCLI(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "mcp.json")
	registered := func(store string, args ...string) (env, block map[string]any) {
		t.Helper()
		cfg := defaultConfig()
		cfg.StorePath = store
		cmd := newInstallCmd()
		cmd.SetArgs(append([]string{"cursor", "--settings", path}, args...))
		if err := cmd.ExecuteContext(cfgContext(cfg)); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Servers map[string]map[string]any `json:"mcpServers"`
		}
		raw, _ := os.ReadFile(path)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		block = got.Servers["ai-houkai"]
		env, _ = block["env"].(map[string]any)
		return env, block
	}
	if env, _ := registered("/data/mem"); env["AI_HOUKAI_PATH"] != "/data/mem" {
		t.Errorf("registered store %v, want the configured one", env["AI_HOUKAI_PATH"])
	}
	env, block := registered("/data/mem", "--memory-path", "mem", "--binary", "bin/x")
	if env["AI_HOUKAI_PATH"] != filepath.Join(dir, "mem") || block["command"] != filepath.Join(dir, "bin/x") {
		t.Errorf("relative paths registered as %v, %v", env["AI_HOUKAI_PATH"], block["command"])
	}
}

func TestInstallChecks(t *testing.T) {
	if err := installErr(t, "cursr"); err == nil {
		t.Error("a mistyped client installed Claude Code")
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := installErr(t, "cursor", "--settings", path, "--binary", "/nowhere/ai-houkai-mcp"); err != nil {
		t.Fatal(err)
	}
	if err := installErr(t, "cursor", "--settings", path, "--verify"); err == nil {
		t.Error("--verify passed although the registered program does not exist")
	}
}

// Through the real root command: what needs no store must work without one.
func TestCommandsThatNeedNoStore(t *testing.T) {
	blocked := writeFile(t, "file", "not a folder")
	run := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		cmd.SetArgs(append([]string{"--store", filepath.Join(blocked, "store")}, args...))
		cmd.SilenceErrors = true
		var err error
		return captureStdout(t, func() { err = cmd.ExecuteContext(context.Background()) }), err
	}
	t.Setenv("OPENAI_API_KEY", "sk-very-secret")
	out, err := run("config")
	if err != nil || strings.Contains(out, "sk-very-secret") || !strings.Contains(out, "(set)") {
		t.Errorf("config = %v\n%s", err, out)
	}
	if out, err = run("doctor", "--json"); err == nil || !strings.Contains(out, `"name": "store"`) {
		t.Errorf("doctor on a store that cannot be opened = %v\n%s", err, out)
	}
	if _, err = run("maintenance", "status"); err != nil {
		t.Errorf("maintenance status: %v", err)
	}
}
