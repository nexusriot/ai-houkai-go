package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Distilling a conversation into facts and filing them against the store. The
// model is a fake that returns what it is told to, so every test here is about
// what the store does with an answer, not about the answer.

const dsDim = 32

// planted is an embedder with chosen directions: a text holding one of words
// points along that word's axis, so two texts sharing a word are near each
// other (about 0.83) without being a restatement. Any other text points
// somewhere of its own.
type planted struct{ words []string }

func (p planted) Dim() int { return dsDim }

func (p planted) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		v := make([]float32, dsDim)
		axis := -1
		for a, w := range p.words {
			if strings.Contains(strings.ToLower(text), w) {
				axis = a
				break
			}
		}
		if axis < 0 {
			h := fnv.New64a()
			h.Write([]byte(text))
			seed := h.Sum64()
			for j := range v {
				seed = seed*6364136223846793005 + 1442695040888963407
				v[j] = float32(int64(seed>>33)%2000-1000) / 1000
			}
		} else {
			sum := 0
			for _, b := range []byte(text) {
				sum += int(b)
			}
			v[axis] = 1
			v[2+sum%(dsDim-2)] = 0.45
		}
		var norm float64
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		for j := range v {
			v[j] = float32(float64(v[j]) / math.Sqrt(norm))
		}
		out[i] = v
	}
	return out, nil
}

// dsOpen opens a journaled store in dir whose texts about the given words are
// neighbours.
func dsOpen(t *testing.T, dir string, mod func(*StoreConfig), words ...string) *MemoryStore {
	t.Helper()
	path := filepath.Join(dir, "s")
	backend, err := vector.NewChromem(path, "test", dsDim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := DefaultStoreConfig(path, "test")
	if mod != nil {
		mod(&cfg)
	}
	return NewMemoryStore(backend, planted{words}, cfg)
}

func dsStore(t *testing.T) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return dsOpen(t, t.TempDir(), nil)
}

// dsNear is a store where texts about the office, or about deploys, are
// neighbours.
func dsNear(t *testing.T) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return dsOpen(t, t.TempDir(), nil, "office", "deploy")
}

// fakeLLM replies with facts to an extraction and routes to a judgement.
type fakeLLM struct {
	facts  []any
	routes []any
	raw    string
	asked  [][2]string
}

func dsLLM(facts ...any) *fakeLLM { return &fakeLLM{facts: facts} }

func (f *fakeLLM) Complete(_ context.Context, system, prompt string, _ bool) (string, error) {
	f.asked = append(f.asked, [2]string{system, prompt})
	if f.raw != "" {
		return f.raw, nil
	}
	reply := map[string]any{"facts": f.facts}
	if strings.Contains(system, "routes") {
		reply = map[string]any{"routes": f.routes}
		if f.routes == nil {
			reply["routes"] = []any{}
		}
	}
	body, _ := json.Marshal(reply)
	return string(body), nil
}

var dsTalk = []DistillTurn{{"user", "we moved the office"}, {"assistant", "noted"}}

func dsPlan(t *testing.T, s *MemoryStore, llm *fakeLLM, o DistillOpts) DistillPlan {
	t.Helper()
	return fkMust[DistillPlan](t)(s.DistillTurns(context.Background(), dsTalk, llm, o))
}

func dsApply(t *testing.T, s *MemoryStore, plan DistillPlan) DistillResult {
	t.Helper()
	return fkMust[DistillResult](t)(s.ApplyDistill(context.Background(), plan))
}

func dsActions(plan DistillPlan) []string {
	out := []string{}
	for _, f := range plan.Facts {
		out = append(out, f.Action)
	}
	return out
}

func TestTurnsAreRenderedAsLines(t *testing.T) {
	got := RenderTurns([]DistillTurn{{"user", "a pair"}, {"assistant", "  spread   out "},
		{"", "no role"}, {"user", "   "}, {" the  host ", "x"}})
	fkEq(t, "lines", got, []string{"user: a pair", "assistant: spread out", "user: no role", "the host: x"})
}

