package memory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Vectors from two models are not comparable, and nothing in the vector store
// records which one wrote them: a store reopened under another model fails on
// a dimension error deep inside the query path or, when the widths happen to
// match, silently ranks by noise. The record lives in a sidecar beside the
// store so it can be inspected with a text editor.

const identityVersion = 1

// EmbedderMismatchError: the configured embedder is not the one that wrote
// this collection.
type EmbedderMismatchError struct{ Msg string }

func (e *EmbedderMismatchError) Error() string { return e.Msg }

type embedderRecord struct {
	Identity  string
	Dimension int
	// Named is false when the identity is only a Go type name, which says
	// nothing about the vector space; such records compare by dimension.
	Named bool
}

func embedderRecordPath(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath),
		"embedder."+sidecar.StoreKey(storePath, collection)+".json")
}

func parseEmbedderRecord(data map[string]any) *embedderRecord {
	identity, ok := data["identity"].(string)
	dim, isNum := data["dimension"].(float64)
	if !ok || !isNum || dim != math.Trunc(dim) {
		return nil
	}
	named := true
	if v, ok := data["named"].(bool); ok {
		named = v
	}
	return &embedderRecord{Identity: identity, Dimension: int(dim), Named: named}
}

func readSidecar(path string) map[string]any {
	data, err := sidecar.ReadJSON(path)
	if err != nil {
		log.Printf("ai-houkai: cannot read %s: %v", path, err)
	}
	return data
}

func loadEmbedderRecord(storePath, collection string) *embedderRecord {
	return parseEmbedderRecord(readSidecar(embedderRecordPath(storePath, collection)))
}

// saveEmbedderRecord is best effort: a read-only directory must not turn a
// successful memory write into a failure.
func saveEmbedderRecord(storePath, collection string, r embedderRecord) {
	path := embedderRecordPath(storePath, collection)
	err := sidecar.WriteJSON(path, map[string]any{
		"version": identityVersion, "collection": collection,
		"store":    sidecar.RealPath(sidecar.ExpandUser(storePath)),
		"identity": r.Identity, "named": r.Named, "dimension": r.Dimension,
		"recorded_at": nowFloat(),
	})
	if err != nil {
		log.Printf("ai-houkai: could not record the embedder identity in %s: %v", path, err)
	}
}

// findMovedRecord finds the record this store left under its previous path,
// if unambiguous. The file name is keyed by the store's real path, so a store
// that was moved or restored from a backup arrives with a record nobody looks
// up. A record whose own store still exists beside this one belongs to that
// sibling, not to us.
func findMovedRecord(storePath, collection string) *embedderRecord {
	parent, own := sidecar.StoreParent(storePath), embedderRecordPath(storePath, collection)
	paths, _ := filepath.Glob(filepath.Join(globEscape(parent), "embedder.*.json"))
	sort.Strings(paths)
	var found []*embedderRecord
	for _, path := range paths {
		if path == own {
			continue
		}
		data := readSidecar(path)
		if data["collection"] != collection {
			continue
		}
		origin, _ := data["store"].(string)
		if origin != "" {
			if filepath.Dir(origin) == parent {
				if _, err := os.Stat(origin); err == nil {
					continue
				}
			}
			// A record of the Python implementation sits under another key and
			// names this very store, whose vectors are not ours.
			if origin == sidecar.RealPath(sidecar.ExpandUser(storePath)) {
				continue
			}
		}
		if r := parseEmbedderRecord(data); r != nil {
			found = append(found, r)
		}
	}
	if len(found) == 1 {
		return found[0]
	}
	return nil
}

func globEscape(p string) string {
	out := make([]rune, 0, len(p))
	for _, r := range p {
		if r == '*' || r == '?' || r == '[' || r == '\\' {
			out = append(out, '\\')
		}
		out = append(out, r)
	}
	return string(out)
}

