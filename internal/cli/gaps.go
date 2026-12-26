package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/eval"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

func init() {
	registerCommand(newGapCmd)
	registerSubcommand("eval", newEvalGapsCmd)
}

// machineFormat is whether a command's own --format asks for JSON, or leaves
// it to the global one that does.
func machineFormat(cmd *cobra.Command, format string) bool {
	return format == "json" || (format == "auto" && fmtFromCtx(cmd.Context()) == FormatJSON)
}

func gapJSON(cmd *cobra.Command, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), string(b))
	return nil
}

func newGapCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gap",
		Short: "Known gaps: what the store is known not to hold",
	}
	cmd.AddCommand(newGapOpenCmd(), newGapListCmd(), newGapResolveCmd(), newGapCheckCmd())
	return cmd
}

func newGapOpenCmd() *cobra.Command {
	var tags []string
	var format string
	cmd := &cobra.Command{
		Use:   "open <question>",
		Short: "Record that the store has no answer to a question",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			gap, isNew, err := storeFromCtx(cmd.Context()).GapOpen(cmd.Context(), args[0], tags, nil)
			if err != nil {
				return err
			}
			if machineFormat(cmd, format) {
				report := memory.GapReport(gap)
				report["new"] = isNew
				return gapJSON(cmd, report)
			}
			said := "open already, asked again"
			if isNew {
				said = "opened"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s  %s\n", fmtID(gap.ID), said)
			return nil
		},
	}
	cmd.Flags().StringArrayVarP(&tags, "tag", "t", nil, "Tag; repeat")
	cmd.Flags().StringVarP(&format, "format", "f", "auto", "auto|json")
	return cmd
}

func newGapListCmd() *cobra.Command {
	var status, format string
	var limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the gaps, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store := storeFromCtx(cmd.Context())
			gaps, err := store.GapList(cmd.Context(), status, limit)
			if err != nil {
				return err
			}
			state, err := store.GapStatus(cmd.Context())
			if err != nil {
				return err
			}
			if machineFormat(cmd, format) {
				reports := make([]map[string]any, len(gaps))
				for i, g := range gaps {
					reports[i] = memory.GapReport(g)
				}
				return gapJSON(cmd, map[string]any{
					"gaps": reports, "open": state.Open, "resolved": state.Resolved,
					"auto_resolve": state.AutoResolve, "threshold": state.Threshold,
					"auto_open": state.AutoOpen, "miss": state.Miss, "auto_opened": state.AutoOpened,
				})
			}
			out := cmd.OutOrStdout()
			for _, g := range gaps {
				answer := ""
				if g.SupersededBy != "" {
					answer = "  -> " + fmtID(g.SupersededBy)
				}
				fmt.Fprintf(out, "%s  asked %dx  %s%s\n", fmtID(g.ID), g.AccessCount+1, g.Text, answer)
			}
			closing := "closed by hand only"
			if state.AutoResolve {
				closing = "closed by itself at similarity " + strconv.FormatFloat(*state.Threshold, 'g', -1, 64)
			}
			opened := ""
			if auto := state.AutoOpened; state.AutoOpen || auto.Open+auto.Resolved > 0 {
				opened = fmt.Sprintf(" %d opened by the store, %d of them answered.",
					auto.Open+auto.Resolved, auto.Resolved)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "%d open, %d resolved; %s.%s\n", state.Open, state.Resolved, closing, opened)
			return nil
		},
	}
	// No -s as upstream has: here that is the store, on every command.
	cmd.Flags().StringVar(&status, "status", "open", "open | resolved | all")
	cmd.Flags().IntVarP(&limit, "limit", "n", 50, "How many to list")
	cmd.Flags().StringVarP(&format, "format", "f", "auto", "auto|json")
	return cmd
}

func newGapResolveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "resolve <gap-id> <answer-id>",
		Short: "Close a gap with the memory that answers it. `houkai restore` reopens it",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			gap, err := storeFromCtx(cmd.Context()).GapResolve(cmd.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s answered by %s\n", fmtID(gap.ID), fmtID(gap.SupersededBy))
			return nil
		},
	}
}

