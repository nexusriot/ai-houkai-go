package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const legacyJournal = "testdata/journal_0_40_1.jsonl"

func feedEntry(i int) JournalEntry {
	return JournalEntry{TS: 1000 + float64(i), Op: "remember", Actor: "t", ID: fmt.Sprintf("id-%d", i),
		After: map[string]any{"text": fmt.Sprintf("text %d", i)}, Meta: map[string]any{}}
}

func feedFill(j *Journal, count, start int) {
	for i := start; i < start+count; i++ {
		j.Append(feedEntry(i))
	}
}

func seqsOf(entries []JournalEntry) []int64 {
	out := []int64{}
	for _, e := range entries {
		out = append(out, e.Seq)
	}
	return out
}

func seqRange(first, last int64) []int64 {
	out := []int64{}
	for n := first; n <= last; n++ {
		out = append(out, n)
	}
	return out
}

func wantSeqs(t *testing.T, what string, got, want []int64) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: seqs = %v, want %v", what, got, want)
	}
}

func readAll(t *testing.T, j *Journal) []JournalEntry {
	t.Helper()
	entries, err := j.Read(ReadOpts{IncludeArchives: true})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// Numbering

func TestNumbersAreContiguousAcrossStoresSharingAJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.log")
	var journals []*Journal
	for _, scope := range []string{"a", "b", ""} {
		j := NewJournal(path, 64, 90)
		j.Scope = scope
		journals = append(journals, j)
	}
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 1000; i++ {
		journals[rng.Intn(3)].Append(feedEntry(i))
	}
	fresh := NewJournal(path, 64, 90)
	wantSeqs(t, "read", seqsOf(readAll(t, fresh)), seqRange(1, 1000))
	if report := fresh.Verify(); !report.OK {
		t.Fatalf("verify: %+v", report)
	}
	if head := journals[0].Head(); head != 1000 {
		t.Fatalf("head = %d", head)
	}
}

// TestJournalWriterProcess is not a test: it is the body of the processes
// TestTwoProcessesNeverShareANumber starts.
func TestJournalWriterProcess(t *testing.T) {
	path, who := os.Getenv("HOUKAI_JOURNAL_WRITER"), os.Getenv("HOUKAI_JOURNAL_WHO")
	if path == "" {
		t.Skip("helper process only")
	}
	j := NewJournal(path, 64, 90)
	for i := 0; i < 500; i++ {
		j.Append(JournalEntry{TS: float64(i), Op: "remember", Actor: who, ID: who + "-" + strconv.Itoa(i)})
	}
}

