package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

func init() { registerCommand(newDistillCmd) }

const distillReplyTokens = 2048

var distillMarks = map[string]string{"add": "+", "update": "~", "merge": "&", "noop": "="}

// distillModel builds the model a distillation asks. Tests replace it.
var distillModel = func(f *modelFlags) (memory.LLM, error) {
	return f.build(distillReplyTokens, "set model under [llm] in the config file")
}

// distillTurns returns the turns in the file at path and a source name for
// what they yield. A file that is no transcript is read as a dialogue of
// "role: text" lines.
func distillTurns(path, format string) ([]memory.DistillTurn, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	found, err := transcripts.NormalizeTranscripts(data, format)
	var unknown *transcripts.UnknownTranscriptFormat
	if errors.As(err, &unknown) {
		text := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(strings.ToValidUTF8(string(data), "\uFFFD"))
		var turns []memory.DistillTurn
		for _, line := range strings.Split(text, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			role, said, named := strings.Cut(line, ":")
			role = strings.TrimSpace(role)
			if named && isRoleName(role) {
				turns = append(turns, memory.DistillTurn{Role: role, Text: said})
			} else {
				turns = append(turns, memory.DistillTurn{Role: "user", Text: line})
			}
		}
		return turns, "distill:" + filepath.Base(path), nil
	}
	if err != nil {
		return nil, "", err
	}
	var turns []memory.DistillTurn
	for _, conv := range found {
		for _, t := range conv.Turns {
			turns = append(turns, memory.DistillTurn{Role: string(t.Role), Text: t.Text})
		}
	}
	return turns, "distill:" + found[0].Source(), nil
}

// isRoleName: letters only, spaces aside, so "note: this" is a role and
// "10:30 we met" is not.
func isRoleName(role string) bool {
	letters := 0
	for _, r := range role {
		if r == ' ' {
			continue
		}
		if !unicode.IsLetter(r) {
			return false
		}
		letters++
	}
	return letters > 0
}

func printDistillPlan(plan memory.DistillPlan) {
	for _, f := range plan.Facts {
		fmt.Printf("%s %-6s %s\n", distillMarks[f.Action], f.Action, f.Text)
		if f.Target != "" {
			fmt.Printf("         %s %s  (%s, %.2f)\n", fmtID(f.Target), f.TargetPreview, f.Reason, f.Similarity)
		}
	}
	if len(plan.Facts) == 0 {
		fmt.Println("The model found nothing worth keeping.")
		return
	}
	counts := make([]string, len(memory.DistillActions))
	for i, a := range memory.DistillActions {
		counts[i] = fmt.Sprintf("%d %s", plan.Counts[a], a)
	}
	fmt.Println(strings.Join(counts, ", "))
}

func printDistillApplied(res memory.DistillResult) {
	fmt.Printf("Added %d, updated %d, merged %d; %d already known, %d out of date.\n",
		res.Added, res.Updated, res.Merged, res.Unchanged, res.Stale)
}

func newDistillCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "distill",
		Short: "Extract facts from a conversation and file them against what is known"}

	var model modelFlags
	var out, format, memType, trust, source string
	var tags []string
	var judge, apply bool
	var maxFacts int
	propose := &cobra.Command{
		Use:   "propose <conversation>",
		Short: "Ask a model what is worth keeping and show what would be done with it",
		Long: `Ask a model what is worth keeping and show what would be done with it.

The conversation is a transcript (any format 'houkai ingest' reads) or lines
of 'role: text'.

  + add (new)   ~ update (supersedes a memory)   & merge (appended to one)
  = noop (known already)

Writes a plan file only, unless --apply.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if maxFacts < 1 {
				return fmt.Errorf("--max-facts must be at least 1")
			}
			turns, named, err := distillTurns(args[0], format)
			if err != nil {
				return err
			}
			if len(memory.RenderTurns(turns)) == 0 {
				return fmt.Errorf("%s holds no conversation", args[0])
			}
			m, err := distillModel(&model)
			if err != nil {
				return err
			}
			if source == "" {
				source = named
			}
			plan, err := storeFromCtx(cmd.Context()).DistillTurns(cmd.Context(), turns, m, memory.DistillOpts{
				Apply: apply, Judge: judge, Type: memory.MemoryType(memType), Tags: tags,
				Source: source, Trust: memory.TrustLevel(trust), MaxFacts: maxFacts})
			if err != nil {
				return err
			}
			printDistillPlan(plan)
			if apply {
				printDistillApplied(*plan.Applied)
				return nil
			}
			if len(plan.Facts) == 0 {
				return nil
			}
			return writePlan(out, plan, "houkai distill apply")
		},
	}
	model.register(propose, "provider:model (default: [llm] model in the config file)",
		"Agree to send the conversation off this machine")
	propose.Flags().StringVar(&out, "out", "distill.plan.json", "Write the plan here")
	propose.Flags().BoolVar(&judge, "judge", false, "Let the model also decide add/update/merge/noop")
	propose.Flags().StringVar(&format, "format", "", "Transcript format, if not detected")
	propose.Flags().StringVarP(&memType, "type", "t", "semantic", "Type of what is added")
	propose.Flags().StringArrayVar(&tags, "tag", nil, "Tag for what is added (repeatable)")
	propose.Flags().StringVar(&trust, "trust", "reported", "trusted | reported | untrusted")
	propose.Flags().StringVar(&source, "source", "", "Source of what is added (default: from the file)")
	propose.Flags().IntVar(&maxFacts, "max-facts", memory.DistillMaxFacts, "Most facts to take")
	propose.Flags().BoolVar(&apply, "apply", false, "Write at once instead of a plan file")

	applyCmd := &cobra.Command{
		Use:   "apply <plan>",
		Short: "Do what a plan says; safe to repeat: what is known already is left",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var plan memory.DistillPlan
			if err := readPlan(args[0], &plan); err != nil {
				return err
			}
			res, err := storeFromCtx(cmd.Context()).ApplyDistill(cmd.Context(), plan)
			if err != nil {
				return err
			}
			printDistillApplied(res)
			return nil
		},
	}
	cmd.AddCommand(propose, applyCmd)
	return cmd
}
