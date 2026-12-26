// Backing up a whole store: every collection, and the files kept beside it.
//
// A backup is a directory (or a tar of one):
//
//	<name>.ahkbak/
//	  manifest.json                  written last; without it the rest is worthless
//	  collections/<collection>.ahkai
//	  sidecars/<file beside the store>
//
// Collections are written by the exporter rather than copied as the vector
// store's files: those are one file per row, consistent with each other only
// at a moment a copy cannot name, and of a format another version may not
// read. Writers wait while it runs, so all of it shows one moment.
//
// Reading one back is in backup_read.go and restore.go.
package memory

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
	"github.com/nexusriot/ai-houkai-go/internal/version"
)

const (
	BackupFormat  = "ai-houkai/backup"
	BackupVersion = 1
	// BackupSuffix ends the name of a backup; a tar of one adds ".tar".
	BackupSuffix   = ".ahkbak"
	BackupManifest = "manifest.json"
	// DefaultBackupDir is where a backup goes when nobody says.
	DefaultBackupDir = "~/.ai_houkai/backups"
)

// ErrBackup matches a backup that cannot be made, trusted or restored.
var ErrBackup = errors.New("backup error")

// BackupError says what is wrong with a backup, or with where it should go.
// With Busy somebody kept writing (or serving) the store, and the error also
// matches ErrStoreBusy.
type BackupError struct {
	Msg  string
	Busy bool
}

func (e *BackupError) Error() string { return e.Msg }

func (e *BackupError) Is(target error) bool {
	return target == ErrBackup || (e.Busy && target == ErrStoreBusy)
}

func backupErrorf(format string, args ...any) error {
	return &BackupError{Msg: fmt.Sprintf(format, args...)}
}

func backupBusyf(format string, args ...any) error {
	return &BackupError{Msg: fmt.Sprintf(format, args...), Busy: true}
}

// BackupOpts customises a backup.
type BackupOpts struct {
	// Collections to back up; nil = all of the store.
	Collections []string
	// ExcludeSuperseded leaves superseded rows out. A backup holds them by
	// default: they are history.
	ExcludeSuperseded bool
	// LockTimeout is how long writers are waited for; nil =
	// WholeStoreLockTimeout. NoLock does not wait at all and goes ahead while
	// they write, which the manifest then says.
	LockTimeout *time.Duration
	NoLock      bool
	// Tar writes one .ahkbak.tar file instead of a directory.
	Tar bool
	// Label is a note kept in the backup.
	Label string
	// Auto marks a backup made on a schedule, which is what the schedule's
	// rotation deletes.
	Auto bool
}

// BackupEmbedder is the embedder that wrote a collection's vectors.
type BackupEmbedder struct {
	Name  string `json:"name"`
	Dim   int    `json:"dim"`
	Named bool   `json:"named"`
}

// BackupCollection is one collection as a backup's manifest describes it.
type BackupCollection struct {
	Name string `json:"name"`
	// Count is the rows it had; RowsExported those the archive holds.
	Count        int            `json:"count"`
	RowsExported int            `json:"rows_exported"`
	Vectors      bool           `json:"vectors"`
	Embedder     BackupEmbedder `json:"embedder"`
	// What named its files and marked its journal entries where it was.
	JournalScope string `json:"journal_scope"`
	StoreKey     string `json:"store_key"`
	SharedKey    string `json:"shared_key"`
	File         string `json:"file"`
	SHA256       string `json:"sha256"`
	Bytes        int64  `json:"bytes"`
}

// BackupFile is one file kept beside the store, as the manifest lists it.
type BackupFile struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
	Spec   string `json:"spec"`
}

type backupManifest struct {
	Format    string  `json:"format"`
	Version   int     `json:"version"`
	ID        string  `json:"id"`
	CreatedAt float64 `json:"created_at"`
	Label     string  `json:"label"`
	Auto      bool    `json:"auto"`
	Library   string  `json:"library"`
	// Engine is the vector store the collections came out of.
	Engine         string             `json:"engine"`
	StoreName      string             `json:"store_name"`
	StoreID        string             `json:"store_id"`
	Quiesced       bool               `json:"quiesced"`
	Collections    []BackupCollection `json:"collections"`
	Sidecars       []BackupFile       `json:"sidecars"`
	JournalHeadSeq int64              `json:"journal_head_seq"`
	Complete       bool               `json:"complete"`
}

// BackupCount is a collection in a summary.
type BackupCount struct {
	Name    string `json:"name"`
	Count   int    `json:"count"`
	Vectors bool   `json:"vectors"`
}

