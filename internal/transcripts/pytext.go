package transcripts

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// The transcripts this package renders are hashed and compared with ones the
// Python implementation rendered, so its string semantics are reproduced here
// wherever Go's differ.

// wsClass is Python's \s as the inside of an RE2 character class.
const wsClass = `\t-\r\x1c-\x20\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

// isSpace is str.isspace: unicode.IsSpace plus the four ASCII separators.
func isSpace(r rune) bool {
	return r >= 0x1c && r <= 0x1f || unicode.IsSpace(r)
}

func strip(s string) string  { return strings.TrimFunc(s, isSpace) }
func lstrip(s string) string { return strings.TrimLeftFunc(s, isSpace) }
func rstrip(s string) string { return strings.TrimRightFunc(s, isSpace) }

// flatten is " ".join(s.split()).
func flatten(s string) string { return strings.Join(strings.FieldsFunc(s, isSpace), " ") }

// lower is str.lower as far as this package can see it: the one letter whose
// lowercase form is two code points matters, a final sigma does not.
func lower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "\u0130", "i\u0307"))
}

// splitLines is str.splitlines, which breaks on more than "\n".
func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, s[start:i])
			i += size
			if r == '\r' && i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
		default:
			i += size
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// cutRunes returns the first n code points of s, and whether that cut any off.
func cutRunes(s string, n int) (string, bool) {
	for i := range s {
		if n == 0 {
			return s[:i], true
		}
		n--
	}
	return s, false
}

// decodeReplace is bytes.decode("utf-8", "replace"): one U+FFFD per maximal
// ill-formed subsequence, where strings.ToValidUTF8 would merge whole runs.
func decodeReplace(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	var b strings.Builder
	b.Grow(len(data))
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r == utf8.RuneError && size == 1 {
			size = badLen(data[i:])
		}
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

// badLen is how many bytes at the start of p belong to one ill-formed sequence.
func badLen(p []byte) int {
	lo, hi, need := byte(0x80), byte(0xbf), 0
	switch c := p[0]; {
	case c >= 0xc2 && c <= 0xdf:
		need = 1
	case c >= 0xe0 && c <= 0xef:
		need = 2
		if c == 0xe0 {
			lo = 0xa0
		} else if c == 0xed {
			hi = 0x9f
		}
	case c >= 0xf0 && c <= 0xf4:
		need = 3
		if c == 0xf0 {
			lo = 0x90
		} else if c == 0xf4 {
			hi = 0x8f
		}
	}
	n := 1
	for n <= need && n < len(p) && p[n] >= lo && p[n] <= hi {
		n++
		lo, hi = 0x80, 0xbf
	}
	return n
}
