package memory_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/decay"
	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const effDim = 64

// cost is what an operation asked of its dependencies.
type cost struct{ requests, texts, reads, scans, writes int64 }

// meter counts requests to a hosted embedder and operations on the backend.
type meter struct {
	vector.Backend
	requests, texts, reads, scans, writes atomic.Int64
	refuse                                atomic.Bool // texts with TOOLONG in them
}

func (m *meter) now() cost {
	return cost{m.requests.Load(), m.texts.Load(), m.reads.Load(), m.scans.Load(), m.writes.Load()}
}

func (m *meter) Add(ctx context.Context, items []vector.Item) error {
	m.writes.Add(1)
	return m.Backend.Add(ctx, items)
}
func (m *meter) UpdateMetadata(ctx context.Context, id string, meta map[string]string) error {
	m.writes.Add(1)
	return m.Backend.UpdateMetadata(ctx, id, meta)
}
func (m *meter) UpdateMetadataMany(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	m.writes.Add(1)
	return m.Backend.UpdateMetadataMany(ctx, patches)
}
func (m *meter) Delete(ctx context.Context, ids []string) error {
	m.writes.Add(1)
	return m.Backend.Delete(ctx, ids)
}
func (m *meter) Get(ctx context.Context, ids []string) ([]vector.Item, error) {
	m.reads.Add(1)
	return m.Backend.Get(ctx, ids)
}
func (m *meter) Query(ctx context.Context, v []float32, k int) ([]vector.Hit, error) {
	m.reads.Add(1)
	return m.Backend.Query(ctx, v, k)
}
func (m *meter) SearchDocuments(ctx context.Context, sub string, limit int) ([]vector.Item, error) {
	m.scans.Add(1)
	return m.Backend.SearchDocuments(ctx, sub, limit)
}
func (m *meter) SearchMetadata(ctx context.Context, where map[string]string, limit int) ([]vector.Item, error) {
	m.scans.Add(1)
	return m.Backend.SearchMetadata(ctx, where, limit)
}
func (m *meter) All(ctx context.Context) ([]vector.Item, error) {
	m.scans.Add(1)
	return m.Backend.All(ctx)
}

