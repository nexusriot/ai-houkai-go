package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

// Hosts that announce the prompt instead of naming a transcript.

func hostPayload(t *testing.T, host, event string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "hooks", host, event+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

const chat = "5f0c7f1e-8c3e-4a55-9a53-2f1f6f4b7f10"

// host fires the hook as harness would, under the host's own event name.
func (e *env) host(harness, hostEvent, data string) string {
	e.t.Helper()
	event, ok := harnesses[harness].events[hostEvent]
	if !ok {
		e.t.Fatalf("%s has no event %s", harness, hostEvent)
	}
	var out bytes.Buffer
	Main([]string{"--event", event, "--harness", harness}, strings.NewReader(data), &out)
	return strings.TrimSuffix(out.String(), "\n")
}

// cursor fires a recorded Cursor payload, with extra fields over it.
func (e *env) cursor(hostEvent string, extra map[string]any) string {
	e.t.Helper()
	payload := hostPayload(e.t, "cursor", hostEvent)
	for k, v := range extra {
		payload[k] = v
	}
	data, err := json.Marshal(payload)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.host("cursor", hostEvent, string(data))
}

func (e *env) ask(n int, text string) {
	e.t.Helper()
	for i := range n {
		got := e.cursor("beforeSubmitPrompt", map[string]any{"prompt": fmt.Sprintf("%s %d", text, i)})
		if got != `{"continue": true}` {
			e.t.Fatalf("prompt: %s", got)
		}
	}
}

func (e *env) calm(hostEvent string) {
	e.t.Helper()
	if got := e.cursor(hostEvent, nil); got != "{}" {
		e.t.Fatalf("%s: %s", hostEvent, got)
	}
}

func (e *env) states() []string {
	left, _ := filepath.Glob(filepath.Join(e.home, ".ai_houkai", "hook_state", "*"))
	return left
}

func TestEveryFixtureHasAHandler(t *testing.T) {
	for _, host := range []string{"cursor", "opencode"} {
		files, _ := filepath.Glob(filepath.Join("testdata", "hooks", host, "*.json"))
		if len(files) == 0 {
			t.Fatalf("no fixtures for %s", host)
		}
		for _, f := range files {
			name := strings.TrimSuffix(filepath.Base(f), ".json")
			if _, ok := harnesses[host].events[name]; !ok {
				t.Errorf("%s: no event %s", host, name)
			}
		}
	}
	for name, h := range harnesses {
		for hostEvent, event := range h.events {
			if handlers[event] == nil || !slices.Contains(Events(), event) {
				t.Errorf("%s %s runs %q, which nothing handles", name, hostEvent, event)
			}
		}
		if got := HostEvents(name); len(got) != len(h.events) {
			t.Errorf("HostEvents(%s) = %v", name, got)
		}
	}
	if len(handlers) != len(Events()) || HostEvents("nope") != nil {
		t.Errorf("events %v, handlers %d", Events(), len(handlers))
	}
}

func TestFifteenPromptsMakeOneCheckpoint(t *testing.T) {
	e := newEnv(t)
	e.ask(14, "request")
	e.calm("stop")
	if len(e.jobs()) != 0 {
		t.Fatal(e.keys())
	}
	e.ask(1, "the last")
	for range 3 {
		e.calm("stop")
	}
	if e.keys() != chat+":15" {
		t.Fatal(e.keys())
	}
	job := e.checkpoints()[0]
	if job.Agent != "cursor" || job.Project != "app" || job.SessionID != chat ||
		!strings.HasSuffix(job.Entry, "- the last 0") || strings.Count(job.Entry, "\n- ") != 10 {
		t.Fatalf("%+v", job)
	}
	if e.spawned != 0 || e.log() != "" {
		t.Fatal(e.spawned, e.log())
	}
}

func TestACursorSessionIsSavedWhenItEnds(t *testing.T) {
	e := newEnv(t)
	e.ask(3, "request")
	e.calm("sessionEnd")
	e.calm("sessionEnd")
	if e.keys() != chat+":3" || e.spawned == 0 {
		t.Fatal(e.keys(), e.spawned)
	}
}

// Counting from zero would repeat an idempotency key, and the second
// checkpoint would be dropped as a copy of the first.
func TestAReopenedChatGoesOnCounting(t *testing.T) {
	e := newEnv(t)
	e.ask(3, "request")
	e.calm("sessionEnd")
	e.ask(3, "later")
	e.calm("sessionEnd")
	if e.keys() != chat+":3 "+chat+":6" {
		t.Fatal(e.keys())
	}
	if entry := e.checkpoints()[1].Entry; strings.Contains(strings.SplitN(entry, "\n", 3)[2], "request") {
		t.Fatalf("the first visit's requests were saved again: %s", entry)
	}
}

func TestEndingForgetsThePromptsAndOldSessions(t *testing.T) {
	e := newEnv(t)
	e.ask(1, "private words")
	dir := filepath.Join(e.home, ".ai_houkai", "hook_state")
	old := filepath.Join(dir, "old.cursor.json")
	e.write(old, "{}")
	e.write(filepath.Join(dir, "notes.txt"), "someone else's")
	long := time.Now().Add(-(stateDays*24 + 1) * time.Hour)
	for _, name := range []string{"old.cursor.json", "notes.txt"} {
		if err := os.Chtimes(filepath.Join(dir, name), long, long); err != nil {
			t.Fatal(err)
		}
	}
	e.calm("sessionEnd")
	left := e.states()
	if len(left) != 2 || slices.Contains(left, old) {
		t.Fatalf("left: %v", left)
	}
	for _, path := range left {
		if data, _ := os.ReadFile(path); bytes.Contains(data, []byte("private")) {
			t.Fatalf("%s still holds the prompt: %s", path, data)
		}
	}
}

func TestCursorCompactionSaves(t *testing.T) {
	e := newEnv(t)
	e.calm("preCompact")
	if e.spawned != 0 {
		t.Fatal("a process of its own, to find nothing to do")
	}
	e.ask(2, "request")
	e.calm("preCompact")
	if e.keys() != chat+":2" || e.spawned != 1 {
		t.Fatal(e.keys(), e.spawned)
	}
}

func TestPromptsAreRedactedBeforeTheyAreWritten(t *testing.T) {
	e := newEnv(t)
	key := "sk-" + "abcdefghij1234567890"
	e.cursor("beforeSubmitPrompt", map[string]any{"prompt": "use " + key + " for this"})
	e.calm("preCompact")
	written := ""
	_ = filepath.WalkDir(e.dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".json") {
			data, _ := os.ReadFile(path)
			written += string(data)
		}
		return nil
	})
	if !strings.Contains(written, "REDACTED") || strings.Contains(written, key) {
		t.Fatal(written)
	}
}

