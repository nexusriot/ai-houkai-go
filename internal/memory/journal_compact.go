package memory

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// CompactSummary is what Journal.Compact did.
type CompactSummary struct {
	Folded       int     `json:"folded"`        // entries read and replaced
	Snapshots    int     `json:"snapshots"`     // entries written in their place
	Unreadable   int     `json:"unreadable"`    // damaged lines among them, dropped
	FilesRemoved int     `json:"files_removed"` //
	BytesBefore  int64   `json:"bytes_before"`  //
	BytesAfter   int64   `json:"bytes_after"`   //
	Before       float64 `json:"before"`        // what was asked for
	KeptFrom     float64 `json:"kept_from"`     // history is whole from here on; 0 when nothing was folded
}

// compactPath holds the plan of a compaction between the moment its new file
// is complete and the moment the old ones are gone.
func (j *Journal) compactPath() string { return j.sibling(".compact") }

// finishCompaction carries out what a compaction that was interrupted had
// decided. Every step may already have been taken, by it or by another reader.
func (j *Journal) finishCompaction() {
	plan, err := sidecar.ReadJSON(j.compactPath())
	if err != nil {
		return // cannot be read now; whoever can read it finishes
	}
	if plan != nil {
		dir := filepath.Dir(j.Path)
		// A plan names files of this journal, in its own folder, and nothing else.
		own := func(v any) (string, bool) {
			name, _ := v.(string)
			return name, name != "" && !strings.ContainsAny(name, `/\`) &&
				strings.HasPrefix(name, j.stem()+"-")
		}
		target, okTarget := own(plan["target"])
		tmp, okTmp := own(plan["tmp"])
		if okTarget && okTmp {
			_ = os.Rename(filepath.Join(dir, tmp), filepath.Join(dir, target)) // fails when done already
		}
		names, _ := plan["remove"].([]any)
		for _, v := range names {
			if name, ok := own(v); ok {
				_ = os.Remove(filepath.Join(dir, name))
			}
		}
		syncDir(dir)
	}
	_ = os.Remove(j.compactPath())
	j.forgetCaches()
}

// foldedRows is the state of one collection during a compaction, with the
// order its memories first appeared in: the snapshots are written in it.
type foldedRows struct {
	rows  map[string]map[string]any
	order map[string]int
	next  int
}

func (f *foldedRows) note(e JournalEntry) {
	if _, alive := f.rows[e.ID]; alive {
		if _, known := f.order[e.ID]; !known {
			f.order[e.ID] = f.next
			f.next++
		}
	}
	if len(f.order) > len(f.rows) { // a forget, an undo or a nuke removed some
		for id := range f.order {
			if _, alive := f.rows[id]; !alive {
				delete(f.order, id)
			}
		}
	}
}

func (f *foldedRows) ids() []string {
	ids := make([]string, 0, len(f.rows))
	for id := range f.rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool { return f.order[ids[a]] < f.order[ids[b]] })
	return ids
}

// Compact replaces everything written before the moment before with one
// "snapshot" entry per memory that existed then, as fold leaves it.
//
// What came later is kept line for line. The snapshots take the last numbers
// of what they replace, so the numbering has no hole; a reader that was in
// the middle of the folded part is told to start over (their kind is
// "reset"). Only whole compressed archives are folded: a rotated file that
// was never compressed, and anything after it, is left for next time.
func (j *Journal) Compact(before float64, fold func(state map[string]map[string]any, e JournalEntry)) (CompactSummary, error) {
	summary := CompactSummary{Before: before}
	// Entries are in the order written: an active file that starts at or
	// after the line has nothing to fold and stays as it is.
	startsBefore := false
	var failed error
	j.lines(j.Path, 0, func(line []byte) bool {
		e, ok := j.decode(line)
		if !ok {
			failed = j.unopened(line)
			return failed == nil
		}
		startsBefore = e.TS < before
		return false
	})
	if failed != nil {
		return summary, failed
	}
	if startsBefore {
		if err := j.rotate(); err != nil {
			return summary, err
		}
	}
	if len(j.archives()) == 0 {
		return summary, nil // nothing rotated, nothing to fold, no lock to leave behind
	}

	release, err := journalLock(j.LockPath())
	if err != nil {
		return summary, err
	}
	defer release()
	packed, err := journalLock(j.packLockPath())
	if err != nil {
		return summary, err
	}
	defer packed()
	defer j.forgetCaches()

	archives := j.archives()
	usable := len(archives)
	for i, path := range archives {
		if !strings.HasSuffix(path, ".gz") {
			usable = i
			break
		}
	}
	states := map[string]*foldedRows{}
	var scopes []string
	var kept [][]byte
	var lastTS float64
	lastFile, fresh := -1, 0
files:
	for i, path := range archives[:usable] {
		var lines [][]byte
		j.lines(path, 0, func(line []byte) bool {
			lines = append(lines, line)
			return true
		})
		for at, line := range lines {
			e, ok := j.decode(line)
			if ok && e.TS >= before {
				// A file the line falls on the start of stays as it is.
				if at > 0 {
					kept = lines[at:]
				}
				break files
			}
			if !ok {
				if err := j.unopened(line); err != nil {
					return CompactSummary{Before: before}, err
				}
			}
			lastFile = i
			summary.Folded++
			if !ok {
				summary.Unreadable++
				continue
			}
			lastTS = max(lastTS, e.TS)
			if e.Op != "snapshot" && e.Op != "compact" {
				fresh++
			}
			state := states[e.Scope]
			if state == nil {
				state = &foldedRows{rows: map[string]map[string]any{}, order: map[string]int{}}
				states[e.Scope] = state
				scopes = append(scopes, e.Scope)
			}
			fold(state.rows, e)
			state.note(e)
		}
	}
	if fresh == 0 && summary.Unreadable == 0 {
		// Nothing but what an earlier compaction left.
		return CompactSummary{Before: before}, nil
	}
	folded := archives[:lastFile+1]

	type row struct {
		scope, id string
		after     map[string]any
	}
	var rows []row
	for _, scope := range scopes {
		for _, id := range states[scope].ids() {
			rows = append(rows, row{scope, id, states[scope].rows[id]})
		}
	}
	// The numbers just below whatever comes next, as far as they go.
	var following int64
	for _, line := range kept {
		if following = lineSeq(line); following > 0 {
			break
		}
	}
	if following == 0 {
		for _, path := range append(append([]string{}, archives[lastFile+1:]...), j.Path) {
			if following = j.firstSeq(path); following > 0 {
				break
			}
		}
	}
	ceiling := j.lastSeq()
	if following > 0 {
		ceiling = following - 1
	}
	first := max(ceiling-int64(len(rows))+1, 1)
	unnumbered := len(rows)
	if ceiling > 0 {
		unnumbered = max(len(rows)-int(ceiling-first+1), 0)
	}
	out := make([][]byte, 0, len(rows)+len(kept))
	for n, r := range rows {
		var seq int64
		if n >= unnumbered {
			seq = first + int64(n-unnumbered)
		}
		line, err := j.encode(JournalEntry{
			Seq: seq, TS: lastTS, Op: "snapshot", Actor: "compact", ID: r.id,
			After: r.after, Meta: map[string]any{}, Scope: r.scope,
		})
		if err != nil {
			return CompactSummary{Before: before}, err
		}
		out = append(out, line)
	}
	summary.Snapshots = len(rows)
	summary.KeptFrom = lastTS
	summary.FilesRemoved = len(folded) - 1
	for _, path := range folded {
		if st, err := os.Stat(path); err == nil {
			summary.BytesBefore += st.Size()
		}
	}
	target := folded[len(folded)-1]
	tmp, err := stageJournalFile(target, append(out, kept...))
	if err != nil {
		return CompactSummary{Before: before}, err
	}
	// The plan is on disk before anything is replaced or removed, so an
	// interruption is finished by whoever reads the journal next.
	remove := make([]string, 0, len(folded)-1)
	for _, path := range folded[:len(folded)-1] {
		remove = append(remove, filepath.Base(path))
	}
	if err := sidecar.WriteJSON(j.compactPath(), map[string]any{
		"v": 1, "target": filepath.Base(target), "tmp": filepath.Base(tmp), "remove": remove,
	}); err != nil {
		_ = os.Remove(tmp)
		return CompactSummary{Before: before}, err
	}
	j.finishCompaction()
	if st, err := os.Stat(target); err == nil {
		summary.BytesAfter = st.Size()
	}
	return summary, nil
}
