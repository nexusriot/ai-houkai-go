package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Known gaps: opened, listed, closed by hand, and closed by the store.

const (
	gpQuestion = "where does the staging cluster run"
	gpAnswer   = "the staging cluster does run where Frankfurt is"
	gpOther    = "lunch on friday is soup and bread"
)

var gpWord = regexp.MustCompile(`\w+`)

// gpWords hashes words into buckets, so that texts sharing words lie close.
// It counts the texts it is given, and fails on request.
type gpWords struct {
	texts atomic.Int64
	fail  atomic.Bool
}

func (e *gpWords) Dim() int { return 64 }

func (e *gpWords) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if e.fail.Load() {
		return nil, errors.New("the embedder is away")
	}
	e.texts.Add(int64(len(texts)))
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec := make([]float32, 64)
		for _, word := range gpWord.FindAllString(strings.ToLower(text), -1) {
			sum := sha256.Sum256([]byte(word))
			vec[binary.BigEndian.Uint32(sum[:4])%64]++
		}
		var norm float64
		for _, x := range vec {
			norm += float64(x) * float64(x)
		}
		if norm = math.Sqrt(norm); norm == 0 {
			norm = 1
		}
		for j := range vec {
			vec[j] = float32(float64(vec[j]) / norm)
		}
		out[i] = vec
	}
	return out, nil
}

func gpOpen(t *testing.T, dir string, mod func(*StoreConfig)) (*MemoryStore, *gpWords) {
	t.Helper()
	path := filepath.Join(dir, "s")
	backend, err := vector.NewChromem(path, "gaps", 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := DefaultStoreConfig(path, "gaps")
	if mod != nil {
		mod(&cfg)
	}
	embedder := &gpWords{}
	return NewMemoryStore(backend, embedder, cfg), embedder
}

func gpStore(t *testing.T, threshold float64) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	s, _ := gpOpen(t, t.TempDir(), func(c *StoreConfig) { c.GapThreshold = threshold })
	return s
}

func gpAsk(t *testing.T, s *MemoryStore, question string, tags ...string) Memory {
	t.Helper()
	gap, _, err := s.GapOpen(context.Background(), question, tags, nil)
	if err != nil {
		t.Fatal(err)
	}
	return gap
}

func gpIDs(t *testing.T, s *MemoryStore, status string) []string {
	t.Helper()
	ids := []string{}
	for _, g := range fkMust[[]Memory](t)(s.GapList(context.Background(), status, 50)) {
		ids = append(ids, g.ID)
	}
	return ids
}

func gpStatus(t *testing.T, s *MemoryStore) GapStatus {
	t.Helper()
	return fkMust[GapStatus](t)(s.GapStatus(context.Background()))
}

func gpLogged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logged
}

func TestAGapIsAMemoryOfItsOwn(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0)
	gap, isNew, err := s.GapOpen(ctx, gpQuestion, []string{"infra"}, nil)
	if err != nil || !isNew || gap.Source != GapSource || !reflect.DeepEqual(gap.Tags, []string{GapTag, "infra"}) {
		t.Fatalf("gap = %+v, %v, %v", gap, isNew, err)
	}
	hits := fkMust[[]MemoryWithScore](t)(s.Recall(ctx, gpQuestion, 1, RecallOpts{NoTouch: true}))
	if len(hits) != 1 || hits[0].ID != gap.ID {
		t.Fatalf("a search does not find that it is not known: %v", hits)
	}
	want := map[string]any{"id": gap.ID, "question": gpQuestion, "status": "open", "answered_by": nil,
		"opened_at": gap.CreatedAt, "resolved_at": nil, "asked": 1, "tags": []string{"infra"}}
	if got := GapReport(gap); !reflect.DeepEqual(got, want) {
		t.Errorf("report = %v", got)
	}
	if st := gpStatus(t, s); st.Open != 1 || st.Resolved != 0 || st.AutoResolve || st.Threshold != nil ||
		st.AutoOpen || st.Miss != nil || st.AutoOpened.Open+st.AutoOpened.Resolved != 0 {
		t.Errorf("status = %+v", st)
	}
}

