// Restoring a backup made by MemoryStore.Backup.
//
// A restore builds the new store in a directory of its own, tries it, and
// only then moves it into place; a store that was there is moved aside, never
// deleted. It works on a path rather than on an open store, and needs the
// servers of that store to be stopped, which is why only the library and the
// CLI offer it.
package memory

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// RestoreOpts customises a restore.
type RestoreOpts struct {
	// Collections to restore; nil = all the backup has. The whole store is
	// replaced either way.
	Collections []string
	// Force replaces a store that is there; it is moved to
	// <to>.pre-restore-<time>/, with the files that belong to it.
	Force bool
	// RegenerateVectors embeds the text again with Embedder instead of
	// restoring the vectors as they are.
	RegenerateVectors bool
	// DryRun checks and reports, and writes nothing.
	DryRun bool
	// Embedder and EmbeddingModel are what the restored store will be used
	// with. The vectors are restored without calling it, so it must be the
	// one that made them; AllowEmbedderMismatch restores them anyway. With
	// neither nothing is checked. EmbedDim is the width the store is opened
	// with when the vectors are made again.
	Embedder              embed.Embedder
	EmbeddingModel        string
	EmbedDim              int
	AllowEmbedderMismatch bool
	// LockTimeout is how long the writers of a store being replaced are
	// waited for; nil = 5 s.
	LockTimeout *time.Duration
	// Actor signs the journal entry that says the store was restored.
	Actor string
	// EncryptionKey is the key of the backup's journal, when it has one.
	EncryptionKey string
}

// RestoreSummary is the result of RestoreBackup.
type RestoreSummary struct {
	Path string `json:"path"`
	// Collections is name → memories restored.
	Collections map[string]int `json:"collections"`
	// CreatedAt is when the backup was made.
	CreatedAt float64 `json:"created_at"`
	DryRun    bool    `json:"dry_run"`
	// Replaced is where the previous store went, nil when there was none.
	Replaced           *string  `json:"replaced"`
	VectorsRegenerated bool     `json:"vectors_regenerated"`
	Warnings           []string `json:"warnings"`

	names []string
}

// Names is the restored collections in the order of the backup.
func (r RestoreSummary) Names() []string { return r.names }

// restoreMove moves one file or directory. A variable so a test can make it
// fail half-way.
var restoreMove = func(source, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	return os.Rename(source, target)
}

// notEmbedding stands in for the embedder while vectors are restored as they
// are: it says how wide they are and refuses to make one.
type notEmbedding struct{ dim int }

func (e notEmbedding) Dim() int { return e.dim }

func (e notEmbedding) Embed(context.Context, []string) ([][]float32, error) {
	return nil, errors.New("a restore does not embed")
}

