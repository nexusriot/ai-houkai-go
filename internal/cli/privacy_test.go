package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/configfile"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const (
	pvEmail = "zq.canary+77@example.org"
	pvCard  = "4111 1111 1111 1111"
)

// pvRun runs `houkai privacy <args>` on store; out and errOut are what it
// printed.
func pvRun(t *testing.T, store *memory.MemoryStore, args ...string) (out, errOut string, err error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := newPrivacyCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SilenceErrors = true
	err = runCmd(t, store, cmd, args...)
	return stdout.String(), stderr.String(), err
}

// pvConfig points the config files at an empty home and clears the privacy
// environment; it returns the path of the user's config file.
func pvConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{"AI_HOUKAI_CONFIG", "AI_HOUKAI_PRIVACY", "AI_HOUKAI_PII_KINDS"} {
		t.Setenv(name, "")
	}
	old := configfile.SystemPath
	configfile.SystemPath = filepath.Join(home, "none.toml")
	t.Cleanup(func() { configfile.SystemPath = old })
	path := filepath.Join(home, ".config", "ai_houkai", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPrivacyCheckTouchesNoStore(t *testing.T) {
	out, errOut, err := pvRun(t, nil, "check", "mail "+pvEmail, "--format", "json")
	var got map[string]any
	if jerr := json.Unmarshal([]byte(out), &got); err != nil || jerr != nil ||
		!reflect.DeepEqual(got, map[string]any{"text": "mail [REDACTED:email]", "kinds": []any{"email"}}) || errOut != "" {
		t.Errorf("%q %q %v %v", out, errOut, err, jerr)
	}
	out, errOut, err = pvRun(t, nil, "check", "mail "+pvEmail+" card "+pvCard)
	if err != nil || out != "mail [REDACTED:email] card [REDACTED:card]\n" || errOut != "found: email, card\n" {
		t.Errorf("%q %q %v", out, errOut, err)
	}
	out, errOut, err = pvRun(t, nil, "check", "nothing personal")
	if err != nil || out != "nothing personal\n" || errOut != "found: nothing\n" {
		t.Errorf("%q %q %v", out, errOut, err)
	}
	out, _, err = pvRun(t, nil, "check", "mail "+pvEmail+" card "+pvCard+" at 10.0.0.5", "--kind", "card", "--kind", "ip")
	if err != nil || out != "mail "+pvEmail+" card [REDACTED:card] at [REDACTED:ip]\n" {
		t.Errorf("%q %v", out, err)
	}
	if out, _, err = pvRun(t, nil, "check", "{}", "-f", "json"); err != nil || out != "{\"kinds\":[],\"text\":\"{}\"}\n" {
		t.Errorf("%q %v", out, err)
	}
	if _, _, err = pvRun(t, nil, "check", "x", "--kind", "nope"); err == nil || !strings.Contains(err.Error(), "unknown PII kind(s): 'nope'") {
		t.Error(err)
	}
	// The command is marked as one that opens nothing.
	var check *cobra.Command
	for _, c := range newPrivacyCmd().Commands() {
		if c.Name() == "check" {
			check = c
		}
	}
	if check == nil || check.Annotations["store"] != "none" {
		t.Error("privacy check would open the store")
	}
}

func TestPrivacyCheckFromTheRootOpensNothing(t *testing.T) {
	path := pvConfig(t)
	// Settings no store would start with do not stop a command without one.
	if err := os.WriteFile(path, []byte("privacy = \"strict\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(t.TempDir(), "db", "s")
	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--store", store, "privacy", "check", "mail " + pvEmail})
	if err := root.Execute(); err != nil || out.String() != "mail [REDACTED:email]\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Error("the store was opened")
	}

	// A command that needs the store is refused before one is made.
	root = NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--store", store, "privacy", "scan"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "privacy must be one of: off, tag, redact — got 'strict'") {
		t.Fatal(err)
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Error("the store was made with settings it cannot use")
	}
}

func TestPrivacyScanCmd(t *testing.T) {
	ctx := context.Background()
	store := newCmdTestStore(t)
	a, _, _, err := store.Remember(ctx, "mail "+pvEmail, memory.RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.Remember(ctx, "nothing personal", memory.RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	out, _, err := pvRun(t, store, "scan", "--format", "json")
	var report memory.PIIReport
	if jerr := json.Unmarshal([]byte(out), &report); err != nil || jerr != nil || report.WithPII != 1 ||
		report.Scanned != 2 || !reflect.DeepEqual(report.ByKind, map[string]int{"email": 1}) {
		t.Fatalf("%q %v %v", out, err, jerr)
	}
	if !strings.Contains(out, "\n  \"mode\": \"off\"") {
		t.Errorf("not indented as the Python port prints it: %q", out)
	}
	out, _, err = pvRun(t, store, "scan")
	want := "1 of 2 memories hold personal data (privacy = off)\n  email: 1\n" + a.ID[:8] + "  email\n"
	if err != nil || out != want {
		t.Errorf("%q, want %q (%v)", out, want, err)
	}
	if _, _, _, err := store.Remember(ctx, "card "+pvCard, memory.RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	out, _, err = pvRun(t, store, "scan", "--limit", "1")
	if err != nil || !strings.HasPrefix(out, "2 of 3 memories") || !strings.HasSuffix(out, "… and more; raise --limit to list them\n") ||
		strings.Contains(out, pvEmail) || strings.Contains(out, pvCard) {
		t.Errorf("%q %v", out, err)
	}
	if out, _, err = pvRun(t, store, "scan", "--kind", "card"); err != nil || !strings.HasPrefix(out, "1 of 3 memories") {
		t.Errorf("%q %v", out, err)
	}
	if _, _, err = pvRun(t, store, "scan", "--kind", "nope"); err == nil {
		t.Error("an unknown kind is taken")
	}
	if _, _, err = pvRun(t, store, "scan", "--limit", "-1"); err == nil {
		t.Error("a limit below zero is taken")
	}
}

func TestAStoreOfTheCommandLineRedactsWhenConfigured(t *testing.T) {
	pvConfig(t)
	t.Setenv("AI_HOUKAI_PRIVACY", "redact")
	t.Setenv("AI_HOUKAI_PII_KINDS", "email")
	cfg := ResolveConfig("", "")
	store := newCmdTestStoreWith(t, func(c *memory.StoreConfig) {
		resolved := StoreConfig(cfg, "cli", false)
		c.Privacy, c.PIIKinds = resolved.Privacy, resolved.PIIKinds
	})
	if err := runCmd(t, store, newRememberCmd(), "mail "+pvEmail+" card "+pvCard); err != nil {
		t.Fatal(err)
	}
	mems, err := store.ListRecent(context.Background(), 5, false, false)
	if err != nil || len(mems) != 1 || mems[0].Text != "mail [REDACTED:email] card "+pvCard {
		t.Errorf("%+v %v", mems, err)
	}
}

func TestPrivacyConfig(t *testing.T) {
	path := pvConfig(t)
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resolve := func() (Config, error) {
		cfg := ResolveConfig("", "")
		return cfg, CheckPrivacy(cfg)
	}

	if cfg, err := resolve(); err != nil || cfg.Privacy != "off" || cfg.PIIKinds != nil {
		t.Errorf("defaults: %q %v %v", cfg.Privacy, cfg.PIIKinds, err)
	}
	write("privacy = \"redact\"\npii_kinds = [\"email\", \"ip\"]")
	if cfg, err := resolve(); err != nil || cfg.Privacy != "redact" || !reflect.DeepEqual(cfg.PIIKinds, []string{"email", "ip"}) {
		t.Errorf("from the file: %q %v %v", cfg.Privacy, cfg.PIIKinds, err)
	}
	if got := StoreConfig(ResolveConfig("", ""), "cli", false); got.Privacy != "redact" || !reflect.DeepEqual(got.PIIKinds, []string{"email", "ip"}) {
		t.Errorf("store config: %q %v", got.Privacy, got.PIIKinds)
	}
	write("privacy = \" Redact \"\npii_kinds = []")
	if cfg, err := resolve(); err != nil || cfg.Privacy != "redact" || cfg.PIIKinds == nil || len(cfg.PIIKinds) != 0 {
		t.Errorf("no kinds: %q %#v %v", cfg.Privacy, cfg.PIIKinds, err)
	}

	// The environment wins, a value of the file it replaces unread.
	for _, body := range []string{"privacy = \"redact\"", "privacy = true\npii_kinds = \"email\""} {
		write(body)
		t.Setenv("AI_HOUKAI_PRIVACY", "TAG")
		t.Setenv("AI_HOUKAI_PII_KINDS", "card, iban")
		if cfg, err := resolve(); err != nil || cfg.Privacy != "tag" || !reflect.DeepEqual(cfg.PIIKinds, []string{"card", "iban"}) {
			t.Errorf("%s: %q %v %v", body, cfg.Privacy, cfg.PIIKinds, err)
		}
		t.Setenv("AI_HOUKAI_PRIVACY", "")
		t.Setenv("AI_HOUKAI_PII_KINDS", "")
	}

	for body, want := range map[string]string{
		`privacy = "strict"`:   "privacy must be one of: off, tag, redact — got 'strict'",
		`privacy = true`:       "privacy must be one of: off, tag, redact — got true",
		`pii_kinds = "email"`:  "pii_kinds must be a list of kinds",
		`pii_kinds = [1]`:      "pii_kinds must be a list of kinds",
		`pii_kinds = ["name"]`: "unknown PII kind(s): 'name' (known: email, iban, card, ssn, phone, ip, secret)",
		// The tier is set, but the file cannot be decoded as far as it.
		"embed_dim = \"wide\"\nprivacy = \"redact\"": "is not in effect",
		"privacy = [": "the privacy tier cannot be told",
	} {
		write(body)
		if _, err := resolve(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}
	for env, want := range map[string]string{
		"AI_HOUKAI_PRIVACY":   "privacy must be one of: off, tag, redact — got 'strict'",
		"AI_HOUKAI_PII_KINDS": "unknown PII kind(s): 'strict'",
	} {
		write("")
		t.Setenv(env, "strict")
		if _, err := resolve(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", env, err)
		}
		t.Setenv(env, "")
	}
	// A file that cannot be read at all, with the tier named in the environment.
	write("privacy = [")
	t.Setenv("AI_HOUKAI_PRIVACY", "redact")
	if cfg, err := resolve(); err != nil || cfg.Privacy != "redact" {
		t.Errorf("%q %v", cfg.Privacy, err)
	}
}
