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
)

// Version is part of every ingest recipe: bump it when a pattern changes, so
// sources filed under the old patterns are filed again.
const Version = 1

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
var rules = []func(string) string{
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
	func(s string) string { return bySeparator(s, "url-password", "://", urlPassword) },
	func(s string) string { return bySeparator(s, "assignment", "=", assignment) },
	func(s string) string { return bySeparator(s, "assignment", ":", field) },
}

// Text returns s with recognised secrets replaced by a [REDACTED:kind] label.
func Text(s string) string {
	out, _ := Secrets(s)
	return out
}

// Secrets is Text, also reporting whether anything was replaced.
func Secrets(s string) (string, bool) {
	out := s
	for _, rule := range rules {
		out = rule(out)
	}
	return out, out != s
}

var privateKeyRE = regexp.MustCompile(
	`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?s:.*?)(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|\z)`)

func privateKey(s string) string {
	return privateKeyRE.ReplaceAllLiteralString(s, "[REDACTED:private-key]")
}

// token builds the rule for secrets known by their prefix. RE2 is slow to scan
// for an alternation, so it only runs when one of the literals is present.
func token(kind, pattern string, literals ...string) func(string) string {
	re := regexp.MustCompile(pattern)
	return func(s string) string {
		for _, lit := range literals {
			if strings.Contains(s, lit) {
				return replace(s, kind, re)
			}
		}
		return s
	}
}

// (?!\[REDACTED) is implied here: a token cannot hold a "[".
var bearerRE = regexp.MustCompile(
	`(?i)\b(bearer[` + ws + `]+)[A-Za-z0-9._~+/=` + fold + `-]{16,}`)

func bearer(s string) string {
	const word = "bearer"
	for i := 0; i+len(word) <= len(s); i++ {
		if s[i]|0x20 == 'b' && strings.EqualFold(s[i:i+len(word)], word) {
			return replace(s, "bearer-token", bearerRE)
		}
	}
	return s
}

// replace labels every match of re whose ends are word boundaries in the
// Unicode sense too. Group 1, if there is one, stays in front of the label.
//
// RE2's \b in the patterns is only a filter. Every token here starts with an
// ASCII letter, so wherever Python sees a boundary RE2 does as well. An end
// needs no check of its own unless the pattern asks for one: the open-ended
// classes may stop in the middle of a word.
func replace(s, kind string, re *regexp.Regexp) string {
	closed := strings.HasSuffix(re.String(), `\b`)
	e := editor{s: s, kind: kind}
	for pos := 0; ; {
		m := re.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			return e.finish()
		}
		start, end := pos+m[0], pos+m[1]
		if !boundary(s, start) || closed && !boundary(s, end) {
			pos = start + 1
			continue
		}
		if len(m) > 2 {
			start = pos + m[3]
		}
		e.label(start, end)
		pos = end
	}
}

// editor collects the replacements made in s.
type editor struct {
	s, kind string
	b       strings.Builder
	done    int // s is copied or replaced up to here
}

func (e *editor) label(start, end int) {
	e.b.WriteString(e.s[e.done:start])
	e.b.WriteString("[REDACTED:" + e.kind + "]")
	e.done = end
}

func (e *editor) finish() string {
	if e.done == 0 {
		return e.s
	}
	e.b.WriteString(e.s[e.done:])
	return e.b.String()
}

// bySeparator labels the values that find reports. find gets the index of one
// separator and the index before which s is already dealt with.
func bySeparator(s, kind, sep string, find func(s string, done, i int) (start, end int, ok bool)) string {
	e := editor{s: s, kind: kind}
	for pos := 0; ; {
		i := strings.Index(s[pos:], sep)
		if i < 0 {
			return e.finish()
		}
		i += pos
		pos = i + len(sep)
		if start, end, ok := find(s, e.done, i); ok {
			e.label(start, end)
			pos = end
		}
	}
}

var userPasswordRE = regexp.MustCompile(`^[^` + ws + `:/@]+:([^` + ws + `@/]{3,})@`)

// urlPassword finds the password in scheme://user:password@host:
//
//	(\b[a-z][a-z0-9+.-]*://[^\s:/@]+:)(?!\[REDACTED)[^\s@/]{3,}(?=@)
func urlPassword(s string, done, i int) (start, end int, ok bool) {
	scheme := false
	for p := i - 1; p >= done && isSchemeByte(s[p]) && !scheme; p-- {
		scheme = s[p] >= 'a' && s[p] <= 'z' && boundary(s, p)
	}
	if !scheme {
		return 0, 0, false
	}
	after := i + len("://")
	m := userPasswordRE.FindStringSubmatchIndex(s[after:])
	if m == nil || strings.HasPrefix(s[after+m[2]:], redacted) {
		return 0, 0, false
	}
	return after + m[2], after + m[3], true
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
func assignment(s string, done, i int) (start, end int, ok bool) {
	nameEnd := done + len(trimRight(s[done:i]))
	name := done + len(strings.TrimRightFunc(s[done:nameEnd], isNameRune))
	for name < nameEnd && !boundary(s, name) {
		_, size := utf8.DecodeRuneInString(s[name:])
		name += size
	}
	if !assignedRE.MatchString(s[name:nameEnd]) {
		return 0, 0, false
	}
	start = skipSpace(s, i+1)
	if start, end, ok = quoted(s, start); ok {
		return start, end, true
	}
	m := bareRE.FindStringIndex(s[start:])
	if m == nil {
		return 0, 0, false
	}
	return start, start + m[1], true
}

// field finds the quoted value in name: "value", as in JSON and YAML:
//
//	(?i)(["']?\b(?:password|...)\b["']?\s*:\s*)(?:"..."|'...')
func field(s string, done, i int) (start, end int, ok bool) {
	nameEnd := done + len(trimRight(s[done:i]))
	if nameEnd > done && (s[nameEnd-1] == '"' || s[nameEnd-1] == '\'') {
		nameEnd--
	}
	name := len(strings.TrimRightFunc(s[:nameEnd], isWord))
	if name < done || !fieldRE.MatchString(s[name:nameEnd]) {
		return 0, 0, false
	}
	return quoted(s, skipSpace(s, i+1))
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
