package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/cli"
	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/hooks"
	"github.com/nexusriot/ai-houkai-go/internal/mcpserver"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

func main() {
	readOnly := flag.Bool("read-only", capabilities.ReadOnlyFromEnv(),
		"offer only tools that change nothing (also: "+capabilities.ReadOnlyEnv+"=1)")
	profileName := flag.String("profile", os.Getenv(capabilities.ProfileEnv),
		"how many tools to offer: core, standard or full (also: "+capabilities.ProfileEnv+")")
	flag.Parse()
	profile, err := capabilities.CheckProfile(*profileName)
	if err != nil {
		log.Fatal(err)
	}
	hookCfg, err := hooks.LoadConfig()
	if err != nil {
		log.Fatal(err)
	}

	// Use the same resolution chain as the CLI: defaults → /etc config →
	// user config → env vars.
	cfg := cli.ResolveConfig("", "")
	if err := cli.CheckPrivacy(cfg); err != nil {
		log.Fatal(err)
	}

	var embedder embed.Embedder
	switch cfg.EmbedProvider {
	case embed.ProviderOpenAI:
		key := cfg.OpenAIKey
		if key == "" {
			key = os.Getenv("OPENAI_API_KEY")
		}
		if key == "" {
			log.Fatal("OPENAI_API_KEY required for openai embed provider")
		}
		embedder = embed.NewOpenAI(key, cfg.OpenAIModel)
	case embed.ProviderDigitalOcean:
		key := cfg.DOKey
		if key == "" {
			key = os.Getenv("DIGITALOCEAN_TOKEN")
		}
		if key == "" {
			log.Fatal("DIGITALOCEAN_TOKEN required for digitalocean embed provider")
		}
		embedder = embed.NewDigitalOcean(key, cfg.DOModel)
	default:
		embedder = embed.NewOllama(cfg.OllamaURL, cfg.OllamaModel)
	}

	backend, err := vector.NewChromem(cfg.StorePath, cfg.Collection, cfg.EmbedDim)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer backend.Close()

	// Have a local model loaded by the time it is needed. A hosted one has
	// nothing to load and would bill every session for this.
	if local, ok := embedder.(*embed.OllamaEmbedder); ok {
		go func() {
			if _, err := local.Embed(context.Background(), []string{"warmup"}); err != nil {
				fmt.Fprintf(os.Stderr, "warning: embed warmup failed: %v\n", err)
			}
		}()
	}

	storeCfg := cli.StoreConfig(cfg, "mcp", envBool("AI_HOUKAI_AUTO_IMPORTANCE"))
	// Known before the store opens: a read-only one does not start encrypting.
	storeCfg.ReadOnly = storeCfg.ReadOnly || *readOnly
	store, err := memory.OpenMemoryStore(backend, embedder, storeCfg)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.FlushCorecall() }() // counts of the last seconds

	if *readOnly {
		store.EnterReadOnly()
	}
	mcpserver.SetSummarizerSpec(cfg.Summarizer)
	// Schedule-gate the maintenance_tick tool with the configured intervals
	// and state file (mirrors Python's config-driven MaintenanceScheduler).
	mc, statePath := cli.MaintenanceRuntime(cfg)
	mcpserver.SetMaintenance(mc, statePath)
	if err := mcpserver.Serve(store, cfg.StorePath, cfg.Collection, profile, hookCfg); err != nil {
		log.Fatalf("MCP server: %v", err)
	}
}

// envBool reports whether an env var holds a truthy value.
func envBool(name string) bool {
	switch strings.ToLower(os.Getenv(name)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
