package memory

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// A packed block goes straight into a model's context. Two memories in it
// that contradict each other read there as if both held, so the block can say
// that they do not. It takes no side: the newer one is not always the right
// one.

const conflictNoteChars = 80

// ConflictInfo is what a response says about conflicts: nothing when they
// were not asked for.
func (p PackResult) ConflictInfo() map[string]any {
	if p.Conflicts == nil {
		return map[string]any{}
	}
	found := make([]map[string]any, len(p.Conflicts))
	for i, c := range p.Conflicts {
		found[i] = map[string]any{"a": c.A.ID, "b": c.B.ID, "reason": c.Reason, "similarity": c.Similarity}
	}
	return map[string]any{"conflicts": found, "conflicts_noted": p.ConflictsNoted}
}

// noteConflicts adds a line for each contradiction among the packed items
// that the budget still has room for. It returns every pair found, noted or
// not, and nil when the caller did not ask.
func noteConflicts(items []PackedMemory, o packSpec, parts *[]string, used *int) ([]Conflict, int) {
	if o.conflicts == nil {
		return nil, 0
	}
	found, noted := []Conflict{}, 0
	if len(items) < 2 {
		return found, 0
	}
	mems := make([]Memory, len(items))
	for i, it := range items {
		mems[i] = it.Memory
	}
	found = append(found, o.conflicts(mems)...)
	for _, c := range found {
		line := conflictNote(c)
		cost := o.countFn(line)
		if *used+cost > o.budget {
			continue // a shorter note further on may still fit
		}
		*parts = append(*parts, line)
		*used += cost
		noted++
	}
	return found, noted
}

// conflictNote is one line saying that two packed memories disagree, and
// which is newer: by when it became true, else by when it was stored.
func conflictNote(c Conflict) string {
	since := func(m Memory) float64 {
		if m.ValidFrom != 0 {
			return m.ValidFrom
		}
		return m.CreatedAt
	}
	newer := "first"
	if since(c.B) >= since(c.A) {
		newer = "second"
	}
	return fmt.Sprintf(`- (conflict) "%s" and "%s" contradict each other; the %s is newer.`,
		noteQuote(c.A.Text), noteQuote(c.B.Text), newer)
}

func noteQuote(text string) string {
	flat := []rune(strings.Join(strings.Fields(text), " "))
	if len(flat) <= conflictNoteChars {
		return string(flat)
	}
	return strings.TrimRight(string(flat[:conflictNoteChars-1]), " ") + "…"
}

// pairVerdict is the kind and reason when two memories this similar conflict:
// of one type, tags not disjoint, and close enough.
func (s *MemoryStore) pairVerdict(a, b Memory, sim, threshold float32) (ConflictKind, string, bool) {
	if a.Type != b.Type || sim < threshold || !tagsOverlap(a, b) {
		return "", "", false
	}
	kind, reason := classifyConflict(a, b, s.cfg.ConflictFn)
	return kind, reason, true
}

// contradictionsAmong returns the pairs of mems that contradict each other, in
// their order.
//
// For a handful of memories about to be shown together: their stored vectors
// are read once and every pair is compared, which a block of fifty lines
// affords and a collection does not.
func (s *MemoryStore) contradictionsAmong(ctx context.Context, mems []Memory) ([]Conflict, error) {
	ids := make([]string, len(mems))
	for i, m := range mems {
		ids[i] = m.ID
	}
	items, err := s.backend.Get(ctx, ids)
	if err != nil {
		return nil, err
	}
	vectors := make(map[string][]float32, len(items))
	for _, it := range items {
		if len(it.Embedding) > 0 {
			vectors[it.ID] = it.Embedding
		}
	}
	found := []Conflict{}
	for i, a := range mems {
		for _, b := range mems[i+1:] {
			va, vb := vectors[a.ID], vectors[b.ID]
			if a.ID == b.ID || va == nil || vb == nil {
				continue
			}
			sim := vector.CosineSim(va, vb)
			if kind, reason, ok := s.pairVerdict(a, b, sim, s.cfg.ConflictThreshold); ok && kind == KindContradiction {
				found = append(found, Conflict{Kind: kind, Reason: reason,
					Similarity: float32(math.Round(float64(sim)*1e4) / 1e4), A: a, B: b})
			}
		}
	}
	return found, nil
}
