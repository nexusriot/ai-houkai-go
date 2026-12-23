package vector

import (
	"context"
	"path/filepath"
	"testing"
)

func srcOpen(t *testing.T, dir string, dim int) *ChromemBackend {
	t.Helper()
	b, err := NewChromem(dir, "docs", dim)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCollectionIDNamesOneLife(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	b := srcOpen(t, dir, 3)
	id := func(b *ChromemBackend, name string, create bool) string {
		t.Helper()
		got, err := b.CollectionID(name, create)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := id(b, "docs", false); got != "" {
		t.Fatalf("an id nobody made: %q", got)
	}
	first := id(b, "docs", true)
	if first == "" || id(b, "docs", false) != first || id(srcOpen(t, dir, 3), "docs", true) != first {
		t.Error("the id does not last")
	}
	if id(b, "other", true) == first {
		t.Error("two collections share an id")
	}
	if err := b.DeleteCollection("docs"); err != nil {
		t.Fatal(err)
	}
	if again := id(srcOpen(t, dir, 3), "docs", true); again == first {
		t.Error("a recreated collection kept its id")
	}
}

// A store opened for another width must still say what it holds, and be read.
func TestReadingRowsOfAnotherWidth(t *testing.T) {
	ctx, dir := context.Background(), filepath.Join(t.TempDir(), "s")
	b := srcOpen(t, dir, 3)
	if dim, err := b.StoredDim(ctx); dim != 0 || err != nil {
		t.Errorf("empty collection: %d %v", dim, err)
	}
	if err := b.Add(ctx, []Item{
		{ID: "a", Content: "one", Embedding: []float32{1, 0, 0}, Metadata: map[string]string{"source": "x"}},
		{ID: "b", Content: "two", Embedding: []float32{0, 1, 0}, Metadata: map[string]string{"source": "y"}},
		{ID: "c", Content: "three", Embedding: []float32{0, 0, 1}, Metadata: map[string]string{"source": "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, dim := range []int{3, 5} {
		b := srcOpen(t, dir, dim)
		if got, err := b.StoredDim(ctx); got != 3 || err != nil {
			t.Errorf("opened at %d: StoredDim = %d %v", dim, got, err)
		}
		if items, err := b.All(ctx); len(items) != 3 || err != nil {
			t.Errorf("opened at %d: All = %v %v", dim, items, err)
		}
		for limit, want := range map[int]int{0: 2, 1: 1} {
			items, err := b.SearchMetadata(ctx, map[string]string{"source": "x"}, limit)
			if len(items) != want || err != nil {
				t.Errorf("opened at %d, limit %d: %v %v", dim, limit, items, err)
			}
		}
	}
}
