package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/decay"
	"github.com/nexusriot/ai-houkai-go/internal/drain"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	reflectpkg "github.com/nexusriot/ai-houkai-go/internal/reflect"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
)

// Config controls a maintenance tick (used by the CLI tick/run commands and
// the MCP maintenance_tick tool).
type Config struct {
	Interval  time.Duration // cadence of the foreground `maintenance run` loop
	DecayRate float32
	MinScore  float32
	// ProtectTypes are never pruned by the decay job. Without this the tick
	// defaulted to decay's built-in ["procedural"], silently ignoring the
	// user's configured protect_types and deleting memories they meant to keep.
	ProtectTypes []memory.MemoryType
	Reflect      bool                       // run the reflection job at all
	Consolidate  reflectpkg.ConsolidateMode // what happens to reflected sources ("" = none)

	// DecayEvery / ReflectEvery gate the jobs on a schedule: a job only runs
	// when at least this many seconds have passed since its last recorded run
	// in the state file (mirrors Python's MaintenanceScheduler). 0 = no gate
	// (run on every tick); < 0 = job disabled. With an empty state path there
	// is no history, so a non-disabled job is always due.
	DecayEvery   float64
	ReflectEvery float64
	// PurgeEvery gates the TTL-purge job on the same schedule semantics.
	PurgeEvery float64

	// TrashTTLDays drops trashed memories deleted more than this many days ago,
	// on the same tick as the TTL purge. Without it a "recoverable delete" is
	// really a permanent archive and the trash file grows forever — decay
	// pruning routes there too. 0 disables retention, and is not read as
	// "purge everything".
	TrashTTLDays float64

	// FrequencyWeight > 0 makes frequently-recalled memories resist decay
	// (forwarded to decay.Engine; 0 = recency-only, the default).
	FrequencyWeight float32
	// UtilityWeight > 0 makes feedback on a memory count in decay (forwarded
	// to decay.Engine; 0 = ignored, the default).
	UtilityWeight float32

	// Summarizer is forwarded to the reflection engine (e.g. from
	// reflect.BuildSummarizer("ollama:llama3.1")). Nil → the built-in
	// extractive summarizer.
	Summarizer reflectpkg.Summarizer

	// WakeupTokenBudget is the size of the start-of-session snapshot rewritten
	// at the end of a tick; 0 = the default.
	WakeupTokenBudget int
	// AutolinkApply links memories that share names whenever reflection runs.
	// Off by default: the links are otherwise only proposed, for review.
	AutolinkApply bool

	// LinksReindex indexes incoming links once, on the first tick that finds
	// a collection without the index.
	LinksReindex bool

	// BackupEvery backs up the whole store when at least this many seconds
	// have passed since the last scheduled backup; <= 0 = never. BackupKeep
	// is how many scheduled backups of this store stay in BackupDir (default
	// 7, and memory.DefaultBackupDir); those a person made are never deleted.
	BackupEvery float64
	BackupKeep  int
	BackupDir   string
}

// State is the persisted maintenance state, shared between the daemon,
// cron ticks, the MCP maintenance_tick tool, and `maintenance status`.
type State struct {
	LastDecayAt    float64 `json:"last_decay_at"`
	LastReflectAt  float64 `json:"last_reflect_at"`
	LastPurgeAt    float64 `json:"last_purge_at"`
	TotalDecayed   int     `json:"total_decayed"`
	TotalReflected int     `json:"total_reflected"`
	TotalPurged    int     `json:"total_purged"`
	// TotalTrashPurged is cumulative trashed memories dropped past retention.
	TotalTrashPurged int `json:"total_trash_purged"`
	// LastBackupAt is when the store was last backed up on a schedule.
	LastBackupAt float64 `json:"last_backup_at"`
}

// LoadState reads the state file (a zero State if it is missing/unreadable).
func LoadState(path string) State {
	var s State
	data, err := os.ReadFile(path)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(data, &s)
	return s
}

