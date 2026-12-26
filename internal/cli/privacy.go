package cli

import (
	"encoding/json"
	"fmt"
	"github.com/BurntSushi/toml"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/configfile"
	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/privacy"
)

func init() { registerCommand(newPrivacyCmd) }

// CheckEncryption says why the store behind cfg cannot be opened as far as
// its encryption goes: the key could not be read, or the journal is
// encrypted and the key is missing or another. Nothing is written, so a
// wrong key leaves the store directory as it was.
func CheckEncryption(cfg Config) error {
	if cfg.KeyError != "" {
		return encrypt.KeyErrorf("%s", cfg.KeyError)
	}
	return memory.CheckEncryption(memory.StoreConfig{Path: cfg.StorePath, EncryptionKey: cfg.EncryptionKey})
}

// CheckPrivacy says why the privacy settings behind cfg cannot be used, so
// that a binary refuses to start with them: a store that kept running with
// the tier off would write what it was told to take out.
//
// The config files are read again, untyped. ResolveConfig only warns about a
// file it cannot decode in full, and what it had not reached by then keeps
// its default, which for this setting is "off".
func CheckPrivacy(cfg Config) error {
	if err := CheckEncryption(cfg); err != nil {
		return err
	}
	fromEnv := os.Getenv(privacy.Env) != ""
	kindsFromEnv := os.Getenv("AI_HOUKAI_PII_KINDS") != ""
	files, err := configfile.Load()
	if err != nil {
		if !fromEnv {
			return fmt.Errorf("the privacy tier cannot be told: %w", err)
		}
		files = nil
	}
	if value, set := files["privacy"]; set && !fromEnv {
		mode, isText := value.(string)
		if !isText {
			return fmt.Errorf("privacy must be one of: %s — got %v", strings.Join(privacy.Modes, ", "), value)
		}
		// ResolveConfig takes an empty value for the default too.
		// A file that fails to decode is taken as far as the decoder got, in
		// no fixed order: whether the tier made it is chance, so it is refused
		// either way.
		if mode = strings.ToLower(strings.TrimSpace(mode)); mode != "" && (mode != cfg.Privacy || !configDecodes()) {
			return fmt.Errorf("privacy = %q in the config file is not in effect: the file could not be read in full", mode)
		}
	}
	if value, set := files["pii_kinds"]; set && !kindsFromEnv {
		list, isList := value.([]any)
		kinds := make([]string, 0, len(list))
		for _, v := range list {
			kind, isText := v.(string)
			isList = isList && isText
			kinds = append(kinds, kind)
		}
		if !isList {
			return fmt.Errorf("pii_kinds must be a list of kinds")
		}
		if !slices.Equal(kinds, cfg.PIIKinds) || !configDecodes() {
			return fmt.Errorf("pii_kinds in the config file is not in effect: the file could not be read in full")
		}
	}
	return memory.CheckPrivacy(memory.StoreConfig{Privacy: cfg.Privacy, PIIKinds: cfg.PIIKinds})
}

// configDecodes reports whether every config file found decodes in full.
func configDecodes() bool {
	for _, p := range configSearchPaths() {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var scratch Config
		if toml.Unmarshal(data, &scratch) != nil {
			return false
		}
	}
	return true
}

// kindFlags is --kind as the scanner takes it: nil when not given.
func kindFlags(kinds []string) ([]string, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	return privacy.CheckKinds(kinds)
}

func newPrivacyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "privacy",
		Short: "Personal data: find it in a text or in the store",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newPrivacyCheckCmd(), newPrivacyScanCmd())
	return cmd
}

func newPrivacyCheckCmd() *cobra.Command {
	var kinds []string
	var format string
	cmd := &cobra.Command{
		Use:         "check <text>",
		Short:       `Show how a text would be stored under privacy = "redact". Touches no store.`,
		Args:        cobra.ExactArgs(1),
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, args []string) error {
			wanted, err := kindFlags(kinds)
			if err != nil {
				return err
			}
			redacted, found := privacy.Redact(args[0], wanted)
			if format == "json" {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"text": redacted, "kinds": found})
			}
			fmt.Fprintln(cmd.OutOrStdout(), redacted)
			what := "nothing"
			if len(found) > 0 {
				what = strings.Join(found, ", ")
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "found:", what)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&kinds, "kind", nil,
		"Look only for this kind; repeat ("+strings.Join(privacy.AllKinds(), ", ")+")")
	cmd.Flags().StringVarP(&format, "format", "f", "text", "text | json")
	return cmd
}

func newPrivacyScanCmd() *cobra.Command {
	var kinds []string
	var limit int
	var format string
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "List the memories that hold personal data. Reads only; no value is shown.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			wanted, err := kindFlags(kinds)
			if err != nil {
				return err
			}
			report, err := storeFromCtx(cmd.Context()).PIIScan(cmd.Context(), limit, wanted)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if format == "json" {
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				return enc.Encode(report)
			}
			fmt.Fprintf(w, "%d of %d memories hold personal data (privacy = %s)\n",
				report.WithPII, report.Scanned, report.Mode)
			names := make([]string, 0, len(report.ByKind))
			for name := range report.ByKind {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				fmt.Fprintf(w, "  %s: %d\n", name, report.ByKind[name])
			}
			for _, row := range report.Memories {
				fmt.Fprintf(w, "%s  %s\n", fmtID(row.ID), strings.Join(row.Kinds, ", "))
			}
			if report.Truncated {
				fmt.Fprintln(w, "… and more; raise --limit to list them")
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&kinds, "kind", nil, "Look only for this kind; repeat")
	cmd.Flags().IntVar(&limit, "limit", 50, "How many memories to list")
	cmd.Flags().StringVarP(&format, "format", "f", "text", "text | json")
	return cmd
}
