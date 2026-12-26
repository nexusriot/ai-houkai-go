package memory

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// Erasing a scope: afterwards its content is in none of the store's files.

const erCanary = "ZEBRAQUARTZ"

var erAlice = Scope{OwnerID: "alice"}

func erStore(t *testing.T, dir string, change func(*StoreConfig)) *MemoryStore {
	t.Helper()
	return scOpen(t, dir, func(cfg *StoreConfig) {
		cfg.Corecall = true
		if change != nil {
			change(cfg)
		}
	})
}

func erOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// erWriteAsAlice leaves everything a scope can leave behind; it returns the
// ids.
func erWriteAsAlice(t *testing.T, s *MemoryStore) []string {
	t.Helper()
	ctx := context.Background()
	alice := scView(t, s, Scope{OwnerID: "alice", AgentID: "a1"})
	ids := make([]string, 8)
	for i := range ids {
		m, _, _, err := alice.Remember(ctx, erCanary+" alice keeps the harbour ledger, part "+string(rune('a'+i)),
			RememberOpts{Tags: []string{"h"}})
		erOK(t, err)
		ids[i] = m.ID
	}
	_, err := alice.Edit(ctx, ids[0], EditOpts{Text: strp("alice " + erCanary + " edited the ledger once")})
	erOK(t, err)
	_, err = alice.Trash(ctx, ids[1])
	erOK(t, err)
	_, err = alice.Forget(ctx, ids[2])
	erOK(t, err)
	erOK(t, alice.Link(ctx, ids[3], ids[4], RelRelated))
	erOK(t, alice.Supersede(ctx, ids[5], ids[6]))
	_, err = alice.Ingest(ctx, "Harbour notes.\n\n"+erCanary+" moored at pier nine.\n", IngestOpts{Source: "text:pier"})
	erOK(t, err)
	_, err = alice.FactAssert(ctx, "Alice", "berth", erCanary+" pier nine", FactOpts{})
	erOK(t, err)
	_, _, err = alice.DiaryWrite(ctx, DiaryEntry{Agent: "a1", Entry: erCanary + " diary of the day"})
	erOK(t, err)
	pinned := true
	_, err = alice.Edit(ctx, ids[7], EditOpts{Pinned: &pinned})
	erOK(t, err)
	_, err = alice.Feedback(ctx, []string{ids[3]}, FeedbackHelpful, FeedbackOpts{})
	erOK(t, err)
	_, _, err = alice.GapOpen(ctx, erCanary+" who keeps the ledger at night", nil, nil)
	erOK(t, err)
	for range 3 {
		_, err = alice.Recall(ctx, "harbour ledger", 3, RecallOpts{})
		erOK(t, err)
	}
	return ids
}

func erWriteAsBob(t *testing.T, s *MemoryStore) string {
	t.Helper()
	m, _, _, err := scAs(t, s, "bob").Remember(context.Background(), "bob keeps the lighthouse log", RememberOpts{})
	erOK(t, err)
	return m.ID
}

func erErase(t *testing.T, s *MemoryStore, scope Scope) map[string]any {
	t.Helper()
	receipt, err := s.EraseScope(context.Background(), scope, EraseOpts{Apply: true})
	erOK(t, err)
	return receipt
}

// erLeft says what of the scope a search of dir still finds: the canary and
// the ids.
func erLeft(t *testing.T, dir string, ids []string) []Residue {
	t.Helper()
	needles := [][]byte{[]byte(erCanary)}
	for _, id := range ids {
		needles = append(needles, []byte(id))
	}
	left, err := FindResidue(dir, needles)
	erOK(t, err)
	return left
}

func erCount(t *testing.T, s *MemoryStore) int {
	t.Helper()
	n, err := s.Count(context.Background())
	erOK(t, err)
	return n
}

func erEntries(t *testing.T, s *MemoryStore) []JournalEntry {
	t.Helper()
	entries, err := s.Journal().Read(ReadOpts{IncludeArchives: true})
	erOK(t, err)
	return entries
}

