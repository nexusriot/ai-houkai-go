package vector

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// AllOf returns every item of one collection of this store, whichever the
// backend is bound to: a backup holds all of them.
func (b *ChromemBackend) AllOf(ctx context.Context, name string) ([]Item, error) {
	end, err := b.beginRead()
	if err != nil {
		return nil, err
	}
	defer end()
	col := b.db.GetCollection(name, noopEmbedFn)
	if col == nil {
		return nil, fmt.Errorf("collection %q not found", name)
	}
	n := col.Count()
	if n == 0 {
		return nil, nil
	}
	// By chromem's own listing, not by a query: the rows of another collection
	// may be of another width than this backend was opened with.
	return b.exported(name)
}

// IsStore reports whether dir holds a store of this backend. It opens
// nothing, so it writes nothing.
func IsStore(dir string) bool {
	for _, name := range []string{storeLockFile, storeGenFile} {
		if st, err := os.Lstat(filepath.Join(dir, name)); err == nil && st.Mode().IsRegular() {
			return true
		}
	}
	names, _ := StoreCollections(dir)
	return len(names) > 0
}

// StoreCollections names the collections of the store in dir, read from its
// files without opening it: a store that is damaged, or about to be replaced,
// must not be written to by being looked at.
func StoreCollections(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() || e.Name() == quarantineDir {
			continue
		}
		var meta chromemCollectionMeta
		if decodeChromemFile(filepath.Join(dir, e.Name(), chromemMetadataFile), &meta) == nil && meta.Name != "" {
			names = append(names, meta.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}
