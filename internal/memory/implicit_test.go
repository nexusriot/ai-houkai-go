package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// Feedback drawn from what an agent does with a result.

const (
	imRunbook  = "the deploy runbook lives in the ops wiki"
	imBuildsOn = "the deploy runbook lives in the ops wiki under releases"
)

// imOpen opens a store that learns from use; the stores of one dir share
// what a file beside it holds.
func imOpen(t *testing.T, dir string, mod func(*StoreConfig)) (*MemoryStore, *gpWords) {
	t.Helper()
	return gpOpen(t, dir, func(c *StoreConfig) {
		c.ImplicitFeedback = true
		if mod != nil {
			mod(c)
		}
	})
}

func imStore(t *testing.T, mod func(*StoreConfig)) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	s, _ := imOpen(t, t.TempDir(), mod)
	return s
}

func onDisk(c *StoreConfig) { c.KeepRecallsOnDisk = true }

// imClock makes the clock of what was shown one a test moves.
func imClock(t *testing.T) func(seconds float64) {
	t.Helper()
	now := nowFloat()
	implicitNow = func() float64 { return now }
	t.Cleanup(func() { implicitNow = nowFloat })
	return func(seconds float64) { now += seconds }
}

func imMany(t *testing.T, s *MemoryStore, texts ...string) []Memory {
	t.Helper()
	items := make([]RememberItem, len(texts))
	for i, text := range texts {
		items[i] = RememberItem{Text: text}
	}
	return fkMust[[]Memory](t)(s.RememberMany(context.Background(), items, 64, "", false))
}

func imUse(t *testing.T, s *MemoryStore, how string, ids ...string) int {
	t.Helper()
	return fkMust[int](t)(s.NoteUse(context.Background(), ids, how))
}

type imSignal struct {
	ID, Signal string
	Weight     float64
	Via, Actor string
}

func imSignals(t *testing.T, s *MemoryStore) []imSignal {
	t.Helper()
	out := []imSignal{}
	for _, e := range fkMust[[]JournalEntry](t)(s.Journal().Read(ReadOpts{Op: "feedback"})) {
		signal, _ := e.Meta["signal"].(string)
		weight, _ := e.Meta["weight"].(float64)
		via, _ := e.Meta["via"].(string)
		out = append(out, imSignal{e.ID, signal, weight, via, e.Actor})
	}
	return out
}

func imCounts(only map[string]int) map[string]int {
	counts := map[string]int{}
	for how := range ImplicitSignals {
		counts[how] = only[how]
	}
	return counts
}

func TestImplicitFeedbackIsOffByDefault(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0)
	mem := fkRemember(t, s, "the deploy runbook", RememberOpts{})
	s.NoteRecall(ctx, "how to deploy", []string{mem.ID}, false, false)
	if imUse(t, s, "opened", mem.ID) != 0 || imUse(t, s, "linked", mem.ID) != 0 || s.NoteWrite(ctx, []string{mem.ID}) != 0 {
		t.Error("a use was credited")
	}
	if got := imSignals(t, s); len(got) != 0 || fkGet(t, s, mem.ID).Utility() != 0.5 {
		t.Errorf("signals = %v", got)
	}
	want := ImplicitStatus{Enabled: false, Recalls: 0, Signals: imCounts(nil)}
	if got := s.ImplicitStatus(); !reflect.DeepEqual(got, want) {
		t.Errorf("status = %+v", got)
	}
	// With it off nothing extra is written.
	s2, _ := gpOpen(t, t.TempDir(), onDisk)
	s2.NoteRecall(ctx, "where is the deploy runbook", []string{fkRemember(t, s2, imRunbook, RememberOpts{}).ID}, false, false)
	if _, err := os.Stat(RecallsPath(s2.cfg.Path, s2.cfg.Collection)); !os.IsNotExist(err) {
		t.Errorf("a file of recalls is kept by a store that does not learn from use: %v", err)
	}
}

func TestWhatEachImplicitSignalSays(t *testing.T) {
	want := map[string]ImplicitSignal{
		"opened": {FeedbackHelpful, 0.25}, "linked": {FeedbackHelpful, 0.5}, "echoed": {FeedbackHelpful, 0.25},
		"superseded": {FeedbackUnhelpful, 0.5}, "forgotten": {FeedbackUnhelpful, 0.5},
		"reasked": {FeedbackUnhelpful, 0.1}}
	if !reflect.DeepEqual(ImplicitSignals, want) {
		t.Errorf("signals = %v", ImplicitSignals)
	}
}

