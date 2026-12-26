package cli

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/installer"
	"github.com/spf13/cobra"
)

// installFlags are shared by every `houkai install <client>` subcommand.
type installFlags struct {
	settingsPath string
	memPath      string
	collection   string
	binaryPath   string
	profile      string
	project      bool
	verify       bool
	print        bool
}

// target is the subset of every installer that `installFlags` overrides. The
// three installer types are distinct structs with identical fields, so the
// flag-application step reaches them through pointers rather than repeating
// the same `if` blocks per client.
type target struct {
	memoryPath   *string
	collection   *string
	binaryPath   *string
	settingsPath *string
	extraEnv     *map[string]string
}

// apply overlays the user's flags onto an installer. projectPath is the
// client's project-scoped config location, used when --project is given.
func (f *installFlags) apply(t target, projectPath, storePath string) error {
	env, err := installer.ProfileEnvFor(f.profile)
	if err != nil {
		return err
	}
	*t.extraEnv = env
	if *t.memoryPath, err = f.storeFor(storePath); err != nil {
		return err
	}
	if f.collection != "" {
		*t.collection = f.collection
	}
	if f.binaryPath != "" {
		if *t.binaryPath, err = absCommand(f.binaryPath); err != nil {
			return err
		}
	}
	if f.project {
		*t.settingsPath = projectPath
	}
	// --settings is the last word: it overrides --project.
	if f.settingsPath != "" {
		*t.settingsPath = f.settingsPath
	}
	return nil
}

// storeFor is the store path to register: --memory-path, else the one this CLI
// itself uses, so that client and CLI share their memories. The client starts
// the server in a directory of its own, so a relative path would name another
// store there.
func (f *installFlags) storeFor(storePath string) (string, error) {
	if f.memPath != "" {
		storePath = expandHome(f.memPath)
	}
	return filepath.Abs(storePath)
}

// absCommand makes a path to a program absolute, and leaves a bare name to PATH.
func absCommand(command string) (string, error) {
	command = expandHome(command)
	if !strings.ContainsRune(command, filepath.Separator) {
		return command, nil
	}
	return filepath.Abs(command)
}

func (f *installFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.settingsPath, "settings", "", "Explicit config file path (overrides --project)")
	cmd.Flags().StringVar(&f.memPath, "memory-path", "", "Memory store path (default: the store this CLI uses)")
	cmd.Flags().StringVar(&f.collection, "collection", "", "Collection name")
	cmd.Flags().StringVar(&f.binaryPath, "binary", "", "Path to ai-houkai-mcp binary")
	cmd.Flags().StringVar(&f.profile, "profile", "full",
		"How many tools to offer the model: core, standard or full; core keeps every session's tool list short")
	cmd.Flags().BoolVar(&f.project, "project", false, "Install project-scoped instead of globally")
	cmd.Flags().BoolVar(&f.verify, "verify", false, "Check binary + registration instead of installing")
	cmd.Flags().BoolVar(&f.print, "print", false, "Print the config block instead of writing it")
}

// clientInstaller is the slice of each installer that the install command
// drives. The three concrete types are unrelated structs with the same shape.
type clientInstaller interface {
	Install() (string, error)
	Verify() bool
	RegisteredCommand() string
	PrintConfig()
}

// installClient is everything that differs between `houkai install cursor`,
// `... opencode` and `... claude-code`. The command body itself — apply flags,
// then --<snippet> / --verify / --print / install — is one function below,
// because all three were the same 41 lines with three strings swapped.
type installClient struct {
	use         string
	short       string
	projectPath string
	// newInstaller returns a default installer — as a POINTER, since the
	// flags below mutate it through `target` after it is built — plus the
	// fields those flags write to.
	newInstaller func() (clientInstaller, target)
	// Optional "print the instruction-file snippet and exit" flag.
	snippetFlag string
	snippetHelp string
	snippetHead string
	snippet     func() string
	// afterInstall prints the client's own post-install guidance.
	afterInstall func()
}

