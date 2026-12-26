package httpserver_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/httpserver"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const eraseCanary = "ZEBRAQUARTZ"

// eraseWorld is a served store with two owners' memories; it returns the
// store, the directory everything of it is in, and the server's address.
func eraseWorld(t *testing.T, scope memory.Scope) (*memory.MemoryStore, string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "s")
	backend, err := vector.NewChromem(path, "erase_http", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(path, "erase_http")
	cfg.JournalPath = filepath.Join(dir, "journal.log")
	whole, err := memory.OpenMemoryStore(backend, &stubEmbedder{dim: 16}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for who, text := range map[string]string{"alice": eraseCanary + " alice keeps the harbour ledger", "bob": "bob keeps the lighthouse log"} {
		view, err := whole.Scoped(memory.Scope{OwnerID: who})
		if err != nil {
			t.Fatal(err)
		}
		m, _, _, err := view.Remember(ctx, text+", first wording", memory.RememberOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := view.Edit(ctx, m.ID, memory.EditOpts{Text: &text}); err != nil {
			t.Fatal(err)
		}
	}
	served, err := whole.Scoped(scope)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(httpserver.New(served, path, "erase_http", "").Handler())
	t.Cleanup(ts.Close)
	return whole, dir, ts.URL
}

func eraseLeft(t *testing.T, dir string) int {
	t.Helper()
	left, err := memory.FindResidue(dir, [][]byte{[]byte(eraseCanary)})
	if err != nil {
		t.Fatal(err)
	}
	return len(left)
}

func TestEraseOverHTTP(t *testing.T) {
	store, dir, url := eraseWorld(t, memory.Scope{})
	alice := map[string]any{"owner_id": "alice"}
	status, text := scopedCall(t, "POST", url+"/erase", alice)
	var plan map[string]any
	if err := json.Unmarshal([]byte(text), &plan); err != nil || status != 200 {
		t.Fatalf("plan = %d %s", status, text)
	}
	if plan["applied"] != false || plan["memories"] != 1.0 || plan["journal_entries"] != 2.0 {
		t.Errorf("plan = %s", text)
	}
	if strings.Contains(text, "alice") {
		t.Errorf("the plan names the scope: %s", text)
	}
	if eraseLeft(t, dir) == 0 {
		t.Fatal("counting erased")
	}
	// Applying needs the confirm string, and a scope.
	status, text = scopedCall(t, "POST", url+"/erase", map[string]any{"owner_id": "alice", "apply": true})
	if status != 400 || !strings.Contains(text, `refusing to erase: pass {\"confirm\": \"ERASE\"}`) {
		t.Errorf("no confirm = %d %s", status, text)
	}
	if status, text := scopedCall(t, "POST", url+"/erase", map[string]any{"apply": true, "confirm": "ERASE"}); status != 400 || !strings.Contains(text, "needs a scope") {
		t.Errorf("no scope = %d %s", status, text)
	}
	if status, _ := scopedCall(t, "POST", url+"/erase", map[string]any{"owner_id": " alice"}); status != 400 {
		t.Errorf("an unusable scope = %d", status)
	}
	// Not for a request bound to a scope: that one may not reach past itself.
	confirmed := map[string]any{"owner_id": "alice", "apply": true, "confirm": "ERASE"}
	if status, text := scopedCall(t, "POST", url+"/erase", confirmed, "X-Houkai-Owner", "alice"); status != 400 || !strings.Contains(text, "cannot be run within a scope") {
		t.Errorf("within a scope = %d %s", status, text)
	}
	if eraseLeft(t, dir) == 0 {
		t.Fatal("a refused request erased")
	}
	status, text = scopedCall(t, "POST", url+"/erase", confirmed)
	var receipt map[string]any
	if err := json.Unmarshal([]byte(text), &receipt); err != nil || status != 200 {
		t.Fatalf("erase = %d %s", status, text)
	}
	if receipt["applied"] != true || receipt["complete"] != true || receipt["verified"] != true || receipt["memories"] != 1.0 {
		t.Errorf("receipt = %s", text)
	}
	if n, _ := store.Count(context.Background()); n != 1 {
		t.Errorf("%d memories left", n)
	}
	if eraseLeft(t, dir) != 0 {
		t.Error("the scope is still on disk")
	}
	// verify=false skips the search.
	status, text = scopedCall(t, "POST", url+"/erase", map[string]any{"owner_id": "bob", "apply": true, "confirm": "ERASE", "verify": false})
	if status != 200 || !strings.Contains(text, `"verified":null`) {
		t.Errorf("unverified = %d %s", status, text)
	}
}

func TestEraseIsRefusedOnAServerBoundToAScope(t *testing.T) {
	_, dir, url := eraseWorld(t, memory.Scope{OwnerID: "alice"})
	status, text := scopedCall(t, "POST", url+"/erase", map[string]any{"owner_id": "alice", "apply": true, "confirm": "ERASE"})
	if status != 400 || !strings.Contains(text, "cannot be run within a scope") {
		t.Errorf("erase = %d %s", status, text)
	}
	if eraseLeft(t, dir) == 0 {
		t.Error("a refused request erased")
	}
}
