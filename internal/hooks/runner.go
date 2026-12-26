// Package hooks saves and offers memory on a client's lifecycle events,
// without the agent being asked to.
//
// Nothing here opens a store: the hook runs on every assistant turn and has to
// start in milliseconds. See internal/spool for how the work reaches one.
package hooks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/configfile"
	"github.com/nexusriot/ai-houkai-go/internal/privacy"
	"github.com/nexusriot/ai-houkai-go/internal/redact"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

const (
	logBytes   = 1024 * 1024
	stdinBytes = 4 * 1024 * 1024
	// stateDays is how long an idle session keeps its message count.
	stateDays = 30
)

// RedactPrompt is applied to what the user asked before the hook keeps it in
// a state file or queues it in a checkpoint, so that neither holds what the
// store would not. It must be cheap and give the same text when applied
// twice. It removes secrets whatever the privacy tier is; for a store whose
// tier is "redact" (see PrivacyMode) the event adds the PII scanner.
var RedactPrompt = redact.Text

// spawnDrain is replaced in tests, which must not start a process, and
// saveCursor in those that need a save to fail.
var (
	spawnDrain = SpawnDrain
	saveCursor = transcripts.SaveCursor
)

// answer is what the hook tells the client; the zero value says nothing.
type answer struct {
	message string // shown to the user
	context string // given to the agent at the start of a session
}

func quote(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes
	return strings.TrimSuffix(b.String(), "\n")
}

// event is one firing of the hook with everything it needs.
type event struct {
	cfg        Config
	storePath  string
	collection string
	in         Input
	h          harness
	stateDir   string
	// redactPII is set when the store's privacy tier is "redact".
	redactPII bool
}

