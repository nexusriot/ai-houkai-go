// Package kinds sorts ingested chunks into decisions, preferences, milestones
// and problems.
//
// Regular-expression marker tables (kind_markers.json), no model. The result is
// advisory: a tag, and for decisions and preferences a better memory type than
// episodic. A tie or no match yields no kind.
package kinds

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The kinds a text can be read as.
const (
	Decision   = "decision"
	Preference = "preference"
	Milestone  = "milestone"
	Problem    = "problem"
)

// TagPrefix starts the tag a classified memory carries, e.g. "kind:decision".
const TagPrefix = "kind:"

// All lists every kind.
var All = []string{Decision, Preference, Milestone, Problem}

// minAlpha is the share of letters below which a line is output or code, not
// prose.
const minAlpha = 0.4

//go:embed kind_markers.json
var markersJSON []byte

var markers = loadMarkers()

func loadMarkers() map[string][]*regexp.Regexp {
	var raw map[string]map[string][]string
	if err := json.Unmarshal(markersJSON, &raw); err != nil {
		panic("kinds: kind_markers.json: " + err.Error())
	}
	table := map[string][]*regexp.Regexp{}
	for kind, patterns := range raw["en"] {
		for _, p := range patterns {
			table[kind] = append(table[kind], regexp.MustCompile("(?i)"+p))
		}
	}
	return table
}

// codeLine is anchored: it says how a line of code or output begins. S and W
// stand for the Unicode-aware \s and \w, which RE2 does not have.
var codeLine = regexp.MustCompile(strings.NewReplacer(
	"S", `[\s\x0b\x1c-\x1f\x{85}\p{Z}]`,
	"N", `[^\s\x0b\x1c-\x1f\x{85}\p{Z}]`,
	"W", `\p{L}\p{N}_`,
).Replace(
	`^S*(?:[$#]SN|` + "```" + `|\||[-=]{3,}|[{\[]S*["{\[]|[{}\[\]()]+S*$|[A-Z_]{2,}=|` +
		`(?:import|from|def|class|return|const|let|var|function|elif|except)S+[W{("']+` +
		`(?:S*[=({:;]|S+import(?:[^W]|$)|$)|` +
		`(?:cd|git|pip|npm|docker|curl|sudo|python3?)S+[W./-]+(?:S+-|$)|[W]+(?:\.[W]+)+\()`))

// TypeFor returns the memory type a kind implies, or "" when the kind says
// nothing about it.
func TypeFor(kind string) string {
	switch kind {
	case Decision:
		return "semantic"
	case Preference:
		return "feedback"
	}
	return ""
}

// Tag returns the tag for a kind.
func Tag(kind string) string { return TagPrefix + kind }

// Classify returns the kind text reads as, or "". The whole text is taken to be
// the author's own; see ClassifyTurn for a conversation.
func Classify(text string) string {
	p := prose(text)
	return classify(p, p)
}

// ClassifyTurn is Classify for a text only partly written by the user. Only
// userText can state a preference, so an assistant's "I prefer to check first"
// never becomes a rule.
func ClassifyTurn(text, userText string) string {
	return classify(prose(text), prose(userText))
}

func classify(all, own string) string {
	best, winners := 0, []string(nil)
	for _, kind := range All {
		in, score := all, 0
		if kind == Preference {
			in = own
		}
		for _, p := range markers[kind] {
			score += len(p.FindAllStringIndex(in, -1))
		}
		switch {
		case score > best:
			best, winners = score, []string{kind}
		case score == best:
			winners = append(winners, kind)
		}
	}
	if best == 0 {
		return ""
	}
	onlyOutcome := true
	for _, kind := range winners {
		onlyOutcome = onlyOutcome && (kind == Problem || kind == Milestone)
	}
	if onlyOutcome {
		for _, p := range markers["resolution"] {
			if p.MatchString(all) {
				return Milestone // a solved problem, however often it says "error"
			}
		}
	}
	if len(winners) == 1 {
		return winners[0]
	}
	return ""
}

// prose keeps the lines of text that are neither code nor output, in the form
// the markers are matched against.
func prose(text string) string {
	var kept []string
	fenced := false
	for _, line := range splitLines(strings.ReplaceAll(text, "’", "'")) {
		body := strings.TrimPrefix(line, "> ")
		stripped := strings.TrimFunc(body, isSpace)
		if strings.HasPrefix(stripped, "```") {
			fenced = !fenced
			continue
		}
		if fenced || stripped == "" || codeLine.MatchString(body) {
			continue
		}
		letters := 0
		for _, r := range stripped {
			if unicode.IsLetter(r) {
				letters++
			}
		}
		if float64(letters)/float64(utf8.RuneCountInString(stripped)) < minAlpha {
			continue
		}
		kept = append(kept, stripped)
	}
	return strings.Map(asciiWord, strings.Join(kept, " "))
}

// asciiWord replaces a non-ASCII word character by an ASCII one, so that RE2's
// ASCII-only \b sees the boundaries a Unicode-aware one would. The four that
// ignore-case matching equates with an ASCII letter become that letter; no
// marker contains the underscore the others become.
func asciiWord(r rune) rune {
	switch {
	case r < utf8.RuneSelf:
		return r
	case r == 'İ' || r == 'ı':
		return 'i'
	case r == 'ſ':
		return 's'
	case r == '\u212a': // Kelvin sign
		return 'k'
	case unicode.IsLetter(r) || unicode.IsNumber(r):
		return '_'
	}
	return r
}

// isSpace is unicode.IsSpace plus the four ASCII separators Python also counts.
func isSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

// splitLines splits at every line boundary Python's str.splitlines knows, without
// the empty lines, which prose has no use for.
func splitLines(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r >= '\n' && r <= '\r' || r >= 0x1c && r <= 0x1e ||
			r == 0x85 || r == 0x2028 || r == 0x2029
	})
}
