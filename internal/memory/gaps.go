package memory

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Known gaps: things the store knows it does not know.
//
// An agent that looked and found nothing can say so with GapOpen. The question
// is kept as a memory of its own, tagged "gap", so a later search for the same
// thing finds "this is not known" instead of nothing, and a person can list
// what is still open.
//
// A gap is closed by being superseded by its answer (GapResolve). That reuses
// what superseding already does: the answer points back at the question, the
// closed gap leaves the working set, Restore reopens it, and it reopens by
// itself if the answer is forgotten.
//
// Experimental, and off by default: a store opened with GapThreshold closes a
// gap by itself when a memory is stored whose text is that close to the
// question. Whether a threshold is right for a store is measured, not assumed:
// GapReplay plays the gaps people closed by hand through it.
//
// Also experimental and off by default: a store opened with GapOnMiss opens a
// gap by itself when a recall an agent made shows nothing that close to what
// was asked. Such a gap carries the tag "auto", and GapStatus says how many of
// them were ever answered, which is the measure of whether opening them is
// worth it.

const (
	GapTag    = "gap"
	GapSource = "gap"
	// GapActor is who the journal says closed a gap, when the store did.
	GapActor = "gaps"
	// GapThreshold is what `gap_resolve = true` means in a config file.
	GapThreshold = 0.65
	// GapAutoTag is on a gap the store opened by itself.
	GapAutoTag = "auto"
	// GapMiss is what `gap_on_miss = true` means; not measured.
	GapMiss = 0.3

	gapMissMinWords = 3 // a question worth tracking has this many words
	gapMissMaxWords = 60
	gapMaxChecked   = 500 // open gaps looked at per write, newest first
)

// gapMaxAutoOpen is how many gaps opened by the store may be open at once: no
// more are added.
var gapMaxAutoOpen = 200

// GapStatuses are what GapList can be asked for.
var GapStatuses = []string{"open", "resolved", "all"}

// missingError is a KeyError of the Python store: it says what was not found
// in its own words, and is ErrNotFound to whoever asks.
type missingError struct{ msg string }

func (e *missingError) Error() string        { return e.msg }
func (e *missingError) Is(target error) bool { return target == ErrNotFound }

// similarity is a configured threshold, or 0 when it is off or not one.
func similarity(v float64) float64 {
	if v > 0 && v <= 1 {
		return v
	}
	return 0
}

// CheckGaps says what is wrong with the gap settings of cfg, if anything.
func CheckGaps(cfg StoreConfig) error {
	for name, v := range map[string]float64{"gap_threshold": cfg.GapThreshold, "gap_on_miss": cfg.GapOnMiss} {
		if v != 0 && similarity(v) == 0 {
			return validationErrorf("%s must be a number above 0 and at most 1, or unset", name)
		}
	}
	return nil
}

// Narrowed reports whether a search was limited by a filter (its type, tag,
// source, dates and so on): finding little is then no sign of a gap.
func Narrowed(o RecallOpts) bool {
	return o.Type != "" || o.Tag != "" || o.MinImportance != 0 || o.Source != "" ||
		o.Since != 0 || o.Until != 0 || o.Entity != "" || o.AsOf != 0 ||
		len(o.ExcludeTags) > 0 || o.IncludeSuperseded || o.IncludeExpired
}

// IsGap reports whether m is a gap.
func IsGap(m Memory) bool { return m.Source == GapSource && contains(m.Tags, GapTag) }

// GapReport is a gap as a remote caller sees it.
func GapReport(g Memory) map[string]any {
	tags := []string{}
	for _, t := range g.Tags {
		if t != GapTag {
			tags = append(tags, t)
		}
	}
	report := map[string]any{
		"id": g.ID, "question": g.Text, "status": "open", "answered_by": nil,
		"opened_at": g.CreatedAt, "resolved_at": nil, "asked": g.AccessCount + 1, "tags": tags,
	}
	if g.SupersededBy != "" {
		report["status"], report["answered_by"] = "resolved", g.SupersededBy
		if g.SupersededAt != 0 {
			report["resolved_at"] = g.SupersededAt
		}
	}
	return report
}