// The gate: plant a value in one scope, erase the scope, and search every
// file under the store directory for it and for the scope's ids.
func TestNothingOfAnErasedScopeIsLeftOnDisk(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	ids := erWriteAsAlice(t, s)
	bob := erWriteAsBob(t, s)
	_, err := s.CorecallStats(ctx)
	erOK(t, err)
	erOK(t, os.WriteFile(wakeupSnapshotPath(s.cfg.Path, s.cfg.Collection), []byte("- "+erCanary+" pinned note\n"), 0o644))
	if len(erLeft(t, dir, ids)) == 0 {
		t.Fatal("the value is on disk before the erasure")
	}
	receipt := erErase(t, s, erAlice)
	if left := erLeft(t, dir, ids); len(left) != 0 {
		t.Fatalf("still on disk: %v", left)
	}
	// And by the test's own reading of every file, not only the search the
	// erasure itself uses.
	if all := pvEverythingUnder(t, dir); bytes.Contains(all, []byte(erCanary)) || bytes.Contains(all, []byte(ids[0])) {
		t.Fatal("the scope is still in a file under the store directory")
	}
	fkEq(t, "complete", receipt["complete"], true)
	fkEq(t, "verified", receipt["verified"], true)
	fkEq(t, "residue", len(receipt["residue"].([]Residue)), 0)
	m, err := s.GetByID(ctx, bob)
	erOK(t, err)
	fkEq(t, "bob's text", m.Text, "bob keeps the lighthouse log")
	fkEq(t, "count", erCount(t, s), 1)

	again := scOpen(t, dir, nil)
	fkEq(t, "count after reopening", erCount(t, again), 1)
	if left := erLeft(t, dir, ids); len(left) != 0 {
		t.Fatalf("on disk after reopening: %v", left)
	}
}

func TestErasureWithAnEncryptedJournal(t *testing.T) {
	dir := t.TempDir()
	s := erStore(t, dir, func(cfg *StoreConfig) { cfg.EncryptionKey = encrypt.GenerateKey() })
	ids := erWriteAsAlice(t, s)
	bob := erWriteAsBob(t, s)
	receipt := erErase(t, s, erAlice)
	fkEq(t, "complete", receipt["complete"], true)
	if left := erLeft(t, dir, ids); len(left) != 0 {
		t.Fatalf("still on disk: %v", left)
	}
	fkEq(t, "journal verifies", s.Journal().Verify().OK, true)
	if _, err := s.GetByID(context.Background(), bob); err != nil {
		t.Fatal(err)
	}
	said := scDump(erEntries(t, s))
	if strings.Contains(said, erCanary) || strings.Contains(said, ids[0]) {
		t.Fatal("the journal still says something of the scope")
	}
	blanked := 0
	for _, e := range erEntries(t, s) {
		if e.Op == "erased" {
			blanked++
		}
	}
	if blanked == 0 {
		t.Fatal("nothing was blanked")
	}
}

