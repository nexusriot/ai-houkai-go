package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

type countingEmbedder struct {
	cliTestEmbedder
	requests, texts int
}

func (e *countingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.requests++
	e.texts += len(texts)
	return e.cliTestEmbedder.Embed(ctx, texts)
}

// TestIngestingManySmallFiles: files share embedder requests, and an edit to
// one costs that one only.
func TestIngestingManySmallFiles(t *testing.T) {
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "db", "s"), "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	emb := &countingEmbedder{cliTestEmbedder: cliTestEmbedder{dim: 16}}
	store := memory.NewMemoryStore(backend, emb, memory.DefaultStoreConfig(filepath.Join(dir, "db", "s"), "test"))
	notes := filepath.Join(dir, "notes")
	if err := os.Mkdir(notes, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(i int, text string) {
		if err := os.WriteFile(filepath.Join(notes, fmt.Sprintf("%03d.md", i)), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 200 {
		write(i, fmt.Sprintf("Note number %d is long enough to be kept as a chunk.", i))
	}
	// One file too big to share a request.
	big := make([]string, 150)
	for i := range big {
		big[i] = fmt.Sprintf("Paragraph %d of the large file, long enough to be kept.", i)
	}
	write(200, strings.Join(big, "\n\n"))
	run := func() (int, int) {
		emb.requests, emb.texts = 0, 0
		want(t, store, newIngestCmd(), []string{notes, "-y"})
		return emb.requests, emb.texts
	}
	first, _ := run()
	stored := count(t, store)
	again, _ := run()
	write(7, "Note number 7 was edited and is still long enough.")
	edited, texts := run()
	if os.Getenv("EFFICIENCY_ROWS") != "" {
		fmt.Printf("ROW|ingest 201 files|%d|again %d|one edited %d\n", first, again, edited)
		return
	}
	if first > 6 || again != 0 || edited != 1 || texts != 1 {
		t.Errorf("requests: %d at first, %d again, %d after an edit (%d texts); want at most 6, 0, 1 (1)",
			first, again, edited, texts)
	}
	if n := count(t, store); n != stored {
		t.Errorf("%d memories after an edit, want %d", n, stored)
	}
}
