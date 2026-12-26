package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	_ "embed"

	"golang.org/x/text/unicode/norm"

	"github.com/nexusriot/ai-houkai-go/internal/entities"
)

// A fact is an ordinary memory with three more fields, so it is embedded,
// recalled, journaled and undone like any other. What this file adds is that
// asserting a new value for a single-valued predicate ends the old one at the
// same instant, and that the past can be asked about.
//
// Order makes assertion crash-safe: the new fact is stored first, then its
// predecessors are closed and superseded. Repeating the same call finishes
// whatever a crash left out.

const (
	// FactTag marks a fact among memories.
	FactTag = "fact"

	maxFactSubject   = 128
	maxFactPredicate = 64
	maxFactObject    = 256
	// FactTimelineLimit is the default limit of FactTimeline.
	FactTimelineLimit = 100
	factSuggestions   = 3
	// factRewriteRatio is how alike two predicates must be for a rewrite to be
	// proposed without a model.
	factRewriteRatio = 0.75
)

// StalePlanError: the store changed after a plan was made.
type StalePlanError struct{ Msg string }

func (e *StalePlanError) Error() string { return e.Msg }

// Unwrap makes a stale plan a kind of invalid input.
func (e *StalePlanError) Unwrap() error { return &ValidationError{Msg: e.Msg} }

// FactResult reports FactAssert.
type FactResult struct {
	Memory                Memory
	Action                string   // "created" | "unchanged" | "superseded"
	Closed                []string // ids of the values it ended
	PredicateInVocabulary bool
	Suggestions           []string
}

// ToMap renders the result with render applied to the memory.
func (r FactResult) ToMap(render func(Memory) map[string]any) map[string]any {
	return map[string]any{"memory": render(r.Memory), "action": r.Action, "closed": r.Closed,
		"predicate_in_vocabulary": r.PredicateInVocabulary, "suggestions": r.Suggestions}
}

// FactAnswer reports FactQuery. Active holds at the asked instant; the other
// two are filled only with history. An ambiguous subject gives Candidates and
// no facts.
type FactAnswer struct {
	Active, Historical, Future []Memory
	ResolvedFrom               string
	Candidates                 []string
}

// ToMap renders the answer with render applied to each memory.
func (a FactAnswer) ToMap(render func(Memory) map[string]any) map[string]any {
	all := func(mems []Memory) []map[string]any {
		out := make([]map[string]any, len(mems))
		for i, m := range mems {
			out[i] = render(m)
		}
		return out
	}
	var from any
	if a.ResolvedFrom != "" {
		from = a.ResolvedFrom
	}
	return map[string]any{"active": all(a.Active), "historical": all(a.Historical),
		"future": all(a.Future), "resolved_from": from, "candidates": a.Candidates}
}

func factText(value, name string, limit int) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", validationErrorf("%s must be a non-empty string", name)
	}
	if strings.Contains(value, "\x00") {
		return "", validationErrorf("%s must not contain NUL", name)
	}
	if err := encodable(value, name); err != nil {
		return "", err
	}
	value = strings.Join(strings.Fields(value), " ")
	if utf8.RuneCountInString(value) > limit {
		return "", validationErrorf("%s is limited to %d characters", name, limit)
	}
	return value, nil
}

var (
	predicateGaps = regexp.MustCompile(`[\s-]+`)
	predicateForm = regexp.MustCompile(`^[a-z0-9_]*[a-z0-9][a-z0-9_]*$`)
	subjectGaps   = regexp.MustCompile(`[\s_-]+`)
)

// NormalisePredicate turns "Works on" into "works_on".
func NormalisePredicate(predicate string) (string, error) {
	text, err := factText(predicate, "predicate", maxFactPredicate)
	if err != nil {
		return "", err
	}
	text = strings.Trim(predicateGaps.ReplaceAllString(entities.Fold(text), "_"), "_")
	if !predicateForm.MatchString(text) {
		return "", validationErrorf("predicate may use only letters a-z, digits and '_' — got %q", predicate)
	}
	return text, nil
}

