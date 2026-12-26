package memory

// Compacting the journal: older history folded into one entry per memory.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// cjOpen opens collection of the store under root/db; its journal is
// root/db/journal.log.
func cjOpen(t *testing.T, root, collection string, mod func(*StoreConfig)) *MemoryStore {
	t.Helper()
	s, err := cjTryOpen(t, root, collection, mod)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func cjTryOpen(t *testing.T, root, collection string, mod func(*StoreConfig)) (*MemoryStore, error) {
	t.Helper()
	path := filepath.Join(root, "db", "chroma")
	backend, err := vector.NewChromem(path, collection, 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := DefaultStoreConfig(path, collection)
	if mod != nil {
		mod(&cfg)
	}
	return OpenMemoryStore(backend, &stubEmbedder{dim: 16}, cfg)
}

// cjPause is a moment no entry is written in, and the time in the middle of it.
func cjPause() float64 {
	time.Sleep(3 * time.Millisecond)
	now := nowFloat()
	time.Sleep(3 * time.Millisecond)
	return now
}

func cjPicture(t *testing.T, s *MemoryStore, moment float64) []string {
	t.Helper()
	mems, err := s.StateAt(context.Background(), moment)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, m := range mems {
		tags := append([]string{}, m.Tags...)
		sort.Strings(tags)
		links := []string{}
		for _, l := range m.Links {
			links = append(links, l.To+":"+l.Rel)
		}
		sort.Strings(links)
		out = append(out, fmt.Sprintf("%s|%s|%s|%v|%v", m.ID, m.Text, m.SupersededBy, tags, links))
	}
	sort.Strings(out)
	return out
}

func cjEdit(t *testing.T, s *MemoryStore, id, text string) {
	t.Helper()
	if _, err := s.Edit(context.Background(), id, EditOpts{Text: &text}); err != nil {
		t.Fatal(err)
	}
}

func cjOK(t *testing.T) func(bool, error) {
	return func(ok bool, err error) {
		t.Helper()
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
}

// cjBusy writes a history with every kind of entry in it; it returns the
// moments worth asking about, the first of them the line to compact at.
func cjBusy(t *testing.T, s *MemoryStore) (moments []float64, a, undone string) {
	t.Helper()
	ctx := context.Background()
	first, _, _, err := s.Remember(ctx, "the first version of the plan", RememberOpts{Tags: []string{"plan"}})
	if err != nil {
		t.Fatal(err)
	}
	b := feedRemember(t, s, "something soon forgotten")
	c := feedRemember(t, s, "a note that gets linked")
	cjEdit(t, s, first.ID, "the second version of the plan")
	cjOK(t)(s.Forget(ctx, b.ID))
	if err := s.Link(ctx, first.ID, c.ID, "related"); err != nil {
		t.Fatal(err)
	}
	old := feedRemember(t, s, "an old decision")
	newer := feedRemember(t, s, "a newer decision")
	if err := s.Supersede(ctx, old.ID, newer.ID); err != nil {
		t.Fatal(err)
	}
	gone := feedRemember(t, s, "written and then undone")
	cjOK(t)(s.Undo(ctx, s.Journal().Tail(1, ReadOpts{})[0]))
	cut := cjPause()
	cjEdit(t, s, first.ID, "the third version of the plan")
	if _, err := s.Unlink(ctx, first.ID, c.ID, ""); err != nil {
		t.Fatal(err)
	}
	later := feedRemember(t, s, "written after the line")
	middle := cjPause()
	cjOK(t)(s.Forget(ctx, later.ID))
	cjOK(t)(s.Restore(ctx, old.ID))
	return []float64{cut, middle, nowFloat() + 1}, first.ID, gone.ID
}

func cjCompact(t *testing.T, s *MemoryStore, before float64) CompactSummary {
	t.Helper()
	summary, err := s.CompactJournal(context.Background(), CompactOpts{Before: before})
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

func cjPictures(t *testing.T, s *MemoryStore, moments []float64) [][]string {
	out := [][]string{}
	for _, m := range moments {
		out = append(out, cjPicture(t, s, m))
	}
	return out
}

func cjArchives(t *testing.T, j *Journal) []string {
	t.Helper()
	found, _ := filepath.Glob(filepath.Join(filepath.Dir(j.Path), "journal-*.log.gz"))
	return found
}

func cjGunzip(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

func cjOps(entries []JournalEntry) []string {
	ops := []string{}
	for _, e := range entries {
		ops = append(ops, e.Op)
	}
	return ops
}

// Acceptance: after a compaction the journal verifies and StateAt still
// answers for the history that was kept.

func TestCompactVerifyPassesAndKeptHistoryAnswersTheSame(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, _ := cjBusy(t, s)
	before := cjPictures(t, s, moments)
	head := s.Journal().Head()

	summary := cjCompact(t, s, moments[0])

	if !(summary.Folded > summary.Snapshots && summary.Snapshots > 0) {
		t.Fatalf("%+v", summary)
	}
	report := s.Journal().Verify()
	if !report.OK || len(report.Gaps) != 0 || report.Head != head+1 {
		t.Fatalf("%+v (head was %d)", report, head)
	}
	if after := cjPictures(t, s, moments); !reflect.DeepEqual(after, before) {
		t.Fatalf("state changed:\n%v\n%v", before, after)
	}
}

func TestCompactLeavesOneEntryPerMemory(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, undone := cjBusy(t, s)
	alive := map[string]bool{}
	for _, m := range fkMust[[]Memory](t)(s.StateAt(context.Background(), moments[0])) {
		alive[m.ID] = true
	}
	cjCompact(t, s, moments[0])
	entries := readAll(t, s.Journal())
	snapshots := 0
	for _, e := range entries {
		if e.Op != "snapshot" {
			continue
		}
		snapshots++
		if !alive[e.ID] || e.Actor != "compact" || e.Before != nil {
			t.Errorf("snapshot %+v", e)
		}
	}
	if snapshots != len(alive) || alive[undone] {
		t.Fatalf("%d snapshots for %d memories", snapshots, len(alive))
	}
	if entries[snapshots].TS < moments[0] || entries[len(entries)-1].Op != "compact" {
		t.Fatalf("%v", cjOps(entries))
	}
}

func TestBeforeTheLineTheJournalNoLongerKnows(t *testing.T) {
	ctx := context.Background()
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, a, _ := cjBusy(t, s)
	firstWrite := readAll(t, s.Journal())[0].TS
	cjCompact(t, s, moments[0])
	if then := fkMust[[]Memory](t)(s.StateAt(ctx, firstWrite)); len(then) != 0 {
		t.Fatalf("%d memories at the first write", len(then))
	}
	ops := cjOps(fkMust[[]JournalEntry](t)(s.History(ctx, a, true)))
	if ops[0] != "snapshot" || !strings.Contains(strings.Join(ops, " "), "edit") {
		t.Fatal(ops)
	}
	// What a memory was before an edit that was kept is still a version.
	if versions := fkMust[[]Version](t)(s.Versions(a)); len(versions) != 1 ||
		versions[0].Text != "the second version of the plan" {
		t.Fatalf("%+v", versions)
	}
	if m := fkMust[*Memory](t)(s.GetAt(ctx, a, moments[0])); m == nil || m.Text != "the second version of the plan" {
		t.Fatalf("%+v", m)
	}
}

func TestCompactLeavesNoHoleInTheNumbers(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, _ := cjBusy(t, s)
	cjCompact(t, s, moments[0])
	seqs := seqsOf(readAll(t, s.Journal()))
	wantSeqs(t, "after compaction", seqs, seqRange(seqs[0], seqs[0]+int64(len(seqs))-1))
	if oldest := s.Journal().Oldest(); oldest != seqs[0] || oldest <= 1 {
		t.Fatalf("oldest = %d, first = %d", oldest, seqs[0])
	}
}

// Readers

func TestAReaderInsideTheFoldedPartStartsOver(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, _ := cjBusy(t, s)
	cjCompact(t, s, moments[0])
	if !feedChanges(t, s, 0, 500, "").Reset {
		t.Fatal("a reader from the start is not told to start over")
	}
	page := feedChanges(t, s, s.Journal().Oldest(), 500, "")
	if !page.Reset || page.Changes[0].Kind != ChangeReset {
		t.Fatalf("%+v", page)
	}
}

func TestAReaderPastTheFoldedPartCarriesOn(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, _ := cjBusy(t, s)
	cursor := feedChanges(t, s, 0, 5000, "").Next
	feedRemember(t, s, "written before compacting")
	cjCompact(t, s, moments[0])
	page := feedChanges(t, s, cursor, 500, "")
	if page.Reset || len(page.Changes) != 1 || page.Changes[0].Kind != ChangeUpsert {
		t.Fatalf("%+v", page)
	}
}

func TestAFoldedEntryCannotBeUndone(t *testing.T) {
	ctx := context.Background()
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, _ := cjBusy(t, s)
	cjCompact(t, s, moments[0])
	snapshot := readAll(t, s.Journal())[0]
	count := fkMust[int](t)(s.Count(ctx))
	if ok, err := s.Undo(ctx, snapshot); ok || err != nil {
		t.Fatal(ok, err)
	}
	if now := fkMust[int](t)(s.Count(ctx)); now != count {
		t.Fatalf("count %d → %d", count, now)
	}
}

func TestWhatWasKeptCanStillBeUndone(t *testing.T) {
	ctx := context.Background()
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, a, _ := cjBusy(t, s)
	cjEdit(t, s, a, "one more version")
	cjCompact(t, s, moments[0])
	var lastEdit JournalEntry
	for _, e := range readAll(t, s.Journal()) {
		if e.Op == "edit" && e.ID == a {
			lastEdit = e
		}
	}
	cjOK(t)(s.Undo(ctx, lastEdit))
	if m := fkMust[Memory](t)(s.GetByID(ctx, a)); m.Text != "the third version of the plan" {
		t.Fatal(m.Text)
	}
}

// Files

func TestSeveralArchivesBecomeOne(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	for i := 0; i < 3; i++ {
		feedRemember(t, s, fmt.Sprintf("memory of archive %d", i))
		if err := s.Journal().rotate(); err != nil {
			t.Fatal(err)
		}
	}
	cut := cjPause()
	feedRemember(t, s, "kept as written")
	summary := cjCompact(t, s, cut)
	if summary.FilesRemoved != 2 || summary.Snapshots != 3 {
		t.Fatalf("%+v", summary)
	}
	if left := cjArchives(t, s.Journal()); len(left) != 1 {
		t.Fatal(left)
	}
	if !s.Journal().Verify().OK || len(cjPicture(t, s, nowFloat())) != 4 {
		t.Fatalf("%+v", s.Journal().Verify())
	}
}

// The line falls between two archives: the later one is left as it is, and
// none of its lines is written a second time.
func TestALineBetweenTwoArchivesCopiesNothing(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	feedRemember(t, s, "old")
	if err := s.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	cut := cjPause()
	feedRemember(t, s, "new, and rotated as well")
	if err := s.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	feedRemember(t, s, "newest")
	later := cjArchives(t, s.Journal())[1]
	was := cjGunzip(t, later)
	if summary := cjCompact(t, s, cut); summary.Folded != 1 || summary.Snapshots != 1 {
		t.Fatalf("%+v", summary)
	}
	if report := s.Journal().Verify(); !report.OK {
		t.Fatalf("%+v", report)
	}
	if !bytes.Equal(cjGunzip(t, later), was) {
		t.Fatal("the later archive changed")
	}
	wantSeqs(t, "after compaction", seqsOf(readAll(t, s.Journal())), seqRange(1, 4))
}

func TestLinesAfterTheLineAreKeptByteForByte(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, _ := cjBusy(t, s)
	raw, err := os.ReadFile(s.Journal().Path)
	if err != nil {
		t.Fatal(err)
	}
	var kept [][]byte
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var rec struct{ TS float64 }
		if len(line) > 0 && json.Unmarshal(line, &rec) == nil && rec.TS >= moments[0] {
			kept = append(kept, line)
		}
	}
	cjCompact(t, s, moments[0])
	now := bytes.Split(bytes.TrimSpace(cjGunzip(t, cjArchives(t, s.Journal())[0])), []byte("\n"))
	if len(kept) == 0 || !reflect.DeepEqual(now[len(now)-len(kept):], kept) {
		t.Fatalf("%d lines kept, %d in the archive", len(kept), len(now))
	}
}

func cjListing(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestNothingOlderThanTheLineChangesNothing(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	feedRemember(t, s, "recent")
	dir := filepath.Dir(s.Journal().Path)
	files := cjListing(t, dir)
	size := fkMust[os.FileInfo](t)(os.Stat(s.Journal().Path)).Size()
	summary, err := s.CompactJournal(context.Background(), CompactOpts{})
	if err != nil || summary.Folded != 0 || summary.Snapshots != 0 {
		t.Fatal(summary, err)
	}
	if now := cjListing(t, dir); !reflect.DeepEqual(now, files) {
		t.Fatal(now)
	}
	if now := fkMust[os.FileInfo](t)(os.Stat(s.Journal().Path)).Size(); now != size {
		t.Fatal(now)
	}
}

func TestASecondCompactionDoesNothing(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, _ := cjBusy(t, s)
	cjCompact(t, s, moments[0])
	head := s.Journal().Head()
	archive := cjArchives(t, s.Journal())[0]
	content := fkMust[[]byte](t)(os.ReadFile(archive))
	if again := cjCompact(t, s, moments[0]); again.Folded != 0 || s.Journal().Head() != head {
		t.Fatalf("%+v", again)
	}
	if !bytes.Equal(fkMust[[]byte](t)(os.ReadFile(archive)), content) {
		t.Fatal("the archive was written again")
	}
}

func TestALaterLineFoldsTheEarlierSnapshotsIn(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	moments, _, _ := cjBusy(t, s)
	cjCompact(t, s, moments[0])
	final := cjPicture(t, s, moments[2])
	summary := cjCompact(t, s, moments[2])
	if summary.Folded == 0 || !s.Journal().Verify().OK {
		t.Fatalf("%+v %+v", summary, s.Journal().Verify())
	}
	if now := cjPicture(t, s, nowFloat()+1); !reflect.DeepEqual(now, final) {
		t.Fatalf("%v\n%v", final, now)
	}
	for _, op := range cjOps(readAll(t, s.Journal())) {
		if op != "snapshot" && op != "compact" {
			t.Fatalf("a %s entry is left", op)
		}
	}
}

func TestTheCompactedArchiveKeepsItsAge(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	feedRemember(t, s, "old enough")
	if err := s.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	archive := cjArchives(t, s.Journal())[0]
	longAgo := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(archive, longAgo, longAgo); err != nil {
		t.Fatal(err)
	}
	cjCompact(t, s, nowFloat())
	// Retention goes by age.
	if st := fkMust[os.FileInfo](t)(os.Stat(archive)); st.ModTime().Sub(longAgo).Abs() > 2*time.Second {
		t.Fatal(st.ModTime())
	}
}

func TestAnInterruptedCompactionIsFinishedByTheNextReader(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	for i := 0; i < 2; i++ {
		feedRemember(t, s, fmt.Sprintf("memory of archive %d", i))
		if err := s.Journal().rotate(); err != nil {
			t.Fatal(err)
		}
	}
	j := s.Journal()
	archives := j.archives()
	first, second := archives[0], archives[1]
	state := map[string]map[string]any{}
	var order []string
	for _, e := range readAll(t, j) {
		replay(state, e)
		order = append(order, e.ID)
	}
	var lines [][]byte
	for n, id := range order {
		line, err := encodeJournalEntry(JournalEntry{Seq: int64(n + 1), TS: nowFloat(), Op: "snapshot",
			Actor: "compact", ID: id, After: state[id], Meta: map[string]any{}, Scope: j.Scope})
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	tmp := fkMust[string](t)(stageJournalFile(second, lines))
	plan, _ := json.Marshal(map[string]any{"v": 1, "target": filepath.Base(second),
		"tmp": filepath.Base(tmp), "remove": []string{filepath.Base(first)}})
	if err := os.WriteFile(j.compactPath(), plan, 0o600); err != nil {
		t.Fatal(err)
	}

	fresh := NewJournal(j.Path, 64, 90)
	fresh.Scope = j.Scope
	if ops := cjOps(readAll(t, fresh)); !reflect.DeepEqual(ops, []string{"snapshot", "snapshot"}) {
		t.Fatal(ops)
	}
	for _, gone := range []string{first, tmp, j.compactPath()} {
		if _, err := os.Stat(gone); err == nil {
			t.Errorf("%s is still there", gone)
		}
	}
	if report := fresh.Verify(); !report.OK {
		t.Fatalf("%+v", report)
	}
}

func TestACompactionPlanCannotReachOutsideTheFolder(t *testing.T) {
	root := t.TempDir()
	s := cjOpen(t, root, "test", nil)
	outside := filepath.Join(root, "precious.txt")
	if err := os.WriteFile(outside, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	beside := filepath.Join(root, "db", "embedder.json")
	if err := os.WriteFile(beside, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	feedRemember(t, s, "x")
	plan, _ := json.Marshal(map[string]any{"v": 1, "target": "../precious.txt", "tmp": "../precious.txt",
		"remove": []string{"../precious.txt", "chroma", "embedder.json"}})
	if err := os.WriteFile(s.Journal().compactPath(), plan, 0o600); err != nil {
		t.Fatal(err)
	}
	readAll(t, s.Journal())
	if got, _ := os.ReadFile(outside); string(got) != "keep me" {
		t.Fatalf("%q", got)
	}
	for _, kept := range []string{beside, filepath.Join(root, "db", "chroma")} {
		if _, err := os.Stat(kept); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(s.Journal().compactPath()); err == nil {
		t.Fatal("the plan is still there")
	}
}

func TestDamagedLinesInTheFoldedPartAreDropped(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	feedRemember(t, s, "before the damage")
	f, err := os.OpenFile(s.Journal().Path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"seq":2,"ts":1.0,"op":"remem` + "\n")
	_ = f.Close()
	feedRemember(t, s, "after the damage")
	if s.Journal().Verify().OK {
		t.Fatal("the damage went unnoticed")
	}
	summary := cjCompact(t, s, nowFloat()+1)
	if summary.Unreadable != 1 || summary.Snapshots != 2 {
		t.Fatalf("%+v", summary)
	}
	if report := s.Journal().Verify(); !report.OK {
		t.Fatalf("%+v", report)
	}
}

func TestARotatedFileNeverCompressedIsLeft(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	feedRemember(t, s, "in a file whose compression was interrupted")
	if err := s.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	archive := cjArchives(t, s.Journal())[0]
	plain := strings.TrimSuffix(archive, ".gz")
	if err := os.WriteFile(plain, cjGunzip(t, archive), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	if summary := cjCompact(t, s, nowFloat()+1); summary.Folded != 0 {
		t.Fatalf("%+v", summary)
	}
	if _, err := os.Stat(plain); err != nil {
		t.Fatal(err)
	}
}

// Collections and formats

func TestEveryCollectionOfTheJournalIsFoldedOnItsOwn(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := cjOpen(t, root, "test", nil)
	other := cjOpen(t, root, "other", nil)
	cjEdit(t, s, feedRemember(t, s, "mine, first").ID, "mine, second")
	cjEdit(t, other, feedRemember(t, other, "theirs, first").ID, "theirs, second")
	cjCompact(t, s, cjPause())
	for store, want := range map[*MemoryStore]string{s: "mine, second", other: "theirs, second"} {
		now := fkMust[[]Memory](t)(store.StateAt(ctx, nowFloat()))
		if len(now) != 1 || now[0].Text != want {
			t.Fatalf("%s: %+v", want, now)
		}
	}
	if ops := cjOps(readAll(t, other.Journal())); !reflect.DeepEqual(ops, []string{"snapshot"}) {
		t.Fatal(ops)
	}
	if report := other.Journal().Verify(); !report.OK {
		t.Fatalf("%+v", report)
	}
}

// A nuke made within a scope removed that scope's rows only, and a folded
// journal says the same.
func TestCompactFoldsANukeWithinAScope(t *testing.T) {
	j := NewJournal(filepath.Join(t.TempDir(), "journal.log"), 64, 90)
	row := func(id, owner string) JournalEntry {
		return JournalEntry{TS: 10, Op: "remember", Actor: "t", ID: id, Meta: map[string]any{},
			After: map[string]any{"id": id, "text": owner + "'s", "owner_id": owner}}
	}
	j.AppendMany([]JournalEntry{row("a", "alice"), row("b", "bob"),
		{TS: 11, Op: "nuke", Actor: "t", ID: "*", Meta: map[string]any{
			"count": 1, "memory_scope": map[string]any{"owner_id": "alice"}}}})
	summary, err := j.Compact(100, replay)
	if err != nil || summary.Folded != 3 || summary.Snapshots != 1 {
		t.Fatal(summary, err)
	}
	if left := readAll(t, j); len(left) != 1 || left[0].ID != "b" || left[0].Seq != 3 {
		t.Fatalf("%+v", left)
	}
}

func TestCompactAJournalFromBeforeNumbering(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db", "journal.log")
	copyLegacy(t, path)
	j := NewJournal(path, 64, 90)
	states := map[string]map[string]map[string]any{}
	for _, e := range readAll(t, j) {
		if states[e.Scope] == nil {
			states[e.Scope] = map[string]map[string]any{}
		}
		replay(states[e.Scope], e)
	}
	for scope, rows := range states {
		if len(rows) == 0 {
			delete(states, scope)
		}
	}
	summary, err := j.Compact(nowFloat(), replay)
	if err != nil || summary.Folded == 0 || !j.Verify().OK {
		t.Fatal(summary, err, j.Verify())
	}
	after := map[string]map[string]map[string]any{}
	for _, e := range readAll(t, j) {
		if e.Op != "snapshot" {
			t.Fatalf("a %s entry is left", e.Op)
		}
		if after[e.Scope] == nil {
			after[e.Scope] = map[string]map[string]any{}
		}
		replay(after[e.Scope], e)
	}
	if !reflect.DeepEqual(after, states) {
		t.Fatal("the folded journal says something else")
	}
}

// Refusals

func TestCompactKeepDaysMustMakeSense(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", nil)
	bad := -1.0
	if _, err := s.CompactJournal(context.Background(), CompactOpts{KeepDays: &bad}); !IsValidationError(err) ||
		!strings.Contains(err.Error(), "keep_days") {
		t.Fatal(err)
	}
}

func TestCompactIsRefusedWithinAScope(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", func(c *StoreConfig) { c.Scope = Scope{OwnerID: "alice"} })
	if _, err := s.CompactJournal(context.Background(), CompactOpts{}); !errors.Is(err, ErrScope) {
		t.Fatal(err)
	}
}

func TestCompactIsRefusedOnAReadOnlyStore(t *testing.T) {
	root := t.TempDir()
	feedRemember(t, cjOpen(t, root, "test", nil), "x")
	ro := cjOpen(t, root, "test", func(c *StoreConfig) { c.ReadOnly = true })
	zero := 0.0
	if _, err := ro.CompactJournal(context.Background(), CompactOpts{KeepDays: &zero}); !errors.Is(err, ErrReadOnly) {
		t.Fatal(err)
	}
}

func TestCompactAStoreWithoutAJournal(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", func(c *StoreConfig) { c.JournalEnabled = false })
	feedRemember(t, s, "unjournaled")
	zero := 0.0
	if summary, err := s.CompactJournal(context.Background(), CompactOpts{KeepDays: &zero}); err != nil || summary.Folded != 0 {
		t.Fatal(summary, err)
	}
}
