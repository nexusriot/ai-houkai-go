package memory

import (
	"container/list"
	"context"
	"crypto/sha256"
	"sync"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Reads, writes and embeddings for many rows at once, so that what an
// operation costs does not grow with the rows it covers.

// embedBatch is how many texts go into one embedder request.
const embedBatch = 128

// change is a row whose metadata was edited, with its former state and what
// the journal should say about it.
type change struct {
	before map[string]any
	mem    Memory
	meta   map[string]any
}

// writeChanges writes and journals rows whose metadata changed; returns how
// many were done.
func (s *MemoryStore) writeChanges(ctx context.Context, changes []change) (int, error) {
	if len(changes) == 0 {
		return 0, nil
	}
	patches := make([]vector.MetadataPatch, len(changes))
	for i, c := range changes {
		patches[i] = vector.MetadataPatch{ID: c.mem.ID, Meta: MemoryToMetadata(c.mem)}
	}
	ctx, done, err := s.whole(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	n, err := s.backend.UpdateMetadataMany(ctx, patches)
	for _, c := range changes[:n] {
		s.journalEntry("edit", c.mem.ID, c.before, c.mem.ToDict(), c.meta)
	}
	return n, err
}

// patchEach applies every patch it can, calling done for each one written,
// and returns the first error.
func (s *MemoryStore) patchEach(ctx context.Context, patches []vector.MetadataPatch, done func(i int)) error {
	var firstErr error
	for at := 0; at < len(patches); {
		n, err := s.backend.UpdateMetadataMany(ctx, patches[at:])
		if done != nil {
			for i := at; i < at+n; i++ {
				done(i)
			}
		}
		if err == nil {
			break
		}
		if firstErr == nil {
			firstErr = err
		}
		at += n + 1 // skip the one that failed
	}
	return firstErr
}

// load reads the rows of ids that are not in rows yet, and adds them.
func (s *MemoryStore) load(ctx context.Context, rows map[string]Memory, ids []string) error {
	var missing []string
	for _, id := range ids {
		if _, ok := rows[id]; !ok {
			missing = append(missing, id)
		}
	}
	mems, err := s.GetMany(ctx, missing)
	for _, m := range mems {
		rows[m.ID] = m
	}
	return err
}

// embedEach embeds texts in batches. A text the embedder refuses gets its
// error in refused and does not spoil the others; any other error stops it.
func (s *MemoryStore) embedEach(ctx context.Context, texts []string) (vecs [][]float32, refused []error, err error) {
	vecs, refused = make([][]float32, len(texts)), make([]error, len(texts))
	var try func(from, to int) error
	try = func(from, to int) error {
		if from == to {
			return nil
		}
		got, err := s.embed(ctx, texts[from:to])
		switch {
		case err == nil:
			copy(vecs[from:], got)
			return nil
		case !embed.IsRefused(err):
			return err
		case to-from == 1:
			refused[from] = err
			return nil
		}
		mid := (from + to) / 2
		if err := try(from, mid); err != nil {
			return err
		}
		return try(mid, to)
	}
	for from := 0; from < len(texts); from += embedBatch {
		if err := try(from, min(from+embedBatch, len(texts))); err != nil {
			return nil, nil, err
		}
	}
	return vecs, refused, nil
}

// queryCacheSize bounds the query vectors a store remembers.
const queryCacheSize = 256

// queryCache keeps the vectors of recent queries: agents, evaluations and
// packers ask the same thing again, and a hosted embedder bills each time.
type queryCache struct {
	mu    sync.Mutex
	order *list.List // of queryVec, most recent first
	at    map[[32]byte]*list.Element
}

type queryVec struct {
	key [32]byte
	vec []float32
}

func (c *queryCache) get(key [32]byte) []float32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.at[key]
	if !ok {
		return nil
	}
	c.order.MoveToFront(e)
	return e.Value.(queryVec).vec
}

func (c *queryCache) put(key [32]byte, vec []float32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.at[key]; ok {
		return
	}
	if c.at == nil {
		c.at, c.order = map[[32]byte]*list.Element{}, list.New()
	}
	c.at[key] = c.order.PushFront(queryVec{key, vec})
	if c.order.Len() > queryCacheSize {
		oldest := c.order.Back()
		delete(c.at, c.order.Remove(oldest).(queryVec).key)
	}
}

func (c *queryCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.order = nil, nil
}

// embedQueries embeds search queries, asking only for those not seen lately.
func (s *MemoryStore) embedQueries(ctx context.Context, queries []string) ([][]float32, error) {
	// Before the cache: a store of another model must be refused either way.
	if err := s.ensureEmbedder(ctx); err != nil {
		return nil, err
	}
	out := make([][]float32, len(queries))
	keys := make([][32]byte, len(queries))
	var ask []string
	var at []int
	for i, q := range queries {
		keys[i] = sha256.Sum256([]byte(q))
		if out[i] = s.queries.get(keys[i]); out[i] == nil {
			ask, at = append(ask, q), append(at, i)
		}
	}
	if len(ask) == 0 {
		return out, nil
	}
	vecs, err := s.embed(ctx, ask)
	if err != nil {
		return nil, err
	}
	for n, i := range at {
		out[i] = vecs[n]
		s.queries.put(keys[i], vecs[n])
	}
	return out, nil
}
