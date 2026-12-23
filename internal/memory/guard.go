package memory

import (
	"context"
	"errors"

	"github.com/nexusriot/ai-houkai-go/internal/inflight"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// ErrReadOnly is returned by every change attempted on a read-only store.
var ErrReadOnly = errors.New("this store is read-only; reopen it without read-only mode to change it")

// guardedBackend is the store's only way to its vectors. It refuses writes in
// read-only mode, keeps the in-flight marker in place around the writes a
// crash would leave in doubt, and records the embedder after the first rows
// land. Wrapping the backend covers every write path, including future ones.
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
	return g.s.addVectors(ctx, items)
}

// addVectors writes rows whatever embedder is on record, and records the
// configured one if none is.
func (s *MemoryStore) addVectors(ctx context.Context, items []vector.Item) error {
	end := inflight.Begin(s.marker)
	defer end()
	if err := s.rawBackend.Add(ctx, items); err != nil {
		return err
	}
	if len(items) > 0 {
		s.recordEmbedder(len(items[0].Embedding))
	}
	return nil
}

func (g *guardedBackend) UpdateMetadata(ctx context.Context, id string, meta map[string]string) error {
	if g.s.readOnly.Load() {
		return ErrReadOnly
	}
	return g.Backend.UpdateMetadata(ctx, id, meta)
}

func (g *guardedBackend) UpdateMetadataMany(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	if len(patches) == 0 {
		return 0, nil
	}
	if g.s.readOnly.Load() {
		return 0, ErrReadOnly
	}
	return g.Backend.UpdateMetadataMany(ctx, patches)
}

func (g *guardedBackend) Delete(ctx context.Context, ids []string) error {
	if g.s.readOnly.Load() {
		return ErrReadOnly
	}
	end := inflight.Begin(g.s.marker)
	defer end()
	return g.Backend.Delete(ctx, ids)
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