// factProblem says why the fact fields of an archive row cannot be imported.
func factProblem(meta map[string]any) error {
	var values [3]string
	set := false
	for i, name := range []string{"fact_subject", "fact_predicate", "fact_object"} {
		switch v := meta[name].(type) {
		case nil:
		case string:
			values[i] = v
			set = set || v != ""
		default:
			return fmt.Errorf("%s must be a non-empty string", name)
		}
	}
	if !set {
		return nil
	}
	if _, err := factText(values[0], "fact_subject", maxFactSubject); err != nil {
		return err
	}
	if _, err := factText(values[2], "fact_object", maxFactObject); err != nil {
		return err
	}
	pred, err := NormalisePredicate(values[1])
	if err == nil && pred != values[1] {
		err = fmt.Errorf("fact_predicate is not in its normal form")
	}
	return err
}

// objectKey is stricter than entities.Key, which drops directories and
// extensions: a value that changes from app.py to app.js has changed.
func objectKey(value string) string {
	return strings.Join(strings.Fields(entities.Fold(norm.NFC.String(value))), " ")
}

func subjectWords(subject string) string {
	return strings.Trim(subjectGaps.ReplaceAllString(subject, " "), " ")
}

func instant(value *float64, name string) (float64, error) {
	if value == nil {
		return 0, nil
	}
	if math.IsNaN(*value) || math.IsInf(*value, 0) || *value <= 0 {
		return 0, validationErrorf("%s must be a Unix timestamp greater than 0", name)
	}
	return micros(*value), nil
}

// micros rounds to what a stored timestamp keeps, so that an instant compares
// equal before and after a round trip through the store.
func micros(t float64) float64 { return math.Round(t*1e6) / 1e6 }

//go:embed fact_predicates.json
var factPredicatesJSON []byte

// FactPredicateRule is what the vocabulary says of a predicate.
type FactPredicateRule struct {
	SingleValued bool `json:"single_valued"`
}

// FactVocabulary maps each known predicate to its rule.
type FactVocabulary map[string]FactPredicateRule

// Names lists the predicates in order.
func (v FactVocabulary) Names() []string {
	out := make([]string, 0, len(v))
	for name := range v {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// FactVocabularyPath is the user's own list of predicates.
func FactVocabularyPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "ai_houkai", "fact_predicates.json")
}

var vocabularyCache struct {
	sync.Mutex
	path  string
	stamp int64
	vocab FactVocabulary
}

// LoadFactVocabulary is the shipped predicates, extended or overridden by the
// user's own file. The result is shared: do not change it.
func LoadFactVocabulary() (FactVocabulary, error) {
	path, stamp := FactVocabularyPath(), int64(0)
	if st, err := os.Stat(path); err == nil {
		stamp = st.ModTime().UnixNano()
	} else {
		path = ""
	}
	c := &vocabularyCache
	c.Lock()
	defer c.Unlock()
	if c.vocab != nil && c.path == path && c.stamp == stamp {
		return c.vocab, nil
	}
	vocab := FactVocabulary{}
	if err := json.Unmarshal(factPredicatesJSON, &vocab); err != nil {
		return nil, err
	}
	if path != "" {
		if err := vocab.extend(path); err != nil {
			return nil, validationErrorf("%s is not a list of predicates: %s", path, err)
		}
	}
	c.path, c.stamp, c.vocab = path, stamp, vocab
	return vocab, nil
}

func (v FactVocabulary) extend(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var own map[string]map[string]any
	if err := json.Unmarshal(raw, &own); err != nil {
		return err
	}
	for name, entry := range own {
		single, ok := entry["single_valued"].(bool)
		if !ok {
			return fmt.Errorf("%q needs \"single_valued\": true or false", name)
		}
		pred, err := NormalisePredicate(name)
		if err != nil {
			return err
		}
		v[pred] = FactPredicateRule{SingleValued: single}
	}
	return nil
}

// matchedChars counts the characters in the longest matching blocks of a and
// b, found recursively on both sides of the longest one.
func matchedChars(a, b string) int {
	best, ai, bi := 0, 0, 0
	run := make([]int, len(b)+1)
	for i := 0; i < len(a); i++ {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] != b[j] {
				run[j+1] = 0
				continue
			}
			run[j+1] = run[j] + 1
			if n := run[j+1]; n > best || n == best && i-n+1 == ai && j-n+1 < bi {
				best, ai, bi = n, i-n+1, j-n+1
			}
		}
	}
	if best == 0 {
		return 0
	}
	return best + matchedChars(a[:ai], b[:bi]) + matchedChars(a[ai+best:], b[bi+best:])
}

