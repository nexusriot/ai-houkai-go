package memory

// Where features meet: a store with all of them on at once, what it leaves
// beside itself, and whether a backup of it comes back whole.

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// smEverything switches on every feature that writes a file or a field.
func smEverything(c *StoreConfig) {
	c.EncryptionKey, c.AutoEntities = encKey, true
	c.Corecall, c.FeedbackLogQueries = true, true
	c.ImplicitFeedback, c.KeepRecallsOnDisk = true, true
	c.GapOnMiss, c.GapThreshold = GapMiss, GapThreshold
	c.MaxMemories, c.QuotaPolicy = 500, "lru"
	c.Privacy = "tag"
}

func smScoped(t *testing.T, s *MemoryStore, owner string) *MemoryStore {
	t.Helper()
	view, err := s.Scoped(Scope{OwnerID: owner})
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func TestABusyStoreIsAccountedForAndComesBackFromABackup(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	tmp := t.TempDir()
	path := filepath.Join(tmp, "db", "chroma")
	parent := sidecar.StoreParent(path)
	s := bkOpen(t, path, "main", smEverything)

	a, b := bkRemember(t, s, "the harbour office opens at nine", "office"), bkRemember(t, s, "the ferry leaves at ten", "ferry")
	if err := s.Link(ctx, a.ID, b.ID, "refines"); err != nil {
		t.Fatal(err)
	}
	for _, signal := range []FeedbackSignal{FeedbackHelpful, FeedbackHelpful} {
		fkMust[[]Memory](t)(s.Feedback(ctx, []string{a.ID}, signal, FeedbackOpts{Query: "when does the office open"}))
	}
	fkMust[[]Memory](t)(s.Feedback(ctx, []string{b.ID}, FeedbackWrong, FeedbackOpts{}))
	closed, _, err := s.GapOpen(ctx, "when does the harbour office open", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	fkMust[Memory](t)(s.GapResolve(ctx, closed.ID, a.ID))
	if _, _, err := s.GapOpen(ctx, "who runs the lighthouse", nil, nil); err != nil {
		t.Fatal(err)
	}
	fkMust[FactResult](t)(s.FactAssert(ctx, "Ada", "works_on", "Engine", FactOpts{}))
	fkMust[IngestResult](t)(s.Ingest(ctx, bkNotes, IngestOpts{Source: "text:notes"}))
	if ok, err := s.Trash(ctx, bkRemember(t, s, "to the trash").ID); err != nil || !ok {
		t.Fatal(ok, err)
	}

	alice, bob := smScoped(t, s, "alice"), smScoped(t, s, "bob")
	hers := bkRemember(t, alice, "alice keeps her boat at the east pier", "boat")
	fkMust[IngestResult](t)(alice.Ingest(ctx, "# Log\n\nA page of alice's log, long enough to be kept as a chunk.",
		IngestOpts{Source: "text:alice-log"}))
	fkMust[[]Memory](t)(alice.Feedback(ctx, []string{hers.ID}, FeedbackHelpful, FeedbackOpts{}))
	if _, _, err := alice.GapOpen(ctx, "where does alice keep the spare key", nil, nil); err != nil {
		t.Fatal(err)
	}
	bkRemember(t, bob, "bob's note, which is erased below")
	fkMust[IngestResult](t)(bob.Ingest(ctx, "# Bob\n\nA page of bob's, long enough to be kept as a chunk.",
		IngestOpts{Source: "text:bob-log"}))

	hits := fkMust[[]MemoryWithScore](t)(s.Recall(ctx, "harbour office ferry", 3, RecallOpts{}))
	s.NoteRecalled(ctx, "harbour office ferry", hits, RecallOpts{})
	if _, err := s.NoteUse(ctx, []string{a.ID}, "opened"); err != nil {
		t.Fatal(err)
	}
	if err := s.FlushCorecall(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinksReindex(ctx, false); err != nil {
		t.Fatal(err)
	}
	fkMust[PackResult](t)(s.WakeupPack(ctx, WakeupOpts{}))
	if err := s.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	bkRemember(t, s, "after the rotation")
	fkMust[CompactSummary](t)(s.CompactJournal(ctx, CompactOpts{Before: nowFloat() + 1}))
	bkRemember(t, s, "after the compaction")
	receipt := fkMust[map[string]any](t)(s.EraseScope(ctx, Scope{OwnerID: "bob"}, EraseOpts{Apply: true}))
	if receipt["applied"] != true || receipt["complete"] != true {
		t.Fatalf("the erasure: %v", receipt)
	}
	// After the erasure, which deletes the wake-up snapshot with what it held.
	if err := spool.WriteSnapshot(path, "main", "hello"); err != nil {
		t.Fatal(err)
	}

	// Every file the store left beside itself is of exactly one known kind.
	kinds := map[string]bool{}
	var names []string
	_ = filepath.WalkDir(parent, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == sidecar.RealPath(path) {
			return filepath.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(parent, p)
		name := filepath.ToSlash(rel)
		names = append(names, name)
		var matching []string
		for _, spec := range sidecar.Specs {
			if _, ok := spec.Match(name); ok {
				matching = append(matching, spec.Name)
			}
		}
		if len(matching) != 1 {
			t.Errorf("%s is of %d known kinds %v: sidecar.Specs must name it once", name, len(matching), matching)
		}
		for _, kind := range matching {
			kinds[kind] = true
		}
		if strings.Contains(name, "/scope.") {
			kinds["a scope's sources"] = true
		}
		return nil
	})
	for _, want := range []string{"journal", "trash", "keycheck", "receipt", "embedder", "sources", "a scope's sources",
		"corecall", "recalls", "links", "wakeup", "lock"} {
		if !kinds[want] {
			t.Errorf("no file of kind %q beside the store: %v", want, names)
		}
	}
	// And what a backup is made from finds them all.
	listed := map[string]bool{}
	for _, f := range sidecar.Inventory(path, []string{"main"}) {
		listed[f.Name] = true
	}
	for _, name := range names {
		if !listed[name] {
			t.Errorf("%s is beside the store and not in its inventory", name)
		}
	}

	made := bkBackup(t, s, filepath.Join(tmp, "backup"), BackupOpts{})
	target := filepath.Join(tmp, "new", "chroma")
	bkMustRestore(t, made.Path, target, func(o *RestoreOpts) { o.EncryptionKey = encKey })
	copied := bkOpen(t, target, "main", smEverything)

	if before, after := bkExport(t, s), bkExport(t, copied); !reflect.DeepEqual(before, after) {
		t.Fatalf("the export differs:\n%s\n---\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
	if report := copied.Journal().Verify(); !report.OK {
		t.Errorf("the restored journal: %+v", report)
	}
	// Rows keep their scope, and a scope its sources.
	theirs := smScoped(t, copied, "alice")
	was := fkMust[[]Memory](t)(alice.ListRecent(ctx, 100, true, true))
	now := fkMust[[]Memory](t)(theirs.ListRecent(ctx, 100, true, true))
	if len(was) < 3 || len(now) != len(was) {
		t.Errorf("alice had %d memories and has %d", len(was), len(now))
	}
	for _, m := range now {
		if m.OwnerID != "alice" {
			t.Errorf("%s came back as %q's", m.ID, m.OwnerID)
		}
	}
	if left := fkMust[[]Memory](t)(smScoped(t, copied, "bob").ListRecent(ctx, 100, true, true)); len(left) != 0 {
		t.Errorf("the erased scope came back with %d memories", len(left))
	}
	sourcesOf := func(view *MemoryStore) []string {
		t.Helper()
		var out []string
		for _, src := range fkMust[[]SourceStatus](t)(view.ListSources("")) {
			out = append(out, src.Source)
		}
		return out
	}
	if got := sourcesOf(theirs); !reflect.DeepEqual(got, []string{"text:alice-log"}) {
		t.Errorf("alice's sources after the restore: %v", got)
	}
	if before, after := sourcesOf(s), sourcesOf(copied); !reflect.DeepEqual(before, after) || len(after) == 0 {
		t.Errorf("unscoped sources: %v, restored %v", before, after)
	}
	// Feedback, gaps and the link index.
	for _, id := range []string{a.ID, b.ID, hers.ID} {
		before, after := fkMust[Memory](t)(s.GetByID(ctx, id)), fkMust[Memory](t)(copied.GetByID(ctx, id))
		if before.FbAt == 0 || before.FbPos != after.FbPos || before.FbNeg != after.FbNeg || before.FbAt != after.FbAt {
			t.Errorf("%s: feedback %v/%v/%v came back as %v/%v/%v", id, before.FbPos, before.FbNeg, before.FbAt,
				after.FbPos, after.FbNeg, after.FbAt)
		}
	}
	if before, after := fkMust[GapStatus](t)(s.GapStatus(ctx)), fkMust[GapStatus](t)(copied.GapStatus(ctx)); !reflect.DeepEqual(before, after) ||
		after.Open < 2 || after.Resolved != 1 {
		t.Errorf("gaps: %+v, restored %+v", before, after)
	}
	before, after := fkMust[map[string]any](t)(s.LinksStatus(ctx)), fkMust[map[string]any](t)(copied.LinksStatus(ctx))
	if after["indexed"] != true || !reflect.DeepEqual(before, after) {
		t.Errorf("the link index: %v, restored %v", before, after)
	}
	back := fkMust[[]NeighborResult](t)(copied.Neighbors(ctx, b.ID, "", "in", 1))
	if len(back) != 1 || back[0].Memory.ID != a.ID {
		t.Errorf("the incoming link of %s after the restore: %+v", b.ID, back)
	}
	// What cannot be made again came along; what can was left behind.
	beside := bkContents(t, filepath.Dir(target))
	var receipts, recalls int
	for name := range beside {
		if strings.HasPrefix(name, "erasure-") {
			receipts++
		}
		if strings.HasPrefix(name, "recalls.") {
			recalls++
		}
	}
	if _, ok := beside["keycheck.json"]; !ok || receipts != 1 {
		t.Errorf("the key record or the erasure's receipt (%d) did not come along", receipts)
	}
	if recalls != 0 {
		t.Errorf("the recall log, which is of the moment, was restored")
	}
}

// An erasure reaches what the features that came after it keep: the question
// logged with feedback, what was drawn from use and the recall log on disk,
// a gap opened by a miss, and what a full store moved to the trash.
func TestErasureReachesWhatLaterFeaturesKeep(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := erStore(t, dir, func(c *StoreConfig) {
		c.FeedbackLogQueries, c.ImplicitFeedback, c.KeepRecallsOnDisk = true, true, true
		c.GapOnMiss = GapMiss
		c.MaxMemories, c.QuotaPolicy, c.QuotaHeadroom = 6, "lru", 0.5
	})
	bob := erWriteAsBob(t, s)
	alice := scView(t, s, erAlice)
	var ids []string
	for i := range 9 {
		m, _, _, err := alice.Remember(ctx, fmt.Sprintf("%s alice counts crate number %d", erCanary, i), RememberOpts{})
		erOK(t, err)
		ids = append(ids, m.ID)
	}
	evicted := 0
	for _, e := range fkMust[[]TrashEntry](t)(alice.TrashList()) {
		if e.Actor == "quota" {
			evicted++
		}
	}
	if evicted == 0 {
		t.Fatal("the cap moved nothing of alice's to the trash")
	}
	live := fkMust[[]Memory](t)(alice.ListRecent(ctx, 3, false, false))
	rated := []string{live[0].ID}
	_, err := alice.Feedback(ctx, rated, FeedbackWrong, FeedbackOpts{Query: erCanary + " which crate was it"})
	erOK(t, err)
	hits := fkMust[[]MemoryWithScore](t)(alice.Recall(ctx, erCanary+" crate number", 3, RecallOpts{}))
	alice.NoteRecalled(ctx, erCanary+" crate number", hits, RecallOpts{})
	if n, err := alice.NoteUse(ctx, []string{hits[0].ID}, "opened"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	alice.NoteRecall(ctx, erCanary+" where do the empty crates of last winter go", nil, false, false)
	if open := fkMust[[]Memory](t)(alice.GapList(ctx, "open", 10)); len(open) == 0 {
		t.Fatalf("%d gap(s) opened by a miss", len(open))
	}
	if _, err := os.Stat(RecallsPath(s.cfg.Path, s.cfg.Collection)); err != nil {
		t.Fatal(err)
	}
	for _, m := range fkMust[[]Memory](t)(alice.ListRecent(ctx, 100, true, true)) {
		ids = append(ids, m.ID)
	}
	if len(erLeft(t, dir, ids)) == 0 {
		t.Fatal("the value is on disk before the erasure")
	}

	receipt := erErase(t, s, erAlice)
	if left := erLeft(t, dir, ids); len(left) != 0 {
		t.Fatalf("still on disk: %v", left)
	}
	if all := pvEverythingUnder(t, dir); bytes.Contains(all, []byte(erCanary)) {
		t.Fatal("the scope is still in a file under the store directory")
	}
	fkEq(t, "complete", receipt["complete"], true)
	if receipt["trash"].(int) < evicted {
		t.Errorf("the receipt counts %v trash entries; the cap had moved %d", receipt["trash"], evicted)
	}
	fkEq(t, "what is left", erCount(t, s), 1)
	if _, err := s.GetByID(ctx, bob); err != nil {
		t.Fatal(err)
	}
	if left := fkMust[[]TrashEntry](t)(s.TrashList()); len(left) != 0 {
		t.Errorf("the trash still holds %d entries", len(left))
	}
	// A use of an erased memory is credited to nobody afterwards.
	if n, err := alice.NoteUse(ctx, []string{hits[0].ID}, "linked"); err != nil || n != 0 {
		t.Errorf("a use of an erased memory was credited: %d, %v", n, err)
	}
}

// The writes of the features that came after the gateway go through it too,
// and wait for whoever holds the store alone.
func TestLaterFeaturesWriteThroughTheGateway(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "store")
	backend, err := vector.NewChromem(dir, "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	spy := &gateSpy{Backend: backend, seen: map[string]bool{}}
	cfg := DefaultStoreConfig(dir, "test")
	cfg.Corecall, cfg.ImplicitFeedback, cfg.FeedbackLogQueries, cfg.AutoEntities = true, true, true, true
	cfg.GapOnMiss, cfg.GapThreshold = GapMiss, GapThreshold
	cfg.MaxMemories, cfg.QuotaPolicy, cfg.QuotaHeadroom = 40, "lru", 0.9
	cfg.Privacy = "redact"
	s, err := OpenMemoryStore(spy, &stubEmbedder{dim: 16}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	a, b := bkRemember(t, s, "the harbour office opens at nine"), bkRemember(t, s, "the ferry leaves at ten")
	gap, _, err := s.GapOpen(ctx, "when does the harbour office open", nil, nil)
	ok(err)
	_, err = s.GapResolve(ctx, gap.ID, a.ID)
	ok(err)
	_, _, err = s.GapOpen(ctx, "who runs the lighthouse", nil, nil)
	ok(err)
	bkRemember(t, s, "who runs the lighthouse") // closes the gap by itself, if it is near enough
	for range 3 {
		hits, err := s.Recall(ctx, "harbour office ferry", 3, RecallOpts{})
		ok(err)
		s.NoteRecalled(ctx, "harbour office ferry", hits, RecallOpts{})
	}
	s.NoteRecall(ctx, "what is the tide table of the northern quay", nil, false, false)
	_, err = s.NoteUse(ctx, []string{a.ID}, "opened")
	ok(err)
	_, err = s.NoteUse(ctx, []string{b.ID}, "forgotten")
	ok(err)
	s.NoteWrite(ctx, []string{b.ID})
	plan, err := s.PlanCorecallLinks(ctx, 1, 0, 0)
	ok(err)
	_, _, err = s.ApplyCorecallLinks(ctx, plan)
	ok(err)
	_, err = s.PruneCorecallLinks(ctx, true)
	ok(err)
	_, err = s.DistillTurns(ctx, dsTalk, dsLLM("the office moved to the east pier"), DistillOpts{Apply: true})
	ok(err)
	_, err = s.Ingest(ctx, bkNotes, IngestOpts{Source: "text:notes"})
	ok(err)
	_, err = s.ForgetSource(ctx, "text:notes", false, true)
	ok(err)
	alice := smScoped(t, s, "alice")
	hers := bkRemember(t, alice, "alice keeps her boat at the east pier")
	_, err = alice.Feedback(ctx, []string{hers.ID}, FeedbackHelpful, FeedbackOpts{Query: "where is the boat"})
	ok(err)
	_, err = alice.Nuke(ctx)
	ok(err)
	bkRemember(t, smScoped(t, s, "bob"), "bob's, erased below")
	_, err = s.EraseScope(ctx, Scope{OwnerID: "bob"}, EraseOpts{Apply: true})
	ok(err)
	for i := range 45 {
		bkRemember(t, s, fmt.Sprintf("crate number %d was counted", i))
	}
	evicted, err := s.Evict(ctx, nil)
	ok(err)
	if s.QuotaEvicted() == 0 && len(evicted) == 0 {
		t.Error("the cap evicted nothing: its writes were not looked at")
	}
	_, err = s.LinksReindex(ctx, false)
	ok(err)
	if len(spy.outside) != 0 {
		t.Errorf("writes made outside the gateway: %v", spy.outside)
	}

	// Each of them waits while the store is held alone.
	fresh := bkRemember(t, s, "the answer that came late")
	asked, _, err := s.GapOpen(ctx, "what came late", nil, nil)
	ok(err)
	type held struct {
		name  string
		write func()
	}
	for _, h := range []held{
		{"gap_open", func() { _, _, _ = s.GapOpen(ctx, "what is not known yet, asked while held", nil, nil) }},
		{"gap_resolve", func() { _, _ = s.GapResolve(ctx, asked.ID, fresh.ID) }},
		{"feedback", func() { _, _ = s.Feedback(ctx, []string{fresh.ID}, FeedbackHelpful, FeedbackOpts{}) }},
		{"distill", func() {
			_, _ = s.DistillTurns(ctx, dsTalk, dsLLM("the office moved again, to the west pier"), DistillOpts{Apply: true})
		}},
		{"a scoped write", func() { _, _, _, _ = alice.Remember(ctx, "alice, while the store is held", RememberOpts{}) }},
		{"evict", func() {
			to := 5
			_, _ = s.Evict(ctx, &to)
		}},
	} {
		name, write := h.name, h.write
		if !blockedByExclusive(t, s, write) {
			t.Errorf("%s did not wait for the holder of the whole store", name)
		}
	}
}
