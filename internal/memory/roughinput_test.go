package memory

// Input nobody should send and everybody does. Port of the store half of
// upstream's tests/test_rough_input.py, test_metrics.py (TestStageLatency) and
// test_doctor.py (TestReadinessDeadline).

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// half is an emoji a client cut in two: the first bytes of U+1F600.
const half = "cut in two \xf0\x9f"

func TestHalfACharacterIsRefusedAndNothingIsWritten(t *testing.T) {
	ctx := context.Background()
	for name, write := range map[string]func(*MemoryStore, string) error{
		"remember": func(s *MemoryStore, _ string) error {
			_, _, _, err := s.Remember(ctx, half, RememberOpts{})
			return err
		},
		"remember source": func(s *MemoryStore, _ string) error {
			_, _, _, err := s.Remember(ctx, "x", RememberOpts{Source: half})
			return err
		},
		"remember tag": func(s *MemoryStore, _ string) error {
			_, _, _, err := s.Remember(ctx, "x", RememberOpts{Tags: []string{half}})
			return err
		},
		"remember_many": func(s *MemoryStore, _ string) error {
			_, err := s.RememberMany(ctx, []RememberItem{{Text: "fine"}, {Text: half}}, 64, "", false)
			return err
		},
		"edit text": func(s *MemoryStore, id string) error {
			text := half
			_, err := s.Edit(ctx, id, EditOpts{Text: &text})
			return err
		},
		"edit source": func(s *MemoryStore, id string) error {
			source := half
			_, err := s.Edit(ctx, id, EditOpts{Source: &source})
			return err
		},
		"recall": func(s *MemoryStore, _ string) error {
			_, err := s.Recall(ctx, half, 5, RecallOpts{})
			return err
		},
		"recall source": func(s *MemoryStore, _ string) error {
			_, err := s.Recall(ctx, "x", 5, RecallOpts{Source: half})
			return err
		},
		"recall_pack": func(s *MemoryStore, _ string) error {
			_, err := s.RecallPack(ctx, half, PackOpts{})
			return err
		},
		"auto_context": func(s *MemoryStore, _ string) error {
			_, err := s.AutoContextPack(ctx, half, AutoContextOpts{})
			return err
		},
		"fact subject": func(s *MemoryStore, _ string) error {
			_, err := s.FactAssert(ctx, half, "is", "x", FactOpts{})
			return err
		},
		"fact object": func(s *MemoryStore, _ string) error {
			_, err := s.FactAssert(ctx, "x", "is", half, FactOpts{})
			return err
		},
		"fact_query": func(s *MemoryStore, _ string) error {
			_, err := s.FactQuery(ctx, FactQueryOpts{Subject: half})
			return err
		},
		"diary": func(s *MemoryStore, _ string) error {
			_, _, err := s.DiaryWrite(ctx, DiaryEntry{Agent: "agent", Entry: half})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			before, _, _, err := s.Remember(ctx, "already here", RememberOpts{})
			if err != nil {
				t.Fatal(err)
			}
			err = write(s, before.ID)
			if !IsValidationError(err) || !strings.Contains(err.Error(), "broken character") {
				t.Errorf("err = %v; want a validation error naming the broken character", err)
			}
			left, err := s.ListRecent(ctx, 10, true, true)
			if err != nil || len(left) != 1 || left[0].Text != "already here" {
				t.Errorf("the store holds %v, %v; want only the first memory", left, err)
			}
		})
	}
}

func TestTheBrokenCharacterIsCountedInCharacters(t *testing.T) {
	err := encodable("żółw \xf0\x9f", "text")
	if err == nil || !strings.Contains(err.Error(), "position 5 ") {
		t.Errorf("err = %v; want position 5", err)
	}
	if err := encodable("a whole emoji \U0001F600 and \ufffd typed on purpose", "text"); err != nil {
		t.Errorf("whole text refused: %v", err)
	}
}

