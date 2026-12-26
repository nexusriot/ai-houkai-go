//go:build !unix

package maintenance

import (
	"os"
	"os/exec"
)

// Without flock(2) there is no lock between processes here: two tickers or
// two daemons on one store are not kept apart on this platform, and whether a
// daemon runs is read from the pid file alone (a documented limitation, as
// for the trash and store locks).

func flock(*os.File, bool) (busy bool, err error) { return false, nil }

func funlock(*os.File) {}

// heldByAnother: a daemon empties its pid file when it stops, so a number in
// it that names a process is taken for a running daemon.
func heldByAnother(_ *os.File, path string) bool {
	pid := ReadPid(path)
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = proc.Release()
	return true
}

// terminate stops the process; there is no signal to ask with.
func terminate(proc *os.Process) error { return proc.Kill() }

func detach(*exec.Cmd) {}
