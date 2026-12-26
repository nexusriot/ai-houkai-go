package sidecar

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Spec is one kind of file kept beside a store.
type Spec struct {
	Name string
	// Patterns match a name relative to the store's directory, "/" separated:
	// "*" stands for anything within one name, "{key}" for a store key.
	Patterns []string
	// Backup: the file cannot be made again from the collection, so a backup
	// holds it and a restore puts it back.
	Backup bool
	// Rewrite is what a restore to another place has to change in the file:
	// "scope" (the journal's mark of store and collection), "store" (the
	// store's path) or "collection" (the collection's id).
	Rewrite string
}

// Specs is everything the module may leave beside a store. A backup, a
// restore and the deletion of a collection go by this list, so a new sidecar
// belongs here: with Backup when losing it loses something, without when it
// is derived from the collection, temporary, or about a running process.
var Specs = []Spec{
	{Name: "journal", Patterns: []string{"journal.log", "journal-*.log", "journal-*.log.gz", "journal.seq"},
		Backup: true, Rewrite: "scope"},
	{Name: "trash", Patterns: []string{"trash.jsonl.gz"}, Backup: true},
	// Says the journal is encrypted, and lets a key be checked against it.
	{Name: "keycheck", Patterns: []string{"keycheck.json"}, Backup: true},
	// What an erasure removed, without saying what it was.
	{Name: "receipt", Patterns: []string{"erasure-*.json"}, Backup: true},
	{Name: "embedder", Patterns: []string{"embedder.{key}.json"}, Backup: true, Rewrite: "store"},
	// One manifest per source; those filed within a scope are in a folder of
	// that scope (scope.<hash>), one level down.
	{Name: "sources", Patterns: []string{"sources.{key}/*.json", "sources.{key}/scope.*/*.json"},
		Backup: true, Rewrite: "collection"},
	{Name: "entities", Patterns: []string{"entities.{key}.json"}, Backup: true},
	{Name: "autolinks", Patterns: []string{"autolinks.{key}.json"}, Backup: true},
	{Name: "corecall", Patterns: []string{"corecall.{key}.json"}, Backup: true},
	// The run history, under the name this implementation gives it and the
	// one the Python implementation does.
	{Name: "maintenance", Patterns: []string{"maintenance_state.{key}.json", "maintenance.state.{key}.json"},
		Backup: true},
	// The last few minutes of what was shown, for learning from use.
	{Name: "recalls", Patterns: []string{"recalls.{key}.json"}},
	// Made again from the collection.
	{Name: "links", Patterns: []string{"links.{key}.json"}},
	{Name: "wakeup", Patterns: []string{"wakeup.{key}.md"}},
	// About running processes, or left over from them.
	{Name: "in-flight", Patterns: []string{".write-in-flight.{key}.*"}},
	{Name: "lock", Patterns: []string{"*.lock", "sources.*/*.lock", "sources.*/scope.*/*.lock"}},
	{Name: "process", Patterns: []string{"maintenance.pid", "maintenance.{key}.pid", "maintenance.log"}},
	{Name: "temporary", Patterns: []string{"*.tmp", "*.tmp-*", "sources.*/*.tmp", "sources.*/scope.*/*.tmp",
		"journal.compact"}},
	// Kept for a person to look at.
	{Name: "unreadable", Patterns: []string{"*.corrupt-*", "sources.*/*.corrupt-*", "sources.*/scope.*/*.corrupt-*"}},
	{Name: "rebuild", Patterns: []string{"*.rebuild.ahkai"}},
}

var (
	specRegexOnce sync.Once
	specRegex     map[string]*regexp.Regexp
)

func patternRegex(pattern string) *regexp.Regexp {
	specRegexOnce.Do(func() {
		specRegex = map[string]*regexp.Regexp{}
		for _, spec := range Specs {
			for _, p := range spec.Patterns {
				expr := regexp.QuoteMeta(p)
				expr = strings.ReplaceAll(expr, `\*`, `[^/]*`)
				expr = strings.ReplaceAll(expr, `\{key\}`, `([0-9a-f]{12})`)
				specRegex[p] = regexp.MustCompile(`^` + expr + `$`)
			}
		}
	})
	return specRegex[pattern]
}

// PerCollection reports whether there is one such file per collection, rather
// than one for all the collections of a store.
func (s Spec) PerCollection() bool { return strings.Contains(s.Patterns[0], "{key}") }

// Match reports whether name is a file of this kind, and the store key in it
// ("" when the kind has none).
func (s Spec) Match(name string) (key string, ok bool) {
	for _, p := range s.Patterns {
		if found := patternRegex(p).FindStringSubmatch(name); found != nil {
			if len(found) > 1 {
				key = found[1]
			}
			return key, true
		}
	}
	return "", false
}

// SpecOf is what kind of file name is, and the store key in it (or "").
func SpecOf(name string) (spec Spec, key string, ok bool) {
	for _, spec := range Specs {
		if key, ok := spec.Match(name); ok {
			return spec, key, true
		}
	}
	return Spec{}, "", false
}

// File is one file found beside a store.
type File struct {
	Spec Spec
	Path string
	// Name is relative to the store's directory, "/" separated.
	Name string
	// Key is the store key in the name, "" for a file of the whole store.
	Key string
	// Collection is "" for a file of the whole store.
	Collection string
}

// Keys maps the keys that name the files of these collections to the
// collection: both StoreKey and SharedKey, since the run history goes by the
// latter.
func Keys(storePath string, collections []string) map[string]string {
	keys := map[string]string{}
	for _, name := range collections {
		keys[StoreKey(storePath, name)] = name
		keys[SharedKey(storePath, name)] = name
	}
	return keys
}

// Inventory is the files beside a store that belong to it or to these
// collections, by name. Files of the whole store may be shared with other
// stores in the directory.
func Inventory(storePath string, collections []string) []File {
	parent := StoreParent(storePath)
	keys := Keys(storePath, collections)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
			continue
		}
		if !strings.HasPrefix(entry.Name(), "sources.") {
			continue
		}
		inside, _ := os.ReadDir(filepath.Join(parent, entry.Name()))
		for _, f := range inside {
			if !f.IsDir() {
				names = append(names, entry.Name()+"/"+f.Name())
				continue
			}
			if !strings.HasPrefix(f.Name(), "scope.") {
				continue
			}
			// The manifests of one scope.
			scoped, _ := os.ReadDir(filepath.Join(parent, entry.Name(), f.Name()))
			for _, sf := range scoped {
				names = append(names, entry.Name()+"/"+f.Name()+"/"+sf.Name())
			}
		}
	}
	sort.Strings(names)
	var found []File
	for _, name := range names {
		spec, key, ok := SpecOf(name)
		if !ok {
			continue
		}
		collection, mine := keys[key]
		if key != "" && !mine {
			continue
		}
		path := filepath.Join(parent, filepath.FromSlash(name))
		// A link is not followed: what it points at is not beside the store.
		if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
			continue
		}
		found = append(found, File{Spec: spec, Path: path, Name: name, Key: key, Collection: collection})
	}
	return found
}