// RestoreBackup makes the store at to what it was when archive was written.
//
// The whole store is replaced, by all collections of the backup or by those
// named. Vectors are restored as they are, without calling the embedder.
// Every checksum is checked before anything is written; an error is a
// *BackupError and leaves the target as it was.
func RestoreBackup(ctx context.Context, archive, to string, opts RestoreOpts) (RestoreSummary, error) {
	target := sidecar.RealPath(sidecar.ExpandUser(to))
	summary := RestoreSummary{Path: target, Collections: map[string]int{}, Warnings: []string{},
		DryRun: opts.DryRun, VectorsRegenerated: opts.RegenerateVectors}
	if opts.Actor == "" {
		opts.Actor = "lib"
	}
	opened, err := openBackup(archive)
	if err != nil {
		return summary, err
	}
	manifest, err := opened.manifest()
	if err != nil {
		return summary, err
	}
	if err := opened.checkFiles(manifest); err != nil {
		return summary, err
	}
	chosen, err := chooseCollections(manifest, opts.Collections)
	if err != nil {
		return summary, err
	}
	existing, err := existingStore(target, chosen)
	if err != nil {
		return summary, err
	}
	if err := checkRestoreTarget(target, existing, opts.Force); err != nil {
		return summary, err
	}
	summary.CreatedAt = manifest.CreatedAt
	for _, c := range chosen {
		summary.Collections[c.Name] = c.RowsExported
		summary.names = append(summary.names, c.Name)
	}
	if !manifest.Quiesced {
		summary.Warnings = append(summary.Warnings, "the backup was made while the store was being written")
	}
	if !opts.RegenerateVectors {
		var bare []string
		for _, c := range chosen {
			if !c.Vectors && c.RowsExported > 0 {
				bare = append(bare, c.Name)
			}
		}
		if len(bare) > 0 {
			return summary, backupErrorf("the backup has no vectors for %s; "+
				"restore with regenerate_vectors (--regenerate-vectors)", strings.Join(bare, ", "))
		}
		for _, c := range chosen {
			if err := checkRestoreEmbedder(c, opts); err != nil {
				return summary, err
			}
		}
	} else if opts.Embedder == nil {
		return summary, backupErrorf("regenerating the vectors needs an embedder")
	}
	if err := checkRestoreKey(opened, manifest, opts.EncryptionKey); err != nil {
		return summary, err
	}
	if opts.DryRun {
		return summary, nil
	}

	// On the same filesystem as the target, so that moving it is a rename.
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return summary, err
	}
	staging := fmt.Sprintf("%s.restoring-%d-%d", target, os.Getpid(), time.Now().Unix())
	if err := os.Mkdir(staging, 0o700); err != nil {
		return summary, err
	}
	built := filepath.Join(staging, filepath.Base(target))
	ids := map[string]string{}
	for _, entry := range chosen {
		id, err := buildCollection(ctx, opened, entry, staging, built, &summary, opts)
		if err != nil {
			log.Printf("ai-houkai: the restore failed; what it had built is in %s", staging)
			return summary, err
		}
		ids[entry.Name] = id
	}
	for _, entry := range manifest.Sidecars {
		if err := placeSidecar(opened, entry, chosen, ids, target, staging, !opts.RegenerateVectors); err != nil {
			return summary, err
		}
	}
	if opts.RegenerateVectors {
		for _, entry := range chosen {
			rekeyEmbedder(staging, built, target, entry.Name)
		}
	}
	// What the copy under construction kept beside itself.
	for _, left := range sidecar.Inventory(built, summary.names) {
		if left.Collection != "" {
			_ = os.Remove(left.Path)
		}
	}

	journalPath := filepath.Join(filepath.Dir(target), "journal.log")
	var head int64
	if existing != nil {
		head = NewJournal(journalPath, 0, 0).Head()
	}
	timeout := 5 * time.Second
	if opts.LockTimeout != nil {
		timeout = max(*opts.LockTimeout, 0)
	}
	aside, err := swapRestored(staging, target, existing, timeout)
	if err != nil {
		return summary, err
	}
	if aside != "" {
		summary.Replaced = &aside
	}
	// Numbers a reader of the old journal has seen must not come again.
	if err := NewJournal(journalPath, 0, 0).StartAfter(head); err != nil {
		return summary, err
	}
	for _, entry := range chosen {
		err := func() error {
			store, backend, err := openRestored(target, entry, opts, true)
			if err != nil {
				return err
			}
			defer backend.Close()
			if _, err := store.LinksReindex(ctx, false); err != nil {
				return err
			}
			store.journalEntry("restore_backup", "", nil, nil, map[string]any{
				"backup": manifest.ID, "count": summary.Collections[entry.Name]})
			return nil
		}()
		if err != nil {
			return summary, fmt.Errorf("the store is restored, but collection '%s' could not be opened: %w",
				entry.Name, err)
		}
	}
	return summary, nil
}

func chooseCollections(manifest backupManifest, names []string) ([]BackupCollection, error) {
	entries := map[string]BackupCollection{}
	var have []string
	for _, c := range manifest.Collections {
		entries[c.Name] = c
		have = append(have, c.Name)
	}
	if names == nil {
		return manifest.Collections, nil
	}
	var chosen []BackupCollection
	var missing []string
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		if c, ok := entries[name]; ok {
			chosen = append(chosen, c)
		} else {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		has := strings.Join(have, ", ")
		if has == "" {
			has = "none"
		}
		return nil, backupErrorf("the backup has no collection %s (it has %s)", strings.Join(missing, ", "), has)
	}
	return chosen, nil
}

