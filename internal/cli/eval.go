package cli

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/eval"
	"github.com/spf13/cobra"
)

// newEvalCmd scores retrieval quality against a JSONL gold set.
//
// The eval harness existed in Python but was reachable from no surface, and
// had no Go port at all — so the graph damping, the lexical weight and the MMR
// defaults were all tuned by intuition. This is the ruler, in both ports,
// reading the same gold-set format.
func newEvalCmd() *cobra.Command { return newEvalRunCmd("eval <goldset.jsonl>") }

// `houkai eval GOLDSET` was there before `eval` had other commands, so it
// stays, and `houkai eval run GOLDSET` is the same thing under its own name.
func init() {
	registerSubcommand("eval", func() *cobra.Command { return newEvalRunCmd("run <goldset.jsonl>") })
}

func newEvalRunCmd(use string) *cobra.Command {
	var k int
	var mode, fusion string
	var graph, entityWeight, utilityWeight, diversity, dedup, minCosine float32
	var expandRerank, perCase bool
	var byTag bool
	var tag, checkBaseline, writeBaseline string
	var tolerance float64

	cmd := &cobra.Command{
		Use:   use,
		Short: "Score retrieval quality against a gold set",
		Long: "Reports recall@k, precision@k, MRR, MAP, nDCG@k, hit rate, no-result accuracy\nand latency over a JSONL gold set:\n\n" +
			`  {"query": "how do we deploy", "relevant_ids": ["<uuid>"]}` + "\n" +
			`  {"query": "test isolation", "relevant_ids": ["<id>", "<id>"], "k": 3}` + "\n" +
			`  {"query": "deploy", "judgments": {"<id>": 3, "<id>": 1}, "tags": ["dev"]}` + "\n" +
			`  {"query": "pizza topping", "expect_no_results": true, "min_cosine": 0.35}` + "\n\n" +
			`  {"query": "retry policy", "spans": [{"source": "docs/api.md", "text": "five attempts"}]}` + "\n\n" +
			"Each case has exactly one of relevant_ids, judgments (graded 0..3), spans\n" +
			"(any memory of that source containing that text, so the set survives\n" +
			"rechunking) or expect_no_results, and may filter by min_cosine, type, tag or\n" +
			"source. Ids accept unique prefixes as well as full UUIDs.\n\n" +
			"Recall runs read-only, so evaluating never perturbs access-count or recency.\n" +
			"Pass ranking flags to A/B a config: --mode hybrid --fusion rrf --graph 0.15",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Evaluate reads a zero k as "use the default", and a negative one
			// would score against nothing.
			if k < 1 {
				return fmt.Errorf("-k must be >= 1 — got %d", k)
			}
			if !(tolerance >= 0) {
				return fmt.Errorf("--tolerance must be >= 0 — got %g", tolerance)
			}
			store := storeFromCtx(cmd.Context())
			cases, err := eval.LoadGoldsetWith(args[0], eval.StoreResolver(cmd.Context(), store))
			if err != nil {
				return err
			}
			if tag != "" {
				cases = slices.DeleteFunc(cases, func(c eval.Case) bool {
					return !slices.Contains(c.Tags, tag)
				})
				if len(cases) == 0 {
					return fmt.Errorf("no case in %s is tagged %q", args[0], tag)
				}
			}
			opts := eval.Options{
				DefaultK:    k,
				DefaultMode: mode,
				Recall:      eval.RecallOpts{Fusion: fusion, ExpandRerank: expandRerank},
			}
			// Only forward a knob the user actually set: a zero value is a
			// meaningful setting for some of these, absence is not.
			if cmd.Flags().Changed("graph") {
				opts.Recall.Graph = &graph
			}
			if cmd.Flags().Changed("entity-weight") {
				opts.Recall.Entity = &entityWeight
			}
			if cmd.Flags().Changed("utility-weight") {
				opts.Recall.Utility = &utilityWeight
			}
			if cmd.Flags().Changed("diversity") {
				opts.Recall.Diversity = &diversity
			}
			if cmd.Flags().Changed("dedup") {
				opts.Recall.DedupThreshold = &dedup
			}
			if cmd.Flags().Changed("min-cosine") {
				opts.Recall.MinCosine = &minCosine
			}

			res, err := eval.Evaluate(cmd.Context(), eval.StoreAdapter{Store: store},
				cases, opts)
			if err != nil {
				return err
			}

			var kinds map[string]eval.TagMetrics
			if byTag {
				if kinds, err = eval.MetricsByTag(cases, res, nil); err != nil {
					return err
				}
			}

			config := evalConfigName(opts, tag)
			var failures []string
			if checkBaseline != "" {
				recorded, err := eval.LoadBaseline(checkBaseline, config)
				if err != nil {
					return err
				}
				failures = eval.CheckBaseline(res.Metrics(), recorded, tolerance)
			}
			// After the check, so checking and rewriting one file compares with
			// the old scores.
			if writeBaseline != "" {
				if err := eval.WriteBaseline(writeBaseline, config, res.Metrics(),
					embedModelName(cfgFromCtx(cmd.Context()))); err != nil {
					return err
				}
			}
			var regressed error
			if len(failures) > 0 {
				regressed = fmt.Errorf("baseline check failed (%s)", config)
			}

			if fmtFromCtx(cmd.Context()) == FormatJSON {
				out := evalReport{Result: res, Config: evalConfig{
					Mode: mode, Fusion: fusion, Graph: opts.Recall.Graph,
					EntityWeight: opts.Recall.Entity, UtilityWeight: opts.Recall.Utility,
					Diversity:      opts.Recall.Diversity,
					DedupThreshold: opts.Recall.DedupThreshold,
					MinCosine:      opts.Recall.MinCosine, ExpandRerank: expandRerank,
				}}
				if checkBaseline != "" {
					out.BaselineFailures = &failures
				}
				if byTag {
					out.ByTag = &kinds
				}
				if err := printJSON(out); err != nil {
					return err
				}
				return regressed
			}

			ks := "mixed"
			if res.K >= 0 {
				ks = fmt.Sprintf("%d", res.K)
			}
			fmt.Printf("Retrieval eval — %s (%d cases)\n", args[0], res.N)
			fmt.Printf("  recall@%s     %.3f\n", ks, res.RecallAtK)
			fmt.Printf("  precision@%s  %.3f\n", ks, res.PrecisionAtK)
			fmt.Printf("  MRR           %.3f\n", res.MRR)
			fmt.Printf("  MAP           %.3f\n", res.MAP)
			fmt.Printf("  nDCG@%s       %.3f\n", ks, res.NDCGAtK)
			fmt.Printf("  hit rate@%s   %.3f\n", ks, res.HitRateAtK)
			if res.NoResultAccuracy != nil {
				fmt.Printf("  no-result accuracy  %.3f\n", *res.NoResultAccuracy)
			}
			for _, name := range []string{"p50", "p95"} {
				if ms, ok := res.LatencyMS[name]; ok {
					fmt.Printf("  latency %s   %.1f ms\n", name, ms)
				}
			}
			if byTag {
				shown := func(v *float64) string {
					if v == nil {
						return "—"
					}
					return fmt.Sprintf("%.3f", *v)
				}
				fmt.Println("\nBy tag")
				fmt.Printf("  %-20s %5s  %10s %9s %6s %7s %9s\n", "tag", "cases",
					"hit rate@"+ks, "recall@"+ks, "MRR", "nDCG@"+ks, "no-result")
				for _, name := range eval.Tags(cases) {
					m := kinds[name]
					fmt.Printf("  %-20s %5d  %10s %9s %6s %7s %9s\n", truncate(name, 20), m.N,
						shown(m.HitRateAtK), shown(m.RecallAtK), shown(m.MRR), shown(m.NDCGAtK),
						shown(m.NoResultAccuracy))
				}
			}
			if perCase {
				fmt.Println()
				for _, c := range res.PerCase {
					if c.ExpectNoResults {
						verdict := "NOT EMPTY"
						if c.Correct {
							verdict = "empty"
						}
						fmt.Printf("  %-50s k=%-3d %s\n", truncate(c.Query, 50), c.K, verdict)
						continue
					}
					fmt.Printf("  %-50s k=%-3d recall=%.3f RR=%.3f nDCG=%.3f\n",
						truncate(c.Query, 50), c.K, c.RecallAtK, c.RR, c.NDCGAtK)
				}
			}
			if checkBaseline != "" {
				for _, line := range failures {
					fmt.Fprintln(os.Stderr, "REGRESSION", line)
				}
				if regressed == nil {
					fmt.Fprintf(os.Stderr, "Baseline check passed (%s, tolerance %g).\n",
						config, tolerance)
				}
			}
			return regressed
		},
	}
	cmd.Flags().IntVarP(&k, "k", "k", 5, "Default top-k when a case omits it")
	cmd.Flags().StringVar(&mode, "mode", "hybrid", "semantic | hybrid")
	cmd.Flags().StringVar(&fusion, "fusion", "weighted", "weighted | rrf")
	cmd.Flags().Float32Var(&graph, "graph", 0, "Graph-proximity weight (hybrid only)")
	cmd.Flags().Float32Var(&entityWeight, "entity-weight", 0, "Shared-name weight (hybrid only)")
	cmd.Flags().Float32Var(&utilityWeight, "utility-weight", 0, "Feedback weight (hybrid only)")
	cmd.Flags().Float32Var(&diversity, "diversity", 0, "MMR λ in [0,1]")
	cmd.Flags().Float32Var(&dedup, "dedup", 0, "Drop near-duplicates above this cosine")
	cmd.Flags().Float32Var(&minCosine, "min-cosine", 0, "Absolute relevance floor")
	cmd.Flags().BoolVar(&expandRerank, "expand-rerank", false,
		"Merge graph-expanded nodes into the pool before top-k")
	cmd.Flags().BoolVar(&perCase, "per-case", false, "Show a row per query")
	cmd.Flags().StringVar(&tag, "tag", "", "Evaluate only the cases carrying this tag")
	cmd.Flags().BoolVar(&byTag, "by-tag", false,
		"Also report the metrics over the cases of each tag, to see which kind of question the ranking is weak at")
	cmd.Flags().StringVar(&checkBaseline, "check-baseline", "",
		"Exit 1 if a gated metric fell below this baseline file")
	cmd.Flags().Float64Var(&tolerance, "tolerance", eval.DefaultTolerance,
		"Allowed drop for --check-baseline")
	cmd.Flags().StringVar(&writeBaseline, "write-baseline", "",
		"Record this run's metrics in a baseline file")
	return cmd
}