// CopyEmbedderRecord carries the record along when a collection's vectors are
// copied.
func CopyEmbedderRecord(storePath, src, dst string) {
	if r := loadEmbedderRecord(storePath, src); r != nil {
		saveEmbedderRecord(storePath, dst, *r)
	}
}

// DeleteEmbedderRecord forgets which embedder wrote a collection.
func DeleteEmbedderRecord(storePath, collection string) error {
	return removeIfExists(embedderRecordPath(storePath, collection))
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// embeddingIdentity names the vector space this store's embeddings live in.
// named is false when all we know is the embedder's type.
func (s *MemoryStore) embeddingIdentity() (identity string, named bool) {
	if s.cfg.EmbeddingModel != "" {
		return s.cfg.EmbeddingModel, true
	}
	return fmt.Sprintf("%T", s.embedder), false
}

// storedDim is the width of one stored vector: 0 for an empty collection, -1
// when there are rows but their vectors cannot be read.
func (s *MemoryStore) storedDim(ctx context.Context) int {
	n, err := s.backend.Count(ctx)
	if err != nil {
		return -1
	}
	if n == 0 {
		return 0
	}
	var items []vector.Item
	if d, ok := s.rawBackend.(interface {
		StoredDim(context.Context) (int, error)
	}); ok {
		if dim, err := d.StoredDim(ctx); err == nil && dim > 0 {
			return dim
		}
		return -1
	}
	if items, err = s.backend.All(ctx); err != nil {
		return -1
	}
	for _, it := range items {
		if len(it.Embedding) > 0 {
			return len(it.Embedding)
		}
	}
	return -1
}

// embedderDim is the width the configured embedder produces (0 when
// unreachable), probed at most once per store: a hosted embedder bills it.
func (s *MemoryStore) embedderDim(ctx context.Context) int {
	if d := s.probedDim.Load(); d > 0 {
		return int(d)
	}
	dim, _ := s.ProbeEmbedding(ctx)["dim"].(int)
	return dim
}

func (s *MemoryStore) recordedEmbedder(storedDim int) *embedderRecord {
	if r := loadEmbedderRecord(s.cfg.Path, s.cfg.Collection); r != nil {
		return r
	}
	if storedDim <= 0 {
		return nil // an empty collection has nothing to inherit
	}
	// A record of another width describes some other store.
	if moved := findMovedRecord(s.cfg.Path, s.cfg.Collection); moved != nil && moved.Dimension == storedDim {
		return moved
	}
	return nil
}

func (s *MemoryStore) namesDiffer(r *embedderRecord) bool {
	id, named := s.embeddingIdentity()
	return named && r.Named && r.Identity != id
}

// EmbedderStatus compares the configured embedder with the one that wrote
// this collection, without writing anything. "state" is match, mismatch or
// unknown (an empty collection, or one no record exists for); "ok" is false
// only for a mismatch.
func (s *MemoryStore) EmbedderStatus(ctx context.Context) map[string]any {
	return s.embedderStatus(ctx, func() int { return s.embedderDim(ctx) })
}

// embedderStatus is EmbedderStatus with the embedder's width supplied by the
// caller, who may already know that the embedder does not answer.
func (s *MemoryStore) embedderStatus(ctx context.Context, embedderDim func() int) map[string]any {
	stored := s.storedDim(ctx)
	r := s.recordedEmbedder(stored)
	configured, _ := s.embeddingIdentity()
	out := map[string]any{"ok": true, "state": "unknown", "configured": configured, "recorded": nil}
	if r != nil {
		out["recorded"] = r.Identity
	}
	if r == nil && stored <= 0 {
		return out
	}
	expected := stored
	if r != nil {
		expected = r.Dimension
	}
	dim := embedderDim()
	switch {
	case (r != nil && s.namesDiffer(r)) || (dim > 0 && expected > 0 && dim != expected):
		out["ok"], out["state"] = false, "mismatch"
	case r != nil:
		out["state"] = "match"
	}
	return out
}

// embedderMismatch is an error, or a log line when the operator allowed it.
func (s *MemoryStore) embedderMismatch(recorded string, recordedDim, dim int) error {
	configured, _ := s.embeddingIdentity()
	width := "unknown"
	if recordedDim > 0 {
		width = fmt.Sprint(recordedDim)
	}
	now := ""
	if dim > 0 {
		now = fmt.Sprintf(" (dimension %d)", dim)
	}
	msg := fmt.Sprintf("collection %q was written with embedder %q (dimension %s), but this "+
		"store is configured with %q%s; their vectors are not comparable. Reopen with the "+
		"recorded embedder, or run `houkai rebuild-vectors` to re-embed everything with the new one",
		s.cfg.Collection, recorded, width, configured, now)
	if !s.allowMismatch {
		return &EmbedderMismatchError{Msg: msg}
	}
	log.Printf("ai-houkai: %s (continuing: the mismatch is allowed)", msg)
	return nil
}

// ensureEmbedder refuses to embed into, or query, vectors from another model.
// It runs before the first operation that embeds, never on open, so merely
// opening a store writes no sidecar.
func (s *MemoryStore) ensureEmbedder(ctx context.Context) error {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	if s.identityChecked {
		return nil
	}
	id, named := s.embeddingIdentity()
	r := loadEmbedderRecord(s.cfg.Path, s.cfg.Collection)
	if r != nil && named && r.Named && r.Identity == id {
		// No probe: the first real embedding confirms the width.
		s.identity, s.identityChecked = r, true
		return nil
	}
	stored := s.storedDim(ctx)
	adopted := false
	if r == nil {
		if stored == 0 {
			return nil // empty: recorded after the first successful write
		}
		r = s.recordedEmbedder(stored)
		adopted = r != nil
	}
	if r == nil && stored < 0 {
		return nil // vectors unreadable: let the query path say so
	}
	dim := s.embedderDim(ctx)
	if r != nil {
		if s.namesDiffer(r) || (dim > 0 && dim != r.Dimension) {
			if err := s.embedderMismatch(r.Identity, r.Dimension, dim); err != nil {
				return err
			}
			s.identityChecked = true
			return nil
		}
		if adopted && !s.ReadOnly() {
			saveEmbedderRecord(s.cfg.Path, s.cfg.Collection, *r)
		}
	} else {
		if dim > 0 && dim != stored {
			if err := s.embedderMismatch("unrecorded", stored, dim); err != nil {
				return err
			}
			s.identityChecked = true
			return nil
		}
		if dim == 0 {
			return nil // embedder unreachable: the operation itself will fail
		}
		r = &embedderRecord{Identity: id, Dimension: stored, Named: named}
		if !s.ReadOnly() {
			saveEmbedderRecord(s.cfg.Path, s.cfg.Collection, *r)
			log.Printf("ai-houkai: collection %q has no embedder record; adopted %q (dimension %d)",
				s.cfg.Collection, id, stored)
		}
	}
	s.identity, s.identityChecked = r, true
	return nil
}

// recordEmbedder notes the configured embedder after the first write.
func (s *MemoryStore) recordEmbedder(dim int) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	if s.identityChecked || dim == 0 {
		return
	}
	id, named := s.embeddingIdentity()
	r := embedderRecord{Identity: id, Dimension: dim, Named: named}
	saveEmbedderRecord(s.cfg.Path, s.cfg.Collection, r)
	s.identity, s.identityChecked = &r, true
}

