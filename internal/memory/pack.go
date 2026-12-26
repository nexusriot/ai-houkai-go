package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/fence"
)

// PackedMemory is a memory selected for a context pack, with its token cost.
type PackedMemory struct {
	Memory Memory  `json:"memory"`
	Score  float32 `json:"score"`
	Tokens int     `json:"tokens"`
}

// CompressedGroup folds several similar, budget-dropped memories into one
// summary line. Memories is the source set; Text is the rendered line.
type CompressedGroup struct {
	Memories []Memory
	Text     string
	Tokens   int
}

// IDs returns the source memory ids.
func (g CompressedGroup) IDs() []string {
	ids := make([]string, len(g.Memories))
	for i, m := range g.Memories {
		ids[i] = m.ID
	}
	return ids
}

// MarshalJSON renders a compressed group as {ids, count, text, tokens} so the
// full source memories are not dumped into API payloads.
func (g CompressedGroup) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"ids": g.IDs(), "count": len(g.Memories), "text": g.Text, "tokens": g.Tokens,
	})
}

// PackResult is the result of RecallPack — memories that fit a token budget
// plus a ready-to-inject context block.
type PackResult struct {
	Items            []PackedMemory    `json:"items"`
	Text             string            `json:"text"` // formatted block (empty when no items fit)
	UsedTokens       int               `json:"used_tokens"`
	Budget           int               `json:"budget"`
	Truncated        bool              `json:"truncated"` // true if ranked candidates were dropped to fit
	CompressedGroups []CompressedGroup `json:"compressed_groups,omitempty"`
	Fenced           bool              `json:"fenced"`            // the block is wrapped in a content tag
	OverheadTokens   int               `json:"overhead_tokens"`   // header, notice and tags: not in UsedTokens
	Queries          []string          `json:"queries,omitempty"` // AutoContextPack only
	// With SurfaceConflicts: the packed memories that contradict each other,
	// and how many of those pairs the block says so about (the rest did not
	// fit). Conflicts is nil when it was not asked for.
	Conflicts      []Conflict `json:"-"`
	ConflictsNoted int        `json:"-"`
}

// IDs returns the packed memory ids in rank order.
func (p PackResult) IDs() []string {
	out := make([]string, len(p.Items))
	for i, it := range p.Items {
		out[i] = it.Memory.ID
	}
	return out
}

// EstimateTokens is a cheap, tokenizer-free token estimate (~4 chars/token).
// A soft heuristic so the token budget stays a dependency-free ceiling;
// callers wanting exact counts pass their own TokenCounter. Uses round-half-to-
// even (like Python's round()) so packing decisions match the reference port.
func EstimateTokens(text string) int {
	n := int(math.RoundToEven(float64(utf8.RuneCountInString(text)) / 4.0))
	if n < 1 {
		return 1
	}
	return n
}

