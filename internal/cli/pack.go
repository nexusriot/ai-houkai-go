package cli

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
	"github.com/spf13/cobra"
)

func newPackCmd() *cobra.Command {
	var budget, maxItems, compressMinGroup int
	var memType, tag, mode, header, format, source, since, until, asOf string
	var minImp, compressThreshold float32
	var inclSup, compress, includePinned bool
	var minTrust, entity string
	var sanitizeQuery, fence, surfaceConflicts bool
	var near int

	cmd := &cobra.Command{
		Use:   "pack <query>",
		Short: "Assemble the most relevant memories into a token-budgeted context block",
		Long: `Assemble the most relevant memories into a token-budgeted context block.

Ranks with hybrid scoring by default, then greedily packs results until the
token budget is reached. The block is printed to stdout (pipe it into a
prompt); a one-line summary goes to stderr.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store := storeFromCtx(cmd.Context())
			sinceTS, _, err := timeparse.Parse(since)
			if err != nil {
				return err
			}
			untilTS, _, err := timeparse.Parse(until)
			if err != nil {
				return err
			}
			asOfTS, err := asOfMoment(asOf)
			if err != nil {
				return err
			}
			packOpts := memory.PackOpts{
				TokenBudget:       budget,
				Type:              memory.MemoryType(memType),
				Tag:               tag,
				MinImportance:     minImp,
				Mode:              memory.RecallMode(mode),
				MaxItems:          maxItems,
				IncludeSuperseded: inclSup,
				IncludePinned:     includePinned,
				MinTrust:          memory.TrustLevel(minTrust),
				Header:            &header,
				Source:            source,
				Since:             sinceTS,
				Until:             untilTS,
				Compress:          compress,
				CompressThreshold: compressThreshold,
				CompressMinGroup:  compressMinGroup,
				SanitizeQuery:     sanitizeQuery,
				Fence:             fence,
				Entity:            entity,
				Context:           near,
				SurfaceConflicts:  surfaceConflicts,
				AsOf:              asOfTS,
			}
			result, err := store.RecallPack(cmd.Context(), args[0], packOpts)
			if err != nil {
				return err
			}
			store.NotePacked(cmd.Context(), args[0], result, packOpts)

			return printPack(result, format)
		},
	}
	cmd.Flags().IntVarP(&budget, "budget", "b", memory.DefaultTokenBudget,
		"Token budget for the packed block")
	cmd.Flags().StringVarP(&memType, "type", "t", "", "Filter by memory type")
	cmd.Flags().StringVarP(&tag, "tag", "g", "", "Filter by tag")
	cmd.Flags().Float32Var(&minImp, "min-importance", 0, "Minimum importance")
	cmd.Flags().StringVar(&mode, "mode", "hybrid", "semantic|hybrid")
	cmd.Flags().IntVar(&maxItems, "max-items", 50, "Ranked candidates to consider")
	cmd.Flags().BoolVar(&inclSup, "include-superseded", false, "Include superseded memories")
	cmd.Flags().StringVar(&header, "header", "## Relevant memory", "Block header (empty string to omit)")
	cmd.Flags().StringVarP(&format, "output", "f", "text", "Output format: text|json")
	cmd.Flags().StringVar(&source, "source", "", "Filter by exact provenance string")
	cmd.Flags().StringVar(&since, "since", "", "Only memories created at/after (ISO date, epoch, or '7d')")
	cmd.Flags().StringVar(&until, "until", "", "Only memories created at/before (ISO date, epoch, or '7d')")
	cmd.Flags().StringVar(&asOf, "as-of", "",
		"Only memories that were true at this moment, by their validity window")
	cmd.Flags().BoolVar(&includePinned, "include-pinned", false,
		"Prepend pinned memories whether or not they match the query")
	cmd.Flags().StringVar(&minTrust, "min-trust", "",
		"trusted|reported|untrusted — keep only memories at least this trusted")
	cmd.Flags().BoolVar(&compress, "compress", false, "Fold budget-dropped, similar memories into compressed summary lines")
	cmd.Flags().Float32Var(&compressThreshold, "compress-threshold", 0.30, "Jaccard similarity for compression clustering")
	cmd.Flags().IntVar(&compressMinGroup, "compress-min-group", 2, "Minimum cluster size to compress")
	cmd.Flags().BoolVar(&sanitizeQuery, "sanitize-query", false,
		"Reduce a pasted prompt to the question it contains before searching")
	cmd.Flags().BoolVar(&fence, "fence", false,
		"Enclose the block in a content-derived tag marking it as recorded data")
	cmd.Flags().StringVar(&entity, "entity", "", "Only memories that mention this name")
	cmd.Flags().IntVar(&near, "context", 0, "Neighbouring chunks to show around an ingested hit")
	cmd.Flags().BoolVar(&surfaceConflicts, "surface-conflicts", false,
		"Say so in the block when two packed memories contradict each other")
	return cmd
}

// printPack writes the block to stdout and a one-line summary to stderr.
func printPack(result memory.PackResult, format string) error {
	if format == "json" {
		type item struct {
			ID         string   `json:"id"`
			Text       string   `json:"text"`
			Type       string   `json:"type"`
			Tags       []string `json:"tags"`
			Importance float32  `json:"importance"`
			Score      float32  `json:"score"`
			Tokens     int      `json:"tokens"`
		}
		items := make([]item, len(result.Items))
		for i, p := range result.Items {
			items[i] = item{
				ID:         p.Memory.ID,
				Text:       p.Memory.Text,
				Type:       string(p.Memory.Type),
				Tags:       p.Memory.Tags,
				Importance: p.Memory.Importance,
				Score:      p.Score,
				Tokens:     p.Tokens,
			}
		}
		payload := map[string]any{
			"text":        result.Text,
			"used_tokens": result.UsedTokens,
			"budget":      result.Budget,
			"truncated":   result.Truncated,
			"items":       items,
		}
		if result.Fenced {
			payload["fenced"], payload["overhead_tokens"] = true, result.OverheadTokens
		}
		if len(result.CompressedGroups) > 0 {
			groups := make([]map[string]any, len(result.CompressedGroups))
			for i, g := range result.CompressedGroups {
				groups[i] = map[string]any{
					"ids": g.IDs(), "count": len(g.Memories), "text": g.Text, "tokens": g.Tokens,
				}
			}
			payload["compressed_groups"] = groups
		}
		for k, v := range result.ConflictInfo() {
			payload[k] = v
		}
		b, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(b))
		return nil
	}

	if len(result.Items) == 0 {
		fmt.Fprintln(os.Stderr, "No memories found.")
		return nil
	}

	fmt.Println(result.Text)
	truncNote := ""
	if result.Truncated {
		truncNote = " · truncated"
	}
	fmt.Fprintf(os.Stderr, "[%d memories · %d/%d tokens%s]\n",
		len(result.Items), result.UsedTokens, result.Budget, truncNote)
	return nil
}

func newAutoContextCmd() *cobra.Command {
	var o memory.AutoContextOpts
	var mode, header, format, minTrust string
	var minCosine float32
	cmd := &cobra.Command{
		Use:   "auto-context <task>",
		Short: "Gather context for a task by searching from several angles",
		Long: `Gather context for a task by searching from several angles.

Searches for the task and for key phrases in it, merges the results, and
packs them into one token-budgeted block. The block goes to stdout, a
one-line summary to stderr.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.Mode, o.MinTrust, o.Header = memory.RecallMode(mode), memory.TrustLevel(minTrust), &header
			if cmd.Flags().Changed("min-cosine") {
				o.MinCosine = &minCosine
			}
			result, err := storeFromCtx(cmd.Context()).AutoContextPack(cmd.Context(), args[0], o)
			if err != nil {
				return err
			}
			storeFromCtx(cmd.Context()).NotePackedTask(cmd.Context(), args[0], result, !o.NoTouch)
			return printPack(result, format)
		},
	}
	cmd.Flags().IntVarP(&o.TokenBudget, "budget", "b", memory.DefaultTokenBudget, "Token budget for the packed block")
	cmd.Flags().IntVar(&o.MaxPhrases, "max-phrases", 3, "Key phrases to search for besides the task")
	cmd.Flags().StringVar(&mode, "mode", "hybrid", "semantic|hybrid")
	cmd.Flags().Float32Var(&minCosine, "min-cosine", 0, "Least similarity a memory needs")
	cmd.Flags().StringVar(&header, "header", "## Relevant memory", "Block header (empty string to omit)")
	cmd.Flags().StringVar(&minTrust, "min-trust", "",
		"trusted|reported|untrusted — keep only memories at least this trusted")
	cmd.Flags().StringVarP(&format, "output", "f", "text", "Output format: text|json")
	cmd.Flags().BoolVar(&o.SanitizeQuery, "sanitize-query", false,
		"Reduce a pasted prompt to the question it contains before searching")
	cmd.Flags().BoolVar(&o.Fence, "fence", false,
		"Enclose the block in a content-derived tag marking it as recorded data")
	return cmd
}