// RedactPrompt is where a privacy tier comes in: what it removes reaches
// neither the state file nor a queued job, for either kind of host.
func TestRedactPromptCoversWhatIsKeptAndQueued(t *testing.T) {
	e := newEnv(t)
	old := RedactPrompt
	t.Cleanup(func() { RedactPrompt = old })
	RedactPrompt = func(s string) string { return strings.ReplaceAll(old(s), "alice@example.com", "[PII]") }
	e.cursor("beforeSubmitPrompt", map[string]any{"prompt": "write to alice@example.com"})
	e.calm("preCompact")
	e.say(1, "ask alice@example.com about")
	e.quiet("pre-compact")
	if n := len(e.checkpoints()); n != 2 {
		t.Fatalf("%d checkpoints", n)
	}
	for _, path := range append(e.states(), e.jobs()[0].Path, e.jobs()[1].Path) {
		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, []byte("alice@")) || !bytes.Contains(data, []byte("[PII]")) {
			t.Errorf("%s: %s %v", path, data, err)
		}
	}
}

func TestCursorSessionStartOffersTheSnapshot(t *testing.T) {
	e := newEnv(t)
	e.calm("sessionStart")
	if err := spool.WriteSnapshot(e.store, coll, "likes tabs"); err != nil {
		t.Fatal(err)
	}
	if got := e.cursor("sessionStart", nil); got != `{"additional_context": "likes tabs"}` {
		t.Fatal(got)
	}
	if err := spool.WriteSnapshot(e.store, coll, strings.Repeat("é", 20_000)); err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(e.cursor("sessionStart", nil)), &out); err != nil ||
		out["additional_context"] != strings.Repeat("é", cursorContextChars) {
		t.Fatalf("%v, %d characters", err, len([]rune(out["additional_context"])))
	}
	e.write(spool.WakeupPath(e.store, coll), fmt.Sprintf(
		"<!-- ai-houkai wake-up, generated_at=%d -->\nold", time.Now().Unix()-30*86400))
	e.calm("sessionStart")
}

func TestOpenCodeIsAnsweredForItsPlugin(t *testing.T) {
	e := newEnv(t)
	fire := func(event, payload string) string {
		var out bytes.Buffer
		Main([]string{"--harness", "opencode", "--event", event}, strings.NewReader(payload), &out)
		return strings.TrimSuffix(out.String(), "\n")
	}
	if err := spool.WriteSnapshot(e.store, coll, "likes <tabs>"); err != nil {
		t.Fatal(err)
	}
	if got := fire("session-start", `{"session_id": "ses_1", "cwd": "/work/app"}`); got != `{"context": "likes <tabs>"}` {
		t.Fatal(got)
	}
	for i := range 2 {
		if got := fire("prompt", fmt.Sprintf(`{"session_id": "ses_1", "cwd": "/work/app", "prompt": "ask %d"}`, i)); got != "{}" {
			t.Fatal(got)
		}
	}
	if got := fire("stop", `{"session_id": "ses_1", "cwd": "/work/app"}`); got != "{}" || len(e.jobs()) != 0 {
		t.Fatal(got, e.keys())
	}
	if got := fire("session-end", `{"session_id": "ses_1", "cwd": "/work/app"}`); got != "{}" {
		t.Fatal(got)
	}
	job := e.checkpoints()
	if len(job) != 1 || job[0].IdempotencyKey != "ses_1:2" || job[0].Agent != "opencode" || job[0].Project != "app" {
		t.Fatalf("%+v", job)
	}
	// A session of the same name in another client is another session.
	if got := e.cursor("stop", map[string]any{"conversation_id": "ses_1"}); got != "{}" || len(e.jobs()) != 1 {
		t.Fatal(got, e.keys())
	}
}