func TestErasureReceipt(t *testing.T) {
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	ids := erWriteAsAlice(t, s)
	receipt := erErase(t, s, erAlice)
	path := receipt["receipt"].(string)
	fkEq(t, "receipt directory", filepath.Dir(path), dir)
	if !strings.HasPrefix(filepath.Base(path), ReceiptPrefix) {
		t.Fatalf("receipt name %s", path)
	}
	raw, err := os.ReadFile(path)
	erOK(t, err)
	var onDisk map[string]any
	erOK(t, json.Unmarshal(raw, &onDisk))
	fkEq(t, "kind", onDisk["kind"], "erasure")
	fkEq(t, "collection", onDisk["collection"], s.cfg.Collection)
	fkEq(t, "trash", onDisk["trash"], 1.0)
	if onDisk["memories"].(float64) < float64(len(ids)-2) {
		t.Fatalf("memories %v", onDisk["memories"])
	}
	if onDisk["journal_entries"].(float64) <= onDisk["memories"].(float64) {
		t.Fatalf("journal entries %v", onDisk["journal_entries"])
	}
	notes, _ := json.Marshal(onDisk["notes"])
	want, _ := json.Marshal(ErasureNotes)
	fkEq(t, "notes", string(notes), string(want))
	levels := onDisk["scope_sha256"].(map[string]any)
	if _, has := levels["owner_id"]; !has || len(levels) != 1 {
		t.Fatalf("scope_sha256 %v", levels)
	}
	fkEq(t, "ids_sha256", len(onDisk["ids_sha256"].(string)), 64)
	for _, key := range []string{"v", "at", "vector_store", "verified", "residue", "complete",
		"sources", "auto_links", "corecall_pairs"} {
		if _, has := onDisk[key]; !has {
			t.Errorf("the receipt has no %q", key)
		}
	}
	// It names nobody.
	if strings.Contains(string(raw), "alice") || strings.Contains(string(raw), erCanary) {
		t.Fatal("the receipt names whom it was about")
	}
	// The journal notes the erasure.
	last := s.Journal().Tail(1, ReadOpts{})[0]
	fkEq(t, "last op", last.Op, "erase")
	fkEq(t, "receipt named", last.Meta["receipt"], filepath.Base(path))
	fkEq(t, "memories noted", scDump(last.Meta["memories"]), scDump(receipt["memories"]))
	if strings.Contains(scDump(last.Meta), "alice") {
		t.Fatal("the journal names whom it was about")
	}
}

func TestErasureDryRunCountsAndChangesNothing(t *testing.T) {
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	erWriteAsAlice(t, s)
	listing := func() string {
		var b strings.Builder
		entries, err := os.ReadDir(dir)
		erOK(t, err)
		for _, e := range entries {
			if info, err := e.Info(); err == nil && !e.IsDir() {
				b.WriteString(e.Name() + ":" + scDump(info.Size()) + "\n")
			}
		}
		return b.String()
	}
	before, count := listing(), erCount(t, s)
	plan, err := s.EraseScope(context.Background(), erAlice, EraseOpts{})
	erOK(t, err)
	fkEq(t, "applied", plan["applied"], false)
	fkEq(t, "trash", plan["trash"], 1)
	if plan["memories"].(int) == 0 || plan["journal_entries"].(int) == 0 {
		t.Fatalf("plan %v", plan)
	}
	fkEq(t, "count", erCount(t, s), count)
	fkEq(t, "files", listing(), before)
	if strings.Contains(before, ReceiptPrefix) {
		t.Fatal("a dry run wrote a receipt")
	}
}

func TestAnEmptyScopeErasesNothing(t *testing.T) {
	s := erStore(t, t.TempDir(), nil)
	bob := erWriteAsBob(t, s)
	receipt := erErase(t, s, Scope{OwnerID: "nobody"})
	fkEq(t, "memories", receipt["memories"], 0)
	fkEq(t, "trash", receipt["trash"], 0)
	fkEq(t, "complete", receipt["complete"], true)
	if _, err := s.GetByID(context.Background(), bob); err != nil {
		t.Fatal(err)
	}
	fkEq(t, "journal verifies", s.Journal().Verify().OK, true)
}

func erRemember(t *testing.T, s *MemoryStore, scope Scope, text string) string {
	t.Helper()
	m, _, _, err := scView(t, s, scope).Remember(context.Background(), text, RememberOpts{})
	erOK(t, err)
	return m.ID
}

func erRecent(t *testing.T, s *MemoryStore) []string {
	t.Helper()
	mems, err := s.ListRecent(context.Background(), 100, false, false)
	erOK(t, err)
	ids := make([]string, len(mems))
	for i, m := range mems {
		ids[i] = m.ID
	}
	return ids
}

