package audit

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

var ctx = context.Background()

type hashed struct{}

func (hashed) Dim() int { return 16 }
func (hashed) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		h := fnv.New64a()
		_, _ = h.Write([]byte(t))
		out[i] = make([]float32, 16)
		for j := range out[i] {
			out[i][j] = 0.01 + float32(h.Sum64()>>(4*j)&15)
		}
	}
	return out, nil
}

type fixture struct {
	*memory.MemoryStore
	t       *testing.T
	backend vector.Backend
}

func open(t *testing.T) fixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(spool.Env, t.TempDir())
	dir := filepath.Join(t.TempDir(), "s")
	backend, err := vector.NewChromem(dir, "docs", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	return fixture{memory.NewMemoryStore(backend, hashed{}, memory.DefaultStoreConfig(dir, "docs")), t, backend}
}

func (f fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f fixture) remember(text string, o memory.RememberOpts) string {
	f.t.Helper()
	m, _, _, err := f.Remember(ctx, text, o)
	f.must(err)
	return m.ID
}

func (f fixture) ingest(paragraphs int, o memory.IngestOpts) []string {
	f.t.Helper()
	var text []string
	for i := range paragraphs {
		text = append(text, fmt.Sprintf("Paragraph number %d is long enough to keep.", i))
	}
	size := 50
	o.Source, o.MaxChars = "text:doc", &size
	res, err := f.Ingest(ctx, strings.Join(text, "\n\n"), o)
	f.must(err)
	return res.IDs
}

func (f fixture) job() *spool.Job {
	f.t.Helper()
	jobs, err := spool.Pending(f.Config().Path, "docs")
	f.must(err)
	if len(jobs) != 1 {
		f.t.Fatalf("%d pending jobs, want 1", len(jobs))
	}
	return jobs[0]
}

func (f fixture) enqueue() {
	f.t.Helper()
	_, err := spool.Enqueue(f.Config().Path, "docs", spool.KindCheckpoint, map[string]any{}, "")
	f.must(err)
}

func (f fixture) audit() map[string]Check {
	f.t.Helper()
	checks, err := Run(ctx, f.MemoryStore)
	f.must(err)
	out := map[string]Check{}
	for _, c := range checks {
		out[c.Name] = c
	}
	return out
}

func TestPlantedProblemsAreFound(t *testing.T) {
	f := open(t)
	a := f.remember("one", memory.RememberOpts{Tags: []string{"deployment", "shared"}})
	b := f.remember("two", memory.RememberOpts{Tags: []string{"deployments", "shared"}})
	f.must(f.Link(ctx, a, b, memory.RelRelated))
	f.must(f.backend.Delete(ctx, []string{b}))
	f.remember("three", memory.RememberOpts{Tags: []string{"deployments"}})
	limit := 2
	f.ingest(6, memory.IngestOpts{IngestCommon: memory.IngestCommon{MaxChunks: &limit}})

	found := f.audit()
	for name, example := range map[string]string{
		"orphan_links":       a[:8] + " → " + b + " (related)",
		"similar_tags":       "deployment ~ deployments",
		"incomplete_sources": "text:doc",
	} {
		c := found[name]
		if c.Status != Attention || c.Count != 1 || !reflect.DeepEqual(c.Examples, []string{example}) ||
			!strings.HasPrefix(c.Fix, "houkai ") {
			t.Errorf("%s = %+v, want one example %q", name, c, example)
		}
	}
	// The suggested fix works although one end is gone.
	_, err := f.Unlink(ctx, a, b, "")
	f.must(err)
	if c := f.audit()["orphan_links"]; c.Status != NotUsed {
		t.Errorf("after the fix: %+v", c)
	}
}

func TestAnEmptyStoreHasNothingToSay(t *testing.T) {
	found := open(t).audit()
	if len(found) != 12 {
		t.Errorf("%d checks, want 12", len(found))
	}
	for name, c := range found {
		if c.Status != NotUsed {
			t.Errorf("%s = %s", name, c.Status)
		}
	}
}

