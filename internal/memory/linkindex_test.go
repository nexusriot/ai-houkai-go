package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// linkSpy is the backend under a store: it counts what is read and can fail
// the gateway's own reads.
type linkSpy struct {
	vector.Backend
	gets, scans   atomic.Int64
	failGatewayIO atomic.Bool
}

func (b *linkSpy) Get(ctx context.Context, ids []string) ([]vector.Item, error) {
	b.gets.Add(1)
	if b.failGatewayIO.Load() && inGateway(ctx) {
		return nil, errors.New("database is locked")
	}
	return b.Backend.Get(ctx, ids)
}

func (b *linkSpy) All(ctx context.Context) ([]vector.Item, error) {
	b.scans.Add(1)
	return b.Backend.All(ctx)
}

func (b *linkSpy) SearchDocuments(ctx context.Context, substr string, limit int) ([]vector.Item, error) {
	b.scans.Add(1)
	return b.Backend.SearchDocuments(ctx, substr, limit)
}

// openLinked opens a journaled store on dir/name, as one more process would.
func openLinked(t *testing.T, dir, name string, readOnly bool) (*MemoryStore, *linkSpy) {
	t.Helper()
	path := filepath.Join(dir, name)
	backend, err := vector.NewChromem(path, "links", 16)
	if err != nil {
		t.Fatal(err)
	}
	spy := &linkSpy{Backend: backend}
	cfg := DefaultStoreConfig(path, "links")
	cfg.JournalPath = filepath.Join(dir, name+".journal.log")
	cfg.ReadOnly = readOnly
	return NewMemoryStore(spy, &stubEmbedder{dim: 16}, cfg), spy
}

func newLinked(t *testing.T) (*MemoryStore, *linkSpy) {
	t.Helper()
	return openLinked(t, t.TempDir(), "store", false)
}

func linkedIDs(t *testing.T, s *MemoryStore, texts ...string) []string {
	t.Helper()
	items := make([]RememberItem, len(texts))
	for i, text := range texts {
		items[i].Text = text
	}
	mems, err := s.RememberMany(context.Background(), items, 128, PolicyIgnore, false)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(mems))
	for i, m := range mems {
		ids[i] = m.ID
	}
	return ids
}

func mustLink(t *testing.T, s *MemoryStore, src, dst, rel string) {
	t.Helper()
	if err := s.Link(context.Background(), src, dst, rel); err != nil {
		t.Fatal(err)
	}
}

func linksStatus(t *testing.T, s *MemoryStore) map[string]any {
	t.Helper()
	st, err := s.LinksStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// edgesOf is the (id, rel) pairs of neighbours, sorted.
func edgesOf(t *testing.T, s *MemoryStore, id, direction string, depth int) []string {
	t.Helper()
	got, err := s.Neighbors(context.Background(), id, "", direction, depth)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(got))
	for i, n := range got {
		out[i] = n.ID + " " + n.Rel
	}
	sort.Strings(out)
	return out
}

func pairs(idRel ...string) []string {
	out := make([]string, 0, len(idRel)/2)
	for i := 0; i < len(idRel); i += 2 {
		out = append(out, idRel[i]+" "+idRel[i+1])
	}
	sort.Strings(out)
	return out
}

// assertRight checks that what is stored is what the links say, row by row.
func assertRight(t *testing.T, s *MemoryStore) {
	t.Helper()
	ctx := context.Background()
	if !s.linksIndexed() {
		t.Fatal("the collection is not indexed")
	}
	scan, err := s.incomingScan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	items, err := s.rawBackend.All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Metadata[metaLinksInOverflow] == "true" {
			t.Errorf("%s overflowed", it.ID)
		}
		if !sameInLinkSet(parseInbound(it.Metadata[metaLinksIn]), scan[it.ID]) {
			t.Errorf("%s lists %v, the links say %v", it.ID, it.Metadata[metaLinksIn], scan[it.ID])
		}
		if n, _ := strconv.Atoi(it.Metadata[metaLinksInCount]); n != len(parseInbound(it.Metadata[metaLinksIn])) {
			t.Errorf("%s counts %d incoming links, lists %v", it.ID, n, it.Metadata[metaLinksIn])
		}
	}
	report, err := s.LinksReindex(ctx, true)
	if err != nil || len(report.Differing) != 0 {
		t.Errorf("check: differing %v, err %v", report.Differing, err)
	}
}

