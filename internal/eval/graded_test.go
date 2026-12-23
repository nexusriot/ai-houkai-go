package eval

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestGradedNDCG(t *testing.T) {
	ids := []string{"x", "a", "y", "b"}
	approx(t, GradedNDCGAtK(ids, map[string]int{"a": 1, "b": 1}, 4),
		NDCGAtK(ids, []string{"a", "b"}, 4), "grades of one equal binary nDCG")

	grades := map[string]int{"a": 3, "b": 1}
	approx(t, GradedNDCGAtK([]string{"a", "b"}, grades, 2), 1, "ideal order")
	// Gains 1 and 7: (1 + 7/log2(3)) / (7 + 1/log2(3)).
	approx(t, GradedNDCGAtK([]string{"b", "a"}, grades, 2),
		(1+7/math.Log2(3))/(7+1/math.Log2(3)), "the better answer second")
	if got := GradedNDCGAtK([]string{"a", "a"}, map[string]int{"a": 3, "b": 3}, 2); got >= 1 {
		t.Errorf("a duplicate was credited twice: %v", got)
	}
	approx(t, GradedNDCGAtK([]string{"a"}, nil, 2), 0, "no judgments")
}

// optsRecaller records the options each query was run with.
type optsRecaller struct {
	fakeRecaller
	seen map[string]RecallOpts
}

func (r *optsRecaller) Recall(ctx context.Context, q string, k int, o RecallOpts) ([]Hit, error) {
	r.seen[q] = o
	return r.fakeRecaller.Recall(ctx, q, k, o)
}

