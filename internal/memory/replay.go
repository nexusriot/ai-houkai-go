package memory

import (
	"context"
	"math"
)

// replay applies one journal entry to state, the rows of one collection by
// id. StateAt and a compaction of the journal both go by it, so a compacted
// journal answers as the whole one did.
func replay(state map[string]map[string]any, e JournalEntry) {
	switch e.Op {
	case "remember", "import", "edit", "supersede", "restore", "snapshot":
		if e.After != nil {
			state[e.ID] = e.After
		}
	case "forget":
		delete(state, e.ID)
	case "nuke":
		// One made within a scope removed that scope's rows only.
		within, _ := e.Meta["memory_scope"].(map[string]any)
		for id, row := range state {
			if rowInScope(row, within) {
				delete(state, id)
			}
		}
	case "link":
		replayLink(state, e.Meta, true)
	case "unlink":
		replayLink(state, e.Meta, false)
	case "undo":
		// An undo either restores a state (captured in After) or, for an
		// undone remember, deletes the memory.
		if e.After != nil {
			state[e.ID] = e.After
		} else if of, _ := e.Meta["of_op"].(string); of == "remember" {
			delete(state, e.ID)
		}
	}
}

// rowInScope says whether a journaled row carries every value the scope
// names; every row is in the empty scope.
func rowInScope(row, scope map[string]any) bool {
	for _, field := range ScopeFields {
		if want, _ := scope[field].(string); want != "" {
			if have, _ := row[field].(string); have != want {
				return false
			}
		}
	}
	return true
}

// CompactOpts says where CompactJournal draws the line: at Before (a Unix
// time) when it is set, else KeepDays ago (nil: 30).
type CompactOpts struct {
	KeepDays *float64
	Before   float64
}

// CompactJournal folds the journal's older part into one entry per memory.
//
// Everything written before the line is replaced by a snapshot of each
// memory as it was at that moment. StateAt, GetAt and History answer as
// before for any time from then on; earlier than that, the journal no longer
// knows. Entries of that part can no longer be undone. The journal is shared
// by every collection of the store, and all of it is folded.
func (s *MemoryStore) CompactJournal(ctx context.Context, opts CompactOpts) (CompactSummary, error) {
	if err := s.refuseWithinScope("compact_journal"); err != nil {
		return CompactSummary{}, err
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return CompactSummary{}, err
	}
	before := opts.Before
	if before == 0 {
		keep := 30.0
		if opts.KeepDays != nil {
			keep = *opts.KeepDays
		}
		if math.IsNaN(keep) || math.IsInf(keep, 0) || keep < 0 {
			return CompactSummary{}, validationErrorf("keep_days must be a number >= 0")
		}
		before = nowFloat() - keep*86_400
	}
	// The journal is written again whole: no writer may add to it, or write
	// a row whose entry would be lost, until that is done.
	var summary CompactSummary
	err := s.WithExclusiveWrites(ctx, WholeStoreLockTimeout, func(context.Context) (err error) {
		summary, err = s.compactJournal(before)
		return err
	})
	return summary, err
}

// compactJournal is the whole of a compaction: the journal is rewritten and
// the "compact" entry appended. Whatever has to keep other writers out for
// its length wraps this one call.
func (s *MemoryStore) compactJournal(before float64) (CompactSummary, error) {
	if s.journal == nil {
		return CompactSummary{Before: before}, nil
	}
	summary, err := s.journal.Compact(before, replay)
	if err != nil {
		return summary, err
	}
	if summary.Folded > 0 {
		s.journalEntry("compact", "", nil, nil, map[string]any{
			"folded": summary.Folded, "snapshots": summary.Snapshots,
			"unreadable": summary.Unreadable, "files_removed": summary.FilesRemoved,
			"bytes_before": summary.BytesBefore, "bytes_after": summary.BytesAfter,
			"before": summary.Before, "kept_from": summary.KeptFrom,
		})
	}
	return summary, nil
}