func TestAskingAgainStoresNothing(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0)
	gap := gpAsk(t, s, gpQuestion)
	again, isNew, err := s.GapOpen(ctx, "  "+gpQuestion+" ", nil, nil)
	if n, _ := s.Count(ctx); err != nil || isNew || again.ID != gap.ID || n != 1 {
		t.Fatalf("again = %v, %v, %v; %d rows", again.ID, isNew, err, n)
	}
	if asked := GapReport(fkGet(t, s, gap.ID))["asked"]; asked != 2 {
		t.Errorf("asked = %v", asked)
	}
}

func TestWhatAGapRefuses(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0)
	gap, other := gpAsk(t, s, gpQuestion), gpAsk(t, s, "who owns the billing service")
	answer := fkRemember(t, s, gpAnswer, RememberOpts{})
	for _, bad := range []string{"", "   "} {
		if _, _, err := s.GapOpen(ctx, bad, nil, nil); !IsValidationError(err) {
			t.Errorf("GapOpen(%q) = %v", bad, err)
		}
	}
	if _, err := s.GapList(ctx, "closed", 50); !IsValidationError(err) {
		t.Errorf("status closed = %v", err)
	}
	if _, err := s.GapList(ctx, "open", -1); !IsValidationError(err) {
		t.Errorf("limit -1 = %v", err)
	}
	if _, err := s.GapResolve(ctx, answer.ID, answer.ID); !errors.Is(err, ErrNotFound) ||
		err.Error() != "no gap '"+answer.ID+"'" {
		t.Errorf("a memory resolved as a gap = %v", err)
	}
	if _, err := s.GapResolve(ctx, gap.ID, "nobody"); !errors.Is(err, ErrNotFound) ||
		err.Error() != "answer_id 'nobody' not found" {
		t.Errorf("an unknown answer = %v", err)
	}
	if _, err := s.GapResolve(ctx, gap.ID, other.ID); !IsValidationError(err) {
		t.Errorf("a gap as an answer = %v", err)
	}
	zero := 0.0
	if _, err := s.GapMatches(ctx, "x", &zero); !IsValidationError(err) {
		t.Errorf("threshold 0 = %v", err)
	}
	for _, bad := range []float64{-0.5, 1.5, math.NaN()} {
		if err := CheckGaps(StoreConfig{GapThreshold: bad}); !IsValidationError(err) {
			t.Errorf("gap_threshold %v = %v", bad, err)
		}
		if err := CheckGaps(StoreConfig{GapOnMiss: bad}); !IsValidationError(err) {
			t.Errorf("gap_on_miss %v = %v", bad, err)
		}
	}
	if err := CheckGaps(StoreConfig{GapThreshold: 1, GapOnMiss: 0.3}); err != nil {
		t.Error(err)
	}
	if st := gpStatus(t, s); st.Open != 2 {
		t.Errorf("status = %+v", st)
	}
}

