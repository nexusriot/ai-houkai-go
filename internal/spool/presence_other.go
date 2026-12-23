//go:build !unix

package spool

// AutoDrain reports whether a queue may be drained unattended, which takes a
// lock that outlives no process.
const AutoDrain = false

// HoldPresence cannot announce anything here.
func HoldPresence(string, string) (*Presence, error) { return &Presence{}, nil }

// ServerPresent cannot tell here, and assumes there is none.
func ServerPresent(string, string) (bool, error) { return false, nil }
