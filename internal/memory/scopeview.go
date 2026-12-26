package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sort"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Working within a scope: one owner, agent or session of a shared collection.
//
// The scope is a property of the store object. A store in one is handed a
// narrowed backend and a narrowed journal, so no read path has to remember to
// filter: it never holds the unfiltered collection. Scope (scope.go) holds
// the matching rules; this is the store's side.

// ScopeOf is the scope in force: the one the store was opened in, narrowed by
// Scoped.
func (s *MemoryStore) ScopeOf() Scope { return s.cfg.Scope }

// Scoped returns the store as scope sees it: only its memories are seen, and
// a memory written is stamped with it. The view shares the backend, the
// journal, the locks and the caches of the store it was made from, and costs
// nothing to make or to drop.
//
// Inside another scope this one can add levels but not change one already
// set (ErrScope), so code handed a scoped store cannot leave it. An empty
// scope returns the store itself.
func (s *MemoryStore) Scoped(scope Scope) (*MemoryStore, error) {
	narrowed, err := s.cfg.Scope.Narrow(scope)
	if err != nil {
		return nil, err
	}
	if narrowed == s.cfg.Scope {
		return s, nil
	}
	view := &MemoryStore{storeShared: s.storeShared, cfg: s.cfg, actor: s.actor, journal: s.journal}
	view.cfg.Scope = narrowed
	view.bindScope()
	return view, nil
}

// bindScope gives a store object the backend and the journal of its scope.
func (s *MemoryStore) bindScope() {
	guard := &guardedBackend{Backend: s.rawBackend, s: s}
	s.unscoped, s.backend = guard, guard
	if s.journal != nil {
		s.journal = &Journal{journalFile: s.journal.journalFile}
	}
	if s.cfg.Scope.IsZero() {
		return
	}
	s.backend = &scopedBackend{Backend: guard, s: s, scope: s.cfg.Scope}
	if s.journal != nil {
		s.journal.visible = s.journaledInScope
	}
}

// journaledInScope says whether a journal entry is about a memory of the
// scope in force.
//
// An entry written within a scope says so; one from before scopes, or written
// outside any, is judged by the rows it carries. A whole-store nuke concerns
// every scope.
func (s *MemoryStore) journaledInScope(e JournalEntry) bool {
	scope := s.cfg.Scope
	if scope.IsZero() {
		return true
	}
	if within, said := e.Meta["memory_scope"]; said {
		row, _ := within.(map[string]any)
		return scope.matchesRow(row)
	}
	if e.Op == "nuke" {
		return true
	}
	return (e.Before != nil && scope.matchesRow(e.Before)) || (e.After != nil && scope.matchesRow(e.After))
}

// scopeMeta is meta for a journal entry, naming the scope it was written in.
func (s *MemoryStore) scopeMeta(meta map[string]any) map[string]any {
	if meta == nil {
		meta = map[string]any{}
	}
	if !s.cfg.Scope.IsZero() {
		meta["memory_scope"] = s.cfg.Scope.asAny()
	}
	return meta
}

// stamp marks a new memory as the scope's.
func (s *MemoryStore) stamp(m *Memory) {
	sc := s.cfg.Scope
	if sc.OwnerID != "" {
		m.OwnerID = sc.OwnerID
	}
	if sc.AgentID != "" {
		m.AgentID = sc.AgentID
	}
	if sc.SessionID != "" {
		m.SessionID = sc.SessionID
	}
}

// refuseWithinScope refuses what within a scope: it works on every row of
// the collection or on none.
func (s *MemoryStore) refuseWithinScope(what string) error {
	if s.cfg.Scope.IsZero() {
		return nil
	}
	return fmt.Errorf("%w: %s works on the whole collection; it cannot be run within a scope", ErrScope, what)
}

// wholeBackend is every row, whatever the scope: for the store's own
// bookkeeping (the link index), never for an answer.
func (s *MemoryStore) wholeBackend() vector.Backend {
	if s.cfg.Scope.IsZero() {
		return s.backend
	}
	return s.unscoped
}

// ledgerDir is where this collection's source manifests are; a scope keeps
// its own beside them, so the same source can be filed once in each.
func (s *MemoryStore) ledgerDir() string {
	root := LedgerDir(s.cfg.Path, s.cfg.Collection)
	if s.cfg.Scope.IsZero() {
		return root
	}
	return filepath.Join(root, "scope."+s.cfg.Scope.key())
}

// key names a scope in a file name without saying what it is.
func (sc Scope) key() string {
	// Keys in order, as upstream writes them.
	raw, _ := json.Marshal(sc.AsMap())
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:24]
}

func (sc Scope) asAny() map[string]any {
	out := map[string]any{}
	for k, v := range sc.AsMap() {
		out[k] = v
	}
	return out
}

// matchesRow is Matches for a row as the journal and the trash keep it.
func (sc Scope) matchesRow(row map[string]any) bool {
	for k, want := range sc.AsMap() {
		if have, _ := row[k].(string); have != want {
			return false
		}
	}
	return true
}

// ScopeFromMap reads a scope from its levels by name; an unknown name is an
// error.
func ScopeFromMap(levels map[string]string) (Scope, error) {
	var sc Scope
	for k, v := range levels {
		switch k {
		case "owner_id":
			sc.OwnerID = v
		case "agent_id":
			sc.AgentID = v
		case "session_id":
			sc.SessionID = v
		default:
			return Scope{}, fmt.Errorf("%w: unknown scope field(s): [%s] (allowed: owner_id, agent_id, session_id)", ErrScope, k)
		}
	}
	return sc, sc.Validate()
}