func TestClosingAGapByHandAndReopening(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0)
	gap := gpAsk(t, s, gpQuestion)
	answer := fkRemember(t, s, gpAnswer, RememberOpts{})
	closed := fkMust[Memory](t)(s.GapResolve(ctx, gap.ID, answer.ID))
	report := GapReport(closed)
	if closed.SupersededBy != answer.ID || report["status"] != "resolved" || report["answered_by"] != answer.ID ||
		report["resolved_at"] == nil {
		t.Fatalf("closed = %v", report)
	}
	if open, done, all := gpIDs(t, s, "open"), gpIDs(t, s, "resolved"), gpIDs(t, s, "all"); len(open) != 0 ||
		!reflect.DeepEqual(done, []string{gap.ID}) || !reflect.DeepEqual(all, done) {
		t.Fatalf("open %v, resolved %v, all %v", open, done, all)
	}
	for _, h := range fkMust[[]MemoryWithScore](t)(s.Recall(ctx, gpQuestion, 5, RecallOpts{})) {
		if h.ID == gap.ID {
			t.Error("a closed gap is recalled")
		}
	}
	pointsBack := false
	for _, l := range fkGet(t, s, answer.ID).Links {
		pointsBack = pointsBack || (l.Rel == RelSupersedes && l.To == gap.ID)
	}
	if !pointsBack {
		t.Error("the answer does not point back at the question")
	}

	if ok, err := s.Restore(ctx, gap.ID); !ok || err != nil || !reflect.DeepEqual(gpIDs(t, s, "open"), []string{gap.ID}) {
		t.Fatalf("restore = %v, %v", ok, err)
	}
	fkMust[Memory](t)(s.GapResolve(ctx, gap.ID[:8], answer.ID[:8]))
	if ok, err := s.Forget(ctx, answer.ID); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if got := gpIDs(t, s, "open"); !reflect.DeepEqual(got, []string{gap.ID}) {
		t.Errorf("a forgotten answer does not reopen the gap: %v", got)
	}
}

func TestAClosedGapCanBeAskedAgain(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0)
	gap := gpAsk(t, s, gpQuestion)
	fkMust[Memory](t)(s.GapResolve(ctx, gap.ID, fkRemember(t, s, gpAnswer, RememberOpts{}).ID))
	second, isNew, err := s.GapOpen(ctx, gpQuestion, nil, nil)
	if err != nil || !isNew || second.ID == gap.ID {
		t.Fatalf("second = %v, %v, %v", second.ID, isNew, err)
	}
}

func TestNoGapClosesByItselfUnlessAsked(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0)
	gap := gpAsk(t, s, gpQuestion)
	fkRemember(t, s, gpAnswer, RememberOpts{})
	fkMust[[]Memory](t)(s.RememberMany(ctx, []RememberItem{{Text: gpAnswer + " still"}, {Text: gpOther}}, 16, "", false))
	if got := gpIDs(t, s, "open"); !reflect.DeepEqual(got, []string{gap.ID}) {
		t.Fatalf("open = %v", got)
	}
	found := fkMust[[]GapMatch](t)(s.GapMatches(ctx, gpAnswer, nil))
	if len(found) != 1 || found[0].Gap.ID != gap.ID || found[0].Similarity < 0.6 {
		t.Errorf("matches = %+v", found)
	}
	if none := fkMust[[]GapMatch](t)(s.GapMatches(ctx, gpOther, nil)); len(none) != 0 {
		t.Errorf("an unrelated text matches: %+v", none)
	}
}

func TestTheAnswerClosesTheGap(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0.6)
	gap, unrelated := gpAsk(t, s, gpQuestion), gpAsk(t, s, "who owns the billing service")
	fkRemember(t, s, gpOther, RememberOpts{})
	if st := gpStatus(t, s); st.Open != 2 {
		t.Fatalf("status = %+v", st)
	}
	answer := fkRemember(t, s, gpAnswer, RememberOpts{})
	if got := fkGet(t, s, gap.ID).SupersededBy; got != answer.ID {
		t.Fatalf("superseded_by = %q", got)
	}
	if got := gpIDs(t, s, "open"); !reflect.DeepEqual(got, []string{unrelated.ID}) {
		t.Errorf("open = %v", got)
	}
	closing := fkMust[[]JournalEntry](t)(s.Journal().Read(ReadOpts{Op: "supersede"}))
	if len(closing) != 1 || closing[0].ID != gap.ID || closing[0].Actor != GapActor || closing[0].Meta["new_id"] != answer.ID {
		t.Errorf("journal = %+v", closing)
	}
	if after := fkMust[[]JournalEntry](t)(s.Journal().Read(ReadOpts{Op: "remember"})); after[len(after)-1].Actor == GapActor {
		t.Error("the actor was not handed back")
	}
	st := gpStatus(t, s)
	if st.Open != 1 || st.Resolved != 1 || !st.AutoResolve || st.Threshold == nil || *st.Threshold != 0.6 || st.AutoOpen {
		t.Errorf("status = %+v", st)
	}
	// And a wrong closing is taken back like any other.
	if ok, err := s.Restore(ctx, gap.ID); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := s.Undo(ctx, s.Journal().Tail(1, ReadOpts{})[0]); !ok || err != nil {
		t.Errorf("undo = %v, %v", ok, err)
	}
}

