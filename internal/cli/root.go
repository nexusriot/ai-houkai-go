package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/drain"
	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/entities"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
	"github.com/nexusriot/ai-houkai-go/internal/version"
	"github.com/spf13/cobra"
)

type ctxKey string

const storeKey ctxKey = "store"
const cfgKey ctxKey = "cfg"
const fmtKey ctxKey = "fmt"
const backendKey ctxKey = "backend"

// storeFromCtx retrieves the MemoryStore from context.
func storeFromCtx(ctx context.Context) *memory.MemoryStore {
	return ctx.Value(storeKey).(*memory.MemoryStore)
}

func cfgFromCtx(ctx context.Context) Config {
	return ctx.Value(cfgKey).(Config)
}

func backendFromCtx(ctx context.Context) *vector.ChromemBackend {
	return ctx.Value(backendKey).(*vector.ChromemBackend)
}

func fmtFromCtx(ctx context.Context) OutputFormat {
	v, _ := ctx.Value(fmtKey).(OutputFormat)
	if v == "" {
		return FormatAuto
	}
	return v
}

// extraCommands are top-level commands registered by the file that defines
// them (from an init function), so adding one touches no shared list.
var extraCommands []func() *cobra.Command

// extraSubcommands are subcommands added to an existing top-level group, by
// the group's name ("journal", "links", "eval", ...).
var extraSubcommands = map[string][]func() *cobra.Command{}

// registerCommand adds a top-level command to the root.
func registerCommand(build func() *cobra.Command) { extraCommands = append(extraCommands, build) }

// registerSubcommand adds a subcommand to the top-level group named parent.
func registerSubcommand(parent string, build func() *cobra.Command) {
	extraSubcommands[parent] = append(extraSubcommands[parent], build)
}

// withoutStore annotates a command that opens the store itself, or not at all.
var withoutStore = map[string]string{"store": "none"}

// openStore opens the configured store for the CLI.
func openStore(cfg Config) (*memory.MemoryStore, *vector.ChromemBackend, error) {
	if err := CheckPrivacy(cfg); err != nil {
		return nil, nil, err
	}
	var embedder embed.Embedder
	switch cfg.EmbedProvider {
	case embed.ProviderOpenAI:
		if cfg.OpenAIKey == "" {
			return nil, nil, fmt.Errorf("OPENAI_API_KEY is required for openai embed provider")
		}
		embedder = embed.NewOpenAI(cfg.OpenAIKey, cfg.OpenAIModel)
	case embed.ProviderDigitalOcean:
		if cfg.DOKey == "" {
			return nil, nil, fmt.Errorf("DIGITALOCEAN_TOKEN (or do_api_key in config) is required for digitalocean embed provider")
		}
		embedder = embed.NewDigitalOcean(cfg.DOKey, cfg.DOModel)
	default: // ollama
		embedder = embed.NewOllama(cfg.OllamaURL, cfg.OllamaModel)
	}

	backend, err := vector.NewChromem(cfg.StorePath, cfg.Collection, cfg.EmbedDim)
	if err != nil {
		return nil, nil, fmt.Errorf("open store: %w", err)
	}

	store, err := memory.OpenMemoryStore(backend, embedder, StoreConfig(cfg, "cli", false))
	if err != nil {
		_ = backend.Close()
		return nil, nil, err
	}
	return store, backend, nil
}

