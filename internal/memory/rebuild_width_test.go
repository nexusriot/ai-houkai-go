package memory

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

func TestRebuildVectorsMovesToAnotherWidth(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "s")
	open := func(dim int, model string) *MemoryStore {
		backend, err := vector.NewChromem(path, "test", dim)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = backend.Close() })
		cfg := DefaultStoreConfig(path, "test")
		cfg.EmbeddingModel = model
		return NewMemoryStore(backend, &stubEmbedder{dim: dim}, cfg)
	}
	for _, text := range []string{"redis holds the sessions", "the office is in Paris"} {
		if _, _, _, err := open(16, "stub:a").Remember(ctx, text, RememberOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := open(8, "stub:b").Recall(ctx, "redis", 1, RecallOpts{}); err == nil {
		t.Error("recall under another model was not refused")
	}
	if n, err := open(8, "stub:b").RebuildVectors(ctx); err != nil || n != 2 {
		t.Fatalf("rebuilt %d, %v", n, err)
	}
	got, err := open(8, "stub:b").Recall(ctx, "redis holds the sessions", 1, RecallOpts{})
	if err != nil || len(got) != 1 || got[0].Text != "redis holds the sessions" {
		t.Errorf("recall after = %v, %v", got, err)
	}
}
