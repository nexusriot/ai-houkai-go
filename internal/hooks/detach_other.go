//go:build !unix

package hooks

import "os/exec"

func detach(*exec.Cmd) {}
