// Package cards writes the text of a source card: one short index memory per
// ingested source, linked to its chunks.
//
// A card gives a source as a whole something to be found by. It never answers
// for its chunks. Only the text is made here; the store keeps the card itself.
package cards

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/entities"
)

// Tag marks a card among memories.
const Tag = "card"

// Limits of a card and of the sources that get one; lengths in code points.
const (
	MaxChars      = 600
	MaxLinks      = 50
	MaxImportance = 0.6
	MinChunks     = 3
	MaxPhrases    = 8
	TitleChars    = 80
)

const (
	phraseChars    = 60
	mentionsPrefix = "Mentions: "
	// space holds the Unicode-aware members of \s, which RE2 keeps to ASCII.
	space = `\s\x0b\x1c-\x1f\x{85}\p{Z}`
)

//go:embed card_patterns.json
var patternsJSON []byte

var (
	heading  = regexp.MustCompile(`(?m)^#{1,6}[ \t]+(.+?)[ \t#]*$`)
	question = regexp.MustCompile(`(?m)^> ?([^` + space + `].*)$`)

	action                    *regexp.Regexp // group 1: up to seven words after the verb
	leadingWords, endingWords = map[string]bool{}, map[string]bool{}
)

func init() {
	var raw struct {
		Verbs   []string `json:"action_verbs"`
		Leading []string `json:"leading_words"`
		Ending  []string `json:"ending_words"`
	}
	if err := json.Unmarshal(patternsJSON, &raw); err != nil {
		panic("cards: card_patterns.json: " + err.Error())
	}
	action = regexp.MustCompile(`(?i)\b(?:` + strings.Join(raw.Verbs, "|") +
		`)[ \t]+((?:[\w./'-]+[ \t]*){1,7})`)
	for _, w := range raw.Leading {
		leadingWords[w] = true
	}
	for _, w := range raw.Ending {
		endingWords[w] = true
	}
}

// Chunk is what a card needs to know of one memory of its source.
type Chunk struct {
	Text      string
	Entities  []string
	CreatedAt float64 // Unix seconds
}

// Source is the source a card is filed under.
func Source(source string) string { return "card:" + source }

// BuildText returns the text of a card, from the chunks alone. topics replaces
// the phrases found in them; nil means none were given, while an empty slice
// leaves the topics out. Without chunks there is no card, and the text is "".
func BuildText(source string, chunks []Chunk, topics []string) string {
	if len(chunks) == 0 {
		return ""
	}
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	body := strings.Join(texts, "\n")

	scheme, name, _ := strings.Cut(source, ":")
	var headings []string
	if scheme != "transcript" {
		for _, m := range heading.FindAllStringSubmatch(body, -1) {
			headings = append(headings, m[1])
		}
	}
	title := name
	if len(headings) > 0 {
		title = headings[0]
	} else if m := question.FindStringSubmatch(body); scheme == "transcript" && m != nil {
		title = m[1]
	} else if scheme == "file" {
		title = baseName(name)
	}
	title = short(title, TitleChars)

	if topics == nil {
		if len(headings) > 0 {
			topics = append(topics, headings[1:]...)
		}
		topics = append(topics, doneThings(body)...)
	}
	var phrases []string
	for _, p := range unique(topics, MaxPhrases+1) {
		if entities.Fold(p) != entities.Fold(title) {
			phrases = append(phrases, p)
		}
	}
	phrases = phrases[:min(len(phrases), MaxPhrases)]
	mentions := mentioned(chunks)
	mentions = mentions[:min(len(mentions), MaxPhrases)]

	first, last := chunks[0].CreatedAt, chunks[0].CreatedAt
	for _, c := range chunks {
		first, last = min(first, c.CreatedAt), max(last, c.CreatedAt)
	}
	span := fmt.Sprintf("Span: %s – %s, %d chunks", day(first), day(last), len(chunks))

	// The lists give way before the dates do.
	room := MaxChars - utf8.RuneCountInString(title) - utf8.RuneCountInString(span) - 3
	lines := []string{title}
	for _, list := range []struct {
		label string
		items []string
	}{{"Topics: ", phrases}, {mentionsPrefix, mentions}} {
		for items := list.items; len(items) > 0; items = items[:len(items)-1] {
			line := list.label + strings.Join(items, ", ")
			if n := utf8.RuneCountInString(line); n <= room {
				lines = append(lines, line)
				room -= n + 1
				break
			}
		}
	}
	return strings.Join(append(lines, span), "\n")
}

