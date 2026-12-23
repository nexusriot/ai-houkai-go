package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
)

// A link made through an id prefix must be journaled under the full ids:
// History, StateAt and "undo the newest change to X" all match on them.
func TestLinkByPrefixJournalsFullIDs(t *testing.T) {
	ctx, store := context.Background(), newJournaledMemStore(t)
	a, _, _, _ := store.Remember(ctx, "alpha note", RememberOpts{})
	b, _, _, _ := store.Remember(ctx, "bravo note", RememberOpts{})

	if err := store.Link(ctx, a.ID[:8], b.ID[:8], RelRelated); err != nil {
		t.Fatal(err)
	}
	e := lastJournalEntry(t, store, "link", a.ID)
	if e.Meta["src_id"] != a.ID || e.Meta["dst_id"] != b.ID {
		t.Errorf("link journaled as %v", e.Meta)
	}
	was, err := store.GetAt(ctx, a.ID, nowFloat()+1)
	if err != nil || was == nil || len(was.Links) != 1 {
		t.Errorf("GetAt lost the link: %+v (%v)", was, err)
	}

	if n, err := store.Unlink(ctx, a.ID[:8], b.ID[:8], ""); err != nil || n != 1 {
		t.Fatalf("Unlink = %d, %v", n, err)
	}
	e = lastJournalEntry(t, store, "unlink", a.ID)
	if e.Meta["src_id"] != a.ID || e.Meta["dst_id"] != b.ID {
		t.Errorf("unlink journaled as %v", e.Meta)
	}
}

// A filter is applied after the vector search, so rows nearer to the query
// that fail it must not crowd out the ones that pass.
func TestFilteredRecallReachesPastTheFirstPool(t *testing.T) {
	ctx, store := context.Background(), newTestStore(t)
	const query = "deploy notes"
	want, _, _, err := store.Remember(ctx, "zz completely different wording 12345",
		RememberOpts{Tags: []string{"rare"}, Source: "file:x", Type: Procedural})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		store.Remember(ctx, query, RememberOpts{})
	}
	for name, opts := range map[string]RecallOpts{
		"tag":        {Tag: "rare"},
		"source":     {Source: "file:x"},
		"type":       {Type: Procedural},
		"hybrid tag": {Tag: "rare", Mode: ModeHybrid},
	} {
		hits, err := store.Recall(ctx, query, 3, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].ID != want.ID {
			t.Errorf("%s: got %v, want [%s]", name, idsOf(hits), want.ID)
		}
	}
}

