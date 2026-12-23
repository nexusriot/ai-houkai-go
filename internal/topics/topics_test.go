package topics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

var ctx = context.Background()

// axes puts texts about deploys and billing on two axes, anything else on a
// third.
type axes struct{ calls int }

func (a *axes) Dim() int { return 4 }
func (a *axes) Embed(_ context.Context, texts []string) ([][]float32, error) {
	a.calls++
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := []float32{0, 0, 0, 0.01}
		if strings.Contains(t, "deploy") {
			v[0] = 1
		}
		if strings.Contains(t, "bill") {
			v[1] = 1
		}
		if v[0]+v[1] == 0 {
			v[2] = 1
		}
		out[i] = v
	}
	return out, nil
}

// model names a topic for each {name, word} and picks the memories with word.
type model struct {
	topics [][2]string
	prompt string
}

func (m *model) Complete(_ context.Context, _, prompt string, _ bool) (string, error) {
	m.prompt = prompt
	var topics []map[string]any
	for _, t := range m.topics {
		samples := []any{}
		for _, line := range strings.Split(prompt, "\n") {
			var n int
			if _, err := fmt.Sscanf(line, "[%d]", &n); err == nil && strings.Contains(line, t[1]) {
				samples = append(samples, n)
			}
		}
		topics = append(topics, map[string]any{"name": t[0], "description": t[1],
			"keywords": []string{t[1]}, "samples": append(samples, 999, -1, "x", true, nil)})
	}
	body, err := json.Marshal(map[string]any{"topics": topics})
	return "Sure:\n```json\n" + string(body) + "\n```", err
}

func named() *model {
	return &model{topics: [][2]string{{"Release Work", "deploy"}, {"billing", "bill"}}}
}

func newStore(t *testing.T) (*memory.MemoryStore, *axes) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "s")
	backend, err := vector.NewChromem(dir, "docs", 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	embedder := &axes{}
	s := memory.NewMemoryStore(backend, embedder, memory.DefaultStoreConfig(dir, "docs"))
	for i := range 4 {
		remember(t, s, fmt.Sprint("deploy note ", i), memory.RememberOpts{Type: memory.Semantic})
		remember(t, s, fmt.Sprint("billing note ", i), memory.RememberOpts{Type: memory.Episodic})
	}
	remember(t, s, "lunch is at noon", memory.RememberOpts{Type: memory.Semantic})
	return s, embedder
}

func remember(t *testing.T, s *memory.MemoryStore, text string, o memory.RememberOpts) memory.Memory {
	t.Helper()
	m, _, _, err := s.Remember(ctx, text, o)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func propose(t *testing.T, s *memory.MemoryStore, m memory.LLM, given []Topic) Proposal {
	t.Helper()
	plan, err := Propose(ctx, s, m, given, DefaultSample, 0)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func byText(t *testing.T, s *memory.MemoryStore) map[string]memory.Memory {
	t.Helper()
	mems, err := s.ListRecent(ctx, 100, true, true)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]memory.Memory{}
	for _, m := range mems {
		out[m.Text] = m
	}
	return out
}

func equal(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func refused(t *testing.T, err error, part string) {
	t.Helper()
	if !memory.IsValidationError(err) || !strings.Contains(err.Error(), part) {
		t.Fatalf("err = %v, want a validation error with %q", err, part)
	}
}

func TestProposeThenApply(t *testing.T) {
	s, _ := newStore(t)
	plan := propose(t, s, named(), nil)
	equal(t, "topics", []string{plan.Topics[0].Name, plan.Topics[1].Name}, []string{"release-work", "billing"})
	for _, topic := range plan.Topics {
		equal(t, "exemplars of "+topic.Name, len(topic.Exemplars), 4)
	}
	for text, m := range byText(t, s) {
		equal(t, "tags of "+text, len(m.Tags), 0)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var read Proposal
	if err := json.Unmarshal(raw, &read); err != nil {
		t.Fatal(err)
	}
	got, err := Apply(ctx, s, read, DefaultThreshold, false)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "placed", []int{got.Topics["release-work"].Count, got.Topics["billing"].Count, got.Unplaced}, []int{4, 4, 1})
	equal(t, "order", got.Order, []string{"release-work", "billing"})
	equal(t, "examples", len(got.Topics["billing"].Examples), 3)
	mems := byText(t, s)
	equal(t, "tags", mems["deploy note 1"].Tags, []string{"topic:release-work"})
	equal(t, "tags", len(mems["lunch is at noon"].Tags), 0)
	history, err := s.History(ctx, mems["deploy note 1"].ID, false)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "actor", history[len(history)-1].Actor, "topics")
}

func TestAChosenTopicIsNeverReplacedAndNothingIsEmbedded(t *testing.T) {
	s, embedder := newStore(t)
	mine := remember(t, s, "deploy by hand", memory.RememberOpts{Tags: []string{"topic:mine", "x"}})
	plan := propose(t, s, named(), nil)
	before := embedder.calls
	if _, err := Apply(ctx, s, plan, DefaultThreshold, false); err != nil {
		t.Fatal(err)
	}
	equal(t, "embedder calls", embedder.calls, before)
	equal(t, "tags", byText(t, s)[mine.Text].Tags, []string{"topic:mine", "x"})
}

func TestNamesInUseAreOfferedToTheModel(t *testing.T) {
	s, _ := newStore(t)
	remember(t, s, "deploy by hand", memory.RememberOpts{Tags: []string{"topic:releases"}})
	m := named()
	propose(t, s, m, nil)
	head, _, _ := strings.Cut(m.prompt, "Memories:")
	equal(t, "offered", strings.Contains(head, "releases"), true)
}

func TestAStalePlanIsRefused(t *testing.T) {
	s, _ := newStore(t)
	plan := propose(t, s, named(), nil)
	remember(t, s, "deploy something new", memory.RememberOpts{})
	_, err := Apply(ctx, s, plan, DefaultThreshold, false)
	var stale *memory.StalePlanError
	if !errors.As(err, &stale) {
		t.Fatalf("err = %v, want a stale plan", err)
	}
	got, err := Apply(ctx, s, plan, DefaultThreshold, true)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "count", got.Topics["release-work"].Count, 5)
}