func TestALeastImportanceHasToBeANumber(t *testing.T) {
	s := newTestStore(t)
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err := s.Recall(context.Background(), "x", 5, RecallOpts{MinImportance: float32(v)})
		if !IsValidationError(err) || !strings.Contains(err.Error(), "min_importance") {
			t.Errorf("%v: err = %v", v, err)
		}
	}
	_, err := s.Recall(context.Background(), "x", 5, RecallOpts{Weights: HybridWeights{Cosine: float32(math.NaN())}})
	if !IsValidationError(err) || !strings.Contains(err.Error(), "weights.cosine") {
		t.Errorf("weights: err = %v", err)
	}
}

func TestMoreResultsThanCanBeCountedAreAllOfThem(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	items := make([]RememberItem, 7)
	for i := range items {
		items[i].Text = fmt.Sprintf("note %d", i)
	}
	if _, err := s.RememberMany(ctx, items, 64, "", false); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]RecallOpts{
		"default":   {},
		"hybrid":    {Mode: ModeHybrid},
		"semantic":  {Mode: ModeSemantic},
		"all rows":  {Mode: ModeSemantic, IncludeSuperseded: true, IncludeExpired: true},
		"overfetch": {Overfetch: math.MaxInt},
	} {
		for _, k := range []int{1_000_000_000_000, math.MaxInt} {
			got, err := s.Recall(ctx, "note", k, opts)
			if err != nil || len(got) != 7 {
				t.Errorf("%s, k=%d: %d results, %v; want 7", name, k, len(got), err)
			}
		}
	}
}