// PackOpts holds optional RecallPack parameters.
type PackOpts struct {
	// TokenBudget caps the rendered memory lines. It is taken literally — an
	// explicit 0 packs nothing, which is what a caller computing a remaining
	// budget means — so every caller sets it; DefaultTokenBudget is the value
	// the CLI, HTTP and MCP surfaces apply when the client omits it.
	TokenBudget       int
	Type              MemoryType
	Tag               string
	MinImportance     float32
	Mode              RecallMode // default hybrid
	Weights           HybridWeights
	Expand            *ExpandSpec
	IncludeSuperseded bool
	MaxItems          int              // ranked candidates to consider (default 50)
	TokenCounter      func(string) int // default EstimateTokens
	Header            *string          // nil → "## Relevant memory"; empty string → no header

	// Source/Since/Until filter candidates exactly as in Recall.
	Source string
	Since  float64
	Until  float64

	// Advanced retrieval controls, forwarded to Recall.
	Fusion         FusionMode
	Diversity      *float32
	DedupThreshold *float32
	MinCosine      *float32
	NoTouch        bool
	// LexicalIndex forwards to Recall: "pool" (the default) scores BM25 only
	// over the vector over-fetch pool, while "corpus" also pulls candidates
	// whose text contains the query's tokens into the pool (hybrid mode only).
	LexicalIndex LexicalIndexMode

	// Query-time compression: candidates that could not be packed individually
	// are clustered by Jaccard similarity; clusters of ≥ CompressMinGroup
	// members are folded into one summary line packed into the remaining budget.
	Compress          bool
	CompressThreshold float32 // default 0.30 when Compress and zero
	CompressMinGroup  int     // default 2 when Compress and zero

	// MinTrust filters candidates by provenance (see RecallOpts.MinTrust).
	MinTrust TrustLevel
	// IncludePinned prepends every pinned memory ahead of the ranked hits, so
	// a standing instruction is present whether or not it matches the query.
	// They still compete for the same budget: a pinned memory that does not
	// fit is dropped like any other.
	IncludePinned bool
	// AsOf packs what was TRUE at a past moment (see RecallOpts.AsOf).
	AsOf float64

	// SanitizeQuery, Entity and Context forward to Recall. With Context, hits
	// whose windows meet are packed as one entry in source order.
	SanitizeQuery bool
	Entity        string
	Context       int
	// ExcludeTags leaves out memories carrying any of these tags. nil means
	// source cards when Expand follows derived_from links, else none.
	ExcludeTags []string
	// Fence wraps recalled material in a tag that marks it as data, with only
	// pinned trusted memories outside it.
	Fence bool
	// SurfaceConflicts says so in the block when two of the packed memories
	// contradict each other. It chooses nothing: the same memories are packed
	// in the same order, and each note is paid for from what is left of
	// TokenBudget.
	SurfaceConflicts bool
}

const defaultPackHeader = "## Relevant memory"

// RecallPack assembles the highest-ranked memories that fit a token budget
// into a ready-to-inject context block.
//
// Ranks candidates with Recall (hybrid by default), then greedily packs them
// in rank order while the running token estimate stays within TokenBudget.
// The budget covers the rendered memory lines only — the header is not
// counted against it. The default ~4-chars/token estimate makes the budget a
// soft ceiling unless an exact TokenCounter is supplied.
func (s *MemoryStore) RecallPack(ctx context.Context, query string, opts PackOpts) (PackResult, error) {
	if opts.Mode == "" {
		opts.Mode = ModeHybrid
	}
	if opts.MaxItems == 0 {
		opts.MaxItems = 50
	}
	countFn := opts.TokenCounter
	if countFn == nil {
		countFn = EstimateTokens
	}
	header := defaultPackHeader
	if opts.Header != nil {
		header = *opts.Header
	}

	if opts.ExcludeTags == nil && opts.Expand != nil && contains(opts.Expand.Rels, RelDerivedFrom) {
		opts.ExcludeTags = []string{cards.Tag}
	}

	ranked, err := s.Recall(ctx, query, opts.MaxItems, RecallOpts{
		Type:              opts.Type,
		Tag:               opts.Tag,
		MinImportance:     opts.MinImportance,
		Mode:              opts.Mode,
		Overfetch:         4,
		Weights:           opts.Weights,
		IncludeSuperseded: opts.IncludeSuperseded,
		Expand:            opts.Expand,
		Source:            opts.Source,
		Since:             opts.Since,
		Until:             opts.Until,
		Fusion:            opts.Fusion,
		Diversity:         opts.Diversity,
		DedupThreshold:    opts.DedupThreshold,
		MinCosine:         opts.MinCosine,
		NoTouch:           opts.NoTouch,
		LexicalIndex:      opts.LexicalIndex,
		MinTrust:          opts.MinTrust,
		AsOf:              opts.AsOf,
		SanitizeQuery:     opts.SanitizeQuery,
		Entity:            opts.Entity,
		Context:           opts.Context,
		ExcludeTags:       opts.ExcludeTags,
	})
	if err != nil {
		return PackResult{}, err
	}
	if opts.IncludePinned {
		ranked, err = s.prependPinned(ctx, ranked, opts.MinTrust, opts.AsOf)
		if err != nil {
			return PackResult{}, err
		}
	}

	spec := packSpec{budget: opts.TokenBudget, countFn: countFn, header: header,
		compress: opts.Compress, compressThreshold: opts.CompressThreshold,
		compressMinGroup: opts.CompressMinGroup, fence: opts.Fence, runs: opts.Context > 0}
	var conflictErr error
	if opts.SurfaceConflicts {
		spec.conflicts = func(mems []Memory) []Conflict {
			found, err := s.contradictionsAmong(ctx, mems)
			conflictErr = err
			return found
		}
	}
	pack := packRanked(ranked, spec)
	if conflictErr != nil {
		return PackResult{}, conflictErr
	}
	return pack, nil
}