func TestEveryWayOfStoringIsLookedAt(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0.6)
	first := gpAsk(t, s, gpQuestion)
	stored := fkMust[[]Memory](t)(s.RememberMany(ctx, []RememberItem{{Text: gpOther}, {Text: gpAnswer}}, 16, "", false))
	if got := fkGet(t, s, first.ID).SupersededBy; got != stored[1].ID {
		t.Errorf("remember_many: superseded_by = %q", got)
	}
	second := gpAsk(t, s, "what did the scribe write about the harbour ledger")
	entry, _, err := s.DiaryWrite(ctx, DiaryEntry{Agent: "scribe", Entry: "the scribe did write about the harbour ledger"})
	if err != nil {
		t.Fatal(err)
	}
	if got := fkGet(t, s, second.ID).SupersededBy; got != entry.ID {
		t.Errorf("diary: superseded_by = %q", got)
	}
	third := gpAsk(t, s, "the release notes are kept in which folder")
	fkMust[IngestResult](t)(s.Ingest(ctx, "# Releases\n\nthe release notes are kept in the folder which is docs\n",
		IngestOpts{Source: "text:releases"}))
	if fkGet(t, s, third.ID).SupersededBy == "" {
		t.Error("an ingested document closes nothing")
	}
}

func TestAGapDoesNotAnswerAGap(t *testing.T) {
	s := gpStore(t, 0.3)
	gap := gpAsk(t, s, gpQuestion)
	gpAsk(t, s, gpQuestion+" today")
	if st := gpStatus(t, s); st.Open != 2 || st.Resolved != 0 || fkGet(t, s, gap.ID).SupersededBy != "" {
		t.Errorf("status = %+v", st)
	}
}

func TestTheBestOfOneWriteAnswers(t *testing.T) {
	s := gpStore(t, 0.3)
	gap := gpAsk(t, s, gpQuestion)
	both := fkMust[[]Memory](t)(s.RememberMany(context.Background(),
		[]RememberItem{{Text: "the staging cluster is new"}, {Text: gpAnswer}}, 16, "", false))
	if got := fkGet(t, s, gap.ID).SupersededBy; got != both[1].ID {
		t.Errorf("superseded_by = %q, want the closer of %v", got, both)
	}
}

func TestAReadOnlyStoreClosesNoGap(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0.6)
	gap := gpAsk(t, s, gpQuestion)
	s.EnterReadOnly()
	if _, _, err := s.GapOpen(ctx, "another", nil, nil); !errors.Is(err, ErrReadOnly) {
		t.Errorf("GapOpen = %v", err)
	}
	if got := gpIDs(t, s, "open"); !reflect.DeepEqual(got, []string{gap.ID}) {
		t.Errorf("open = %v", got)
	}
	if found := fkMust[[]GapMatch](t)(s.GapMatches(ctx, gpAnswer, nil)); len(found) != 1 || found[0].Gap.ID != gap.ID {
		t.Errorf("matches = %+v", found)
	}
}