// scopedBackend is the collection as one scope sees it.
//
// Every read, every change of a row and every delete is narrowed to the
// scope's rows here, at the one place all store operations go through, so an
// operation added later cannot forget to. New rows are stamped, and a row of
// another scope can be neither overwritten nor patched.
type scopedBackend struct {
	vector.Backend // the gateway
	s              *MemoryStore
	scope          Scope
}

// outside lists which of ids are rows of another scope (or of none).
func (b *scopedBackend) outside(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := b.s.rawBackend.Get(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, it := range rows {
		if !b.scope.Matches(it.Metadata) {
			out[it.ID] = true
		}
	}
	return out, nil
}

func (b *scopedBackend) within(items []vector.Item) []vector.Item {
	out := items[:0:0]
	for _, it := range items {
		if b.scope.Matches(it.Metadata) {
			out = append(out, it)
		}
	}
	return out
}

func (b *scopedBackend) Add(ctx context.Context, items []vector.Item) error {
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].ID
		if items[i].Metadata == nil {
			items[i].Metadata = map[string]string{}
		}
		for k, v := range b.scope.AsMap() {
			if have := items[i].Metadata[k]; have != "" && have != v {
				return fmt.Errorf("%w: a memory of another %s cannot be written here", ErrScope, k)
			}
			items[i].Metadata[k] = v
		}
	}
	taken, err := b.outside(ctx, ids)
	if err != nil {
		return err
	}
	if len(taken) > 0 {
		return fmt.Errorf("%w: %d of the ids to write belong to memories outside this scope", ErrScope, len(taken))
	}
	return b.Backend.Add(ctx, items)
}

func (b *scopedBackend) Get(ctx context.Context, ids []string) ([]vector.Item, error) {
	items, err := b.Backend.Get(ctx, ids)
	return b.within(items), err
}

func (b *scopedBackend) All(ctx context.Context) ([]vector.Item, error) {
	return b.Backend.SearchMetadata(ctx, b.scope.AsMap(), 0)
}

func (b *scopedBackend) Count(ctx context.Context) (int, error) {
	items, err := b.All(ctx)
	return len(items), err
}

func (b *scopedBackend) SearchDocuments(ctx context.Context, substr string, limit int) ([]vector.Item, error) {
	if limit <= 0 {
		return nil, nil
	}
	items, err := b.Backend.SearchDocuments(ctx, substr, math.MaxInt32)
	if err != nil {
		return nil, err
	}
	out := b.within(items)
	if len(out) > limit {
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		out = out[:limit]
	}
	return out, nil
}

func (b *scopedBackend) SearchMetadata(ctx context.Context, where map[string]string, limit int) ([]vector.Item, error) {
	if len(where) == 0 {
		return nil, nil
	}
	narrowed := map[string]string{}
	for k, v := range where {
		narrowed[k] = v
	}
	for k, v := range b.scope.AsMap() {
		if have, asked := narrowed[k]; asked && have != v {
			return nil, nil
		}
		narrowed[k] = v
	}
	return b.Backend.SearchMetadata(ctx, narrowed, limit)
}

func (b *scopedBackend) Query(ctx context.Context, embedding []float32, k int) ([]vector.Hit, error) {
	if k <= 0 {
		return nil, nil
	}
	if fq, ok := b.s.rawBackend.(vector.FilteredQuerier); ok {
		hits, err := fq.QueryWhere(ctx, embedding, k, b.scope.AsMap())
		b.s.linksSeen.noteHits(hits)
		return hits, err
	}
	// A backend that cannot filter is asked for everything it has.
	n, err := b.s.rawBackend.Count(ctx)
	if err != nil || n == 0 {
		return nil, err
	}
	hits, err := b.Backend.Query(ctx, embedding, n)
	if err != nil {
		return nil, err
	}
	out := hits[:0:0]
	for _, h := range hits {
		if b.scope.Matches(h.Metadata) {
			if out = append(out, h); len(out) == k {
				break
			}
		}
	}
	return out, nil
}

func (b *scopedBackend) UpdateMetadata(ctx context.Context, id string, meta map[string]string) error {
	n, err := b.UpdateMetadataMany(ctx, []vector.MetadataPatch{{ID: id, Meta: meta}})
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// UpdateMetadataMany leaves out the rows of another scope: to this store
// they are not there.
func (b *scopedBackend) UpdateMetadataMany(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	if len(patches) == 0 {
		return 0, nil
	}
	ids := make([]string, len(patches))
	for i, p := range patches {
		ids[i] = p.ID
	}
	taken, err := b.outside(ctx, ids)
	if err != nil {
		return 0, err
	}
	if len(taken) > 0 {
		kept := patches[:0:0]
		for _, p := range patches {
			if !taken[p.ID] {
				kept = append(kept, p)
			}
		}
		patches = kept
	}
	return b.Backend.UpdateMetadataMany(ctx, patches)
}

func (b *scopedBackend) Delete(ctx context.Context, ids []string) error {
	taken, err := b.outside(ctx, ids)
	if err != nil {
		return err
	}
	if len(taken) > 0 {
		kept := ids[:0:0]
		for _, id := range ids {
			if !taken[id] {
				kept = append(kept, id)
			}
		}
		ids = kept
	}
	if len(ids) == 0 {
		return nil
	}
	return b.Backend.Delete(ctx, ids)
}