func TestEmptyAnswerCasesStayOutOfTheRankingMetrics(t *testing.T) {
	store := &fakeRecaller{byQuery: map[string][]string{"alpha": {"a"}, "gamma": {"a"}}}
	res, err := Evaluate(context.Background(), store, []Case{
		{Query: "alpha", RelevantIDs: []string{"a"}},
		{Query: "beta", ExpectNoResults: true},
		{Query: "gamma", ExpectNoResults: true},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.N != 3 || res.RecallAtK != 1 || res.HitRateAtK != 1 {
		t.Errorf("result = %+v", res)
	}
	if res.NoResultAccuracy == nil || *res.NoResultAccuracy != 0.5 {
		t.Errorf("no-result accuracy = %v, want 0.5", res.NoResultAccuracy)
	}
	if len(res.LatencyMS) != 2 {
		t.Errorf("latency = %v, want p50 and p95", res.LatencyMS)
	}
	row, _ := json.Marshal(res.PerCase[2])
	if want := `{"query":"gamma","k":5,"expect_no_results":true,"correct":false,"retrieved":["a"]}`; string(row) != want {
		t.Errorf("row = %s", row)
	}
}

func TestNoResultAccuracyIsUnknownWithoutSuchCases(t *testing.T) {
	store := &fakeRecaller{byQuery: map[string][]string{"q": {"a"}}}
	res, _ := Evaluate(context.Background(), store, []Case{{Query: "q", RelevantIDs: []string{"a"}}}, Options{})
	if res.NoResultAccuracy != nil {
		t.Errorf("got %v, want nil", *res.NoResultAccuracy)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"no_result_accuracy":null`) {
		t.Errorf("json = %s", raw)
	}
}

func TestCaseFiltersWinOverTheRun(t *testing.T) {
	store := &optsRecaller{seen: map[string]RecallOpts{}}
	run, own := float32(0.1), float32(0.35)
	_, err := Evaluate(context.Background(), store, []Case{
		{Query: "own", ExpectNoResults: true, MinCosine: &own, Type: "semantic", Tag: "t", Source: "s"},
		{Query: "run", ExpectNoResults: true},
	}, Options{Recall: RecallOpts{MinCosine: &run}})
	if err != nil {
		t.Fatal(err)
	}
	if o := store.seen["own"]; *o.MinCosine != own || o.Type != "semantic" || o.Tag != "t" || o.Source != "s" {
		t.Errorf("own = %+v", o)
	}
	if o := store.seen["run"]; *o.MinCosine != run || o.Type != "" || o.Tag != "" || o.Source != "" {
		t.Errorf("one case's filters leaked into the next: %+v", o)
	}
}

func TestLatencySummary(t *testing.T) {
	got := latencySummary([]float64{4, 1, 3, 2})
	// Index 1.5 rounds half to even (2) and 2.85 to 3, as in Python.
	if want := map[string]float64{"p50": 3, "p95": 4}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func writeGold(t *testing.T, lines string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gold.jsonl")
	if err := os.WriteFile(path, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadGoldsetParsesEveryKindOfAnswer(t *testing.T) {
	cases, err := LoadGoldset(writeGold(t,
		`{"query": "a", "judgments": {"x": 3, "y": 1, "z": 0}, "tags": ["dev"]}`+"\n"+
			`{"query": "b", "expect_no_results": true, "min_cosine": 0.35, "type": "semantic", "tag": "t", "source": "s"}`+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	graded, empty := cases[0], cases[1]
	if !reflect.DeepEqual(graded.Relevant(), []string{"x", "y"}) || !reflect.DeepEqual(graded.Tags, []string{"dev"}) {
		t.Errorf("graded = %+v", graded)
	}
	if !empty.ExpectNoResults || empty.MinCosine == nil || *empty.MinCosine != 0.35 ||
		empty.Type != "semantic" || empty.Tag != "t" || empty.Source != "s" {
		t.Errorf("empty = %+v", empty)
	}
}

func TestLoadGoldsetRejectsAmbiguousAnswers(t *testing.T) {
	for line, want := range map[string]string{
		`{"query": "q", "relevant_ids": ["a"], "judgments": {"a": 1}}`:     "exactly one",
		`{"query": "q", "relevant_ids": ["a"], "expect_no_results": true}`: "exactly one",
		`{"query": "q", "judgments": {"a": 4}}`:                            "0..3",
		`{"query": "q", "judgments": {"a": 1.5}}`:                          "0..3",
		`{"query": "q", "judgments": {"a": true}}`:                         "0..3",
		`{"query": "q", "judgments": {"a": 0}}`:                            "at least one",
		`{"query": "q", "expect_no_results": "yes"}`:                       "true or false",
		`{"query": "q", "expect_no_results": false}`:                       "non-empty list",
		`{"query": "q", "relevant_ids": ["a"], "tags": "dev"}`:             "must be a list",
		`{"query": "q", "relevant_ids": ["a"], "k": -1}`:                   "positive integer",
		`["not", "an", "object"]`:                                          "expected a JSON object",
	} {
		_, err := LoadGoldset(writeGold(t, `{"query": "ok", "relevant_ids": ["a"]}`+"\n"+line+"\n"))
		if err == nil || !strings.Contains(err.Error(), "gold.jsonl:2: ") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want line 2 and %q", line, err, want)
		}
	}
}

func TestLoadGoldsetResolvesIDs(t *testing.T) {
	resolve := func(id string) (string, error) {
		if id == "typo" {
			return "", errors.New("no memory with that prefix")
		}
		return id + "-full", nil
	}
	cases, err := LoadGoldsetResolved(writeGold(t,
		`{"query": "a", "relevant_ids": ["x"]}`+"\n"+`{"query": "b", "judgments": {"y": 2}}`+"\n"), resolve)
	if err != nil {
		t.Fatal(err)
	}
	if cases[0].RelevantIDs[0] != "x-full" || cases[1].Judgments["y-full"] != 2 {
		t.Errorf("cases = %+v", cases)
	}
	// A typo must not masquerade as a ranking regression.
	if _, err := LoadGoldsetResolved(writeGold(t, `{"query": "a", "relevant_ids": ["typo"]}`), resolve); err == nil {
		t.Error("an unresolvable id must be an error")
	}
}

func TestCheckBaseline(t *testing.T) {
	m := func(recall, ndcg float64) Metrics {
		return Metrics{"recall_at_k": &recall, "ndcg_at_k": &ndcg, "mrr": &ndcg}
	}
	if f := CheckBaseline(m(0.9, 0.79), m(0.9, 0.8), 0.02); len(f) != 0 {
		t.Errorf("a drop within tolerance failed: %v", f)
	}
	f := CheckBaseline(m(0.9, 0.7), m(0.9, 0.8), 0.02)
	want := []string{"ndcg_at_k: 0.7000 is below the baseline 0.8000 (tolerance 0.02)"}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("got %v, want %v", f, want)
	}
	base := m(0.9, 0.8)
	one := 1.0
	base["no_result_accuracy"] = &one
	if f := CheckBaseline(m(0.9, 0.8), base, 0.02); len(f) != 1 || !strings.Contains(f[0], "nothing") {
		t.Errorf("a metric this run cannot compute must fail: %v", f)
	}
	if f := CheckBaseline(base, m(0.9, 0.8), 0.02); len(f) != 0 {
		t.Errorf("a metric the baseline never recorded is not compared: %v", f)
	}
}

func TestBaselineFileRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	if err := os.WriteFile(path, []byte(`{"dim": 384, "configs": {"semantic": {"mrr": 0.5}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	v := 0.75
	if err := WriteBaseline(path, "hybrid", Metrics{"mrr": &v, "no_result_accuracy": nil}, "model"); err != nil {
		t.Fatal(err)
	}
	for config, want := range map[string]float64{"semantic": 0.5, "hybrid": 0.75} {
		m, err := LoadBaseline(path, config)
		if err != nil || *m["mrr"] != want {
			t.Errorf("%s = %v, %v", config, m, err)
		}
	}
	var doc map[string]any
	raw, _ := os.ReadFile(path)
	_ = json.Unmarshal(raw, &doc)
	if doc["dim"] != 384.0 || doc["embedder"] != "model" || doc["built_at"] == nil {
		t.Errorf("doc = %v", doc)
	}
	if _, err := LoadBaseline(path, "other"); err == nil || !strings.Contains(err.Error(), "no baseline for 'other'") {
		t.Errorf("err = %v", err)
	}
	for _, bad := range []string{"[]", "{bad", `{"configs": []}`} {
		if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := WriteBaseline(path, "hybrid", Metrics{}, "model"); err == nil {
			t.Errorf("%s: overwritten", bad)
		}
	}
}
