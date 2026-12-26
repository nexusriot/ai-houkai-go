package memory

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const quotaDay = 86_400.0

// quotaCounting counts the rows-in-the-collection questions the store asks.
type quotaCounting struct {
	vector.Backend
	counts atomic.Int64
	// before runs ahead of each count, with how many came before it; what it
	// counts itself is not counted.
	before func(call int)
	inside atomic.Bool
}

func (b *quotaCounting) Count(ctx context.Context) (int, error) {
	if b.inside.Load() {
		return b.Backend.Count(ctx)
	}
	if n := int(b.counts.Add(1)); b.before != nil {
		b.inside.Store(true)
		b.before(n - 1)
		b.inside.Store(false)
	}
	return b.Backend.Count(ctx)
}

// quotaOpen opens collection name of the store in dir with a cap.
func quotaOpen(t *testing.T, dir, name string, limit int, policy string, change func(*StoreConfig)) (*MemoryStore, *quotaCounting) {
	t.Helper()
	path := filepath.Join(dir, "store")
	backend, err := vector.NewChromem(path, name, 32)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultStoreConfig(path, name)
	cfg.JournalPath = filepath.Join(dir, name+".journal.log")
	cfg.MaxMemories, cfg.QuotaPolicy = limit, policy
	if change != nil {
		change(&cfg)
	}
	counting := &quotaCounting{Backend: backend}
	return NewMemoryStore(counting, &srcEmbedder{dim: 32}, cfg), counting
}

func quotaStore(t *testing.T, limit int, policy string) *MemoryStore {
	t.Helper()
	s, _ := quotaOpen(t, t.TempDir(), "quota", limit, policy, nil)
	return s
}

func quotaFill(t *testing.T, s *MemoryStore, n, start int) []Memory {
	t.Helper()
	out := make([]Memory, n)
	for i := range out {
		m, _, _, err := s.Remember(context.Background(), fmt.Sprintf("memory %d", start+i), RememberOpts{})
		if err != nil {
			t.Fatalf("memory %d: %v", start+i, err)
		}
		out[i] = m
	}
	return out
}

// quotaAge makes m last read days ago, and patches whatever else is given.
func quotaAge(t *testing.T, s *MemoryStore, m Memory, days float64, patch map[string]string) {
	t.Helper()
	meta := map[string]string{"last_accessed": fmt.Sprintf("%f", nowFloat()-days*quotaDay)}
	for k, v := range patch {
		meta[k] = v
	}
	if err := s.backend.UpdateMetadata(context.Background(), m.ID, meta); err != nil {
		t.Fatal(err)
	}
}

func quotaLeft(t *testing.T, s *MemoryStore) map[string]bool {
	t.Helper()
	items, err := s.rawBackend.All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, it := range items {
		out[it.ID] = true
	}
	return out
}

func memIDs(mems []Memory) map[string]bool {
	out := map[string]bool{}
	for _, m := range mems {
		out[m.ID] = true
	}
	return out
}

func quotaFull(t *testing.T, err error) *QuotaExceededError {
	t.Helper()
	full, ok := AsQuotaExceeded(err)
	if !ok {
		t.Fatalf("err = %v, want a full store", err)
	}
	return full
}

func planIDs(plan []Eviction) []string {
	out := make([]string, len(plan))
	for i, e := range plan {
		out[i] = e.ID
	}
	return out
}

func intp(n int) *int { return &n }

func TestQuotaOffByDefault(t *testing.T) {
	s, counting := quotaOpen(t, t.TempDir(), "quota", 0, "", nil)
	ctx := context.Background()
	quotaFill(t, s, 1, 0) // the first write of all looks whether the collection is empty
	counting.counts.Store(0)
	quotaFill(t, s, 1, 1)
	if err := s.addBuilt(ctx, []Memory{quotaMust(s.buildMemory("two", RememberOpts{}))}, nil); err != nil {
		t.Fatal(err)
	}
	if n := counting.counts.Load(); n != 0 {
		t.Errorf("a store without a cap counted its rows %d times", n)
	}
	if st, err := s.QuotaStatus(ctx); err != nil || st != nil {
		t.Errorf("status = %v, %v", st, err)
	}
}