func newInstallClientCmd(c installClient, f *installFlags) *cobra.Command {
	var wantSnippet bool
	cmd := &cobra.Command{
		Use:         c.use,
		Short:       c.short,
		Args:        cobra.NoArgs,
		Annotations: withoutStore,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, tgt := c.newInstaller()
			if err := f.apply(tgt, c.projectPath, cfgFromCtx(cmd.Context()).StorePath); err != nil {
				return err
			}
			if wantSnippet {
				fmt.Println(c.snippetHead)
				fmt.Println()
				fmt.Println(c.snippet())
				return nil
			}
			if f.verify {
				return verifyInstall(*tgt.settingsPath, inst.Verify(), inst.RegisteredCommand())
			}
			if f.print {
				inst.PrintConfig()
				return nil
			}
			path, err := inst.Install()
			if err != nil {
				return err
			}
			fmt.Printf("installed to %s\n", path)
			c.afterInstall()
			return nil
		},
	}
	f.register(cmd)
	if c.snippetFlag != "" {
		cmd.Flags().BoolVar(&wantSnippet, c.snippetFlag, false, c.snippetHelp)
	}
	return cmd
}

func newInstallCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "install",
		Args:        cobra.NoArgs, // or a mistyped client would install Claude Code
		Annotations: withoutStore,
		Short:       "Register ai-houkai-mcp with an MCP client (claude-code, cursor, opencode)",
	}
	cmd.AddCommand(
		newInstallClaudeCodeCmd(),
		newInstallCursorCmd(),
		newInstallOpenCodeCmd(),
	)
	// Bare `houkai install` keeps its historical meaning: Claude Code.
	claudeFallback := newInstallClaudeCodeCmd()
	cmd.RunE = claudeFallback.RunE
	cmd.Flags().AddFlagSet(claudeFallback.Flags())
	return cmd
}

func newInstallClaudeCodeCmd() *cobra.Command {
	var f installFlags
	cmd := newInstallClientCmd(installClient{
		use:         "claude-code",
		short:       "Register ai-houkai-mcp with Claude Code (~/.claude.json, or ./.mcp.json with --project)",
		projectPath: ".mcp.json",
		newInstaller: func() (clientInstaller, target) {
			i := installer.DefaultInstaller()
			return &i, target{&i.MemoryPath, &i.Collection, &i.BinaryPath, &i.SettingsPath, &i.ExtraEnv}
		},
		afterInstall: func() { fmt.Println(installer.ClaudeMDSnippet()) },
	}, &f)
	addHooks(cmd, &f, clientHooks{
		file:        "settings.json",
		projectPath: installer.ClaudeProjectSettingsPath,
		newInstaller: func() (hookInstaller, hookTarget) {
			i := installer.DefaultInstaller()
			return &i, hookTarget{&i.MemoryPath, &i.Collection, &i.HookBinaryPath, &i.HooksPath}
		},
		installed: func() {
			fmt.Println("takes effect in the next Claude Code session")
			fmt.Println(installer.ClaudeMDHooksSnippet())
		},
	})
	return cmd
}

// hookInstaller is the slice of each installer that --hooks drives.
type hookInstaller interface {
	InstallHooks() (string, error)
	RemoveHooks() (bool, error)
	PrintHooks()
	VerifyHooks() installer.HookStatus
}

// hookTarget is the fields of an installer that matter to its hooks. They
// live in a file of their own, not the one the MCP server is registered in.
type hookTarget struct {
	memoryPath *string
	collection *string
	binaryPath *string // ai-houkai-hook
	hooksPath  *string
}

// clientHooks is what differs between the clients' --hooks.
type clientHooks struct {
	// file is what the hooks are written to, for the help text.
	file        string
	projectPath string
	// ownFlag says that --hooks-path names the file. Without it --settings
	// does, as it always has for Claude Code.
	ownFlag      bool
	newInstaller func() (hookInstaller, hookTarget)
	// snippetFlag prints snippet, the memory guide for a client whose
	// sessions are saved for it, when given together with --hooks.
	snippetFlag, snippetHead, snippet string
	// installed says when the hooks take effect.
	installed func()
}

