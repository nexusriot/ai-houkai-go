// Package sanitize reduces an over-long recall query to the question it
// contains.
//
// Agents paste whole prompts into the query argument. The embedding of a
// 2 000-character prompt is dominated by its boilerplate, and retrieval
// collapses. The last question, or failing that the last sentence, is almost
// always what was meant.
package sanitize

import (
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits, in code points.
const (
	SafeQueryChars = 200 // at or below: passthrough
	MaxQueryChars  = 250 // hard cap on what is embedded
	MinQueryChars  = 10  // an extracted piece shorter than this is rejected
)

// Env turns the remote default off with a value such as "0".
const Env = "AI_HOUKAI_SANITIZE_QUERY"

// How a clean query was derived.
const (
	Passthrough        = "passthrough"
	QuestionExtraction = "question_extraction"
	TailSentence       = "tail_sentence"
	TailTruncation     = "tail_truncation"
)

// Result is a cleaned query and how it was derived.
type Result struct {
	Clean          string `json:"clean"`
	Method         string `json:"method"`
	OriginalLength int    `json:"original_length"`
	Truncated      bool   `json:"truncated"`
}

// ToMap returns the result under its JSON keys, for an explain payload.
func (r Result) ToMap() map[string]any {
	return map[string]any{
		"clean":           r.Clean,
		"method":          r.Method,
		"original_length": r.OriginalLength,
		"truncated":       r.Truncated,
	}
}

// RemoteDefault reports whether the remote surfaces clean queries unless told
// otherwise. On, because it only changes queries that were already failing.
func RemoteDefault() bool {
	switch strings.ToLower(strip(os.Getenv(Env))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// Query returns the part of raw worth embedding. A query of SafeQueryChars
// characters or fewer is only stripped.
func Query(raw string) Result {
	text, length := strip(raw), utf8.RuneCountInString(raw)
	if utf8.RuneCountInString(text) <= SafeQueryChars {
		return Result{text, Passthrough, length, false}
	}

	pieces := segments(text)
	for i := len(pieces) - 1; i >= 0; i-- {
		s := strip(pieces[i])
		if (strings.HasSuffix(s, "?") || strings.HasSuffix(s, "？")) && fits(s) {
			return Result{s, QuestionExtraction, length, true}
		}
	}

	// "Last line with min <= len <= max", not merely the last one: a trailing
	// signature or a stray bracket must not force a blind cut.
	lines := strings.FieldsFunc(text, isLineBreak)
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strip(lines[i]); fits(line) {
			return Result{line, TailSentence, length, line != text}
		}
	}

	clean := tail(text)
	return Result{clean, TailTruncation, length, clean != text}
}

func fits(s string) bool {
	n := utf8.RuneCountInString(s)
	return MinQueryChars <= n && n <= MaxQueryChars
}

// segments splits text at newlines and sentence ends. Latin terminators need a
// following space ("v1.2" is not a sentence end); the CJK ones are written
// without one.
func segments(text string) []string {
	var out []string
	runes := []rune(text)
	start := 0
	for i := 1; i < len(runes); {
		end := i
		switch prev := runes[i-1]; {
		case runes[i] == '\n':
			for end < len(runes) && runes[end] == '\n' {
				end++
			}
		case strings.ContainsRune(".!?", prev):
			for end < len(runes) && isSpace(runes[end]) {
				end++
			}
		}
		if end > i || strings.ContainsRune("。！？", runes[i-1]) {
			out = append(out, string(runes[start:i]))
			start = end
		}
		i = max(end, i+1)
	}
	return append(out, string(runes[start:]))
}

// tail returns the last MaxQueryChars characters, without a split first word.
func tail(text string) string {
	runes := []rune(text)
	cut := len(runes) - MaxQueryChars
	if cut <= 0 {
		return text
	}
	end := runes[cut:]
	if !isSpace(runes[cut-1]) && !isSpace(end[0]) {
		// The cut landed inside a word: drop the fragment, unless that is all
		// there is (an unbroken blob, or a script written without spaces).
		for i, r := range end {
			if isSpace(r) {
				if len(end)-(i+1) >= MinQueryChars {
					end = end[i+1:]
				}
				break
			}
		}
	}
	return strip(string(end))
}

func strip(s string) string { return strings.TrimFunc(s, isSpace) }

// isSpace is unicode.IsSpace plus the four ASCII separators Python also counts.
func isSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

// isLineBreak reports the line boundaries of Python's str.splitlines.
func isLineBreak(r rune) bool {
	return r >= '\n' && r <= '\r' || r >= 0x1c && r <= 0x1e ||
		r == 0x85 || r == 0x2028 || r == 0x2029
}
