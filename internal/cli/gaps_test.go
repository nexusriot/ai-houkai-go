package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/eval"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const (
	gapQuestion = "where does the staging cluster run"
	gapAnswer   = "the staging cluster does run where Frankfurt is"
)

func gapCmd() *cobra.Command {
	cmd := newGapCmd()
	cmd.SetErr(io.Discard)
	return cmd
}

func evalGapsCmd() *cobra.Command {
	cmd := harvestCmd()
	cmd.AddCommand(newEvalGapsCmd())
	return cmd
}

func harvested(t *testing.T, path string) []eval.HarvestedCase {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []eval.HarvestedCase
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var c eval.HarvestedCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		lines = append(lines, c)
	}
	return lines
}

func TestGapCommands(t *testing.T) {
	ctx := context.Background()
	store := newCmdTestStore(t)
	out, err := output(t, store, gapCmd(), "open", gapQuestion, "-t", "infra", "-f", "json")
	var gap struct {
		ID   string   `json:"id"`
		New  bool     `json:"new"`
		Tags []string `json:"tags"`
	}
	if jerr := json.Unmarshal([]byte(out), &gap); err != nil || jerr != nil || !gap.New ||
		len(gap.Tags) != 1 || gap.Tags[0] != "infra" {
		t.Fatalf("gap open: %q, %v, %v", out, err, jerr)
	}
	want(t, store, gapCmd(), []string{"open", gapQuestion}, "asked again")
	want(t, store, gapCmd(), []string{"list"}, gapQuestion, "asked 2x")
	if err := runCmd(t, store, gapCmd(), "list", "--status", "closed"); !memory.IsValidationError(err) {
		t.Errorf("--status closed = %v", err)
	}
	out, err = output(t, store, gapCmd(), "check", gapQuestion, "-f", "json")
	var found []struct {
		ID         string  `json:"id"`
		Similarity float64 `json:"similarity"`
	}
	if jerr := json.Unmarshal([]byte(out), &found); err != nil || jerr != nil || len(found) != 1 ||
		found[0].ID != gap.ID || found[0].Similarity < 0.99 {
		t.Fatalf("gap check: %q, %v, %v", out, err, jerr)
	}
	if out, err := output(t, store, gapCmd(), "check", gapQuestion, "--threshold", "1.5"); !memory.IsValidationError(err) {
		t.Errorf("--threshold 1.5: %q, %v", out, err)
	}

	answer := rememberAll(t, store, gapAnswer)[0]
	want(t, store, gapCmd(), []string{"resolve", gap.ID[:8], answer.ID[:8]}, "answered by")
	out, err = output(t, store, gapCmd(), "list", "--status", "all", "-f", "json")
	var listed struct {
		Gaps     []map[string]any `json:"gaps"`
		Resolved int              `json:"resolved"`
	}
	if jerr := json.Unmarshal([]byte(out), &listed); err != nil || jerr != nil || listed.Resolved != 1 ||
		len(listed.Gaps) != 1 || listed.Gaps[0]["answered_by"] != answer.ID {
		t.Fatalf("gap list -s all: %q, %v, %v", out, err, jerr)
	}

	gold := filepath.Join(t.TempDir(), "gold.jsonl")
	if out, err := output(t, store, harvestCmd(), "harvest", "--gaps", "--out", gold); err != nil || out != "" {
		t.Fatalf("harvest --gaps: %q, %v", out, err)
	}
	lines := harvested(t, gold)
	if len(lines) != 1 || lines[0].Query != gapQuestion || len(lines[0].RelevantIDs) != 1 ||
		lines[0].RelevantIDs[0] != answer.ID || len(lines[0].Tags) != 1 || lines[0].Tags[0] != "gap" {
		t.Fatalf("harvested %+v", lines)
	}
	if _, err := eval.LoadGoldset(gold); err != nil {
		t.Errorf("the harvested set does not load: %v", err)
	}
	// Gaps are in a gold set only when asked for.
	if out, err := output(t, store, harvestCmd(), "harvest"); err != nil || out != "" {
		t.Errorf("harvest: %q, %v", out, err)
	}

	out, err = output(t, store, evalGapsCmd(), "gaps", "-t", "0.01", "-t", "0.9999", "--json")
	var replay []memory.GapReplayReport
	if jerr := json.Unmarshal([]byte(out), &replay); err != nil || jerr != nil || len(replay) != 2 ||
		replay[0].Right != 1 || replay[0].Missed != 0 || replay[1].Right != 0 || replay[1].Missed != 1 {
		t.Fatalf("eval gaps --json: %q, %v, %v", out, err, jerr)
	}
	if out, err := output(t, store, evalGapsCmd(), "gaps"); err != nil || len(strings.Split(strings.TrimSpace(out), "\n")) != 4 {
		t.Errorf("eval gaps: %q, %v", out, err)
	}
	if err := runCmd(t, store, evalGapsCmd(), "gaps", "--since", "whenever"); err == nil {
		t.Error("--since whenever is accepted")
	}

	if ok, err := store.Restore(ctx, gap.ID); !ok || err != nil {
		t.Fatal(ok, err)
	}
	want(t, store, gapCmd(), []string{"list"}, gapQuestion)
}

func TestTheCLIStoreClosesGapsWhenConfigured(t *testing.T) {
	store := newCmdTestStoreWith(t, func(c *memory.StoreConfig) { c.GapThreshold = 0.01 })
	if err := runCmd(t, store, gapCmd(), "open", gapQuestion); err != nil {
		t.Fatal(err)
	}
	if _, err := output(t, store, newRememberCmd(), gapAnswer); err != nil {
		t.Fatal(err)
	}
	cmd := newGapCmd()
	var said strings.Builder
	cmd.SetErr(&said)
	if _, err := output(t, store, cmd, "list"); err != nil ||
		!strings.Contains(said.String(), "0 open, 1 resolved; closed by itself at similarity 0.01.") {
		t.Errorf("gap list said %q, %v", said.String(), err)
	}
}

func TestHarvestFindsAGapOpenedBeforeTheWindow(t *testing.T) {
	ctx := context.Background()
	store := newCmdTestStore(t)
	gap, _, err := store.GapOpen(ctx, gapQuestion, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	answer := rememberAll(t, store, gapAnswer)[0]
	if _, err := store.GapResolve(ctx, gap.ID, answer.ID); err != nil {
		t.Fatal(err)
	}
	entries, err := store.Journal().Read(memory.ReadOpts{Op: "supersede"})
	if err != nil {
		t.Fatal(err)
	}
	// The window alone does not know the question.
	known := map[string]bool{answer.ID: true}
	if got := eval.CasesFromGaps(entries, known, nil); len(got) != 0 {
		t.Errorf("cases = %+v", got)
	}
	cases, err := casesFromGaps(ctx, store, entries)
	if err != nil || len(cases) != 1 || cases[0].Query != gapQuestion || cases[0].RelevantIDs[0] != answer.ID {
		t.Errorf("cases = %+v, %v", cases, err)
	}
}

// A flag of a command must not take a letter the root gives to every command:
// cobra refuses the whole command when it is run.
func TestTheNewCommandsFitUnderTheRoot(t *testing.T) {
	for _, args := range [][]string{
		{"gap", "open"}, {"gap", "list"}, {"gap", "resolve"}, {"gap", "check"},
		{"eval", "gaps"}, {"eval", "signals"}, {"eval", "harvest"},
	} {
		root := NewRootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs(append(args, "--help"))
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%v: %v", args, r)
				}
			}()
			if err := root.Execute(); err != nil {
				t.Errorf("%v: %v", args, err)
			}
		}()
	}
}