// addHooks gives a client's install command its session hooks: --hooks and
// --remove-hooks, with --verify and --print keeping their meaning (look, do
// not write).
func addHooks(cmd *cobra.Command, f *installFlags, h clientHooks) {
	var hooks, removeHooks bool
	var hooksPath string
	build := func(g *installFlags, path, storePath string) (hookInstaller, string, error) {
		inst, t := h.newInstaller()
		var err error
		if *t.memoryPath, err = g.storeFor(storePath); err != nil {
			return nil, "", err
		}
		if g.collection != "" {
			*t.collection = g.collection
		}
		if g.project {
			*t.hooksPath = h.projectPath
		}
		if path != "" {
			*t.hooksPath = path
		}
		if g.binaryPath != "" {
			*t.binaryPath, err = absCommand(g.binaryPath)
		}
		return inst, *t.hooksPath, err
	}
	register := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		storePath := cfgFromCtx(cmd.Context()).StorePath
		path := hooksPath
		if hooks || removeHooks {
			if !h.ownFlag {
				path = f.settingsPath
			}
			if _, err := installer.ProfileEnvFor(f.profile); err != nil {
				return err
			}
			inst, path, err := build(f, path, storePath)
			if err != nil {
				return err
			}
			if h.snippetFlag != "" && hooks {
				if want, _ := cmd.Flags().GetBool(h.snippetFlag); want {
					fmt.Printf("%s\n\n%s\n\n", h.snippetHead, h.snippet)
				}
			}
			return runHooks(inst, path, f, removeHooks, h.installed)
		}
		err := register(cmd, args)
		if f.verify {
			// Optional, so it is reported without failing the check.
			// --settings and --binary name the MCP side here.
			g := *f
			g.binaryPath = ""
			if inst, _, herr := build(&g, path, storePath); herr == nil {
				printHookStatus(inst.VerifyHooks())
			}
		}
		return err
	}
	where := "--settings then names " + h.file
	if h.ownFlag {
		where = "--hooks-path names the file"
		cmd.Flags().StringVar(&hooksPath, "hooks-path", "",
			"File for the hooks (default: the client's own "+h.file+", or the project's with --project)")
	}
	cmd.Flags().BoolVar(&hooks, "hooks", false,
		"Instead of the MCP server, install session hooks: save checkpoints and show remembered context at session start "+
			"("+where+", --binary ai-houkai-hook)")
	cmd.Flags().BoolVar(&removeHooks, "remove-hooks", false, "Remove those hooks and nothing else")
	for _, other := range []string{"hooks", "verify", "print"} {
		cmd.MarkFlagsMutuallyExclusive("remove-hooks", other)
	}
}

// runHooks is the --hooks / --remove-hooks side of an install command.
func runHooks(inst hookInstaller, path string, f *installFlags, remove bool, installed func()) error {
	switch {
	case remove:
		removed, err := inst.RemoveHooks()
		if err != nil {
			return err
		}
		if removed {
			fmt.Printf("hooks removed from %s\n", path)
		} else {
			fmt.Printf("no AI-Houkai hooks in %s\n", path)
		}
		return nil
	case f.verify:
		st := inst.VerifyHooks()
		printHookStatus(st)
		if !st.OK() {
			return fmt.Errorf("verification failed")
		}
		return nil
	case f.print:
		inst.PrintHooks()
		return nil
	}
	path, err := inst.InstallHooks()
	if err != nil {
		return err
	}
	fmt.Printf("hooks written: %s\n", path)
	installed()
	return nil
}

func printHookStatus(st installer.HookStatus) {
	if st.Err != nil {
		fmt.Printf("  warn %v\n", st.Err)
		return
	}
	if len(st.Installed) == 0 {
		fmt.Println("  info hooks not installed (optional): --hooks")
		return
	}
	switch {
	case st.Plugin && st.Stale:
		fmt.Printf("  warn %s is from another version or for another store — rerun --hooks\n", st.Path)
	case st.Plugin:
		fmt.Printf("  ok   plugin installed: %s\n", st.Path)
	default:
		level, missing := "ok  ", ""
		if len(st.Missing) > 0 {
			level = "warn"
			missing = fmt.Sprintf(" (missing %s)", strings.Join(st.Missing, ", "))
		}
		fmt.Printf("  %s hooks registered in %s: %s%s\n",
			level, st.Path, strings.Join(st.Installed, ", "), missing)
	}
	if st.BinaryFound {
		fmt.Printf("  ok   %s found\n", installer.HookBinary)
	} else {
		fmt.Printf("  warn %s is not on PATH\n", installer.HookBinary)
	}
	for _, note := range st.Notes {
		fmt.Printf("  %s\n", note)
	}
}

