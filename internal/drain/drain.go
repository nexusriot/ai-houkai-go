// Package drain files the jobs that client hooks queued (see package spool).
package drain

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

// What one background pass may do, so a tool call never waits long behind it.
const (
	passJobs       = 20
	passChunks     = 32
	shutdownWait   = 5 * time.Second
	hookImportance = 0.4
)

// Result reports one pass.
type Result struct {
	Processed      int      `json:"processed"` // jobs finished
	Remaining      int      `json:"remaining"` // jobs still waiting
	Failed         int      `json:"failed"`    // jobs given up on in this pass
	ChunksIngested int      `json:"chunks_ingested"`
	Errors         []string `json:"errors"`
	Skipped        bool     `json:"skipped"` // another process is draining, or this one may not
}

// Options bound a pass; zero values mean no bound.
type Options struct {
	MaxJobs int
	// MaxChunks bounds the transcript chunks embedded in this pass; what is
	// left stays queued.
	MaxChunks int
	Deadline  time.Duration
	Kinds     []string
	// StoreLock is taken around each job, not the whole pass.
	StoreLock sync.Locker
	// TokenBudget is the size of the wake-up snapshot; 0 = the default.
	TokenBudget int
}

type noLock struct{}

func (noLock) Lock()   {}
func (noLock) Unlock() {}

// RefreshSnapshot rewrites the snapshot the session-start hook reads.
func RefreshSnapshot(ctx context.Context, store *memory.MemoryStore, tokenBudget int) error {
	if store.ReadOnly() {
		return nil
	}
	if tokenBudget == 0 {
		tokenBudget = memory.WakeupBudget
	}
	pack, err := store.WakeupPack(ctx, memory.WakeupOpts{TokenBudget: tokenBudget})
	if err != nil {
		return err
	}
	cfg := store.Config()
	return spool.WriteSnapshot(cfg.Path, cfg.Collection, pack.Text)
}

// KeepSnapshot refreshes the snapshot when a change to the store calls for it:
// a pinned memory changed, or the snapshot may repeat text that was since
// deleted, replaced or reworded. Call it after every operation that may write.
func KeepSnapshot(ctx context.Context, store *memory.MemoryStore, tokenBudget func() int) error {
	if store.ReadOnly() {
		return nil
	}
	pinned, retracted := store.TakePinnedChanged(), store.TakeRetracted()
	if !pinned && !retracted {
		return nil
	}
	cfg := store.Config()
	if !pinned {
		// Nobody reads a snapshot here, so there is nothing to correct.
		if _, err := os.Stat(spool.WakeupPath(cfg.Path, cfg.Collection)); err != nil {
			return nil
		}
	}
	// The change is made; a caller who left must not leave the old text behind.
	err := RefreshSnapshot(context.WithoutCancel(ctx), store, tokenBudget())
	if err != nil {
		// No snapshot is better than one that repeats what was deleted.
		err = errors.Join(err, spool.WriteSnapshot(cfg.Path, cfg.Collection, ""))
	}
	return err
}

// stamp tells whether a file changed.
type stamp struct {
	size int64
	mod  time.Time
}

func stampOf(path string) stamp {
	info, err := os.Stat(path)
	if err != nil {
		return stamp{}
	}
	return stamp{info.Size(), info.ModTime()}
}

// finish removes a job that is done. While it was running it stood in the way
// of an equal one (see spool.Enqueue), so a transcript that has grown since it
// was read (was) stays queued, or is queued again.
func finish(store *memory.MemoryStore, job *spool.Job, was stamp) (removed bool, err error) {
	var p spool.TranscriptPayload
	if job.Kind != spool.KindTranscript || job.DedupeKey == "" || job.Decode(&p) != nil {
		return true, job.Remove()
	}
	if stampOf(p.Path) != was {
		return false, nil
	}
	if err := job.Remove(); err != nil {
		return false, err
	}
	// From here on a hook can queue it; before, it could not.
	if now := stampOf(p.Path); now != was && now != (stamp{}) {
		cfg := store.Config()
		_, err = spool.Enqueue(cfg.Path, cfg.Collection, job.Kind, job.Payload, job.DedupeKey)
	}
	return true, err
}

func runJob(ctx context.Context, store *memory.MemoryStore, job *spool.Job, maxChunks int, res *Result) (done bool, err error) {
	switch job.Kind {
	case spool.KindWakeupRefresh:
		return true, nil
	case spool.KindCheckpoint:
		var p spool.CheckpointPayload
		if err := job.Decode(&p); err != nil {
			return false, err
		}
		topic := ""
		if p.Topic != nil {
			topic = *p.Topic
		}
		importance := float32(hookImportance)
		defer store.AsActor("hook")()
		_, _, err := store.DiaryWrite(ctx, memory.DiaryEntry{Agent: p.Agent, Entry: p.Entry,
			Topic: topic, Project: p.Project, Importance: &importance,
			Trust: memory.TrustReported, IdempotencyKey: p.IdempotencyKey})
		return err == nil, err
	case spool.KindTranscript:
		var p spool.TranscriptPayload
		if err := job.Decode(&p); err != nil {
			return false, err
		}
		if p.Path == "" {
			return false, errors.New("the job names no transcript")
		}
		data, err := os.ReadFile(p.Path)
		if err != nil {
			return false, err
		}
		t, err := transcripts.NormalizeTranscript(data, p.FormatHint)
		if err != nil {
			return false, err
		}
		var opts memory.IngestCommon
		if maxChunks > 0 {
			opts.MaxChunks = &maxChunks
		}
		r, err := store.IngestTranscript(ctx, t, opts)
		if err != nil {
			return false, err
		}
		res.ChunksIngested += r.Added
		return r.Complete, nil
	}
	return false, fmt.Errorf("unknown job kind %q", job.Kind)
}

