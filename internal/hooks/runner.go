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
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

const (
	logBytes   = 1024 * 1024
	stdinBytes = 4 * 1024 * 1024
)

// spawnDrain is replaced in tests, which must not start a process.
var spawnDrain = SpawnDrain

// answer is what the hook tells the client; the zero value says nothing.
type answer struct {
	message string // shown to the user
	context string // given to the agent at the start of a session
}

func (a answer) String() string {
	switch {
	case a.message != "":
		return `{"systemMessage": ` + quote(a.message) + `}`
	case a.context != "":
		return `{"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": ` +
			quote(a.context) + `}}`
	}
	return "{}"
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
	stateDir   string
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
	return filepath.Join(e.stateDir, hash(e.in.Transcript)[:24]+".cursor.json")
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

func onStop(e *event) (answer, error) {
	if e.in.Reentered {
		return answer{}, nil
	}
	cursor, err := e.readTranscript()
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
	return out, transcripts.SaveCursor(e.cursorPath(), cursor)
}

func onSessionEnd(e *event) (answer, error) {
	cursor, err := e.readTranscript()
	if err != nil {
		return answer{}, err
	}
	if cursor != nil {
		if unsaved(cursor) > 0 {
			err = e.save(cursor)
		} else if number(cursor.State, "count") > 0 && int(cursor.Offset) != number(cursor.State, "queued_offset") {
			// Nothing new from the user, but the reply went on after the
			// transcript was last queued, as it does past a compaction.
			err = e.saveTranscript(cursor)
		}
		if err != nil {
			return answer{}, err
		}
	}
	if err := os.Remove(e.cursorPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return answer{}, err
	}
	return answer{}, spawnDrain(e.storePath, e.collection)
}

func onPreCompact(e *event) (answer, error) {
	cursor, err := e.readTranscript()
	if err != nil {
		return answer{}, err
	}
	if cursor != nil && number(cursor.State, "count") > 0 {
		if err := e.save(cursor); err != nil {
			return answer{}, err
		}
		if err := transcripts.SaveCursor(e.cursorPath(), cursor); err != nil {
			return answer{}, err
		}
	}
	return answer{}, spawnDrain(e.storePath, e.collection)
}

func onSessionStart(e *event) (answer, error) {
	if !e.cfg.Wakeup {
		return answer{}, nil
	}
	return answer{context: spool.ReadSnapshot(e.storePath, e.collection, e.cfg.wakeupMaxAge())}, nil
}

var handlers = map[string]func(*event) (answer, error){
	"stop":          onStop,
	"session-end":   onSessionEnd,
	"pre-compact":   onPreCompact,
	"session-start": onSessionStart,
}

// Events lists the accepted --event values.
func Events() []string { return []string{"stop", "session-end", "pre-compact", "session-start"} }

func handle(name, harness string, payload map[string]any) (answer, error) {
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
	home, err := homeDir()
	if err != nil {
		return answer{}, err
	}
	return handlers[name](&event{
		cfg:        cfg,
		storePath:  storePath,
		collection: collection,
		in:         parseInput(harness, payload),
		stateDir:   filepath.Join(home, "hook_state"),
	})
}

func parseArgs(args []string) (name, harness string, err error) {
	fs := flag.NewFlagSet("ai-houkai-hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&name, "event", "", "")
	fs.StringVar(&harness, "harness", "claude-code", "")
	if err := fs.Parse(args); err != nil {
		return "", "", err
	}
	if fs.NArg() > 0 {
		return "", "", fmt.Errorf("unrecognized arguments: %s", strings.Join(fs.Args(), " "))
	}
	if !slices.Contains(Events(), name) {
		return "", "", fmt.Errorf("--event must be one of %s — got '%s'",
			strings.Join(Events(), ", "), name)
	}
	if !slices.Contains(Harnesses(), harness) {
		return "", "", fmt.Errorf("--harness must be one of %s — got '%s'",
			strings.Join(Harnesses(), ", "), harness)
	}
	return name, harness, nil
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

func run(args []string, stdin io.Reader) (out answer, err error) {
	defer func() {
		if p := recover(); p != nil {
			out, err = answer{}, fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	name, harness, err := parseArgs(args)
	if err != nil {
		return answer{}, err
	}
	payload, err := readPayload(stdin)
	if err == nil {
		out, err = handle(name, harness, payload)
	}
	if err != nil {
		return answer{}, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// Main reads one JSON object on stdin and prints one on stdout. It never
// fails, because a memory hook must not break the user's session: what went
// wrong is in ~/.ai_houkai/hooks.log.
func Main(args []string, stdin io.Reader, stdout io.Writer) {
	out, err := run(args, stdin)
	if err != nil {
		_ = logLine("ERROR " + err.Error())
	}
	_, _ = fmt.Fprintln(stdout, out)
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
