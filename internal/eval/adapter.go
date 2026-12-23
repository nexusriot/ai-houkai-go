package eval

import (
	"context"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// StoreAdapter bridges *memory.MemoryStore to the Recaller interface.
//
// It lives here rather than in the memory package so eval stays a leaf: the
// store knows nothing about evaluation, and evaluation depends on the store
// only through this one file.
type StoreAdapter struct{ Store *memory.MemoryStore }

// Recall forwards to the store with NoTouch always set — evaluating must never
// perturb access-count or recency, or the second run of the same gold set
// would score differently from the first.
func (a StoreAdapter) Recall(ctx context.Context, query string, k int, o RecallOpts) ([]Hit, error) {
	res, err := a.Store.Recall(ctx, query, k, storeOpts(o))
	if err != nil {
		return nil, err
	}
	hits := make([]Hit, len(res))
	for i, r := range res {
		hits[i] = Hit{ID: r.ID}
	}
	return hits, nil
}

// storeOpts translates the harness's options into the store's.
func storeOpts(o RecallOpts) memory.RecallOpts {
	opts := memory.RecallOpts{
		Mode:           memory.RecallMode(o.Mode),
		Fusion:         memory.FusionMode(o.Fusion),
		Diversity:      o.Diversity,
		DedupThreshold: o.DedupThreshold,
		MinCosine:      o.MinCosine,
		Type:           memory.MemoryType(o.Type),
		Tag:            o.Tag,
		Source:         o.Source,
		NoTouch:        true,
	}
	if o.Graph != nil || o.Entity != nil {
		// Start from the defaults: a bare Graph would leave the core weights
		// zeroed and Recall rejects that.
		w := memory.DefaultWeights()
		if o.Graph != nil {
			w.Graph = *o.Graph
		}
		if o.Entity != nil {
			w.Entity = *o.Entity
		}
		opts.Weights = w
	}
	if o.ExpandRerank {
		opts.Expand = &memory.ExpandSpec{
			Rels:  []string{"refines", "example_of"},
			Depth: 1, Cap: 5, Score: 0.70, Decay: 1.0, Rerank: true,
		}
	}
	return opts
}
