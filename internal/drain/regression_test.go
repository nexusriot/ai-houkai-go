package drain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// hookEmbedder asks fn before it embeds.
type hookEmbedder struct {
	flatEmbedder
	fn func(texts []string) error
}

func (h *hookEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := h.fn(texts); err != nil {
		return nil, err
	}
	return h.flatEmbedder.Embed(ctx, texts)
}

func newHookStore(t *testing.T, fn func(texts []string) error) (*memory.MemoryStore, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	path := filepath.Join(dir, "db", "s")
	backend, err := vector.NewChromem(path, "test", 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	return memory.NewMemoryStore(backend, &hookEmbedder{fn: fn}, memory.DefaultStoreConfig(path, "test")), path
}

// The embedder being down says nothing about the jobs: they wait for it.
func TestAnEmbedderOutageDoesNotUseUpAttempts(t *testing.T) {
	down := true
	store, path := newHookStore(t, func([]string) error {
		if down {
			return errors.New("dial tcp 127.0.0.1:11434: connection refused")
		}
		return nil
	})
	for _, key := range []string{"a", "b"} {
		enqueue(t, path, spool.KindCheckpoint, spool.CheckpointPayload{Agent: "x", Entry: key, IdempotencyKey: key})
	}
	for range spool.MaxAttempts + 2 {
		if res := drain(t, store, Options{}); res.Failed != 0 || res.Remaining != 2 || len(res.Errors) != 1 {
			t.Fatalf("during the outage: %+v", res)
		}
	}
	down = false
	if res := drain(t, store, Options{}); res.Processed != 2 {
		t.Errorf("after the outage: %+v", res)
	}
}

// One text that breaks a working embedder must not hold up the queue for good.
func TestATextTheEmbedderChokesOnIsGivenUp(t *testing.T) {
	store, path := newHookStore(t, func(texts []string) error {
		if strings.Contains(strings.Join(texts, " "), "poison") {
			return errors.New("HTTP 500")
		}
		return nil
	})
	for _, entry := range []string{"poison", "fine"} {
		enqueue(t, path, spool.KindCheckpoint, spool.CheckpointPayload{Agent: "x", Entry: entry, IdempotencyKey: entry})
	}
	if res := drain(t, store, Options{}); res.Processed != 1 {
		t.Errorf("first pass: %+v", res)
	}
	drain(t, store, Options{})
	if res := drain(t, store, Options{}); res.Failed != 1 || res.Remaining != 0 {
		t.Errorf("last pass: %+v", res)
	}
}

// While a transcript is being filed its job stops a hook from queueing it
// again, so what was appended meanwhile must be picked up regardless.
func TestATranscriptThatGrowsWhileItIsFiledIsFiledAgain(t *testing.T) {
	file := filepath.Join(t.TempDir(), "s.jsonl")
	say := func(question string, n int) {
		f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fmt.Fprintf(f, `{"type":"user","sessionId":"s","uuid":"%d","message":{"role":"user","content":"%s"}}`+"\n", n, question)
		fmt.Fprintf(f, `{"type":"assistant","sessionId":"s","uuid":"%da","message":{"role":"assistant","content":"Run the script and restart the pods afterwards, then check them."}}`+"\n", n)
	}
	say("How do we rotate the certificates in production?", 1)
	job := spool.TranscriptPayload{Path: file, SessionID: "s"}
	var path string
	grown := false
	var store *memory.MemoryStore
	store, path = newHookStore(t, func([]string) error {
		if !grown {
			grown = true
			say("And how do we restore ZEBRA backups from the cold bucket?", 2)
			if got, err := spool.Enqueue(path, "test", spool.KindTranscript, job, "transcript:s"); got != "" || err != nil {
				t.Errorf("Enqueue = %q, %v; this test needs it refused", got, err)
			}
		}
		return nil
	})
	if _, err := spool.Enqueue(path, "test", spool.KindTranscript, job, "transcript:s"); err != nil {
		t.Fatal(err)
	}
	if res := drain(t, store, Options{}); res.Remaining != 1 {
		t.Errorf("first pass: %+v, want the job kept", res)
	}
	if res := drain(t, store, Options{}); res.Processed != 1 || res.Remaining != 0 {
		t.Errorf("second pass: %+v", res)
	}
	mems, err := store.ListRecent(context.Background(), 100, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mems {
		if strings.Contains(m.Text, "ZEBRA") {
			return
		}
	}
	t.Errorf("the tail is not in any of %d chunks", len(mems))
}

func TestAnUnreadableJobDoesNotBlockTheOthers(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	store, path := newStore(t)
	enqueue(t, path, spool.KindCheckpoint, spool.CheckpointPayload{Agent: "x", Entry: "a", IdempotencyKey: "a"})
	jobs, err := spool.Pending(path, "test")
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	if err := os.Chmod(jobs[0].Path, 0); err != nil {
		t.Fatal(err)
	}
	enqueue(t, path, spool.KindCheckpoint, spool.CheckpointPayload{Agent: "x", Entry: "b", IdempotencyKey: "b"})
	if res := drain(t, store, Options{}); res.Processed != 1 || res.Remaining != 1 {
		t.Errorf("drain = %+v", res)
	}
}

// What was deleted must not be handed to the next session.
func TestKeepSnapshotDropsRetractedText(t *testing.T) {
	ctx := context.Background()
	budget := func() int { return 0 }
	store, path := newStore(t)
	has := func(text string) bool { return strings.Contains(spool.ReadSnapshot(path, "test", time.Hour), text) }
	keep := func() {
		t.Helper()
		if err := KeepSnapshot(ctx, store, budget); err != nil {
			t.Fatal(err)
		}
	}
	gone, _, _, err := store.Remember(ctx, "The password is PURPLE", memory.RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	reworded, _, _, _ := store.Remember(ctx, "The server is called ORANGE", memory.RememberOpts{})

	// Without a snapshot there is nothing to correct, and none is made.
	other, _, _, _ := store.Remember(ctx, "passing", memory.RememberOpts{})
	store.Forget(ctx, other.ID)
	keep()
	if _, err := os.Stat(spool.WakeupPath(path, "test")); err == nil {
		t.Error("a snapshot appeared where there was none")
	}

	if err := RefreshSnapshot(ctx, store, 0); err != nil || !has("PURPLE") || !has("ORANGE") {
		t.Fatalf("no snapshot to test with: %v", err)
	}
	store.Forget(ctx, gone.ID)
	keep()
	if has("PURPLE") || !has("ORANGE") {
		t.Error("the snapshot still has the forgotten memory, or lost another")
	}
	text := "The server is called GREEN"
	if _, err := store.Edit(ctx, reworded.ID, memory.EditOpts{Text: &text}); err != nil {
		t.Fatal(err)
	}
	keep()
	if has("ORANGE") || !has("GREEN") {
		t.Error("the snapshot has the old wording")
	}
}
