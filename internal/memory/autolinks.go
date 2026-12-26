package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/entities"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// A name in two memories is weak evidence that they belong together, and most
// of the work here is refusing it: names that are everywhere, single shared
// names that are not rare, and a budget per memory so no node becomes a hub.
//
// A link on a row carries no origin, so what was linked here is also recorded
// in a sidecar. Losing that file loses only the distinction.

const (
	// AutolinkMaxLinks and AutolinkMaxPerMemory are the default budgets.
	AutolinkMaxLinks     = 200
	AutolinkMaxPerMemory = 3

	autolinkActor    = "autolink"
	ubiquityShare    = 0.05
	ubiquityFloor    = 8
	strongMentions   = 3  // one shared name is enough when at most this many mention it
	pairingLimit     = 50 // memories per name whose pairs are considered
	linkPreviewChars = 100
)

// AutolinksPath is the record of links applied from plans.
func AutolinksPath(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath),
		"autolinks."+sidecar.StoreKey(storePath, collection)+".json")
}

// LinkProposal is one proposed "related" link.
type LinkProposal struct {
	Src            string   `json:"src"`
	Dst            string   `json:"dst"`
	Weight         float64  `json:"weight"`
	SharedEntities []string `json:"shared_entities,omitempty"`
	Count          int      `json:"count,omitempty"` // co-recall plans: times seen together
	PreviewSrc     string   `json:"preview_src"`
	PreviewDst     string   `json:"preview_dst"`
}

// LinkPlan is what PlanAutolinks proposes. Entries may be removed from it
// before it is applied.
type LinkPlan struct {
	V           int            `json:"v"`
	Kind        string         `json:"kind"`
	Fingerprint string         `json:"fingerprint,omitempty"`
	Recalls     *int           `json:"recalls,omitempty"` // co-recall plans: recalls counted
	Links       []LinkProposal `json:"links"`
}

// AutolinkEdge is a link that was applied from a plan.
type AutolinkEdge struct {
	Src    string   `json:"src"`
	Dst    string   `json:"dst"`
	At     float64  `json:"at"`
	Shared []string `json:"shared"`
	// Origin is "corecall" for a link made from use (corecall.go), which rests
	// on no names; Count is how often its ends had been recalled together.
	Origin string `json:"origin,omitempty"`
	Count  int    `json:"count,omitempty"`
}

type linkPair [2]string

func pairOf(a, b string) linkPair {
	if a < b {
		return linkPair{a, b}
	}
	return linkPair{b, a}
}

func (p linkPair) less(q linkPair) bool {
	if p[0] != q[0] {
		return p[0] < q[0]
	}
	return p[1] < q[1]
}

type entityKeys map[string]map[string]bool // memory id → keys of its entities

func (k entityKeys) fingerprint() string {
	rows := make([][2]any, 0, len(k))
	for id, names := range k {
		sorted := make([]string, 0, len(names))
		for n := range names {
			sorted = append(sorted, n)
		}
		sort.Strings(sorted)
		rows = append(rows, [2]any{id, sorted})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i][0].(string) < rows[j][0].(string) })
	raw, _ := json.Marshal(rows)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// autolinkNodes are the live memories and the keys of their names.
func (s *MemoryStore) autolinkNodes(ctx context.Context) (map[string]Memory, entityKeys, error) {
	items, err := s.backend.All(ctx)
	if err != nil {
		return nil, nil, err
	}
	now := nowFloat()
	mems, keys := map[string]Memory{}, entityKeys{}
	for _, m := range itemsToMemories(items) {
		if m.SupersededBy != "" || (m.ExpiresAt > 0 && m.ExpiresAt <= now) ||
			contains(m.Tags, cards.Tag) { // a card only repeats its chunks
			continue
		}
		mems[m.ID] = m
		names := map[string]bool{}
		for _, e := range m.Entities {
			names[entities.Key(e)] = true
		}
		keys[m.ID] = names
	}
	return mems, keys, nil
}

type evidence struct {
	weight float64
	shared []string
	rare   bool
}

// sharedNames weighs every pair of memories by the names they share, dropping
// pairs with too little evidence.
func sharedNames(mems map[string]Memory, keys entityKeys) map[linkPair]*evidence {
	mentions := map[string][]string{}
	for id, names := range keys {
		for k := range names {
			mentions[k] = append(mentions[k], id)
		}
	}
	names := make([]string, 0, len(mentions))
	for k := range mentions {
		names = append(names, k)
	}
	sort.Strings(names)
	total := float64(len(mems))
	pairs := map[linkPair]*evidence{}
	for _, name := range names {
		ids := mentions[name]
		n := len(ids)
		if n < 2 || float64(n) > max(ubiquityFloor, ubiquityShare*total) {
			continue
		}
		idf := math.Log(total / float64(n))
		if n > pairingLimit {
			sort.Slice(ids, func(i, j int) bool {
				if a, b := mems[ids[i]].Importance, mems[ids[j]].Importance; a != b {
					return a > b
				}
				return ids[i] < ids[j]
			})
			ids = ids[:pairingLimit]
		}
		for i, a := range ids {
			for _, b := range ids[i+1:] {
				p := pairOf(a, b)
				e := pairs[p]
				if e == nil {
					e = &evidence{}
					pairs[p] = e
				}
				e.weight += idf
				e.shared = append(e.shared, name)
				e.rare = e.rare || n <= strongMentions
			}
		}
	}
	for p, e := range pairs {
		if len(e.shared) < 2 && !e.rare {
			delete(pairs, p)
		}
	}
	return pairs
}

