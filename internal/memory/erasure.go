package memory

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Erasing one scope: everything written for an owner, an agent or a session.
//
// Forget removes a row and keeps what it said in the journal, so it can be
// undone. An erasure is the opposite promise: afterwards the content is in
// none of the files the store keeps. That means the rows, the trash, the
// journal entries about them and the records beside the store that name
// them. The ids go as well: from the links and markers of the rows that
// stay, and from their history.
//
// Best-effort, and it says what it could not do: the receipt lists any file
// that still holds one of the erased texts or ids. It does not reach backups
// and archives made earlier, or what the file system keeps of a deleted file.

const (
	// ReceiptPrefix starts the name of the receipt an erasure writes beside
	// the store. A backup has to take receipts with it.
	ReceiptPrefix = "erasure-"
	// EraseConfirm is what a remote caller passes to apply an erasure.
	EraseConfirm = "ERASE"

	eraseNeedles     = 200 // texts looked for afterwards, at most
	eraseNeedleChars = 48
	eraseMinNeedle   = 8
	eraseBatch       = 500
)

// ErasureNotes is what an erasure does not reach; every receipt carries it.
var ErasureNotes = []string{
	"backups and exported archives made before the erasure are not touched",
	"the spool of pending hook jobs is not examined",
	"the vector store keeps each memory in a file of its own and removes it with " +
		"the memory; what the file system still holds of a deleted file is out of reach",
	"a process that stays up after the erasure may still hold what it read before: " +
		"erase from the command line, or restart the server afterwards",
}

// eraseNotSearched are the files the search for what is left passes over.
var eraseNotSearched = map[string]bool{".lock": true, ".pid": true}

var uuidShape = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// EraseOpts are the optional parts of EraseScope.
type EraseOpts struct {
	// Apply erases; without it nothing changes and the counts say what
	// would go.
	Apply bool
	// NoVerify skips the search of the store directory for what is left.
	NoVerify bool
}

