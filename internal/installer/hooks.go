package installer

// Claude Code lifecycle hooks: save session checkpoints and offer remembered
// context without the model having to decide to.
//
// settings.json is the user's own file, so it is edited as an ordered object
// whose foreign values stay raw: their key order, numbers and escapes survive,
// and only entries that run our binary are ever added or removed.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ClaudeProjectSettingsPath is the project-scoped settings.json location.
var ClaudeProjectSettingsPath = filepath.Join(".claude", "settings.json")

// hookEvents maps each Claude Code event to the ai-houkai-hook event and the
// seconds it may run before being killed.
var hookEvents = []struct {
	event, name string
	timeout     int
}{
	{"Stop", "stop", 10},
	{"SessionEnd", "session-end", 10},
	{"PreCompact", "pre-compact", 30},
	{"SessionStart", "session-start", 5},
}

type hookEntry struct {
	Type    string `json:"type"`
	Timeout int    `json:"timeout"`
	Command string `json:"command"`
}

type hookGroup struct {
	Hooks []hookEntry `json:"hooks"`
}

func (i ClaudeCodeInstaller) hookCommand() string {
	if i.HookBinaryPath != "" {
		return i.HookBinaryPath
	}
	return ResolveHookCommand()
}

// hookGroupFor is the settings.json group that runs one ai-houkai-hook event.
// The store is named in the command because a hook gets no env block.
func (i ClaudeCodeInstaller) hookGroupFor(name string, timeout int) hookGroup {
	return hookGroup{Hooks: []hookEntry{{
		Type: "command", Timeout: timeout,
		Command: fmt.Sprintf("AI_HOUKAI_PATH=%s AI_HOUKAI_COLLECTION=%s %s --event %s --harness claude-code",
			shellQuote(expandHome(i.MemoryPath)), shellQuote(i.Collection),
			shellQuote(i.hookCommand()), name),
	}}}
}

// InstallHooks adds the lifecycle hooks to settings.json. It replaces an
// earlier install and leaves every other hook alone. Returns the file written.
func (i ClaudeCodeInstaller) InstallHooks() (string, error) {
	path := expandHome(i.HooksPath)
	settings, err := loadObject(path)
	if err != nil {
		return path, err
	}
	if settings, _, err = withoutOurHooks(settings, path); err != nil {
		return path, err
	}
	var hooks jsonObject
	if raw, ok := settings.get("hooks"); ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return path, err
		}
	}
	for _, e := range hookEvents {
		var groups []json.RawMessage
		if raw, ok := hooks.get(e.event); ok {
			if err := json.Unmarshal(raw, &groups); err != nil {
				return path, err
			}
		}
		ours, err := marshalRaw(i.hookGroupFor(e.name, e.timeout))
		if err != nil {
			return path, err
		}
		if err := hooks.set(e.event, append(groups, ours)); err != nil {
			return path, err
		}
	}
	if err := settings.set("hooks", hooks); err != nil {
		return path, err
	}
	return path, writeJSONFile(path, settings)
}

// RemoveHooks undoes InstallHooks; false when there was nothing to remove.
func (i ClaudeCodeInstaller) RemoveHooks() (bool, error) {
	path := expandHome(i.HooksPath)
	settings, err := loadObject(path)
	if err != nil {
		return false, err
	}
	settings, changed, err := withoutOurHooks(settings, path)
	if err != nil || !changed {
		return false, err
	}
	return true, writeJSONFile(path, settings)
}

// PrintHooks prints the hooks block for manual pasting.
func (i ClaudeCodeInstaller) PrintHooks() {
	var hooks jsonObject
	for _, e := range hookEvents {
		// Plain strings and ints cannot fail to marshal.
		_ = hooks.set(e.event, []hookGroup{i.hookGroupFor(e.name, e.timeout)})
	}
	b, _ := json.MarshalIndent(map[string]any{"hooks": hooks}, "", "  ")
	fmt.Println(string(b))
}

// HookStatus reports which lifecycle hooks a settings.json registers.
type HookStatus struct {
	Path        string
	Installed   []string // Claude Code events that run our hook
	Missing     []string // the ones that do not
	Binary      string
	BinaryFound bool
	Err         error // settings.json could not be read
}

// OK reports a complete install whose binary can be run.
func (s HookStatus) OK() bool {
	return s.Err == nil && len(s.Missing) == 0 && s.BinaryFound
}

// VerifyHooks checks the hook registrations and that the binary is reachable.
func (i ClaudeCodeInstaller) VerifyHooks() HookStatus {
	st := HookStatus{Path: expandHome(i.HooksPath)}
	st.Binary, st.BinaryFound = findBinary(i.hookCommand())
	settings, err := loadObject(st.Path)
	if err != nil {
		st.Err = err
		return st
	}
	var hooks jsonObject
	if raw, ok := settings.get("hooks"); ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			st.Err = hooksLayoutError(st.Path)
			return st
		}
	}
	for _, e := range hookEvents {
		raw, _ := hooks.get(e.event)
		if bytes.Contains(raw, []byte(HookBinary)) {
			st.Installed = append(st.Installed, e.event)
		} else {
			st.Missing = append(st.Missing, e.event)
		}
	}
	return st
}

