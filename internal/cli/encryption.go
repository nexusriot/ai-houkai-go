package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
)

func init() {
	registerSubcommand("privacy", newPrivacyKeygenCmd)
	registerSubcommand("journal", newJournalEncryptCmd)
	registerSubcommand("journal", newJournalDecryptCmd)
}

func newPrivacyKeygenCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "keygen",
		Short:       "Print a new encryption key. Keep it: nothing can recover it. Touches no store.",
		Args:        cobra.NoArgs,
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintln(cmd.OutOrStdout(), encrypt.GenerateKey())
			return nil
		},
	}
}

func newJournalEncryptCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "encrypt",
		Short: "Seal the journal lines written before the key was set",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			changed, err := storeFromCtx(cmd.Context()).EncryptJournal(cmd.Context(), false)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Sealed %d line(s).\n", changed)
			return nil
		},
	}
}

func newJournalDecryptCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "decrypt",
		Short: "Write the journal plain again and stop asking for the key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			changed, err := storeFromCtx(cmd.Context()).EncryptJournal(cmd.Context(), true)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Opened %d line(s). The journal is no longer encrypted: "+
				"unset %s, or new lines will be sealed again.\n", changed, encrypt.KeyEnv)
			return nil
		},
	}
}
