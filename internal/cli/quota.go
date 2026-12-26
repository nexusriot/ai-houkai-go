package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/spf13/cobra"
)

func init() {
	registerCommand(newQuotaCmd)
	registerSubcommand("links", newLinksReindexCmd)
}

const noQuota = "No quota is set (AI_HOUKAI_MAX_MEMORIES, or [quota] max_memories in config.toml)."

// errSaid fails a command that has already said why.
func errSaid(cmd *cobra.Command, msg string) error {
	fmt.Fprintln(cmd.ErrOrStderr(), msg)
	cmd.SilenceErrors = true
	return errors.New(msg)
}

func newQuotaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "quota",
		Short: "The cap on how many memories are kept.",
	}
	cmd.AddCommand(newQuotaStatusCmd(), newQuotaPlanCmd(), newQuotaEvictCmd())
	return cmd
}

func newQuotaStatusCmd() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the cap and how much of it is used.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			status, err := storeFromCtx(cmd.Context()).QuotaStatus(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			switch {
			case format == "json" || (format == "auto" && fmtFromCtx(cmd.Context()) == FormatJSON):
				b, _ := json.MarshalIndent(status, "", "  ")
				fmt.Fprintln(out, string(b))
			case status == nil:
				fmt.Fprintln(out, noQuota)
			default:
				fmt.Fprintf(out, "%v of %v memories (%v%%), policy: %v\n",
					status["used"], status["max"], status["pct"], status["policy"])
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&format, "format", "f", "auto", "auto|json")
	return cmd
}

// evictionTarget is --to, or nil for the mark below the cap; an error when
// there is neither.
func evictionTarget(cmd *cobra.Command, to int) (*int, error) {
	if cmd.Flags().Changed("to") {
		if to < 0 {
			return nil, fmt.Errorf("--to must be at least 0")
		}
		return &to, nil
	}
	status, err := storeFromCtx(cmd.Context()).QuotaStatus(cmd.Context())
	if err != nil {
		return nil, err
	}
	if status == nil {
		return nil, errSaid(cmd, noQuota)
	}
	return nil, nil
}

func evictionLines(cmd *cobra.Command, store *memory.MemoryStore, plan []memory.Eviction) {
	const most = 200
	shown := plan[:min(most, len(plan))]
	ids := make([]string, len(shown))
	for i, e := range shown {
		ids[i] = e.ID
	}
	texts := map[string]string{}
	if mems, err := store.GetMany(cmd.Context(), ids); err == nil {
		for _, m := range mems {
			text := []rune(strings.ReplaceAll(m.Text, "\n", " "))
			texts[m.ID] = string(text[:min(60, len(text))])
		}
	}
	out := cmd.OutOrStdout()
	for _, e := range shown {
		fmt.Fprintf(out, "  %s  %-10s  %-10s  %s\n", e.ID[:min(8, len(e.ID))], e.Reason, e.Type, texts[e.ID])
	}
	if len(plan) > most {
		fmt.Fprintf(out, "  … and %d more\n", len(plan)-most)
	}
}

func newQuotaPlanCmd() *cobra.Command {
	var to int
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Show what an eviction would remove. Removes nothing.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			until, err := evictionTarget(cmd, to)
			if err != nil {
				return err
			}
			store := storeFromCtx(cmd.Context())
			plan, err := store.EvictionPlan(cmd.Context(), until)
			if err != nil {
				return err
			}
			if len(plan) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "Nothing would go.")
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%d memories would go:\n", len(plan))
			evictionLines(cmd, store, plan)
			return nil
		},
	}
	cmd.Flags().IntVar(&to, "to", 0, "How many memories to leave")
	return cmd
}

func newQuotaEvictCmd() *cobra.Command {
	var to int
	var yes bool
	cmd := &cobra.Command{
		Use:   "evict",
		Short: "Move the least valuable memories to the trash. Expired ones are deleted.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			until, err := evictionTarget(cmd, to)
			if err != nil {
				return err
			}
			store := storeFromCtx(cmd.Context())
			plan, err := store.EvictionPlan(cmd.Context(), until)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(plan) == 0 {
				fmt.Fprintln(out, "Nothing to evict.")
				return nil
			}
			evictionLines(cmd, store, plan)
			if !yes && !Confirm(fmt.Sprintf("Evict %d memories?", len(plan))) {
				fmt.Fprintln(out, "Aborted.")
				return nil
			}
			gone, err := store.Evict(cmd.Context(), until)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Evicted %d memories.\n", len(gone))
			return nil
		},
	}
	cmd.Flags().IntVar(&to, "to", 0, "How many memories to leave")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Do not ask")
	return cmd
}

func newLinksReindexCmd() *cobra.Command {
	var check bool
	cmd := &cobra.Command{
		Use:   "reindex",
		Short: "Index incoming links, so that asking what points at a memory is quick.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := storeFromCtx(cmd.Context()).LinksReindex(cmd.Context(), check)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !check {
				fmt.Fprintf(out, "Indexed %d link(s); %d memories updated.\n", report.Edges, len(report.Differing))
				return nil
			}
			if !report.Built {
				cmd.SilenceErrors = true
				fmt.Fprintln(out, "Not indexed yet: run `houkai links reindex`.")
				return errors.New("not indexed")
			}
			if len(report.Differing) > 0 {
				short := make([]string, 0, 10)
				for _, id := range report.Differing[:min(10, len(report.Differing))] {
					short = append(short, id[:min(8, len(id))])
				}
				cmd.SilenceErrors = true
				fmt.Fprintf(out, "%d memories list the wrong incoming links: %s\n",
					len(report.Differing), strings.Join(short, ", "))
				return errors.New("the index differs")
			}
			fmt.Fprintf(out, "%d link(s), index is right.\n", report.Edges)
			return nil
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "Only compare the index with the links; exit 1 if it differs")
	return cmd
}
