package memory

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// srcModel opens the store at dir as if configured with a model of that name;
// "" leaves the embedder unnamed.
func srcModel(t *testing.T, dir, model string, dim int) *srcStore {
	t.Helper()
	return srcOpen(t, dir, dim, func(c *StoreConfig) { c.EmbeddingModel = model })
}

func srcRecord(t *testing.T, dir string) *embedderRecord {
	t.Helper()
	return loadEmbedderRecord(dir, "docs")
}

func srcIsMismatch(err error) bool {
	var m *EmbedderMismatchError
	return errors.As(err, &m)
}

func TestTheFirstWriteRecordsTheEmbedder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	s := srcModel(t, dir, "model-a", 32)
	s.find("anything", 3, RecallOpts{})
	srcEq(t, "state", s.EmbedderStatus(srcCtx)["state"], "unknown")
	if srcRecord(t, dir) != nil {
		t.Fatal("reading an empty store wrote a record")
	}
	s.add("a fact", RememberOpts{})
	raw, err := os.ReadFile(embedderRecordPath(dir, "docs"))
	srcOK(t, err)
	var data map[string]any
	srcOK(t, json.Unmarshal(raw, &data))
	srcEq(t, "record", []any{data["identity"], data["dimension"], data["collection"], data["version"]},
		[]any{"model-a", 32.0, "docs", 1.0})
	srcEq(t, "state", s.EmbedderStatus(srcCtx)["state"], "match")
	_, err = s.Nuke(srcCtx)
	srcOK(t, err)
	if srcRecord(t, dir) == nil {
		t.Error("nuke dropped the record")
	}
}

func TestAMatchingNameCostsNoProbe(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	srcModel(t, dir, "model-a", 32).add("a fact", RememberOpts{})
	again := srcModel(t, dir, "model-a", 32)
	again.find("a new query", 3, RecallOpts{})
	srcEq(t, "embedded", again.emb.calls, [][]string{{"a new query"}})
}

func TestAMismatchIsRefused(t *testing.T) {
	withVectors, textOnly := filepath.Join(t.TempDir(), "v.ahkai"), filepath.Join(t.TempDir(), "t.ahkai")
	b := srcModel(t, filepath.Join(t.TempDir(), "store"), "model-b", 32)
	b.add("a fact from another store", RememberOpts{})
	for path, vectors := range map[string]bool{withVectors: true, textOnly: false} {
		_, err := b.Export(srcCtx, path, ExportOpts{IncludeVectors: vectors})
		srcOK(t, err)
	}

	for _, c := range []struct {
		name, model string
		dim         int
	}{{"another name", "model-b", 32}, {"same name, another width", "model-a", 48}, {"unnamed, another width", "", 48}} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			a := srcModel(t, dir, "model-a", 32)
			kept, gone, trashed := a.add("a fact", RememberOpts{}), a.add("forgotten", RememberOpts{}), a.add("trashed", RememberOpts{})
			_, err := a.Forget(srcCtx, gone.ID)
			srcOK(t, err)
			_, err = a.Trash(srcCtx, trashed.ID)
			srcOK(t, err)

			s := srcModel(t, dir, c.model, c.dim)
			for name, call := range map[string]func() error{
				"recall": func() error { _, err := s.Recall(srcCtx, "a fact", 3, RecallOpts{}); return err },
				"hybrid": func() error { _, err := s.Recall(srcCtx, "a fact", 3, RecallOpts{Mode: ModeHybrid}); return err },
				"remember": func() error {
					_, _, _, err := s.Remember(srcCtx, "another", RememberOpts{})
					return err
				},
				"many": func() error {
					_, err := s.RememberMany(srcCtx, []RememberItem{{Text: "one"}, {Text: "two"}}, 8, "", false)
					return err
				},
				"edit":    func() error { _, err := s.Edit(srcCtx, kept.ID, EditOpts{Text: srcPtr("changed")}); return err },
				"restore": func() error { _, _, err := s.TrashRestore(srcCtx, trashed.ID); return err },
				"undo": func() error {
					_, err := s.Undo(srcCtx, lastJournalEntry(t, s.MemoryStore, "forget", gone.ID))
					return err
				},
				"ingest": func() error { _, err := s.Ingest(srcCtx, srcText(2, nil), IngestOpts{Source: srcDoc}); return err },
			} {
				if err := call(); !srcIsMismatch(err) {
					t.Errorf("%s: err = %v", name, err)
				}
			}
			if c.model == "model-b" {
				if _, err := s.Import(srcCtx, textOnly, ImportOpts{}); !srcIsMismatch(err) {
					t.Errorf("import: err = %v", err)
				}
				// The archive's own vectors are of model-b, and as foreign here.
				sum, err := s.Import(srcCtx, withVectors, ImportOpts{})
				if !srcIsMismatch(err) || sum.Imported != 0 {
					t.Errorf("import with vectors: %+v %v", sum, err)
				}
			}
			n, _ := s.Count(srcCtx)
			srcEq(t, "rows", n, 1)
			srcEq(t, "record", srcRecord(t, dir).Identity, "model-a")
			srcEq(t, "state", s.EmbedderStatus(srcCtx)["state"], "mismatch")

			// What embeds nothing still works.
			_, err = s.Edit(srcCtx, kept.ID, EditOpts{Importance: Float32Ptr(0.9), Source: srcPtr("text:x")})
			srcOK(t, err)
			rows, err := s.rowsOf(srcCtx, "text:x")
			if err != nil || len(rows) != 1 || rows[0].Importance != 0.9 {
				t.Errorf("rows by source: %v %v", rows, err)
			}
			if ok, err := s.Forget(srcCtx, kept.ID); !ok || err != nil {
				t.Errorf("Forget = %v %v", ok, err)
			}
		})
	}
}

