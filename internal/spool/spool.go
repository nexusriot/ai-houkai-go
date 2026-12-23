// Package spool is a write-behind queue of small job files.
//
// A client hook runs on every assistant turn, in a process that must start in
// milliseconds and must not open a store that a server has open. So it only
// drops a job file here; whichever process owns the store files it later.
//
// Two flock targets sit beside the jobs, both released by the kernel when
// their holder dies, so nothing is ever left locked:
//
//   - drain.lock: exclusive, held for one drain pass.
//   - presence.lock: shared, held by every long-lived server for its lifetime.
package spool

import (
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
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// Env names the variable that moves the queue directory.
const Env = "AI_HOUKAI_SPOOL"

// Job kinds.
const (
	KindCheckpoint    = "checkpoint"
	KindTranscript    = "transcript"
	KindWakeupRefresh = "wakeup_refresh"
)

// Kinds lists every kind Enqueue accepts.
var Kinds = []string{KindCheckpoint, KindTranscript, KindWakeupRefresh}

const (
	// MaxAttempts is how often a job may fail before it is set aside.
	MaxAttempts = 3
	// FailedTTL is how long a job set aside is kept.
	FailedTTL = 30 * 24 * time.Hour

	noKey = "0000000000000000"
)

// CheckpointPayload is the payload of a KindCheckpoint job: one diary entry.
type CheckpointPayload struct {
	Agent          string  `json:"agent"`
	SessionID      string  `json:"session_id"`
	Project        string  `json:"project"`
	Entry          string  `json:"entry"`
	Topic          *string `json:"topic"`
	IdempotencyKey string  `json:"idempotency_key"`
}

// TranscriptPayload is the payload of a KindTranscript job: a file to ingest.
type TranscriptPayload struct {
	Path       string `json:"path"`
	FormatHint string `json:"format_hint"`
	SessionID  string `json:"session_id"`
	Project    string `json:"project"`
}

// Job is one queued job file.
type Job struct {
	Path      string
	Kind      string
	Payload   json.RawMessage // a JSON object
	CreatedAt float64         // epoch seconds
	Attempts  int
	DedupeKey string // "" when it has none
	Error     string // why the last attempt failed

	raw map[string]json.RawMessage // the whole file, so rewriting loses nothing
}

// Decode reads the payload into v, e.g. a *CheckpointPayload.
func (j *Job) Decode(v any) error { return json.Unmarshal(j.Payload, v) }

// Remove deletes the job file; one already gone is fine.
func (j *Job) Remove() error { return removeIfPresent(j.Path) }

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Root is the directory holding every store's queue.
func Root() string {
	root := os.Getenv(Env)
	if root == "" {
		root = "~/.ai_houkai/spool"
	}
	return sidecar.ExpandUser(root)
}

// Dir is the queue of one collection in one store.
func Dir(storePath, collection string) string {
	return filepath.Join(Root(), sidecar.StoreKey(storePath, collection))
}

// DrainLock is the file to hold exclusively while draining. Its modification
// time says when the last pass ended.
func DrainLock(storePath, collection string) string {
	return filepath.Join(Dir(storePath, collection), "drain.lock")
}

func presenceLock(storePath, collection string) string {
	return filepath.Join(Dir(storePath, collection), "presence.lock")
}

func digest(dedupeKey string) string {
	if dedupeKey == "" {
		return noKey
	}
	sum := sha256.Sum256([]byte(dedupeKey))
	return hex.EncodeToString(sum[:])[:16]
}

// jobFiles lists the job file names in dir, oldest first.
func jobFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".json") && !strings.HasPrefix(n, ".") {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names, nil
}

// HasPending reports whether any job waits.
func HasPending(storePath, collection string) (bool, error) {
	names, err := jobFiles(filepath.Join(Dir(storePath, collection), "pending"))
	return len(names) > 0, err
}

// Enqueue queues a job and returns its path, or "" when one with dedupeKey
// already waits, which is read off the file names without opening any job. An
// empty dedupeKey never matches. The payload must encode as a JSON object.
func Enqueue(storePath, collection, kind string, payload any, dedupeKey string) (string, error) {
	if !slices.Contains(Kinds, kind) {
		return "", fmt.Errorf("kind must be one of: %s — got '%s'", strings.Join(Kinds, ", "), kind)
	}
	dir := filepath.Join(Dir(storePath, collection), "pending")
	sum := digest(dedupeKey)
	if dedupeKey != "" {
		names, err := jobFiles(dir)
		if err != nil {
			return "", err
		}
		for _, n := range names {
			if strings.HasSuffix(n, "-"+sum+".json") {
				return "", nil
			}
		}
	}
	var id [4]byte
	_, _ = rand.Read(id[:])
	now := time.Now()
	path := filepath.Join(dir, fmt.Sprintf("%020d-%x-%s.json", now.UnixNano(), id, sum))
	var key *string
	if dedupeKey != "" {
		key = &dedupeKey
	}
	return path, sidecar.WriteJSON(path, struct {
		V         int     `json:"v"`
		Kind      string  `json:"kind"`
		CreatedAt float64 `json:"created_at"`
		Attempts  int     `json:"attempts"`
		DedupeKey *string `json:"dedupe_key"`
		Payload   any     `json:"payload"`
	}{1, kind, seconds(now), 0, key, payload})
}