// BackupSummary is the result of MemoryStore.Backup.
type BackupSummary struct {
	Path        string        `json:"path"`
	ID          string        `json:"id"`
	Collections []BackupCount `json:"collections"`
	// Sidecars is how many files kept beside the store it holds.
	Sidecars int     `json:"sidecars"`
	Bytes    int64   `json:"bytes"`
	Elapsed  float64 `json:"elapsed"`
	// JournalHeadSeq is the last journal entry the backup knows of.
	JournalHeadSeq int64 `json:"journal_head_seq"`
	// Quiesced is false when writers were not kept out.
	Quiesced bool     `json:"quiesced"`
	Warnings []string `json:"warnings"`
}

// StoreID tells the backups of one store from another's in the same
// directory.
func StoreID(storePath string) string { return sidecar.StoreKey(storePath, "") }

// journalScopeOf is what marks a journal entry as written by one collection
// of one store (see newMemoryStore).
func journalScopeOf(storePath, collection string) string {
	abs, _ := filepath.Abs(storePath)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	sum := sha256.Sum256([]byte(abs + "\x00" + collection))
	return hex.EncodeToString(sum[:])
}

func isBackupName(name string) bool {
	return strings.HasSuffix(name, BackupSuffix) || strings.HasSuffix(name, BackupSuffix+".tar")
}

// backupPath is the archive to write for dest: itself when it is named like
// one, otherwise a new one, named after the time, in that directory.
func backupPath(dest string, asTar bool) (string, error) {
	path := sidecar.ExpandUser(dest)
	suffix := BackupSuffix
	if asTar {
		suffix += ".tar"
	}
	if name := filepath.Base(path); isBackupName(name) {
		if strings.HasSuffix(name, ".tar") != asTar {
			return "", backupErrorf("%s: a backup is named *%s here", name, suffix)
		}
		if _, err := os.Lstat(path); err == nil {
			return "", backupErrorf("%s already exists", path)
		}
		return path, nil
	}
	stamp := time.Now().Format("20060102T150405")
	out := filepath.Join(path, stamp+suffix)
	for n := 1; ; n++ {
		if _, err := os.Lstat(out); err != nil {
			return out, nil
		}
		out = filepath.Join(path, fmt.Sprintf("%s_%03d%s", stamp, n, suffix))
	}
}

// fileDigest is the SHA-256 and size of a file.
func fileDigest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	sum := sha256.New()
	n, err := io.Copy(sum, f)
	return hex.EncodeToString(sum.Sum(nil)), n, err
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// collectionLister is a backend that knows the other collections of its
// store, and can read them.
type collectionLister interface {
	ListCollections() map[string]int
	AllOf(ctx context.Context, name string) ([]vector.Item, error)
}