// ErrEmbedderFailed matches an error of the embedding backend itself, as
// opposed to one about the text it was given (see embed.IsRefused).
var ErrEmbedderFailed = errors.New("the embedder failed")

// embedderFailed marks err as ErrEmbedderFailed and reads the same.
type embedderFailed struct{ error }

func (e embedderFailed) Unwrap() []error { return []error{e.error, ErrEmbedderFailed} }

// embed is the only path to the embedder for text that is stored or queried.
func (s *MemoryStore) embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := s.ensureEmbedder(ctx); err != nil {
		return nil, err
	}
	vecs, err := s.embedder.Embed(ctx, texts)
	if err != nil {
		if !embed.IsRefused(err) {
			err = embedderFailed{err}
		}
		return nil, err
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("embed: expected %d vector(s), got %d", len(texts), len(vecs))
	}
	s.identityMu.Lock()
	r := s.identity
	s.identityMu.Unlock()
	if r != nil && !s.allowMismatch {
		for _, v := range vecs {
			if len(v) != r.Dimension {
				// Same model name, different width: the model behind the name
				// changed. Only the embedding itself could reveal that.
				id, _ := s.embeddingIdentity()
				return nil, &EmbedderMismatchError{Msg: fmt.Sprintf(
					"embedder %q no longer produces the %d-dimension vectors collection %q was "+
						"written with (got %d); run `houkai rebuild-vectors`",
					id, r.Dimension, s.cfg.Collection, len(v))}
			}
		}
	}
	return vecs, nil
}