func linkStep(t *testing.T, s *MemoryStore, rng *rand.Rand, i int, archive string) {
	t.Helper()
	ctx := context.Background()
	items, err := s.rawBackend.All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(items))
	for j, it := range items {
		ids[j] = it.ID
	}
	sort.Strings(ids)
	ops := []string{"remember", "remember", "remember", "link", "link", "link", "link", "link", "link",
		"unlink", "supersede", "restore", "forget", "trash", "trash_restore", "merge",
		"edit", "undo", "undo", "forget_many", "import", "autolink"}
	op := ops[rng.Intn(len(ops))]
	if op == "remember" || len(ids) < 4 {
		if _, _, _, err := s.Remember(ctx, fmt.Sprintf("memory number %d", i), RememberOpts{}); err != nil {
			t.Fatal(err)
		}
		return
	}
	perm := rng.Perm(len(ids))
	a, b := ids[perm[0]], ids[perm[1]]
	// Refusals (a cycle, a merge of a fact) are part of the mix.
	switch op {
	case "link":
		mustLink(t, s, a, b, LinkRels[rng.Intn(len(LinkRels))])
	case "unlink":
		mems, _ := s.GetMany(ctx, ids)
		var links [][3]string
		for _, m := range mems {
			for _, l := range m.Links {
				links = append(links, [3]string{m.ID, l.To, l.Rel})
			}
		}
		if len(links) > 0 {
			l := links[rng.Intn(len(links))]
			rel := l[2]
			if rng.Intn(2) == 0 {
				rel = ""
			}
			if _, err := s.Unlink(ctx, l[0], l[1], rel); err != nil {
				t.Fatal(err)
			}
		}
	case "supersede":
		_ = s.Supersede(ctx, a, b)
	case "merge":
		_, _ = s.Merge(ctx, a, b, "")
	case "restore":
		_, _ = s.Restore(ctx, a)
	case "forget":
		_, _ = s.Forget(ctx, a)
	case "forget_many":
		_, _ = s.ForgetMany(ctx, []string{a, b})
	case "trash":
		_, _ = s.Trash(ctx, a)
	case "trash_restore":
		if entries, _ := s.TrashList(); len(entries) > 0 {
			_, _, _ = s.TrashRestore(ctx, entries[rng.Intn(len(entries))].MemoryID)
		}
	case "edit":
		_, _ = s.Edit(ctx, a, EditOpts{Text: strp(fmt.Sprintf("edited %d", i))})
	case "autolink":
		_, _ = s.rewriteAutolinks(ctx, byID(itemsToMemories(items)), []AutolinkEdge{{Src: a, Dst: b}}, "link")
	case "undo":
		if tail := s.Journal().Tail(12, ReadOpts{}); len(tail) > 0 {
			_, _ = s.Undo(ctx, tail[rng.Intn(len(tail))])
		}
	case "import":
		if _, err := os.Stat(archive); err != nil || rng.Intn(2) == 0 {
			if _, err := s.Export(ctx, archive, ExportOpts{}); err != nil {
				t.Fatal(err)
			}
		} else {
			policy := []ImportConflictPolicy{ImportSkip, ImportOverwrite, ImportRename}[rng.Intn(3)]
			if _, err := s.Import(ctx, archive, ImportOpts{OnConflict: policy}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestTheIndexFollowsAnySequenceOfChanges(t *testing.T) {
	for seed := range 8 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			s, _ := newLinked(t)
			rng := rand.New(rand.NewSource(int64(seed)))
			archive := filepath.Join(t.TempDir(), "again.ahkai")
			for i := range 100 {
				linkStep(t, s, rng, i, archive)
				if i%25 == 24 {
					assertRight(t, s)
				}
				if t.Failed() {
					t.Fatalf("wrong after step %d", i)
				}
			}
		})
	}
}