func newInstallCursorCmd() *cobra.Command {
	var f installFlags
	cmd := newInstallClientCmd(installClient{
		use:         "cursor",
		short:       "Register ai-houkai-mcp in Cursor's mcp.json, or session hooks in its hooks.json",
		projectPath: installer.CursorProjectConfigPath,
		newInstaller: func() (clientInstaller, target) {
			i := installer.DefaultCursorInstaller()
			return &i, target{&i.MemoryPath, &i.Collection, &i.BinaryPath, &i.SettingsPath, &i.ExtraEnv}
		},
		snippetFlag: "rule",
		snippetHelp: "Print a .cursor/rules/*.mdc memory-usage snippet",
		snippetHead: ".cursor/rules/ai-houkai-memory.mdc",
		snippet:     func() string { return installer.CursorRuleSnippet },
		afterInstall: func() {
			fmt.Println("Reload Cursor, then check Settings → MCP.")
			fmt.Println("Tip: `houkai install cursor --rule` prints a .cursor/rules memory-usage snippet.")
		},
	}, &f)
	addHooks(cmd, &f, clientHooks{
		file:        "hooks.json",
		projectPath: installer.CursorProjectHooksPath,
		ownFlag:     true,
		newInstaller: func() (hookInstaller, hookTarget) {
			i := installer.DefaultCursorInstaller()
			return &i, hookTarget{&i.MemoryPath, &i.Collection, &i.HookBinaryPath, &i.HooksPath}
		},
		snippetFlag: "rule",
		snippetHead: ".cursor/rules/ai-houkai-memory.mdc",
		snippet:     installer.CursorRuleHooksSnippet,
		installed:   func() { fmt.Println("takes effect when Cursor is restarted") },
	})
	return cmd
}

func newInstallOpenCodeCmd() *cobra.Command {
	var f installFlags
	cmd := newInstallClientCmd(installClient{
		use:         "opencode",
		short:       "Register ai-houkai-mcp in OpenCode's opencode.json, or session hooks as a plugin",
		projectPath: installer.OpenCodeProjectConfigPath,
		newInstaller: func() (clientInstaller, target) {
			i := installer.DefaultOpenCodeInstaller()
			return &i, target{&i.MemoryPath, &i.Collection, &i.BinaryPath, &i.SettingsPath, &i.ExtraEnv}
		},
		snippetFlag: "agents",
		snippetHelp: "Print an AGENTS.md memory-usage snippet",
		snippetHead: "AGENTS.md snippet",
		snippet:     func() string { return installer.OpenCodeAgentsSnippet },
		afterInstall: func() {
			fmt.Println("Restart OpenCode to load the memory tools.")
			fmt.Println("Tip: `houkai install opencode --agents` prints an AGENTS.md memory-usage snippet.")
		},
	}, &f)
	addHooks(cmd, &f, clientHooks{
		file:        "plugins/ai-houkai.js",
		projectPath: installer.OpenCodeProjectHooksPath,
		ownFlag:     true,
		newInstaller: func() (hookInstaller, hookTarget) {
			i := installer.DefaultOpenCodeInstaller()
			return &i, hookTarget{&i.MemoryPath, &i.Collection, &i.HookBinaryPath, &i.HooksPath}
		},
		snippetFlag: "agents",
		snippetHead: "AGENTS.md snippet",
		snippet:     installer.OpenCodeAgentsHooksSnippet,
		installed:   func() { fmt.Println("takes effect when OpenCode is restarted") },
	})
	return cmd
}

// verifyInstall reports the smoke-test result for an installer target.
func verifyInstall(settingsPath string, registered bool, command string) error {
	cmd, ok := installer.VerifyBinary(command)
	if ok {
		fmt.Printf("  ok   mcp binary: %s\n", cmd)
	} else {
		fmt.Printf("  err  %q not on PATH — install the ai-houkai-mcp binary\n", cmd)
	}
	if registered {
		fmt.Printf("  ok   registered in %s\n", settingsPath)
	} else {
		fmt.Printf("  warn not yet in %s — run install first\n", settingsPath)
	}
	if !ok || !registered {
		return fmt.Errorf("verification failed")
	}
	return nil
}
