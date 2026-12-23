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
	"syscall"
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
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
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
	}

	if jobDue(st.LastDecayAt, cfg.DecayEvery, nowUnix) {
		res.RanDecay = true
		de := decay.New(store, cfg.DecayRate, cfg.MinScore, cfg.ProtectTypes, cfg.FrequencyWeight)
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
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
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
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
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
	return proc.Signal(syscall.SIGTERM) == nil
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // detach into its own session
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
