package transcripts

import (
	"errors"
	"slices"
	"strings"
)

// conversation is what a parser found, before it is given an identity.
// session and cwd stay raw: a file may hold any JSON value there.
type conversation struct {
	session, cwd any
	turns        []Turn
}

func (c *conversation) add(role Role, text string, ts *float64, l *ledger) {
	if text = l.clean(text); text != "" {
		c.turns = append(c.turns, Turn{Role: role, Text: text, TS: ts})
	}
}

// parser answers nil when the input is not its format, and an error when it is
// but breaks the format's own structure.
type parser func(text string, l *ledger) ([]*conversation, error)

// parsers is tried in order.
var parsers = []struct {
	name  string
	parse parser
}{
	{"claude-code", parseClaudeCode},
	{"codex", parseCodex},
	{"chatgpt", parseChatGPT},
	{"claude-ai", parseClaudeAI},
	{"plain", parsePlain},
}

func parserFor(name string) parser {
	for _, p := range parsers {
		if p.name == name {
			return p.parse
		}
	}
	return nil
}

// jsonl returns the parsed object lines. A line that does not parse is
// skipped: a live transcript routinely ends in a half-written one.
func jsonl(text string) []*object {
	var out []*object
	for _, line := range splitLines(text) {
		if line = strip(line); !strings.HasPrefix(line, "{") {
			continue
		}
		if v, err := parseJSON(line); err == nil {
			out = append(out, v.(*object))
		}
	}
	return out
}

// typed is false for a record a client wrote in the name of either party.
func typed(row *object) bool {
	return !(truthy(row.get("isSidechain")) || truthy(row.get("isMeta")) ||
		truthy(row.get("isCompactSummary")))
}

// speaker returns v as a role when it is one of the two sides.
func speaker(v any) (Role, bool) {
	if v == "user" || v == "assistant" {
		return Role(v.(string)), true
	}
	return "", false
}

func parseClaudeCode(text string, l *ledger) ([]*conversation, error) {
	rows := jsonl(text)
	if !slices.ContainsFunc(rows, func(r *object) bool {
		_, ok := speaker(r.get("type"))
		return ok && r.has("sessionId")
	}) {
		return nil, nil
	}
	conv := &conversation{}
	tools := map[string]string{}
	for _, row := range rows {
		role, ok := speaker(row.get("type"))
		if !ok || truthy(row.get("isSidechain")) {
			continue
		}
		message, ok := row.get("message").(*object)
		if !ok {
			continue
		}
		conv.session = or(conv.session, row.get("sessionId"))
		conv.cwd = or(conv.cwd, row.get("cwd"))
		if !typed(row) {
			continue
		}
		ts := timestamp(row.get("timestamp"))
		spoken, results := blocks(message.get("content"), tools, l)
		if role == User {
			// A tool result arrives as a user message; it is not the user's.
			conv.add(Assistant, results, ts, l)
		}
		conv.add(role, spoken, ts, l)
	}
	return []*conversation{conv}, nil
}

func parseCodex(text string, l *ledger) ([]*conversation, error) {
	rows := jsonl(text)
	if !slices.ContainsFunc(rows, func(r *object) bool {
		kind := r.get("type")
		return kind == "response_item" || kind == "session_meta"
	}) {
		return nil, nil
	}
	conv := &conversation{}
	tools := map[string]string{}
	for _, row := range rows {
		payload, ok := row.get("payload").(*object)
		if !ok {
			continue
		}
		if row.get("type") == "session_meta" {
			conv.session = or(conv.session, payload.get("id"))
			conv.cwd = or(conv.cwd, payload.get("cwd"))
			continue
		}
		if row.get("type") != "response_item" {
			continue
		}
		ts := timestamp(row.get("timestamp"))
		switch kind := payload.get("type"); kind {
		case "message":
			role, ok := speaker(payload.get("role"))
			if !ok {
				continue
			}
			spoken, _ := blocks(payload.get("content"), tools, l)
			if role == User && isSynthetic(spoken) {
				continue
			}
			conv.add(role, spoken, ts, l)
		case "function_call", "custom_tool_call", "local_shell_call":
			fallback := "tool"
			if kind == "local_shell_call" {
				fallback = "shell"
			}
			name := str(or(payload.get("name"), fallback))
			tools[str(payload.get("call_id"))] = name
			conv.add(Assistant, renderCall(name, firstOf(payload, nil, "arguments", "input", "action"), l), ts, l)
		case "function_call_output", "custom_tool_call_output":
			output := payload.get("output")
			if s, ok := output.(string); ok && strings.HasPrefix(s, "{") {
				if v, err := parseJSON(s); err == nil {
					output = v
				}
			}
			if o, ok := output.(*object); ok {
				output = firstOf(o, "", "output", "content")
			}
			body, _ := blocks(output, tools, l)
			conv.add(Assistant, renderResult(tools[str(payload.get("call_id"))], body, l), ts, l)
		case "reasoning":
			l.add("thinking_omitted")
		}
	}
	return []*conversation{conv}, nil
}

// isSynthetic recognises context the client injected under the user's name.
func isSynthetic(spoken string) bool {
	spoken = lstrip(spoken)
	return slices.ContainsFunc(noise().SyntheticPrefixes, func(p string) bool {
		return strings.HasPrefix(spoken, p)
	})
}

// firstOf returns the value of the first key that is present, even if null.
func firstOf(o *object, missing any, keys ...string) any {
	for _, k := range keys {
		if o.has(k) {
			return o.get(k)
		}
	}
	return missing
}

