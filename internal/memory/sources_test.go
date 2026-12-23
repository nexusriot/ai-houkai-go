package memory

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const srcDoc = "text:doc"

var srcCtx = context.Background()

// srcEmbedder hashes a text into a signed unit vector and records each call.
type srcEmbedder struct {
	dim   int
	calls [][]string
	err   error
}

func (e *srcEmbedder) Dim() int { return e.dim }

func (e *srcEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.calls = append(e.calls, slices.Clone(texts))
	if e.err != nil {
		return nil, e.err
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		v, norm := make([]float32, e.dim), 0.0
		for j := range v {
			sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s", j, text)))
			x := float64(int32(binary.LittleEndian.Uint32(sum[:]))) / math.MaxInt32
			v[j] = float32(x)
			norm += x * x
		}
		for j := range v {
			v[j] /= float32(math.Sqrt(norm))
		}
		out[i] = v
	}
	return out, nil
}

// srcBackend counts writes and, given a budget, fails at every later one:
// before applying it, or after.
type srcBackend struct {
	*vector.ChromemBackend
	ops     []string
	limited bool
	left    int
	applied bool // the write that fails still reaches the disk
}

var errSrcCrash = errors.New("crash")

func (b *srcBackend) write(op string, do func() error) error {
	b.ops = append(b.ops, op)
	if b.limited {
		if b.left == 0 {
			if b.applied {
				b.applied = false // only the first failing write lands
				if err := do(); err != nil {
					return err
				}
			}
			return errSrcCrash
		}
		b.left--
	}
	return do()
}

func (b *srcBackend) Add(ctx context.Context, items []vector.Item) error {
	return b.write("add", func() error { return b.ChromemBackend.Add(ctx, items) })
}
func (b *srcBackend) UpdateMetadata(ctx context.Context, id string, meta map[string]string) error {
	return b.write("update", func() error { return b.ChromemBackend.UpdateMetadata(ctx, id, meta) })
}
func (b *srcBackend) UpdateMetadataMany(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	for i, p := range patches { // a crash can fall between any two rows
		if err := b.UpdateMetadata(ctx, p.ID, p.Meta); err != nil {
			return i, err
		}
	}
	return len(patches), nil
}
func (b *srcBackend) Delete(ctx context.Context, ids []string) error {
	return b.write("delete", func() error { return b.ChromemBackend.Delete(ctx, ids) })
}

type srcStore struct {
	*MemoryStore
	t   *testing.T
	emb *srcEmbedder
	db  *srcBackend
}

// srcOpen opens collection "docs" of the store directory dir.
func srcOpen(t *testing.T, dir string, dim int, change func(*StoreConfig)) *srcStore {
	t.Helper()
	b, err := vector.NewChromem(dir, "docs", dim)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultStoreConfig(dir, "docs")
	if change != nil {
		change(&cfg)
	}
	emb, db := &srcEmbedder{dim: dim}, &srcBackend{ChromemBackend: b}
	return &srcStore{NewMemoryStore(db, emb, cfg), t, emb, db}
}

func srcNew(t *testing.T) *srcStore {
	t.Helper()
	return srcOpen(t, filepath.Join(t.TempDir(), "store"), 32, nil)
}

func (s *srcStore) add(text string, o RememberOpts) Memory {
	s.t.Helper()
	m, _, _, err := s.Remember(srcCtx, text, o)
	if err != nil {
		s.t.Fatalf("Remember(%q): %v", text, err)
	}
	return m
}