// newMetered opens an empty store on an embedder that speaks HTTP.
func newMetered(tb testing.TB) (*memory.MemoryStore, *meter) {
	tb.Helper()
	m := &meter{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.requests.Add(1)
		for _, text := range req.Input {
			if m.refuse.Load() && strings.Contains(text, "TOOLONG") {
				http.Error(w, "input is too long", http.StatusBadRequest)
				return
			}
		}
		m.texts.Add(int64(len(req.Input)))
		type row struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]row, len(req.Input))
		for i, text := range req.Input {
			data[i] = row{i, bagOfWords(text)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	tb.Cleanup(srv.Close)
	dir := filepath.Join(tb.TempDir(), "store")
	b, err := vector.NewChromem(dir, "eff", effDim)
	if err != nil {
		tb.Fatal(err)
	}
	m.Backend = b
	cfg := memory.DefaultStoreConfig(dir, "eff")
	cfg.EmbeddingModel = "test"
	return memory.NewMemoryStore(m, embed.NewOpenAICompatible("k", "test", srv.URL), cfg), m
}

// bagOfWords places texts that share words near each other.
func bagOfWords(text string) []float32 {
	v := make([]float32, effDim)
	for _, w := range strings.Fields(strings.ToLower(text)) {
		h := int64(7)
		for _, c := range w {
			h = h*31 + int64(c)
		}
		r := rand.New(rand.NewSource(h))
		for i := range v {
			v[i] += float32(r.NormFloat64())
		}
	}
	return v
}

func must[T any](tb testing.TB) func(T, error) T {
	return func(v T, err error) T {
		tb.Helper()
		if err != nil {
			tb.Fatal(err)
		}
		return v
	}
}

func fill(tb testing.TB, s *memory.MemoryStore, label string, n int, o memory.RememberOpts) []string {
	tb.Helper()
	items := make([]memory.RememberItem, n)
	for i := range items {
		items[i] = memory.RememberItem{Text: fmt.Sprintf("%s item %d about topic%d", label, i, i%17), RememberOpts: o}
	}
	mems := must[[]memory.Memory](tb)(s.RememberMany(context.Background(), items, 128, memory.PolicyIgnore, false))
	ids := make([]string, n)
	for i, m := range mems {
		ids[i] = m.ID
	}
	return ids
}

type effCase struct {
	name string
	// max is what the operation may cost, whatever the number of rows.
	max cost
	// prepare makes the rows and returns the operation to measure.
	prepare func(tb testing.TB, s *memory.MemoryStore) func()
}

var effCases = []effCase{
	{"recall 10", cost{1, 1, 1, 0, 1}, func(tb testing.TB, s *memory.MemoryStore) func() {
		return func() {
			hits := must[[]memory.MemoryWithScore](tb)(s.Recall(context.Background(), "base item topic3", 10, memory.RecallOpts{Mode: memory.ModeHybrid}))
			if len(hits) != 10 {
				tb.Fatalf("%d hits", len(hits))
			}
		}
	}},
	{"same question 5 times", cost{1, 1, 5, 0, 5}, func(tb testing.TB, s *memory.MemoryStore) func() {
		return func() {
			for range 5 {
				must[[]memory.MemoryWithScore](tb)(s.Recall(context.Background(), "base item topic3", 10, memory.RecallOpts{}))
			}
		}
	}},
	{"recall with linked rows", cost{1, 1, 2, 0, 1}, func(tb testing.TB, s *memory.MemoryStore) func() {
		ids := fill(tb, s, "hub", 30, memory.RememberOpts{})
		for i := range 10 {
			for j := range 2 {
				if err := s.Link(context.Background(), ids[i], ids[10+i*2+j], memory.RelRefines); err != nil {
					tb.Fatal(err)
				}
			}
		}
		return func() {
			must[[]memory.MemoryWithScore](tb)(s.Recall(context.Background(), "hub item", 10, memory.RecallOpts{
				Expand: &memory.ExpandSpec{Rels: []string{memory.RelRefines}, Depth: 1, Cap: 20, Score: 0.7, Decay: 1}}))
		}
	}},
	{"conflicts of one memory", cost{0, 0, 2, 0, 0}, func(tb testing.TB, s *memory.MemoryStore) func() {
		id := fill(tb, s, "suspect", 1, memory.RememberOpts{})[0]
		return func() { must[[]memory.Conflict](tb)(s.FindConflicts(context.Background(), id, 0)) }
	}},
	{"checkpoint: 10 items and a diary entry", cost{1, 11, 10, 1, 1}, func(tb testing.TB, s *memory.MemoryStore) func() {
		items := make([]memory.CheckpointItem, 10)
		for i := range items {
			items[i].Text = fmt.Sprintf("lesson%d learned%d from%d", i, i, i)
		}
		return func() {
			res := must[memory.CheckpointResult](tb)(s.Checkpoint(context.Background(), items,
				&memory.DiaryEntry{Agent: "me", Entry: "a day of lessons"}, 0.9))
			if res.Added != 10 || res.DiaryID == nil {
				tb.Fatalf("checkpoint = %+v", res)
			}
		}
	}},
	// The scan looks for links that already point at what the file brings.
	{"import 300 rows without vectors", cost{3, 300, 1, 1, 3}, func(tb testing.TB, s *memory.MemoryStore) func() {
		other, _ := newMetered(tb)
		fill(tb, other, "moved", 300, memory.RememberOpts{})
		path := filepath.Join(tb.TempDir(), "x.ahkai")
		must[memory.ExportSummary](tb)(other.Export(context.Background(), path, memory.ExportOpts{IncludeVectors: false}))
		return func() {
			sum := must[memory.ImportSummary](tb)(s.Import(context.Background(), path, memory.ImportOpts{OnConflict: memory.ImportSkip}))
			if sum.Imported != 300 {
				tb.Fatalf("import = %+v", sum)
			}
		}
	}},
	{"purge 100 expired", cost{0, 0, 1, 2, 1}, func(tb testing.TB, s *memory.MemoryStore) func() {
		past := 1.0
		fill(tb, s, "gone", 100, memory.RememberOpts{ExpiresAt: &past})
		return func() {
			if got := must[[]memory.Memory](tb)(s.PurgeExpired(context.Background(), 0, false)); len(got) != 100 {
				tb.Fatalf("purged %d", len(got))
			}
		}
	}},
	{"decay prunes 100", cost{0, 0, 1, 2, 1}, func(tb testing.TB, s *memory.MemoryStore) func() {
		fill(tb, s, "faded", 100, memory.RememberOpts{Importance: memory.Float32Ptr(0)})
		return func() {
			got := must[[]memory.Memory](tb)(decay.New(s, 0.1, 0.05, nil, 0).Prune(context.Background(), false))
			if len(got) != 100 {
				tb.Fatalf("pruned %d", len(got))
			}
		}
	}},
	{"rename a tag on 100", cost{0, 0, 0, 1, 1}, func(tb testing.TB, s *memory.MemoryStore) func() {
		fill(tb, s, "tagged", 100, memory.RememberOpts{Tags: []string{"old"}})
		return func() {
			if n := must[int](tb)(s.RenameTag(context.Background(), "old", "new")); n != 100 {
				tb.Fatalf("renamed %d", n)
			}
		}
	}},
	// A row lists its incoming links too: a read per hop and no scan.
	{"neighbours, 2 hops both ways", cost{0, 0, 3, 0, 0}, func(tb testing.TB, s *memory.MemoryStore) func() {
		ids := fill(tb, s, "node", 21, memory.RememberOpts{})
		for i := 1; i <= 10; i++ {
			for _, e := range [][2]string{{ids[i], ids[0]}, {ids[i], ids[10+i]}} {
				if err := s.Link(context.Background(), e[0], e[1], memory.RelRelated); err != nil {
					tb.Fatal(err)
				}
			}
		}
		return func() {
			if got := must[[]memory.NeighborResult](tb)(s.Neighbors(context.Background(), ids[0], "", "both", 2)); len(got) != 20 {
				tb.Fatalf("%d neighbours", len(got))
			}
		}
	}},
	{"subgraph of 21", cost{0, 0, 3, 0, 0}, func(tb testing.TB, s *memory.MemoryStore) func() {
		ids := fill(tb, s, "node", 21, memory.RememberOpts{})
		for i := 1; i <= 10; i++ {
			for _, e := range [][2]string{{ids[0], ids[i]}, {ids[i], ids[10+i]}} {
				if err := s.Link(context.Background(), e[0], e[1], memory.RelRelated); err != nil {
					tb.Fatal(err)
				}
			}
		}
		return func() {
			if g := must[memory.Graph](tb)(s.Subgraph(context.Background(), ids[:1], 2)); len(g.Nodes) != 21 {
				tb.Fatalf("%d nodes", len(g.Nodes))
			}
		}
	}},
	{"new paragraph atop a 100-chunk file", cost{1, 1, 0, 1, 2}, func(tb testing.TB, s *memory.MemoryStore) func() {
		one := 1
		file := func(text string) {
			res := must[memory.IngestResult](tb)(s.Ingest(context.Background(), text, memory.IngestOpts{Source: "file:/x.md", MinChars: &one}))
			if !res.Complete || res.Added == 0 {
				tb.Fatalf("ingest = %+v", res)
			}
		}
		var b strings.Builder
		for i := range 100 {
			fmt.Fprintf(&b, "Paragraph %d of the document says something.\n\n", i)
		}
		file(b.String())
		return func() { file("A new opening paragraph.\n\n" + b.String()) }
	}},
	{"restate 40 facts", cost{1, 40, 200, 200, 200}, func(tb testing.TB, s *memory.MemoryStore) func() {
		plan := memory.FactPlan{Kind: "facts"}
		for i := range 40 {
			r := must[memory.FactResult](tb)(s.FactAssert(context.Background(), fmt.Sprintf("service%d", i), "is_run_by", fmt.Sprintf("team%d", i), memory.FactOpts{}))
			plan.Facts = append(plan.Facts, memory.FactRewrite{ID: r.Memory.ID, NewPredicate: "owns", NewObject: fmt.Sprintf("thing%d", i)})
		}
		return func() {
			applied, _, err := s.ApplyFactNormalize(context.Background(), plan, true)
			if err != nil || applied != 40 {
				tb.Fatalf("applied %d, %v", applied, err)
			}
		}
	}},
	// The read is of the one row they point at, whose list they join.
	{"apply 100 suggested links", cost{0, 0, 1, 1, 1}, func(tb testing.TB, s *memory.MemoryStore) func() {
		ids := fill(tb, s, "node", 101, memory.RememberOpts{})
		plan := memory.LinkPlan{Kind: "autolinks"}
		for _, id := range ids[1:] {
			plan.Links = append(plan.Links, memory.LinkProposal{Src: id, Dst: ids[0]})
		}
		return func() {
			applied, _, err := s.ApplyAutolinks(context.Background(), plan, true)
			if err != nil || applied != 100 {
				tb.Fatalf("applied %d, %v", applied, err)
			}
		}
	}},
	{"re-assert 50 known texts", cost{0, 0, 0, 1, 1}, func(tb testing.TB, s *memory.MemoryStore) func() {
		fill(tb, s, "known", 50, memory.RememberOpts{})
		return func() {
			items := make([]memory.RememberItem, 50)
			for i := range items {
				items[i].Text = fmt.Sprintf("known item %d about topic%d", i, i%17)
			}
			must[[]memory.Memory](tb)(s.RememberMany(context.Background(), items, 128, memory.PolicyIgnore, true))
		}
	}},
}

// TestOperationCost keeps requests and storage operations from growing with
// the rows an operation covers. With EFFICIENCY_ROWS it also prints a table of
// costs and times over a store of that size.
func TestOperationCost(t *testing.T) {
	rows, report := 60, os.Getenv("EFFICIENCY_ROWS")
	if report != "" {
		if _, err := fmt.Sscan(report, &rows); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range effCases {
		t.Run(c.name, func(t *testing.T) {
			var took []time.Duration
			var got cost
			for range map[bool]int{true: 3, false: 1}[report != ""] {
				s, m := newMetered(t)
				fill(t, s, "base", rows, memory.RememberOpts{Importance: memory.Float32Ptr(1)})
				do := c.prepare(t, s)
				before, start := m.now(), time.Now()
				do()
				took = append(took, time.Since(start))
				after := m.now()
				got = cost{after.requests - before.requests, after.texts - before.texts,
					after.reads - before.reads, after.scans - before.scans, after.writes - before.writes}
			}
			if report != "" {
				best := took[0]
				for _, d := range took {
					best = min(best, d)
				}
				fmt.Printf("ROW|%s|%d|%d|%d|%d|%d|%.2f\n", c.name, got.requests, got.texts, got.reads,
					got.scans, got.writes, float64(best.Microseconds())/1000)
				return
			}
			if got.requests > c.max.requests || got.texts > c.max.texts || got.reads > c.max.reads ||
				got.scans > c.max.scans || got.writes > c.max.writes {
				t.Errorf("cost %+v, want at most %+v", got, c.max)
			}
		})
	}
}

// TestQueryCache: a remembered vector must not outlive the model it came from.
func TestQueryCache(t *testing.T) {
	ctx := context.Background()
	s, m := newMetered(t)
	fill(t, s, "base", 3, memory.RememberOpts{})
	ask := func(q string) int64 {
		before := m.requests.Load()
		must[[]memory.MemoryWithScore](t)(s.Recall(ctx, q, 2, memory.RecallOpts{}))
		return m.requests.Load() - before
	}
	if first, again, other := ask("base item"), ask("base item"), ask("Base item"); first != 1 || again != 0 || other != 1 {
		t.Errorf("requests = %d, %d, %d; want 1, 0, 1", first, again, other)
	}
	for i := range 300 {
		ask(fmt.Sprint("filler ", i))
	}
	if n := ask("base item"); n != 1 {
		t.Errorf("an old query took %d requests: the cache has no bound", n)
	}
	must[int](t)(s.RebuildVectors(ctx))
	if n := ask("base item"); n != 1 {
		t.Errorf("after a rebuild the query took %d requests, want 1", n)
	}
}

// TestImportIsolatesARefusedText: one bad text must cost its row only.
func TestImportIsolatesARefusedText(t *testing.T) {
	ctx := context.Background()
	src, _ := newMetered(t)
	fill(t, src, "fine", 20, memory.RememberOpts{})
	fill(t, src, "TOOLONG", 1, memory.RememberOpts{})
	path := filepath.Join(t.TempDir(), "x.ahkai")
	must[memory.ExportSummary](t)(src.Export(ctx, path, memory.ExportOpts{}))
	dst, m := newMetered(t)
	m.refuse.Store(true)
	sum := must[memory.ImportSummary](t)(dst.Import(ctx, path, memory.ImportOpts{OnConflict: memory.ImportSkip}))
	if sum.Imported != 20 || len(sum.Errors) != 1 {
		t.Errorf("imported %d with errors %v, want 20 and 1", sum.Imported, sum.Errors)
	}
	if n := m.requests.Load(); n > 12 {
		t.Errorf("%d requests to find one bad text among 21", n)
	}
	sum = must[memory.ImportSummary](t)(dst.Import(ctx, path, memory.ImportOpts{OnConflict: memory.ImportOverwrite}))
	if sum.Overwritten != 20 || sum.Imported != 0 {
		t.Errorf("second import = %+v", sum)
	}
}

// TestConnectionsAreReused: a handshake per request would cost more than the
// embedding.
func TestConnectionsAreReused(t *testing.T) {
	var opened atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		row, _ := json.Marshal(bagOfWords("x"))
		if r.URL.Path == "/api/embed" {
			fmt.Fprintf(w, `{"embeddings":[%s]}`+"\n", row)
			return
		}
		fmt.Fprintf(w, `{"data":[{"index":0,"embedding":%s}]}`+"\n", row)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	for _, e := range []embed.Embedder{embed.NewOllama(srv.URL, "m"), embed.NewOpenAICompatible("k", "m", srv.URL)} {
		opened.Store(0)
		for range 5 {
			must[[][]float32](t)(e.Embed(context.Background(), []string{"x"}))
		}
		if n := opened.Load(); n > 1 {
			t.Errorf("%T opened %d connections for 5 requests", e, n)
		}
	}
}
