package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/configfile"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
)

const coll = "docs"

// env is a private home, a store path, and no real background process.
type env struct {
	t          *testing.T
	dir, home  string
	store      string
	transcript string
	spawned    int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{t: t, dir: dir, home: filepath.Join(dir, "home"),
		store:      filepath.Join(dir, "db", "chroma"),
		transcript: filepath.Join(dir, "session.jsonl")}
	e.write(e.transcript, "")
	if err := os.MkdirAll(e.home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", e.home)
	t.Setenv("AI_HOUKAI_PATH", e.store)
	t.Setenv("AI_HOUKAI_COLLECTION", coll)
	t.Setenv("AI_HOUKAI_CONFIG", "")
	t.Setenv("AI_HOUKAI_SPOOL", "")
	oldSpawn, oldSystem := spawnDrain, configfile.SystemPath
	spawnDrain = func(storePath, collection string) error {
		if storePath != e.store || collection != coll {
			t.Errorf("drain of %s %s", storePath, collection)
		}
		e.spawned++
		return nil
	}
	configfile.SystemPath = filepath.Join(dir, "none.toml")
	t.Cleanup(func() { spawnDrain, configfile.SystemPath = oldSpawn, oldSystem })
	return e
}

func (e *env) write(path, body string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) say(n int, text string) {
	e.t.Helper()
	f, err := os.OpenFile(e.transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	defer f.Close()
	for i := range n {
		fmt.Fprintf(f, `{"type": "user", "sessionId": "sess-1", "message": {"content": "%s %d"}}`+"\n", text, i)
		fmt.Fprintln(f, `{"type": "assistant", "sessionId": "sess-1", "message": {"content": "ok"}}`)
	}
}

func (e *env) config(body string) {
	e.write(filepath.Join(e.home, ".config", "ai_houkai", "config.toml"), "[hooks]\n"+body)
}

func (e *env) raw(event, data string) string {
	var out bytes.Buffer
	Main([]string{"--event", event}, strings.NewReader(data), &out)
	return strings.TrimSuffix(out.String(), "\n")
}

func (e *env) payload(extra map[string]any) string {
	p := map[string]any{"session_id": "sess-1", "transcript_path": e.transcript, "cwd": "/work/My App"}
	for k, v := range extra {
		p[k] = v
	}
	data, err := json.Marshal(p)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(data)
}

func (e *env) fire(event string) string { return e.raw(event, e.payload(nil)) }

func (e *env) quiet(event string) {
	e.t.Helper()
	if got := e.fire(event); got != "{}" {
		e.t.Fatalf("%s: %s", event, got)
	}
}

func (e *env) jobs() []*spool.Job {
	e.t.Helper()
	jobs, err := spool.Pending(e.store, coll)
	if err != nil {
		e.t.Fatal(err)
	}
	return jobs
}

func (e *env) checkpoints() []spool.CheckpointPayload {
	e.t.Helper()
	var out []spool.CheckpointPayload
	for _, j := range e.jobs() {
		var p spool.CheckpointPayload
		if j.Kind != spool.KindCheckpoint {
			continue
		}
		if err := j.Decode(&p); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func (e *env) keys() string {
	var keys []string
	for _, p := range e.checkpoints() {
		keys = append(keys, p.IdempotencyKey)
	}
	return strings.Join(keys, " ")
}

func (e *env) log() string {
	data, _ := os.ReadFile(filepath.Join(e.home, ".ai_houkai", "hooks.log"))
	return string(data)
}

func TestACheckpointEveryFifteenMessages(t *testing.T) {
	e := newEnv(t)
	var seen, want []int
	for i := range 30 {
		e.say(1, "message")
		e.quiet("stop")
		seen, want = append(seen, len(e.jobs())), append(want, (i+1)/15)
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("queued: %v", seen)
	}
	first := e.checkpoints()[0]
	if first.IdempotencyKey != "sess-1:15" || first.Project != "my-app" ||
		first.Agent != "claude-code" || first.SessionID != "sess-1" || first.Topic != nil {
		t.Fatalf("payload: %+v", first)
	}
	lines := strings.Split(first.Entry, "\n")
	head := "CHECKPOINT " + time.Now().Format("2006-01-02") + " | project my-app | session sess-1 | 15 messages"
	if lines[0] != head || lines[1] != "Recent requests:" || len(lines) != 12 || lines[2] != "- message 0" {
		t.Fatalf("entry: %s", first.Entry)
	}
	if e.spawned != 0 || e.log() != "" {
		t.Fatalf("spawned %d, log %s", e.spawned, e.log())
	}
}

func TestFiringTwiceSavesOnce(t *testing.T) {
	e := newEnv(t)
	e.say(15, "message")
	e.quiet("stop")
	e.quiet("stop")
	if len(e.jobs()) != 1 {
		t.Fatal(e.keys())
	}
}

func TestAReenteredStopDoesNothing(t *testing.T) {
	e := newEnv(t)
	e.say(20, "message")
	if got := e.raw("stop", e.payload(map[string]any{"stop_hook_active": true})); got != "{}" ||
		len(e.jobs()) != 0 {
		t.Fatal(got, e.keys())
	}
}

func TestAShortSessionIsSavedWhenItEnds(t *testing.T) {
	e := newEnv(t)
	e.say(3, "message")
	e.quiet("stop")
	state := filepath.Join(e.home, ".ai_houkai", "hook_state", "*.json")
	if left, _ := filepath.Glob(state); len(left) != 1 {
		t.Fatalf("cursor: %v", left)
	}
	e.quiet("session-end")
	if left, _ := filepath.Glob(state); e.keys() != "sess-1:3" || e.spawned != 1 || len(left) != 0 {
		t.Fatal(e.keys(), e.spawned, left)
	}
}

func TestAnEmptySessionLeavesNothing(t *testing.T) {
	e := newEnv(t)
	e.quiet("session-end")
	e.quiet("pre-compact")
	if len(e.jobs()) != 0 {
		t.Fatal(e.keys())
	}
}

func TestCompactionAlwaysSaves(t *testing.T) {
	e := newEnv(t)
	e.say(15, "message")
	e.quiet("stop")
	e.say(1, "message")
	e.quiet("pre-compact")
	if e.keys() != "sess-1:15 sess-1:16" || e.spawned != 1 {
		t.Fatal(e.keys(), e.spawned)
	}
}

func TestARewrittenTranscriptIsCountedAgain(t *testing.T) {
	e := newEnv(t)
	e.say(15, "message")
	e.quiet("stop")
	e.write(e.transcript, "")
	e.say(4, "other")
	e.quiet("stop")
	e.say(14, "other")
	e.quiet("stop")
	if e.keys() != "sess-1:15" {
		t.Fatalf("four of the messages were saved before: %s", e.keys())
	}
	e.say(1, "other")
	e.quiet("stop")
	if e.keys() != "sess-1:15 sess-1:19:1" {
		t.Fatal(e.keys())
	}
}

func TestSecretsNeverReachTheSpool(t *testing.T) {
	e := newEnv(t)
	key := "sk-" + "abcdefghij1234567890"
	e.say(15, "use "+key+" for")
	e.quiet("stop")
	data, err := os.ReadFile(e.jobs()[0].Path)
	if err != nil || !bytes.Contains(data, []byte("REDACTED")) || bytes.Contains(data, []byte(key)) {
		t.Fatalf("%v: %s", err, data)
	}
}

func TestTranscriptsAreQueuedOnlyOnRequest(t *testing.T) {
	e := newEnv(t)
	e.say(15, "message")
	e.quiet("stop")
	e.quiet("pre-compact")
	if n := len(e.jobs()); n != 1 {
		t.Fatalf("%d jobs", n)
	}
	e.config("ingest_transcript = true\n")
	e.quiet("pre-compact")
	jobs := e.jobs()
	last := jobs[len(jobs)-1]
	var got spool.TranscriptPayload
	if err := last.Decode(&got); err != nil || last.Kind != spool.KindTranscript ||
		got != (spool.TranscriptPayload{Path: e.transcript, FormatHint: "claude-code",
			SessionID: "sess-1", Project: "my-app"}) || last.DedupeKey != "transcript:sess-1" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestSessionStartOffersTheSnapshot(t *testing.T) {
	e := newEnv(t)
	e.quiet("session-start")
	if err := spool.WriteSnapshot(e.store, coll, "## What you <remember>\né"); err != nil {
		t.Fatal(err)
	}
	want := `{"hookSpecificOutput": {"hookEventName": "SessionStart", ` +
		`"additionalContext": "## What you <remember>\né"}}`
	if got := e.fire("session-start"); got != want {
		t.Fatalf("got %s", got)
	}
	e.config("wakeup = false\n")
	e.quiet("session-start")
	e.config("wakeup_max_age_days = 1e9\n")
	if got := e.fire("session-start"); got != want {
		t.Fatalf("a very long age: %s", got)
	}
	e.config("")
	e.write(spool.WakeupPath(e.store, coll), fmt.Sprintf(
		"<!-- ai-houkai wake-up, generated_at=%d -->\nold", time.Now().Unix()-8*86400))
	e.quiet("session-start")
}

func TestSettings(t *testing.T) {
	e := newEnv(t)
	e.config("save_interval = 2\ntoast = true\nagent = \"me\"\n")
	e.say(2, "message")
	if got := e.fire("stop"); got != `{"systemMessage": "memory checkpoint saved (2 messages)"}` {
		t.Fatal(got)
	}
	if got := e.checkpoints()[0].Agent; got != "me" {
		t.Fatal(got)
	}
	e.config("enabled = false\n")
	e.say(20, "message")
	e.quiet("stop")
	if len(e.jobs()) != 1 {
		t.Fatal(e.keys())
	}
}

func TestConfigValues(t *testing.T) {
	for _, c := range []struct {
		name  string
		value any
		err   string
	}{
		{"save_interval", int64(0), "[hooks] save_interval must be positive — got 0"},
		{"save_interval", "5", "[hooks] save_interval must be a int — got '5'"},
		{"save_interval", true, "[hooks] save_interval must be a int — got True"},
		{"save_interval", 2.0, "[hooks] save_interval must be a int — got 2.0"},
		{"toast", int64(1), "[hooks] toast must be a bool — got 1"},
		{"agent", int64(1), "[hooks] agent must be a str — got 1"},
		{"spool_interval", -0.5, "[hooks] spool_interval must be positive — got -0.5"},
		{"nope", int64(1), "unknown [hooks] setting(s): nope"},
	} {
		_, err := ConfigFrom(map[string]any{"hooks": map[string]any{c.name: c.value}})
		if err == nil || err.Error() != c.err {
			t.Errorf("%s = %v: %v", c.name, c.value, err)
		}
	}
	if got, err := ConfigFrom(map[string]any{}); err != nil || got != DefaultConfig() {
		t.Errorf("defaults: %+v, %v", got, err)
	}
	got, err := ConfigFrom(map[string]any{"hooks": map[string]any{"wakeup_max_age_days": int64(2)}})
	if err != nil || got.WakeupMaxAgeDays != 2 {
		t.Errorf("a whole number of days: %+v, %v", got, err)
	}
}

func TestTarget(t *testing.T) {
	e := newEnv(t)
	files := map[string]any{"store_path": "~/mem", "collection": "c"}
	for _, c := range []struct {
		path, coll string
		files      map[string]any
		want       [2]string
	}{
		{"", "", nil, [2]string{e.home + "/.ai_houkai/.chroma", "ai_houkai"}},
		{"", "", files, [2]string{e.home + "/mem", "c"}},
		{"~/x", "d", files, [2]string{e.home + "/x", "d"}},
	} {
		t.Setenv("AI_HOUKAI_PATH", c.path)
		t.Setenv("AI_HOUKAI_COLLECTION", c.coll)
		path, name, err := Target(c.files)
		if err != nil || [2]string{path, name} != c.want {
			t.Errorf("%+v: %s %s %v", c, path, name, err)
		}
	}
}

func TestGarbageIsAnsweredWithNothing(t *testing.T) {
	e := newEnv(t)
	for _, data := range []string{"", "not json", "[]", "null", "\xff\xfe", "{}",
		`{"transcript_path": 5, "session_id": []}`} {
		for _, event := range Events() {
			if got := e.raw(event, data); got != "{}" {
				t.Errorf("%s with %q: %s", event, data, got)
			}
		}
	}
}

func TestAMissingTranscriptOrSpoolIsHarmless(t *testing.T) {
	e := newEnv(t)
	e.say(20, "message")
	gone := e.payload(map[string]any{"transcript_path": filepath.Join(e.dir, "gone")})
	if got := e.raw("stop", gone); got != "{}" || e.log() != "" {
		t.Fatal(got, e.log())
	}
	e.write(filepath.Join(e.dir, "file"), "")
	t.Setenv("AI_HOUKAI_SPOOL", filepath.Join(e.dir, "file", "spool"))
	e.quiet("stop")
	if !strings.Contains(e.log(), "ERROR stop: ") {
		t.Fatalf("log: %s", e.log())
	}
	// The failed save was not recorded as done.
	t.Setenv("AI_HOUKAI_SPOOL", filepath.Join(e.dir, "spool2"))
	e.quiet("stop")
	if len(e.jobs()) != 1 {
		t.Fatal(e.keys())
	}
}

func TestBadArgumentsAreAnsweredWithNothing(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{nil, {"--event", "nope"}, {"--event", "stop", "--harness", "x"},
		{"--what"}, {"--event=stop", "extra"}} {
		before := len(e.log())
		var out bytes.Buffer
		Main(args, strings.NewReader("{}"), &out)
		if out.String() != "{}\n" || len(e.log()) == before {
			t.Errorf("%v: %q, log %q", args, out.String(), e.log())
		}
	}
}

func TestAPanicIsLogged(t *testing.T) {
	e := newEnv(t)
	spawnDrain = func(string, string) error { panic("ouch") }
	e.say(1, "message")
	e.quiet("session-end")
	if !strings.Contains(e.log(), "panic: ouch") {
		t.Fatalf("log: %s", e.log())
	}
}

func TestTheLogIsBounded(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if err := logLine(strings.Repeat("x", logBytes/2+10)); err != nil {
			t.Fatal(err)
		}
	}
	if err := logLine("last"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.home, ".ai_houkai")
	logs, _ := filepath.Glob(filepath.Join(dir, "hooks.log*"))
	if !reflect.DeepEqual(logs, []string{dir + "/hooks.log", dir + "/hooks.log.1"}) ||
		!strings.HasSuffix(e.log(), " last\n") {
		t.Fatalf("logs: %v", logs)
	}
}

func TestShorten(t *testing.T) {
	for in, want := range map[string]string{
		" a\n\tb\x1fc ":                   "a b c",
		strings.Repeat("é", 160):          strings.Repeat("é", 160),
		strings.Repeat("é", 161):          strings.Repeat("é", 159) + "…",
		strings.Repeat("x", 158) + " yyy": strings.Repeat("x", 158) + "…",
	} {
		if got := shorten(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestTheHookLoadsNoHeavyPackage(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "../../cmd/ai-houkai-hook").Output()
	if err != nil {
		t.Skip("needs the go command:", err)
	}
	for _, name := range []string{"internal/memory", "internal/vector", "internal/cli", "net/http",
		"spf13/cobra", "bubbletea", "chromem"} {
		if bytes.Contains(out, []byte(name)) {
			t.Errorf("imports %s", name)
		}
	}
}

func TestStopIsQuickOnALargeTranscript(t *testing.T) {
	e := newEnv(t)
	line := `{"type": "assistant", "message": {"content": "` + strings.Repeat("x", 1000) + "\"}}\n"
	e.write(e.transcript, strings.Repeat(line, 50_000_000/len(line)))
	e.quiet("stop")
	e.say(1, "message")
	best := time.Hour
	for range 3 {
		start := time.Now()
		e.quiet("stop")
		best = min(best, time.Since(start))
	}
	if best > 50*time.Millisecond {
		t.Fatalf("took %s", best)
	}
}

// The installed command, with a stand-in for the command line beside it.
func TestTheBinaryEndToEnd(t *testing.T) {
	e := newEnv(t)
	bin := filepath.Join(e.dir, "bin")
	hook := filepath.Join(bin, "ai-houkai-hook")
	build := exec.Command("go", "build", "-o", hook, "../../cmd/ai-houkai-hook")
	build.Env = append(os.Environ(), "HOME="+os.Getenv("HOME"),
		"GOCACHE="+goEnv(t, "GOCACHE"), "GOMODCACHE="+goEnv(t, "GOMODCACHE"))
	if out, err := build.CombinedOutput(); err != nil {
		t.Skipf("cannot build: %v\n%s", err, out)
	}
	args := filepath.Join(e.dir, "args")
	cli := filepath.Join(bin, "houkai")
	e.write(cli, "#!/bin/sh\nprintf '%s\\n' \"$@\" > \""+args+".tmp\" && mv \""+args+".tmp\" \""+args+"\"\n")
	if err := os.Chmod(cli, 0o755); err != nil {
		t.Fatal(err)
	}
	e.say(3, "fix the login page")
	cmd := exec.Command(hook, "--event", "pre-compact")
	cmd.Stdin = strings.NewReader(e.payload(nil))
	out, err := cmd.Output()
	if err != nil || string(out) != "{}\n" {
		t.Fatalf("%q, %v", out, err)
	}
	if e.keys() != "sess-1:3" {
		t.Fatalf("queued %q; log %s", e.keys(), e.log())
	}
	want := strings.Join([]string{"--store", e.store, "--collection", coll, "spool", "drain", "--wait", "10", ""}, "\n")
	var got []byte
	for range 200 {
		if got, err = os.ReadFile(args); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if string(got) != want {
		t.Fatalf("the drain was started with %q; log %s", got, e.log())
	}
}

func goEnv(t *testing.T, name string) string {
	t.Helper()
	cmd := exec.Command("go", "env", name)
	cmd.Env = append(os.Environ(), "HOME="+realHome)
	out, err := cmd.Output()
	if err != nil {
		t.Skip("needs the go command:", err)
	}
	return strings.TrimSpace(string(out))
}

// realHome is read before any test moves HOME; the build cache lives there.
var realHome = os.Getenv("HOME")
