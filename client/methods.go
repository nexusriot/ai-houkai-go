package client

import (
	"context"
	"net/http"
	"time"
)

// The methods, one per route. Those written out in full are the ones with a
// rule of their own; the rest only name their fields.

// Liveness and numbers

// Health is the liveness probe; it needs no token.
func (c *Client) Health(ctx context.Context) (*Health, error) {
	out := new(Health)
	if err := c.call(ctx, "Health", nil, nil, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Stats reports the store's statistics.
func (c *Client) Stats(ctx context.Context) (Object, error) {
	var out Object
	err := c.call(ctx, "Stats", nil, nil, nil, &out)
	return out, err
}

// Memories

// Remember stores a memory. A write the conflict policy refused is a 409
// *Error whose Body lists the conflicts.
func (c *Client) Remember(ctx context.Context, text string, opts *RememberOptions) (*Stored, error) {
	out := new(Stored)
	if err := c.call(ctx, "Remember", nil, nil, fields(Object{"text": text}, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// RememberMany stores several memories in one call.
func (c *Client) RememberMany(ctx context.Context, items []RememberItem, opts *RememberManyOptions) (*Batch, error) {
	out := new(Batch)
	if err := c.call(ctx, "RememberMany", nil, nil, fields(Object{"items": itemList(items)}, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListRecent lists the newest memories.
func (c *Client) ListRecent(ctx context.Context, opts *ListOptions) (*MemoryList, error) {
	out := new(MemoryList)
	if err := c.call(ctx, "ListRecent", nil, fields(nil, opts), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Edit changes fields of a memory in place.
func (c *Client) Edit(ctx context.Context, id string, opts *EditOptions) (*Memory, error) {
	out := new(Memory)
	if err := c.call(ctx, "Edit", []string{id}, nil, fields(nil, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// Forget deletes one memory.
func (c *Client) Forget(ctx context.Context, id string) (Object, error) {
	var out Object
	err := c.call(ctx, "Forget", []string{id}, nil, nil, &out)
	return out, err
}

// PurgeExpired deletes the memories whose TTL has passed, or with dryRun
// only says which.
func (c *Client) PurgeExpired(ctx context.Context, dryRun bool) (Object, error) {
	var out Object
	err := c.call(ctx, "PurgeExpired", nil, nil, fields(Object{"dry_run": dryRun}, nil), &out)
	return out, err
}

// Retrieval

// Recall finds memories about query, best first.
func (c *Client) Recall(ctx context.Context, query string, opts *RecallOptions) (*Recalled, error) {
	out := new(Recalled)
	if err := c.call(ctx, "Recall", nil, nil, fields(Object{"query": query}, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// RecallGet is Recall as a GET, for what can be said in a query string.
func (c *Client) RecallGet(ctx context.Context, query string, opts *RecallOptions) (*Recalled, error) {
	out := new(Recalled)
	if err := c.call(ctx, "RecallGet", nil, fields(Object{"query": query}, opts), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// RecallPack builds a block of context about query that fits a token budget.
func (c *Client) RecallPack(ctx context.Context, query string, opts *PackOptions) (*Pack, error) {
	out := new(Pack)
	if err := c.call(ctx, "RecallPack", nil, nil, fields(Object{"query": query}, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// AutoContext builds a block of context for a task, searching for what it
// names.
func (c *Client) AutoContext(ctx context.Context, task string, opts *AutoContextOptions) (*Pack, error) {
	out := new(Pack)
	if err := c.call(ctx, "AutoContext", nil, nil, fields(Object{"task": task}, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// Feedback rates memories: signal is helpful, unhelpful, outdated or wrong.
func (c *Client) Feedback(ctx context.Context, ids []string, signal string, opts *FeedbackOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "Feedback", nil, nil, fields(Object{"ids": list(ids), "signal": signal}, opts), &out)
	return out, err
}

// GapOpen records that question has no answer in the store.
func (c *Client) GapOpen(ctx context.Context, question string, opts *GapOpenOptions) (*Gap, error) {
	out := new(Gap)
	if err := c.call(ctx, "GapOpen", nil, nil, fields(Object{"question": question}, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// GapList lists the known gaps.
func (c *Client) GapList(ctx context.Context, opts *GapListOptions) (*Gaps, error) {
	out := new(Gaps)
	if err := c.call(ctx, "GapList", nil, fields(nil, opts), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GapResolve closes a gap with the memory that answers it.
func (c *Client) GapResolve(ctx context.Context, gapID, answerID string) (*Gap, error) {
	out := new(Gap)
	if err := c.call(ctx, "GapResolve", []string{gapID}, nil, fields(Object{"answer_id": answerID}, nil), out); err != nil {
		return nil, err
	}
	return out, nil
}

// Links and lifecycle

// Link adds a directed link; rel "" is the server's default relation.
func (c *Client) Link(ctx context.Context, srcID, dstID, rel string) (Object, error) {
	var out Object
	err := c.call(ctx, "Link", nil, nil, fields(given(Object{"src_id": srcID, "dst_id": dstID}, "rel", rel), nil), &out)
	return out, err
}

// Unlink removes the links from one memory to another; rel "" is all of them.
func (c *Client) Unlink(ctx context.Context, srcID, dstID, rel string) (Object, error) {
	var out Object
	err := c.call(ctx, "Unlink", nil, nil, fields(given(Object{"src_id": srcID, "dst_id": dstID}, "rel", rel), nil), &out)
	return out, err
}

// Neighbors lists the memories linked to one.
func (c *Client) Neighbors(ctx context.Context, id string, opts *NeighborsOptions) (*Neighbors, error) {
	out := new(Neighbors)
	if err := c.call(ctx, "Neighbors", []string{id}, fields(nil, opts), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Subgraph returns the link graph reachable from ids.
func (c *Client) Subgraph(ctx context.Context, ids []string, opts *SubgraphOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "Subgraph", nil, nil, fields(Object{"memory_ids": list(ids)}, opts), &out)
	return out, err
}

// FindPath finds the shortest path of links between two memories.
func (c *Client) FindPath(ctx context.Context, fromID, toID string, opts *FindPathOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "FindPath", nil, nil, fields(Object{"from_id": fromID, "to_id": toID}, opts), &out)
	return out, err
}

// SuggestLinks proposes links between memories; the answer is a plan for
// ApplyLinks.
func (c *Client) SuggestLinks(ctx context.Context, opts *SuggestLinksOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "SuggestLinks", nil, nil, fields(nil, opts), &out)
	return out, err
}

// ApplyLinks creates the links of a plan SuggestLinks returned. A plan the
// store has moved past is a 409 unless force.
func (c *Client) ApplyLinks(ctx context.Context, plan Object, force bool) (Object, error) {
	var out Object
	err := c.call(ctx, "ApplyLinks", nil, nil, fields(Object{"plan": plan, "force": force}, nil), &out)
	return out, err
}

// Supersede marks one memory as replaced by another.
func (c *Client) Supersede(ctx context.Context, oldID, newID string) (Object, error) {
	var out Object
	err := c.call(ctx, "Supersede", nil, nil, fields(Object{"old_id": oldID, "new_id": newID}, nil), &out)
	return out, err
}

// Restore brings a superseded memory back.
func (c *Client) Restore(ctx context.Context, id string) (Object, error) {
	var out Object
	err := c.call(ctx, "Restore", nil, nil, fields(Object{"memory_id": id}, nil), &out)
	return out, err
}

// Merge folds one memory into another and returns the result.
func (c *Client) Merge(ctx context.Context, targetID, otherID string, opts *MergeOptions) (*Memory, error) {
	out := new(Memory)
	if err := c.call(ctx, "Merge", nil, nil, fields(Object{"target_id": targetID, "other_id": otherID}, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// FindConflicts scans for duplicates and contradictions.
func (c *Client) FindConflicts(ctx context.Context, opts *ConflictOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "FindConflicts", nil, nil, fields(nil, opts), &out)
	return out, err
}

// Tags

// ListTags counts how often each tag is used.
func (c *Client) ListTags(ctx context.Context, opts *ListTagsOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "ListTags", nil, fields(nil, opts), nil, &out)
	return out, err
}

// RenameTag renames a tag on every memory.
func (c *Client) RenameTag(ctx context.Context, oldTag, newTag string) (Object, error) {
	var out Object
	err := c.call(ctx, "RenameTag", nil, nil, fields(Object{"old": oldTag, "new": newTag}, nil), &out)
	return out, err
}

// MergeTags folds several tags into one.
func (c *Client) MergeTags(ctx context.Context, sources []string, into string) (Object, error) {
	var out Object
	err := c.call(ctx, "MergeTags", nil, nil, fields(Object{"sources": list(sources), "into": into}, nil), &out)
	return out, err
}

// DeleteTag strips a tag from every memory.
func (c *Client) DeleteTag(ctx context.Context, tag string) (Object, error) {
	var out Object
	err := c.call(ctx, "DeleteTag", []string{tag}, nil, nil, &out)
	return out, err
}

// Trash

// Trash soft-deletes a memory; TrashRestore brings it back.
func (c *Client) Trash(ctx context.Context, id string) (Object, error) {
	var out Object
	err := c.call(ctx, "Trash", nil, nil, fields(Object{"memory_id": id}, nil), &out)
	return out, err
}

// TrashList lists what is in the trash.
func (c *Client) TrashList(ctx context.Context) (Object, error) {
	var out Object
	err := c.call(ctx, "TrashList", nil, nil, nil, &out)
	return out, err
}

// TrashRestore brings a trashed memory back.
func (c *Client) TrashRestore(ctx context.Context, id string) (*Memory, error) {
	out := new(Memory)
	if err := c.call(ctx, "TrashRestore", nil, nil, fields(Object{"memory_id": id}, nil), out); err != nil {
		return nil, err
	}
	return out, nil
}

// TrashPurge drops from the trash for good.
func (c *Client) TrashPurge(ctx context.Context, opts *TrashPurgeOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "TrashPurge", nil, nil, fields(nil, opts), &out)
	return out, err
}

// History

// History is the journal of one memory.
func (c *Client) History(ctx context.Context, id string) (*History, error) {
	out := new(History)
	if err := c.call(ctx, "History", []string{id}, nil, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Versions lists the past texts of a memory.
func (c *Client) Versions(ctx context.Context, id string) (Object, error) {
	var out Object
	err := c.call(ctx, "Versions", []string{id}, nil, nil, &out)
	return out, err
}

// GetAt reconstructs a memory as it was at ts (a number or a string, see
// the note on moments). A memory that did not exist then is a 404.
func (c *Client) GetAt(ctx context.Context, id string, ts any) (*Memory, error) {
	out := new(Memory)
	if err := c.call(ctx, "GetAt", []string{id}, fields(Object{"ts": ts}, nil), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// StateAt reconstructs every live memory as of ts.
func (c *Client) StateAt(ctx context.Context, ts any) (*State, error) {
	out := new(State)
	if err := c.call(ctx, "StateAt", nil, fields(Object{"ts": ts}, nil), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// JournalTail returns the newest journal entries.
func (c *Client) JournalTail(ctx context.Context, opts *JournalOptions) (*Journal, error) {
	out := new(Journal)
	if err := c.call(ctx, "JournalTail", nil, fields(nil, opts), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Undo reverses a journaled change.
func (c *Client) Undo(ctx context.Context, opts *UndoOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "Undo", nil, nil, fields(nil, opts), &out)
	return out, err
}

// Sources, sessions, facts

// Ingest files a long text under a source label, or refreshes what that
// source brought in before. The server reads no file: text is the content.
func (c *Client) Ingest(ctx context.Context, text, source string, opts *IngestOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "Ingest", nil, nil, fields(Object{"text": text, "source": source}, opts), &out)
	return out, err
}

// ListSources lists what has been ingested; prefix "" is everything.
func (c *Client) ListSources(ctx context.Context, prefix string) (Object, error) {
	var out Object
	err := c.call(ctx, "ListSources", nil, fields(given(Object{}, "prefix", prefix), nil), nil, &out)
	return out, err
}

// ForgetSource removes what one source brought in; a dry run unless
// DryRun points to false.
func (c *Client) ForgetSource(ctx context.Context, source string, opts *ForgetSourceOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "ForgetSource", nil, nil, fields(Object{"source": source}, opts), &out)
	return out, err
}

// Checkpoint stores several memories and a diary entry in one call.
func (c *Client) Checkpoint(ctx context.Context, items []RememberItem, opts *CheckpointOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "Checkpoint", nil, nil, fields(Object{"items": itemList(items)}, opts), &out)
	return out, err
}

// DiaryWrite appends an entry to an agent's diary.
func (c *Client) DiaryWrite(ctx context.Context, agent, entry string, opts *DiaryOptions) (*Stored, error) {
	out := new(Stored)
	if err := c.call(ctx, "DiaryWrite", nil, nil, fields(Object{"agent": agent, "entry": entry}, opts), out); err != nil {
		return nil, err
	}
	return out, nil
}

// DiaryRead returns an agent's latest diary entries.
func (c *Client) DiaryRead(ctx context.Context, agent string, opts *DiaryReadOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "DiaryRead", nil, fields(Object{"agent": agent}, opts), nil, &out)
	return out, err
}

// Wakeup builds the context to start a session with.
func (c *Client) Wakeup(ctx context.Context, opts *WakeupOptions) (*Pack, error) {
	out := new(Pack)
	if err := c.call(ctx, "Wakeup", nil, fields(nil, opts), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// SpoolStatus reports the queue of the client hooks.
func (c *Client) SpoolStatus(ctx context.Context) (Object, error) {
	var out Object
	err := c.call(ctx, "SpoolStatus", nil, nil, nil, &out)
	return out, err
}

// FactAssert states a fact; it ends the value it replaces.
func (c *Client) FactAssert(ctx context.Context, subject, predicate, object string, opts *FactOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "FactAssert", nil, nil, fields(Object{"subject": subject, "predicate": predicate, "object": object}, opts), &out)
	return out, err
}

// FactRetract ends a fact without a successor.
func (c *Client) FactRetract(ctx context.Context, subject, predicate string, opts *FactRetractOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "FactRetract", nil, nil, fields(Object{"subject": subject, "predicate": predicate}, opts), &out)
	return out, err
}

// FactQuery returns the facts that hold.
func (c *Client) FactQuery(ctx context.Context, opts *FactQueryOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "FactQuery", nil, fields(nil, opts), nil, &out)
	return out, err
}

// FactTimeline returns everything recorded about a subject.
func (c *Client) FactTimeline(ctx context.Context, subject string, opts *FactTimelineOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "FactTimeline", nil, fields(Object{"subject": subject}, opts), nil, &out)
	return out, err
}

// Operator's commands

// Export writes an archive at path on the server. Like Import and Backup it
// needs a server with a token.
func (c *Client) Export(ctx context.Context, path string, opts *ExportOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "Export", nil, nil, fields(Object{"path": path}, opts), &out)
	return out, err
}

// Import reads an archive from path on the server.
func (c *Client) Import(ctx context.Context, path string, opts *ImportOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "Import", nil, nil, fields(Object{"path": path}, opts), &out)
	return out, err
}

// Backup copies the whole store to a directory on the server. A store that
// is busy answers 503 with code busy.
func (c *Client) Backup(ctx context.Context, opts *BackupOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "Backup", nil, nil, fields(nil, opts), &out)
	return out, err
}

// CompactJournal folds older journal history into snapshots.
func (c *Client) CompactJournal(ctx context.Context, opts *CompactOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "CompactJournal", nil, nil, fields(nil, opts), &out)
	return out, err
}

// PIIScan reports the memories that seem to hold personal data.
func (c *Client) PIIScan(ctx context.Context, opts *PIIScanOptions) (Object, error) {
	var out Object
	err := c.call(ctx, "PIIScan", nil, fields(nil, opts), nil, &out)
	return out, err
}

// Nuke deletes every memory of the collection; confirm must be "DELETE ALL".
func (c *Client) Nuke(ctx context.Context, confirm string) (Object, error) {
	var out Object
	err := c.call(ctx, "Nuke", nil, nil, fields(Object{"confirm": confirm}, nil), &out)
	return out, err
}

// Methods with a rule of their own

// Ready is the readiness report. A server that is not ready answers 503, and
// that is an answer: Ready in it is false, and the error is nil.
func (c *Client) Ready(ctx context.Context) (*Readiness, error) {
	out := new(Readiness)
	if _, err := c.callWith(ctx, "Ready", nil, nil, nil, out, 0, []int{http.StatusServiceUnavailable}); err != nil {
		return nil, err
	}
	return out, nil
}

// Metrics returns the counters and latencies. format is "json" (also "") or
// "prometheus", which fills Text with the text exposition format.
func (c *Client) Metrics(ctx context.Context, format string) (*Metrics, error) {
	out := new(Metrics)
	var into any = &out.Values
	if format == "prometheus" {
		into = &out.Text
	}
	if err := c.call(ctx, "Metrics", nil, given(Object{}, "format", format), nil, into); err != nil {
		return nil, err
	}
	return out, nil
}

// Get returns one memory, or nil (and no error) when there is none with that
// id.
func (c *Client) Get(ctx context.Context, id string) (*Memory, error) {
	out := new(Memory)
	if err := c.call(ctx, "Get", []string{id}, nil, nil, out); err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

// Changes reports what changed after journal number since; pass the answer's
// Next the next time. See ChangesOptions for waiting.
func (c *Client) Changes(ctx context.Context, since int64, opts *ChangesOptions) (*ChangePage, error) {
	var timeout time.Duration
	if opts != nil && opts.Wait > 0 {
		// The wait is the server's to keep; the client only has to outlast it.
		timeout = max(c.timeout, time.Duration(opts.Wait*float64(time.Second))+waitSlack)
	}
	out := new(ChangePage)
	if _, err := c.callWith(ctx, "Changes", nil, fields(Object{"since": since}, opts), nil, out, timeout, nil); err != nil {
		return nil, err
	}
	return out, nil
}

// EraseScope erases everything written within a scope, from every file the
// store keeps. It only counts unless Apply, which the server accepts with
// Confirm "ERASE". It cannot be undone.
func (c *Client) EraseScope(ctx context.Context, opts *EraseOptions) (Object, error) {
	body := fields(Object{"apply": opts != nil && opts.Apply}, opts)
	var out Object
	err := c.call(ctx, "EraseScope", nil, nil, body, &out)
	return out, err
}

// given adds name to fields when value is not empty.
func given(fields Object, name, value string) Object {
	if value != "" {
		fields[name] = value
	}
	return fields
}

// list is ids as the server wants them: a list, never a null.
func list(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

func itemList(items []RememberItem) []any {
	out := make([]any, len(items))
	for i := range items {
		out[i] = fields(Object{"text": items[i].Text}, &items[i].RememberOptions)
	}
	return out
}
