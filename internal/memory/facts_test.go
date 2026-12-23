package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const (
	fkDay = 86400.0
	fkT0  = 1_700_000_000.0
)

// fkStore is a journaled store whose user has an empty home.
func fkStore(t *testing.T) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return newJournaledMemStore(t)
}

func fkMust[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func fkEq(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func fkInvalid(t *testing.T, err error, part string) {
	t.Helper()
	if !IsValidationError(err) || !strings.Contains(err.Error(), part) {
		t.Fatalf("err = %v, want a validation error with %q", err, part)
	}
}

func fkAt(ts float64) FactOpts { return FactOpts{ValidFrom: &ts} }

func fkAssert(t *testing.T, s *MemoryStore, subject, predicate, object string, o FactOpts) FactResult {
	t.Helper()
	return fkMust[FactResult](t)(s.FactAssert(context.Background(), subject, predicate, object, o))
}

func fkQuery(t *testing.T, s *MemoryStore, o FactQueryOpts) FactAnswer {
	t.Helper()
	return fkMust[FactAnswer](t)(s.FactQuery(context.Background(), o))
}

func fkTimeline(t *testing.T, s *MemoryStore, subject string) []Memory {
	t.Helper()
	return fkMust[[]Memory](t)(s.FactTimeline(context.Background(), subject, FactTimelineLimit))
}

// fkActive is the values holding for a subject and predicate; at 0 means now.
func fkActive(t *testing.T, s *MemoryStore, subject, predicate string, at float64) []string {
	t.Helper()
	o := FactQueryOpts{Subject: subject, Predicate: predicate}
	if at != 0 {
		o.AsOf = &at
	}
	return fkObjects(fkQuery(t, s, o).Active)
}

func fkObjects(mems []Memory) []string {
	out := []string{}
	for _, m := range mems {
		out = append(out, m.FactObject)
	}
	sort.Strings(out)
	return out
}

func fkRemember(t *testing.T, s *MemoryStore, text string, o RememberOpts) Memory {
	t.Helper()
	m, _, _, err := s.Remember(context.Background(), text, o)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func fkGet(t *testing.T, s *MemoryStore, id string) Memory {
	t.Helper()
	return fkMust[Memory](t)(s.GetByID(context.Background(), id))
}

func fkCount(t *testing.T, s *MemoryStore) int {
	t.Helper()
	return fkMust[int](t)(s.Count(context.Background()))
}

func fkJournal(t *testing.T, s *MemoryStore) []JournalEntry {
	t.Helper()
	return fkMust[[]JournalEntry](t)(s.Journal().Read(ReadOpts{}))
}

func TestAFactIsAMemory(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	res := fkAssert(t, s, "Maya", "Works on", "billing-service", FactOpts{Source: "chat"})
	m := fkGet(t, s, res.Memory.ID)
	fkEq(t, "action", res.Action, "created")
	fkEq(t, "closed", res.Closed, []string{})
	fkEq(t, "text", m.Text, "Maya works on billing-service")
	fkEq(t, "fact", []string{m.FactSubject, m.FactPredicate, m.FactObject},
		[]string{"maya", "works_on", "billing-service"})
	fkEq(t, "type", m.Type, Semantic)
	fkEq(t, "tags", m.Tags, []string{FactTag})
	fkEq(t, "source", m.Source, "chat")
	fkEq(t, "entities", m.Entities, []string{"Maya"})
	if m.ValidFrom == 0 {
		t.Error("no start")
	}
	fkEq(t, "entities", fkAssert(t, s, "api", "owns", "Ana", FactOpts{}).Memory.Entities, []string{"Ana", "api"})
	h := fkMust[[]JournalEntry](t)(s.History(ctx, m.ID, false))
	fkEq(t, "actor", h[0].Actor, "fact")
	hits := fkMust[[]MemoryWithScore](t)(s.Recall(ctx, m.Text, 1, RecallOpts{}))
	fkEq(t, "recalled", hits[0].ID, m.ID)
}

func TestStatingAFactAgain(t *testing.T) {
	s := fkStore(t)
	first := fkAssert(t, s, "API", "owns", "Ana", FactOpts{Importance: Float32Ptr(0.5)})
	before := fkJournal(t, s)
	again := fkAssert(t, s, " api ", "OWNS", "ana", FactOpts{Importance: Float32Ptr(0.2)})
	fkEq(t, "action", again.Action, "unchanged")
	fkEq(t, "id", again.Memory.ID, first.Memory.ID)
	fkEq(t, "importance", again.Memory.Importance, float32(0.5))
	fkEq(t, "journal", fkJournal(t, s), before)
	fkEq(t, "count", fkCount(t, s), 1)
	fkAssert(t, s, "api", "owns", "Ana", FactOpts{Importance: Float32Ptr(0.9)})
	fkEq(t, "importance", fkGet(t, s, first.Memory.ID).Importance, float32(0.9))
}

func TestANewValueEndsTheOldOne(t *testing.T) {
	s := fkStore(t)
	old := fkAssert(t, s, "api", "owns", "Ana", fkAt(fkT0)).Memory
	res := fkAssert(t, s, "api", "owns", "Ben", fkAt(fkT0+fkDay))
	fkEq(t, "action", res.Action, "superseded")
	fkEq(t, "closed", res.Closed, []string{old.ID})
	old = fkGet(t, s, old.ID)
	fkEq(t, "end", old.ValidUntil, fkT0+fkDay)
	fkEq(t, "successor", old.SupersededBy, res.Memory.ID)
	for _, c := range []struct {
		at   float64
		want []string
	}{
		{fkT0 - 1, []string{}}, {fkT0, []string{"Ana"}}, {fkT0 + fkDay - 1, []string{"Ana"}},
		{fkT0 + fkDay, []string{"Ben"}}, {fkT0 + 9*fkDay, []string{"Ben"}},
	} {
		fkEq(t, fmt.Sprint("at ", c.at), fkActive(t, s, "api", "owns", c.at), c.want)
	}
	hits := func(at float64) []string {
		var mems []Memory
		for _, h := range fkMust[[]MemoryWithScore](t)(s.Recall(context.Background(), "api owns Ana", 5,
			RecallOpts{NoTouch: true, AsOf: at})) {
			mems = append(mems, h.Memory)
		}
		return fkObjects(mems)
	}
	fkEq(t, "recall now", hits(0), []string{"Ben"})
	fkEq(t, "recall then", hits(fkT0+5), []string{"Ana"})
	fkEq(t, "recall at the change", hits(fkT0+fkDay), []string{"Ben"})
}

func TestThePastIsClosed(t *testing.T) {
	s := fkStore(t)
	fkAssert(t, s, "api", "owns", "Ana", fkAt(fkT0))
	before := fkJournal(t, s)
	for _, at := range []float64{fkT0, fkT0 - fkDay} {
		_, err := s.FactAssert(context.Background(), "api", "owns", "Ben", fkAt(at))
		fkInvalid(t, err, "inserted into the past")
	}
	fkEq(t, "journal", fkJournal(t, s), before)
	fkEq(t, "count", fkCount(t, s), 1)
}

func TestSingleAndManyValues(t *testing.T) {
	s := fkStore(t)
	fkAssert(t, s, "api", "entrypoint", "src/app.py", fkAt(fkT0))
	fkEq(t, "a changed extension", fkAssert(t, s, "api", "entrypoint", "src/app.js", FactOpts{}).Action, "superseded")

	fkAssert(t, s, "api", "uses", "Redis", FactOpts{})
	fkEq(t, "action", fkAssert(t, s, "api", "uses", "Postgres", FactOpts{}).Action, "created")
	fkEq(t, "values", fkActive(t, s, "api", "uses", 0), []string{"Postgres", "Redis"})
	single := true
	fkEq(t, "closed", len(fkAssert(t, s, "api", "uses", "Falcon", FactOpts{SingleValued: &single}).Closed), 2)
}

// Any order of assertions leaves exactly one value at any time from the first
// on, and a refused one writes nothing.
func TestRandomFactHistories(t *testing.T) {
	s, rng := fkStore(t), rand.New(rand.NewPCG(7, 0))
	for n := range 40 {
		subject, first := fmt.Sprintf("subject %d", n), math.Inf(1)
		for range 1 + rng.IntN(7) {
			object, at := string("abc"[rng.IntN(3)]), fkT0+float64(rng.IntN(13))
			rows := fkTimeline(t, s, subject)
			late := false
			for _, m := range rows {
				late = late || m.ValidUntil == 0 && m.FactObject != object && m.ValidFrom >= at
			}
			res, err := s.FactAssert(context.Background(), subject, "owns", object, fkAt(at))
			grown := len(fkTimeline(t, s, subject)) - len(rows)
			if late {
				fkInvalid(t, err, "past")
				fkEq(t, "rows written", grown, 0)
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			fkEq(t, "unchanged", grown == 0, res.Action == "unchanged")
			first = min(first, res.Memory.ValidFrom)
		}
		for at := fkT0 - 1; at < fkT0+14; at += 0.5 {
			want := 0
			if at >= first {
				want = 1
			}
			fkEq(t, fmt.Sprintf("%s: values at %+g", subject, at-fkT0), len(fkActive(t, s, subject, "owns", at)), want)
		}
		last := 0
		for _, m := range fkTimeline(t, s, subject) {
			if m.SupersededBy == "" {
				last++
			}
		}
		fkEq(t, "ends of the chain", last, 1)
	}
}

func TestQuickAssertionsFollowEachOther(t *testing.T) {
	s := fkStore(t)
	for i := range 20 {
		res := fkAssert(t, s, "api", "owns", fmt.Sprint("v", i), FactOpts{})
		fkEq(t, "action", res.Action, map[bool]string{true: "created", false: "superseded"}[i == 0])
	}
	fkEq(t, "holding", fkActive(t, s, "api", "owns", 0), []string{"v19"})
}

var errFkCrash = errors.New("crash")

// fkCrashing fails every write after the first left ones.
type fkCrashing struct {
	vector.Backend
	left int
}

func (c *fkCrashing) write() error {
	if c.left--; c.left < 0 {
		return errFkCrash
	}
	return nil
}

func (c *fkCrashing) Add(ctx context.Context, items []vector.Item) error {
	if err := c.write(); err != nil {
		return err
	}
	return c.Backend.Add(ctx, items)
}

func (c *fkCrashing) UpdateMetadata(ctx context.Context, id string, meta map[string]string) error {
	if err := c.write(); err != nil {
		return err
	}
	return c.Backend.UpdateMetadata(ctx, id, meta)
}

func (c *fkCrashing) UpdateMetadataMany(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	for i, p := range patches {
		if err := c.UpdateMetadata(ctx, p.ID, p.Meta); err != nil {
			return i, err
		}
	}
	return len(patches), nil
}

func TestRepeatingAnAssertionAfterACrash(t *testing.T) {
	for _, dated := range []bool{true, false} {
		crashes := 0
		for writes := 0; ; writes++ {
			s := fkStore(t)
			old := fkAssert(t, s, "api", "owns", "Ana", fkAt(fkT0)).Memory
			o := FactOpts{}
			if dated {
				o = fkAt(fkT0 + fkDay)
			}
			real := s.backend
			s.backend = &fkCrashing{real, writes}
			_, err := s.FactAssert(context.Background(), "api", "owns", "Ben", o)
			s.backend = real
			if err == nil {
				break
			}
			if !errors.Is(err, errFkCrash) {
				t.Fatal(err)
			}
			crashes++
			res := fkAssert(t, s, "api", "owns", "Ben", o)
			fkEq(t, "action", res.Action, map[bool]string{true: "superseded", false: "unchanged"}[writes == 0])
			fkEq(t, "closed", res.Closed, []string{old.ID})
			fkEq(t, "link", len(fkGet(t, s, res.Memory.ID).Links), 1)
			fkEq(t, "holding", fkActive(t, s, "api", "owns", 0), []string{"Ben"})
			fkEq(t, "count", fkCount(t, s), 2)
			old = fkGet(t, s, old.ID)
			fkEq(t, "successor", old.SupersededBy, res.Memory.ID)
			fkEq(t, "end", old.ValidUntil, res.Memory.ValidFrom)
			before := fkJournal(t, s)
			fkEq(t, "closed", fkAssert(t, s, "api", "owns", "Ben", o).Closed, []string{})
			fkEq(t, "journal", fkJournal(t, s), before)
		}
		if crashes < 3 {
			t.Errorf("only %d crash points tried", crashes)
		}
	}
}

func TestRetracting(t *testing.T) {
	s, ctx, end := fkStore(t), context.Background(), fkT0+fkDay
	fkAssert(t, s, "api", "uses", "Redis", fkAt(fkT0))
	fkAssert(t, s, "api", "uses", "Kafka", fkAt(fkT0))
	fkEq(t, "ended", fkMust[int](t)(s.FactRetract(ctx, "api", "uses", "redis", &end)), 1)
	fkEq(t, "now", fkActive(t, s, "api", "uses", 0), []string{"Kafka"})
	fkEq(t, "then", fkActive(t, s, "api", "uses", fkT0), []string{"Kafka", "Redis"})
	for _, want := range []int{1, 0} {
		fkEq(t, "ended", fkMust[int](t)(s.FactRetract(ctx, "api", "uses", "", nil)), want)
	}
	fkEq(t, "count", fkCount(t, s), 2)
}

func TestAnEndBeforeTheStartWritesNothing(t *testing.T) {
	s := fkStore(t)
	fkAssert(t, s, "api", "uses", "Redis", fkAt(fkT0-fkDay))
	fkAssert(t, s, "api", "uses", "Kafka", fkAt(fkT0+fkDay))
	before := fkJournal(t, s)
	for _, end := range []float64{fkT0, fkT0 + fkDay} {
		_, err := s.FactRetract(context.Background(), "api", "uses", "", &end)
		fkInvalid(t, err, "cannot end")
	}
	fkEq(t, "journal", fkJournal(t, s), before)
}

func TestFactHistoryBuckets(t *testing.T) {
	s, end := fkStore(t), fkT0+fkDay
	fkAssert(t, s, "api", "uses", "Old", fkAt(fkT0))
	fkMust[int](t)(s.FactRetract(context.Background(), "api", "uses", "Old", &end))
	fkAssert(t, s, "api", "uses", "Now", fkAt(fkT0))
	fkAssert(t, s, "api", "uses", "Soon", fkAt(nowFloat()+fkDay))
	res := fkQuery(t, s, FactQueryOpts{Subject: "api", IncludeHistory: true})
	fkEq(t, "buckets", [][]string{fkObjects(res.Active), fkObjects(res.Historical), fkObjects(res.Future)},
		[][]string{{"Now"}, {"Old"}, {"Soon"}})
	res = fkQuery(t, s, FactQueryOpts{Subject: "api"})
	fkEq(t, "without history", []int{len(res.Active), len(res.Historical), len(res.Future)}, []int{1, 0, 0})
}

func TestReplacedFactsHoldUntilThen(t *testing.T) {
	s := fkStore(t)
	fkAssert(t, s, "api", "owns", "Ana", fkAt(fkT0))
	fkAssert(t, s, "api", "owns", "Ben", fkAt(nowFloat()+fkDay))
	fkEq(t, "replaced from a future date", fkActive(t, s, "api", "owns", 0), []string{"Ana"})

	a := fkAssert(t, s, "api", "uses", "A", fkAt(fkT0)).Memory
	b := fkRemember(t, s, "something else", RememberOpts{})
	if err := s.Supersede(context.Background(), a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	fkEq(t, "superseded by hand", fkActive(t, s, "api", "uses", 0), []string{})
	fkEq(t, "before that", fkActive(t, s, "api", "uses", fkT0+1), []string{"A"})
}

func TestSubjectResolution(t *testing.T) {
	s := fkStore(t)
	fkAssert(t, s, "Maya Lind", "status", "away", FactOpts{})
	res := fkQuery(t, s, FactQueryOpts{Subject: "maya"})
	fkEq(t, "active", fkObjects(res.Active), []string{"away"})
	fkEq(t, "resolved from", res.ResolvedFrom, "maya")
	fkEq(t, "last word", fkActive(t, s, "Lind", "status", 0), []string{"away"})
	fkAssert(t, s, "Maya Berg", "status", "here", FactOpts{})
	res = fkQuery(t, s, FactQueryOpts{Subject: "Maya"})
	fkEq(t, "active", len(res.Active), 0)
	fkEq(t, "candidates", res.Candidates, []string{"maya berg", "maya lind"})
	fkEq(t, "part of a word", fkQuery(t, s, FactQueryOpts{Subject: "may"}).Candidates, []string{})
	// A known subject with no such predicate is an answer, not a miss.
	fkAssert(t, s, "Maya", "owns", "x", FactOpts{})
	fkEq(t, "known subject", fkQuery(t, s, FactQueryOpts{Subject: "Maya", Predicate: "status"}).Candidates, []string{})
}

func TestASubjectIsFoundHoweverItsWordsAreJoined(t *testing.T) {
	s := fkStore(t)
	fkAssert(t, s, "billing-api", "owned_by", "team-core", FactOpts{})
	fkAssert(t, s, "old billing-api", "owned_by", "nobody", FactOpts{})
	for _, asked := range []string{"BILLING API", "billing_api", "Billing-API "} {
		fkEq(t, asked, fkActive(t, s, asked, "", 0), []string{"team-core"})
	}
	fkEq(t, "candidates", fkQuery(t, s, FactQueryOpts{Subject: "billing"}).Candidates, []string{})
	fkEq(t, "only gaps", fkActive(t, s, "- -", "", 0), []string{})
}

func TestFactFilters(t *testing.T) {
	s := fkStore(t)
	fkAssert(t, s, "api", "uses", "Redis", FactOpts{})
	fkAssert(t, s, "web", "uses", "Vite", FactOpts{Trust: TrustUntrusted})
	fkRemember(t, s, "not a fact", RememberOpts{})
	fkEq(t, "all", fkActive(t, s, "", "", 0), []string{"Redis", "Vite"})
	res := fkQuery(t, s, FactQueryOpts{Predicate: "uses", MinTrust: TrustTrusted})
	fkEq(t, "trusted", fkObjects(res.Active), []string{"Redis"})
}

func TestFactTimeline(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	for i, owner := range []string{"Ana", "Ben", "Ana"} {
		fkAssert(t, s, "api", "owns", owner, fkAt(fkT0+float64(i)*fkDay))
	}
	for limit, want := range map[int][]string{100: {"Ana", "Ben", "Ana"}, 2: {"Ben", "Ana"}} {
		var got []string
		for _, m := range fkMust[[]Memory](t)(s.FactTimeline(ctx, "API", limit)) {
			got = append(got, m.FactObject)
		}
		fkEq(t, fmt.Sprint("latest ", limit), got, want)
	}
	_, err := s.FactTimeline(ctx, "api", 0)
	fkInvalid(t, err, "limit")
}

func TestBadFacts(t *testing.T) {
	s, ctx, long := fkStore(t), context.Background(), strings.Repeat
	for _, f := range [][3]string{
		{"", "p", "o"}, {"s", "", "o"}, {"s", "p", " "}, {"s\x00", "p", "o"}, {"s", "p", "o\x00"},
		{long("s", 129), "p", "o"}, {"s", long("p", 65), "o"}, {"s", "p", long("o", 257)},
		{"s", "a.b", "o"}, {"s", "__", "o"},
	} {
		_, err := s.FactAssert(ctx, f[0], f[1], f[2], FactOpts{})
		fkInvalid(t, err, "")
	}
	for _, at := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		_, err := s.FactAssert(ctx, "s", "p", "o", fkAt(at))
		fkInvalid(t, err, "valid_from")
		_, err = s.FactRetract(ctx, "s", "p", "", &at)
		fkInvalid(t, err, "ended")
	}
	fkEq(t, "count", fkCount(t, s), 0)
	// Limits count characters, not bytes.
	// A subject is also an entity name, which may hold only 120.
	fkAssert(t, s, long("ж", 120), "p", long("ж", 256), FactOpts{})
}

func TestMergingFacts(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	a := fkAssert(t, s, "api", "uses", "Redis", FactOpts{}).Memory
	b := fkAssert(t, s, "api", "uses", "redis 7", FactOpts{}).Memory
	c := fkAssert(t, s, "web", "uses", "Redis", FactOpts{}).Memory
	note := fkRemember(t, s, "a note", RememberOpts{})
	for _, p := range [][2]Memory{{a, c}, {a, note}, {note, a}} {
		_, err := s.Merge(ctx, p[0].ID, p[1].ID, "")
		fkInvalid(t, err, "merge")
	}
	fkMust[Memory](t)(s.Merge(ctx, a.ID, b.ID, ""))
}

func TestTheFactVocabulary(t *testing.T) {
	s := fkStore(t)
	path := FactVocabularyPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now()
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp = stamp.Add(time.Second)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if !fkMust[FactVocabulary](t)(LoadFactVocabulary())["owns"].SingleValued {
		t.Error("owns has one value")
	}
	res := fkAssert(t, s, "api", "work on", "x", FactOpts{})
	fkEq(t, "known", res.PredicateInVocabulary, false)
	fkEq(t, "suggestions", res.Suggestions, []string{"works_on"})
	fkEq(t, "suggestions", fkAssert(t, s, "api", "owns", "x", FactOpts{}).Suggestions, []string{})
	write(`{"Reports to": {"single_valued": false}, "owns": {"single_valued": false}}`)
	fkAssert(t, s, "api", "owns", "y", FactOpts{})
	fkEq(t, "owns", fkActive(t, s, "api", "owns", 0), []string{"x", "y"})
	fkEq(t, "known", fkAssert(t, s, "a", "reports_to", "b", FactOpts{}).PredicateInVocabulary, true)
	for _, bad := range []string{`["owns", "or not"]`, `{"owns": {}}`, `{"owns": {"single_valued": 1}}`, `{`} {
		write(bad)
		_, err := s.FactAssert(context.Background(), "api", "owns", "z", FactOpts{})
		fkInvalid(t, err, "fact_predicates.json")
	}
	fkEq(t, "normal form", fkMust[string](t)(NormalisePredicate(" Depends-On ")), "depends_on")
}

// The scores are those of Python's difflib.
func TestNearestPredicates(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	vocab := fkMust[FactVocabulary](t)(LoadFactVocabulary())
	for predicate, want := range map[string]string{
		"work_on":        "works_on 0.9333",
		"leads_team_for": "depends_on 0.4167, located_in 0.4167",
		"is_located":     "located_in 0.7000",
		"decides":        "decided 0.8571, depends_on 0.4706, prefers 0.4286",
		"preferred_by":   "prefers 0.6316, measured 0.4000",
		"xyz":            "",
	} {
		var got []string
		for _, l := range nearestPredicates(predicate, vocab) {
			got = append(got, fmt.Sprintf("%s %.4f", l.name, l.score))
		}
		fkEq(t, predicate, strings.Join(got, ", "), want)
	}
}

func fkRoundTrip[T any](t *testing.T, plan T) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(fkMust[[]byte](t)(json.Marshal(plan)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNormalisingFactsBySpelling(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	o := fkAt(fkT0)
	o.Trust, o.Importance = TrustReported, Float32Ptr(0.9)
	old := fkAssert(t, s, "Maya", "work_on", "billing", o).Memory
	fkAssert(t, s, "Maya", "enjoys", "tea", FactOpts{})
	before := fkJournal(t, s)
	plan := fkRoundTrip(t, fkMust[FactPlan](t)(s.PlanFactNormalize(ctx, nil)))
	fkEq(t, "plan", plan.Facts, []FactRewrite{{old.ID, old.Text, "work_on", "works_on", "billing"}})
	fkEq(t, "journal", fkJournal(t, s), before)

	apply := func(force bool, applied, stale int) error {
		t.Helper()
		a, st, err := s.ApplyFactNormalize(ctx, plan, force)
		fkEq(t, "applied, stale", [2]int{a, st}, [2]int{applied, stale})
		return err
	}
	if err := apply(false, 1, 0); err != nil {
		t.Fatal(err)
	}
	fkEq(t, "rows", len(fkTimeline(t, s, "maya")), 3)
	now := fkQuery(t, s, FactQueryOpts{Subject: "maya", Predicate: "works_on"}).Active
	fkEq(t, "restated", len(now), 1)
	fkEq(t, "text", now[0].Text, "Maya works on billing")
	fkEq(t, "trust", now[0].Trust, TrustReported)
	fkEq(t, "importance", now[0].Importance, float32(0.9))
	fkEq(t, "end", fkGet(t, s, old.ID).ValidUntil, now[0].ValidFrom)
	var stale *StalePlanError
	if err := apply(false, 0, 0); !errors.As(err, &stale) || !IsValidationError(err) {
		t.Fatalf("err = %v, want a stale plan", err)
	}
	if err := apply(true, 0, 1); err != nil {
		t.Fatal(err)
	}
}

func TestARewriteDoesNotEndAnotherValue(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	fkAssert(t, s, "Maya", "owns", "api", FactOpts{})
	fkAssert(t, s, "Maya", "own", "web", FactOpts{})
	plan := fkMust[FactPlan](t)(s.PlanFactNormalize(ctx, nil))
	if _, _, err := s.ApplyFactNormalize(ctx, plan, false); err != nil {
		t.Fatal(err)
	}
	fkEq(t, "owns", fkActive(t, s, "Maya", "owns", 0), []string{"api", "web"})
}

type fkModel struct{ reply, prompt string }

func (m *fkModel) Complete(_ context.Context, _, prompt string, _ bool) (string, error) {
	m.prompt = prompt
	return m.reply, nil
}

func TestNormalisingFactsWithAModel(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	fkAssert(t, s, "Maya Lind", "leads_team_for", "R&D <core>", FactOpts{})
	model := &fkModel{reply: `{"facts": [{"n": 7, "predicate": "owns", "object": "x"}, {"n": 1}, "junk",
		{"n": 1, "predicate": "made_up", "object": "x"}, {"n": true, "predicate": "owns", "object": "x"},
		{"n": 1, "predicate": "owns", "object": "team for R&D"}, {"n": 1, "predicate": "uses", "object": "y"}]}`}
	plan := fkMust[FactPlan](t)(s.PlanFactNormalize(ctx, model))
	if want := `1. ["Maya Lind","leads_team_for","R&D <core>"]`; !strings.Contains(model.prompt, want) {
		t.Errorf("prompt lacks %s:\n%s", want, model.prompt)
	}
	fkEq(t, "proposed", len(plan.Facts), 1)
	fkEq(t, "rewrite", [2]string{plan.Facts[0].NewPredicate, plan.Facts[0].NewObject}, [2]string{"owns", "team for R&D"})
	if _, _, err := s.ApplyFactNormalize(ctx, plan, false); err != nil {
		t.Fatal(err)
	}
	now := fkQuery(t, s, FactQueryOpts{Subject: "Maya Lind", Predicate: "owns"}).Active
	fkEq(t, "text", now[0].Text, "Maya Lind owns team for R&D")
}

func TestSomethingElseIsNotAFactPlan(t *testing.T) {
	s := fkStore(t)
	for _, raw := range []string{`{}`, `{"kind": "facts"}`, `{"kind": "topics", "facts": []}`,
		`{"kind": "facts", "facts": [{}]}`, `{"kind": "facts", "facts": [{"id": "x"}]}`} {
		var plan FactPlan
		if err := json.Unmarshal([]byte(raw), &plan); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.ApplyFactNormalize(context.Background(), plan, true)
		fkInvalid(t, err, "")
	}
}

func TestFactsSurviveExportAndImport(t *testing.T) {
	s, ctx, path := fkStore(t), context.Background(), filepath.Join(t.TempDir(), "x.ahkai")
	fkAssert(t, s, "api", "owns", "Ana", fkAt(fkT0))
	fkAssert(t, s, "api", "owns", "Ben", fkAt(fkT0+fkDay))
	fkMust[ExportSummary](t)(s.Export(ctx, path, ExportOpts{IncludeSuperseded: true}))
	other := fkStore(t)
	fkEq(t, "errors", len(fkMust[ImportSummary](t)(other.Import(ctx, path, ImportOpts{})).Errors), 0)
	fkEq(t, "then", fkActive(t, other, "api", "", fkT0), []string{"Ana"})
	fkEq(t, "now", fkActive(t, other, "api", "", 0), []string{"Ben"})
}

func TestAStoreWithoutFacts(t *testing.T) {
	s := fkStore(t)
	m := fkGet(t, s, fkRemember(t, s, "Maya owns the api", RememberOpts{}).ID)
	fkEq(t, "is a fact", m.IsFact() || m.FactSubject != "" || m.FactObject != "", false)
	fkEq(t, "facts", fkActive(t, s, "", "", 0), []string{})
	fkEq(t, "plan", fkMust[FactPlan](t)(s.PlanFactNormalize(context.Background(), nil)).Facts, []FactRewrite{})
}
