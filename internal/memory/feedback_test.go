package memory

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Feedback on recalled memories, and what listens to it.

const fbDay = 86_400.0

func fbNear(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func fbRemember(t *testing.T, s *MemoryStore, texts ...string) []Memory {
	t.Helper()
	out := make([]Memory, len(texts))
	for i, text := range texts {
		m, _, _, err := s.Remember(context.Background(), text, RememberOpts{})
		if err != nil {
			t.Fatal(err)
		}
		out[i] = m
	}
	return out
}

func fbRate(t *testing.T, s *MemoryStore, signal FeedbackSignal, ids ...string) []Memory {
	t.Helper()
	rated, err := s.Feedback(context.Background(), ids, signal, FeedbackOpts{})
	if err != nil {
		t.Fatal(err)
	}
	return rated
}

func fbGet(t *testing.T, s *MemoryStore, id string) Memory {
	t.Helper()
	m, err := s.GetByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// fbAge makes the evidence on a memory days older, as if the clock had moved.
func fbAge(t *testing.T, s *MemoryStore, id string, days float64) {
	t.Helper()
	m := fbGet(t, s, id)
	m.FbAt -= days * fbDay
	if _, err := s.writeFeedback(context.Background(), []Memory{m}); err != nil {
		t.Fatal(err)
	}
}

type fbRank struct {
	id    string
	score float32
}

func fbRanked(t *testing.T, s *MemoryStore, query string, opts RecallOpts) []fbRank {
	t.Helper()
	opts.NoTouch = true
	hits, err := s.Recall(context.Background(), query, 12, opts)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]fbRank, len(hits))
	for i, h := range hits {
		out[i] = fbRank{h.ID, h.Score}
	}
	return out
}

func fbSame(a, b []fbRank) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestNoFeedbackIsNeutral(t *testing.T) {
	s := newTestStore(t)
	m := fbRemember(t, s, "never rated")[0]
	if got := fbGet(t, s, m.ID).Utility(); got != 0.5 {
		t.Fatalf("utility = %v", got)
	}
	// A row written before the fields existed has none of them.
	meta := MemoryToMetadata(m)
	for _, key := range []string{"fb_pos", "fb_neg", "fb_at"} {
		if _, has := meta[key]; has {
			t.Errorf("an unrated row carries %s", key)
		}
	}
	// So does an archive row of an older version.
	old := m.ToDict()
	for _, key := range []string{"fb_pos", "fb_neg", "fb_at"} {
		delete(old, key)
	}
	if got := MemoryFromDict(old).Utility(); got != 0.5 {
		t.Errorf("utility of an old archive row = %v", got)
	}
	st, err := s.FeedbackStatus(context.Background())
	if err != nil || st.Rated != 0 || st.MeanUtility != nil {
		t.Fatalf("status = %+v, %v", st, err)
	}
}

func TestFeedbackSurvivesExportAndImport(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	m := fbRemember(t, s, "from an older version")[0]
	fbRate(t, s, FeedbackHelpful, m.ID)
	path := filepath.Join(t.TempDir(), "a.ahkai")
	if _, err := s.Export(ctx, path, ExportOpts{}); err != nil {
		t.Fatal(err)
	}
	other := newTestStore(t)
	if _, err := other.Import(ctx, path, ImportOpts{}); err != nil {
		t.Fatal(err)
	}
	if got := fbGet(t, other, m.ID).FbPos; got != 1 {
		t.Fatalf("fb_pos after import = %v", got)
	}
}

func TestOneFeedbackSignal(t *testing.T) {
	s := newTestStore(t)
	mems := fbRemember(t, s, "one", "two", "three")
	for i, c := range []struct {
		signal  FeedbackSignal
		utility float64
	}{{FeedbackHelpful, 2.0 / 3}, {FeedbackUnhelpful, 1.0 / 3}, {FeedbackWrong, 1.0 / 5}} {
		rated := fbRate(t, s, c.signal, mems[i].ID)
		if len(rated) != 1 || !fbNear(rated[0].Utility(), c.utility) {
			t.Errorf("%s: returned %+v", c.signal, rated)
		}
		if got := fbGet(t, s, mems[i].ID).Utility(); !fbNear(got, c.utility) {
			t.Errorf("%s: stored utility %v, want %v", c.signal, got, c.utility)
		}
	}
}

