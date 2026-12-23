// Package sidecar names and safely replaces the files kept beside a store:
// the embedder record, the source ledger, the entity registry, the spool.
//
// They live next to the vector store directory rather than inside it. This
// package depends on nothing else in the module, because the client hooks
// load it in a process that has to start in milliseconds.
package sidecar

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ExpandUser resolves a leading "~" to the user's home directory.
func ExpandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// RealPath mirrors Python's os.path.realpath (non-strict): absolute, with
// symlinks resolved for the longest existing prefix and the remainder joined
// on lexically.
func RealPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	rest := ""
	cur := abs
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// SharedKey is the 12-hex-digit key naming one collection in one store, equal
// to the one the Python implementation computes. Only files whose content does
// not depend on the vector store's format (the maintenance run history) use
// it; everything else goes by StoreKey.
func SharedKey(storePath, collection string) string {
	return hashKey(RealPath(ExpandUser(storePath)) + "\n" + collection)
}

// StoreKey is the 12-hex-digit key naming one collection in one store.
//
// It is derived from the resolved store path, so two spellings of the same
// directory share their sidecars while two collections never do.
//
// It differs from SharedKey on purpose. The Python and Go implementations
// default to the same store path but keep separate vector stores in it, so a
// shared key would have each one read the other's embedder record as a model
// mismatch, and the other's source ledger as chunks it does not hold.
func StoreKey(storePath, collection string) string {
	return hashKey(RealPath(ExpandUser(storePath)) + "\n" + collection + "\nchromem")
}

func hashKey(ident string) string {
	sum := sha256.Sum256([]byte(ident))
	return hex.EncodeToString(sum[:])[:12]
}

// StoreParent is the directory a store's sidecars live in.
func StoreParent(storePath string) string {
	return filepath.Dir(RealPath(ExpandUser(storePath)))
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// WriteText replaces path with text so a crash leaves the old file or the new
// one. The temporary name is unique per call: two writers racing on one
// target must not rename each other's half-written file into place.
func WriteText(path, text string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", filepath.Base(path), os.Getpid(), randomHex(4)))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// WriteJSON atomically writes v as indented JSON (see WriteText).
func WriteJSON(path string, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return WriteText(path, buf.String())
}

// Quarantine moves an unreadable file aside, keeping its content for a human.
// It never deletes and never overwrites: a file we cannot parse may still
// hold the only copy of something. Returns "" when the move failed.
func Quarantine(path string) string {
	target := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
	if _, err := os.Lstat(target); err == nil {
		target += "-" + randomHex(3)
	}
	if err := os.Rename(path, target); err != nil {
		log.Printf("ai-houkai: could not move unreadable %s aside: %v", path, err)
		return ""
	}
	log.Printf("ai-houkai: %s could not be parsed; moved to %s", path, filepath.Base(target))
	return target
}

// ReadJSON returns the JSON object at path, or nil when absent.
//
// A file that does not hold a JSON object is quarantined and reported as
// absent. A file that cannot be read is left alone and returned as an error:
// that is a permission or I/O problem, not corruption.
func ReadJSON(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var obj map[string]any
	if !utf8.Valid(raw) || json.Unmarshal(raw, &obj) != nil || obj == nil {
		Quarantine(path)
		return nil, nil
	}
	return obj, nil
}

// flock is per open file, so two goroutines of one process need their own
// mutex. A one-slot channel is a mutex that can also be tried.
var (
	mutexesMu sync.Mutex
	mutexes   = map[string]chan struct{}{}
)

func pathMutex(path string) chan struct{} {
	mutexesMu.Lock()
	defer mutexesMu.Unlock()
	m, ok := mutexes[path]
	if !ok {
		m = make(chan struct{}, 1)
		mutexes[path] = m
	}
	return m
}

// Lock holds an exclusive advisory lock on path until release is called.
// The kernel drops it when the process ends, however it ends, so there is no
// stale lock to clean up. Off unix only this process is excluded.
func Lock(path string) (release func(), err error) {
	release, _, err = lock(path, true)
	return release, err
}

// TryLock is Lock without waiting; ok is false when someone else holds it.
func TryLock(path string) (release func(), ok bool, err error) {
	return lock(path, false)
}

func lock(path string, blocking bool) (func(), bool, error) {
	mu := pathMutex(path)
	if blocking {
		mu <- struct{}{}
	} else {
		select {
		case mu <- struct{}{}:
		default:
			return nil, false, nil
		}
	}
	unlock, ok, err := flockFile(path, blocking)
	if err != nil || !ok {
		<-mu
		return nil, false, err
	}
	var once sync.Once
	return func() { once.Do(func() { unlock(); <-mu }) }, true, nil
}
