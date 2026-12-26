package hooks

import (
	"maps"
	"slices"
)

// cursorContextChars is the longest additional_context Cursor accepts: it
// drops a longer one instead of shortening it.
const cursorContextChars = 10_000

// payloadFields is what a host calls the fields of a hook payload; "" for a
// field it does not send.
type payloadFields struct{ sessionID, transcript, cwd, reentered, prompt string }

// harness is everything that differs between hosts. There are two kinds:
// Claude Code names a transcript file, and the user's messages are counted by
// reading it; Cursor and OpenCode say when a prompt is sent, and the runner
// keeps the count itself.
//
// testdata/hooks holds a payload per host event, with where it came from.
type harness struct {
	fields payloadFields
	// events maps the host's event names to the runner's.
	events map[string]string
	// render puts an answer in the host's words.
	render func(event string, a answer) string
	// transcript says that the host names a file holding the conversation.
	transcript bool
}

func renderClaudeCode(_ string, a answer) string {
	switch {
	case a.message != "":
		return `{"systemMessage": ` + quote(a.message) + `}`
	case a.context != "":
		return `{"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": ` +
			quote(a.context) + `}}`
	}
	return "{}"
}

func renderCursor(event string, a answer) string {
	switch {
	case event == "prompt":
		return `{"continue": true}`
	case event == "session-start" && a.context != "":
		context := a.context
		if runes := []rune(context); len(runes) > cursorContextChars {
			context = string(runes[:cursorContextChars])
		}
		return `{"additional_context": ` + quote(context) + `}`
	}
	// A message has nowhere to go: what `stop` can return starts another turn.
	return "{}"
}

// renderOpenCode is read by the plugin the installer writes, not by OpenCode.
func renderOpenCode(_ string, a answer) string {
	if a.context != "" {
		return `{"context": ` + quote(a.context) + `}`
	}
	return "{}"
}

var harnesses = map[string]harness{
	"claude-code": {
		transcript: true,
		fields: payloadFields{
			sessionID:  "session_id",
			transcript: "transcript_path",
			cwd:        "cwd",
			reentered:  "stop_hook_active",
		},
		events: map[string]string{
			"Stop": "stop", "SessionEnd": "session-end",
			"PreCompact": "pre-compact", "SessionStart": "session-start",
		},
		render: renderClaudeCode,
	},
	"cursor": {
		fields: payloadFields{sessionID: "conversation_id", cwd: "workspace_roots", prompt: "prompt"},
		events: map[string]string{
			"beforeSubmitPrompt": "prompt", "stop": "stop", "sessionEnd": "session-end",
			"preCompact": "pre-compact", "sessionStart": "session-start",
		},
		render: renderCursor,
	},
	"opencode": {
		fields: payloadFields{sessionID: "session_id", cwd: "cwd", prompt: "prompt"},
		events: map[string]string{
			"prompt":                        "prompt",
			"session.execution.succeeded":   "stop",
			"session.execution.failed":      "stop",
			"session.execution.interrupted": "stop",
			"session.deleted":               "session-end",
			"compaction":                    "pre-compact",
			"context":                       "session-start",
		},
		render: renderOpenCode,
	},
}

// Harnesses lists the hosts whose payloads are understood.
func Harnesses() []string { return slices.Sorted(maps.Keys(harnesses)) }

// HostEvents maps a host's event names to the --event values they run; nil
// for an unknown host.
func HostEvents(harness string) map[string]string { return maps.Clone(harnesses[harness].events) }

// Input is a hook payload with the host's naming removed.
type Input struct {
	Harness    string
	SessionID  string
	Transcript string
	CWD        string
	Reentered  bool   // the host is already running because of this hook
	Prompt     string // what the user sent, from a host that announces it
}

// parseInput reads payload; a field of the wrong type counts as absent, and a
// list stands for its first element.
func parseInput(harness string, payload map[string]any) Input {
	names := harnesses[harness].fields
	text := func(name string) string {
		if name == "" {
			return ""
		}
		value := payload[name]
		if list, ok := value.([]any); ok && len(list) > 0 {
			value = list[0]
		}
		s, _ := value.(string)
		return s
	}
	in := Input{
		Harness:    harness,
		SessionID:  text(names.sessionID),
		Transcript: text(names.transcript),
		CWD:        text(names.cwd),
		Prompt:     text(names.prompt),
	}
	if names.reentered != "" {
		in.Reentered, _ = payload[names.reentered].(bool)
	}
	return in
}
