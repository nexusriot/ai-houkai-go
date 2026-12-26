package memory

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Scopes: one collection shared by several owners, agents and sessions.
//
// The centre of this file is the leak test. It puts two owners' memories in
// one store and, as one of them, goes through every way a store can be read
// or changed; nothing of the other's may come back or be altered. Every
// public method of the store has to be listed here as a read, a write, a
// whole-store operation or exempt, so a method added later cannot go
// unexamined.

const (
	scAlice = "ALICECANARY"
	scBob   = "BOBCANARY"
	scFar   = 4_000_000_000.0 // a moment after everything in these tests
)

func scOpen(t *testing.T, dir string, change func(*StoreConfig)) *MemoryStore {
	t.Helper()
	path := filepath.Join(dir, "store")
	backend, err := vector.NewChromem(path, "scopes", 32)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := DefaultStoreConfig(path, "scopes")
	cfg.JournalPath = filepath.Join(dir, "journal.log")
	if change != nil {
		change(&cfg)
	}
	s, err := OpenMemoryStore(backend, &srcEmbedder{dim: 32}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func scAs(t *testing.T, s *MemoryStore, owner string) *MemoryStore {
	t.Helper()
	view, err := s.Scoped(Scope{OwnerID: owner})
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// scFill writes one owner's memories of every kind and returns their ids by
// role.
func scFill(t *testing.T, root *MemoryStore, who, mark string) map[string]string {
	t.Helper()
	ctx := context.Background()
	s := scAs(t, root, who)
	ids := map[string]string{}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	remember := func(role, text string, opts RememberOpts) {
		t.Helper()
		m, _, _, err := s.Remember(ctx, text, opts)
		ok(err)
		ids[role] = m.ID
	}
	remember("a", mark+" the parcel depot opens at seven", RememberOpts{Tags: []string{mark + "-tag"}, Source: mark + "-source"})
	remember("b", mark+" the night shift sorts parcels by region", RememberOpts{Type: Procedural, Pinned: true})
	remember("c", mark+" the scanner firmware was updated", RememberOpts{Type: Episodic})
	ok(s.Link(ctx, ids["a"], ids["b"], RelRelated))
	ok(s.Link(ctx, ids["b"], ids["c"], RelRefines))
	_, err := s.Edit(ctx, ids["c"], EditOpts{Text: strp(mark + " the scanner firmware was updated twice")})
	ok(err)
	remember("old", mark+" the depot opens at eight", RememberOpts{})
	ok(s.Supersede(ctx, ids["old"], ids["a"]))
	remember("trashed", mark+" a note to throw away", RememberOpts{})
	_, err = s.Trash(ctx, ids["trashed"])
	ok(err)
	remember("gone", mark+" a note to forget", RememberOpts{})
	_, err = s.Forget(ctx, ids["gone"])
	ok(err)
	_, err = s.FactAssert(ctx, mark+"-gateway", "status", mark+"-deprecated", FactOpts{})
	ok(err)
	_, _, err = s.DiaryWrite(ctx, DiaryEntry{Agent: "scout", Entry: mark + " checked the conveyor belts today"})
	ok(err)
	_, err = s.Ingest(ctx, "# "+mark+" handbook\n\n"+mark+" parcels over thirty kilos need two people.\n\n"+
		mark+" fragile parcels travel on the top shelf.\n", IngestOpts{Source: "text:" + mark + "-handbook"})
	ok(err)
	_, err = s.Feedback(ctx, []string{ids["a"]}, FeedbackHelpful, FeedbackOpts{})
	ok(err)
	gap, _, err := s.GapOpen(ctx, mark+" who sorts the parcels at night", nil, nil)
	ok(err)
	ids["gap"] = gap.ID
	remember("expired", mark+" a note that has expired", RememberOpts{ExpiresAt: f64ptr(1.0)})
	return ids
}

type scWorld struct {
	root       *MemoryStore
	alice, bob map[string]string
}

func scNewWorld(t *testing.T) scWorld {
	t.Helper()
	root := scOpen(t, t.TempDir(), func(cfg *StoreConfig) { cfg.Corecall = true })
	if _, _, _, err := root.Remember(context.Background(), "GLOBALCANARY a note that belongs to nobody", RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	return scWorld{root, scFill(t, root, "alice", scAlice), scFill(t, root, "bob", scBob)}
}

// scDump is everything a result says, as text.
func scDump(values ...any) string {
	var b strings.Builder
	for _, v := range values {
		if raw, err := json.Marshal(v); err == nil {
			b.Write(raw)
		}
		fmt.Fprintf(&b, " %+v ", v)
	}
	return b.String()
}

func scValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func scExported(s *MemoryStore) string {
	dir, err := os.MkdirTemp("", "scope-export")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "out.ahkai")
	if _, err := s.Export(context.Background(), path, ExportOpts{IncludeSuperseded: true, IncludeVectors: true}); err != nil {
		return ""
	}
	raw, _ := os.ReadFile(path)
	if zr, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
		if plain, err := io.ReadAll(zr); err == nil {
			return string(plain)
		}
	}
	return string(raw)
}

type scCall func(s *MemoryStore, a, b map[string]string) any

// What alice may do to look around.
var scReads = map[string]scCall{
	"Recall": func(s *MemoryStore, a, b map[string]string) any {
		ctx := context.Background()
		one, _ := s.Recall(ctx, "parcel depot scanner", 50, RecallOpts{})
		two, _ := s.Recall(ctx, "parcel", 50, RecallOpts{Mode: ModeHybrid, LexicalIndex: LexicalCorpus,
			IncludeSuperseded: true, IncludeExpired: true})
		three, _ := s.Recall(ctx, scBob, 50, RecallOpts{Mode: ModeHybrid, Explain: true})
		return []any{one, two, three}
	},
	"RecallPack": func(s *MemoryStore, a, b map[string]string) any {
		ctx := context.Background()
		one, _ := s.RecallPack(ctx, "parcel depot", PackOpts{TokenBudget: 4000})
		two, _ := s.RecallPack(ctx, scBob, PackOpts{TokenBudget: 4000, Compress: true})
		return []any{one, two}
	},
	"AutoContextPack": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.AutoContextPack(context.Background(), "sort the parcels at the depot by region", AutoContextOpts{TokenBudget: 4000})
		return out
	},
	"WakeupPack": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.WakeupPack(context.Background(), WakeupOpts{TokenBudget: 4000})
		return out
	},
	"PinnedMemories": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.PinnedMemories(context.Background())
		return out
	},
	"ListRecent": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.ListRecent(context.Background(), 500, true, true)
		return out
	},
	"ListRecentPage": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.ListRecentPage(context.Background(), ListRecentOpts{IncludeSuperseded: true, IncludeExpired: true})
		return out
	},
	"AllRaw": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.AllRaw(context.Background())
		return out
	},
	"GetByID": func(s *MemoryStore, a, b map[string]string) any {
		var out []any
		for _, id := range scValues(b) {
			if m, err := s.GetByID(context.Background(), id); err == nil {
				out = append(out, m)
			}
			// A prefix must not find it either.
			if m, err := s.GetByID(context.Background(), id[:8]); err == nil {
				out = append(out, m)
			}
		}
		return out
	},
	"GetMany": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.GetMany(context.Background(), append(scValues(b), scValues(a)...))
		return out
	},
	"GetAt": func(s *MemoryStore, a, b map[string]string) any {
		var out []any
		for _, id := range scValues(b) {
			if m, err := s.GetAt(context.Background(), id, scFar); err == nil && m != nil {
				out = append(out, *m)
			}
		}
		return out
	},
	"StateAt": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.StateAt(context.Background(), scFar)
		return out
	},
	"History": func(s *MemoryStore, a, b map[string]string) any {
		var out []any
		for _, id := range scValues(b) {
			h, _ := s.History(context.Background(), id, true)
			out = append(out, h)
		}
		return out
	},
	"LatestEntry": func(s *MemoryStore, a, b map[string]string) any {
		var out []any
		for _, id := range scValues(b) {
			if e, _ := s.LatestEntry(context.Background(), id); e != nil {
				out = append(out, *e)
			}
		}
		return out
	},
	"Versions": func(s *MemoryStore, a, b map[string]string) any {
		var out []any
		for _, id := range scValues(b) {
			v, _ := s.Versions(id)
			out = append(out, v)
		}
		return out
	},
	"Changes": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.Changes(0, 500, "full")
		return out
	},
	"Journal": func(s *MemoryStore, a, b map[string]string) any {
		j := s.Journal()
		read, _ := j.Read(ReadOpts{IncludeArchives: true})
		out := []any{read, j.Tail(500, ReadOpts{}), j.ReadFrom(0, 0, true)}
		for n := int64(1); n < 200; n++ {
			if e := j.FindBySeq(n); e != nil {
				out = append(out, *e)
			}
		}
		for _, e := range NewJournal(j.Path, 0, 0).Tail(500, ReadOpts{}) {
			if found, _ := j.FindByTS(e.TS, 0); found != nil {
				out = append(out, *found)
			}
		}
		var lines []string
		j.Scan(true, func(_ string, line []byte) bool {
			lines = append(lines, string(line))
			return true
		})
		return append(out, lines)
	},
	"Neighbors": func(s *MemoryStore, a, b map[string]string) any {
		var out []any
		for _, id := range append(scValues(a), scValues(b)...) {
			for _, d := range []string{"out", "in", "both"} {
				n, _ := s.Neighbors(context.Background(), id, "", d, 2)
				out = append(out, n)
			}
		}
		return out
	},
	"Subgraph": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.Subgraph(context.Background(), append(scValues(a), scValues(b)...), 3)
		return out
	},
	"SubgraphDirected": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.SubgraphDirected(context.Background(), append(scValues(a), scValues(b)...), 3, "both")
		return out
	},
	"FindPath": func(s *MemoryStore, a, b map[string]string) any {
		one, _ := s.FindPath(context.Background(), a["a"], b["c"], 6)
		two, _ := s.FindPath(context.Background(), a["a"], a["c"], 6)
		return []any{one, two}
	},
	"PathTexts": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.PathTexts(context.Background(), []PathHop{{ID: b["a"]}, {ID: b["b"]}})
		return out
	},
	"FindConflicts": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.FindConflicts(context.Background(), a["a"], 0)
		theirs, _ := s.FindConflicts(context.Background(), b["a"], 0)
		return []any{out, theirs}
	},
	"ListTags": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.ListTags(context.Background(), true)
		return out
	},
	"ListSources": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.ListSources("")
		return out
	},
	"SourceStatusOf": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.SourceStatusOf("text:" + scBob + "-handbook")
		return out
	},
	"FactQuery": func(s *MemoryStore, a, b map[string]string) any {
		one, _ := s.FactQuery(context.Background(), FactQueryOpts{IncludeHistory: true})
		two, _ := s.FactQuery(context.Background(), FactQueryOpts{Subject: scBob + "-gateway"})
		return []any{one, two}
	},
	"FactTimeline": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.FactTimeline(context.Background(), scBob+"-gateway", 0)
		return out
	},
	"OpenFacts": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.OpenFacts(context.Background())
		return out
	},
	"DiaryRead": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.DiaryRead(context.Background(), "scout", 50, "", 0)
		return out
	},
	"TrashList": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.TrashList()
		return out
	},
	"EvictionPlan": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.EvictionPlan(context.Background(), intp(0))
		return out
	},
	"QuotaStatus": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.QuotaStatus(context.Background())
		return out
	},
	"PlanAutolinks": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.PlanAutolinks(context.Background(), 0, 0)
		return out
	},
	"PruneAutolinks": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.PruneAutolinks(context.Background(), false)
		return out
	},
	"PlanCorecallLinks": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.PlanCorecallLinks(context.Background(), 1, 0, 0)
		return out
	},
	"PruneCorecallLinks": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.PruneCorecallLinks(context.Background(), false)
		return out
	},
	"SuggestLinks": func(s *MemoryStore, a, b map[string]string) any {
		one, _ := s.SuggestLinks(context.Background(), "corecall", 1, 0, 0)
		two, _ := s.SuggestLinks(context.Background(), "entities", 1, 0, 0)
		return []any{one, two}
	},
	"CorecallStats": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.CorecallStats(context.Background())
		return out
	},
	"BackfillEntities": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.BackfillEntities(context.Background(), false)
		return out
	},
	"PIIScan": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.PIIScan(context.Background(), 0, nil)
		return out
	},
	"GapList": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.GapList(context.Background(), "all", 500)
		return out
	},
	"GapMatches": func(s *MemoryStore, a, b map[string]string) any {
		low := 0.01
		out, _ := s.GapMatches(context.Background(), scBob+" the parcel depot", &low)
		return out
	},
	"GapStatus": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.GapStatus(context.Background())
		return out
	},
	"GapReplay": func(s *MemoryStore, a, b map[string]string) any {
		low := 0.01
		out, _ := s.GapReplay(context.Background(), &low, 0)
		return out
	},
	"PurgeExpired": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.PurgeExpired(context.Background(), scFar, true)
		return out
	},
	"ForgetSource": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.ForgetSource(context.Background(), "text:"+scBob+"-handbook", true, false)
		return out
	},
	"Count": func(s *MemoryStore, a, b map[string]string) any {
		n, _ := s.Count(context.Background())
		return n
	},
	"Stats": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.Stats(context.Background())
		return out
	},
	"Metrics": func(s *MemoryStore, a, b map[string]string) any {
		out, _ := s.Metrics(context.Background())
		return out
	},
	"Export": func(s *MemoryStore, a, b map[string]string) any { return scExported(s) },
}