func TestOpeningAResultIsAWeakHelpful(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, nil)
	mems := imMany(t, s, "the deploy runbook", "an old note")
	shown, other := mems[0], mems[1]
	s.NoteRecall(ctx, "how to deploy", []string{shown.ID, other.ID}, false, false)
	if n := imUse(t, s, "opened", shown.ID[:8]); n != 1 {
		t.Fatalf("credited %d", n)
	}
	want := []imSignal{{shown.ID, "helpful", 0.25, "implicit:opened", ImplicitActor}}
	if got := imSignals(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("signals = %v", got)
	}
	got := fkGet(t, s, shown.ID)
	if got.FbPos != 0.25 || math.Abs(got.Utility()-1.25/2.25) > 1e-9 || fkGet(t, s, other.ID).Utility() != 0.5 {
		t.Errorf("fb_pos %v, utility %v", got.FbPos, got.Utility())
	}
	if st := s.ImplicitStatus(); !reflect.DeepEqual(st.Signals, imCounts(map[string]int{"opened": 1})) || st.Recalls != 1 || !st.Enabled {
		t.Errorf("status = %+v", st)
	}
	if after := fkMust[[]JournalEntry](t)(s.Journal().Read(ReadOpts{Op: "feedback"})); after[0].Meta["query"] != nil {
		t.Errorf("the question is kept without being asked for: %v", after[0].Meta)
	}
	fkRemember(t, s, "written afterwards", RememberOpts{})
	if last := s.Journal().Tail(1, ReadOpts{})[0]; last.Actor == ImplicitActor {
		t.Error("the actor was not handed back")
	}
}

func TestLinkingCountsForMoreAndEachResultOnce(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, nil)
	mems := imMany(t, s, "the deploy runbook", "the rollback steps")
	a, b := mems[0].ID, mems[1].ID
	s.NoteRecall(ctx, "how to deploy", []string{a, b}, false, false)
	if imUse(t, s, "linked", a, b) != 2 || imUse(t, s, "opened", a) != 0 || imUse(t, s, "linked", a, b) != 0 {
		t.Error("each result is credited once per recall")
	}
	for _, sig := range imSignals(t, s) {
		if sig.Weight != 0.5 {
			t.Errorf("signal = %+v", sig)
		}
	}
	for _, bad := range []string{"admired", "echoed", "reasked"} {
		_, err := s.NoteUse(ctx, []string{a}, bad)
		if !IsValidationError(err) || !strings.HasPrefix(err.Error(), "how must be one of ['forgotten', 'linked', 'opened', 'superseded'], got '"+bad) {
			t.Errorf("NoteUse(%q) = %v", bad, err)
		}
	}
}

func TestOnlyWhatARecallShowedAndOnlyForAWhile(t *testing.T) {
	ctx := context.Background()
	step := imClock(t)
	s := imStore(t, nil)
	mems := imMany(t, s, "shown", "never shown")
	shown, never := mems[0].ID, mems[1].ID
	if imUse(t, s, "opened", shown) != 0 {
		t.Error("credited with no recall yet")
	}
	s.NoteRecall(ctx, "a question", []string{shown}, false, false)
	if imUse(t, s, "opened", never) != 0 || imUse(t, s, "forgotten", never) != 0 {
		t.Error("what was not shown is credited")
	}
	step(implicitWindow + 1)
	if imUse(t, s, "opened", shown) != 0 {
		t.Error("credited too long after the recall")
	}
	for range 2 { // a new recall can be credited again
		s.NoteRecall(ctx, "a question", []string{shown}, false, false)
		if imUse(t, s, "opened", shown) != 1 {
			t.Error("a recall's result is not credited")
		}
	}
}

