// Package redact removes credentials from text about to be stored.
//
// Pattern-based labelling, not a guarantee: it catches the shapes listed in
// rules and nothing else.
package redact

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Version is part of every ingest recipe: bump it when a pattern changes, so
// sources filed under the old patterns are filed again.
const Version = 2

// Python's regexes are Unicode-aware where RE2's shorthands are ASCII-only, so
// the classes are spelled out. ws is Python's \s; fold holds the two letters
// that Python's (?i) equates with "i" and RE2's does not.
const (
	ws     = `\t-\r\x1c-\x20\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`
	fold   = `\x{130}\x{131}`
	apiKey = `ap[i` + fold + `]_?key`
)

// rules are the patterns of the Python secret_patterns.json, in its order.
//
// That file cannot be embedded as it is: it relies on lookarounds and on a
// Unicode \b, neither of which RE2 has. Prefixed tokens stay regexes whose
// word boundaries are checked by hand. The "name, separator, value" shapes are
// found from their separator, because an unanchored search for a name of any
// length is quadratic on a long run of letters.
var rules = []func(string) []edit{
	privateKey,
	bearer,
	token("api-key", `\b(?:sk|pk|rk)-[A-Za-z0-9_-]{16,}`, "sk-", "pk-", "rk-"),
	token("api-key", `\b(?:sk|pk|rk)_(?:live|test)_[A-Za-z0-9]{10,}`, "k_live_", "k_test_"),
	token("github-token", `\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`,
		"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"),
	token("slack-token", `\bxox[abeoprs]-[A-Za-z0-9-]{10,}`, "xox"),
	token("google-key", `\bAIza[A-Za-z0-9_-]{30,}`, "AIza"),
	token("aws-key-id", `\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`, "AKIA", "ASIA"),
	token("jwt", `\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`, "eyJ"),
	func(s string) []edit { return bySeparator(s, "url-password", "://", urlPassword) },
	func(s string) []edit { return bySeparator(s, "assignment", "=", assignment) },
	func(s string) []edit { return bySeparator(s, "assignment", ":", field) },
}

// Text returns s with recognised secrets replaced by a [REDACTED:kind] label.
func Text(s string) string {
	out, _ := Secrets(s)
	return out
}

// Secrets is Text, also reporting whether anything was replaced.
//
// A secret is looked for in the text as a reader sees it (see PlainView), and
// replaced whole in the text as it was written.
func Secrets(s string) (string, bool) {
	out := s
	plain, origin := PlainView(out)
	for _, rule := range rules {
		edits := rule(plain)
		if len(edits) == 0 {
			continue
		}
		out = apply(out, plain, origin, edits)
		plain, origin = PlainView(out)
	}
	return out, out != s
}

// PlainView returns s as a reader sees it, and for each byte of that the
// offset in s of the character it came from (nil when nothing changed).
//
// Full-width and other compatibility forms become the plain ones, and
// characters that take no room (zero-width spaces and joiners, the soft
// hyphen) are left out: an address written with either reads the same to a
// person and has to read the same here.
func PlainView(s string) (string, []int) {
	if plainAlready(s) {
		return s, nil
	}
	var b strings.Builder
	origin := make([]int, 0, len(s))
	for at, r := range s {
		switch {
		case r < utf8.RuneSelf:
			b.WriteByte(byte(r))
			origin = append(origin, at)
		case r == utf8.RuneError:
			// Not a character at all: kept as it is, byte for byte.
			_, size := utf8.DecodeRuneInString(s[at:])
			for i := 0; i < size; i++ {
				b.WriteByte(s[at+i])
				origin = append(origin, at)
			}
		case !unicode.Is(unicode.Cf, r):
			plain := norm.NFKC.String(string(r))
			b.WriteString(plain)
			for range len(plain) {
				origin = append(origin, at)
			}
		}
	}
	return b.String(), origin
}

// plainAlready reports whether PlainView would change nothing in s.
func plainAlready(s string) bool {
	ascii := true
	for i := 0; i < len(s) && ascii; i++ {
		ascii = s[i] < utf8.RuneSelf
	}
	if ascii {
		return true
	}
	// A character that changes under NFKC cannot be part of a normal string.
	if !utf8.ValidString(s) || !norm.NFKC.IsNormalString(s) {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) < 0
}

// OriginEnd is the offset in s just past the character that byte i of its
// plain view came from.
func OriginEnd(s string, origin []int, i int) int {
	_, size := utf8.DecodeRuneInString(s[origin[i]:])
	return origin[i] + size
}

