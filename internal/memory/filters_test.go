package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/entities"
	"github.com/nexusriot/ai-houkai-go/internal/sanitize"
)

func TestTypeAndImportanceCombine(t *testing.T) {
	s := srcNew(t)
	want := s.add("gamma important", RememberOpts{Type: Semantic, Importance: Float32Ptr(0.9)})
	s.add("delta trivial", RememberOpts{Type: Episodic, Importance: Float32Ptr(0.1)})
	s.add("gamma trivial", RememberOpts{Type: Semantic, Importance: Float32Ptr(0.1)})
	srcEq(t, "hits", srcIDs(s.find("gamma delta", 10, RecallOpts{Type: Semantic, MinImportance: 0.5})), []string{want.ID})
}

// A filter that runs after the query must widen it, or better-ranked rows
// crowd out the ones that match.
func TestAPostFilterDoesNotUnderfetch(t *testing.T) {
	s := srcNew(t)
	for range 6 {
		s.add("alpha beta gamma", RememberOpts{Tags: []string{"noise"}})
	}
	for i := range 2 {
		s.add(fmt.Sprintf("kept %d", i), RememberOpts{Tags: []string{"keep"}, Entities: []string{"Kestrel"}})
	}
	for name, o := range map[string]RecallOpts{
		"tag": {Tag: "keep"}, "entity": {Entity: "kestrel"}, "exclude_tags": {ExcludeTags: []string{"noise"}},
	} {
		o.IncludeSuperseded, o.IncludeExpired = true, true
		hits := s.find("alpha beta gamma", 2, o)
		if len(hits) != 2 || !contains(hits[0].Tags, "keep") || !contains(hits[1].Tags, "keep") {
			t.Errorf("%s: %v", name, srcIDs(hits))
		}
	}
}

func TestPackRespectsSource(t *testing.T) {
	s := srcNew(t)
	want := s.add("epsilon note", RememberOpts{Source: "repo-a"})
	s.add("zeta note", RememberOpts{Source: "repo-b"})
	res, err := s.RecallPack(srcCtx, "note", PackOpts{Source: "repo-a", TokenBudget: 200})
	srcOK(t, err)
	srcEq(t, "packed", res.IDs(), []string{want.ID})
}

// A filter that excludes everything costs one embedding, not two.
func TestAnEmptyResultEmbedsTheQueryOnce(t *testing.T) {
	s := srcNew(t)
	srcEq(t, "hits in an empty store", len(s.find("anything", 3, RecallOpts{})), 0)
	s.add("a semantic note", RememberOpts{})
	for i, o := range []RecallOpts{{Type: Procedural}, {Tag: "nonexistent"}, {MinImportance: 0.99}} {
		s.emb.calls = nil
		srcEq(t, "hits", len(s.find(fmt.Sprint("note ", i), 3, o)), 0)
		srcEq(t, "embedder calls", len(s.emb.calls), 1)
	}
}

// Entities as a filter and as a ranking signal.

func srcAuto(t *testing.T) *srcStore {
	s := srcNew(t)
	s.cfg.AutoEntities = true
	return s
}

func TestEntityFilter(t *testing.T) {
	s := srcAuto(t)
	a := s.add("we run Kestrel in Frankfurt", RememberOpts{})
	b := s.add("lunch is at noon", RememberOpts{})
	srcOK(t, s.Link(srcCtx, a.ID, b.ID, RelRelated))
	follow := &ExpandSpec{Rels: []string{RelRelated}, Cap: 3, Score: 0.7}
	for _, name := range []string{"kestrel", "KESTREL"} {
		srcEq(t, name, srcIDs(s.find("anything", 5, RecallOpts{Entity: name, Expand: follow})), []string{a.ID})
	}
	srcEq(t, "unknown name", len(s.find("anything", 5, RecallOpts{Entity: "Falcon"})), 0)
	res, err := s.RecallPack(srcCtx, "x", PackOpts{Entity: "Kestrel", TokenBudget: 200})
	srcOK(t, err)
	srcEq(t, "packed", res.IDs(), []string{a.ID})

	// The registry's aliases apply to the filter, as soon as the file changes.
	reg := entities.Registry{Aliases: map[string]string{"bird": "Kestrel"}}
	srcOK(t, reg.Save(EntityRegistryPath(s.cfg.Path, "docs")))
	srcEq(t, "alias", srcIDs(s.find("anything", 5, RecallOpts{Entity: "BIRD"})), []string{a.ID})
	srcOK(t, os.WriteFile(EntityRegistryPath(s.cfg.Path, "docs"), []byte(`{"blocked": {}}`), 0o600))
	srcEq(t, "broken registry", len(s.find("anything", 5, RecallOpts{Entity: "BIRD"})), 0)
}

