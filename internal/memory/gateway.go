package memory

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/inflight"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// The write lock of a store (write.<key>.lock beside it).
//
// Every write takes it shared, so writers do not exclude one another. An
// operation on the store as a whole (a backup, a restore, a compaction, the
// rebuild of the link index) takes it exclusive through WithExclusiveWrites
// and sees no write half-done. An operation made of several writes, or of a
// write and its journal entry, holds it shared from start to end (whole), so
// an exclusive holder sees all of it or nothing.
//
// Locks are always taken in one order, or two operations could wait for each
// other: the write lock, the trash lock, the link index lock, journal.lock,
// journal.pack.lock.
//
// The lock is not reentrant by itself. Whoever holds it marks the context it
// hands on, and a write that finds the mark does not ask again: every write
// inside whole or WithExclusiveWrites must therefore be given that context.

// WholeStoreLockTimeout is how long an operation on the whole store (a
// compaction, an encryption of the journal; upstream's backup waits as long)
// waits for writers before it gives up with a *StoreBusyError.
const WholeStoreLockTimeout = 30 * time.Second

// ErrStoreBusy is what WithExclusiveWrites returns when writers kept the
// store for longer than it was willing to wait. Test with errors.Is.
var ErrStoreBusy = errors.New("the store is being written")

// StoreBusyError says which collection could not be had alone, and for how
// long it was tried.
type StoreBusyError struct {
	Collection string
	Timeout    time.Duration
}

func (e *StoreBusyError) Error() string {
	return fmt.Sprintf("collection '%s' was being written for %g s; try again",
		e.Collection, e.Timeout.Seconds())
}

func (e *StoreBusyError) Is(target error) bool { return target == ErrStoreBusy }

type (
	// heldKey marks a context whose operation holds the write lock at path.
	heldKey struct{ path string }
	// bookkeepingKey marks access counters: frequent, absolute and of no
	// interest to a backup, so they wait for nothing.
	bookkeepingKey struct{}
	// gatewayKey marks the context the gateway hands to the backend.
	gatewayKey struct{}
)

const (
	heldShared    = 1
	heldExclusive = 2
)

// WriteLockPath is the lock writers of this collection share and whole-store
// operations take alone.
func (s *MemoryStore) WriteLockPath() string { return s.writeLockPath }

// whole holds the write lock, shared, until done is called, and returns the
// context to give to everything in between. Inside an operation that holds it
// already, and on a read-only store, it does nothing.
func (s *MemoryStore) whole(ctx context.Context) (context.Context, func(), error) {
	if s.readOnly.Load() || ctx.Value(heldKey{s.writeLockPath}) != nil {
		return ctx, func() {}, nil
	}
	release, _, err := sidecar.WriteLock(s.writeLockPath, true, -1)
	if err != nil {
		return ctx, func() {}, fmt.Errorf("write lock: %w", err)
	}
	return context.WithValue(ctx, heldKey{s.writeLockPath}, heldShared), release, nil
}

// WithExclusiveWrites runs fn while nobody else, in this process or another,
// writes to the collection: a backup, a restore, a compaction or an erasure
// sees no operation half-done. Writers that are under way are waited for, up
// to timeout (negative: for as long as it takes); after that the error is a
// *StoreBusyError, which errors.Is(err, ErrStoreBusy).
//
// fn must use the context it is given for every write it makes on this store:
// the context says that the lock is held, and a write made with another one
// would wait for fn to end. Writes of other goroutines wait until fn returns.
func (s *MemoryStore) WithExclusiveWrites(ctx context.Context, timeout time.Duration,
	fn func(ctx context.Context) error) error {
	switch ctx.Value(heldKey{s.writeLockPath}) {
	case heldExclusive:
		return fn(ctx)
	case heldShared:
		return errors.New("the write lock cannot be taken exclusively from inside a write")
	}
	release, ok, err := sidecar.WriteLock(s.writeLockPath, false, timeout)
	if err != nil {
		return fmt.Errorf("write lock: %w", err)
	}
	if !ok {
		return &StoreBusyError{Collection: s.cfg.Collection, Timeout: timeout}
	}
	defer release()
	return fn(context.WithValue(ctx, heldKey{s.writeLockPath}, heldExclusive))
}

// asBookkeeping marks ctx for writes of access counters.
func asBookkeeping(ctx context.Context) context.Context {
	return context.WithValue(ctx, bookkeepingKey{}, true)
}

// inGateway reports whether ctx is the one a gateway write hands down.
func inGateway(ctx context.Context) bool { return ctx.Value(gatewayKey{}) != nil }

// gate is what every row write passes: the write lock, unless the operation
// holds it or the write is bookkeeping, and with marker the in-flight marker.
func (s *MemoryStore) gate(ctx context.Context, marker bool) (context.Context, func(), error) {
	done := func() {}
	if ctx.Value(bookkeepingKey{}) == nil {
		var err error
		if ctx, done, err = s.whole(ctx); err != nil {
			return ctx, done, err
		}
		s.linksStartEmpty(ctx)
	}
	ctx = context.WithValue(ctx, gatewayKey{}, true)
	if !marker {
		return ctx, done, nil
	}
	end := inflight.Begin(s.marker)
	return ctx, func() { end(); done() }, nil
}