// Residue is a file that still holds something of what was erased.
type Residue struct {
	File string `json:"file"`
	Hits int    `json:"hits"`
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// EraseScope removes everything written within scope from every file this
// store keeps, and writes a receipt.
//
// Without opts.Apply nothing changes and the counts say what would go. With
// it, this cannot be undone: the journal entries that could bring a memory
// back are blanked too (they keep their number and time). The receipt names
// the scope by hash only, so it says nothing to someone who does not already
// know whom it was about. Unless opts.NoVerify, the store directory is then
// searched for the erased texts and ids, and what still holds one is listed.
//
// It needs a store that is not itself bound to a scope, and one that is not
// read-only to apply.
func (s *MemoryStore) EraseScope(ctx context.Context, scope Scope, opts EraseOpts) (map[string]any, error) {
	if err := s.refuseWithinScope("erase_scope"); err != nil {
		return nil, err
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	if scope.IsZero() {
		return nil, validationErrorf("erase_scope needs a scope: an owner, an agent or a session " +
			"(nuke removes a whole collection)")
	}
	if !opts.Apply {
		found, err := s.eraseFind(ctx, scope)
		if err != nil {
			return nil, err
		}
		return map[string]any{"applied": false, "collection": s.cfg.Collection, "scope_sha256": scope.digests(),
			"memories": len(found.rows), "trash": found.parked, "journal_entries": found.entries}, nil
	}
	if s.readOnly.Load() {
		return nil, ErrReadOnly
	}
	var receipt map[string]any
	// No writer may add a row of the scope, or a journal line, in between.
	err := s.WithExclusiveWrites(ctx, WholeStoreLockTimeout, func(ctx context.Context) (err error) {
		receipt, err = s.eraseScope(ctx, scope, !opts.NoVerify)
		return err
	})
	return receipt, err
}

func (sc Scope) digests() map[string]string {
	out := map[string]string{}
	for k, v := range sc.AsMap() {
		out[k] = digest(v)
	}
	return out
}

// erasable is what an erasure found to take.
type erasable struct {
	rows    []vector.Item
	parked  int
	entries int // journal entries about the scope
	ids     map[string]bool
	texts   []string
}

// eraseAbout says whether a journal entry of this collection was written
// within the scope, or carries a row of it.
func (s *MemoryStore) eraseAbout(e JournalEntry, within Scope) bool {
	if !s.ownEntry(e) {
		return false
	}
	if (e.Before != nil && within.matchesRow(e.Before)) || (e.After != nil && within.matchesRow(e.After)) {
		return true
	}
	told, said := e.Meta["memory_scope"].(map[string]any)
	return said && within.matchesRow(told)
}

// ownEntry says whether a journal line is this collection's; one from before
// lines said whose they were is taken to be.
func (s *MemoryStore) ownEntry(e JournalEntry) bool {
	return s.journal == nil || e.Scope == "" || e.Scope == s.journal.Scope
}

// eraseFind reads what there is of the scope: its rows, its trash, and what
// the journal knows, which includes rows forgotten long ago.
func (s *MemoryStore) eraseFind(ctx context.Context, within Scope) (erasable, error) {
	found := erasable{ids: map[string]bool{}}
	view, err := s.Scoped(within)
	if err != nil {
		return found, err
	}
	if found.rows, err = view.backend.All(ctx); err != nil {
		return found, err
	}
	for _, it := range found.rows {
		found.ids[it.ID] = true
		found.texts = append(found.texts, it.Content)
	}
	trash, err := s.readTrash()
	if err != nil {
		return found, err
	}
	for _, e := range trash {
		if s.eraseParked(e, within) {
			found.parked++
			found.ids[e.MemoryID] = true
			found.texts = append(found.texts, eraseText(e.Memory["text"]))
		}
	}
	if s.journal == nil {
		return found, nil
	}
	var failed error
	s.journal.scan(true, func(_ string, line []byte) bool {
		e, ok := s.journal.decode(line)
		if !ok {
			failed = s.journal.unopened(line)
			return failed == nil
		}
		if s.eraseAbout(e, within) {
			found.entries++
			if e.ID != "" && e.ID != "*" {
				found.ids[e.ID] = true
			}
		}
		return true
	})
	return found, failed
}

func (s *MemoryStore) eraseParked(e TrashEntry, within Scope) bool {
	return (e.Collection == "" || e.Collection == s.cfg.Collection) && within.matchesRow(e.Memory)
}

// eraseScope is the whole of an erasure. The caller holds the store
// exclusively and ctx says so.
func (s *MemoryStore) eraseScope(ctx context.Context, within Scope, verify bool) (map[string]any, error) {
	found, err := s.eraseFind(ctx, within)
	if err != nil {
		return nil, err
	}
	ids := found.ids
	// The texts to look for afterwards: those of the rows, and every earlier
	// wording the journal kept.
	texts := found.texts
	if s.journal != nil {
		s.journal.scan(true, func(_ string, line []byte) bool {
			if e, ok := s.journal.decode(line); ok && s.ownEntry(e) && (s.eraseAbout(e, within) || ids[e.ID]) {
				for _, row := range []map[string]any{e.Before, e.After} {
					texts = append(texts, eraseText(row["text"]))
				}
			}
			return true
		})
	}

	// The rows, without a "forget" entry: the gateway takes them out of the
	// lists of what they pointed at.
	gone := make([]string, len(found.rows))
	for i, it := range found.rows {
		gone[i] = it.ID
	}
	for start := 0; start < len(gone); start += eraseBatch {
		if err := s.backend.Delete(ctx, gone[start:min(start+eraseBatch, len(gone))]); err != nil {
			return nil, err
		}
	}
	if err := s.eraseFromRows(ctx, ids, found.rows); err != nil {
		return nil, err
	}
	if err := s.eraseFromTrash(ctx, within, ids); err != nil {
		return nil, err
	}
	counts := map[string]any{"memories": len(found.rows), "trash": found.parked, "journal_entries": 0}
	if s.journal != nil {
		n, err := s.eraseFromJournal(within, ids)
		if err != nil {
			return nil, err
		}
		counts["journal_entries"] = n
	}
	records, err := s.eraseRecords(ids)
	if err != nil {
		return nil, err
	}
	for k, v := range records {
		counts[k] = v
	}
	// What a client was shown before may quote what is gone.
	s.pinnedChanged.Store(true)
	s.retracted.Store(true)

	directory := sidecar.StoreParent(s.cfg.Path)
	name := ReceiptPrefix + time.Now().UTC().Format("20060102T150405") + "-" + eraseSuffix() + ".json"
	levels := within.digests()
	meta := map[string]any{"scope_sha256": levels, "receipt": name}
	for k, v := range counts {
		meta[k] = v
	}
	s.journalEntry("erase", "", nil, nil, meta)

	var residue []Residue
	if verify {
		if residue, err = FindResidue(directory, eraseNeedlesOf(texts, ids)); err != nil {
			return nil, err
		}
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	// Kept in upstream's shape. This backend has no queue to blank and no
	// pages to free: a row is one file, and it went with the row.
	vectorStore := map[string]any{"queue_rows": 0, "vacuumed": false, "index_files": 0, "error": nil}
	receipt := map[string]any{
		"v": 1, "kind": "erasure", "at": nowFloat(), "collection": s.cfg.Collection,
		"scope_sha256": levels, "ids_sha256": digest(strings.Join(sorted, "\n")),
		"vector_store": vectorStore, "residue": residue, "complete": len(residue) == 0,
		"notes": ErasureNotes,
	}
	if residue == nil {
		receipt["residue"] = []Residue{}
	}
	if verify {
		receipt["verified"] = len(residue) == 0
	} else {
		receipt["verified"] = nil
	}
	for k, v := range counts {
		receipt[k] = v
	}
	if err := sidecar.WriteJSON(filepath.Join(directory, name), receipt); err != nil {
		return nil, err
	}
	receipt["applied"], receipt["receipt"] = true, filepath.Join(directory, name)
	return receipt, nil
}

func eraseSuffix() string {
	raw := make([]byte, 4)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}

// eraseFromRows takes ids out of the rows that stay: a link to an erased
// memory, and the mark of having been superseded by one, which would keep a
// row hidden for good behind an id that no longer exists.
func (s *MemoryStore) eraseFromRows(ctx context.Context, ids map[string]bool, erased []vector.Item) error {
	items, err := s.backend.All(ctx)
	if err != nil {
		return err
	}
	gone := make(map[string]Memory, len(erased))
	for _, it := range erased {
		gone[it.ID] = MetadataToMemory(it.ID, it.Content, it.Metadata)
	}
	var patches []vector.MetadataPatch
	for _, it := range items {
		m := MetadataToMemory(it.ID, it.Content, it.Metadata)
		changed := false
		kept := m.Links[:0:0]
		for _, l := range m.Links {
			if ids[l.To] {
				changed = true
				continue
			}
			kept = append(kept, l)
		}
		m.Links = kept
		if ids[m.SupersededBy] {
			// A fact that ended when the erased one began holds again.
			if next, known := gone[m.SupersededBy]; known && endedBy(m, next) {
				m.ValidUntil = 0
			}
			m.SupersededBy, m.SupersededAt, changed = "", 0, true
		}
		if changed {
			patches = append(patches, vector.MetadataPatch{ID: m.ID, Meta: MemoryToMetadata(m)})
		}
	}
	for start := 0; start < len(patches); start += eraseBatch {
		if _, err := s.backend.UpdateMetadataMany(ctx, patches[start:min(start+eraseBatch, len(patches))]); err != nil {
			return err
		}
	}
	return s.linksForget(ctx, ids)
}

// eraseRow takes ids out of a row as the journal and the trash keep it; it
// reports whether the row changed.
func eraseRow(row map[string]any, ids map[string]bool) bool {
	if row == nil {
		return false
	}
	changed := false
	if links, ok := row["links"].([]any); ok {
		kept := make([]any, 0, len(links))
		for _, l := range links {
			if link, ok := l.(map[string]any); ok && ids[eraseText(link["to"])] {
				changed = true
				continue
			}
			kept = append(kept, l)
		}
		if changed {
			row["links"] = kept
		}
	}
	if ids[eraseText(row["superseded_by"])] {
		row["superseded_by"], changed = "", true
		if _, has := row["superseded_at"]; has {
			row["superseded_at"] = 0.0
		}
	}
	return changed
}

// eraseNames says whether a value of a journal entry's meta is, or holds, one
// of ids.
func eraseNames(v any, ids map[string]bool) bool {
	switch v := v.(type) {
	case string:
		return ids[v]
	case []any:
		for _, item := range v {
			if eraseNames(item, ids) {
				return true
			}
		}
	case map[string]any:
		for _, item := range v {
			if eraseNames(item, ids) {
				return true
			}
		}
	}
	return false
}

// eraseFromTrash drops the scope's entries and rewrites the file.
func (s *MemoryStore) eraseFromTrash(ctx context.Context, within Scope, ids map[string]bool) error {
	if _, err := os.Stat(s.TrashPath()); os.IsNotExist(err) {
		return nil
	}
	_, done, err := s.whole(ctx)
	if err != nil {
		return err
	}
	defer done()
	unlock, err := s.lockTrash()
	if err != nil {
		return err
	}
	defer unlock()
	entries, damaged, err := s.readTrashChecked()
	if err != nil {
		return err
	}
	keep, changed := make([]TrashEntry, 0, len(entries)), false
	for _, e := range entries {
		own := e.Collection == "" || e.Collection == s.cfg.Collection
		if s.eraseParked(e, within) || (own && ids[e.MemoryID]) {
			changed = true
			continue
		}
		if own && eraseRow(e.Memory, ids) {
			changed = true
		}
		keep = append(keep, e)
	}
	if !changed {
		return nil
	}
	return s.writeTrash(keep, damaged)
}

// eraseFromJournal replaces every entry about the erased memories with one
// that keeps its number, time and collection and says nothing else, so the
// numbering stays whole and the journal still verifies. An entry of another
// memory that only mentions one of them in a row it carries (a link, the
// superseded mark) keeps what it says of its own. A line that cannot be read
// and names one of the ids is dropped. It returns how many lines went.
func (s *MemoryStore) eraseFromJournal(within Scope, ids map[string]bool) (int, error) {
	j := s.journal
	blanked := 0
	var failed error
	_, err := j.Rewrite(func(line []byte) []byte {
		e, ok := j.decode(line)
		if !ok {
			for _, id := range uuidShape.FindAll(line, -1) {
				if ids[string(id)] {
					blanked++
					return nil
				}
			}
			return line
		}
		if !s.ownEntry(e) || e.Op == "erased" {
			return line
		}
		if s.eraseAbout(e, within) || ids[e.ID] || eraseNames(e.Meta, ids) {
			blank, err := j.encode(JournalEntry{TS: e.TS, Op: "erased", Actor: "erasure",
				Meta: map[string]any{}, Scope: e.Scope, Seq: e.Seq})
			if err != nil {
				failed = err
				return line
			}
			blanked++
			return blank
		}
		before, after := eraseRow(e.Before, ids), eraseRow(e.After, ids)
		if !before && !after {
			return line
		}
		scrubbed, err := j.encode(e)
		if err != nil {
			failed = err
			return line
		}
		return scrubbed
	})
	if err == nil {
		err = failed
	}
	return blanked, err
}

// eraseRecords takes ids out of the records kept beside the store.
func (s *MemoryStore) eraseRecords(ids map[string]bool) (map[string]int, error) {
	done := map[string]int{"sources": 0, "auto_links": 0, "corecall_pairs": 0}

	// Source manifests, those of every scope: one that lists an erased chunk
	// or card goes whole.
	root := LedgerDir(s.cfg.Path, s.cfg.Collection)
	var manifests []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".json") {
			manifests = append(manifests, path)
		}
		return nil
	})
	sort.Strings(manifests)
	for _, path := range manifests {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		named := false
		for _, id := range uuidShape.FindAll(raw, -1) {
			if ids[string(id)] {
				named = true
				break
			}
		}
		if named && os.Remove(path) == nil {
			done["sources"]++
			_ = os.Remove(lockPath(path))
			_ = os.Remove(filepath.Dir(path)) // a scope's directory, once it is empty
		}
	}

	path := AutolinksPath(s.cfg.Path, s.cfg.Collection)
	if _, err := os.Stat(path); err == nil {
		record, err := sidecar.ReadJSON(path)
		if err != nil {
			return done, err
		}
		edges, _ := record["edges"].([]any)
		kept := make([]any, 0, len(edges))
		for _, e := range edges {
			edge, ok := e.(map[string]any)
			if !ok || ids[eraseText(edge["src"])] || ids[eraseText(edge["dst"])] {
				continue
			}
			kept = append(kept, e)
		}
		if done["auto_links"] = len(edges) - len(kept); done["auto_links"] > 0 {
			record["edges"] = kept
			if err := sidecar.WriteJSON(path, record); err != nil {
				return done, err
			}
		}
	}

	// Co-recall: what this process counted and has not written, then the file.
	c := &s.corecall
	c.mu.Lock()
	for pair := range c.pending {
		if ids[pair[0]] || ids[pair[1]] {
			delete(c.pending, pair)
		}
	}
	for id := range c.seen {
		if ids[id] {
			delete(c.seen, id)
		}
	}
	c.mu.Unlock()
	path = CorecallPath(s.cfg.Path, s.cfg.Collection)
	if _, err := os.Stat(path); err == nil {
		state, err := readCorecall(path)
		if err != nil {
			return done, err
		}
		for key := range state.pairs {
			a, b, _ := strings.Cut(key, "|")
			if ids[a] || ids[b] {
				delete(state.pairs, key)
				done["corecall_pairs"]++
			}
		}
		for id := range state.seen {
			if ids[id] {
				delete(state.seen, id)
			}
		}
		if done["corecall_pairs"] > 0 {
			if err := sidecar.WriteJSON(path, map[string]any{
				"v": 1, "recalls": state.recalls, "seen": state.seen, "pairs": state.pairs}); err != nil {
				return done, err
			}
		}
	}

	listed := make([]string, 0, len(ids))
	for id := range ids {
		listed = append(listed, id)
	}
	s.implicitDrop(listed)

	// The start-of-session snapshot quotes pinned memories; a server writes
	// it again.
	_ = os.Remove(wakeupSnapshotPath(s.cfg.Path, s.cfg.Collection))
	return done, nil
}

