package memory

import (
	"context"
	"fmt"
	"math"
	"strconv"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Whether a recalled memory helped.
//
// access_count says how often a memory was returned, not whether it was of
// any use. An agent that has used what it recalled can say so here. The
// evidence is kept on the memory as two weights that fade (FbPos, FbNeg, as of
// FbAt), and Memory.Utility is what they come to. Nothing ranks by it unless a
// weight is set (HybridWeights.Utility, decay.Engine.UtilityWeight).

// FeedbackSignal is what is said about a memory.
type FeedbackSignal string

const (
	FeedbackHelpful   FeedbackSignal = "helpful"
	FeedbackUnhelpful FeedbackSignal = "unhelpful"
	FeedbackWrong     FeedbackSignal = "wrong"

	// FeedbackHalfLifeDays is how long evidence takes to count for half.
	FeedbackHalfLifeDays = 90.0
	// FeedbackEvidenceCap is all the evidence a memory can hold, so that a
	// bounded number of opposite signals turns any verdict around, a mistaken
	// or hostile one included.
	FeedbackEvidenceCap = 20.0
	// FeedbackMaxIDs is how many memories one call may rate.
	FeedbackMaxIDs = 50
	// feedbackWrongFactor is how many times an "unhelpful" a "wrong" counts.
	feedbackWrongFactor = 3.0

	feedbackWrongHint = "A wrong memory is still there: supersede it with a corrected one, " +
		"or forget it."
)

// FeedbackSignals are the accepted signals.
var FeedbackSignals = []string{string(FeedbackHelpful), string(FeedbackUnhelpful), string(FeedbackWrong)}

// FeedbackOpts are the optional parts of MemoryStore.Feedback.
type FeedbackOpts struct {
	// Weight (0 to 1) makes the signal count for less; nil = 1. Out-of-range
	// values are clamped.
	Weight *float64
	// Query is what was asked when the memories were recalled. It is kept, in
	// the journal, only by a store opened with FeedbackLogQueries: a question
	// can hold anything.
	Query string
	// Via says where a signal nobody gave outright came from ("implicit:opened",
	// …); it is noted in the journal.
	Via string
}

// feedbackFade is what is left of evidence after seconds.
func feedbackFade(seconds float64) float64 {
	return math.Exp(-math.Ln2 * math.Max(0, seconds) / 86_400.0 / FeedbackHalfLifeDays)
}

// Feedback records that memories were helpful, unhelpful or wrong, and returns
// them as they are now. Unknown ids are left out.
//
// "wrong" counts three times as much as "unhelpful". Earlier evidence fades
// with a half-life of 90 days, and a memory holds no more than 20 signals'
// worth. Nothing is removed by feedback alone.
func (s *MemoryStore) Feedback(ctx context.Context, ids []string, signal FeedbackSignal, opts FeedbackOpts) ([]Memory, error) {
	if err := s.refuseIfReadOnly(); err != nil {
		return nil, err
	}
	if err := validateChoice(string(signal), FeedbackSignals, "signal"); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) > FeedbackMaxIDs {
		return nil, validationErrorf("at most %d memories per call, not %d", FeedbackMaxIDs, len(unique))
	}
	weight := 1.0
	if opts.Weight != nil {
		weight = *opts.Weight
	}
	if math.IsNaN(weight) || math.IsInf(weight, 0) {
		return nil, validationErrorf("weight must be a number")
	}
	weight = math.Min(math.Max(weight, 0), 1)
	added := weight
	if signal == FeedbackWrong {
		added *= feedbackWrongFactor
	}
	rows, err := s.GetMany(ctx, unique)
	if err != nil || len(rows) == 0 {
		return []Memory{}, err
	}

	now := nowFloat()
	deltas := make([]map[string]any, len(rows))
	for i := range rows {
		m := &rows[i]
		faded := 1.0
		if m.FbAt != 0 {
			faded = feedbackFade(now - m.FbAt)
		}
		oldPos, oldNeg := m.FbPos*faded, m.FbNeg*faded
		pos, neg := oldPos, oldNeg
		if signal == FeedbackHelpful {
			pos += added
		} else {
			neg += added
		}
		scale := 1.0
		if pos+neg > 0 {
			scale = math.Min(1, FeedbackEvidenceCap/(pos+neg))
		}
		m.FbPos, m.FbNeg, m.FbAt = pos*scale, neg*scale, now
		deltas[i] = map[string]any{"pos": m.FbPos - oldPos, "neg": m.FbNeg - oldNeg}
	}
	ctx, done, err := s.whole(ctx)
	if err != nil {
		return []Memory{}, err
	}
	defer done()
	written, err := s.writeFeedback(ctx, rows)

	meta := map[string]any{"signal": string(signal), "weight": weight}
	if opts.Via != "" {
		meta["via"] = opts.Via
	}
	if opts.Query != "" && s.cfg.FeedbackLogQueries {
		// Redacted first, so a redacting store never writes the value down.
		meta["query"] = s.RedactText(opts.Query)
	}
	for i, m := range rows[:written] {
		entry := make(map[string]any, len(meta)+1)
		for k, v := range meta {
			entry[k] = v
		}
		entry["delta"] = deltas[i]
		s.journalEntry("feedback", m.ID, nil, nil, entry)
	}
	return rows[:written], err
}

