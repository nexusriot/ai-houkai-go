package sidecar

import (
	"path/filepath"
	"strings"
	"time"
)

// lockPoll is how long somebody waiting for the write lock with a deadline
// sleeps between two attempts.
const lockPoll = 10 * time.Millisecond

// WriteLockPath is the write lock of one collection in one store.
func WriteLockPath(storePath, collection string) string {
	return filepath.Join(StoreParent(storePath), "write."+StoreKey(storePath, collection)+".lock")
}

// WriteLock holds the lock that keeps writers out while a store is copied or
// rewritten as a whole. Writers take it shared and do not exclude one another;
// a backup, a restore or a compaction takes it exclusive. A negative timeout
// waits for as long as it takes; otherwise ok is false when the lock was not
// got in time.
//
// Everybody passes through a second lock first (write.<key>.gate.lock), held
// only for a moment by writers: without it a steady stream of them would never
// leave the gap an exclusive holder needs.
//
// It is not reentrant: a goroutine that holds it and asks again waits for
// itself once an exclusive holder is queued in between. The store marks the
// context of an operation that holds it (see memory.MemoryStore) so that the
// smaller writes it is made of do not ask. Off unix it excludes only the
// goroutines of this process.
func WriteLock(path string, shared bool, timeout time.Duration) (release func(), ok bool, err error) {
	var deadline time.Time
	if timeout >= 0 {
		deadline = time.Now().Add(timeout)
	}
	gate := strings.TrimSuffix(path, ".lock") + ".gate.lock"
	unGate, ok, err := lockFileMode(gate, shared, deadline)
	if err != nil || !ok {
		return nil, false, err
	}
	unMain, ok, err := lockFileMode(path, shared, deadline)
	if err != nil || !ok {
		unGate()
		return nil, false, err
	}
	if shared {
		unGate()
		return unMain, true, nil
	}
	return func() { unMain(); unGate() }, true, nil
}