// wakeupSnapshotPath is spool.WakeupPath, which this package cannot import.
func wakeupSnapshotPath(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath), "wakeup."+sidecar.StoreKey(storePath, collection)+".md")
}

// eraseNeedlesOf is what to look for on disk: the start of each text, as
// written plainly and as JSON writes it, and every id.
func eraseNeedlesOf(texts []string, ids map[string]bool) [][]byte {
	seen := map[string]bool{}
	var out [][]byte
	add := func(form string) {
		if form != "" && !seen[form] {
			seen[form] = true
			out = append(out, []byte(form))
		}
	}
	taken := 0
	for _, text := range texts {
		if text == "" || seen["\x00"+text] {
			continue
		}
		seen["\x00"+text] = true
		if taken++; taken > eraseNeedles {
			break
		}
		piece, _, _ := strings.Cut(clipRunes(text, eraseNeedleChars), "\n")
		if len([]rune(piece)) < eraseMinNeedle {
			continue
		}
		add(piece)
		if quoted, err := json.Marshal(piece); err == nil {
			add(string(quoted[1 : len(quoted)-1]))
			add(asciiEscaped(string(quoted[1 : len(quoted)-1])))
		}
		var plain bytes.Buffer
		enc := json.NewEncoder(&plain)
		enc.SetEscapeHTML(false)
		if enc.Encode(piece) == nil {
			add(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(plain.String()), `"`), `"`))
		}
	}
	for id := range ids {
		if len(id) >= eraseMinNeedle {
			add(id)
		}
	}
	return out
}

