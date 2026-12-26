package memory

import (
	"context"
	"errors"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// ErrReadOnly is returned by every change attempted on a read-only store.
var ErrReadOnly = errors.New("this store is read-only; reopen it without read-only mode to change it")

// guardedBackend is the store's only way to its vectors, and the one place
// that changes a row. What must hold for every write is therefore said once:
// read-only mode refuses it, a backup in progress is waited for (the write
// lock), the in-flight marker is in place around the writes a crash would
// leave in doubt, the embedder is checked and recorded, a cap on the
// collection is kept (quota.go) and links that changed are recorded at both
// ends (linkindex.go). Wrapping the backend covers every write path,
// including future ones.
type guardedBackend struct {
	vector.Backend
	s *MemoryStore
}

func (g *guardedBackend) Add(ctx context.Context, items []vector.Item) error {
	if g.s.readOnly.Load() {
		return ErrReadOnly
	}
	// Vectors can arrive ready-made (an import), past the check in embed.
	if err := g.s.ensureEmbedder(ctx); err != nil {
		return err
	}
	if err := g.s.roomForItems(ctx, items); err != nil {
		return err
	}
	return g.s.addVectors(ctx, items)
}

// addVectors writes rows whatever embedder is on record, and records the
// configured one if none is.
func (s *MemoryStore) addVectors(ctx context.Context, items []vector.Item) error {
	ctx, done, err := s.gate(ctx, true)
	if err != nil {
		return err
	}
	defer done()
	items, added, removed := s.linksOfAdd(ctx, items)
	if err := s.rawBackend.Add(ctx, items); err != nil {
		return err
	}
	if len(items) > 0 {
		s.recordEmbedder(len(items[0].Embedding))
	}
	s.linksSeen.note(items)
	// Only now are all of them there to be pointed at.
	s.edgesChanged(ctx, added, removed)
	return nil
}

func (g *guardedBackend) UpdateMetadata(ctx context.Context, id string, meta map[string]string) error {
	_, err := g.UpdateMetadataMany(ctx, []vector.MetadataPatch{{ID: id, Meta: meta}})
	return err
}

func (g *guardedBackend) UpdateMetadataMany(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	if len(patches) == 0 {
		return 0, nil
	}
	if g.s.readOnly.Load() {
		return 0, ErrReadOnly
	}
	ctx, done, err := g.s.gate(ctx, false)
	if err != nil {
		return 0, err
	}
	defer done()
	return g.s.patchWithEdges(ctx, patches)
}

func (g *guardedBackend) Delete(ctx context.Context, ids []string) error {
	if g.s.readOnly.Load() {
		return ErrReadOnly
	}
	ctx, done, err := g.s.gate(ctx, true)
	if err != nil {
		return err
	}
	defer done()
	removed := g.s.linksOfDelete(ctx, ids)
	if err := g.Backend.Delete(ctx, ids); err != nil {
		return err
	}
	g.s.linksSeen.forget(ids)
	g.s.edgesChanged(ctx, nil, removed)
	return nil
}

// The reads are passed on as they are; the gateway only remembers the links
// of what went by, so that a later write of the row knows what they were.

func (g *guardedBackend) Get(ctx context.Context, ids []string) ([]vector.Item, error) {
	items, err := g.Backend.Get(ctx, ids)
	g.s.linksSeen.note(items)
	return items, err
}

func (g *guardedBackend) All(ctx context.Context) ([]vector.Item, error) {
	items, err := g.Backend.All(ctx)
	g.s.linksSeen.note(items)
	return items, err
}

func (g *guardedBackend) SearchDocuments(ctx context.Context, substr string, limit int) ([]vector.Item, error) {
	items, err := g.Backend.SearchDocuments(ctx, substr, limit)
	g.s.linksSeen.note(items)
	return items, err
}

func (g *guardedBackend) SearchMetadata(ctx context.Context, where map[string]string, limit int) ([]vector.Item, error) {
	items, err := g.Backend.SearchMetadata(ctx, where, limit)
	g.s.linksSeen.note(items)
	return items, err
}

func (g *guardedBackend) Query(ctx context.Context, embedding []float32, k int) ([]vector.Hit, error) {
	hits, err := g.Backend.Query(ctx, embedding, k)
	g.s.linksSeen.noteHits(hits)
	return hits, err
}

// EnterReadOnly refuses every change to the collection from here on: recalls
// stop recording access, no sidecar is written, and anything that would
// modify the collection returns ErrReadOnly. There is no way back; reopen the
// store to write again.
func (s *MemoryStore) EnterReadOnly() { s.readOnly.Store(true) }

// ReadOnly reports whether the store refuses changes.
func (s *MemoryStore) ReadOnly() bool { return s.readOnly.Load() }

// refuseIfReadOnly is for work that writes a sidecar before it touches the
// collection.
func (s *MemoryStore) refuseIfReadOnly() error {
	if s.readOnly.Load() {
		return ErrReadOnly
	}
	return nil
}

// LastExit is "unclean" when a process died while writing this store, known
// only to the first store opened since; otherwise "clean".
func (s *MemoryStore) LastExit() string { return s.lastExit }

// TakePinnedChanged reports whether a write touched a pinned memory since the
// last call, and resets the flag. A server refreshes the wake-up snapshot on it.
func (s *MemoryStore) TakePinnedChanged() bool { return s.pinnedChanged.Swap(false) }

// TakeRetracted reports whether text was taken back since the last call (a
// memory deleted, replaced or reworded), and resets the flag. A copy of the
// text kept elsewhere, such as the wake-up snapshot, is out of date then.
func (s *MemoryStore) TakeRetracted() bool { return s.retracted.Swap(false) }