// writeFeedback stores the evidence of mems, and nothing else of them: one
// write, no embedding. Returns how many were written.
func (s *MemoryStore) writeFeedback(ctx context.Context, mems []Memory) (int, error) {
	patches := make([]vector.MetadataPatch, len(mems))
	for i, m := range mems {
		// Written out even when zero: a patch only adds to a row's metadata, so
		// leaving a key out would keep its old value.
		patches[i] = vector.MetadataPatch{ID: m.ID, Meta: map[string]string{
			"fb_pos": strconv.FormatFloat(m.FbPos, 'f', -1, 64),
			"fb_neg": strconv.FormatFloat(m.FbNeg, 'f', -1, 64),
			"fb_at":  fmt.Sprintf("%f", m.FbAt),
		}}
	}
	return s.backend.UpdateMetadataMany(ctx, patches)
}

// undoFeedback takes one signal back: what is left of it, not what it once was.
func (s *MemoryStore) undoFeedback(ctx context.Context, e JournalEntry) (bool, error) {
	delta, ok := e.Meta["delta"].(map[string]any)
	if !ok {
		return false, nil
	}
	mems, err := s.GetMany(ctx, []string{e.ID})
	if err != nil || len(mems) == 0 {
		return false, err
	}
	undone, err := s.journal.Read(ReadOpts{Since: e.TS, Op: "undo", MemoryID: e.ID, IncludeArchives: true})
	if err != nil {
		return false, err
	}
	for _, u := range undone {
		if of, _ := u.Meta["of"].(float64); of == e.TS {
			return false, nil // taken back already
		}
	}
	m := mems[0]
	left := feedbackFade(m.FbAt - e.TS)
	pos, _ := delta["pos"].(float64)
	neg, _ := delta["neg"].(float64)
	m.FbPos = math.Max(0, m.FbPos-pos*left)
	m.FbNeg = math.Max(0, m.FbNeg-neg*left)
	if m.FbPos+m.FbNeg < 1e-9 {
		m.FbPos, m.FbNeg, m.FbAt = 0, 0, 0
	}
	if _, err := s.writeFeedback(ctx, []Memory{m}); err != nil {
		return false, err
	}
	s.journalEntry("undo", m.ID, nil, nil, map[string]any{"of": e.TS, "of_op": e.Op})
	return true, nil
}

// FeedbackStatus is how many memories carry feedback and their mean utility
// (nil without any).
type FeedbackStatus struct {
	Rated       int      `json:"rated"`
	MeanUtility *float64 `json:"mean_utility"`
}

// FeedbackStatus reports how many memories carry feedback, and their mean
// utility.
func (s *MemoryStore) FeedbackStatus(ctx context.Context) (FeedbackStatus, error) {
	mems, err := s.allMemories(ctx)
	if err != nil {
		return FeedbackStatus{}, err
	}
	return feedbackStatusOf(mems), nil
}

func feedbackStatusOf(mems []Memory) FeedbackStatus {
	var st FeedbackStatus
	var sum float64
	for _, m := range mems {
		if m.FbAt > 0 {
			st.Rated++
			sum += m.Utility()
		}
	}
	if st.Rated > 0 {
		mean := math.Round(sum/float64(st.Rated)*1e4) / 1e4
		st.MeanUtility = &mean
	}
	return st
}

// FeedbackReport is what became of a Feedback call, for a remote caller:
// {rated: [{id, utility}], unknown: [ids], hint?}.
func FeedbackReport(asked []string, rated []Memory, signal FeedbackSignal) map[string]any {
	known := make(map[string]bool, len(rated))
	list := make([]map[string]any, len(rated))
	for i, m := range rated {
		known[m.ID] = true
		list[i] = map[string]any{"id": m.ID, "utility": math.Round(m.Utility()*1e4) / 1e4}
	}
	unknown := []string{}
	for _, id := range asked {
		if !known[id] {
			known[id] = true // once each
			unknown = append(unknown, id)
		}
	}
	report := map[string]any{"rated": list, "unknown": unknown}
	if signal == FeedbackWrong && len(rated) > 0 {
		report["hint"] = feedbackWrongHint
	}
	return report
}

// utilityRanks is {id: (sign, rank)} of the memories feedback speaks for (+1)
// or against (-1). Each side is ranked by itself, clearest first, so that the
// worst of the pool loses the most.
func utilityRanks(mems []Memory) map[string][2]int {
	ranks := map[string][2]int{}
	for _, sign := range []int{1, -1} {
		var order []float64
		lifts := make([]float64, len(mems))
		for i, m := range mems {
			lifts[i] = float64(sign) * (m.Utility() - 0.5)
			if lifts[i] > 0 {
				order = append(order, lifts[i])
			}
		}
		for i, m := range mems {
			if lifts[i] <= 0 {
				continue
			}
			// Equal evidence shares a rank: how many are clearer.
			rank := 0
			for _, v := range order {
				if v > lifts[i] {
					rank++
				}
			}
			ranks[m.ID] = [2]int{sign, rank}
		}
	}
	return ranks
}

// applyUtility adds the feedback term of the weighted blend: w × (2·utility − 1),
// nothing for a memory nobody rated.
func applyUtility(out []scoredCand, w float32, expl map[string]map[string]any) {
	for i := range out {
		u := out[i].mem.Utility()
		out[i].score += w * float32(2*u-1)
		if e := expl[out[i].mem.ID]; e != nil {
			e["utility"] = math.Round(u*1e4) / 1e4
			if wm, ok := e["weights"].(map[string]any); ok {
				wm["utility"] = round4(w)
			}
			e["score"] = round4(out[i].score)
		}
	}
}