// FindResidue lists the files under directory that hold any of needles, read
// as they are and, if gzipped, unpacked. Lock and pid files are passed over.
func FindResidue(directory string, needles [][]byte) ([]Residue, error) {
	found := []Residue{}
	if len(needles) == 0 {
		return found, nil
	}
	// Needles by their first four bytes: one look per position of a file.
	const head = 4
	index := map[uint32][][]byte{}
	for _, n := range needles {
		if len(n) >= head {
			key := binary.LittleEndian.Uint32(n)
			index[key] = append(index[key], n)
		}
	}
	count := func(data []byte) (hits int) {
		for at := 0; at+head <= len(data); at++ {
			for _, n := range index[binary.LittleEndian.Uint32(data[at:])] {
				if bytes.HasPrefix(data[at:], n) {
					hits++
					break
				}
			}
		}
		return hits
	}
	var files []string
	err := filepath.WalkDir(directory, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && !eraseNotSearched[filepath.Ext(path)] {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return found, err
	}
	sort.Strings(files)
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		hits := count(data)
		if strings.HasSuffix(path, ".gz") {
			if zr, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
				// What can be read of a damaged file is still searched.
				// A short file may be packed as it is: counted once.
				plain, _ := io.ReadAll(zr)
				hits = max(hits, count(plain))
			}
		}
		if hits > 0 {
			rel, err := filepath.Rel(directory, path)
			if err != nil {
				rel = path
			}
			found = append(found, Residue{File: filepath.ToSlash(rel), Hits: hits})
		}
	}
	return found, nil
}

// eraseText is v when it is a string.
func eraseText(v any) string {
	s, _ := v.(string)
	return s
}

// asciiEscaped writes every character past ASCII as \uXXXX, the way other
// writers of JSON do (an archive made by the Python implementation).
func asciiEscaped(quoted string) string {
	var b strings.Builder
	for _, r := range quoted {
		if r < utf8.RuneSelf {
			b.WriteRune(r)
			continue
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, `\u%04x`, unit)
		}
	}
	return b.String()
}