func hooksLayoutError(path string) error {
	return fmt.Errorf("%s: \"hooks\" does not have the expected layout — fix it, then re-run", path)
}

// withoutOurHooks returns settings minus every entry that runs our hook, and
// minus any list or object that held nothing else. An unknown shape is an
// error: better than rewriting a file we do not understand.
func withoutOurHooks(settings jsonObject, path string) (jsonObject, bool, error) {
	raw, ok := settings.get("hooks")
	if !ok || isNull(raw) {
		return settings, false, nil
	}
	var hooks, kept jsonObject
	if err := json.Unmarshal(raw, &hooks); err != nil {
		return nil, false, hooksLayoutError(path)
	}
	changed := false
	for _, m := range hooks {
		var groups []json.RawMessage
		if json.Unmarshal(m.value, &groups) != nil || groups == nil {
			return nil, false, hooksLayoutError(path)
		}
		out := make([]json.RawMessage, 0, len(groups))
		for _, group := range groups {
			rest, removed, err := groupWithoutOurs(group)
			if err != nil {
				return nil, false, err
			}
			changed = changed || removed
			if rest != nil {
				out = append(out, rest)
			}
		}
		if len(out) > 0 || len(groups) == 0 {
			if err := kept.set(m.key, out); err != nil {
				return nil, false, err
			}
		}
	}
	if !changed {
		return settings, false, nil
	}
	result := make(jsonObject, 0, len(settings))
	for _, m := range settings {
		if m.key != "hooks" {
			result = append(result, m)
		} else if len(kept) > 0 {
			if err := result.set("hooks", kept); err != nil {
				return nil, false, err
			}
		}
	}
	return result, true, nil
}

// groupWithoutOurs drops our entries from one matcher group. The group comes
// back nil when nothing else was in it, and untouched when none were ours or
// its shape is foreign to us.
func groupWithoutOurs(raw json.RawMessage) (json.RawMessage, bool, error) {
	var group jsonObject
	if json.Unmarshal(raw, &group) != nil {
		return raw, false, nil
	}
	var entries []json.RawMessage
	if list, ok := group.get("hooks"); !ok || json.Unmarshal(list, &entries) != nil {
		return raw, false, nil
	}
	theirs := make([]json.RawMessage, 0, len(entries))
	for _, e := range entries {
		if !isOurHook(e) {
			theirs = append(theirs, e)
		}
	}
	if len(theirs) == len(entries) {
		return raw, false, nil
	}
	if len(theirs) == 0 {
		return nil, true, nil
	}
	if err := group.set("hooks", theirs); err != nil {
		return nil, false, err
	}
	rest, err := marshalRaw(group)
	return rest, true, err
}

func isOurHook(raw json.RawMessage) bool {
	var entry map[string]any
	if json.Unmarshal(raw, &entry) != nil {
		return false
	}
	command, _ := entry["command"].(string)
	return strings.Contains(command, HookBinary)
}

// jsonObject is a JSON object that keeps its key order and holds its values
// raw, so rewriting a file changes only what was set.
type jsonObject []jsonMember

type jsonMember struct {
	key   string
	value json.RawMessage
}

func (o jsonObject) get(key string) (json.RawMessage, bool) {
	// The last one wins, as it does for every JSON reader of the file.
	for i := len(o) - 1; i >= 0; i-- {
		if o[i].key == key {
			return o[i].value, true
		}
	}
	return nil, false
}

func (o *jsonObject) set(key string, v any) error {
	raw, err := marshalRaw(v)
	if err != nil {
		return err
	}
	for i := len(*o) - 1; i >= 0; i-- {
		if (*o)[i].key == key {
			(*o)[i].value = raw
			return nil
		}
	}
	*o = append(*o, jsonMember{key, raw})
	return nil
}

func (o jsonObject) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := marshalRaw(m.key)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(m.value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func (o *jsonObject) UnmarshalJSON(data []byte) error {
	*o = nil
	if isNull(data) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil {
		return err
	} else if tok != json.Delim('{') {
		return errors.New("expected a JSON object")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
		*o = append(*o, jsonMember{tok.(string), value})
	}
	return nil
}

func isNull(raw []byte) bool { return string(bytes.TrimSpace(raw)) == "null" }

// marshalRaw is json.Marshal without HTML escaping, which would rewrite the
// `&&` and `>` that shell commands are full of.
func marshalRaw(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

// loadObject reads a JSON object from the user's own config. A missing or
// blank file is an empty object; anything else that is not one is an error,
// because the merged result is written back over it.
func loadObject(path string) (jsonObject, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && len(bytes.TrimSpace(data)) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON (%w) — fix or remove it, then re-run", path, err)
	}
	if _, ok := v.(map[string]any); !ok {
		return nil, fmt.Errorf("%s: expected a JSON object at the top level — fix or remove it, then re-run", path)
	}
	var out jsonObject
	return out, json.Unmarshal(data, &out)
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellQuote quotes s for a POSIX shell, leaving it bare when that is safe.
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