func TestFeedbackEvidenceFades(t *testing.T) {
	s := newTestStore(t)
	m := fbRemember(t, s, "fades")[0]
	fbRate(t, s, FeedbackHelpful, m.ID)
	fbAge(t, s, m.ID, FeedbackHalfLifeDays)
	before := nowFloat()
	rated := fbRate(t, s, FeedbackUnhelpful, m.ID)[0]
	if math.Abs(rated.FbPos-0.5) > 1e-4 || !fbNear(rated.FbNeg, 1) {
		t.Fatalf("pos, neg = %v, %v", rated.FbPos, rated.FbNeg)
	}
	if rated.FbAt < before || rated.FbAt > nowFloat() {
		t.Fatalf("fb_at = %v, not now", rated.FbAt)
	}
}

func TestFeedbackEvidenceIsCappedAndCanBeTurnedAround(t *testing.T) {
	s := newTestStore(t)
	m := fbRemember(t, s, "argued about")[0]
	var rated Memory
	for i := 0; i < 30; i++ {
		rated = fbRate(t, s, FeedbackWrong, m.ID)[0]
		if rated.FbPos+rated.FbNeg > FeedbackEvidenceCap+1e-9 {
			t.Fatalf("evidence %v is over the cap", rated.FbPos+rated.FbNeg)
		}
	}
	if math.Abs(rated.Utility()-1.0/22) > 1e-4 {
		t.Fatalf("utility = %v, want 1/22", rated.Utility())
	}
	needed := 0
	for rated.Utility() < 0.5 {
		rated = fbRate(t, s, FeedbackHelpful, m.ID)[0]
		needed++
	}
	if needed > 20 {
		t.Fatalf("%d helpful signals to turn it around", needed)
	}
}

func TestFeedbackWeightIsClamped(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	m := fbRemember(t, s, "weighed")[0]
	for _, weight := range []float64{50, -3} {
		rated, err := s.Feedback(ctx, []string{m.ID}, FeedbackHelpful, FeedbackOpts{Weight: &weight})
		if err != nil || math.Abs(rated[0].FbPos-1) > 1e-6 {
			t.Fatalf("weight %v: %+v, %v", weight, rated, err)
		}
	}
}

