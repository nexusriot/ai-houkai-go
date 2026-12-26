package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

type feedEmbedder struct{}

func (feedEmbedder) Dim() int { return 16 }

func (feedEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		v := make([]float32, 16)
		for n, c := range []byte(text) {
			v[(n+int(c))%16] += float32(c%7) + 1
		}
		out[i] = v
	}
	return out, nil
}

func newFeedServer(t *testing.T) (string, *memory.MemoryStore) {
	t.Helper()
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(filepath.Join(dir, "s"), "test")
	store := memory.NewMemoryStore(backend, feedEmbedder{}, cfg)
	ts := httptest.NewServer(New(store, dir, "test", "").Handler())
	t.Cleanup(ts.Close)
	return ts.URL, store
}

func feedCall(t *testing.T, method, url string, body any) (int, map[string]any, http.Header) {
	t.Helper()
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp.StatusCode, out, resp.Header
}

func feedSeqs(page map[string]any) []float64 {
	out := []float64{}
	changes, _ := page["changes"].([]any)
	for _, c := range changes {
		out = append(out, c.(map[string]any)["seq"].(float64))
	}
	return out
}

func feedRemember(t *testing.T, store *memory.MemoryStore, text string) {
	t.Helper()
	if _, _, _, err := store.Remember(context.Background(), text, memory.RememberOpts{}); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPFeedAndUndoByNumber(t *testing.T) {
	base, store := newFeedServer(t)
	feedRemember(t, store, "over http")
	status, page, _ := feedCall(t, "GET", base+"/changes?since=0&include=after", nil)
	if status != 200 || page["next"] != 1.0 || page["head"] != 1.0 || page["reset"] != false {
		t.Fatalf("page = %d %v", status, page)
	}
	first := page["changes"].([]any)[0].(map[string]any)
	if first["after"].(map[string]any)["text"] != "over http" || first["kind"] != "upsert" {
		t.Fatalf("change = %v", first)
	}
	if _, ids, _ := feedCall(t, "GET", base+"/changes", nil); ids["changes"].([]any)[0].(map[string]any)["after"] != nil {
		t.Fatalf("ids page carries state: %v", ids)
	}
	_, journal, _ := feedCall(t, "GET", base+"/journal", nil)
	if journal["entries"].([]any)[0].(map[string]any)["seq"] != 1.0 {
		t.Fatalf("journal = %v", journal)
	}
	for _, bad := range []string{"include=everything", "limit=0", "since=-1", "since=x"} {
		if status, _, _ := feedCall(t, "GET", base+"/changes?"+bad, nil); status != 400 {
			t.Errorf("%s: status %d", bad, status)
		}
	}
	if status, undone, _ := feedCall(t, "POST", base+"/undo", map[string]any{"seq": 1}); status != 200 ||
		undone["ok"] != true || undone["seq"] != 1.0 {
		t.Fatalf("undo = %d %v", status, undone)
	}
	if status, _, _ := feedCall(t, "POST", base+"/undo", map[string]any{"seq": 77}); status != 404 {
		t.Fatalf("undo of a number never given out: %d", status)
	}
}

func TestWaitingEndsWithAWriteAndBlocksNobody(t *testing.T) {
	base, store := newFeedServer(t)
	feedRemember(t, store, "before")
	type result struct {
		page map[string]any
		at   time.Time
	}
	done := make(chan result, 1)
	go func() {
		_, page, _ := feedCall(t, "GET", base+"/changes?since=1&wait=20", nil)
		done <- result{page, time.Now()}
	}()
	select {
	case got := <-done:
		t.Fatalf("returned with nothing new: %v", got.page)
	case <-time.After(400 * time.Millisecond):
	}
	if status, _, _ := feedCall(t, "GET", base+"/stats", nil); status != 200 {
		t.Fatalf("stats while someone waits: %d", status)
	}
	status, _, _ := feedCall(t, "POST", base+"/memories", map[string]any{"text": "written while someone waits"})
	written := time.Now()
	if status != 201 {
		t.Fatalf("write while someone waits: %d", status)
	}
	select {
	case got := <-done:
		if seqs := feedSeqs(got.page); len(seqs) != 1 || seqs[0] != 2 {
			t.Fatalf("page = %v", got.page)
		}
		// One poll interval, and room for a loaded machine.
		if late := got.at.Sub(written); late > waitPoll+time.Second {
			t.Fatalf("answered %v after the write", late)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not end with the write")
	}
}

func TestWaitingGivesUpAtTheDeadline(t *testing.T) {
	base, store := newFeedServer(t)
	feedRemember(t, store, "quiet")
	started := time.Now()
	_, page, _ := feedCall(t, "GET", base+"/changes?since=1&wait=0.5", nil)
	if len(feedSeqs(page)) != 0 || page["next"] != 1.0 {
		t.Fatalf("page = %v", page)
	}
	if took := time.Since(started); took < 400*time.Millisecond || took > 5*time.Second {
		t.Fatalf("took %v", took)
	}
}

func TestAWaitEndsWhenTheClientGoes(t *testing.T) {
	base, store := newFeedServer(t)
	feedRemember(t, store, "quiet")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/changes?since=1&wait=20", nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("answered although nothing changed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(waiters) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the slot of a client that went away was not given back")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTooManyWaitingClientsAreTurnedAway(t *testing.T) {
	base, _ := newFeedServer(t)
	for i := 0; i < waitMaxClients; i++ {
		waiters <- struct{}{}
	}
	defer func() {
		for i := 0; i < waitMaxClients; i++ {
			<-waiters
		}
	}()
	status, _, headers := feedCall(t, "GET", base+"/changes?wait=5", nil)
	if status != 429 || headers.Get("Retry-After") != "1" {
		t.Fatalf("status %d, Retry-After %q", status, headers.Get("Retry-After"))
	}
	if status, _, _ := feedCall(t, "GET", base+"/changes", nil); status != 200 {
		t.Fatalf("a request that does not wait: %d", status)
	}
}
