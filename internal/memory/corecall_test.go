package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
)

// Links proposed from which memories are recalled together.

func ccOpen(t *testing.T, dir string, on bool) *MemoryStore {
	t.Helper()
	return dsOpen(t, dir, func(c *StoreConfig) { c.Corecall = on })
}

func ccStore(t *testing.T) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return ccOpen(t, t.TempDir(), true)
}

func ccSeed(t *testing.T, s *MemoryStore, n int) []Memory {
	t.Helper()
	out := make([]Memory, n)
	for i := range out {
		out[i] = fkRemember(t, s, fmt.Sprintf("memory number %d about topic %d", i, i), RememberOpts{})
		time.Sleep(time.Millisecond)
	}
	return out
}

func ccRecall(t *testing.T, s *MemoryStore, times, k int) {
	t.Helper()
	for range times {
		if _, err := s.Recall(context.Background(), "memory", k, RecallOpts{}); err != nil {
			t.Fatal(err)
		}
	}
}

func ccStats(t *testing.T, s *MemoryStore) CorecallStats {
	t.Helper()
	return fkMust[CorecallStats](t)(s.CorecallStats(context.Background()))
}

func ccPlan(t *testing.T, s *MemoryStore, minCount, maxLinks, maxPerMemory int) LinkPlan {
	t.Helper()
	return fkMust[LinkPlan](t)(s.PlanCorecallLinks(context.Background(), minCount, maxLinks, maxPerMemory))
}

func ccDefaultPlan(t *testing.T, s *MemoryStore) LinkPlan {
	t.Helper()
	return ccPlan(t, s, CorecallMinCount, AutolinkMaxLinks, AutolinkMaxPerMemory)
}

func ccApply(t *testing.T, s *MemoryStore, plan LinkPlan, applied, skipped int) {
	t.Helper()
	a, sk, err := s.ApplyCorecallLinks(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	fkEq(t, "applied, skipped", [2]int{a, sk}, [2]int{applied, skipped})
}

func ccPrune(t *testing.T, s *MemoryStore, corecall, apply bool) AutolinkPrune {
	t.Helper()
	if corecall {
		return fkMust[AutolinkPrune](t)(s.PruneCorecallLinks(context.Background(), apply))
	}
	return fkMust[AutolinkPrune](t)(s.PruneAutolinks(context.Background(), apply))
}

type ccSaved struct {
	Recalls int            `json:"recalls"`
	Seen    map[string]int `json:"seen"`
	Pairs   map[string]int `json:"pairs"`
}

func ccFile(t *testing.T, s *MemoryStore) ccSaved {
	t.Helper()
	var saved ccSaved
	raw := fkMust[[]byte](t)(os.ReadFile(CorecallPath(s.cfg.Path, s.cfg.Collection)))
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestCorecallIsOffByDefaultAndNothingIsWritten(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := ccOpen(t, t.TempDir(), false)
	ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	if _, err := os.Stat(CorecallPath(s.cfg.Path, s.cfg.Collection)); !os.IsNotExist(err) {
		t.Fatalf("the sidecar exists: %v", err)
	}
	fkEq(t, "links", len(ccDefaultPlan(t, s).Links), 0)
	fkEq(t, "stats", ccStats(t, s), CorecallStats{})
	if err := s.FlushCorecall(); err != nil {
		t.Fatal(err)
	}
}

func TestRecallsCountPairs(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	ccRecall(t, s, 4, 3)
	fkEq(t, "stats", ccStats(t, s), CorecallStats{Enabled: true, Recalls: 4, Pairs: 3})
	saved := ccFile(t, s)
	fkEq(t, "pairs, seen", [2]int{len(saved.Pairs), len(saved.Seen)}, [2]int{3, 3})
	for _, n := range saved.Pairs {
		fkEq(t, "pair count", n, 4)
	}
	for _, n := range saved.Seen {
		fkEq(t, "seen count", n, 4)
	}
	info := fkMust[os.FileInfo](t)(os.Stat(CorecallPath(s.cfg.Path, s.cfg.Collection)))
	fkEq(t, "mode", info.Mode().Perm(), os.FileMode(0o600))
}

func TestARecallThatDoesNotTouchIsNotCounted(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	for range 3 {
		if _, err := s.Recall(context.Background(), "memory", 3, RecallOpts{NoTouch: true}); err != nil {
			t.Fatal(err)
		}
	}
	fkEq(t, "recalls", ccStats(t, s).Recalls, 0)
}

func TestOneResultIsNoPair(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 1)
	ccRecall(t, s, 3, 3)
	fkEq(t, "stats", ccStats(t, s), CorecallStats{Enabled: true})
}

func TestOnlyTheBestFewOfARecallCount(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, corecallTop+3)
	ccRecall(t, s, 1, corecallTop+3)
	fkEq(t, "pairs", ccStats(t, s).Pairs, corecallTop*(corecallTop-1)/2)
}