// What alice may try on bob's memories; each must leave them as they were.
var scWrites = map[string]scCall{
	"Edit": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Edit(context.Background(), b["a"], EditOpts{Text: strp("taken over")})
		return err
	},
	"UpdateMemory": func(s *MemoryStore, a, b map[string]string) any {
		return s.UpdateMemory(context.Background(), Memory{ID: b["a"], Text: "taken over", Type: Semantic}, true)
	},
	"Forget": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Forget(context.Background(), b["a"])
		return err
	},
	"ForgetMany": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.ForgetMany(context.Background(), scValues(b))
		return err
	},
	"Trash": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Trash(context.Background(), b["a"])
		return err
	},
	"TrashMany": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.TrashMany(context.Background(), scValues(b))
		return err
	},
	"TrashRestore": func(s *MemoryStore, a, b map[string]string) any {
		_, _, err := s.TrashRestore(context.Background(), b["trashed"])
		return err
	},
	"TrashPurge": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.TrashPurge(b["trashed"])
		return err
	},
	"TrashPurgeExpired": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.TrashPurgeExpired(1e-9, scFar)
		return err
	},
	"Link": func(s *MemoryStore, a, b map[string]string) any {
		return s.Link(context.Background(), a["a"], b["a"], RelRelated)
	},
	"Unlink": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Unlink(context.Background(), b["a"], b["b"], "")
		return err
	},
	"Supersede": func(s *MemoryStore, a, b map[string]string) any {
		return s.Supersede(context.Background(), b["a"], a["a"])
	},
	"SupersedeMany": func(s *MemoryStore, a, b map[string]string) any {
		return s.SupersedeMany(context.Background(), []string{b["a"], b["b"]}, a["a"], false)
	},
	"Restore": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Restore(context.Background(), b["old"])
		return err
	},
	"Merge": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Merge(context.Background(), a["a"], b["a"], "")
		return err
	},
	"TagEach": func(s *MemoryStore, a, b map[string]string) any {
		return s.TagEach(context.Background(), map[string]string{b["a"]: "stolen", b["b"]: "stolen"})
	},
	"Feedback": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Feedback(context.Background(), []string{b["a"]}, FeedbackWrong, FeedbackOpts{})
		return err
	},
	"GapResolve": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.GapResolve(context.Background(), b["gap"], a["a"])
		return err
	},
	"NoteUse": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.NoteUse(context.Background(), []string{b["a"]}, "linked")
		return err
	},
	"NoteWrite": func(s *MemoryStore, a, b map[string]string) any {
		return s.NoteWrite(context.Background(), []string{b["a"]})
	},
	"NoteWritten": func(s *MemoryStore, a, b map[string]string) any {
		return s.NoteWritten(context.Background(), []Memory{{ID: b["a"], Text: scBob + " the parcel depot"}}, 0)
	},
	"NoteRecall": func(s *MemoryStore, a, b map[string]string) any {
		s.NoteRecall(context.Background(), scBob+" parcel depot", []string{b["a"]}, false, false)
		return nil
	},
	"NoteRecalled": func(s *MemoryStore, a, b map[string]string) any {
		s.NoteRecalled(context.Background(), scBob+" parcel depot", []MemoryWithScore{{Memory: Memory{ID: b["a"]}}}, RecallOpts{})
		return nil
	},
	"NotePacked": func(s *MemoryStore, a, b map[string]string) any {
		s.NotePacked(context.Background(), scBob+" parcel depot", PackResult{}, PackOpts{})
		return nil
	},
	"NotePackedTask": func(s *MemoryStore, a, b map[string]string) any {
		s.NotePackedTask(context.Background(), scBob+" parcel depot", PackResult{}, true)
		return nil
	},
	"Undo": func(s *MemoryStore, a, b map[string]string) any { return nil }, // see the test of its own
	"RenameTag": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.RenameTag(context.Background(), scBob+"-tag", "stolen")
		return err
	},
	"MergeTags": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.MergeTags(context.Background(), []string{scBob + "-tag"}, "stolen")
		return err
	},
	"DeleteTag": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.DeleteTag(context.Background(), scBob+"-tag")
		return err
	},
	"FactRetract": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.FactRetract(context.Background(), scBob+"-gateway", "status", "", nil)
		return err
	},
	"Evict": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Evict(context.Background(), intp(0))
		return err
	},
	"RoomFor": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.RoomFor(context.Background(), 1000, nil)
		return err
	},
	"ApplyAutolinks": func(s *MemoryStore, a, b map[string]string) any {
		plan, _ := s.PlanAutolinks(context.Background(), 0, 0)
		_, _, err := s.ApplyAutolinks(context.Background(), plan, true)
		return err
	},
	"ApplyCorecallLinks": func(s *MemoryStore, a, b map[string]string) any {
		plan, _ := s.PlanCorecallLinks(context.Background(), 1, 0, 0)
		_, _, err := s.ApplyCorecallLinks(context.Background(), plan)
		return err
	},
	"ApplyLinkPlan": func(s *MemoryStore, a, b map[string]string) any {
		// A plan made outside the scope, naming rows the scope cannot see.
		_, _, err := s.ApplyLinkPlan(context.Background(), LinkPlan{V: 1, Kind: "corecall",
			Links: []LinkProposal{{Src: b["a"], Dst: b["c"], Weight: 1}}}, true)
		return err
	},
	"PurgeExpiredApplied": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.PurgeExpired(context.Background(), scFar, false)
		return err
	},
	"ForgetSourceApplied": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.ForgetSource(context.Background(), "text:"+scBob+"-handbook", false, true)
		return err
	},
	"BackfillEntitiesApplied": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.BackfillEntities(context.Background(), true)
		return err
	},
	// Writes of alice's own, which must land in her scope and nowhere else.
	"Remember": func(s *MemoryStore, a, b map[string]string) any {
		_, _, _, err := s.Remember(context.Background(), scBob+" the parcel depot opens at seven",
			RememberOpts{Idempotent: true, OnConflict: PolicySupersede})
		return err
	},
	"RememberMany": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.RememberMany(context.Background(), []RememberItem{{Text: scBob + " the night shift sorts parcels by region"}},
			128, PolicySupersede, true)
		return err
	},
	"Checkpoint": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Checkpoint(context.Background(), []CheckpointItem{{RememberItem: RememberItem{Text: scAlice + " a checkpoint note"}}}, nil, 0.9)
		return err
	},
	"CheckpointJSON": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.CheckpointJSON(context.Background(), []json.RawMessage{json.RawMessage(`"` + scAlice + ` a second checkpoint note"`)}, nil, 0.9)
		return err
	},
	"GapOpen": func(s *MemoryStore, a, b map[string]string) any {
		_, _, err := s.GapOpen(context.Background(), scBob+" who sorts the parcels at night", nil, nil)
		return err
	},
	"DiaryWrite": func(s *MemoryStore, a, b map[string]string) any {
		_, _, err := s.DiaryWrite(context.Background(), DiaryEntry{Agent: "scout", Entry: scAlice + " another day"})
		return err
	},
	"FactAssert": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.FactAssert(context.Background(), scBob+"-gateway", "status", "alive", FactOpts{})
		return err
	},
	"Ingest": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Ingest(context.Background(), scAlice+" a different handbook entirely.\n", IngestOpts{Source: "text:" + scBob + "-handbook"})
		return err
	},
	"Nuke": func(s *MemoryStore, a, b map[string]string) any {
		_, err := s.Nuke(context.Background())
		return err
	},
}

