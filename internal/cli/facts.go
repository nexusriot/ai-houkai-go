package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/topics"
)

const factReplyTokens = 4096 // what a model needs to answer for a batch of facts

func printFacts(mems []memory.Memory) {
	for _, m := range mems {
		fmt.Printf("  %s – %s  %s\n", fmtMinute(m.ValidFrom), fmtMinute(m.ValidUntil), m.Text)
	}
}

func newFactCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "fact", Short: "Structured facts: subject, predicate, object"}

	var from, source string
	var single, many bool
	var importance float32
	assert := &cobra.Command{
		Use:     "assert <subject> <predicate> <object>",
		Short:   "State a fact; for most predicates this ends the previous value",
		Example: "  houkai fact assert api owns Ana",
		Args:    cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			imp, err := optImportance(cmd, importance)
			if err != nil {
				return err
			}
			validFrom, err := optTime(from)
			if err != nil {
				return err
			}
			o := memory.FactOpts{ValidFrom: validFrom, Importance: imp, Source: source}
			if single || many {
				o.SingleValued = &single
			}
			res, err := storeFromCtx(cmd.Context()).FactAssert(cmd.Context(), args[0], args[1], args[2], o)
			if err != nil {
				return err
			}
			fmt.Printf("%s: %s\n", res.Action, res.Memory.Text)
			if len(res.Closed) > 0 {
				fmt.Printf("Ended %d earlier value(s).\n", len(res.Closed))
			}
			if len(res.Suggestions) > 0 {
				fmt.Printf("%q is not a shared predicate; close ones: %s\n",
					res.Memory.FactPredicate, strings.Join(res.Suggestions, ", "))
			}
			return nil
		},
	}
	assert.Flags().StringVar(&from, "from", "", "When it became true: a date, or a span like 7d")
	assert.Flags().BoolVar(&single, "single", false, "Replace the current value (default: what the predicate implies)")
	assert.Flags().BoolVar(&many, "many", false, "Add beside the current values")
	assert.MarkFlagsMutuallyExclusive("single", "many")
	assert.Flags().Float32VarP(&importance, "importance", "i", 0, "Importance 0.0–1.0")
	assert.Flags().StringVar(&source, "source", "", "Provenance label")

	var ended string
	retract := &cobra.Command{
		Use:   "retract <subject> <predicate> [object]",
		Short: "End a fact without a new value; it still answers for the time it held",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			at, err := optTime(ended)
			if err != nil {
				return err
			}
			object := ""
			if len(args) == 3 {
				object = args[2]
			}
			n, err := storeFromCtx(cmd.Context()).FactRetract(cmd.Context(), args[0], args[1], object, at)
			if err != nil {
				return err
			}
			fmt.Printf("Ended %d fact(s).\n", n)
			return nil
		},
	}
	retract.Flags().StringVar(&ended, "ended", "", "When it stopped being true")

	var asOf, minTrust string
	var history bool
	query := &cobra.Command{
		Use:   "query [subject] [predicate]",
		Short: "Facts that hold now, or held at a given time",
		Args:  cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			at, err := optTime(asOf)
			if err != nil {
				return err
			}
			args = append(args, "", "")
			res, err := storeFromCtx(cmd.Context()).FactQuery(cmd.Context(), memory.FactQueryOpts{
				Subject: args[0], Predicate: args[1], AsOf: at, IncludeHistory: history,
				MinTrust: memory.TrustLevel(minTrust)})
			if err != nil {
				return err
			}
			if fmtFromCtx(cmd.Context()) == FormatJSON {
				return printJSON(res.ToMap(memory.Memory.ToDict))
			}
			if len(res.Candidates) > 0 {
				fmt.Println("Several subjects match: " + strings.Join(res.Candidates, ", "))
				return nil
			}
			if len(res.Active)+len(res.Historical)+len(res.Future) == 0 {
				fmt.Println("No facts.")
				return nil
			}
			for _, part := range []struct {
				title string
				mems  []memory.Memory
			}{{"Holds", res.Active}, {"Ended", res.Historical}, {"Not yet", res.Future}} {
				if len(part.mems) > 0 {
					fmt.Println(part.title + ":")
					printFacts(part.mems)
				}
			}
			return nil
		},
	}
	query.Flags().StringVar(&asOf, "as-of", "", "A date, or a span like 30d")
	query.Flags().BoolVar(&history, "history", false, "Also what ended or has not begun")
	query.Flags().StringVar(&minTrust, "min-trust", "", "trusted | reported | untrusted")

	var limit int
	timeline := &cobra.Command{
		Use:   "timeline <subject>",
		Short: "Everything recorded about a subject, oldest first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			mems, err := storeFromCtx(cmd.Context()).FactTimeline(cmd.Context(), args[0], limit)
			if err != nil {
				return err
			}
			if len(mems) == 0 {
				fmt.Println("No facts.")
			}
			printFacts(mems)
			return nil
		},
	}
	timeline.Flags().IntVarP(&limit, "limit", "n", memory.FactTimelineLimit, "Most facts to show")

	cmd.AddCommand(assert, retract, query, timeline, newFactNormalizeCmd())
	return cmd
}

func newFactNormalizeCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "normalize", Short: "Move facts to a small, shared set of predicates"}
	var out string
	var useLLM, force bool
	var model modelFlags
	plan := &cobra.Command{
		Use:   "plan",
		Short: "Propose shared predicates for facts that use another; writes a plan only",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var m memory.LLM
			if useLLM || model.spec != "" {
				built, err := model.build(factReplyTokens, "leave out --use-llm")
				if err != nil {
					return err
				}
				m = built
			}
			p, err := storeFromCtx(cmd.Context()).PlanFactNormalize(cmd.Context(), m)
			if err != nil {
				return err
			}
			for _, f := range p.Facts {
				fmt.Printf("  %s\n    → %s: %s\n", f.Text, f.NewPredicate, f.NewObject)
			}
			fmt.Printf("%d fact(s) to rewrite.\n", len(p.Facts))
			return writePlan(out, p, "houkai fact normalize apply")
		},
	}
	plan.Flags().StringVar(&out, "out", "facts.plan.json", "Write the plan here")
	plan.Flags().BoolVar(&useLLM, "use-llm", false, "Also rewrite by meaning, with the model under [llm]")
	model.register(plan, "provider:model (implies --use-llm)", "Agree to send facts off this machine")

	apply := &cobra.Command{
		Use:   "apply <plan>",
		Short: "Restate the planned facts and end their old form; deletes nothing",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p memory.FactPlan
			if err := readPlan(args[0], &p); err != nil {
				return err
			}
			applied, stale, err := storeFromCtx(cmd.Context()).ApplyFactNormalize(cmd.Context(), p, force)
			if err != nil {
				return err
			}
			fmt.Printf("Rewrote %d fact(s); %d no longer open.\n", applied, stale)
			return nil
		},
	}
	apply.Flags().BoolVar(&force, "force", false, "Apply although facts changed")
	cmd.AddCommand(plan, apply)
	return cmd
}

func newLinksCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "links", Short: "Suggest and apply links between memories that share names, " +
		"or that are recalled together"}
	var out string
	var maxLinks, maxPerMemory, minCount int
	var corecall bool
	suggest := &cobra.Command{
		Use:   "suggest",
		Short: "Show which memories would be linked, strongest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if corecall {
				return suggestCorecallLinks(cmd, minCount, maxLinks, maxPerMemory, out)
			}
			p, err := storeFromCtx(cmd.Context()).PlanAutolinks(cmd.Context(), maxLinks, maxPerMemory)
			if err != nil {
				return err
			}
			for _, l := range p.Links {
				fmt.Printf("%.2f  %s\n      %s %s\n      %s %s\n", l.Weight, strings.Join(l.SharedEntities, ", "),
					fmtID(l.Src), l.PreviewSrc, fmtID(l.Dst), l.PreviewDst)
			}
			if len(p.Links) == 0 {
				fmt.Println("Nothing to suggest. Memories need entities first: houkai entities backfill --apply")
				return nil
			}
			if out == "" {
				return nil
			}
			return writePlan(out, p, "houkai links apply")
		},
	}
	suggest.Flags().StringVar(&out, "out", "", "Write the plan here")
	suggest.Flags().IntVar(&maxLinks, "max-links", memory.AutolinkMaxLinks, "Most links to propose")
	suggest.Flags().IntVar(&maxPerMemory, "max-per-memory", memory.AutolinkMaxPerMemory, "Most links for one memory")
	suggest.Flags().BoolVar(&corecall, "corecall", false, "Propose from use: memories that recalls returned together")
	suggest.Flags().IntVar(&minCount, "min-count", memory.CorecallMinCount, "With --corecall: times seen together")

	var force bool
	apply := &cobra.Command{
		Use:   "apply <plan>",
		Short: "Create the links in a plan",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p memory.LinkPlan
			if err := readPlan(args[0], &p); err != nil {
				return err
			}
			applied, skipped, err := storeFromCtx(cmd.Context()).ApplyLinkPlan(cmd.Context(), p, force)
			if err != nil {
				return err
			}
			fmt.Printf("Linked %d pair(s), skipped %d.\n", applied, skipped)
			return nil
		},
	}
	apply.Flags().BoolVar(&force, "force", false, "Apply although the store changed")

	var really, pruneCorecall bool
	prune := &cobra.Command{
		Use:   "prune-auto",
		Short: "Remove applied links whose shared names are gone; your own links stay",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			prune := storeFromCtx(cmd.Context()).PruneAutolinks
			if pruneCorecall {
				prune = storeFromCtx(cmd.Context()).PruneCorecallLinks
			}
			res, err := prune(cmd.Context(), really)
			if err != nil {
				return err
			}
			for _, e := range res.Stale {
				why := strings.Join(e.Shared, ", ")
				if pruneCorecall {
					why = fmt.Sprintf("recalled together %dx", e.Count)
				}
				fmt.Printf("%s → %s  (%s)\n", fmtID(e.Src), fmtID(e.Dst), why)
			}
			if really {
				fmt.Printf("Unlinked %d pair(s).\n", res.Removed)
			} else {
				fmt.Printf("Would unlink %d pair(s).\n", len(res.Stale))
			}
			return nil
		},
	}
	prune.Flags().BoolVar(&really, "apply", false, "Really unlink (default: dry run)")
	prune.Flags().BoolVar(&pruneCorecall, "corecall", false, "Remove the links made from co-recall instead, all of them")
	cmd.AddCommand(suggest, apply, prune)
	return cmd
}

