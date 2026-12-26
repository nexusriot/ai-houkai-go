package memory

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// Links from use: memories that keep being recalled together.
//
// Off by default. With StoreConfig.Corecall each recall notes which of its
// best results appeared side by side, in a sidecar of counts. Nothing is
// linked by that: PlanCorecallLinks proposes "related" links for the pairs
// seen together often enough, and ApplyCorecallLinks creates the ones left in
// the plan.
//
// A link on a row carries no origin, so these are recorded beside the links
// made from shared names (autolinks.go), marked as coming from here. That
// record is their namespace: PruneCorecallLinks takes exactly these links away
// again and never one made by hand. Tags are not touched at all.
//
// The counts are an estimate. Two processes writing at once may lose a few,
// and a crash loses the last seconds; neither matters to a threshold.

const (
	// CorecallMinCount is how often a pair is seen together before a link is
	// proposed.
	CorecallMinCount = 3

	corecallActor    = "corecall"
	corecallOrigin   = "corecall"
	corecallTop      = 5               // results of one recall that count as seen together
	corecallMaxPairs = 5000            // pairs remembered; the least seen are forgotten first
	corecallFlush    = 5 * time.Second // a long-lived process writes the counts this often
)

// CorecallPath is the sidecar of co-recall counts.
func CorecallPath(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath),
		"corecall."+sidecar.StoreKey(storePath, collection)+".json")
}

// corecallCounts is what this process has counted and not yet written.
type corecallCounts struct {
	mu      sync.Mutex
	pending map[linkPair]int
	seen    map[string]int
	recalls int
	flushed time.Time // zero until the first write, so a short-lived process writes at once
}

// corecallFile is the content of the sidecar.
type corecallFile struct {
	recalls int
	seen    map[string]int
	pairs   map[string]int // "a|b", a < b
}

func pairKey(p linkPair) string { return p[0] + "|" + p[1] }

// noteCorecall counts the best results of one recall as seen together. It
// never fails the recall it follows.
func (s *MemoryStore) noteCorecall(results []MemoryWithScore) {
	if !s.cfg.Corecall || s.readOnly.Load() {
		return
	}
	ids := make([]string, 0, corecallTop)
	for _, r := range results {
		if len(ids) == corecallTop {
			break
		}
		if !contains(r.Tags, cards.Tag) {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) < 2 {
		return
	}
	c := &s.corecall
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending, c.seen = map[linkPair]int{}, map[string]int{}
	}
	c.recalls++
	for i, a := range ids {
		c.seen[a]++
		for _, b := range ids[i+1:] {
			c.pending[pairOf(a, b)]++
		}
	}
	if time.Since(c.flushed) >= corecallFlush {
		if _, err := s.flushCorecallLocked(); err != nil {
			log.Printf("ai-houkai: corecall: %v", err)
		}
	}
}

// FlushCorecall writes what this process has counted and not yet written. A
// long-lived process calls it as it stops; it does nothing when counting is
// off or the store is read-only.
func (s *MemoryStore) FlushCorecall() error {
	if !s.cfg.Corecall || s.readOnly.Load() {
		return nil
	}
	s.corecall.mu.Lock()
	defer s.corecall.mu.Unlock()
	_, err := s.flushCorecallLocked()
	return err
}

// corecallState is the sidecar's content, with what this process counted
// added to it first unless the store is read-only.
func (s *MemoryStore) corecallState() (corecallFile, error) {
	if s.readOnly.Load() {
		return readCorecall(CorecallPath(s.cfg.Path, s.cfg.Collection))
	}
	s.corecall.mu.Lock()
	defer s.corecall.mu.Unlock()
	return s.flushCorecallLocked()
}

func readCorecall(path string) (corecallFile, error) {
	state := corecallFile{seen: map[string]int{}, pairs: map[string]int{}}
	raw, err := sidecar.ReadJSON(path) // a damaged file is set aside and started again
	if err != nil {
		return state, err
	}
	counts := func(v any, into map[string]int) {
		m, _ := v.(map[string]any)
		for k, n := range m {
			if f, ok := n.(float64); ok && f == math.Trunc(f) {
				into[k] = int(f)
			}
		}
	}
	counts(raw["seen"], state.seen)
	counts(raw["pairs"], state.pairs)
	if f, ok := raw["recalls"].(float64); ok {
		state.recalls = int(f)
	}
	return state, nil
}

