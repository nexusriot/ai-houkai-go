// Portable import from gzipped JSONL .ahkai files. See export.go for format.
package memory

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/inflight"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// ImportConflictPolicy controls what happens when an imported memory's
// id already exists in the destination store.
type ImportConflictPolicy string

const (
	ImportSkip        ImportConflictPolicy = "skip"
	ImportOverwrite   ImportConflictPolicy = "overwrite"
	ImportRename      ImportConflictPolicy = "rename"
	ImportErrorPolicy ImportConflictPolicy = "error"
)

// ImportOpts customises an import.
type ImportOpts struct {
	OnConflict        ImportConflictPolicy
	RegenerateVectors bool
	DryRun            bool
	// Key opens an archive sealed with another key than the store's.
	Key string
	// Evict lets the rows replace the least valuable memories of a store
	// with a cap, whatever its policy; without it what does not fit is
	// refused.
	Evict bool
}

// ImportSummary is the result of MemoryStore.Import.
type ImportSummary struct {
	Imported           int              `json:"imported"`
	Skipped            int              `json:"skipped"`
	Overwritten        int              `json:"overwritten"`
	Renamed            int              `json:"renamed"`
	Errors             []ImportRowError `json:"errors,omitempty"`
	VectorsRegenerated bool             `json:"vectors_regenerated"`
}

// ImportRowError is one (id, message) pair from an import.
type ImportRowError struct {
	ID  string `json:"id"`
	Msg string `json:"msg"`
}

// ImportConflictError is returned when OnConflict=error and at least one id collided.
type ImportConflictError struct {
	Collisions [][2]string // (id, existing_text_preview)
}

func (e *ImportConflictError) Error() string {
	return fmt.Sprintf("%d id collision(s) on import", len(e.Collisions))
}