// Save writes the state file in one step: a half-written one would read as "no
// job ever ran" and make every job due at once.
func (s State) Save(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// TickResult summarises one maintenance tick. RanDecay/RanReflect report
// whether each job was due (a gated-out job leaves them false).
type TickResult struct {
	RanDecay   bool
	RanReflect bool
	RanPurge   bool
	Pruned     int
	Reflected  int
	Purged     int
	// TrashPurged counts trashed memories dropped past TrashTTLDays.
	TrashPurged int

	// The hook queue is emptied on every tick, so it has no Ran flag. Neither
	// it nor auto-linking fails the tick.
	SpoolProcessed int
	SpoolRemaining int
	SpoolErr       error
	Autolinked     int
	AutolinkErr    error

	// LinksIndexed is the links found when the index of incoming links was
	// built; nil when it was not built on this tick.
	LinksIndexed *int
	LinksErr     error
	// Evicted is what went to get back under a cap that was lowered.
	Evicted  int
	QuotaErr error

	// RanBackup: a scheduled backup was due. BackupPath is where it was
	// written, "" when a recent enough one was found.
	RanBackup  bool
	BackupPath string
	BackupErr  error

	Err error
}

// lockState takes an exclusive cross-process flock guarding the
// load→run→save tick cycle (mirrors Python's _state_lock). The daemon loop, a
// cron `houkai maintenance tick`, and the MCP maintenance_tick tool may all
// target the same state file; without the lock two concurrent tickers could
// both observe a job as due (double run) and the later save would clobber the
// earlier one's timestamps. Returns an unlock func.
func lockState(statePath string) (func(), error) {
	ext := filepath.Ext(statePath)
	lockPath := strings.TrimSuffix(statePath, ext) + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	if _, err := flock(f, true); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		funlock(f)
		_ = f.Close()
	}, nil
}

// Tick runs one synchronous maintenance pass (prune + optional reflect),
// updating the state at `statePath` (empty = skip persistence and schedule
// gating). `nowUnix` is the current time in Unix seconds (passed in so
// callers control the clock). The whole read-modify-write cycle holds an
// exclusive flock on <state>.lock so concurrent tickers serialise instead of
// double-running jobs.
func Tick(ctx context.Context, store decay.Storable, reflStore reflectpkg.Storable, cfg Config, statePath string, nowUnix float64) TickResult {
	if statePath != "" {
		unlock, err := lockState(statePath)
		if err != nil {
			return TickResult{Err: err}
		}
		defer unlock()
	}
	return tickLocked(ctx, store, reflStore, cfg, statePath, nowUnix)
}

// jobDue reports whether a job gated by `every` should run given its last
// recorded run. every < 0 disables the job; 0 = every tick; lastAt 0 = never
// ran → immediately due (mirrors Python's next_run_at).
func jobDue(lastAt, every, nowUnix float64) bool {
	if every < 0 {
		return false
	}
	if lastAt == 0 {
		return true
	}
	return nowUnix >= lastAt+every
}

