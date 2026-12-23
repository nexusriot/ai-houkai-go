package hooks

import (
	"os"
	"os/exec"
	"path/filepath"
)

// drainWait is how many seconds the drain waits for a server to exit.
const drainWait = "10"

// cliCommand is the houkai binary beside this one, or the one on PATH. A
// client may run the hook through a symlink, so its target's directory counts
// too.
func cliCommand() string {
	exe, err := os.Executable()
	if err != nil {
		return "houkai"
	}
	name := "houkai" + filepath.Ext(exe)
	dirs := []string{filepath.Dir(exe)}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		dirs = append(dirs, filepath.Dir(real))
	}
	for _, dir := range dirs {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return name
}

// drainCommand files the queue in the background.
func drainCommand(storePath, collection string) *exec.Cmd {
	return exec.Command(cliCommand(), "--store", storePath, "--collection", collection,
		"spool", "drain", "--wait", drainWait)
}

// SpawnDrain starts a background drain that outlives the hook.
func SpawnDrain(storePath, collection string) error {
	cmd := drainCommand(storePath, collection)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
