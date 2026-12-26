package cli

import (
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/eval"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

func init() { registerSubcommand("eval", newEvalSignalsCmd) }

func newEvalSignalsCmd() *cobra.Command {
	var since string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "signals",
		Short: "Hold the feedback drawn from use against what was said outright",
		Long: "Hold the feedback drawn from use against what was said outright.\n\n" +
			"Experimental (implicit_feedback). For memories that have both, how often\n" +
			"the two agree: the measure of whether learning from use can be trusted on\n" +
			"this store.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			start, _, err := timeparse.Parse(since)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			j := storeFromCtx(cmd.Context()).Journal()
			if j == nil {
				return fmt.Errorf("journal disabled")
			}
			entries, err := j.Read(memory.ReadOpts{Since: start, IncludeArchives: true})
			if err != nil {
				return err
			}
			report := eval.SignalAgreement(entries)
			if asJSON {
				return gapJSON(cmd, report)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "said outright: %d   drawn from use: %d\n", report.Explicit, report.Implicit)
			kinds := make([]string, 0, len(report.By))
			for how := range report.By {
				kinds = append(kinds, how)
			}
			slices.Sort(kinds)
			for _, how := range kinds {
				row, rate := report.By[how], "-"
				if row.Rate != nil {
					rate = fmt.Sprintf("%.2f", *row.Rate)
				}
				fmt.Fprintf(out, "  %-8s %5d signals, %4d comparable, agreement %s\n", how, row.Signals, row.Compared, rate)
			}
			if report.Rate == nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "Nothing to compare: that takes memories with feedback of both kinds.")
			} else {
				fmt.Fprintf(out, "agreement %.2f over %d\n", *report.Rate, report.Compared)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&since, "since", "30d", "How far back: 30d, 2w, or a date")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit raw JSON")
	return cmd
}
