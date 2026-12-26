package hooks

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/configfile"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// Config is the [hooks] table of config.toml over its defaults.
type Config struct {
	Enabled           bool
	SaveInterval      int // user messages between checkpoints
	Checkpoint        bool
	IngestTranscript  bool // stores conversation text, so opt-in
	Wakeup            bool
	WakeupTokenBudget int
	WakeupMaxAgeDays  float64
	Toast             bool
	Agent             string  // diary owner; "" means the harness name
	SpoolInterval     float64 // seconds between a server's drain passes
}

// DefaultConfig is what an absent [hooks] table means.
func DefaultConfig() Config {
	return Config{
		Enabled:           true,
		SaveInterval:      15,
		Checkpoint:        true,
		Wakeup:            true,
		WakeupTokenBudget: 400,
		WakeupMaxAgeDays:  7,
		SpoolInterval:     30,
	}
}

// fields maps each setting name to where its value goes.
func (c *Config) fields() map[string]any {
	return map[string]any{
		"enabled":             &c.Enabled,
		"save_interval":       &c.SaveInterval,
		"checkpoint":          &c.Checkpoint,
		"ingest_transcript":   &c.IngestTranscript,
		"wakeup":              &c.Wakeup,
		"wakeup_token_budget": &c.WakeupTokenBudget,
		"wakeup_max_age_days": &c.WakeupMaxAgeDays,
		"toast":               &c.Toast,
		"agent":               &c.Agent,
		"spool_interval":      &c.SpoolInterval,
	}
}

func (c Config) wakeupMaxAge() time.Duration {
	ns := c.WakeupMaxAgeDays * float64(24*time.Hour)
	if ns >= math.MaxInt64 {
		return math.MaxInt64
	}
	return time.Duration(ns)
}

// LoadConfig reads the [hooks] table of the config files; an unknown setting
// or a bad value is an error.
func LoadConfig() (Config, error) {
	files, err := configfile.Load()
	if err != nil {
		return Config{}, err
	}
	return ConfigFrom(files)
}

// ConfigFrom is LoadConfig for config files already read.
func ConfigFrom(files map[string]any) (Config, error) {
	table, err := configfile.Table(files, "hooks")
	if err != nil {
		return Config{}, err
	}
	cfg := DefaultConfig()
	fields := cfg.fields()
	names := make([]string, 0, len(table))
	var unknown []string
	for name := range table {
		names = append(names, name)
		if fields[name] == nil {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return Config{}, fmt.Errorf("unknown [hooks] setting(s): %s", strings.Join(unknown, ", "))
	}
	slices.Sort(names)
	for _, name := range names {
		if err := assign(name, fields[name], table[name]); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

func assign(name string, target, value any) error {
	kind, ok, positive := "", false, true
	switch target := target.(type) {
	case *bool:
		kind = "bool"
		*target, ok = value.(bool)
	case *string:
		kind = "str"
		*target, ok = value.(string)
	case *int:
		kind = "int"
		var n int64
		n, ok = value.(int64)
		*target, positive = int(n), n > 0
	case *float64:
		kind = "float"
		switch v := value.(type) {
		case int64:
			*target, ok = float64(v), true
		case float64:
			*target, ok = v, true
		}
		positive = !(*target <= 0)
	}
	if !ok {
		return fmt.Errorf("[hooks] %s must be a %s — got %s", name, kind, literal(value))
	}
	if !positive {
		return fmt.Errorf("[hooks] %s must be positive — got %s", name, literal(value))
	}
	return nil
}

// literal shows a config value so that "5" and 5 can be told apart.
func literal(v any) string {
	switch v := v.(type) {
	case string:
		return "'" + v + "'"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case float64:
		s := strconv.FormatFloat(v, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eIN") {
			s += ".0"
		}
		return s
	}
	return fmt.Sprint(v)
}

// homeDir is where the hook keeps its log and its cursors.
func homeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ai_houkai"), nil
}

// Target is the store path and collection the hook reports to. It has to come
// out as the command line's, or a queue is written that nothing drains.
func Target(files map[string]any) (storePath, collection string, err error) {
	home, err := homeDir()
	if err != nil {
		return "", "", err
	}
	for _, s := range []struct {
		into                *string
		env, name, fallback string
	}{
		{&storePath, "AI_HOUKAI_PATH", "store_path", filepath.Join(home, ".chroma")},
		{&collection, "AI_HOUKAI_COLLECTION", "collection", "ai_houkai"},
	} {
		if *s.into = os.Getenv(s.env); *s.into != "" {
			continue
		}
		value, isString := files[s.name].(string)
		if files[s.name] != nil && !isString {
			return "", "", fmt.Errorf("%s must be a string — got %s", s.name, literal(files[s.name]))
		}
		if *s.into = value; value == "" {
			*s.into = s.fallback
		}
	}
	return sidecar.ExpandUser(storePath), collection, nil
}

// PrivacyMode is the store's privacy tier (off, tag or redact) as far as a
// hook needs it: whether what it keeps is to be redacted first. An unusable
// value counts as "redact".
func PrivacyMode(files map[string]any) string {
	mode := os.Getenv("AI_HOUKAI_PRIVACY")
	if mode == "" {
		mode, _ = files["privacy"].(string)
		if mode == "" && files["privacy"] != nil {
			return "redact"
		}
	}
	switch mode = strings.ToLower(strings.TrimSpace(mode)); mode {
	case "":
		return "off"
	case "off", "tag", "redact":
		return mode
	}
	return "redact"
}