func TestWhatMayCloseAGap(t *testing.T) {
	ctx := context.Background()
	past := 1.0
	for name, tc := range map[string]struct {
		opts   RememberOpts
		closes bool
	}{
		"trusted":   {RememberOpts{Trust: TrustTrusted}, true},
		"reported":  {RememberOpts{Trust: TrustReported}, false},
		"untrusted": {RememberOpts{Trust: TrustUntrusted}, false},
		"expired":   {RememberOpts{ExpiresAt: &past}, false},
	} {
		s := gpStore(t, 0.6)
		gap := gpAsk(t, s, gpQuestion)
		fkRemember(t, s, gpAnswer, tc.opts)
		if closed := fkGet(t, s, gap.ID).SupersededBy != ""; closed != tc.closes {
			t.Errorf("%s: closed = %v", name, closed)
		}
	}

	s := gpStore(t, 0.3)
	gap := gpAsk(t, s, gpQuestion)
	fkMust[IngestResult](t)(s.Ingest(ctx, "# Page\n\n"+gpAnswer+".\n",
		IngestOpts{Source: "text:fetched-page", Trust: TrustUntrusted}))
	if got := gpIDs(t, s, "open"); !reflect.DeepEqual(got, []string{gap.ID}) {
		t.Errorf("an untrusted document closed the gap: %v", got)
	}

	// An answer in another scope is one the asker cannot read.
	s = gpStore(t, 0.6)
	gap = gpAsk(t, s, gpQuestion)
	mine := fkRemember(t, s, gpAnswer, RememberOpts{})
	theirs := mine
	theirs.ID, theirs.OwnerID = "11111111-2222-3333-4444-555555555555", "alice"
	if err := s.closeGaps(ctx, []Memory{theirs}, nil); err != nil || fkGet(t, s, gap.ID).SupersededBy != mine.ID {
		t.Errorf("scopes: %v, superseded_by %q", err, fkGet(t, s, gap.ID).SupersededBy)
	}
}

// The row is stored and journaled before gaps are looked at: an error there
// would have the caller store it again.
func TestAWriteIsNotFailedByClosingGaps(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	s, embedder := gpOpen(t, t.TempDir(), func(c *StoreConfig) { c.GapThreshold = 0.6 })
	gpAsk(t, s, "what did the scribe write about the harbour ledger")
	before := embedder.texts.Load()
	entry, _, err := s.DiaryWrite(ctx, DiaryEntry{Agent: "scribe", Entry: "the scribe did write about the harbour ledger"})
	if err != nil {
		t.Fatal(err)
	}
	if got := embedder.texts.Load(); got != before+1 {
		t.Errorf("%d texts embedded for one row", got-before)
	}
	if done := fkMust[[]Memory](t)(s.GapList(ctx, "resolved", 50)); len(done) != 1 || done[0].SupersededBy != entry.ID {
		t.Errorf("resolved = %+v", done)
	}

	// A closing that fails: the answer names a row that is not there.
	logged := gpLogged(t)
	gap := gpAsk(t, s, gpQuestion)
	ghost := fkRemember(t, s, gpAnswer+" indeed", RememberOpts{Trust: TrustReported})
	vec := fkMust[map[string][]float32](t)(s.storedVectors(ctx, []string{ghost.ID}))[ghost.ID]
	ghost.ID, ghost.Trust = "99999999-2222-3333-4444-555555555555", TrustTrusted
	s.gapsAnswered(ctx, []Memory{ghost}, [][]float32{vec})
	if got := gpIDs(t, s, "open"); !reflect.DeepEqual(got, []string{gap.ID}) ||
		!strings.Contains(logged.String(), "could not look for gaps") {
		t.Errorf("open = %v, logged %q", got, logged.String())
	}
}

func gpResolve(t *testing.T, s *MemoryStore, gap, answer Memory) {
	t.Helper()
	fkMust[Memory](t)(s.GapResolve(context.Background(), gap.ID, answer.ID))
}

