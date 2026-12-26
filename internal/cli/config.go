package cli

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/maintenance"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// ImportanceDefault is a default_importance config value: either a float or
// the literal string "auto", which enables the heuristic importance scorer.
type ImportanceDefault struct {
	Value float32
	Auto  bool
}

// UnmarshalTOML accepts `default_importance = 0.7` and
// `default_importance = "auto"`.
func (d *ImportanceDefault) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case string:
		if x == "auto" {
			d.Auto = true
			d.Value = 0.5
			return nil
		}
		return fmt.Errorf("default_importance must be a float or \"auto\", got %q", x)
	// A number in a later file overrides "auto" from an earlier one.
	case float64:
		*d = ImportanceDefault{Value: float32(x)}
	case int64:
		*d = ImportanceDefault{Value: float32(x)}
	default:
		return fmt.Errorf("default_importance must be a float or \"auto\", got %T", v)
	}
	return nil
}

// Config holds resolved CLI configuration.
type Config struct {
	StorePath         string            `toml:"store_path"`
	Collection        string            `toml:"collection"`
	DefaultType       string            `toml:"default_type"`
	DefaultImportance ImportanceDefault `toml:"default_importance"`
	Summarizer        string            `toml:"summarizer"` // reflection summarizer spec, e.g. "ollama:llama3.1"
	Editor            string            `toml:"editor"`
	EmbedProvider     string            `toml:"embed_provider"`
	OllamaURL         string            `toml:"ollama_url"`
	OllamaModel       string            `toml:"ollama_model"`
	OpenAIKey         string            `toml:"openai_api_key"`
	OpenAIModel       string            `toml:"openai_model"`
	DOKey             string            `toml:"do_api_key"`
	DOModel           string            `toml:"do_model"`
	EmbedDim          int               `toml:"embed_dim"`
	Maintenance       MaintenanceConfig `toml:"maintenance"`
	// AutoEntities records the names found in every stored text.
	AutoEntities bool `toml:"auto_entities"`

	// Quota caps a collection; see memory.StoreConfig.MaxMemories.
	Quota QuotaConfig `toml:"quota"`
	// Privacy is the privacy tier: off | tag | redact. PIIKinds narrows or
	// widens the kinds looked for. KeyFile names a file holding the key that
	// seals the journal and exports (the key itself is never in this file).
	Privacy  string   `toml:"privacy"`
	PIIKinds []string `toml:"pii_kinds"`
	KeyFile  string   `toml:"key_file"`
	// FeedbackLogQueries keeps the question feedback is about, in the journal.
	FeedbackLogQueries bool `toml:"feedback_log_queries"`
	// Corecall counts which memories are recalled together.
	Corecall bool `toml:"corecall"`
	// GapResolve / GapOnMiss are `true` (the default similarity) or the
	// similarity itself. ImplicitFeedback learns from what an agent does with
	// a result. All experimental and off by default.
	GapResolve       Similarity `toml:"gap_resolve"`
	GapOnMiss        Similarity `toml:"gap_on_miss"`
	ImplicitFeedback bool       `toml:"implicit_feedback"`

	// Scope is whose memories this process works with; from --owner/--agent/
	// --session or AI_HOUKAI_OWNER_ID / _AGENT_ID / _SESSION_ID, never from a
	// config file.
	Scope memory.Scope `toml:"-"`
	// EncryptionKey is the resolved key text (AI_HOUKAI_KEY, AI_HOUKAI_KEY_FILE
	// or key_file); KeyError says why it could not be read.
	EncryptionKey string `toml:"-"`
	KeyError      string `toml:"-"`
}

// Default similarities behind `gap_resolve = true` and `gap_on_miss = true`.
const (
	GapResolveDefault = 0.65
	GapMissDefault    = 0.3
)

// Similarity is a setting that is `true` (use the default), `false` (off) or
// the similarity itself, above 0 and at most 1.
type Similarity struct {
	On    bool
	Value float64 // 0 = the default for the setting
	Err   string  // why the value given cannot be used
}

// UnmarshalTOML accepts a bool or a number.
func (t *Similarity) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case bool:
		*t = Similarity{On: x}
	case float64:
		*t = similarityOf(x)
	case int64:
		*t = similarityOf(float64(x))
	default:
		return fmt.Errorf("must be true, false or a similarity above 0 and at most 1, got %T", v)
	}
	return nil
}

