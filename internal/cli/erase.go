package cli

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() { registerSubcommand("privacy", newPrivacyEraseCmd) }

func newPrivacyEraseCmd() *cobra.Command {
	var scope memory.Scope
	var apply, yes, noVerify bool
	var format string
	cmd := &cobra.Command{
		Use:   "erase",
		Short: "Remove everything written for an owner, agent or session",
		Long: "Remove everything written for an owner, agent or session, from every\n" +
			"file the store keeps. Cannot be undone. Best-effort: read the receipt.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store := storeFromCtx(cmd.Context())
			w := cmd.OutOrStdout()
			printed := func(v any) error {
				b, err := json.MarshalIndent(v, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(w, string(b))
				return nil
			}
			plan, err := store.EraseScope(cmd.Context(), scope, memory.EraseOpts{})
			if err != nil {
				return err
			}
			if !apply {
				if format == "json" {
					return printed(plan)
				}
				fmt.Fprintf(w, "Would erase %v memories, %v in the trash and %v journal entries. "+
					"Run again with --apply.\n", plan["memories"], plan["trash"], plan["journal_entries"])
				return nil
			}
			if !yes && !Confirm(fmt.Sprintf("Erase %v memories and their history for good?", plan["memories"])) {
				fmt.Fprintln(w, "Aborted.")
				return nil
			}
			receipt, err := store.EraseScope(cmd.Context(), scope, memory.EraseOpts{Apply: true, NoVerify: noVerify})
			if err != nil {
				return err
			}
			if format == "json" {
				if err := printed(receipt); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(w, "Erased %v memories, %v in the trash and %v journal entries.\n",
					receipt["memories"], receipt["trash"], receipt["journal_entries"])
				fmt.Fprintf(w, "Receipt: %v\n", receipt["receipt"])
				left, _ := receipt["residue"].([]memory.Residue)
				for _, file := range left {
					fmt.Fprintf(cmd.ErrOrStderr(), "  still found in %s (%d place(s))\n", file.File, file.Hits)
				}
			}
			if complete, _ := receipt["complete"].(bool); !complete {
				// The receipt is the message; the error only sets the exit code.
				cmd.SilenceErrors = true
				return errors.New("the erasure is not complete")
			}
			return nil
		},
	}
	// These take the place of the flags of the same names that every command
	// has: here they say whom to erase, not whom to work as.
	cmd.Flags().StringVar(&scope.OwnerID, "owner", "", "Erase this owner's memories")
	cmd.Flags().StringVar(&scope.AgentID, "agent", "", "… of this agent")
	cmd.Flags().StringVar(&scope.SessionID, "session", "", "… of this session")
	cmd.Flags().BoolVar(&apply, "apply", false, "Erase; without it, only count")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation")
	cmd.Flags().BoolVar(&noVerify, "no-verify", false, "Do not search the store directory afterwards")
	cmd.Flags().StringVarP(&format, "format", "f", "text", "text | json")
	return cmd
}