// Backup writes this store, all of its collections by default, to an archive.
//
// dest is a directory to put it in, or a path ending in .ahkbak (.ahkbak.tar
// with Tar). Changes by other goroutines and processes wait until it is done;
// if they cannot be held up within LockTimeout the error is a *BackupError
// that matches ErrStoreBusy. NoLock does not try, and says so in the
// manifest. RestoreBackup puts it back.
func (s *MemoryStore) Backup(ctx context.Context, dest string, opts BackupOpts) (BackupSummary, error) {
	var none BackupSummary
	if err := s.refuseWithinScope("backup"); err != nil {
		return none, err
	}
	s.recordCall("backup")
	started := time.Now()
	target, err := backupPath(dest, opts.Tar)
	if err != nil {
		return none, err
	}
	present := []string{s.cfg.Collection}
	lister, _ := s.rawBackend.(collectionLister)
	if lister != nil {
		present = present[:0]
		for name := range lister.ListCollections() {
			present = append(present, name)
		}
	}
	sort.Strings(present)
	names := present
	if opts.Collections != nil {
		wanted := map[string]bool{}
		for _, name := range opts.Collections {
			wanted[name] = true
		}
		names = names[:0:0]
		var missing []string
		for name := range wanted {
			if !containsString(present, name) {
				missing = append(missing, name)
			}
			names = append(names, name)
		}
		sort.Strings(names)
		sort.Strings(missing)
		if len(missing) > 0 {
			return none, backupErrorf("no such collection: %s", strings.Join(missing, ", "))
		}
	}
	for _, name := range names {
		// It becomes a file name in the archive.
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			return none, backupErrorf("collection %q cannot be named in a backup", name)
		}
	}
	// What a recall counted is a file a backup holds.
	if err := s.FlushCorecall(); err != nil {
		return none, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return none, err
	}
	work := filepath.Join(filepath.Dir(target),
		fmt.Sprintf(".%s.%d.%s.partial", filepath.Base(target), os.Getpid(), randomHex(4)))
	if err := os.Mkdir(work, 0o700); err != nil {
		return none, err
	}
	defer os.RemoveAll(work)

	manifest := backupManifest{
		Format: BackupFormat, Version: BackupVersion,
		ID: "bk_" + randomHex(16), CreatedAt: float64(started.UnixNano()) / 1e9,
		Label: strings.TrimSpace(opts.Label), Auto: opts.Auto,
		Library: version.Version, Engine: "chromem-go",
		StoreName: filepath.Base(sidecar.RealPath(sidecar.ExpandUser(s.cfg.Path))),
		StoreID:   StoreID(s.cfg.Path),
		Quiesced:  !opts.NoLock, Complete: true,
	}
	warnings := []string{}
	if err := s.backupInto(ctx, work, names, lister, opts, &manifest, &warnings); err != nil {
		return none, err
	}
	if err := sidecar.WriteJSON(filepath.Join(work, BackupManifest), manifest); err != nil {
		return none, err
	}
	size := dirSize(work)
	if opts.Tar {
		packed := work + ".tar"
		defer os.Remove(packed)
		if err := tarDirectory(work, packed); err != nil {
			return none, err
		}
		if err := os.Rename(packed, target); err != nil {
			return none, err
		}
		if st, err := os.Stat(target); err == nil {
			size = st.Size()
		}
	} else if err := os.Rename(work, target); err != nil {
		return none, err
	}
	syncDir(filepath.Dir(target))

	summary := BackupSummary{
		Path: target, ID: manifest.ID, Collections: []BackupCount{},
		Sidecars: len(manifest.Sidecars), Bytes: size,
		JournalHeadSeq: manifest.JournalHeadSeq, Quiesced: manifest.Quiesced, Warnings: warnings,
	}
	total := 0
	for _, c := range manifest.Collections {
		summary.Collections = append(summary.Collections, BackupCount{c.Name, c.Count, c.Vectors})
		total += c.Count
	}
	s.journalEntry("backup", "", nil, nil, map[string]any{
		"name": filepath.Base(target), "collections": len(names), "count": total, "bytes": size})
	summary.Elapsed = time.Since(started).Seconds()
	return summary, nil
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// backupInto copies everything while nobody writes, and fills in the
// manifest's facts.
func (s *MemoryStore) backupInto(ctx context.Context, work string, names []string, lister collectionLister,
	opts BackupOpts, manifest *backupManifest, warnings *[]string) error {
	if !opts.NoLock {
		timeout := WholeStoreLockTimeout
		if opts.LockTimeout != nil {
			timeout = max(*opts.LockTimeout, 0)
		}
		deadline := time.Now().Add(timeout)
		// In name order, as any other backup would.
		for _, name := range names {
			path := sidecar.WriteLockPath(s.cfg.Path, name)
			if path == s.writeLockPath {
				switch ctx.Value(heldKey{path}) {
				case heldExclusive:
					continue
				case heldShared:
					return errors.New("a backup cannot be made from inside a write")
				}
			}
			release, ok, err := sidecar.WriteLock(path, false, max(time.Until(deadline), 0))
			if err != nil {
				return fmt.Errorf("write lock: %w", err)
			}
			if !ok {
				return backupBusyf("collection '%s' was being written for %g s; "+
					"try again, or go ahead without waiting (--no-lock)", name, timeout.Seconds())
			}
			defer release()
		}
	}
	journal := s.journal
	if journal == nil {
		journal = NewJournal(journalPathOf(s.cfg), 0, 0)
	}
	manifest.JournalHeadSeq = journal.Head()
	manifest.Collections = []BackupCollection{}
	for _, name := range names {
		entry, err := s.backupCollection(ctx, work, name, lister, !opts.ExcludeSuperseded)
		if err != nil {
			return err
		}
		if !entry.Vectors {
			*warnings = append(*warnings, fmt.Sprintf("collection '%s': its vectors could not be read; "+
				"restoring it will embed its text again", name))
		}
		manifest.Collections = append(manifest.Collections, entry)
	}
	unlock, err := s.lockTrash()
	if err != nil {
		return err
	}
	defer unlock()
	manifest.Sidecars, err = s.backupSidecars(work, names, journal)
	return err
}

