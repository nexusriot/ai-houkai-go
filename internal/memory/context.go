package memory

import (
	"context"
	"sort"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// A chunk often starts mid-thought. Its neighbours are found by position, so
// nothing is embedded or ranked, and reading them is not counted as a recall.

const (
	// ContextLimit is the most chunks RecallOpts.Context may ask for per side.
	ContextLimit = 10
	// contextMaxChars bounds the neighbour text attached to one hit.
	contextMaxChars = 4000
)

// NearChunk is a chunk beside a hit in the same source.
type NearChunk struct {
	ID         string     `json:"id"`
	Text       string     `json:"text"`
	ChunkIndex int        `json:"chunk_index"`
	Trust      TrustLevel `json:"trust"`
}

// Around is what surrounds a hit in its source, in source order.
type Around struct {
	Before     []NearChunk `json:"context_before"`
	After      []NearChunk `json:"context_after"`
	ChunkIndex int         `json:"chunk_index"`
}

func (a *Around) all() []NearChunk { return append(append([]NearChunk{}, a.Before...), a.After...) }

// rowsOf reads every row filed under one source label.
func (s *MemoryStore) rowsOf(ctx context.Context, source string) ([]Memory, error) {
	items, err := s.backend.SearchMetadata(ctx, map[string]string{"source": source}, 0)
	return itemsToMemories(items), err
}

func itemsToMemories(items []vector.Item) []Memory {
	out := make([]Memory, len(items))
	for i, it := range items {
		out[i] = MetadataToMemory(it.ID, it.Content, it.Metadata)
	}
	return out
}

func (s *MemoryStore) attachContext(ctx context.Context, hits []MemoryWithScore, n int,
	admissible func(Memory) bool) error {
	type place struct {
		source string
		index  int
	}
	wanted, own := map[place]bool{}, map[string]bool{}
	var sources []string
	seen := map[string]bool{}
	for _, h := range hits {
		own[h.ID] = true
		if h.Source == "" || h.ChunkIndex < 0 {
			continue
		}
		if !seen[h.Source] {
			seen[h.Source] = true
			sources = append(sources, h.Source)
		}
		for i := h.ChunkIndex - n; i <= h.ChunkIndex+n; i++ {
			wanted[place{h.Source, i}] = true
		}
	}
	around := map[place]Memory{}
	for _, source := range sources {
		rows, err := s.rowsOf(ctx, source)
		if err != nil {
			return err
		}
		// The live row wins where a replaced one shares its position.
		sort.Slice(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if (a.SupersededBy == "") != (b.SupersededBy == "") {
				return a.SupersededBy != ""
			}
			return a.ID < b.ID
		})
		for _, m := range rows {
			if at := (place{source, m.ChunkIndex}); m.ChunkIndex >= 0 && wanted[at] && admissible(m) {
				around[at] = m
			}
		}
	}
	for i := range hits {
		h := &hits[i]
		a := &Around{Before: []NearChunk{}, After: []NearChunk{}, ChunkIndex: h.ChunkIndex}
		h.Around = a
		if h.Source == "" || h.ChunkIndex < 0 {
			continue
		}
		room := contextMaxChars
		take := func(index int) (NearChunk, bool) {
			m, ok := around[place{h.Source, index}]
			size := utf8.RuneCountInString(m.Text)
			if !ok || own[m.ID] || size > room {
				return NearChunk{}, false
			}
			room -= size
			return NearChunk{m.ID, m.Text, index, TrustOrDefault(m.Trust)}, true
		}
		for step := 1; step <= n; step++ {
			if c, ok := take(h.ChunkIndex - step); ok {
				a.Before = append([]NearChunk{c}, a.Before...)
			}
			if c, ok := take(h.ChunkIndex + step); ok {
				a.After = append(a.After, c)
			}
		}
	}
	return nil
}

// groupRuns joins hits whose windows meet, in the order of each group's best
// hit. A hit without neighbours attached is a run of its own.
func groupRuns(ranked []MemoryWithScore) [][]MemoryWithScore {
	type window struct{ lo, hi, at int }
	windows := map[string][]window{}
	for at, m := range ranked {
		if m.Around == nil || m.ChunkIndex < 0 {
			continue
		}
		w := window{m.ChunkIndex, m.ChunkIndex, at}
		for _, c := range m.Around.all() {
			w.lo, w.hi = min(w.lo, c.ChunkIndex), max(w.hi, c.ChunkIndex)
		}
		windows[m.Source] = append(windows[m.Source], w)
	}
	groupOf := make([]int, len(ranked))
	for i := range groupOf {
		groupOf[i] = i
	}
	for _, spans := range windows {
		sort.Slice(spans, func(i, j int) bool {
			a, b := spans[i], spans[j]
			if a.lo != b.lo {
				return a.lo < b.lo
			}
			if a.hi != b.hi {
				return a.hi < b.hi
			}
			return a.at < b.at
		})
		for i := 0; i < len(spans); {
			reach, best, j := spans[i].hi, spans[i].at, i+1
			for ; j < len(spans) && spans[j].lo <= reach+1; j++ {
				reach, best = max(reach, spans[j].hi), min(best, spans[j].at)
			}
			for ; i < j; i++ {
				groupOf[spans[i].at] = best
			}
		}
	}
	runs := map[int][]MemoryWithScore{}
	for at, m := range ranked {
		runs[groupOf[at]] = append(runs[groupOf[at]], m)
	}
	out := make([][]MemoryWithScore, 0, len(runs))
	for at := range ranked { // a group is named by its best hit
		if run := runs[at]; len(run) > 0 {
			out = append(out, run)
		}
	}
	return out
}

type runLine struct {
	hit  bool
	text string
}

// runLines are the texts of a run in source order, each with whether it was a
// hit.
func runLines(run []MemoryWithScore) []runLine {
	parts := map[int]runLine{}
	for _, m := range run {
		for _, c := range m.Around.all() {
			if _, ok := parts[c.ChunkIndex]; !ok {
				parts[c.ChunkIndex] = runLine{false, c.Text}
			}
		}
	}
	for _, m := range run {
		parts[m.ChunkIndex] = runLine{true, m.Text}
	}
	at := make([]int, 0, len(parts))
	for i := range parts {
		at = append(at, i)
	}
	sort.Ints(at)
	out := make([]runLine, len(at))
	for i, n := range at {
		out[i] = parts[n]
	}
	return out
}