// DefaultTokenBudget is the budget the CLI, HTTP and MCP surfaces use when the
// caller does not name one. It lives here rather than inside RecallPack so an
// explicit TokenBudget of 0 stays a request to pack nothing — the same rule
// AutoContextOpts.MaxPhrases already follows.
const DefaultTokenBudget = 800

// packRanked greedily packs already-ranked (memory, score) results to a token
// budget, optionally compressing budget-dropped candidates into summary lines.
// Shared by RecallPack and AutoContextPack (mirrors Python's _pack_ranked).
func packRanked(ranked []MemoryWithScore, o packSpec) PackResult {
	budget, countFn := o.budget, o.countFn
	if o.compressThreshold == 0 {
		o.compressThreshold = 0.30
	}
	if o.compressMinGroup == 0 {
		o.compressMinGroup = 2
	}

	var items []PackedMemory
	var dropped []MemoryWithScore
	var standing, parts []string
	used := 0
	truncated := false
	var runs [][]MemoryWithScore
	if o.runs {
		runs = groupRuns(ranked)
	} else {
		for i := range ranked {
			runs = append(runs, ranked[i:i+1])
		}
	}
	for _, run := range runs {
		stands := false
		for _, r := range run {
			stands = stands || o.fence && isStanding(r.Memory)
		}
		if o.runs && !stands {
			if line := packRun(run); line != "" {
				if cost := countFn(line); used+cost <= budget {
					parts = append(parts, line)
					used += cost
					for i, r := range run {
						if i > 0 {
							cost = 0
						}
						items = append(items, PackedMemory{Memory: r.Memory, Score: r.Score, Tokens: cost})
					}
					continue
				}
				truncated = true
			}
		}
		for _, r := range run {
			// Only a memory that is pinned AND trusted may speak outside the
			// fence: pinning alone must not promote text of doubtful origin to
			// an instruction.
			stands := o.fence && isStanding(r.Memory)
			line := packLine(r.Memory, stands)
			cost := countFn(line)
			if used+cost > budget {
				truncated = true
				dropped = append(dropped, r) // a smaller, lower-ranked item may still fit
				continue
			}
			items = append(items, PackedMemory{Memory: r.Memory, Score: r.Score, Tokens: cost})
			if stands {
				standing = append(standing, line)
			} else {
				parts = append(parts, line)
			}
			used += cost
		}
	}

	// Before compression: saying that two packed lines disagree matters more
	// than a summary of lines that were not packed.
	conflicts, noted := noteConflicts(items, o, &parts, &used)

	var compressedGroups []CompressedGroup
	if o.compress && len(dropped) > 0 {
		for _, group := range clusterByJaccard(dropped, o.compressThreshold, o.compressMinGroup) {
			line := "- (compressed)" + trustMark(group) + " " + compressGroup(group)
			cost := countFn(line)
			if used+cost <= budget {
				compressedGroups = append(compressedGroups, CompressedGroup{
					Memories: group, Text: line, Tokens: cost,
				})
				used += cost
			}
		}
	}

	for _, cg := range compressedGroups {
		parts = append(parts, cg.Text)
	}
	var sections, scaffold []string
	if len(standing) > 0 {
		sections = append(sections, fence.StandingHeader+"\n"+strings.Join(standing, "\n"))
		scaffold = append(scaffold, fence.StandingHeader)
	}
	if len(parts) > 0 {
		body := strings.Join(parts, "\n")
		switch {
		case o.fence:
			sections = append(sections, fence.Block(o.header, body))
			scaffold = append(scaffold, fence.Block(o.header, ""))
		case o.header != "":
			sections = append(sections, o.header+"\n"+body)
			scaffold = append(scaffold, o.header)
		default:
			sections = append(sections, body)
		}
	}
	overhead := 0
	for _, text := range scaffold {
		overhead += countFn(text)
	}

	return PackResult{
		Items:            items,
		Text:             strings.Join(sections, "\n\n"),
		UsedTokens:       used,
		Budget:           budget,
		Truncated:        truncated,
		CompressedGroups: compressedGroups,
		Fenced:           o.fence && len(parts) > 0,
		OverheadTokens:   overhead,
		Conflicts:        conflicts,
		ConflictsNoted:   noted,
	}
}

