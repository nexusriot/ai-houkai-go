package memory_test

// Times the operations a change to the store could slow down, at the sizes
// the Python project's scripts/bench.py uses. Nothing gates on the numbers:
// compare two runs on the same machine.
//
//	go test ./internal/memory/ -run '^$' -bench Store -benchtime 100x
//	go test ./internal/memory/ -run '^$' -bench 'Store/1000/' -benchtime 100x
//
// A fixed -benchtime keeps the stores near their nominal size: remember adds
// a row per iteration.

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const (
	benchSeed = 20240501
	benchDim  = 32
)

var (
	benchSizes = []int{1000, 10_000, 25_000}
	benchWords = strings.Fields("cache index deploy tenant vector ledger parser socket thread schema token " +
		"branch review latency backup shard cursor queue signal module")
)

func benchSentence(rng *rand.Rand, i int) string {
	words := make([]string, 12)
	for j := range words {
		words[j] = benchWords[rng.Intn(len(benchWords))]
	}
	return fmt.Sprintf("note %d: %s", i, strings.Join(words, " "))
}

// hashEmbedder is a model-free embedder: the cost measured is the store's.
type hashEmbedder struct{}

func (hashEmbedder) Dim() int { return benchDim }

func (hashEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		h := fnv.New64a()
		h.Write([]byte(text))
		rng := rand.New(rand.NewSource(int64(h.Sum64())))
		v, norm := make([]float32, benchDim), 0.0
		for j := range v {
			v[j] = float32(rng.NormFloat64())
			norm += float64(v[j]) * float64(v[j])
		}
		for j := range v {
			v[j] = float32(float64(v[j]) / math.Sqrt(norm))
		}
		out[i] = v
	}
	return out, nil
}

// benchStore holds rows memories, every one linked to two others.
func benchStore(b *testing.B, rows int) (*memory.MemoryStore, *rand.Rand) {
	b.Helper()
	dir := b.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "store"), "bench", benchDim)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = backend.Close() })
	store := memory.NewMemoryStore(backend, hashEmbedder{}, memory.DefaultStoreConfig(dir, "bench"))

	rng := rand.New(rand.NewSource(benchSeed))
	items := make([]memory.RememberItem, rows)
	for i := range items {
		items[i] = memory.RememberItem{Text: benchSentence(rng, i)}
	}
	ctx := context.Background()
	mems, err := store.RememberMany(ctx, items, 256, memory.PolicyIgnore, false)
	if err != nil {
		b.Fatal(err)
	}
	for i := range mems {
		for range 2 {
			if to := mems[rng.Intn(len(mems))].ID; to != mems[i].ID {
				if err := store.Link(ctx, mems[i].ID, to, memory.RelRelated); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	return store, rand.New(rand.NewSource(int64(benchSeed + rows)))
}

func BenchmarkStore(b *testing.B) {
	ctx := context.Background()
	for _, rows := range benchSizes {
		b.Run(fmt.Sprint(rows), func(b *testing.B) {
			store, rng := benchStore(b, rows)
			queries := make([]string, 60)
			for i := range queries {
				queries[i] = benchSentence(rng, i)
			}
			recall := func(opts memory.RecallOpts) func(*testing.B) {
				opts.NoTouch = true
				return func(b *testing.B) {
					for i := 0; b.Loop(); i++ {
						if _, err := store.Recall(ctx, queries[i%len(queries)], 5, opts); err != nil {
							b.Fatal(err)
						}
					}
				}
			}
			b.Run("recall_semantic", recall(memory.RecallOpts{Mode: memory.ModeSemantic}))
			b.Run("recall_hybrid", recall(memory.RecallOpts{Mode: memory.ModeHybrid}))
			b.Run("recall_hybrid_graph", recall(memory.RecallOpts{
				Mode: memory.ModeHybrid, Weights: memory.GraphWeights()}))
			b.Run("pack", func(b *testing.B) {
				for i := 0; b.Loop(); i++ {
					if _, err := store.RecallPack(ctx, queries[i%len(queries)], memory.PackOpts{
						TokenBudget: memory.DefaultTokenBudget, NoTouch: true}); err != nil {
						b.Fatal(err)
					}
				}
			})
			// Last: it is the one that grows the store.
			b.Run("remember", func(b *testing.B) {
				for i := 0; b.Loop(); i++ {
					if _, _, _, err := store.Remember(ctx, benchSentence(rng, rows+i), memory.RememberOpts{}); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
