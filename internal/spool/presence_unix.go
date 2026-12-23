//go:build unix

package spool

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// AutoDrain reports whether a queue may be drained unattended, which takes a
// lock that outlives no process.
const AutoDrain = true

func flock(f *os.File, how int) error {
	for {
		if err := syscall.Flock(int(f.Fd()), how); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// HoldPresence announces a server for this store until the result is closed.
// Keep the result: the claim also ends when it is garbage collected.
func HoldPresence(storePath, collection string) (*Presence, error) {
	path := presenceLock(storePath, collection)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := flock(f, syscall.LOCK_SH); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Presence{f: f}, nil
}

// ServerPresent reports whether some long-lived process has this store open.
func ServerPresent(storePath, collection string) (bool, error) {
	path := presenceLock(storePath, collection)
	// A second look, because another process asking the same question holds the
	// lock for an instant.
	for _, wait := range []time.Duration{50 * time.Millisecond, 0} {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		err = flock(f, syscall.LOCK_EX|syscall.LOCK_NB)
		_ = f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return false, err
		}
		time.Sleep(wait)
	}
	return true, nil
}
