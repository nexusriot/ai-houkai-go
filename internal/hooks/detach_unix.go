//go:build unix

package hooks

import (
	"os/exec"
	"syscall"
)

// detach gives cmd its own session, so ending the client's does not end it.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
