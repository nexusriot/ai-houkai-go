package cli

// Backing up and restoring a whole store.
//
//	houkai backup [DEST]              Back up every collection and what belongs to it.
//	houkai backup list [DIR]          The backups there are.
//	houkai backup verify ARCHIVE      Check a backup's files against its manifest.
//	houkai backup restore ARCHIVE     Put a store back as it was.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// exitError ends the command with a code of its own; what there is to say
// has been printed.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func (e exitError) ExitCode() int { return e.code }

// embedderFor is the embedder the configuration names. A variable so a test
// can do without a provider.
var embedderFor = func(cfg Config) (embed.Embedder, error) {
	switch cfg.EmbedProvider {
	case embed.ProviderOpenAI:
		if cfg.OpenAIKey == "" {
			return nil, fmt.Errorf("OPENAI_API_KEY is required for openai embed provider")
		}
		return embed.NewOpenAI(cfg.OpenAIKey, cfg.OpenAIModel), nil
	case embed.ProviderDigitalOcean:
		if cfg.DOKey == "" {
			return nil, fmt.Errorf("DIGITALOCEAN_TOKEN (or do_api_key in config) is required for digitalocean embed provider")
		}
		return embed.NewDigitalOcean(cfg.DOKey, cfg.DOModel), nil
	}
	return embed.NewOllama(cfg.OllamaURL, cfg.OllamaModel), nil
}

func fmtSize(n int64) string {
	if n >= 1024*1024 {
		return fmt.Sprintf("%.1f MB", float64(n)/1024/1024)
	}
	return fmt.Sprintf("%.1f KB", float64(n)/1024)
}

type backupFlags struct {
	tar, noLock bool
	keep        int
	timeout     float64
	label       string
}

func (f *backupFlags) add(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.tar, "tar", false, "One .ahkbak.tar file instead of a directory")
	cmd.Flags().IntVar(&f.keep, "keep", 0, "Then delete all but the newest N backups of this store there")
	cmd.Flags().BoolVar(&f.noLock, "no-lock", false, "Do not wait for writers")
	cmd.Flags().Float64Var(&f.timeout, "timeout", 30, "How long to wait for writers (s)")
	cmd.Flags().StringVar(&f.label, "label", "", "A note kept in the backup")
}

// run backs the store up; the store is opened here, so that one that is not
// there is reported and not made.
func (f *backupFlags) run(cmd *cobra.Command, args []string) error {
	cfg := cfgFromCtx(cmd.Context())
	if cmd.Flags().Changed("keep") && f.keep < 1 {
		return fmt.Errorf("--keep must be at least 1")
	}
	if f.timeout < 0 {
		return fmt.Errorf("--timeout must not be negative")
	}
	store, ok := cmd.Context().Value(storeKey).(*memory.MemoryStore)
	if !ok {
		if _, err := os.Stat(cfg.StorePath); err != nil {
			return fmt.Errorf("store path %s does not exist", cfg.StorePath)
		}
		opened, backend, err := openStore(cfg)
		if err != nil {
			return err
		}
		defer backend.Close()
		store = opened
	}
	dest := memory.DefaultBackupDir
	if len(args) > 0 {
		dest = args[0]
	}
	timeout := time.Duration(f.timeout * float64(time.Second))
	summary, err := store.Backup(cmd.Context(), dest, memory.BackupOpts{
		Tar: f.tar, NoLock: f.noLock, LockTimeout: &timeout, Label: f.label})
	if err != nil {
		return err
	}
	for _, warning := range summary.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", warning)
	}
	if fmtFromCtx(cmd.Context()) == FormatJSON {
		return printJSON(summary)
	}
	total := 0
	for _, c := range summary.Collections {
		total += c.Count
	}
	fmt.Printf("Backup written to %s (%d collection(s), %d memories, %s)\n",
		summary.Path, len(summary.Collections), total, fmtSize(summary.Bytes))
	if f.keep > 0 {
		removed, err := memory.PruneBackups(filepath.Dir(summary.Path), store.Config().Path, f.keep, false)
		for _, old := range removed {
			fmt.Printf("Deleted %s\n", old)
		}
		return err
	}
	return nil
}

func newBackupCmd() *cobra.Command {
	var flags backupFlags
	cmd := &cobra.Command{
		Use:   "backup [DEST]",
		Short: "Back up the whole store, and restore it. Without a command: create",
		Long: `Back up the whole store, and restore it. Without a command: create.

DEST is a directory, or a name ending in .ahkbak (default: ` + memory.DefaultBackupDir + `).`,
		Args:        cobra.MaximumNArgs(1),
		Annotations: withoutStore,
		RunE:        flags.run,
	}
	flags.add(cmd)
	cmd.AddCommand(newBackupCreateCmd(), newBackupListCmd(), newBackupVerifyCmd(), newBackupRestoreCmd())
	return cmd
}

