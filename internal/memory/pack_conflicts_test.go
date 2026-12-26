package memory

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// RecallPack with SurfaceConflicts: say so when packed memories disagree.

// pcStore is a store where every pair counts as close enough, so the wording
// alone decides.
func pcStore(t *testing.T) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return dsOpen(t, t.TempDir(), func(c *StoreConfig) { c.ConflictThreshold = -1 })
}

func pcSeed(t *testing.T, s *MemoryStore) (old, new Memory) {
	t.Helper()
	old = fkRemember(t, s, "We deploy on Fridays.", RememberOpts{Tags: []string{"deploy"}})
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{Tags: []string{"office"}})
	time.Sleep(2 * time.Millisecond)
	new = fkRemember(t, s, "We do not deploy on Fridays.", RememberOpts{Tags: []string{"deploy"}})
	return old, new
}

func pcPack(t *testing.T, s *MemoryStore, query string, o PackOpts) PackResult {
	t.Helper()
	if o.TokenBudget == 0 {
		o.TokenBudget = DefaultTokenBudget
	}
	o.NoTouch = true
	return fkMust[PackResult](t)(s.RecallPack(context.Background(), query, o))
}

func pcLastLine(text string) string {
	lines := strings.Split(text, "\n")
	return lines[len(lines)-1]
}

func TestConflictsAreOffByDefaultAndThenNothingIsReported(t *testing.T) {
	s := pcStore(t)
	pcSeed(t, s)
	pack := pcPack(t, s, "deploy", PackOpts{})
	if pack.Conflicts != nil || len(pack.ConflictInfo()) != 0 || strings.Contains(pack.Text, "(conflict)") {
		t.Fatalf("conflicts reported without being asked for: %+v", pack.ConflictInfo())
	}
}

func TestAContradictionIsSaidInTheBlock(t *testing.T) {
	s := pcStore(t)
	old, new := pcSeed(t, s)
	plain := pcPack(t, s, "deploy", PackOpts{})
	pack := pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true})
	fkEq(t, "the same memories in the same order", pack.IDs(), plain.IDs())
	for i := range pack.Items {
		fkEq(t, "tokens", pack.Items[i].Tokens, plain.Items[i].Tokens)
	}
	fkEq(t, "conflicts", len(pack.Conflicts), 1)
	c := pack.Conflicts[0]
	if pairOf(c.A.ID, c.B.ID) != pairOf(old.ID, new.ID) {
		t.Fatalf("conflict between %s and %s", c.A.ID, c.B.ID)
	}
	fkEq(t, "kind", [2]string{string(c.Kind), c.Reason}, [2]string{"contradiction", "negation_diff"})
	note := pcLastLine(pack.Text)
	for _, part := range []string{`- (conflict) "`, "contradict each other", "We deploy on Fridays.", "We do not deploy on Fridays."} {
		if !strings.Contains(note, part) {
			t.Fatalf("note = %q, want %q in it", note, part)
		}
	}
	if !strings.HasPrefix(pack.Text, plain.Text) {
		t.Fatal("the note is added after the memories")
	}
	fkEq(t, "noted", pack.ConflictsNoted, 1)
	// The note is paid for from the budget.
	fkEq(t, "used", pack.UsedTokens, plain.UsedTokens+EstimateTokens(note))
	if pack.UsedTokens > pack.Budget {
		t.Fatal("over budget")
	}
	info := pack.ConflictInfo()
	fkEq(t, "noted in the response", info["conflicts_noted"], 1)
	listed := info["conflicts"].([]map[string]any)
	fkEq(t, "listed", [3]any{listed[0]["a"], listed[0]["b"], listed[0]["reason"]}, [3]any{c.A.ID, c.B.ID, "negation_diff"})
}

func TestANoteThatDoesNotFitIsLeftOutAndNothingIsDroppedForIt(t *testing.T) {
	s := pcStore(t)
	pcSeed(t, s)
	plain := pcPack(t, s, "deploy", PackOpts{})
	tight := pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true, TokenBudget: plain.UsedTokens + 3})
	fkEq(t, "ids", tight.IDs(), plain.IDs())
	fkEq(t, "text", tight.Text, plain.Text)
	fkEq(t, "found, noted", [2]int{len(tight.Conflicts), tight.ConflictsNoted}, [2]int{1, 0})
	fkEq(t, "used", tight.UsedTokens, plain.UsedTokens)
}

func TestTheBudgetHoldsWithAnExactCounter(t *testing.T) {
	s := pcStore(t)
	pcSeed(t, s)
	for budget := 1; budget < 80; budget += 3 {
		pack := pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true, TokenBudget: budget,
			TokenCounter: utf8.RuneCountInString})
		if pack.UsedTokens > budget {
			t.Fatalf("budget %d: used %d", budget, pack.UsedTokens)
		}
		sum := 0
		if _, body, ok := strings.Cut(pack.Text, "\n"); ok {
			for _, line := range strings.Split(body, "\n") {
				sum += utf8.RuneCountInString(line)
			}
		}
		fkEq(t, "the lines add up to what was used", sum, pack.UsedTokens)
	}
}