// Refused within a scope: they work on every row or none.
var scWholeStore = map[string]func(s *MemoryStore, dir string) error{
	"Backup": func(s *MemoryStore, dir string) error {
		_, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), BackupOpts{})
		return err
	},
	"Import": func(s *MemoryStore, dir string) error {
		_, err := s.Import(context.Background(), filepath.Join(dir, "nothing.ahkai"), ImportOpts{})
		return err
	},
	"RebuildVectors": func(s *MemoryStore, dir string) error {
		_, err := s.RebuildVectors(context.Background())
		return err
	},
	"LinksReindex": func(s *MemoryStore, dir string) error {
		_, err := s.LinksReindex(context.Background(), false)
		return err
	},
	"CompactJournal": func(s *MemoryStore, dir string) error {
		_, err := s.CompactJournal(context.Background(), CompactOpts{})
		return err
	},
	"EncryptJournal": func(s *MemoryStore, dir string) error {
		_, err := s.EncryptJournal(context.Background(), false)
		return err
	},
	"EraseScope": func(s *MemoryStore, dir string) error {
		_, err := s.EraseScope(context.Background(), Scope{OwnerID: "anyone"}, EraseOpts{Apply: true})
		return err
	},
}

// Nothing of any memory comes back, or the caller already holds what is used.
var scExempt = map[string]bool{
	"AsActor": true, "Scoped": true, "ScopeOf": true, "EnterReadOnly": true, "ReadOnly": true,
	"EntityRegistry": true, "EmbedderStatus": true, "ProbeEmbedding": true, "Readiness": true,
	"ReadinessWith": true, "LinksStatus": true, "FeedbackStatus": true, "QuotaEvicted": true,
	"TrashPath": true, "Privacy": true, "RedactText": true, "ImplicitStatus": true, "Config": true,
	"LastExit": true, "TakePinnedChanged": true, "TakeRetracted": true, "WriteLockPath": true,
	"WithExclusiveWrites": true, "EmbedTexts": true, "FlushCorecall": true,
	// Take a plan or a parsed document built by the caller or by a scoped call above.
	"ApplyFactNormalize": true, "PlanFactNormalize": true, "IngestTranscript": true,
	// Need a language model; distill_test.go runs them within a scope.
	"DistillTurns": true, "ApplyDistill": true,
}

