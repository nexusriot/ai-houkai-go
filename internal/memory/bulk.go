package memory

import (
	"context"
	"fmt"
	"sort"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// allMemories reads the whole collection, newest first, hidden rows included.
func (s *MemoryStore) allMemories(ctx context.Context) ([]Memory, error) {
	return s.ListRecentPage(ctx, ListRecentOpts{IncludeSuperseded: true, IncludeExpired: true})
}

// GetMany reads several memories by exact id, in the order asked for; ids that
// do not exist are left out, repeated ones returned once.
func (s *MemoryStore) GetMany(ctx context.Context, ids []string) ([]Memory, error) {
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return nil, nil
	}
	items, err := s.backend.Get(ctx, unique)
	return itemsToMemories(items), err
}

func byID(mems []Memory) map[string]Memory {
	out := make(map[string]Memory, len(mems))
	for _, m := range mems {
		out[m.ID] = m
	}
	return out
}

// ForgetMany deletes several memories and returns how many existed. Each is
// journaled on its own, so each can be undone on its own.
func (s *MemoryStore) ForgetMany(ctx context.Context, ids []string) (int, error) {
	mems, err := s.GetMany(ctx, ids)
	if err != nil {
		return 0, err
	}
	return s.forgetRows(ctx, mems)
}

// forgetRows is ForgetMany for rows just read.
func (s *MemoryStore) forgetRows(ctx context.Context, mems []Memory) (int, error) {
	if len(mems) == 0 {
		return 0, nil
	}
	ids := make([]string, len(mems))
	for i, m := range mems {
		ids[i] = m.ID
	}
	ctx, done, err := s.whole(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	if err := s.backend.Delete(ctx, ids); err != nil {
		return 0, err
	}
	gone := map[string]bool{}
	for _, m := range mems {
		if gone[m.SupersededBy] {
			// Its superseder went first: undoing this deletion alone must not
			// bring it back hidden behind a missing row.
			before, superseder := m.ToDict(), m.SupersededBy
			m.SupersededBy, m.SupersededAt = "", 0
			s.journalEntry("restore", m.ID, before, m.ToDict(), map[string]any{
				"superseder_id": superseder, "reason": "superseder_removed"})
		}
		s.recordCall("forget")
		s.journalEntry("forget", m.ID, m.ToDict(), nil, nil)
		gone[m.ID] = true
	}
	// The rows are gone, so finish the bookkeeping whatever happens to ctx.
	ctx = context.WithoutCancel(ctx)
	rows := byID(mems)
	if err := s.reassignSuperseded(ctx, ids, "", rows); err != nil {
		return len(mems), err
	}
	return len(mems), s.reopenFacts(ctx, rows)
}

// saveEdits writes and journals rows whose metadata changed.
func (s *MemoryStore) saveEdits(ctx context.Context, changes []change) error {
	if len(changes) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		ctx = context.WithoutCancel(ctx)
	}
	n, err := s.writeChanges(ctx, changes)
	for range n {
		s.recordCall("edit")
	}
	return err
}

// SupersedeMany is Supersede for several rows and one successor, which with
// derived also gets a derived_from link to each. Everything is checked before
// anything is written.
func (s *MemoryStore) SupersedeMany(ctx context.Context, oldIDs []string, newID string, derived bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Several metadata writes: once begun, a disconnect must not leave the
	// links and markers half-written.
	ctx = context.WithoutCancel(ctx)
	ctx, done, err := s.whole(ctx)
	if err != nil {
		return err
	}
	defer done()
	next, err := s.GetByID(ctx, newID)
	if err != nil {
		return fmt.Errorf("new_id %q: %w", newID, err)
	}
	above := map[string]bool{}
	for cur := next; cur.SupersededBy != "" && !above[cur.SupersededBy]; {
		above[cur.SupersededBy] = true
		if cur, err = s.GetByID(ctx, cur.SupersededBy); err != nil {
			break
		}
	}
	var rows, todo []Memory
	seen := map[string]bool{}
	read := map[string]Memory{}
	if err := s.load(ctx, read, oldIDs); err != nil {
		return err
	}
	for _, id := range oldIDs {
		old, ok := read[id]
		if !ok { // a prefix, or missing
			if old, err = s.GetByID(ctx, id); err != nil {
				return fmt.Errorf("old_id %q: %w", id, err)
			}
		}
		if old.ID == next.ID {
			return validationErrorf("cannot supersede a memory with itself")
		}
		if seen[old.ID] {
			continue
		}
		seen[old.ID] = true
		rows = append(rows, old)
		if old.SupersededBy == next.ID {
			continue // idempotent
		}
		if old.SupersededBy != "" {
			// Re-pointing would leave the first head's supersedes edge (and a
			// copied pin) behind: two live heads claiming one memory.
			return validationErrorf("%s is already superseded by %s — restore it first",
				old.ID, old.SupersededBy)
		}
		if above[old.ID] {
			return validationErrorf("cycle: superseding %s by %s would close a supersede chain",
				old.ID, next.ID)
		}
		todo = append(todo, old)
	}

	links := len(next.Links)
	pinned := next.Pinned
	var journal []func()
	for i := range todo {
		old := &todo[i]
		before := old.ToDict()
		old.SupersededBy, old.SupersededAt = next.ID, nowFloat()
		// The pin follows the live head of the chain: superseding a standing
		// instruction is how you correct one, and the slot must not silently
		// empty. Trust is deliberately not inherited.
		if old.Pinned && !next.Pinned {
			pinBefore := next.ToDict()
			next.Pinned = true
			pinAfter, from := next.ToDict(), old.ID
			journal = append(journal, func() {
				s.journalEntry("edit", next.ID, pinBefore, pinAfter, map[string]any{"pinned_from": from})
			})
		}
		addLink(&next, old.ID, RelSupersedes)
		id, after := old.ID, old.ToDict()
		journal = append(journal, func() {
			s.recordCall("supersede")
			s.journalEntry("supersede", id, before, after, map[string]any{"old_id": id, "new_id": next.ID})
		})
	}
	if derived {
		for _, old := range rows {
			n := len(next.Links)
			addLink(&next, old.ID, RelDerivedFrom)
			if id := old.ID; len(next.Links) != n {
				journal = append(journal, func() {
					s.recordCall("link")
					s.journalEntry("link", next.ID, nil, nil, map[string]any{
						"src_id": next.ID, "dst_id": id, "rel": RelDerivedFrom})
				})
			}
		}
	}
	if len(next.Links) != links || next.Pinned != pinned {
		if err := s.backend.UpdateMetadata(ctx, next.ID, MemoryToMetadata(next)); err != nil {
			return err
		}
	}
	// The successor goes first: until an old row is marked, repeating the call
	// does the rest, so a crash in between loses nothing.
	patches := make([]vector.MetadataPatch, len(todo))
	for i, old := range todo {
		patches[i] = vector.MetadataPatch{ID: old.ID, Meta: MemoryToMetadata(old)}
	}
	if _, err := s.backend.UpdateMetadataMany(ctx, patches); err != nil {
		return err
	}
	for _, write := range journal {
		write()
	}
	return nil
}