// Import loads memories from an .ahkai file.
func (s *MemoryStore) Import(ctx context.Context, path string, opts ImportOpts) (ImportSummary, error) {
	if opts.OnConflict == "" {
		opts.OnConflict = ImportSkip
	}
	var summary ImportSummary
	if err := s.refuseWithinScope("import"); err != nil {
		return summary, err
	}
	if err := validateChoice(string(opts.OnConflict), ImportPolicies, "on_conflict"); err != nil {
		return summary, err
	}

	f, err := os.Open(path)
	if err != nil {
		return summary, err
	}
	defer f.Close()
	s.recordCall("import")
	archive, err := s.archiveText(path, f, opts.Key)
	if err != nil {
		return summary, err
	}
	gr, err := gzip.NewReader(archive)
	if err != nil {
		return summary, fmt.Errorf("%s: not gzipped (%w)", path, err)
	}
	defer gr.Close()
	lines := bufio.NewReader(gr)

	var header ExportHeader
	headerLine, err := lines.ReadBytes('\n')
	if err != nil && err != io.EOF {
		return summary, fmt.Errorf("%s: not a gzipped ai-houkai export (%w)", path, err)
	}
	// An object, and nothing else: "[]", "5" and "null" are not a header.
	if trimmed := bytes.TrimSpace(headerLine); len(trimmed) == 0 || trimmed[0] != '{' {
		return summary, fmt.Errorf("%s: missing/bad format header", path)
	}
	if err := json.Unmarshal(headerLine, &header); err != nil {
		return summary, fmt.Errorf("%s: bad header: %w", path, err)
	}
	if header.Format != "ai-houkai/export" {
		return summary, fmt.Errorf("%s: missing/bad format header", path)
	}
	if header.Version > 1 {
		return summary, fmt.Errorf("%s: version %d > reader version 1", path, header.Version)
	}

	srcModel := ""
	srcDim := 0
	if header.Source != nil {
		if v, ok := header.Source["embedding_model"].(string); ok {
			srcModel = v
		}
		if v, ok := header.Source["embedding_dim"].(float64); ok {
			srcDim = int(v)
		}
	}
	modelMismatch := srcModel != "" && s.cfg.EmbeddingModel != "" && srcModel != s.cfg.EmbeddingModel
	if modelMismatch && !opts.RegenerateVectors {
		return summary, fmt.Errorf(
			"embedding model mismatch (file: %q, store: %q) — pass RegenerateVectors=true",
			srcModel, s.cfg.EmbeddingModel,
		)
	}
	regenerate := modelMismatch || opts.RegenerateVectors
	summary.VectorsRegenerated = regenerate
	if !opts.DryRun {
		if err := s.refuseIfReadOnly(); err != nil {
			return summary, err
		}
	}
	useVectors := !regenerate && srcDim > 0

	// Decode before writing so the error policy can check every collision,
	// including repeated IDs inside the archive, without a partial import.
	//
	// A row is a line, as upstream reads it: one that is not JSON, or not an
	// object, is reported and the rows after it are still read. An archive
	// that cannot be read to its end (cut short, or changed in the middle)
	// is refused whole, before anything is written.
	var rows []map[string]any
	for lineno := 2; ; lineno++ {
		line, rerr := lines.ReadBytes('\n')
		if rerr != nil && rerr != io.EOF {
			return summary, fmt.Errorf("%s: truncated archive (%w)", path, rerr)
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var row map[string]any
			if err := json.Unmarshal(line, &row); err != nil {
				msg := "bad json: " + err.Error()
				if line[0] != '{' && json.Valid(line) {
					msg = "row is not an object"
				}
				summary.Errors = append(summary.Errors, ImportRowError{ID: fmt.Sprintf("line:%d", lineno), Msg: msg})
			} else if row == nil {
				summary.Errors = append(summary.Errors, ImportRowError{ID: fmt.Sprintf("line:%d", lineno),
					Msg: "row is not an object"})
			} else {
				rows = append(rows, row)
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		id, _ := row["id"].(string)
		if id == "" {
			meta, _ := row["meta"].(map[string]any)
			id, _ = meta["id"].(string)
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	existing := map[string]Memory{}
	if err := s.load(ctx, existing, ids); err != nil {
		return summary, err
	}
	if opts.OnConflict == ImportErrorPolicy {
		seen := map[string]bool{}
		var collisions [][2]string
		for _, id := range ids {
			if m, ok := existing[id]; ok {
				collisions = append(collisions, [2]string{id, clipRunes(m.Text, 80)})
			} else if seen[id] {
				collisions = append(collisions, [2]string{id, "(duplicate id within import file)"})
			}
			seen[id] = true
		}
		if len(collisions) > 0 {
			return summary, &ImportConflictError{Collisions: collisions}
		}
	}

	if !opts.DryRun {
		// Otherwise every row would be refused on its own.
		if err := s.ensureEmbedder(ctx); err != nil {
			return summary, err
		}
	}

	if !opts.DryRun {
		// What is written and its journal entries are one step for a backup.
		var done func()
		if ctx, done, err = s.whole(ctx); err != nil {
			return summary, err
		}
		defer done()
		// A process that dies half-way leaves its marker, and with it the
		// word that the link index may be behind the rows.
		defer inflight.Begin(s.marker)()
	}
	if s.cfg.MaxMemories != 0 {
		// Room for all that is new, before the first row: an import is not
		// written in part, and does not evict what it is about to overwrite.
		unique := map[string]bool{}
		for _, id := range ids {
			unique[id] = true
		}
		fresh := len(unique) - len(existing)
		if opts.OnConflict == ImportRename {
			fresh = len(rows)
		}
		if !(opts.DryRun && opts.Evict) {
			keep := make([]string, 0, len(existing))
			for id := range existing {
				keep = append(keep, id)
			}
			if err := s.makeRoom(ctx, fresh, keep, &opts.Evict); err != nil {
				return summary, err
			}
		}
	}
	ctx = waiveQuota(ctx)
	restore := s.AsActor("import")
	defer restore()

	w := importWriter{s: s, opts: opts, useVectors: useVectors, summary: &summary,
		existing: existing, renames: map[string]string{}}
	// Rows link to rows that come later in the file, so the other ends are
	// written once, at the end. Rows that were here before may point at ids
	// the file brings; into an empty collection there are none to look for.
	before, _ := s.backend.Count(ctx)
	ctx, linked := s.deferEdges(ctx)
	defer func() {
		if before > 0 {
			s.linksRestore(ctx, w.written)
		}
		linked(ctx)
	}()
	for _, row := range rows {
		if err := w.add(ctx, row); err != nil {
			return summary, err
		}
	}
	if err := w.flush(ctx); err != nil {
		return summary, err
	}

	// A renamed row changes its id, but the rest of the file still references
	// the old one — which now resolves to the pre-existing memory that caused
	// the collision. Left alone, every such link (and superseded_by) silently
	// points at an unrelated row, so re-point them at the rename target.
	if len(w.renames) > 0 && !opts.DryRun {
		if err := s.remapImportedRefs(ctx, w.written, w.renames); err != nil {
			summary.Errors = append(summary.Errors, ImportRowError{ID: "?", Msg: err.Error()})
		}
	}

	return summary, nil
}

// remapImportedRefs re-points this import's links/superseded_by across
// renamed rows. Journaled as edits so state reconstruction sees the corrected
// graph, not the pre-remap ids the import entries recorded.
func (s *MemoryStore) remapImportedRefs(ctx context.Context, writtenIDs []string, renames map[string]string) error {
	mems, err := s.GetMany(ctx, writtenIDs)
	if err != nil {
		return err
	}
	var changes []change
	for _, mem := range mems {
		before := mem.ToDict()
		changed := false
		for i, l := range mem.Links {
			if to, ok := renames[l.To]; ok {
				mem.Links[i].To = to
				changed = true
			}
		}
		if to, ok := renames[mem.SupersededBy]; ok {
			mem.SupersededBy = to
			changed = true
		}
		if !changed {
			continue
		}
		changes = append(changes, change{before, mem, map[string]any{"import_remap": true}})
	}
	_, err = s.writeChanges(ctx, changes)
	return err
}

// importWriter files archive rows in batches.
type importWriter struct {
	s          *MemoryStore
	opts       ImportOpts
	useVectors bool
	summary    *ImportSummary
	existing   map[string]Memory // rows of the archive's ids that are in the store
	renames    map[string]string
	written    []string

	pending []importRow
	queued  map[string]bool
}

type importRow struct {
	mem   Memory
	vec   []float32 // nil = embed the text
	count *int      // the summary field it counts towards
	// before is the row it overwrites, so the journal still knows what it said.
	before map[string]any
}

func (w *importWriter) fail(id string, err error) {
	w.summary.Errors = append(w.summary.Errors, ImportRowError{ID: id, Msg: err.Error()})
}

// add decides what becomes of one row. A bad row is noted in the summary; an
// error means the import cannot go on.
func (w *importWriter) add(ctx context.Context, row map[string]any) error {
	// `meta` carries the full ToDict() snapshot; row.id / row.text override.
	meta, _ := row["meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	rowID, _ := row["id"].(string)
	if rowID != "" {
		meta["id"] = rowID
	}
	if txt, ok := row["text"].(string); ok && txt != "" {
		meta["text"] = txt
	}
	if err := importProblem(meta); err != nil {
		w.fail(rowID, err)
		return nil
	}
	r := importRow{mem: imported(meta), count: &w.summary.Imported}
	if raw, ok := row["vector"].([]any); ok && w.useVectors {
		r.vec = make([]float32, len(raw))
		for i, x := range raw {
			if f, ok := x.(float64); ok {
				r.vec[i] = float32(f)
			}
		}
	}
	// An archive is one more way in: what the tier takes out of a write it
	// takes out of a row.
	if err := w.s.privateRow(&r); err != nil {
		return err
	}

	if w.queued[r.mem.ID] {
		// The archive names this id twice: the first has to be settled.
		if err := w.flush(ctx); err != nil {
			return err
		}
	}
	if old, ok := w.existing[r.mem.ID]; ok {
		switch w.opts.OnConflict {
		case ImportRename:
			oldID := r.mem.ID
			r.mem.ID = uuid.NewString()
			// A second copy of a tracked chunk is not part of the source.
			r.mem.ChunkIndex = NoChunk
			w.renames[oldID] = r.mem.ID
			r.count = &w.summary.Renamed
		case ImportOverwrite:
			r.count, r.before = &w.summary.Overwritten, old.ToDict()
		default: // skip; under the error policy nothing gets here
			w.summary.Skipped++
			return nil
		}
	}
	if w.opts.DryRun {
		*r.count++
		return nil
	}
	if w.queued == nil {
		w.queued = map[string]bool{}
	}
	w.pending, w.queued[r.mem.ID] = append(w.pending, r), true
	if len(w.pending) >= embedBatch {
		return w.flush(ctx)
	}
	return nil
}

// flush embeds what has no vector and writes the pending rows.
func (w *importWriter) flush(ctx context.Context) error {
	rows := w.pending
	w.pending, w.queued = nil, nil
	var texts []string
	for _, r := range rows {
		if len(r.vec) == 0 {
			texts = append(texts, r.mem.Text)
		}
	}
	vecs, refused, err := w.s.embedEach(ctx, texts)
	if err != nil {
		// Every row would fail the same way, and the import would end as a
		// success without them.
		return fmt.Errorf("import stopped: %w", err)
	}
	var items []vector.Item
	var ready []importRow
	var preserved []bool // the file's vector was used
	next := 0
	for _, r := range rows {
		kept := len(r.vec) > 0
		if !kept {
			r.vec = vecs[next]
			if err := refused[next]; err != nil {
				w.fail(r.mem.ID, fmt.Errorf("embed: %w", err))
				next++
				continue
			}
			next++
		}
		if err := w.s.checkVector(r.vec); err != nil {
			w.fail(r.mem.ID, err)
			continue
		}
		if r.mem.Links == nil {
			r.mem.Links = []Link{}
		}
		if r.mem.Tags == nil {
			r.mem.Tags = []string{}
		}
		items = append(items, vector.Item{ID: r.mem.ID, Content: r.mem.Text, Embedding: r.vec,
			Metadata: MemoryToMetadata(r.mem)})
		ready, preserved = append(ready, r), append(preserved, kept)
	}
	if len(items) == 0 {
		return nil
	}
	// Backend.Add upserts, so an overwritten row is replaced in one step.
	if err := w.s.backend.Add(ctx, items); err != nil {
		for _, r := range ready {
			w.fail(r.mem.ID, err)
		}
		return nil
	}
	for i, r := range ready {
		w.s.journalEntry("import", r.mem.ID, r.before, r.mem.ToDict(), map[string]any{
			"vectors_preserved": preserved[i],
		})
		*r.count++
		w.existing[r.mem.ID] = r.mem
		w.written = append(w.written, r.mem.ID)
	}
	return nil
}

func (s *MemoryStore) checkVector(vec []float32) error {
	if len(vec) == 0 {
		return fmt.Errorf("empty import vector")
	}
	if dim := s.embedder.Dim(); dim > 0 && len(vec) != dim {
		return fmt.Errorf("import vector dimension %d does not match embedder dimension %d", len(vec), dim)
	}
	for _, v := range vec {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return fmt.Errorf("import vector must contain finite numbers")
		}
	}
	return nil
}

// Undo reverses a single journal entry where possible. Returns true on success.
func (s *MemoryStore) Undo(ctx context.Context, e JournalEntry) (bool, error) {
	if s.journal == nil || e.Scope != s.journal.Scope || !s.journaledInScope(e) {
		return false, nil
	}
	ctx, done, err := s.whole(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	switch e.Op {
	case "feedback":
		return s.undoFeedback(ctx, e)

	case "remember":
		ok, err := s.Forget(ctx, e.ID)
		if err != nil || !ok {
			return ok, err
		}
		s.journalEntry("undo", e.ID, nil, nil, map[string]any{"of": e.TS, "of_op": e.Op})
		return true, nil

	case "forget":
		if e.Before == nil {
			return false, nil
		}
		if _, err := s.GetByID(ctx, e.ID); err == nil {
			// Already exists — refuse to clobber.
			return false, nil
		}
		mem := MemoryFromDict(e.Before)
		mem.LastAccessed = nowFloat() // or decay would prune it again at once
		vecs, err := s.embed(ctx, []string{mem.Text})
		if err != nil {
			return false, err
		}
		// What comes back was here before: the cap is not asked again.
		if err := s.backend.Add(waiveQuota(ctx), []vector.Item{{
			ID:        mem.ID,
			Content:   mem.Text,
			Embedding: vecs[0],
			Metadata:  MemoryToMetadata(mem),
		}}); err != nil {
			return false, err
		}
		// Links that pointed at it stayed on their sources.
		s.linksRestore(ctx, []string{mem.ID})
		// Trash deletes through Forget, so undoing that entry brings the row
		// back — and a trash entry for a live memory is a recovery point that
		// recovers nothing, while making TrashRestore a no-op on the newer row.
		// Drop it; a plain forget has nothing to drop.
		if _, err := s.trashPurge(ctx, mem.ID); err != nil {
			return false, err
		}
		s.journalEntry("undo", mem.ID, nil, mem.ToDict(), map[string]any{"of": e.TS, "of_op": e.Op})
		return true, nil

	case "edit":
		if e.Before == nil || e.After == nil {
			return false, nil
		}
		current, err := s.GetByID(ctx, e.ID)
		if err != nil {
			return false, nil // memory has since been forgotten
		}
		// Compare persisted representations: metadata rounds floating-point
		// fields, and a journal round-trip changes JSON numeric types.
		currentState := MemoryToMetadata(current)
		afterState := MemoryToMetadata(MemoryFromDict(e.After))
		for _, key := range []string{"last_accessed", "access_count", "chunk_index",
			"fb_pos", "fb_neg", "fb_at"} {
			delete(currentState, key)
			delete(afterState, key)
		}
		if !reflect.DeepEqual(currentState, afterState) {
			return false, nil
		}
		restored := MemoryFromDict(e.Before)
		restored.ChunkIndex = current.ChunkIndex
		restored.LastAccessed, restored.AccessCount = current.LastAccessed, current.AccessCount
		// What was said about the memory since was not part of the edit.
		restored.FbPos, restored.FbNeg, restored.FbAt = current.FbPos, current.FbNeg, current.FbAt
		// Always re-embed: the edit may have changed the text, and
		// re-embedding unchanged text is harmless (matches Python).
		if err := s.UpdateMemory(waiveQuota(ctx), restored, true); err != nil {
			return false, err
		}
		s.journalEntry("undo", e.ID, current.ToDict(), restored.ToDict(),
			map[string]any{"of": e.TS, "of_op": e.Op})
		return true, nil

	case "supersede":
		// Only reverse THIS supersede: if the memory has since been restored
		// and superseded by something else, Restore would undo that newer,
		// unrelated supersede instead.
		newID, _ := e.Meta["new_id"].(string)
		if newID == "" && e.After != nil {
			newID, _ = e.After["superseded_by"].(string)
		}
		cur, err := s.GetByID(ctx, e.ID)
		if err != nil || newID == "" || cur.SupersededBy != newID {
			return false, nil
		}
		ok, err := s.Restore(ctx, e.ID)
		if err != nil || !ok {
			return false, err
		}
		s.journalEntry("undo", e.ID, nil, nil, map[string]any{"of": e.TS, "of_op": e.Op})
		return true, nil

	case "restore":
		sid, _ := e.Meta["superseder_id"].(string)
		if sid == "" {
			return false, nil
		}
		if _, err := s.GetByID(ctx, sid); err != nil {
			return false, nil
		}
		if err := s.Supersede(ctx, e.ID, sid); err != nil {
			return false, err
		}
		s.journalEntry("undo", e.ID, nil, nil, map[string]any{"of": e.TS, "of_op": e.Op})
		return true, nil

	case "link":
		src, _ := e.Meta["src_id"].(string)
		dst, _ := e.Meta["dst_id"].(string)
		rel, _ := e.Meta["rel"].(string)
		if src == "" {
			src = e.ID
		}
		removed, err := s.unlinkRaw(ctx, src, dst, rel)
		if err != nil || len(removed) == 0 {
			return false, err
		}
		s.journalEntry("undo", e.ID, nil, nil, undoneEdgeMeta(e))
		return true, nil

	case "unlink":
		src, _ := e.Meta["src_id"].(string)
		dst, _ := e.Meta["dst_id"].(string)
		if src == "" {
			src = e.ID
		}
		// A rel="" unlink may have removed several differently-typed edges;
		// meta["removed_rels"] records them. Entries written before that
		// field existed fall back to the single rel.
		var rels []string
		if raw, ok := e.Meta["removed_rels"].([]any); ok {
			for _, r := range raw {
				if s, ok := r.(string); ok {
					rels = append(rels, s)
				}
			}
		}
		if len(rels) == 0 {
			rel, _ := e.Meta["rel"].(string)
			if rel == "" {
				rel = RelRelated
			}
			rels = []string{rel}
		}
		addedAny := false
		for _, r := range rels {
			added, err := s.linkRaw(ctx, src, dst, r)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					return false, nil // an endpoint has since been forgotten
				}
				return false, err
			}
			if added {
				addedAny = true
			}
		}
		if !addedAny {
			return false, nil
		}
		s.journalEntry("undo", e.ID, nil, nil, undoneEdgeMeta(e))
		return true, nil
	}
	// reflect / decay / import / export / undo themselves are not undoable.
	return false, nil
}

// imported builds the memory of a checked archive row, filling in what an
// archive written by hand leaves out.
func imported(meta map[string]any) Memory {
	m := MemoryFromDict(meta)
	m.Importance = clamp01(m.Importance)
	if m.CreatedAt == 0 {
		m.CreatedAt = nowFloat()
	}
	if m.LastAccessed == 0 {
		m.LastAccessed = nowFloat()
	}
	m.ContentHash = ContentHash(m.Text)
	return m
}

// importProblem says why an archive row cannot be imported as it is. An
// archive is caller-supplied, and numbers or shapes stored verbatim would
// break ranking or addressing later.
func importProblem(meta map[string]any) error {
	id, _ := meta["id"].(string)
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("missing id")
	}
	if len([]rune(id)) > 128 || strings.ContainsAny(id, "/\\") || strings.ContainsFunc(id, unicode.IsSpace) {
		return fmt.Errorf("id must be at most 128 characters, without slashes or whitespace")
	}
	if text, _ := meta["text"].(string); strings.TrimSpace(text) == "" {
		return fmt.Errorf("text must be a non-empty string")
	}
	if v, ok := meta["chunk_index"]; ok && v != nil {
		if f, isNum := v.(float64); !isNum || f != math.Trunc(f) || f < -1 || f > 1e12 {
			return fmt.Errorf("chunk_index must be an integer of at least -1")
		}
	}
	for name, choices := range map[string][]string{"type": MemoryTypes, "trust": TrustLevels} {
		if v := meta[name]; v != nil && v != "" {
			word, _ := v.(string)
			if err := validateChoice(word, choices, name); err != nil {
				return err
			}
		}
	}
	numbers := map[string]float64{}
	for _, name := range []string{"importance", "polarity", "created_at", "last_accessed", "access_count",
		"superseded_at", "expires_at", "valid_from", "valid_until", "fb_pos", "fb_neg", "fb_at"} {
		v, isNum := meta[name].(float64)
		if !isNum && meta[name] != nil {
			return fmt.Errorf("%s must be a number", name)
		}
		if name != "polarity" && name != "importance" && !isInstant(v) {
			return fmt.Errorf("%s must be >= 0", name)
		}
		numbers[name] = v
	}
	if p := numbers["polarity"]; p != -1 && p != 0 && p != 1 {
		return fmt.Errorf("polarity must be -1, 0, or +1 — got %v", p)
	}
	from, until := numbers["valid_from"], numbers["valid_until"]
	if _, _, err := resolveValidity(&from, &until); err != nil {
		return err
	}
	if v := meta["tags"]; v != nil {
		raw, isList := v.([]any)
		tags := make([]string, len(raw))
		for i, t := range raw {
			tag, isStr := t.(string)
			isList, tags[i] = isList && isStr, tag
		}
		if !isList {
			return fmt.Errorf("tags must be a list of strings")
		}
		if err := validateTags(tags); err != nil {
			return err
		}
	}
	if v, ok := meta["idem_key"]; ok && v != nil {
		if _, isStr := v.(string); !isStr {
			return fmt.Errorf("idem_key must be a string")
		}
	}
	if err := factProblem(meta); err != nil {
		return err
	}
	if v, ok := meta["entities"]; ok && v != nil {
		raw, isList := v.([]any)
		if !isList {
			return fmt.Errorf("entities must be a list of strings")
		}
		names := make([]string, len(raw))
		for i, e := range raw {
			name, isStr := e.(string)
			if !isStr {
				return fmt.Errorf("entities must be a list of strings")
			}
			names[i] = name
		}
		if _, err := checkEntities(names); err != nil {
			return err
		}
	}
	return nil
}

// archiveText is what an archive holds once opened: the file itself, or, for
// a sealed one, what the store's key (or key, when it was sealed with
// another) opens. A sealed archive is opened whole before a line of it is
// handed on, so a wrong key or a damaged file is known before anything is
// read from it.
func (s *MemoryStore) archiveText(path string, f *os.File, key string) (io.Reader, error) {
	if !encrypt.IsEncryptedArchive(path) {
		return f, nil
	}
	cipher := s.cipher
	if key != "" {
		var err error
		if cipher, err = encrypt.NewCipher(key); err != nil {
			return nil, err
		}
	}
	if cipher == nil {
		return nil, encrypt.KeyErrorf("%s: this archive is encrypted — open the store with its key (%s or %s), or pass key=",
			path, encrypt.KeyEnv, encrypt.KeyFileEnv)
	}
	var plain bytes.Buffer
	if err := cipher.DecryptFile(f, &plain, path); err != nil {
		return nil, err
	}
	return &plain, nil
}