// GapStatus is how many gaps are open and closed, and whether the store opens
// and closes them by itself.
type GapStatus struct {
	Open        int      `json:"open"`
	Resolved    int      `json:"resolved"`
	AutoResolve bool     `json:"auto_resolve"`
	Threshold   *float64 `json:"threshold"`
	AutoOpen    bool     `json:"auto_open"`
	Miss        *float64 `json:"miss"`
	AutoOpened  struct {
		Open     int `json:"open"`
		Resolved int `json:"resolved"`
	} `json:"auto_opened"`
}

// GapMatch is an open gap and how close a text is to its question.
type GapMatch struct {
	Gap        Memory
	Similarity float64
}

// GapReplayReport is what GapReplay found.
type GapReplayReport struct {
	Threshold       float64  `json:"threshold"`
	Gaps            int      `json:"gaps"`
	Right           int      `json:"right"`
	Wrong           int      `json:"wrong"`
	Missed          int      `json:"missed"`
	AnsweredEarlier int      `json:"answered_earlier"`
	Precision       *float64 `json:"precision"`
	Recall          *float64 `json:"recall"`
}

// gapRows are the gaps, newest first, the expired left out.
func (s *MemoryStore) gapRows(ctx context.Context) ([]Memory, error) {
	items, err := s.backend.SearchMetadata(ctx, map[string]string{"source": GapSource}, 0)
	if err != nil {
		return nil, err
	}
	now := nowFloat()
	rows := make([]Memory, 0, len(items))
	for _, m := range itemsToMemories(items) {
		if contains(m.Tags, GapTag) && !(m.ExpiresAt != 0 && m.ExpiresAt <= now) {
			rows = append(rows, m)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].CreatedAt > rows[j].CreatedAt })
	return rows, nil
}

// GapOpen records that question has no answer here; it returns the gap and
// whether it is new. Asking an open one again counts as one more asking
// (AccessCount) and stores nothing.
func (s *MemoryStore) GapOpen(ctx context.Context, question string, tags []string, importance *float32) (Memory, bool, error) {
	if strings.TrimSpace(question) == "" {
		return Memory{}, false, validationErrorf("question must not be empty")
	}
	// As Remember would store it, so that a redacting store finds its own.
	digest := ContentHash(s.RedactText(strings.TrimSpace(question)))
	rows, err := s.gapRows(ctx)
	if err != nil {
		return Memory{}, false, err
	}
	for i := range rows {
		if g := &rows[i]; g.SupersededBy == "" && ContentHash(g.Text) == digest {
			return *g, false, s.touchMany(ctx, []*Memory{g})
		}
	}
	all := []string{GapTag}
	for _, t := range tags {
		if t != GapTag {
			all = append(all, t)
		}
	}
	gap, _, _, err := s.Remember(ctx, question, RememberOpts{
		Type: Semantic, Tags: all, Importance: importance, Source: GapSource, OnConflict: PolicyIgnore})
	return gap, err == nil, err
}

// GapList returns gaps, newest first: those still "open", the "resolved", or
// "all". limit 0 lists none.
func (s *MemoryStore) GapList(ctx context.Context, status string, limit int) ([]Memory, error) {
	if err := validateChoice(status, GapStatuses, "status"); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, validationErrorf("limit must be a whole number >= 0")
	}
	rows, err := s.gapRows(ctx)
	if err != nil {
		return nil, err
	}
	out := []Memory{}
	for _, g := range rows {
		if len(out) == limit {
			break
		}
		if status == "all" || (g.SupersededBy != "") == (status == "resolved") {
			out = append(out, g)
		}
	}
	return out, nil
}