func TestOnlyTheResultsAnAgentReads(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, nil)
	var texts []string
	for n := range implicitPackTop + 3 {
		texts = append(texts, fmt.Sprintf("note number %d", n))
	}
	var ids []string
	for _, m := range imMany(t, s, texts...) {
		ids = append(ids, m.ID)
	}
	s.NoteRecall(ctx, "a recall of many notes", ids, false, false)
	if imUse(t, s, "opened", ids[implicitTop]) != 0 || imUse(t, s, "opened", ids[implicitTop-1]) != 1 {
		t.Error("a recall counts its first results only")
	}
	// More of a pack counts as read.
	s.NoteRecall(ctx, "a pack of many notes", ids, true, false)
	if imUse(t, s, "opened", ids[implicitTop], ids[implicitPackTop-1]) != 2 || imUse(t, s, "opened", ids[implicitPackTop]) != 0 {
		t.Error("a pack counts its first twenty")
	}
}

func TestAskingAgainCountsAgainstWhatWasPassedOver(t *testing.T) {
	ctx := context.Background()
	step := imClock(t)
	s := imStore(t, nil)
	mems := imMany(t, s, "used", "passed over", "came back")
	used, passed, again := mems[0].ID, mems[1].ID, mems[2].ID
	s.NoteRecall(ctx, "where is the deploy runbook", []string{used, passed, again}, false, false)
	imUse(t, s, "opened", used)
	step(30)
	s.NoteRecall(ctx, "where is the deploy runbook kept", []string{again}, false, false)
	want := []imSignal{{passed, "unhelpful", 0.1, "implicit:reasked", ImplicitActor}}
	if got := imSignals(t, s)[1:]; !reflect.DeepEqual(got, want) {
		t.Fatalf("signals = %v", got)
	}
	if fkGet(t, s, passed).Utility() >= 0.5 || fkGet(t, s, used).Utility() <= 0.5 || fkGet(t, s, again).Utility() != 0.5 {
		t.Error("utility")
	}
	step(30)
	s.NoteRecall(ctx, "where is the deploy runbook now", []string{again}, false, false)
	if got := imSignals(t, s); len(got) != 2 {
		t.Errorf("the first asking is counted against more than once: %v", got)
	}
}

func TestWhatIsNotAskingAgain(t *testing.T) {
	ctx := context.Background()
	step := imClock(t)
	s := imStore(t, nil)
	mem := fkRemember(t, s, "a note", RememberOpts{})
	s.NoteRecall(ctx, "where is the deploy runbook", []string{mem.ID}, false, false)
	s.NoteRecall(ctx, "where is the deploy runbook", nil, false, false) // the same question
	s.NoteRecall(ctx, "what is for lunch on friday", nil, false, false) // another one
	step(implicitReask + 1)
	s.NoteRecall(ctx, "where is the deploy runbook kept", nil, false, false) // too late
	s.NoteRecall(ctx, "", nil, false, false)
	if got := imSignals(t, s); len(got) != 0 {
		t.Errorf("signals = %v", got)
	}
}

func TestImplicitFeedbackIsFeedbackLikeAnyOther(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, func(c *StoreConfig) { c.FeedbackLogQueries = true })
	mem := fkRemember(t, s, "the deploy runbook", RememberOpts{})
	s.NoteRecall(ctx, "how to deploy", []string{mem.ID}, false, false)
	imUse(t, s, "opened", mem.ID)
	entries := fkMust[[]JournalEntry](t)(s.Journal().Read(ReadOpts{Op: "feedback"}))
	if len(entries) != 1 || entries[0].Meta["query"] != "how to deploy" {
		t.Fatalf("journal = %+v", entries)
	}
	if ok, err := s.Undo(ctx, entries[0]); !ok || err != nil || fkGet(t, s, mem.ID).Utility() != 0.5 {
		t.Errorf("undo = %v, %v", ok, err)
	}
	for range 60 {
		s.NoteRecall(ctx, "how to deploy", []string{mem.ID}, false, false)
		imUse(t, s, "linked", mem.ID)
	}
	if got := fkGet(t, s, mem.ID).FbPos; got > FeedbackEvidenceCap || got < 19 {
		t.Errorf("fb_pos = %v: the cap on evidence holds for it too", got)
	}
}

