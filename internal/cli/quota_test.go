package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/spf13/cobra"
)

// quotaRun runs a command against store and returns what it printed, to its
// own output or to the process's.
func quotaRun(t *testing.T, store *memory.MemoryStore, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var own bytes.Buffer
	cmd.SetOut(&own)
	cmd.SetErr(&own)
	var err error
	printed := captureStdout(t, func() { err = runCmd(t, store, cmd, args...) })
	return own.String() + printed, err
}

func quotaFill(t *testing.T, store *memory.MemoryStore, n int) {
	t.Helper()
	for i := range n {
		if _, _, _, err := store.Remember(context.Background(), fmt.Sprintf("memory %d", i), memory.RememberOpts{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQuotaCommandsWithoutACap(t *testing.T) {
	store := newCmdTestStoreWith(t, func(*memory.StoreConfig) {})
	quotaFill(t, store, 5)
	if out, err := quotaRun(t, store, newQuotaCmd(), "status"); err != nil || !strings.Contains(out, "No quota is set (AI_HOUKAI_MAX_MEMORIES") {
		t.Errorf("status: %q %v", out, err)
	}
	if out, err := quotaRun(t, store, newQuotaCmd(), "status", "--format", "json"); err != nil || strings.TrimSpace(out) != "null" {
		t.Errorf("status as JSON: %q %v", out, err)
	}
	for _, sub := range []string{"plan", "evict"} {
		out, err := quotaRun(t, store, newQuotaCmd(), sub)
		if err == nil || ExitCode(err) != 1 || !strings.Contains(out, "No quota is set") {
			t.Errorf("%s without a cap or a target: %q %v", sub, out, err)
		}
	}
	out, err := quotaRun(t, store, newQuotaCmd(), "plan", "--to", "3")
	if err != nil || !strings.Contains(out, "2 memories would go:") || strings.Count(out, "decay") != 2 {
		t.Errorf("plan --to 3: %q %v", out, err)
	}
	if n, _ := store.Count(context.Background()); n != 5 {
		t.Errorf("a plan removed something: %d left", n)
	}
	if out, err := quotaRun(t, store, newQuotaCmd(), "plan", "--to", "50"); err != nil || !strings.Contains(out, "Nothing would go.") {
		t.Errorf("plan --to 50: %q %v", out, err)
	}
	if out, err := quotaRun(t, store, newQuotaCmd(), "evict", "--to", "3", "--yes"); err != nil || !strings.Contains(out, "Evicted 2 memories.") {
		t.Errorf("evict --to 3: %q %v", out, err)
	}
	if out, err := quotaRun(t, store, newQuotaCmd(), "evict", "--to", "50"); err != nil || !strings.Contains(out, "Nothing to evict.") {
		t.Errorf("evict --to 50: %q %v", out, err)
	}
	if _, err := quotaRun(t, store, newQuotaCmd(), "plan", "--to", "-1"); err == nil {
		t.Error("a negative target was taken")
	}
}

func TestAFullStoreOnTheCommandLine(t *testing.T) {
	store := newCmdTestStoreWith(t, func(c *memory.StoreConfig) { c.MaxMemories = 5 })
	quotaFill(t, store, 5)
	ctx := context.Background()

	out, err := quotaRun(t, store, newRememberCmd(), "one more")
	if err == nil || ExitCode(err) != 3 || !strings.Contains(err.Error(), "no room") {
		t.Errorf("remember on a full store: %q, %v, exit %d", out, err, ExitCode(err))
	}
	if ExitCode(fmt.Errorf("anything else")) != 1 {
		t.Error("another failure does not exit with 1")
	}
	if out, err := quotaRun(t, store, newQuotaCmd(), "status"); err != nil || !strings.Contains(out, "5 of 5 memories (100%), policy: reject") {
		t.Errorf("status: %q %v", out, err)
	}
	out, err = quotaRun(t, store, newQuotaCmd(), "status", "-f", "json")
	var status map[string]any
	if err != nil || json.Unmarshal([]byte(out), &status) != nil || status["pct"] != 100.0 || status["rejected_total"] != 1.0 {
		t.Errorf("status as JSON: %q %v", out, err)
	}

	stats, err := store.Stats(ctx)
	if quota, _ := stats["quota"].(map[string]any); err != nil || quota["pct"] != 100.0 {
		t.Errorf("stats.quota = %v, %v", stats["quota"], err)
	}
	// (The check of the embedder's width fails under the test's embedder.)
	if out, _ := quotaRun(t, store, newDoctorCmd()); !strings.Contains(out, "houkai quota plan") ||
		!strings.Contains(out, "[ok] link_index") || !strings.Contains(out, "[ok] quota") {
		t.Errorf("doctor: %q", out)
	}

	archive := filepath.Join(t.TempDir(), "a.ahkai")
	if _, err := store.Export(ctx, archive, memory.ExportOpts{IncludeVectors: true}); err != nil {
		t.Fatal(err)
	}
	if out, err := quotaRun(t, store, newQuotaCmd(), "evict", "--to", "3", "--yes"); err != nil || !strings.Contains(out, "Evicted 2") {
		t.Fatalf("evict: %q %v", out, err)
	}
	for _, text := range []string{"another", "and another"} {
		if _, err := quotaRun(t, store, newRememberCmd(), text); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := quotaRun(t, store, newImportCmd(), archive, "--yes"); err == nil || ExitCode(err) != 3 || !strings.Contains(err.Error(), "no room") {
		t.Errorf("an import that does not fit: %v", err)
	}
	if _, err := quotaRun(t, store, newImportCmd(), archive, "--yes", "--evict"); err != nil {
		t.Errorf("import --evict: %v", err)
	}
	if n, _ := store.Count(ctx); n > 5 {
		t.Errorf("%d memories under a cap of 5", n)
	}
}

func TestLinksReindexCommand(t *testing.T) {
	store := newCmdTestStoreWith(t, func(*memory.StoreConfig) {})
	ctx := context.Background()
	var ids []string
	for i := range 3 {
		m, _, _, err := store.Remember(ctx, fmt.Sprintf("memory %d", i), memory.RememberOpts{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	// As a version without the index left it.
	if err := os.Remove(memory.LinkIndexPath(store.Config().Path, "test")); err != nil {
		t.Fatal(err)
	}
	for _, dst := range ids[1:] {
		if err := store.Link(ctx, ids[0], dst, ""); err != nil {
			t.Fatal(err)
		}
	}
	out, err := quotaRun(t, store, newLinksReindexCmd(), "--check")
	if err == nil || ExitCode(err) != 1 || !strings.Contains(out, "Not indexed yet: run `houkai links reindex`.") {
		t.Errorf("check of an unindexed store: %q %v", out, err)
	}
	if out, err := quotaRun(t, store, newLinksReindexCmd()); err != nil || !strings.Contains(out, "Indexed 2 link(s); 2 memories updated.") {
		t.Errorf("reindex: %q %v", out, err)
	}
	if out, err := quotaRun(t, store, newLinksReindexCmd(), "--check"); err != nil || !strings.Contains(out, "2 link(s), index is right.") {
		t.Errorf("check: %q %v", out, err)
	}
	found := false
	for _, c := range NewRootCmd().Commands() {
		if c.Name() == "links" {
			for _, sub := range c.Commands() {
				found = found || sub.Name() == "reindex"
			}
		}
	}
	if !found {
		t.Error("`houkai links reindex` is not registered")
	}
}
