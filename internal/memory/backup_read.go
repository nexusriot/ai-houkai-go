// Finding and checking backups made by MemoryStore.Backup.
package memory

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Manifests are read whole; this is far more than any real one.
const maxBackupManifest = 64 * 1024 * 1024

// What a store of the Python implementation keeps in its directory. A plain
// copy of one cannot be read here, but it can be told for what it is.
const chromaFile = "chroma.sqlite3"

// BackupInfo is one backup as found on disk.
type BackupInfo struct {
	Path      string
	CreatedAt float64
	Bytes     int64
	// State is "ok", "incomplete" (cut off, or its manifest is unreadable) or
	// "legacy" (a plain copy of a store's directory, as older versions made).
	State       string
	ID          string
	Label       string
	Auto        bool
	StoreName   string
	StoreID     string
	Collections []BackupCollection
}

// MarshalJSON lists the collections by name and count only.
func (b BackupInfo) MarshalJSON() ([]byte, error) {
	collections := make([]map[string]any, 0, len(b.Collections))
	for _, c := range b.Collections {
		collections = append(collections, map[string]any{"name": c.Name, "count": c.Count})
	}
	return json.Marshal(map[string]any{
		"path": b.Path, "created_at": b.CreatedAt, "bytes": b.Bytes, "state": b.State, "id": b.ID,
		"label": b.Label, "auto": b.Auto, "store_name": b.StoreName, "store_id": b.StoreID,
		"collections": collections,
	})
}

// Memories is how many memories the backup's collections had.
func (b BackupInfo) Memories() int {
	n := 0
	for _, c := range b.Collections {
		n += c.Count
	}
	return n
}

// isLegacyBackup reports whether dir is a plain copy of a store's directory.
func isLegacyBackup(dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, chromaFile)); err == nil && !st.IsDir() {
		return true
	}
	return vector.IsStore(dir)
}

// backupArchive is a backup opened for reading, directory or tar.
type backupArchive struct {
	path  string
	isTar bool
	// members of a tar, by their cleaned name.
	members map[string]bool
}

func openBackup(archive string) (*backupArchive, error) {
	a := &backupArchive{path: sidecar.ExpandUser(archive)}
	st, err := os.Stat(a.path)
	switch {
	case err != nil:
		return nil, backupErrorf("no backup at %s", a.path)
	case st.IsDir():
		if isLegacyBackup(a.path) {
			return nil, backupErrorf("%s is a copy of a store's directory, made by an older version. "+
				"There is nothing to check it by; to use it, stop every ai-houkai process and copy "+
				"it to where the store should be", a.path)
		}
	case st.Mode().IsRegular():
		a.isTar, a.members = true, map[string]bool{}
		err := a.eachMember(func(name string, _ io.Reader) (bool, error) {
			a.members[name] = true
			return true, nil
		})
		if err != nil {
			return nil, backupErrorf("%s is not a backup (%v)", a.path, err)
		}
	default:
		return nil, backupErrorf("no backup at %s", a.path)
	}
	return a, nil
}

// eachMember calls fn with every regular file of the tar until it says stop.
func (a *backupArchive) eachMember(fn func(name string, r io.Reader) (bool, error)) error {
	f, err := os.Open(a.path)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		more, err := fn(path.Clean(header.Name), tr)
		if err != nil || !more {
			return err
		}
	}
}

// read hands the content of one file of the backup to fn.
func (a *backupArchive) read(name string, fn func(io.Reader) error) error {
	if !a.isTar {
		file := filepath.Join(a.path, filepath.FromSlash(name))
		// Not through a link: what it points at is not part of the backup.
		if st, err := os.Lstat(file); err != nil || !st.Mode().IsRegular() {
			return fs.ErrNotExist
		}
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		defer f.Close()
		return fn(f)
	}
	if !a.members[name] {
		return fs.ErrNotExist
	}
	found := false
	err := a.eachMember(func(member string, r io.Reader) (bool, error) {
		if member != name {
			return true, nil
		}
		found = true
		return false, fn(r)
	})
	if err == nil && !found {
		err = fs.ErrNotExist
	}
	return err
}

func (a *backupArchive) size() int64 {
	if a.isTar {
		if st, err := os.Stat(a.path); err == nil {
			return st.Size()
		}
		return 0
	}
	return dirSize(a.path)
}