// alike compares two predicates by spelling and by shared words, 0 to 1.
func alike(a, b string) float64 {
	spelling := 2 * float64(matchedChars(a, b)) / float64(len(a)+len(b))
	words, both, shared := map[string]bool{}, map[string]bool{}, 0
	for _, w := range strings.Split(a, "_") {
		words[w], both[w] = true, true
	}
	seen := map[string]bool{}
	for _, w := range strings.Split(b, "_") {
		if words[w] && !seen[w] {
			shared++
		}
		seen[w], both[w] = true, true
	}
	return max(spelling, float64(shared)/float64(len(both)))
}

type likeness struct {
	score float64
	name  string
}

func nearestPredicates(predicate string, vocab FactVocabulary) []likeness {
	var ranked []likeness
	for _, v := range vocab.Names() {
		if score := alike(predicate, v); score >= 0.4 {
			ranked = append(ranked, likeness{score, v})
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	return ranked[:min(len(ranked), factSuggestions)]
}

func factStart(m Memory) float64 {
	if m.ValidFrom != 0 {
		return m.ValidFrom
	}
	return m.CreatedAt
}

func holdsAt(m Memory, ts float64) bool {
	if !isValidAt(m, ts) || (m.ExpiresAt != 0 && m.ExpiresAt <= nowFloat()) {
		return false
	}
	// A fact superseded by hand has no end of its own: it held until then.
	return m.ValidUntil != 0 || m.SupersededBy == "" || ts < m.SupersededAt
}

// factStatement is the subject as written, from the fact's text where it still
// is the generated sentence.
func factStatement(m Memory) string {
	tail := " " + strings.ReplaceAll(m.FactPredicate, "_", " ") + " " + m.FactObject
	if subject, ok := strings.CutSuffix(m.Text, tail); ok {
		return subject
	}
	return m.FactSubject
}

// factRows reads facts by subject key and predicate, either "" for any, in the
// order they began.
func (s *MemoryStore) factRows(ctx context.Context, subject, predicate string) ([]Memory, error) {
	where := map[string]string{}
	if subject != "" {
		where["fact_subject"] = subject
	}
	if predicate != "" {
		where["fact_predicate"] = predicate
	}
	var mems []Memory
	if len(where) > 0 {
		items, err := s.backend.SearchMetadata(ctx, where, 0)
		if err != nil {
			return nil, err
		}
		mems = itemsToMemories(items)
	} else {
		items, err := s.backend.All(ctx)
		if err != nil {
			return nil, err
		}
		mems = itemsToMemories(items)
	}
	rows := mems[:0]
	for _, m := range mems {
		if m.IsFact() {
			rows = append(rows, m)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.ValidFrom != b.ValidFrom {
			return a.ValidFrom < b.ValidFrom
		}
		if a.CreatedAt != b.CreatedAt {
			return a.CreatedAt < b.CreatedAt
		}
		return a.ID < b.ID
	})
	return rows, nil
}

// openFacts are the facts that have not ended, those due to end later and those
// yet to begin included.
func openFacts(rows []Memory) []Memory {
	now := nowFloat()
	var out []Memory
	for _, m := range rows {
		if m.SupersededBy == "" && (m.ValidUntil == 0 || m.ValidUntil > now) && (m.ExpiresAt == 0 || m.ExpiresAt > now) {
			out = append(out, m)
		}
	}
	return out
}

// FactOpts are the optional fields of FactAssert.
type FactOpts struct {
	ValidFrom *float64 // nil = now
	// SingleValued nil means what the vocabulary says of the predicate, else true.
	SingleValued *bool
	Importance   *float32
	Trust        TrustLevel
	Source       string
	like         *Memory   // the fact this one restates: its other fields are kept
	vec          []float32 // of the sentence, when already known
}

// factSentence is the text a fact is stored as.
func factSentence(subject, predicate, object string) string {
	return subject + " " + strings.ReplaceAll(predicate, "_", " ") + " " + object
}

// FactAssert states that subject predicate object, from ValidFrom or now on.
//
// For a single-valued predicate, any other open value ends at the instant this
// one starts and is superseded by it. Stating what is already so changes
// nothing. It is refused, before anything is written, when an open value
// started at or after ValidFrom: facts cannot be inserted into the past.
func (s *MemoryStore) FactAssert(ctx context.Context, subject, predicate, object string, o FactOpts) (FactResult, error) {
	var none FactResult
	subject, err := factText(subject, "subject", maxFactSubject)
	if err != nil {
		return none, err
	}
	if object, err = factText(object, "object", maxFactObject); err != nil {
		return none, err
	}
	// As it will be stored, so that saying it again is seen to be the same.
	object = s.RedactText(object)
	if predicate, err = NormalisePredicate(predicate); err != nil {
		return none, err
	}
	given, err := instant(o.ValidFrom, "valid_from")
	if err != nil {
		return none, err
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return none, err
	}
	vocab, err := LoadFactVocabulary()
	if err != nil {
		return none, err
	}
	rule, known := vocab[predicate]
	single := !known || rule.SingleValued
	if o.SingleValued != nil {
		single = *o.SingleValued
	}

	key := entities.Key(subject)
	family, err := s.factRows(ctx, key, predicate)
	if err != nil {
		return none, err
	}
	opened := openFacts(family)
	var same *Memory
	for i := range opened {
		if objectKey(opened[i].FactObject) == objectKey(object) {
			same = &opened[i]
			break
		}
	}
	t := given
	if t == 0 {
		t = micros(nowFloat())
	}
	if given == 0 && same == nil {
		// Two assertions within one tick of the clock still follow each other.
		for _, m := range opened {
			if start := micros(factStart(m)); start == t {
				t = micros(t + 1e-6)
			}
		}
	}
	if single && same == nil {
		for _, m := range opened {
			if factStart(m) >= t {
				return none, validationErrorf("%q already holds from %s, which is not before %s; "+
					"facts cannot be inserted into the past", m.Text, stamp(factStart(m)), stamp(t))
			}
		}
	}

	defer s.AsActor("fact")()
	var fact Memory
	if same == nil {
		var names []string
		for _, n := range factEntities(subject, object) {
			if !strings.Contains(n, EntitySep) {
				names = append(names, n)
			}
		}
		if names == nil {
			names = []string{}
		}
		fact, err = s.buildMemory(factSentence(subject, predicate, object),
			RememberOpts{Type: Semantic, Tags: []string{FactTag}, Importance: o.Importance,
				Source: o.Source, Trust: o.Trust, ValidFrom: &t, Entities: names})
		if err != nil {
			return none, err
		}
		fact.FactSubject, fact.FactPredicate, fact.FactObject = key, predicate, object
		if o.like != nil {
			fact.Pinned, fact.Polarity = o.like.Pinned, o.like.Polarity
			fact.ExpiresAt, fact.ValidUntil = o.like.ExpiresAt, o.like.ValidUntil
			fact.Tags = unionTags(o.like.Tags, fact.Tags)
		}
		var vecs [][]float32
		if o.vec != nil {
			vecs = [][]float32{o.vec}
		}
		// Room is made first, and not from the facts it is told against.
		keep := make([]string, len(family))
		for i, m := range family {
			keep[i] = m.ID
		}
		roomy, err := s.RoomFor(ctx, 1, keep)
		if err != nil {
			return none, err
		}
		if err := s.addBuilt(roomy, []Memory{fact}, vecs); err != nil {
			return none, err
		}
	} else {
		fact = *same
		var change EditOpts
		if given != 0 && fact.ValidFrom == 0 {
			change.ValidFrom = &given
		}
		if o.Importance != nil && *o.Importance > fact.Importance {
			change.Importance = o.Importance
		}
		if change.ValidFrom != nil || change.Importance != nil {
			if fact, err = s.Edit(ctx, fact.ID, change); err != nil {
				return none, err
			}
		}
	}
	// The fact is stored: finish closing its predecessors even if the caller
	// goes away.
	ctx = context.WithoutCancel(ctx)
	start := factStart(fact)
	// A value that starts later must not hide the one that holds until then:
	// that one gets its end now, and is superseded only once it is over.
	begun := start <= nowFloat()
	closed, done := []string{}, map[string]bool{fact.ID: true}
	if single {
		for _, old := range opened {
			if old.ID == fact.ID || factStart(old) >= start || old.ValidUntil != 0 && old.ValidUntil <= start {
				continue
			}
			if _, err := s.Edit(ctx, old.ID, EditOpts{ValidUntil: &start}); err != nil {
				return none, err
			}
			if begun {
				if err := s.Supersede(ctx, old.ID, fact.ID); err != nil {
					return none, err
				}
			}
			closed, done[old.ID] = append(closed, old.ID), true
		}
	}
	for _, old := range family {
		// Closed by an earlier call that did not get to this step, or made
		// before this value began.
		if begun && !done[old.ID] && old.ValidUntil == start && old.SupersededBy == "" {
			if err := s.Supersede(ctx, old.ID, fact.ID); err != nil {
				return none, err
			}
			closed = append(closed, old.ID)
		}
	}
	out := FactResult{Action: "created", Closed: closed, PredicateInVocabulary: known, Suggestions: []string{}}
	if same != nil {
		out.Action = "unchanged"
	} else if len(closed) > 0 {
		out.Action = "superseded"
	}
	if !known {
		for _, l := range nearestPredicates(predicate, vocab) {
			out.Suggestions = append(out.Suggestions, l.name)
		}
	}
	out.Memory, err = s.GetByID(ctx, fact.ID)
	return out, err
}

// endedBy reports whether m is a fact that ended because next began.
func endedBy(m, next Memory) bool {
	return m.IsFact() && next.IsFact() && m.ValidUntil != 0 && m.ValidUntil == next.ValidFrom &&
		m.FactSubject == next.FactSubject && m.FactPredicate == next.FactPredicate
}

// reopenFacts takes back the end that a deleted fact, not yet begun, had set
// for the values before it.
func (s *MemoryStore) reopenFacts(ctx context.Context, gone map[string]Memory) error {
	now := nowFloat()
	var changes []change
	for _, next := range gone {
		if !next.IsFact() || next.ValidFrom <= now {
			continue
		}
		rows, err := s.factRows(ctx, next.FactSubject, next.FactPredicate)
		if err != nil {
			return err
		}
		for _, m := range rows {
			if endedBy(m, next) && m.SupersededBy == "" {
				before := m.ToDict()
				m.ValidUntil = 0
				changes = append(changes, change{before: before, mem: m})
			}
		}
	}
	return s.saveEdits(ctx, changes)
}

func stamp(t float64) string { return fmt.Sprintf("%.6f", t) }

// FactRetract ends the open facts that match, at ended or now, and returns how
// many. An empty object matches every open value. Nothing is deleted: the fact
// still answers questions about the time it held.
func (s *MemoryStore) FactRetract(ctx context.Context, subject, predicate, object string, ended *float64) (int, error) {
	subject, err := factText(subject, "subject", maxFactSubject)
	if err != nil {
		return 0, err
	}
	if predicate, err = NormalisePredicate(predicate); err != nil {
		return 0, err
	}
	if object != "" {
		if object, err = factText(object, "object", maxFactObject); err != nil {
			return 0, err
		}
	}
	t, err := instant(ended, "ended")
	if err != nil {
		return 0, err
	}
	if t == 0 {
		t = micros(nowFloat())
	}
	family, err := s.factRows(ctx, entities.Key(subject), predicate)
	if err != nil {
		return 0, err
	}
	var rows []Memory
	for _, m := range openFacts(family) {
		if object != "" && objectKey(m.FactObject) != objectKey(object) {
			continue
		}
		if m.ValidUntil != 0 && m.ValidUntil <= t {
			continue // it ends before that already
		}
		if m.ValidFrom != 0 && t <= m.ValidFrom {
			return 0, validationErrorf("%q holds only from %s: it cannot end at %s",
				m.Text, stamp(m.ValidFrom), stamp(t))
		}
		rows = append(rows, m)
	}
	defer s.AsActor("fact")()
	for i, m := range rows {
		if _, err := s.Edit(ctx, m.ID, EditOpts{ValidUntil: &t}); err != nil {
			return i, err
		}
	}
	return len(rows), nil
}

// FactQueryOpts are the arguments of FactQuery; Subject and Predicate may each
// be empty for any.
type FactQueryOpts struct {
	Subject, Predicate string
	AsOf               *float64
	IncludeHistory     bool
	MinTrust           TrustLevel
}

// FactQuery tells what holds now, or held at AsOf, about a subject and/or
// predicate.
//
// A subject with no facts is tried with its words joined by other punctuation,
// then as the first or last words of a longer one: a single match is used and
// named in ResolvedFrom, several are returned as Candidates.
func (s *MemoryStore) FactQuery(ctx context.Context, o FactQueryOpts) (FactAnswer, error) {
	out := FactAnswer{Candidates: []string{}}
	ts, err := instant(o.AsOf, "as_of")
	if err != nil {
		return out, err
	}
	if ts == 0 {
		ts = nowFloat()
	}
	if o.MinTrust != "" {
		if err := validateChoice(string(o.MinTrust), TrustLevels, "min_trust"); err != nil {
			return out, err
		}
	}
	key, pred := "", ""
	if o.Subject != "" {
		subject, err := factText(o.Subject, "subject", maxFactSubject)
		if err != nil {
			return out, err
		}
		key = entities.Key(subject)
	}
	if o.Predicate != "" {
		if pred, err = NormalisePredicate(o.Predicate); err != nil {
			return out, err
		}
	}
	rows, err := s.factRows(ctx, key, pred)
	if err != nil {
		return out, err
	}
	if key != "" && len(rows) == 0 {
		others, err := s.factRows(ctx, key, "")
		if err != nil {
			return out, err
		}
		if len(others) == 0 {
			if rows, err = s.factRows(ctx, "", pred); err != nil {
				return out, err
			}
			names := similarSubjects(key, rows)
			if len(names) != 1 {
				out.Candidates = append(out.Candidates, names...)
				return out, nil
			}
			out.ResolvedFrom = o.Subject
			kept := rows[:0]
			for _, m := range rows {
				if m.FactSubject == names[0] {
					kept = append(kept, m)
				}
			}
			rows = kept
		}
	}
	for _, m := range rows {
		switch {
		case o.MinTrust != "" && TrustRank(m.Trust) > TrustRank(o.MinTrust):
		case holdsAt(m, ts):
			out.Active = append(out.Active, m)
		case !o.IncludeHistory:
		case factStart(m) > ts:
			out.Future = append(out.Future, m)
		default:
			out.Historical = append(out.Historical, m)
		}
	}
	return out, nil
}

// similarSubjects finds the recorded subjects key may stand for. The same words
// joined another way come first: "billing api" for "billing-api".
func similarSubjects(key string, rows []Memory) []string {
	pick := func(match func(string) bool) []string {
		found := map[string]bool{}
		var names []string
		for _, m := range rows {
			if !found[m.FactSubject] && match(m.FactSubject) {
				found[m.FactSubject] = true
				names = append(names, m.FactSubject)
			}
		}
		sort.Strings(names)
		return names
	}
	if words := subjectWords(key); words != "" {
		if names := pick(func(s string) bool { return subjectWords(s) == words }); len(names) > 0 {
			return names
		}
	}
	if utf8.RuneCountInString(key) < 3 {
		return nil
	}
	return pick(func(s string) bool {
		return strings.HasPrefix(s, key+" ") || strings.HasSuffix(s, " "+key)
	})
}

// FactTimeline returns every fact ever recorded about subject, oldest first;
// at most the latest limit.
func (s *MemoryStore) FactTimeline(ctx context.Context, subject string, limit int) ([]Memory, error) {
	if limit < 1 {
		return nil, validationErrorf("limit must be >= 1")
	}
	subject, err := factText(subject, "subject", maxFactSubject)
	if err != nil {
		return nil, err
	}
	rows, err := s.factRows(ctx, entities.Key(subject), "")
	if err != nil {
		return nil, err
	}
	return rows[max(0, len(rows)-limit):], nil
}

// factEntities are the names a fact is about: its subject, and its object when
// that is itself a name.
func factEntities(subject, object string) []string {
	names := []string{subject}
	if found := entities.Extract("with "+object, nil); len(found) == 1 && found[0] == object {
		names = append(names, object)
	}
	return names
}

func factFingerprint(opened []Memory) string {
	state := make([][4]string, len(opened))
	for i, m := range opened {
		state[i] = [4]string{m.ID, m.FactSubject, m.FactPredicate, m.FactObject}
	}
	sort.Slice(state, func(i, j int) bool { return state[i][0] < state[j][0] })
	raw, _ := json.Marshal(state)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// FactRewrite is one proposed restatement.
type FactRewrite struct {
	ID           string `json:"id"`
	Text         string `json:"text"`
	Predicate    string `json:"predicate"`
	NewPredicate string `json:"new_predicate"`
	NewObject    string `json:"new_object"`
}

// FactPlan proposes vocabulary predicates for facts that use another.
type FactPlan struct {
	V           int           `json:"v"`
	Kind        string        `json:"kind"`
	Fingerprint string        `json:"fingerprint"`
	Facts       []FactRewrite `json:"facts"`
}

// PlanFactNormalize proposes vocabulary predicates for open facts that use
// another; writes nothing. Without a model only close spellings are proposed.
func (s *MemoryStore) PlanFactNormalize(ctx context.Context, model LLM) (FactPlan, error) {
	plan := FactPlan{V: 1, Kind: "facts", Facts: []FactRewrite{}}
	vocab, err := LoadFactVocabulary()
	if err != nil {
		return plan, err
	}
	rows, err := s.factRows(ctx, "", "")
	if err != nil {
		return plan, err
	}
	opened := openFacts(rows)
	plan.Fingerprint = factFingerprint(opened)
	var odd []Memory
	for _, m := range opened {
		if _, known := vocab[m.FactPredicate]; !known {
			odd = append(odd, m)
		}
	}
	if model != nil {
		for at := 0; at < len(odd); at += factModelBatch {
			found, err := askFactModel(ctx, model, odd[at:min(at+factModelBatch, len(odd))], vocab)
			if err != nil {
				return plan, err
			}
			plan.Facts = append(plan.Facts, found...)
		}
		return plan, nil
	}
	for _, m := range odd {
		if near := nearestPredicates(m.FactPredicate, vocab); len(near) > 0 && near[0].score >= factRewriteRatio {
			plan.Facts = append(plan.Facts, FactRewrite{m.ID, m.Text, m.FactPredicate, near[0].name, m.FactObject})
		}
	}
	return plan, nil
}

// ApplyFactNormalize restates each fact of a plan in its new form and ends the
// old one.
//
// Both happen at one instant and nothing is deleted. A rewrite never ends
// another value of its new predicate, which was true beside it. stale counts
// the facts that were no longer open.
func (s *MemoryStore) ApplyFactNormalize(ctx context.Context, plan FactPlan, force bool) (applied, stale int, err error) {
	if plan.Kind != "facts" || plan.Facts == nil {
		return 0, 0, validationErrorf("not a plan written by 'fact normalize plan'")
	}
	todo := append([]FactRewrite{}, plan.Facts...)
	for i := range todo {
		if todo[i].ID == "" {
			return 0, 0, validationErrorf("every fact in the plan needs an id")
		}
		if todo[i].NewPredicate, err = NormalisePredicate(todo[i].NewPredicate); err != nil {
			return 0, 0, err
		}
		if todo[i].NewObject, err = factText(todo[i].NewObject, "new_object", maxFactObject); err != nil {
			return 0, 0, err
		}
	}
	rows, err := s.factRows(ctx, "", "")
	if err != nil {
		return 0, 0, err
	}
	opened := openFacts(rows)
	if !force && plan.Fingerprint != factFingerprint(opened) {
		return 0, 0, &StalePlanError{"facts changed after this plan was made — make a new one, or force it"}
	}
	left := byID(opened)
	// One embedder request for all the new sentences.
	var texts []string
	for _, r := range todo {
		if old, ok := left[r.ID]; ok {
			texts = append(texts, factSentence(factStatement(old), r.NewPredicate, r.NewObject))
		}
	}
	vecs, _, err := s.embedEach(ctx, texts)
	if err != nil {
		return 0, 0, err
	}
	vecOf := make(map[string][]float32, len(texts))
	for i, text := range texts {
		vecOf[text] = vecs[i]
	}
	several := false
	for _, r := range todo {
		old, ok := left[r.ID]
		delete(left, r.ID)
		t := micros(nowFloat())
		if !ok || factStart(old) >= t {
			stale++
			continue
		}
		if old.FactPredicate == r.NewPredicate && objectKey(old.FactObject) == objectKey(r.NewObject) {
			continue
		}
		importance := old.Importance
		res, err := s.FactAssert(ctx, factStatement(old), r.NewPredicate, r.NewObject, FactOpts{
			ValidFrom: &t, SingleValued: &several, Importance: &importance,
			Trust: old.Trust, Source: old.Source, like: &old,
			vec: vecOf[factSentence(factStatement(old), r.NewPredicate, r.NewObject)]})
		if err != nil {
			return applied, stale, err
		}
		restore := s.AsActor("fact")
		if old.Pinned && !res.Memory.Pinned { // the new form was already known
			_, err = s.Edit(context.WithoutCancel(ctx), res.Memory.ID, EditOpts{Pinned: &old.Pinned})
			if err != nil {
				restore()
				return applied, stale, err
			}
		}
		_, err = s.Edit(context.WithoutCancel(ctx), old.ID, EditOpts{ValidUntil: &t})
		restore()
		if err != nil {
			return applied, stale, err
		}
		applied++
	}
	return applied, stale, nil
}
