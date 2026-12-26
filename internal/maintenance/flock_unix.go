//go:build unix

package maintenance

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// flock takes an exclusive lock on f, waiting for it unless wait is false;
// busy says that another process holds it and the call did not wait.
func flock(f *os.File, wait bool) (busy bool, err error) {
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	err = syscall.Flock(int(f.Fd()), how)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

func funlock(f *os.File) { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }

// heldByAnother reports whether another process holds the lock on f.
func heldByAnother(f *os.File, _ string) bool {
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// terminate asks the process to stop.
func terminate(proc *os.Process) error { return proc.Signal(syscall.SIGTERM) }

// detach puts the command into a session of its own.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