// get returns nil when the memory does not exist.
func (s *srcStore) get(id string) *Memory {
	s.t.Helper()
	m, err := s.GetByID(srcCtx, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	srcOK(s.t, err)
	return &m
}

func (s *srcStore) find(query string, k int, o RecallOpts) []MemoryWithScore {
	s.t.Helper()
	hits, err := s.Recall(srcCtx, query, k, o)
	if err != nil {
		s.t.Fatalf("Recall(%q): %v", query, err)
	}
	return hits
}

func (s *srcStore) file(text string, change func(*IngestOpts)) IngestResult {
	s.t.Helper()
	o := IngestOpts{Source: srcDoc}
	if change != nil {
		change(&o)
	}
	res, err := s.Ingest(srcCtx, text, o)
	if err != nil {
		s.t.Fatalf("Ingest: %v", err)
	}
	return res
}

// rows are the live tracked rows of srcDoc by position.
func (s *srcStore) rows() map[int]string {
	s.t.Helper()
	all, err := s.rowsOf(srcCtx, srcDoc)
	srcOK(s.t, err)
	out := map[int]string{}
	for _, m := range all {
		if m.ChunkIndex < 0 || m.SupersededBy != "" {
			continue
		}
		if _, dup := out[m.ChunkIndex]; dup {
			s.t.Fatalf("two live rows at index %d", m.ChunkIndex)
		}
		out[m.ChunkIndex] = m.Text
	}
	return out
}

func (s *srcStore) journalLen() int {
	s.t.Helper()
	entries, err := s.Journal().Read(ReadOpts{})
	srcOK(s.t, err)
	return len(entries)
}

func srcOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func srcEq(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func srcPtr[T any](v T) *T { return &v }

// srcParas are n distinct paragraphs, those in edit replaced.
func srcParas(n int, edit map[int]string) []string {
	out := make([]string, n)
	for i := range out {
		if out[i] = edit[i]; out[i] == "" {
			out[i] = fmt.Sprintf("Paragraph number %d says something about topic %d.", i, i)
		}
	}
	return out
}

func srcText(n int, edit map[int]string) string { return strings.Join(srcParas(n, edit), "\n\n") }

func srcIndexed(texts []string) map[int]string {
	out := map[int]string{}
	for i, text := range texts {
		out[i] = text
	}
	return out
}

func srcCounts(r IngestResult) [4]int { return [4]int{r.Added, r.Kept, r.Retired, r.Removed} }

func TestRepeatIngestTouchesNothing(t *testing.T) {
	s := srcNew(t)
	first := s.file(srcText(5, nil), nil)
	srcEq(t, "status", first.Status, "created")
	srcEq(t, "counts", srcCounts(first), [4]int{5, 0, 0, 0})
	srcEq(t, "rows", s.rows(), srcIndexed(srcParas(5, nil)))

	journal := s.journalLen()
	s.emb.calls, s.db.ops = nil, nil
	again := s.file(srcText(5, nil), nil)
	srcEq(t, "status", again.Status, "unchanged")
	srcEq(t, "kept", again.Kept, 5)
	srcEq(t, "ids", again.IDs, first.IDs)
	if len(s.emb.calls)+len(s.db.ops) != 0 || s.journalLen() != journal {
		t.Errorf("a repeat embedded %v, wrote %v", s.emb.calls, s.db.ops)
	}
}

// Chunks pruned or consolidated by the store stay gone until asked for.
func TestRemovedChunksAreNotFiledAgain(t *testing.T) {
	s := srcNew(t)
	first := s.file(srcText(6, nil), nil)
	_, err := s.Forget(srcCtx, first.IDs[1])
	srcOK(t, err)
	srcOK(t, s.Supersede(srcCtx, first.IDs[3], s.add("a summary of paragraph three", RememberOpts{}).ID))
	srcEq(t, "status", s.file(srcText(6, nil), nil).Status, "unchanged")

	text := srcText(6, map[int]string{5: "The last paragraph was rewritten."})
	srcEq(t, "counts", srcCounts(s.file(text, nil)), [4]int{1, 3, 2, 1})
	st, err := s.SourceStatusOf(srcDoc)
	srcOK(t, err)
	srcEq(t, "ledger", [2]int{st.Live, st.Retired}, [2]int{4, 2})

	back := s.file(text, func(o *IngestOpts) { o.RestoreMissing = true })
	srcEq(t, "restored", srcCounts(back), [4]int{2, 4, 0, 0})
	srcEq(t, "rows", len(s.rows()), 6)
}

func TestIngestEdits(t *testing.T) {
	two := srcParas(3, nil)[2]
	footer := "The same legal footer appears here."
	para := srcParas(1, nil)[0]
	for _, c := range []struct {
		name, before, after string
		status              string
		counts              [4]int
	}{
		{"whitespace only", srcText(4, nil), srcText(4, map[int]string{2: strings.Replace(two, " says", "  says", 1)}),
			"updated", [4]int{1, 3, 0, 1}},
		{"repeated boilerplate", footer + "\n\n" + footer + "\n\n" + para, footer + "\n\n" + para,
			"updated", [4]int{0, 2, 0, 1}},
		{"inserted at the front", srcText(4, nil), "A brand new opening paragraph goes here.\n\n" + srcText(4, nil),
			"updated", [4]int{1, 4, 0, 0}},
		{"shrunk to nothing", srcText(3, nil), "tiny", "updated", [4]int{0, 0, 0, 3}},
		{"CRLF is not a change", srcText(3, nil), strings.ReplaceAll(srcText(3, nil), "\n", "\r\n"),
			"unchanged", [4]int{0, 3, 0, 0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := srcNew(t)
			s.file(c.before, nil)
			res := s.file(c.after, nil)
			srcEq(t, "status", res.Status, c.status)
			srcEq(t, "counts", srcCounts(res), c.counts)
			want := map[int]string{}
			if c.after != "tiny" {
				want = srcIndexed(strings.Split(strings.ReplaceAll(c.after, "\r\n", "\n"), "\n\n"))
			}
			srcEq(t, "rows", s.rows(), want)
			srcEq(t, "repeat", s.file(c.after, nil).Status, "unchanged")
		})
	}
}

func TestEditingOneParagraphEmbedsOneChunk(t *testing.T) {
	s := srcNew(t)
	first := s.file(srcText(40, nil), nil)
	srcOK(t, s.Link(srcCtx, first.IDs[7], s.add("an unrelated note", RememberOpts{}).ID, RelRelated))
	s.find(srcParas(40, nil)[7], 1, RecallOpts{})
	before, err := s.GetMany(srcCtx, first.IDs)
	srcOK(t, err)

	s.emb.calls, s.db.ops = nil, nil
	fresh := "Something else entirely is written here."
	res := s.file(srcText(40, map[int]string{20: fresh}), nil)
	srcEq(t, "embedded", s.emb.calls, [][]string{{fresh}})
	srcEq(t, "writes", s.db.ops, []string{"add", "delete"})
	srcEq(t, "counts", srcCounts(res), [4]int{1, 39, 0, 1})
	for _, m := range before {
		if m.ID != first.IDs[20] {
			srcEq(t, "row", *s.get(m.ID), m)
		}
	}
}

func TestShiftedPositionsAreNotJournaled(t *testing.T) {
	s := srcNew(t)
	first := s.file(srcText(10, nil), nil)
	n := s.journalLen()
	res := s.file("A brand new opening paragraph goes here.\n\n"+srcText(10, nil), nil)
	srcEq(t, "ids", res.IDs[1:], first.IDs)
	srcEq(t, "journal", s.journalLen(), n+1)
}

func TestADifferentRecipeRechunks(t *testing.T) {
	s := srcNew(t)
	text := strings.Repeat("One sentence here now. ", 10)
	size := func(n int) func(*IngestOpts) { return func(o *IngestOpts) { o.MaxChars = &n } }
	a, b := s.file(text, size(400)), s.file(text, size(100))
	if b.Status != "updated" || b.ChunkTotal <= a.ChunkTotal {
		t.Errorf("rechunked: %s, %d chunks after %d", b.Status, b.ChunkTotal, a.ChunkTotal)
	}
	srcEq(t, "repeat", s.file(text, size(100)).Status, "unchanged")
}

func TestStalePolicies(t *testing.T) {
	t.Run("trash is recoverable and stays recovered", func(t *testing.T) {
		s := srcNew(t)
		first := s.file(srcText(3, nil), nil)
		s.file(srcText(2, nil), nil)
		if s.get(first.IDs[2]) != nil {
			t.Fatal("the stale chunk is still there")
		}
		m, ok, err := s.TrashRestore(srcCtx, first.IDs[2])
		if err != nil || !ok || m.Text != srcParas(3, nil)[2] {
			t.Fatalf("TrashRestore = %q %v %v", m.Text, ok, err)
		}
		s.file(srcText(1, nil), nil)
		if s.get(first.IDs[2]) == nil {
			t.Error("a restored chunk was removed by the next ingest")
		}
	})
	t.Run("keep detaches", func(t *testing.T) {
		s := srcNew(t)
		first := s.file(srcText(3, nil), nil)
		s.file(srcText(2, nil), func(o *IngestOpts) { o.OnStale = StaleKeep })
		srcEq(t, "chunk index", s.get(first.IDs[2]).ChunkIndex, NoChunk)
		s.file(srcText(1, nil), nil)
		n, err := s.ForgetSource(srcCtx, srcDoc, false, false)
		srcOK(t, err)
		if n != 1 || s.get(first.IDs[2]) == nil {
			t.Errorf("ForgetSource = %d, detached row %v", n, s.get(first.IDs[2]))
		}
	})
	t.Run("supersede points at the replacement", func(t *testing.T) {
		s := srcNew(t)
		first := s.file(srcText(4, nil), nil)
		res := s.file(srcText(3, map[int]string{1: "A replacement for paragraph one."}),
			func(o *IngestOpts) { o.OnStale = StaleSupersede })
		srcEq(t, "superseded by", s.get(first.IDs[1]).SupersededBy, res.IDs[1])
		if s.get(first.IDs[3]) != nil {
			t.Error("a chunk with nothing at its index should be trashed")
		}
	})
}

func TestAHandEditedChunkGivesWayToTheSource(t *testing.T) {
	s := srcNew(t)
	first := s.file(srcText(3, nil), nil)
	_, err := s.Edit(srcCtx, first.IDs[1], EditOpts{Text: srcPtr("Edited by hand after it was filed.")})
	srcOK(t, err)
	srcEq(t, "status", s.file(srcText(3, nil), nil).Status, "unchanged")
	srcEq(t, "counts", srcCounts(s.file(srcText(4, nil), nil)), [4]int{2, 2, 0, 1})
	srcEq(t, "rows", s.rows(), srcIndexed(srcParas(4, nil)))
}

func TestANewTypeOrTrustReachesKeptRows(t *testing.T) {
	s := srcNew(t)
	first := s.file(srcText(3, nil), nil)
	res := s.file(srcText(3, nil), func(o *IngestOpts) { o.Type, o.Trust = Semantic, TrustReported })
	srcEq(t, "status", res.Status, "updated")
	srcEq(t, "added", res.Added, 0)
	srcEq(t, "ids", res.IDs, first.IDs)
	for _, id := range res.IDs {
		if m := s.get(id); m.Type != Semantic || m.Trust != TrustReported {
			t.Errorf("kept row is %s/%s", m.Type, m.Trust)
		}
	}
}

func TestSlicesFinishALargeSource(t *testing.T) {
	s := srcNew(t)
	type step struct {
		status   string
		complete bool
		added    int
	}
	var seen []step
	for range 5 {
		r := s.file(srcText(100, nil), func(o *IngestOpts) { o.MaxChunks = srcPtr(32) })
		seen = append(seen, step{r.Status, r.Complete, r.Added})
	}
	srcEq(t, "steps", seen, []step{{"created", false, 32}, {"resumed", false, 32},
		{"resumed", false, 32}, {"resumed", true, 4}, {"unchanged", true, 0}})
	srcEq(t, "rows", s.rows(), srcIndexed(srcParas(100, nil)))
}

func TestIngestDryRunWritesNothing(t *testing.T) {
	s := srcNew(t)
	plan := s.file(srcText(5, nil), func(o *IngestOpts) { o.DryRun = true })
	if plan.Added != 5 || len(plan.IDs) != 0 || !plan.DryRun || len(s.db.ops)+len(s.emb.calls) != 0 {
		t.Errorf("plan = %+v, writes %v", plan, s.db.ops)
	}
	if _, err := os.Stat(LedgerDir(s.cfg.Path, "docs")); !os.IsNotExist(err) {
		t.Errorf("a dry run made the ledger: %v", err)
	}
}

func TestBadIngestArgumentsAreRefusedBeforeAnyWrite(t *testing.T) {
	s := srcNew(t)
	for name, change := range map[string]func(*IngestOpts){
		"path source":  func(o *IngestOpts) { o.Source = "/etc/passwd" },
		"empty source": func(o *IngestOpts) { o.Source = "text:" },
		"web source":   func(o *IngestOpts) { o.Source = "http://x" },
		"long source":  func(o *IngestOpts) { o.Source = "text:" + strings.Repeat("x", 4096) },
		"chunker":      func(o *IngestOpts) { o.Chunker = "words" },
		"on_stale":     func(o *IngestOpts) { o.OnStale = "delete" },
		"max_chars":    func(o *IngestOpts) { o.MaxChars = srcPtr(0) },
		"min_chars":    func(o *IngestOpts) { o.MinChars = srcPtr(-1) },
		"batch_size":   func(o *IngestOpts) { o.BatchSize = -1 }, // 0 is "unset" in Go
		"max_chunks":   func(o *IngestOpts) { o.MaxChunks = srcPtr(0) },
		"type":         func(o *IngestOpts) { o.Type = "fact" },
		"trust":        func(o *IngestOpts) { o.Trust = "sure" },
		"tags":         func(o *IngestOpts) { o.Tags = []string{"a,b"} },
	} {
		o := IngestOpts{Source: srcDoc}
		change(&o)
		if _, err := s.Ingest(srcCtx, srcText(2, nil), o); !IsValidationError(err) {
			t.Errorf("%s: err = %v, want a validation error", name, err)
		}
	}
	if _, err := s.Ingest(srcCtx, strings.Repeat("x", IngestMaxChars+1), IngestOpts{Source: srcDoc}); !IsValidationError(err) ||
		!strings.Contains(err.Error(), "limit") {
		t.Errorf("oversized text: %v", err)
	}
	files, err := ledgerFiles(s.cfg.Path, "docs")
	srcOK(t, err)
	if len(files)+len(s.db.ops) != 0 {
		t.Errorf("refused calls left %v and wrote %v", files, s.db.ops)
	}
}

func TestNukeAndRecreationResetTheLedger(t *testing.T) {
	s := srcNew(t)
	s.file(srcText(3, nil), nil)
	_, err := s.Nuke(srcCtx)
	srcOK(t, err)
	srcEq(t, "added after nuke", s.file(srcText(3, nil), nil).Added, 3)
	srcOK(t, s.db.DeleteCollection("docs"))
	again := srcOpen(t, s.cfg.Path, 32, nil)
	srcEq(t, "added after recreation", again.file(srcText(3, nil), nil).Added, 3)
}

func TestListingAndForgettingSources(t *testing.T) {
	s := srcNew(t)
	s.file(srcText(3, nil), func(o *IngestOpts) { o.Source = "text:a" })
	s.file(srcText(2, nil), func(o *IngestOpts) { o.Source = "file:/b" })
	names := func(prefix string) []string {
		list, err := s.ListSources(prefix)
		srcOK(t, err)
		out := []string{}
		for _, st := range list {
			out = append(out, st.Source)
		}
		return out
	}
	srcEq(t, "sources", names(""), []string{"file:/b", "text:a"})
	srcEq(t, "text sources", names("text:"), []string{"text:a"})
	if st, err := s.SourceStatusOf("text:none"); st != nil || err != nil {
		t.Errorf("unknown source: %v %v", st, err)
	}
	for _, c := range []struct {
		source             string
		dry, hard          bool
		want, count, trash int
	}{
		{"text:a", true, false, 3, 5, 0},
		{"text:a", false, false, 3, 2, 3},
		{"file:/b", false, true, 2, 0, 3},
	} {
		s.db.ops = nil
		n, err := s.ForgetSource(srcCtx, c.source, c.dry, c.hard)
		srcOK(t, err)
		count, _ := s.Count(srcCtx)
		trash, _ := s.TrashList()
		srcEq(t, c.source, []int{n, count, len(trash)}, []int{c.want, c.count, c.trash})
		if !c.dry {
			srcEq(t, "writes", s.db.ops, []string{"delete"})
		}
	}
	srcEq(t, "sources", names(""), []string{})
}

// The second version edits, inserts, drops and moves chunks, so its ingest
// goes through every step.
func TestACrashAtAnyWriteIsFinishedByTheNextRun(t *testing.T) {
	v1 := srcParas(8, nil)
	v2 := slices.Concat([]string{"An inserted introduction paragraph."}, v1[:3],
		[]string{"Paragraph four was replaced by this one."}, v1[5:7],
		[]string{"And there is a closing paragraph too."})
	text := strings.Join(v2, "\n\n")

	for _, policy := range []string{StaleTrash, StaleSupersede} {
		for _, dropManifest := range []bool{false, true} {
			for _, applied := range []bool{false, true} { // dies before the write lands, or right after
				t.Run(fmt.Sprintf("%s/drop=%v/applied=%v", policy, dropManifest, applied), func(t *testing.T) {
					t.Parallel()
					opts := func(o *IngestOpts) { o.OnStale, o.BatchSize = policy, 2 }
					for after := 0; ; after++ {
						if after == 40 {
							t.Fatal("the ingest never ran to completion")
						}
						s := srcNew(t)
						s.file(strings.Join(v1, "\n\n"), nil)
						s.db.limited, s.db.left, s.db.applied = true, after, applied
						o := IngestOpts{Source: srcDoc}
						opts(&o)
						_, err := s.Ingest(srcCtx, text, o)
						crashed := err != nil
						if crashed && !errors.Is(err, errSrcCrash) {
							t.Fatal(err)
						}
						s.db.limited = false
						if crashed {
							if dropManifest {
								srcOK(t, os.Remove(s.manifestPath(srcDoc)))
							}
							if res := s.file(text, opts); !res.Complete || !dropManifest && res.Status != "resumed" {
								t.Errorf("crash after %d: second run %+v", after, res)
							}
						}
						st, err := s.SourceStatusOf(srcDoc)
						srcOK(t, err)
						if !reflect.DeepEqual(s.rows(), srcIndexed(v2)) || st.State != stateComplete || st.Live != 8 || st.ChunkTotal != 8 {
							t.Fatalf("crash after %d writes: %+v %v", after, st, s.rows())
						}
						srcEq(t, "repeat", s.file(text, nil).Status, "unchanged")
						live, err := s.ListRecent(srcCtx, 100, false, true)
						srcOK(t, err)
						srcEq(t, "live rows", len(live), 8)
						if !crashed {
							if after < 5 {
								t.Errorf("only %d writes were interrupted", after)
							}
							return
						}
					}
				})
			}
		}
	}
}

func TestACorruptManifestIsSetAsideAndRebuilt(t *testing.T) {
	for _, body := range []string{"{ not json", `{"chunks": 3}`} {
		s := srcNew(t)
		first := s.file(srcText(4, nil), nil)
		path := s.manifestPath(srcDoc)
		srcOK(t, os.WriteFile(path, []byte(body), 0o600))
		res := s.file(srcText(4, nil), nil)
		srcEq(t, "status", res.Status, "unchanged")
		srcEq(t, "ids", res.IDs, first.IDs)
		if kept, _ := filepath.Glob(path + ".corrupt-*"); len(kept) != 1 {
			t.Errorf("%s: set aside %v", body, kept)
		}
	}
}

func TestAnArchiveCarriesItsSources(t *testing.T) {
	s, fresh := srcNew(t), srcNew(t)
	s.file(srcText(4, nil), nil)
	path := filepath.Join(t.TempDir(), "a.ahkai")
	_, err := s.Export(srcCtx, path, ExportOpts{})
	srcOK(t, err)
	_, err = fresh.Import(srcCtx, path, ImportOpts{})
	srcOK(t, err)
	srcEq(t, "status", fresh.file(srcText(4, nil), nil).Status, "unchanged")
	sum, err := fresh.Import(srcCtx, path, ImportOpts{OnConflict: ImportRename})
	srcOK(t, err)
	srcEq(t, "renamed", sum.Renamed, 4)
	srcEq(t, "tracked rows", len(fresh.rows()), 4)
}

func TestCopyLedger(t *testing.T) {
	s := srcNew(t)
	s.file(srcText(3, nil), nil)
	_, err := s.db.CopyCollection(srcCtx, "docs", "docs2")
	srcOK(t, err)
	id, err := s.db.CollectionID("docs2", true)
	srcOK(t, err)
	srcOK(t, CopyLedger(s.cfg.Path, "docs", "docs2", id))
	b, err := vector.NewChromem(s.cfg.Path, "docs2", 32)
	srcOK(t, err)
	dup := NewMemoryStore(b, s.emb, DefaultStoreConfig(s.cfg.Path, "docs2"))
	res, err := dup.Ingest(srcCtx, srcText(3, nil), IngestOpts{Source: srcDoc})
	srcOK(t, err)
	srcEq(t, "status", res.Status, "unchanged")
	srcOK(t, DeleteLedger(s.cfg.Path, "docs2"))
	if st, _ := dup.SourceStatusOf(srcDoc); st != nil {
		t.Error("the ledger of a deleted collection is still there")
	}
}

func TestIngestTranscriptFilesReportedEpisodes(t *testing.T) {
	s := srcNew(t)
	asked := 1_700_000_000.0
	tr := transcripts.NormalizedTranscript{Format: "claude", SessionID: "0123456789ab", CWD: "/work/a,b", Turns: []transcripts.Turn{
		{Role: "user", Text: "How do we roll the release back when it fails?", TS: &asked},
		{Role: "assistant", Text: "Run the rollback target with the previous version tag."},
	}}
	res, err := s.IngestTranscript(srcCtx, tr, IngestCommon{Tags: []string{"mine"}})
	srcOK(t, err)
	srcEq(t, "source", res.Source, "transcript:claude:0123456789ab")
	m := s.get(res.IDs[0])
	srcEq(t, "tags", m.Tags, []string{"transcript", "session:01234567", "project:a-b", "mine"})
	if m.Type != Episodic || m.Trust != TrustReported || m.CreatedAt != asked ||
		m.LastAccessed <= asked || m.Importance > TranscriptMaxImportance {
		t.Errorf("filed as %+v", m)
	}
}

// Source cards.

var srcCardParts = []string{
	"# Release runbook\nWe deployed the payment gateway and fixed the login page.",
	"## Rolling back\nRun the rollback target with the previous version tag again.",
	"Afterwards we removed the old build cache, because it was never used at all.",
	"The last paragraph talks about nothing in particular, only to be long enough."}

var srcCardText = strings.Join(srcCardParts, "\n\n")

func srcWithCard(o *IngestOpts) { o.MaxChars, o.Card = srcPtr(90), true }

func srcNoCard(o *IngestOpts) { o.MaxChars = srcPtr(90) }

func (s *srcStore) cards() []Memory {
	s.t.Helper()
	all, err := s.ListRecent(srcCtx, 100, false, false)
	srcOK(s.t, err)
	var out []Memory
	for _, m := range all {
		if contains(m.Tags, cards.Tag) {
			out = append(out, m)
		}
	}
	return out
}

func srcTargets(m *Memory) []string {
	var out []string
	for _, l := range m.Links {
		if l.Rel == RelDerivedFrom {
			out = append(out, l.To)
		}
	}
	return out
}

func TestWhatACardHolds(t *testing.T) {
	s := srcNew(t)
	if res := s.file(srcCardText, srcNoCard); res.CardID != nil || len(s.cards()) != 0 {
		t.Fatal("a card nobody asked for")
	}
	_, err := s.Nuke(srcCtx)
	srcOK(t, err)
	res := s.file(srcCardText, func(o *IngestOpts) {
		srcWithCard(o)
		o.Tags, o.Trust, o.Importance = []string{"project:x", "other"}, TrustReported, Float32Ptr(0.9)
	})
	all := s.cards()
	if len(all) != 1 || res.CardID == nil || all[0].ID != *res.CardID {
		t.Fatalf("cards %v, card id %v", all, res.CardID)
	}
	card := all[0]
	if card.Type != Semantic || card.Source != "card:"+srcDoc || card.Trust != TrustReported || card.Importance != 0.6 {
		t.Errorf("card = %+v", card)
	}
	srcEq(t, "tags", card.Tags, []string{"card", "project:x"})
	srcEq(t, "links", srcTargets(&card), res.IDs)
	st, _ := s.SourceStatusOf(srcDoc)
	srcEq(t, "ledger", st.CardID, res.CardID)
	hist, err := s.History(srcCtx, card.ID, false)
	srcOK(t, err)
	srcEq(t, "actor", hist[0].Actor, "ingest")

	// Repeating the ingest, with or without asking for the card, leaves it alone.
	for _, o := range []func(*IngestOpts){srcWithCard, srcNoCard} {
		again := s.file(srcCardText, func(i *IngestOpts) { o(i); i.Trust = TrustReported })
		srcEq(t, "card id", again.CardID, res.CardID)
	}
	srcEq(t, "card", *s.get(card.ID), card)
}

func TestACardFollowsItsSource(t *testing.T) {
	replace := func(old, new string) string { return strings.Replace(srcCardText, old, new, 1) }

	t.Run("asked for later", func(t *testing.T) {
		s := srcNew(t)
		s.file(srcCardText, srcNoCard)
		res := s.file(srcCardText, srcWithCard)
		if res.Status != "unchanged" || res.CardID == nil || s.get(*res.CardID) == nil {
			t.Errorf("result %+v", res)
		}
	})
	t.Run("updated in place", func(t *testing.T) {
		s := srcNew(t)
		first := s.file(srcCardText, srcWithCard)
		second := s.file(replace("# Release runbook", "# Shipping runbook"), srcNoCard)
		srcEq(t, "card id", second.CardID, first.CardID)
		card := s.get(*second.CardID)
		if !strings.HasPrefix(card.Text, "Shipping runbook") {
			t.Errorf("text %q", card.Text)
		}
		srcEq(t, "links", srcTargets(card), second.IDs)
	})
	t.Run("same text moves only the links", func(t *testing.T) {
		s := srcNew(t)
		first := s.file(srcCardText, srcWithCard)
		text := s.get(*first.CardID).Text
		second := s.file(replace("only to be long enough", "just to be long enough"), srcWithCard)
		card := s.get(*first.CardID)
		srcEq(t, "text", card.Text, text)
		srcEq(t, "links", srcTargets(card), second.IDs)
	})
	t.Run("gone when the source shrinks", func(t *testing.T) {
		s := srcNew(t)
		s.file(srcCardText, srcWithCard)
		if res := s.file(srcCardParts[3], srcWithCard); res.CardID != nil || len(s.cards()) != 0 {
			t.Errorf("card id %v, cards %v", res.CardID, s.cards())
		}
	})
	t.Run("corrected after an interruption", func(t *testing.T) {
		s := srcNew(t)
		first := s.file(srcCardText, srcWithCard)
		text := replace("Rolling back", "Going back")
		o := IngestOpts{Source: srcDoc}
		srcWithCard(&o)
		o.CardTopics = func(context.Context, string) ([]string, error) { return nil, errSrcCrash }
		if _, err := s.Ingest(srcCtx, text, o); !errors.Is(err, errSrcCrash) {
			t.Fatalf("err = %v", err)
		}
		res := s.file(text, srcWithCard)
		srcEq(t, "status", res.Status, "unchanged")
		srcEq(t, "card id", res.CardID, first.CardID)
		card := s.get(*res.CardID)
		if !strings.Contains(card.Text, "Going back") {
			t.Errorf("text %q", card.Text)
		}
		srcEq(t, "links", srcTargets(card), res.IDs)
	})
	t.Run("waits for a partial ingest", func(t *testing.T) {
		s := srcNew(t)
		slice := func(o *IngestOpts) { srcWithCard(o); o.MaxChunks = srcPtr(2) }
		if res := s.file(srcCardText, slice); res.CardID != nil || len(s.cards()) != 0 {
			t.Error("a card before the source was complete")
		}
		if res := s.file(srcCardText, slice); res.CardID == nil {
			t.Error("no card once it was")
		}
	})
	t.Run("samples many chunks evenly", func(t *testing.T) {
		s := srcNew(t)
		var parts []string
		for i := range 120 {
			parts = append(parts, fmt.Sprintf("Paragraph %d is about the topic with number %d.", i, i))
		}
		res := s.file(strings.Join(parts, "\n\n"), func(o *IngestOpts) { o.MaxChars, o.Card = srcPtr(50), true })
		links := srcTargets(s.get(*res.CardID))
		if len(links) != 50 || slices.Index(res.IDs, links[49]) <= 110 {
			t.Errorf("%d links, the last to chunk %d", len(links), slices.Index(res.IDs, links[len(links)-1]))
		}
	})
	t.Run("topics from a function", func(t *testing.T) {
		s := srcNew(t)
		res := s.file(srcCardText, func(o *IngestOpts) {
			srcWithCard(o)
			o.CardTopics = func(_ context.Context, text string) ([]string, error) {
				if !strings.Contains(text, "payment gateway") {
					t.Errorf("topics were asked of %q", text)
				}
				return []string{"release process"}, nil
			}
		})
		if text := s.get(*res.CardID).Text; !strings.Contains(text, "Topics: release process\n") {
			t.Errorf("text %q", text)
		}
	})
}

func TestForgettingASourceTakesTheCard(t *testing.T) {
	for _, hard := range []bool{true, false} {
		s := srcNew(t)
		s.file(srcCardText, srcWithCard)
		for _, dry := range []bool{true, false} {
			n, err := s.ForgetSource(srcCtx, srcDoc, dry, hard)
			srcOK(t, err)
			srcEq(t, "removed", n, 4)
		}
		n, _ := s.Count(srcCtx)
		srcEq(t, "rows left", n, 0)
	}
}

func srcIDs(hits []MemoryWithScore) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ID
	}
	return out
}