func TestTheOtherChecks(t *testing.T) {
	f := open(t)
	for i := range 12 {
		f.remember(fmt.Sprint("note ", i), memory.RememberOpts{Tags: []string{"everything"}})
	}
	a := f.remember("a", memory.RememberOpts{Entities: []string{"One", "Two"}})
	f.remember("b", memory.RememberOpts{Entities: []string{"One", "Two"}})
	plan, err := f.PlanAutolinks(ctx, memory.AutolinkMaxLinks, memory.AutolinkMaxPerMemory)
	f.must(err)
	_, _, err = f.ApplyAutolinks(ctx, plan, false)
	f.must(err)
	_, err = f.Edit(ctx, a, memory.EditOpts{Entities: []string{}})
	f.must(err)
	_, err = f.FactAssert(ctx, "api", "leads_team_for", "billing", memory.FactOpts{})
	f.must(err)
	ids := f.ingest(4, memory.IngestOpts{IngestCommon: memory.IngestCommon{Card: true}})
	f.must(f.backend.Delete(ctx, ids[:1]))
	f.enqueue()
	for gaveUp := false; !gaveUp; {
		gaveUp, err = spool.RecordFailure(f.job(), "broken")
		f.must(err)
	}

	found := f.audit()
	for name, example := range map[string]string{
		"tag_collapse":              "everything: 12 of 19 memories",
		"stale_auto_links":          "",
		"fact_vocabulary":           "api leads team for billing",
		"predicates_used_once":      "leads_team_for",
		"cards_with_missing_chunks": "card:text:doc: 1 missing",
		"failed_hook_jobs":          "checkpoint: broken",
	} {
		c := found[name]
		if c.Status != Attention || c.Count != 1 || example != "" && c.Examples[0] != example {
			t.Errorf("%s = %+v, want %q", name, c, example)
		}
	}
	if c := found["old_hook_jobs"]; c.Status != OK {
		t.Errorf("old_hook_jobs = %+v", c)
	}
}

func TestAJobNobodyPickedUp(t *testing.T) {
	f := open(t)
	f.enqueue()
	if c := f.audit()["old_hook_jobs"]; c.Status != OK {
		t.Fatalf("a fresh job: %+v", c)
	}
	path := f.job().Path
	body, err := sidecar.ReadJSON(path)
	f.must(err)
	body["created_at"] = float64(time.Now().Add(-48 * time.Hour).Unix())
	f.must(sidecar.WriteJSON(path, body))
	if c := f.audit()["old_hook_jobs"]; c.Status != Attention || c.Count != 1 {
		t.Errorf("a two day old job: %+v", c)
	}
}

func TestAuditingChangesNothing(t *testing.T) {
	f := open(t)
	f.remember("one", memory.RememberOpts{Tags: []string{"x"}})
	files := func() map[string]time.Time {
		out := map[string]time.Time{}
		f.must(filepath.WalkDir(filepath.Dir(f.Config().Path), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				info, ierr := d.Info()
				out[p], err = info.ModTime(), ierr
			}
			return err
		}))
		return out
	}
	before := files()
	f.audit()
	if after := files(); !reflect.DeepEqual(after, before) {
		t.Errorf("files changed:\n%v\n%v", before, after)
	}
}

func TestWhichTagsAreAlike(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"deploy", "deploys", true}, {"ci-cd", "ci_cd", true}, {"API", "api", true},
		{"frontend", "fronted", true}, {"level:1", "level:2", false}, {"phase1", "phase2", false},
		{"auth", "auto", false}, {"project:ab", "project:ac", false}, {"testing", "nesting1", false},
	} {
		want := [][2]string{}
		if c.same {
			want = append(want, [2]string{c.a, c.b})
		}
		if got := similarTags(map[string]int{c.a: 1, c.b: 2}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s, %s: %v, want %v", c.a, c.b, got, want)
		}
	}
}