type packSpec struct {
	budget            int
	countFn           func(string) int
	header            string
	compress          bool
	compressThreshold float32
	compressMinGroup  int
	fence             bool
	runs              bool // hits carry their neighbouring chunks
	// conflicts finds the contradictions among the packed memories; nil when
	// the caller did not ask for them.
	conflicts func([]Memory) []Conflict
}

// isStanding: a standing instruction is pinned, and from the principal.
func isStanding(m Memory) bool { return m.Pinned && TrustOrDefault(m.Trust) == TrustTrusted }

// packRun renders hits and their neighbours as one entry, in source order; ""
// when there is nothing around a single hit.
func packRun(run []MemoryWithScore) string {
	var trust []TrustLevel
	for _, m := range run {
		if m.Around == nil || m.ChunkIndex < 0 {
			return ""
		}
		// A doubtful neighbour marks the entry, whatever the hit itself is.
		trust = append(trust, m.Trust)
		for _, c := range m.Around.all() {
			trust = append(trust, c.Trust)
		}
	}
	lines := runLines(run)
	if len(lines) < 2 {
		return ""
	}
	mark := ""
	if worst := WorstTrust(trust...); worst != TrustTrusted {
		mark = " [" + string(worst) + "]"
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = indentRest(l.text)
		if l.hit {
			out[i] = "▸ " + out[i]
		}
	}
	return fmt.Sprintf("- (%s)%s %s", run[0].Type, mark, strings.Join(out, "\n  "))
}

// packLine renders one packed memory.
//
// An untrusted origin is marked inline: the packed block goes straight into a
// model's context, and a fact scraped from a page should not be
// indistinguishable there from one the user stated.
func packLine(m Memory, standing bool) string {
	var marks []string
	if m.Pinned && !standing { // the section header already says so
		marks = append(marks, "pinned")
	}
	if t := TrustOrDefault(m.Trust); t != TrustTrusted {
		marks = append(marks, string(t))
	}
	suffix := ""
	if len(marks) > 0 {
		suffix = " [" + strings.Join(marks, ", ") + "]"
	}
	return fmt.Sprintf("- (%s)%s %s", m.Type, suffix, indentRest(m.Text))
}

// indentRest keeps the later lines of a memory from passing for entries, or
// marks, of their own.
func indentRest(text string) string { return strings.ReplaceAll(text, "\n", "\n  ") }

// trustMark marks a line made of several memories by the least trusted.
func trustMark(mems []Memory) string {
	trust := make([]TrustLevel, len(mems))
	for i, m := range mems {
		trust[i] = m.Trust
	}
	if worst := WorstTrust(trust...); worst != TrustTrusted {
		return " [" + string(worst) + "]"
	}
	return ""
}

// jaccardSim is the token-set Jaccard similarity of two texts.
func jaccardSim(a, b string) float32 {
	ta := map[string]bool{}
	for _, t := range tokenize(a) {
		ta[t] = true
	}
	tb := map[string]bool{}
	for _, t := range tokenize(b) {
		tb[t] = true
	}
	if len(ta) == 0 && len(tb) == 0 {
		return 0
	}
	inter := 0
	for t := range ta {
		if tb[t] {
			inter++
		}
	}
	union := len(ta) + len(tb) - inter
	if union == 0 {
		return 0
	}
	return float32(inter) / float32(union)
}