// Chunks that say nothing on the query stay out, unlike with "hop".
func TestACardOnlyNominates(t *testing.T) {
	s := srcNew(t)
	card := s.get(*s.file(srcCardText, srcWithCard).CardID)
	for i := range 30 {
		s.add(fmt.Sprintf("release runbook entry %d", i), RememberOpts{})
	}
	found := map[string]int{}
	for _, by := range ScoreBys {
		spec := &ExpandSpec{Rels: []string{RelDerivedFrom}, Cap: 6, Score: 0.99, Rerank: true, ScoreBy: by}
		for _, h := range s.find(card.Text, 5, RecallOpts{Overfetch: 1, Expand: spec, NoTouch: true}) {
			if contains(srcTargets(card), h.ID) {
				found[by]++
			}
		}
	}
	if found[ScoreByHop] != 4 || found[ScoreByQuery] >= 4 {
		t.Errorf("chunks in the top 5: %v", found)
	}
}

func TestANominatedRowIsScoredLikeAnyOther(t *testing.T) {
	s := srcNew(t)
	a, b := s.add("alpha one", RememberOpts{}), s.add("beta two", RememberOpts{})
	srcOK(t, s.Link(srcCtx, a.ID, b.ID, RelDerivedFrom))
	own := map[string]float32{}
	for _, h := range s.find("alpha one", 5, RecallOpts{NoTouch: true}) {
		own[h.ID] = h.Score
	}
	// Only a was in the pool; b comes in through the link.
	items, err := s.db.Get(srcCtx, []string{a.ID})
	srcOK(t, err)
	vecs, _ := s.emb.Embed(srcCtx, []string{"alpha one"})
	score := func(hits []vector.Hit) ([]scoredCand, error) {
		var out []scoredCand
		for _, h := range hits {
			out = append(out, scoredCand{mem: MetadataToMemory(h.ID, h.Content, h.Metadata), score: h.Similarity})
		}
		return out, nil
	}
	hits := []vector.Hit{{Item: items[0], Similarity: 1}}
	scored, _ := score(hits)
	got, err := s.nominate(srcCtx, hits, vecs[0], scored, 1,
		&ExpandSpec{Rels: []string{RelDerivedFrom}, Cap: 3, Score: 0.5, ScoreBy: ScoreByQuery},
		score, func(Memory) bool { return true }, nil)
	srcOK(t, err)
	for _, sc := range got {
		if sc.mem.ID == b.ID && math.Abs(float64(sc.score-own[b.ID]/2)) < 1e-4 {
			return
		}
	}
	t.Errorf("nominated %v, want %s at half of %v", got, b.ID, own[b.ID])
}