// manifest reads and checks the backup's manifest; raw is it as written.
func (a *backupArchive) manifest() (backupManifest, error) {
	var manifest backupManifest
	var data []byte
	err := a.read(BackupManifest, func(r io.Reader) (err error) {
		data, err = io.ReadAll(io.LimitReader(r, maxBackupManifest))
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return manifest, backupErrorf("%s has no %s: the backup was cut off, or this is something else",
			a.path, BackupManifest)
	}
	var raw map[string]any
	if err == nil {
		err = json.Unmarshal(data, &raw)
	}
	if err != nil {
		return manifest, backupErrorf("%s: cannot read its manifest (%v)", a.path, err)
	}
	if raw == nil || raw["format"] != BackupFormat {
		return manifest, backupErrorf("%s is not an ai-houkai backup", a.path)
	}
	if v, ok := wholeNumber(raw["version"]); !ok || v > BackupVersion {
		return manifest, backupErrorf("%s was made by a newer ai-houkai (format %v, this one reads %d)",
			a.path, raw["version"], BackupVersion)
	}
	if raw["complete"] != true {
		return manifest, backupErrorf("%s is incomplete", a.path)
	}
	if problem := manifestProblem(raw); problem != "" {
		return manifest, backupErrorf("%s: bad manifest (%s)", a.path, problem)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, backupErrorf("%s: bad manifest (%v)", a.path, err)
	}
	// One written before the flag was is taken at its word.
	if _, said := raw["quiesced"]; !said {
		manifest.Quiesced = true
	}
	return manifest, nil
}

func wholeNumber(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || math.Abs(f) > 1e15 {
		return 0, false
	}
	return int(f), true
}

// manifestProblem says why a manifest must not be acted on. It decides which
// files get written beside a store, so it may name only what a backup would
// have named.
func manifestProblem(raw map[string]any) string {
	collections, ok1 := raw["collections"].([]any)
	sidecars, ok2 := raw["sidecars"].([]any)
	if !ok1 || !ok2 {
		return "no list of files"
	}
	fileOf := func(entry any) (map[string]any, string, bool) {
		e, _ := entry.(map[string]any)
		file, ok := e["file"].(string)
		_, hashed := e["sha256"].(string)
		return e, file, e != nil && ok && hashed
	}
	for _, entry := range append(append([]any{}, collections...), sidecars...) {
		_, file, ok := fileOf(entry)
		if !ok {
			return "a file without a name or checksum"
		}
		if strings.Contains(file, `\`) {
			return fmt.Sprintf("file %q", file)
		}
		for _, part := range strings.Split(file, "/") {
			if part == "" || part == "." || part == ".." {
				return fmt.Sprintf("file %q", file)
			}
		}
	}
	for _, entry := range collections {
		e, file, _ := fileOf(entry)
		name, _ := e["name"].(string)
		embedder, _ := e["embedder"].(map[string]any)
		_, rows := wholeNumber(e["rows_exported"])
		_, count := wholeNumber(e["count"])
		_, named := embedder["name"].(string)
		_, dim := wholeNumber(embedder["dim"])
		_, scoped := e["journal_scope"].(string)
		_, keyed := e["store_key"].(string)
		if name == "" || !rows || !count || embedder == nil || !named || !dim || !scoped || !keyed {
			return "a collection that is not fully described"
		}
		if file != "collections/"+name+".ahkai" {
			return fmt.Sprintf("file %q", file)
		}
	}
	for _, entry := range sidecars {
		_, file, _ := fileOf(entry)
		folder, name, _ := strings.Cut(file, "/")
		spec, _, known := sidecar.SpecOf(name)
		if folder != "sidecars" || !known || !spec.Backup {
			return fmt.Sprintf("file %q", file)
		}
	}
	return ""
}

// check says what is wrong with one file, or "".
func (a *backupArchive) check(file, sha string) string {
	sum := sha256.New()
	err := a.read(file, func(r io.Reader) error {
		_, err := io.Copy(sum, r)
		return err
	})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return file + " is missing"
	case err != nil:
		return fmt.Sprintf("%s cannot be read (%v)", file, err)
	case hex.EncodeToString(sum.Sum(nil)) != sha:
		return file + " is damaged"
	}
	return ""
}

func (a *backupArchive) checkFiles(manifest backupManifest) error {
	var problems []string
	for _, c := range manifest.Collections {
		if p := a.check(c.File, c.SHA256); p != "" {
			problems = append(problems, p)
		}
	}
	for _, f := range manifest.Sidecars {
		if p := a.check(f.File, f.SHA256); p != "" {
			problems = append(problems, p)
		}
	}
	if len(problems) > 0 {
		return backupErrorf("%s: %s", a.path, strings.Join(problems, "; "))
	}
	return nil
}

// extract copies one file out, checking it again: it may have changed since.
func (a *backupArchive) extract(file, sha, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	sum := sha256.New()
	err = a.read(file, func(r io.Reader) error {
		_, err := io.Copy(io.MultiWriter(out, sum), r)
		return err
	})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(sum.Sum(nil)) != sha {
		err = backupErrorf("%s is damaged", file)
	}
	if err != nil {
		_ = os.Remove(target)
	}
	return err
}

func (a *backupArchive) info(manifest backupManifest) BackupInfo {
	return BackupInfo{
		Path: a.path, CreatedAt: manifest.CreatedAt, Bytes: a.size(), State: "ok",
		ID: manifest.ID, Label: manifest.Label, Auto: manifest.Auto,
		StoreName: manifest.StoreName, StoreID: manifest.StoreID, Collections: manifest.Collections,
	}
}

// VerifyBackup checks that a backup is whole: its manifest, and every file's
// checksum. The error is a *BackupError naming what is wrong.
func VerifyBackup(archive string) (BackupInfo, error) {
	opened, err := openBackup(archive)
	if err != nil {
		return BackupInfo{}, err
	}
	manifest, err := opened.manifest()
	if err != nil {
		return BackupInfo{}, err
	}
	if err := opened.checkFiles(manifest); err != nil {
		return BackupInfo{}, err
	}
	return opened.info(manifest), nil
}

// ListBackups is the backups in dir, newest first, without checking their
// files.
func ListBackups(dir string) []BackupInfo {
	base := sidecar.ExpandUser(dir)
	entries, err := os.ReadDir(base)
	if err != nil {
		return []BackupInfo{}
	}
	found := []BackupInfo{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue // being written, or cut off while it was
		}
		path := filepath.Join(base, entry.Name())
		legacy := entry.IsDir() && isLegacyBackup(path)
		if !legacy && !isBackupName(entry.Name()) {
			continue
		}
		if !legacy {
			if opened, err := openBackup(path); err == nil {
				if manifest, err := opened.manifest(); err == nil {
					found = append(found, opened.info(manifest))
					continue
				}
			}
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		info := BackupInfo{Path: path, CreatedAt: float64(st.ModTime().UnixNano()) / 1e9,
			Bytes: st.Size(), State: "incomplete", Collections: []BackupCollection{}}
		if st.IsDir() {
			info.Bytes = dirSize(path)
		}
		if legacy {
			info.State = "legacy"
		}
		found = append(found, info)
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].CreatedAt != found[j].CreatedAt {
			return found[i].CreatedAt > found[j].CreatedAt
		}
		return filepath.Base(found[i].Path) > filepath.Base(found[j].Path)
	})
	return found
}

// PruneBackups deletes all but the newest keep backups of one store, and
// returns what it deleted. Backups of other stores, incomplete ones and
// copies made by older versions are left alone; with autoOnly so are those
// somebody asked for.
func PruneBackups(dir, storePath string, keep int, autoOnly bool) ([]string, error) {
	if keep < 1 {
		return nil, validationErrorf("keep must be >= 1")
	}
	mine := StoreID(storePath)
	removed := []string{}
	kept := 0
	for _, b := range ListBackups(dir) {
		if b.State != "ok" || b.StoreID != mine || (autoOnly && !b.Auto) {
			continue
		}
		if kept++; kept <= keep {
			continue
		}
		var err error
		if st, serr := os.Stat(b.Path); serr == nil && st.IsDir() {
			// Without its manifest first: half of it must not look like a backup.
			if err = os.Remove(filepath.Join(b.Path, BackupManifest)); err == nil {
				err = os.RemoveAll(b.Path)
			}
		} else {
			err = os.Remove(b.Path)
		}
		if err != nil {
			return removed, err
		}
		removed = append(removed, b.Path)
	}
	return removed, nil
}
