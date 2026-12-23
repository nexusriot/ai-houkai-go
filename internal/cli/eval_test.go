package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/eval"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// evalGold seeds a store and writes a gold set over it: one graded case tagged
// dev, named by id prefix, and one empty-answer case tagged test.
func evalGold(t *testing.T) (*memory.MemoryStore, string) {
	t.Helper()
	store := newCmdTestStore(t)
	for _, text := range []string{"the deploy runbook lives in ops/deploy.md", "postgres vacuum runs nightly"} {
		if err := runCmd(t, store, newRememberCmd(), text); err != nil {
			t.Fatal(err)
		}
	}
	mems, err := store.ListRecent(context.Background(), 10, false, false)
	if err != nil {
		t.Fatal(err)
	}
	id := ""
	for _, m := range mems {
		if strings.HasPrefix(m.Text, "postgres") {
			id = m.ID
		}
	}
	gold := filepath.Join(t.TempDir(), "gold.jsonl")
	lines := fmt.Sprintf(`{"query": "postgres vacuum runs nightly", "tags": ["dev"], "judgments": {%q: 3}}
{"query": "unrelated words", "expect_no_results": true, "min_cosine": 0.99, "tags": ["test"]}
`, id[:8])
	if err := os.WriteFile(gold, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	return store, gold
}

func TestEvalReportsTheNewMetrics(t *testing.T) {
	store, gold := evalGold(t)
	base := filepath.Join(t.TempDir(), "baseline.json")
	if err := runCmd(t, store, newEvalCmd(), gold, "--per-case", "--write-baseline", base); err != nil {
		t.Fatal(err)
	}
	m, err := eval.LoadBaseline(base, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ndcg_at_k", "hit_rate_at_k", "no_result_accuracy"} {
		if m[name] == nil || *m[name] != 1 {
			t.Errorf("%s = %v, want 1", name, m[name])
		}
	}
}

func TestEvalTagSelectsASubset(t *testing.T) {
	store, gold := evalGold(t)
	base := filepath.Join(t.TempDir(), "baseline.json")
	if err := runCmd(t, store, newEvalCmd(), gold, "--tag", "dev", "--write-baseline", base); err != nil {
		t.Fatal(err)
	}
	m, err := eval.LoadBaseline(base, "hybrid+tag=dev")
	if err != nil {
		t.Fatal(err)
	}
	if m["no_result_accuracy"] != nil {
		t.Error("the empty-answer case is tagged test and must not have run")
	}
	err = runCmd(t, store, newEvalCmd(), gold, "--tag", "nope")
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("err = %v", err)
	}
}

func TestEvalBaselineRoundTrip(t *testing.T) {
	store, gold := evalGold(t)
	base := filepath.Join(t.TempDir(), "baseline.json")
	run := func(args ...string) error {
		return runCmd(t, store, newEvalCmd(), append([]string{gold}, args...)...)
	}
	if err := run("--write-baseline", base); err != nil {
		t.Fatal(err)
	}
	if err := run("--check-baseline", base); err != nil {
		t.Errorf("an unchanged ranking failed: %v", err)
	}
	if err := run("--mode", "semantic", "--check-baseline", base); err == nil ||
		!strings.Contains(err.Error(), "no baseline for 'semantic'") {
		t.Errorf("err = %v", err)
	}

	var doc map[string]any
	raw, _ := os.ReadFile(base)
	_ = json.Unmarshal(raw, &doc)
	doc["configs"].(map[string]any)["hybrid"].(map[string]any)["ndcg_at_k"] = 1.5
	raw, _ = json.Marshal(doc)
	if err := os.WriteFile(base, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run("--check-baseline", base); err == nil {
		t.Error("a regression must fail the command")
	}
	if err := run("--check-baseline", base, "--tolerance", "0.6"); err != nil {
		t.Errorf("a drop within --tolerance failed: %v", err)
	}
}

func TestEvalRejectsBadNumbers(t *testing.T) {
	store, gold := evalGold(t)
	for _, args := range [][]string{{"-k", "-1"}, {"-k", "0"}, {"--tolerance", "-0.1"}} {
		if err := runCmd(t, store, newEvalCmd(), append([]string{gold}, args...)...); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}

// The names are keys in baseline files the Python port also reads.
func TestEvalConfigName(t *testing.T) {
	graph, entity := float32(0.15), float32(0.1)
	for want, c := range map[string]struct {
		opts eval.Options
		tag  string
	}{
		"semantic":   {eval.Options{DefaultMode: "semantic", DefaultK: 5, Recall: eval.RecallOpts{Fusion: "weighted"}}, ""},
		"hybrid+rrf": {eval.Options{DefaultMode: "hybrid", DefaultK: 5, Recall: eval.RecallOpts{Fusion: "rrf"}}, ""},
		"hybrid+k=3+graph=0.15+entity=0.1+expand_rerank+tag=dev": {eval.Options{DefaultMode: "hybrid", DefaultK: 3,
			Recall: eval.RecallOpts{Fusion: "weighted", Graph: &graph, Entity: &entity, ExpandRerank: true}}, "dev"},
	} {
		if got := evalConfigName(c.opts, c.tag); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