// flushCorecallLocked adds what this process counted to the sidecar and
// returns its content. The caller holds s.corecall.mu.
func (s *MemoryStore) flushCorecallLocked() (corecallFile, error) {
	c := &s.corecall
	path := CorecallPath(s.cfg.Path, s.cfg.Collection)
	state, err := readCorecall(path)
	if err != nil || c.recalls == 0 {
		return state, err
	}
	for p, n := range c.pending {
		state.pairs[pairKey(p)] += n
	}
	for id, n := range c.seen {
		state.seen[id] += n
	}
	state.recalls += c.recalls
	if len(state.pairs) > corecallMaxPairs {
		keys := make([]string, 0, len(state.pairs))
		for k := range state.pairs {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if a, b := state.pairs[keys[i]], state.pairs[keys[j]]; a != b {
				return a > b
			}
			return keys[i] < keys[j]
		})
		kept, ends := make(map[string]int, corecallMaxPairs), map[string]int{}
		for _, k := range keys[:corecallMaxPairs] {
			kept[k] = state.pairs[k]
			a, b, _ := strings.Cut(k, "|")
			for _, id := range []string{a, b} {
				if n, ok := state.seen[id]; ok {
					ends[id] = n
				}
			}
		}
		state.pairs, state.seen = kept, ends
	}
	if err := sidecar.WriteJSON(path, map[string]any{
		"v": 1, "recalls": state.recalls, "seen": state.seen, "pairs": state.pairs}); err != nil {
		return state, err // kept in memory for the next attempt
	}
	c.pending, c.seen, c.recalls = map[linkPair]int{}, map[string]int{}, 0
	c.flushed = time.Now()
	return state, nil
}

// CorecallStats says whether co-recall is being counted, and how much has
// been.
type CorecallStats struct {
	Enabled bool `json:"enabled"`
	Recalls int  `json:"recalls"`
	Pairs   int  `json:"pairs"`
	Links   int  `json:"links"`
}

// CorecallStats reports the counting and the links made from it.
func (s *MemoryStore) CorecallStats(ctx context.Context) (CorecallStats, error) {
	out := CorecallStats{Enabled: s.cfg.Corecall}
	state, err := s.corecallState()
	if err != nil {
		return out, err
	}
	out.Recalls, out.Pairs = state.recalls, len(state.pairs)
	mems, _, err := s.autolinkNodes(ctx)
	if err != nil {
		return out, err
	}
	edges, err := s.liveAutolinks(mems)
	for _, e := range edges {
		if e.Origin == corecallOrigin {
			out.Links++
		}
	}
	return out, err
}

// PlanCorecallLinks proposes "related" links between memories recalled
// together at least minCount times; changes nothing.
//
// Strongest first: by how often, then by how much of the two memories'
// recalls were shared. Pairs already linked either way, by anyone, are left
// out, and maxPerMemory counts the links applied from earlier plans. Empty
// until recalls have been counted (StoreConfig.Corecall).
func (s *MemoryStore) PlanCorecallLinks(ctx context.Context, minCount, maxLinks, maxPerMemory int) (LinkPlan, error) {
	plan := LinkPlan{V: 1, Kind: corecallOrigin, Links: []LinkProposal{}}
	if minCount < 1 || maxLinks < 0 || maxPerMemory < 0 {
		return plan, validationErrorf("min_count must be >= 1; max_links and max_per_memory >= 0")
	}
	state, err := s.corecallState()
	if err != nil {
		return plan, err
	}
	plan.Recalls = &state.recalls
	mems, _, err := s.autolinkNodes(ctx)
	if err != nil {
		return plan, err
	}
	linked, used := map[linkPair]bool{}, map[string]int{}
	for _, m := range mems {
		for _, l := range m.Links {
			linked[pairOf(m.ID, l.To)] = true
		}
	}
	edges, err := s.liveAutolinks(mems)
	if err != nil {
		return plan, err
	}
	for _, e := range edges {
		if e.Origin == corecallOrigin {
			used[e.Src]++
			used[e.Dst]++
		}
	}
	type candidate struct {
		pair  linkPair
		count int
		share float64
	}
	var ranked []candidate
	for key, count := range state.pairs {
		a, b, _ := strings.Cut(key, "|")
		_, okA := mems[a]
		_, okB := mems[b]
		if count < minCount || !okA || !okB || linked[pairOf(a, b)] {
			continue
		}
		seenOf := func(id string) int {
			if n, ok := state.seen[id]; ok {
				return n
			}
			return count
		}
		either := max(seenOf(a)+seenOf(b)-count, count)
		ranked = append(ranked, candidate{pairOf(a, b), count, float64(count) / float64(either)})
	}
	sort.Slice(ranked, func(i, j int) bool {
		x, y := ranked[i], ranked[j]
		if x.count != y.count {
			return x.count > y.count
		}
		if x.share != y.share {
			return x.share > y.share
		}
		return x.pair.less(y.pair)
	})
	for _, c := range ranked {
		if len(plan.Links) >= maxLinks {
			break
		}
		a, b := c.pair[0], c.pair[1]
		if used[a] >= maxPerMemory || used[b] >= maxPerMemory {
			continue
		}
		used[a]++
		used[b]++
		// The later memory points back at the earlier one.
		src, dst := mems[b], mems[a]
		if dst.CreatedAt > src.CreatedAt {
			src, dst = dst, src
		}
		plan.Links = append(plan.Links, LinkProposal{Src: src.ID, Dst: dst.ID, Count: c.count,
			Weight:     math.Round(c.share*1e4) / 1e4,
			PreviewSrc: linkPreview(src.Text), PreviewDst: linkPreview(dst.Text)})
	}
	return plan, nil
}