// existingStore is the collections of a store in the way, nil when there is
// nothing.
func existingStore(target string, chosen []BackupCollection) ([]string, error) {
	names := map[string]bool{}
	for _, c := range chosen {
		names[c.Name] = true
	}
	sorted := func() []string {
		out := make([]string, 0, len(names))
		for name := range names {
			out = append(out, name)
		}
		sort.Strings(out)
		return out
	}
	st, err := os.Stat(target)
	if err == nil && !st.IsDir() {
		return nil, backupErrorf("%s is a file", target)
	}
	if entries, _ := os.ReadDir(target); len(entries) > 0 {
		if !vector.IsStore(target) {
			return nil, backupErrorf("%s exists and is not a store", target)
		}
		// Not by opening it, which writes to a store.
		found, err := vector.StoreCollections(target)
		if err != nil { // it may be damaged: that is why we are here
			log.Printf("ai-houkai: cannot list the collections of %s: %v", target, err)
		}
		for _, name := range found {
			names[name] = true
		}
		return sorted(), nil
	}
	// What a store left beside it when its directory went counts as one.
	for _, f := range sidecar.Inventory(target, sorted()) {
		if f.Spec.Backup {
			return sorted(), nil
		}
	}
	return nil, nil
}

func checkRestoreTarget(target string, existing []string, force bool) error {
	parent := filepath.Dir(target)
	entries, _ := os.ReadDir(parent)
	for _, e := range entries {
		beside := filepath.Join(parent, e.Name())
		if e.IsDir() && beside != target && vector.IsStore(beside) {
			return backupErrorf("another store, %s, is in the same directory and shares its journal "+
				"and trash; restore to a directory of its own, for example %s",
				e.Name(), filepath.Join(parent, "restored", filepath.Base(target)))
		}
	}
	if existing == nil {
		return nil
	}
	if !force {
		return backupErrorf("there is a store at %s; --force moves it aside", target)
	}
	for _, name := range existing {
		if present, _ := spool.ServerPresent(target, name); present {
			return backupBusyf("a server has collection '%s' of %s open; stop it first", name, target)
		}
	}
	return nil
}

// checkRestoreEmbedder refuses vectors the configured embedder did not make.
func checkRestoreEmbedder(entry BackupCollection, opts RestoreOpts) error {
	if (opts.Embedder == nil && opts.EmbeddingModel == "") || entry.RowsExported == 0 ||
		opts.AllowEmbedderMismatch || os.Getenv("AI_HOUKAI_ALLOW_EMBEDDER_MISMATCH") == "1" {
		return nil
	}
	wrote := entry.Embedder
	mine, named := opts.EmbeddingModel, opts.EmbeddingModel != ""
	if !named {
		mine = fmt.Sprintf("%T", opts.Embedder)
	}
	comparable := named && wrote.Named
	if comparable && mine == wrote.Name {
		return nil
	}
	// Names that say nothing are compared by what the embedder produces.
	dim := 0
	if !comparable && opts.Embedder != nil {
		dim = opts.Embedder.Dim()
	}
	if comparable || (dim > 0 && wrote.Dim > 0 && dim != wrote.Dim) {
		width := ""
		if dim > 0 {
			width = fmt.Sprintf(" (dimension %d)", dim)
		}
		return backupErrorf("collection '%s' was embedded by '%s' (dimension %d) and this installation "+
			"uses '%s'%s; configure that embedder, restore with --regenerate-vectors, or keep the "+
			"vectors with AI_HOUKAI_ALLOW_EMBEDDER_MISMATCH=1", entry.Name, wrote.Name, wrote.Dim, mine, width)
	}
	return nil
}