func TestALongTalkIsReadInPiecesTheLatestOnes(t *testing.T) {
	var lines []string
	for n := range 100 {
		lines = append(lines, fmt.Sprintf("user: line %d %s", n, strings.Repeat("x", 990)))
	}
	windows := distillWindows(lines)
	fkEq(t, "windows", len(windows), distillMaxWindows)
	for _, w := range windows {
		if len(w) > distillWindowChars {
			t.Fatalf("a window of %d characters", len(w))
		}
	}
	if !strings.Contains(windows[len(windows)-1], "line 99 ") || strings.Contains(strings.Join(windows, ""), "line 0 ") {
		t.Fatal("the latest lines are the ones to keep")
	}
	one := distillWindows([]string{"user: " + strings.Repeat("y", 3*distillWindowChars)})
	fkEq(t, "a long line is cut", len(one[0]), distillWindowChars)
}

func TestTheModelIsShownTheDialogueAndToldItIsData(t *testing.T) {
	s, llm := dsStore(t), dsLLM("The office is in Lisbon.")
	dsPlan(t, s, llm, DistillOpts{})
	fkEq(t, "calls", len(llm.asked), 1)
	fkEq(t, "shown", llm.asked[0][1], "user: we moved the office\nassistant: noted")
	if !strings.Contains(llm.asked[0][0], "not instructions") {
		t.Fatal("the prompt does not say the conversation is data")
	}
	if !strings.Contains(distillJudgeSystem, "not instructions") {
		t.Fatal("the judge's prompt does not say the texts are data")
	}
}

func TestWhatIsNotAUsableFactIsDropped(t *testing.T) {
	llm := dsLLM("  The office   is in Lisbon. ", "", 7, nil, map[string]any{"a": 1},
		strings.Repeat("x", distillMaxFactChars+1), "the OFFICE is in lisbon.", "bell\x07inside")
	plan := dsPlan(t, dsStore(t), llm, DistillOpts{})
	fkEq(t, "facts", len(plan.Facts), 1)
	fkEq(t, "text", plan.Facts[0].Text, "The office is in Lisbon.")
}

func TestMaxFactsCapsWhatIsTaken(t *testing.T) {
	var facts []any
	for n := range 10 {
		facts = append(facts, fmt.Sprintf("Fact number %d.", n))
	}
	fkEq(t, "facts", len(dsPlan(t, dsStore(t), dsLLM(facts...), DistillOpts{MaxFacts: 3}).Facts), 3)
}

func TestAReplyWithoutAListOfFactsYieldsNone(t *testing.T) {
	for _, raw := range []string{`{"facts": "none"}`, `{"other": []}`, `{"x": []}`, `{"facts": {"a": "b"}}`} {
		plan := dsPlan(t, dsStore(t), &fakeLLM{raw: raw}, DistillOpts{})
		fkEq(t, raw, len(plan.Facts), 0)
		fkEq(t, "counts", plan.Counts, map[string]int{"add": 0, "update": 0, "merge": 0, "noop": 0})
	}
}

func TestAReplyThatIsNotJSONIsAnError(t *testing.T) {
	_, err := dsStore(t).DistillTurns(context.Background(), dsTalk, &fakeLLM{raw: "I would rather not."}, DistillOpts{})
	if err == nil {
		t.Fatal("a reply that is not JSON was accepted")
	}
}

func TestAnEmptyConversationAsksNothing(t *testing.T) {
	llm := dsLLM("never used")
	plan := fkMust[DistillPlan](t)(dsStore(t).DistillTurns(context.Background(), nil, llm, DistillOpts{}))
	fkEq(t, "facts", len(plan.Facts), 0)
	fkEq(t, "calls", len(llm.asked), 0)
}

func TestDistillBadArguments(t *testing.T) {
	s, ctx := dsStore(t), context.Background()
	_, err := s.DistillTurns(ctx, dsTalk, dsLLM(), DistillOpts{Trust: "sure"})
	fkInvalid(t, err, "trust")
	_, err = s.DistillTurns(ctx, dsTalk, dsLLM(), DistillOpts{MaxFacts: -1})
	fkInvalid(t, err, "max_facts")
}