func TestEntityWeight(t *testing.T) {
	for _, fusion := range []FusionMode{FusionWeighted, FusionRRF} {
		t.Run(string(fusion), func(t *testing.T) {
			s := srcAuto(t)
			for i := range 8 {
				s.add(fmt.Sprintf("filler number %d about lunch", i), RememberOpts{})
			}
			hit := s.add("a record on Kestrel", RememberOpts{})
			o := RecallOpts{Mode: ModeHybrid, Fusion: fusion, Explain: true, NoTouch: true}
			for _, h := range s.find("status of Kestrel", 9, o) {
				if raw, _ := json.Marshal(h.Explain); strings.Contains(string(raw), "entity") {
					t.Errorf("no weight, yet explained: %s", raw)
				}
			}
			o.Weights = HybridWeights{Cosine: 0.01, Entity: 5}
			rows := s.find("status of Kestrel", 9, o)
			raw, _ := json.Marshal(rows[0].Explain)
			if rows[0].ID != hit.ID || !strings.Contains(string(raw), "entity") {
				t.Errorf("first is %q, explained %s", rows[0].Text, raw)
			}
			if fusion == FusionWeighted {
				srcEq(t, "names", fmt.Sprint(rows[0].Explain["entities"]), "[Kestrel]")
			}
		})
	}
}

// Cleaning of prompt-sized queries.

const srcQuestion = "How do we roll back a release?"

var srcPrompt = strings.Repeat("You are a careful assistant working on a big project. ", 55) + "\n" + srcQuestion

func TestSanitizedRecall(t *testing.T) {
	s := srcNew(t)
	for i := range 12 {
		s.add(fmt.Sprintf("note number %d about something", i), RememberOpts{})
	}
	s.add(srcQuestion, RememberOpts{})
	o := RecallOpts{NoTouch: true, Explain: true}
	bare, raw := s.find(srcQuestion, 3, o), s.find(srcPrompt, 3, o)
	o.SanitizeQuery = true
	clean := s.find(srcPrompt, 3, o)
	srcEq(t, "cleaned", srcIDs(clean), srcIDs(bare))
	if fmt.Sprint(srcIDs(raw)) == fmt.Sprint(srcIDs(bare)) {
		t.Error("the raw prompt recalls the same, so this shows nothing")
	}
	srcEq(t, "_query", clean[0].Explain["_query"], any(map[string]any{"clean": srcQuestion,
		"method": sanitize.QuestionExtraction, "original_length": len(srcPrompt), "truncated": true}))
	if raw[0].Explain["_query"] != nil {
		t.Error("_query without cleaning")
	}

	short := strings.Repeat("q", sanitize.SafeQueryChars)
	for _, mode := range []RecallMode{ModeSemantic, ModeHybrid} {
		off := s.find(short, 5, RecallOpts{Mode: mode, NoTouch: true})
		on := s.find(short, 5, RecallOpts{Mode: mode, NoTouch: true, SanitizeQuery: true})
		srcEq(t, "short query, "+string(mode), srcIDs(on), srcIDs(off))
	}

	pack, err := s.AutoContextPack(srcCtx, srcPrompt, AutoContextOpts{TokenBudget: 800, MaxPhrases: 3, SanitizeQuery: true})
	srcOK(t, err)
	srcEq(t, "first angle", pack.Queries[0], srcQuestion)
	if strings.Contains(strings.Join(pack.Queries, " "), "careful") {
		t.Errorf("angles from the boilerplate: %v", pack.Queries)
	}
}

// What an operation costs: embedder requests must not grow with its size.

