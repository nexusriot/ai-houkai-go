package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/maintenance"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
	"github.com/spf13/cobra"
)

// backupOpen opens the store the configuration names, as a command would.
func backupOpen(t *testing.T, cfg Config) *memory.MemoryStore {
	t.Helper()
	backend, err := vector.NewChromem(cfg.StorePath, cfg.Collection, cfg.EmbedDim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	store, err := memory.OpenMemoryStore(backend, &cliTestEmbedder{dim: cfg.EmbedDim}, StoreConfig(cfg, "cli", false))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestBackupCommands(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	real := embedderFor
	embedderFor = func(cfg Config) (embed.Embedder, error) { return &cliTestEmbedder{dim: cfg.EmbedDim}, nil }
	defer func() { embedderFor = real }()
	tmp := t.TempDir()
	cfg := defaultConfig()
	cfg.StorePath, cfg.Collection, cfg.EmbedDim = filepath.Join(tmp, "live", "chroma"), "main", 16
	var store *memory.MemoryStore

	// run executes one command line; each is a process of its own.
	run := func(build func() *cobra.Command, format OutputFormat, args ...string) (string, error) {
		t.Helper()
		c := context.WithValue(ctx, cfgKey, cfg)
		c = context.WithValue(c, fmtKey, format)
		if store != nil {
			c = context.WithValue(c, storeKey, store)
		}
		cmd := build()
		var own bytes.Buffer
		cmd.SetOut(&own)
		cmd.SetErr(&own)
		cmd.SetArgs(args)
		cmd.SilenceUsage = true
		var err error
		printed := captureStdout(t, func() { err = cmd.ExecuteContext(c) })
		return own.String() + printed, err
	}
	must := func(want string, args ...string) string {
		t.Helper()
		out, err := run(newBackupCmd, FormatAuto, args...)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("backup %v: want %q, got %q, %v", args, want, out, err)
		}
		return out
	}
	fails := func(code int, want string, build func() *cobra.Command, args ...string) {
		t.Helper()
		out, err := run(build, FormatAuto, args...)
		if err == nil || ExitCode(err) != code || !strings.Contains(out+err.Error(), want) {
			t.Fatalf("%v: want exit %d saying %q, got %q, %v", args, code, want, out, err)
		}
	}

	fails(1, "does not exist", newBackupCmd)
	if _, err := os.Stat(cfg.StorePath); err == nil {
		t.Fatal("a backup of nothing made a store")
	}
	store = backupOpen(t, cfg)
	if _, _, _, err := store.Remember(ctx, "the answer is 42", memory.RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	folder := filepath.Join(home, ".ai_houkai", "backups")
	must("1 collection(s), 1 memories")
	entries, _ := os.ReadDir(folder)
	if len(entries) != 1 {
		t.Fatalf("in the default directory: %v", entries)
	}
	made := filepath.Join(folder, entries[0].Name())
	if out, err := run(newBackupCmd, FormatJSON, "list"); err != nil || !strings.Contains(out, entries[0].Name()) ||
		!strings.Contains(out, `"state": "ok"`) {
		t.Fatalf("list as JSON: %q %v", out, err)
	}
	must("main", "list")
	must("is whole: 1 collection(s), 1 memories", "verify", made)
	for range 3 {
		must("Backup written to", folder, "--tar", "--keep", "3", "--label", "kept")
	}
	if entries, _ := os.ReadDir(folder); len(entries) != 3 {
		t.Fatalf("--keep 3 left %v", entries)
	}
	if _, err := os.Stat(made); err == nil {
		t.Fatal("the oldest backup was kept")
	}
	must("Backup written to", "create", filepath.Join(tmp, "named.ahkbak"), "--no-lock", "--timeout", "0")
	fails(1, "--keep", newBackupCmd, folder, "--keep", "0")
	newest := memory.ListBackups(folder)[0].Path
	if !strings.HasSuffix(newest, ".ahkbak.tar") {
		t.Fatal(newest)
	}

	if _, err := store.Nuke(ctx); err != nil {
		t.Fatal(err)
	}
	store = nil // restoring opens nothing of its own accord
	fails(1, "--force", newBackupCmd, "restore", newest)
	must("Would restore", "restore", newest, "--force", "--dry-run")
	out := must("previous store is in", "restore", newest, "--force")
	if !strings.Contains(out, "Restored "+cfg.StorePath) || !strings.Contains(out, "  main: 1 memories") {
		t.Fatalf("%q", out)
	}
	restored := backupOpen(t, cfg)
	hits, err := restored.Recall(ctx, "the answer is 42", 1, memory.RecallOpts{})
	if err != nil || len(hits) != 1 || hits[0].Memory.Text != "the answer is 42" {
		t.Fatalf("recall after the restore: %v %v", hits, err)
	}
	if status := restored.EmbedderStatus(ctx); status["state"] != "match" {
		t.Fatalf("embedder: %v", status)
	}
	// Elsewhere, and one collection of it.
	must("  main: 1 memories", "restore", newest, "--to", filepath.Join(tmp, "copy", "chroma"), "-c", "main")
	fails(1, "no collection nope", newBackupCmd, "restore", newest, "--to", filepath.Join(tmp, "x", "chroma"), "-c", "nope")

	// `houkai restore` is something else: it brings back one superseded memory.
	store = restored
	fails(2, "houkai backup restore", newRestoreCmd, newest)
	legacy := filepath.Join(folder, "20200101T000000")
	if err := os.CopyFS(legacy, os.DirFS(cfg.StorePath)); err != nil {
		t.Fatal(err)
	}
	must("legacy (unverified)", "list")
	fails(2, "cp -r", newBackupCmd, "restore", legacy)
	fails(1, "no backup", newBackupCmd, "verify", filepath.Join(tmp, "none"))
}

func TestTickSummaryOfABackup(t *testing.T) {
	if got := tickSummary(maintenance.TickResult{RanBackup: true, BackupPath: "/b/x.ahkbak"}); got != "backup written to /b/x.ahkbak" {
		t.Error(got)
	}
	failed := maintenance.TickResult{RanBackup: true, BackupErr: os.ErrPermission, SpoolProcessed: 1}
	if got := tickSummary(failed); got != "backup FAILED: permission denied | spool filed 1" {
		t.Error(got)
	}
	// Found done by another collection's schedule: nothing to say.
	if got := tickSummary(maintenance.TickResult{RanBackup: true}); got != "nothing to do (jobs not due yet)" {
		t.Error(got)
	}
	cfg := defaultConfig()
	cfg.Maintenance.BackupEverySecs, cfg.Maintenance.BackupKeep, cfg.Maintenance.BackupDir = 3600, 3, "/b"
	if mc := maintCfg(cfg); mc.BackupEvery != 3600 || mc.BackupKeep != 3 || mc.BackupDir != "/b" {
		t.Errorf("%+v", mc)
	}
	if mc := maintCfg(defaultConfig()); mc.BackupEvery > 0 || mc.BackupKeep != 7 {
		t.Errorf("scheduled backups are on by default: %+v", mc)
	}
	if got := fmtNextBackup(0, -1); got != "disabled" {
		t.Error(got)
	}
	if got := fmtNextBackup(0, 3600); got != "now (overdue)" {
		t.Error(got)
	}
}