// clusterByJaccard greedily single-links truncated candidates by token-Jaccard
// against each cluster seed. Clusters below minSize are dropped.
func clusterByJaccard(candidates []MemoryWithScore, threshold float32, minSize int) [][]Memory {
	n := len(candidates)
	used := make([]bool, n)
	var clusters [][]Memory
	for i := 0; i < n; i++ {
		if used[i] {
			continue
		}
		seed := candidates[i].Memory
		cluster := []Memory{seed}
		used[i] = true
		for j := i + 1; j < n; j++ {
			if used[j] {
				continue
			}
			if jaccardSim(seed.Text, candidates[j].Text) >= threshold {
				cluster = append(cluster, candidates[j].Memory)
				used[j] = true
			}
		}
		if len(cluster) >= minSize {
			clusters = append(clusters, cluster)
		}
	}
	return clusters
}

// compressGroup renders a cluster as "[×N similar] s1 | s2 | s3", using the
// first sentence of each of the (up to three) most-important members.
func compressGroup(mems []Memory) string {
	ordered := make([]Memory, len(mems))
	copy(ordered, mems)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Importance > ordered[j].Importance })
	var snippets []string
	for i, m := range ordered {
		if i >= 3 {
			break
		}
		snippet := strings.Join(strings.Fields(strings.SplitN(m.Text, ".", 2)[0]), " ")
		if snippet != "" {
			snippets = append(snippets, snippet)
		}
	}
	return fmt.Sprintf("[×%d similar] %s", len(mems), strings.Join(snippets, " | "))
}

// PinnedMemories returns every live pinned memory, newest first.
//
// Pushed into the backend as a metadata filter rather than read-and-filter:
// this sits on the RecallPack / AutoContext hot path, and loading the whole
// collection to find the handful of pinned rows made the cheapest part of the
// packer the most expensive. Rows written before `pinned` existed have no such
// metadata key and do not match — which is correct, since an absent key means
// not pinned.
func (s *MemoryStore) PinnedMemories(ctx context.Context) ([]Memory, error) {
	return s.pinnedAt(ctx, 0)
}

// pinnedAt is PinnedMemories for what was true at asOf, or now when it is 0.
func (s *MemoryStore) pinnedAt(ctx context.Context, asOf float64) ([]Memory, error) {
	items, err := s.backend.SearchMetadata(ctx, map[string]string{"pinned": "true"}, 0)
	if err != nil {
		return nil, err
	}
	now := nowFloat()
	if asOf == 0 {
		asOf = now
	}
	out := make([]Memory, 0, len(items))
	for _, it := range items {
		m := MetadataToMemory(it.ID, it.Content, it.Metadata)
		if m.SupersededBy != "" {
			continue
		}
		if m.ExpiresAt > 0 && m.ExpiresAt <= now {
			continue
		}
		if !isValidAt(m, asOf) {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

// prependPinned puts pinned memories at the front of a ranked list.
//
// Scored above every hit rather than merged by relevance: a standing
// instruction is included *because* it is pinned, not because it matched.
// Already-ranked pinned memories are moved rather than duplicated.
func (s *MemoryStore) prependPinned(ctx context.Context, ranked []MemoryWithScore,
	minTrust TrustLevel, asOf float64) ([]MemoryWithScore, error) {
	mems, err := s.pinnedAt(ctx, asOf)
	if err != nil {
		return ranked, err
	}
	var pinned []Memory
	for _, m := range mems {
		if minTrust != "" && TrustRank(m.Trust) > TrustRank(minTrust) {
			continue
		}
		pinned = append(pinned, m)
	}
	if len(pinned) == 0 {
		return ranked, nil
	}
	pinnedIDs := map[string]bool{}
	for _, m := range pinned {
		pinnedIDs[m.ID] = true
	}
	var top float32 = 1.0
	for i, r := range ranked {
		if i == 0 || r.Score > top {
			top = r.Score
		}
	}
	out := make([]MemoryWithScore, 0, len(ranked)+len(pinned))
	for _, m := range pinned {
		out = append(out, MemoryWithScore{Memory: m, Score: top})
	}
	for _, r := range ranked {
		if !pinnedIDs[r.ID] {
			out = append(out, r)
		}
	}
	return out, nil
}