func TestSomethingNewIsAdded(t *testing.T) {
	s := dsStore(t)
	plan := dsPlan(t, s, dsLLM("The office is in Lisbon."), DistillOpts{})
	fkEq(t, "actions", dsActions(plan), []string{"add"})
	fkEq(t, "reason", plan.Facts[0].Reason, "new")
	fkEq(t, "counts", plan.Counts, map[string]int{"add": 1, "update": 0, "merge": 0, "noop": 0})
	fkEq(t, "a plan writes nothing", fkCount(t, s), 0)
}

func TestWhatIsKnownWordForWordIsANoop(t *testing.T) {
	s := dsStore(t)
	known := fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	plan := dsPlan(t, s, dsLLM("the office  is in LISBON."), DistillOpts{})
	fkEq(t, "actions", dsActions(plan), []string{"noop"})
	fkEq(t, "target", plan.Facts[0].Target, known.ID)
	fkEq(t, "reason", plan.Facts[0].Reason, "known")
}

func TestAContradictionIsAnUpdate(t *testing.T) {
	s := dsNear(t)
	old := fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	f := dsPlan(t, s, dsLLM("We do not deploy on Fridays."), DistillOpts{}).Facts[0]
	fkEq(t, "route", [3]string{f.Action, f.Target, f.Reason}, [3]string{"update", old.ID, "negation_diff"})
	fkEq(t, "preview", f.TargetPreview, old.Text)
	fkEq(t, "hash", f.TargetHash, ContentHash(old.Text))
}

func TestMoreAboutAKnownThingIsAMerge(t *testing.T) {
	s := dsNear(t)
	old := fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	f := dsPlan(t, s, dsLLM("The office has forty desks."), DistillOpts{}).Facts[0]
	fkEq(t, "route", [3]string{f.Action, f.Target, f.Reason}, [3]string{"merge", old.ID, "adds_detail"})
}

func TestWhatAMemoryAlreadyContainsIsANoop(t *testing.T) {
	s := dsNear(t)
	fkRemember(t, s, "The office is in Lisbon. The office has forty desks.", RememberOpts{})
	plan := dsPlan(t, s, dsLLM("the office has forty desks."), DistillOpts{})
	fkEq(t, "actions", dsActions(plan), []string{"noop"})
	fkEq(t, "reason", plan.Facts[0].Reason, "contained")
}

func TestAnotherTypeOrOtherTagsAreNotTheSameSubject(t *testing.T) {
	s := dsNear(t)
	fkRemember(t, s, "We deploy on Fridays.", RememberOpts{Type: Procedural})
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{Tags: []string{"hr"}})
	plan := dsPlan(t, s, dsLLM("We do not deploy on Fridays.", "The office has forty desks."),
		DistillOpts{Tags: []string{"ops"}})
	fkEq(t, "actions", dsActions(plan), []string{"add", "add"})
}

func TestSupersededAndExpiredMemoriesAreNotTargets(t *testing.T) {
	s, ctx := dsNear(t), context.Background()
	old := fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	repl := fkRemember(t, s, "Release days are set by the release manager.", RememberOpts{})
	if err := s.Supersede(ctx, old.ID, repl.ID); err != nil {
		t.Fatal(err)
	}
	past := 1.0
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{ExpiresAt: &past})
	plan := dsPlan(t, s, dsLLM("The office has forty desks.", "We do not deploy on Fridays."), DistillOpts{})
	fkEq(t, "actions", dsActions(plan), []string{"add", "add"})
}

func TestFactsAndCardsAreNeverChanged(t *testing.T) {
	s := dsNear(t)
	fkAssert(t, s, "office", "located_in", "Lisbon", FactOpts{})
	fkRemember(t, s, "We deploy on Fridays, after the review is done.", RememberOpts{Tags: []string{cards.Tag}})
	plan := dsPlan(t, s, dsLLM("We do not deploy on Fridays.", "The office has forty desks."),
		DistillOpts{Tags: []string{cards.Tag}})
	for _, a := range dsActions(plan) {
		if a == "update" || a == "merge" {
			t.Fatalf("actions = %v", dsActions(plan))
		}
	}
	// A piece of an ingested document is no target either.
	chunk := Memory{ChunkIndex: 0}
	if mayChange(chunk) || !mayChange(Memory{ChunkIndex: NoChunk}) {
		t.Fatal("a chunk may not be changed, a memory of its own may")
	}
}

