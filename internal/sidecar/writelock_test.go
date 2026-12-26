package sidecar

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustLock(t *testing.T, path string, shared bool, timeout time.Duration) (func(), bool) {
	t.Helper()
	release, ok, err := WriteLock(path, shared, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return release, ok
}

func TestWriteLockSharedHoldersDoNotExcludeEachOther(t *testing.T) {
	path := filepath.Join(t.TempDir(), "write.x.lock")
	a, ok := mustLock(t, path, true, time.Second)
	if !ok {
		t.Fatal("first shared holder refused")
	}
	defer a()
	b, ok := mustLock(t, path, true, time.Second)
	if !ok {
		t.Fatal("a second shared holder was kept out")
	}
	b()
}

func TestWriteLockExclusiveTimesOutAgainstAWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "write.x.lock")
	writer, _ := mustLock(t, path, true, -1)
	if _, ok := mustLock(t, path, false, 50*time.Millisecond); ok {
		t.Fatal("got the lock alone while a writer held it")
	}
	// A failed attempt leaves nothing behind: writers still get in.
	other, ok := mustLock(t, path, true, time.Second)
	if !ok {
		t.Fatal("a timed-out exclusive attempt kept writers out")
	}
	other()
	writer()
	alone, ok := mustLock(t, path, false, 50*time.Millisecond)
	if !ok {
		t.Fatal("not got once the writer was done")
	}
	if _, ok := mustLock(t, path, true, 50*time.Millisecond); ok {
		t.Fatal("a writer got in beside an exclusive holder")
	}
	alone()
}

func TestWriteLockUsesTwoFilesBesideTheStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "write.abc.lock")
	release, _ := mustLock(t, path, true, -1)
	release()
	for _, name := range []string{"write.abc.lock", "write.abc.gate.lock"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	store := filepath.Join(dir, "store")
	if got := WriteLockPath(store, "docs"); got != filepath.Join(dir, "write."+StoreKey(store, "docs")+".lock") {
		t.Errorf("WriteLockPath = %s", got)
	}
}

func TestWriteLockAStreamOfWritersDoesNotStarveABackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "write.x.lock")
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				release, _, err := WriteLock(path, true, -1)
				if err != nil {
					return
				}
				time.Sleep(5 * time.Millisecond)
				release()
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	release, ok := mustLock(t, path, false, 5*time.Second)
	stop.Store(true)
	if ok {
		release()
	}
	wg.Wait()
	if !ok {
		t.Fatal("writers that never stop kept the exclusive holder out")
	}
}

// TestWriteLockHelper is the other process of the test below.
func TestWriteLockHelper(t *testing.T) {
	path := os.Getenv("AI_HOUKAI_TEST_WRITE_LOCK")
	if path == "" {
		t.Skip("helper of TestWriteLockExcludesOtherProcesses")
	}
	release, ok, err := WriteLock(path, false, 50*time.Millisecond)
	if ok {
		release()
	}
	fmt.Printf("got=%v err=%v\n", ok, err)
}

func TestWriteLockExcludesOtherProcesses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no flock")
	}
	path := filepath.Join(t.TempDir(), "write.x.lock")
	attempt := func() string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWriteLockHelper$", "-test.v")
		cmd.Env = append(os.Environ(), "AI_HOUKAI_TEST_WRITE_LOCK="+path)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return string(out)
	}
	release, _ := mustLock(t, path, true, -1)
	if out := attempt(); !strings.Contains(out, "got=false err=<nil>") {
		t.Errorf("another process got the lock alone beside a writer:\n%s", out)
	}
	release()
	if out := attempt(); !strings.Contains(out, "got=true") {
		t.Errorf("another process could not get a free lock:\n%s", out)
	}
}
