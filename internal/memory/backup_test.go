package memory

// Whole-store backups: making, checking, listing and restoring them.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// bkOpen opens collection of the store at path, as another process would.
func bkOpen(t *testing.T, path, collection string, mod func(*StoreConfig)) *MemoryStore {
	t.Helper()
	backend, err := vector.NewChromem(path, collection, dsDim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := DefaultStoreConfig(path, collection)
	if mod != nil {
		mod(&cfg)
	}
	s, err := OpenMemoryStore(backend, planted{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// bkStore is an empty store in a directory of its own.
func bkStore(t *testing.T) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return bkOpen(t, filepath.Join(t.TempDir(), "live", "chroma"), "main", nil)
}

func bkRemember(t *testing.T, s *MemoryStore, text string, tags ...string) Memory {
	t.Helper()
	m, _, _, err := s.Remember(context.Background(), text, RememberOpts{Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

const bkNotes = "# Notes\n\nSome text that is long enough to be kept as a chunk."

// bkFull is a store with something in every file kept beside it.
func bkFull(t *testing.T) *MemoryStore {
	t.Helper()
	ctx := context.Background()
	s := bkStore(t)
	a, b, c, d := bkRemember(t, s, "memory a", "a"), bkRemember(t, s, "memory b", "b"),
		bkRemember(t, s, "memory c", "c"), bkRemember(t, s, "memory d", "d")
	if err := s.Link(ctx, a.ID, b.ID, "refines"); err != nil {
		t.Fatal(err)
	}
	if err := s.Supersede(ctx, c.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Trash(ctx, d.ID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := s.FactAssert(ctx, "Ada", "works_on", "Engine", FactOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ingest(ctx, bkNotes, IngestOpts{Source: "text:notes"}); err != nil {
		t.Fatal(err)
	}
	registry := s.EntityRegistry()
	if registry.People == nil {
		registry.People = map[string]any{}
	}
	registry.People["Ada"] = "Ada"
	if err := registry.Save(EntityRegistryPath(s.cfg.Path, s.cfg.Collection)); err != nil {
		t.Fatal(err)
	}
	bkRemember(t, bkOpen(t, s.cfg.Path, "second", nil), "in another collection")
	return s
}

func bkBackup(t *testing.T, s *MemoryStore, dest string, opts BackupOpts) BackupSummary {
	t.Helper()
	made, err := s.Backup(context.Background(), dest, opts)
	if err != nil {
		t.Fatal(err)
	}
	return made
}

func bkRestore(archive, to string, mod func(*RestoreOpts)) (RestoreSummary, error) {
	opts := RestoreOpts{Embedder: planted{}}
	if mod != nil {
		mod(&opts)
	}
	return RestoreBackup(context.Background(), archive, to, opts)
}

func bkMustRestore(t *testing.T, archive, to string, mod func(*RestoreOpts)) RestoreSummary {
	t.Helper()
	result, err := bkRestore(archive, to, mod)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// bkWant fails unless err is a *BackupError that says want.
func bkWant(t *testing.T, err error, want string) {
	t.Helper()
	if !errors.Is(err, ErrBackup) || !strings.Contains(err.Error(), want) {
		t.Fatalf("want a backup error saying %q, got %v", want, err)
	}
}

// bkExport is what an export of the store holds, row by row.
func bkExport(t *testing.T, s *MemoryStore) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.ahkai")
	plain := false
	if _, err := s.Export(context.Background(), path,
		ExportOpts{IncludeVectors: true, IncludeSuperseded: true, Encrypt: &plain}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	text, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(text)), "\n")
	return lines[1:] // without the header, which says when
}

// bkContents is every file under dir, by name.
func bkContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			raw, _ := os.ReadFile(path)
			rel, _ := filepath.Rel(dir, path)
			files[filepath.ToSlash(rel)] = string(raw)
		}
		return nil
	})
	return files
}

func bkIDs(t *testing.T, s *MemoryStore) []string {
	t.Helper()
	items, err := s.AllRaw(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	sort.Strings(ids)
	return ids
}

func TestBackupRoundTripLosesNothing(t *testing.T) {
	for _, asTar := range []bool{false, true} {
		t.Run(fmt.Sprint("tar=", asTar), func(t *testing.T) {
			ctx := context.Background()
			full := bkFull(t)
			last := bkRemember(t, full, "the last one")
			tmp := t.TempDir()
			made := bkBackup(t, full, filepath.Join(tmp, "backups"), BackupOpts{Tar: asTar, Label: " before the move "})
			suffix := ".ahkbak"
			if asTar {
				suffix += ".tar"
			}
			if !strings.HasSuffix(made.Path, suffix) || !made.Quiesced || len(made.Warnings) != 0 {
				t.Fatalf("%+v", made)
			}
			info, err := VerifyBackup(made.Path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Label != "before the move" || info.State != "ok" || info.StoreName != "chroma" {
				t.Fatalf("%+v", info)
			}
			target := filepath.Join(tmp, "new", "place")
			result := bkMustRestore(t, made.Path, target, nil)
			count, _ := full.Count(ctx)
			if !reflect.DeepEqual(result.Collections, map[string]int{"main": count, "second": 1}) ||
				len(result.Warnings) != 0 || result.Replaced != nil {
				t.Fatalf("%+v", result)
			}

			copied := bkOpen(t, target, "main", nil)
			if before, after := bkExport(t, full), bkExport(t, copied); !reflect.DeepEqual(before, after) {
				t.Fatalf("the export differs:\n%s\n---\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
			}
			was, _ := full.TrashList()
			is, _ := copied.TrashList()
			if len(was) != 1 || len(is) != 1 || was[0].MemoryID != is[0].MemoryID {
				t.Fatalf("trash: %v, %v", was, is)
			}
			sources, err := copied.ListSources("")
			if err != nil || len(sources) != 1 || sources[0].Source != "text:notes" {
				t.Fatalf("sources: %v %v", sources, err)
			}
			again, err := copied.Ingest(ctx, bkNotes, IngestOpts{Source: "text:notes"})
			if err != nil || again.Status != "unchanged" {
				t.Fatalf("ingest again: %+v %v", again, err)
			}
			if _, ok := copied.EntityRegistry().People["Ada"]; !ok {
				t.Fatal("the registry did not come along")
			}
			factsWas, _ := full.FactQuery(ctx, FactQueryOpts{Subject: "Ada"})
			factsAre, err := copied.FactQuery(ctx, FactQueryOpts{Subject: "Ada"})
			if err != nil || len(factsAre.Active) != 1 || factsAre.Active[0].ID != factsWas.Active[0].ID {
				t.Fatalf("facts: %+v %v", factsAre, err)
			}
			if status := copied.EmbedderStatus(ctx); status["state"] != "match" {
				t.Fatalf("embedder: %v", status)
			}
			if status, err := copied.LinksStatus(ctx); err != nil || status["indexed"] != true {
				t.Fatalf("links: %v %v", status, err)
			}
			if report, err := copied.LinksReindex(ctx, true); err != nil || len(report.Differing) != 0 {
				t.Fatalf("link index: %+v %v", report, err)
			}
			if report := copied.Journal().Verify(); !report.OK {
				t.Fatalf("journal: %+v", report)
			}
			// History came along and is the copy's own: it can be undone there.
			entries, _ := copied.Journal().Read(ReadOpts{Op: "remember", MemoryID: last.ID})
			if len(entries) != 1 {
				t.Fatalf("history of the last memory: %v", entries)
			}
			if ok, err := copied.Undo(ctx, entries[0]); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if _, err := copied.GetByID(ctx, last.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("undone, yet there: %v", err)
			}
			second := bkOpen(t, target, "second", nil)
			if n, _ := second.Count(ctx); n != 1 {
				t.Fatalf("second collection: %d", n)
			}
		})
	}
}

func TestBackupSaysNothingAboutWhereItWasMade(t *testing.T) {
	full := bkFull(t)
	made := bkBackup(t, full, filepath.Join(t.TempDir(), "b"), BackupOpts{})
	here := filepath.Dir(sidecar.StoreParent(full.cfg.Path))
	for name, content := range bkContents(t, made.Path) {
		if strings.HasSuffix(name, ".json") && strings.Contains(content, here) {
			t.Errorf("%s names %s", name, here)
		}
	}
}

func TestEveryFileBesideAStoreIsAccountedFor(t *testing.T) {
	ctx := context.Background()
	full := bkFull(t)
	path := full.cfg.Path
	parent := sidecar.StoreParent(path)
	if err := spool.WriteSnapshot(path, "main", "hello"); err != nil {
		t.Fatal(err)
	}
	// What other parts of the module leave there, under the names they use.
	for _, name := range []string{
		"maintenance_state." + sidecar.SharedKey(path, "main") + ".json",
		"maintenance_state." + sidecar.SharedKey(path, "main") + ".lock",
		"maintenance." + sidecar.SharedKey(path, "main") + ".pid",
		"maintenance.log", "journal.compact", "journal-20200101T000000.log.gz.tmp",
		"erasure-20200101T000000.json", "main.rebuild.ahkai", "trash.jsonl.gz.corrupt-1",
	} {
		if err := os.WriteFile(filepath.Join(parent, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	busy := bkOpen(t, path, "main", func(c *StoreConfig) {
		c.Corecall, c.KeepRecallsOnDisk, c.ImplicitFeedback = true, true, true
	})
	hits, err := busy.Recall(ctx, "memory", 3, RecallOpts{})
	if err != nil {
		t.Fatal(err)
	}
	busy.NoteRecalled(ctx, "memory", hits, RecallOpts{})
	if err := busy.FlushCorecall(); err != nil {
		t.Fatal(err)
	}
	if _, err := busy.LinksReindex(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := full.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	bkRemember(t, full, "after the rotation")

	var names []string
	_ = filepath.WalkDir(parent, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == sidecar.RealPath(path) {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() {
			rel, _ := filepath.Rel(parent, p)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	if len(names) <= 12 {
		t.Fatalf("too little beside the store to tell: %v", names)
	}
	for _, name := range names {
		spec, _, ok := sidecar.SpecOf(name)
		if !ok {
			t.Errorf("%s is of no known kind: add it to sidecar.Specs", name)
			continue
		}
		var matching []string
		for _, s := range sidecar.Specs {
			if _, ok := s.Match(name); ok {
				matching = append(matching, s.Name)
			}
		}
		if !reflect.DeepEqual(matching, []string{spec.Name}) {
			t.Errorf("%s is of more than one kind: %v", name, matching)
		}
	}
	kinds := map[string]bool{}
	for _, f := range sidecar.Inventory(path, []string{"main"}) {
		kinds[f.Spec.Name] = true
	}
	for _, want := range []string{"journal", "trash", "embedder", "sources", "entities", "links", "wakeup",
		"maintenance", "lock", "corecall", "recalls", "receipt", "process", "temporary", "unreadable", "rebuild"} {
		if !kinds[want] {
			t.Errorf("no file of kind %s was found beside the store (%v)", want, names)
		}
	}

	made := bkBackup(t, full, filepath.Join(t.TempDir(), "b"), BackupOpts{})
	var manifest backupManifest
	raw, _ := os.ReadFile(filepath.Join(made.Path, BackupManifest))
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range manifest.Sidecars {
		got[f.Spec] = true
		spec, _, ok := sidecar.SpecOf(strings.TrimPrefix(f.File, "sidecars/"))
		if !ok || !spec.Backup || spec.Name != f.Spec {
			t.Errorf("%s should not be in a backup", f.File)
		}
	}
	want := map[string]bool{"journal": true, "trash": true, "embedder": true, "sources": true,
		"entities": true, "maintenance": true, "corecall": true, "receipt": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds in the backup: %v, want %v", got, want)
	}
}

func TestBackupWritersWaitForIt(t *testing.T) {
	// What is restored is what the journal says had happened by then.
	ctx := context.Background()
	store := bkStore(t)
	writer := bkOpen(t, store.cfg.Path, "main", nil) // as another process would
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			items := make([]RememberItem, 3)
			for j := range items {
				items[j].Text = fmt.Sprintf("row %d %d", i, j)
			}
			if _, err := writer.RememberMany(ctx, items, 64, PolicyIgnore, false); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	defer func() { stop.Store(true); wg.Wait() }()
	for n := 0; n < 9; n, _ = store.Count(ctx) {
		time.Sleep(time.Millisecond)
	}
	tmp := t.TempDir()
	made := bkBackup(t, store, filepath.Join(tmp, "b"), BackupOpts{})
	for store.Journal().Head() < made.JournalHeadSeq+5 {
		time.Sleep(time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()

	target := filepath.Join(tmp, "copy", "chroma")
	bkMustRestore(t, made.Path, target, nil)
	copied := bkOpen(t, target, "main", nil)
	entries, err := store.Journal().Read(ReadOpts{Op: "remember"})
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, e := range entries {
		if e.Seq <= made.JournalHeadSeq {
			want = append(want, e.ID)
		}
	}
	sort.Strings(want)
	ids := bkIDs(t, copied)
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("the snapshot has %d rows, the journal up to %d says %d", len(ids), made.JournalHeadSeq, len(want))
	}
	all, _ := store.Count(ctx)
	if len(ids)%3 != 0 || len(ids) >= all {
		t.Fatalf("%d rows restored of %d: a batch was caught half-way, or nothing was written since", len(ids), all)
	}
	// The journal in the backup ends where the manifest says.
	if entries, _ := copied.Journal().Read(ReadOpts{Op: "remember"}); len(entries) != len(want) {
		t.Fatalf("journal of the copy: %d entries, want %d", len(entries), len(want))
	}
}

func TestBackupOfABusyStore(t *testing.T) {
	store := bkStore(t)
	bkRemember(t, store, "one")
	release, ok, err := sidecar.WriteLock(store.WriteLockPath(), true, -1)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	tmp := filepath.Join(t.TempDir(), "b")
	short := 50 * time.Millisecond
	_, err = store.Backup(context.Background(), tmp, BackupOpts{LockTimeout: &short})
	release()
	if !errors.Is(err, ErrStoreBusy) || !errors.Is(err, ErrBackup) ||
		!strings.HasSuffix(err.Error(), "or go ahead without waiting (--no-lock)") {
		t.Fatalf("want a busy error, got %v", err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("a refused backup left %v", left)
	}
	release, _, _ = sidecar.WriteLock(store.WriteLockPath(), true, -1)
	made, err := store.Backup(context.Background(), tmp, BackupOpts{NoLock: true})
	release()
	if err != nil || made.Quiesced {
		t.Fatalf("%+v %v", made, err)
	}
	result := bkMustRestore(t, made.Path, filepath.Join(t.TempDir(), "c", "chroma"), nil)
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "being written") {
		t.Fatalf("warnings: %v", result.Warnings)
	}
}

func bkCopyDir(t *testing.T, from, to string) {
	t.Helper()
	for name, content := range bkContents(t, from) {
		path := filepath.Join(to, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBackupDamageIsFoundBeforeAnythingIsWritten(t *testing.T) {
	full := bkFull(t)
	tmp := t.TempDir()
	made := bkBackup(t, full, filepath.Join(tmp, "b"), BackupOpts{})
	target := filepath.Join(tmp, "x", "chroma")
	for file, content := range bkContents(t, made.Path) {
		bad := filepath.Join(tmp, "bad.ahkbak")
		bkCopyDir(t, made.Path, bad)
		raw := []byte(content)
		raw[len(raw)/2] ^= 0xFF
		if err := os.WriteFile(filepath.Join(bad, filepath.FromSlash(file)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if file != BackupManifest {
			_, err := VerifyBackup(bad)
			bkWant(t, err, "damaged")
		}
		if _, err := bkRestore(bad, target, nil); !errors.Is(err, ErrBackup) {
			t.Fatalf("%s damaged, and restore said %v", file, err)
		}
		if err := os.RemoveAll(bad); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Dir(target)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("something was written: %v", err)
	}
}

func TestIncompleteAndForeignBackupsAreRefused(t *testing.T) {
	full := bkFull(t)
	tmp := t.TempDir()
	made := bkBackup(t, full, filepath.Join(tmp, "b"), BackupOpts{})
	manifestPath := filepath.Join(made.Path, BackupManifest)
	raw, _ := os.ReadFile(manifestPath)
	refused := func(change func(m map[string]any)) {
		t.Helper()
		var manifest map[string]any
		if err := json.Unmarshal(raw, &manifest); err != nil {
			t.Fatal(err)
		}
		change(manifest)
		out, _ := json.Marshal(manifest)
		if err := os.WriteFile(manifestPath, out, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyBackup(made.Path); !errors.Is(err, ErrBackup) {
			t.Fatalf("want it refused, got %v", err)
		}
	}
	refused(func(m map[string]any) { m["complete"] = false })
	refused(func(m map[string]any) { m["version"] = 99 })
	refused(func(m map[string]any) { m["format"] = "something" })
	refused(func(m map[string]any) { delete(m["collections"].([]any)[0].(map[string]any), "rows_exported") })
	for _, name := range []string{"../../evil", "sidecars/../../evil", "sidecars/.bashrc", "sidecars/x.lock",
		"/etc/passwd", "collections/main.ahkai", "sidecars/links.0123456789ab.json", `sidecars\journal.log`} {
		refused(func(m map[string]any) {
			first := m["sidecars"].([]any)[0].(map[string]any)
			first["file"] = name
			m["sidecars"] = []any{first}
		})
	}
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	_, err := bkRestore(made.Path, filepath.Join(tmp, "x", "chroma"), nil)
	bkWant(t, err, "cut off")
	_, err = VerifyBackup(filepath.Join(tmp, "nothing"))
	bkWant(t, err, "no backup")
	text := filepath.Join(tmp, "text.ahkbak.tar")
	if err := os.WriteFile(text, []byte("not a tar"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = VerifyBackup(text)
	bkWant(t, err, "not a backup")
}

func TestBackupTarCannotNameFilesElsewhere(t *testing.T) {
	made := bkBackup(t, bkFull(t), filepath.Join(t.TempDir(), "b"), BackupOpts{Tar: true})
	f, err := os.Open(made.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	n := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
		if h.Uname != "" || h.Uid != 0 || strings.HasPrefix(h.Name, "/") || strings.Contains(h.Name, "..") {
			t.Fatalf("%+v", h)
		}
	}
	if n < 5 {
		t.Fatalf("%d members", n)
	}
	if st, _ := os.Stat(made.Path); st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("mode %v", st.Mode())
	}
}

func TestRestoreMovesAnExistingStoreAside(t *testing.T) {
	ctx := context.Background()
	full := bkFull(t)
	tmp := t.TempDir()
	made := bkBackup(t, full, filepath.Join(tmp, "b"), BackupOpts{})
	kept := bkIDs(t, full)
	late := bkRemember(t, full, "after the backup")
	head := full.Journal().Head()
	path := full.cfg.Path
	before := bkContents(t, path)

	_, err := bkRestore(made.Path, path, nil)
	bkWant(t, err, "--force")
	dry := bkMustRestore(t, made.Path, path, func(o *RestoreOpts) { o.Force, o.DryRun = true, true })
	if dry.Replaced != nil || !dry.DryRun || !reflect.DeepEqual(bkContents(t, path), before) {
		t.Fatalf("a dry run changed something: %+v", dry)
	}

	result := bkMustRestore(t, made.Path, path, func(o *RestoreOpts) { o.Force = true })
	if result.Replaced == nil {
		t.Fatal("the previous store went nowhere")
	}
	aside := *result.Replaced
	was := bkContents(t, filepath.Join(aside, "chroma"))
	for name := range before {
		if _, ok := was[name]; !ok {
			t.Errorf("%s of the previous store is gone", name)
		}
	}
	if _, err := os.Stat(filepath.Join(aside, "journal.log")); err != nil {
		t.Fatal(err)
	}
	old, fresh := bkOpen(t, filepath.Join(aside, "chroma"), "main", nil), bkOpen(t, path, "main", nil)
	if m, err := old.GetByID(ctx, late.ID); err != nil || m.Text != "after the backup" {
		t.Fatalf("the previous store lost a row: %v", err)
	}
	if _, err := fresh.GetByID(ctx, late.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a row written after the backup is in the restored store: %v", err)
	}
	if got := bkIDs(t, fresh); !reflect.DeepEqual(got, kept) {
		t.Fatalf("restored %v, want %v", got, kept)
	}
	// A reader of the feed that was up to date is told, however late it asks.
	page, err := fresh.Changes(head, 100, "")
	if err != nil || !page.Reset || len(page.Changes) == 0 || page.Changes[0].Seq <= head {
		t.Fatalf("changes after %d: %+v %v", head, page, err)
	}
	if report := fresh.Journal().Verify(); !report.OK {
		t.Fatalf("journal: %+v", report)
	}
}

func TestRestoreLeftoversOfAStoreCountAsOne(t *testing.T) {
	full := bkFull(t)
	made := bkBackup(t, full, filepath.Join(t.TempDir(), "b"), BackupOpts{})
	path := full.cfg.Path
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	_, err := bkRestore(made.Path, path, nil)
	bkWant(t, err, "--force")
	result := bkMustRestore(t, made.Path, path, func(o *RestoreOpts) { o.Force = true })
	if result.Replaced == nil {
		t.Fatal("nothing was moved aside")
	}
	if _, err := os.Stat(filepath.Join(*result.Replaced, "journal.log")); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreTargetsThatAreRefused(t *testing.T) {
	full := bkFull(t)
	tmp := t.TempDir()
	made := bkBackup(t, full, filepath.Join(tmp, "b"), BackupOpts{})
	path := full.cfg.Path
	force := func(o *RestoreOpts) { o.Force = true }

	_, err := bkRestore(made.Path, filepath.Join(filepath.Dir(path), "beside"), nil)
	bkWant(t, err, "another store")
	folder := filepath.Join(tmp, "folder")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "file.txt"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = bkRestore(made.Path, folder, force)
	bkWant(t, err, "not a store")
	_, err = bkRestore(made.Path, filepath.Join(folder, "file.txt"), force)
	bkWant(t, err, "is a file")

	presence, err := spool.HoldPresence(path, "second")
	if err != nil {
		t.Fatal(err)
	}
	_, err = bkRestore(made.Path, path, force)
	_ = presence.Close()
	if !errors.Is(err, ErrStoreBusy) || !strings.Contains(err.Error(), "second") {
		t.Fatalf("want it busy with the server of 'second', got %v", err)
	}
	// A writer that does not finish: what was built is kept, the store untouched.
	release, _, _ := sidecar.WriteLock(full.WriteLockPath(), true, -1)
	before := bkContents(t, path)
	short := 50 * time.Millisecond
	_, err = bkRestore(made.Path, path, func(o *RestoreOpts) { o.Force, o.LockTimeout = true, &short })
	release()
	if !errors.Is(err, ErrStoreBusy) || !reflect.DeepEqual(bkContents(t, path), before) {
		t.Fatalf("want it busy and the store as it was, got %v", err)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.restoring-*"))
	if len(left) != 1 {
		t.Fatalf("what was built: %v", left)
	}
	_ = os.RemoveAll(left[0])

	_, err = bkRestore(made.Path, filepath.Join(tmp, "y", "chroma"), func(o *RestoreOpts) { o.Collections = []string{"nope"} })
	bkWant(t, err, "no collection nope")
	if left, _ := filepath.Glob(filepath.Join(tmp, "y", "*")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestRestoreFailureWhileMovingPutsEverythingBack(t *testing.T) {
	full := bkFull(t)
	made := bkBackup(t, full, filepath.Join(t.TempDir(), "b"), BackupOpts{})
	path := sidecar.RealPath(full.cfg.Path)
	snapshot := func() map[string]string {
		files := map[string]string{}
		for name, content := range bkContents(t, filepath.Dir(path)) {
			if !strings.HasSuffix(name, ".lock") && !strings.Contains(name, ".restoring-") {
				files[name] = content
			}
		}
		return files
	}
	before := snapshot()
	real := restoreMove
	defer func() { restoreMove = real }()
	restoreMove = func(source, target string) error {
		if target == path {
			return errors.New("disk full")
		}
		return real(source, target)
	}
	if _, err := bkRestore(made.Path, path, func(o *RestoreOpts) { o.Force = true }); err == nil ||
		!strings.Contains(err.Error(), "disk full") {
		t.Fatalf("want the move to fail, got %v", err)
	}
	if after := snapshot(); !reflect.DeepEqual(after, before) {
		for name := range before {
			if after[name] != before[name] {
				t.Errorf("%s changed or is gone", name)
			}
		}
		for name := range after {
			if _, ok := before[name]; !ok {
				t.Errorf("%s appeared", name)
			}
		}
	}
}

func TestBackupOfOnlySomeCollections(t *testing.T) {
	full := bkFull(t)
	tmp := t.TempDir()
	made := bkBackup(t, full, filepath.Join(tmp, "b"), BackupOpts{Collections: []string{"second"}})
	if len(made.Collections) != 1 || made.Collections[0].Name != "second" {
		t.Fatalf("%+v", made.Collections)
	}
	_, err := full.Backup(context.Background(), filepath.Join(tmp, "b"), BackupOpts{Collections: []string{"nope"}})
	bkWant(t, err, "no such collection")
	whole := bkBackup(t, full, filepath.Join(tmp, "b"), BackupOpts{})
	result := bkMustRestore(t, whole.Path, filepath.Join(tmp, "x", "chroma"),
		func(o *RestoreOpts) { o.Collections = []string{"second"} })
	if !reflect.DeepEqual(result.Collections, map[string]int{"second": 1}) {
		t.Fatalf("%+v", result.Collections)
	}
	// What belongs to the collection left out stays out.
	left, _ := filepath.Glob(filepath.Join(tmp, "x", "sources.*"))
	if len(left) != 0 {
		t.Fatalf("the ledger of a collection that was not restored: %v", left)
	}
}

// bkCounting counts what it is asked to embed.
type bkCounting struct {
	embed.Embedder
	calls *atomic.Int64
}

func (e bkCounting) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	return e.Embedder.Embed(ctx, texts)
}

func TestRestoreEmbedsNothing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tmp := t.TempDir()
	named := func(c *StoreConfig) { c.EmbeddingModel = "model-a" }
	store := bkOpen(t, filepath.Join(tmp, "a", "chroma"), "main", named)
	for i := 0; i < 30; i++ {
		bkRemember(t, store, fmt.Sprintf("row %d", i))
	}
	made := bkBackup(t, store, filepath.Join(tmp, "b"), BackupOpts{})
	var calls atomic.Int64
	bkMustRestore(t, made.Path, filepath.Join(tmp, "c", "chroma"), func(o *RestoreOpts) {
		o.Embedder, o.EmbeddingModel = bkCounting{planted{}, &calls}, "model-a"
	})
	if calls.Load() != 0 {
		t.Fatalf("the embedder was called %d times", calls.Load())
	}
	copied := bkOpen(t, filepath.Join(tmp, "c", "chroma"), "main", named)
	if n, _ := copied.Count(context.Background()); n != 30 {
		t.Fatalf("%d rows", n)
	}
}

// bkNarrow is an embedder of another width.
type bkNarrow struct{}

func (bkNarrow) Dim() int { return 8 }

func (bkNarrow) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		v := make([]float32, 8)
		for j, b := range []byte(text) {
			v[j%8] += float32(b)
		}
		out[i] = v
	}
	return out, nil
}

func TestRestoreWithAnotherEmbedder(t *testing.T) {
	for _, name := range []string{"", "model-b"} {
		t.Run("named="+name, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv("HOME", t.TempDir())
			tmp := t.TempDir()
			store := bkOpen(t, filepath.Join(tmp, "a", "chroma"), "main", func(c *StoreConfig) {
				if name != "" {
					c.EmbeddingModel = "model-a"
				}
			})
			mem := bkRemember(t, store, "hello")
			made := bkBackup(t, store, filepath.Join(tmp, "b"), BackupOpts{})
			target := filepath.Join(tmp, "c", "chroma")
			other := func(o *RestoreOpts) { o.Embedder, o.EmbeddingModel, o.EmbedDim = bkNarrow{}, name, 8 }
			_, err := bkRestore(made.Path, target, other)
			bkWant(t, err, "dimension 32")
			if left, _ := os.ReadDir(filepath.Dir(target)); len(left) != 0 {
				t.Fatalf("left behind: %v", left)
			}

			result := bkMustRestore(t, made.Path, target, func(o *RestoreOpts) { other(o); o.RegenerateVectors = true })
			if !result.VectorsRegenerated {
				t.Fatalf("%+v", result)
			}
			backend, err := vector.NewChromem(target, "main", 8)
			if err != nil {
				t.Fatal(err)
			}
			cfg := DefaultStoreConfig(target, "main")
			cfg.EmbeddingModel = name
			copied := NewMemoryStore(backend, bkNarrow{}, cfg)
			hits, err := copied.Recall(ctx, "hello", 1, RecallOpts{})
			if err != nil || len(hits) != 1 || hits[0].Memory.ID != mem.ID {
				t.Fatalf("recall: %v %v", hits, err)
			}
			if status := copied.EmbedderStatus(ctx); status["state"] != "match" {
				t.Fatalf("embedder: %v", status)
			}

			kept := filepath.Join(tmp, "d", "chroma")
			bkMustRestore(t, made.Path, kept, func(o *RestoreOpts) { other(o); o.AllowEmbedderMismatch = true })
			backend, err = vector.NewChromem(kept, "main", 8)
			if err != nil {
				t.Fatal(err)
			}
			cfg = DefaultStoreConfig(kept, "main")
			cfg.EmbeddingModel = name
			wide := NewMemoryStore(backend, bkNarrow{}, cfg)
			if dim := wide.storedDim(ctx); dim != 32 {
				t.Fatalf("stored vectors are %d wide", dim)
			}
			if status := wide.EmbedderStatus(ctx); status["state"] != "mismatch" {
				t.Fatalf("embedder: %v", status)
			}
		})
	}
}

// bkBare is a backend whose vectors cannot be read.
type bkBare struct{ vector.Backend }

func (b bkBare) All(ctx context.Context) ([]vector.Item, error) {
	items, err := b.Backend.All(ctx)
	for i := range items {
		items[i].Embedding = nil
	}
	return items, err
}

func TestBackupWithoutVectors(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tmp := t.TempDir()
	path := filepath.Join(tmp, "a", "chroma")
	backend, err := vector.NewChromem(path, "main", dsDim)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore(bkBare{backend}, planted{}, DefaultStoreConfig(path, "main"))
	bkRemember(t, store, "hello")
	made := bkBackup(t, store, filepath.Join(tmp, "b"), BackupOpts{})
	if len(made.Warnings) != 1 || !strings.Contains(made.Warnings[0], "embed its text again") {
		t.Fatalf("warnings: %v", made.Warnings)
	}
	target := filepath.Join(tmp, "c", "chroma")
	_, err = bkRestore(made.Path, target, nil)
	bkWant(t, err, "regenerate")
	bkMustRestore(t, made.Path, target, func(o *RestoreOpts) { o.RegenerateVectors = true })
	if n, _ := bkOpen(t, target, "main", nil).Count(context.Background()); n != 1 {
		t.Fatalf("%d rows", n)
	}
}

func TestBackupDestinations(t *testing.T) {
	ctx := context.Background()
	store := bkStore(t)
	tmp := t.TempDir()
	named := filepath.Join(tmp, "x.ahkbak")
	if made := bkBackup(t, store, named, BackupOpts{}); made.Path != named {
		t.Fatalf("written to %s", made.Path)
	}
	_, err := store.Backup(ctx, named, BackupOpts{})
	bkWant(t, err, "already exists")
	_, err = store.Backup(ctx, named, BackupOpts{Tar: true})
	bkWant(t, err, "named")
	names := map[string]bool{}
	for i := 0; i < 3; i++ {
		names[filepath.Base(bkBackup(t, store, filepath.Join(tmp, "many"), BackupOpts{}).Path)] = true
	}
	if len(names) != 3 {
		t.Fatalf("three backups in one second: %v", names)
	}
	if st, _ := os.Stat(named); st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("mode %v", st.Mode())
	}
	// The journal knows a backup was made, and the change feed has nothing to say about it.
	entries, _ := store.Journal().Read(ReadOpts{Op: "backup"})
	if len(entries) != 4 || entries[0].Meta["name"] != "x.ahkbak" {
		t.Fatalf("journal: %v", entries)
	}
	// Nothing half-made stays behind.
	left, _ := filepath.Glob(filepath.Join(tmp, "many", ".*"))
	if len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestPruningKeepsTheNewestBackupsOfThisStore(t *testing.T) {
	store := bkStore(t)
	folder := filepath.Join(t.TempDir(), "b")
	other := bkOpen(t, filepath.Join(t.TempDir(), "elsewhere", "chroma"), "main", nil)
	foreign := bkBackup(t, other, folder, BackupOpts{}).Path
	askedFor := bkBackup(t, store, folder, BackupOpts{}).Path
	var auto []string
	for i := 0; i < 4; i++ {
		auto = append(auto, bkBackup(t, store, folder, BackupOpts{Auto: true}).Path)
	}
	legacy := filepath.Join(folder, "20200101T000000")
	bkCopyDir(t, other.cfg.Path, legacy)
	cut := filepath.Join(folder, "cut.ahkbak")
	if err := os.MkdirAll(cut, 0o700); err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	listed := ListBackups(folder)
	for _, b := range listed {
		states[filepath.Base(b.Path)] = b.State
	}
	if states["20200101T000000"] != "legacy" || states["cut.ahkbak"] != "incomplete" || len(listed) != 8 {
		t.Fatalf("states: %v", states)
	}
	removed, err := PruneBackups(folder, store.cfg.Path, 3, true)
	if err != nil || !reflect.DeepEqual(removed, []string{auto[0]}) {
		t.Fatalf("pruned %v %v, want %v", removed, err, auto[0])
	}
	removed, err = PruneBackups(folder, store.cfg.Path, 3, false)
	if err != nil || !reflect.DeepEqual(removed, []string{askedFor}) {
		t.Fatalf("pruned %v %v, want %v", removed, err, askedFor)
	}
	var left []string
	entries, _ := os.ReadDir(folder)
	for _, e := range entries {
		left = append(left, filepath.Join(folder, e.Name()))
	}
	want := append([]string{foreign, legacy, cut}, auto[1:]...)
	sort.Strings(left)
	sort.Strings(want)
	if !reflect.DeepEqual(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
	if _, err := PruneBackups(folder, store.cfg.Path, 0, false); !IsValidationError(err) {
		t.Fatalf("keep 0: %v", err)
	}
	if raw, err := json.Marshal(listed[2]); err != nil || !strings.Contains(string(raw), `"collections":[{"count":0,"name":"main"}]`) {
		t.Fatalf("%s %v", raw, err)
	}
}

func TestMovingAJournalEntryKeepsItsChecksumHonest(t *testing.T) {
	old, fresh := strings.Repeat("a", 64), strings.Repeat("b", 64)
	path := filepath.Join(t.TempDir(), "journal.log")
	journal := NewJournal(path, 0, 0)
	journal.Scope = old
	journal.Append(JournalEntry{TS: 1, Op: "remember", Actor: "lib", ID: "x",
		After: map[string]any{"text": `"scope":"` + old + `"`}, Meta: map[string]any{}})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := bytes.TrimSpace(raw)
	scopes := map[string]string{old: fresh}
	if err := os.WriteFile(path, append(rescopeLine(line, scopes), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if report := journal.Verify(); !report.OK {
		t.Fatalf("%+v", report)
	}
	entries, _ := NewJournal(path, 0, 0).Read(ReadOpts{})
	if len(entries) != 1 || entries[0].Scope != fresh || entries[0].After["text"] != `"scope":"`+old+`"` {
		t.Fatalf("%+v", entries)
	}
	broken := bytes.Replace(line, []byte("remember"), []byte("rememxer"), 1)
	if err := os.WriteFile(path, append(rescopeLine(broken, scopes), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if report := NewJournal(path, 0, 0).Verify(); report.OK || len(report.Files[0].BadCRC) != 1 {
		t.Fatalf("a damaged line was repaired by moving it: %+v", report)
	}
	if got := rescopeLine([]byte("torn {"), scopes); string(got) != "torn {" {
		t.Fatalf("%s", got)
	}
	if got := journalScopeOf(filepath.Join(t.TempDir(), "s"), "main"); len(got) != 64 {
		t.Fatal(got)
	}
}

func TestJournalScopeOfIsTheStoresOwn(t *testing.T) {
	store := bkStore(t)
	if got := journalScopeOf(store.cfg.Path, "main"); got != store.Journal().Scope {
		t.Fatalf("%s, the store marks its entries %s", got, store.Journal().Scope)
	}
}

func TestBackupOfAnEncryptedStore(t *testing.T) {
	ctx := context.Background()
	t.Setenv("HOME", t.TempDir())
	tmp := t.TempDir()
	path := filepath.Join(tmp, "db", "chroma")
	store := bkOpen(t, path, "main", withKey(encKey))
	first := bkRemember(t, store, encSecret)
	second := bkRemember(t, store, "another one")
	if err := store.Link(ctx, first.ID, second.ID, "refines"); err != nil {
		t.Fatal(err)
	}
	if err := store.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	last := bkRemember(t, store, "after the rotation")
	made := bkBackup(t, store, filepath.Join(tmp, "backup"), BackupOpts{})
	files := bkContents(t, made.Path)
	if _, ok := files["sidecars/keycheck.json"]; !ok {
		t.Fatalf("the key record is not in the backup: %v", files)
	}
	for name, content := range files {
		if strings.HasPrefix(name, "sidecars/journal") && strings.Contains(content, encSecret) {
			t.Fatalf("%s holds the text in the clear", name)
		}
	}

	target := filepath.Join(tmp, "new", "chroma")
	_, err := bkRestore(made.Path, target, nil)
	bkWant(t, err, "no key was given")
	_, err = bkRestore(made.Path, target, func(o *RestoreOpts) { o.EncryptionKey = "another key altogether" })
	bkWant(t, err, "another key")
	if left, _ := os.ReadDir(filepath.Dir(target)); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	bkMustRestore(t, made.Path, target, func(o *RestoreOpts) { o.EncryptionKey = encKey })

	copied := bkOpen(t, target, "main", withKey(encKey))
	if before, after := bkExport(t, store), bkExport(t, copied); !reflect.DeepEqual(before, after) {
		t.Fatalf("the export differs:\n%s\n---\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
	if report := copied.Journal().Verify(); !report.OK {
		t.Fatalf("journal: %+v", report)
	}
	entries, _ := copied.Journal().Read(ReadOpts{Op: "remember", IncludeArchives: true})
	if len(entries) != 3 || entries[0].After["text"] != encSecret {
		t.Fatalf("the history cannot be read with the key: %v", entries)
	}
	if ok, err := copied.Undo(ctx, entries[2]); err != nil || !ok || entries[2].ID != last.ID {
		t.Fatal(ok, err)
	}
	if raw := encJournalBytes(t, filepath.Join(tmp, "new")); bytes.Contains(raw, []byte(encSecret)) ||
		bytes.Contains(raw, []byte(`"op":"restore_backup"`)) {
		t.Fatal("the restored journal says something in the clear")
	}
	// Without the key the restored store is as closed as the one it came from.
	backend, err := vector.NewChromem(target, "main", dsDim)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenMemoryStore(backend, planted{}, DefaultStoreConfig(target, "main")); err == nil {
		t.Fatal("the restored store opened without its key")
	}
}

func TestBackupIsRefusedWithinAScope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tmp := t.TempDir()
	scoped := bkOpen(t, filepath.Join(tmp, "s", "chroma"), "main", func(c *StoreConfig) { c.Scope = Scope{OwnerID: "ann"} })
	if _, err := scoped.Backup(context.Background(), filepath.Join(tmp, "b"), BackupOpts{}); !errors.Is(err, ErrScope) {
		t.Fatalf("want it refused, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "b")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a refused backup wrote something")
	}
}