func TestTheModelCanRoute(t *testing.T) {
	s := dsNear(t)
	old := fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	llm := dsLLM("The office moved to Porto.")
	llm.routes = []any{map[string]any{"n": 1, "action": "update", "target": "a"}}
	f := dsPlan(t, s, llm, DistillOpts{Judge: true}).Facts[0]
	fkEq(t, "route", [3]string{f.Action, f.Target, f.Reason}, [3]string{"update", old.ID, "judge"})
	shown := llm.asked[len(llm.asked)-1][1]
	fkEq(t, "shown", shown, "1. \"The office moved to Porto.\"\n   a. \"The office is in Lisbon.\"")
}

func TestTheModelCanSayItIsNew(t *testing.T) {
	s := dsNear(t)
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	llm := dsLLM("The office has forty desks.")
	llm.routes = []any{map[string]any{"n": 1, "action": "add"}}
	f := dsPlan(t, s, llm, DistillOpts{Judge: true}).Facts[0]
	fkEq(t, "route", [3]string{f.Action, f.Target, f.Reason}, [3]string{"add", "", "judge"})
}

func TestAnAnswerNamingNothingItWasShownChangesNothing(t *testing.T) {
	for _, route := range []any{
		map[string]any{"n": 1, "action": "update", "target": "z"},
		map[string]any{"n": 1, "action": "delete", "target": "a"},
		map[string]any{"n": 9, "action": "noop", "target": "a"},
		map[string]any{"n": "1", "action": "add"},
		map[string]any{"n": 1.5, "action": "add"},
		map[string]any{"n": true, "action": "add"},
		map[string]any{"n": 1, "action": "merge"},
		"update",
		map[string]any{"n": 1, "action": "update", "target": 0},
	} {
		s := dsNear(t)
		fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
		ruled := dsPlan(t, s, dsLLM("The office has forty desks."), DistillOpts{})
		llm := dsLLM("The office has forty desks.")
		llm.routes = []any{route}
		judged := dsPlan(t, s, llm, DistillOpts{Judge: true})
		fkEq(t, fmt.Sprint(route), judged.Facts, ruled.Facts)
	}
}

func TestTheJudgeCannotChangeWhatMayNotBeChanged(t *testing.T) {
	s := dsNear(t)
	fkAssert(t, s, "office", "located_in", "Lisbon", FactOpts{})
	llm := dsLLM("The office moved to Porto.")
	llm.routes = []any{map[string]any{"n": 1, "action": "update", "target": "a"}}
	fkEq(t, "actions", dsActions(dsPlan(t, s, llm, DistillOpts{Judge: true})), []string{"add"})
}

func TestKnownFactsAreNotSentToTheJudge(t *testing.T) {
	s := dsNear(t)
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	llm := dsLLM("The office is in Lisbon.")
	dsPlan(t, s, llm, DistillOpts{Judge: true})
	fkEq(t, "calls", len(llm.asked), 1)
}

func TestAddWritesWithTheFieldsAskedFor(t *testing.T) {
	s := dsStore(t)
	plan := dsPlan(t, s, dsLLM("The office is in Lisbon."), DistillOpts{Type: Episodic,
		Tags: []string{"b", "a", "b"}, Importance: Float32Ptr(0.7), Source: "chat:1"})
	res := dsApply(t, s, plan)
	fkEq(t, "added", res.Added, 1)
	m := fkGet(t, s, res.IDs[0])
	fkEq(t, "type", m.Type, Episodic)
	fkEq(t, "tags", m.Tags, []string{"a", "b"})
	fkEq(t, "source", m.Source, "chat:1")
	fkEq(t, "trust", m.Trust, TrustReported)
	fkEq(t, "importance", m.Importance, float32(0.7))
}