func TestWhichOneIsNewer(t *testing.T) {
	s, ctx := pcStore(t), context.Background()
	old, new := pcSeed(t, s)
	pack := pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true})
	want := "the first is newer"
	if pack.Conflicts[0].B.ID == new.ID {
		want = "the second is newer"
	}
	if !strings.Contains(pack.Text, want) {
		t.Fatalf("text = %q, want %q", pack.Text, want)
	}
	// Valid time, when a memory has one, is the time that counts.
	from, until := nowFloat()+60, nowFloat()+3600
	if _, err := s.Edit(ctx, old.ID, EditOpts{ValidFrom: &from, ValidUntil: &until}); err != nil {
		t.Fatal(err)
	}
	later := pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true, AsOf: nowFloat() + 120})
	fkEq(t, "conflicts", len(later.Conflicts), 1)
	want = "the first is newer"
	if later.Conflicts[0].B.ID == old.ID {
		want = "the second is newer"
	}
	if !strings.Contains(later.Text, want) {
		t.Fatalf("text = %q, want %q", later.Text, want)
	}
}

func TestAgreeingMemoriesGetNoNote(t *testing.T) {
	s := pcStore(t)
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	fkRemember(t, s, "The office has forty desks.", RememberOpts{})
	pack := pcPack(t, s, "office", PackOpts{SurfaceConflicts: true})
	if pack.Conflicts == nil || len(pack.Conflicts) != 0 || pack.ConflictsNoted != 0 {
		t.Fatalf("conflicts = %v", pack.Conflicts)
	}
	fkEq(t, "text", pack.Text, pcPack(t, s, "office", PackOpts{}).Text)
	info := pack.ConflictInfo()
	fkEq(t, "info", [2]any{len(info["conflicts"].([]map[string]any)), info["conflicts_noted"]}, [2]any{0, 0})
}

func TestMemoriesThatAreNotAlikeDoNotConflict(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := dsOpen(t, t.TempDir(), nil) // the usual threshold
	fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	fkRemember(t, s, "The cat does not like rain.", RememberOpts{})
	pack := pcPack(t, s, "x", PackOpts{SurfaceConflicts: true})
	fkEq(t, "packed", len(pack.Items), 2)
	fkEq(t, "conflicts", len(pack.Conflicts), 0)
}

func TestOtherTypesAndOtherTagsDoNotConflict(t *testing.T) {
	s := pcStore(t)
	fkRemember(t, s, "We deploy on Fridays.", RememberOpts{Tags: []string{"a"}})
	fkRemember(t, s, "We do not deploy on Fridays.", RememberOpts{Tags: []string{"b"}})
	fkRemember(t, s, "We never deploy on Fridays.", RememberOpts{Type: Procedural})
	pack := pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true})
	fkEq(t, "packed", len(pack.Items), 3)
	fkEq(t, "conflicts", len(pack.Conflicts), 0)
}

func TestALongMemoryIsQuotedShort(t *testing.T) {
	s := pcStore(t)
	fkRemember(t, s, "We deploy on Fridays "+strings.Repeat("and so on ", 60), RememberOpts{})
	fkRemember(t, s, "We do not deploy on Fridays.", RememberOpts{})
	note := pcLastLine(pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true}).Text)
	if !strings.Contains(note, "…") || utf8.RuneCountInString(note) >= 260 {
		t.Fatalf("note = %q", note)
	}
	fkEq(t, "a quote keeps its own quotes", noteQuote(`say "no"  twice`), `say "no" twice`)
}

func TestTheNoteIsInsideTheFence(t *testing.T) {
	s := pcStore(t)
	pcSeed(t, s)
	lines := strings.Split(pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true, Fence: true}).Text, "\n")
	if !strings.Contains(lines[len(lines)-2], "(conflict)") || !strings.HasPrefix(lines[len(lines)-1], "</") {
		t.Fatalf("last lines = %q", lines[len(lines)-2:])
	}
}

func TestOnePackedMemoryHasNothingToConflictWith(t *testing.T) {
	s := pcStore(t)
	fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	pack := pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true})
	if pack.Conflicts == nil || len(pack.Conflicts) != 0 {
		t.Fatalf("conflicts = %v", pack.Conflicts)
	}
}

func TestEveryPairIsReportedOnce(t *testing.T) {
	s := pcStore(t)
	fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	fkRemember(t, s, "We do not deploy on Fridays.", RememberOpts{})
	fkRemember(t, s, "We never deploy on Fridays, ever.", RememberOpts{})
	pack := pcPack(t, s, "deploy", PackOpts{SurfaceConflicts: true})
	pairs := map[linkPair]bool{}
	for _, c := range pack.Conflicts {
		pairs[pairOf(c.A.ID, c.B.ID)] = true
	}
	fkEq(t, "pairs", [2]int{len(pack.Conflicts), len(pairs)}, [2]int{2, 2})
	fkEq(t, "noted", pack.ConflictsNoted, 2)
}

func TestAutoContextDoesNotSurfaceConflicts(t *testing.T) {
	s := pcStore(t)
	pcSeed(t, s)
	pack := fkMust[PackResult](t)(s.AutoContextPack(context.Background(), "deploy on Fridays",
		AutoContextOpts{TokenBudget: DefaultTokenBudget, MaxPhrases: 3}))
	if pack.Conflicts != nil || strings.Contains(pack.Text, "(conflict)") {
		t.Fatal("auto_context reported conflicts")
	}
}