// ApplyCorecallLinks creates the links of a plan from PlanCorecallLinks.
//
// Entries may have been removed from it. A link whose ends are no longer both
// live, or that someone has made since, is skipped, so applying a plan twice
// adds nothing.
func (s *MemoryStore) ApplyCorecallLinks(ctx context.Context, plan LinkPlan) (applied, skipped int, err error) {
	const notAPlan = `not a plan made by suggest_links(basis="corecall")`
	if plan.Kind != corecallOrigin || plan.Links == nil {
		return 0, 0, validationErrorf(notAPlan)
	}
	for _, l := range plan.Links {
		if l.Src == "" || l.Dst == "" {
			return 0, 0, validationErrorf(notAPlan)
		}
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return 0, 0, err
	}
	mems, _, err := s.autolinkNodes(ctx)
	if err != nil {
		return 0, 0, err
	}
	edges, err := s.liveAutolinks(mems)
	if err != nil {
		return 0, 0, err
	}
	joined := map[linkPair]bool{}
	for _, m := range mems {
		for _, l := range m.Links {
			joined[pairOf(m.ID, l.To)] = true
		}
	}
	var todo []AutolinkEdge
	for _, l := range plan.Links {
		_, okSrc := mems[l.Src]
		_, okDst := mems[l.Dst]
		if l.Src == l.Dst || !okSrc || !okDst || joined[pairOf(l.Src, l.Dst)] {
			skipped++
			continue
		}
		joined[pairOf(l.Src, l.Dst)] = true
		todo = append(todo, AutolinkEdge{Src: l.Src, Dst: l.Dst, At: nowFloat(),
			Origin: corecallOrigin, Count: max(l.Count, 0)})
	}
	if len(todo) == 0 {
		return 0, skipped, nil
	}
	defer s.AsActor(corecallActor)()
	made, err := s.rewriteAutolinks(ctx, mems, todo, "link")
	// Written even after a failure: the links made so far exist.
	if werr := s.saveAutolinks(append(edges, made...)); err == nil {
		err = werr
	}
	return len(made), skipped, err
}

// PruneCorecallLinks lists the links made from co-recall, all of them and
// nothing else, and removes them with apply. They rest on no names, so there
// is no telling a stale one from a good one: this is how the experiment is
// taken back.
func (s *MemoryStore) PruneCorecallLinks(ctx context.Context, apply bool) (AutolinkPrune, error) {
	out := AutolinkPrune{Stale: []AutolinkEdge{}}
	mems, _, err := s.autolinkNodes(ctx)
	if err != nil {
		return out, err
	}
	edges, err := s.liveAutolinks(mems)
	if err != nil {
		return out, err
	}
	kept := []AutolinkEdge{}
	for _, e := range edges {
		if e.Origin == corecallOrigin {
			out.Stale = append(out.Stale, e)
		} else {
			kept = append(kept, e)
		}
	}
	out.Kept = len(kept)
	if !apply {
		return out, nil
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return out, err
	}
	defer s.AsActor(corecallActor)()
	gone, err := s.rewriteAutolinks(ctx, mems, out.Stale, "unlink")
	out.Removed = len(gone)
	if err != nil {
		return out, err
	}
	return out, s.saveAutolinks(kept)
}

// SuggestLinks proposes links on one basis: "entities" (the default), names
// that two memories share, or "corecall", being recalled together at least
// minCount times.
func (s *MemoryStore) SuggestLinks(ctx context.Context, basis string, minCount, maxLinks, maxPerMemory int) (LinkPlan, error) {
	switch basis {
	case "", "entities":
		return s.PlanAutolinks(ctx, maxLinks, maxPerMemory)
	case corecallOrigin:
		return s.PlanCorecallLinks(ctx, minCount, maxLinks, maxPerMemory)
	}
	return LinkPlan{Links: []LinkProposal{}}, validationErrorf("basis must be 'entities' or 'corecall'")
}

// ApplyLinkPlan creates the links of a plan of either kind. force applies to
// a plan from shared names only: a co-recall plan is checked link by link.
func (s *MemoryStore) ApplyLinkPlan(ctx context.Context, plan LinkPlan, force bool) (applied, skipped int, err error) {
	if plan.Kind == corecallOrigin {
		return s.ApplyCorecallLinks(ctx, plan)
	}
	return s.ApplyAutolinks(ctx, plan, force)
}

// MarshalJSON writes an edge as the kind of link it records: one from shared
// names lists them, one from co-recall says so and how often.
func (e AutolinkEdge) MarshalJSON() ([]byte, error) {
	out := map[string]any{"src": e.Src, "dst": e.Dst, "at": e.At}
	if e.Origin != "" {
		out["origin"], out["count"] = e.Origin, e.Count
	} else if e.Shared == nil {
		out["shared"] = []string{}
	} else {
		out["shared"] = e.Shared
	}
	return json.Marshal(out)
}