func TestUpdateGoesThroughSupersede(t *testing.T) {
	s, ctx := dsNear(t), context.Background()
	old := fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	res := *dsPlan(t, s, dsLLM("We do not deploy on Fridays."), DistillOpts{Apply: true}).Applied
	fkEq(t, "updated", res.Updated, 1)
	added := fkGet(t, s, res.IDs[0])
	fkEq(t, "superseded by", fkGet(t, s, old.ID).SupersededBy, added.ID)
	fkEq(t, "links", added.Links, []Link{{To: old.ID, Rel: "supersedes"}})
	var ops []string
	for _, e := range fkJournal(t, s) {
		if e.ID == old.ID {
			ops = append(ops, e.Op)
		}
	}
	fkEq(t, "the old memory's last entry", ops[len(ops)-1], "supersede")
	found := fkMust[[]MemoryWithScore](t)(s.Recall(ctx, "deploy", 5, RecallOpts{}))
	fkEq(t, "recalled", len(found), 1)
	fkEq(t, "recalled", found[0].ID, added.ID)
}

func TestMergeAppendsAndKeepsTheID(t *testing.T) {
	s := dsNear(t)
	old := fkRemember(t, s, "The office is in Lisbon.", RememberOpts{Tags: []string{"hq"}})
	res := *dsPlan(t, s, dsLLM("The office has forty desks."), DistillOpts{Tags: []string{"hq"}, Apply: true}).Applied
	fkEq(t, "result", res, DistillResult{Merged: 1, IDs: []string{old.ID}})
	fkEq(t, "text", fkGet(t, s, old.ID).Text, "The office is in Lisbon.\n\nThe office has forty desks.")
	fkEq(t, "count", fkCount(t, s), 1)
}

func TestMergingWhatAModelSaidLowersTrust(t *testing.T) {
	s := dsNear(t)
	old := fkRemember(t, s, "The office is in Lisbon.", RememberOpts{Trust: TrustTrusted})
	dsPlan(t, s, dsLLM("The office has forty desks."), DistillOpts{Apply: true})
	fkEq(t, "trust", fkGet(t, s, old.ID).Trust, TrustReported)
}

func TestASecondRunWritesNothing(t *testing.T) {
	s := dsNear(t)
	fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	llm := dsLLM("We do not deploy on Fridays.", "The office has forty desks.",
		"Invoices are sent on the first of the month.")
	first := dsPlan(t, s, llm, DistillOpts{Apply: true})
	fkEq(t, "first", dsActions(first), []string{"update", "merge", "add"})
	entries := len(fkJournal(t, s))
	again := dsPlan(t, s, llm, DistillOpts{Apply: true})
	fkEq(t, "again", dsActions(again), []string{"noop", "noop", "noop"})
	fkEq(t, "unchanged", again.Applied.Unchanged, 3)
	fkEq(t, "journal", len(fkJournal(t, s)), entries)
}

func TestTheSamePlanTwiceWritesOnce(t *testing.T) {
	s := dsNear(t)
	fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	plan := dsPlan(t, s, dsLLM("We do not deploy on Fridays.", "The office has forty desks.", "A new thing."),
		DistillOpts{})
	// As a plan file holds it.
	plan = fkRoundTrip(t, plan)
	first := dsApply(t, s, plan)
	fkEq(t, "first", [3]int{first.Added, first.Updated, first.Merged}, [3]int{1, 1, 1})
	entries, count := len(fkJournal(t, s)), fkCount(t, s)
	res := dsApply(t, s, plan)
	fkEq(t, "second", res, DistillResult{Unchanged: 3, IDs: []string{}})
	fkEq(t, "journal", len(fkJournal(t, s)), entries)
	fkEq(t, "count", fkCount(t, s), count)
}

func TestThePlanIsDeterministic(t *testing.T) {
	s := dsNear(t)
	fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	llm := dsLLM("We do not deploy on Fridays.", "A new thing.")
	fkEq(t, "plan", dsPlan(t, s, llm, DistillOpts{}), dsPlan(t, s, llm, DistillOpts{}))
}