func printTopics(a topics.Assignment) {
	for _, name := range a.Order {
		g := a.Topics[name]
		fmt.Printf("%5d  %s\n", g.Count, name)
		for _, e := range g.Examples {
			fmt.Printf("         %.2f  %s\n", e.Confidence, e.Text)
		}
	}
	fmt.Printf("%5d  (no topic close enough)\n", a.Unplaced)
}

// readTopics reads the user's own topics: a list, or an object holding one.
func readTopics(path string) ([]topics.Topic, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var list []topics.Topic
	if json.Unmarshal(data, &list) == nil && list != nil {
		return list, nil
	}
	var object struct {
		Topics []topics.Topic `json:"topics"`
	}
	if err := json.Unmarshal(data, &object); err != nil || object.Topics == nil {
		return nil, fmt.Errorf("%s: expected a JSON list of topics", path)
	}
	return object.Topics, nil
}

func newTopicsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "topics", Short: "Organise memories into topics"}
	var out, fromFile string
	var sample int
	var threshold float64
	var model modelFlags
	propose := &cobra.Command{
		Use:   "propose",
		Short: "Choose topics and preview who would get them; writes a plan only",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var m memory.LLM
			var given []topics.Topic
			var err error
			if fromFile != "" {
				given, err = readTopics(fromFile)
			} else {
				m, err = model.build(topics.MaxReplyTokens, "--from-file with your own topics")
			}
			if err != nil {
				return err
			}
			store := storeFromCtx(cmd.Context())
			p, err := topics.Propose(cmd.Context(), store, m, given, sample, 0)
			if err != nil {
				return err
			}
			a, err := topics.Assign(cmd.Context(), store, p, threshold, false)
			if err != nil {
				return err
			}
			printTopics(a)
			return writePlan(out, p, "houkai topics apply")
		},
	}
	const thresholdHelp = "Least similarity to assign"
	propose.Flags().StringVar(&out, "out", "topics.plan.json", "Write the plan here")
	propose.Flags().StringVar(&fromFile, "from-file", "", "Your own topics: a JSON list of {name, description}")
	propose.Flags().IntVar(&sample, "sample", topics.DefaultSample, "Memories shown to the model")
	propose.Flags().Float64Var(&threshold, "threshold", topics.DefaultThreshold, thresholdHelp)
	model.register(propose, "provider:model (default: [llm] model in the config file)",
		"Agree to send sampled memories off this machine")

	var force bool
	var applyThreshold float64
	apply := &cobra.Command{
		Use:   "apply <plan>",
		Short: "Tag every memory without a topic; existing topic tags are kept",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p topics.Proposal
			if err := readPlan(args[0], &p); err != nil {
				return err
			}
			a, err := topics.Apply(cmd.Context(), storeFromCtx(cmd.Context()), p, applyThreshold, force)
			if err != nil {
				return err
			}
			printTopics(a)
			fmt.Printf("Tagged %d memories.\n", len(a.Assignments))
			return nil
		},
	}
	apply.Flags().Float64Var(&applyThreshold, "threshold", topics.DefaultThreshold, thresholdHelp)
	apply.Flags().BoolVar(&force, "force", false, "Apply although the store changed")
	cmd.AddCommand(propose, apply)
	return cmd
}

func newRebuildVectorsCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "rebuild-vectors",
		Short: "Re-embed every memory with the configured embedding model",
		Long: `Re-embed every memory with the configured embedding model.

The way to move a collection to another model. Ids, text, tags, links,
importance and timestamps are preserved; only the embeddings change. Every
text is embedded before anything is written.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store := storeFromCtx(cmd.Context())
			name := store.Config().Collection
			n, err := store.Count(cmd.Context())
			if err != nil {
				return err
			}
			if !yes && !Confirm(fmt.Sprintf("Re-embed %d memories in %q?", n, name)) {
				fmt.Println("Aborted.")
				return nil
			}
			if n, err = store.RebuildVectors(cmd.Context()); err != nil {
				return err
			}
			fmt.Printf("Rebuilt the vectors of %q: %d memories re-embedded.\n", name, n)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation")
	return cmd
}
