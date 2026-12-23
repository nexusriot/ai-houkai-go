//go:build !unix

package sidecar

func flockFile(string, bool) (func(), bool, error) { return func() {}, true, nil }

// PidAlive cannot tell here, and assumes the process runs.
func PidAlive(int) bool { return true }