// GapResolve closes a gap: memory answerID answers it. It returns the gap as
// it is now. Restore reopens it.
func (s *MemoryStore) GapResolve(ctx context.Context, gapID, answerID string) (Memory, error) {
	gap, err := s.GetByID(ctx, gapID)
	if errors.Is(err, ErrNotFound) || (err == nil && !IsGap(gap)) {
		return Memory{}, &missingError{fmt.Sprintf("no gap '%s'", gapID)}
	}
	if err != nil {
		return Memory{}, err
	}
	answer, err := s.GetByID(ctx, answerID)
	if errors.Is(err, ErrNotFound) {
		return Memory{}, &missingError{fmt.Sprintf("answer_id '%s' not found", answerID)}
	}
	if err != nil {
		return Memory{}, err
	}
	if IsGap(answer) {
		return Memory{}, validationErrorf("a gap is answered by a memory, not by another gap")
	}
	if err := s.Supersede(ctx, gap.ID, answer.ID); err != nil {
		return Memory{}, err
	}
	if now, err := s.GetByID(ctx, gap.ID); err == nil {
		return now, nil
	}
	return gap, nil
}

// GapMatches returns the open gaps text would close at threshold (nil: the
// store's own, or 0.65), closest first, each with how close it is. It changes
// nothing.
func (s *MemoryStore) GapMatches(ctx context.Context, text string, threshold *float64) ([]GapMatch, error) {
	limit, err := s.gapLimit(threshold)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		return nil, validationErrorf("text must not be empty")
	}
	gaps, vectors, err := s.openGaps(ctx)
	if err != nil || len(gaps) == 0 {
		return []GapMatch{}, err
	}
	mine, err := s.embed(ctx, []string{s.RedactText(strings.TrimSpace(text))})
	if err != nil {
		return nil, err
	}
	out := []GapMatch{}
	for i, g := range gaps {
		if score := float64(vector.CosineSim(mine[0], vectors[i])); score >= limit {
			out = append(out, GapMatch{g, math.Round(score*1e4) / 1e4})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Similarity > out[j].Similarity })
	return out, nil
}

// GapStatus reports how many gaps are open and closed, and whether the store
// opens and closes them by itself.
func (s *MemoryStore) GapStatus(ctx context.Context) (GapStatus, error) {
	var st GapStatus
	if t := similarity(s.cfg.GapThreshold); t != 0 {
		st.AutoResolve, st.Threshold = true, &t
	}
	if m := similarity(s.cfg.GapOnMiss); m != 0 {
		st.AutoOpen, st.Miss = true, &m
	}
	rows, err := s.gapRows(ctx)
	for _, g := range rows {
		closed, auto := g.SupersededBy != "", contains(g.Tags, GapAutoTag)
		switch {
		case closed:
			st.Resolved++
		default:
			st.Open++
		}
		switch {
		case auto && closed:
			st.AutoOpened.Resolved++
		case auto:
			st.AutoOpened.Open++
		}
	}
	return st, err
}

func (s *MemoryStore) gapLimit(threshold *float64) (float64, error) {
	if threshold == nil {
		if own := similarity(s.cfg.GapThreshold); own != 0 {
			return own, nil
		}
		return GapThreshold, nil
	}
	if similarity(*threshold) == 0 {
		return 0, validationErrorf("threshold must be a number above 0 and at most 1")
	}
	return *threshold, nil
}