func TestAReadOnlyStoreLearnsNothing(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, nil)
	mem := fkRemember(t, s, "a note", RememberOpts{})
	s.NoteRecall(ctx, "a question", []string{mem.ID}, false, false)
	s.EnterReadOnly()
	s.NoteRecall(ctx, "a question again", []string{mem.ID}, false, false)
	if imUse(t, s, "opened", mem.ID) != 0 || s.NoteWrite(ctx, []string{mem.ID}) != 0 || len(imSignals(t, s)) != 0 {
		t.Error("a read-only store drew a signal")
	}
}

func TestOnlyTheLastRecallsAreKept(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, nil)
	var texts []string
	for n := range implicitKeep + 1 {
		texts = append(texts, fmt.Sprintf("note %d", n))
	}
	mems := imMany(t, s, texts...)
	for n, m := range mems {
		s.NoteRecall(ctx, fmt.Sprintf("question number %d %s", n, strings.Repeat("x", n)), []string{m.ID}, false, false)
	}
	if st := s.ImplicitStatus(); st.Recalls != implicitKeep {
		t.Errorf("recalls = %d", st.Recalls)
	}
	if imUse(t, s, "opened", mems[0].ID) != 0 || imUse(t, s, "opened", mems[len(mems)-1].ID) != 1 {
		t.Error("the oldest recall is still known, or the newest is not")
	}
}

func TestThreadsDoNotCreditTwice(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, nil)
	mem := fkRemember(t, s, "a note", RememberOpts{})
	s.NoteRecall(ctx, "a question", []string{mem.ID}, false, false)
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, _ := s.NoteUse(ctx, []string{mem.ID}, "opened")
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total != 1 || len(imSignals(t, s)) != 1 {
		t.Errorf("credited %d time(s)", total)
	}
}

func TestAnEcho(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	s, embedder := imOpen(t, t.TempDir(), nil)
	mems := imMany(t, s, imRunbook, gpOther)
	shown, other := mems[0], mems[1]
	s.NoteRecall(ctx, "where is the deploy runbook", []string{shown.ID, other.ID}, false, false)
	fresh := fkRemember(t, s, imBuildsOn, RememberOpts{})
	before := embedder.texts.Load()
	if n := s.NoteWrite(ctx, []string{fresh.ID}); n != 1 || embedder.texts.Load() != before {
		t.Fatalf("credited %d, %d texts embedded", n, embedder.texts.Load()-before)
	}
	want := []imSignal{{shown.ID, "helpful", 0.25, "implicit:echoed", ImplicitActor}}
	if got := imSignals(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("signals = %v", got)
	}
	if s.NoteWrite(ctx, []string{fresh.ID}) != 0 || s.ImplicitStatus().Signals["echoed"] != 1 {
		t.Error("an echo is credited once per recall")
	}

	// An unrelated memory credits nothing, and a memory is no echo of itself.
	s = imStore(t, nil)
	shown = fkRemember(t, s, imRunbook, RememberOpts{})
	s.NoteRecall(ctx, "where is the deploy runbook", []string{shown.ID}, false, false)
	if s.NoteWrite(ctx, []string{fkRemember(t, s, gpOther, RememberOpts{}).ID}) != 0 || s.NoteWrite(ctx, nil) != 0 ||
		s.NoteWrite(ctx, []string{"no-such-id"}) != 0 || s.NoteWrite(ctx, []string{shown.ID}) != 0 {
		t.Error("an echo was credited")
	}
	built := imMany(t, s, imBuildsOn, gpOther+" again")
	if s.NoteWritten(ctx, built, nowFloat()+60) != 0 || s.NoteWritten(ctx, built, built[0].CreatedAt) != 1 {
		t.Error("NoteWritten counts the rows the batch created")
	}
	// An echo needs a recall.
	s = imStore(t, nil)
	if s.NoteWrite(ctx, []string{fkRemember(t, s, imBuildsOn, RememberOpts{}).ID}) != 0 || len(imSignals(t, s)) != 0 {
		t.Error("an echo with no recall")
	}
}

func TestReplacingOrDroppingAResultSpeaksAgainstIt(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"superseded", "forgotten"} {
		s := imStore(t, nil)
		mems := imMany(t, s, imRunbook, gpOther)
		shown, kept := mems[0].ID, mems[1].ID
		s.NoteRecall(ctx, "where is the deploy runbook", []string{shown, kept}, false, false)
		if imUse(t, s, how, shown) != 1 {
			t.Fatalf("%s: not credited", how)
		}
		want := []imSignal{{shown, "unhelpful", 0.5, "implicit:" + how, ImplicitActor}}
		if got := imSignals(t, s); !reflect.DeepEqual(got, want) {
			t.Errorf("signals = %v", got)
		}
		if fkGet(t, s, shown).Utility() >= 0.5 || fkGet(t, s, kept).Utility() != 0.5 {
			t.Errorf("%s: utility", how)
		}
	}
}