func TestReplayOfGapsClosedByHand(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	s, embedder := gpOpen(t, t.TempDir(), nil)
	right := gpAsk(t, s, gpQuestion)
	fkRemember(t, s, gpOther, RememberOpts{})
	gpResolve(t, s, right, fkRemember(t, s, gpAnswer, RememberOpts{}))

	wrong := gpAsk(t, s, "who owns the billing service today")
	fkRemember(t, s, "the billing service today is slow, who knows why", RememberOpts{})
	gpResolve(t, s, wrong, fkRemember(t, s, "Dana is the owner", RememberOpts{}))

	earlier := gpAsk(t, s, "lunch on friday is what")
	lunch := fkMust[[]MemoryWithScore](t)(s.Recall(ctx, gpOther, 1, RecallOpts{}))[0].Memory
	gpResolve(t, s, earlier, lunch)

	reopened := gpAsk(t, s, "what is the harbour ledger")
	gpResolve(t, s, reopened, fkRemember(t, s, "the harbour ledger is a book", RememberOpts{}))
	if ok, err := s.Restore(ctx, reopened.ID); !ok || err != nil {
		t.Fatal(ok, err)
	}

	before := embedder.texts.Load()
	at := func(threshold float64) GapReplayReport {
		return fkMust[GapReplayReport](t)(s.GapReplay(ctx, &threshold, 0))
	}
	half := 0.5
	if got, want := at(0.6), (GapReplayReport{Threshold: 0.6, Gaps: 2, Right: 1, Wrong: 1, AnsweredEarlier: 1,
		Precision: &half, Recall: &half}); !reflect.DeepEqual(got, want) {
		t.Errorf("replay = %+v", got)
	}
	if strict := at(0.99); strict.Missed != 2 || strict.Precision != nil {
		t.Errorf("replay at 0.99 = %+v", strict)
	}
	if own := fkMust[GapReplayReport](t)(s.GapReplay(ctx, nil, 0)); own.Threshold != GapThreshold {
		t.Errorf("threshold = %v", own.Threshold)
	}
	if late := fkMust[GapReplayReport](t)(s.GapReplay(ctx, &half, nowFloat()+1)); late.Gaps != 0 {
		t.Errorf("since the future = %+v", late)
	}
	if st := gpStatus(t, s); st.Resolved != 3 || embedder.texts.Load() != before {
		t.Errorf("a replay changed something: %+v, %d texts embedded", st, embedder.texts.Load()-before)
	}
}

func TestReplayLeavesOutWhatTheStoreClosed(t *testing.T) {
	s := gpStore(t, 0.6)
	gpAsk(t, s, gpQuestion)
	fkRemember(t, s, gpAnswer, RememberOpts{})
	if got := fkMust[GapReplayReport](t)(s.GapReplay(context.Background(), nil, 0)); got.Gaps != 0 || got.AnsweredEarlier != 0 {
		t.Errorf("replay = %+v", got)
	}
}

func TestAGapIsRedactedLikeAnyMemory(t *testing.T) {
	ctx := context.Background()
	s := pvOpen(t, t.TempDir(), "redact", nil)
	gap := gpAsk(t, s, "what is the phone of "+pvEmail)
	if strings.Contains(gap.Text, pvEmail) {
		t.Fatalf("stored %q", gap.Text)
	}
	again, isNew, err := s.GapOpen(ctx, "what is the phone of "+pvEmail, nil, nil)
	if err != nil || isNew || again.ID != gap.ID {
		t.Errorf("asked again: %v, %v, %v", again.ID, isNew, err)
	}
}

// A gap opened by itself when a recall finds nothing.

func gpMissing(t *testing.T, mod func(*StoreConfig)) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	s, _ := gpOpen(t, t.TempDir(), func(c *StoreConfig) {
		c.GapOnMiss = GapMiss
		if mod != nil {
			mod(c)
		}
	})
	return s
}

func gpTexts(t *testing.T, s *MemoryStore, status string) []string {
	t.Helper()
	texts := []string{}
	for _, g := range fkMust[[]Memory](t)(s.GapList(context.Background(), status, 500)) {
		texts = append(texts, g.Text)
	}
	return texts
}