func TestEachRecallStageIsTimed(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	for _, text := range []string{"the depot opens at seven", "the depot closes at nine"} {
		if _, _, _, err := s.Remember(ctx, text, RememberOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Recall(ctx, "depot hours", 2, RecallOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recall(ctx, "depot hours", 2, RecallOpts{Mode: ModeHybrid, LexicalIndex: LexicalCorpus}); err != nil {
		t.Fatal(err)
	}
	m, err := s.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stages := m["recall_stage_ms"].(map[string]any)
	for _, name := range []string{"query", "score", "select", "touch", "lexical"} {
		if _, ok := stages[name]; !ok {
			t.Fatalf("stage %q is missing from %v", name, stages)
		}
	}
	if n := stages["query"].(map[string]any)["count"]; n != 2 {
		t.Errorf("query count = %v, want 2", n)
	}
	if n := stages["lexical"].(map[string]any)["count"]; n != 1 {
		t.Errorf("lexical count = %v, want 1", n)
	}
	var parts float64
	for name, v := range stages {
		spent := v.(map[string]any)
		avg, top, sum := spent["avg"].(float64), spent["max"].(float64), spent["sum"].(float64)
		if !(0 <= avg && avg <= top && top <= sum+1e-9) {
			t.Errorf("%s: avg %v, max %v, sum %v", name, avg, top, sum)
		}
		parts += sum
	}
	// The stages are parts of the whole.
	if whole := m["recall_latency_ms"].(map[string]any)["sum"].(float64); parts > whole+0.01 {
		t.Errorf("the stages take %vms of a total of %vms", parts, whole)
	}
}

func TestAStageNotReachedIsNotReported(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.Recall(ctx, "nothing", 0, RecallOpts{}); err != nil {
		t.Fatal(err)
	}
	stages := func() map[string]any {
		m, err := s.Metrics(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return m["recall_stage_ms"].(map[string]any)
	}
	if got := stages(); len(got) != 0 {
		t.Errorf("stages = %v, want none", got)
	}
	if _, _, _, err := s.Remember(ctx, "one", RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recall(ctx, "one", 1, RecallOpts{NoTouch: true}); err != nil {
		t.Fatal(err)
	}
	got := stages()
	if _, ok := got["touch"]; ok {
		t.Errorf("touch was timed without a touch: %v", got)
	}
	if _, ok := got["rerank"]; ok {
		t.Errorf("rerank was timed without a reranker: %v", got)
	}
}

// heldEmbedder waits until released, when told to, and counts what it is asked.
type heldEmbedder struct {
	stubEmbedder
	mu      sync.Mutex
	release chan struct{}
	err     error
	calls   int
}

func (e *heldEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.calls++
	release, err := e.release, e.err
	e.mu.Unlock()
	if release != nil {
		<-release
	}
	if err != nil {
		return nil, err
	}
	return e.stubEmbedder.Embed(ctx, texts)
}

func (e *heldEmbedder) asked() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

// newHungStore is a store whose embedder does not answer until release is
// called; release also waits for a probe that is still out.
func newHungStore(t *testing.T) (s *MemoryStore, emb *heldEmbedder, release func()) {
	t.Helper()
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	emb = &heldEmbedder{stubEmbedder: stubEmbedder{dim: 16}, release: make(chan struct{})}
	s = NewMemoryStore(backend, emb, DefaultStoreConfig(dir, "test"))
	var once sync.Once
	release = func() {
		once.Do(func() { close(emb.release) })
		s.readinessMu.Lock()
		run := s.probeInflight
		s.readinessMu.Unlock()
		if run != nil {
			select {
			case <-run.done:
			case <-time.After(5 * time.Second):
				t.Error("the probe did not finish after the embedder answered")
			}
		}
	}
	t.Cleanup(release)
	return s, emb, release
}

func TestAHungEmbedderIsNotReadyWithinTheDeadline(t *testing.T) {
	s, _, _ := newHungStore(t)
	t0 := time.Now()
	r := s.ReadinessWith(context.Background(), ReadinessOpts{Deadline: 200 * time.Millisecond})
	if d := time.Since(t0); d > 5*time.Second {
		t.Errorf("readiness took %v", d)
	}
	checks := r["checks"].(map[string]any)
	text, _ := checks["embedder"].(map[string]any)["error"].(string)
	if r["ready"] != false || text != "TimeoutError: no answer from the embedder within 0.2s" {
		t.Errorf("ready = %v, embedder error = %q", r["ready"], text)
	}
	if checks["store"].(map[string]any)["ok"] != true {
		t.Errorf("store check = %v", checks["store"])
	}
}

func TestOnlyOneProbeIsInFlight(t *testing.T) {
	s, emb, _ := newHungStore(t)
	ctx := context.Background()
	s.ReadinessWith(ctx, ReadinessOpts{Deadline: 200 * time.Millisecond})
	t0 := time.Now()
	// The first probe's deadline has passed: nothing left to wait for.
	if r := s.ReadinessWith(ctx, ReadinessOpts{Deadline: 200 * time.Millisecond}); r["ready"] != false {
		t.Errorf("ready = %v", r["ready"])
	}
	if d := time.Since(t0); d > 150*time.Millisecond {
		t.Errorf("the second probe waited %v", d)
	}
	if n := emb.asked(); n != 1 {
		t.Errorf("the embedder was asked %d times, want 1", n)
	}
}

func TestRecoveryIsSeenOnceTheEmbedderAnswers(t *testing.T) {
	s, _, release := newHungStore(t)
	ctx := context.Background()
	if r := s.ReadinessWith(ctx, ReadinessOpts{Deadline: 200 * time.Millisecond}); r["ready"] != false {
		t.Fatalf("ready = %v", r["ready"])
	}
	release()
	if r := s.ReadinessWith(ctx, ReadinessOpts{Deadline: 5 * time.Second}); r["ready"] != true {
		t.Errorf("after recovery: %v", r)
	}
}

func TestNoDeadlineWaitsForTheEmbedder(t *testing.T) {
	s, _, release := newHungStore(t)
	time.AfterFunc(200*time.Millisecond, release)
	if r := s.Readiness(context.Background(), 0); r["ready"] != true {
		t.Errorf("readiness = %v", r)
	}
}

func TestFailureTTLCachesAFailure(t *testing.T) {
	s, emb, release := newHungStore(t)
	release()
	emb.mu.Lock()
	emb.err = errors.New("down")
	emb.mu.Unlock()
	ctx := context.Background()
	for range 2 {
		if r := s.ReadinessWith(ctx, ReadinessOpts{FailureTTL: time.Minute}); r["ready"] != false {
			t.Errorf("ready = %v", r["ready"])
		}
	}
	if n := emb.asked(); n != 1 {
		t.Errorf("the embedder was asked %d times, want 1", n)
	}
	if r := s.Readiness(ctx, 0); r["ready"] != false {
		t.Errorf("ready = %v", r["ready"])
	}
	if n := emb.asked(); n != 2 {
		t.Errorf("the embedder was asked %d times, want 2", n)
	}
}