// Rows that are hidden by default must not hide the live ones behind them.
func TestRecallReachesPastSupersededRows(t *testing.T) {
	ctx, store := context.Background(), newTestStore(t)
	live, _, _, _ := store.Remember(ctx, "zz completely different wording 12345", RememberOpts{})
	for i := 0; i < 60; i++ {
		m, _, _, _ := store.Remember(ctx, "deploy notes", RememberOpts{})
		if err := store.Supersede(ctx, m.ID, live.ID); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := store.Recall(ctx, "deploy notes", 3, RecallOpts{})
	if err != nil || len(hits) != 1 || hits[0].ID != live.ID {
		t.Errorf("got %v (%v), want [%s]", idsOf(hits), err, live.ID)
	}
}

// Tokens are lower-cased, stored text is not.
func TestLexicalCorpusIgnoresCase(t *testing.T) {
	ctx, store := context.Background(), newTestStore(t)
	for _, text := range []string{"The Quetzalcoatlus checklist", "RÉSUMÉ of ÜBERMUT", "don't Panicmonger"} {
		m, _, _, _ := store.Remember(ctx, text, RememberOpts{})
		for _, tok := range tokenize(text) {
			if len([]rune(tok)) < 8 {
				continue
			}
			if got := store.lexicalCandidates(ctx, tok, 10); len(got) != 1 || got[0].ID != m.ID {
				t.Errorf("%q does not find %q: %d hit(s)", tok, text, len(got))
			}
		}
	}
}

// The absorbed memory is deleted, so a TTL only the target had would delete
// what the other one was meant to keep.
func TestMergeKeepsTheLongerLifetime(t *testing.T) {
	ctx := context.Background()
	soon, later := nowFloat()+100, nowFloat()+1000
	for _, c := range []struct{ target, other, want float64 }{
		{soon, 0, 0}, {0, soon, 0}, {soon, later, later}, {later, soon, later}, {0, 0, 0},
	} {
		store := newTestStore(t)
		a, _, _, _ := store.Remember(ctx, "target text", RememberOpts{ExpiresAt: &c.target})
		b, _, _, _ := store.Remember(ctx, "other text", RememberOpts{ExpiresAt: &c.other})
		m, err := store.Merge(ctx, a.ID, b.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if d := m.ExpiresAt - c.want; d > 1 || d < -1 {
			t.Errorf("merge(%v, %v) expires at %v, want %v", c.target, c.other, m.ExpiresAt, c.want)
		}
	}
}

// Merging a live memory into a replaced one would hide it from every recall.
func TestMergeRefusesASupersededTarget(t *testing.T) {
	ctx, store := context.Background(), newTestStore(t)
	old, _, _, _ := store.Remember(ctx, "old", RememberOpts{})
	next, _, _, _ := store.Remember(ctx, "next", RememberOpts{})
	other, _, _, _ := store.Remember(ctx, "other", RememberOpts{})
	if err := store.Supersede(ctx, old.ID, next.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Merge(ctx, old.ID, other.ID, ""); !IsValidationError(err) {
		t.Errorf("merge into a superseded memory = %v, want a validation error", err)
	}
	if _, err := store.GetByID(ctx, other.ID); err != nil {
		t.Errorf("the other memory is gone: %v", err)
	}
	// The one that replaced it may absorb it, and be absorbed by it.
	if m, err := store.Merge(ctx, old.ID, next.ID, ""); err != nil || m.SupersededBy != "" {
		t.Errorf("merging the superseder back = %+v, %v", m, err)
	}
}

func TestEmptyIDMatchesNothing(t *testing.T) {
	ctx, store := context.Background(), newTestStore(t)
	store.Remember(ctx, "the only memory", RememberOpts{})
	if m, err := store.GetByID(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetByID(\"\") = %q, %v; want ErrNotFound", m.Text, err)
	}
	if ok, _ := store.Trash(ctx, ""); ok {
		t.Error("Trash(\"\") removed the only memory")
	}
}

// hookEmbedder runs fn before it embeds, standing in for a slow provider.
type hookEmbedder struct {
	stubEmbedder
	fn func()
}

func (h *hookEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if fn := h.fn; fn != nil {
		h.fn = nil
		fn()
	}
	return h.stubEmbedder.Embed(ctx, texts)
}

// Embedding can take seconds. What another process changes meanwhile must
// survive the edit.
func TestTextEditKeepsChangesMadeWhileEmbedding(t *testing.T) {
	ctx, store := context.Background(), newJournaledMemStore(t)
	emb := &hookEmbedder{stubEmbedder: stubEmbedder{dim: 16}}
	editor := NewMemoryStore(store.rawBackend, emb, store.cfg)
	m, _, _, _ := store.Remember(ctx, "first text", RememberOpts{})
	next, _, _, _ := store.Remember(ctx, "successor", RememberOpts{})

	emb.fn = func() {
		if err := store.Supersede(ctx, m.ID, next.ID); err != nil {
			t.Error(err)
		}
		pin := true
		if _, err := store.Edit(ctx, m.ID, EditOpts{Tags: []string{"kept"}, Pinned: &pin}); err != nil {
			t.Error(err)
		}
	}
	text := "second text"
	if _, err := editor.Edit(ctx, m.ID, EditOpts{Text: &text}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetByID(ctx, m.ID)
	if err != nil || got.Text != text || got.SupersededBy != next.ID || !got.Pinned ||
		fmt.Sprint(got.Tags) != "[kept]" {
		t.Errorf("after the edit: %+v (%v)", got, err)
	}

	// A row deleted meanwhile stays deleted.
	emb.fn = func() { store.Forget(ctx, m.ID) }
	text = "third text"
	if _, err := editor.Edit(ctx, m.ID, EditOpts{Text: &text}); !errors.Is(err, ErrNotFound) {
		t.Errorf("edit of a deleted memory = %v, want ErrNotFound", err)
	}
	if _, err := store.GetByID(ctx, m.ID); !errors.Is(err, ErrNotFound) {
		t.Error("the edit brought a deleted memory back")
	}
}

// The journal and the trash hold every memory's text.
func TestJournalAndTrashArePrivate(t *testing.T) {
	ctx, store := context.Background(), newJournaledMemStore(t)
	private := func(path string) {
		t.Helper()
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v", path, st.Mode().Perm())
		}
	}
	a, _, _, _ := store.Remember(ctx, "secret one", RememberOpts{})
	b, _, _, _ := store.Remember(ctx, "secret two", RememberOpts{})
	private(store.Journal().Path)
	store.TrashMany(ctx, []string{a.ID, b.ID})
	private(store.TrashPath())
	if _, ok, err := store.TrashRestore(ctx, a.ID); !ok || err != nil { // rewrites the file
		t.Fatal(ok, err)
	}
	private(store.TrashPath())

	// Files an earlier version left open are closed on the next write.
	os.Chmod(store.Journal().Path, 0o644)
	os.Chmod(store.TrashPath(), 0o644)
	store.Trash(ctx, a.ID)
	private(store.Journal().Path)
	private(store.TrashPath())
}
