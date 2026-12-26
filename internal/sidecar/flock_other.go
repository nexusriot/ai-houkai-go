//go:build !unix

package sidecar

import (
	"sync"
	"time"
)

var (
	rwLocksMu sync.Mutex
	rwLocks   = map[string]*sync.RWMutex{}
)

// lockFileMode has no flock here: it excludes the goroutines of this process.
func lockFileMode(path string, shared bool, deadline time.Time) (func(), bool, error) {
	rwLocksMu.Lock()
	mu, ok := rwLocks[path]
	if !ok {
		mu = &sync.RWMutex{}
		rwLocks[path] = mu
	}
	rwLocksMu.Unlock()
	try, lock, unlock := mu.TryLock, mu.Lock, mu.Unlock
	if shared {
		try, lock, unlock = mu.TryRLock, mu.RLock, mu.RUnlock
	}
	if deadline.IsZero() {
		lock()
		return unlock, true, nil
	}
	for !try() {
		if !time.Now().Before(deadline) {
			return nil, false, nil
		}
		time.Sleep(lockPoll)
	}
	return unlock, true, nil
}

func flockFile(string, bool) (func(), bool, error) { return func() {}, true, nil }

// PidAlive cannot tell here, and assumes the process runs.
func PidAlive(int) bool { return true }