func TestErasingOneAgentOfAnOwner(t *testing.T) {
	s := erStore(t, t.TempDir(), nil)
	erRemember(t, s, Scope{OwnerID: "alice", AgentID: "a1"}, erCanary+" written by the first agent")
	kept := erRemember(t, s, Scope{OwnerID: "alice", AgentID: "a2"}, "written by the second agent")
	other := erRemember(t, s, Scope{OwnerID: "carol", AgentID: "a1"}, "another owner's first agent")
	erErase(t, s, Scope{OwnerID: "alice", AgentID: "a1"})
	fkEq(t, "count", erCount(t, s), 2)
	for _, id := range []string{kept, other} {
		if _, err := s.GetByID(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestErasingASession(t *testing.T) {
	s := erStore(t, t.TempDir(), nil)
	erRemember(t, s, Scope{OwnerID: "alice", SessionID: "s1"}, erCanary+" said in the first session")
	kept := erRemember(t, s, Scope{OwnerID: "alice", SessionID: "s2"}, "said in the second session")
	erErase(t, s, Scope{SessionID: "s1"})
	fkEq(t, "left", strings.Join(erRecent(t, s), ","), kept)
}

// It would stay hidden for good behind an id that no longer exists.
func TestWhatAnErasedMemoryHadSupersededComesBack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	older := erRemember(t, s, erAlice, "the depot opens at eight")
	newer := erRemember(t, s, Scope{OwnerID: "alice", SessionID: "s1"}, erCanary+" the depot opens at seven")
	mine := erRemember(t, s, Scope{}, "nobody's note on opening hours")
	erOK(t, s.Supersede(ctx, older, newer))
	erOK(t, s.Supersede(ctx, mine, newer))
	if strings.Contains(strings.Join(erRecent(t, s), ","), older) {
		t.Fatal("the superseded memory is listed")
	}
	erErase(t, s, Scope{SessionID: "s1"})
	left := erRecent(t, s)
	if len(left) != 2 || !contains(left, older) || !contains(left, mine) {
		t.Fatalf("left %v", left)
	}
	for _, id := range left {
		m, err := s.GetByID(ctx, id)
		erOK(t, err)
		fkEq(t, "superseded_by", m.SupersededBy, "")
	}
	hits, err := scAs(t, s, "alice").Recall(ctx, "the depot opens at eight", 1, RecallOpts{})
	erOK(t, err)
	if len(hits) != 1 || hits[0].Memory.ID != older {
		t.Fatalf("recall %v", hits)
	}
	// The id is gone from the history of the rows that stay as well.
	if left := erLeft(t, dir, []string{newer}); len(left) != 0 {
		t.Fatalf("still on disk: %v", left)
	}
	fkEq(t, "journal verifies", s.Journal().Verify().OK, true)
}

func TestUnscopedMemoriesBelongToNobody(t *testing.T) {
	s := erStore(t, t.TempDir(), nil)
	plain := erRemember(t, s, Scope{}, "written before anyone had a scope")
	erWriteAsAlice(t, s)
	erErase(t, s, erAlice)
	if _, err := s.GetByID(context.Background(), plain); err != nil {
		t.Fatal(err)
	}
}

func TestErasureNeedsAScopeAndAWholeStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	erWriteAsAlice(t, s)
	_, err := s.EraseScope(ctx, Scope{}, EraseOpts{})
	if err == nil || !strings.Contains(err.Error(), "needs a scope") || !IsValidationError(err) {
		t.Fatalf("no scope: %v", err)
	}
	if _, err := s.EraseScope(ctx, Scope{OwnerID: " x"}, EraseOpts{}); !errors.Is(err, ErrScope) {
		t.Fatalf("a bad scope: %v", err)
	}
	if _, err := scAs(t, s, "alice").EraseScope(ctx, erAlice, EraseOpts{Apply: true}); !errors.Is(err, ErrScope) {
		t.Fatalf("within a scope: %v", err)
	}
	s.readOnly.Store(true)
	plan, err := s.EraseScope(ctx, erAlice, EraseOpts{})
	erOK(t, err)
	if plan["memories"].(int) == 0 {
		t.Fatal("a read-only store counts nothing")
	}
	if _, err := s.EraseScope(ctx, erAlice, EraseOpts{Apply: true}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only: %v", err)
	}
}

func TestTheJournalKeepsItsNumberingAfterAnErasure(t *testing.T) {
	ctx := context.Background()
	s := erStore(t, t.TempDir(), nil)
	ids := erWriteAsAlice(t, s)
	bob := erWriteAsBob(t, s)
	head := s.Journal().Head()
	seen, err := s.Changes(0, 500, "")
	erOK(t, err)
	moment := nowFloat()
	erErase(t, s, erAlice)
	report := s.Journal().Verify()
	fkEq(t, "verifies", report.OK, true)
	fkEq(t, "head", report.Head, head+1)
	blanked := 0
	for _, e := range erEntries(t, s) {
		if e.Op != "erased" {
			continue
		}
		blanked++
		if e.ID != "" || e.Before != nil || e.After != nil || len(e.Meta) != 0 || e.Actor != "erasure" {
			t.Fatalf("a blanked entry says %+v", e)
		}
	}
	if blanked == 0 {
		t.Fatal("nothing was blanked")
	}

	// The past no longer holds it.
	then, err := s.StateAt(ctx, moment)
	erOK(t, err)
	if len(then) != 1 || then[0].ID != bob {
		t.Fatalf("state then: %v", then)
	}
	at, err := s.GetAt(ctx, ids[0], moment)
	erOK(t, err)
	if at != nil {
		t.Fatal("the erased memory is in the past")
	}
	history, err := s.History(ctx, ids[0], true)
	erOK(t, err)
	fkEq(t, "history", len(history), 0)
	versions, err := s.Versions(ids[0])
	erOK(t, err)
	fkEq(t, "versions", len(versions), 0)

	// Nothing of it can be undone.
	for _, e := range erEntries(t, s) {
		if e.Op == "erased" || e.Op == "erase" {
			if done, _ := s.Undo(ctx, e); done {
				t.Fatalf("%s was undone", e.Op)
			}
		}
	}
	fkEq(t, "count", erCount(t, s), 1)
	trash, err := s.TrashList()
	erOK(t, err)
	fkEq(t, "trash", len(trash), 0)

	// A reader of changes starts over.
	page, err := s.Changes(seen.Next, 500, "")
	erOK(t, err)
	if !page.Reset || len(page.Changes) != 1 || page.Changes[0].Kind != ChangeReset {
		t.Fatalf("changes after: %+v", page)
	}
	page, err = s.Changes(0, 500, "")
	erOK(t, err)
	fkEq(t, "reset from the start", page.Reset, true)
}

func TestWhatWasForgottenLongAgoGoesToo(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	alice := scAs(t, s, "alice")
	m, _, _, err := alice.Remember(ctx, erCanary+" forgotten before the erasure", RememberOpts{})
	erOK(t, err)
	_, err = alice.Forget(ctx, m.ID)
	erOK(t, err)
	if erCount(t, s) != 0 || len(erLeft(t, dir, nil)) == 0 {
		t.Fatal("the forgotten text is expected in the journal")
	}
	receipt := erErase(t, s, erAlice)
	fkEq(t, "memories", receipt["memories"], 0)
	fkEq(t, "journal entries", receipt["journal_entries"], 2)
	if left := erLeft(t, dir, []string{m.ID}); len(left) != 0 {
		t.Fatalf("still on disk: %v", left)
	}
}

func TestRotatedArchivesAreCleaned(t *testing.T) {
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	ids := erWriteAsAlice(t, s)
	erOK(t, s.Journal().rotate())
	erWriteAsBob(t, s)
	erErase(t, s, erAlice)
	if left := erLeft(t, dir, ids); len(left) != 0 {
		t.Fatalf("still on disk: %v", left)
	}
	fkEq(t, "verifies", s.Journal().Verify().OK, true)
	archives, _ := filepath.Glob(filepath.Join(dir, "journal-*.log.gz"))
	fkEq(t, "archives", len(archives), 1)
}

func TestADamagedLineAboutTheScopeIsDropped(t *testing.T) {
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	ids := erWriteAsAlice(t, s)
	f, err := os.OpenFile(s.Journal().Path, os.O_APPEND|os.O_WRONLY, 0o644)
	erOK(t, err)
	_, err = f.WriteString(`{"seq":999,"op":"remember","id":"` + ids[0] + `","after":{"text":"` + erCanary + " torn\n" +
		"{\"torn line about nothing\n")
	erOK(t, err)
	erOK(t, f.Close())
	erErase(t, s, erAlice)
	raw, err := os.ReadFile(s.Journal().Path)
	erOK(t, err)
	if bytes.Contains(raw, []byte(erCanary)) {
		t.Fatal("the torn line is still there")
	}
	if !bytes.Contains(raw, []byte("torn line about nothing")) {
		t.Fatal("a torn line about nothing was dropped")
	}
}

func TestErasureCleansTheRecordsBesideTheStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	ids := erWriteAsAlice(t, s)
	bob := erWriteAsBob(t, s)
	_, err := scAs(t, s, "bob").Ingest(ctx, "Lighthouse notes.\n\nThe lamp was trimmed.\n", IngestOpts{Source: "text:lamp"})
	erOK(t, err)
	_, err = s.CorecallStats(ctx)
	erOK(t, err)
	erOK(t, s.saveAutolinks([]AutolinkEdge{
		{Src: ids[3], Dst: ids[4], Shared: []string{"harbour"}},
		{Src: bob, Dst: bob, Shared: []string{"lamp"}}}))
	wakeup := wakeupSnapshotPath(s.cfg.Path, s.cfg.Collection)
	erOK(t, os.WriteFile(wakeup, []byte("- pinned\n"), 0o644))
	s.pinnedChanged.Store(false)

	receipt := erErase(t, s, erAlice)
	fkEq(t, "sources", receipt["sources"], 1)
	fkEq(t, "auto links", receipt["auto_links"], 1)
	if receipt["corecall_pairs"].(int) == 0 {
		t.Fatal("no co-recall pair was dropped")
	}
	record, err := sidecar.ReadJSON(AutolinksPath(s.cfg.Path, s.cfg.Collection))
	erOK(t, err)
	edges := record["edges"].([]any)
	if len(edges) != 1 || edges[0].(map[string]any)["src"] != bob {
		t.Fatalf("recorded links: %v", edges)
	}
	state, err := readCorecall(CorecallPath(s.cfg.Path, s.cfg.Collection))
	erOK(t, err)
	for _, id := range ids {
		if strings.Contains(scDump(state.pairs, state.seen), id) {
			t.Fatal("co-recall still names an erased memory")
		}
	}
	var manifests []string
	_ = filepath.WalkDir(LedgerDir(s.cfg.Path, s.cfg.Collection), func(path string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".json") {
			manifests = append(manifests, path)
		}
		return nil
	})
	fkEq(t, "manifests left", len(manifests), 1)
	raw, _ := os.ReadFile(manifests[0])
	if !bytes.Contains(raw, []byte("text:lamp")) {
		t.Fatal("the wrong manifest was kept")
	}
	if _, err := os.Stat(wakeup); !os.IsNotExist(err) {
		t.Fatal("the wake-up snapshot is still there")
	}
	fkEq(t, "pinned changed", s.pinnedChanged.Load(), true)
	sources, err := scAs(t, s, "bob").ListSources("")
	erOK(t, err)
	if len(sources) != 1 || sources[0].Source != "text:lamp" {
		t.Fatalf("bob's sources: %v", sources)
	}
}