// TrashMany is Trash for several memories at once; returns the ids that
// existed and are now in the trash.
func (s *MemoryStore) TrashMany(ctx context.Context, ids []string) ([]string, error) {
	mems, err := s.GetMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	return s.trashRows(ctx, mems, false)
}

// trashRows is TrashMany for rows just read; detach parks them as no longer
// part of their source, so restoring one is not undone by the next ingest.
func (s *MemoryStore) trashRows(ctx context.Context, mems []Memory, detach bool) ([]string, error) {
	return s.trashRowsAs(ctx, mems, detach, "trash")
}

// trashRowsAs is trashRows with the actor the journal gives for the deletion.
func (s *MemoryStore) trashRowsAs(ctx context.Context, mems []Memory, detach bool, actor string) ([]string, error) {
	if len(mems) == 0 {
		return nil, nil
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return nil, err
	}
	// Before the trash lock, as everywhere: the write lock comes first.
	ctx, done, err := s.whole(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	entries := make([]TrashEntry, len(mems))
	ids := make([]string, len(mems))
	gone := map[string]bool{}
	for i, m := range mems {
		kept := m
		if detach {
			kept.ChunkIndex = NoChunk
		}
		if gone[m.SupersededBy] {
			// Its superseder is trashed just before it, which releases it:
			// restored on its own it must not come back hidden.
			kept.SupersededBy, kept.SupersededAt = "", 0
		}
		gone[m.ID] = true
		ids[i] = m.ID
		entries[i] = TrashEntry{MemoryID: m.ID, DeletedAt: nowFloat(), Actor: s.actor,
			Memory: kept.ToDict(), Collection: s.cfg.Collection}
	}
	unlock, err := s.lockTrash()
	if err != nil {
		return nil, err
	}
	err = s.appendTrash(entries...)
	unlock()
	if err != nil {
		return nil, err
	}
	defer s.AsActor(actor)()
	_, err = s.forgetRows(ctx, mems)
	return ids, err
}

// TagEach adds one tag to each of several memories; one that already has it
// is left alone.
func (s *MemoryStore) TagEach(ctx context.Context, tags map[string]string) error {
	ids := make([]string, 0, len(tags))
	for id, tag := range tags {
		if err := validateTagName(tag); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	mems, err := s.GetMany(ctx, ids)
	if err != nil {
		return err
	}
	var changes []change
	for _, m := range mems {
		if tag := tags[m.ID]; !contains(m.Tags, tag) {
			before := m.ToDict()
			m.Tags = append(append([]string{}, m.Tags...), tag)
			changes = append(changes, change{before: before, mem: m})
		}
	}
	return s.saveEdits(ctx, changes)
}

// EmbedTexts embeds texts with the store's embedder.
func (s *MemoryStore) EmbedTexts(ctx context.Context, texts []string) ([][]float32, error) {
	return s.embed(ctx, texts)
}

// OpenFacts returns every fact that has not ended.
func (s *MemoryStore) OpenFacts(ctx context.Context) ([]Memory, error) {
	rows, err := s.factRows(ctx, "", "")
	return openFacts(rows), err
}
