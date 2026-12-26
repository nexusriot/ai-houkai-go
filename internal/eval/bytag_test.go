package eval

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestMetricsByTag(t *testing.T) {
	store := &fakeRecaller{byQuery: map[string][]string{
		"found": {"a", "x"}, "second": {"x", "b"}, "missed": {"x", "y"}, "leaks": {"x"},
	}}
	cases := []Case{
		{Query: "found", RelevantIDs: []string{"a"}, Tags: []string{"easy", "dev"}},
		{Query: "second", RelevantIDs: []string{"b"}, Tags: []string{"hard", "dev"}},
		{Query: "missed", RelevantIDs: []string{"z"}, Tags: []string{"hard"}},
		{Query: "silent", ExpectNoResults: true, Tags: []string{"none", "dev"}},
		{Query: "leaks", ExpectNoResults: true, Tags: []string{"none"}},
		{Query: "found", RelevantIDs: []string{"a"}},
	}
	res, err := Evaluate(context.Background(), store, cases, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := Tags(cases); !reflect.DeepEqual(got, []string{"dev", "easy", "hard", "none"}) {
		t.Fatalf("tags = %v", got)
	}
	by, err := MetricsByTag(cases, res, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(by) != 4 {
		t.Fatalf("by tag = %v", by)
	}
	hard := by["hard"]
	if hard.N != 2 || *hard.HitRateAtK != 0.5 || *hard.RecallAtK != 0.5 || *hard.MRR != 0.25 ||
		hard.NoResultAccuracy != nil {
		t.Errorf("hard = %+v", hard)
	}
	// Only empty-answer cases: a verdict, and no ranking to average.
	none := by["none"]
	if none.N != 2 || *none.NoResultAccuracy != 0.5 || none.NDCGAtK != nil || none.HitRateAtK != nil {
		t.Errorf("none = %+v", none)
	}
	// Both kinds under one tag are scored apart.
	dev := by["dev"]
	if dev.N != 3 || *dev.MRR != 0.75 || *dev.NoResultAccuracy != 1 {
		t.Errorf("dev = %+v", dev)
	}

	// Asked for by name: only those, and a tag no case has is all unknowns.
	named, err := MetricsByTag(cases, res, []string{"easy", "absent"})
	if err != nil || len(named) != 2 || named["absent"].N != 0 || named["absent"].RecallAtK != nil {
		t.Errorf("named = %+v, %v", named, err)
	}
	if _, err := MetricsByTag(cases[1:], res, nil); err == nil ||
		!strings.Contains(err.Error(), "not of these cases") {
		t.Errorf("err = %v", err)
	}
}

func TestSpansAreAnAnswerOfTheirOwn(t *testing.T) {
	found := map[Span][]string{
		{"docs/api.md", "five attempts"}:  {"m1", "m2"},
		{"docs/api.md", "then backs off"}: {"m2", "m3"},
	}
	resolver := Resolver{Span: func(s Span) ([]string, error) { return found[s], nil }}
	cases, err := LoadGoldsetWith(writeGold(t, `{"query": "retries", "tags": ["span"], "spans": [`+
		`{"source": "docs/api.md", "text": "five attempts"}, {"source": "docs/api.md", "text": "then backs off"}]}`+"\n"),
		resolver)
	if err != nil {
		t.Fatal(err)
	}
	// Every memory any span names, each once.
	if !reflect.DeepEqual(cases[0].RelevantIDs, []string{"m1", "m2", "m3"}) {
		t.Errorf("relevant = %v", cases[0].RelevantIDs)
	}
	res, err := Evaluate(context.Background(),
		&fakeRecaller{byQuery: map[string][]string{"retries": {"m2", "x", "m3"}}}, cases, Options{})
	if err != nil {
		t.Fatal(err)
	}
	approx(t, res.RecallAtK, 2.0/3.0, "recall over the spans' memories")
}

func TestSpansThatNameNothingAreAnError(t *testing.T) {
	nothing := Resolver{Span: func(Span) ([]string, error) { return nil, nil }}
	for line, want := range map[string]string{
		`{"query": "q", "spans": [{"source": "a.md", "text": "gone"}]}`:                         "no memory from source 'a.md' contains",
		`{"query": "q", "spans": []}`:                                                           "'spans' must be",
		`{"query": "q", "spans": [{"source": "a.md"}]}`:                                         "'spans' must be",
		`{"query": "q", "spans": [{"source": "", "text": "x"}]}`:                                "'spans' must be",
		`{"query": "q", "spans": [{"source": "a.md", "text": "x"}], "relevant_ids": ["a"]}`:     "got relevant_ids and spans",
		`{"query": "q", "spans": [{"source": "a.md", "text": "x"}], "expect_no_results": true}`: "got spans and expect_no_results",
	} {
		_, err := LoadGoldsetWith(writeGold(t, line+"\n"), nothing)
		if err == nil || !strings.Contains(err.Error(), "gold.jsonl:1: ") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", line, err, want)
		}
	}
	// Without a store there is nothing to look a span up in, and scoring the
	// case as it stands would be a zero nobody asked for.
	span := `{"query": "q", "spans": [{"source": "a.md", "text": "x"}]}` + "\n"
	if _, err := LoadGoldset(writeGold(t, span)); err == nil || !strings.Contains(err.Error(), "need a store") {
		t.Errorf("err = %v", err)
	}
	unresolved := []Case{{Query: "q", Spans: []Span{{"a.md", "x"}}}}
	if _, err := Evaluate(context.Background(), &fakeRecaller{}, unresolved, Options{}); err == nil ||
		!strings.Contains(err.Error(), "not resolved") {
		t.Errorf("err = %v", err)
	}
}

// Against the fixture: its two documents are filed as chunks and a card.
func TestStoreResolverFindsSpansByText(t *testing.T) {
	store := loadFixture(t)
	ctx := context.Background()
	mems, err := store.ListRecentPage(ctx, memory.ListRecentOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var chunk memory.Memory
	for _, m := range mems {
		if m.Source != "" && m.ChunkIndex != memory.NoChunk && len(strings.Fields(m.Text)) > 8 {
			chunk = m
			break
		}
	}
	if chunk.ID == "" {
		t.Fatal("the fixture has no chunk of a source")
	}
	words := strings.Fields(chunk.Text)
	// Reflowed: the same words, broken differently.
	text := strings.Join(words[1:7], "\n  ")
	resolver := StoreResolver(ctx, store)
	ids, err := resolver.Span(Span{Source: chunk.Source, Text: text})
	if err != nil || !reflect.DeepEqual(ids, []string{chunk.ID}) {
		t.Errorf("ids = %v, %v; want only %s", ids, err, chunk.ID)
	}
	for _, miss := range []Span{{chunk.Source, "words this document never had"}, {"another/source.md", text}} {
		if ids, err := resolver.Span(miss); err != nil || len(ids) != 0 {
			t.Errorf("%+v: ids = %v, %v", miss, ids, err)
		}
	}
	if full, err := resolver.ID(chunk.ID[:8]); err != nil || full != chunk.ID {
		t.Errorf("prefix resolved to %q, %v", full, err)
	}
}
