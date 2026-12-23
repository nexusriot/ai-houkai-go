package memory

import (
	"context"
	"math"
	"sort"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Values of ExpandSpec.ScoreBy.
const (
	ScoreByHop   = "hop"
	ScoreByQuery = "query"
)

// ScoreBys is the vocabulary for ExpandSpec.ScoreBy.
var ScoreBys = []string{ScoreByHop, ScoreByQuery}

// nominate returns the pool plus the rows linked from its best k, each on its
// own merit.
//
// Linked rows join the query's result as if the vector search had returned
// them, and everything is scored together. They keep spec.Score of what they
// earn (times spec.Decay per further hop), and only the best spec.Cap stay.
func (s *MemoryStore) nominate(ctx context.Context, hits []vector.Hit, queryVec []float32,
	scored []scoredCand, k int, spec *ExpandSpec,
	scorePool func([]vector.Hit) ([]scoredCand, error), eligible func(Memory) bool,
	expl map[string]map[string]any) ([]scoredCand, error) {

	type origin struct {
		hop int
		rel string
	}
	found, inPool := map[string]origin{}, map[string]bool{}
	for _, sc := range scored {
		inPool[sc.mem.ID] = true
	}
	var frontier []Memory
	for i := 0; i < len(scored) && i < k; i++ {
		frontier = append(frontier, scored[i].mem)
	}
	present := map[string]bool{}
	for _, h := range hits {
		present[h.ID] = true
	}
	all := append([]vector.Hit{}, hits...)
	for hop := 1; hop <= max(spec.Depth, 1); hop++ {
		fresh := map[string]string{}
		var ids []string
		for _, m := range frontier {
			for _, l := range m.Links {
				if _, known := found[l.To]; known || inPool[l.To] || !relAllowed(l.Rel, spec.Rels) {
					continue
				}
				if _, dup := fresh[l.To]; !dup {
					ids = append(ids, l.To)
				}
				fresh[l.To] = l.Rel
			}
		}
		if len(ids) == 0 {
			break
		}
		items, err := s.backend.Get(ctx, ids)
		if err != nil {
			return nil, err
		}
		frontier = nil
		for _, it := range items {
			m := MetadataToMemory(it.ID, it.Content, it.Metadata)
			if !eligible(m) {
				continue
			}
			frontier = append(frontier, m)
			found[m.ID] = origin{hop, fresh[m.ID]}
			// A row the search returned but a filter dropped is already there.
			if !present[m.ID] && len(it.Embedding) > 0 {
				all = append(all, vector.Hit{Item: it, Similarity: vector.CosineSim(queryVec, it.Embedding)})
			}
		}
	}
	if len(found) == 0 {
		return scored, nil
	}
	rescored, err := scorePool(all)
	if err != nil {
		return nil, err
	}
	decay := float64(spec.Decay)
	if decay == 0 {
		decay = 1
	}
	var primary, nominated []scoredCand
	for _, sc := range rescored {
		o, ok := found[sc.mem.ID]
		if !ok {
			primary = append(primary, sc)
			continue
		}
		sc.score *= spec.Score * float32(math.Pow(decay, float64(o.hop-1)))
		nominated = append(nominated, sc)
		if e := expl[sc.mem.ID]; e != nil {
			e["source"], e["rel"], e["hop"], e["score"] = "graph_expansion", o.rel, o.hop, round4(sc.score)
		}
	}
	if len(nominated) > spec.Cap {
		nominated = nominated[:spec.Cap]
	}
	merged := append(primary, nominated...)
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].score > merged[j].score })
	return merged, nil
}
