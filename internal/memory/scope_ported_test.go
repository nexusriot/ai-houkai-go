package memory

import (
	"context"
	"errors"
	"testing"
)

// The tests of other features that work within a scope: they waited for
// Scoped to exist.

func scView(t *testing.T, s *MemoryStore, scope Scope) *MemoryStore {
	t.Helper()
	view, err := s.Scoped(scope)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func TestScopesKeepGapsApart(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0.6)
	alice, bob := scAs(t, s, "alice"), scAs(t, s, "bob")
	gap := gpAsk(t, alice, gpQuestion)
	fkEq(t, "bob's gaps", len(gpIDs(t, bob, "open")), 0)
	if _, opened, err := bob.GapOpen(ctx, gpQuestion, nil, nil); err != nil || !opened {
		t.Fatalf("bob asking the same = %v, %v", opened, err)
	}
	fkRemember(t, bob, gpAnswer, RememberOpts{})
	fkEq(t, "bob's resolved", gpStatus(t, bob).Resolved, 1)
	if _, err := bob.GapResolve(ctx, gap.ID, gap.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob resolving alice's gap = %v", err)
	}
	// Bob's answer is not alice's.
	fkEq(t, "alice's open gaps", gpIDs(t, alice, "open"), []string{gap.ID})
}

func TestAGapIsNotClosedByAnAnswerFromAWiderScope(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0.6)
	session := scView(t, s, Scope{OwnerID: "alice", SessionID: "s1"})
	gap := gpAsk(t, session, gpQuestion)
	fkRemember(t, scAs(t, s, "alice"), gpAnswer, RememberOpts{}) // alice, in no session: s1 cannot read it
	fkRemember(t, s, gpAnswer+" indeed", RememberOpts{})         // nobody's
	fkEq(t, "still open", gpIDs(t, session, "open"), []string{gap.ID})
	mine := fkRemember(t, session, gpAnswer+" still", RememberOpts{})
	fkEq(t, "closed by its own", fkMust[Memory](t)(session.GetByID(ctx, gap.ID)).SupersededBy, mine.ID)
}

func TestAGapOfANarrowerScopeIsNotClosedByAnUnscopedWrite(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0.6)
	mine := gpAsk(t, s, gpQuestion)
	theirs := gpAsk(t, scAs(t, s, "alice"), gpQuestion)
	answer := fkRemember(t, s, gpAnswer, RememberOpts{})
	fkEq(t, "the unscoped gap", fkMust[Memory](t)(s.GetByID(ctx, mine.ID)).SupersededBy, answer.ID)
	fkEq(t, "alice's gap", fkMust[Memory](t)(s.GetByID(ctx, theirs.ID)).SupersededBy, "")
}

func TestAMissOpensItsGapWithinTheScope(t *testing.T) {
	ctx := context.Background()
	s := gpMissing(t, nil)
	alice, bob := scAs(t, s, "alice"), scAs(t, s, "bob")
	alice.NoteRecall(ctx, gpQuestion, nil, false, false)
	gaps := fkMust[[]Memory](t)(alice.GapList(ctx, "open", 50))
	if len(gaps) != 1 || gaps[0].OwnerID != "alice" {
		t.Fatalf("alice's gaps = %+v", gaps)
	}
	fkEq(t, "bob's gaps", len(gpIDs(t, bob, "open")), 0)
}

func TestScopesDoNotShareWhatWasShown(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, nil)
	alice, bob := scAs(t, s, "alice"), scAs(t, s, "bob")
	mem := fkRemember(t, alice, "alice's note", RememberOpts{})
	alice.NoteRecall(ctx, "a question", []string{mem.ID}, false, false)
	fkEq(t, "bob opening it", imUse(t, bob, "opened", mem.ID), 0)
	bob.NoteRecall(ctx, "a question about", nil, false, false)
	fkEq(t, "signals", len(imSignals(t, s)), 0)
	fkEq(t, "alice opening it", imUse(t, alice, "opened", mem.ID), 1)
}

func TestWithinAScopeOnlyItsOwnMemoriesAreLinked(t *testing.T) {
	s := ccStore(t)
	alice, bob := scAs(t, s, "alice"), scAs(t, s, "bob")
	ccSeed(t, alice, 3)
	ccRecall(t, alice, 3, 3)
	fkEq(t, "bob's plan", len(ccDefaultPlan(t, bob).Links), 0)
	fkEq(t, "alice's plan", len(ccDefaultPlan(t, alice).Links), 3)
}

func TestDistillWithinAScope(t *testing.T) {
	ctx := context.Background()
	near := dsNear(t)
	fkRemember(t, scAs(t, near, "bob"), "The office is in Lisbon.", RememberOpts{})
	alice := scAs(t, near, "alice")
	plan := dsPlan(t, alice, dsLLM("The office has forty desks."), DistillOpts{})
	// Another owner's memory is not a target.
	fkEq(t, "actions", dsActions(plan), []string{"add"})
	result := dsApply(t, alice, plan)
	if len(result.IDs) != 1 {
		t.Fatalf("applied %+v", result)
	}
	fkEq(t, "scope", fkMust[Memory](t)(alice.GetByID(ctx, result.IDs[0])).Scope(), Scope{OwnerID: "alice"})
}

func TestCompactionOfANukeAndScopedRows(t *testing.T) {
	ctx := context.Background()
	s := cjOpen(t, t.TempDir(), "test", nil)
	alice, bob := scAs(t, s, "alice"), scAs(t, s, "bob")
	fkRemember(t, alice, "alice's", RememberOpts{})
	kept := fkRemember(t, bob, "bob's", RememberOpts{})
	if _, err := alice.Nuke(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompactJournal(ctx, CompactOpts{Before: nowFloat() + 1}); err != nil {
		t.Fatal(err)
	}
	state := fkMust[[]Memory](t)(s.StateAt(ctx, nowFloat()+1))
	if len(state) != 1 || state[0].ID != kept.ID {
		t.Errorf("state after the compaction = %+v", state)
	}
	fkEq(t, "alice's state", len(fkMust[[]Memory](t)(alice.StateAt(ctx, nowFloat()+1))), 0)
	fkEq(t, "bob's state", len(fkMust[[]Memory](t)(bob.StateAt(ctx, nowFloat()+1))), 1)
}

func TestAScanLooksWithinTheScope(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pvRemember(t, s, "write to "+pvEmail)
	fkEq(t, "scanned by nobody", fkMust[PIIReport](t)(scAs(t, s, "nobody").PIIScan(ctx, 50, nil)).Scanned, 0)
	fkEq(t, "scanned by all", fkMust[PIIReport](t)(s.PIIScan(ctx, 50, nil)).Scanned, 1)
}