func TestTheMismatchErrorNamesBothModelsAndBothFixes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	srcModel(t, dir, "model-a", 32).add("a fact", RememberOpts{})
	s := srcModel(t, dir, "model-b", 32)
	_, err := s.Recall(srcCtx, "a fact", 1, RecallOpts{})
	for _, part := range []string{"model-a", "model-b", "rebuild-vectors", "recorded embedder"} {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("%v does not mention %q", err, part)
		}
	}
	check := s.Readiness(srcCtx, 0)["checks"].(map[string]any)["embedder_identity"]
	srcEq(t, "readiness", check, any(map[string]any{"ok": false, "state": "mismatch",
		"configured": "model-b", "recorded": "model-a"}))
}

func TestAnUnnamedEmbedderIsComparedByWidthOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	m := srcModel(t, dir, "model-a", 32).add("a fact", RememberOpts{})
	srcEq(t, "hits", srcIDs(srcModel(t, dir, "", 32).find("a fact", 3, RecallOpts{})), []string{m.ID})
}

func TestTheMismatchCanBeAllowed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	srcModel(t, dir, "model-a", 32).add("a fact", RememberOpts{})
	flag := srcOpen(t, dir, 32, func(c *StoreConfig) { c.EmbeddingModel, c.AllowEmbedderMismatch = "model-b", true })
	srcEq(t, "hits with the flag", len(flag.find("a fact", 3, RecallOpts{})), 1)
	t.Setenv("AI_HOUKAI_ALLOW_EMBEDDER_MISMATCH", "1")
	srcEq(t, "hits with the variable", len(srcModel(t, dir, "model-b", 32).find("a fact", 3, RecallOpts{})), 1)
	srcEq(t, "record", srcRecord(t, dir).Identity, "model-a")
}

func TestRebuildVectors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	a := srcModel(t, dir, "model-a", 32)
	m := a.add("first fact", RememberOpts{Tags: []string{"t1"}})
	other := a.add("second fact", RememberOpts{})
	old := a.add("an old fact", RememberOpts{})
	srcOK(t, a.Link(srcCtx, m.ID, other.ID, RelRelated))
	srcOK(t, a.Supersede(srcCtx, old.ID, other.ID))
	want := *a.get(m.ID)

	s := srcModel(t, dir, "model-b", 48)
	s.emb.err = errSrcCrash
	if _, err := s.RebuildVectors(srcCtx); !errors.Is(err, errSrcCrash) {
		t.Fatalf("err = %v", err)
	}
	srcEq(t, "record after a failure", srcRecord(t, dir).Identity, "model-a")
	srcEq(t, "hits after a failure", len(srcModel(t, dir, "model-a", 32).find("first fact", 5, RecallOpts{NoTouch: true})), 2)

	s.emb.err = nil
	n, err := s.RebuildVectors(srcCtx)
	srcOK(t, err)
	srcEq(t, "rebuilt", n, 3)
	srcEq(t, "record", *srcRecord(t, dir), embedderRecord{"model-b", 48, true})
	srcEq(t, "row", *s.get(m.ID), want)
	srcEq(t, "superseded by", s.get(old.ID).SupersededBy, other.ID)
	hits := s.find("first fact", 5, RecallOpts{NoTouch: true})
	if len(hits) != 2 || hits[0].ID != m.ID {
		t.Errorf("hits %v", srcIDs(hits))
	}
	// Content is unchanged, so replaying the journal must not see a wipe.
	past, err := s.StateAt(srcCtx, 9e9)
	srcOK(t, err)
	srcEq(t, "replayed rows", len(past), 3)
	lastJournalEntry(t, s.MemoryStore, "rebuild_vectors", "")

	_, err = s.Nuke(srcCtx)
	srcOK(t, err)
	_, err = s.RebuildVectors(srcCtx)
	srcOK(t, err)
	if srcRecord(t, dir) != nil {
		t.Error("an empty rebuild kept the record")
	}
}