// PlanAutolinks proposes "related" links; changes nothing.
//
// Memories need entities first: AutoEntities or BackfillEntities. maxPerMemory
// counts the links applied from earlier plans, so repeating the cycle
// converges.
func (s *MemoryStore) PlanAutolinks(ctx context.Context, maxLinks, maxPerMemory int) (LinkPlan, error) {
	plan := LinkPlan{V: 1, Kind: "autolinks", Links: []LinkProposal{}}
	if maxLinks < 0 || maxPerMemory < 0 {
		return plan, validationErrorf("max_links and max_per_memory must be >= 0")
	}
	mems, keys, err := s.autolinkNodes(ctx)
	if err != nil {
		return plan, err
	}
	plan.Fingerprint = keys.fingerprint()
	found := sharedNames(mems, keys)

	linked, connected, used := map[linkPair]bool{}, map[string]bool{}, map[string]int{}
	for _, m := range mems {
		for _, l := range m.Links {
			linked[pairOf(m.ID, l.To)] = true
			connected[m.ID], connected[l.To] = true, true
		}
	}
	edges, err := s.liveAutolinks(mems)
	if err != nil {
		return plan, err
	}
	for _, e := range edges {
		used[e.Src]++
		used[e.Dst]++
	}
	var ranked []linkPair
	for p := range found {
		if !linked[p] {
			ranked = append(ranked, p)
		}
	}
	byWeight := func(pairs []linkPair) func(i, j int) bool {
		return func(i, j int) bool {
			if a, b := found[pairs[i]].weight, found[pairs[j]].weight; a != b {
				return a > b
			}
			return pairs[i].less(pairs[j])
		}
	}
	sort.Slice(ranked, byWeight(ranked))

	var chosen []linkPair
	taken := map[linkPair]bool{}
	// Coverage first: pairs of memories that both have no link, then pairs
	// where one has none, and only then anything else.
	for allowed := 0; allowed <= 2; allowed++ {
		for _, p := range ranked {
			if len(chosen) >= maxLinks {
				break
			}
			if taken[p] || used[p[0]] >= maxPerMemory || used[p[1]] >= maxPerMemory {
				continue
			}
			joined := 0
			for _, id := range p {
				if connected[id] {
					joined++
				}
			}
			if joined > allowed {
				continue
			}
			chosen, taken[p] = append(chosen, p), true
			for _, id := range p {
				used[id]++
				connected[id] = true
			}
		}
	}
	sort.Slice(chosen, byWeight(chosen))
	for _, p := range chosen {
		// The later memory points back at the earlier one.
		src, dst := mems[p[1]], mems[p[0]]
		if dst.CreatedAt > src.CreatedAt {
			src, dst = dst, src
		}
		names := map[string]string{}
		for _, n := range src.Entities {
			names[entities.Key(n)] = n
		}
		e := found[p]
		shared := make([]string, len(e.shared))
		for i, k := range e.shared {
			shared[i] = names[k]
		}
		plan.Links = append(plan.Links, LinkProposal{Src: src.ID, Dst: dst.ID,
			Weight: math.Round(e.weight*1e4) / 1e4, SharedEntities: shared,
			PreviewSrc: linkPreview(src.Text), PreviewDst: linkPreview(dst.Text)})
	}
	return plan, nil
}

func linkPreview(text string) string {
	r := []rune(strings.Join(strings.Fields(text), " "))
	return string(r[:min(len(r), linkPreviewChars)])
}