func TestNoGapIsOpenedUnlessAskedFor(t *testing.T) {
	ctx := context.Background()
	s := gpStore(t, 0)
	fkRemember(t, s, gpOther, RememberOpts{})
	s.NoteRecall(ctx, gpQuestion, nil, false, false)
	fkMust[[]MemoryWithScore](t)(s.Recall(ctx, gpQuestion, 5, RecallOpts{}))
	if st := gpStatus(t, s); len(gpIDs(t, s, "all")) != 0 || st.AutoOpen || st.Miss != nil {
		t.Errorf("gaps %v, status %+v", gpIDs(t, s, "all"), st)
	}
}

func TestARecallThatShowsNothingCloseOpensAGap(t *testing.T) {
	ctx := context.Background()
	s := gpMissing(t, nil)
	far := fkRemember(t, s, gpOther, RememberOpts{})
	s.NoteRecall(ctx, gpQuestion, []string{far.ID}, false, false)
	gaps := fkMust[[]Memory](t)(s.GapList(ctx, "open", 50))
	if len(gaps) != 1 || gaps[0].Text != gpQuestion || !reflect.DeepEqual(gaps[0].Tags, []string{GapTag, GapAutoTag}) {
		t.Fatalf("gaps = %+v", gaps)
	}
	opening := fkMust[[]JournalEntry](t)(s.Journal().Read(ReadOpts{Op: "remember", MemoryID: gaps[0].ID}))
	if len(opening) != 1 || opening[0].Actor != GapActor {
		t.Errorf("the journal does not say the store opened it: %+v", opening)
	}
	st := gpStatus(t, s)
	if st.AutoOpened.Open != 1 || st.AutoOpened.Resolved != 0 || !st.AutoOpen || st.Miss == nil || *st.Miss != GapMiss {
		t.Errorf("status = %+v", st)
	}
	// Asking again is one gap asked twice.
	s.NoteRecall(ctx, gpQuestion, nil, false, false)
	if again := fkMust[[]Memory](t)(s.GapList(ctx, "open", 50)); len(again) != 1 || again[0].AccessCount != 1 {
		t.Errorf("asked again: %+v", again)
	}
}

func TestWhenNoGapIsOpened(t *testing.T) {
	ctx := context.Background()
	s := gpMissing(t, nil)
	both := fkMust[[]Memory](t)(s.RememberMany(ctx, []RememberItem{{Text: gpAnswer}, {Text: gpOther}}, 16, "", false))
	s.NoteRecall(ctx, gpQuestion, []string{both[1].ID, both[0].ID}, false, false)
	for _, query := range []string{"staging", "staging cluster", "   ", strings.Repeat("word ", 61)} {
		s.NoteRecall(ctx, query, nil, false, false)
	}
	s.NoteRecall(ctx, gpQuestion, nil, false, true)
	if got := gpTexts(t, s, "all"); len(got) != 0 {
		t.Errorf("gaps = %v", got)
	}
	if Narrowed(RecallOpts{Mode: ModeHybrid, NoTouch: true}) || !Narrowed(RecallOpts{Tag: "infra"}) ||
		!Narrowed(RecallOpts{MinImportance: 0.5}) || !Narrowed(RecallOpts{ExcludeTags: []string{"x"}}) ||
		!Narrowed(RecallOpts{IncludeExpired: true}) {
		t.Error("Narrowed")
	}

	// The answer was sixth: nobody reads that far.
	var far []string
	for n := range implicitTop {
		far = append(far, fkRemember(t, s, gpOther+" number "+string(rune('a'+n)), RememberOpts{}).ID)
	}
	s.NoteRecall(ctx, gpQuestion, append(far, both[0].ID), false, false)
	if got := gpTexts(t, s, "open"); !reflect.DeepEqual(got, []string{gpQuestion}) {
		t.Errorf("gaps = %v", got)
	}

	// A read-only store opens none.
	quiet := gpMissing(t, nil)
	quiet.EnterReadOnly()
	quiet.NoteRecall(ctx, gpQuestion, nil, false, false)
	if got := gpTexts(t, quiet, "all"); len(got) != 0 {
		t.Errorf("read-only: %v", got)
	}
}

