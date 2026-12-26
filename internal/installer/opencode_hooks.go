package installer

// OpenCode has no hooks file: it loads every module in its plugin directory.
// So its lifecycle hooks are one file of ours, which runs ai-houkai-hook when
// a prompt is sent, a turn ends, a session is compacted or goes away, and
// puts the wake-up block in the system prompt.
//
//	~/.config/opencode/plugins/ai-houkai.js   global (all projects)
//	<project>/.opencode/plugins/ai-houkai.js  project-scoped

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// OpenCodeProjectHooksPath is the project-scoped plugin location.
var OpenCodeProjectHooksPath = filepath.Join(".opencode", "plugins", "ai-houkai.js")

// pluginMarker starts every plugin this installer wrote. A file without it
// is someone else's, and is neither replaced nor removed.
const pluginMarker = "// ai-houkai plugin v"

//go:embed opencode_plugin.js
var pluginTemplate string

var pluginConfig = regexp.MustCompile(`/\*config\*/.*?/\*end\*/`)

func (i OpenCodeInstaller) hookCommand() string {
	if i.HookBinaryPath != "" {
		return i.HookBinaryPath
	}
	return ResolveHookCommand()
}

// BuildPlugin is the plugin module, pointed at this store.
func (i OpenCodeInstaller) BuildPlugin() string {
	// JSON is also a JavaScript literal, so any path is quoted correctly.
	var fields []string
	for _, f := range [][2]string{
		{"command", i.hookCommand()},
		{"store", expandHome(i.MemoryPath)},
		{"collection", i.Collection},
	} {
		value, _ := marshalRaw(f[1]) // a string always encodes
		fields = append(fields, fmt.Sprintf("%q: %s", f[0], value))
	}
	config := "{" + strings.Join(fields, ", ") + "}"
	spot := pluginConfig.FindStringIndex(pluginTemplate)
	return pluginTemplate[:spot[0]] + config + pluginTemplate[spot[1]:]
}

// installedPlugin is what is in our place, with false when nothing is. A file
// that is not ours is an error.
func (i OpenCodeInstaller) installedPlugin() (string, bool, error) {
	path := expandHome(i.HooksPath)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !strings.HasPrefix(string(data), pluginMarker) {
		return "", false, fmt.Errorf("%s was not written by this installer — move it, then re-run", path)
	}
	return string(data), true, nil
}

// InstallHooks writes the plugin, in place of an earlier one of ours. Returns
// the file written.
func (i OpenCodeInstaller) InstallHooks() (string, error) {
	path := expandHome(i.HooksPath)
	if _, _, err := i.installedPlugin(); err != nil {
		return path, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return path, err
	}
	// The suffix keeps OpenCode, which watches the directory, from loading it.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(i.BuildPlugin()), 0o644); err != nil {
		return path, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return path, err
	}
	return path, nil
}

// RemoveHooks undoes InstallHooks; false when there was nothing to remove.
func (i OpenCodeInstaller) RemoveHooks() (bool, error) {
	if _, found, err := i.installedPlugin(); err != nil || !found {
		return false, err
	}
	return true, os.Remove(expandHome(i.HooksPath))
}

// PrintHooks prints the plugin for saving by hand.
func (i OpenCodeInstaller) PrintHooks() { fmt.Print(i.BuildPlugin()) }

// VerifyHooks checks that the plugin is the one an install would write, and
// that the binary it runs is reachable.
func (i OpenCodeInstaller) VerifyHooks() HookStatus {
	st := HookStatus{Path: expandHome(i.HooksPath), Plugin: true}
	st.Binary, st.BinaryFound = findBinary(i.hookCommand())
	text, found, err := i.installedPlugin()
	if err != nil || !found {
		st.Err = err
		return st
	}
	st.Installed = []string{"plugin"}
	st.Stale = text != i.BuildPlugin()
	st.Notes = unsupportedIngest("OpenCode")
	return st
}
