package eval

// The retrieval-quality gate: ranks a committed corpus with recorded vectors
// and fails when a gated metric drops below the recorded baseline.
//
// testdata is the generated part of the Python project's tests/fixtures/eval
// (see its README.md for how it is built), baseline included, so the gate also
// holds the two ports to the same ranking.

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

func fixtureScores(t *testing.T, store *memory.MemoryStore, o Options, tweak func(*memory.RecallOpts)) Metrics {
	t.Helper()
	res, err := Evaluate(context.Background(), fixtureRecaller{store, tweak}, fixtureCases(t, "test"), o)
	if err != nil {
		t.Fatal(err)
	}
	return res.Metrics()
}

func TestRankingHasNotRegressed(t *testing.T) {
	store := loadFixture(t)
	entity := float32(0.15)
	for name, c := range map[string]struct {
		opts  Options
		tweak func(*memory.RecallOpts)
	}{
		"semantic":      {opts: Options{DefaultMode: "semantic"}},
		"hybrid":        {},
		"hybrid+rrf":    {opts: Options{Recall: RecallOpts{Fusion: "rrf"}}},
		"hybrid+entity": {opts: Options{Recall: RecallOpts{Entity: &entity}}},
		"hybrid+cards": {tweak: func(o *memory.RecallOpts) {
			o.Expand = &memory.ExpandSpec{Rels: []string{"derived_from"}, Depth: 1, Cap: 6,
				Score: 0.9, Decay: 1, Rerank: true, ScoreBy: "query"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			recorded, err := LoadBaseline(filepath.Join("testdata", "baseline.json"), name)
			if err != nil {
				t.Fatal(err)
			}
			got := fixtureScores(t, store, c.opts, c.tweak)
			for _, f := range CheckBaseline(got, recorded, DefaultTolerance) {
				t.Error(f)
			}
			for metric, v := range got {
				if want := recorded[metric]; v != nil && want != nil && math.Abs(*v-*want) > 1e-6 {
					t.Logf("%s = %.6f, Python recorded %.6f", metric, *v, *want)
				}
			}
		})
	}
}

// A gate that cannot fail protects nothing: nearly ignoring cosine similarity
// must trip it.
func TestADamagedRankingIsCaught(t *testing.T) {
	recorded, err := LoadBaseline(filepath.Join("testdata", "baseline.json"), "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	damaged := fixtureScores(t, loadFixture(t), Options{}, func(o *memory.RecallOpts) {
		o.Weights = memory.DefaultWeights()
		o.Weights.Cosine = 0.05
	})
	if len(CheckBaseline(damaged, recorded, DefaultTolerance)) == 0 {
		t.Error("the gate passed a damaged ranking")
	}
}

func TestFixtureHasTheDocumentedShape(t *testing.T) {
	empty, binary := 0, 0
	for _, c := range fixtureCases(t, "") {
		if c.ExpectNoResults {
			empty++
		}
		if len(c.RelevantIDs) > 0 {
			binary++
		}
	}
	dev, test := len(fixtureCases(t, "dev")), len(fixtureCases(t, "test"))
	if dev < 20 || test < 40 || empty < 8 || binary < 12 {
		t.Errorf("dev=%d test=%d empty=%d binary=%d", dev, test, empty, binary)
	}
}

func TestAnUnknownQueryFailsLoudly(t *testing.T) {
	_, err := StoreAdapter{loadFixture(t)}.Recall(context.Background(),
		"a query with no recorded vector", 5, RecallOpts{})
	if err == nil || !strings.Contains(err.Error(), "real embedding model") {
		t.Errorf("err = %v", err)
	}
}