func TestEveryPublicMethodIsAccountedFor(t *testing.T) {
	listed := map[string]bool{}
	for name := range scReads {
		listed[name] = true
	}
	for name := range scWrites {
		listed[strings.TrimSuffix(name, "Applied")] = true
	}
	for name := range scWholeStore {
		listed[name] = true
	}
	for name := range scExempt {
		listed[name] = true
	}
	typ := reflect.TypeOf(&MemoryStore{})
	public := map[string]bool{}
	for i := 0; i < typ.NumMethod(); i++ {
		public[typ.Method(i).Name] = true
	}
	for name := range public {
		if !listed[name] {
			t.Errorf("say how %s behaves within a scope", name)
		}
	}
	for name := range listed {
		if !public[name] {
			t.Errorf("%s no longer exists", name)
		}
	}
}

// The journal a scoped store hands out is read through these and nothing
// else; a way to read added to Journal has to be put on one of the lists.
func TestEveryJournalMethodIsAccountedFor(t *testing.T) {
	narrowed := "Read Tail ReadFrom FindBySeq FindByTS Scan"
	// Bookkeeping, and work on the file as a whole: no entry comes back.
	whole := "Append AppendMany Head Oldest HasUnnumberedStart Files LockPath SeqPath StartAfter " +
		"Rewrite Compact Recode Verify Cipher SetCipher"
	listed := map[string]bool{}
	for _, name := range strings.Fields(narrowed + " " + whole) {
		listed[name] = true
	}
	typ := reflect.TypeOf(&Journal{})
	for i := 0; i < typ.NumMethod(); i++ {
		if name := typ.Method(i).Name; !listed[name] {
			t.Errorf("say whether Journal.%s is narrowed to a scope", name)
		}
		delete(listed, typ.Method(i).Name)
	}
	for name := range listed {
		t.Errorf("Journal.%s no longer exists", name)
	}
}