// NewRootCmd builds and returns the root cobra command.
func NewRootCmd() *cobra.Command {
	var storePath, collection, format string
	var owner, agent, session string

	root := &cobra.Command{
		Use:     "houkai",
		Short:   "AI-Houkai — persistent memory for AI agents",
		Long:    "houkai gives you direct terminal access to your agent's long-term memory store.",
		Version: version.Version + " (built " + version.BuildTime + ")",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			// We're past flag/arg parsing, so any error from here on (or from
			// the command's RunE) is a runtime failure, not misuse — don't dump
			// the usage text after it. Parse/arg errors happen before this hook
			// runs, so they still show usage.
			cmd.SilenceUsage = true

			cfg := ResolveConfig(storePath, collection)
			// A flag wins over the environment, level by level.
			given, err := cfg.Scope.Narrow(memory.Scope{})
			if err == nil {
				given, err = withScopeFlags(given, owner, agent, session)
			}
			if err != nil {
				return err
			}
			cfg.Scope = given

			ctx := context.WithValue(cmd.Context(), cfgKey, cfg)
			ctx = context.WithValue(ctx, fmtKey, OutputFormat(format))
			if cmd.Annotations["store"] != "none" {
				store, backend, err := openStore(cfg)
				if err != nil {
					return err
				}
				ctx = context.WithValue(ctx, storeKey, store)
				ctx = context.WithValue(ctx, backendKey, backend)
			}
			cmd.SetContext(ctx)
			return nil
		},
	}

	root.PersistentPostRunE = func(cmd *cobra.Command, _ []string) error {
		store, ok := cmd.Context().Value(storeKey).(*memory.MemoryStore)
		if !ok {
			return nil
		}
		if err := store.FlushCorecall(); err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "Warning: could not write the co-recall counts:", err)
		}
		if err := drain.KeepSnapshot(cmd.Context(), store,
			func() int { return hooksConfig().WakeupTokenBudget }); err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "Warning: could not refresh the wake-up snapshot:", err)
		}
		return nil
	}

	root.PersistentFlags().StringVarP(&storePath, "store", "s", "", "Path to chromem-go store (overrides config/env)")
	root.PersistentFlags().StringVarP(&collection, "collection", "c", "", "Collection name (overrides config/env)")
	root.PersistentFlags().StringVar(&format, "format", "auto", "Output format: auto|json|tsv")
	root.PersistentFlags().StringVar(&owner, "owner", "", "See and write only this owner's memories (AI_HOUKAI_OWNER_ID)")
	root.PersistentFlags().StringVar(&agent, "agent", "", "See and write only this agent's memories (AI_HOUKAI_AGENT_ID)")
	root.PersistentFlags().StringVar(&session, "session", "", "See and write only this session's memories (AI_HOUKAI_SESSION_ID)")

	root.AddCommand(
		newRememberCmd(),
		newRecallCmd(),
		newPackCmd(),
		newAutoContextCmd(),
		newWakeupCmd(),
		newDiaryCmd(),
		newFactCmd(),
		newLinksCmd(),
		newTopicsCmd(),
		newEntitiesCmd(),
		newSourcesCmd(),
		newSpoolCmd(),
		newRebuildVectorsCmd(),
		newListCmd(),
		newShowCmd(),
		newForgetCmd(),
		newNukeCmd(),
		newEditCmd(),
		newTagCmd(),
		newBumpCmd(),
		newLinkCmd(),
		newUnlinkCmd(),
		newNeighborsCmd(),
		newGraphCmd(),
		newConflictsCmd(),
		newSupersedeCmd(),
		newMergeCmd(),
		newVersionsCmd(),
		newPathCmd(),
		newTagsCmd(),
		newTrashCmd(),
		newRestoreCmd(),
		newPruneCmd(),
		newPurgeCmd(),
		newReflectCmd(),
		newMaintenanceCmd(),
		newExportCmd(),
		newImportCmd(),
		newInfoCmd(),
		newBackupCmd(),
		newStatsCmd(),
		newMetricsCmd(),
		newHistoryCmd(),
		newStateAtCmd(),
		newGetAtCmd(),
		newDoctorCmd(),
		newEvalCmd(),
		newIngestCmd(),
		newServeCmd(),
		newCollectionsCmd(),
		newTuiCmd(),
		newJournalCmd(),
		newInstallCmd(),
		newConfigCmd(),
	)
	for _, build := range extraCommands {
		root.AddCommand(build())
	}
	for _, cmd := range root.Commands() {
		for _, build := range extraSubcommands[cmd.Name()] {
			cmd.AddCommand(build())
		}
	}

	return root
}

