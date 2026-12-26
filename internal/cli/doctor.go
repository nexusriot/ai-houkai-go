package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/audit"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/spf13/cobra"
)

func newDoctorCmd() *cobra.Command {
	var asJSON, auditOnly, strict bool
	cmd := &cobra.Command{
		Use:         "doctor",
		Annotations: withoutStore, // opened here, to report why it cannot be
		Short:       "Diagnose store, embedding backend, and configuration health",
		Long: "Actively probes the embedding backend (otherwise only contacted lazily on\n" +
			"first use), checks the store is reachable, guards against an embedding-\n" +
			"dimension mismatch, and reports the resolved configuration. Exits non-zero\n" +
			"if any check fails, so it doubles as a scriptable readiness gate.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg := cfgFromCtx(ctx)
			asJSON := asJSON || fmtFromCtx(ctx) == FormatJSON
			store, _ := ctx.Value(storeKey).(*memory.MemoryStore)
			var openErr error
			if store == nil {
				store, _, openErr = openStore(cfg)
			}
			if openErr != nil && auditOnly {
				return openErr
			}
			if auditOnly {
				return reportAudit(ctx, store, asJSON, strict)
			}

			// Each check is a flat map {"name","ok", ...detail} — the same shape
			// the Python port's `doctor --json` emits, so a monitoring script
			// works against either port unchanged.
			var checks []map[string]any
			add := func(name string, ok bool, detail map[string]any) {
				c := map[string]any{"name": name, "ok": ok}
				for k, v := range detail {
					if k != "name" && k != "ok" && v != nil {
						c[k] = v
					}
				}
				checks = append(checks, c)
			}

			// 1. Resolved configuration.
			add("config", true, map[string]any{
				"store_path":     cfg.StorePath,
				"collection":     cfg.Collection,
				"embed_provider": cfg.EmbedProvider,
				"embed_model":    embedModelName(cfg),
				"embed_dim":      cfg.EmbedDim,
			})

			if openErr != nil {
				add("store", false, map[string]any{"error": openErr.Error()})
				return reportChecks(checks, asJSON)
			}

			// 2. Store reachable.
			if n, err := store.Count(ctx); err != nil {
				add("store", false, map[string]any{"error": err.Error()})
			} else {
				add("store", true, map[string]any{"count": n})
			}

			// 3. Embedding backend reachability + dimension + latency. Strip the
			//    probe's own "ok" so it is not duplicated at both levels.
			probe := store.ProbeEmbedding(ctx)
			probeOK, _ := probe["ok"].(bool)
			detail := map[string]any{"model": embedModelName(cfg)}
			for k, v := range probe {
				if k != "ok" {
					detail[k] = v
				}
			}
			add("embedder", probeOK, detail)

			// 4. Embed-dim guardrail: the probe's dimension must match the
			//    configured dimension the backend was created with.
			if probeOK {
				if pd, ok := probe["dim"].(int); ok {
					add("embed_dim", pd == cfg.EmbedDim, map[string]any{
						"probe_dim": pd, "configured_dim": cfg.EmbedDim,
					})
				}
			}

			// 5. The configured embedder is the one the stored vectors came
			//    from. Two models of the same width pass the check above and
			//    still rank noise.
			if probeOK {
				status := store.EmbedderStatus(ctx)
				same, _ := status["ok"].(bool)
				add("embedder_identity", same, status)
			}

			// 6. Whether a process died while writing.
			add("last_exit", true, map[string]any{"last_exit": store.LastExit()})

			// 7. Audit journal reachable.
			add("journal", true, map[string]any{"enabled": store.Journal() != nil})

			// 8. Whether incoming links are indexed. Without it reads are
			//    slower, not wrong, so it never fails the check.
			if links, err := store.LinksStatus(ctx); err == nil {
				if indexed, _ := links["indexed"].(bool); indexed && store.Journal() == nil {
					links["note"] = "journaling is off: writes by an older version would go unnoticed"
				} else if !indexed {
					links["note"] = "run `houkai links reindex`"
				}
				add("link_index", true, links)
			}

			// 9. A cap that writes are about to hit.
			if quota, err := store.QuotaStatus(ctx); err == nil && quota != nil {
				if pct, _ := quota["pct"].(float64); quota["policy"] == "reject" && pct >= 90 {
					quota["note"] = "new memories will soon be refused: raise the cap, or see `houkai quota plan`"
				}
				add("quota", true, quota)
			}

			return reportChecks(checks, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the report as JSON")
	cmd.Flags().BoolVar(&auditOnly, "audit", false, "Report instead on how well the memories are organised")
	cmd.Flags().BoolVar(&strict, "strict", false, "With --audit: fail when something needs attention")
	return cmd
}

func reportChecks(checks []map[string]any, asJSON bool) error {
	ok := true
	for _, c := range checks {
		if b, _ := c["ok"].(bool); !b {
			ok = false
		}
	}

	if asJSON {
		b, _ := json.MarshalIndent(map[string]any{"ok": ok, "checks": checks}, "", "  ")
		fmt.Println(string(b))
	} else {
		for _, c := range checks {
			mark := "[ok]"
			if b, _ := c["ok"].(bool); !b {
				mark = "[!!]"
			}
			// Sorted keys so the report is byte-stable run-to-run.
			keys := make([]string, 0, len(c))
			for k := range c {
				if k != "name" && k != "ok" {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			fmt.Printf("%s %-17s", mark, c["name"])
			for _, k := range keys {
				fmt.Printf(" %s=%v", k, c[k])
			}
			fmt.Println()
		}
		fmt.Println()
		if ok {
			fmt.Println("OK — ready")
		} else {
			fmt.Println("NOT READY — see failures above")
		}
	}

	if !ok {
		return errors.New("diagnostics failed")
	}
	return nil
}

func reportAudit(ctx context.Context, store *memory.MemoryStore, asJSON, strict bool) error {
	checks, err := audit.Run(ctx, store)
	if err != nil {
		return err
	}
	ok := true
	for _, c := range checks {
		ok = ok && c.Status != audit.Attention
	}
	if asJSON {
		if err := printJSON(map[string]any{"ok": ok, "audit": checks}); err != nil {
			return err
		}
	} else {
		for _, c := range checks {
			mark, note := "[ok]", ""
			switch c.Status {
			case audit.Attention:
				mark, note = "[!!]", fmt.Sprint(c.Count)
			case audit.NotUsed:
				mark, note = "[--]", c.Status
			}
			fmt.Println(strings.TrimRight(fmt.Sprintf("%s %-26s %s", mark, c.Name, note), " "))
			for _, e := range c.Examples {
				fmt.Println("       " + e)
			}
			if c.Fix != "" {
				fmt.Println("       fix: " + c.Fix)
			}
		}
	}
	if strict && !ok {
		return errors.New("the audit found something that needs attention")
	}
	return nil
}