// checkRestoreKey refuses a backup whose journal is encrypted when its key
// is not given: the restored store could not be opened, and the entry that
// says it was restored could not be written.
func checkRestoreKey(opened *backupArchive, manifest backupManifest, key string) error {
	for _, f := range manifest.Sidecars {
		if f.File != "sidecars/"+encrypt.Keycheck {
			continue
		}
		dir, err := os.MkdirTemp("", "houkai-keycheck-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := opened.extract(f.File, f.SHA256, encrypt.KeycheckPath(dir)); err != nil {
			return err
		}
		if _, _, err := encrypt.OpenStoreCipher(dir, key, false); err != nil {
			if strings.TrimSpace(key) == "" {
				return backupErrorf("the journal in this backup is encrypted and no key was given: "+
					"set %s or %s to the key of the store it was made from", encrypt.KeyEnv, encrypt.KeyFileEnv)
			}
			return backupErrorf("the journal in this backup is encrypted with another key (%v)", err)
		}
	}
	return nil
}

// openRestored opens one collection of the store being built, or of the one
// just put in place (journaled, then).
func openRestored(path string, entry BackupCollection, opts RestoreOpts, journaled bool) (*MemoryStore, *vector.ChromemBackend, error) {
	var embedder embed.Embedder = notEmbedding{entry.Embedder.Dim}
	model, dim := opts.EmbeddingModel, entry.Embedder.Dim
	if opts.RegenerateVectors {
		embedder = opts.Embedder
		if dim = opts.EmbedDim; dim == 0 {
			dim = embedder.Dim()
		}
	} else if entry.Embedder.Named {
		// Checked, so the vectors go in under the name they came with.
		model = entry.Embedder.Name
	}
	backend, err := vector.NewChromem(path, entry.Name, dim)
	if err != nil {
		return nil, nil, err
	}
	cfg := DefaultStoreConfig(path, entry.Name)
	cfg.Actor, cfg.EmbeddingModel, cfg.AllowEmbedderMismatch = opts.Actor, model, true
	cfg.JournalEnabled = journaled
	if journaled {
		cfg.EncryptionKey = opts.EncryptionKey
	}
	store, err := OpenMemoryStore(backend, embedder, cfg)
	if err != nil {
		_ = backend.Close()
		return nil, nil, err
	}
	return store, backend, nil
}

// buildCollection imports one collection into the store being built, and
// tries it. It returns the id the backend gave it.
func buildCollection(ctx context.Context, opened *backupArchive, entry BackupCollection, staging, built string,
	summary *RestoreSummary, opts RestoreOpts) (string, error) {
	name := entry.Name
	source := filepath.Join(staging, name+".ahkai")
	if err := opened.extract(entry.File, entry.SHA256, source); err != nil {
		return "", err
	}
	defer os.Remove(source)
	store, backend, err := openRestored(built, entry, opts, false)
	if err != nil {
		return "", err
	}
	defer backend.Close()
	if !opts.RegenerateVectors {
		// The archive says which model it holds, and it was checked above.
		if header, _, err := PeekExportHeader(source); err == nil {
			store.cfg.EmbeddingModel, _ = header.Source["embedding_model"].(string)
		}
	}
	result, err := store.Import(ctx, source, ImportOpts{RegenerateVectors: opts.RegenerateVectors})
	if err != nil {
		return "", fmt.Errorf("collection '%s': %w", name, err)
	}
	if len(result.Errors) > 0 {
		summary.Warnings = append(summary.Warnings, fmt.Sprintf(
			"collection '%s': %d memories could not be restored, starting with %s: %s",
			name, len(result.Errors), result.Errors[0].ID, result.Errors[0].Msg))
	}
	count, err := backend.Count(ctx)
	if err != nil {
		return "", err
	}
	if count != entry.RowsExported-len(result.Errors) {
		return "", backupErrorf("collection '%s': %d memories were restored out of %d",
			name, count, entry.RowsExported)
	}
	if err := tryRestored(ctx, backend, name); err != nil {
		return "", err
	}
	summary.Collections[name] = count
	return backend.CollectionID(name, true)
}

