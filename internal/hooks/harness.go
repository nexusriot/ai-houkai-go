package hooks

import (
	"maps"
	"slices"
)

// payloadFields is what a host calls the fields of a hook payload.
type payloadFields struct{ sessionID, transcript, cwd, reentered string }

var harnesses = map[string]payloadFields{
	"claude-code": {
		sessionID:  "session_id",
		transcript: "transcript_path",
		cwd:        "cwd",
		reentered:  "stop_hook_active",
	},
}

// Harnesses lists the hosts whose payloads are understood.
func Harnesses() []string { return slices.Sorted(maps.Keys(harnesses)) }

// Input is a hook payload with the host's naming removed.
type Input struct {
	Harness    string
	SessionID  string
	Transcript string
	CWD        string
	Reentered  bool // the host is already running because of this hook
}

// parseInput reads payload; a field of the wrong type counts as absent.
func parseInput(harness string, payload map[string]any) Input {
	names := harnesses[harness]
	in := Input{Harness: harness}
	in.SessionID, _ = payload[names.sessionID].(string)
	in.Transcript, _ = payload[names.transcript].(string)
	in.CWD, _ = payload[names.cwd].(string)
	in.Reentered, _ = payload[names.reentered].(bool)
	return in
}