func (s *MemoryStore) backupCollection(ctx context.Context, work, name string, lister collectionLister,
	includeSuperseded bool) (BackupCollection, error) {
	var items []vector.Item
	var err error
	if name == s.cfg.Collection || lister == nil {
		items, err = s.rawBackend.All(ctx)
	} else {
		items, err = lister.AllOf(ctx, name)
	}
	if err != nil {
		return BackupCollection{}, fmt.Errorf("collection '%s': %w", name, err)
	}
	identity, named := s.embeddingIdentity()
	embedder := BackupEmbedder{Name: identity, Named: named}
	for _, it := range items {
		if len(it.Embedding) > 0 {
			embedder.Dim = len(it.Embedding)
			break
		}
	}
	if r := loadEmbedderRecord(s.cfg.Path, name); r != nil {
		embedder = BackupEmbedder{Name: r.Identity, Dim: r.Dimension, Named: r.Named}
	}
	model := s.cfg.EmbeddingModel
	if embedder.Named {
		model = embedder.Name
	}
	file := "collections/" + name + ".ahkai"
	path := filepath.Join(work, filepath.FromSlash(file))
	// Plain, also for a store with a key: a backup is what is left when the
	// key is lost, and its files are readable by their owner only.
	summary, err := writeArchive(path, items, name, model,
		ExportOpts{IncludeVectors: true, IncludeSuperseded: includeSuperseded}, nil)
	if err != nil {
		return BackupCollection{}, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return BackupCollection{}, err
	}
	sha, size, err := fileDigest(path)
	if err != nil {
		return BackupCollection{}, err
	}
	return BackupCollection{
		Name: name, Count: len(items), RowsExported: summary.Count, Vectors: summary.vectors,
		Embedder:     embedder,
		JournalScope: journalScopeOf(s.cfg.Path, name),
		StoreKey:     sidecar.StoreKey(s.cfg.Path, name),
		SharedKey:    sidecar.SharedKey(s.cfg.Path, name),
		File:         file, SHA256: sha, Bytes: size,
	}, nil
}

// backupSidecars copies the files beside the store that cannot be made again.
// The caller holds the trash lock.
func (s *MemoryStore) backupSidecars(work string, names []string, journal *Journal) ([]BackupFile, error) {
	entries := []BackupFile{}
	for _, f := range sidecar.Inventory(s.cfg.Path, names) {
		if !f.Spec.Backup || f.Spec.Name == "journal" {
			continue
		}
		entry, err := backupFile(work, f.Path, "sidecars/"+f.Name, f.Spec.Name)
		if errors.Is(err, fs.ErrNotExist) {
			continue // gone since it was listed: a manifest that was replaced
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	release, err := journalLock(journal.LockPath())
	if err != nil {
		return nil, err
	}
	defer release()
	files := journal.Files()
	if _, err := os.Stat(journal.SeqPath()); err == nil {
		files = append(files, journal.SeqPath())
	}
	stem := journal.stem()
	for _, path := range files {
		// Under the usual name, whatever this store calls its journal.
		name := "journal" + strings.TrimPrefix(filepath.Base(path), stem)
		entry, err := backupFile(work, path, "sidecars/"+name, "journal")
		if errors.Is(err, fs.ErrNotExist) {
			// Rotated a moment ago, and just now compressed.
			entry, err = backupFile(work, path+".gz", "sidecars/"+name+".gz", "journal")
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func backupFile(work, source, file, spec string) (BackupFile, error) {
	target := filepath.Join(work, filepath.FromSlash(file))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return BackupFile{}, err
	}
	var err error
	if spec == "embedder" {
		// It names the store's directory, which is nobody else's business.
		var record map[string]any
		if record, err = sidecar.ReadJSON(source); err == nil && record != nil {
			record["store"] = ""
			err = sidecar.WriteJSON(target, record)
		} else if err == nil {
			err = fs.ErrNotExist
		}
	} else {
		err = copyFilePrivate(source, target)
	}
	if err != nil {
		return BackupFile{}, err
	}
	sha, size, err := fileDigest(target)
	return BackupFile{File: file, SHA256: sha, Bytes: size, Spec: spec}, err
}

// copyFilePrivate copies a file to a new one only its owner reads, keeping
// its time: journal archives are dropped by age, which is the age of what
// they hold.
func copyFilePrivate(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(target)
		return err
	}
	if st, err := in.Stat(); err == nil {
		_ = os.Chtimes(target, st.ModTime(), st.ModTime())
	}
	return nil
}

// tarDirectory packs dir as one tar file at target, which must not exist.
// Members are named relative to dir and belong to nobody: where and by whom a
// backup was made is not part of it.
func tarDirectory(dir, target string) error {
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(out)
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if !d.IsDir() && !st.Mode().IsRegular() {
			return nil
		}
		header := &tar.Header{Name: filepath.ToSlash(rel), ModTime: st.ModTime(), Format: tar.FormatPAX}
		if d.IsDir() {
			header.Typeflag, header.Mode = tar.TypeDir, 0o700
			header.Name += "/"
			return tw.WriteHeader(header)
		}
		header.Typeflag, header.Mode, header.Size = tar.TypeReg, 0o600, st.Size()
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(target)
	}
	return err
}