// tryRestored: a search has to work, and find a memory by its own vector.
func tryRestored(ctx context.Context, backend *vector.ChromemBackend, name string) error {
	items, err := backend.All(ctx)
	if err != nil {
		return backupErrorf("collection '%s': the restored rows cannot be read (%v)", name, err)
	}
	for _, it := range items {
		if len(it.Embedding) == 0 {
			continue
		}
		hits, err := backend.Query(ctx, it.Embedding, 1)
		if err != nil {
			return backupErrorf("collection '%s': the restored vector index does not work (%v)", name, err)
		}
		// Another memory with the very same text is as good an answer.
		if len(hits) == 0 || (hits[0].ID != it.ID && hits[0].Similarity < 1-1e-4) {
			return backupErrorf("collection '%s': a restored memory is not found by its vector", name)
		}
		break
	}
	return nil
}

// placeSidecar copies one file into staging under the name, and with the
// content, it needs at the target.
func placeSidecar(opened *backupArchive, entry BackupFile, chosen []BackupCollection, ids map[string]string,
	target, staging string, withEmbedder bool) error {
	name := strings.TrimPrefix(entry.File, "sidecars/")
	spec, key, ok := sidecar.SpecOf(name)
	if !ok || (spec.Name == "embedder" && !withEmbedder) {
		return nil
	}
	collection := ""
	if key != "" {
		renamed := ""
		for _, c := range chosen {
			switch key {
			case c.StoreKey:
				collection, renamed = c.Name, sidecar.StoreKey(target, c.Name)
			case c.SharedKey:
				collection, renamed = c.Name, sidecar.SharedKey(target, c.Name)
			}
		}
		if collection == "" {
			return nil // of a collection that is not being restored
		}
		name = strings.Replace(name, key, renamed, 1)
	}
	path := filepath.Join(staging, filepath.FromSlash(name))
	if err := opened.extract(entry.File, entry.SHA256, path); err != nil {
		return err
	}
	switch {
	case spec.Rewrite == "scope" && name != "journal.seq":
		scopes := map[string]string{}
		for _, c := range chosen {
			scopes[c.JournalScope] = journalScopeOf(target, c.Name)
		}
		return rescopeJournalFile(path, scopes)
	case spec.Rewrite != "":
		content, err := sidecar.ReadJSON(path)
		if err != nil || content == nil {
			return err
		}
		if spec.Rewrite == "store" {
			content["store"] = target
		} else {
			content[spec.Rewrite] = ids[collection]
		}
		return sidecar.WriteJSON(path, content)
	}
	return nil
}

// rekeyEmbedder leaves the record the store under construction made of its
// new vectors as the store at target will look for it.
func rekeyEmbedder(staging, built, target, collection string) {
	content, err := sidecar.ReadJSON(embedderRecordPath(built, collection))
	if err != nil || content == nil {
		return
	}
	content["store"] = target
	path := filepath.Join(staging, "embedder."+sidecar.StoreKey(target, collection)+".json")
	if err := sidecar.WriteJSON(path, content); err != nil {
		log.Printf("ai-houkai: could not record the embedder identity in %s: %v", path, err)
	}
}

var journalScopeField = regexp.MustCompile(`"scope": ?"([0-9a-f]{64})"`)

// rescopeLine is one journal line with its scope replaced, for a store that
// moved. The checksum follows, unless it was wrong already: moving a damaged
// line does not repair it.
func rescopeLine(line []byte, scopes map[string]string) []byte {
	at := journalScopeField.FindSubmatchIndex(line)
	if at == nil {
		return line
	}
	scope, ok := scopes[string(line[at[2]:at[3]])]
	if !ok {
		return line
	}
	good := lineCRCOK(line)
	out := append(append(append([]byte{}, line[:at[2]]...), scope...), line[at[3]:]...)
	if good {
		body := out[:bytes.LastIndex(out, crcMark)]
		sum := crc32.ChecksumIEEE(append(append([]byte{}, body...), '}'))
		out = append(append([]byte{}, body...), fmt.Sprintf(`,"crc":"%08x"}`, sum)...)
	}
	return out
}