func TestEmbedderCallBudget(t *testing.T) {
	items := func(n int, label string) []RememberItem {
		out := make([]RememberItem, n)
		for i := range out {
			out[i].Text = fmt.Sprintf("%s fact number %d about subsystem %s%d", label, i, label, i)
			out[i].Tags = []string{"old"}
		}
		return out
	}
	many := func(s *srcStore, n int, label string, idempotent bool) []string {
		mems, err := s.RememberMany(srcCtx, items(n, label), 128, PolicySupersede, idempotent)
		srcOK(s.t, err)
		return idsOfMem(mems)
	}
	for _, n := range []int{3, 40} {
		s := srcNew(t)
		many(s, 5, "seed", false)
		var ids []string
		for _, c := range []struct {
			name         string
			embeds, adds int
			deletes      int
			do           func() error
		}{
			{"conflict-checked write", 1, 1, 0, func() error {
				_, _, _, err := s.Remember(srcCtx, fmt.Sprint("new fact ", n), RememberOpts{OnConflict: PolicySupersede})
				return err
			}},
			{"batch", 1, 1, 0, func() error { ids = many(s, n, "batch", true); return nil }},
			{"repeated batch", 0, 0, 0, func() error { many(s, n, "batch", true); return nil }},
			{"tag rename", 0, 0, 0, func() error { _, err := s.RenameTag(srcCtx, "old", "new"); return err }},
			{"fan-out", 1, 0, 0, func() error {
				res, err := s.AutoContextPack(srcCtx, "fix the cache eviction in the parcel router",
					AutoContextOpts{TokenBudget: 800, MaxPhrases: 3})
				if len(res.Queries) < 2 {
					t.Error("the task did not fan out")
				}
				return err
			}},
			{"bulk removal", 0, 0, 1, func() error { _, err := s.TrashMany(srcCtx, ids); return err }},
		} {
			s.emb.calls, s.db.ops = nil, nil
			srcOK(t, c.do())
			adds, deletes := 0, 0
			for _, op := range s.db.ops {
				switch op {
				case "add":
					adds++
				case "delete":
					deletes++
				}
			}
			srcEq(t, fmt.Sprintf("%s of %d", c.name, n), []int{len(s.emb.calls), adds, deletes},
				[]int{c.embeds, c.adds, c.deletes})
		}
	}
}

// An access is counted once per memory, however many angles found it.
func TestFanOutTouchesOnce(t *testing.T) {
	s := srcNew(t)
	m := s.add("the parcel router evicts its cache", RememberOpts{})
	_, err := s.AutoContextPack(srcCtx, "parcel router cache", AutoContextOpts{TokenBudget: 800, MaxPhrases: 3})
	srcOK(t, err)
	srcEq(t, "access count", s.get(m.ID).AccessCount, 1)
}

func TestBulkRemoval(t *testing.T) {
	remove := map[string]func(*srcStore, []string) error{
		"forget": func(s *srcStore, ids []string) error { _, err := s.ForgetMany(srcCtx, ids); return err },
		"trash":  func(s *srcStore, ids []string) error { _, err := s.TrashMany(srcCtx, ids); return err },
	}
	undo := func(s *srcStore, id string) {
		entries, err := s.Journal().Read(ReadOpts{Op: "forget"})
		srcOK(s.t, err)
		for _, e := range entries {
			if e.ID == id {
				if ok, err := s.Undo(srcCtx, e); !ok || err != nil {
					s.t.Errorf("Undo: %v %v", ok, err)
				}
				return
			}
		}
		s.t.Errorf("no journal entry for %s", id)
	}
	three := func(t *testing.T) (*srcStore, string, string, string) {
		s := srcNew(t)
		return s, s.add("one fact", RememberOpts{}).ID, s.add("two fact", RememberOpts{}).ID, s.add("three fact", RememberOpts{}).ID
	}
	t.Run("each row can be undone alone", func(t *testing.T) {
		s, a, b, c := three(t)
		srcOK(t, remove["forget"](s, []string{a, b, c}))
		undo(s, b)
		if s.get(b) == nil || s.get(a) != nil {
			t.Error("the wrong rows came back")
		}
	})
	for name, do := range remove {
		t.Run(name+" with its superseder comes back visible", func(t *testing.T) {
			s, old, next, _ := three(t)
			srcOK(t, s.Supersede(srcCtx, old, next))
			srcOK(t, do(s, []string{next, old}))
			if name == "trash" {
				_, ok, err := s.TrashRestore(srcCtx, old)
				srcOK(t, err)
				srcEq(t, "restored", ok, true)
			} else {
				undo(s, old)
			}
			srcEq(t, "superseded by", s.get(old).SupersededBy, "")
		})
	}
	t.Run("a survivor is released", func(t *testing.T) {
		s, old, next, other := three(t)
		srcOK(t, s.Supersede(srcCtx, old, next))
		srcOK(t, remove["forget"](s, []string{other, next}))
		srcEq(t, "superseded by", s.get(old).SupersededBy, "")
	})
	t.Run("GetMany keeps the order asked for", func(t *testing.T) {
		s, a, _, c := three(t)
		got, err := s.GetMany(srcCtx, []string{c, "missing", a, c})
		srcOK(t, err)
		srcEq(t, "ids", idsOfMem(got), []string{c, a})
	})
}
