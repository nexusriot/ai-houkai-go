// Package transcripts turns agent transcripts and chat exports into one normal
// form.
//
// NormalizeTranscripts recognises a format by its content and returns the
// conversation as rendered turns: tool calls become one line each, results are
// truncated, harness noise is removed and credentials are redacted. Every
// lossy step that fired is named in Transforms, so a stored transcript is
// "verbatim except for these named steps".
//
// The rendering is byte-compatible with the Python implementation, because
// chunk hashes decide what a repeat ingest keeps. Adding a format means one
// parser in parsers plus fixtures under testdata.
package transcripts

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/nexusriot/ai-houkai-go/internal/redact"
	"math/big"
	"strings"
	"unicode/utf8"
)

const (
	callChars      = 200  // a tool call's command or input
	shellLines     = 20   // kept at each end of a shell result
	matchLines     = 20   // kept of a search result
	resultBytes    = 2048 // kept of any other result
	minQuotedLines = 3    // for text to count as a plain transcript
)

// Role says which side of the conversation a turn belongs to.
type Role string

const (
	User      Role = "user"
	Assistant Role = "assistant"
)

// Turn is one rendered, noise-stripped message.
type Turn struct {
	Role Role     `json:"role"`
	Text string   `json:"text"`
	TS   *float64 `json:"ts"` // authored time in epoch seconds, when the format carries one
}

// NormalizedTranscript is one conversation. SessionID and CWD are "" when the
// format does not record them.
type NormalizedTranscript struct {
	Format     string
	SessionID  string
	CWD        string
	Turns      []Turn
	Transforms []string
	Digest     string // identifies a transcript that has no session id
}

// Ident is the session id, or a hash of how the transcript begins (which an
// append does not change).
func (t NormalizedTranscript) Ident() string {
	if t.SessionID != "" {
		return t.SessionID
	}
	return t.Digest
}

// Source is the name the transcript is filed under.
func (t NormalizedTranscript) Source() string {
	return "transcript:" + t.Format + ":" + t.Ident()
}

// Project is the project the session ran in, or "".
func (t NormalizedTranscript) Project() string { return ProjectFromCWD(t.CWD) }

// UnknownTranscriptFormat is returned for input that is not a transcript this
// version can read.
type UnknownTranscriptFormat struct {
	Formats []string // what was looked for
}

func (e *UnknownTranscriptFormat) Error() string {
	return "not a recognised transcript (looked for: " + strings.Join(e.Formats, ", ") + ")"
}

// Formats lists the known formats in the order detection tries them.
func Formats() []string {
	out := make([]string, len(parsers))
	for i, p := range parsers {
		out[i] = p.name
	}
	return out
}

// NormalizeTranscripts returns every conversation in data: a chat export holds
// many, an agent transcript holds one. A non-empty hint names the format
// instead of detecting it; formats, when given, limits and orders detection.
//
// The error is an *UnknownTranscriptFormat when nothing recognised the input.
func NormalizeTranscripts(data []byte, hint string, formats ...string) ([]NormalizedTranscript, error) {
	if hint != "" {
		formats = []string{hint}
	} else if len(formats) == 0 {
		formats = Formats()
	}
	for _, name := range formats {
		if parserFor(name) == nil {
			return nil, fmt.Errorf("unknown transcript format %s — one of %s",
				repr(name), strings.Join(Formats(), ", "))
		}
	}
	text := decodeReplace(data)
	sum := sha256.Sum256(data[:min(len(data), 4096)])
	digest := hex.EncodeToString(sum[:])[:16]
	for _, name := range formats {
		l := &ledger{}
		found, err := parserFor(name)(text, l)
		if err != nil {
			return nil, fmt.Errorf("malformed %s transcript: %w", name, err)
		}
		if found == nil {
			continue
		}
		out := make([]NormalizedTranscript, len(found))
		for i, c := range found {
			out[i] = NormalizedTranscript{Format: name, Turns: c.turns,
				Transforms: l.names, Digest: digest}
			if truthy(c.session) {
				out[i].SessionID = str(c.session)
			}
			if truthy(c.cwd) {
				out[i].CWD = str(c.cwd)
			}
			if len(found) > 1 {
				out[i].Digest = fmt.Sprintf("%s-%d", digest, i)
			}
		}
		return out, nil
	}
	return nil, &UnknownTranscriptFormat{Formats: formats}
}