// rescopeJournalFile makes the entries of the moved collections belong to
// them again, or undo would refuse every one.
func rescopeJournalFile(path string, scopes map[string]string) error {
	packed := strings.HasSuffix(path, ".gz")
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := path + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	var source io.Reader = in
	var sink io.Writer = out
	var zw *gzip.Writer
	if packed {
		zr, zerr := gzip.NewReader(in)
		if zerr != nil {
			// Damaged long before the backup; readers stop there too.
			source = bytes.NewReader(nil)
		} else {
			source = zr
		}
		zw = gzip.NewWriter(out)
		sink = zw
	}
	reader := bufio.NewReaderSize(source, 1<<20)
	for err == nil {
		var line []byte
		line, rerr := reader.ReadBytes('\n')
		if len(line) > 0 {
			text := bytes.TrimRight(line, "\r\n")
			if _, err = sink.Write(rescopeLine(text, scopes)); err == nil {
				_, err = sink.Write(line[len(text):])
			}
		}
		if rerr != nil {
			break // the end, or damage: what could be read is kept
		}
	}
	if zw != nil {
		if cerr := zw.Close(); err == nil {
			err = cerr
		}
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Archives are dropped by age, which is the age of what they hold.
	if st, err := os.Stat(path); err == nil {
		_ = os.Chtimes(tmp, st.ModTime(), st.ModTime())
	}
	return os.Rename(tmp, path)
}

// swapRestored puts what was built in place of what is there; all of it or
// nothing. It returns where the previous store went, "" when there was none.
func swapRestored(staging, target string, existing []string, timeout time.Duration) (aside string, err error) {
	for _, name := range existing {
		release, ok, err := sidecar.WriteLock(sidecar.WriteLockPath(target, name), false, timeout)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", backupBusyf("collection '%s' of %s is being written; what was built is in %s",
				name, target, staging)
		}
		defer release()
	}
	type moved struct{ source, target string }
	var done []moved
	move := func(source, to string) error {
		if err := restoreMove(source, to); err != nil {
			return err
		}
		done = append(done, moved{source, to})
		return nil
	}
	defer func() {
		if err == nil {
			return
		}
		for i := len(done) - 1; i >= 0; i-- {
			_ = os.Rename(done[i].target, done[i].source)
		}
		if aside != "" {
			_ = os.Remove(aside) // empty again
		}
		aside = ""
	}()
	parent, base := filepath.Dir(target), filepath.Base(target)
	if existing != nil {
		aside = fmt.Sprintf("%s.pre-restore-%s", target, time.Now().Format("20060102T150405"))
		if err := os.Mkdir(aside, 0o700); err != nil {
			aside = ""
			return "", err
		}
		for _, old := range sidecar.Inventory(target, existing) {
			switch old.Spec.Name {
			case "lock", "process", "unreadable", "rebuild":
				continue
			}
			if err := move(old.Path, filepath.Join(aside, filepath.FromSlash(old.Name))); err != nil {
				return aside, err
			}
		}
		if _, err := os.Lstat(target); err == nil {
			if err := move(target, filepath.Join(aside, base)); err != nil {
				return aside, err
			}
		}
	} else if _, err := os.Lstat(target); err == nil {
		if err := os.Remove(target); err != nil { // empty
			return "", err
		}
	}
	var files []string
	walkErr := filepath.WalkDir(staging, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == filepath.Join(staging, base) {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() {
			rel, _ := filepath.Rel(staging, path)
			if spec, _, ok := sidecar.SpecOf(filepath.ToSlash(rel)); ok && spec.Backup {
				files = append(files, rel)
			}
		}
		return nil
	})
	if walkErr != nil {
		return aside, walkErr
	}
	for _, rel := range files {
		if err := move(filepath.Join(staging, rel), filepath.Join(parent, rel)); err != nil {
			return aside, err
		}
	}
	if err := move(filepath.Join(staging, base), target); err != nil {
		return aside, err
	}
	_ = os.RemoveAll(staging)
	syncDir(parent)
	return aside, nil
}