// edit is one replacement found in a plain view: the match runs from start to
// end, and what is in front of keep stays.
type edit struct {
	start, keep, end int
	kind             string
}

// apply makes the edits found in plain in s, the text plain is the view of.
func apply(s, plain string, origin []int, edits []edit) string {
	var b strings.Builder
	at := 0
	for _, e := range edits {
		label := "[REDACTED:" + e.kind + "]"
		if origin == nil {
			b.WriteString(s[at:e.keep])
			b.WriteString(label)
			at = e.end
			continue
		}
		if e.end == e.start {
			continue
		}
		// What is kept is written as it was read, as the Python port does.
		b.WriteString(s[at:max(at, origin[e.start])])
		b.WriteString(plain[e.start:e.keep])
		b.WriteString(label)
		at = OriginEnd(s, origin, e.end-1)
	}
	b.WriteString(s[at:])
	return b.String()
}

var privateKeyRE = regexp.MustCompile(
	`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?s:.*?)(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|\z)`)

func privateKey(s string) []edit {
	var edits []edit
	for _, m := range privateKeyRE.FindAllStringIndex(s, -1) {
		edits = append(edits, edit{m[0], m[0], m[1], "private-key"})
	}
	return edits
}

// token builds the rule for secrets known by their prefix. RE2 is slow to scan
// for an alternation, so it only runs when one of the literals is present.
func token(kind, pattern string, literals ...string) func(string) []edit {
	re := regexp.MustCompile(pattern)
	return func(s string) []edit {
		for _, lit := range literals {
			if strings.Contains(s, lit) {
				return replace(s, kind, re)
			}
		}
		return nil
	}
}

// (?!\[REDACTED) is implied here: a token cannot hold a "[".
var bearerRE = regexp.MustCompile(
	`(?i)\b(bearer[` + ws + `]+)[A-Za-z0-9._~+/=` + fold + `-]{16,}`)

func bearer(s string) []edit {
	const word = "bearer"
	for i := 0; i+len(word) <= len(s); i++ {
		if s[i]|0x20 == 'b' && strings.EqualFold(s[i:i+len(word)], word) {
			return replace(s, "bearer-token", bearerRE)
		}
	}
	return nil
}

// replace labels every match of re whose ends are word boundaries in the
// Unicode sense too. Group 1, if there is one, stays in front of the label.
//
// RE2's \b in the patterns is only a filter. Every token here starts with an
// ASCII letter, so wherever Python sees a boundary RE2 does as well. An end
// needs no check of its own unless the pattern asks for one: the open-ended
// classes may stop in the middle of a word.
func replace(s, kind string, re *regexp.Regexp) []edit {
	closed := strings.HasSuffix(re.String(), `\b`)
	var edits []edit
	for pos := 0; ; {
		m := re.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			return edits
		}
		start, end := pos+m[0], pos+m[1]
		if !boundary(s, start) || closed && !boundary(s, end) {
			pos = start + 1
			continue
		}
		keep := start
		if len(m) > 2 {
			keep = pos + m[3]
		}
		edits = append(edits, edit{start, keep, end, kind})
		pos = end
	}
}

// bySeparator labels the values that find reports. find gets the index of one
// separator and the index before which s is already dealt with; it answers
// with where the match starts, where the value does, and where it ends.
func bySeparator(s, kind, sep string, find func(s string, done, i int) (start, keep, end int, ok bool)) []edit {
	var edits []edit
	done := 0
	for pos := 0; ; {
		i := strings.Index(s[pos:], sep)
		if i < 0 {
			return edits
		}
		i += pos
		pos = i + len(sep)
		if start, keep, end, ok := find(s, done, i); ok {
			edits = append(edits, edit{start, keep, end, kind})
			pos, done = end, end
		}
	}
}

var userPasswordRE = regexp.MustCompile(`^[^` + ws + `:/@]+:([^` + ws + `@/]{3,})@`)

// urlPassword finds the password in scheme://user:password@host:
//
//	(\b[a-z][a-z0-9+.-]*://[^\s:/@]+:)(?!\[REDACTED)[^\s@/]{3,}(?=@)
func urlPassword(s string, done, i int) (start, keep, end int, ok bool) {
	// The leftmost place the scheme can start is where the match does.
	start = -1
	for p := i - 1; p >= done && isSchemeByte(s[p]); p-- {
		if s[p] >= 'a' && s[p] <= 'z' && boundary(s, p) {
			start = p
		}
	}
	if start < 0 {
		return 0, 0, 0, false
	}
	after := i + len("://")
	m := userPasswordRE.FindStringSubmatchIndex(s[after:])
	if m == nil || strings.HasPrefix(s[after+m[2]:], redacted) {
		return 0, 0, 0, false
	}
	return start, after + m[2], after + m[3], true
}

func isSchemeByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '.' || c == '-'
}

var (
	assignedRE = regexp.MustCompile(`(?i)(?:password|passwd|pwd|secret|token|` + apiKey +
		`|access_?key)[a-z0-9_` + fold + `]*$`)
	fieldRE = regexp.MustCompile(`(?i)^(?:password|passwd|secret|token|` + apiKey +
		`|access_?key|cl[i` + fold + `]ent_secret)$`)
	quotedRE = regexp.MustCompile(`^(?:"[^"\n]{4,}"|'[^'\n]{4,}')`)
	bareRE   = regexp.MustCompile(`^[^` + ws + `"'&;,)\[$<{(][^` + ws + `"'&;,)]{5,}`)
)

// assignment finds the value in name=value, quoted or bare, where the name
// holds a telling word:
//
//	(?i)(\b[a-z0-9_-]*(?:password|...)[a-z0-9_]*\s*=\s*)(?:"..."|'...'|...)
func assignment(s string, done, i int) (match, start, end int, ok bool) {
	nameEnd := done + len(trimRight(s[done:i]))
	name := done + len(strings.TrimRightFunc(s[done:nameEnd], isNameRune))
	for name < nameEnd && !boundary(s, name) {
		_, size := utf8.DecodeRuneInString(s[name:])
		name += size
	}
	if !assignedRE.MatchString(s[name:nameEnd]) {
		return 0, 0, 0, false
	}
	start = skipSpace(s, i+1)
	if start, end, ok = quoted(s, start); ok {
		return name, start, end, true
	}
	m := bareRE.FindStringIndex(s[start:])
	if m == nil {
		return 0, 0, 0, false
	}
	return name, start, start + m[1], true
}

// field finds the quoted value in name: "value", as in JSON and YAML:
//
//	(?i)(["']?\b(?:password|...)\b["']?\s*:\s*)(?:"..."|'...')
func field(s string, done, i int) (match, start, end int, ok bool) {
	nameEnd := done + len(trimRight(s[done:i]))
	if nameEnd > done && (s[nameEnd-1] == '"' || s[nameEnd-1] == '\'') {
		nameEnd--
	}
	name := len(strings.TrimRightFunc(s[:nameEnd], isWord))
	if name < done || !fieldRE.MatchString(s[name:nameEnd]) {
		return 0, 0, 0, false
	}
	match = name
	if name > done && (s[name-1] == '"' || s[name-1] == '\'') {
		match--
	}
	start, end, ok = quoted(s, skipSpace(s, i+1))
	return match, start, end, ok
}

const redacted = "[REDACTED"

// quoted matches a quoted value at from, unless an earlier rule or pass has
// already replaced it.
func quoted(s string, from int) (start, end int, ok bool) {
	m := quotedRE.FindStringIndex(s[from:])
	if m == nil {
		return from, from, false
	}
	value := s[from+1 : from+m[1]]
	if len(value) > len(redacted) && strings.EqualFold(value[:len(redacted)], redacted) {
		return from, from, false
	}
	return from, from + m[1], true
}

// isSpace is Python's \s: unicode.IsSpace plus the four ASCII separators.
func isSpace(r rune) bool { return r >= 0x1c && r <= 0x1f || unicode.IsSpace(r) }

func trimRight(s string) string { return strings.TrimRightFunc(s, isSpace) }

func skipSpace(s string, i int) int {
	return len(s) - len(strings.TrimLeftFunc(s[i:], isSpace))
}

// isNameRune is Python's (?i)[a-z0-9_-], which folds four non-ASCII letters in.
func isNameRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		return true
	}
	return r == 0x130 || r == 0x131 || r == 0x17f || r == 0x212a
}

// isWord is Python's \w.
func isWord(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// boundary is Python's \b at byte offset i of s.
func boundary(s string, i int) bool {
	before, after := false, false
	if i > 0 {
		r, _ := utf8.DecodeLastRuneInString(s[:i])
		before = isWord(r)
	}
	if i < len(s) {
		r, _ := utf8.DecodeRuneInString(s[i:])
		after = isWord(r)
	}
	return before != after
}