func similarityOf(x float64) Similarity {
	if x == 0 {
		return Similarity{}
	}
	if !(x > 0 && x <= 1) {
		return Similarity{Err: fmt.Sprintf("must be true, or a similarity above 0 and at most 1, got %v", x)}
	}
	return Similarity{On: true, Value: x}
}

// similarityFromEnv reads AI_HOUKAI_GAP_RESOLVE and the like: a truthy word,
// or the similarity. Anything else ("off", "no") is off.
func similarityFromEnv(v string) Similarity {
	if envTruthy(v) {
		return Similarity{On: true}
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
		return similarityOf(f)
	}
	return Similarity{}
}

// Resolve returns the similarity to use, 0 when the setting is off.
func (t Similarity) Resolve(def float64) float64 {
	if !t.On {
		return 0
	}
	if t.Value == 0 {
		return def
	}
	return t.Value
}

func envTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// QuotaConfig holds the [quota] block.
type QuotaConfig struct {
	MaxMemories  int      `toml:"max_memories"`
	Policy       string   `toml:"policy"`   // reject | decay | lru
	Headroom     float64  `toml:"headroom"` // default 0.9
	ProtectTypes []string `toml:"protect_types"`
}

// readKey resolves the encryption key: AI_HOUKAI_KEY, else the file named by
// AI_HOUKAI_KEY_FILE, else keyFile from the config. "" when none is set.
func readKey(keyFile string) (string, error) { return encrypt.ReadKey(keyFile) }

// MaintenanceConfig holds the [maintenance] config block.
type MaintenanceConfig struct {
	Decay    MaintenanceDecayConfig `toml:"decay"`
	Autolink struct {
		Apply bool `toml:"apply"`
	} `toml:"autolink"`
	IntervalSecs int    `toml:"interval_secs"` // tick cadence, default 3600
	Reflect      bool   `toml:"reflect"`       // run reflection each tick
	Consolidate  bool   `toml:"consolidate"`   // soft-consolidate on reflection
	StatePath    string `toml:"state_path"`    // default: <store-dir>/maintenance_state.json
	PidPath      string `toml:"pid_path"`      // default: <store-dir>/maintenance.pid
	LogPath      string `toml:"log_path"`      // default: <store-dir>/maintenance.log

	// Schedule gates, in seconds since the job's last recorded run (mirrors
	// Python's decay_every / reflect_every). A tick only runs a job when its
	// interval has elapsed — safe to call frequently. 0 = run on every tick;
	// < 0 = job disabled. Defaults: decay 24h, reflect 7d.
	DecayEverySecs   int `toml:"decay_every_secs"`
	ReflectEverySecs int `toml:"reflect_every_secs"`
	PurgeEverySecs   int `toml:"purge_every_secs"`

	// TrashTTLDays drops trashed memories deleted more than this many days ago,
	// on the same tick as the TTL purge (mirrors Python's trash_ttl_days).
	// 0 disables retention — the trash then keeps everything forever.
	TrashTTLDays float64 `toml:"trash_ttl_days"`

	// LinksReindex indexes incoming links once, on the first tick that finds
	// them unindexed.
	LinksReindex bool `toml:"links_reindex"`
	// BackupEverySecs backs up the whole store on a schedule; < 0 (default) =
	// off. BackupKeep is how many backups stay; BackupDir where they go.
	BackupEverySecs int    `toml:"backup_every_secs"`
	BackupKeep      int    `toml:"backup_keep"`
	BackupDir       string `toml:"backup_dir"`
}

// MaintPaths returns the resolved (per-store) state, pid and log paths, defaulting to files
// alongside the store directory.
func (c Config) MaintPaths() (statePath, pidPath, logPath string) {
	dir := filepath.Dir(c.StorePath)
	statePath = c.Maintenance.StatePath
	if statePath == "" {
		statePath = filepath.Join(dir, "maintenance_state.json")
	}
	// Run history is per store + collection (same derivation as Python's
	// state_path_for), so tickers of different collections never suppress
	// each other and Python/Go tickers of one store share a file.
	statePath = maintenance.StatePathFor(statePath, c.StorePath, c.Collection)
	pidPath = c.Maintenance.PidPath
	if pidPath == "" {
		pidPath = filepath.Join(dir, "maintenance.pid")
	}
	// One daemon per store and collection, as with the state.
	pidPath = maintenance.StatePathFor(pidPath, c.StorePath, c.Collection)
	logPath = c.Maintenance.LogPath
	if logPath == "" {
		logPath = filepath.Join(dir, "maintenance.log")
	}
	return statePath, pidPath, logPath
}