// NormalizeTranscript returns the one conversation in data, and an error when
// it holds several (see NormalizeTranscripts).
func NormalizeTranscript(data []byte, hint string) (NormalizedTranscript, error) {
	found, err := NormalizeTranscripts(data, hint)
	if err != nil {
		return NormalizedTranscript{}, err
	}
	if len(found) != 1 {
		return NormalizedTranscript{}, fmt.Errorf(
			"the input holds %d conversations; use NormalizeTranscripts", len(found))
	}
	return found[0], nil
}

// HumanMessage returns what the user typed in one Claude Code transcript line.
//
// ok is false for everything else that is recorded as a user message: tool
// results, commands, injected reminders, client-written summaries.
func HumanMessage(line []byte) (text string, ok bool) {
	v, err := parseJSONBytes(line)
	if err != nil {
		return "", false
	}
	row, _ := v.(*object)
	if row.get("type") != "user" || !typed(row) {
		return "", false
	}
	message, isObject := row.get("message").(*object)
	if !isObject {
		return "", false
	}
	l := &ledger{}
	spoken, _ := blocks(message.get("content"), map[string]string{}, l)
	text = l.clean(spoken)
	if strip(strings.ReplaceAll(text, "[image]", "")) == "" {
		return "", false
	}
	return text, true
}

// QuotedTurns reads "> "-quoted lines as the user and everything else as the
// reply. The text is taken as is: no noise removal, no redaction.
func QuotedTurns(text string) []Turn { return quotedTurns(text, nil) }

func quotedTurns(text string, l *ledger) []Turn {
	turns := []Turn{}
	var buf []string
	role := Assistant
	flush := func() {
		body := strip(strings.Join(buf, "\n"))
		if l != nil {
			body = l.clean(body)
		}
		if body != "" {
			turns = append(turns, Turn{Role: role, Text: body})
		}
		buf = buf[:0]
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		now := Assistant
		if line == ">" {
			now, line = User, ""
		} else if rest, quoted := strings.CutPrefix(line, "> "); quoted {
			now, line = User, rest
		}
		if now != role {
			flush()
			role = now
		}
		buf = append(buf, line)
	}
	flush()
	return turns
}

func short(text string) string {
	text = flatten(text)
	if head, cut := cutRunes(text, callChars); cut {
		return rstrip(head) + "…"
	}
	return text
}

func isShell(name string) bool {
	switch lower(name) {
	case "bash", "shell", "exec_command", "local_shell", "shell_command":
		return true
	}
	return false
}

