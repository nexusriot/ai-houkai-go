package eval

import (
	"context"
	"slices"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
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

// StoreResolver resolves a gold set against store: unique id prefixes, and
// spans over the live memories of their source. Source cards are left out of
// a span's answer, as a summary is not the passage. The memories are read
// once, on the first span.
func StoreResolver(ctx context.Context, store *memory.MemoryStore) Resolver {
	var bySource map[string][]memory.Memory
	return Resolver{
		ID: func(id string) (string, error) {
			if len(id) == 36 { // already a full UUID
				return id, nil
			}
			mem, err := store.GetByID(ctx, id)
			return mem.ID, err
		},
		Span: func(span Span) ([]string, error) {
			if bySource == nil {
				mems, err := store.ListRecentPage(ctx, memory.ListRecentOpts{IncludeExpired: true})
				if err != nil {
					return nil, err
				}
				bySource = map[string][]memory.Memory{}
				for _, m := range mems {
					if m.Source != "" && !slices.Contains(m.Tags, cards.Tag) {
						bySource[m.Source] = append(bySource[m.Source], m)
					}
				}
			}
			var ids []string
			want := SpanText(span.Text)
			for _, m := range bySource[span.Source] {
				if strings.Contains(SpanText(m.Text), want) {
					ids = append(ids, m.ID)
				}
			}
			return ids, nil
		},
	}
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
	if o.Graph != nil || o.Entity != nil || o.Utility != nil {
		// Start from the defaults: a bare Graph would leave the core weights
		// zeroed and Recall rejects that.
		w := memory.DefaultWeights()
		if o.Graph != nil {
			w.Graph = *o.Graph
		}
		if o.Entity != nil {
			w.Entity = *o.Entity
		}
		if o.Utility != nil {
			w.Utility = *o.Utility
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