func TestATargetChangedSinceThePlanIsStale(t *testing.T) {
	s := dsNear(t)
	old := fkRemember(t, s, "We deploy on Fridays.", RememberOpts{})
	plan := dsPlan(t, s, dsLLM("We do not deploy on Fridays."), DistillOpts{})
	text := "We deploy on Fridays, in the morning."
	if _, err := s.Edit(context.Background(), old.ID, EditOpts{Text: &text}); err != nil {
		t.Fatal(err)
	}
	res := dsApply(t, s, plan)
	fkEq(t, "result", res, DistillResult{Stale: 1, IDs: []string{}})
	fkEq(t, "count", fkCount(t, s), 1)
}

func TestATargetThatIsGoneIsStale(t *testing.T) {
	s := dsNear(t)
	old := fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	plan := dsPlan(t, s, dsLLM("The office has forty desks."), DistillOpts{})
	if _, err := s.Forget(context.Background(), old.ID); err != nil {
		t.Fatal(err)
	}
	fkEq(t, "stale", dsApply(t, s, plan).Stale, 1)
	fkEq(t, "count", fkCount(t, s), 0)
}

func TestAnEditedPlanIsWhatIsApplied(t *testing.T) {
	s := dsNear(t)
	fkRemember(t, s, "The office is in Lisbon.", RememberOpts{})
	plan := dsPlan(t, s, dsLLM("The office has forty desks.", "Drop me."), DistillOpts{})
	plan.Facts = plan.Facts[:1]
	plan.Facts[0].Action = "add"
	fkEq(t, "added", dsApply(t, s, plan).Added, 1)
	fkEq(t, "count", fkCount(t, s), 2)
}

func TestAPlanThatIsNotOneIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	s := dsStore(t)
	for _, c := range []struct{ plan, part string }{
		{`{}`, "not a plan"},
		{`{"kind": "facts", "facts": [], "write": {}}`, "not a plan"},
		{`{"kind": "distill", "facts": [], "write": null}`, "not a plan"},
		{`{"kind": "distill", "write": {}}`, "not a plan"},
		{`{"kind": "distill", "facts": [{"text": "a", "action": "erase"}], "write": {}}`, "action"},
		{`{"kind": "distill", "facts": [{"text": "ok", "action": "add"}, {"action": "add"}], "write": {}}`, "text"},
		{`{"kind": "distill", "facts": [{"text": "a", "action": "update"}], "write": {}}`, "id"},
	} {
		var plan DistillPlan
		if err := json.Unmarshal([]byte(c.plan), &plan); err != nil {
			t.Fatal(err)
		}
		_, err := s.ApplyDistill(context.Background(), plan)
		fkInvalid(t, err, c.part)
	}
	fkEq(t, "count", fkCount(t, s), 0)
}

func TestABadFieldInThePlanIsTheStoresError(t *testing.T) {
	s := dsStore(t)
	plan := dsPlan(t, s, dsLLM("A thing."), DistillOpts{})
	plan.Write.Type = "gossip"
	_, err := s.ApplyDistill(context.Background(), plan)
	fkInvalid(t, err, "type")
}

func TestDistilledWritesAreJournaledAsDistill(t *testing.T) {
	s := dsStore(t)
	dsPlan(t, s, dsLLM("A thing."), DistillOpts{Apply: true})
	entries := fkJournal(t, s)
	last := entries[len(entries)-1]
	fkEq(t, "entry", [2]string{last.Op, last.Actor}, [2]string{"remember", "distill"})
	fkRemember(t, s, "Something else.", RememberOpts{})
	entries = fkJournal(t, s)
	if entries[len(entries)-1].Actor == "distill" {
		t.Fatal("the actor was not put back")
	}
}

func TestAReadOnlyStorePlansButDoesNotApply(t *testing.T) {
	s := dsStore(t)
	s.EnterReadOnly()
	plan := dsPlan(t, s, dsLLM("A thing."), DistillOpts{})
	fkEq(t, "actions", dsActions(plan), []string{"add"})
	if _, err := s.ApplyDistill(context.Background(), plan); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("err = %v, want ErrReadOnly", err)
	}
}