func TestNoMoreThanSoManyGapsStayOpen(t *testing.T) {
	ctx := context.Background()
	was := gapMaxAutoOpen
	gapMaxAutoOpen = 2
	t.Cleanup(func() { gapMaxAutoOpen = was })
	s := gpMissing(t, nil)
	byHand := gpAsk(t, s, "who owns the billing service today")
	for _, n := range []string{"one", "two", "three", "four"} {
		s.NoteRecall(ctx, "what is the answer to riddle number "+n, nil, false, false)
	}
	if st := gpStatus(t, s); st.AutoOpened.Open != 2 || st.Open != 3 {
		t.Fatalf("status = %+v", st)
	}
	var auto Memory
	for _, g := range fkMust[[]Memory](t)(s.GapList(ctx, "open", 50)) {
		if contains(g.Tags, GapAutoTag) {
			auto = g
		}
	}
	gpResolve(t, s, auto, fkRemember(t, s, "riddle zero has an answer and it is seven", RememberOpts{}))
	s.NoteRecall(ctx, "what is the answer to riddle number nine", nil, false, false)
	if st := gpStatus(t, s); st.AutoOpened.Open != 2 || st.AutoOpened.Resolved != 1 || fkGet(t, s, byHand.ID).SupersededBy != "" {
		t.Errorf("status = %+v", st)
	}
}

func TestAFailureToOpenAGapDoesNotReachTheRecall(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	s, embedder := gpOpen(t, t.TempDir(), func(c *StoreConfig) { c.GapOnMiss = GapMiss })
	far := fkRemember(t, s, gpOther, RememberOpts{})
	logged := gpLogged(t)
	embedder.fail.Store(true)
	s.NoteRecall(ctx, gpQuestion, []string{far.ID}, false, false)
	embedder.fail.Store(false)
	if got := gpTexts(t, s, "all"); len(got) != 0 || !strings.Contains(logged.String(), "could not open a gap") {
		t.Errorf("gaps = %v, logged %q", got, logged.String())
	}
}

func TestAGapOpenedAndClosedWithNobodySayingSo(t *testing.T) {
	ctx := context.Background()
	s := gpMissing(t, func(c *StoreConfig) { c.GapThreshold = 0.6 })
	far := fkRemember(t, s, gpOther, RememberOpts{})
	hits := []MemoryWithScore{{Memory: far}}
	s.NoteRecalled(ctx, gpQuestion, hits, RecallOpts{NoTouch: true})
	s.NoteRecalled(ctx, gpQuestion, hits, RecallOpts{Tag: "infra"})
	if got := gpTexts(t, s, "all"); len(got) != 0 {
		t.Fatalf("a silent or narrowed read opened %v", got)
	}
	s.NoteRecalled(ctx, gpQuestion, hits, RecallOpts{})
	gaps := gpIDs(t, s, "open")
	if len(gaps) != 1 {
		t.Fatalf("gaps = %v", gaps)
	}
	answer := fkRemember(t, s, gpAnswer, RememberOpts{})
	if st := gpStatus(t, s); fkGet(t, s, gaps[0]).SupersededBy != answer.ID || st.AutoOpened.Open != 0 || st.AutoOpened.Resolved != 1 {
		t.Errorf("status = %+v", st)
	}

	// A pack that was narrowed, and a task, open nothing; a plain pack does.
	pack := PackResult{Items: []PackedMemory{{Memory: far}}}
	s.NotePacked(ctx, "which team maintains the payment gateway", pack, PackOpts{Source: "docs"})
	s.NotePackedTask(ctx, "which team maintains the payment gateway", pack, true)
	if got := gpIDs(t, s, "open"); len(got) != 0 {
		t.Fatalf("open = %v", got)
	}
	s.NotePacked(ctx, "which team maintains the payment gateway", pack, PackOpts{})
	if got := gpIDs(t, s, "open"); len(got) != 1 {
		t.Errorf("open = %v", got)
	}
}