func quotaMust[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestQuotaReject(t *testing.T) {
	s := quotaStore(t, 3, "reject")
	ctx := context.Background()
	quotaFill(t, s, 3, 0)
	before := quotaLeft(t, s)
	_, _, _, err := s.Remember(ctx, "one more", RememberOpts{})
	full := quotaFull(t, err)
	if full.Used != 3 || full.Max != 3 || full.Needed != 1 {
		t.Errorf("refusal = %+v", full)
	}
	if IsValidationError(err) {
		t.Error("a full store is not a mistake in the request")
	}
	if want := "collection 'quota' holds 3 memories of at most 3; there is no room for 1 more"; err.Error() != want {
		t.Errorf("message %q, want %q", err.Error(), want)
	}
	if got := full.ToDict(); got["code"] != "quota_exceeded" || got["used"] != 3 || got["max"] != 3 || got["error"] != err.Error() {
		t.Errorf("as a dict: %v", got)
	}
	if trash, _ := s.TrashList(); !reflect.DeepEqual(quotaLeft(t, s), before) || len(trash) != 0 {
		t.Error("a refused write changed the store")
	}
	st, _ := s.QuotaStatus(ctx)
	if want := map[string]any{"max": 3, "used": 3, "pct": 100.0, "policy": "reject",
		"evicted_total": 0, "rejected_total": 1}; !reflect.DeepEqual(st, want) {
		t.Errorf("status = %v", st)
	}
	for id := range before {
		if _, err := s.Forget(ctx, id); err != nil {
			t.Fatal(err)
		}
		break
	}
	if _, _, _, err := s.Remember(ctx, "fits again", RememberOpts{}); err != nil {
		t.Errorf("after one was forgotten: %v", err)
	}
}

func TestTheCapHoldsAfterEveryWrite(t *testing.T) {
	for _, policy := range []string{"decay", "lru"} {
		s := quotaStore(t, 20, policy)
		ctx := context.Background()
		var passes []int
		last := 0
		for i := range 40 {
			quotaFill(t, s, 1, i)
			if n, _ := s.Count(ctx); n > 20 {
				t.Fatalf("%s: %d memories after write %d", policy, n, i)
			}
			if now := s.QuotaEvicted(); now != last {
				passes, last = append(passes, now-last), now
			}
		}
		// One pass makes room for as many writes as lie between the mark and the cap.
		if want := []int{3, 3, 3, 3, 3, 3, 3}; !reflect.DeepEqual(passes, want) {
			t.Errorf("%s: passes %v, want %v", policy, passes, want)
		}
		if s.QuotaEvicted() != 21 {
			t.Errorf("%s: %d evicted", policy, s.QuotaEvicted())
		}
	}
}

func TestWhatEachPolicyKeeps(t *testing.T) {
	for _, policy := range []string{"decay", "lru"} {
		s, _ := quotaOpen(t, t.TempDir(), "by-"+policy, 4, policy, func(c *StoreConfig) { c.QuotaHeadroom = 1.0 })
		ctx := context.Background()
		mems := quotaFill(t, s, 4, 0)
		oldImportant, recentMinor, oldMinor, recent := mems[0], mems[1], mems[2], mems[3]
		quotaAge(t, s, oldImportant, 10, map[string]string{"importance": "1.0"}) // decays to 0.37
		quotaAge(t, s, recentMinor, 1, map[string]string{"importance": "0.1"})   // 0.09
		quotaAge(t, s, oldMinor, 9, map[string]string{"importance": "0.5"})      // 0.20
		quotaAge(t, s, recent, 0.5, map[string]string{"importance": "0.5"})      // 0.48
		plan, err := s.EvictionPlan(ctx, intp(0))
		if err != nil {
			t.Fatal(err)
		}
		order := planIDs(plan)
		want := []string{recentMinor.ID, oldMinor.ID, oldImportant.ID, recent.ID}
		if policy == "lru" {
			want = []string{oldImportant.ID, oldMinor.ID, recentMinor.ID, recent.ID}
		}
		if !reflect.DeepEqual(order, want) {
			t.Fatalf("%s: order %v, want %v", policy, order, want)
		}
		if _, _, _, err := s.Remember(ctx, "new", RememberOpts{}); err != nil {
			t.Fatal(err)
		}
		left := quotaLeft(t, s)
		if left[order[0]] || !left[order[1]] || !left[order[2]] || !left[order[3]] {
			t.Errorf("%s: the wrong memory went", policy)
		}
	}
}

func TestExpiredThenSupersededThenLive(t *testing.T) {
	s := quotaStore(t, 6, "decay")
	ctx := context.Background()
	mems := quotaFill(t, s, 5, 0)
	newer, first, second, lapsed := mems[1], mems[2], mems[3], mems[4]
	for _, old := range []Memory{second, first} {
		if err := s.Supersede(ctx, old.ID, newer.ID); err != nil {
			t.Fatal(err)
		}
	}
	for id, patch := range map[string]map[string]string{
		first.ID: {"superseded_at": "100.0"}, lapsed.ID: {"expires_at": "50.0"}} {
		if err := s.backend.UpdateMetadata(ctx, id, patch); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := s.EvictionPlan(ctx, intp(0))
	if err != nil || len(plan) != 5 {
		t.Fatalf("plan = %v, %v", plan, err)
	}
	for i, want := range []Eviction{{ID: lapsed.ID, Reason: "expired"}, {ID: first.ID, Reason: "superseded"},
		{ID: second.ID, Reason: "superseded"}} {
		if plan[i].ID != want.ID || plan[i].Reason != want.Reason {
			t.Errorf("plan[%d] = %+v, want %+v", i, plan[i], want)
		}
	}
	for _, e := range plan[3:] {
		if e.Reason != "decay" {
			t.Errorf("a live memory goes for %q", e.Reason)
		}
	}
	if none, err := s.EvictionPlan(ctx, intp(5)); err != nil || len(none) != 0 {
		t.Errorf("nothing is over 5: %v %v", none, err)
	}
	if _, err := s.EvictionPlan(ctx, intp(-1)); !IsValidationError(err) {
		t.Errorf("a negative target: %v", err)
	}
	gone, err := s.Evict(ctx, intp(2))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(planIDs(gone))
	want := []string{lapsed.ID, first.ID, second.ID}
	got := planIDs(gone)
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("gone %v, want %v", got, want)
	}
	// What had expired is reclaimed; the others can be had back.
	trash, _ := s.TrashList()
	binned := map[string]bool{}
	for _, e := range trash {
		binned[e.MemoryID] = true
	}
	if !reflect.DeepEqual(binned, map[string]bool{first.ID: true, second.ID: true}) {
		t.Errorf("in the trash: %v", binned)
	}
}

func TestProtectedMemoriesAreNeverInAPlan(t *testing.T) {
	for seed := range int64(10) {
		rng := rand.New(rand.NewSource(seed))
		dir := t.TempDir()
		for n := range 10 {
			policy := []string{"decay", "lru", "reject"}[rng.Intn(3)]
			s, _ := quotaOpen(t, dir, fmt.Sprintf("random-%d", n), 1000, policy, nil)
			ctx := context.Background()
			safe := map[string]bool{}
			var mems []Memory
			plain := 0
			for i := range 1 + rng.Intn(24) {
				kind := []string{"plain", "pinned", "procedural", "fact", "card"}[rng.Intn(5)]
				opts := RememberOpts{Type: Semantic}
				if kind == "procedural" {
					opts.Type = Procedural
				}
				if kind == "card" {
					opts.Tags = []string{cards.Tag}
				}
				m := quotaMust(s.buildMemory(fmt.Sprintf("memory %d", i), opts))
				m.Pinned = kind == "pinned"
				if kind == "fact" {
					m.FactSubject, m.FactPredicate, m.FactObject = "a", "is", fmt.Sprint(i)
				}
				m.ExpiresAt = []float64{0, 0, 10}[rng.Intn(3)]
				m.SupersededBy = []string{"", "", "someone"}[rng.Intn(3)]
				if kind == "plain" {
					plain++
				} else {
					safe[m.ID] = true
				}
				mems = append(mems, m)
			}
			if err := s.addBuilt(ctx, mems, nil); err != nil {
				t.Fatal(err)
			}
			until := rng.Intn(len(mems) + 1)
			plan, err := s.EvictionPlan(ctx, &until)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range plan {
				if safe[e.ID] {
					t.Fatalf("seed %d: a protected memory is in the plan (%+v)", seed, e)
				}
			}
			if want := min(len(mems)-until, plain); len(plan) != want {
				t.Fatalf("seed %d: the plan has %d, want %d", seed, len(plan), want)
			}
		}
	}
}

func TestNothingMayGo(t *testing.T) {
	s := quotaStore(t, 3, "decay")
	ctx := context.Background()
	for i := range 3 {
		if _, _, _, err := s.Remember(ctx, fmt.Sprintf("standing %d", i), RememberOpts{Pinned: true}); err != nil {
			t.Fatal(err)
		}
	}
	_, _, _, err := s.Remember(ctx, "no room", RememberOpts{})
	quotaFull(t, err)
	if n, _ := s.Count(ctx); n != 3 {
		t.Errorf("%d memories", n)
	}
}

func TestABatchIsWrittenWholeOrNotAtAll(t *testing.T) {
	for _, policy := range []string{"reject", "decay"} {
		s := quotaStore(t, 5, policy)
		ctx := context.Background()
		old := quotaFill(t, s, 3, 0)
		batch := func(n int) []RememberItem {
			items := make([]RememberItem, n)
			for i := range items {
				items[i].Text = fmt.Sprintf("batch %d", i)
			}
			return items
		}
		_, err := s.RememberMany(ctx, batch(6), 2, PolicyIgnore, false)
		quotaFull(t, err)
		if !reflect.DeepEqual(quotaLeft(t, s), memIDs(old)) {
			t.Errorf("%s: a refused batch changed the store", policy)
		}
		if policy == "decay" {
			fresh, err := s.RememberMany(ctx, batch(5), 2, PolicyIgnore, false)
			if err != nil || !reflect.DeepEqual(quotaLeft(t, s), memIDs(fresh)) {
				t.Errorf("a batch of all the cap allows: %v", err)
			}
		}
		// Repeating what is there needs no room.
		recent := quotaMust(s.ListRecentPage(ctx, ListRecentOpts{Limit: 1}))
		again, err := s.RememberMany(ctx, []RememberItem{{Text: recent[0].Text}}, 128, PolicyIgnore, true)
		if err != nil || len(again) != 1 {
			t.Errorf("%s: said again: %v %v", policy, again, err)
		}
	}
}

func TestEvictionsCanBeUndone(t *testing.T) {
	s := quotaStore(t, 4, "decay")
	ctx := context.Background()
	mems := quotaFill(t, s, 4, 0)
	if err := s.Link(ctx, mems[1].ID, mems[0].ID, ""); err != nil {
		t.Fatal(err)
	}
	quotaAge(t, s, mems[0], 50, nil)
	quotaAge(t, s, mems[1], 40, nil)
	quotaFill(t, s, 1, 40)
	gone, _ := s.TrashList()
	binned := map[string]bool{}
	for _, e := range gone {
		binned[e.MemoryID] = true
		if e.Actor != "quota" {
			t.Errorf("trashed by %q", e.Actor)
		}
	}
	if !reflect.DeepEqual(binned, map[string]bool{mems[0].ID: true, mems[1].ID: true}) {
		t.Fatalf("in the trash: %v", binned)
	}
	forgets := quotaMust(s.Journal().Read(ReadOpts{Op: "forget"}))
	for _, e := range forgets {
		if e.Actor != "quota" {
			t.Errorf("forgotten by %q", e.Actor)
		}
	}
	// Room is not needed to put something back.
	quotaFill(t, s, 1, 50)
	for _, m := range mems[:2] {
		back, ok, err := s.TrashRestore(ctx, m.ID)
		if err != nil || !ok || back.Text != m.Text {
			t.Fatalf("restore = %v, %v, %v", back.Text, ok, err)
		}
	}
	if n, _ := s.Count(ctx); n != 6 {
		t.Errorf("%d memories", n)
	}
	in := quotaMust(s.Neighbors(ctx, mems[0].ID, "", "in", 1))
	if len(in) != 1 || in[0].ID != mems[1].ID {
		t.Errorf("who points at the restored memory: %v", in)
	}
	if _, err := s.Forget(ctx, mems[2].ID); err != nil {
		t.Fatal(err)
	}
	forgotten := lastEntry(t, s)
	quotaFill(t, s, 1, 60)
	if ok, err := s.Undo(ctx, forgotten); err != nil || !ok {
		t.Errorf("undo at the cap = %v, %v", ok, err)
	}
}

func TestUndoAndRestoreAtTheCap(t *testing.T) {
	s := quotaStore(t, 3, "reject")
	ctx := context.Background()
	mems := quotaFill(t, s, 3, 0)
	if _, err := s.Trash(ctx, mems[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Forget(ctx, mems[1].ID); err != nil {
		t.Fatal(err)
	}
	forgotten := lastEntry(t, s)
	quotaFill(t, s, 2, 10)
	if _, ok, err := s.TrashRestore(ctx, mems[0].ID); err != nil || !ok {
		t.Fatalf("restore = %v, %v", ok, err)
	}
	if ok, err := s.Undo(ctx, forgotten); err != nil || !ok {
		t.Fatalf("undo = %v, %v", ok, err)
	}
	if n, _ := s.Count(ctx); n != 5 {
		t.Errorf("%d memories", n)
	}
	_, _, _, err := s.Remember(ctx, "still full", RememberOpts{})
	quotaFull(t, err)
	// An edit of what is there, text and all, needs no room either.
	if _, err := s.Edit(ctx, mems[2].ID, EditOpts{Text: strp("said differently")}); err != nil {
		t.Errorf("an edit at the cap: %v", err)
	}
	if _, err := s.RebuildVectors(ctx); err != nil {
		t.Errorf("rebuilding vectors at the cap: %v", err)
	}
}

func quotaDocument(n int, word string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("# %s %d\n\nThis is %s number %d, long enough to keep.", word, i, word, i)
	}
	return strings.Join(parts, "\n\n")
}

func TestASourceDoesNotEvictItself(t *testing.T) {
	s := quotaStore(t, 12, "decay")
	ctx := context.Background()
	for _, m := range quotaFill(t, s, 8, 0) {
		quotaAge(t, s, m, 30, nil)
	}
	first, err := s.Ingest(ctx, quotaDocument(6, "line"), IngestOpts{Source: "text:a"})
	if err != nil {
		t.Fatal(err)
	}
	left := quotaLeft(t, s)
	for _, id := range first.IDs {
		if !left[id] {
			t.Fatal("a source evicted one of its own chunks")
		}
	}
	if n, _ := s.Count(ctx); first.Added != 6 || n > 12 {
		t.Fatalf("added %d, %d memories", first.Added, n)
	}
	_, err = s.Ingest(ctx, quotaDocument(20, "other"), IngestOpts{Source: "text:b"})
	quotaFull(t, err)
	left = quotaLeft(t, s)
	for _, id := range first.IDs {
		if !left[id] {
			t.Fatal("a refused source cost another its chunks")
		}
	}
	// Evicted chunks do not come back when their source is read again.
	for _, id := range first.IDs[:3] {
		if err := s.backend.UpdateMetadata(ctx, id, map[string]string{"last_accessed": "1.0"}); err != nil {
			t.Fatal(err)
		}
	}
	n, _ := s.Count(ctx)
	gone, err := s.Evict(ctx, intp(n-3))
	if err != nil {
		t.Fatal(err)
	}
	got, want := planIDs(gone), append([]string{}, first.IDs[:3]...)
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("evicted %v, want %v", got, want)
	}
	again, err := s.Ingest(ctx, quotaDocument(6, "line")+"\n\nA new paragraph at the end of it all.",
		IngestOpts{Source: "text:a"})
	if err != nil || again.Added != 1 || again.Retired != 3 {
		t.Errorf("read again: %+v %v", again, err)
	}
	// Brought back, one of them is a memory like any other.
	back, ok, err := s.TrashRestore(ctx, first.IDs[0])
	if err != nil || !ok || back.ChunkIndex != NoChunk {
		t.Errorf("restored chunk: index %d, %v, %v", back.ChunkIndex, ok, err)
	}
}

func TestQuotaImports(t *testing.T) {
	dir := t.TempDir()
	source, _ := quotaOpen(t, dir, "source", 0, "", nil)
	ctx := context.Background()
	theirs := quotaFill(t, source, 6, 0)
	archive := filepath.Join(dir, "six.ahkai")
	if _, err := source.Export(ctx, archive, ExportOpts{IncludeVectors: true}); err != nil {
		t.Fatal(err)
	}
	s, _ := quotaOpen(t, dir, "quota", 8, "decay", nil)
	mine := quotaFill(t, s, 4, 100)
	for _, dry := range []bool{false, true} {
		_, err := s.Import(ctx, archive, ImportOpts{DryRun: dry})
		quotaFull(t, err)
	}
	if !reflect.DeepEqual(quotaLeft(t, s), memIDs(mine)) || s.QuotaEvicted() != 0 {
		t.Fatal("a refused import changed the store")
	}
	if _, err := s.Import(ctx, archive, ImportOpts{Evict: true, DryRun: true}); err != nil || s.QuotaEvicted() != 0 {
		t.Fatalf("a dry run evicted %d: %v", s.QuotaEvicted(), err)
	}
	sum, err := s.Import(ctx, archive, ImportOpts{Evict: true})
	if err != nil || sum.Imported != 6 {
		t.Fatalf("import = %+v, %v", sum, err)
	}
	left := quotaLeft(t, s)
	if len(left) > 8 {
		t.Errorf("%d memories", len(left))
	}
	for _, m := range theirs {
		if !left[m.ID] {
			t.Error("an import evicted a row of its own")
		}
	}
	// Already there: nothing new to find room for.
	s.cfg.QuotaPolicy = "reject"
	if sum, err := s.Import(ctx, archive, ImportOpts{}); err != nil || sum.Skipped != 6 {
		t.Errorf("imported again: %+v %v", sum, err)
	}
}

func TestQuotaSettings(t *testing.T) {
	ctx := context.Background()
	for name, bad := range map[string]func(*StoreConfig){
		"max":      func(c *StoreConfig) { c.MaxMemories = -1 },
		"policy":   func(c *StoreConfig) { c.QuotaPolicy = "random" },
		"headroom": func(c *StoreConfig) { c.QuotaHeadroom = 1.5 },
		"negative": func(c *StoreConfig) { c.QuotaHeadroom = -0.5 },
	} {
		s, _ := quotaOpen(t, t.TempDir(), "quota", 5, "decay", bad)
		if _, _, _, err := s.Remember(ctx, "one", RememberOpts{}); !IsValidationError(err) {
			t.Errorf("%s: a write under a bad setting: %v", name, err)
		}
		if n, _ := s.Count(ctx); n != 0 {
			t.Errorf("%s: %d memories written", name, n)
		}
	}
	// What a config that names no policy or headroom means.
	s, _ := quotaOpen(t, t.TempDir(), "quota", 10, "", func(c *StoreConfig) { c.QuotaHeadroom = 0 })
	if st, _ := s.QuotaStatus(ctx); st["policy"] != "reject" || s.quotaMark() != 9 {
		t.Errorf("defaults: %v, mark %d", st, s.quotaMark())
	}
	if _, err := quotaStore(t, 0, "decay").Evict(ctx, nil); !IsValidationError(err) ||
		!strings.Contains(err.Error(), "no quota is set") {
		t.Errorf("evicting to no target: %v", err)
	}
}

// What was evicted for one write was filled by another process before it got
// there, and the write was refused though more could go.
func TestRoomTakenByAnotherProcessIsMadeAgain(t *testing.T) {
	dir := t.TempDir()
	s, counting := quotaOpen(t, dir, "quota", 20, "decay", nil)
	other, _ := quotaOpen(t, dir, "quota", 0, "", nil)
	other.rawBackend, other.backend = s.rawBackend, &guardedBackend{Backend: s.rawBackend, s: other}
	ctx := context.Background()
	quotaFill(t, s, 20, 0)
	// A write counts the rows, and counts them again after each round of
	// eviction. The other writer takes the room before the first two of those.
	counting.counts.Store(0)
	counting.before = func(call int) {
		if call == 1 || call == 2 {
			n, _ := counting.Backend.Count(ctx)
			quotaFill(t, other, 20-n, 100*call)
		}
	}
	if _, _, _, err := s.Remember(ctx, "gets in all the same", RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	rounds := int(counting.counts.Load()) - 1
	if n, _ := counting.Backend.Count(ctx); rounds != 3 || n > 20 {
		t.Errorf("%d rounds, %d memories", rounds, n)
	}

	// With nothing left that may go there is no point in asking again.
	counting.before = nil
	n, _ := counting.Backend.Count(ctx)
	quotaFill(t, other, 20-n, 900)
	for _, m := range quotaMust(s.ListRecentPage(ctx, ListRecentOpts{})) {
		if err := s.backend.UpdateMetadata(ctx, m.ID, map[string]string{"pinned": "true"}); err != nil {
			t.Fatal(err)
		}
	}
	counting.counts.Store(0)
	_, _, _, err := s.Remember(ctx, "nothing may go", RememberOpts{})
	quotaFull(t, err)
	if rounds := int(counting.counts.Load()) - 1; rounds != 1 {
		t.Errorf("%d rounds for a store nothing may leave", rounds)
	}
}

// The decay engine and an eviction rank by one formula, feedback included.
func TestFeedbackCountsInAnEviction(t *testing.T) {
	firstOut := func(weight float32) int {
		s, _ := quotaOpen(t, t.TempDir(), "quota", 10, "decay", func(c *StoreConfig) { c.QuotaUtilityWeight = weight })
		ctx := context.Background()
		mems := quotaFill(t, s, 4, 0)
		for i, m := range mems {
			quotaAge(t, s, m, float64(i), nil)
		}
		if _, err := s.Feedback(ctx, []string{mems[0].ID}, FeedbackWrong, FeedbackOpts{}); err != nil {
			t.Fatal(err)
		}
		plan, err := s.EvictionPlan(ctx, intp(3))
		if err != nil || len(plan) != 1 {
			t.Fatalf("plan = %v, %v", plan, err)
		}
		for i, m := range mems {
			if m.ID == plan[0].ID {
				return i
			}
		}
		return -1
	}
	if got := firstOut(0); got != 3 {
		t.Errorf("deaf to feedback, memory %d goes first, want the oldest (3)", got)
	}
	if got := firstOut(1); got != 0 {
		t.Errorf("listening, memory %d goes first, want the one called wrong (0)", got)
	}
}

func TestDecayScoreIsTheFormulaOfTheEngine(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := Memory{Importance: 0.5, LastAccessed: float64(now.Unix()) - 10*quotaDay, AccessCount: 3}
	if got := DecayScore(m, now, 0.1, 0, 0); got < 0.1839 || got > 0.1840 {
		t.Errorf("plain score %v, want 0.5·e⁻¹", got)
	}
	if got := DecayScore(m, now, 0.1, 1, 0); got < 0.4389 || got > 0.4390 {
		t.Errorf("reinforced score %v, want 0.5·e⁻¹·(1+ln 4)", got)
	}
	m.FbNeg = 5
	if low, plain := DecayScore(m, now, 0.1, 0, 2), DecayScore(m, now, 0.1, 0, 0); low >= plain || low < plain*0.1-1e-6 {
		t.Errorf("with feedback against it %v, without %v: lower, though never by more than tenfold", low, plain)
	}
}

func TestMaintenanceEvictsOnlyThroughThePublicCalls(t *testing.T) {
	s := quotaStore(t, 5, "lru")
	s.cfg.MaxMemories = 0
	quotaFill(t, s, 10, 0)
	s.cfg.MaxMemories = 5 // a cap lowered since
	ctx := context.Background()
	st, _ := s.QuotaStatus(ctx)
	if st["used"] != 10 || st["pct"] != 200.0 {
		t.Fatalf("status = %v", st)
	}
	gone, err := s.Evict(ctx, nil)
	if n, _ := s.Count(ctx); err != nil || len(gone) != 6 || n != 4 {
		t.Errorf("evicted %d, %d left, %v", len(gone), n, err)
	}
	s.EnterReadOnly()
	if _, err := s.Evict(ctx, intp(0)); !errors.Is(err, ErrReadOnly) {
		t.Errorf("evicting from a read-only store: %v", err)
	}
}
