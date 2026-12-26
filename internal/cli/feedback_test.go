package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/eval"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func feedbackCmd() *cobra.Command {
	cmd := newFeedbackCmd()
	cmd.SetErr(io.Discard)
	return cmd
}

func harvestCmd() *cobra.Command {
	cmd := newEvalCmd()
	cmd.AddCommand(newEvalHarvestCmd())
	cmd.SetErr(io.Discard)
	return cmd
}

func rememberAll(t *testing.T, store *memory.MemoryStore, texts ...string) []memory.Memory {
	t.Helper()
	out := make([]memory.Memory, len(texts))
	for i, text := range texts {
		m, _, _, err := store.Remember(context.Background(), text, memory.RememberOpts{})
		if err != nil {
			t.Fatal(err)
		}
		out[i] = m
	}
	return out
}

func TestFeedbackCmdAndHarvest(t *testing.T) {
	ctx := context.Background()
	// A store that does not keep the questions has nothing to harvest.
	quiet := newCmdTestStore(t)
	kept := rememberAll(t, quiet, "the deploy runbook")[0]
	want(t, quiet, feedbackCmd(), []string{kept.ID[:8], "--helpful", "--query", "how to deploy"}, "utility 0.67")
	if out, err := output(t, quiet, harvestCmd(), "harvest", "--since", "1d"); err != nil || out != "" {
		t.Fatalf("harvest without questions: %q, %v", out, err)
	}

	store := newCmdTestStoreWith(t, func(c *memory.StoreConfig) { c.FeedbackLogQueries = true })
	mems := rememberAll(t, store, "the deploy runbook", "an old runbook", "a third")
	good, bad, gone := mems[0], mems[1], mems[2]
	out, err := output(t, store, feedbackCmd(), good.ID[:8], "--helpful", "--query", "how to deploy", "-f", "json")
	var report struct {
		Rated []struct {
			ID      string  `json:"id"`
			Utility float64 `json:"utility"`
		} `json:"rated"`
		Unknown []string `json:"unknown"`
	}
	if jerr := json.Unmarshal([]byte(out), &report); err != nil || jerr != nil || len(report.Rated) != 1 ||
		report.Rated[0].ID != good.ID || report.Rated[0].Utility != 0.6667 || report.Unknown == nil {
		t.Fatalf("feedback -f json: %q, %v, %v", out, err, jerr)
	}
	say := func(args ...string) {
		t.Helper()
		cmd := feedbackCmd()
		cmd.SetOut(io.Discard)
		if err := runCmd(t, store, cmd, args...); err != nil {
			t.Fatalf("feedback %v: %v", args, err)
		}
	}
	say(bad.ID, "--wrong", "--query", "how to deploy")
	say(gone.ID, "--helpful", "--query", "how to deploy")
	say(good.ID, "--helpful", "--query", "where is the runbook")
	say(bad.ID, "--helpful", "--query", "taken back")
	if ok, err := store.Undo(ctx, store.Journal().Tail(1, memory.ReadOpts{})[0]); !ok || err != nil {
		t.Fatalf("undo: %v, %v", ok, err)
	}
	say(bad.ID, "--wrong", "--query", "no answer known")
	if _, err := store.Forget(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}

	gold := filepath.Join(t.TempDir(), "gold.jsonl")
	if out, err := output(t, store, harvestCmd(), "harvest", "--since", "1d", "--out", gold); err != nil || out != "" {
		t.Fatalf("harvest --out: %q, %v", out, err)
	}
	raw, err := os.ReadFile(gold)
	if err != nil {
		t.Fatal(err)
	}
	var lines []eval.HarvestedCase
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var c eval.HarvestedCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		lines = append(lines, c)
	}
	if len(lines) != 2 || lines[0].Query != "how to deploy" || len(lines[0].Judgments) != 2 ||
		lines[0].Judgments[good.ID] != 1 || lines[0].Judgments[bad.ID] != 0 || lines[0].RelevantIDs != nil ||
		lines[1].Query != "where is the runbook" || len(lines[1].RelevantIDs) != 1 || lines[1].RelevantIDs[0] != good.ID {
		t.Fatalf("harvested %s", raw)
	}
	// To stdout without --out, and the same lines.
	if out, err := output(t, store, harvestCmd(), "harvest"); err != nil || out != string(raw) {
		t.Fatalf("harvest to stdout: %q, %v", out, err)
	}
	if err := runCmd(t, store, harvestCmd(), "harvest", "--since", "the other day"); err == nil ||
		!strings.Contains(err.Error(), "--since") {
		t.Fatalf("a bad --since: %v", err)
	}

	// The command that was there before still takes a file first, and the
	// set that was harvested.
	scored := evalJSON(t, store, gold, "--utility-weight", "0.05")
	config, _ := scored["config"].(map[string]any)
	if w, _ := config["utility_weight"].(float64); scored["n"] != 2.0 || w < 0.0499 || w > 0.0501 {
		t.Fatalf("eval --utility-weight: %v", scored)
	}
}

func TestFeedbackCmdWantsOneVerdictAndShowsIt(t *testing.T) {
	store := newCmdTestStore(t)
	m := rememberAll(t, store, "shown")[0]
	for _, args := range [][]string{
		{m.ID}, {m.ID, "--helpful", "--wrong"}, {m.ID, "--helpful", "--weight", "2"}, {"--helpful"},
		{"nobody-has-this-id", "--helpful"},
	} {
		if err := runCmd(t, store, feedbackCmd(), args...); err == nil {
			t.Errorf("feedback %v was accepted", args)
		}
	}
	if got, _ := store.GetByID(context.Background(), m.ID); got.FbAt != 0 {
		t.Fatalf("a refused call left feedback: %+v", got)
	}
	want(t, store, feedbackCmd(), []string{m.ID, "--unhelpful"}, m.ID[:8], "utility 0.33")
	want(t, store, newShowCmd(), []string{m.ID}, `"utility": 0.3333`)
	out, err := output(t, store, feedbackCmd(), m.ID, "--wrong", "-f", "json")
	if err != nil || !strings.Contains(out, "supersede") {
		t.Fatalf("wrong -f json: %q, %v", out, err)
	}

	stats, err := store.Stats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fb := stats["feedback"].(memory.FeedbackStatus); fb.Rated != 1 {
		t.Fatalf("stats feedback = %+v", fb)
	}
	// What `stats` prints of it.
	out, err = output(t, store, newStatsCmd())
	if err != nil || !strings.Contains(out, "1 rated, mean utility") {
		t.Errorf("stats: %q, %v", out, err)
	}
}

func TestPruneTakesTheUtilityWeight(t *testing.T) {
	if f := newPruneCmd().Flags().Lookup("utility-weight"); f == nil || f.DefValue != "0" {
		t.Fatalf("prune --utility-weight = %+v", f)
	}
	// What `stats --health` counts as at risk is what prune would remove.
	now := float64(time.Now().Unix())
	rated := []memory.Memory{{ID: "a", Importance: 0.2, LastAccessed: now, FbNeg: memory.FeedbackEvidenceCap, FbAt: now}}
	deaf := computeHealth(rated, 30, 0.1, 0.05, nil, 0, 0)
	listening := computeHealth(rated, 30, 0.1, 0.05, nil, 0, 1)
	if deaf["at_risk_count"] != 0 || listening["at_risk_count"] != 1 {
		t.Errorf("at risk: %v without the weight, %v with it", deaf["at_risk_count"], listening["at_risk_count"])
	}
}
