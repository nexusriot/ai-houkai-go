package cli

// Port of upstream's tests/test_bitemporal.py::TestCliValidityWindow and of
// test_metrics.py::TestPrometheus.test_the_cli_prints_it.

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

const march, june, september = "2025-03-01", "2025-06-01", "2025-09-01"

// runOut runs a command with JSON output and returns what it printed.
func runOut(t *testing.T, store *memory.MemoryStore, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	ctx := context.WithValue(context.Background(), storeKey, store)
	ctx = context.WithValue(ctx, cfgKey, defaultConfig())
	ctx = context.WithValue(ctx, fmtKey, FormatJSON)
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	var err error
	printed := captureStdout(t, func() { err = cmd.ExecuteContext(ctx) })
	return printed + buf.String(), err
}

func officeTexts(t *testing.T, store *memory.MemoryStore, args ...string) []string {
	t.Helper()
	out, err := runOut(t, store, newRecallCmd(), append([]string{"where is the office", "-k", "10"}, args...)...)
	if err != nil {
		t.Fatalf("recall %v: %v", args, err)
	}
	var rows []MemRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("recall %v printed %q: %v", args, out, err)
	}
	texts := []string{}
	for _, r := range rows {
		texts = append(texts, r.Text)
	}
	sort.Strings(texts)
	return texts
}

func same(got []string, want ...string) bool {
	return strings.Join(got, "|") == strings.Join(want, "|")
}

func TestRememberRecordsTheWindowAndRecallAsksAboutAMoment(t *testing.T) {
	store := newCmdTestStore(t)
	if _, err := runOut(t, store, newRememberCmd(), "the office is on Mill Lane", "--valid-until", june); err != nil {
		t.Fatal(err)
	}
	if _, err := runOut(t, store, newRememberCmd(), "the office is on Quay Street", "--valid-from", june); err != nil {
		t.Fatal(err)
	}
	if got := officeTexts(t, store, "--as-of", march); !same(got, "the office is on Mill Lane") {
		t.Errorf("as of March: %v", got)
	}
	if got := officeTexts(t, store, "--as-of", september); !same(got, "the office is on Quay Street") {
		t.Errorf("as of September: %v", got)
	}
	// Without --as-of the question is about now.
	if got := officeTexts(t, store); !same(got, "the office is on Quay Street") {
		t.Errorf("now: %v", got)
	}
	packed, err := runOut(t, store, newPackCmd(), "where is the office", "--as-of", march)
	if err != nil || !strings.Contains(packed, "Mill Lane") || strings.Contains(packed, "Quay Street") {
		t.Errorf("pack as of March: %q, %v", packed, err)
	}
}

func TestTheCLIAgreesWithTheLibrary(t *testing.T) {
	store := newCmdTestStore(t)
	if _, err := runOut(t, store, newRememberCmd(), "the lease runs for a while",
		"--valid-from", march, "--valid-until", september); err != nil {
		t.Fatal(err)
	}
	out, err := runOut(t, store, newListCmd())
	var rows []MemRow
	if err != nil || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 {
		t.Fatalf("list printed %q, %v", out, err)
	}
	from, _, _ := timeparse.Parse(march)
	until, _, _ := timeparse.Parse(september)
	if rows[0].ValidFrom != from || rows[0].ValidUntil != until || !strings.Contains(out, `"valid_from"`) {
		t.Errorf("window = %v – %v, want %v – %v", rows[0].ValidFrom, rows[0].ValidUntil, from, until)
	}
}

func TestEditSetsTheWindowWithoutAnEditor(t *testing.T) {
	t.Setenv("EDITOR", "false") // would fail the command if it were opened
	t.Setenv("VISUAL", "false")
	store := newCmdTestStore(t)
	m, _, _, err := store.Remember(context.Background(), "the office is on Mill Lane", memory.RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runOut(t, store, newEditCmd(), m.ID[:8], "--valid-until", june)
	if err != nil || strings.TrimSpace(out) != m.ID {
		t.Fatalf("edit printed %q, %v; want the id", out, err)
	}
	if got := officeTexts(t, store, "--as-of", september); len(got) != 0 {
		t.Errorf("as of September: %v, want nothing", got)
	}
	if _, err := runOut(t, store, newEditCmd(), m.ID, "--valid-until", "0"); err != nil {
		t.Fatal(err)
	}
	if got := officeTexts(t, store, "--as-of", september); !same(got, "the office is on Mill Lane") {
		t.Errorf("after reopening: %v", got)
	}
	after, err := store.GetByID(context.Background(), m.ID)
	if err != nil || after.Text != m.Text || after.Importance != m.Importance {
		t.Errorf("the edit changed more than the window: %+v, %v", after, err)
	}
}

func TestAnUnusableMomentIsReported(t *testing.T) {
	store := newCmdTestStore(t)
	for _, c := range []struct {
		cmd  *cobra.Command
		args []string
		says string
	}{
		{newRecallCmd(), []string{"anything", "--as-of", "next tuesday"}, "--as-of"},
		{newPackCmd(), []string{"anything", "--as-of", "nan"}, "--as-of"},
		{newRememberCmd(), []string{"x", "--valid-from", "soonish"}, "--valid-from"},
		{newRememberCmd(), []string{"x", "--valid-until", "1e999"}, "--valid-until"},
		{newRememberCmd(), []string{"backwards", "--valid-from", june, "--valid-until", march}, "valid_until"},
	} {
		if _, err := runOut(t, store, c.cmd, c.args...); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%v: err = %v; want one naming %s", c.args, err, c.says)
		}
	}
	if n, _ := store.Count(context.Background()); n != 0 {
		t.Errorf("count = %d; nothing may be written", n)
	}
}

func TestMetricsCmdPrintsThePrometheusFormat(t *testing.T) {
	store := newCmdTestStore(t)
	if _, err := store.Recall(context.Background(), "anything", 1, memory.RecallOpts{}); err != nil {
		t.Fatal(err)
	}
	page, err := runOut(t, store, newMetricsCmd(), "--prometheus")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"# TYPE ai_houkai_recall_latency_seconds summary\n",
		`ai_houkai_calls_total{op="recall"} 1` + "\n", "ai_houkai_memories 0\n"} {
		if !strings.Contains(page, line) {
			t.Errorf("the page lacks %q:\n%s", line, page)
		}
	}
	if !strings.HasSuffix(page, "\n") || strings.HasSuffix(page, "\n\n") {
		t.Errorf("the page must end in exactly one newline: %q", page[max(0, len(page)-20):])
	}
	for _, args := range [][]string{nil, {"--json"}} {
		out, err := runOut(t, store, newMetricsCmd(), args...)
		var m map[string]any
		if err != nil || json.Unmarshal([]byte(out), &m) != nil || m["recall_stage_ms"] == nil {
			t.Errorf("metrics %v printed %q, %v", args, out, err)
		}
	}
}