// private is a prompt as the store would keep it. The kinds are the default
// ones, as in the Python port: a hook does not read pii_kinds.
func (e *event) private(text string) string {
	text = RedactPrompt(text)
	if e.redactPII {
		text, _ = privacy.Redact(text, nil)
	}
	return text
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// session is the host's session id, or a stand-in derived from the file.
func (e *event) session() string {
	if e.in.SessionID != "" {
		return e.in.SessionID
	}
	return hash(e.in.Transcript)[:16]
}

func (e *event) cursorPath() string {
	key := e.in.Transcript
	if !e.h.transcript {
		key = e.in.Harness + ":" + e.in.SessionID
	}
	return filepath.Join(e.stateDir, hash(key)[:24]+".cursor.json")
}

// loadState is the session's message count and latest requests; nil when
// they are not known.
func (e *event) loadState() (*transcripts.Cursor, error) {
	if e.h.transcript {
		cursor, err := e.readTranscript()
		if cursor != nil {
			recent, _ := cursor.State["recent"].([]any)
			kept := make([]any, len(recent))
			for i, line := range recent {
				kept[i] = line
				if text, ok := line.(string); ok {
					kept[i] = e.private(text)
				}
			}
			cursor.State["recent"] = kept
		}
		return cursor, err
	}
	if e.in.SessionID == "" {
		return nil, nil
	}
	cursor := transcripts.LoadCursor(e.cursorPath())
	if cursor == nil || cursor.Recipe != foldRecipe {
		return nil, nil
	}
	return cursor, nil
}

// readTranscript catches up with the conversation; nil when there is no file.
func (e *event) readTranscript() (*transcripts.Cursor, error) {
	info, err := os.Stat(e.in.Transcript)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	before := transcripts.LoadCursor(e.cursorPath())
	cursor, outcome, err := transcripts.Advance(e.in.Transcript, before, foldMessages, foldRecipe)
	if err != nil {
		return nil, err
	}
	if outcome != transcripts.OutcomeOK && before != nil {
		// The count starts over with the file; what was saved stays saved.
		cursor.State["last_save"] = min(number(before.State, "last_save"), number(cursor.State, "count"))
		// It will pass counts it has had before, with other messages behind them.
		cursor.State["rewrites"] = number(before.State, "rewrites") + 1
	}
	return cursor, nil
}

// unsaved is how many messages came after the last checkpoint.
func unsaved(c *transcripts.Cursor) int {
	return number(c.State, "count") - number(c.State, "last_save")
}

// save queues what this event should store.
func (e *event) save(c *transcripts.Cursor) error {
	count := number(c.State, "count")
	session := e.session()
	project := transcripts.ProjectFromCWD(e.in.CWD)
	if project == "" {
		project = "workstation"
	}
	if e.cfg.Checkpoint {
		agent := e.cfg.Agent
		if agent == "" {
			agent = e.in.Harness
		}
		recent, _ := c.State["recent"].([]any)
		key := fmt.Sprintf("%s:%d", session, count)
		if n := number(c.State, "rewrites"); n > 0 {
			key += fmt.Sprintf(":%d", n)
		}
		_, err := spool.Enqueue(e.storePath, e.collection, spool.KindCheckpoint, spool.CheckpointPayload{
			Agent:          agent,
			SessionID:      session,
			Project:        project,
			Entry:          checkpointEntry(project, session, count, recent, time.Now()),
			IdempotencyKey: key,
		}, "checkpoint:"+key)
		if err != nil {
			return err
		}
	}
	c.State["last_save"] = count
	return e.saveTranscript(c)
}

// saveTranscript queues the transcript, if it is to be ingested.
func (e *event) saveTranscript(c *transcripts.Cursor) error {
	if !e.h.transcript {
		// There is no file to read. Said once a session, not on every save.
		if e.cfg.IngestTranscript && c.State["ingest_noted"] != true {
			c.State["ingest_noted"] = true
			return logLine("ingest_transcript is not supported for " + e.in.Harness + "; skipped")
		}
		return nil
	}
	if e.cfg.IngestTranscript {
		session := e.session()
		project := transcripts.ProjectFromCWD(e.in.CWD)
		if project == "" {
			project = "workstation"
		}
		path, err := filepath.Abs(e.in.Transcript)
		if err != nil {
			return err
		}
		_, err = spool.Enqueue(e.storePath, e.collection, spool.KindTranscript, spool.TranscriptPayload{
			Path:       path,
			FormatHint: e.in.Harness,
			SessionID:  session,
			Project:    project,
		}, "transcript:"+session)
		if err != nil {
			return err
		}
	}
	c.State["queued_offset"] = int(c.Offset)
	return nil
}

// onPrompt notes a message for a host that has no transcript to count them in.
func onPrompt(e *event) (answer, error) {
	if e.h.transcript || e.in.SessionID == "" || strings.TrimSpace(e.in.Prompt) == "" {
		return answer{}, nil
	}
	cursor, err := e.loadState()
	if err != nil {
		return answer{}, err
	}
	if cursor == nil {
		cursor = &transcripts.Cursor{Recipe: foldRecipe, State: map[string]any{}}
	}
	addPrompt(cursor.State, e.private(e.in.Prompt))
	return answer{}, saveCursor(e.cursorPath(), cursor)
}

func onStop(e *event) (answer, error) {
	if e.in.Reentered {
		return answer{}, nil
	}
	cursor, err := e.loadState()
	if cursor == nil || err != nil {
		return answer{}, err
	}
	var out answer
	if unsaved(cursor) >= e.cfg.SaveInterval {
		if err := e.save(cursor); err != nil {
			return answer{}, err
		}
		if e.cfg.Toast {
			out.message = fmt.Sprintf("memory checkpoint saved (%d messages)", number(cursor.State, "count"))
		}
	}
	// Last: a job queued twice is dropped by its key, one never queued is lost.
	return out, saveCursor(e.cursorPath(), cursor)
}

// forgetPrompts ends a session counted here. The count stays: a chat that is
// reopened would otherwise reach 15 again and be taken for the checkpoint it
// had.
func (e *event) forgetPrompts(c *transcripts.Cursor) error {
	c.State["recent"] = []any{}
	if err := saveCursor(e.cursorPath(), c); err != nil {
		return err
	}
	states, err := os.ReadDir(e.stateDir)
	if err != nil {
		return err
	}
	oldest := time.Now().Add(-stateDays * 24 * time.Hour)
	for _, entry := range states {
		if !strings.HasSuffix(entry.Name(), ".cursor.json") {
			continue
		}
		// A file that is gone was removed by another session's hook.
		if info, err := entry.Info(); err == nil && info.ModTime().Before(oldest) {
			if err := os.Remove(filepath.Join(e.stateDir, entry.Name())); err != nil &&
				!errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// drain has what is queued filed. That takes a process of its own, which
// loads the whole store, so there is none when nothing is queued.
func (e *event) drain() error {
	pending, err := spool.HasPending(e.storePath, e.collection)
	if err != nil {
		return err
	}
	if pending {
		return spawnDrain(e.storePath, e.collection)
	}
	_, err = spool.PruneFailed(e.storePath, e.collection, time.Now())
	return err
}

func onSessionEnd(e *event) (answer, error) {
	cursor, err := e.loadState()
	if err != nil {
		return answer{}, err
	}
	if cursor != nil {
		if unsaved(cursor) > 0 {
			err = e.save(cursor)
		} else if e.h.transcript && number(cursor.State, "count") > 0 &&
			int(cursor.Offset) != number(cursor.State, "queued_offset") {
			// Nothing new from the user, but the reply went on after the
			// transcript was last queued, as it does past a compaction.
			err = e.saveTranscript(cursor)
		}
		if err != nil {
			return answer{}, err
		}
	}
	if e.h.transcript {
		if err := os.Remove(e.cursorPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return answer{}, err
		}
	} else if cursor != nil {
		if err := e.forgetPrompts(cursor); err != nil {
			return answer{}, err
		}
	}
	return answer{}, e.drain()
}

func onPreCompact(e *event) (answer, error) {
	cursor, err := e.loadState()
	if err != nil {
		return answer{}, err
	}
	if cursor != nil && number(cursor.State, "count") > 0 {
		if err := e.save(cursor); err != nil {
			return answer{}, err
		}
		if err := saveCursor(e.cursorPath(), cursor); err != nil {
			return answer{}, err
		}
	}
	return answer{}, e.drain()
}

func onSessionStart(e *event) (answer, error) {
	if !e.cfg.Wakeup {
		return answer{}, nil
	}
	return answer{context: spool.ReadSnapshot(e.storePath, e.collection, e.cfg.wakeupMaxAge())}, nil
}

var handlers = map[string]func(*event) (answer, error){
	"prompt":        onPrompt,
	"stop":          onStop,
	"session-end":   onSessionEnd,
	"pre-compact":   onPreCompact,
	"session-start": onSessionStart,
}

// Events lists the accepted --event values.
func Events() []string {
	return []string{"prompt", "stop", "session-end", "pre-compact", "session-start"}
}

// call is the command line of one firing.
type call struct {
	event, harness    string
	store, collection string // "" for the configured one
}

func handle(c call, payload map[string]any) (answer, error) {
	files, err := configfile.Load()
	if err != nil {
		return answer{}, err
	}
	cfg, err := ConfigFrom(files)
	if err != nil {
		return answer{}, err
	}
	storePath, collection, err := Target(files)
	if err != nil || !cfg.Enabled {
		return answer{}, err
	}
	if c.store != "" {
		storePath = sidecar.ExpandUser(c.store)
	}
	if c.collection != "" {
		collection = c.collection
	}
	home, err := homeDir()
	if err != nil {
		return answer{}, err
	}
	return handlers[c.event](&event{
		cfg:        cfg,
		storePath:  storePath,
		collection: collection,
		in:         parseInput(c.harness, payload),
		h:          harnesses[c.harness],
		stateDir:   filepath.Join(home, "hook_state"),
		redactPII:  PrivacyMode(files) == privacy.RedactMode,
	})
}

func parseArgs(args []string) (c call, err error) {
	fs := flag.NewFlagSet("ai-houkai-hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.event, "event", "", "")
	fs.StringVar(&c.harness, "harness", "claude-code", "")
	// A client that runs a plain command line has nowhere to put environment.
	fs.StringVar(&c.store, "store", "", "")
	fs.StringVar(&c.collection, "collection", "", "")
	if err := fs.Parse(args); err != nil {
		return call{}, err
	}
	if fs.NArg() > 0 {
		return call{}, fmt.Errorf("unrecognized arguments: %s", strings.Join(fs.Args(), " "))
	}
	if !slices.Contains(Events(), c.event) {
		return call{}, fmt.Errorf("--event must be one of %s — got '%s'",
			strings.Join(Events(), ", "), c.event)
	}
	if !slices.Contains(Harnesses(), c.harness) {
		return call{}, fmt.Errorf("--harness must be one of %s — got '%s'",
			strings.Join(Harnesses(), ", "), c.harness)
	}
	return c, nil
}

func readPayload(stdin io.Reader) (map[string]any, error) {
	data, err := io.ReadAll(io.LimitReader(stdin, stdinBytes))
	if err != nil {
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	if len(data) == 0 {
		return nil, nil
	}
	if !utf8.Valid(data) {
		return nil, errors.New("the hook payload is not UTF-8")
	}
	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("the hook payload is not JSON: %w", err)
	}
	object, ok := payload.(map[string]any)
	if !ok {
		return nil, errors.New("the hook payload is not a JSON object")
	}
	return object, nil
}

func run(c call, stdin io.Reader) (out answer, err error) {
	defer func() {
		if p := recover(); p != nil {
			out, err = answer{}, fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	payload, err := readPayload(stdin)
	if err == nil {
		out, err = handle(c, payload)
	}
	if err != nil {
		return answer{}, fmt.Errorf("%s: %w", c.event, err)
	}
	return out, nil
}

// Main reads one JSON object on stdin and prints one on stdout. It never
// fails, because a memory hook must not break the user's session: what went
// wrong is in ~/.ai_houkai/hooks.log.
func Main(args []string, stdin io.Reader, stdout io.Writer) {
	c, err := parseArgs(args)
	if err != nil {
		_ = logLine("ERROR " + err.Error())
		_, _ = fmt.Fprintln(stdout, "{}")
		return
	}
	out, err := run(c, stdin)
	if err != nil {
		_ = logLine("ERROR " + err.Error())
	}
	// Whatever happened above: Cursor waits for "continue".
	_, _ = fmt.Fprintln(stdout, harnesses[c.harness].render(c.event, out))
}

// logLine appends to the hook log, keeping at most two files of about logBytes.
func logLine(message string) error {
	dir, err := homeDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, "hooks.log")
	if info, err := os.Stat(path); err == nil && info.Size() > logBytes {
		if err := os.Rename(path, path+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02T15:04:05"),
		strings.TrimRight(message, " \t\r\n"))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