// RebuildVectors re-embeds every memory with the configured embedder, the way
// to move a collection to another model. Every text is embedded before
// anything is written, so an embedder failure leaves the collection as it was.
// Embedding a large store takes minutes, during which others keep using it: the
// rows are read again before the write, so nothing deleted meanwhile comes back
// and no edit is lost.
func (s *MemoryStore) RebuildVectors(ctx context.Context) (int, error) {
	if err := s.refuseWithinScope("rebuild_vectors"); err != nil {
		return 0, err
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return 0, err
	}
	vecOf := map[string][]float32{}
	var items []vector.Item
	for {
		var err error
		if items, err = s.backend.All(ctx); err != nil {
			return 0, err
		}
		var texts []string
		for _, it := range items {
			if _, ok := vecOf[it.Content]; !ok {
				vecOf[it.Content] = nil
				texts = append(texts, it.Content)
			}
		}
		if len(texts) == 0 {
			break
		}
		for start := 0; start < len(texts); start += embedBatch {
			part := texts[start:min(start+embedBatch, len(texts))]
			vecs, err := s.embedder.Embed(ctx, part)
			if err != nil {
				return 0, fmt.Errorf("rebuild vectors: %w (nothing was changed)", err)
			}
			if len(vecs) != len(part) {
				return 0, fmt.Errorf("rebuild vectors: expected %d vectors, got %d", len(part), len(vecs))
			}
			for i, text := range part {
				vecOf[text] = vecs[i]
			}
		}
	}
	for i := range items {
		items[i].Embedding = vecOf[items[i].Content]
	}
	s.identityMu.Lock()
	s.identity, s.identityChecked = nil, false
	s.identityMu.Unlock()
	s.queries.clear()
	if len(items) == 0 {
		// Rebuilt empty: the old record describes nothing any more.
		return 0, DeleteEmbedderRecord(s.cfg.Path, s.cfg.Collection)
	}
	// Through the gateway like any other write, only without the embedder
	// check: this is how a mismatch is repaired.
	ctx, done, err := s.whole(context.WithoutCancel(ctx))
	if err != nil {
		return 0, err
	}
	defer done()
	if err := s.addVectors(waiveQuota(ctx), items); err != nil {
		return 0, err
	}
	s.journalEntry("rebuild_vectors", "", nil, nil, map[string]any{"count": len(items)})
	return len(items), nil
}

// EmbeddersDiffer reports whether the vectors of two collections are on record
// as written by different models, and by which.
func EmbeddersDiffer(storePath, a, b string) (nameA, nameB string, differ bool) {
	x, y := loadEmbedderRecord(storePath, a), loadEmbedderRecord(storePath, b)
	if x == nil || y == nil {
		return "", "", false
	}
	return x.Identity, y.Identity, *x != *y
}
