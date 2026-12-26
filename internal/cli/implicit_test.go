package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/eval"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func quiet(cmd *cobra.Command) *cobra.Command {
	cmd.SetErr(io.Discard)
	return cmd
}

func signalsCmd() *cobra.Command {
	cmd := harvestCmd()
	cmd.AddCommand(newEvalSignalsCmd())
	return cmd
}

func viaOf(t *testing.T, store *memory.MemoryStore) []string {
	t.Helper()
	entries, err := store.Journal().Read(memory.ReadOpts{Op: "feedback"})
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range entries {
		via, _ := e.Meta["via"].(string)
		out = append(out, via)
	}
	return out
}

// Every command is a process of its own; here each is a run against a store
// that keeps what was shown in a file, as the CLI's does.
func TestACommandUsesWhatAnEarlierOneShowed(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	store := newCmdTestStoreWith(t, func(c *memory.StoreConfig) {
		c.ImplicitFeedback, c.KeepRecallsOnDisk, c.FeedbackLogQueries = true, true, true
	})
	mems := rememberAll(t, store, "the deploy runbook", "the rollback steps", "an old runbook", "a stale note")
	run := func(cmd *cobra.Command, args ...string) {
		t.Helper()
		if _, err := output(t, store, quiet(cmd), args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	run(newShowCmd(), mems[0].ID[:8])
	if got := viaOf(t, store); len(got) != 0 {
		t.Fatalf("a memory shown before any recall is credited: %v", got)
	}
	run(newRecallCmd(), "deploy runbook rollback steps", "-k", "4")
	if _, err := os.Stat(memory.RecallsPath(store.Config().Path, store.Config().Collection)); err != nil {
		t.Fatalf("no file of recalls: %v", err)
	}
	run(newShowCmd(), mems[0].ID[:8])
	run(newShowCmd(), mems[0].ID[:8])
	run(newLinkCmd(), mems[0].ID[:8], mems[1].ID[:8])
	run(newSupersedeCmd(), mems[2].ID[:8], mems[0].ID[:8])
	run(newForgetCmd(), "--yes", mems[3].ID[:8])
	drawn := "implicit:opened implicit:linked implicit:superseded implicit:forgotten"
	if got := viaOf(t, store); strings.Join(got, " ") != drawn {
		t.Fatalf("drawn = %v", got)
	}
	// What a file gave back has no question with it: the file never holds one.
	entries, _ := store.Journal().Read(memory.ReadOpts{Op: "feedback"})
	if entries[0].Meta["query"] != nil {
		t.Errorf("a question came back from the file: %v", entries[0].Meta)
	}

	// A pack shows more, and a task is one too.
	run(newPackCmd(), "deploy runbook rollback steps")
	run(newAutoContextCmd(), "roll back the deploy with the runbook")
	if n := store.ImplicitStatus().Recalls; n != 3 {
		t.Errorf("%d recall(s) known", n)
	}

	// Said outright, to hold the drawn ones against.
	if _, err := store.Feedback(ctx, []string{mems[0].ID}, memory.FeedbackHelpful, memory.FeedbackOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Feedback(ctx, []string{mems[2].ID}, memory.FeedbackHelpful, memory.FeedbackOpts{}); err != nil {
		t.Fatal(err)
	}
	out, err := output(t, store, signalsCmd(), "signals", "--json")
	var report eval.SignalReport
	if jerr := json.Unmarshal([]byte(out), &report); err != nil || jerr != nil || report.Explicit != 2 ||
		report.Implicit != 4 || report.Compared != 2 || report.Agree != 1 || report.By["superseded"].Agree != 0 {
		t.Fatalf("eval signals --json: %q, %v, %v", out, err, jerr)
	}
	lines := []string{"said outright: 2   drawn from use: 4", "  opened       1 signals,    1 comparable, agreement 1.00",
		"  linked       1 signals,    0 comparable, agreement -", "agreement 0.50 over 2"}
	want(t, store, signalsCmd(), []string{"signals"}, lines...)
	if err := runCmd(t, store, signalsCmd(), "signals", "--since", "whenever"); err == nil {
		t.Error("--since whenever is accepted")
	}

	// A gold set is not made of what it checks.
	if out, err := output(t, store, harvestCmd(), "harvest"); err != nil || out != "" {
		t.Errorf("harvest: %q, %v", out, err)
	}
}

func TestNothingIsDrawnUnlessConfigured(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := newCmdTestStoreWith(t, func(*memory.StoreConfig) {})
	mems := rememberAll(t, store, "the deploy runbook", "the rollback steps")
	for _, step := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{newRecallCmd(), []string{"where is the deploy runbook kept"}},
		{newShowCmd(), []string{mems[0].ID[:8]}},
		{newLinkCmd(), []string{mems[0].ID[:8], mems[1].ID[:8]}},
		{newRememberCmd(), []string{"the deploy runbook, once more"}},
		{newPackCmd(), []string{"who approves production database migrations"}},
	} {
		if _, err := output(t, store, quiet(step.cmd), step.args...); err != nil {
			t.Fatalf("%v: %v", step.args, err)
		}
	}
	if got := viaOf(t, store); len(got) != 0 {
		t.Errorf("drawn = %v", got)
	}
	if gaps, err := store.GapList(context.Background(), "all", 50); err != nil || len(gaps) != 0 {
		t.Errorf("gaps = %v, %v", gaps, err)
	}
	if _, err := os.Stat(memory.RecallsPath(store.Config().Path, store.Config().Collection)); !os.IsNotExist(err) {
		t.Errorf("a file of recalls: %v", err)
	}
	out, err := output(t, store, signalsCmd(), "signals")
	if err != nil || !strings.Contains(out, "said outright: 0   drawn from use: 0") {
		t.Errorf("eval signals: %q, %v", out, err)
	}
}

func TestTheCLIStoreKeepsRecallsOnDisk(t *testing.T) {
	cfg := defaultConfig()
	if sc := StoreConfig(cfg, "cli", false); sc.ImplicitFeedback || sc.KeepRecallsOnDisk || sc.GapOnMiss != 0 || sc.GapThreshold != 0 {
		t.Errorf("on by default: %+v", sc)
	}
	cfg.ImplicitFeedback = true
	if sc := StoreConfig(cfg, "cli", false); !sc.ImplicitFeedback || !sc.KeepRecallsOnDisk {
		t.Errorf("the CLI's store: %+v", sc)
	}
	if sc := StoreConfig(cfg, "mcp", false); !sc.ImplicitFeedback || sc.KeepRecallsOnDisk {
		t.Errorf("a server's store: %+v", sc)
	}
}
