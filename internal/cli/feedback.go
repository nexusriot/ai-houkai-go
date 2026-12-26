package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/eval"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

func init() {
	registerCommand(newFeedbackCmd)
	registerSubcommand("eval", newEvalHarvestCmd)
}

// shownMemory is a memory as `show` prints it: with what the feedback on it
// comes to, which is derived and so not a field of the memory.
type shownMemory struct {
	memory.Memory
	Utility float64 `json:"utility"`
}

func round4(f float64) float64 { return math.Round(f*1e4) / 1e4 }

func newFeedbackCmd() *cobra.Command {
	var helpful, unhelpful, wrong bool
	var weight float64
	var query, format string
	cmd := &cobra.Command{
		Use:   "feedback <id> [id...]",
		Short: "Say whether recalled memories helped",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var given []memory.FeedbackSignal
			for _, s := range []struct {
				on     bool
				signal memory.FeedbackSignal
			}{{helpful, memory.FeedbackHelpful}, {unhelpful, memory.FeedbackUnhelpful}, {wrong, memory.FeedbackWrong}} {
				if s.on {
					given = append(given, s.signal)
				}
			}
			if len(given) != 1 {
				return fmt.Errorf("give exactly one of --helpful, --unhelpful, --wrong")
			}
			if !(weight >= 0 && weight <= 1) {
				return fmt.Errorf("--weight must be between 0 and 1 — got %g", weight)
			}
			store := storeFromCtx(cmd.Context())
			full := make([]string, len(args))
			for i, prefix := range args {
				m, err := store.GetByID(cmd.Context(), prefix)
				if err != nil {
					return err
				}
				full[i] = m.ID
			}
			rated, err := store.Feedback(cmd.Context(), full, given[0],
				memory.FeedbackOpts{Weight: &weight, Query: query})
			if err != nil {
				return err
			}
			report := memory.FeedbackReport(full, rated, given[0])
			out := cmd.OutOrStdout()
			if format == "json" || (format == "auto" && fmtFromCtx(cmd.Context()) == FormatJSON) {
				b, err := json.MarshalIndent(report, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(out, string(b))
				return nil
			}
			for _, m := range rated {
				fmt.Fprintf(out, "%s  utility %.2f\n", fmtID(m.ID), m.Utility())
			}
			if hint, ok := report["hint"].(string); ok {
				fmt.Fprintln(cmd.ErrOrStderr(), hint)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&helpful, "helpful", false, "They helped")
	cmd.Flags().BoolVar(&unhelpful, "unhelpful", false, "They were of no use")
	cmd.Flags().BoolVar(&wrong, "wrong", false, "What they say is not so")
	cmd.Flags().Float64Var(&weight, "weight", 1.0, "How much this counts")
	cmd.Flags().StringVar(&query, "query", "", "What was asked; kept only with feedback_log_queries")
	cmd.Flags().StringVarP(&format, "format", "f", "auto", "auto|json")
	return cmd
}

func newEvalHarvestCmd() *cobra.Command {
	var since, outPath string
	var implicit, gaps bool
	cmd := &cobra.Command{
		Use:   "harvest",
		Short: "Make a gold set from the feedback given since then",
		Long: "Make a gold set from the feedback given since then.\n\n" +
			"Needs feedback that says what was asked: `feedback_log_queries = true` in\n" +
			"config.toml (or AI_HOUKAI_FEEDBACK_LOG_QUERIES=1) while it was given.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			start, _, err := timeparse.Parse(since)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			store := storeFromCtx(cmd.Context())
			j := store.Journal()
			if j == nil {
				return fmt.Errorf("journal disabled")
			}
			entries, err := j.Read(memory.ReadOpts{Since: start, IncludeArchives: true})
			if err != nil {
				return err
			}
			var rated []string
			for _, e := range entries {
				if e.Op == "feedback" {
					rated = append(rated, e.ID)
				}
			}
			alive, err := store.GetMany(cmd.Context(), rated)
			if err != nil {
				return err
			}
			known := make(map[string]bool, len(alive))
			for _, m := range alive {
				known[m.ID] = true
			}
			cases := eval.CasesFromFeedback(entries, known, implicit)
			if gaps {
				more, err := casesFromGaps(cmd.Context(), store, entries)
				if err != nil {
					return err
				}
				cases = append(cases, more...)
			}
			var text bytes.Buffer
			enc := json.NewEncoder(&text)
			enc.SetEscapeHTML(false)
			for _, c := range cases {
				if err := enc.Encode(c); err != nil {
					return err
				}
			}
			if outPath == "" {
				if _, err := cmd.OutOrStdout().Write(text.Bytes()); err != nil {
					return err
				}
			} else if err := os.WriteFile(outPath, text.Bytes(), 0o644); err != nil {
				return err
			}
			note := "No case: that takes feedback marked helpful, with the question it was about " +
				"(feedback_log_queries)."
			if len(cases) > 0 {
				note = fmt.Sprintf("%d case(s).", len(cases))
			}
			fmt.Fprintln(cmd.ErrOrStderr(), note)
			return nil
		},
	}
	cmd.Flags().StringVar(&since, "since", "30d", "How far back: 30d, 2w, or a date")
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "Write here, not to stdout")
	cmd.Flags().BoolVar(&gaps, "gaps", false, "Also the gaps closed by hand, with their answers")
	cmd.Flags().BoolVar(&implicit, "implicit", false, "Also feedback the store drew from use (implicit_feedback)")
	return cmd
}