func newBackupCreateCmd() *cobra.Command {
	var flags backupFlags
	cmd := &cobra.Command{
		Use:         "create [DEST]",
		Short:       "Back up every collection, the journal, the trash and the rest",
		Args:        cobra.MaximumNArgs(1),
		Annotations: withoutStore,
		RunE:        flags.run,
	}
	flags.add(cmd)
	return cmd
}

func newBackupListCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "list [DIR]",
		Short:       "List backups, newest first",
		Args:        cobra.MaximumNArgs(1),
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := memory.DefaultBackupDir
			if len(args) > 0 {
				dir = args[0]
			}
			found := memory.ListBackups(dir)
			if fmtFromCtx(cmd.Context()) == FormatJSON {
				return printJSON(found)
			}
			if len(found) == 0 {
				fmt.Printf("No backups in %s.\n", dir)
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "name\tmade\tsize\tmemories\tcollections")
			for _, b := range found {
				memories, what := "", ""
				switch b.State {
				case "legacy":
					what = "legacy (unverified)"
				case "incomplete":
					what = "INCOMPLETE"
				default:
					names := make([]string, len(b.Collections))
					for i, c := range b.Collections {
						names[i] = c.Name
					}
					memories, what = fmt.Sprint(b.Memories()), strings.Join(names, ", ")
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
					filepath.Base(b.Path), fmtTS(b.CreatedAt), fmtSize(b.Bytes), memories, what)
			}
			return w.Flush()
		},
	}
}

func newBackupVerifyCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "verify ARCHIVE",
		Short:       "Check every file of a backup against its manifest",
		Args:        cobra.ExactArgs(1),
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, args []string) error {
			info, err := memory.VerifyBackup(args[0])
			if err != nil {
				return err
			}
			rows := 0
			for _, c := range info.Collections {
				rows += c.RowsExported
			}
			fmt.Printf("%s is whole: %d collection(s), %d memories, made %s\n",
				info.Path, len(info.Collections), rows, fmtTS(info.CreatedAt))
			return nil
		},
	}
}

func newBackupRestoreCmd() *cobra.Command {
	var to string
	var collections []string
	var force, regenerate, dryRun bool
	cmd := &cobra.Command{
		Use:   "restore ARCHIVE",
		Short: "Put a store back as it was when the backup was made",
		Long: `Put a store back as it was when the backup was made.

Stop every server using it first. The whole store is replaced, also when
only some collections are restored. Here --collection names a collection to
restore, not the one to work on.`,
		Args:        cobra.ExactArgs(1),
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := cfgFromCtx(cmd.Context())
			if to == "" {
				to = cfg.StorePath
			}
			source := sidecar.ExpandUser(args[0])
			if st, err := os.Stat(source); err == nil && st.IsDir() && vector.IsStore(source) {
				cmd.SilenceErrors = true
				fmt.Fprintf(cmd.ErrOrStderr(), "%s is a plain copy of a store's directory, made by an older version, "+
					"and cannot be checked.\nTo use it: stop every ai-houkai process, move the present store "+
					"away, and copy this directory to its place:\n    cp -r %s %s\n", source, source, to)
				return exitError{code: 2}
			}
			opts := memory.RestoreOpts{
				Collections: collections, Force: force, RegenerateVectors: regenerate, DryRun: dryRun,
				EmbeddingModel: embedModelName(cfg), EmbedDim: cfg.EmbedDim,
				Actor: "cli", EncryptionKey: cfg.EncryptionKey,
			}
			embedder, err := embedderFor(cfg)
			if err != nil && regenerate {
				return err
			}
			if err == nil {
				opts.Embedder = embedder
			}
			summary, err := memory.RestoreBackup(cmd.Context(), source, to, opts)
			if err != nil {
				return err
			}
			for _, warning := range summary.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", warning)
			}
			if fmtFromCtx(cmd.Context()) == FormatJSON {
				return printJSON(summary)
			}
			verb := "Restored"
			if dryRun {
				verb = "Would restore"
			}
			fmt.Printf("%s %s as of %s:\n", verb, summary.Path, fmtTS(summary.CreatedAt))
			for _, name := range summary.Names() {
				fmt.Printf("  %s: %d memories\n", name, summary.Collections[name])
			}
			if summary.Replaced != nil {
				fmt.Printf("The previous store is in %s\n", *summary.Replaced)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "Where (default: the configured store)")
	cmd.Flags().StringArrayVarP(&collections, "collection", "c", nil, "Only this collection (repeatable)")
	cmd.Flags().BoolVar(&force, "force", false, "Replace an existing store; it is moved aside, not deleted")
	cmd.Flags().BoolVar(&regenerate, "regenerate-vectors", false, "Embed the text again with the configured embedder")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Check the backup and stop")
	return cmd
}