// Mentions reads the names back from a card's text: they are the card's own
// entities.
func Mentions(text string) []string {
	names := []string{}
	for _, line := range strings.Split(text, "\n") {
		rest, ok := strings.CutPrefix(line, mentionsPrefix)
		if !ok {
			continue
		}
		for _, n := range strings.Split(rest, ",") {
			if n = strings.TrimFunc(n, isSpace); n != "" {
				names = append(names, n)
			}
		}
	}
	return names
}

// mentioned lists the chunks' entities, the most frequent first.
func mentioned(chunks []Chunk) []string {
	counts, names := map[string]int{}, map[string]string{}
	var keys []string
	for _, c := range chunks {
		for _, e := range c.Entities {
			key := entities.Key(e)
			if counts[key]++; counts[key] == 1 {
				names[key] = e
				keys = append(keys, key)
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	out := make([]string, len(keys))
	for i, key := range keys {
		out[i] = names[key]
	}
	return out
}

// doneThings returns what an action verb was applied to: "fixed the login page"
// gives "login page".
func doneThings(text string) []string {
	var out []string
	runes := []rune(text)
	// One ASCII byte per character, so offsets in it index runes.
	plain := strings.Map(asciiWord, text)
	for pos := 0; ; {
		at := action.FindStringSubmatchIndex(plain[pos:])
		if at == nil {
			return out
		}
		start, end := pos+at[2], pos+at[3]
		pos = start // the words may hold the next verb
		words := strings.Fields(string(runes[start:end]))
		for len(words) > 0 && leadingWords[lower(words[0])] {
			words = words[1:]
		}
		var kept []string
		for _, w := range words[:min(len(words), 4)] {
			if endingWords[lower(w)] {
				break
			}
			kept = append(kept, w)
			if strings.HasSuffix(w, ".") {
				break
			}
		}
		if len(kept) > 0 {
			out = append(out, strings.Join(kept, " "))
		}
	}
}

// asciiWord maps every character to one ASCII byte of the same class, since
// RE2's \w and \b know only ASCII. The letters ignore-case matching equates
// with an ASCII one become that letter.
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
	return 0
}

// unique cleans phrases and drops repeats that differ only in case.
func unique(phrases []string, limit int) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range phrases {
		p = strings.Trim(short(p, phraseChars), " .,:;")
		if key := entities.Fold(p); p != "" && !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}
	return out[:min(len(out), limit)]
}

// short collapses whitespace and cuts text to limit characters.
func short(text string, limit int) string {
	text = strings.Join(strings.FieldsFunc(text, isSpace), " ")
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return strings.TrimRightFunc(string(runes[:limit-1]), isSpace) + "…"
}

// baseName is the last component of a POSIX path. Unlike path.Base it is empty
// for an empty path or the root, and keeps "..".
func baseName(p string) string {
	parts := strings.Split(p, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "" && parts[i] != "." {
			return parts[i]
		}
	}
	return ""
}

func day(unix float64) string {
	return time.Unix(int64(math.Floor(unix)), 0).UTC().Format("2006-01-02")
}

// isSpace is unicode.IsSpace plus the four ASCII separators Python also counts.
func isSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

// lower is strings.ToLower, except that a dotted capital I keeps its dot and so
// never equals a plain "i".
func lower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "İ", "i\u0307"))
}