func TestReadsDoNotScanAnIndexedCollection(t *testing.T) {
	s, spy := newLinked(t)
	ctx := context.Background()
	ids := linkedIDs(t, s, "one", "two", "three", "four")
	a, b, c, d := ids[0], ids[1], ids[2], ids[3]
	mustLink(t, s, a, b, RelRefines)
	mustLink(t, s, b, c, RelRelated)
	mustLink(t, s, d, c, "example_of")
	spy.scans.Store(0)
	if got, want := edgesOf(t, s, c, "in", 1), pairs(b, RelRelated, d, "example_of"); !reflect.DeepEqual(got, want) {
		t.Errorf("into c: %v, want %v", got, want)
	}
	if got, want := edgesOf(t, s, b, "both", 1), pairs(a, RelRefines, c, RelRelated); !reflect.DeepEqual(got, want) {
		t.Errorf("around b: %v, want %v", got, want)
	}
	path, err := s.FindPath(ctx, a, d, 6)
	if want := []PathHop{{ID: a}, {ID: b, Rel: RelRefines}, {ID: c, Rel: RelRelated}, {ID: d, Rel: "example_of"}}; err != nil || !reflect.DeepEqual(path, want) {
		t.Errorf("path = %v, %v", path, err)
	}
	g, err := s.SubgraphDirected(ctx, []string{c}, 2, "in")
	if err != nil {
		t.Fatal(err)
	}
	var edges []string
	for _, e := range g.Edges {
		edges = append(edges, e.From+">"+e.To+" "+e.Rel)
	}
	sort.Strings(edges)
	want := []string{b + ">" + c + " " + RelRelated, d + ">" + c + " example_of", a + ">" + b + " " + RelRefines}
	sort.Strings(want)
	if !reflect.DeepEqual(edges, want) {
		t.Errorf("subgraph edges %v, want %v", edges, want)
	}
	if _, err := s.Merge(ctx, a, c, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := edgesOf(t, s, a, "in", 1), pairs(b, RelRelated, d, "example_of"); !reflect.DeepEqual(got, want) {
		t.Errorf("into the merged memory: %v, want %v", got, want)
	}
	if n := spy.scans.Load(); n != 0 {
		t.Errorf("%d scans of an indexed collection", n)
	}
	assertRight(t, s)
}

func TestSubgraphDirections(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	ids := linkedIDs(t, s, "one", "two", "three")
	a, b, c := ids[0], ids[1], ids[2]
	mustLink(t, s, a, b, "")
	mustLink(t, s, b, c, "")
	edges := func(direction string) []string {
		g, err := s.SubgraphDirected(ctx, []string{b}, 1, direction)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, e := range g.Edges {
			out = append(out, e.From+">"+e.To)
		}
		sort.Strings(out)
		return out
	}
	if got := edges("out"); !reflect.DeepEqual(got, []string{b + ">" + c}) {
		t.Errorf("out: %v", got)
	}
	if got := edges("in"); !reflect.DeepEqual(got, []string{a + ">" + b}) {
		t.Errorf("in: %v", got)
	}
	g, _ := s.SubgraphDirected(ctx, []string{b}, 1, "both")
	if len(g.Nodes) != 3 {
		t.Errorf("both ways: %d nodes", len(g.Nodes))
	}
	if g, err := s.Subgraph(ctx, []string{b}, 1); err != nil || len(g.Edges) != 1 || g.Edges[0].To != c {
		t.Errorf("Subgraph follows links as drawn: %+v %v", g.Edges, err)
	}
	if _, err := s.SubgraphDirected(ctx, []string{b}, 1, "sideways"); !IsValidationError(err) {
		t.Errorf("a bad direction: %v", err)
	}
}

func randomGraph(t *testing.T, s *MemoryStore, seed int64, n, edges int) []string {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	texts := make([]string, n)
	for i := range texts {
		texts[i] = fmt.Sprintf("node %d", i)
	}
	ids := linkedIDs(t, s, texts...)
	for range edges {
		p := rng.Perm(n)
		mustLink(t, s, ids[p[0]], ids[p[1]], LinkRels[rng.Intn(len(LinkRels))])
	}
	return ids
}

func TestAnUnindexedCollectionGivesTheSameAnswers(t *testing.T) {
	for seed := range int64(4) {
		s, _ := newLinked(t)
		ctx := context.Background()
		ids := randomGraph(t, s, seed, 25, 32)
		rng := rand.New(rand.NewSource(seed))
		var ends [][2]string
		for range 40 {
			p := rng.Perm(len(ids))
			ends = append(ends, [2]string{ids[p[0]], ids[p[1]]})
		}
		answers := func() [][]string {
			var out [][]string
			for _, id := range ids {
				var near []string
				for _, e := range edgesOf(t, s, id, "both", 2) {
					near = append(near, strings.Fields(e)[0])
				}
				sort.Strings(near)
				out = append(out, near, edgesOf(t, s, id, "in", 1))
			}
			var lengths []string
			for _, p := range ends {
				path, err := s.FindPath(ctx, p[0], p[1], 4)
				if err != nil {
					t.Fatal(err)
				}
				lengths = append(lengths, strconv.Itoa(len(path)))
			}
			return append(out, lengths)
		}
		indexed := answers()
		for _, p := range ends {
			path, _ := s.FindPath(ctx, p[0], p[1], 6)
			for i := 1; i < len(path); i++ {
				x, y, rel := path[i-1].ID, path[i].ID, path[i].Rel
				mems, _ := s.GetMany(ctx, []string{x, y})
				joined := false
				for _, m := range mems {
					for _, l := range m.Links {
						other := x
						if m.ID == x {
							other = y
						}
						joined = joined || l.Rel == rel && l.To == other
					}
				}
				if !joined {
					t.Fatalf("seed %d: the path %v takes a link that is not there (%s %s %s)", seed, path, x, rel, y)
				}
			}
		}
		if err := os.Remove(s.linksRecordPath()); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(answers(), indexed) {
			t.Errorf("seed %d: the scan and the index disagree", seed)
		}
	}
}

func TestAPathTakesFewReads(t *testing.T) {
	s, spy := newLinked(t)
	ctx := context.Background()
	ids := linkedIDs(t, s, "step 0", "step 1", "step 2", "step 3", "step 4", "step 5", "step 6")
	for i := 1; i < len(ids); i++ {
		mustLink(t, s, ids[i-1], ids[i], "")
	}
	spy.gets.Store(0)
	spy.scans.Store(0)
	path, err := s.FindPath(ctx, ids[0], ids[6], 6)
	if err != nil || len(path) != 7 {
		t.Fatalf("path = %v, %v", path, err)
	}
	for i, hop := range path {
		if hop.ID != ids[i] {
			t.Fatalf("path = %v", path)
		}
	}
	if short, _ := s.FindPath(ctx, ids[0], ids[6], 5); short != nil {
		t.Errorf("a path of 6 hops within 5: %v", short)
	}
	if spy.gets.Load() > 16 || spy.scans.Load() != 0 {
		t.Errorf("%d reads and %d scans", spy.gets.Load(), spy.scans.Load())
	}
}

// A link whose target was deleted stays on its source. Two such links to one
// deleted memory used to make a path between their sources, through it.
func TestAPathDoesNotLeadThroughADeletedMemory(t *testing.T) {
	for _, indexed := range []bool{true, false} {
		s, _ := newLinked(t)
		ctx := context.Background()
		ids := linkedIDs(t, s, "one", "gone", "three", "detour")
		a, gone, c, detour := ids[0], ids[1], ids[2], ids[3]
		mustLink(t, s, a, gone, "")
		mustLink(t, s, c, gone, "")
		if _, err := s.Forget(ctx, gone); err != nil {
			t.Fatal(err)
		}
		if !indexed {
			_ = os.Remove(s.linksRecordPath())
		}
		if path, err := s.FindPath(ctx, a, c, 6); err != nil || path != nil {
			t.Errorf("indexed=%v: a path through a deleted memory: %v %v", indexed, path, err)
		}
		mustLink(t, s, a, detour, RelRefines)
		mustLink(t, s, c, detour, RelRefines)
		path, err := s.FindPath(ctx, a, c, 6)
		if want := []PathHop{{ID: a}, {ID: detour, Rel: RelRefines}, {ID: c, Rel: RelRefines}}; err != nil || !reflect.DeepEqual(path, want) {
			t.Errorf("indexed=%v: path = %v, %v", indexed, path, err)
		}
		if got := edgesOf(t, s, a, "both", 2); !reflect.DeepEqual(got, pairs(detour, RelRefines, c, RelRefines)) {
			t.Errorf("indexed=%v: neighbours = %v", indexed, got)
		}
	}
}

func TestAnOldCollectionIsScannedUntilItIsIndexed(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	ids := linkedIDs(t, s, "one", "two")
	a, b := ids[0], ids[1]
	// Left as a version without the index would have it.
	if err := os.Remove(s.linksRecordPath()); err != nil {
		t.Fatal(err)
	}
	mustLink(t, s, a, b, "")
	rows, _ := s.rawBackend.Get(ctx, []string{b})
	if _, has := rows[0].Metadata[metaLinksIn]; has {
		t.Error("an unindexed collection got an index entry")
	}
	if got := edgesOf(t, s, b, "in", 1); !reflect.DeepEqual(got, pairs(a, RelRelated)) {
		t.Errorf("neighbours = %v", got)
	}
	if st := linksStatus(t, s); st["indexed"] != false {
		t.Errorf("status = %v", st)
	}
	if report, err := s.LinksReindex(ctx, true); err != nil || report.Built {
		t.Errorf("a check built the index: %+v %v", report, err)
	}
	first, err := s.LinksReindex(ctx, false)
	if err != nil || !first.Built || first.Edges != 1 || !reflect.DeepEqual(first.Differing, []string{b}) {
		t.Errorf("first build: %+v %v", first, err)
	}
	if again, _ := s.LinksReindex(ctx, false); len(again.Differing) != 0 {
		t.Errorf("second build changed %v", again.Differing)
	}
	if st := linksStatus(t, s); !reflect.DeepEqual(st, map[string]any{"indexed": true, "edges": 1, "overflowed": 0}) {
		t.Errorf("status = %v", st)
	}
	assertRight(t, s)
}

func TestCheckFindsADamagedList(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	ids := linkedIDs(t, s, "one", "two")
	a, b := ids[0], ids[1]
	mustLink(t, s, a, b, "")
	if err := s.backend.UpdateMetadata(ctx, b, map[string]string{
		metaLinksIn: `[{"from":"nobody","rel":"related"}]`}); err != nil {
		t.Fatal(err)
	}
	for range 2 { // checking repairs nothing
		if report, err := s.LinksReindex(ctx, true); err != nil || !reflect.DeepEqual(report.Differing, []string{b}) {
			t.Errorf("check: %+v %v", report, err)
		}
	}
	if _, err := s.LinksReindex(ctx, false); err != nil {
		t.Fatal(err)
	}
	assertRight(t, s)
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func TestWritesByAnOlderVersionAreNoticed(t *testing.T) {
	for _, c := range []struct {
		op    string
		after map[string]any
		stale bool
	}{
		{"link", nil, true}, {"forget", nil, true}, {"export", nil, false},
		{"remember", map[string]any{"links": []any{}}, false},
		{"remember", map[string]any{"links": []any{map[string]any{"to": "x", "rel": "related"}}}, true},
	} {
		dir := t.TempDir()
		s, _ := openLinked(t, dir, "store", false)
		linkedIDs(t, s, "one")
		// As a version from before entries were numbered writes it.
		line, err := encodeJournalEntry(JournalEntry{TS: lastEntry(t, s).TS + 60, Op: c.op, Actor: "lib",
			ID: "x", After: c.after, Meta: map[string]any{}, Scope: s.Journal().Scope})
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(s.Journal().Path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
		logged := captureLog(t)
		again, _ := openLinked(t, dir, "store", false)
		if got := linksStatus(t, again)["indexed"]; got != !c.stale {
			t.Errorf("%s %v: indexed = %v", c.op, c.after, got)
		}
		if strings.Contains(logged.String(), "out of date") != c.stale {
			t.Errorf("%s %v: log %q", c.op, c.after, logged.String())
		}
	}
}

func TestAnUncleanExitAndAReadOnlyStore(t *testing.T) {
	dir := t.TempDir()
	s, _ := openLinked(t, dir, "store", false)
	linkedIDs(t, s, "one")
	record := s.linksRecordPath()
	// The marker of a process that is gone.
	dead := strings.TrimSuffix(s.marker, strconv.Itoa(os.Getpid())) + "2147483646"
	if err := os.WriteFile(dead, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	reader, _ := openLinked(t, dir, "store", true)
	if linksStatus(t, reader)["indexed"] != false {
		t.Error("a reader trusts the index after a process died while writing")
	}
	if _, err := os.Stat(record); err != nil {
		t.Errorf("the record is not a reader's to remove: %v", err)
	}
	writer, _ := openLinked(t, dir, "store", false)
	if linksStatus(t, writer)["indexed"] != false {
		t.Error("a writer trusts the index after a process died while writing")
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("the record is still there: %v", err)
	}
}

func TestTheRecordMovesForwardSoThatOpeningStaysCheap(t *testing.T) {
	dir := t.TempDir()
	s, _ := openLinked(t, dir, "store", false)
	texts := make([]string, linksRecheckAfter+20)
	for i := range texts {
		texts[i] = fmt.Sprintf("row %d", i)
	}
	linkedIDs(t, s, texts...)
	again, _ := openLinked(t, dir, "store", false)
	record, err := sidecar.ReadJSON(again.linksRecordPath())
	if err != nil {
		t.Fatal(err)
	}
	if record["checked_seq"] != float64(len(texts)) || record["built_seq"] != float64(0) {
		t.Errorf("record = %v", record)
	}
}

func TestAFailedUpdateCostsTheIndexAndNotTheLink(t *testing.T) {
	s, spy := newLinked(t)
	ids := linkedIDs(t, s, "one", "two")
	a, b := ids[0], ids[1]
	logged := captureLog(t)
	spy.failGatewayIO.Store(true)
	mustLink(t, s, a, b, "")
	spy.failGatewayIO.Store(false)
	if linksStatus(t, s)["indexed"] != false || !strings.Contains(logged.String(), "out of date") {
		t.Errorf("the index is still trusted; log %q", logged.String())
	}
	if got := edgesOf(t, s, b, "in", 1); !reflect.DeepEqual(got, pairs(a, RelRelated)) {
		t.Errorf("the link was lost: %v", got)
	}
}

func TestARowWithVeryManyLinksIsScannedFor(t *testing.T) {
	inboundCap = 20
	defer func() { inboundCap = InboundCap }()
	s, _ := newLinked(t)
	ctx := context.Background()
	hub := linkedIDs(t, s, "hub")[0]
	texts := make([]string, 26)
	for i := range texts {
		texts[i] = fmt.Sprintf("spoke %d", i)
	}
	others := linkedIDs(t, s, texts...)
	for _, o := range others[:20] {
		mustLink(t, s, o, hub, "")
	}
	if st := linksStatus(t, s); st["overflowed"] != 0 || st["edges"] != 20 {
		t.Errorf("at the cap: %v", st)
	}
	for _, o := range others[20:] {
		mustLink(t, s, o, hub, "")
	}
	if st := linksStatus(t, s); st["overflowed"] != 1 {
		t.Errorf("past the cap: %v", st)
	}
	rows, _ := s.rawBackend.Get(ctx, []string{hub})
	if got := rows[0].Metadata[metaLinksIn]; got != "" {
		t.Errorf("an overflowed row still lists %q", got)
	}
	var want []string
	for _, o := range others {
		want = append(want, o, RelRelated)
	}
	if got := edgesOf(t, s, hub, "in", 1); !reflect.DeepEqual(got, pairs(want...)) {
		t.Errorf("%d neighbours of the hub", len(got))
	}
	for _, o := range others[:20] {
		if _, err := s.Unlink(ctx, o, hub, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := edgesOf(t, s, hub, "in", 1); len(got) != 6 {
		t.Errorf("%d neighbours left", len(got))
	}
	if _, err := s.LinksReindex(ctx, false); err != nil {
		t.Fatal(err)
	}
	if st := linksStatus(t, s); !reflect.DeepEqual(st, map[string]any{"indexed": true, "edges": 6, "overflowed": 0}) {
		t.Errorf("after the rebuild: %v", st)
	}
	assertRight(t, s)
}

func TestAnEditCanBeUndoneAfterSomebodyLinksToIt(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	ids := linkedIDs(t, s, "before", "other")
	a, b := ids[0], ids[1]
	if _, err := s.Edit(ctx, a, EditOpts{Text: strp("after")}); err != nil {
		t.Fatal(err)
	}
	entry := lastEntry(t, s)
	mustLink(t, s, b, a, "")
	if ok, err := s.Undo(ctx, entry); err != nil || !ok {
		t.Fatalf("undo = %v, %v", ok, err)
	}
	if m, _ := s.GetByID(ctx, a); m.Text != "before" {
		t.Errorf("text = %q", m.Text)
	}
	assertRight(t, s)
	if got := edgesOf(t, s, a, "in", 1); !reflect.DeepEqual(got, pairs(b, RelRelated)) {
		t.Errorf("who points at it: %v", got)
	}
}

func TestAStaleCopyDoesNotEraseIncomingLinks(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	ids := linkedIDs(t, s, "one", "two")
	a, b := ids[0], ids[1]
	stale, err := s.GetByID(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	mustLink(t, s, a, b, "")
	stale.Tags = []string{"late"}
	if err := s.UpdateMemory(ctx, stale, false); err != nil {
		t.Fatal(err)
	}
	assertRight(t, s)
	// Rewritten whole, text and all, the row keeps its list as well.
	stale.Text = "two, said again"
	if err := s.UpdateMemory(ctx, stale, true); err != nil {
		t.Fatal(err)
	}
	assertRight(t, s)
	if got := edgesOf(t, s, b, "in", 1); !reflect.DeepEqual(got, pairs(a, RelRelated)) {
		t.Errorf("who points at it: %v", got)
	}
}

func TestNothingDerivedLeavesInSnapshots(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	ids := linkedIDs(t, s, "one", "two")
	a, b := ids[0], ids[1]
	mustLink(t, s, a, b, "")
	mem, _ := s.GetByID(ctx, b)
	if got := mem.inbound(); !reflect.DeepEqual(got, []InLink{{a, RelRelated}}) {
		t.Errorf("inbound = %v", got)
	}
	for key := range mem.ToDict() {
		if strings.Contains(key, "links_in") || key == "inbound" {
			t.Errorf("the snapshot carries %q", key)
		}
	}
	for key := range MemoryToMetadata(mem) {
		if strings.HasPrefix(key, "links_in") {
			t.Errorf("the metadata carries %q", key)
		}
	}
}

func TestImportIntoAnEmptyStoreAndRebuildingVectors(t *testing.T) {
	dir := t.TempDir()
	s, _ := openLinked(t, dir, "store", false)
	ctx := context.Background()
	randomGraph(t, s, 3, 25, 32)
	archive := filepath.Join(dir, "all.ahkai")
	if _, err := s.Export(ctx, archive, ExportOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RebuildVectors(ctx); err != nil {
		t.Fatal(err)
	}
	assertRight(t, s)
	for _, policy := range []ImportConflictPolicy{ImportSkip, ImportOverwrite, ImportRename, ImportErrorPolicy} {
		target, spy := openLinked(t, dir, "target-"+string(policy), false)
		if sum, err := target.Import(ctx, archive, ImportOpts{OnConflict: policy}); err != nil || sum.Imported != 25 {
			t.Fatalf("%s: %+v %v", policy, sum, err)
		}
		if n := spy.scans.Load(); n != 0 {
			t.Errorf("%s: %d scans to index a file read whole", policy, n)
		}
		assertRight(t, target)
		if st := linksStatus(t, target); st["edges"] == 0 {
			t.Errorf("%s: no links indexed: %v", policy, st)
		}
		if _, err := target.Nuke(ctx); err != nil {
			t.Fatal(err)
		}
		if st := linksStatus(t, target); !reflect.DeepEqual(st, map[string]any{"indexed": true, "edges": 0, "overflowed": 0}) {
			t.Errorf("%s: after nuke %v", policy, st)
		}
	}
}

func TestAStoreThatWasNotIndexedStaysSoAfterAnImport(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	linkedIDs(t, s, "one")
	archive := filepath.Join(t.TempDir(), "all.ahkai")
	if _, err := s.Export(ctx, archive, ExportOpts{}); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(s.linksRecordPath())
	if _, err := s.Import(ctx, archive, ImportOpts{OnConflict: ImportRename}); err != nil {
		t.Fatal(err)
	}
	if linksStatus(t, s)["indexed"] != false {
		t.Error("an import indexed a collection that was not")
	}
}

// Links from rows already there to rows the file brings count as well.
func TestAnImportFindsTheLinksThatWaitedForItsRows(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	others := linkedIDs(t, s, "stays 0", "stays 1", "stays 2", "stays 3")
	away := linkedIDs(t, s, "goes 0", "goes 1", "goes 2")
	for _, id := range away {
		if _, err := s.Edit(ctx, id, EditOpts{Tags: []string{"go"}}); err != nil {
			t.Fatal(err)
		}
	}
	mustLink(t, s, others[0], away[0], RelRefines)
	mustLink(t, s, away[1], others[1], "example_of")
	mustLink(t, s, away[1], away[2], "")
	archive := filepath.Join(t.TempDir(), "some.ahkai")
	if _, err := s.Export(ctx, archive, ExportOpts{Tags: []string{"go"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ForgetMany(ctx, away); err != nil || n != 3 {
		t.Fatalf("forgot %d, %v", n, err)
	}
	assertRight(t, s)
	if sum, err := s.Import(ctx, archive, ImportOpts{}); err != nil || sum.Imported != 3 {
		t.Fatalf("import = %+v, %v", sum, err)
	}
	assertRight(t, s)
	if got := edgesOf(t, s, away[0], "in", 1); !reflect.DeepEqual(got, pairs(others[0], RelRefines)) {
		t.Errorf("who points at the row that came back: %v", got)
	}
	if got := edgesOf(t, s, others[1], "in", 1); !reflect.DeepEqual(got, pairs(away[1], "example_of")) {
		t.Errorf("who points at the row that stayed: %v", got)
	}
}

func TestAnImportThatWritesNothingLeavesTheIndexAlone(t *testing.T) {
	s, spy := newLinked(t)
	ctx := context.Background()
	randomGraph(t, s, 7, 25, 32)
	archive := filepath.Join(t.TempDir(), "all.ahkai")
	if _, err := s.Export(ctx, archive, ExportOpts{}); err != nil {
		t.Fatal(err)
	}
	record, _ := os.ReadFile(s.linksRecordPath())
	if sum, err := s.Import(ctx, archive, ImportOpts{OnConflict: ImportSkip}); err != nil || sum.Imported != 0 {
		t.Fatalf("import = %+v, %v", sum, err)
	}
	spy.scans.Store(0)
	if _, err := s.Import(ctx, archive, ImportOpts{OnConflict: ImportOverwrite, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if now, _ := os.ReadFile(s.linksRecordPath()); !bytes.Equal(now, record) || spy.scans.Load() != 0 {
		t.Errorf("the index was touched (scans: %d)", spy.scans.Load())
	}
	assertRight(t, s)
	// Written over itself, every row keeps the list of who points at it.
	if sum, err := s.Import(ctx, archive, ImportOpts{OnConflict: ImportOverwrite}); err != nil || sum.Overwritten != 25 {
		t.Fatalf("overwrite = %+v, %v", sum, err)
	}
	assertRight(t, s)
}

// An import writes the other ends of its links at its end. One that dies
// before leaves its in-flight marker, which says not to trust the index.
func TestAnImportCutShortLeavesNoIndexThatIsWrong(t *testing.T) {
	dir := t.TempDir()
	s, _ := openLinked(t, dir, "store", false)
	ctx := context.Background()
	randomGraph(t, s, 9, 25, 32)
	archive := filepath.Join(dir, "all.ahkai")
	if _, err := s.Export(ctx, archive, ExportOpts{}); err != nil {
		t.Fatal(err)
	}
	target, spy := openLinked(t, dir, "target", false)
	// Every row is written; the step that lists incoming links fails.
	spy.failGatewayIO.Store(true)
	captureLog(t)
	if sum, err := target.Import(ctx, archive, ImportOpts{}); err != nil || sum.Imported != 25 {
		t.Fatalf("import = %+v, %v", sum, err)
	}
	spy.failGatewayIO.Store(false)
	if n, _ := target.Count(ctx); n != 25 || linksStatus(t, target)["indexed"] != false {
		t.Fatalf("%d rows, status %v", n, linksStatus(t, target))
	}
	if _, err := target.LinksReindex(ctx, false); err != nil {
		t.Fatal(err)
	}
	assertRight(t, target)
}

func TestAReadOnlyStoreTakesNoImportEvenOfWhatItHas(t *testing.T) {
	s, _ := newLinked(t)
	ctx := context.Background()
	linkedIDs(t, s, "one")
	archive := filepath.Join(t.TempDir(), "all.ahkai")
	if _, err := s.Export(ctx, archive, ExportOpts{}); err != nil {
		t.Fatal(err)
	}
	s.EnterReadOnly()
	if _, err := s.Import(ctx, archive, ImportOpts{OnConflict: ImportSkip}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("err = %v", err)
	}
	if sum, err := s.Import(ctx, archive, ImportOpts{DryRun: true}); err != nil || sum.Skipped != 1 {
		t.Errorf("dry run = %+v, %v", sum, err)
	}
	if _, err := s.LinksReindex(ctx, false); !errors.Is(err, ErrReadOnly) {
		t.Errorf("reindex on a read-only store: %v", err)
	}
}

// Two stores on one collection, as two processes: neither loses the other's
// entry on a destination they both link to.
func TestTwoWritersLinkingToOneMemoryLoseNeither(t *testing.T) {
	dir := t.TempDir()
	first, _ := openLinked(t, dir, "store", false)
	second, _ := openLinked(t, dir, "store", false)
	ids := linkedIDs(t, first, "hub", "a", "b", "c", "d", "e", "f")
	hub, spokes := ids[0], ids[1:]
	done := make(chan error, 2)
	for i, s := range []*MemoryStore{first, second} {
		go func() {
			for _, src := range spokes[i*3 : i*3+3] {
				if err := s.Link(context.Background(), src, hub, ""); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	assertRight(t, first)
	if got := edgesOf(t, first, hub, "in", 1); len(got) != 6 {
		t.Errorf("%d of 6 links are listed", len(got))
	}
}
