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
	var hooks, removeHooks bool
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

	register := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if hooks || removeHooks {
			return runHooks(&f, cfgFromCtx(cmd.Context()).StorePath, removeHooks)
		}
		err := register(cmd, args)
		if f.verify {
			// Optional, so it is reported without failing the check. --settings
			// names the MCP config here, not the hooks' settings.json.
			g := f
			g.settingsPath, g.binaryPath = "", ""
			if inst, herr := hookInstaller(&g, cfgFromCtx(cmd.Context()).StorePath); herr == nil {
				printHookStatus(inst.VerifyHooks())
			}
		}
		return err
	}
	cmd.Flags().BoolVar(&hooks, "hooks", false,
		"Instead of the MCP server, install session hooks: save checkpoints and show remembered context at session start "+
			"(--settings then names settings.json, --binary ai-houkai-hook)")
	cmd.Flags().BoolVar(&removeHooks, "remove-hooks", false, "Remove those hooks and nothing else")
	for _, other := range []string{"hooks", "verify", "print"} {
		cmd.MarkFlagsMutuallyExclusive("remove-hooks", other)
	}
	return cmd
}

// hookInstaller overlays the flags that matter to the hooks. They live in
// settings.json, a different file from the MCP registration.
func hookInstaller(f *installFlags, storePath string) (installer.ClaudeCodeInstaller, error) {
	i := installer.DefaultInstaller()
	var err error
	if i.MemoryPath, err = f.storeFor(storePath); err != nil {
		return i, err
	}
	if f.collection != "" {
		i.Collection = f.collection
	}
	if f.project {
		i.HooksPath = installer.ClaudeProjectSettingsPath
	}
	if f.settingsPath != "" {
		i.HooksPath = f.settingsPath
	}
	if f.binaryPath != "" {
		i.HookBinaryPath, err = absCommand(f.binaryPath)
	}
	return i, err
}

// runHooks is the --hooks / --remove-hooks side of `install claude-code`.
// --verify and --print keep their meaning: look, do not write.
func runHooks(f *installFlags, storePath string, remove bool) error {
	if _, err := installer.ProfileEnvFor(f.profile); err != nil {
		return err
	}
	inst, err := hookInstaller(f, storePath)
	if err != nil {
		return err
	}
	switch {
	case remove:
		removed, err := inst.RemoveHooks()
		if err != nil {
			return err
		}
		if removed {
			fmt.Printf("hooks removed from %s\n", inst.HooksPath)
		} else {
			fmt.Printf("no AI-Houkai hooks in %s\n", inst.HooksPath)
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
	fmt.Println("takes effect in the next Claude Code session")
	fmt.Println(installer.ClaudeMDHooksSnippet())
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
	level, missing := "ok  ", ""
	if len(st.Missing) > 0 {
		level = "warn"
		missing = fmt.Sprintf(" (missing %s)", strings.Join(st.Missing, ", "))
	}
	fmt.Printf("  %s hooks registered in %s: %s%s\n",
		level, st.Path, strings.Join(st.Installed, ", "), missing)
	if st.BinaryFound {
		fmt.Printf("  ok   %s found\n", installer.HookBinary)
	} else {
		fmt.Printf("  warn %s is not on PATH\n", installer.HookBinary)
	}
}

func newInstallCursorCmd() *cobra.Command {
	return newInstallClientCmd(installClient{
		use:         "cursor",
		short:       "Register ai-houkai-mcp in Cursor's mcp.json",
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
	}, &installFlags{})
}

func newInstallOpenCodeCmd() *cobra.Command {
	return newInstallClientCmd(installClient{
		use:         "opencode",
		short:       "Register ai-houkai-mcp in OpenCode's opencode.json",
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
	}, &installFlags{})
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