func tickLocked(ctx context.Context, store decay.Storable, reflStore reflectpkg.Storable, cfg Config, statePath string, nowUnix float64) TickResult {
	var res TickResult
	var st State
	if statePath != "" {
		st = LoadState(statePath)
	}
	full, _ := store.(*memory.MemoryStore)
	if full != nil {
		// First, so a decay or reflection run sees what the hooks saved.
		drainSpool(ctx, full, cfg, &res)
		indexLinks(ctx, full, cfg, &res)
		// Before anything below deletes what a backup should still hold.
		backupStore(ctx, full, cfg, &st, &res, nowUnix)
	}

	if jobDue(st.LastDecayAt, cfg.DecayEvery, nowUnix) {
		res.RanDecay = true
		de := decay.New(store, cfg.DecayRate, cfg.MinScore, cfg.ProtectTypes, cfg.FrequencyWeight)
		de.UtilityWeight = cfg.UtilityWeight
		pruned, err := de.Prune(ctx, false)
		if err != nil {
			// One failing job must not prevent the other from running
			// (mirrors Python's per-job try/except).
			res.Err = errors.Join(res.Err, err)
		} else {
			res.Pruned = len(pruned)
			st.LastDecayAt = nowUnix
			st.TotalDecayed += res.Pruned
		}
	}

	if cfg.Reflect && jobDue(st.LastReflectAt, cfg.ReflectEvery, nowUnix) {
		res.RanReflect = true
		re := reflectpkg.New(reflStore, 0, 0, cfg.Summarizer)
		mode := cfg.Consolidate
		if mode == "" {
			mode = reflectpkg.ConsolidateNone
		}
		created, err := re.Reflect(ctx, false, mode)
		if err != nil {
			res.Err = errors.Join(res.Err, err)
		} else {
			res.Reflected = len(created)
			// The schedule gates the WORK, not the writes — last_reflect_at
			// is stamped whenever the job ran (Python does the same even for
			// dry-run reflection).
			st.LastReflectAt = nowUnix
			st.TotalReflected += res.Reflected
		}
		if cfg.AutolinkApply && full != nil {
			plan, err := full.PlanAutolinks(ctx, memory.AutolinkMaxLinks, memory.AutolinkMaxPerMemory)
			if err == nil {
				res.Autolinked, _, err = full.ApplyAutolinks(ctx, plan, false)
			}
			res.AutolinkErr = err
		}
	}

	// TTL purge. The tick's store is the decay.Storable interface, which lacks
	// PurgeExpired; type-assert to reach it (mirrors decay's actorScoped probe).
	// A store without the method silently skips the job.
	if px, ok := store.(expirable); ok && jobDue(st.LastPurgeAt, cfg.PurgeEvery, nowUnix) {
		res.RanPurge = true
		purged, err := px.PurgeExpired(ctx, nowUnix, false)
		if err != nil {
			res.Err = errors.Join(res.Err, err)
		} else {
			res.Purged = len(purged)
			st.LastPurgeAt = nowUnix
			st.TotalPurged += res.Purged
			if tb, ok := store.(trashRetainer); ok && cfg.TrashTTLDays > 0 {
				dropped, terr := tb.TrashPurgeExpired(cfg.TrashTTLDays, nowUnix)
				if terr != nil {
					res.Err = errors.Join(res.Err, terr)
				} else {
					res.TrashPurged = dropped
					st.TotalTrashPurged += dropped
				}
			}
		}
	}

	if full != nil {
		keepQuota(ctx, full, &res)
	}
	if statePath != "" {
		if err := st.Save(statePath); err != nil {
			// Unsaved, every job runs again on every tick.
			res.Err = errors.Join(res.Err, fmt.Errorf("save maintenance state: %w", err))
		}
	}
	if full != nil {
		if err := drain.RefreshSnapshot(ctx, full, cfg.WakeupTokenBudget); err != nil {
			log.Printf("ai-houkai: wake-up snapshot failed: %v", err)
		}
	}
	return res
}

func drainSpool(ctx context.Context, store *memory.MemoryStore, cfg Config, res *TickResult) {
	done, err := drain.Drain(ctx, store, drain.Options{TokenBudget: cfg.WakeupTokenBudget})
	res.SpoolProcessed, res.SpoolRemaining = done.Processed, done.Remaining
	if len(done.Errors) > 0 {
		err = errors.Join(err, errors.New(strings.Join(done.Errors, "; ")))
	}
	sc := store.Config()
	_, perr := spool.PruneFailed(sc.Path, sc.Collection, time.Now())
	res.SpoolErr = errors.Join(err, perr)
}

// indexLinks builds the index of incoming links for a collection that has
// none, once: after that every write keeps it.
func indexLinks(ctx context.Context, store *memory.MemoryStore, cfg Config, res *TickResult) {
	// The index is the collection's: a store bound to a scope cannot build it.
	if !cfg.LinksReindex || store.ReadOnly() || !store.ScopeOf().IsZero() {
		return
	}
	status, err := store.LinksStatus(ctx)
	if err == nil && status["indexed"] == false {
		var report memory.LinkIndexReport
		if report, err = store.LinksReindex(ctx, false); err == nil {
			res.LinksIndexed = &report.Edges
		}
	}
	if err != nil {
		res.LinksErr = err
		log.Printf("ai-houkai: indexing links failed: %v", err)
	}
}