// evalReport is the JSON output: the scores plus the configuration they belong
// to, without which numbers from two A/B runs cannot be told apart.
type evalReport struct {
	eval.Result
	BaselineFailures *[]string                   `json:"baseline_failures,omitempty"`
	ByTag            *map[string]eval.TagMetrics `json:"by_tag,omitempty"`
	Config           evalConfig                  `json:"config"`
}

type evalConfig struct {
	Mode           string   `json:"mode"`
	Fusion         string   `json:"fusion"`
	Graph          *float32 `json:"graph"`
	EntityWeight   *float32 `json:"entity_weight"`
	UtilityWeight  *float32 `json:"utility_weight"`
	Diversity      *float32 `json:"diversity"`
	DedupThreshold *float32 `json:"dedup_threshold"`
	MinCosine      *float32 `json:"min_cosine"`
	ExpandRerank   bool     `json:"expand_rerank"`
}

// evalConfigName names a ranking configuration, so a baseline is only ever
// compared with a run of the same one. Defaults are left out: "semantic",
// "hybrid+rrf". The names match Python's, so the ports can share a baseline.
func evalConfigName(o eval.Options, tag string) string {
	parts := []string{o.DefaultMode}
	if o.Recall.Fusion != "weighted" {
		parts = append(parts, o.Recall.Fusion)
	}
	if o.DefaultK != 5 {
		parts = append(parts, fmt.Sprintf("k=%d", o.DefaultK))
	}
	for _, knob := range []struct {
		name  string
		value *float32
	}{
		{"graph", o.Recall.Graph}, {"entity", o.Recall.Entity}, {"utility", o.Recall.Utility},
		{"diversity", o.Recall.Diversity}, {"dedup", o.Recall.DedupThreshold},
		{"min_cosine", o.Recall.MinCosine},
	} {
		if knob.value != nil {
			parts = append(parts, fmt.Sprintf("%s=%.6g", knob.name, *knob.value))
		}
	}
	if o.Recall.ExpandRerank {
		parts = append(parts, "expand_rerank")
	}
	if tag != "" {
		parts = append(parts, "tag="+tag)
	}
	return strings.Join(parts, "+")
}