// A process per command: what one showed, the next may use.

func TestOneProcessCreditsWhatAnotherShowed(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	first, _ := imOpen(t, dir, onDisk)
	shown := fkRemember(t, first, imRunbook, RememberOpts{})
	first.NoteRecall(ctx, "where is the deploy runbook", []string{shown.ID}, false, false)
	if err := first.backend.Close(); err != nil {
		t.Fatal(err)
	}
	second, _ := imOpen(t, dir, onDisk)
	if second.ImplicitStatus().Recalls != 1 || imUse(t, second, "opened", shown.ID) != 1 {
		t.Fatal("the second process does not know what the first showed")
	}
	if err := second.backend.Close(); err != nil {
		t.Fatal(err)
	}
	third, _ := imOpen(t, dir, onDisk)
	if imUse(t, third, "opened", shown.ID) != 0 {
		t.Error("that it was used is not kept")
	}
	want := []imSignal{{shown.ID, "helpful", 0.25, "implicit:opened", ImplicitActor}}
	if got := imSignals(t, third); !reflect.DeepEqual(got, want) {
		t.Errorf("signals = %v", got)
	}
}

func imFile(t *testing.T, s *MemoryStore) (string, map[string][]map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(RecallsPath(s.cfg.Path, s.cfg.Collection))
	if err != nil {
		t.Fatal(err)
	}
	var content map[string][]map[string]any
	if err := json.Unmarshal(raw, &content); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return string(raw), content
}

func TestTheFileHoldsNoQuestionAndNoNames(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, func(c *StoreConfig) {
		c.KeepRecallsOnDisk, c.FeedbackLogQueries = true, true
		c.Scope = Scope{OwnerID: "alice-the-owner"}
	})
	shown := fkRemember(t, s, imRunbook, RememberOpts{})
	s.NoteRecall(ctx, "where is the secret deploy runbook", []string{shown.ID}, false, false)
	raw, content := imFile(t, s)
	for _, word := range []string{"secret", "deploy", "runbook", "where", "alice"} {
		if strings.Contains(raw, word) {
			t.Errorf("the file holds %q: %s", word, raw)
		}
	}
	kept := content["recalls"]
	if len(kept) != 1 || !reflect.DeepEqual(kept[0]["ids"], []any{shown.ID}) || len(kept[0]) != 6 {
		t.Fatalf("recalls = %v", kept)
	}
	for _, key := range []string{"at", "words", "ids", "scope", "used", "reasked"} {
		if _, ok := kept[0][key]; !ok {
			t.Errorf("no %q in %v", key, kept[0])
		}
	}
	info, err := os.Stat(RecallsPath(s.cfg.Path, s.cfg.Collection))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", info.Mode().Perm(), err)
	}
	// Another scope does not share what was shown.
	cfg := s.cfg
	cfg.Scope = Scope{OwnerID: "bob"}
	other := NewMemoryStore(s.rawBackend, &gpWords{}, cfg)
	if imUse(t, other, "opened", shown.ID) != 0 || imUse(t, s, "opened", shown.ID) != 1 {
		t.Error("scopes share what was shown")
	}
}

func TestAskingAgainIsSeenAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	step := imClock(t)
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	first, _ := imOpen(t, dir, onDisk)
	passed := fkRemember(t, first, imRunbook, RememberOpts{})
	first.NoteRecall(ctx, "where is the deploy runbook", []string{passed.ID}, false, false)
	if err := first.backend.Close(); err != nil {
		t.Fatal(err)
	}
	step(30)
	second, _ := imOpen(t, dir, onDisk)
	second.NoteRecall(ctx, "where is the deploy runbook kept", nil, false, false)
	want := []imSignal{{passed.ID, "unhelpful", 0.1, "implicit:reasked", ImplicitActor}}
	if got := imSignals(t, second); !reflect.DeepEqual(got, want) {
		t.Errorf("signals = %v", got)
	}
}