// backupStore backs up the whole store when the schedule says so, and keeps
// the newest BackupKeep of the backups made this way.
func backupStore(ctx context.Context, store *memory.MemoryStore, cfg Config, st *State, res *TickResult, nowUnix float64) {
	if cfg.BackupEvery <= 0 || !jobDue(st.LastBackupAt, cfg.BackupEvery, nowUnix) {
		return
	}
	res.RanBackup = true
	dir, keep := cfg.BackupDir, cfg.BackupKeep
	if dir == "" {
		dir = memory.DefaultBackupDir
	}
	if keep < 1 {
		keep = 7
	}
	path := store.Config().Path
	// Each collection has a schedule of its own, and a backup holds all of
	// them: the first to be due makes it.
	mine := memory.StoreID(path)
	for _, b := range memory.ListBackups(dir) {
		if age := nowUnix - b.CreatedAt; b.State == "ok" && b.Auto && b.StoreID == mine && age >= 0 && age < cfg.BackupEvery {
			st.LastBackupAt = b.CreatedAt
			return
		}
	}
	made, err := store.Backup(ctx, dir, memory.BackupOpts{Auto: true})
	if err == nil {
		res.BackupPath, st.LastBackupAt = made.Path, nowUnix
		_, err = memory.PruneBackups(dir, path, keep, true)
	}
	if err != nil {
		res.BackupErr = err
		log.Printf("ai-houkai: backup failed: %v", err)
	}
}

// keepQuota evicts down to a cap that was lowered since: writes keep to the
// cap themselves.
func keepQuota(ctx context.Context, store *memory.MemoryStore, res *TickResult) {
	quota, err := store.QuotaStatus(ctx)
	if err == nil && quota != nil && quota["policy"] != "reject" && quota["used"].(int) > quota["max"].(int) {
		var gone []memory.Eviction
		gone, err = store.Evict(ctx, nil)
		res.Evicted = len(gone)
	}
	if err != nil {
		res.QuotaErr = err
		log.Printf("ai-houkai: eviction failed: %v", err)
	}
}

// expirable is the optional store capability the purge job needs; the concrete
// *memory.MemoryStore satisfies it, while a bare decay.Storable fake does not.
type expirable interface {
	PurgeExpired(ctx context.Context, now float64, dryRun bool) ([]memory.Memory, error)
}

// trashRetainer is the trash-retention capability the purge job needs; same
// optional-capability treatment as expirable.
type trashRetainer interface {
	TrashPurgeExpired(ttlDays float64, now float64) (int, error)
}

// ReadPid returns the pid recorded in path (0 if absent/unparseable).
func ReadPid(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

// A daemon holds an exclusive flock on its pid file for as long as it lives.
// The number in the file alone proves nothing: after a crash or a reboot it can
// belong to any process, which `stop` would then kill.

// ErrRunning: another daemon serves this store and collection.
var ErrRunning = errors.New("a maintenance daemon is already running")

// HoldPid records this process in the pid file and keeps it locked until the
// returned func is called; ErrRunning when another process has it.
func HoldPid(path string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if busy, err := flock(f, false); busy || err != nil {
		_ = f.Close()
		if busy {
			return nil, fmt.Errorf("%w (pid %d)", ErrRunning, ReadPid(path))
		}
		return nil, err
	}
	if err := f.Truncate(0); err == nil {
		_, err = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		// Emptied, not removed: a starting daemon may already have it open.
		_ = f.Truncate(0)
		_ = f.Close()
	}, nil
}

// RemovePid deletes the pidfile (best-effort).
func RemovePid(path string) { _ = os.Remove(path) }

// IsAlive reports whether a daemon holds the pid file at path.
func IsAlive(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	return heldByAnother(f, path)
}

// StopDaemon sends SIGTERM to the daemon holding the pid file at path. Returns
// true if a signal was sent.
func StopDaemon(path string) bool {
	pid := ReadPid(path)
	if pid <= 0 || !IsAlive(path) {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return terminate(proc) == nil
}

// startTimeout bounds the wait for a new daemon to open its store.
const startTimeout = 15 * time.Second

// SpawnDetached launches `houkai maintenance run` as a detached background
// process with its output in logPath, and waits until it holds pidPath. Returns
// the child pid.
func SpawnDetached(exe, storePath, collection, logPath, pidPath string) (int, error) {
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	// The child inherits its own descriptor.
	defer logFile.Close()
	args := []string{"--store", storePath, "--collection", collection, "maintenance", "run"}
	cmd := exec.Command(exe, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detach(cmd) // into its own session
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(startTimeout)
	for !IsAlive(pidPath) || ReadPid(pidPath) != pid {
		select {
		case err := <-exited:
			return pid, fmt.Errorf("the daemon exited at once (%v); see %s", err, logPath)
		case <-deadline:
			return pid, fmt.Errorf("the daemon (pid %d) has not started after %s; see %s", pid, startTimeout, logPath)
		case <-time.After(20 * time.Millisecond):
		}
	}
	return pid, nil
}
