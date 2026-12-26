package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/httpserver"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const (
	scopeAlice = "ALICECANARY"
	scopeBob   = "BOBCANARY"
)

type scopedWorld struct {
	url        string
	store      *memory.MemoryStore
	alice, bob string // one memory of each
}

func scopedStore(t *testing.T, scope memory.Scope) (*memory.MemoryStore, string) {
	t.Helper()
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(dir, "test")
	cfg.JournalPath = filepath.Join(dir, "journal.log")
	cfg.Scope = scope
	store, err := memory.OpenMemoryStore(backend, &stubEmbedder{dim: 16}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return store, dir
}

func newScopedWorld(t *testing.T) scopedWorld {
	t.Helper()
	store, dir := scopedStore(t, memory.Scope{})
	ctx := context.Background()
	w := scopedWorld{store: store}
	if _, _, _, err := store.Remember(ctx, "GLOBALCANARY a note that belongs to nobody", memory.RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	for who, mark := range map[string]string{"alice": scopeAlice, "bob": scopeBob} {
		view, err := store.Scoped(memory.Scope{OwnerID: who})
		if err != nil {
			t.Fatal(err)
		}
		m, _, _, err := view.Remember(ctx, mark+" the parcel depot opens at seven", memory.RememberOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := view.Remember(ctx, mark+" the night shift sorts parcels by region", memory.RememberOpts{}); err != nil {
			t.Fatal(err)
		}
		if who == "alice" {
			w.alice = m.ID
		} else {
			w.bob = m.ID
		}
	}
	ts := httptest.NewServer(httpserver.New(store, dir, "test", "").Handler())
	t.Cleanup(ts.Close)
	w.url = ts.URL
	return w
}

// scopedCall is one request, with the headers given as name, value pairs.
func scopedCall(t *testing.T, method, url string, body any, headers ...string) (int, string) {
	t.Helper()
	var payload io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, payload)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

var asAlice = []string{"X-Houkai-Owner", "alice"}

func TestARequestIsServedWithinItsScope(t *testing.T) {
	w := newScopedWorld(t)
	status, text := scopedCall(t, "POST", w.url+"/recall", map[string]any{"query": "parcel depot", "k": 50}, asAlice...)
	if status != 200 || !strings.Contains(text, scopeAlice) || strings.Contains(text, scopeBob) || strings.Contains(text, "GLOBALCANARY") {
		t.Errorf("recall as alice = %d %s", status, text)
	}
	if status, _ := scopedCall(t, "GET", w.url+"/memories/"+w.bob, nil, asAlice...); status != 404 {
		t.Errorf("bob's memory read as alice = %d", status)
	}
	if status, text := scopedCall(t, "GET", w.url+"/memories/"+w.alice, nil, asAlice...); status != 200 || !strings.Contains(text, `"owner_id":"alice"`) {
		t.Errorf("alice's own = %d %s", status, text)
	}
	if status, _ := scopedCall(t, "DELETE", w.url+"/memories/"+w.bob, nil, asAlice...); status != 404 {
		t.Errorf("bob's memory deleted as alice = %d", status)
	}
	if _, err := w.store.GetByID(context.Background(), w.bob); err != nil {
		t.Errorf("bob's memory is gone: %v", err)
	}
	if !w.store.ScopeOf().IsZero() {
		t.Error("a request left the server's store within its scope")
	}
	status, text = scopedCall(t, "GET", w.url+"/stats", nil, asAlice...)
	if status != 200 || !strings.Contains(text, `"scope":{"owner_id":"alice"}`) || !strings.Contains(text, `"total":2`) {
		t.Errorf("stats as alice = %d %s", status, text)
	}
	if _, text = scopedCall(t, "GET", w.url+"/stats", nil); strings.Contains(text, `"scope"`) || !strings.Contains(text, `"total":5`) {
		t.Errorf("stats without a scope = %s", text)
	}
}

func TestAWriteIsStampedWithTheRequestScope(t *testing.T) {
	w := newScopedWorld(t)
	status, text := scopedCall(t, "POST", w.url+"/memories", map[string]any{"text": "over the wire"},
		"X-Houkai-Owner", "carol", "X-Houkai-Session", " s9 ")
	if status != 200 && status != 201 {
		t.Fatalf("remember = %d %s", status, text)
	}
	var made map[string]any
	_ = json.Unmarshal([]byte(text), &made)
	id, _ := made["id"].(string)
	m, err := w.store.GetByID(context.Background(), id)
	if err != nil || m.Scope() != (memory.Scope{OwnerID: "carol", SessionID: "s9"}) {
		t.Errorf("stored as %v, %v", m.Scope(), err)
	}
}

func TestTheChangeFeedIsScopedToo(t *testing.T) {
	w := newScopedWorld(t)
	status, text := scopedCall(t, "GET", w.url+"/changes?include=full", nil, asAlice...)
	if status != 200 || !strings.Contains(text, scopeAlice) || strings.Contains(text, scopeBob) || strings.Contains(text, w.bob) {
		t.Errorf("changes as alice = %d %s", status, text)
	}
	if _, text = scopedCall(t, "GET", w.url+"/journal?n=50", nil, asAlice...); strings.Contains(text, scopeBob) || strings.Contains(text, w.bob) {
		t.Errorf("journal as alice = %s", text)
	}
}

func TestARequestWithoutHeadersSeesEverything(t *testing.T) {
	w := newScopedWorld(t)
	_, text := scopedCall(t, "POST", w.url+"/recall", map[string]any{"query": "parcel depot", "k": 50})
	if !strings.Contains(text, scopeAlice) || !strings.Contains(text, scopeBob) {
		t.Errorf("recall without a scope = %s", text)
	}
}

func TestAnUnusableScopeIsTheCallersMistake(t *testing.T) {
	w := newScopedWorld(t)
	status, text := scopedCall(t, "GET", w.url+"/stats", nil, "X-Houkai-Owner", strings.Repeat("x", 300))
	if status != 400 || !strings.Contains(text, "owner_id") {
		t.Errorf("an owner of 300 characters = %d %s", status, text)
	}
}

func TestARequestCannotLeaveTheServersScope(t *testing.T) {
	store, dir := scopedStore(t, memory.Scope{OwnerID: "alice"})
	ts := httptest.NewServer(httpserver.New(store, dir, "test", "").Handler())
	defer ts.Close()
	if status, text := scopedCall(t, "GET", ts.URL+"/stats", nil, "X-Houkai-Owner", "bob"); status != 400 || !strings.Contains(text, "cannot be changed") {
		t.Errorf("another owner on a server bound to alice = %d %s", status, text)
	}
	if status, text := scopedCall(t, "GET", ts.URL+"/stats", nil, "X-Houkai-Agent", "planner"); status != 200 ||
		!strings.Contains(text, `"agent_id":"planner"`) || !strings.Contains(text, `"owner_id":"alice"`) {
		t.Errorf("a narrower scope = %d %s", status, text)
	}
	// What works on the whole collection is refused, as the caller's mistake.
	if status, text := scopedCall(t, "POST", ts.URL+"/journal/compact", map[string]any{}); status != 400 || !strings.Contains(text, "whole collection") {
		t.Errorf("compaction on a server bound to a scope = %d %s", status, text)
	}
}

// Requests of two scopes at once: each is answered within its own, and the
// probes, which do not wait for the store, see the server's store throughout.
func TestScopedRequestsDoNotMix(t *testing.T) {
	w := newScopedWorld(t)
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 3 {
			case 0:
				_, text := scopedCall(t, "GET", w.url+"/memories?limit=50", nil, asAlice...)
				if strings.Contains(text, scopeBob) || !strings.Contains(text, scopeAlice) {
					t.Errorf("alice's listing: %s", text)
				}
			case 1:
				_, text := scopedCall(t, "GET", w.url+"/memories?limit=50", nil, "X-Houkai-Owner", "bob")
				if strings.Contains(text, scopeAlice) || !strings.Contains(text, scopeBob) {
					t.Errorf("bob's listing: %s", text)
				}
			default:
				if status, text := scopedCall(t, "GET", w.url+"/health", nil, asAlice...); status != 200 || !strings.Contains(text, `"count":5`) {
					t.Errorf("health = %d %s", status, text)
				}
			}
		}(i)
	}
	wg.Wait()
}
