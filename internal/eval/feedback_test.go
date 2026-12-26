package eval

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"sort"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// withFeedback scores the test split with the feedback weight on.
func withFeedback(t *testing.T, store *memory.MemoryStore) Result {
	t.Helper()
	res, err := Evaluate(context.Background(), fixtureRecaller{store, func(o *memory.RecallOpts) {
		o.Weights = memory.DefaultWeights()
		o.Weights.Utility = 0.05
	}}, fixtureCases(t, "test"), evalConfigs["hybrid"].opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func rate(t *testing.T, store *memory.MemoryStore, ids []string) {
	t.Helper()
	if _, err := store.Feedback(context.Background(), ids, memory.FeedbackHelpful, memory.FeedbackOpts{}); err != nil {
		t.Fatal(err)
	}
}

func TestTheFeedbackWeightDoesNothingWithoutFeedback(t *testing.T) {
	got, plain := withFeedback(t, loadFixture(t)).Metrics(), scores(t)["hybrid"].metrics
	for name, want := range plain {
		v := got[name]
		if (v == nil) != (want == nil) || (v != nil && math.Abs(*v-*want) > 1e-6) {
			t.Errorf("%s: %v with the weight, %v without", name, v, want)
		}
	}
}

// The quarter of the cases with the worst first hit, told what was right.
func TestFeedbackOnTheRightAnswersHelps(t *testing.T) {
	store := loadFixture(t)
	before := withFeedback(t, store)
	relevant := map[string][]string{}
	for _, c := range fixtureCases(t, "test") {
		relevant[c.Query] = c.Relevant()
	}
	var ranked []CaseResult
	for _, c := range before.PerCase {
		if !c.ExpectNoResults {
			ranked = append(ranked, c)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].RR < ranked[j].RR })
	for _, c := range ranked[:len(ranked)/4] {
		// Relevant() of a graded case comes out of a map: take the same one every run.
		ids := slices.Sorted(slices.Values(relevant[c.Query]))
		rate(t, store, ids[:1])
	}
	after := withFeedback(t, store)
	t.Logf("lift: nDCG %.4f -> %.4f, MRR %.4f -> %.4f", before.NDCGAtK, after.NDCGAtK, before.MRR, after.MRR)
	if after.NDCGAtK < before.NDCGAtK || after.MRR < before.MRR {
		t.Errorf("feedback on right answers cost: nDCG %.4f -> %.4f, MRR %.4f -> %.4f",
			before.NDCGAtK, after.NDCGAtK, before.MRR, after.MRR)
	}
}

// One wrong answer per case is called helpful: the best-ranked one.
func TestMistakenFeedbackDoesLittleHarm(t *testing.T) {
	store := loadFixture(t)
	before := withFeedback(t, store)
	relevant := map[string][]string{}
	for _, c := range fixtureCases(t, "test") {
		relevant[c.Query] = c.Relevant()
	}
	for _, c := range before.PerCase {
		if c.ExpectNoResults {
			continue
		}
		for _, id := range c.Retrieved {
			if !slices.Contains(relevant[c.Query], id) {
				rate(t, store, []string{id})
				break
			}
		}
	}
	after := withFeedback(t, store)
	t.Logf("harm: nDCG %.4f -> %.4f", before.NDCGAtK, after.NDCGAtK)
	// Within the gate's own tolerance; that it costs anything is one reason
	// the weight stays experimental.
	if before.NDCGAtK-after.NDCGAtK > DefaultTolerance {
		t.Errorf("mistaken feedback cost %.4f nDCG", before.NDCGAtK-after.NDCGAtK)
	}
}

func TestCasesFromFeedback(t *testing.T) {
	said := func(ts float64, id, signal, query string, more ...string) memory.JournalEntry {
		meta := map[string]any{"signal": signal}
		if query != "" {
			meta["query"] = query
		}
		if len(more) > 0 {
			meta["via"] = more[0]
		}
		return memory.JournalEntry{TS: ts, Op: "feedback", ID: id, Meta: meta}
	}
	entries := []memory.JournalEntry{
		said(1, "good", "helpful", ""), // no question: nothing to make a case of
		said(2, "good", "helpful", "how to deploy"),
		said(3, "bad", "wrong", "how to deploy"),
		said(4, "gone", "helpful", "how to deploy"),
		said(5, "good", "helpful", "where is the runbook"),
		said(6, "bad", "helpful", "taken back"),
		{TS: 7, Op: "undo", ID: "bad", Meta: map[string]any{"of": 6.0, "of_op": "feedback"}},
		said(8, "bad", "wrong", "no answer known"),
		said(9, "good", "unhelpful", "only unhelpful"),
		said(10, "good", "wrong", "changed my mind"),
		said(11, "good", "helpful", "changed my mind"),
		said(12, "bad", "helpful", "drawn from use", "implicit:opened"),
		{TS: 13, Op: "undo", ID: "good", Meta: map[string]any{"of": 2.0, "of_op": "edit"}},
	}
	known := map[string]bool{"good": true, "bad": true}
	want := []HarvestedCase{
		{Query: "how to deploy", Judgments: map[string]int{"good": 1, "bad": 0}},
		{Query: "where is the runbook", RelevantIDs: []string{"good"}},
		{Query: "changed my mind", RelevantIDs: []string{"good"}},
	}
	if got := CasesFromFeedback(entries, known, false); !reflect.DeepEqual(got, want) {
		t.Fatalf("cases = %+v", got)
	}
	drawn := CasesFromFeedback(entries, known, true)
	if len(drawn) != 4 || drawn[3].Query != "drawn from use" {
		t.Fatalf("with implicit: %+v", drawn)
	}
	if got := CasesFromFeedback(nil, known, false); got == nil || len(got) != 0 {
		t.Fatalf("no entries: %#v", got)
	}

	// What comes out is a gold set the loader takes.
	for _, c := range want {
		raw, _ := json.Marshal(c)
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseCase(obj); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