// withScopeFlags is the scope of the environment with the levels the flags
// name put in their place.
func withScopeFlags(sc memory.Scope, owner, agent, session string) (memory.Scope, error) {
	if owner != "" {
		sc.OwnerID = owner
	}
	if agent != "" {
		sc.AgentID = agent
	}
	if session != "" {
		sc.SessionID = session
	}
	return sc, sc.Validate()
}

// StoreConfig builds the MemoryStore config every binary (CLI, MCP, HTTP)
// uses for cfg, so none of them can drift on the settings that affect stored
// data. EmbeddingModel in particular is stamped into export headers and
// checked on import: a front-end that left it empty wrote archives that any
// store would accept vectors from, and skipped the mismatch check entirely.
// autoImportance forces heuristic importance scoring on top of the config's
// default_importance = "auto".
func StoreConfig(cfg Config, actor string, autoImportance bool) memory.StoreConfig {
	storeCfg := memory.DefaultStoreConfig(cfg.StorePath, cfg.Collection)
	storeCfg.DefaultImportance = cfg.DefaultImportance.Value
	if cfg.DefaultImportance.Auto || autoImportance {
		storeCfg.ImportanceFn = memory.ScoreImportance
	}
	storeCfg.Actor = actor
	storeCfg.EmbeddingModel = embedModelName(cfg)
	storeCfg.AutoEntities = entities.Auto(cfg.AutoEntities) != nil
	storeCfg.ReadOnly = capabilities.ReadOnlyFromEnv() && (actor == "mcp" || actor == "http")

	storeCfg.Scope = cfg.Scope
	storeCfg.MaxMemories = cfg.Quota.MaxMemories
	storeCfg.QuotaPolicy = cfg.Quota.Policy
	storeCfg.QuotaHeadroom = cfg.Quota.Headroom
	storeCfg.QuotaProtectTypes = cfg.Quota.ProtectTypes
	// Ranked as the scheduled decay would rank them.
	storeCfg.QuotaDecayRate = cfg.Maintenance.Decay.DecayRate
	storeCfg.QuotaFrequencyWeight = cfg.Maintenance.Decay.FrequencyWeight
	storeCfg.QuotaUtilityWeight = cfg.Maintenance.Decay.UtilityWeight
	storeCfg.Privacy = cfg.Privacy
	storeCfg.PIIKinds = cfg.PIIKinds
	storeCfg.EncryptionKey = cfg.EncryptionKey
	storeCfg.FeedbackLogQueries = cfg.FeedbackLogQueries
	storeCfg.Corecall = cfg.Corecall
	storeCfg.GapThreshold = cfg.GapResolve.Resolve(GapResolveDefault)
	storeCfg.GapOnMiss = cfg.GapOnMiss.Resolve(GapMissDefault)
	storeCfg.ImplicitFeedback = cfg.ImplicitFeedback
	// A command is a new process each time, so what it showed is kept on disk.
	storeCfg.KeepRecallsOnDisk = cfg.ImplicitFeedback && actor == "cli"
	return storeCfg
}

// embedModelName returns the embedding model name for the active provider
// so the export header records a stable identifier.
func embedModelName(cfg Config) string {
	switch cfg.EmbedProvider {
	case "openai":
		return "openai:" + cfg.OpenAIModel
	case "digitalocean":
		return "digitalocean:" + cfg.DOModel
	default:
		return "ollama:" + cfg.OllamaModel
	}
}

// Execute runs the root command.
func Execute() {
	if err := NewRootCmd().Execute(); err != nil {
		os.Exit(ExitCode(err))
	}
}

// ExitCode is the process exit code for a command that failed with err: 3 for
// a store that is full, which a script may want to tell from a mistake.
func ExitCode(err error) int {
	if _, full := memory.AsQuotaExceeded(err); full {
		return 3
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return coded.ExitCode()
	}
	return 1
}