func TestNominationsObeyFiltersAndTheCap(t *testing.T) {
	s := srcNew(t)
	a := s.add("alpha one", RememberOpts{})
	var linked []string
	for i := range 6 {
		m := s.add(fmt.Sprintf("beta %d", i), RememberOpts{})
		linked = append(linked, m.ID)
		srcOK(t, s.Link(srcCtx, a.ID, m.ID, RelDerivedFrom))
	}
	_, err := s.Edit(srcCtx, linked[0], EditOpts{Trust: srcPtr(TrustUntrusted)})
	srcOK(t, err)
	// The vector search returns only "alpha one"; a reranker sees what joined it.
	var pool []string
	see := func(_ string, mems []Memory) []float32 {
		pool = idsOfMem(mems)
		return make([]float32, len(mems))
	}
	for _, c := range []struct{ limit, want int }{{2, 3}, {10, 6}} {
		s.find("alpha one", 1, RecallOpts{Overfetch: 1, MinTrust: TrustTrusted, NoTouch: true, Reranker: see,
			Expand: &ExpandSpec{Rels: []string{RelDerivedFrom}, Cap: c.limit, Score: 1, ScoreBy: ScoreByQuery}})
		if len(pool) != c.want || contains(pool, linked[0]) {
			t.Errorf("cap %d: pool of %d, untrusted included: %v", c.limit, len(pool), contains(pool, linked[0]))
		}
	}
	if _, err := s.Recall(srcCtx, "x", 3, RecallOpts{Expand: &ExpandSpec{ScoreBy: "magic"}}); !IsValidationError(err) {
		t.Errorf("score_by magic: %v", err)
	}
}