func TestSourceCardsAreNotCounted(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	card := fkRemember(t, s, "memory index of a source", RememberOpts{Tags: []string{cards.Tag}})
	ccRecall(t, s, 1, 10)
	saved := ccFile(t, s)
	fkEq(t, "seen", len(saved.Seen), 3)
	if _, counted := saved.Seen[card.ID]; counted {
		t.Fatal("a card was counted")
	}
}

func TestCountsSurviveARestartAndAddUp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	s := ccOpen(t, dir, true)
	ccSeed(t, s, 3)
	s.corecall.flushed = time.Now() // hold them in memory, as a long-lived process does
	ccRecall(t, s, 2, 3)
	if _, err := os.Stat(CorecallPath(s.cfg.Path, s.cfg.Collection)); !os.IsNotExist(err) {
		t.Fatalf("written before the interval was over: %v", err)
	}
	if err := s.FlushCorecall(); err != nil { // as it stops
		t.Fatal(err)
	}
	again := ccOpen(t, dir, true)
	ccRecall(t, again, 2, 3)
	fkEq(t, "recalls", ccStats(t, again).Recalls, 4)
}

func TestTheLeastSeenPairsAreForgottenFirst(t *testing.T) {
	s := ccStore(t)
	pairs := map[string]int{}
	for i := range corecallMaxPairs {
		pairs[fmt.Sprintf("a%05d|b%05d", i, i)] = 1
	}
	raw, _ := json.Marshal(map[string]any{"v": 1, "recalls": 9, "seen": map[string]int{}, "pairs": pairs})
	if err := os.WriteFile(CorecallPath(s.cfg.Path, s.cfg.Collection), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ccSeed(t, s, 3)
	s.corecall.flushed = time.Now() // hold both recalls in memory
	ccRecall(t, s, 2, 3)
	ccStats(t, s) // writes them
	saved := ccFile(t, s)
	twice := 0
	for _, n := range saved.Pairs {
		if n == 2 {
			twice++
		}
	}
	fkEq(t, "pairs kept, seen twice", [2]int{len(saved.Pairs), twice}, [2]int{corecallMaxPairs, 3})
	fkEq(t, "recalls", saved.Recalls, 11)
}

func TestADamagedCorecallSidecarIsStartedAgain(t *testing.T) {
	s := ccStore(t)
	if err := os.WriteFile(CorecallPath(s.cfg.Path, s.cfg.Collection), []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	fkEq(t, "recalls", ccStats(t, s).Recalls, 3)
}

func TestAReadOnlyStoreCountsNothing(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	s.EnterReadOnly()
	ccRecall(t, s, 3, 3)
	fkEq(t, "links", len(ccDefaultPlan(t, s).Links), 0)
	if _, err := os.Stat(CorecallPath(s.cfg.Path, s.cfg.Collection)); !os.IsNotExist(err) {
		t.Fatalf("the sidecar exists: %v", err)
	}
}

func TestPairsSeenOftenEnoughAreProposed(t *testing.T) {
	s := ccStore(t)
	mems := ccSeed(t, s, 3)
	ccRecall(t, s, 2, 3)
	fkEq(t, "links after two recalls", len(ccDefaultPlan(t, s).Links), 0)
	before := fkJournal(t, s)
	ccRecall(t, s, 1, 3)
	plan := ccDefaultPlan(t, s)
	fkEq(t, "kind", plan.Kind, "corecall")
	fkEq(t, "recalls", *plan.Recalls, 3)
	fkEq(t, "links", len(plan.Links), 3)
	l := plan.Links[0]
	fkEq(t, "count, weight", [2]any{l.Count, l.Weight}, [2]any{3, 1.0})
	ids := map[string]bool{}
	for _, m := range mems {
		ids[m.ID] = true
		fkEq(t, "a plan writes nothing", len(fkGet(t, s, m.ID).Links), 0)
	}
	if !ids[l.Src] || !ids[l.Dst] || l.PreviewSrc[:13] != "memory number" {
		t.Fatalf("link = %+v", l)
	}
	if fkGet(t, s, l.Src).CreatedAt < fkGet(t, s, l.Dst).CreatedAt {
		t.Fatal("the later memory should point back at the earlier one")
	}
	// Nothing but the recalls' own access counts was journaled.
	for _, e := range fkJournal(t, s)[len(before):] {
		if e.Op == "link" {
			t.Fatal("a plan made a link")
		}
	}
	// As a file or a response carries it.
	raw, _ := json.Marshal(plan)
	var wire map[string]any
	_ = json.Unmarshal(raw, &wire)
	if _, has := wire["fingerprint"]; has || wire["recalls"] != 3.0 {
		t.Fatalf("plan = %s", raw)
	}
	first := wire["links"].([]any)[0].(map[string]any)
	if _, has := first["shared_entities"]; has || first["count"] != 3.0 {
		t.Fatalf("link = %v", first)
	}
}

func TestCorecallMinCountAndCaps(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 4)
	ccRecall(t, s, 2, 4)
	fkEq(t, "all", len(ccPlan(t, s, 2, AutolinkMaxLinks, AutolinkMaxPerMemory).Links), 6)
	fkEq(t, "max_links", len(ccPlan(t, s, 2, 2, AutolinkMaxPerMemory).Links), 2)
	capped := ccPlan(t, s, 2, AutolinkMaxLinks, 1).Links
	ends := map[string]bool{}
	for _, l := range capped {
		ends[l.Src], ends[l.Dst] = true, true
	}
	fkEq(t, "one each", [2]int{len(capped), len(ends)}, [2]int{2, 4})
	fkEq(t, "none each", len(ccPlan(t, s, 2, AutolinkMaxLinks, 0).Links), 0)
	fkEq(t, "the same twice", ccPlan(t, s, 2, AutolinkMaxLinks, AutolinkMaxPerMemory),
		ccPlan(t, s, 2, AutolinkMaxLinks, AutolinkMaxPerMemory))
}

func TestCorecallBadArguments(t *testing.T) {
	s, ctx := ccStore(t), context.Background()
	for _, args := range [][3]int{{0, 1, 1}, {1, -1, 1}, {1, 1, -1}} {
		_, err := s.PlanCorecallLinks(ctx, args[0], args[1], args[2])
		fkInvalid(t, err, "min_count")
	}
	_, err := s.SuggestLinks(ctx, "vibes", 3, 10, 3)
	fkInvalid(t, err, "basis")
	fkEq(t, "by names", fkMust[LinkPlan](t)(s.SuggestLinks(ctx, "", 3, 10, 3)).Kind, "autolinks")
	fkEq(t, "by use", fkMust[LinkPlan](t)(s.SuggestLinks(ctx, "corecall", 3, 10, 3)).Kind, "corecall")
}

func TestPairsAlreadyLinkedByAnyoneAreLeftOut(t *testing.T) {
	s := ccStore(t)
	mems := ccSeed(t, s, 3)
	if err := s.Link(context.Background(), mems[1].ID, mems[0].ID, "refines"); err != nil {
		t.Fatal(err)
	}
	ccRecall(t, s, 3, 3)
	pairs := fkPairs(ccDefaultPlan(t, s))
	if pairs[pairOf(mems[0].ID, mems[1].ID)] || len(pairs) != 2 {
		t.Fatalf("pairs = %v", pairs)
	}
}

func TestMemoriesThatAreGoneOrSupersededAreLeftOut(t *testing.T) {
	s, ctx := ccStore(t), context.Background()
	mems := ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	if _, err := s.Forget(ctx, mems[0].ID); err != nil {
		t.Fatal(err)
	}
	d := fkRemember(t, s, "a replacement", RememberOpts{})
	if err := s.Supersede(ctx, mems[1].ID, d.ID); err != nil {
		t.Fatal(err)
	}
	fkEq(t, "links", len(ccDefaultPlan(t, s).Links), 0)
}

func TestApplyLinksAndRecordsWhereTheyCameFrom(t *testing.T) {
	s := ccStore(t)
	mems := ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	ccApply(t, s, fkRoundTrip(t, ccDefaultPlan(t, s)), 3, 0)
	links := 0
	for _, m := range mems {
		got := fkGet(t, s, m.ID)
		fkEq(t, "tags are not touched", len(got.Tags), 0)
		for _, l := range got.Links {
			fkEq(t, "rel", l.Rel, "related")
			links++
		}
	}
	fkEq(t, "links", links, 3)
	var saved struct {
		Edges []map[string]any `json:"edges"`
	}
	raw := fkMust[[]byte](t)(os.ReadFile(AutolinksPath(s.cfg.Path, s.cfg.Collection)))
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	fkEq(t, "edges", len(saved.Edges), 3)
	for _, e := range saved.Edges {
		fkEq(t, "origin, count", [2]any{e["origin"], e["count"]}, [2]any{"corecall", 3.0})
		if _, has := e["shared"]; has {
			t.Fatal("a link from use shares no names")
		}
	}
	entries := fkJournal(t, s)
	last := entries[len(entries)-1]
	fkEq(t, "journal", [2]string{last.Op, last.Actor}, [2]string{"link", "corecall"})
	fkEq(t, "links counted", ccStats(t, s).Links, 3)
}

func TestApplyingACorecallPlanTwiceAddsNothing(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	plan := ccDefaultPlan(t, s)
	ccApply(t, s, plan, 3, 0)
	entries := len(fkJournal(t, s))
	ccApply(t, s, plan, 0, 3)
	fkEq(t, "journal", len(fkJournal(t, s)), entries)
	fkEq(t, "nothing left to propose", len(ccDefaultPlan(t, s).Links), 0)
}

func TestAnEditedCorecallPlanAppliesWhatIsLeft(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	plan := ccDefaultPlan(t, s)
	plan.Links = plan.Links[:1]
	ccApply(t, s, plan, 1, 0)
}

func TestTheTwoKindsOfPlanAreNotInterchangeable(t *testing.T) {
	s, ctx := ccStore(t), context.Background()
	ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	byUse, byName := ccDefaultPlan(t, s), fkPlan(t, s)
	_, _, err := s.ApplyAutolinks(ctx, byUse, true)
	fkInvalid(t, err, "not a plan")
	_, _, err = s.ApplyCorecallLinks(ctx, byName)
	fkInvalid(t, err, "not a plan")
	for _, bad := range []LinkPlan{{}, {Kind: "corecall"}, {Kind: "corecall", Links: []LinkProposal{{Dst: "b"}}}} {
		_, _, err = s.ApplyCorecallLinks(ctx, bad)
		fkInvalid(t, err, "not a plan")
	}
	// Either kind goes where it belongs.
	applied, _, err := s.ApplyLinkPlan(ctx, byUse, false)
	if err != nil || applied != 3 {
		t.Fatalf("applied = %d, %v", applied, err)
	}
	if _, _, err := s.ApplyLinkPlan(ctx, byName, false); err != nil {
		t.Fatal(err)
	}
}

func TestPruneRemovesExactlyTheseLinks(t *testing.T) {
	s, ctx := ccStore(t), context.Background()
	mems := ccSeed(t, s, 3)
	mine := fkRemember(t, s, "a note of my own", RememberOpts{})
	if err := s.Link(ctx, mine.ID, mems[0].ID, "related"); err != nil {
		t.Fatal(err)
	}
	ccRecall(t, s, 3, 3)
	ccApply(t, s, ccDefaultPlan(t, s), 3, 0)
	derived := ccStats(t, s).Links
	fkEq(t, "derived", derived, 3)
	byName := ccPrune(t, s, false, true)
	fkEq(t, "the name-based prune leaves them alone", [3]int{len(byName.Stale), byName.Removed, byName.Kept}, [3]int{0, 0, 3})
	dry := ccPrune(t, s, true, false)
	fkEq(t, "dry run", [2]int{len(dry.Stale), dry.Removed}, [2]int{derived, 0})
	fkEq(t, "count", dry.Stale[0].Count, 3)
	fkEq(t, "still there", ccStats(t, s).Links, derived)
	fkEq(t, "removed", ccPrune(t, s, true, true).Removed, derived)
	fkEq(t, "gone", ccStats(t, s).Links, 0)
	fkEq(t, "a link made by hand stays", fkGet(t, s, mine.ID).Links, []Link{{To: mems[0].ID, Rel: "related"}})
	entries := fkJournal(t, s)
	last := entries[len(entries)-1]
	fkEq(t, "journal", [2]string{last.Op, last.Actor}, [2]string{"unlink", "corecall"})
}

func TestALinkRemovedByHandIsNoLongerCountedAsDerived(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	plan := ccDefaultPlan(t, s)
	ccApply(t, s, plan, 3, 0)
	if _, err := s.Unlink(context.Background(), plan.Links[0].Src, plan.Links[0].Dst, ""); err != nil {
		t.Fatal(err)
	}
	fkEq(t, "links", ccStats(t, s).Links, 2)
}

func TestTheBudgetPerMemoryCountsTheLinksAlreadyMadeFromUse(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	ccRecall(t, s, 3, 3)
	ccApply(t, s, ccPlan(t, s, CorecallMinCount, AutolinkMaxLinks, 1), 1, 0)
	fkEq(t, "links", ccStats(t, s).Links, 1)
	fkEq(t, "nothing more", len(ccPlan(t, s, CorecallMinCount, AutolinkMaxLinks, 1).Links), 0)
}

func TestCountingNeverFailsTheRecall(t *testing.T) {
	s := ccStore(t)
	ccSeed(t, s, 3)
	// A directory where the sidecar belongs: it can be neither read nor written.
	if err := os.Mkdir(CorecallPath(s.cfg.Path, s.cfg.Collection), 0o700); err != nil {
		t.Fatal(err)
	}
	found, err := s.Recall(context.Background(), "memory", 3, RecallOpts{})
	if err != nil || len(found) != 3 {
		t.Fatalf("recall = %d results, %v", len(found), err)
	}
}
