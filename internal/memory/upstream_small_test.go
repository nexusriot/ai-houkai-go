package memory

// Ports of upstream tests for small changes that belonged to no feature:
// tests/test_export_import.py, tests/test_facts.py, tests/test_curation.py.

import (
	"bytes"
	"compress/gzip"
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// usArchive exports two memories and returns the archive's lines.
func usArchive(t *testing.T) (header string, rows []string) {
	t.Helper()
	source := newJournaledMemStore(t)
	fkMust[[]Memory](t)(source.RememberMany(context.Background(), []RememberItem{{Text: "one"}, {Text: "two"}}, 16, "", false))
	lines := bkExport(t, source)
	path := filepath.Join(t.TempDir(), "x.ahkai")
	plain := false
	fkMust[ExportSummary](t)(source.Export(context.Background(), path, ExportOpts{IncludeVectors: true, Encrypt: &plain}))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	if _, err := text.ReadFrom(zr); err != nil {
		t.Fatal(err)
	}
	all := strings.Split(strings.TrimSpace(text.String()), "\n")
	if len(all) != 3 || len(lines) != 2 {
		t.Fatalf("archive has %d lines", len(all))
	}
	return all[0], all[1:]
}

func usWrite(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "y.ahkai")
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(strings.Join(lines, "\n")))
	_ = zw.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestARowOfTheWrongShapeDoesNotStopTheOthers(t *testing.T) {
	header, rows := usArchive(t)
	for _, policy := range []ImportConflictPolicy{ImportSkip, ImportErrorPolicy, ImportRename, ImportOverwrite} {
		for _, row := range []string{"5", "[]", "null", `"text"`, `{"text": "x", "meta": [1]}`} {
			target := newJournaledMemStore(t)
			path := usWrite(t, append([]string{header, row}, rows...)...)
			sum, err := target.Import(context.Background(), path, ImportOpts{OnConflict: policy})
			if err != nil {
				t.Errorf("%s, row %s: %v", policy, row, err)
				continue
			}
			if n, _ := target.Count(context.Background()); sum.Imported != 2 || len(sum.Errors) != 1 || n != 2 {
				t.Errorf("%s, row %s: imported %d, errors %d, count %d; want 2, 1, 2", policy, row, sum.Imported,
					len(sum.Errors), n)
			}
		}
	}
}

func TestAHeaderOfTheWrongShapeIsNotAnExport(t *testing.T) {
	for _, header := range []string{"[]", "5", "null"} {
		target := newJournaledMemStore(t)
		if _, err := target.Import(context.Background(), usWrite(t, header, ""), ImportOpts{}); err == nil {
			t.Errorf("a header %s was taken for an export", header)
		}
	}
}

