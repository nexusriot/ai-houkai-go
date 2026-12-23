package memory_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/decay"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/reflect"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

type fkFlat struct{}

func (fkFlat) Dim() int { return 2 }
func (fkFlat) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0}
	}
	return out, nil
}

// Neither decay nor reflection takes a fact, even one made episodic by hand.
func TestTheEnginesLeaveFactsAlone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, dir := context.Background(), filepath.Join(t.TempDir(), "s")
	backend, err := vector.NewChromem(dir, "docs", 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	s := memory.NewMemoryStore(backend, fkFlat{}, memory.DefaultStoreConfig(dir, "docs"))
	episodic, zero, facts := memory.Episodic, float32(0), map[string]bool{}
	for _, name := range []string{"a", "b", "c"} {
		if _, _, _, err := s.Remember(ctx, "event "+name, memory.RememberOpts{Type: episodic, Importance: &zero}); err != nil {
			t.Fatal(err)
		}
		res, err := s.FactAssert(ctx, "api", "owns", name, memory.FactOpts{Importance: &zero})
		if err != nil {
			t.Fatal(err)
		}
		facts[res.Memory.ID] = true
		if _, err := s.Edit(ctx, res.Memory.ID, memory.EditOpts{Type: &episodic}); err != nil {
			t.Fatal(err)
		}
	}
	groups, err := reflect.New(s, 0.5, 2, nil).Clusters(ctx)
	if err != nil || len(groups) != 1 || len(groups[0]) != 3 {
		t.Fatalf("clusters = %v, %v; want the three events", groups, err)
	}
	pruned, err := decay.New(s, 0.1, 0.05, nil, 0).Prune(ctx, false)
	if err != nil || len(pruned) != 3 {
		t.Fatalf("pruned = %v, %v; want the three events", pruned, err)
	}
	for _, m := range append(groups[0], pruned...) {
		if facts[m.ID] {
			t.Errorf("a fact was taken: %s", m.Text)
		}
	}
	if left, err := s.FactTimeline(ctx, "api", 10); err != nil || len(left) != 3 {
		t.Errorf("facts left: %v, %v", left, err)
	}
}