// exportItems returns the conversations of a chat export: the objects, alone
// or in a list, that belong says are of the wanted format.
func exportItems(text string, belongs func(*object) bool) []*object {
	if head := lstrip(text); !strings.HasPrefix(head, "[") && !strings.HasPrefix(head, "{") {
		return nil
	}
	data, err := parseJSON(text)
	if err != nil {
		return nil
	}
	list, ok := data.([]any)
	if !ok {
		list = []any{data}
	}
	var out []*object
	for _, v := range list {
		if o, ok := v.(*object); ok && belongs(o) {
			out = append(out, o)
		}
	}
	return out
}

var errShape = errors.New("a value has the wrong type")

// orEmpty is Python's (v or {}) where an object is about to be read from it.
func orEmpty(v any) (*object, error) {
	if !truthy(v) {
		return nil, nil
	}
	if o, ok := v.(*object); ok {
		return o, nil
	}
	return nil, errShape
}

func parseChatGPT(text string, l *ledger) ([]*conversation, error) {
	items := exportItems(text, func(o *object) bool {
		_, ok := o.get("mapping").(*object)
		return ok
	})
	var out []*conversation
	for _, item := range items {
		path, err := activeBranch(item.get("mapping").(*object), item.get("current_node"))
		if err != nil {
			return nil, err
		}
		conv := &conversation{session: or(item.get("conversation_id"), item.get("id"))}
		for _, entry := range slices.Backward(path) {
			if err := conv.addChatGPT(entry, l); err != nil {
				return nil, err
			}
		}
		out = append(out, conv)
	}
	return out, nil
}

// activeBranch walks from the current leaf to the root of the message tree.
func activeBranch(mapping *object, leaf any) ([]*object, error) {
	// known is "node in mapping"; a list or object cannot be a key at all.
	known := func(node any) (string, bool, error) {
		switch node := node.(type) {
		case string:
			return node, mapping.has(node), nil
		case []any, *object:
			return "", false, errShape
		}
		return "", false, nil
	}
	node, ok, err := known(leaf)
	if err != nil {
		return nil, err
	}
	if !ok {
		// No active leaf recorded: take the newest branch.
		for _, k := range slices.Backward(mapping.keys) {
			entry, err := orEmpty(mapping.get(k))
			if err != nil {
				return nil, err
			}
			if !truthy(entry.get("children")) {
				node, ok = k, true
				break
			}
		}
	}
	var path []*object
	seen := map[string]bool{}
	for ok && !seen[node] {
		seen[node] = true
		entry, err := orEmpty(mapping.get(node))
		if err != nil {
			return nil, err
		}
		path = append(path, entry)
		if node, ok, err = known(entry.get("parent")); err != nil {
			return nil, err
		}
	}
	return path, nil
}

func (c *conversation) addChatGPT(entry *object, l *ledger) error {
	message, err := orEmpty(entry.get("message"))
	if err != nil {
		return err
	}
	author, err := orEmpty(message.get("author"))
	if err != nil {
		return err
	}
	role, ok := speaker(author.get("role"))
	if !ok {
		return nil
	}
	metadata, err := orEmpty(message.get("metadata"))
	if err != nil {
		return err
	}
	if truthy(metadata.get("is_visually_hidden_from_conversation")) {
		return nil
	}
	content, err := orEmpty(message.get("content"))
	if err != nil {
		return err
	}
	list, err := iterate(content.get("parts"))
	if err != nil {
		return err
	}
	var parts []string
	for _, part := range list {
		switch part := part.(type) {
		case string:
			parts = append(parts, part)
		case *object:
			l.add("attachment_placeholder")
			parts = append(parts, "[image]")
		}
	}
	c.add(role, strings.Join(parts, "\n\n"), timestamp(message.get("create_time")), l)
	return nil
}

// iterate is what a Python for loop over (v or ()) yields: a string gives its
// characters and an object its keys.
func iterate(v any) ([]any, error) {
	if !truthy(v) {
		return nil, nil
	}
	var out []any
	switch v := v.(type) {
	case []any:
		return v, nil
	case string:
		for _, r := range v {
			out = append(out, string(r))
		}
	case *object:
		for _, k := range v.keys {
			out = append(out, k)
		}
	default:
		return nil, errShape
	}
	return out, nil
}

func parseClaudeAI(text string, l *ledger) ([]*conversation, error) {
	items := exportItems(text, func(o *object) bool {
		_, ok := o.get("chat_messages").([]any)
		return ok
	})
	var out []*conversation
	for _, item := range items {
		conv := &conversation{session: item.get("uuid")}
		tools := map[string]string{}
		for _, m := range item.get("chat_messages").([]any) {
			message, ok := m.(*object)
			if !ok {
				continue
			}
			role := Assistant
			if message.get("sender") == "human" {
				role = User
			}
			spoken, results := blocks(message.get("content"), tools, l)
			body := spoken
			if spoken != "" && results != "" {
				body += "\n\n"
			}
			body += results
			conv.add(role, str(or(body, message.get("text"), "")), timestamp(message.get("created_at")), l)
		}
		out = append(out, conv)
	}
	return out, nil
}

func parsePlain(text string, l *ledger) ([]*conversation, error) {
	quoted := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "> ") {
			quoted++
		}
	}
	if quoted < minQuotedLines {
		return nil, nil
	}
	return []*conversation{{turns: quotedTurns(text, l)}}, nil
}
