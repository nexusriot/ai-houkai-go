package memory

import (
	"context"
	"fmt"
	"time"
)

// ReadinessOpts tunes a readiness probe.
type ReadinessOpts struct {
	// CacheTTL > 0 memoises a ready result (see Readiness).
	CacheTTL time.Duration
	// FailureTTL does the same for a not-ready result. At 0 those are never
	// cached, so recovery is detected on the very next probe.
	FailureTTL time.Duration
	// Deadline > 0 bounds the wait for the embedder: one that has not answered
	// by then is reported as not ok instead of holding the caller. 0 waits for
	// as long as the embedder takes.
	Deadline time.Duration
}

// probeRun is an embedder probe on a goroutine of its own. done is closed once
// result is set.
type probeRun struct {
	started time.Time
	done    chan struct{}
	result  map[string]any
}

// probeWithin is ProbeEmbedding, given up on after deadline.
//
// An embedder that never answers and ignores its context cannot be
// interrupted, so the probe runs on its own goroutine and at most one is ever
// in flight: while it is, later callers wait only for what is left of its
// deadline, which is nothing once that has passed.
func (s *MemoryStore) probeWithin(ctx context.Context, deadline time.Duration) map[string]any {
	s.readinessMu.Lock()
	run := s.probeInflight
	if run != nil {
		select {
		case <-run.done:
			run = nil
		default:
		}
	}
	if run == nil {
		run = &probeRun{started: time.Now(), done: make(chan struct{})}
		s.probeInflight = run
		// The probe outlives the caller that started it, whose own context may
		// end first; the deadline is what stops an embedder that honours one.
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deadline)
		go func() {
			defer cancel()
			defer close(run.done)
			defer func() {
				if rec := recover(); rec != nil {
					run.result = map[string]any{"ok": false, "error": fmt.Sprintf("embedder panicked: %v", rec)}
				}
			}()
			run.result = s.ProbeEmbedding(probeCtx)
		}()
	}
	s.readinessMu.Unlock()

	timer := time.NewTimer(max(0, deadline-time.Since(run.started)))
	defer timer.Stop()
	select {
	case <-run.done:
		return run.result
	case <-timer.C:
	}
	// Both can be ready at once; an answer that is there is the answer.
	select {
	case <-run.done:
		return run.result
	default:
	}
	return map[string]any{"ok": false,
		"error": fmt.Sprintf("TimeoutError: no answer from the embedder within %gs", deadline.Seconds())}
}

// ReadinessWith is Readiness with a deadline for the embedder and a cache for
// failures; see ReadinessOpts.
func (s *MemoryStore) ReadinessWith(ctx context.Context, o ReadinessOpts) map[string]any {
	if o.CacheTTL > 0 || o.FailureTTL > 0 {
		s.readinessMu.Lock()
		cached, age := s.readinessResult, time.Since(s.readinessTS)
		s.readinessMu.Unlock()
		if cached != nil {
			ttl := o.FailureTTL
			if ready, _ := cached["ready"].(bool); ready {
				ttl = o.CacheTTL
			}
			if age < ttl {
				return cached
			}
		}
	}

	checks := map[string]any{}
	if n, err := s.Count(ctx); err != nil {
		checks["store"] = map[string]any{"ok": false, "error": err.Error()}
	} else {
		checks["store"] = map[string]any{"ok": true, "count": n}
	}
	if o.Deadline > 0 {
		checks["embedder"] = s.probeWithin(ctx, o.Deadline)
	} else {
		checks["embedder"] = s.ProbeEmbedding(ctx)
	}
	if ok, _ := checks["embedder"].(map[string]any)["ok"].(bool); ok {
		checks["embedder_identity"] = s.EmbedderStatus(ctx)
	} else {
		// The probe just failed: asking the embedder for its width again
		// would wait for it a second time, past the deadline.
		checks["embedder_identity"] = s.embedderStatus(ctx, func() int { return 0 })
	}

	ready := true
	for _, c := range checks {
		if m, ok := c.(map[string]any); ok {
			if b, _ := m["ok"].(bool); !b {
				ready = false
			}
		}
	}
	result := map[string]any{"ready": ready, "checks": checks}
	if (o.CacheTTL > 0 && ready) || (o.FailureTTL > 0 && !ready) {
		s.readinessMu.Lock()
		s.readinessTS = time.Now()
		s.readinessResult = result
		s.readinessMu.Unlock()
	}
	return result
}
