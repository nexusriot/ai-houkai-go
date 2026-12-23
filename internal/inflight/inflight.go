// Package inflight keeps a marker file that exists only while a store is
// being written.
//
// Each process has its own, so a second one opening the store mid-write is
// not alarmed, and one writer finishing does not erase another's. A marker
// whose process is gone means that process died during a write.
package inflight

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

var (
	mu    sync.Mutex
	depth = map[string]int{}
)

func prefix(storePath, collection string) string {
	return ".write-in-flight." + sidecar.StoreKey(storePath, collection) + "."
}

// Marker is the path of this process's marker for one collection. Resolve it
// once per store: it hits the filesystem.
func Marker(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath),
		prefix(storePath, collection)+strconv.Itoa(os.Getpid()))
}

// Begin keeps marker in place until the returned func is called. Writers of
// one store within this process share it. A marker that cannot be written
// only costs the diagnosis, so failures are ignored.
func Begin(marker string) (end func()) {
	mu.Lock()
	defer mu.Unlock()
	depth[marker]++
	if depth[marker] == 1 {
		if f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_ = f.Close()
		}
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		depth[marker]--
		if depth[marker] <= 0 {
			delete(depth, marker)
			_ = os.Remove(marker)
		}
	}
}

// Abandoned lists markers left by processes that no longer exist.
func Abandoned(storePath, collection string) []string {
	dir, pre := sidecar.StoreParent(storePath), prefix(storePath, collection)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var found []string
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), pre)
		if !ok || rest == "" || strings.Trim(rest, "0123456789") != "" {
			continue
		}
		pid, err := strconv.Atoi(rest)
		if err == nil && pid != os.Getpid() && !sidecar.PidAlive(pid) {
			found = append(found, filepath.Join(dir, e.Name()))
		}
	}
	return found
}