func TestAnEditedPlanIsHonoured(t *testing.T) {
	s, _ := newStore(t)
	plan := propose(t, s, named(), nil)
	plan.Topics = plan.Topics[:1]
	plan.Topics[0].Name = "shipping"
	got, err := Assign(ctx, s, plan, DefaultThreshold, false)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "assigned", len(got.Assignments), 4)
	for _, name := range got.Assignments {
		equal(t, "topic", name, "shipping")
	}
	plan.Topics = append(plan.Topics, plan.Topics[0])
	_, err = Assign(ctx, s, plan, DefaultThreshold, false)
	refused(t, err, "twice")
}

func TestUnusableInput(t *testing.T) {
	s, _ := newStore(t)
	for _, given := range [][]Topic{{}, {{}}, {{Name: "!!"}}} {
		_, err := Propose(ctx, s, nil, given, DefaultSample, 0)
		refused(t, err, "")
	}
	_, err := Propose(ctx, s, nil, nil, DefaultSample, 0)
	refused(t, err, "needs a model")
	_, err = Assign(ctx, s, Proposal{Kind: "facts"}, DefaultThreshold, true)
	refused(t, err, "plan")
	for _, threshold := range []float64{2, -2, math.NaN()} {
		_, err = Assign(ctx, s, propose(t, s, named(), nil), threshold, false)
		refused(t, err, "threshold")
	}
}

type vague struct{}

func (vague) Complete(context.Context, string, string, bool) (string, error) {
	return "I cannot help with that.", nil
}

func TestAReplyWithoutTopicsIsAnError(t *testing.T) {
	s, _ := newStore(t)
	if _, err := Propose(ctx, s, vague{}, nil, DefaultSample, 0); err == nil || !strings.Contains(err.Error(), "JSON") {
		t.Fatalf("err = %v", err)
	}
}

func TestSamplingIsRepeatableAndCoversEveryType(t *testing.T) {
	s, _ := newStore(t)
	ids := func(size int) (out []string, types map[memory.MemoryType]bool) {
		rows, err := live(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		types = map[memory.MemoryType]bool{}
		for _, r := range sample(rows, size, 0) {
			out, types[r.Type] = append(out, r.ID), true
		}
		return out, types
	}
	first, types := ids(4)
	again, _ := ids(4)
	equal(t, "sample", again, first)
	equal(t, "size, types", [2]int{len(first), len(types)}, [2]int{4, 2})
	all, _ := ids(100)
	equal(t, "everything", len(all), 9)
}

// The library half of the command line test: no model is needed for given
// topics.
func TestYourOwnTopics(t *testing.T) {
	s, _ := newStore(t)
	plan := propose(t, s, nil, []Topic{{Name: "deploys", Description: "deploy work"}})
	got, err := Apply(ctx, s, plan, DefaultThreshold, false)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "tagged", got.Topics["deploys"].Count, 4)
}
