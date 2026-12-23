// Package configfile reads the raw tables of config.toml.
//
// internal/cli decodes the same files into its own struct, but importing it
// loads the vector store. The client hooks cannot afford that.
package configfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

// SystemPath is the machine-wide config file; tests point it elsewhere.
var SystemPath = "/etc/ai-houkai/config.toml"

// Paths lists the config files, lowest priority first: machine-wide, the
// user's own, then $AI_HOUKAI_CONFIG. The command line reads the same ones.
func Paths() []string {
	paths := []string{SystemPath}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".config", "ai_houkai", "config.toml"))
	}
	if p := os.Getenv("AI_HOUKAI_CONFIG"); p != "" {
		paths = append(paths, p)
	}
	return paths
}

// Load merges every config file, a later one overriding single settings of an
// earlier one. A missing file is skipped; one that cannot be read or parsed is
// an error.
func Load() (map[string]any, error) {
	merged := map[string]any{}
	for _, path := range Paths() {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var table map[string]any
		if err := toml.Unmarshal(data, &table); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		merge(merged, table)
	}
	return merged, nil
}

func merge(into, from map[string]any) {
	for k, v := range from {
		sub, isTable := v.(map[string]any)
		have, had := into[k].(map[string]any)
		if isTable && had {
			merge(have, sub)
			continue
		}
		into[k] = v
	}
}

// Table returns the named table of cfg, nil when it is absent.
func Table(cfg map[string]any, name string) (map[string]any, error) {
	v, ok := cfg[name]
	if !ok {
		return nil, nil
	}
	table, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("[%s] must be a table", name)
	}
	return table, nil
}