// ApplyAutolinks creates the links of a plan. It returns a StalePlanError when
// memories or their entities changed since, unless force; a link whose ends
// are no longer both live is then skipped.
func (s *MemoryStore) ApplyAutolinks(ctx context.Context, plan LinkPlan, force bool) (applied, skipped int, err error) {
	if plan.Kind != "autolinks" || plan.Links == nil {
		return 0, 0, validationErrorf("not a plan made by suggest_links")
	}
	for _, l := range plan.Links {
		if l.Src == "" || l.Dst == "" {
			return 0, 0, validationErrorf("not a plan made by suggest_links")
		}
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return 0, 0, err
	}
	mems, keys, err := s.autolinkNodes(ctx)
	if err != nil {
		return 0, 0, err
	}
	if !force && plan.Fingerprint != keys.fingerprint() {
		return 0, 0, &StalePlanError{"the store changed after this plan was made — make a new one, or force it"}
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
	defer s.AsActor(autolinkActor)()
	var todo []AutolinkEdge
	for _, l := range plan.Links {
		_, okSrc := mems[l.Src]
		_, okDst := mems[l.Dst]
		if l.Src == l.Dst || !okSrc || !okDst || joined[pairOf(l.Src, l.Dst)] {
			skipped++
			continue
		}
		joined[pairOf(l.Src, l.Dst)] = true
		shared := []string{}
		for k := range keys[l.Src] {
			if keys[l.Dst][k] {
				shared = append(shared, k)
			}
		}
		sort.Strings(shared)
		todo = append(todo, AutolinkEdge{Src: l.Src, Dst: l.Dst, At: nowFloat(), Shared: shared})
	}
	made, err := s.rewriteAutolinks(ctx, mems, todo, "link")
	edges, applied = append(edges, made...), len(made)
	// Written even after a failure: the links made so far exist.
	if werr := s.saveAutolinks(edges); err == nil {
		err = werr
	}
	return applied, skipped, err
}

// rewriteAutolinks makes or removes ("link" or "unlink") the given links in one
// write per source memory; returns those done.
func (s *MemoryStore) rewriteAutolinks(ctx context.Context, mems map[string]Memory, edges []AutolinkEdge, op string) ([]AutolinkEdge, error) {
	bySrc := map[string][]AutolinkEdge{}
	var order []string
	for _, e := range edges {
		if bySrc[e.Src] == nil {
			order = append(order, e.Src)
		}
		bySrc[e.Src] = append(bySrc[e.Src], e)
	}
	patches := make([]vector.MetadataPatch, len(order))
	for i, id := range order {
		m := mems[id]
		m.Links = append([]Link{}, m.Links...)
		for _, e := range bySrc[id] {
			if op == "link" {
				addLink(&m, e.Dst, RelRelated)
			} else {
				removeLinks(&m, e.Dst, RelRelated)
			}
		}
		// Only the links, so as not to revert another process's change.
		patches[i] = vector.MetadataPatch{ID: id, Meta: map[string]string{"links": MemoryToMetadata(m)["links"]}}
	}
	ctx, unlock, err := s.whole(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	n, err := s.backend.UpdateMetadataMany(ctx, patches)
	var done []AutolinkEdge
	for _, id := range order[:n] {
		for _, e := range bySrc[id] {
			meta := map[string]any{"src_id": e.Src, "dst_id": e.Dst, "rel": RelRelated}
			if op == "unlink" {
				meta["removed"], meta["removed_rels"] = 1, []string{RelRelated}
			}
			s.recordCall(op)
			s.journalEntry(op, e.Src, nil, nil, meta)
			done = append(done, e)
		}
	}
	return done, err
}

func (s *MemoryStore) saveAutolinks(edges []AutolinkEdge) error {
	return sidecar.WriteJSON(AutolinksPath(s.cfg.Path, s.cfg.Collection), map[string]any{"v": 1, "edges": edges})
}

// liveAutolinks are the recorded links that are still on their row.
func (s *MemoryStore) liveAutolinks(mems map[string]Memory) ([]AutolinkEdge, error) {
	raw, err := sidecar.ReadJSON(AutolinksPath(s.cfg.Path, s.cfg.Collection))
	if err != nil {
		return nil, err
	}
	var recorded []AutolinkEdge
	if body, err := json.Marshal(raw["edges"]); err == nil {
		_ = json.Unmarshal(body, &recorded)
	}
	live := []AutolinkEdge{}
	for _, e := range recorded {
		for _, l := range mems[e.Src].Links {
			if l.To == e.Dst && l.Rel == RelRelated {
				live = append(live, e)
				break
			}
		}
	}
	return live, nil
}

// AutolinkPrune reports PruneAutolinks.
type AutolinkPrune struct {
	Stale   []AutolinkEdge `json:"stale"`
	Removed int            `json:"removed"`
	Kept    int            `json:"kept"`
}

// PruneAutolinks finds applied links whose shared names are gone from either
// end, and removes them with apply. A link made by hand is never touched, and
// neither is one made from co-recall (see PruneCorecallLinks).
func (s *MemoryStore) PruneAutolinks(ctx context.Context, apply bool) (AutolinkPrune, error) {
	out := AutolinkPrune{Stale: []AutolinkEdge{}}
	mems, keys, err := s.autolinkNodes(ctx)
	if err != nil {
		return out, err
	}
	edges, err := s.liveAutolinks(mems)
	if err != nil {
		return out, err
	}
	kept := []AutolinkEdge{}
	for _, e := range edges {
		holds := e.Origin == corecallOrigin
		for _, k := range e.Shared {
			holds = holds || (keys[e.Src][k] && keys[e.Dst][k])
		}
		if holds {
			kept = append(kept, e)
		} else {
			out.Stale = append(out.Stale, e)
		}
	}
	out.Kept = len(kept)
	if !apply {
		return out, nil
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return out, err
	}
	defer s.AsActor(autolinkActor)()
	gone, err := s.rewriteAutolinks(ctx, mems, out.Stale, "unlink")
	out.Removed = len(gone)
	if err != nil {
		return out, err
	}
	return out, s.saveAutolinks(kept)
}