func seconds(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

// LoadJob returns the job at path; nil if it is gone, or unusable (then it is
// set aside where it is).
func LoadJob(path string) (*Job, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	job, ok := parseJob(data)
	if !ok {
		sidecar.Quarantine(path)
		return nil, nil
	}
	job.Path = path
	return job, nil
}

func parseJob(data []byte) (*Job, bool) {
	job := &Job{}
	var fields struct {
		Kind      *string                    `json:"kind"`
		Payload   map[string]json.RawMessage `json:"payload"`
		CreatedAt float64                    `json:"created_at"`
		Attempts  float64                    `json:"attempts"`
		DedupeKey string                     `json:"dedupe_key"`
		Error     string                     `json:"error"`
	}
	if !utf8.Valid(data) || json.Unmarshal(data, &job.raw) != nil ||
		json.Unmarshal(data, &fields) != nil || fields.Kind == nil || fields.Payload == nil {
		return nil, false
	}
	job.Kind, job.Payload = *fields.Kind, job.raw["payload"]
	job.CreatedAt, job.Attempts = fields.CreatedAt, int(fields.Attempts)
	job.DedupeKey, job.Error = fields.DedupeKey, fields.Error
	return job, true
}

func jobs(storePath, collection, state string) ([]*Job, error) {
	dir := filepath.Join(Dir(storePath, collection), state)
	names, err := jobFiles(dir)
	if err != nil {
		return nil, err
	}
	var out []*Job
	for _, name := range names {
		job, err := LoadJob(filepath.Join(dir, name))
		if err != nil {
			// One file that cannot be read must not hold up the others.
			log.Printf("ai-houkai: skipping spool job: %v", err)
			continue
		}
		if job != nil {
			out = append(out, job)
		}
	}
	return out, nil
}

// Pending returns the waiting jobs, oldest first.
func Pending(storePath, collection string) ([]*Job, error) {
	return jobs(storePath, collection, "pending")
}

// Failed returns the jobs given up on, oldest first.
func Failed(storePath, collection string) ([]*Job, error) {
	return jobs(storePath, collection, "failed")
}

// rewrite saves the job at path with some fields replaced.
func (j *Job) rewrite(path string, changes map[string]any) error {
	out := make(map[string]any, len(j.raw)+len(changes))
	for k, v := range j.raw {
		out[k] = v
	}
	for k, v := range changes {
		out[k] = v
	}
	return sidecar.WriteJSON(path, out)
}

// sibling is where the job file belongs in another state directory.
func (j *Job) sibling(state string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(j.Path)), state, filepath.Base(j.Path))
}

// RecordFailure counts a failed attempt; gaveUp when it was the last one and
// the job was set aside.
func RecordFailure(job *Job, reason string) (gaveUp bool, err error) {
	job.Attempts++
	changes := map[string]any{"attempts": job.Attempts, "error": reason}
	if job.Attempts < MaxAttempts {
		return false, job.rewrite(job.Path, changes)
	}
	if err := job.rewrite(job.sibling("failed"), changes); err != nil {
		return false, err
	}
	return true, job.Remove()
}

// RetryFailed queues every failed job again with a fresh count of attempts and
// returns how many there were.
func RetryFailed(storePath, collection string) (int, error) {
	failed, err := Failed(storePath, collection)
	if err != nil {
		return 0, err
	}
	for i, job := range failed {
		if err := job.rewrite(job.sibling("pending"), map[string]any{"attempts": 0}); err != nil {
			return i, err
		}
		if err := job.Remove(); err != nil {
			return i, err
		}
	}
	return len(failed), nil
}

// PruneFailed drops failed jobs past their retention at now and returns how
// many.
func PruneFailed(storePath, collection string, now time.Time) (int, error) {
	dir := filepath.Join(Dir(storePath, collection), "failed")
	names, err := jobFiles(dir)
	if err != nil {
		return 0, err
	}
	dropped := 0
	for _, name := range names {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err == nil {
			if !info.ModTime().Before(now.Add(-FailedTTL)) {
				continue
			}
			err = os.Remove(path)
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return dropped, err
		}
		dropped++
	}
	return dropped, nil
}

// Status is the queue length, the failures, and who is around to drain it.
type Status struct {
	Pending          int      `json:"pending"`
	Failed           int      `json:"failed"`
	ServerPresent    bool     `json:"server_present"`
	LastDrainAt      *float64 `json:"last_drain_at"`      // epoch seconds; nil if never
	OldestAgeSeconds *float64 `json:"oldest_age_seconds"` // nil when nothing waits
}

// GetStatus looks at the queue without opening any job.
func GetStatus(storePath, collection string) (Status, error) {
	var st Status
	base := Dir(storePath, collection)
	waiting, err := jobFiles(filepath.Join(base, "pending"))
	if err != nil {
		return st, err
	}
	failed, err := jobFiles(filepath.Join(base, "failed"))
	if err != nil {
		return st, err
	}
	st.Pending, st.Failed = len(waiting), len(failed)
	if len(waiting) > 0 {
		stamp, _, _ := strings.Cut(waiting[0], "-")
		if ns, err := strconv.ParseInt(stamp, 10, 64); err == nil {
			age := max(0, time.Since(time.Unix(0, ns)).Seconds())
			st.OldestAgeSeconds = &age
		}
	}
	info, err := os.Stat(DrainLock(storePath, collection))
	if err == nil {
		at := seconds(info.ModTime())
		st.LastDrainAt = &at
	} else if !errors.Is(err, fs.ErrNotExist) {
		return st, err
	}
	st.ServerPresent, err = ServerPresent(storePath, collection)
	return st, err
}