func TestCardsCanBeLeftOut(t *testing.T) {
	s := srcNew(t)
	card := s.get(*s.file(srcCardText, srcWithCard).CardID)
	rels := []string{RelDerivedFrom}
	for name, spec := range map[string]*ExpandSpec{
		"plain": nil, "query": {Rels: rels, Cap: 6, Score: 0.9, Rerank: true, ScoreBy: ScoreByQuery},
		"append": {Rels: rels, Cap: 6, Score: 0.7}, "rerank": {Rels: rels, Cap: 6, Score: 0.7, Rerank: true},
	} {
		ids := srcIDs(s.find(card.Text, 5, RecallOpts{Expand: spec, ExcludeTags: []string{"card"}, NoTouch: true}))
		if len(ids) == 0 || contains(ids, card.ID) {
			t.Errorf("%s: %v", name, ids)
		}
	}
	if !contains(srcIDs(s.find(card.Text, 5, RecallOpts{NoTouch: true})), card.ID) {
		t.Error("the card cannot be found at all")
	}

	// Packs leave it out only when they follow it to its chunks.
	pack := func(o PackOpts) []string {
		o.TokenBudget = DefaultTokenBudget
		res, err := s.RecallPack(srcCtx, card.Text, o)
		srcOK(t, err)
		return res.IDs()
	}
	follow := &ExpandSpec{Rels: rels, Cap: 6, Score: 0.9, Rerank: true, ScoreBy: ScoreByQuery}
	srcEq(t, "card in packs", []bool{contains(pack(PackOpts{}), card.ID), contains(pack(PackOpts{Expand: follow}), card.ID),
		contains(pack(PackOpts{Expand: follow, ExcludeTags: []string{}}), card.ID)}, []bool{true, false, true})

	// Left out, it still brings its chunks.
	for i := range 30 {
		s.add(fmt.Sprintf("filler %d", i), RememberOpts{})
	}
	ids := srcIDs(s.find(card.Text, 1, RecallOpts{Overfetch: 1, ExcludeTags: []string{"card"}, NoTouch: true,
		Expand: &ExpandSpec{Rels: rels, Cap: 6, Score: 0.7}}))
	for _, want := range srcTargets(card) {
		if !contains(ids, want) {
			t.Errorf("chunk %s is missing from %v", want, ids)
		}
	}
}
