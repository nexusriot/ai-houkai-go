package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// output runs a command and returns what it printed.
func output(t *testing.T, store *memory.MemoryStore, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = io.Copy(&b, r)
		done <- b.String()
	}()
	runErr := runCmd(t, store, cmd, args...)
	os.Stdout = stdout
	w.Close()
	return <-done, runErr
}

// want runs a command that must succeed and print each of the parts.
func want(t *testing.T, store *memory.MemoryStore, cmd *cobra.Command, args []string, parts ...string) {
	t.Helper()
	out, err := output(t, store, cmd, args...)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Errorf("%v printed %q, want %q in it", args, out, p)
		}
	}
}

func writeFile(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIngestTracksAFile(t *testing.T) {
	store := newCmdTestStore(t)
	path := writeFile(t, "notes.md", "The first paragraph is long enough to keep.\n\nThe second paragraph is long enough too.\n")
	want(t, store, newIngestCmd(), []string{path, "--dry-run"}, "2 chunk(s) from 1 input(s)", "nothing written")
	if n, _ := store.Count(context.Background()); n != 0 {
		t.Fatalf("a dry run stored %d", n)
	}
	want(t, store, newIngestCmd(), []string{path, "-y"}, "Stored 2 memories.")
	want(t, store, newIngestCmd(), []string{path, "-y"}, "unchanged", "Stored 0 memories.")
	if err := os.WriteFile(path, []byte("The first paragraph is long enough to keep.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want(t, store, newIngestCmd(), []string{path, "-y"}, "1 removed")
	want(t, store, newSourcesCmd(), []string{"list"}, "file:", "complete")
}

func TestIngestAdoptsLegacyRows(t *testing.T) {
	store := newCmdTestStore(t)
	path := writeFile(t, "notes.md", "A paragraph that is long enough to keep.\n")
	want(t, store, newIngestCmd(), []string{path, "-y", "--source", "ingest:notes.md"}, "Stored 1 memories.")
	want(t, store, newIngestCmd(), []string{path, "-y", "--adopt-legacy", "ingest:notes.md"}, "Trashed 1 untracked")
	if n, _ := store.Count(context.Background()); n != 1 {
		t.Errorf("%d memories left, want only the tracked one", n)
	}
}

func TestIngestRefusesBadFlags(t *testing.T) {
	path := writeFile(t, "notes.md", "A paragraph that is long enough to keep.\n")
	for _, args := range [][]string{
		{path, "-y", "--source", "x", "--classify"},
		{path, "-y", "--format", "pdf"},
		{path, "-y", "--cards", "maybe"},
		{path, "-y", "--max-chunks", "0"},
		{path, "-y", "--on-stale", "burn"},
		{path, "-y", "-i", "2"},
	} {
		if _, err := output(t, newCmdTestStore(t), newIngestCmd(), args...); err == nil {
			t.Errorf("%v was accepted", args[2:])
		}
	}
}

func TestExpandInputs(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b.md", "a.txt", "c.png", ".hidden.md", ".git/d.md", "sub/e.RST"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := expandInputs([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		rel, _ := filepath.Rel(dir, f)
		got = append(got, rel)
	}
	if s := strings.Join(got, " "); s != "a.txt b.md sub/e.RST" {
		t.Errorf("files = %s", s)
	}
}

func TestSourcesForgetIsADryRunByDefault(t *testing.T) {
	store := newCmdTestStore(t)
	want(t, store, newSourcesCmd(), []string{"list"}, "No tracked sources.")
	o := memory.IngestOpts{Source: "text:a"}
	if _, err := store.Ingest(context.Background(), "A paragraph that is long enough to keep.", o); err != nil {
		t.Fatal(err)
	}
	want(t, store, newSourcesCmd(), []string{"forget", "text:a"}, "Would remove 1")
	want(t, store, newSourcesCmd(), []string{"forget", "text:a", "--apply", "-y"}, "Trashed 1")
}

func TestFactCommands(t *testing.T) {
	store := newCmdTestStore(t)
	want(t, store, newFactCmd(), []string{"assert", "api", "status", "green"}, "created: api status green")
	want(t, store, newFactCmd(), []string{"assert", "api", "status", "red"}, "superseded", "Ended 1")
	want(t, store, newFactCmd(), []string{"query", "api", "--history"}, "Holds:", "Ended:")
	want(t, store, newFactCmd(), []string{"timeline", "api"}, "green", "red")
	want(t, store, newFactCmd(), []string{"retract", "api", "status"}, "Ended 1 fact(s).")
	want(t, store, newFactCmd(), []string{"query", "api"}, "No facts.")
	if _, err := output(t, store, newFactCmd(), "assert", "a", "b", "c", "--single", "--many"); err == nil {
		t.Error("--single with --many was accepted")
	}
}

func TestDiaryAndWakeupCommands(t *testing.T) {
	store := newCmdTestStore(t)
	want(t, store, newWakeupCmd(), nil, "Nothing to show yet.")
	want(t, store, newDiaryCmd(), []string{"read"}, "No entries.")
	want(t, store, newDiaryCmd(), []string{"write", "claude-code", "ported the CLI"}, "to diary:claude-code")
	want(t, store, newDiaryCmd(), []string{"read"}, "ported the CLI")
	want(t, store, newWakeupCmd(), nil, "ported the CLI")
}

func TestTopicsAndLinksPlans(t *testing.T) {
	store := newCmdTestStore(t)
	for _, text := range []string{"redis holds the sessions", "Paris!"} {
		if _, _, _, err := store.Remember(context.Background(), text, memory.RememberOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	mine := writeFile(t, "mine.json", `[{"name":"infra","description":"redis holds the sessions"}]`)
	plan := filepath.Join(t.TempDir(), "topics.json")
	want(t, store, newTopicsCmd(), []string{"propose", "--from-file", mine, "--out", plan},
		"infra", "Wrote "+plan)
	want(t, store, newTopicsCmd(), []string{"apply", plan}, "Tagged 2 memories.")
	want(t, store, newLinksCmd(), []string{"suggest"}, "Nothing to suggest.")
	if _, err := output(t, store, newLinksCmd(), "apply", plan); err == nil {
		t.Error("a topics plan was accepted as a links plan")
	}
}

func TestEntitiesCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AI_HOUKAI_CONFIG", writeFile(t, "c.toml", "store_path = \""+filepath.Join(dir, "s")+"\"\n"))
	// These commands take the store path from the config runCmd injects.
	t.Setenv("HOME", dir)
	want(t, nil, newEntitiesCmd(), []string{"add", "Billing"}, `Added "Billing"`)
	want(t, nil, newEntitiesCmd(), []string{"alias", "k8s", "Kubernetes"}, `"k8s" now means "Kubernetes".`)
	want(t, nil, newEntitiesCmd(), []string{"block", "Monday"}, "Blocked")
	want(t, nil, newEntitiesCmd(), []string{"show"}, "Billing", "Kubernetes", "Monday")
	if _, err := output(t, nil, newEntitiesCmd(), "alias", "x", "x"); err == nil {
		t.Error("a name was accepted as its own alias")
	}
}

func TestSpoolCommandsNeedNoStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	want(t, nil, newSpoolCmd(), []string{"status"}, "Pending:    0", "Server:     none")
	want(t, nil, newSpoolCmd(), []string{"drain"}, "Nothing to drain.")
	want(t, nil, newSpoolCmd(), []string{"retry-failed"}, "Requeued 0 job(s).")
}