// MaintenanceDecayConfig holds [maintenance.decay]: the effective decay/prune
// parameters used by `houkai prune`, the maintenance daemon, and the
// `stats --health` report so all three agree on what would be pruned.
type MaintenanceDecayConfig struct {
	DecayRate       float32  `toml:"decay_rate"`
	MinScore        float32  `toml:"min_score"`
	ProtectTypes    []string `toml:"protect_types"`
	FrequencyWeight float32  `toml:"frequency_weight"`
	// UtilityWeight is how much feedback counts in decay (0 = off).
	UtilityWeight float32 `toml:"utility_weight"`
}

func defaultConfig() Config {
	home, _ := os.UserHomeDir()
	return Config{
		StorePath:         filepath.Join(home, ".ai_houkai", ".chroma"),
		Collection:        "ai_houkai",
		DefaultType:       "semantic",
		DefaultImportance: ImportanceDefault{Value: 0.5},
		Editor:            "",
		EmbedProvider:     "ollama",
		OllamaURL:         "http://localhost:11434",
		OllamaModel:       "all-minilm",
		OpenAIModel:       "text-embedding-3-small",
		DOModel:           "qwen3-embedding-0.6b",
		EmbedDim:          384,
		Maintenance: MaintenanceConfig{
			Decay: MaintenanceDecayConfig{
				DecayRate:       0.1,
				MinScore:        0.05,
				ProtectTypes:    []string{"procedural"},
				FrequencyWeight: 0.0,
			},
			IntervalSecs: 3600,
			// Without it every scheduled reflection summarises the same clusters
			// again, paying the model each time.
			Consolidate:      true,
			DecayEverySecs:   86_400,  // 24h, matching Python's decay_every
			ReflectEverySecs: 604_800, // 7d, matching Python's reflect_every
			PurgeEverySecs:   86_400,  // 24h, matching Python's purge_every
			TrashTTLDays:     30,      // matching Python's trash_ttl_days
			LinksReindex:     true,
			BackupEverySecs:  -1,
			BackupKeep:       7,
			BackupDir:        filepath.Join(home, ".ai_houkai", "backups"),
		},
		Quota:   QuotaConfig{Policy: "reject", Headroom: 0.9, ProtectTypes: []string{"procedural"}},
		Privacy: "off",
	}
}

// configSearchPaths returns the config file locations in resolution order
// (lowest → highest priority). Later files override earlier ones.
func configSearchPaths() []string {
	var paths []string

	// 1. System-wide config (lowest priority).
	paths = append(paths, "/etc/ai-houkai/config.toml")

	// 2. User config (higher priority).
	home, _ := os.UserHomeDir()
	if home != "" {
		paths = append(paths, filepath.Join(home, ".config", "ai_houkai", "config.toml"))
	}

	// 3. Explicit override via env var (highest priority among files).
	if v := os.Getenv("AI_HOUKAI_CONFIG"); v != "" {
		paths = append(paths, v)
	}

	return paths
}