// Drain makes one pass over the queue, oldest job first. It never waits: when
// another process is draining, it returns Skipped.
func Drain(ctx context.Context, store *memory.MemoryStore, o Options) (Result, error) {
	res := Result{Errors: []string{}}
	cfg := store.Config()
	if store.ReadOnly() {
		res.Skipped = true
		return res, nil
	}
	if _, err := os.Stat(spool.Dir(cfg.Path, cfg.Collection)); err != nil {
		if os.IsNotExist(err) {
			err = nil
		}
		return res, err
	}
	lock := o.StoreLock
	if lock == nil {
		lock = noLock{}
	}
	lockFile := spool.DrainLock(cfg.Path, cfg.Collection)
	release, held, err := sidecar.TryLock(lockFile)
	if err != nil {
		return res, err
	}
	if !held {
		res.Skipped = true
		return res, nil
	}
	defer release()
	jobs, err := spool.Pending(cfg.Path, cfg.Collection)
	if err != nil {
		return res, err
	}
	started := time.Now()
	for _, job := range jobs {
		if o.Kinds != nil && !slices.Contains(o.Kinds, job.Kind) {
			continue
		}
		if ctx.Err() != nil || (o.MaxJobs > 0 && res.Processed >= o.MaxJobs) ||
			(o.Deadline > 0 && time.Since(started) >= o.Deadline) {
			break
		}
		left := 0
		if o.MaxChunks > 0 {
			left = o.MaxChunks - res.ChunksIngested
			if left <= 0 && job.Kind == spool.KindTranscript {
				continue
			}
		}
		var was stamp
		var p spool.TranscriptPayload
		if job.Kind == spool.KindTranscript && job.Decode(&p) == nil {
			was = stampOf(p.Path)
		}
		lock.Lock()
		done, err := runJob(ctx, store, job, left, &res)
		lock.Unlock()
		if err != nil {
			var mismatch *memory.EmbedderMismatchError
			// An embedder that is down fails every job alike. One that still
			// answers a probe has a problem with this job's text.
			down := errors.Is(err, memory.ErrEmbedderFailed) && store.ProbeEmbedding(ctx)["ok"] != true
			if errors.As(err, &mismatch) || down || ctx.Err() != nil {
				// The store's problem, not the job's: keep the queue intact.
				res.Errors = append(res.Errors, err.Error())
				break
			}
			log.Printf("ai-houkai: spool job %s failed: %v", job.Path, err)
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", job.Kind, err))
			gaveUp, rerr := spool.RecordFailure(job, err.Error())
			if rerr != nil {
				return res, rerr
			}
			if gaveUp {
				res.Failed++
			}
			continue
		}
		if done {
			removed, err := finish(store, job, was)
			if err != nil {
				return res, err
			}
			if removed {
				res.Processed++
			}
		}
	}
	now := time.Now()
	_ = os.Chtimes(lockFile, now, now)
	if res.Processed > 0 {
		lock.Lock()
		err = RefreshSnapshot(ctx, store, o.TokenBudget)
		lock.Unlock()
	}
	st, serr := spool.GetStatus(cfg.Path, cfg.Collection)
	res.Remaining = st.Pending
	return res, errors.Join(err, serr)
}

// Service is presence and background draining for a long-lived server.
type Service struct {
	store    *memory.MemoryStore
	lock     sync.Locker
	budget   int
	presence *spool.Presence
	cancel   context.CancelFunc
	done     chan struct{}
	once     sync.Once
}

// Start announces the server and drains the queue in the background. lock is
// the one the server holds around its own use of the store; interval is in
// seconds.
func Start(store *memory.MemoryStore, lock sync.Locker, interval float64, tokenBudget int) *Service {
	cfg := store.Config()
	s := &Service{store: store, lock: lock, budget: tokenBudget, done: make(chan struct{})}
	var err error
	if s.presence, err = spool.HoldPresence(cfg.Path, cfg.Collection); err != nil {
		log.Printf("ai-houkai: cannot announce this server to client hooks: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	if store.ReadOnly() || !spool.AutoDrain {
		close(s.done)
		return s
	}
	go s.loop(ctx, time.Duration(max(interval, 1)*float64(time.Second)))
	return s
}

func (s *Service) loop(ctx context.Context, interval time.Duration) {
	defer close(s.done)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	// Checked at once, then on the interval: a job may have been waiting since
	// before this server started.
	for {
		cfg := s.store.Config()
		if waiting, err := spool.HasPending(cfg.Path, cfg.Collection); err == nil && waiting {
			if _, err := Drain(ctx, s.store, Options{MaxJobs: passJobs, MaxChunks: passChunks,
				StoreLock: s.lock, TokenBudget: s.budget}); err != nil {
				log.Printf("ai-houkai: spool drain failed: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Close stops, files waiting checkpoints within a few seconds, and leaves.
func (s *Service) Close() {
	s.once.Do(func() {
		s.cancel()
		select {
		case <-s.done:
			if !s.store.ReadOnly() {
				ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
				defer cancel()
				if _, err := Drain(ctx, s.store, Options{Kinds: []string{spool.KindCheckpoint},
					Deadline: shutdownWait, StoreLock: s.lock, TokenBudget: s.budget}); err != nil {
					log.Printf("ai-houkai: spool drain at shutdown failed: %v", err) // the jobs stay queued
				}
			}
		case <-time.After(shutdownWait):
		}
		if s.presence != nil {
			_ = s.presence.Close()
		}
	})
}
