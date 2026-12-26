package memory

import (
	"context"
	"strings"
	"testing"
)

// How far and how strongly the graph term spreads is part of the weights.

// graphChain is a — b — c — d, with all the relevance on a.
func graphChain() ([]Memory, []float32) {
	mems := []Memory{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}}
	for i := range mems[:3] {
		mems[i].Links = []Link{{To: mems[i+1].ID, Rel: RelRelated}}
	}
	return mems, []float32{1, 0, 0, 0}
}

func TestGraphSpreadOneStepReachesOnlyTheNeighbour(t *testing.T) {
	mems, seeds := graphChain()
	spread := graphSpread(mems, seeds, 0.85, 1)
	if spread["b"] != 1 || spread["c"] != 0 || spread["d"] != 0 {
		t.Errorf("spread = %v", spread)
	}
}

func TestGraphSpreadMoreStepsReachFurther(t *testing.T) {
	mems, seeds := graphChain()
	spread := graphSpread(mems, seeds, 0.85, 3)
	if max(spread["c"], spread["d"]) <= 0 {
		t.Errorf("spread = %v", spread)
	}
}

func TestGraphDampingIsTheShareHandedOn(t *testing.T) {
	mems, seeds := graphChain()
	seeds[1] = 0.5
	low := graphSpread(mems, seeds, 0.1, 1)
	high := graphSpread(mems, seeds, 0.9, 1)
	if !(low["a"] > low["b"] && high["b"] > high["a"]) {
		t.Errorf("low = %v, high = %v", low, high)
	}
}

func TestGraphSpreadUnsetShapeIsTheDefault(t *testing.T) {
	mems, seeds := graphChain()
	seeds[1] = 0.5
	unset, named := graphSpread(mems, seeds, 0, 0), graphSpread(mems, seeds, DefaultGraphDamping, DefaultGraphIters)
	for id, v := range named {
		if unset[id] != v {
			t.Errorf("%s: %v with the shape unset, %v with the default named", id, unset[id], v)
		}
	}
}

// The weights' own shape is what a recall spreads with, in both fusions.
func TestTheWeightsCarryTheGraphShape(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	var chain []Memory
	// Only the head of the chain matches, so one long step hands its relevance
	// to the second memory and several short ones leave most of it at home:
	// the two shapes order the graph signal differently, which RRF needs to
	// show a difference at all.
	for _, text := range []string{"kubernetes", "postgres vacuum settings",
		"redis cache eviction", "kafka topic retention"} {
		m, _, _, err := store.Remember(ctx, text, RememberOpts{Type: Semantic})
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, m)
	}
	for i := range chain[:3] {
		if err := store.Link(ctx, chain[i].ID, chain[i+1].ID, RelRelated); err != nil {
			t.Fatal(err)
		}
	}
	for _, fusion := range []FusionMode{FusionWeighted, FusionRRF} {
		ranked := func(w HybridWeights) map[string]float32 {
			hits, err := store.Recall(ctx, "kubernetes", 4, RecallOpts{
				Mode: ModeHybrid, Fusion: fusion, Weights: w, NoTouch: true})
			if err != nil {
				t.Fatal(err)
			}
			out := map[string]float32{}
			for _, h := range hits {
				out[h.ID] = h.Score
			}
			return out
		}
		plain := DefaultWeights()
		plain.Graph = 0.2
		named := plain
		named.GraphDamping, named.GraphIters = 0.85, 1
		shaped := plain
		shaped.GraphDamping, shaped.GraphIters = 0.4, 5

		base, same, other := ranked(plain), ranked(named), ranked(shaped)
		differs := false
		for id, score := range base {
			if !graphApproxEq(score, same[id], 1e-6) {
				t.Errorf("%s: naming the default shape moved %s: %v -> %v", fusion, id, score, same[id])
			}
			differs = differs || !graphApproxEq(score, other[id], 1e-6)
		}
		if !differs {
			t.Errorf("%s: damping 0.4 over 5 steps ranked exactly as the default shape", fusion)
		}
	}
}

func TestTheRecommendedGraphProfile(t *testing.T) {
	want := DefaultWeights()
	want.Graph = 0.15
	if got := GraphWeights(); got != want {
		t.Errorf("GraphWeights() = %+v", got)
	}
	if w := GraphWeights(); w.GraphDamping != 0.85 || w.GraphIters != 1 {
		t.Errorf("shape = %v over %d steps", w.GraphDamping, w.GraphIters)
	}
	if DefaultWeights().Graph != 0 {
		t.Error("the graph term must stay off by default")
	}
}

func TestAnUnusableGraphShapeIsRefused(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	if _, _, _, err := store.Remember(ctx, "some memory", RememberOpts{Type: Semantic}); err != nil {
		t.Fatal(err)
	}
	for _, shape := range []struct {
		damping float32
		iters   int
	}{{-0.1, 1}, {1.5, 1}, {0.85, -1}, {0.85, 51}} {
		w := DefaultWeights()
		w.GraphDamping, w.GraphIters = shape.damping, shape.iters
		_, err := store.Recall(ctx, "some memory", 5, RecallOpts{Mode: ModeHybrid, Weights: w})
		if err == nil || !strings.Contains(err.Error(), "graph_") {
			t.Errorf("%+v: err = %v", shape, err)
		}
	}
}