// openGaps are the open gaps, newest first, and their vectors.
func (s *MemoryStore) openGaps(ctx context.Context) ([]Memory, [][]float32, error) {
	rows, err := s.gapRows(ctx)
	if err != nil {
		return nil, nil, err
	}
	var open []Memory
	var ids []string
	for _, g := range rows {
		if g.SupersededBy == "" && len(open) < gapMaxChecked {
			open, ids = append(open, g), append(ids, g.ID)
		}
	}
	held, err := s.storedVectors(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	gaps, vectors := open[:0], make([][]float32, 0, len(open))
	for _, g := range open {
		if v, ok := held[g.ID]; ok {
			gaps, vectors = append(gaps, g), append(vectors, v)
		}
	}
	return gaps, vectors, nil
}

// storedVectors are the vectors the store holds for ids; nothing is embedded.
func (s *MemoryStore) storedVectors(ctx context.Context, ids []string) (map[string][]float32, error) {
	found := map[string][]float32{}
	if len(ids) == 0 {
		return found, nil
	}
	items, err := s.backend.Get(ctx, ids)
	for _, it := range items {
		if len(it.Embedding) > 0 {
			found[it.ID] = it.Embedding
		}
	}
	return found, err
}

// gapsAnswered closes the open gaps that one of the rows just written answers.
//
// The rows are stored and journaled by now, so nothing here may fail the
// write: a caller told of an error would store them again.
func (s *MemoryStore) gapsAnswered(ctx context.Context, mems []Memory, vecs [][]float32) {
	if similarity(s.cfg.GapThreshold) == 0 || s.readOnly.Load() {
		return
	}
	if err := s.closeGaps(context.WithoutCancel(ctx), mems, vecs); err != nil {
		log.Printf("ai-houkai: could not look for gaps the new memories answer: %v", err)
	}
}

func (s *MemoryStore) closeGaps(ctx context.Context, mems []Memory, vecs [][]float32) error {
	now := nowFloat()
	// Only what the store was told to trust closes a question by itself: a
	// page that was fetched, or a tool's output, must not be able to.
	var fresh []Memory
	held := map[string][]float32{}
	for i, m := range mems {
		if m.Source == GapSource || contains(m.Tags, cards.Tag) || m.SupersededBy != "" ||
			(m.Trust != "" && m.Trust != TrustTrusted) || (m.ExpiresAt != 0 && m.ExpiresAt <= now) {
			continue
		}
		fresh = append(fresh, m)
		if i < len(vecs) {
			held[m.ID] = vecs[i]
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	gaps, gapVectors, err := s.openGaps(ctx)
	if err != nil || len(gaps) == 0 {
		return err
	}
	if len(held) < len(fresh) {
		ids := make([]string, len(fresh))
		for i, m := range fresh {
			ids[i] = m.ID
		}
		if held, err = s.storedVectors(ctx, ids); err != nil {
			return err
		}
	}
	threshold := similarity(s.cfg.GapThreshold)
	answered := map[string][]string{} // answer → the gaps it closes
	var answers []string
	for i, gap := range gaps {
		best, by := float32(-1), ""
		for _, m := range fresh {
			// An answer in another scope is one the asker cannot read.
			v, ok := held[m.ID]
			if !ok || m.Scope() != gap.Scope() {
				continue
			}
			if score := vector.CosineSim(gapVectors[i], v); score > best {
				best, by = score, m.ID
			}
		}
		if by != "" && float64(best) >= threshold {
			if answered[by] == nil {
				answers = append(answers, by)
			}
			answered[by] = append(answered[by], gap.ID)
		}
	}
	if len(answers) == 0 {
		return nil
	}
	defer s.AsActor(GapActor)()
	for _, by := range answers {
		if e := s.SupersedeMany(ctx, answered[by], by, false); e != nil && err == nil {
			err = e
		}
	}
	return err
}

// gapMissed opens a gap for query if the recall that showed shown found
// nothing close to it. It never fails the recall it follows.
func (s *MemoryStore) gapMissed(ctx context.Context, query string, shown []string) {
	floor := similarity(s.cfg.GapOnMiss)
	if floor == 0 || s.readOnly.Load() {
		return
	}
	question := strings.TrimSpace(query)
	if n := len(strings.Fields(question)); n < gapMissMinWords || n > gapMissMaxWords {
		return
	}
	err := func() error {
		if len(shown) > 0 {
			asked, err := s.embedQueries(ctx, []string{question})
			if err != nil {
				return err
			}
			held, err := s.storedVectors(ctx, shown)
			if err != nil {
				return err
			}
			for _, v := range held {
				if float64(vector.CosineSim(asked[0], v)) >= floor {
					return nil
				}
			}
		}
		rows, err := s.gapRows(ctx)
		if err != nil {
			return err
		}
		auto := 0
		for _, g := range rows {
			if g.SupersededBy == "" && contains(g.Tags, GapAutoTag) {
				auto++
			}
		}
		if auto >= gapMaxAutoOpen {
			return nil
		}
		defer s.AsActor(GapActor)()
		_, _, err = s.GapOpen(ctx, question, []string{GapAutoTag}, nil)
		return err
	}()
	if err != nil {
		log.Printf("ai-houkai: could not open a gap for a recall that found nothing: %v", err)
	}
}

// GapReplay reports what closing gaps automatically at threshold would have
// done to the gaps people closed by hand, read from the journal. It changes
// nothing and embeds nothing: the vectors are the ones the store holds.
//
// For each such gap, the memories stored between its opening and its closing
// are gone through in order, as the store would have met them: "right" when
// the first one close enough is the answer that was chosen, "wrong" when it is
// another, "missed" when none is. Precision is right / (right + wrong) and
// recall is right over all three. A gap answered by a memory older than itself
// is counted apart (AnsweredEarlier): nothing stored could have closed it.
//
// since (0 = all) counts only the gaps closed from then on; what was stored
// while they were open is read however far back that goes.
func (s *MemoryStore) GapReplay(ctx context.Context, threshold *float64, since float64) (GapReplayReport, error) {
	limit, err := s.gapLimit(threshold)
	if err != nil {
		return GapReplayReport{}, err
	}
	out := GapReplayReport{Threshold: limit}
	if s.journal == nil {
		return out, nil
	}
	entries, err := s.journal.Read(ReadOpts{IncludeArchives: true})
	if err != nil {
		return out, err
	}
	type moment struct {
		at float64
		id string // the question of an opening, the memory otherwise
	}
	opened, closed := map[string]moment{}, map[string]moment{}
	var stored []moment
	var order []string // the gaps closed, first closed first
	for _, e := range entries {
		source, _ := e.After["source"].(string)
		switch {
		case (e.Op == "remember" || e.Op == "snapshot") && source == GapSource:
			at, ok := e.After["created_at"].(float64)
			if !ok || at == 0 {
				at = e.TS
			}
			text, _ := e.After["text"].(string)
			opened[e.ID] = moment{at, text}
		case e.Op == "remember":
			if !containsAny(e.After["tags"], cards.Tag) {
				stored = append(stored, moment{e.TS, e.ID})
			}
		case e.Op == "supersede" && e.Actor != GapActor:
			answer, _ := e.Meta["new_id"].(string)
			if _, again := closed[e.ID]; !again {
				order = append(order, e.ID)
			}
			closed[e.ID] = moment{e.TS, answer}
		case e.Op == "restore":
			delete(closed, e.ID)
		}
	}
	var ids []string
	for _, m := range stored {
		ids = append(ids, m.id)
	}
	var gaps []string
	seen := map[string]bool{}
	for _, gap := range order {
		at, isClosed := closed[gap]
		if _, isGap := opened[gap]; !isClosed || !isGap || seen[gap] || (since != 0 && at.at < since) {
			continue
		}
		seen[gap] = true
		gaps = append(gaps, gap)
		ids = append(ids, at.id, gap)
	}
	vectors, err := s.storedVectors(ctx, ids)
	if err != nil {
		return out, err
	}
	for _, gap := range gaps {
		asked, answer := opened[gap], closed[gap]
		if vectors[answer.id] == nil || vectors[gap] == nil || asked.id == "" {
			continue
		}
		first, between := "", false
		for _, m := range stored {
			if m.at < asked.at || m.at > answer.at || vectors[m.id] == nil {
				continue
			}
			between = between || m.id == answer.id
			if first == "" && float64(vector.CosineSim(vectors[gap], vectors[m.id])) >= limit {
				first = m.id
			}
		}
		switch {
		case !between:
			out.AnsweredEarlier++
			continue
		case first == answer.id:
			out.Right++
		case first == "":
			out.Missed++
		default:
			out.Wrong++
		}
		out.Gaps++
	}
	ratio := func(n, of int) *float64 {
		if of == 0 {
			return nil
		}
		r := math.Round(float64(n)/float64(of)*1e4) / 1e4
		return &r
	}
	out.Precision, out.Recall = ratio(out.Right, out.Right+out.Wrong), ratio(out.Right, out.Gaps)
	return out, nil
}

// containsAny reports whether a journaled list (a []any of strings) holds s.
func containsAny(list any, s string) bool {
	items, _ := list.([]any)
	for _, v := range items {
		if v == s {
			return true
		}
	}
	return false
}