func TestTheModelBehindANameChanged(t *testing.T) {
	s := srcModel(t, filepath.Join(t.TempDir(), "store"), "model-a", 32)
	s.add("a fact", RememberOpts{})
	s.emb.dim = 48
	if _, _, _, err := s.Remember(srcCtx, "text of another width", RememberOpts{}); !srcIsMismatch(err) ||
		!strings.Contains(err.Error(), "model-a") {
		t.Errorf("err = %v", err)
	}
}

func TestAdoption(t *testing.T) {
	legacy := func(t *testing.T, dim int) string {
		dir := filepath.Join(t.TempDir(), "store")
		srcModel(t, dir, "model-a", dim).add("a fact", RememberOpts{})
		srcOK(t, os.Remove(embedderRecordPath(dir, "docs")))
		return dir
	}
	recall := func(s *srcStore) error { _, err := s.Recall(srcCtx, "a fact", 1, RecallOpts{}); return err }

	t.Run("without a record the current model is adopted", func(t *testing.T) {
		dir := legacy(t, 32)
		srcOK(t, recall(srcModel(t, dir, "model-z", 32)))
		srcEq(t, "record", srcRecord(t, dir).Identity, "model-z")
	})
	t.Run("unless the width disagrees", func(t *testing.T) {
		dir := legacy(t, 48)
		if err := recall(srcModel(t, dir, "model-a", 32)); !srcIsMismatch(err) {
			t.Errorf("err = %v", err)
		}
		if srcRecord(t, dir) != nil {
			t.Error("a record was written")
		}
	})
	t.Run("a moved store keeps its identity", func(t *testing.T) {
		root := t.TempDir()
		from, to := filepath.Join(root, "store"), filepath.Join(root, "renamed")
		srcModel(t, from, "model-a", 32).add("a fact", RememberOpts{})
		srcOK(t, os.Rename(from, to))
		if err := recall(srcModel(t, to, "model-b", 32)); !srcIsMismatch(err) || !strings.Contains(err.Error(), "model-a") {
			t.Errorf("err = %v", err)
		}
		srcOK(t, recall(srcModel(t, to, "model-a", 32)))
		srcEq(t, "record", srcRecord(t, to).Identity, "model-a")
	})
	t.Run("a copied directory brings its record along", func(t *testing.T) {
		root, elsewhere := t.TempDir(), filepath.Join(t.TempDir(), "backup")
		srcModel(t, filepath.Join(root, "store"), "model-a", 32).add("a fact", RememberOpts{})
		srcOK(t, os.CopyFS(elsewhere, os.DirFS(root)))
		if err := recall(srcModel(t, filepath.Join(elsewhere, "store"), "model-b", 32)); !srcIsMismatch(err) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a sibling's record is not adopted", func(t *testing.T) {
		root := t.TempDir()
		srcModel(t, filepath.Join(root, "store"), "model-a", 32).add("a fact", RememberOpts{})
		second := filepath.Join(root, "second")
		srcModel(t, second, "model-b", 32).add("a fact", RememberOpts{})
		srcOK(t, os.Remove(embedderRecordPath(second, "docs")))
		srcOK(t, recall(srcModel(t, second, "model-b", 32)))
		srcEq(t, "record", srcRecord(t, second).Identity, "model-b")
	})
	t.Run("a corrupt record is set aside", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "store")
		srcModel(t, dir, "model-a", 32).add("a fact", RememberOpts{})
		path := embedderRecordPath(dir, "docs")
		srcOK(t, os.WriteFile(path, []byte("{not json"), 0o600))
		srcOK(t, recall(srcModel(t, dir, "model-a", 32)))
		kept, _ := filepath.Glob(path + ".corrupt-*")
		if len(kept) != 1 || srcRecord(t, dir).Identity != "model-a" {
			t.Errorf("set aside %v, record %+v", kept, srcRecord(t, dir))
		}
	})
}

func TestCopyAndDeleteCarryTheRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	srcModel(t, dir, "model-a", 32).add("a fact", RememberOpts{})
	CopyEmbedderRecord(dir, "docs", "docs2")
	if _, _, differ := EmbeddersDiffer(dir, "docs", "docs2"); differ || loadEmbedderRecord(dir, "docs2") == nil {
		t.Error("the copy has another record")
	}
	saveEmbedderRecord(dir, "docs3", embedderRecord{"model-b", 32, true})
	if a, b, differ := EmbeddersDiffer(dir, "docs", "docs3"); !differ || a != "model-a" || b != "model-b" {
		t.Errorf("EmbeddersDiffer = %q %q %v", a, b, differ)
	}
	for range 2 { // deleting what is not there is fine
		srcOK(t, DeleteEmbedderRecord(dir, "docs2"))
	}
	if loadEmbedderRecord(dir, "docs2") != nil {
		t.Error("the record is still there")
	}
}
