package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func fkAdd(t *testing.T, s *MemoryStore, name string, entities ...string) Memory {
	t.Helper()
	return fkRemember(t, s, "memory "+name, RememberOpts{Entities: entities})
}

func fkFill(t *testing.T, s *MemoryStore, n int) {
	t.Helper()
	for i := range n {
		fkAdd(t, s, fmt.Sprint("filler ", i), fmt.Sprint("Only", i))
	}
}

func fkPlan(t *testing.T, s *MemoryStore) LinkPlan {
	t.Helper()
	return fkMust[LinkPlan](t)(s.PlanAutolinks(context.Background(), AutolinkMaxLinks, AutolinkMaxPerMemory))
}

func fkApply(t *testing.T, s *MemoryStore, plan LinkPlan, force bool, applied, skipped int) {
	t.Helper()
	a, sk, err := s.ApplyAutolinks(context.Background(), plan, force)
	if err != nil {
		t.Fatal(err)
	}
	fkEq(t, "applied, skipped", [2]int{a, sk}, [2]int{applied, skipped})
}

func fkPairs(plan LinkPlan) map[linkPair]bool {
	out := map[linkPair]bool{}
	for _, l := range plan.Links {
		out[pairOf(l.Src, l.Dst)] = true
	}
	return out
}

func fkLinks(t *testing.T, s *MemoryStore) []linkPair {
	t.Helper()
	var out []linkPair
	for _, m := range fkMust[[]Memory](t)(s.ListRecent(context.Background(), 1000, true, true)) {
		for _, l := range m.Links {
			out = append(out, linkPair{m.ID, l.To})
		}
	}
	return out
}

func TestSharedNamesAreProposedWithTheEvidence(t *testing.T) {
	s := fkStore(t)
	a, b := fkAdd(t, s, "a", "Kestrel", "Hetzner"), fkAdd(t, s, "b", "kestrel", "Hetzner")
	fkFill(t, s, 6)
	before := fkJournal(t, s)
	plan := fkPlan(t, s)
	fkEq(t, "links", len(plan.Links), 1)
	l := plan.Links[0]
	fkEq(t, "direction", [2]string{l.Src, l.Dst}, [2]string{b.ID, a.ID})
	fkEq(t, "evidence", l.SharedEntities, []string{"Hetzner", "kestrel"})
	fkEq(t, "previews", [2]string{l.PreviewSrc, l.PreviewDst}, [2]string{"memory b", "memory a"})
	fkEq(t, "weight", l.Weight, 2.7726) // 2 ln(8/2)
	fkEq(t, "journal", fkJournal(t, s), before)
	fkEq(t, "links made", len(fkLinks(t, s)), 0)
}

func TestHowMuchEvidenceIsEnough(t *testing.T) {
	for _, c := range []struct {
		name             string
		sharing, fillers int
		names            []string
		want             int
	}{
		{"one common name", 5, 100, []string{"Kestrel"}, 0},
		{"one rare name", 2, 5, []string{"Kestrel"}, 1},
		{"names that are everywhere", 20, 0, []string{"Kestrel", "Hetzner"}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := fkStore(t)
			for i := range c.sharing {
				fkAdd(t, s, fmt.Sprint("m", i), c.names...)
			}
			fkFill(t, s, c.fillers)
			fkEq(t, "links", len(fkPlan(t, s).Links), c.want)
		})
	}
}

func TestIneligiblePairsAreLeftOut(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	a, b := fkAdd(t, s, "a", "One", "Two"), fkAdd(t, s, "b", "One", "Two")
	c, d := fkAdd(t, s, "c", "Three", "Four"), fkAdd(t, s, "d", "Three", "Four")
	soon := nowFloat() + 0.01
	fkAdd(t, s, "e", "Five", "Six")
	fkRemember(t, s, "memory f", RememberOpts{Entities: []string{"Five", "Six"}, ExpiresAt: &soon})
	if err := errors.Join(s.Link(ctx, b.ID, a.ID, "refines"), s.Supersede(ctx, c.ID, d.ID)); err != nil {
		t.Fatal(err)
	}
	fkFill(t, s, 6)
	time.Sleep(20 * time.Millisecond)
	fkEq(t, "links", fkPlan(t, s).Links, []LinkProposal{})
}

func TestTheLinkBudgetHoldsAcrossCycles(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	for i := range 8 {
		fkAdd(t, s, fmt.Sprint("m", i), "One", "Two")
	}
	fkFill(t, s, 20)
	for range 4 {
		plan := fkMust[LinkPlan](t)(s.PlanAutolinks(ctx, AutolinkMaxLinks, 2))
		fkApply(t, s, plan, false, len(plan.Links), 0)
	}
	degree, most := map[string]int{}, 0
	for _, p := range fkLinks(t, s) {
		for _, id := range p {
			degree[id]++
			most = max(most, degree[id])
		}
	}
	fkEq(t, "highest degree", most, 2)
	fkEq(t, "left", len(fkMust[LinkPlan](t)(s.PlanAutolinks(ctx, AutolinkMaxLinks, 2)).Links), 0)
}