func TestBadFeedbackIsRefused(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	nan := math.NaN()
	many := make([]string, FeedbackMaxIDs+1)
	for i := range many {
		many[i] = strconv.Itoa(i)
	}
	for name, call := range map[string]func() ([]Memory, error){
		"signal": func() ([]Memory, error) { return s.Feedback(ctx, []string{"x"}, "great", FeedbackOpts{}) },
		"weight": func() ([]Memory, error) {
			return s.Feedback(ctx, []string{"x"}, FeedbackHelpful, FeedbackOpts{Weight: &nan})
		},
		"too many": func() ([]Memory, error) { return s.Feedback(ctx, many, FeedbackHelpful, FeedbackOpts{}) },
	} {
		if _, err := call(); !IsValidationError(err) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestFeedbackLeavesUnknownIDsOut(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	m := fbRemember(t, s, "known")[0]
	rated := fbRate(t, s, FeedbackHelpful, "nobody", m.ID, m.ID)
	if len(rated) != 1 || rated[0].ID != m.ID {
		t.Fatalf("rated = %+v", rated)
	}
	if got := fbGet(t, s, m.ID).FbPos; got != 1 {
		t.Fatalf("a repeated id counted twice: fb_pos = %v", got)
	}
	for _, ids := range [][]string{{"nobody"}, {}, nil} {
		if rated, err := s.Feedback(ctx, ids, FeedbackHelpful, FeedbackOpts{}); err != nil || len(rated) != 0 {
			t.Errorf("%v: %+v, %v", ids, rated, err)
		}
	}
}

func TestReadOnlyStoreTakesNoFeedback(t *testing.T) {
	s := newTestStore(t)
	m := fbRemember(t, s, "read only")[0]
	s.EnterReadOnly()
	if _, err := s.Feedback(context.Background(), []string{m.ID}, FeedbackHelpful, FeedbackOpts{}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("err = %v", err)
	}
}

// fbCountingBackend notes which calls reach the collection.
type fbCountingBackend struct {
	vector.Backend
	calls []string
}

func (b *fbCountingBackend) Get(ctx context.Context, ids []string) ([]vector.Item, error) {
	b.calls = append(b.calls, "get")
	return b.Backend.Get(ctx, ids)
}

func (b *fbCountingBackend) All(ctx context.Context) ([]vector.Item, error) {
	b.calls = append(b.calls, "all")
	return b.Backend.All(ctx)
}

func (b *fbCountingBackend) Add(ctx context.Context, items []vector.Item) error {
	b.calls = append(b.calls, "add")
	return b.Backend.Add(ctx, items)
}

func (b *fbCountingBackend) Query(ctx context.Context, emb []float32, k int) ([]vector.Hit, error) {
	b.calls = append(b.calls, "query")
	return b.Backend.Query(ctx, emb, k)
}

func (b *fbCountingBackend) UpdateMetadata(ctx context.Context, id string, meta map[string]string) error {
	b.calls = append(b.calls, "update_one")
	return b.Backend.UpdateMetadata(ctx, id, meta)
}

func (b *fbCountingBackend) UpdateMetadataMany(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	b.calls = append(b.calls, "update")
	return b.Backend.UpdateMetadataMany(ctx, patches)
}

func TestFeedbackIsOneReadAndOneWriteWithoutEmbedding(t *testing.T) {
	calls := 0
	s := newStoreWithEmbedder(t, countingEmbedder{dim: 16, calls: &calls})
	texts := make([]string, FeedbackMaxIDs)
	for i := range texts {
		texts[i] = "memory " + strconv.Itoa(i)
	}
	ids := make([]string, len(texts))
	for i, m := range fbRemember(t, s, texts...) {
		ids[i] = m.ID
	}
	counting := &fbCountingBackend{Backend: s.backend}
	s.backend = counting
	embedded := calls
	if rated := fbRate(t, s, FeedbackHelpful, ids...); len(rated) != FeedbackMaxIDs {
		t.Fatalf("rated %d", len(rated))
	}
	if got := strings.Join(counting.calls, ","); got != "get,update" {
		t.Errorf("calls = %s", got)
	}
	if calls != embedded {
		t.Errorf("feedback embedded %d texts", calls-embedded)
	}
}

func fbCorpus(t *testing.T, s *MemoryStore) []Memory {
	t.Helper()
	texts := make([]string, 12)
	for i := range texts {
		texts[i] = "deploy step " + strconv.Itoa(i) + " of the release"
	}
	mems := fbRemember(t, s, texts...)
	if err := s.Link(context.Background(), mems[0].ID, mems[3].ID, "related"); err != nil {
		t.Fatal(err)
	}
	return mems
}

func fbIDs(mems []Memory) []string {
	ids := make([]string, len(mems))
	for i, m := range mems {
		ids[i] = m.ID
	}
	return ids
}

func TestAtWeightZeroFeedbackChangesNothing(t *testing.T) {
	for _, fusion := range []FusionMode{FusionWeighted, FusionRRF} {
		t.Run(string(fusion), func(t *testing.T) {
			s := newTestStore(t)
			mems := fbCorpus(t, s)
			opts := RecallOpts{Mode: ModeHybrid, Fusion: fusion}
			before := fbRanked(t, s, "deploy release", opts)
			fbRate(t, s, FeedbackHelpful, fbIDs(mems[:4])...)
			fbRate(t, s, FeedbackWrong, fbIDs(mems[8:])...)
			if got := fbRanked(t, s, "deploy release", opts); !fbSame(got, before) {
				t.Errorf("the default ranking moved:\n%v\n%v", before, got)
			}
			opts.Weights = DefaultWeights() // Utility is 0
			if got := fbRanked(t, s, "deploy release", opts); !fbSame(got, before) {
				t.Errorf("ranking moved at utility 0:\n%v\n%v", before, got)
			}
		})
	}
}

func TestWithoutFeedbackTheWeightChangesNothing(t *testing.T) {
	for _, fusion := range []FusionMode{FusionWeighted, FusionRRF} {
		t.Run(string(fusion), func(t *testing.T) {
			s := newTestStore(t)
			fbCorpus(t, s)
			opts := RecallOpts{Mode: ModeHybrid, Fusion: fusion}
			plain := fbRanked(t, s, "deploy release", opts)
			opts.Weights = DefaultWeights()
			opts.Weights.Utility = 0.5
			if got := fbRanked(t, s, "deploy release", opts); !fbSame(got, plain) {
				t.Errorf("the weight alone moved the ranking:\n%v\n%v", plain, got)
			}
		})
	}
}

func TestFeedbackBreaksATie(t *testing.T) {
	for _, fusion := range []FusionMode{FusionWeighted, FusionRRF} {
		t.Run(string(fusion), func(t *testing.T) {
			s := newTestStore(t)
			twins := fbRemember(t, s, "the same text", "the same text", "the same text", "the same text")
			good, bad, worst := twins[2].ID, twins[0].ID, twins[1].ID
			fbRate(t, s, FeedbackHelpful, good)
			fbRate(t, s, FeedbackUnhelpful, bad)
			fbRate(t, s, FeedbackWrong, worst)
			// Same cosine, lexical, recency and importance: only the feedback differs.
			w := DefaultWeights()
			w.Cosine, w.Lexical, w.Recency, w.Importance, w.Utility = 1, 0, 0, 0, 5
			got := fbRanked(t, s, "the same text", RecallOpts{Mode: ModeHybrid, Fusion: fusion, Weights: w})
			if len(got) != 4 || got[0].id != good || got[2].id != bad || got[3].id != worst {
				t.Fatalf("order = %v (good %s, bad %s, worst %s)", got, good, bad, worst)
			}
		})
	}
}

// At 0.05, feedback does not make up for a cosine lead of 0.10 / 0.55.
func TestTheFeedbackSwingIsBounded(t *testing.T) {
	lead := float32(0.10/0.55 + 0.01)
	ahead := Memory{ID: "ahead", Text: "ahead", Type: Semantic, CreatedAt: 1, FbNeg: FeedbackEvidenceCap, FbAt: 1}
	behind := Memory{ID: "behind", Text: "behind", Type: Semantic, CreatedAt: 1, FbPos: FeedbackEvidenceCap, FbAt: 1}
	w := DefaultWeights()
	w.Utility = 0.05
	s := newTestStore(t)
	ranked := s.scoreWeighted("query", []cand{{mem: ahead, cosine: 0.9}, {mem: behind, cosine: 0.9 - lead}},
		[]float32{0, 0}, w, "", true, nil, nil, nowFloat())
	if len(ranked) != 2 || ranked[0].mem.ID != "ahead" {
		t.Fatalf("feedback overturned the lead: %+v", ranked)
	}
}

func TestExplainSaysWhatFeedbackDid(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	m := fbRemember(t, s, "explained")[0]
	fbRate(t, s, FeedbackHelpful, m.ID)
	w := DefaultWeights()
	w.Utility = 0.05
	hits, err := s.Recall(ctx, "explained", 5, RecallOpts{Mode: ModeHybrid, Explain: true, Weights: w})
	if err != nil || len(hits) != 1 {
		t.Fatalf("%+v, %v", hits, err)
	}
	why := hits[0].Explain
	if u, _ := why["utility"].(float64); math.Abs(u-2.0/3) > 1e-4 {
		t.Errorf("explain utility = %v", why["utility"])
	}
	if wm, _ := why["weights"].(map[string]any); wm["utility"] != 0.05 {
		t.Errorf("explain weights = %v", why["weights"])
	}
	hits, err = s.Recall(ctx, "explained", 5, RecallOpts{Mode: ModeHybrid, Fusion: FusionRRF, Explain: true, Weights: w})
	if err != nil || len(hits) != 1 {
		t.Fatalf("%+v, %v", hits, err)
	}
	signals, _ := hits[0].Explain["signals"].(map[string]any)
	part, _ := signals["utility"].(map[string]any)
	if c, _ := part["contribution"].(float64); c <= 0 {
		t.Errorf("rrf explain = %v", hits[0].Explain)
	}
}

func TestAutoContextTakesTheWeights(t *testing.T) {
	s := newTestStore(t)
	twins := fbRemember(t, s, "release notes go out on friday", "release notes go out on friday")
	for i, liked := range twins {
		// Whichever is liked comes first, so it is not the order they were written in.
		fbRate(t, s, FeedbackHelpful, liked.ID)
		w := DefaultWeights()
		w.Utility = 0.5
		pack, err := s.AutoContextPack(context.Background(), "release notes", AutoContextOpts{TokenBudget: 800, Weights: w})
		if err != nil || len(pack.Items) == 0 {
			t.Fatalf("%+v, %v", pack, err)
		}
		if pack.Items[0].Memory.ID != liked.ID {
			t.Errorf("round %d: first is %s, want %s", i, pack.Items[0].Memory.ID, liked.ID)
		}
		fbRate(t, s, FeedbackWrong, liked.ID)
	}
}

func TestFeedbackJournalAndUndo(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	m := fbRemember(t, s, "the first text")[0]
	second := "the second text"
	if _, err := s.Edit(ctx, m.ID, EditOpts{Text: &second}); err != nil {
		t.Fatal(err)
	}
	edit := s.Journal().Tail(1, ReadOpts{})[0]
	fbRate(t, s, FeedbackHelpful, m.ID)
	if _, err := s.Feedback(ctx, []string{m.ID}, FeedbackWrong, FeedbackOpts{Query: "what was asked"}); err != nil {
		t.Fatal(err)
	}
	entry := s.Journal().Tail(1, ReadOpts{})[0]
	if entry.Op != "feedback" || entry.Before != nil || entry.After != nil {
		t.Fatalf("entry = %+v", entry)
	}
	delta, _ := entry.Meta["delta"].(map[string]any)
	if neg, _ := delta["neg"].(float64); entry.Meta["signal"] != "wrong" || !fbNear(neg, 3) {
		t.Fatalf("meta = %v", entry.Meta)
	}
	// The question is kept only by a store opened to keep it.
	if raw, _ := os.ReadFile(s.Journal().Path); strings.Contains(string(raw), "asked") {
		t.Fatal("the question was written to the journal")
	}

	if ok, err := s.Undo(ctx, entry); !ok || err != nil {
		t.Fatalf("undo = %v, %v", ok, err)
	}
	left := fbGet(t, s, m.ID)
	if math.Abs(left.FbPos-1) > 1e-6 || math.Abs(left.FbNeg) > 1e-6 {
		t.Fatalf("after undo: pos %v, neg %v", left.FbPos, left.FbNeg)
	}
	if ok, _ := s.Undo(ctx, entry); ok {
		t.Fatal("the same signal was taken back twice")
	}

	// Feedback is not a reason to refuse undoing the edit, nor is it lost by it.
	if ok, err := s.Undo(ctx, edit); !ok || err != nil {
		t.Fatalf("undo of the edit = %v, %v", ok, err)
	}
	back := fbGet(t, s, m.ID)
	if back.Text != "the first text" || math.Abs(back.FbPos-1) > 1e-6 {
		t.Fatalf("after undoing the edit: %q, fb_pos %v", back.Text, back.FbPos)
	}
}

func TestFeedbackQueryIsKeptWhenAskedTo(t *testing.T) {
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := DefaultStoreConfig(dir, "test")
	cfg.FeedbackLogQueries = true
	s := NewMemoryStore(backend, &stubEmbedder{dim: 16}, cfg)
	m := fbRemember(t, s, "asked about")[0]
	if _, err := s.Feedback(context.Background(), []string{m.ID}, FeedbackHelpful,
		FeedbackOpts{Query: "what was asked", Via: "implicit:opened"}); err != nil {
		t.Fatal(err)
	}
	meta := s.Journal().Tail(1, ReadOpts{})[0].Meta
	if meta["query"] != "what was asked" || meta["via"] != "implicit:opened" || meta["weight"] != 1.0 {
		t.Fatalf("meta = %v", meta)
	}
}

func TestUndoTakesBackWhatIsLeftOfFeedback(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	m := fbRemember(t, s, "fades")[0]
	fbRate(t, s, FeedbackHelpful, m.ID)
	first := s.Journal().Tail(1, ReadOpts{})[0]
	// The first signal, a half-life ago.
	fbAge(t, s, m.ID, FeedbackHalfLifeDays)
	first.TS -= FeedbackHalfLifeDays * fbDay
	fbRate(t, s, FeedbackHelpful, m.ID)
	if ok, err := s.Undo(ctx, first); !ok || err != nil {
		t.Fatalf("undo = %v, %v", ok, err)
	}
	if got := fbGet(t, s, m.ID).FbPos; math.Abs(got-1) > 1e-4 {
		t.Fatalf("fb_pos = %v, want what the second signal gave", got)
	}
}

func TestTheChangeFeedReportsASignal(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	m := fbRemember(t, s, "watched")[0]
	head, err := s.Changes(0, 10, "ids")
	if err != nil {
		t.Fatal(err)
	}
	fbRate(t, s, FeedbackHelpful, m.ID)
	if ok, err := s.Undo(ctx, s.Journal().Tail(1, ReadOpts{})[0]); !ok || err != nil {
		t.Fatalf("undo = %v, %v", ok, err)
	}
	page, err := s.Changes(head.Head, 10, "ids")
	if err != nil || len(page.Changes) != 2 {
		t.Fatalf("%+v, %v", page, err)
	}
	for _, c := range page.Changes {
		if c.Kind != ChangeSignal || c.ID != m.ID {
			t.Errorf("change = %+v", c)
		}
	}
}

func TestHostileFeedbackValuesInAnArchiveAreRefused(t *testing.T) {
	s := newTestStore(t)
	m := fbRemember(t, s, "exported")[0]
	meta := m.ToDict()
	meta["fb_neg"] = -2.0
	path := writeImportRows(t, []map[string]any{{"id": m.ID, "text": m.Text, "meta": meta}}, 0)
	sum, err := newTestStore(t).Import(context.Background(), path, ImportOpts{})
	if err != nil || sum.Imported != 0 || len(sum.Errors) != 1 || !strings.Contains(sum.Errors[0].Msg, "fb_neg") {
		t.Fatalf("%+v, %v", sum, err)
	}
}

func TestFeedbackStatusAndStats(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	mems := fbRemember(t, s, "rated", "not rated")
	fbRate(t, s, FeedbackWrong, mems[0].ID)
	st, err := s.FeedbackStatus(ctx)
	if err != nil || st.Rated != 1 || st.MeanUtility == nil || *st.MeanUtility != 0.2 {
		t.Fatalf("status = %+v, %v", st, err)
	}
	stats, err := s.Stats(ctx)
	if got, _ := stats["feedback"].(FeedbackStatus); err != nil || got.Rated != 1 || *got.MeanUtility != 0.2 {
		t.Fatalf("stats feedback = %+v, %v", stats["feedback"], err)
	}
	report := FeedbackReport([]string{mems[0].ID, "nobody", "nobody"}, []Memory{fbGet(t, s, mems[0].ID)}, FeedbackWrong)
	if unknown, _ := report["unknown"].([]string); len(unknown) != 1 || unknown[0] != "nobody" ||
		!strings.Contains(report["hint"].(string), "supersede") {
		t.Fatalf("report = %v", report)
	}
}