func TestSpoolDrainLeavesWorkToAServer(t *testing.T) {
	if !spool.AutoDrain {
		t.Skip("servers do not drain here")
	}
	t.Setenv("HOME", t.TempDir())
	cfg := defaultConfig()
	job := spool.CheckpointPayload{Agent: "x", Entry: "e", IdempotencyKey: "k"}
	if _, err := spool.Enqueue(cfg.StorePath, cfg.Collection, spool.KindCheckpoint, job, ""); err != nil {
		t.Fatal(err)
	}
	server, err := spool.HoldPresence(cfg.StorePath, cfg.Collection)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	want(t, nil, newSpoolCmd(), []string{"drain"}, "drained by a running server")
}

func TestDoctorAudit(t *testing.T) {
	store := newCmdTestStore(t)
	want(t, store, newDoctorCmd(), []string{"--audit", "--strict"}, "tag_collapse")
	for _, tag := range []string{"deploy", "deploys"} {
		if _, _, _, err := store.Remember(context.Background(), "about "+tag, memory.RememberOpts{Tags: []string{tag}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := output(t, store, newDoctorCmd(), "--audit", "--strict"); err == nil {
		t.Error("--strict passed although tags are used once")
	}
	// The probe fails here: the injected config expects another dimension.
	out, _ := output(t, store, newDoctorCmd())
	if !strings.Contains(out, "embedder_identity") || !strings.Contains(out, "last_exit") {
		t.Errorf("doctor printed %q", out)
	}
}

func TestRebuildVectorsCommand(t *testing.T) {
	store := newCmdTestStore(t)
	if _, _, _, err := store.Remember(context.Background(), "keep me", memory.RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	want(t, store, newRebuildVectorsCmd(), []string{"-y"}, "1 memories re-embedded")
}

func TestCollectionsCopyCarriesTheSidecars(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s")
	backend, err := vector.NewChromem(path, "src", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	storeCfg := memory.DefaultStoreConfig(path, "src")
	storeCfg.EmbeddingModel = "stub:a"
	store := memory.NewMemoryStore(backend, &cliTestEmbedder{dim: 16}, storeCfg)
	ctx := context.Background()
	if _, err := store.Ingest(ctx, "A paragraph that is long enough to keep.", memory.IngestOpts{Source: "text:a"}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.StorePath, cfg.Collection = path, "src"
	run := func(args ...string) error {
		cmd := newCollectionsCmd()
		c := context.WithValue(context.WithValue(ctx, storeKey, store), cfgKey, cfg)
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		return cmd.ExecuteContext(context.WithValue(c, backendKey, backend))
	}
	if err := run("copy", "src", "dst", "-y"); err != nil {
		t.Fatal(err)
	}
	ledgers, _ := filepath.Glob(filepath.Join(dir, "sources.*"))
	records, _ := filepath.Glob(filepath.Join(dir, "embedder.*.json"))
	if len(ledgers) != 2 || len(records) != 2 {
		t.Errorf("ledgers %v, embedder records %v; want both collections", ledgers, records)
	}
	// What only the registry of sidecars knows about: the entity registry,
	// the wake-up snapshot, the run history.
	key, shared := sidecar.StoreKey(path, "dst"), sidecar.SharedKey(path, "dst")
	extra := []string{"entities." + key + ".json", "wakeup." + key + ".md", "maintenance_state." + shared + ".json"}
	for _, name := range extra {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := run("delete", "dst", "-y"); err != nil {
		t.Fatal(err)
	}
	if records, _ = filepath.Glob(filepath.Join(dir, "embedder.*.json")); len(records) != 1 {
		t.Errorf("records after delete = %v", records)
	}
	for _, name := range extra {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s of the deleted collection is still there", name)
		}
	}
	if left := sidecar.Inventory(path, []string{"dst"}); len(left) != 0 {
		for _, f := range left {
			if f.Collection != "" {
				t.Errorf("%s was left beside the store", f.Name)
			}
		}
	}
	if ledgers, _ = filepath.Glob(filepath.Join(dir, "sources.*")); len(ledgers) != 1 {
		t.Errorf("ledgers after delete = %v, want the source collection's only", ledgers)
	}
}

// Port of upstream test_cli_import_names_a_missing_file_before_asking. The
// command is run without -y and without a store: it must fail on the path
// before it asks anything or opens anything.
func TestImportNamesAMissingFileBeforeAsking(t *testing.T) {
	cmd := newImportCmd()
	cmd.SetArgs([]string{filepath.Join(t.TempDir(), "absent.ahkai")})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("err = %v, want one naming the missing file", err)
	}
}
