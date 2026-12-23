package cli

import (
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/drain"
	"github.com/nexusriot/ai-houkai-go/internal/entities"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

func newSourcesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "sources", Short: "List and remove ingested documents and transcripts"}
	var prefix string
	list := &cobra.Command{
		Use:   "list",
		Short: "Every tracked source, most recently ingested first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			found, err := storeFromCtx(cmd.Context()).ListSources(prefix)
			if err != nil {
				return err
			}
			if fmtFromCtx(cmd.Context()) == FormatJSON {
				if found == nil {
					found = []memory.SourceStatus{}
				}
				return printJSON(found)
			}
			if len(found) == 0 {
				fmt.Println("No tracked sources.")
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "SOURCE\tSTATE\tCHUNKS\tLIVE\tRETIRED\tINGESTED")
			for _, s := range found {
				fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%s\n", s.Source, s.State, s.ChunkTotal,
					s.Live, s.Retired, fmtAge(s.UpdatedAt))
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&prefix, "prefix", "", "Only sources starting with this, e.g. file: or transcript:")

	var apply, hard, yes bool
	forget := &cobra.Command{
		Use:   "forget <source>",
		Short: "Remove every chunk filed from a source",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store := storeFromCtx(cmd.Context())
			n, err := store.ForgetSource(cmd.Context(), args[0], true, false)
			if err != nil {
				return err
			}
			if !apply {
				fmt.Printf("Would remove %d memories. Pass --apply to do it.\n", n)
				return nil
			}
			verb, done := "Trash", "Trashed"
			if hard {
				verb, done = "Permanently delete", "Deleted"
			}
			if !yes && !Confirm(fmt.Sprintf("%s %d memories from %q?", verb, n, args[0])) {
				fmt.Println("Aborted.")
				return nil
			}
			if n, err = store.ForgetSource(cmd.Context(), args[0], false, hard); err != nil {
				return err
			}
			fmt.Printf("%s %d memories.\n", done, n)
			return nil
		},
	}
	forget.Flags().BoolVar(&apply, "apply", false, "Really remove (default: dry run)")
	forget.Flags().BoolVar(&hard, "hard", false, "Delete for good instead of trashing")
	forget.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation")
	cmd.AddCommand(list, forget)
	return cmd
}

func newDiaryCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "diary", Short: "Read and write an agent's diary"}
	var topic, project string
	var importance float32
	write := &cobra.Command{
		Use:   "write <agent> <entry>",
		Short: "Append an entry to an agent's diary",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			imp, err := optImportance(cmd, importance)
			if err != nil {
				return err
			}
			m, _, err := storeFromCtx(cmd.Context()).DiaryWrite(cmd.Context(), memory.DiaryEntry{
				Agent: args[0], Entry: args[1], Topic: topic, Project: project, Importance: imp})
			if err != nil {
				return err
			}
			fmt.Printf("Wrote %s to %s\n", fmtID(m.ID), m.Source)
			return nil
		},
	}
	write.Flags().StringVar(&topic, "topic", "", "What it is about")
	write.Flags().StringVar(&project, "project", "", "The project it belongs to")
	write.Flags().Float32VarP(&importance, "importance", "i", 0, "Importance 0.0–1.0")

	var lastN int
	var readProject, since string
	read := &cobra.Command{
		Use:   "read [agent]",
		Short: "An agent's latest entries, newest first (default agent: claude-code)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agent := "claude-code"
			if len(args) > 0 {
				agent = args[0]
			}
			sinceTS, _, err := timeparse.Parse(since)
			if err != nil {
				return err
			}
			mems, err := storeFromCtx(cmd.Context()).DiaryRead(cmd.Context(), agent, lastN, readProject, sinceTS)
			if err != nil {
				return err
			}
			if fmtFromCtx(cmd.Context()) == FormatJSON {
				out := make([]map[string]any, len(mems))
				for i, m := range mems {
					out[i] = m.ToDict()
				}
				return printJSON(out)
			}
			if len(mems) == 0 {
				fmt.Println("No entries.")
			}
			for _, m := range mems {
				fmt.Printf("[%s] %s\n\n", fmtMinute(m.CreatedAt), m.Text)
			}
			return nil
		},
	}
	read.Flags().IntVarP(&lastN, "last", "n", 10, "How many entries")
	read.Flags().StringVar(&readProject, "project", "", "Only entries of this project")
	read.Flags().StringVar(&since, "since", "", "Date, or a span like 7d")
	cmd.AddCommand(write, read)
	return cmd
}

func fmtMinute(ts float64) string {
	if ts == 0 {
		return "…"
	}
	return time.Unix(int64(ts), 0).Format("2006-01-02 15:04")
}

