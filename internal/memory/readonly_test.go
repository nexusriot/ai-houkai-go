package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/inflight"
)

// srcFiles is every file under root with its size and modification time.
func srcFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	srcOK(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err == nil {
			out[path] = fmt.Sprint(info.Size(), info.ModTime().UnixNano())
		}
		return err
	}))
	return out
}

func TestAReadOnlyStoreChangesNothing(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "store")
	w := srcOpen(t, dir, 32, nil)
	filed := w.file(srcText(3, nil), nil)
	m, other := w.add("a fact", RememberOpts{Pinned: true}), w.add("another fact", RememberOpts{})
	gone := w.add("trashed", RememberOpts{})
	_, err := w.Trash(srcCtx, gone.ID)
	srcOK(t, err)

	s := srcOpen(t, dir, 32, func(c *StoreConfig) { c.ReadOnly = true })
	before := srcFiles(t, root)
	for name, change := range map[string]func() error{
		"remember": func() error { _, _, _, err := s.Remember(srcCtx, "new", RememberOpts{}); return err },
		"remember many": func() error {
			_, err := s.RememberMany(srcCtx, []RememberItem{{Text: "new"}}, 8, "", false)
			return err
		},
		"edit":       func() error { _, err := s.Edit(srcCtx, m.ID, EditOpts{Importance: Float32Ptr(0.1)}); return err },
		"edit text":  func() error { _, err := s.Edit(srcCtx, m.ID, EditOpts{Text: srcPtr("other")}); return err },
		"link":       func() error { return s.Link(srcCtx, m.ID, other.ID, RelRelated) },
		"supersede":  func() error { return s.Supersede(srcCtx, m.ID, other.ID) },
		"forget":     func() error { _, err := s.Forget(srcCtx, m.ID); return err },
		"trash":      func() error { _, err := s.Trash(srcCtx, m.ID); return err },
		"restore":    func() error { _, _, err := s.TrashRestore(srcCtx, gone.ID); return err },
		"purge":      func() error { _, err := s.TrashPurge(gone.ID); return err },
		"nuke":       func() error { _, err := s.Nuke(srcCtx); return err },
		"rebuild":    func() error { _, err := s.RebuildVectors(srcCtx); return err },
		"ingest":     func() error { _, err := s.Ingest(srcCtx, srcText(4, nil), IngestOpts{Source: srcDoc}); return err },
		"ingest new": func() error { _, err := s.Ingest(srcCtx, srcText(4, nil), IngestOpts{Source: "text:new"}); return err },
		"card": func() error {
			_, err := s.Ingest(srcCtx, srcText(3, nil), IngestOpts{Source: srcDoc, IngestCommon: IngestCommon{Card: true}})
			return err
		},
		"forget source": func() error {
			_, err := s.ForgetSource(srcCtx, srcDoc, false, false)
			return err
		},
	} {
		if err := change(); !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	// Everything that only reads still works, and records no access.
	srcEq(t, "ingest", s.file(srcText(3, nil), nil).Status, "unchanged")
	srcEq(t, "ingest ids", s.file(srcText(3, nil), nil).IDs, filed.IDs)
	hit := s.find("a fact", 1, RecallOpts{Mode: ModeHybrid})[0]
	srcEq(t, "hit", [2]any{hit.ID, hit.AccessCount}, [2]any{m.ID, 0})
	_, err = s.RecallPack(srcCtx, "fact", PackOpts{TokenBudget: 200, IncludePinned: true})
	srcOK(t, err)
	_, err = s.AutoContextPack(srcCtx, "another fact", AutoContextOpts{TokenBudget: 200, MaxPhrases: 3})
	srcOK(t, err)
	n, err := s.ForgetSource(srcCtx, srcDoc, true, false)
	srcOK(t, err)
	srcEq(t, "would remove", n, 3)
	srcEq(t, "files", srcFiles(t, root), before)
	srcEq(t, "writes", len(s.db.ops), 0)
}

func TestAnAbandonedMarkerMeansAnUncleanExit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	s := srcOpen(t, dir, 32, nil)
	srcEq(t, "first open", s.LastExit(), "clean")
	s.add("a fact", RememberOpts{})
	if _, err := os.Stat(s.marker); !os.IsNotExist(err) {
		t.Errorf("a finished write left its marker: %v", err)
	}
	// No process has this pid: it is above the kernel's limit.
	left := filepath.Join(filepath.Dir(s.marker), filepath.Base(s.marker[:len(s.marker)-len(filepath.Ext(s.marker))])+".999999999")
	srcOK(t, os.WriteFile(left, nil, 0o600))
	srcEq(t, "abandoned", inflight.Abandoned(dir, "docs"), []string{left})
	reader := srcOpen(t, dir, 32, func(c *StoreConfig) { c.ReadOnly = true })
	srcEq(t, "read-only open", reader.LastExit(), "clean")
	srcEq(t, "next open", srcOpen(t, dir, 32, nil).LastExit(), "unclean")
	srcEq(t, "the one after", srcOpen(t, dir, 32, nil).LastExit(), "clean")
}

func TestPinnedChangesAreNoticed(t *testing.T) {
	s := srcNew(t)
	plain := s.add("a plain fact", RememberOpts{})
	srcEq(t, "plain write", s.TakePinnedChanged(), false)
	_, err := s.Edit(srcCtx, plain.ID, EditOpts{Pinned: srcPtr(true)})
	srcOK(t, err)
	srcEq(t, "pinned", s.TakePinnedChanged(), true)
	srcEq(t, "asked again", s.TakePinnedChanged(), false)
	_, err = s.Forget(srcCtx, plain.ID)
	srcOK(t, err)
	srcEq(t, "pinned row removed", s.TakePinnedChanged(), true)
}
