package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() { registerSubcommand("journal", newJournalCompactCmd) }

// grouped is n with a comma between its thousands.
func grouped(n int64) string {
	digits := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 && digits[i-1] != '-' {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func newJournalCompactCmd() *cobra.Command {
	var keepDays float64
	var before, format string
	cmd := &cobra.Command{
		Use:   "compact",
		Short: "Fold the older part of the journal into one entry per memory",
		Long: "Fold the older part of the journal into one entry per memory.\n\n" +
			"History from that moment on is kept as it is; before it, only the state\n" +
			"each memory had then. Entries that are folded can no longer be undone.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts := memory.CompactOpts{KeepDays: &keepDays}
			if before != "" {
				cut, err := requireTS(before)
				if err != nil {
					return err
				}
				opts.Before = cut
			}
			summary, err := storeFromCtx(cmd.Context()).CompactJournal(cmd.Context(), opts)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			switch {
			case format == "json":
				b, err := json.MarshalIndent(summary, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(w, string(b))
			case summary.Folded == 0:
				fmt.Fprintln(w, "Nothing to fold.")
			default:
				from := time.Unix(0, int64(summary.KeptFrom*1e9)).Format("2006-01-02T15:04:05")
				fmt.Fprintf(w, "Folded %d entries into %d (%s → %s bytes). History is whole from %s.\n",
					summary.Folded, summary.Snapshots, grouped(summary.BytesBefore),
					grouped(summary.BytesAfter), from)
			}
			return nil
		},
	}
	cmd.Flags().Float64Var(&keepDays, "keep-days", 30, "Keep this many days of history as it is")
	cmd.Flags().StringVar(&before, "before", "",
		"Fold what was written before this moment instead (a date, a timestamp, or e.g. 7d)")
	cmd.Flags().StringVarP(&format, "format", "f", "text", "text | json")
	return cmd
}