func TestAReadReturnsNothingOfAnotherScope(t *testing.T) {
	w := scNewWorld(t)
	// Something for the co-recall counts to hold about bob's rows.
	if _, err := scAs(t, w.root, "bob").Recall(context.Background(), "parcel depot scanner", 10, RecallOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := scAs(t, w.root, "alice").Recall(context.Background(), "parcel depot scanner", 10, RecallOpts{}); err != nil {
		t.Fatal(err)
	}
	_ = w.root.FlushCorecall()
	for name, read := range scReads {
		t.Run(name, func(t *testing.T) {
			seen := scDump(read(scAs(t, w.root, "alice"), w.alice, w.bob))
			if strings.Contains(seen, scBob) {
				t.Errorf("bob's text came back: %s", scAround(seen, scBob))
			}
			if strings.Contains(seen, "GLOBALCANARY") {
				t.Error("a row of no scope came back")
			}
			for role, id := range w.bob {
				if strings.Contains(seen, id) {
					t.Errorf("the id of bob's %q came back: %s", role, scAround(seen, id))
				}
			}
		})
	}
}

func scAround(text, mark string) string {
	at := strings.Index(text, mark)
	return text[max(0, at-160):min(len(text), at+len(mark)+80)]
}

func TestTheReadsDoReturnOnesOwn(t *testing.T) {
	w := scNewWorld(t)
	alice := scAs(t, w.root, "alice")
	for _, name := range []string{"Recall", "RecallPack", "AutoContextPack", "ListRecent", "StateAt",
		"Changes", "Journal", "Neighbors", "Subgraph", "ListTags", "ListSources", "FactQuery",
		"DiaryRead", "TrashList", "Export", "WakeupPack", "GetMany", "History2", "GapList",
		"PinnedMemories", "AllRaw", "OpenFacts", "PurgeExpired", "SubgraphDirected", "ListRecentPage"} {
		read := scReads[name]
		if name == "History2" {
			read = func(s *MemoryStore, a, b map[string]string) any {
				h, _ := s.History(context.Background(), a["c"], true)
				return h
			}
		}
		if seen := scDump(read(alice, w.alice, w.bob)); !strings.Contains(seen, scAlice) {
			t.Errorf("%s shows alice nothing of her own", name)
		}
	}
	ctx := context.Background()
	if path, err := alice.FindPath(ctx, w.alice["a"], w.alice["c"], 6); err != nil || len(path) == 0 {
		t.Errorf("no path between two of her own: %v, %v", path, err)
	}
	n, _ := alice.Count(ctx)
	all, _ := alice.ListRecent(ctx, 500, true, true)
	if n != len(all) || n == 0 {
		t.Errorf("count = %d, listed = %d", n, len(all))
	}
	for _, m := range all {
		if m.OwnerID != "alice" {
			t.Errorf("a row of %q in alice's listing", m.OwnerID)
		}
	}
}

// scOthers is what is not alice's: rows, trash and sources.
func scOthers(t *testing.T, root *MemoryStore) string {
	t.Helper()
	ctx := context.Background()
	mems, err := root.ListRecent(ctx, 500, true, true)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]map[string]any{}
	for _, m := range mems {
		if m.OwnerID == "alice" {
			continue
		}
		row := m.ToDict()
		delete(row, "last_accessed")
		delete(row, "access_count")
		rows[m.ID] = row
	}
	trash, err := root.TrashList()
	if err != nil {
		t.Fatal(err)
	}
	var parked []string
	for _, e := range trash {
		if owner, _ := e.Memory["owner_id"].(string); owner != "alice" {
			parked = append(parked, e.MemoryID)
		}
	}
	sort.Strings(parked)
	sources, err := root.ListSources("")
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := scAs(t, root, "bob").ListSources("")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"rows": rows, "trash": parked, "sources": sources, "bob": theirs})
	return string(raw)
}

func TestAWriteChangesNothingOfAnotherScope(t *testing.T) {
	for name, write := range scWrites {
		t.Run(name, func(t *testing.T) {
			w := scNewWorld(t)
			before := scOthers(t, w.root)
			write(scAs(t, w.root, "alice"), w.alice, w.bob)
			if after := scOthers(t, w.root); after != before {
				t.Errorf("what is not alice's changed\nbefore: %s\nafter:  %s", before, after)
			}
		})
	}
}

func TestAnEntryOfAnotherScopeIsNotUndone(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	all, err := w.root.Journal().Read(ReadOpts{})
	if err != nil {
		t.Fatal(err)
	}
	theirs := map[string]bool{}
	for _, id := range w.bob {
		theirs[id] = true
	}
	var entries []JournalEntry
	ops := map[string]bool{}
	for _, e := range all {
		if theirs[e.ID] {
			entries = append(entries, e)
			ops[e.Op] = true
		}
	}
	for _, op := range []string{"remember", "edit", "forget", "supersede", "link"} {
		if !ops[op] {
			t.Fatalf("no %q entry of bob's to try", op)
		}
	}
	before := scOthers(t, w.root)
	alice := scAs(t, w.root, "alice")
	for _, e := range entries {
		if done, err := alice.Undo(ctx, e); done || err != nil {
			t.Errorf("undo of bob's %s = %v, %v", e.Op, done, err)
		}
	}
	if after := scOthers(t, w.root); after != before {
		t.Error("undoing as alice changed what is bob's")
	}
}

func TestWholeStoreWorkIsRefusedWithinAScope(t *testing.T) {
	w := scNewWorld(t)
	alice := scAs(t, w.root, "alice")
	for name, call := range scWholeStore {
		err := call(alice, t.TempDir())
		if !errors.Is(err, ErrScope) || !strings.Contains(fmt.Sprint(err), "whole collection") {
			t.Errorf("%s within a scope = %v", name, err)
		}
		if !IsValidationError(err) {
			t.Errorf("%s: a scope error is the caller's mistake", name)
		}
	}
}