func TestEveryMemoryIsConnectedBeforeAnyGetsMore(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	// Four share strong evidence; two others share a weaker pair.
	for i := range 4 {
		fkAdd(t, s, fmt.Sprint("strong ", i), "One", "Two", "Three")
	}
	x, y := fkAdd(t, s, "x", "Rare"), fkAdd(t, s, "y", "Rare")
	fkFill(t, s, 20)
	plan := fkMust[LinkPlan](t)(s.PlanAutolinks(ctx, 3, AutolinkMaxPerMemory))
	fkEq(t, "links", len(plan.Links), 3)
	if !fkPairs(plan)[pairOf(x.ID, y.ID)] {
		t.Error("the weaker pair was left out")
	}
	fkEq(t, "links of none", len(fkMust[LinkPlan](t)(s.PlanAutolinks(ctx, 0, 3)).Links), 0)
	_, err := s.PlanAutolinks(ctx, -1, 3)
	fkInvalid(t, err, "max_links")
}

func TestAppliedLinksAreAttributedAndUndoneOneByOne(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	for name, about := range map[string][]string{"a": {"One", "Two"}, "b": {"One", "Two"},
		"c": {"Three", "Four"}, "d": {"Three", "Four"}} {
		fkAdd(t, s, name, about...)
	}
	fkFill(t, s, 6)
	plan := fkPlan(t, s)
	fkApply(t, s, plan, false, 2, 0)
	entries := fkMust[[]JournalEntry](t)(s.Journal().Read(ReadOpts{Op: "link"}))
	fkEq(t, "actors", []string{entries[0].Actor, entries[1].Actor}, []string{"autolink", "autolink"})
	fkEq(t, "undone", fkMust[bool](t)(s.Undo(ctx, entries[0])), true)
	fkEq(t, "links", len(fkLinks(t, s)), 1)
	fkApply(t, s, plan, true, 1, 1)
}

func TestAStaleLinkPlanIsRefused(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	a := fkAdd(t, s, "a", "One", "Two")
	fkAdd(t, s, "b", "One", "Two")
	fkFill(t, s, 6)
	plan := fkRoundTrip(t, fkPlan(t, s))
	fkMust[bool](t)(s.Forget(ctx, a.ID))
	_, _, err := s.ApplyAutolinks(ctx, plan, false)
	var stale *StalePlanError
	if !errors.As(err, &stale) {
		t.Fatalf("err = %v, want a stale plan", err)
	}
	fkApply(t, s, plan, true, 0, 1)
}

func TestSomethingElseIsNotALinkPlan(t *testing.T) {
	s := fkStore(t)
	for _, raw := range []string{`{}`, `{"kind": "topics", "links": []}`, `{"kind": "autolinks"}`,
		`{"kind": "autolinks", "links": [{"src": "x"}]}`} {
		var plan LinkPlan
		if err := json.Unmarshal([]byte(raw), &plan); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.ApplyAutolinks(context.Background(), plan, true)
		fkInvalid(t, err, "plan")
	}
}

func TestPruningTouchesOnlyLinksMadeHere(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	a, b := fkAdd(t, s, "a", "One", "Two"), fkAdd(t, s, "b", "One", "Two")
	c := fkAdd(t, s, "c", "Other")
	fkFill(t, s, 6)
	fkApply(t, s, fkPlan(t, s), false, 1, 0)
	if err := s.Link(ctx, a.ID, c.ID, RelRelated); err != nil {
		t.Fatal(err)
	}
	prune := func(apply bool, stale, removed, kept int) {
		t.Helper()
		got := fkMust[AutolinkPrune](t)(s.PruneAutolinks(ctx, apply))
		fkEq(t, "stale, removed, kept", [3]int{len(got.Stale), got.Removed, got.Kept}, [3]int{stale, removed, kept})
	}
	prune(false, 0, 0, 1)
	fkMust[Memory](t)(s.Edit(ctx, a.ID, EditOpts{Entities: []string{"Changed"}}))
	prune(false, 1, 0, 0)
	fkEq(t, "links", len(fkLinks(t, s)), 2)
	prune(true, 1, 1, 0)
	fkEq(t, "links", fkLinks(t, s), []linkPair{{a.ID, c.ID}})
	fkEq(t, "links of b", len(fkGet(t, s, b.ID).Links), 0)
}

func TestLosingTheRecordLeavesTheLinks(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	a, b := fkAdd(t, s, "a", "One", "Two"), fkAdd(t, s, "b", "One", "Two")
	fkFill(t, s, 6)
	fkApply(t, s, fkPlan(t, s), false, 1, 0)
	if err := os.Remove(AutolinksPath(s.cfg.Path, s.cfg.Collection)); err != nil {
		t.Fatal(err)
	}
	fkMust[Memory](t)(s.Edit(ctx, a.ID, EditOpts{Entities: []string{}}))
	fkEq(t, "pruned", fkMust[AutolinkPrune](t)(s.PruneAutolinks(ctx, true)), AutolinkPrune{Stale: []AutolinkEdge{}})
	fkEq(t, "links", fkLinks(t, s), []linkPair{{b.ID, a.ID}})
}
