package eval

// The retrieval-quality gate: ranks a committed corpus with recorded vectors
// and fails when a gated metric drops below the recorded baseline.
//
// testdata is the generated part of the Python project's tests/fixtures/eval
// (see its README.md for how it is built), baseline included, so the gate also
// holds the two ports to the same ranking. A change that moves the ranking on
// purpose rewrites the recorded metrics in the same commit:
//
//	AI_HOUKAI_UPDATE_BASELINE=1 go test ./internal/eval/ -run TestRankingHasNotRegressed

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// lookupEmbedder only knows the texts it was given vectors for, so a test can
// rank with a real model's vectors without the model. Any other text is an
// error: a test that would silently need the model fails loudly instead.
type lookupEmbedder struct {
	vectors map[string][]float32
	dim     int
}

func (e lookupEmbedder) Dim() int { return e.dim }

func (e lookupEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec, ok := e.vectors[text]
		if !ok {
			return nil, fmt.Errorf("no recorded vector for %q: this test would need the real embedding model", text)
		}
		out[i] = append([]float32(nil), vec...)
	}
	return out, nil
}

type fixtureMeta struct {
	BuiltAt  float64 `json:"built_at"`
	Embedder string  `json:"embedder"`
	Dim      int     `json:"dim"`
}

func readFixture(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

// loadFixture imports the corpus into a fresh store. Every timestamp is
// shifted to now first: recency, expiry and validity are relative to the wall
// clock, so fixed dates would rank differently as the fixture aged.
func loadFixture(t *testing.T) *memory.MemoryStore {
	t.Helper()
	var meta fixtureMeta
	readFixture(t, "baseline.json", &meta)
	var vectors map[string][]float32
	readFixture(t, "queries.json", &vectors)

	dir := t.TempDir()
	shifted := filepath.Join(dir, "corpus.shifted.ahkai")
	shiftCorpus(t, shifted, float64(time.Now().Unix())-meta.BuiltAt)

	backend, err := vector.NewChromem(filepath.Join(dir, "store"), "eval", meta.Dim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(dir, "eval")
	cfg.EmbeddingModel = meta.Embedder
	store := memory.NewMemoryStore(backend, lookupEmbedder{vectors, meta.Dim}, cfg)
	summary, err := store.Import(context.Background(), shifted, memory.ImportOpts{})
	if err != nil || len(summary.Errors) > 0 {
		t.Fatalf("eval fixture did not import: %v %v", err, summary.Errors)
	}
	return store
}

func shiftCorpus(t *testing.T, dst string, shift float64) {
	t.Helper()
	in, err := os.Open(filepath.Join("testdata", "corpus.ahkai"))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	zr, err := gzip.NewReader(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	zw := gzip.NewWriter(out)

	sc := bufio.NewScanner(zr)
	sc.Buffer(nil, 1<<20)
	for header := true; sc.Scan(); header = false {
		line := sc.Bytes()
		if !header {
			var row map[string]any
			if err := json.Unmarshal(line, &row); err != nil {
				t.Fatal(err)
			}
			meta := row["meta"].(map[string]any)
			for _, name := range []string{"created_at", "last_accessed", "expires_at",
				"valid_from", "valid_until", "superseded_at"} {
				if v, _ := meta[name].(float64); v != 0 { // 0 means "never", not a date
					meta[name] = v + shift
				}
			}
			if line, err = json.Marshal(row); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := zw.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func fixtureCases(t *testing.T, split string) []Case {
	t.Helper()
	all, err := LoadGoldset(filepath.Join("testdata", "goldset.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []Case
	for _, c := range all {
		if split == "" || slices.Contains(c.Tags, split) {
			cases = append(cases, c)
		}
	}
	return cases
}

// fixtureRecaller is StoreAdapter plus what the gate's configurations need
// beyond the public options: source cards never answer a case, so all of them
// leave cards out.
type fixtureRecaller struct {
	store *memory.MemoryStore
	tweak func(*memory.RecallOpts)
}

func (r fixtureRecaller) Recall(ctx context.Context, query string, k int, o RecallOpts) ([]Hit, error) {
	opts := storeOpts(o)
	opts.ExcludeTags = []string{"card"}
	if r.tweak != nil {
		r.tweak(&opts)
	}
	res, err := r.store.Recall(ctx, query, k, opts)
	hits := make([]Hit, len(res))
	for i := range res {
		hits[i] = Hit{ID: res[i].ID}
	}
	return hits, err
}

// evalConfigs are the ranking configurations the gate holds, by the names the
// baseline records them under (Python's testing.EVAL_CONFIGS).
var evalConfigs = map[string]struct {
	opts  Options
	tweak func(*memory.RecallOpts)
}{
	"semantic":   {opts: Options{DefaultMode: "semantic"}},
	"hybrid":     {},
	"hybrid+rrf": {opts: Options{Recall: RecallOpts{Fusion: "rrf"}}},
	"hybrid+entity": {tweak: func(o *memory.RecallOpts) {
		o.Weights = memory.DefaultWeights()
		o.Weights.Entity = 0.15
	}},
	"hybrid+cards": {tweak: func(o *memory.RecallOpts) {
		o.Expand = &memory.ExpandSpec{Rels: []string{"derived_from"}, Depth: 1, Cap: 6,
			Score: 0.9, Decay: 1, Rerank: true, ScoreBy: "query"}
	}},
	"hybrid+graph": {tweak: func(o *memory.RecallOpts) { o.Weights = memory.GraphWeights() }},
}

// categories are what kind of question a case is; see the fixture's README.
var categories = []string{"paraphrase", "entity", "span", "lexical", "multihop", "temporal", "noanswer"}

// A category has fewer cases than the whole set, so one case moves it further.
const categoryTolerance = 0.05

type configScores struct {
	metrics    Metrics
	byCategory map[string]TagMetrics
}

func scoreFixture(t *testing.T, store *memory.MemoryStore) map[string]configScores {
	t.Helper()
	cases := fixtureCases(t, "test")
	out := map[string]configScores{}
	for name, c := range evalConfigs {
		res, err := Evaluate(context.Background(), fixtureRecaller{store, c.tweak}, cases, c.opts)
		if err != nil {
			t.Fatal(err)
		}
		kinds, err := MetricsByTag(cases, res, categories)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = configScores{res.Metrics(), kinds}
	}
	return out
}

var (
	gateOnce   sync.Once
	gateScores map[string]configScores
)

// scores ranks the fixture once for every test that only reads the result.
// With AI_HOUKAI_UPDATE_BASELINE=1 it also rewrites the recorded metrics: for
// a change that moves the ranking on purpose, in the same commit.
func scores(t *testing.T) map[string]configScores {
	t.Helper()
	gateOnce.Do(func() {
		gateScores = scoreFixture(t, loadFixture(t))
		if os.Getenv("AI_HOUKAI_UPDATE_BASELINE") == "1" {
			writeFixtureBaseline(t, gateScores)
		}
	})
	if gateScores == nil {
		t.Fatal("the fixture could not be scored")
	}
	return gateScores
}

type fixtureBaseline struct {
	Configs    map[string]Metrics               `json:"configs"`
	Categories map[string]map[string]TagMetrics `json:"categories"`
}

func writeFixtureBaseline(t *testing.T, got map[string]configScores) {
	t.Helper()
	var doc map[string]any
	readFixture(t, "baseline.json", &doc)
	configs, kinds := map[string]Metrics{}, map[string]map[string]TagMetrics{}
	for name, s := range got {
		configs[name], kinds[name] = s.metrics, s.byCategory
	}
	doc["configs"], doc["categories"] = configs, kinds
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("testdata", "baseline.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func configNames() []string {
	names := make([]string, 0, len(evalConfigs))
	for name := range evalConfigs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestRankingHasNotRegressed(t *testing.T) {
	var recorded fixtureBaseline
	readFixture(t, "baseline.json", &recorded)
	got := scores(t)
	for _, name := range configNames() {
		t.Run(name, func(t *testing.T) {
			if recorded.Configs[name] == nil {
				t.Fatalf("no baseline for %s", name)
			}
			for _, f := range CheckBaseline(got[name].metrics, recorded.Configs[name], DefaultTolerance) {
				t.Error(f)
			}
		})
	}
}

// The overall figures can hold while one kind of question gets worse.
func TestNoCategoryHasRegressed(t *testing.T) {
	var recorded fixtureBaseline
	readFixture(t, "baseline.json", &recorded)
	got := scores(t)
	for _, name := range configNames() {
		t.Run(name, func(t *testing.T) {
			for _, kind := range categories {
				want, ok := recorded.Categories[name][kind]
				if !ok {
					t.Fatalf("no baseline for %s of %s", kind, name)
				}
				for _, f := range CheckBaseline(got[name].byCategory[kind].Metrics(),
					want.Metrics(), categoryTolerance) {
					t.Errorf("%s: %s", kind, f)
				}
			}
		})
	}
}

// The baseline is the Python project's own file, so the gate also holds the
// two ports to the same ranking: the tolerances above let a metric drop a
// little, this lets it differ by nothing in either direction.
func TestRankingMatchesThePythonPort(t *testing.T) {
	var recorded fixtureBaseline
	readFixture(t, "baseline.json", &recorded)
	differs := func(got, want *float64) bool {
		return (got == nil) != (want == nil) || (got != nil && math.Abs(*got-*want) > 1e-6)
	}
	show := func(v *float64) string {
		if v == nil {
			return "nothing"
		}
		return fmt.Sprintf("%.6f", *v)
	}
	got := scores(t)
	for _, name := range configNames() {
		for metric, want := range recorded.Configs[name] {
			if v := got[name].metrics[metric]; differs(v, want) {
				t.Errorf("%s %s = %s, Python recorded %s", name, metric, show(v), show(want))
			}
		}
		for _, kind := range categories {
			mine, theirs := got[name].byCategory[kind], recorded.Categories[name][kind]
			if mine.N != theirs.N {
				t.Errorf("%s %s: %d cases, Python recorded %d", name, kind, mine.N, theirs.N)
			}
			for metric, want := range theirs.Metrics() {
				if v := mine.Metrics()[metric]; differs(v, want) {
					t.Errorf("%s %s %s = %s, Python recorded %s", name, kind, metric, show(v), show(want))
				}
			}
		}
	}
}

// A gate that cannot fail protects nothing.
func TestTheGateCanFail(t *testing.T) {
	hybrid := scores(t)["hybrid"].metrics
	raised := Metrics{}
	for name, v := range hybrid {
		raised[name] = v
	}
	more := *hybrid["ndcg_at_k"] + 0.03
	raised["ndcg_at_k"] = &more
	if len(CheckBaseline(hybrid, raised, DefaultTolerance)) == 0 {
		t.Error("the gate passed a run 0.03 below its baseline")
	}
}

// Nearly ignoring cosine similarity must trip the gate.
func TestADamagedRankingIsCaught(t *testing.T) {
	recorded, err := LoadBaseline(filepath.Join("testdata", "baseline.json"), "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	res, err := Evaluate(context.Background(), fixtureRecaller{loadFixture(t), func(o *memory.RecallOpts) {
		o.Weights = memory.DefaultWeights()
		o.Weights.Cosine = 0.05
	}}, fixtureCases(t, "test"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(CheckBaseline(res.Metrics(), recorded, DefaultTolerance)) == 0 {
		t.Error("the gate passed a damaged ranking")
	}
}

func TestScoresAreReproducible(t *testing.T) {
	first, again := scores(t), scoreFixture(t, loadFixture(t))
	for name, s := range first {
		for metric, v := range s.metrics {
			w := again[name].metrics[metric]
			if (v == nil) != (w == nil) || (v != nil && math.Abs(*v-*w) > 1e-4) {
				t.Errorf("%s %s: %v then %v", name, metric, v, w)
			}
		}
	}
}

func TestFixtureHasTheDocumentedShape(t *testing.T) {
	all := fixtureCases(t, "")
	empty, binary, queries := 0, 0, map[string]bool{}
	for _, c := range all {
		if c.ExpectNoResults {
			empty++
		}
		if len(c.RelevantIDs) > 0 {
			binary++
		}
		queries[c.Query] = true
	}
	dev, test := len(fixtureCases(t, "dev")), len(fixtureCases(t, "test"))
	if len(all) < 300 || dev < 60 || test < 200 || empty < 30 || binary < 12 {
		t.Errorf("all=%d dev=%d test=%d empty=%d binary=%d", len(all), dev, test, empty, binary)
	}
	if len(queries) != len(all) {
		t.Error("a query appears twice")
	}
}

func TestEveryCaseIsOfExactlyOneKind(t *testing.T) {
	perKind := map[string]int{}
	for _, c := range fixtureCases(t, "") {
		var kinds []string
		splits := 0
		for _, tag := range c.Tags {
			if slices.Contains(categories, tag) {
				kinds = append(kinds, tag)
				perKind[tag]++
			}
			if tag == "dev" || tag == "test" {
				splits++
			}
		}
		if len(kinds) != 1 || splits != 1 {
			t.Errorf("%q: kinds %v, in %d splits", c.Query, kinds, splits)
			continue
		}
		if (kinds[0] == "noanswer") != c.ExpectNoResults {
			t.Errorf("%q: tagged %s, expect_no_results=%v", c.Query, kinds[0], c.ExpectNoResults)
		}
	}
	for _, kind := range []string{"lexical", "multihop", "temporal", "noanswer"} {
		if perKind[kind] < 30 {
			t.Errorf("%s: only %d cases", kind, perKind[kind])
		}
	}
}

// A set every ranking aces cannot tell a better ranking from a worse one.
// Plain semantic search must miss often enough for a change to show, and the
// kinds must differ, or the tags say nothing.
func TestTheSetLeavesRoomToImprove(t *testing.T) {
	var meta fixtureMeta
	readFixture(t, "baseline.json", &meta)
	if meta.Embedder != "all-MiniLM-L6-v2" {
		t.Fatalf("the fixture was built with %s, not the default model", meta.Embedder)
	}
	got := scores(t)
	semantic := got["semantic"]
	if hit := *semantic.metrics["hit_rate_at_k"]; hit > 0.85 {
		t.Errorf("semantic search already finds %.3f of the answers", hit)
	}
	kinds := semantic.byCategory
	if *kinds["multihop"].HitRateAtK >= *kinds["paraphrase"].HitRateAtK-0.3 {
		t.Errorf("multihop %.3f is no harder than paraphrase %.3f",
			*kinds["multihop"].HitRateAtK, *kinds["paraphrase"].HitRateAtK)
	}
	// What the first gold set could not show: lexical matching earns its keep
	// on identifiers.
	if hybrid := got["hybrid"].byCategory["lexical"]; *hybrid.NDCGAtK <= *kinds["lexical"].NDCGAtK+0.05 {
		t.Errorf("lexical nDCG: hybrid %.3f, semantic %.3f", *hybrid.NDCGAtK, *kinds["lexical"].NDCGAtK)
	}
}

// GraphWeights is recommended for linked stores. That stands only while it
// lifts the questions it is for by two points and costs no kind one.
func TestTheGraphProfileEarnsItsRecommendation(t *testing.T) {
	got := scores(t)
	plain, graph := got["hybrid"].byCategory, got["hybrid+graph"].byCategory
	if *graph["multihop"].NDCGAtK < *plain["multihop"].NDCGAtK+0.02 {
		t.Errorf("multihop nDCG: %.4f with the graph term, %.4f without",
			*graph["multihop"].NDCGAtK, *plain["multihop"].NDCGAtK)
	}
	for _, kind := range categories {
		for metric, before := range map[string]*float64{
			"ndcg_at_k":          plain[kind].NDCGAtK,
			"no_result_accuracy": plain[kind].NoResultAccuracy,
		} {
			after := graph[kind].Metrics()[metric]
			if before != nil && (after == nil || *after < *before-0.01) {
				t.Errorf("%s %s: %v with the graph term, %.4f without", kind, metric, after, *before)
			}
		}
	}
}

func TestMetricsByTagCoverTheCases(t *testing.T) {
	cases := fixtureCases(t, "test")
	res, err := Evaluate(context.Background(), fixtureRecaller{loadFixture(t), nil}, cases, Options{})
	if err != nil {
		t.Fatal(err)
	}
	kinds, err := MetricsByTag(cases, res, categories)
	if err != nil {
		t.Fatal(err)
	}
	n, ranked, weighted := 0, 0, 0.0
	for kind, m := range kinds {
		n += m.N
		if kind != "noanswer" {
			ranked += m.N
			weighted += float64(m.N) * *m.NDCGAtK
		}
	}
	if n != len(cases) {
		t.Errorf("the kinds hold %d cases of %d", n, len(cases))
	}
	none := kinds["noanswer"]
	if none.NDCGAtK != nil || none.NoResultAccuracy == nil ||
		math.Abs(*none.NoResultAccuracy-*res.NoResultAccuracy) > 1e-6 {
		t.Errorf("noanswer = %+v, the run's no-result accuracy %v", none, *res.NoResultAccuracy)
	}
	if math.Abs(weighted/float64(ranked)-res.NDCGAtK) > 1e-4 {
		t.Errorf("nDCG by kind averages to %.6f, the run's is %.6f", weighted/float64(ranked), res.NDCGAtK)
	}
	if _, err := MetricsByTag(cases[:len(cases)-1], res, nil); err == nil ||
		!strings.Contains(err.Error(), "not of these cases") {
		t.Errorf("err = %v", err)
	}
}

func TestAnUnknownQueryFailsLoudly(t *testing.T) {
	_, err := StoreAdapter{loadFixture(t)}.Recall(context.Background(),
		"a query with no recorded vector", 5, RecallOpts{})
	if err == nil || !strings.Contains(err.Error(), "real embedding model") {
		t.Errorf("err = %v", err)
	}
}