func TestWhatIsTooOldLeavesTheFile(t *testing.T) {
	ctx := context.Background()
	step := imClock(t)
	s := imStore(t, onDisk)
	old := fkRemember(t, s, imRunbook, RememberOpts{})
	s.NoteRecall(ctx, "where is the deploy runbook", []string{old.ID}, false, false)
	step(implicitWindow + 1)
	if imUse(t, s, "opened", old.ID) != 0 {
		t.Error("credited after the window")
	}
	if raw, content := imFile(t, s); len(content["recalls"]) != 0 || !strings.Contains(raw, `"recalls": []`) {
		t.Errorf("file = %s", raw)
	}
}

func TestADamagedFileOfRecallsIsStartedAgain(t *testing.T) {
	ctx := context.Background()
	s := imStore(t, onDisk)
	path := RecallsPath(s.cfg.Path, s.cfg.Collection)
	if err := os.WriteFile(path, []byte(`{"recalls": [{"at": "never"}, 7, {"ids": []}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	shown := fkRemember(t, s, imRunbook, RememberOpts{})
	s.NoteRecall(ctx, "where is the deploy runbook", []string{shown.ID}, false, false)
	if imUse(t, s, "opened", shown.ID) != 1 {
		t.Error("not credited")
	}
	if err := os.WriteFile(path, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	gpLogged(t)
	s.NoteRecall(ctx, "where is the deploy runbook", []string{shown.ID}, false, false)
	if imUse(t, s, "opened", shown.ID) != 1 {
		t.Error("not credited after the file was set aside")
	}
}

func TestAnErasedMemoryLeavesWhatWasShown(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	writer, _ := imOpen(t, dir, onDisk)
	alice := scAs(t, writer, "alice")
	gone := fkRemember(t, alice, imRunbook, RememberOpts{}).ID
	alice.NoteRecall(ctx, "where is the deploy runbook", []string{gone}, false, false)
	stays := fkRemember(t, writer, gpOther, RememberOpts{}).ID
	writer.NoteRecall(ctx, "what is for lunch on friday", []string{stays}, false, false)
	if err := writer.backend.Close(); err != nil {
		t.Fatal(err)
	}
	// One that neither learns from use nor keeps the file.
	eraser, _ := gpOpen(t, dir, nil)
	if _, err := eraser.EraseScope(ctx, Scope{OwnerID: "alice"}, EraseOpts{Apply: true}); err != nil {
		t.Fatal(err)
	}
	_, content := imFile(t, writer)
	if kept := content["recalls"]; len(kept) != 1 || !reflect.DeepEqual(kept[0]["ids"], []any{stays}) {
		t.Errorf("recalls = %v", kept)
	}

	s := imStore(t, nil)
	alice = scAs(t, s, "alice")
	mem := fkRemember(t, alice, "alice's note", RememberOpts{})
	alice.NoteRecall(ctx, "alice asked this", []string{mem.ID}, false, false)
	if n := s.ImplicitStatus().Recalls; n != 1 {
		t.Fatalf("%d recall(s) known before the erasure", n)
	}
	if _, err := s.EraseScope(ctx, Scope{OwnerID: "alice"}, EraseOpts{Apply: true}); err != nil {
		t.Fatal(err)
	}
	if n := s.ImplicitStatus().Recalls; n != 0 {
		t.Errorf("%d recall(s) known after the erasure", n)
	}
}

func TestProcessesAtOnceDoNotCreditTwice(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	// One backend, as the processes of a store share one collection; each
	// store keeps its own idea of what was shown, and the file settles it.
	first, _ := imOpen(t, dir, onDisk)
	stores := []*MemoryStore{first}
	for range 3 {
		cfg := first.cfg
		stores = append(stores, NewMemoryStore(first.rawBackend, &gpWords{}, cfg))
	}
	shown := fkRemember(t, first, imRunbook, RememberOpts{})
	first.NoteRecall(ctx, "where is the deploy runbook", []string{shown.ID}, false, false)
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for _, s := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, _ := s.NoteUse(ctx, []string{shown.ID}, "opened")
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total != 1 {
		t.Errorf("credited %d time(s)", total)
	}
}