// ResolveConfig merges: built-in defaults → /etc config → user config →
// $AI_HOUKAI_CONFIG → env vars → CLI flags.
func ResolveConfig(storePath, collection string) Config {
	cfg := defaultConfig()

	for _, p := range configSearchPaths() {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if err := toml.Unmarshal(data, &cfg); err != nil {
			// Not fatal, but unsaid it would quietly mean another store.
			log.Printf("ai-houkai: %s is not read in full: %v", p, err)
		}
	}

	// TOML cannot tell "absent" from "0", so an explicit `embed_dim = 0` lands
	// here as a real value. It is never valid — every vector would be
	// zero-length — so treat it as unset rather than carrying it into the
	// backend, which builds a probe vector from it.
	if cfg.EmbedDim <= 0 {
		cfg.EmbedDim = defaultConfig().EmbedDim
	}

	// Env vars.
	if v := os.Getenv("AI_HOUKAI_PATH"); v != "" {
		cfg.StorePath = v
	}
	if v := os.Getenv("AI_HOUKAI_COLLECTION"); v != "" {
		cfg.Collection = v
	}
	if v := os.Getenv("AI_HOUKAI_EMBED_PROVIDER"); v != "" {
		cfg.EmbedProvider = v
	}
	if v := os.Getenv("AI_HOUKAI_OLLAMA_URL"); v != "" {
		cfg.OllamaURL = v
	}
	if v := os.Getenv("AI_HOUKAI_OLLAMA_MODEL"); v != "" {
		cfg.OllamaModel = v
	}
	if v := os.Getenv("OPENAI_API_KEY"); v != "" && cfg.OpenAIKey == "" {
		cfg.OpenAIKey = v
	}
	if v := os.Getenv("DIGITALOCEAN_TOKEN"); v != "" && cfg.DOKey == "" {
		cfg.DOKey = v
	}
	if v := os.Getenv("AI_HOUKAI_DO_MODEL"); v != "" {
		cfg.DOModel = v
	}
	if v := os.Getenv("AI_HOUKAI_SUMMARIZER"); v != "" {
		cfg.Summarizer = v
	}

	if v := os.Getenv("AI_HOUKAI_MAX_MEMORIES"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			cfg.Quota.MaxMemories = n
		} else {
			log.Printf("ai-houkai: AI_HOUKAI_MAX_MEMORIES=%q is not a number; ignored", v)
		}
	}
	if v := os.Getenv("AI_HOUKAI_QUOTA_POLICY"); v != "" {
		cfg.Quota.Policy = strings.ToLower(strings.TrimSpace(v))
	}
	if v := os.Getenv("AI_HOUKAI_PRIVACY"); v != "" {
		cfg.Privacy = v
	}
	cfg.Privacy = strings.ToLower(strings.TrimSpace(cfg.Privacy))
	if cfg.Privacy == "" {
		cfg.Privacy = "off"
	}
	if v := os.Getenv("AI_HOUKAI_PII_KINDS"); v != "" {
		cfg.PIIKinds = []string{} // not nil, which would mean the default kinds
		for _, k := range strings.Split(v, ",") {
			if k = strings.TrimSpace(k); k != "" {
				cfg.PIIKinds = append(cfg.PIIKinds, k)
			}
		}
	}
	if v := os.Getenv("AI_HOUKAI_FEEDBACK_LOG_QUERIES"); v != "" {
		cfg.FeedbackLogQueries = envTruthy(v)
	}
	if v := os.Getenv("AI_HOUKAI_CORECALL"); v != "" {
		cfg.Corecall = envTruthy(v)
	}
	if v := os.Getenv("AI_HOUKAI_GAP_RESOLVE"); v != "" {
		cfg.GapResolve = similarityFromEnv(v)
	}
	if v := os.Getenv("AI_HOUKAI_GAP_ON_MISS"); v != "" {
		cfg.GapOnMiss = similarityFromEnv(v)
	}
	if v := os.Getenv("AI_HOUKAI_IMPLICIT_FEEDBACK"); v != "" {
		cfg.ImplicitFeedback = envTruthy(v)
	}
	cfg.Scope = memory.Scope{
		OwnerID:   strings.TrimSpace(os.Getenv("AI_HOUKAI_OWNER_ID")),
		AgentID:   strings.TrimSpace(os.Getenv("AI_HOUKAI_AGENT_ID")),
		SessionID: strings.TrimSpace(os.Getenv("AI_HOUKAI_SESSION_ID")),
	}
	if key, err := readKey(cfg.KeyFile); err != nil {
		cfg.KeyError = err.Error()
	} else {
		cfg.EncryptionKey = key
	}
	cfg.Maintenance.BackupDir = expandHome(cfg.Maintenance.BackupDir)

	// CLI flag overrides (empty string = not set).
	if storePath != "" {
		cfg.StorePath = storePath
	}
	if collection != "" {
		cfg.Collection = collection
	}

	// A leading "~/" reaches here unexpanded from an env var set in a JSON
	// config or a systemd unit, and from the TOML file; no shell saw it. Left
	// alone it creates a directory literally named "~" under the cwd.
	cfg.StorePath = expandHome(cfg.StorePath)

	return cfg
}

// expandHome resolves a leading "~/" (or a bare "~") against the user's home
// directory, leaving the path unchanged when the home cannot be determined.
func expandHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~"))
}

// editorArgs splits an editor setting like "code --wait" into a command line; a
// setting that names a program as a whole may contain spaces.
func editorArgs(editor string) []string {
	if _, err := exec.LookPath(editor); err == nil {
		return []string{editor}
	}
	if words := strings.Fields(editor); len(words) > 0 {
		return words
	}
	return []string{editor}
}

func editorCmd(cfg Config) string {
	if cfg.Editor != "" {
		return cfg.Editor
	}
	if e := os.Getenv("EDITOR"); e != "" {
		return e
	}
	return "nano"
}