func renderCall(name string, input any, l *ledger) string {
	l.add("tool_call_compact")
	if s, ok := input.(string); ok {
		v, err := parseJSON(s)
		if err != nil {
			v = &object{keys: []string{"input"}, values: map[string]any{"input": s}}
		}
		input = v
	}
	args, _ := input.(*object)
	if args == nil {
		args = &object{}
	}
	if isShell(name) {
		command := or(args.get("command"), args.get("cmd"), args.get("input"), "")
		if list, ok := command.([]any); ok {
			words := make([]string, len(list))
			for i, w := range list {
				words[i] = str(w)
			}
			command = strings.Join(words, " ")
		}
		// Redacted before it is cut: half a key no longer looks like one.
		return "[Bash] " + short(l.redact(str(command)))
	}
	path := str(or(args.get("file_path"), args.get("path"), args.get("notebook_path"), ""))
	switch name {
	case "Read":
		offset, okOffset := asInt(args.get("offset"))
		limit, okLimit := asInt(args.get("limit"))
		if !okOffset {
			return "[Read " + path + "]"
		}
		from := path + ":" + str(args.get("offset"))
		if !okLimit {
			return "[Read " + from + "]"
		}
		last := new(big.Int).Add(offset, limit)
		return "[Read " + from + "-" + last.Sub(last, big.NewInt(1)).String() + "]"
	case "Grep", "Glob":
		pattern := ""
		if args.has("pattern") {
			pattern = str(args.get("pattern"))
		}
		where := ""
		if path != "" {
			where = " in " + path
		}
		return "[" + name + "] " + short(l.redact(pattern)) + where
	case "Write":
		return "[Write " + path + "]"
	case "Edit", "MultiEdit", "NotebookEdit":
		return "[Edit " + path + "]"
	}
	out := l.redact(dumps(args))
	// Encoding escapes the quotes that some secrets are recognised by. If one
	// got through, redact the values before they are encoded.
	if _, left := redact.Secrets(strings.ReplaceAll(out, `\`, "")); left {
		out = l.redact(dumps(l.redactValues(args)))
	}
	return "[" + name + "] " + short(out)
}

// redactValues is v with every string in it redacted.
func (l *ledger) redactValues(v any) any {
	switch v := v.(type) {
	case string:
		return l.redact(v)
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = l.redactValues(x)
		}
		return out
	case *object:
		out := &object{keys: v.keys, values: make(map[string]any, len(v.values))}
		for k, x := range v.values {
			out.values[k] = l.redactValues(x)
		}
		return out
	}
	return v
}

func renderResult(name, text string, l *ledger) string {
	switch name {
	case "Read", "Edit", "Write", "MultiEdit", "NotebookEdit":
		l.add("tool_result_omitted")
		return ""
	}
	text = l.redact(text)
	if isShell(name) {
		lines := splitLines(rstrip(text))
		if dropped := len(lines) - 2*shellLines; dropped > 0 {
			l.add("tool_result_head_tail")
			kept := append([]string{}, lines[:shellLines]...)
			kept = append(kept, fmt.Sprintf("... [%d lines omitted] ...", dropped))
			lines = append(kept, lines[len(lines)-shellLines:]...)
		}
		return strings.Join(lines, "\n")
	}
	if name == "Grep" || name == "Glob" {
		lines := splitLines(rstrip(text))
		if len(lines) > matchLines {
			l.add("tool_result_head")
			lines = lines[:matchLines]
		}
		return strings.Join(lines, "\n")
	}
	if len(text) > resultBytes {
		l.add("tool_result_truncated")
		cut := resultBytes
		for !utf8.RuneStart(text[cut]) {
			cut--
		}
		return rstrip(text[:cut]) + "…"
	}
	return rstrip(text)
}

// blocks renders message content into spoken text and tool results. tools maps
// a call id to the tool's name, so a later result knows what produced it.
func blocks(content any, tools map[string]string, l *ledger) (spoken, results string) {
	if s, ok := content.(string); ok {
		return s, ""
	}
	var said, got []string
	list, _ := content.([]any)
	for _, item := range list {
		if s, ok := item.(string); ok {
			said = append(said, s)
			continue
		}
		block, ok := item.(*object)
		if !ok {
			continue
		}
		kind := block.get("type")
		if text, ok := block.get("text").(string); ok {
			switch kind {
			case nil, "text", "input_text", "output_text":
				said = append(said, text)
				continue
			}
		}
		switch kind {
		case "tool_use":
			name := str(or(block.get("name"), "tool"))
			tools[str(block.get("id"))] = name
			said = append(said, renderCall(name, block.get("input"), l))
		case "tool_result":
			text, _ := blocks(block.get("content"), tools, l)
			if r := renderResult(tools[str(block.get("tool_use_id"))], text, l); r != "" {
				got = append(got, r)
			}
		case "thinking", "redacted_thinking":
			l.add("thinking_omitted")
		case "image", "input_image", "document", "file":
			l.add("attachment_placeholder")
			said = append(said, "[image]")
		}
	}
	return strings.Join(said, "\n\n"), strings.Join(got, "\n\n")
}