func TestTheLinkIndexFollowsAnErasure(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	ids := erWriteAsAlice(t, s)
	bob := erWriteAsBob(t, s)
	erOK(t, s.Link(ctx, bob, ids[3], RelRelated))
	erOK(t, s.Link(ctx, ids[4], bob, RelRelated))
	erErase(t, s, erAlice)
	for _, direction := range []string{"out", "in"} {
		near, err := s.Neighbors(ctx, bob, "", direction, 1)
		erOK(t, err)
		fkEq(t, "neighbours "+direction, len(near), 0)
	}
	if left := erLeft(t, dir, ids); len(left) != 0 {
		t.Fatalf("still on disk: %v", left)
	}
	report, err := s.LinksReindex(ctx, true)
	erOK(t, err)
	fkEq(t, "index differs", len(report.Differing), 0)
}

func TestWhatAnErasureCannotCleanItReports(t *testing.T) {
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	alice := scAs(t, s, "alice")
	text := "alice " + erCanary + " 0 keeps the harbour ledger"
	_, _, _, err := alice.Remember(context.Background(), text, RememberOpts{})
	erOK(t, err)
	erOK(t, os.WriteFile(filepath.Join(dir, "old.rebuild.ahkai"), []byte(text), 0o644))
	receipt := erErase(t, s, erAlice)
	fkEq(t, "verified", receipt["verified"], false)
	fkEq(t, "complete", receipt["complete"], false)
	fkEq(t, "residue", scDump(receipt["residue"]), scDump([]Residue{{File: "old.rebuild.ahkai", Hits: 1}}))
	raw, err := os.ReadFile(receipt["receipt"].(string))
	erOK(t, err)
	if !bytes.Contains(raw, []byte(`"old.rebuild.ahkai"`)) {
		t.Fatal("the receipt on disk does not name the file")
	}
}

