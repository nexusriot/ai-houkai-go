package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() {
	registerCommand(newChangesCmd)
	registerSubcommand("journal", newJournalVerifyCmd)
}

// followEvery is how long `changes --follow` sleeps when it has caught up.
var followEvery = time.Second

func newChangesCmd() *cobra.Command {
	var since int64
	var limit int
	var include string
	var follow bool
	cmd := &cobra.Command{
		Use:   "changes",
		Short: "Print what changed in the store, one JSON object per line",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 1 {
				return fmt.Errorf("--limit must be at least 1")
			}
			store := storeFromCtx(cmd.Context())
			if !cmd.Flags().Changed("since") {
				head, err := store.Changes(0, 1, "ids")
				if err != nil {
					return err
				}
				since = head.Head
				if j := store.Journal(); !follow && j != nil {
					// The last 20 entries, however many of them are changes.
					first := since + 1
					if newest := j.Tail(20, memory.ReadOpts{}); len(newest) > 0 {
						first = newest[0].Seq
					}
					since = max(first-1, 0)
				}
			}
			out := json.NewEncoder(cmd.OutOrStdout())
			for {
				page, err := store.Changes(since, limit, include)
				if err != nil {
					return err
				}
				if page.Reset && len(page.Changes) == 0 {
					if err := out.Encode(map[string]any{"kind": memory.ChangeReset, "seq": page.Next}); err != nil {
						return err
					}
				}
				for _, change := range page.Changes {
					if err := out.Encode(change); err != nil {
						return err
					}
				}
				if !follow {
					return nil
				}
				since = page.Next
				if page.Next == page.Head {
					select {
					case <-cmd.Context().Done():
						return nil
					case <-time.After(followEvery):
					}
				}
			}
		},
	}
	cmd.Flags().Int64Var(&since, "since", 0,
		"Journal number to start after (default: the last 20 changes; with --follow, only new ones)")
	cmd.Flags().IntVarP(&limit, "limit", "n", 500, "Most changes to print")
	cmd.Flags().StringVar(&include, "include", "ids", "ids | after | full")
	cmd.Flags().BoolVarP(&follow, "follow", "F", false, "Keep printing new changes")
	return cmd
}

// someSeqs lists the first ten numbers and says how many more there are.
func someSeqs(seqs []int64) string {
	shown := make([]string, 0, 10)
	for _, seq := range seqs[:min(len(seqs), 10)] {
		shown = append(shown, strconv.FormatInt(seq, 10))
	}
	text := strings.Join(shown, ", ")
	if more := len(seqs) - 10; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

func newJournalVerifyCmd() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check the journal files: numbering, checksums, torn lines",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			j := storeFromCtx(cmd.Context()).Journal()
			if j == nil {
				return fmt.Errorf("journal disabled")
			}
			report := j.Verify()
			w := cmd.OutOrStdout()
			if format == "json" {
				b, err := json.MarshalIndent(report, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(w, string(b))
			} else {
				for _, f := range report.Files {
					line := fmt.Sprintf("%s: %d entries", f.Name, f.Entries)
					if f.Unnumbered > 0 {
						line += fmt.Sprintf(", %d without a number", f.Unnumbered)
					}
					fmt.Fprintln(w, line)
					if f.Unreadable > 0 {
						fmt.Fprintf(w, "  %d unreadable line(s)\n", f.Unreadable)
					}
					if len(f.BadCRC) > 0 {
						fmt.Fprintf(w, "  altered since written: seq %s\n", someSeqs(f.BadCRC))
					}
					if len(f.Duplicates) > 0 {
						fmt.Fprintf(w, "  number used twice: seq %s\n", someSeqs(f.Duplicates))
					}
				}
				for _, gap := range report.Gaps {
					fmt.Fprintf(w, "missing: seq %d–%d\n", gap[0], gap[1])
				}
				state := "ok"
				if !report.OK {
					state = "damaged"
				}
				fmt.Fprintf(w, "seq %d–%d: %s\n", report.Oldest, report.Head, state)
			}
			if !report.OK {
				// The report is the message; the error only sets the exit code.
				cmd.SilenceErrors = true
				return errors.New("journal damaged")
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&format, "format", "f", "text", "text | json")
	return cmd
}

// seqNote is the number of an entry as `journal tail` shows it, nothing for
// an entry written before entries were numbered.
func seqNote(e memory.JournalEntry) string {
	if e.Seq == 0 {
		return ""
	}
	return fmt.Sprintf(" seq=%d", e.Seq)
}

// journalEntryFor finds the entry `journal undo` was pointed at: by its
// timestamp when one was given, by its number otherwise.
func journalEntryFor(j *memory.Journal, args []string, seq int64) (*memory.JournalEntry, error) {
	if len(args) == 0 {
		if entry := j.FindBySeq(seq); entry != nil {
			return entry, nil
		}
		return nil, fmt.Errorf("no entry at seq=%d", seq)
	}
	ts, err := strconv.ParseFloat(args[0], 64)
	if err != nil {
		return nil, fmt.Errorf("invalid ts: %w", err)
	}
	entry, err := j.FindByTS(ts, 0)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, fmt.Errorf("no entry at ts=%v", ts)
	}
	return entry, nil
}