func newGapCheckCmd() *cobra.Command {
	var threshold float64
	var format string
	cmd := &cobra.Command{
		Use:   "check <text>",
		Short: "Show which open gaps a text would close. Changes nothing",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var limit *float64
			if cmd.Flags().Changed("threshold") {
				limit = &threshold
			}
			found, err := storeFromCtx(cmd.Context()).GapMatches(cmd.Context(), args[0], limit)
			if err != nil {
				return err
			}
			if machineFormat(cmd, format) {
				reports := make([]map[string]any, len(found))
				for i, f := range found {
					reports[i] = memory.GapReport(f.Gap)
					reports[i]["similarity"] = f.Similarity
				}
				return gapJSON(cmd, reports)
			}
			for _, f := range found {
				fmt.Fprintf(cmd.OutOrStdout(), "%.2f  %s  %s\n", f.Similarity, fmtID(f.Gap.ID), f.Gap.Text)
			}
			if len(found) == 0 {
				fmt.Fprintln(cmd.ErrOrStderr(), "No open gap is that close.")
			}
			return nil
		},
	}
	cmd.Flags().Float64Var(&threshold, "threshold", 0, "Similarity it takes (default: the store's, or 0.65)")
	cmd.Flags().StringVarP(&format, "format", "f", "auto", "auto|json")
	return cmd
}

// casesFromGaps is the `--gaps` of `eval harvest`: the gaps closed by hand
// within entries, with their answers.
func casesFromGaps(ctx context.Context, store *memory.MemoryStore, entries []memory.JournalEntry) ([]eval.HarvestedCase, error) {
	var gaps, answers []string
	for _, e := range entries {
		if e.Op == "supersede" {
			gaps = append(gaps, e.ID)
			if answer, _ := e.Meta["new_id"].(string); answer != "" {
				answers = append(answers, answer)
			}
		}
	}
	// A gap closed since then may have been opened before.
	closed, err := store.GetMany(ctx, gaps)
	if err != nil {
		return nil, err
	}
	older := map[string]string{}
	for _, m := range closed {
		if memory.IsGap(m) {
			older[m.ID] = m.Text
		}
	}
	alive, err := store.GetMany(ctx, answers)
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool, len(alive))
	for _, m := range alive {
		known[m.ID] = true
	}
	return eval.CasesFromGaps(entries, known, older), nil
}

func newEvalGapsCmd() *cobra.Command {
	var thresholds []float64
	var since string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "gaps",
		Short: "Play the gaps closed by hand through automatic closing",
		Long: "Play the gaps closed by hand through automatic closing.\n\n" +
			"Experimental (gap_resolve). For each similarity: how many of those gaps\n" +
			"the store would have closed with the answer that was chosen (right), with\n" +
			"another memory (wrong), or not at all (missed). Changes nothing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var start float64
			if since != "" {
				var err error
				if start, _, err = timeparse.Parse(since); err != nil {
					return fmt.Errorf("--since: %w", err)
				}
			}
			if len(thresholds) == 0 {
				thresholds = []float64{0.5, 0.6, 0.7}
			}
			store := storeFromCtx(cmd.Context())
			rows := make([]memory.GapReplayReport, len(thresholds))
			for i := range thresholds {
				var err error
				if rows[i], err = store.GapReplay(cmd.Context(), &thresholds[i], start); err != nil {
					return err
				}
			}
			if asJSON {
				return gapJSON(cmd, rows)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, "threshold  gaps  right  wrong  missed  precision  recall")
			shown := func(v *float64) string {
				if v == nil {
					return "-"
				}
				return fmt.Sprintf("%.2f", *v)
			}
			for _, r := range rows {
				fmt.Fprintf(out, "%9.2f %5d %6d %6d %7d %10s %7s\n", r.Threshold, r.Gaps, r.Right, r.Wrong,
					r.Missed, shown(r.Precision), shown(r.Recall))
			}
			if rows[0].Gaps == 0 {
				fmt.Fprintln(cmd.ErrOrStderr(), "No gap closed by hand with an answer stored after it was opened.")
			}
			return nil
		},
	}
	cmd.Flags().Float64SliceVarP(&thresholds, "threshold", "t", nil, "Similarity to try; repeat (default 0.5 0.6 0.7)")
	cmd.Flags().StringVar(&since, "since", "", "How far back: 30d, 2w, or a date")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit raw JSON")
	return cmd
}