func TestAPromptIsNeverHeldUp(t *testing.T) {
	for name, data := range map[string]string{
		"empty": "", "malformed": "{bad", "list": "[]", "no session": `{"prompt": 7}`,
		"oversized": `"` + strings.Repeat("x", stdinBytes+9) + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if got := e.host("cursor", "beforeSubmitPrompt", data); got != `{"continue": true}` {
				t.Fatal(got)
			}
			if len(e.jobs()) != 0 || len(e.states()) != 0 {
				t.Fatal(e.keys(), e.states())
			}
		})
	}
}

func TestNorByAFailureInside(t *testing.T) {
	e := newEnv(t)
	old := saveCursor
	t.Cleanup(func() { saveCursor = old })
	saveCursor = func(string, *transcripts.Cursor) error { return errors.New("disk full") }
	if got := e.cursor("beforeSubmitPrompt", nil); got != `{"continue": true}` {
		t.Fatal(got)
	}
	if strings.Count(e.log(), "ERROR prompt: disk full") != 1 {
		t.Fatalf("log: %s", e.log())
	}
	saveCursor = func(string, *transcripts.Cursor) error { panic("ouch") }
	if got := e.cursor("beforeSubmitPrompt", nil); got != `{"continue": true}` ||
		!strings.Contains(e.log(), "panic: ouch") {
		t.Fatal(got, e.log())
	}
}

func TestNorWhenHooksAreOff(t *testing.T) {
	e := newEnv(t)
	e.config("enabled = false\n")
	if got := e.cursor("beforeSubmitPrompt", nil); got != `{"continue": true}` {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(e.home, ".ai_houkai")); !os.IsNotExist(err) {
		t.Fatal("hooks that are off wrote something:", err)
	}
}

func TestIngestTranscriptIsRefusedOnce(t *testing.T) {
	e := newEnv(t)
	e.config("ingest_transcript = true\nsave_interval = 1\n")
	for range 2 {
		e.ask(1, "request")
		e.calm("stop")
	}
	jobs := e.jobs()
	if len(jobs) != 2 || len(e.checkpoints()) != 2 {
		t.Fatalf("%d jobs, %d of them checkpoints", len(jobs), len(e.checkpoints()))
	}
	if n := strings.Count(e.log(), "ingest_transcript is not supported for cursor"); n != 1 {
		t.Fatalf("said %d times: %s", n, e.log())
	}
}

// Claude Code has the prompt in its transcript already.
func TestAPromptEventIsNothingToAHostWithATranscript(t *testing.T) {
	e := newEnv(t)
	if got := e.raw("prompt", e.payload(map[string]any{"prompt": "hello"})); got != "{}" || len(e.states()) != 0 {
		t.Fatal(got, e.states())
	}
}

func TestTheCommandLineNamesTheStore(t *testing.T) {
	e := newEnv(t)
	e.say(3, "message")
	other := filepath.Join(e.dir, "other")
	var spawned []string
	spawnDrain = func(storePath, collection string) error {
		spawned = append(spawned, storePath, collection)
		return nil
	}
	var out bytes.Buffer
	Main([]string{"--event", "session-end", "--store", other, "--collection", "elsewhere"},
		strings.NewReader(e.payload(nil)), &out)
	jobs, err := spool.Pending(other, "elsewhere")
	if out.String() != "{}\n" || len(e.jobs()) != 0 || err != nil || len(jobs) != 1 ||
		!slices.Equal(spawned, []string{other, "elsewhere"}) {
		t.Fatal(out.String(), e.keys(), jobs, err, spawned)
	}
	t.Setenv("HOME", e.home)
	e.say(1, "message")
	Main([]string{"--event", "session-end", "--store", "~/mine"}, strings.NewReader(e.payload(nil)), &out)
	if jobs, _ := spool.Pending(filepath.Join(e.home, "mine"), coll); len(jobs) != 1 {
		t.Fatalf("~ was not expanded: %v", spawned)
	}
}

func TestPrivacyMode(t *testing.T) {
	t.Setenv("AI_HOUKAI_PRIVACY", "")
	for _, c := range []struct {
		env  string
		file any
		want string
	}{
		{"", nil, "off"}, {"", "tag", "tag"}, {"", " Redact ", "redact"}, {"", "nonsense", "redact"},
		{"", int64(1), "redact"}, {"off", "redact", "off"}, {"REDACT", "off", "redact"}, {"x", nil, "redact"},
	} {
		t.Setenv("AI_HOUKAI_PRIVACY", c.env)
		files := map[string]any{}
		if c.file != nil {
			files["privacy"] = c.file
		}
		if got := PrivacyMode(files); got != c.want {
			t.Errorf("env %q, file %v: %s", c.env, c.file, got)
		}
	}
}
