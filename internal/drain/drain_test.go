package drain

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

type flatEmbedder struct{}

func (flatEmbedder) Dim() int { return 4 }
func (flatEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0, 0, 0}
	}
	return out, nil
}

// newStore also moves HOME, where the spool lives.
func newStore(t *testing.T) (*memory.MemoryStore, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	path := filepath.Join(dir, "db", "s")
	backend, err := vector.NewChromem(path, "test", 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	return memory.NewMemoryStore(backend, flatEmbedder{}, memory.DefaultStoreConfig(path, "test")), path
}

func enqueue(t *testing.T, path, kind string, payload any) {
	t.Helper()
	if _, err := spool.Enqueue(path, "test", kind, payload, ""); err != nil {
		t.Fatal(err)
	}
}

func drain(t *testing.T, store *memory.MemoryStore, o Options) Result {
	t.Helper()
	res, err := Drain(context.Background(), store, o)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestDrainFilesACheckpointOnce(t *testing.T) {
	store, path := newStore(t)
	job := spool.CheckpointPayload{Agent: "claude-code", SessionID: "s", Entry: "what happened", IdempotencyKey: "k"}
	enqueue(t, path, spool.KindCheckpoint, job)
	enqueue(t, path, spool.KindCheckpoint, job)
	if res := drain(t, store, Options{}); res.Processed != 2 || res.Remaining != 0 || len(res.Errors) != 0 {
		t.Fatalf("drain = %+v", res)
	}
	entries, err := store.DiaryRead(context.Background(), "claude-code", 10, "", 0)
	if err != nil || len(entries) != 1 {
		t.Errorf("entries = %v, %v; want one", entries, err)
	}
}

func TestDrainIngestsATranscript(t *testing.T) {
	store, path := newStore(t)
	file := filepath.Join(t.TempDir(), "s.jsonl")
	body := `{"type":"user","sessionId":"s","uuid":"1","message":{"role":"user","content":"How do we rotate the certificates in production?"}}
{"type":"assistant","sessionId":"s","uuid":"2","message":{"role":"assistant","content":"Run the rotate command and restart the ingress pods afterwards."}}
`
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	enqueue(t, path, spool.KindTranscript, spool.TranscriptPayload{Path: file, SessionID: "s"})
	if res := drain(t, store, Options{}); res.Processed != 1 || res.ChunksIngested == 0 {
		t.Fatalf("drain = %+v", res)
	}
	sources, err := store.ListSources("transcript:")
	if err != nil || len(sources) != 1 {
		t.Errorf("sources = %v, %v", sources, err)
	}
}

func TestDrainKeepsAFailedJob(t *testing.T) {
	store, path := newStore(t)
	enqueue(t, path, spool.KindTranscript, spool.TranscriptPayload{Path: "/does/not/exist.jsonl"})
	res := drain(t, store, Options{})
	if res.Processed != 0 || len(res.Errors) != 1 {
		t.Errorf("drain = %+v", res)
	}
	status, err := spool.GetStatus(path, "test")
	if err != nil || status.Pending+status.Failed != 1 {
		t.Errorf("status = %+v, %v; the job must not be lost", status, err)
	}
}

func TestDrainStopsAtMaxJobs(t *testing.T) {
	store, path := newStore(t)
	for _, key := range []string{"a", "b", "c"} {
		enqueue(t, path, spool.KindCheckpoint, spool.CheckpointPayload{Agent: "x", Entry: "entry " + key, IdempotencyKey: key})
	}
	if res := drain(t, store, Options{MaxJobs: 2}); res.Processed != 2 || res.Remaining != 1 {
		t.Errorf("drain = %+v", res)
	}
}

func TestReadOnlyStoreDoesNotDrain(t *testing.T) {
	store, path := newStore(t)
	enqueue(t, path, spool.KindCheckpoint, spool.CheckpointPayload{Agent: "x", Entry: "e", IdempotencyKey: "k"})
	store.EnterReadOnly()
	if res := drain(t, store, Options{}); !res.Skipped || res.Processed != 0 {
		t.Errorf("drain = %+v, want it skipped", res)
	}
}

func TestServiceDrainsInTheBackground(t *testing.T) {
	if !spool.AutoDrain {
		t.Skip("this platform does not drain in the background")
	}
	store, path := newStore(t)
	var lock noLock
	service := Start(store, lock, 0.05, 0)
	if present, err := spool.ServerPresent(path, "test"); err != nil || !present {
		t.Errorf("present = %v, %v while the service runs", present, err)
	}
	enqueue(t, path, spool.KindCheckpoint, spool.CheckpointPayload{Agent: "x", Entry: "from a hook", IdempotencyKey: "k"})
	deadline := time.Now().Add(5 * time.Second)
	for {
		waiting, err := spool.HasPending(path, "test")
		if err != nil {
			t.Fatal(err)
		}
		if !waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the job was never filed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	service.Close()
	if present, _ := spool.ServerPresent(path, "test"); present {
		t.Error("still present after Close")
	}
	if text := spool.ReadSnapshot(path, "test", time.Hour); !strings.Contains(text, "from a hook") {
		t.Errorf("snapshot = %q", text)
	}
}
