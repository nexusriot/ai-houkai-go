package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const encSecret = "ZEBRAQUARTZ lives behind the sealed door"

var encKey = encrypt.GenerateKey()

// encStore opens the store under root/db with key ("" for none).
func encStore(t *testing.T, root, key string) *memory.MemoryStore {
	t.Helper()
	path := filepath.Join(root, "db", "chroma")
	backend, err := vector.NewChromem(path, "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(path, "test")
	cfg.EncryptionKey = key
	store, err := memory.OpenMemoryStore(backend, &cliTestEmbedder{dim: 16}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func encJournal(t *testing.T, root string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "db", "journal.log"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// encRun runs one command against store and returns what it printed.
func encRun(t *testing.T, store *memory.MemoryStore, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	var err error
	printed := captureStdout(t, func() { err = runCmd(t, store, cmd, args...) })
	return out.String() + printed, err
}

func encJournalCmd() *cobra.Command {
	cmd := newJournalCmd()
	cmd.AddCommand(newJournalEncryptCmd(), newJournalDecryptCmd(), newJournalVerifyCmd())
	return cmd
}

func TestTheKeyFromTheEnvironmentAndFromAFile(t *testing.T) {
	path := pvConfig(t)
	t.Setenv(encrypt.KeyEnv, "")
	t.Setenv(encrypt.KeyFileEnv, "")
	if cfg := ResolveConfig("", ""); cfg.EncryptionKey != "" || cfg.KeyError != "" || CheckPrivacy(cfg) != nil {
		t.Fatalf("no key: %q %q", cfg.EncryptionKey, cfg.KeyError)
	}

	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte(encKey+"\nnot the key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("key_file = \""+keyFile+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := ResolveConfig("", "")
	if cfg.EncryptionKey != encKey || StoreConfig(cfg, "cli", false).EncryptionKey != encKey {
		t.Fatalf("from the file named in the config: %q %q", cfg.EncryptionKey, cfg.KeyError)
	}

	t.Setenv(encrypt.KeyEnv, "from the environment")
	if cfg := ResolveConfig("", ""); cfg.EncryptionKey != "from the environment" {
		t.Fatalf("from the environment: %q", cfg.EncryptionKey)
	}

	// A key that cannot be read stops the binary; it does not run without one.
	t.Setenv(encrypt.KeyEnv, "")
	t.Setenv(encrypt.KeyFileEnv, filepath.Join(t.TempDir(), "missing"))
	cfg = ResolveConfig("", "")
	if err := CheckPrivacy(cfg); cfg.EncryptionKey != "" || !errors.Is(err, encrypt.ErrKey) ||
		!strings.Contains(err.Error(), "the key file cannot be read") {
		t.Fatalf("a missing key file: %q %v", cfg.EncryptionKey, err)
	}
}

func TestCLIWritesASealedJournal(t *testing.T) {
	root := t.TempDir()
	store := encStore(t, root, encKey)
	if _, err := encRun(t, store, newRememberCmd(), encSecret); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encJournal(t, root), []byte("ZEBRAQUARTZ")) {
		t.Fatal("the journal is readable")
	}
	tail := newJournalCmd()
	if out, err := encRun(t, store, tail, "tail"); err != nil || !strings.Contains(out, "remember") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestCLIWithoutTheKeySaysWhyAndWritesNothing(t *testing.T) {
	pvConfig(t)
	root := t.TempDir()
	if _, err := encRun(t, encStore(t, root, encKey), newRememberCmd(), encSecret); err != nil {
		t.Fatal(err)
	}
	listing := func() map[string]string {
		files := map[string]string{}
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				data, _ := os.ReadFile(path)
				files[path] = string(data)
			}
			return nil
		})
		return files
	}
	before := listing()
	for key, says := range map[string]string{"": "encrypted and no key was given", "another key": "does not match"} {
		cfg := ResolveConfig(filepath.Join(root, "db", "chroma"), "test")
		cfg.EncryptionKey = key
		store, backend, err := openStore(cfg)
		if store != nil || backend != nil || !errors.Is(err, encrypt.ErrKey) || !strings.Contains(err.Error(), says) {
			t.Errorf("%q: %v", key, err)
		}
	}
	if after := listing(); !reflect.DeepEqual(after, before) {
		t.Error("something was written")
	}
}

func TestCLIEncryptAndDecrypt(t *testing.T) {
	root := t.TempDir()
	if _, err := encRun(t, encStore(t, root, ""), newRememberCmd(), encSecret); err != nil {
		t.Fatal(err)
	}
	keyed := encStore(t, root, encKey)
	if out, err := encRun(t, keyed, encJournalCmd(), "encrypt"); err != nil || !strings.Contains(out, "Sealed 1 line(s).") {
		t.Fatalf("%q %v", out, err)
	}
	if bytes.Contains(encJournal(t, root), []byte("ZEBRAQUARTZ")) {
		t.Fatal("the journal is readable")
	}
	out, err := encRun(t, keyed, encJournalCmd(), "decrypt")
	if err != nil || !strings.Contains(out, "Opened 1 line(s). The journal is no longer encrypted: unset AI_HOUKAI_KEY") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := encRun(t, encStore(t, root, ""), encJournalCmd(), "verify"); err != nil {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := encRun(t, encStore(t, root, ""), encJournalCmd(), "encrypt"); !errors.Is(err, encrypt.ErrKey) {
		t.Fatal(err)
	}
}

func TestCLIExportInfoImport(t *testing.T) {
	root := t.TempDir()
	store := encStore(t, root, encKey)
	if _, err := encRun(t, store, newRememberCmd(), encSecret); err != nil {
		t.Fatal(err)
	}
	sealed, plain := filepath.Join(root, "out.ahkai"), filepath.Join(root, "plain.ahkai")
	if out, err := encRun(t, store, newExportCmd(), sealed); err != nil || !strings.Contains(out, ", encrypted)") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := encRun(t, nil, newInfoCmd(), sealed); err != nil || !strings.Contains(out, "an encrypted ai-houkai archive (") ||
		!strings.Contains(out, "Its header is sealed") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := encRun(t, store, newExportCmd(), plain, "--plain"); err != nil || strings.Contains(out, "encrypted") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := encRun(t, nil, newInfoCmd(), plain); err != nil || !strings.Contains(out, "memories on disk: 1") {
		t.Fatalf("%q %v", out, err)
	}

	other := encStore(t, filepath.Join(root, "other"), "")
	if out, err := encRun(t, other, newImportCmd(), sealed, "--yes"); err == nil || !strings.Contains(err.Error(), "this archive is encrypted") {
		t.Fatalf("%q %v", out, err)
	}
	keyFile := filepath.Join(root, "key")
	if err := os.WriteFile(keyFile, []byte(encKey), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := encRun(t, other, newImportCmd(), sealed, "--yes", "--key-file", keyFile); err != nil || !strings.Contains(out, "imported=1") {
		t.Fatalf("%q %v", out, err)
	}
	mems, err := other.ListRecent(context.Background(), 5, false, false)
	if err != nil || len(mems) != 1 || mems[0].Text != encSecret {
		t.Fatalf("%+v %v", mems, err)
	}
	if _, err := encRun(t, other, newImportCmd(), sealed, "--yes", "--key-file", filepath.Join(root, "missing")); !errors.Is(err, encrypt.ErrKey) {
		t.Fatal(err)
	}
}

func TestPrivacyKeygen(t *testing.T) {
	root := NewRootCmd()
	keygen, _, err := root.Find([]string{"privacy", "keygen"})
	if err != nil || keygen.Name() != "keygen" || keygen.Annotations["store"] != "none" {
		t.Fatalf("%v %v", keygen, err)
	}
	for _, name := range []string{"encrypt", "decrypt", "compact"} {
		if cmd, _, err := root.Find([]string{"journal", name}); err != nil || cmd.Name() != name {
			t.Errorf("journal %s is not registered", name)
		}
	}
	first, err := encRun(t, nil, newPrivacyKeygenCmd())
	second, _ := encRun(t, nil, newPrivacyKeygenCmd())
	first, second = strings.TrimSpace(first), strings.TrimSpace(second)
	if err != nil || len(first) != 64 || first == second {
		t.Fatalf("%q %q %v", first, second, err)
	}
	if _, err := encrypt.NewCipher(first); err != nil {
		t.Fatal(err)
	}
}