func newWakeupCmd() *cobra.Command {
	var o memory.WakeupOpts
	var trust string
	cmd := &cobra.Command{
		Use:   "wakeup",
		Short: "Print the context a new session starts with",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.MinTrust = memory.TrustLevel(trust)
			pack, err := storeFromCtx(cmd.Context()).WakeupPack(cmd.Context(), o)
			if err != nil {
				return err
			}
			if pack.Text == "" {
				pack.Text = "Nothing to show yet."
			}
			fmt.Println(pack.Text)
			return nil
		},
	}
	cmd.Flags().IntVar(&o.TokenBudget, "budget", memory.WakeupBudget, "Tokens for recalled data")
	cmd.Flags().StringVar(&o.Project, "project", "", "Leave out other projects")
	cmd.Flags().StringVar(&trust, "min-trust", string(memory.TrustReported), "trusted | reported | untrusted")
	return cmd
}

func newSpoolCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "spool", Short: "Inspect and drain the queue written by client hooks"}
	status := &cobra.Command{
		Use:         "status",
		Short:       "What is waiting, what failed, and whether a server will handle it",
		Args:        cobra.NoArgs,
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := cfgFromCtx(cmd.Context())
			st, err := spool.GetStatus(cfg.StorePath, cfg.Collection)
			if err != nil {
				return err
			}
			jobs, err := spool.Failed(cfg.StorePath, cfg.Collection)
			if err != nil {
				return err
			}
			if fmtFromCtx(cmd.Context()) == FormatJSON {
				type failure struct {
					Kind  string `json:"kind"`
					Error string `json:"error"`
				}
				failures := make([]failure, len(jobs))
				for i, j := range jobs {
					failures[i] = failure{j.Kind, j.Error}
				}
				return printJSON(struct {
					spool.Status
					Failures []failure `json:"failures"`
				}{st, failures})
			}
			server, drained := "none", "never"
			if st.ServerPresent {
				server = "running"
			}
			if st.LastDrainAt != nil {
				drained = fmtAge(*st.LastDrainAt)
			}
			fmt.Printf("Pending:    %d\nFailed:     %d\nServer:     %s\nLast drain: %s\n",
				st.Pending, st.Failed, server, drained)
			for _, j := range jobs {
				fmt.Printf("  %s: %s\n", j.Kind, j.Error)
			}
			return nil
		},
	}

	var wait float64
	var force bool
	drainCmd := &cobra.Command{
		Use:   "drain",
		Short: "File everything that is waiting, unless a running server will",
		Args:  cobra.NoArgs,
		// The store is opened only after any server has gone: the backend
		// reads the collection once, and would miss what the server wrote.
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := cfgFromCtx(cmd.Context())
			waiting, err := spool.HasPending(cfg.StorePath, cfg.Collection)
			if err != nil {
				return err
			}
			if !waiting {
				// A session-end hook asks for this even when it queued nothing.
				if _, err := spool.PruneFailed(cfg.StorePath, cfg.Collection, time.Now()); err != nil {
					return err
				}
				fmt.Println("Nothing to drain.")
				return nil
			}
			if !force {
				if !spool.AutoDrain {
					return fmt.Errorf("this platform cannot tell whether a server is running: " +
						"stop any server, then pass --force")
				}
				stopAt := time.Now().Add(time.Duration(wait * float64(time.Second)))
				for {
					present, err := spool.ServerPresent(cfg.StorePath, cfg.Collection)
					if err != nil {
						return err
					}
					if !present {
						break
					}
					if !time.Now().Before(stopAt) {
						fmt.Println("spool is drained by a running server")
						return nil
					}
					time.Sleep(200 * time.Millisecond)
				}
			}
			store, _, err := openStore(cfg)
			if err != nil {
				return err
			}
			res, err := drain.Drain(cmd.Context(), store, drain.Options{TokenBudget: hooksConfig().WakeupTokenBudget})
			if err != nil {
				return err
			}
			if res.Skipped {
				fmt.Println("Another process is draining the spool.")
				return nil
			}
			fmt.Printf("Filed %d job(s), %d waiting, %d given up on.\n", res.Processed, res.Remaining, res.Failed)
			for _, e := range res.Errors {
				fmt.Fprintf(os.Stderr, "  %s\n", e)
			}
			return nil
		},
	}
	drainCmd.Flags().Float64Var(&wait, "wait", 0, "Seconds to wait for a running server to exit")
	drainCmd.Flags().BoolVar(&force, "force", false, "Drain even though a server has the store open")

	retry := &cobra.Command{
		Use:         "retry-failed",
		Short:       "Queue the failed jobs again",
		Args:        cobra.NoArgs,
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := cfgFromCtx(cmd.Context())
			n, err := spool.RetryFailed(cfg.StorePath, cfg.Collection)
			if err == nil {
				fmt.Printf("Requeued %d job(s).\n", n)
			}
			return err
		},
	}
	cmd.AddCommand(status, drainCmd, retry)
	return cmd
}

func newEntitiesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "entities", Short: "Manage the names used to filter, rank and link memories"}

	// change edits the registry file and says what was done.
	change := func(edit func(r *entities.Registry, names []string) string) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			names, err := entities.Check(args)
			if err != nil {
				return err
			}
			if len(names) != len(args) {
				return fmt.Errorf("the names must be different")
			}
			cfg := cfgFromCtx(cmd.Context())
			path := memory.EntityRegistryPath(cfg.StorePath, cfg.Collection)
			r, err := entities.LoadRegistry(path)
			if err != nil {
				return err
			}
			msg := edit(r, names)
			if err := r.Save(path); err != nil {
				return err
			}
			fmt.Println(msg)
			return nil
		}
	}

	show := &cobra.Command{
		Use:         "show",
		Short:       "Print the registry",
		Args:        cobra.NoArgs,
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := cfgFromCtx(cmd.Context())
			r, err := entities.LoadRegistry(memory.EntityRegistryPath(cfg.StorePath, cfg.Collection))
			if err != nil {
				return err
			}
			list := func(v []string) []string { return append([]string{}, v...) }
			people, aliases := r.People, r.Aliases
			if people == nil {
				people = map[string]any{}
			}
			if aliases == nil {
				aliases = map[string]string{}
			}
			return printJSON(map[string]any{"people": people, "projects": list(r.Projects),
				"aliases": aliases, "blocked": list(r.Blocked)})
		},
	}
	var person bool
	add := &cobra.Command{
		Use:         "add <name>",
		Short:       "Always recognise a name",
		Args:        cobra.ExactArgs(1),
		Annotations: withoutStore,
		RunE: change(func(r *entities.Registry, names []string) string {
			name := names[0]
			if person {
				if r.People == nil {
					r.People = map[string]any{}
				}
				if _, ok := r.People[name]; !ok {
					r.People[name] = map[string]any{}
				}
			} else if !containsTag(r.Projects, name) {
				r.Projects = append(r.Projects, name)
			}
			return fmt.Sprintf("Added %q. Run 'houkai entities backfill' for memories already stored.", name)
		}),
	}
	add.Flags().BoolVar(&person, "person", false, "A person rather than a project")
	alias := &cobra.Command{
		Use:         "alias <spelling> <name>",
		Short:       "Record another spelling of a name",
		Example:     "  houkai entities alias k8s Kubernetes",
		Args:        cobra.ExactArgs(2),
		Annotations: withoutStore,
		RunE: change(func(r *entities.Registry, names []string) string {
			if r.Aliases == nil {
				r.Aliases = map[string]string{}
			}
			r.Aliases[names[0]] = names[1]
			return fmt.Sprintf("%q now means %q.", names[0], names[1])
		}),
	}
	block := &cobra.Command{
		Use:         "block <name>",
		Short:       "Never treat a name as an entity",
		Args:        cobra.ExactArgs(1),
		Annotations: withoutStore,
		RunE: change(func(r *entities.Registry, names []string) string {
			key := entities.Key(names[0])
			for _, b := range r.Blocked {
				if entities.Key(b) == key {
					return fmt.Sprintf("Blocked %q.", key)
				}
			}
			r.Blocked = append(r.Blocked, names[0])
			return fmt.Sprintf("Blocked %q.", key)
		}),
	}
	var apply bool
	backfill := &cobra.Command{
		Use:   "backfill",
		Short: "Find the names in memories that have none recorded",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := storeFromCtx(cmd.Context()).BackfillEntities(cmd.Context(), apply)
			if err != nil {
				return err
			}
			verb := "Would annotate"
			if apply {
				verb = "Annotated"
			}
			fmt.Printf("%s %d memories.\n", verb, res.Memories)
			for _, t := range res.Top {
				fmt.Printf("  %4d  %s\n", t.Count, t.Name)
			}
			if res.Memories > 0 && !apply {
				fmt.Println("Pass --apply to write.")
			}
			return nil
		},
	}
	backfill.Flags().BoolVar(&apply, "apply", false, "Really write (default: dry run)")
	cmd.AddCommand(show, add, alias, block, backfill)
	return cmd
}
