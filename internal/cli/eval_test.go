package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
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

// evalJSON runs the command with JSON output, as `houkai --json eval` does.
func evalJSON(t *testing.T, store *memory.MemoryStore, args ...string) map[string]any {
	t.Helper()
	ctx := context.WithValue(context.Background(), storeKey, store)
	ctx = context.WithValue(ctx, cfgKey, defaultConfig())
	ctx = context.WithValue(ctx, fmtKey, FormatJSON)
	cmd := newEvalCmd()
	cmd.SetArgs(args)
	var out map[string]any
	raw := captureStdout(t, func() {
		if err := cmd.ExecuteContext(ctx); err != nil {
			t.Fatal(err)
		}
	})
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	return out
}

func TestEvalByTagReportsEachKindOfCase(t *testing.T) {
	store, gold := evalGold(t)
	plain := evalJSON(t, store, gold)
	if _, ok := plain["by_tag"]; ok {
		t.Error("by_tag was reported without --by-tag")
	}
	out := evalJSON(t, store, gold, "--by-tag")
	byTag := out["by_tag"].(map[string]any)
	total := 0.0
	for _, m := range byTag {
		total += m.(map[string]any)["n"].(float64)
	}
	if total < out["n"].(float64) {
		t.Errorf("the tags hold %v cases of %v", total, out["n"])
	}
	dev := byTag["dev"].(map[string]any)
	if dev["n"].(float64) != 1 || len(dev) != 6 {
		t.Errorf("dev = %v", dev)
	}
	for _, key := range []string{"n", "hit_rate_at_k", "recall_at_k", "mrr", "ndcg_at_k", "no_result_accuracy"} {
		if _, ok := dev[key]; !ok {
			t.Errorf("dev has no %s", key)
		}
	}
	// The graded case is ranked and the empty-answer one only judged.
	if dev["ndcg_at_k"] != 1.0 || dev["no_result_accuracy"] != nil {
		t.Errorf("dev = %v", dev)
	}
	if test := byTag["test"].(map[string]any); test["no_result_accuracy"] != 1.0 || test["ndcg_at_k"] != nil {
		t.Errorf("test = %v", test)
	}

	table := captureStdout(t, func() {
		if err := runCmd(t, store, newEvalCmd(), gold, "--by-tag"); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(table, "By tag") || !strings.Contains(table, "dev") || !strings.Contains(table, "—") {
		t.Errorf("table = %s", table)
	}
}

// The JSON names the configuration under test, so two runs can be told apart.
func TestEvalJSONRecordsTheConfiguration(t *testing.T) {
	store, gold := evalGold(t)
	out := evalJSON(t, store, gold, "--graph", "0.15", "--fusion", "rrf", "--expand-rerank")
	config := out["config"].(map[string]any)
	if config["mode"] != "hybrid" || config["fusion"] != "rrf" || config["expand_rerank"] != true ||
		math.Abs(config["graph"].(float64)-0.15) > 1e-6 || config["diversity"] != nil {
		t.Errorf("config = %v", config)
	}
	// One case asks for its own k and the other takes the default: mixed is -1.
	mixed := filepath.Join(t.TempDir(), "mixed.jsonl")
	raw, _ := os.ReadFile(gold)
	line := strings.Replace(strings.SplitN(string(raw), "\n", 2)[0], `"tags"`, `"k": 2, "tags"`, 1)
	if err := os.WriteFile(mixed, []byte(string(raw)+line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := evalJSON(t, store, mixed); out["k"].(float64) != -1 {
		t.Errorf("k = %v for mixed values, want -1", out["k"])
	}
	table := captureStdout(t, func() {
		if err := runCmd(t, store, newEvalCmd(), mixed, "--by-tag"); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(table, "recall@mixed") {
		t.Errorf("table = %s", table)
	}
}

// `houkai eval GOLDSET` and `houkai eval run GOLDSET` are one command.
func TestEvalRunIsTheDefaultCommand(t *testing.T) {
	store, gold := evalGold(t)
	root := NewRootCmd()
	group, _, err := root.Find([]string{"eval"})
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := root.Find([]string{"eval", "run"})
	if err != nil || run.Name() != "run" || run.Parent() != group {
		t.Fatalf("eval run resolved to %v, %v", run.CommandPath(), err)
	}
	for _, name := range []string{"k", "mode", "fusion", "graph", "entity-weight", "diversity", "dedup",
		"min-cosine", "expand-rerank", "per-case", "tag", "by-tag", "check-baseline", "tolerance",
		"write-baseline"} {
		if group.Flags().Lookup(name) == nil || run.Flags().Lookup(name) == nil {
			t.Errorf("--%s is missing from eval or eval run", name)
		}
	}
	base := filepath.Join(t.TempDir(), "baseline.json")
	if err := runCmd(t, store, newEvalRunCmd("run <goldset.jsonl>"), gold, "--write-baseline", base); err != nil {
		t.Fatal(err)
	}
	if err := runCmd(t, store, newEvalCmd(), gold, "--check-baseline", base); err != nil {
		t.Errorf("the two spellings disagree: %v", err)
	}
}

func TestEvalSpansNameAnAnswerByItsText(t *testing.T) {
	store := newCmdTestStore(t)
	ctx := context.Background()
	for text, source := range map[string]string{
		"webhooks are retried five times before they are dropped": "docs/api.md",
		"postgres vacuum runs nightly":                            "docs/db.md",
	} {
		if _, _, _, err := store.Remember(ctx, text, memory.RememberOpts{Source: source}); err != nil {
			t.Fatal(err)
		}
	}
	write := func(text string) string {
		gold := filepath.Join(t.TempDir(), "gold.jsonl")
		line := fmt.Sprintf(`{"query": "webhooks are retried five times before they are dropped", `+
			`"spans": [{"source": "docs/api.md", "text": %q}]}`+"\n", text)
		if err := os.WriteFile(gold, []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
		return gold
	}
	if out := evalJSON(t, store, write("retried five times")); out["recall_at_k"] != 1.0 || out["mrr"] != 1.0 {
		t.Errorf("out = %v", out)
	}
	err := runCmd(t, store, newEvalCmd(), write("retried six times"))
	if err == nil || !strings.Contains(err.Error(), "no memory from source 'docs/api.md'") {
		t.Errorf("err = %v", err)
	}
}
