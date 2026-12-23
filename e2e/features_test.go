//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// prints runs a command that must succeed and print each of the parts.
func (s *sandbox) prints(args []string, parts ...string) string {
	s.t.Helper()
	out := s.houkai(args...)
	for _, p := range parts {
		if !strings.Contains(out, p) {
			s.t.Errorf("houkai %s printed %q, want %q in it", strings.Join(args, " "), out, p)
		}
	}
	return out
}

func (s *sandbox) write(name, text string) string {
	s.t.Helper()
	path := filepath.Join(s.home, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		s.t.Fatal(err)
	}
	return path
}

// eventually retries until check returns "" or 20 seconds have passed.
func eventually(t *testing.T, check func() string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		problem := check()
		if problem == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(problem)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestIngestedFileFollowsEdits(t *testing.T) {
	s := newSandbox(t)
	const (
		intro = "# Deploy\nDeploys go out through the blue green pipeline every day."
		old   = "# Storage\nInvoices are stored in postgres on the primary host."
		fresh = "# Storage\nInvoices are stored in cassandra across three hosts."
	)
	doc := s.write("notes/ops.md", intro+"\n\n"+old+"\n")
	s.prints([]string{"ingest", doc, "--dry-run"}, "2 chunk(s)", "nothing written")
	s.prints([]string{"ingest", doc, "--yes"}, "Stored 2 memories.")
	kept := s.rows("recall", "blue green pipeline deploys", "-k", "1")

	s.write("notes/ops.md", intro+"\n\n"+fresh+"\n")
	s.prints([]string{"ingest", filepath.Dir(doc), "--yes"}, "1 added, 1 kept")
	after := s.rows("list")
	if got := texts(after); len(got) != 2 || !contains(got, fresh) || contains(got, old) {
		t.Errorf("after the edit = %v", got)
	}
	if again := s.rows("recall", "blue green pipeline deploys", "-k", "1"); again[0].ID != kept[0].ID {
		t.Errorf("the unchanged chunk got a new id: %s, was %s", again[0].ID, kept[0].ID)
	}

	s.prints([]string{"pack", "cassandra invoices", "--context", "1", "--fence"}, "<stored-memory-", "cassandra")
	source := "file:" + doc
	s.prints([]string{"sources", "list"}, source, "complete")
	s.prints([]string{"sources", "forget", source, "--apply", "--yes"}, "Trashed 2")
	if got := s.rows("list"); len(got) != 0 {
		t.Errorf("after forgetting the source = %v", texts(got))
	}
}

func TestFactsDiaryAndWakeup(t *testing.T) {
	s := newSandbox(t)
	s.write(".ai_houkai/identity.md", "The user is called Robin.\n")
	s.prints([]string{"fact", "assert", "api", "status", "green", "--from", "2026-01-01"}, "created")
	s.prints([]string{"fact", "assert", "api", "status", "red", "--from", "2026-02-01"}, "superseded", "Ended 1")
	if out := s.prints([]string{"fact", "query", "api"}, "red"); strings.Contains(out, "green") {
		t.Errorf("a fact that ended still holds:\n%s", out)
	}
	s.prints([]string{"fact", "query", "api", "--as-of", "2026-01-15"}, "green")
	s.prints([]string{"fact", "timeline", "api"}, "green", "red")

	s.houkai("diary", "write", "claude-code", "migrated the billing tables")
	s.prints([]string{"diary", "read"}, "migrated the billing tables")
	s.prints([]string{"wakeup"}, "Robin", "red", "migrated the billing tables")
}

func TestCurationIsUndoable(t *testing.T) {
	s := newSandbox(t)
	a := s.remember("alpha service owns the login page", "--tag", "auth")
	b := s.remember("beta service sends the invoices", "--tag", "billing")
	c := s.remember("gamma service renders the reports", "--tag", "billing")

	s.houkai("link", a, b)
	s.houkai("link", b, c)
	s.prints([]string{"path", a, c}, a[:8], b[:8], c[:8])
	s.prints([]string{"tags", "rename", "billing", "money"})
	if got := s.rows("recall", "service", "--tag", "money", "-k", "5"); len(got) != 2 {
		t.Errorf("renamed tag matches %v", texts(got))
	}

	s.houkai("trash", "put", c)
	if got := s.rows("list"); len(got) != 2 {
		t.Errorf("after trashing = %v", texts(got))
	}
	s.houkai("trash", "restore", c)
	if got := s.rows("list"); len(got) != 3 {
		t.Errorf("after restoring = %v", texts(got))
	}

	s.houkai("forget", a, "--yes")
	s.houkai("journal", "undo-last", "--yes")
	if got := s.rows("list"); len(got) != 3 {
		t.Errorf("after undoing the forget = %v", texts(got))
	}
}

func TestLinksAndTopicsPlans(t *testing.T) {
	s := newSandbox(t)
	s.remember("we ship with Packeta in Prague")
	s.remember("parcels by Packeta cost more in Prague")
	s.remember("lunch on friday was ramen")
	s.prints([]string{"entities", "backfill", "--apply"}, "Annotated 2")
	if got := s.rows("recall", "anything", "--entity", "packeta", "-k", "5"); len(got) != 2 {
		t.Errorf("--entity packeta = %v", texts(got))
	}

	plan := filepath.Join(s.home, "links.json")
	s.prints([]string{"links", "suggest", "--out", plan}, "Packeta", "Wrote")
	s.remember("the store has changed since")
	if out, err := s.tryHoukai("links", "apply", plan); err == nil {
		t.Errorf("a stale plan was applied:\n%s", out)
	}
	s.prints([]string{"links", "suggest", "--out", plan}, "Wrote")
	s.prints([]string{"links", "apply", plan}, "Linked 1 pair")

	mine := s.write("mine.json", `[{"name":"food","description":"lunch ramen friday"}]`)
	topics := filepath.Join(s.home, "topics.json")
	s.prints([]string{"topics", "propose", "--from-file", mine, "--out", topics}, "food")
	s.houkai("topics", "apply", topics)
	if got := s.rows("recall", "ramen", "--tag", "topic:food", "-k", "1"); len(got) != 1 || !strings.Contains(got[0].Text, "ramen") {
		t.Errorf("tagged topic:food = %v", texts(got))
	}
}

// TestEmbedderIdentity uses two names of one model, which both backends serve.
func TestEmbedderIdentity(t *testing.T) {
	s := newSandbox(t)
	const text = "the vectors belong to the model that wrote them"
	s.remember(text)
	run := func(args ...string) (string, error) {
		cmd := s.command(context.Background(), "houkai", args...)
		cmd.Env = s.env("AI_HOUKAI_OLLAMA_MODEL=all-minilm:latest")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run("recall", "vectors"); err == nil || !strings.Contains(out, "rebuild-vectors") {
		t.Errorf("recall under another model = %v:\n%s", err, out)
	}
	if out, err := run("rebuild-vectors", "--yes"); err != nil {
		t.Fatalf("rebuild-vectors: %v\n%s", err, out)
	}
	if out, err := run("recall", "vectors", "--format", "json"); err != nil || !strings.Contains(out, text) {
		t.Errorf("recall after rebuilding = %v:\n%s", err, out)
	}
	if out, err := run("doctor"); err != nil {
		t.Errorf("doctor: %v\n%s", err, out)
	}
}

// hook runs ai-houkai-hook the way Claude Code does.
func (s *sandbox) hook(event string, input map[string]any) string {
	s.t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		s.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := s.command(ctx, "ai-houkai-hook", "--event", event, "--harness", "claude-code")
	cmd.Stdin = bytes.NewReader(body)
	out, err := cmd.Output()
	if err != nil {
		s.t.Fatalf("hook %s: %v", event, err)
	}
	if !json.Valid(out) {
		s.t.Fatalf("hook %s printed %q, want JSON", event, out)
	}
	return string(out)
}

// session writes a transcript that also holds a credential.
func (s *sandbox) session() map[string]any {
	s.t.Helper()
	var b strings.Builder
	for i, text := range []string{
		"How do we rotate the certificates of the ingress?",
		"Run the rotate command, then restart the ingress pods.",
		"Use this key: AKIA" + "ABCDEFGHIJKLMNOP and rotate the database password too.",
		"The database password is rotated and the key is configured.",
	} {
		role := []string{"user", "assistant"}[i%2]
		line, _ := json.Marshal(map[string]any{"type": role, "sessionId": "s1", "uuid": string(rune('a' + i)),
			"cwd": "/work/shop", "timestamp": "2026-12-01T10:00:00Z",
			"message": map[string]any{"role": role, "content": text}})
		b.Write(append(line, '\n'))
	}
	return map[string]any{"session_id": "s1", "cwd": "/work/shop", "transcript_path": s.write("s1.jsonl", b.String())}
}

func TestHooksWithoutAServer(t *testing.T) {
	s := newSandbox(t)
	s.write(".config/ai_houkai/config.toml", "[hooks]\ningest_transcript = true\n")
	s.hook("session-end", s.session()) // files the queue in the background
	eventually(t, func() string {
		if out := s.houkai("spool", "status"); !strings.Contains(out, "Pending:    0") {
			return "the queue was never filed:\n" + out
		}
		return ""
	})
	s.prints([]string{"sources", "list"}, "transcript:claude-code:s1", "complete")
	s.prints([]string{"diary", "read"}, "project shop", "rotate the certificates")
	s.prints([]string{"spool", "status"}, "Failed:     0")
	stored := strings.Join(texts(s.rows("list")), "\n")
	if !strings.Contains(stored, "restart the ingress pods") || strings.Contains(stored, "AKIA") {
		t.Errorf("want the answer without the credential, stored:\n%s", stored)
	}
	eventually(t, func() string { // written once the jobs are done
		out := s.hook("session-start", map[string]any{"session_id": "s2", "cwd": "/work/shop", "source": "startup"})
		if !strings.Contains(out, "rotate the certificates") {
			return "the next session is not told about the last: " + out
		}
		return ""
	})
}

func TestHooksWithAServer(t *testing.T) {
	s := newSandbox(t)
	s.write(".config/ai_houkai/config.toml", "[hooks]\nspool_interval = 0.2\n")
	api, _ := s.startServe("")
	s.hook("pre-compact", s.session())
	eventually(t, func() string {
		out := api.expect(200, "GET", "/diary?agent=claude-code", nil)
		if entries, _ := out["entries"].([]any); len(entries) != 1 {
			return "the running server never filed the checkpoint"
		}
		return ""
	})
}

func TestInstallers(t *testing.T) {
	s := newSandbox(t)
	settings := s.write(".claude/settings.json", `{"theme":"dark"}`)
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	s.houkai("install", "--profile", "core")
	if got := read(filepath.Join(s.home, ".claude.json")); !strings.Contains(got, "ai-houkai-mcp") || !strings.Contains(got, "core") {
		t.Errorf(".claude.json = %s", got)
	}
	s.houkai("install", "--verify")
	s.houkai("install", "--hooks")
	if got := read(settings); !strings.Contains(got, "ai-houkai-hook") || !strings.Contains(got, "dark") {
		t.Errorf("settings.json = %s", got)
	}
	s.houkai("install", "--remove-hooks")
	if got := read(settings); strings.Contains(got, "ai-houkai-hook") || !strings.Contains(got, "dark") {
		t.Errorf("settings.json after removal = %s", got)
	}
	s.houkai("install", "cursor")
	s.houkai("install", "opencode")
	read(filepath.Join(s.home, ".cursor/mcp.json"))
	read(filepath.Join(s.home, ".config/opencode/opencode.json"))
}

func TestMaintenanceDaemon(t *testing.T) {
	s := newSandbox(t)
	s.remember("something to look after")
	s.prints([]string{"maintenance", "status"}, "stopped")
	s.prints([]string{"maintenance", "start"}, "started")
	defer s.tryHoukai("maintenance", "stop")
	eventually(t, func() string {
		if out := s.houkai("maintenance", "status"); !strings.Contains(out, "running") || strings.Contains(out, "Last decay:      never") {
			return "the daemon never ran:\n" + out
		}
		return ""
	})
	s.prints([]string{"maintenance", "stop"}, "SIGTERM sent")
	s.prints([]string{"maintenance", "status"}, "stopped")
}

func TestReadOnlyHTTPServer(t *testing.T) {
	s := newSandbox(t)
	const fact = "the cache layer is redis"
	s.remember(fact)
	api, _ := s.startServe("", "AI_HOUKAI_READ_ONLY=1")
	out := api.expect(200, "POST", "/recall", map[string]any{"query": "redis cache"})
	if got := resultTexts(t, out, "results"); !contains(got, fact) {
		t.Errorf("recall = %v", got)
	}
	for _, path := range []string{"/memories", "/facts", "/ingest", "/nuke"} {
		if out := api.expect(403, "POST", path, map[string]any{}); out["code"] != "read_only" {
			t.Errorf("POST %s = %v", path, out)
		}
	}
}

func TestHTTPFactsAndSources(t *testing.T) {
	s := newSandbox(t)
	api, _ := s.startServe("")
	fact := map[string]any{"subject": "api", "predicate": "status", "object": "green"}
	if out := api.expect(201, "POST", "/facts", fact); out["action"] != "created" {
		t.Errorf("POST /facts = %v", out)
	}
	out := api.expect(200, "GET", "/facts?subject=api", nil)
	if active, _ := out["active"].([]any); len(active) != 1 {
		t.Errorf("GET /facts = %v", out)
	}
	doc := map[string]any{"text": "A paragraph that is long enough to keep.", "source": "text:doc"}
	if out := api.expect(200, "POST", "/ingest", doc); out["added"] != 1.0 {
		t.Errorf("POST /ingest = %v", out)
	}
	api.expect(200, "POST", "/checkpoint", map[string]any{"items": []any{map[string]any{"text": "a lesson learned"}},
		"diary": map[string]any{"agent": "me", "entry": "wrapped up"}})
	if out := api.expect(200, "GET", "/wakeup", nil); !strings.Contains(out["text"].(string), "status green") {
		t.Errorf("GET /wakeup = %v", out)
	}
}

func TestMCPProfileAndReadOnly(t *testing.T) {
	s := newSandbox(t)
	const fact = "the cache layer is redis"
	s.remember(fact)
	c, stop := s.startMCP("--profile", "core", "--read-only")
	c.call("initialize", map[string]any{"protocolVersion": "2024-11-05",
		"capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "e2e", "version": "0"}})
	c.send(map[string]any{"method": "notifications/initialized"})
	tools, _ := c.call("tools/list", map[string]any{})["tools"].([]any)
	if len(tools) == 0 || len(tools) >= 13 {
		t.Errorf("a read-only core server offers %d tools, want fewer than core's 13", len(tools))
	}
	res := c.call("tools/call", map[string]any{"name": "remember", "arguments": map[string]any{"text": "x"}})
	if res["isError"] != true {
		t.Errorf("remember on a read-only server = %v", res)
	}
	var pack struct{ Text string }
	c.tool("recall_pack", map[string]any{"query": "redis cache", "fence": true}, &pack)
	if !strings.Contains(pack.Text, fact) || !strings.Contains(pack.Text, "<stored-memory-") {
		t.Errorf("recall_pack = %q", pack.Text)
	}
	if err := stop(); err != nil {
		t.Errorf("exit: %v", err)
	}
	if got := s.rows("list"); len(got) != 1 {
		t.Errorf("the store changed: %v", texts(got))
	}
}