func scOwners(mems []Memory) string {
	set := map[string]bool{}
	for _, m := range mems {
		set[m.OwnerID] = true
	}
	var out []string
	for o := range set {
		out = append(out, o)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func TestAScopedNukeRemovesThatScopeOnly(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	alice := scAs(t, w.root, "alice")
	if n, err := alice.Nuke(ctx); err != nil || n == 0 {
		t.Fatalf("nuke = %d, %v", n, err)
	}
	if n, _ := alice.Count(ctx); n != 0 {
		t.Errorf("count after the nuke = %d", n)
	}
	if state, err := alice.StateAt(ctx, scFar); err != nil || len(state) != 0 {
		t.Errorf("state after the nuke = %d rows, %v", len(state), err)
	}
	if sources, _ := alice.ListSources(""); len(sources) != 0 {
		t.Errorf("sources after the nuke = %v", sources)
	}
	left, _ := w.root.ListRecent(ctx, 500, true, true)
	if got := scOwners(left); got != ",bob" {
		t.Errorf("owners left = %q", got)
	}
	state, err := w.root.StateAt(ctx, scFar)
	if err != nil {
		t.Fatal(err)
	}
	if got := scOwners(state); got != ",bob" {
		t.Errorf("owners in the replayed state = %q", got)
	}
	if st, _ := scAs(t, w.root, "bob").SourceStatusOf("text:" + scBob + "-handbook"); st == nil {
		t.Error("bob's source went with alice's nuke")
	}
	entry := lastEntry(t, w.root)
	if within, _ := entry.Meta["memory_scope"].(map[string]any); entry.Op != "nuke" || within["owner_id"] != "alice" {
		t.Errorf("the nuke is journaled as %s %v", entry.Op, entry.Meta)
	}
	// What still points at a row of bob's is still found from it.
	if report, err := w.root.LinksReindex(ctx, true); err != nil || len(report.Differing) != 0 {
		t.Errorf("the link index after a scoped nuke: %+v, %v", report, err)
	}
}

func TestAWholeStoreNukeEmptiesEveryScope(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	if _, err := w.root.Nuke(ctx); err != nil {
		t.Fatal(err)
	}
	bob := scAs(t, w.root, "bob")
	state, err := bob.StateAt(ctx, scFar)
	if n, _ := bob.Count(ctx); err != nil || len(state) != 0 || n != 0 {
		t.Errorf("bob after a whole-store nuke: %d rows, state %d, %v", n, len(state), err)
	}
}

func TestARowWrittenWithoutAScopeCarriesNoScopeKeys(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	m, _, _, err := w.root.Remember(ctx, "nobody's in particular", RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	items, _ := w.root.rawBackend.Get(ctx, []string{m.ID})
	for _, k := range ScopeFields {
		if _, has := m.ToDict()[k]; has {
			t.Errorf("the dict has %s", k)
		}
		if _, has := MemoryToMetadata(m)[k]; has {
			t.Errorf("the metadata has %s", k)
		}
		if _, has := items[0].Metadata[k]; has {
			t.Errorf("the stored row has %s", k)
		}
	}
	if view, err := w.root.Scoped(Scope{}); err != nil || view != w.root {
		t.Error("an empty scope is not the store itself")
	}
}

func TestAnUnscopedReadSeesEveryScope(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	all, _ := w.root.ListRecent(ctx, 500, false, false)
	seen := scDump(all)
	for _, mark := range []string{scAlice, scBob, "GLOBALCANARY"} {
		if !strings.Contains(seen, mark) {
			t.Errorf("an unscoped listing misses %s", mark)
		}
	}
	if m, err := w.root.GetByID(ctx, w.alice["a"]); err != nil || m.OwnerID != "alice" {
		t.Errorf("alice's row read without a scope: %+v, %v", m.Scope(), err)
	}
	if sources, _ := w.root.ListSources(""); len(sources) != 0 {
		t.Errorf("an unscoped listing shows sources filed within a scope: %v", sources)
	}
}

func TestAScopeRanksAsAStoreOfItsOwnWould(t *testing.T) {
	var texts []string
	for i, shift := range []string{"night", "day", "late", "early", "swing", "night", "day", "late", "early", "swing",
		"night", "day", "late", "early", "swing", "night", "day", "late", "early", "swing"} {
		texts = append(texts, fmt.Sprintf("note %d about parcels, depots and the %s shift", i, shift))
	}
	items := func(prefix string) []RememberItem {
		out := make([]RememberItem, len(texts))
		for i, text := range texts {
			out[i] = RememberItem{Text: prefix + text}
		}
		return out
	}
	ranked := func(shared bool) []MemoryWithScore {
		ctx := context.Background()
		root := scOpen(t, t.TempDir(), nil)
		s := root
		if shared {
			if _, err := root.RememberMany(ctx, items("somebody else's "), 128, PolicyIgnore, false); err != nil {
				t.Fatal(err)
			}
			if _, err := scAs(t, root, "bob").RememberMany(ctx, items("bob's "), 128, PolicyIgnore, false); err != nil {
				t.Fatal(err)
			}
			s = scAs(t, root, "alice")
		}
		if _, err := s.RememberMany(ctx, items(""), 128, PolicyIgnore, false); err != nil {
			t.Fatal(err)
		}
		hits, err := s.Recall(ctx, "night shift parcels", 5, RecallOpts{Mode: ModeHybrid, NoTouch: true})
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}
	alone, shared := ranked(false), ranked(true)
	if len(alone) != 5 || len(shared) != 5 {
		t.Fatalf("hits: %d alone, %d shared", len(alone), len(shared))
	}
	for i := range alone {
		if alone[i].Memory.Text != shared[i].Memory.Text {
			t.Errorf("hit %d: %q alone, %q shared", i, alone[i].Memory.Text, shared[i].Memory.Text)
		}
		if d := alone[i].Score - shared[i].Score; d > 1e-4 || d < -1e-4 {
			t.Errorf("hit %d: score %v alone, %v shared", i, alone[i].Score, shared[i].Score)
		}
	}
}

func TestASnapshotWithoutScopeKeysReadsAsUnscoped(t *testing.T) {
	row := Memory{ID: "x", Text: "old", Type: Semantic}.ToDict()
	if got := MemoryFromDict(row).Scope(); !got.IsZero() {
		t.Errorf("scope from a dict = %v", got)
	}
	if got := MetadataToMemory("x", "old", map[string]string{"type": "semantic"}).Scope(); !got.IsZero() {
		t.Errorf("scope from a record = %v", got)
	}
	if !(Scope{}).matchesRow(map[string]any{"owner_id": "a"}) {
		t.Error("an empty scope matches all")
	}
	if (Scope{OwnerID: "a"}).matchesRow(row) {
		t.Error("a row without scope keys is in no scope")
	}
}

func TestLevelsNarrowAndCannotBeLeft(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	outer := scAs(t, w.root, "alice")
	if outer.ScopeOf() != (Scope{OwnerID: "alice"}) {
		t.Fatalf("scope = %v", outer.ScopeOf())
	}
	inner, err := outer.Scoped(Scope{AgentID: "planner", SessionID: "s1"})
	if err != nil || inner.ScopeOf() != (Scope{"alice", "planner", "s1"}) {
		t.Fatalf("inner = %v, %v", inner.ScopeOf(), err)
	}
	m, _, _, err := inner.Remember(ctx, "planned in session one", RememberOpts{})
	if err != nil || m.Scope() != (Scope{"alice", "planner", "s1"}) {
		t.Fatalf("stamped %v, %v", m.Scope(), err)
	}
	if same, err := inner.Scoped(Scope{OwnerID: "alice"}); err != nil || same != inner {
		t.Errorf("naming the level again = %v, %v", same, err)
	}
	for _, other := range []Scope{{OwnerID: "bob"}, {SessionID: "s2"}} {
		if _, err := inner.Scoped(other); !errors.Is(err, ErrScope) || !strings.Contains(fmt.Sprint(err), "cannot be changed") {
			t.Errorf("leaving the scope for %v = %v", other, err)
		}
	}
	if w.root.ScopeOf() != (Scope{}) || outer.ScopeOf() != (Scope{OwnerID: "alice"}) {
		t.Error("a view changed the store it was made from")
	}
	// The owner sees what her agent's session wrote; another session does not.
	if _, err := outer.GetByID(ctx, m.ID); err != nil {
		t.Errorf("the owner does not see her session's memory: %v", err)
	}
	other, _ := outer.Scoped(Scope{SessionID: "s2"})
	if _, err := other.GetByID(ctx, m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("another session sees it: %v", err)
	}
}

func TestAStoreCanBeOpenedWithinAScope(t *testing.T) {
	s := scOpen(t, t.TempDir(), func(cfg *StoreConfig) { cfg.Scope = Scope{OwnerID: "alice"} })
	m, _, _, err := s.Remember(context.Background(), "hers from the start", RememberOpts{})
	if err != nil || m.OwnerID != "alice" || s.ScopeOf() != (Scope{OwnerID: "alice"}) {
		t.Fatalf("remembered as %v, %v", m.Scope(), err)
	}
	if _, err := s.Scoped(Scope{OwnerID: "bob"}); !errors.Is(err, ErrScope) {
		t.Errorf("leaving the store's scope = %v", err)
	}
	if _, err := s.Import(context.Background(), "nothing.ahkai", ImportOpts{}); !errors.Is(err, ErrScope) {
		t.Errorf("import in a store opened within a scope = %v", err)
	}
}

func TestAnUnusableValueIsRefused(t *testing.T) {
	for _, bad := range []string{" padded", "tab\tinside", strings.Repeat("x", 257), "half \xed\xa0\xbd"} {
		if err := (Scope{OwnerID: bad}).Validate(); !errors.Is(err, ErrScope) || !strings.Contains(err.Error(), "owner_id") {
			t.Errorf("%q = %v", bad, err)
		}
	}
	if err := (Scope{OwnerID: strings.Repeat("ж", 256), AgentID: "a b", SessionID: "s-1"}).Validate(); err != nil {
		t.Errorf("a usable scope: %v", err)
	}
}

func TestWhatAScopeIsBuiltFrom(t *testing.T) {
	if sc, err := ScopeFromMap(nil); err != nil || !sc.IsZero() {
		t.Errorf("from nothing = %v, %v", sc, err)
	}
	if sc, err := ScopeFromMap(map[string]string{"owner_id": "a", "agent_id": ""}); err != nil || sc != (Scope{OwnerID: "a"}) {
		t.Errorf("from a map = %v, %v", sc, err)
	}
	if _, err := ScopeFromMap(map[string]string{"tenant": "a"}); !errors.Is(err, ErrScope) || !strings.Contains(err.Error(), "unknown scope field") {
		t.Errorf("an unknown level = %v", err)
	}
	if got := scDump((Scope{OwnerID: "a", SessionID: "s"}).AsMap()); !strings.Contains(got, `{"owner_id":"a","session_id":"s"}`) {
		t.Errorf("as a map: %s", got)
	}
}

func TestTheSameTextIsKeptOnceInEachScope(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	alice, bob := scAs(t, w.root, "alice"), scAs(t, w.root, "bob")
	first, _, _, err := alice.Remember(ctx, "the same sentence for everyone", RememberOpts{Idempotent: true})
	if err != nil {
		t.Fatal(err)
	}
	again, _, _, _ := alice.Remember(ctx, "the same sentence for everyone", RememberOpts{Idempotent: true})
	if again.ID != first.ID {
		t.Error("the same text twice in one scope made two rows")
	}
	other, _, _, err := bob.Remember(ctx, "the same sentence for everyone", RememberOpts{Idempotent: true})
	if err != nil || other.ID == first.ID || other.OwnerID != "bob" {
		t.Errorf("bob's copy = %s of %q, %v", other.ID, other.OwnerID, err)
	}
}

func TestAConflictIsSettledWithinTheScope(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	if _, _, _, err := scAs(t, w.root, "alice").Remember(ctx, scBob+" the parcel depot opens at seven",
		RememberOpts{OnConflict: PolicySupersede}); err != nil {
		t.Fatal(err)
	}
	if m, err := w.root.GetByID(ctx, w.bob["a"]); err != nil || m.SupersededBy != "" {
		t.Errorf("bob's memory was superseded from alice's scope: %q, %v", m.SupersededBy, err)
	}
}

func TestTheSameSourceIsFiledInEachScope(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	text := "# Shared\n\nOne paragraph that both of them file.\n"
	alice, bob := scAs(t, w.root, "alice"), scAs(t, w.root, "bob")
	if _, err := alice.Ingest(ctx, text, IngestOpts{Source: "text:shared"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.Ingest(ctx, text, IngestOpts{Source: "text:shared"}); err != nil {
		t.Fatal(err)
	}
	if st, err := bob.SourceStatusOf("text:shared"); err != nil || st == nil || st.Live != 1 {
		t.Errorf("bob's source = %+v, %v", st, err)
	}
	count := func(s *MemoryStore) (n int) {
		mems, _ := s.ListRecent(ctx, 500, false, false)
		for _, m := range mems {
			if m.Source == "text:shared" {
				n++
			}
		}
		return n
	}
	if count(bob) != 1 || count(w.root) != 2 {
		t.Errorf("filed %d times for bob, %d in all", count(bob), count(w.root))
	}
}

func TestJournalEntriesNameTheirScope(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	links, _ := w.root.Journal().Read(ReadOpts{Op: "link", MemoryID: w.alice["a"]})
	if len(links) == 0 {
		t.Fatal("no link entry")
	}
	if within, _ := links[0].Meta["memory_scope"].(map[string]any); len(within) != 1 || within["owner_id"] != "alice" {
		t.Errorf("memory_scope = %v", links[0].Meta["memory_scope"])
	}
	plain, _, _, _ := w.root.Remember(ctx, "outside any scope", RememberOpts{})
	entries, _ := w.root.Journal().Read(ReadOpts{MemoryID: plain.ID})
	if _, said := entries[0].Meta["memory_scope"]; len(entries) != 1 || said {
		t.Errorf("an unscoped entry names a scope: %v", entries)
	}
}

func TestTheCapIsCountedWithinTheScope(t *testing.T) {
	root := scOpen(t, t.TempDir(), func(cfg *StoreConfig) { cfg.MaxMemories, cfg.QuotaPolicy = 2, "reject" })
	ctx := context.Background()
	for _, who := range []string{"alice", "bob"} {
		s := scAs(t, root, who)
		for _, n := range []string{"one", "two"} {
			if _, _, _, err := s.Remember(ctx, who+" "+n, RememberOpts{}); err != nil {
				t.Fatal(err)
			}
		}
		status, err := s.QuotaStatus(ctx)
		if err != nil || status["used"] != 2 || status["max"] != 2 {
			t.Errorf("%s: status = %v, %v", who, status, err)
		}
		if within, _ := status["scope"].(map[string]string); within["owner_id"] != who || len(within) != 1 {
			t.Errorf("%s: scope in the status = %v", who, status["scope"])
		}
		if _, _, _, err := s.Remember(ctx, who+" three", RememberOpts{}); err == nil {
			t.Errorf("%s: a third memory fitted under a cap of two", who)
		} else if _, full := AsQuotaExceeded(err); !full {
			t.Errorf("%s: %v", who, err)
		}
	}
	if n, _ := root.Count(ctx); n != 4 {
		t.Errorf("count = %d", n)
	}
	status, _ := root.QuotaStatus(ctx)
	if _, said := status["scope"]; said {
		t.Error("an unscoped status names a scope")
	}
}

func TestEvictionTakesOnlyFromTheScope(t *testing.T) {
	root := scOpen(t, t.TempDir(), func(cfg *StoreConfig) {
		cfg.MaxMemories, cfg.QuotaPolicy, cfg.QuotaProtectTypes = 3, "lru", []string{}
	})
	ctx := context.Background()
	bob, alice := scAs(t, root, "bob"), scAs(t, root, "alice")
	var kept []string
	for i := 0; i < 3; i++ {
		m, _, _, err := bob.Remember(ctx, fmt.Sprintf("bob %d", i), RememberOpts{Type: Episodic})
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, m.ID)
	}
	for i := 0; i < 6; i++ {
		if _, _, _, err := alice.Remember(ctx, fmt.Sprintf("alice %d", i), RememberOpts{Type: Episodic}); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := alice.Count(ctx); n > 3 {
		t.Errorf("alice holds %d under a cap of 3", n)
	}
	if still, _ := root.GetMany(ctx, kept); len(still) != len(kept) {
		t.Errorf("%d of bob's %d are left", len(still), len(kept))
	}
}

// A store that knows nothing of scopes: rows without the keys, a journal
// without memory_scope. Opened with no scope it behaves as before; opened
// within one it shows none of them.
func TestAnOldStoreIsUnchanged(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	old := scOpen(t, dir, nil)
	a, _, _, err := old.Remember(ctx, "written before scopes existed", RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Edit(ctx, a.ID, EditOpts{Text: strp("written before scopes existed, then edited")}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(old.Journal().Path)
	for _, word := range []string{"memory_scope", "owner_id", "agent_id", "session_id"} {
		if bytes.Contains(raw, []byte(word)) {
			t.Errorf("an unscoped store wrote %q to its journal", word)
		}
	}
	hits, err := old.Recall(ctx, "written before scopes", 5, RecallOpts{})
	if err != nil || len(hits) != 1 {
		t.Fatalf("recall = %d, %v", len(hits), err)
	}
	history, _ := old.History(ctx, a.ID, true)
	if len(history) != 2 {
		t.Errorf("history = %d entries", len(history))
	}
	alice := scAs(t, old, "alice")
	if n, _ := alice.Count(ctx); n != 0 {
		t.Errorf("a scope sees %d rows of a store without scopes", n)
	}
	if page, _ := alice.Changes(0, 500, "full"); len(page.Changes) != 0 {
		t.Errorf("a scope is told of %d changes of no scope", len(page.Changes))
	}
	if done, _ := alice.Undo(ctx, lastEntry(t, old)); done {
		t.Error("a scope undid an entry of no scope")
	}
}

// The seam itself: a backend that a scope could read past would show here.
func TestTheScopedBackendNarrowsEveryCall(t *testing.T) {
	w := scNewWorld(t)
	ctx := context.Background()
	alice := scAs(t, w.root, "alice")
	b := alice.backend
	theirs := scValues(w.bob)
	check := func(what string, items []vector.Item, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
		for _, it := range items {
			if it.Metadata["owner_id"] != "alice" {
				t.Errorf("%s returned a row of %q", what, it.Metadata["owner_id"])
			}
		}
	}
	items, err := b.All(ctx)
	check("All", items, err)
	mine := len(items)
	if n, _ := b.Count(ctx); n != mine || mine == 0 {
		t.Errorf("Count = %d, All = %d", n, mine)
	}
	items, err = b.Get(ctx, append(theirs, w.alice["a"]))
	check("Get", items, err)
	if len(items) != 1 {
		t.Errorf("Get = %d rows", len(items))
	}
	items, err = b.SearchDocuments(ctx, "parcel", 100)
	check("SearchDocuments", items, err)
	items, err = b.SearchMetadata(ctx, map[string]string{"type": "semantic"}, 0)
	check("SearchMetadata", items, err)
	if items, _ = b.SearchMetadata(ctx, map[string]string{"owner_id": "bob"}, 0); len(items) != 0 {
		t.Errorf("asking for another owner by metadata = %d rows", len(items))
	}
	if items, _ = b.SearchMetadata(ctx, nil, 0); len(items) != 0 {
		t.Errorf("an empty where = %d rows", len(items))
	}
	vecs, _ := alice.embed(ctx, []string{scBob + " the parcel depot opens at seven"})
	hits, err := b.Query(ctx, vecs[0], 100)
	if err != nil || len(hits) != mine {
		t.Errorf("Query = %d hits of %d, %v", len(hits), mine, err)
	}
	for _, h := range hits {
		if h.Metadata["owner_id"] != "alice" {
			t.Errorf("Query returned a row of %q", h.Metadata["owner_id"])
		}
	}
	if hits, _ = b.Query(ctx, vecs[0], 2); len(hits) != 2 {
		t.Errorf("Query for two = %d", len(hits))
	}
	// Writes at a row of another scope.
	before := scOthers(t, w.root)
	if err := b.UpdateMetadata(ctx, w.bob["a"], map[string]string{"importance": "1"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateMetadata of another's row = %v", err)
	}
	if n, err := b.UpdateMetadataMany(ctx, []vector.MetadataPatch{{ID: w.bob["a"], Meta: map[string]string{"importance": "1"}},
		{ID: w.alice["a"], Meta: map[string]string{"importance": "0.25"}}}); n != 1 || err != nil {
		t.Errorf("UpdateMetadataMany = %d, %v", n, err)
	}
	if err := b.Delete(ctx, theirs); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if err := b.Add(ctx, []vector.Item{{ID: w.bob["a"], Content: "taken over", Embedding: vecs[0],
		Metadata: map[string]string{"type": "semantic"}}}); !errors.Is(err, ErrScope) {
		t.Errorf("Add over another's row = %v", err)
	}
	if err := b.Add(ctx, []vector.Item{{ID: "new-row", Content: "smuggled", Embedding: vecs[0],
		Metadata: map[string]string{"type": "semantic", "owner_id": "bob"}}}); !errors.Is(err, ErrScope) {
		t.Errorf("Add of a row stamped for another = %v", err)
	}
	if after := scOthers(t, w.root); after != before {
		t.Error("a write through the scoped backend changed another's rows")
	}
	if err := b.Add(ctx, []vector.Item{{ID: "new-row", Content: "hers", Embedding: vecs[0],
		Metadata: map[string]string{"type": "semantic"}}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := w.root.rawBackend.Get(ctx, []string{"new-row"}); len(got) != 1 || got[0].Metadata["owner_id"] != "alice" {
		t.Errorf("a row added through the scoped backend is not stamped: %v", got)
	}
}

// No file of the package may reach the rows of a scoped store other than
// through s.backend: the unfiltered ones are for the gateway, the link index,
// the quota and the scope seam itself.
func TestNoFileReadsPastTheScope(t *testing.T) {
	allowed := map[string]bool{"guard.go": true, "linkindex.go": true, "quota.go": true, "scopeview.go": true,
		"gateway.go": true, "identity.go": true, "sources.go": true, "store.go": true, "erasure.go": true,
		// A backup is of the whole store and refuses within a scope.
		"backup.go": true}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || allowed[file] {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, word := range []string{"s.rawBackend", "s.unscoped", "wholeBackend()", "journalFile"} {
			if bytes.Contains(raw, []byte(word)) && !(word == "journalFile" && strings.HasPrefix(file, "journal")) {
				t.Errorf("%s uses %s: rows and entries are read through s.backend and s.journal", file, word)
			}
		}
	}
}