func TestErasureVerificationCanBeSkipped(t *testing.T) {
	s := erStore(t, t.TempDir(), nil)
	erWriteAsAlice(t, s)
	receipt, err := s.EraseScope(context.Background(), erAlice, EraseOpts{Apply: true, NoVerify: true})
	erOK(t, err)
	fkEq(t, "verified", receipt["verified"], nil)
	fkEq(t, "residue", len(receipt["residue"].([]Residue)), 0)
	fkEq(t, "complete", receipt["complete"], true)
}

func TestTheResidueSearchReadsPackedFilesAndEscapedText(t *testing.T) {
	dir := t.TempDir()
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	_, _ = zw.Write([]byte("x needle-one y"))
	erOK(t, zw.Close())
	erOK(t, os.WriteFile(filepath.Join(dir, "a.gz"), packed.Bytes(), 0o644))
	erOK(t, os.WriteFile(filepath.Join(dir, "b.json"), []byte(`{"t": "caf\u00e9 needle"}`), 0o644))
	erOK(t, os.WriteFile(filepath.Join(dir, "c.lock"), []byte("needle-one"), 0o644))
	found, err := FindResidue(dir, [][]byte{[]byte("needle-one")})
	erOK(t, err)
	fkEq(t, "found", scDump(found), scDump([]Residue{{File: "a.gz", Hits: 1}}))
	found, err = FindResidue(dir, nil)
	erOK(t, err)
	fkEq(t, "no needles", len(found), 0)
	// Text that JSON writes with escapes is looked for in that form too.
	found, err = FindResidue(dir, eraseNeedlesOf([]string{"café needle"}, nil))
	erOK(t, err)
	fkEq(t, "escaped", scDump(found), scDump([]Residue{{File: "b.json", Hits: 1}}))
}

func TestErasingLongTextsAndManyMemories(t *testing.T) {
	dir := t.TempDir()
	s := erStore(t, dir, nil)
	items := make([]RememberItem, 260)
	for i := range items {
		items[i] = RememberItem{Text: erCanary + " line " + scDump(i) + strings.Repeat("and more ", 80)}
	}
	_, err := scAs(t, s, "alice").RememberMany(context.Background(), items, 64, "", false)
	erOK(t, err)
	receipt := erErase(t, s, erAlice)
	fkEq(t, "memories", receipt["memories"], 260)
	fkEq(t, "complete", receipt["complete"], true)
	if left := erLeft(t, dir, nil); len(left) != 0 {
		t.Fatalf("still on disk: %v", left)
	}
}

// An erasure holds the store as a whole: no write lands in between.
func TestErasureHoldsTheStoreExclusively(t *testing.T) {
	s := erStore(t, t.TempDir(), nil)
	erWriteAsAlice(t, s)
	if !blockedByExclusive(t, s, func() { erWriteAsBob(t, s) }) {
		t.Fatal("a write does not wait for the whole-store lock an erasure takes")
	}
}