func TestTwoProcessesNeverShareANumber(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.log")
	var writers []*exec.Cmd
	for _, who := range []string{"a", "b"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestJournalWriterProcess$")
		cmd.Env = append(os.Environ(), "HOUKAI_JOURNAL_WRITER="+path, "HOUKAI_JOURNAL_WHO="+who)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		writers = append(writers, cmd)
	}
	for _, w := range writers {
		if err := w.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	entries := readAll(t, NewJournal(path, 64, 90))
	wantSeqs(t, "two writers", seqsOf(entries), seqRange(1, 1000))
	actors := map[string]int{}
	for _, e := range entries {
		actors[e.Actor]++
	}
	if actors["a"] != 500 || actors["b"] != 500 {
		t.Fatalf("actors = %v", actors)
	}
}

func TestNumbersContinueAcrossARotation(t *testing.T) {
	for _, keepSidecar := range []bool{true, false} {
		t.Run(fmt.Sprintf("sidecar=%v", keepSidecar), func(t *testing.T) {
			dir := t.TempDir()
			j := NewJournal(filepath.Join(dir, "j.log"), 64, 90)
			feedFill(j, 5, 0)
			if err := j.rotate(); err != nil {
				t.Fatal(err)
			}
			feedFill(j, 2, 5)
			if err := j.rotate(); err != nil { // within the same second as the first
				t.Fatal(err)
			}
			if !keepSidecar {
				if err := os.Remove(filepath.Join(dir, "j.seq")); err != nil {
					t.Fatal(err)
				}
			}
			other := NewJournal(filepath.Join(dir, "j.log"), 64, 90)
			feedFill(other, 5, 7)
			wantSeqs(t, "all", seqsOf(other.ReadFrom(0, 0, true)), seqRange(1, 12))
			wantSeqs(t, "after 3", seqsOf(other.ReadFrom(3, 0, true)), seqRange(4, 12))
			wantSeqs(t, "after 6", seqsOf(other.ReadFrom(6, 0, true)), seqRange(7, 12))
			wantSeqs(t, "after 9", seqsOf(other.ReadFrom(9, 0, true)), seqRange(10, 12))
			wantSeqs(t, "active only", seqsOf(other.ReadFrom(0, 0, false)), seqRange(8, 12))
			if other.Oldest() != 1 || other.Head() != 12 {
				t.Fatalf("oldest, head = %d, %d", other.Oldest(), other.Head())
			}
			if report := other.Verify(); !report.OK || len(report.Files) != 3 {
				t.Fatalf("verify: %+v", report)
			}
		})
	}
}

func copyLegacy(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(legacyJournal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestALegacyJournalReadsAndNewEntriesStartAtOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.log")
	copyLegacy(t, path)
	j := NewJournal(path, 64, 90)
	if j.Head() != 0 || j.Oldest() != 0 {
		t.Fatalf("head, oldest = %d, %d", j.Head(), j.Oldest())
	}
	wantSeqs(t, "legacy", seqsOf(readAll(t, j)), []int64{0, 0, 0, 0, 0})
	feedFill(j, 3, 10)
	fresh := NewJournal(path, 64, 90)
	wantSeqs(t, "mixed", seqsOf(readAll(t, fresh)), []int64{0, 0, 0, 0, 0, 1, 2, 3})
	wantSeqs(t, "numbered", seqsOf(fresh.ReadFrom(0, 0, true)), []int64{1, 2, 3})
	if report := j.Verify(); !report.OK || report.Files[0].Unnumbered != 5 {
		t.Fatalf("verify: %+v", report)
	}
}

func TestAnOldWriterInBetweenDoesNotRestartTheNumbers(t *testing.T) {
	j := NewJournal(filepath.Join(t.TempDir(), "j.log"), 64, 90)
	feedFill(j, 3, 0)
	raw, _ := os.ReadFile(legacyJournal)
	f, err := os.OpenFile(j.Path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(raw)
	f.Close()
	feedFill(j, 1, 3)
	wantSeqs(t, "numbered", seqsOf(j.ReadFrom(0, 0, true)), []int64{1, 2, 3, 4})
}

// What the port wrote before entries were numbered, byte for byte, and the
// line format upstream checks: the number first, the checksum last.
func TestLineFormat(t *testing.T) {
	e := JournalEntry{TS: 1.5, Op: "remember", Actor: "lib", ID: "x", After: map[string]any{"text": "t"},
		Meta: map[string]any{}, Scope: "s"}
	line, err := encodeJournalEntry(e)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"ts":1.5,"op":"remember","actor":"lib","id":"x","after":{"text":"t"},"meta":{},"scope":"s"}`; string(line) != want {
		t.Fatalf("unnumbered line = %s", line)
	}
	e.Seq = 7
	line, _ = encodeJournalEntry(e)
	// zlib.crc32 of the line without its checksum, as upstream computes it.
	want := `{"seq":7,"ts":1.5,"op":"remember","actor":"lib","id":"x","after":{"text":"t"},"meta":{},"scope":"s","crc":"`
	if !strings.HasPrefix(string(line), want) || !lineCRCOK(line) || lineSeq(line) != 7 {
		t.Fatalf("numbered line = %s", line)
	}
	back, ok := decodeJournalLine(line)
	if !ok || back.Seq != 7 || len(back.CRC) != 8 || back.After["text"] != "t" {
		t.Fatalf("decoded = %+v", back)
	}
	// A line upstream wrote (compact separators, nulls, ASCII escapes).
	upstream := []byte(`{"seq":3,"ts":1000.0,"op":"remember","actor":"t","id":"id-0","before":null,"after":{"text":"caf\u00e9"},"meta":{},"scope":"","crc":"8021b3e4"}`)
	if got, ok := decodeJournalLine(upstream); !ok || !lineCRCOK(upstream) || got.Seq != 3 || got.After["text"] != "café" {
		t.Fatalf("upstream line: %+v %v", got, ok)
	}
}

func TestALockThatFailsDoesNotLoseTheEntry(t *testing.T) {
	j := NewJournal(filepath.Join(t.TempDir(), "j.log"), 64, 90)
	feedFill(j, 1, 0)
	real := journalLock
	journalLock = func(string) (func(), error) { return nil, errors.New("no locks available") }
	feedFill(j, 1, 1)
	journalLock = real
	feedFill(j, 1, 2)
	var got []string
	for _, e := range readAll(t, j) {
		got = append(got, fmt.Sprintf("%s=%d", e.ID, e.Seq))
	}
	if want := []string{"id-0=1", "id-1=0", "id-2=2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
}

func TestATornLastLineIsReportedAndNotWrittenOnto(t *testing.T) {
	j := NewJournal(filepath.Join(t.TempDir(), "j.log"), 64, 90)
	feedFill(j, 3, 0)
	raw, _ := os.ReadFile(j.Path)
	os.WriteFile(j.Path, raw[:len(raw)-20], 0o600)
	feedFill(j, 2, 3)
	report := j.Verify()
	if report.OK || report.Files[0].Unreadable != 1 || len(report.Gaps) != 0 || len(report.Files[0].Duplicates) != 0 {
		t.Fatalf("verify: %+v", report)
	}
	wantSeqs(t, "after a torn line", seqsOf(j.ReadFrom(0, 0, true)), []int64{1, 2, 4, 5})
}

func TestAnAlteredLineAndAMissingOneAreReported(t *testing.T) {
	j := NewJournal(filepath.Join(t.TempDir(), "j.log"), 64, 90)
	feedFill(j, 6, 0)
	raw, _ := os.ReadFile(j.Path)
	lines := strings.SplitAfter(strings.TrimSuffix(string(raw), "\n"), "\n")
	lines[5] += "\n"
	lines[1] = strings.Replace(lines[1], "text 1", "TEXT 1", 1)
	lines = append(lines[:3], lines[4:]...)
	os.WriteFile(j.Path, []byte(strings.Join(lines, "")+lines[len(lines)-1]), 0o600)
	report := j.Verify()
	f := report.Files[0]
	if !reflect.DeepEqual(f.BadCRC, []int64{2}) || !reflect.DeepEqual(f.Duplicates, []int64{6}) ||
		!reflect.DeepEqual(report.Gaps, [][2]int64{{4, 4}}) || report.OK {
		t.Fatalf("verify: %+v", report)
	}
	wantSeqs(t, "damaged", seqsOf(j.ReadFrom(0, 0, true)), []int64{1, 2, 3, 5, 6})
	out, _ := json.Marshal(report)
	for _, key := range []string{`"ok":false`, `"head":6`, `"oldest":1`, `"gaps":[[4,4]]`, `"bad_crc":[2]`,
		`"duplicates":[6]`, `"unnumbered":0`, `"unreadable":0`, `"entries":6`, `"name":"j.log"`} {
		if !strings.Contains(string(out), key) {
			t.Fatalf("report JSON lacks %s: %s", key, out)
		}
	}
}

func TestCatchingUpReadsTheEndOfTheFileOnly(t *testing.T) {
	j := NewJournal(filepath.Join(t.TempDir(), "j.log"), 64, 90)
	feedFill(j, 2000, 0)
	wantSeqs(t, "tail", seqsOf(j.ReadFrom(1995, 0, true)), seqRange(1996, 2000))
	st, _ := os.Stat(j.Path)
	if left := st.Size() - j.offsetAfter(1995); left <= 0 || left > 5*200 {
		t.Fatalf("%d bytes left to read after 1995", left)
	}
}

func TestFindBySeqIsExactAndScoped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.log")
	a, b := NewJournal(path, 64, 90), NewJournal(path, 64, 90)
	a.Scope, b.Scope = "a", "b"
	a.Append(feedEntry(1))
	b.Append(feedEntry(2))
	if e := a.FindBySeq(1); e == nil || e.ID != "id-1" {
		t.Fatalf("a.FindBySeq(1) = %v", e)
	}
	if e := b.FindBySeq(2); e == nil || e.ID != "id-2" {
		t.Fatalf("b.FindBySeq(2) = %v", e)
	}
	if a.FindBySeq(2) != nil || a.FindBySeq(0) != nil || a.FindBySeq(99) != nil {
		t.Fatal("found an entry of another scope, or one that is not there")
	}
}

func TestEntriesAppendedTogetherAreNumberedInOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	a, b := NewJournal(path, 64, 90), NewJournal(path, 64, 90)
	a.Append(feedEntry(0))
	var batch []JournalEntry
	for i := 1; i < 6; i++ {
		batch = append(batch, feedEntry(i))
	}
	b.AppendMany(batch)
	a.AppendMany(nil)
	a.Append(feedEntry(6))
	for i, e := range readAll(t, a) {
		if e.Seq != int64(i+1) || e.ID != feedEntry(i).ID {
			t.Fatalf("entry %d = seq %d id %s", i, e.Seq, e.ID)
		}
	}
	if !a.Verify().OK {
		t.Fatal("verify")
	}
}

func TestABigBatchStillRotates(t *testing.T) {
	dir := t.TempDir()
	j := NewJournal(filepath.Join(dir, "journal.jsonl"), 1, 90)
	var batch []JournalEntry
	for i := 0; i < 400; i++ {
		batch = append(batch, JournalEntry{TS: float64(i), Op: "remember", Actor: "lib", ID: strconv.Itoa(i),
			After: map[string]any{"text": strings.Repeat("x", 4000)}})
	}
	j.AppendMany(batch)
	if packed, _ := filepath.Glob(filepath.Join(dir, "journal*.gz")); len(packed) == 0 {
		t.Fatal("not rotated")
	}
	j.Append(feedEntry(400))
	if j.Head() != 401 {
		t.Fatalf("head = %d", j.Head())
	}
}

func TestTailAndStartAfter(t *testing.T) {
	j := NewJournal(filepath.Join(t.TempDir(), "j.log"), 64, 90)
	feedFill(j, 300, 0)
	wantSeqs(t, "tail", seqsOf(j.Tail(3, ReadOpts{})), []int64{298, 299, 300})
	if got := j.Tail(5, ReadOpts{MemoryID: "id-7"}); len(got) != 1 || got[0].Seq != 8 {
		t.Fatalf("filtered tail = %v", got)
	}
	if err := j.StartAfter(1000); err != nil {
		t.Fatal(err)
	}
	j.Append(feedEntry(300))
	if j.Head() != 1001 || j.Oldest() != 1 {
		t.Fatalf("head, oldest = %d, %d", j.Head(), j.Oldest())
	}
	if err := j.StartAfter(5); err != nil || j.Head() != 1001 {
		t.Fatalf("StartAfter below the head moved it: %v %d", err, j.Head())
	}
}

func TestRewriteReplacesLinesInEveryFile(t *testing.T) {
	dir := t.TempDir()
	j := NewJournal(filepath.Join(dir, "j.log"), 64, 90)
	feedFill(j, 4, 0)
	if err := j.rotate(); err != nil {
		t.Fatal(err)
	}
	feedFill(j, 4, 4)
	archives := j.archives()
	before, _ := os.Stat(archives[0])
	changed, err := j.Rewrite(func(line []byte) []byte {
		e, ok := decodeJournalLine(line)
		if !ok || (e.Seq != 2 && e.Seq != 6) {
			return line
		}
		blank, _ := encodeJournalEntry(JournalEntry{Seq: e.Seq, TS: e.TS, Op: "erased", Scope: e.Scope})
		return blank
	})
	if err != nil || changed != 2 {
		t.Fatalf("Rewrite = %d, %v", changed, err)
	}
	after, _ := os.Stat(archives[0])
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("a rewritten archive must stay as old as it was")
	}
	entries := readAll(t, j)
	wantSeqs(t, "rewritten", seqsOf(entries), seqRange(1, 8))
	if entries[1].Op != "erased" || entries[5].Op != "erased" || entries[1].After != nil {
		t.Fatalf("entries = %+v", entries)
	}
	if report := j.Verify(); !report.OK {
		t.Fatalf("verify: %+v", report)
	}
	if n, _ := j.Rewrite(func(line []byte) []byte { return line }); n != 0 {
		t.Fatalf("an unchanged journal was rewritten: %d", n)
	}
	if n, _ := j.Rewrite(func(line []byte) []byte {
		if lineSeq(line) == 8 {
			return nil
		}
		return line
	}); n != 1 || j.Head() != 7 {
		t.Fatalf("drop: %d, head %d", n, j.Head())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// The feed

func feedChanges(t *testing.T, s *MemoryStore, since int64, limit int, include string) ChangePage {
	t.Helper()
	page, err := s.Changes(since, limit, include)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func feedRemember(t *testing.T, s *MemoryStore, text string) Memory {
	t.Helper()
	m, _, _, err := s.Remember(context.Background(), text, RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPagesAreDisjointAndComplete(t *testing.T) {
	store := newTestStore(t)
	for i := 0; i < 23; i++ {
		feedRemember(t, store, fmt.Sprintf("memory %d", i))
	}
	var seen []int64
	since := int64(0)
	for {
		page := feedChanges(t, store, since, 5, "")
		if page.Reset || page.Head != 23 {
			t.Fatalf("page = %+v", page)
		}
		for _, c := range page.Changes {
			seen = append(seen, c.Seq)
		}
		since = page.Next
		if since == page.Head {
			break
		}
	}
	wantSeqs(t, "pages", seen, seqRange(1, 23))
	if page := feedChanges(t, store, since, 500, ""); len(page.Changes) != 0 || page.Changes == nil {
		t.Fatalf("after the head: %+v", page)
	}
}

func TestOtherCollectionsAreLeftOutButPassedOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	open := func(collection string) *MemoryStore {
		be, err := vector.NewChromem(path, collection, 16)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { be.Close() })
		return NewMemoryStore(be, &stubEmbedder{dim: 16}, DefaultStoreConfig(path, collection))
	}
	a, b := open("feed-a"), open("feed-b")
	feedRemember(t, a, "mine")
	for i := 0; i < 3; i++ {
		feedRemember(t, b, fmt.Sprintf("theirs %d", i))
	}
	page := feedChanges(t, a, 0, 500, "")
	if len(page.Changes) != 1 || page.Changes[0].Seq != 1 || page.Next != 4 || page.Head != 4 {
		t.Fatalf("page = %+v", page)
	}
}

func TestChangeKinds(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	a, b := feedRemember(t, store, "first"), feedRemember(t, store, "second")
	text := "first, edited"
	if _, err := store.Edit(ctx, a.ID, EditOpts{Text: &text}); err != nil {
		t.Fatal(err)
	}
	if err := store.Link(ctx, a.ID, b.ID, "related"); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Undo(ctx, store.Journal().Tail(1, ReadOpts{})[0]); !ok || err != nil {
		t.Fatalf("undo: %v %v", ok, err)
	}
	if err := store.Supersede(ctx, a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Forget(ctx, b.ID); !ok || err != nil {
		t.Fatalf("forget: %v %v", ok, err)
	}
	changes := feedChanges(t, store, 0, 500, "").Changes
	var got []string
	for _, c := range changes {
		got = append(got, c.Op+":"+c.Kind)
	}
	want := []string{"remember:upsert", "remember:upsert", "edit:upsert", "link:link", "undo:link",
		"supersede:upsert", "forget:delete", "restore:upsert"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	if undone := changes[4]; undone.Meta["src_id"] != a.ID || undone.Meta["dst_id"] != b.ID {
		t.Fatalf("undone link meta = %v", undone.Meta)
	}
}

// Every op upstream journals, with the kind it reports for it.
func TestChangeKindOfEveryOp(t *testing.T) {
	want := map[string]string{
		"remember": "upsert", "import": "upsert", "edit": "upsert", "restore": "upsert", "supersede": "upsert",
		"forget": "delete", "link": "link", "unlink": "link", "feedback": "signal",
		"nuke": "reset", "rebuild_vectors": "reset", "restore_backup": "reset", "snapshot": "reset",
		"erase": "reset", "export": "", "backup": "", "compact": "", "erased": "",
		"something_newer": "reset",
	}
	for op, kind := range want {
		if got := changeKind(JournalEntry{Op: op}); got != kind {
			t.Errorf("%s: kind %q, want %q", op, got, kind)
		}
	}
	for of, kind := range map[string]string{"remember": "delete", "link": "link", "unlink": "link",
		"feedback": "signal", "forget": "upsert", "edit": "upsert", "": "upsert"} {
		if got := changeKind(JournalEntry{Op: "undo", Meta: map[string]any{"of_op": of}}); got != kind {
			t.Errorf("undo of %s: kind %q, want %q", of, got, kind)
		}
	}
}

func TestIncludeDecidesHowMuchTextIsSent(t *testing.T) {
	store := newTestStore(t)
	mem := feedRemember(t, store, "the text")
	text := "the new text"
	if _, err := store.Edit(context.Background(), mem.ID, EditOpts{Text: &text}); err != nil {
		t.Fatal(err)
	}
	page := feedChanges(t, store, 0, 500, "ids")
	out, _ := json.Marshal(page)
	if strings.Contains(string(out), "text") || strings.Contains(string(out), `"after"`) {
		t.Fatalf("ids page carries state: %s", out)
	}
	for _, key := range []string{`"changes":[{"seq":1,"ts":`, `"kind":"upsert","op":"remember","actor":`,
		`"meta":{}`, `"next":2,"head":2,"reset":false`} {
		if !strings.Contains(string(out), key) {
			t.Fatalf("page JSON lacks %s: %s", key, out)
		}
	}
	after := feedChanges(t, store, 0, 500, "after").Changes[1]
	if after.After["text"] != "the new text" || after.Before != nil {
		t.Fatalf("after = %+v", after)
	}
	if full := feedChanges(t, store, 0, 500, "full").Changes[1]; full.Before["text"] != "the text" {
		t.Fatalf("full = %+v", full)
	}
}

func TestBadChangeArgumentsAreRefused(t *testing.T) {
	store := newTestStore(t)
	for _, bad := range []struct {
		since   int64
		limit   int
		include string
	}{{0, 500, "all"}, {0, 0, "ids"}, {-1, 500, "ids"}} {
		if _, err := store.Changes(bad.since, bad.limit, bad.include); !IsValidationError(err) {
			t.Errorf("%+v: err = %v", bad, err)
		}
	}
}

func TestResetOnNuke(t *testing.T) {
	store := newTestStore(t)
	feedRemember(t, store, "gone soon")
	if _, err := store.Nuke(context.Background()); err != nil {
		t.Fatal(err)
	}
	page := feedChanges(t, store, 0, 500, "")
	if !page.Reset || len(page.Changes) != 1 || page.Changes[0].Kind != "reset" {
		t.Fatalf("page = %+v", page)
	}
}

func TestAnImportIsReportedRowByRow(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	feedRemember(t, store, "one")
	feedRemember(t, store, "two")
	file := filepath.Join(t.TempDir(), "a.ahkai")
	if _, err := store.Export(ctx, file, ExportOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Nuke(ctx); err != nil {
		t.Fatal(err)
	}
	since := feedChanges(t, store, 0, 500, "").Head
	if _, err := store.Import(ctx, file, ImportOpts{}); err != nil {
		t.Fatal(err)
	}
	page := feedChanges(t, store, since, 500, "")
	if page.Reset || len(page.Changes) != 2 {
		t.Fatalf("page = %+v", page)
	}
	for _, c := range page.Changes {
		if c.Op != "import" || c.Kind != "upsert" {
			t.Fatalf("change = %+v", c)
		}
	}
}

func TestResetWhenTheJournalNoLongerReachesBack(t *testing.T) {
	store := newTestStore(t)
	for i := 0; i < 4; i++ {
		feedRemember(t, store, fmt.Sprintf("early %d", i))
	}
	if err := store.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	feedRemember(t, store, "late")
	for _, archive := range store.Journal().archives() {
		os.Remove(archive)
	}
	for _, since := range []int64{0, 3} {
		if page := feedChanges(t, store, since, 500, ""); !page.Reset || len(page.Changes) != 0 || page.Next != 5 {
			t.Fatalf("since %d: %+v", since, page)
		}
	}
	if feedChanges(t, store, 4, 500, "").Reset {
		t.Fatal("reset although everything after 4 is on disk")
	}
	if !feedChanges(t, store, 99, 500, "").Reset {
		t.Fatal("a number this journal never gave out must reset")
	}
}

func TestAStoreOlderThanTheNumbersAsksForAListingFirst(t *testing.T) {
	store := newTestStore(t)
	copyLegacy(t, store.Journal().Path)
	feedRemember(t, store, "numbered")
	first := feedChanges(t, store, 0, 500, "")
	if !first.Reset || first.Next != 1 {
		t.Fatalf("first = %+v", first)
	}
	if feedChanges(t, store, first.Next, 500, "").Reset {
		t.Fatal("reset after the listing")
	}
}

func TestAStoreWithoutAJournalAlwaysAsksForAListing(t *testing.T) {
	dir := t.TempDir()
	be, err := vector.NewChromem(filepath.Join(dir, "s"), "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { be.Close() })
	cfg := DefaultStoreConfig(dir, "test")
	cfg.JournalEnabled = false
	store := NewMemoryStore(be, &stubEmbedder{dim: 16}, cfg)
	feedRemember(t, store, "unseen")
	if page := feedChanges(t, store, 0, 500, ""); !page.Reset || page.Changes == nil {
		t.Fatalf("page = %+v", page)
	}
}

func feedMutate(t *testing.T, store *MemoryStore, rng *rand.Rand, i int) {
	ctx := context.Background()
	live, err := store.ListRecent(ctx, 10000, true, true)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, m := range live {
		ids = append(ids, m.ID)
	}
	sort.Strings(ids)
	pick := func() string { return ids[rng.Intn(len(ids))] }
	ops := []string{"remember", "remember", "remember_many", "edit", "forget", "supersede", "restore",
		"merge", "trash", "trash_restore", "undo", "link", "nuke"}
	op := ops[rng.Intn(len(ops))]
	if len(ids) < 3 {
		op = "remember"
	}
	switch op {
	case "remember":
		feedRemember(t, store, fmt.Sprintf("memory number %d", i))
	case "remember_many":
		var items []RememberItem
		for n := 0; n < 3; n++ {
			items = append(items, RememberItem{Text: fmt.Sprintf("batch %d item %d", i, n)})
		}
		_, err = store.RememberMany(ctx, items, 64, PolicyIgnore, false)
	case "edit":
		text := fmt.Sprintf("edited %d", i)
		_, err = store.Edit(ctx, pick(), EditOpts{Text: &text})
	case "forget":
		_, err = store.Forget(ctx, pick())
	case "restore":
		_, err = store.Restore(ctx, pick())
	case "trash":
		_, err = store.Trash(ctx, pick())
	case "trash_restore":
		if trashed, _ := store.TrashList(); len(trashed) > 0 {
			_, _, _ = store.TrashRestore(ctx, trashed[0].MemoryID)
		}
	case "undo":
		newest := store.Journal().Tail(5, ReadOpts{})
		_, _ = store.Undo(ctx, newest[rng.Intn(len(newest))])
	case "nuke":
		if rng.Float64() < 0.2 {
			_, err = store.Nuke(ctx)
		}
	default:
		a := pick()
		b := pick()
		for b == a {
			b = pick()
		}
		switch op {
		case "supersede":
			_ = store.Supersede(ctx, a, b) // a cycle of supersedes is refused
		case "merge":
			_, _ = store.Merge(ctx, a, b, "\n")
		case "link":
			_ = store.Link(ctx, a, b, "related")
		}
	}
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
}

func TestFollowingTheFeedReproducesTheStore(t *testing.T) {
	ctx := context.Background()
	for seed := int64(0); seed < 6; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			store := newTestStore(t)
			rng := rand.New(rand.NewSource(seed))
			listing := func() map[string]string {
				all, err := store.ListRecent(ctx, 10000, true, true)
				if err != nil {
					t.Fatal(err)
				}
				out := map[string]string{}
				for _, m := range all {
					out[m.ID] = m.Text
				}
				return out
			}
			mirror := map[string]string{}
			since := int64(0)
			for i := 0; i < 60; i++ {
				feedMutate(t, store, rng, i)
				if rng.Float64() < 0.4 && i < 59 {
					continue // fall behind by a few
				}
				for {
					page := feedChanges(t, store, since, []int{1, 4, 500}[rng.Intn(3)], "after")
					if page.Reset {
						mirror = listing()
					}
					for _, c := range page.Changes {
						switch c.Kind {
						case ChangeDelete:
							delete(mirror, c.ID)
						case ChangeUpsert:
							if c.After != nil {
								mirror[c.ID], _ = c.After["text"].(string)
							} else if m, err := store.GetByID(ctx, c.ID); err == nil {
								mirror[c.ID] = m.Text
							}
						}
					}
					since = page.Next
					if since == page.Head {
						break
					}
				}
				if want := listing(); !reflect.DeepEqual(mirror, want) {
					var tail []string
					for _, e := range store.Journal().Tail(8, ReadOpts{}) {
						tail = append(tail, fmt.Sprintf("%d %s %.4s %v", e.Seq, e.Op, e.ID, e.Meta))
					}
					t.Fatalf("step %d: copy %v, store %v\n%s", i, mirror, want, strings.Join(tail, "\n"))
				}
			}
		})
	}
}

func TestUndoByNumberReversesOneRowOfABatch(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	var items []RememberItem
	for i := 0; i < 5; i++ {
		items = append(items, RememberItem{Text: fmt.Sprintf("row %d", i)})
	}
	mems, err := store.RememberMany(ctx, items, 64, PolicyIgnore, false)
	if err != nil {
		t.Fatal(err)
	}
	entry := store.Journal().FindBySeq(3)
	if entry == nil {
		t.Fatal("no entry 3")
	}
	if ok, err := store.Undo(ctx, *entry); !ok || err != nil {
		t.Fatalf("undo: %v %v", ok, err)
	}
	for i, m := range mems {
		_, err := store.GetByID(ctx, m.ID)
		if (err == nil) != (m.ID != entry.ID) {
			t.Fatalf("row %d: %v", i, err)
		}
	}
}
