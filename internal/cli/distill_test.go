package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// cliFakeLLM replies with the same facts to every extraction.
type cliFakeLLM struct {
	facts []string
	asked []string
}

func (f *cliFakeLLM) Complete(_ context.Context, _, prompt string, _ bool) (string, error) {
	f.asked = append(f.asked, prompt)
	body, _ := json.Marshal(map[string]any{"facts": f.facts})
	return string(body), nil
}

func useDistillModel(t *testing.T, facts ...string) *cliFakeLLM {
	t.Helper()
	llm, was := &cliFakeLLM{facts: facts}, distillModel
	distillModel = func(*modelFlags) (memory.LLM, error) { return llm, nil }
	t.Cleanup(func() { distillModel = was })
	return llm
}

// newCmdTestStoreWith is newCmdTestStore with the configuration changed.
func newCmdTestStoreWith(t *testing.T, mod func(*memory.StoreConfig)) *memory.MemoryStore {
	t.Helper()
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "test", 16)
	if err != nil {
		t.Fatalf("NewChromem: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(filepath.Join(dir, "s"), "test")
	cfg.JournalPath = filepath.Join(dir, "journal.log")
	mod(&cfg)
	return memory.NewMemoryStore(backend, &cliTestEmbedder{dim: 16}, cfg)
}

func TestDistillProposeThenApply(t *testing.T) {
	store := newCmdTestStore(t)
	llm := useDistillModel(t, "The office is in Lisbon.")
	talk := writeFile(t, "talk.txt", "user: we moved the office to Lisbon\nassistant: noted\nno role here\n10:30 we met\n")
	plan := filepath.Join(t.TempDir(), "plan.json")
	want(t, store, newDistillCmd(), []string{"propose", talk, "--out", plan, "--tag", "hq"},
		"+ add    The office is in Lisbon.", "1 add, 0 update, 0 merge, 0 noop", "houkai distill apply "+plan)
	if got := strings.Split(llm.asked[0], "\n"); len(got) != 4 || got[0] != "user: we moved the office to Lisbon" ||
		got[1] != "assistant: noted" || got[2] != "user: no role here" || got[3] != "user: 10:30 we met" {
		t.Fatalf("the model was shown %q", got)
	}
	var saved memory.DistillPlan
	if err := readPlan(plan, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Write.Source == nil || *saved.Write.Source != "distill:talk.txt" || len(saved.Write.Tags) != 1 ||
		saved.Write.Tags[0] != "hq" || saved.Write.Trust != "reported" {
		t.Fatalf("write = %+v", saved.Write)
	}
	if info, err := os.Stat(plan); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("plan file: %v, %v", info, err)
	}
	if count(t, store) != 0 {
		t.Fatal("a proposal wrote a memory")
	}
	want(t, store, newDistillCmd(), []string{"apply", plan}, "Added 1, updated 0, merged 0; 0 already known, 0 out of date.")
	want(t, store, newDistillCmd(), []string{"apply", plan}, "Added 0", "1 already known")
	want(t, store, newDistillCmd(), []string{"propose", talk, "--out", plan}, "= noop   The office is in Lisbon.", "(known, 1.00)")
	if count(t, store) != 1 {
		t.Fatalf("%d memories", count(t, store))
	}
}

func TestDistillApplyAtOnce(t *testing.T) {
	store := newCmdTestStore(t)
	llm := useDistillModel(t, "The office is in Lisbon.")
	// A quoted transcript, as `houkai ingest` reads it.
	talk := writeFile(t, "talk.txt", "> where is the office\nIn Lisbon.\n> good\nYes.\n> ok\nFine.\n")
	plan := filepath.Join(t.TempDir(), "distill.plan.json")
	want(t, store, newDistillCmd(), []string{"propose", talk, "--apply", "--out", plan}, "+ add", "Added 1")
	if _, err := os.Stat(plan); !os.IsNotExist(err) {
		t.Fatal("a plan file was written although the plan was applied")
	}
	if !strings.HasPrefix(llm.asked[0], "user: where is the office\nassistant: In Lisbon.") {
		t.Fatalf("the model was shown %q", llm.asked[0])
	}
	mems, err := store.ListRecent(context.Background(), 5, false, false)
	if err != nil || len(mems) != 1 || !strings.HasPrefix(mems[0].Source, "distill:transcript:") ||
		mems[0].Trust != memory.TrustReported {
		t.Fatalf("stored %+v, %v", mems, err)
	}
}

func TestDistillNothingToKeep(t *testing.T) {
	store := newCmdTestStore(t)
	useDistillModel(t)
	talk := writeFile(t, "talk.txt", "user: hello\n")
	plan := filepath.Join(t.TempDir(), "p.json")
	want(t, store, newDistillCmd(), []string{"propose", talk, "--out", plan}, "nothing worth keeping")
	if _, err := os.Stat(plan); !os.IsNotExist(err) {
		t.Fatal("an empty plan was written")
	}
}

func TestDistillErrors(t *testing.T) {
	store := newCmdTestStore(t)
	llm := useDistillModel(t, "A thing.")
	empty := writeFile(t, "empty.txt", "\n")
	if _, err := output(t, store, newDistillCmd(), "propose", empty); err == nil || !strings.Contains(err.Error(), "no conversation") {
		t.Errorf("an empty file: %v", err)
	}
	if _, err := output(t, store, newDistillCmd(), "propose", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing file was accepted")
	}
	talk := writeFile(t, "talk.txt", "user: hello\n")
	for _, args := range [][]string{{"--max-facts", "0"}, {"--trust", "sure"}, {"--format", "telepathy"}} {
		if _, err := output(t, store, newDistillCmd(), append([]string{"propose", talk}, args...)...); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	bad := writeFile(t, "bad.json", `{"kind": "other"}`)
	if _, err := output(t, store, newDistillCmd(), "apply", bad); err == nil || !strings.Contains(err.Error(), "not a plan") {
		t.Errorf("a plan of another kind: %v", err)
	}
	if len(llm.asked) != 0 || count(t, store) != 0 {
		t.Errorf("asked %d time(s), stored %d", len(llm.asked), count(t, store))
	}
}

func TestDistillAsksForConsentLikeTheOtherModelCommands(t *testing.T) {
	store := newCmdTestStore(t)
	talk := writeFile(t, "talk.txt", "user: hello\n")
	_, err := output(t, store, newDistillCmd(), "propose", talk)
	if err == nil || !strings.Contains(err.Error(), "no model configured") {
		t.Errorf("without a model: %v", err)
	}
	_, err = output(t, store, newDistillCmd(), "propose", talk, "--llm", "openai:gpt")
	if err == nil || strings.Contains(err.Error(), "no model configured") {
		t.Errorf("a hosted model without consent: %v", err)
	}
}

func TestLinksFromUseCommands(t *testing.T) {
	store := newCmdTestStoreWith(t, func(c *memory.StoreConfig) { c.Corecall = true })
	for _, text := range []string{"memory number 0 about topic 0", "memory number 1 about topic 1", "memory number 2 about topic 2"} {
		add(t, store, text)
	}
	want(t, store, newLinksCmd(), []string{"suggest", "--corecall"}, "Nothing to suggest from 0 counted recall(s)", "Counting")
	for range 3 {
		if _, err := store.Recall(context.Background(), "memory", 3, memory.RecallOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	plan := filepath.Join(t.TempDir(), "plan.json")
	want(t, store, newLinksCmd(), []string{"suggest", "--corecall", "--out", plan}, "   3x  ", "memory number", "houkai links apply")
	want(t, store, newLinksCmd(), []string{"suggest", "--corecall", "--min-count", "4"}, "Nothing to suggest from 3 counted recall(s)")
	want(t, store, newLinksCmd(), []string{"apply", plan}, "Linked 3 pair(s), skipped 0.")
	want(t, store, newLinksCmd(), []string{"prune-auto"}, "Would unlink 0 pair(s)")
	want(t, store, newLinksCmd(), []string{"prune-auto", "--corecall"}, "recalled together 3x", "Would unlink 3 pair(s)")
	want(t, store, newLinksCmd(), []string{"prune-auto", "--corecall", "--apply"}, "Unlinked 3 pair(s)")
	want(t, store, newLinksCmd(), []string{"prune-auto", "--corecall"}, "Would unlink 0 pair(s)")
}

func TestPackSurfaceConflictsFlag(t *testing.T) {
	store := newCmdTestStoreWith(t, func(c *memory.StoreConfig) { c.ConflictThreshold = -1 })
	add(t, store, "We deploy on Fridays.")
	add(t, store, "We do not deploy on Fridays.")
	plain, err := output(t, store, newPackCmd(), "deploy", "-f", "json")
	if err != nil || strings.Contains(plain, "conflicts") {
		t.Fatalf("conflicts reported without being asked for: %q, %v", plain, err)
	}
	out, err := output(t, store, newPackCmd(), "deploy", "-f", "json", "--surface-conflicts")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Text      string           `json:"text"`
		Conflicts []map[string]any `json:"conflicts"`
		Noted     int              `json:"conflicts_noted"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v in %q", err, out)
	}
	if len(got.Conflicts) != 1 || got.Noted != 1 || got.Conflicts[0]["reason"] != "negation_diff" ||
		!strings.Contains(got.Text, "- (conflict) ") {
		t.Fatalf("pack = %+v", got)
	}
	want(t, store, newPackCmd(), []string{"deploy", "--surface-conflicts"}, "contradict each other; the ")
}