func TestAnArchiveChangedInTheMiddleIsRefusedWhole(t *testing.T) {
	ctx := context.Background()
	source, target := newJournaledMemStore(t), newJournaledMemStore(t)
	items := make([]RememberItem, 50)
	for i := range items {
		items[i].Text = "row " + strings.Repeat("x", i%7) + " " + string(rune('a'+i%26)) + " " + ContentHash(string(rune(i)))
	}
	fkMust[[]Memory](t)(source.RememberMany(ctx, items, 64, PolicyIgnore, false))
	path := filepath.Join(t.TempDir(), "x.ahkai")
	plain := false
	fkMust[ExportSummary](t)(source.Export(ctx, path, ExportOpts{IncludeVectors: true, Encrypt: &plain}))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(raw) / 2; i < len(raw)/2+8; i++ {
		raw[i] = 0xff
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Import(ctx, path, ImportOpts{}); err == nil {
		t.Error("a damaged archive was imported")
	}
	if n, _ := target.Count(ctx); n != 0 {
		t.Errorf("%d rows of a damaged archive were written", n)
	}
}

func TestAPlanRestatingTwoFactsAlikeAddsOne(t *testing.T) {
	ctx := context.Background()
	s := fkStore(t)
	several := false
	low, high := float32(0.2), float32(0.9)
	t0 := fkT0
	a := fkAssert(t, s, "api", "listens_on", "8080", FactOpts{ValidFrom: &t0, SingleValued: &several, Importance: &low}).Memory
	b := fkAssert(t, s, "api", "bound_to", "8080", FactOpts{ValidFrom: &t0, SingleValued: &several, Importance: &high}).Memory
	applied, stale, err := s.ApplyFactNormalize(ctx, FactPlan{Kind: "facts", Facts: []FactRewrite{
		{ID: a.ID, NewPredicate: "port", NewObject: "8080"}, {ID: b.ID, NewPredicate: "port", NewObject: "8080"}}}, true)
	if err != nil || applied != 2 || stale != 0 {
		t.Fatalf("applied %d, stale %d, %v", applied, stale, err)
	}
	active := fkQuery(t, s, FactQueryOpts{Subject: "api"}).Active
	if len(active) != 1 {
		t.Fatalf("%d facts are open, want the one both were restated as: %+v", len(active), active)
	}
	if active[0].FactPredicate != "port" || active[0].Importance != high {
		t.Errorf("the fact left is %s at importance %v, want port at %v", active[0].FactPredicate, active[0].Importance, high)
	}
	if ok, err := s.Undo(ctx, s.Journal().Tail(1, ReadOpts{})[0]); err != nil || !ok {
		t.Errorf("the last step cannot be undone alone: %v, %v", ok, err)
	}
}

// Port of test_what_is_trashed_after_damage_can_be_restored.
func TestWhatIsTrashedAfterDamageCanBeRestored(t *testing.T) {
	ctx := context.Background()
	for _, damage := range []string{"cut", "changed", "junk", "not utf-8"} {
		t.Run(damage, func(t *testing.T) {
			s := newJournaledMemStore(t)
			mems := fkMust[[]Memory](t)(s.RememberMany(ctx, []RememberItem{{Text: "before"}, {Text: "at the damage"},
				{Text: "after"}}, 16, "", false))
			a, b, c := mems[0], mems[1], mems[2]
			cjOK(t)(s.Trash(ctx, a.ID))
			st, err := os.Stat(s.TrashPath())
			if err != nil {
				t.Fatal(err)
			}
			size := int(st.Size())
			cjOK(t)(s.Trash(ctx, b.ID))
			raw, err := os.ReadFile(s.TrashPath())
			if err != nil {
				t.Fatal(err)
			}
			var bad bytes.Buffer
			zw := gzip.NewWriter(&bad)
			_, _ = zw.Write([]byte{0xff, 0xfe, '\n'})
			_ = zw.Close()
			changed := append([]byte{}, raw...)
			copy(changed[size+20:], []byte{0xff, 0xff, 0xff})
			damaged := map[string][]byte{"cut": raw[:len(raw)-9], "junk": []byte("junk"), "changed": changed,
				"not utf-8": append(append([]byte{}, raw...), bad.Bytes()...)}[damage]
			if err := os.WriteFile(s.TrashPath(), damaged, 0o600); err != nil {
				t.Fatal(err)
			}
			cjOK(t)(s.Trash(ctx, c.ID))
			left := map[string]bool{}
			for _, e := range fkMust[[]TrashEntry](t)(s.TrashList()) {
				left[e.MemoryID] = true
			}
			if !left[c.ID] || (damage != "junk" && !left[a.ID]) {
				t.Fatalf("the trash lists %v", left)
			}
			back, ok, err := s.TrashRestore(ctx, c.ID)
			if err != nil || !ok || back.Text != "after" {
				t.Fatalf("restore: %+v, %v, %v", back, ok, err)
			}
			kept, _ := filepath.Glob(s.TrashPath() + ".corrupt-*")
			if len(kept) != 1 {
				t.Errorf("%d copies of the damaged file were kept, want 1", len(kept))
			}
		})
	}
}

// Port of test_nan_is_not_a_number_to_store: it passes every range check.
func TestNaNIsNotANumberToStore(t *testing.T) {
	ctx := context.Background()
	s := newJournaledMemStore(t)
	four := float32(0.4)
	kept, _, _, err := s.Remember(ctx, "kept", RememberOpts{Importance: &four})
	if err != nil {
		t.Fatal(err)
	}
	nan, nan32 := math.NaN(), float32(math.NaN())
	for name, o := range map[string]RememberOpts{"importance": {Importance: &nan32}, "expires_at": {ExpiresAt: &nan},
		"ttl_seconds": {TTLSeconds: &nan}, "valid_from": {ValidFrom: &nan}, "valid_until": {ValidUntil: &nan}} {
		if _, _, _, err := s.Remember(ctx, "refused "+name, o); err == nil {
			t.Errorf("remember took NaN for %s", name)
		}
	}
	for name, o := range map[string]EditOpts{"importance": {Importance: &nan32}, "expires_at": {ExpiresAt: &nan},
		"valid_from": {ValidFrom: &nan}, "valid_until": {ValidUntil: &nan}} {
		if _, err := s.Edit(ctx, kept.ID, o); err == nil {
			t.Errorf("edit took NaN for %s", name)
		}
	}
	got := usRow(t, s, kept.ID)
	if n, _ := s.Count(ctx); n != 1 || got.Importance != four {
		t.Errorf("count %d, kept %+v", n, got)
	}
	inf := float32(math.Inf(1))
	if m, err := s.Edit(ctx, kept.ID, EditOpts{Importance: &inf}); err != nil || m.Importance != 1 {
		t.Errorf("an importance past the top is the top: %+v, %v", m, err)
	}
}

// Port of test_a_full_store_does_not_evict_the_fact_being_replaced.
func TestAFullStoreDoesNotEvictTheFactBeingReplaced(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "full", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := DefaultStoreConfig(filepath.Join(dir, "s"), "full")
	cfg.JournalEnabled, cfg.JournalPath = true, filepath.Join(dir, "journal.log")
	cfg.MaxMemories, cfg.QuotaPolicy = 5, "lru"
	s := NewMemoryStore(backend, &stubEmbedder{dim: 16}, cfg)
	old := fkAssert(t, s, "api", "owns", "Ana", fkAt(fkT0)).Memory
	for i := 0; i < 4; i++ {
		if _, _, _, err := s.Remember(ctx, "filler "+string(rune('a'+i)), RememberOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	res := fkAssert(t, s, "api", "owns", "Ben", FactOpts{})
	if n, _ := s.Count(ctx); len(res.Closed) != 1 || res.Closed[0] != old.ID || n > 5 {
		t.Errorf("closed %v (want %s), count %d", res.Closed, old.ID, n)
	}
}

func usRow(t *testing.T, s *MemoryStore, id string) Memory {
	t.Helper()
	it, err := s.itemByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return MetadataToMemory(it.ID, it.Content, it.Metadata)
}
