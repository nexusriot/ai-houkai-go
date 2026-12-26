package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// openCapped opens collection "test" of the store in dir with a cap.
func openCapped(t *testing.T, dir string, limit int, policy string) *memory.MemoryStore {
	t.Helper()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(filepath.Join(dir, "s"), "test")
	cfg.JournalPath = filepath.Join(dir, "journal.log")
	cfg.MaxMemories, cfg.QuotaPolicy = limit, policy
	return memory.NewMemoryStore(backend, &hashEmbedder{dim: 16}, cfg)
}

func TestMaintenanceAppliesALoweredCap(t *testing.T) {
	ctx := context.Background()
	for policy, left := range map[string]int{"reject": 10, "lru": 4} {
		dir := t.TempDir()
		open := openCapped(t, dir, 0, "")
		for i := range 10 {
			if _, _, _, err := open.Remember(ctx, fmt.Sprintf("memory %d", i), memory.RememberOpts{}); err != nil {
				t.Fatal(err)
			}
		}
		store := openCapped(t, dir, 5, policy)
		res := Tick(ctx, store, store, Config{DecayEvery: -1, PurgeEvery: -1}, filepath.Join(dir, "state.json"), 1e9)
		if n, _ := store.Count(ctx); res.Err != nil || res.QuotaErr != nil || n != left || res.Evicted != 10-left {
			t.Errorf("%s: %d left, %d evicted, %v %v", policy, n, res.Evicted, res.Err, res.QuotaErr)
		}
	}
}

func TestMaintenanceIndexesLinksOnce(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := openCapped(t, dir, 0, "")
	var ids []string
	for i := range 3 {
		m, _, _, err := store.Remember(ctx, fmt.Sprintf("memory %d", i), memory.RememberOpts{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	// As a version without the index left it.
	if err := os.Remove(memory.LinkIndexPath(store.Config().Path, "test")); err != nil {
		t.Fatal(err)
	}
	for _, dst := range ids[1:] {
		if err := store.Link(ctx, ids[0], dst, ""); err != nil {
			t.Fatal(err)
		}
	}
	off := Config{DecayEvery: -1, PurgeEvery: -1}
	if res := Tick(ctx, store, store, off, "", 1e9); res.LinksIndexed != nil {
		t.Errorf("indexed with links_reindex off: %d", *res.LinksIndexed)
	}
	on := off
	on.LinksReindex = true
	res := Tick(ctx, store, store, on, "", 1e9)
	if res.LinksErr != nil || res.LinksIndexed == nil || *res.LinksIndexed != 2 {
		t.Fatalf("first tick: %v %v", res.LinksIndexed, res.LinksErr)
	}
	if res := Tick(ctx, store, store, on, "", 1e9); res.LinksIndexed != nil || res.LinksErr != nil {
		t.Errorf("second tick indexed again: %v %v", res.LinksIndexed, res.LinksErr)
	}
	if st, _ := store.LinksStatus(ctx); st["indexed"] != true || st["edges"] != 2 {
		t.Errorf("status = %v", st)
	}
	store.EnterReadOnly()
	_ = os.Remove(memory.LinkIndexPath(store.Config().Path, "test"))
	if res := Tick(ctx, store, store, on, "", 1e9); res.LinksIndexed != nil || res.LinksErr != nil {
		t.Errorf("a read-only store: %v %v", res.LinksIndexed, res.LinksErr)
	}
}
