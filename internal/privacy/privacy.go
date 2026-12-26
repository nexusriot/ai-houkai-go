// Package privacy finds personal data in text about to be stored, and takes
// it out.
//
// Pattern-based and best-effort, like package redact: it catches the shapes in
// pii_patterns.json, checked where a check exists (Luhn for card numbers, mod
// 97 for IBANs), and nothing else. A name, an address or a number written out
// in words passes through, and so does an address spelled "name (at) host".
// It knows nothing of the store, so a client hook can use it without one.
package privacy

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/redact"
)

const (
	// Env names the variable that sets the mode.
	Env = "AI_HOUKAI_PRIVACY"
	// Secret is the kind of every credential, whatever its shape; see
	// package redact.
	Secret = "secret"
	// Tag starts the tag a memory gets for each kind it holds.
	Tag = "pii:"

	Off        = "off"
	TagMode    = "tag"
	RedactMode = "redact"
)

// Modes are the values the privacy setting takes.
var Modes = []string{Off, TagMode, RedactMode}

// Finding is one value found: its kind and where it sits, in bytes.
type Finding struct {
	Kind       string
	Start, End int
}

//go:embed pii_patterns.json
var patternsJSON []byte

// pattern is one line of pii_patterns.json, made fit for RE2.
//
// The file is the Python port's and leans on lookarounds, which RE2 lacks.
// What may not stand in front of a match is checked by hand, and so is what a
// match may not begin with. What may not follow one is part of the expression
// instead, as a character it takes or the end of the text: RE2 prefers matches
// in the order a backtracking engine tries them, so it settles on the same one.
type pattern struct {
	kind     string
	re       *regexp.Regexp // group 1 is the match
	before   charSet        // (?<![...]) or a leading \b
	guard    func(string) bool
	check    func(string) bool
	optional bool
}

// charSet is a negated lookaround's class: \w and some single characters.
type charSet struct {
	word    bool
	literal string
}

func (c charSet) has(r rune) bool {
	return c.word && isWord(r) || strings.ContainsRune(c.literal, r)
}

// not is the expression for one character outside the set, or the end.
func (c charSet) not() string {
	if !c.word && c.literal == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(`(?:[^`)
	if c.word {
		b.WriteString(`\p{L}\p{N}_`)
	}
	for _, r := range c.literal {
		fmt.Fprintf(&b, `\x{%x}`, r)
	}
	b.WriteString(`]|\z)`)
	return b.String()
}

// isWord is Python's \w.
func isWord(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

var (
	patterns     []pattern
	allKinds     []string
	defaultKinds []string

	lookbehind = regexp.MustCompile(`^\(\?<!\[([^\]]+)\]\)`)
	lookahead  = regexp.MustCompile(`\(\?!\[([^\]]+)\]\)$`)
)

var checks = map[string]func(string) bool{"luhn": luhn, "mod97": mod97, "phone": phone}

// guards stand in for the lookaheads inside a pattern, by what they are.
var guards = map[string]struct {
	strip []string
	ok    func(string) bool
}{
	"ssn": {[]string{`(?!000|666|9\d\d)`, `(?!00)`, `(?!0000)`}, ssnIssued},
}

func init() {
	var raw []struct {
		Kind     string `json:"kind"`
		Pattern  string `json:"pattern"`
		Check    string `json:"check"`
		Optional bool   `json:"optional"`
	}
	if err := json.Unmarshal(patternsJSON, &raw); err != nil {
		panic("privacy: pii_patterns.json: " + err.Error())
	}
	for _, r := range raw {
		p := pattern{kind: r.Kind, check: checks[r.Check], optional: r.Optional}
		body := r.Pattern
		if m := lookbehind.FindStringSubmatch(body); m != nil {
			p.before, body = classOf(m[1]), body[len(m[0]):]
		} else if strings.HasPrefix(body, `\b`) {
			// Every such pattern starts and ends with a word character.
			p.before, body = charSet{word: true}, body[2:]
		}
		var after charSet
		if m := lookahead.FindStringSubmatch(body); m != nil {
			after, body = classOf(m[1]), body[:len(body)-len(m[0])]
		} else if strings.HasSuffix(body, `\b`) {
			after, body = charSet{word: true}, body[:len(body)-2]
		}
		if g, ok := guards[r.Kind]; ok {
			for _, s := range g.strip {
				body = strings.Replace(body, s, "", 1)
			}
			p.guard = g.ok
		}
		if strings.Contains(body, "(?!") || strings.Contains(body, "(?<") || strings.Contains(body, `\b`) {
			panic("privacy: pii_patterns.json: a pattern RE2 cannot run: " + r.Pattern)
		}
		// Python's \d is any decimal digit, RE2's only the ASCII ones.
		body = strings.ReplaceAll(body, `\d`, `\p{Nd}`)
		p.re = regexp.MustCompile(`(` + body + `)` + after.not())
		patterns = append(patterns, p)
		if !slices.Contains(allKinds, p.kind) {
			allKinds = append(allKinds, p.kind)
		}
		if !p.optional && !slices.Contains(defaultKinds, p.kind) {
			defaultKinds = append(defaultKinds, p.kind)
		}
	}
	allKinds = append(allKinds, Secret)
	defaultKinds = append(defaultKinds, Secret)
}

func classOf(class string) charSet {
	return charSet{word: strings.Contains(class, `\w`), literal: strings.ReplaceAll(class, `\w`, "")}
}

// AllKinds is every kind that can be asked for, credentials included.
func AllKinds() []string { return slices.Clone(allKinds) }

// DefaultKinds is what is looked for unless told otherwise. An IP address is
// left out: notes about machines are full of them.
func DefaultKinds() []string { return slices.Clone(defaultKinds) }

// CheckKinds returns kinds without repeats, the defaults for nil, and an
// error naming an unknown one.
func CheckKinds(kinds []string) ([]string, error) {
	if kinds == nil {
		return DefaultKinds(), nil
	}
	chosen := []string{}
	var unknown []string
	for _, k := range kinds {
		if slices.Contains(chosen, k) {
			continue
		}
		chosen = append(chosen, k)
		if !slices.Contains(allKinds, k) {
			unknown = append(unknown, "'"+k+"'")
		}
	}
	if unknown != nil {
		return nil, fmt.Errorf("unknown PII kind(s): %s (known: %s)",
			strings.Join(unknown, ", "), strings.Join(allKinds, ", "))
	}
	return chosen, nil
}

// CheckMode returns mode, or an error when it is not one of Modes.
func CheckMode(mode string) (string, error) {
	if !slices.Contains(Modes, mode) {
		return "", fmt.Errorf("privacy must be one of: %s — got '%s'", strings.Join(Modes, ", "), mode)
	}
	return mode, nil
}

// Scan says where personal data sits in text, left to right and never
// overlapping; kinds nil means the default ones. Credentials are not located
// here: Kinds and Redact cover them.
func Scan(text string, kinds []string) []Finding {
	if kinds == nil {
		kinds = defaultKinds
	}
	plain, origin := redact.PlainView(text)
	var found []Finding
	for i := range patterns {
		p := &patterns[i]
		if !slices.Contains(kinds, p.kind) {
			continue
		}
		p.each(plain, func(start, end int) {
			if origin != nil {
				start, end = origin[start], redact.OriginEnd(text, origin, end-1)
			}
			found = append(found, Finding{p.kind, start, end})
		})
	}
	// The earliest wins, then the longest; a later one inside it is dropped.
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].Start != found[j].Start {
			return found[i].Start < found[j].Start
		}
		return found[i].End > found[j].End
	})
	kept := found[:0]
	for _, f := range found {
		if len(kept) == 0 || f.Start >= kept[len(kept)-1].End {
			kept = append(kept, f)
		}
	}
	return kept
}

// each calls yield with every match of p in s that passes its check, as a
// backtracking engine would find them with the lookarounds in place.
func (p *pattern) each(s string, yield func(start, end int)) {
	for pos := 0; pos <= len(s); {
		m := p.re.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			return
		}
		start, end := pos+m[2], pos+m[3]
		if !p.startsAt(s, start, end) {
			// Such an engine tries again one character on.
			_, size := utf8.DecodeRuneInString(s[start:])
			pos = start + max(size, 1)
			continue
		}
		if p.check == nil || p.check(s[start:end]) {
			yield(start, end)
		}
		pos = end
	}
}

// startsAt reports whether the match found from start to end may start there.
func (p *pattern) startsAt(s string, start, end int) bool {
	if start > 0 {
		if r, _ := utf8.DecodeLastRuneInString(s[:start]); p.before.has(r) {
			return false
		}
	}
	return p.guard == nil || p.guard(s[start:end])
}

// Redact returns text with what was found replaced by [REDACTED:<kind>], and
// the kinds replaced, in order of first appearance; kinds nil means the
// default ones. Redacting twice changes nothing more.
func Redact(text string, kinds []string) (string, []string) {
	if kinds == nil {
		kinds = defaultKinds
	}
	seen := []string{}
	if slices.Contains(kinds, Secret) {
		var had bool
		if text, had = redact.Secrets(text); had {
			seen = append(seen, Secret)
		}
	}
	found := Scan(text, kinds)
	if len(found) == 0 {
		return text, seen
	}
	var b strings.Builder
	at := 0
	for _, f := range found {
		b.WriteString(text[at:f.Start])
		b.WriteString("[REDACTED:" + f.Kind + "]")
		at = f.End
		if !slices.Contains(seen, f.Kind) {
			seen = append(seen, f.Kind)
		}
	}
	b.WriteString(text[at:])
	return b.String(), seen
}

// Kinds is the kinds of personal data text holds, without changing it.
func Kinds(text string, kinds []string) []string {
	_, seen := Redact(text, kinds)
	return seen
}

// digit is the value of a decimal digit of any script, or -1.
func digit(r rune) int {
	if r >= '0' && r <= '9' {
		return int(r - '0')
	}
	if r < utf8.RuneSelf || !unicode.IsDigit(r) {
		return -1
	}
	// Each script's digits are ten in a row, so a range holds whole decades.
	for _, rg := range unicode.Nd.R16 {
		if rune(rg.Lo) <= r && r <= rune(rg.Hi) {
			return int(r-rune(rg.Lo)) % 10
		}
	}
	for _, rg := range unicode.Nd.R32 {
		if rune(rg.Lo) <= r && r <= rune(rg.Hi) {
			return int(r-rune(rg.Lo)) % 10
		}
	}
	return -1
}

func digits(value string) []int {
	var out []int
	for _, r := range value {
		if d := digit(r); d >= 0 {
			out = append(out, d)
		}
	}
	return out
}

func luhn(value string) bool {
	ds := digits(value)
	if len(ds) < 13 || len(ds) > 19 {
		return false
	}
	same := true
	for _, d := range ds {
		same = same && d == ds[0]
	}
	if same {
		return false
	}
	total := 0
	for i := range ds {
		d := ds[len(ds)-1-i]
		if i%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		total += d
	}
	return total%10 == 0
}

func mod97(value string) bool {
	compact := []rune(strings.ReplaceAll(value, " ", ""))
	if len(compact) < 15 || len(compact) > 34 {
		return false
	}
	rem := 0
	for _, r := range append(compact[4:], compact[:4]...) {
		n := digit(r)
		switch {
		case n >= 0:
		case r >= 'A' && r <= 'Z':
			n = int(r-'A') + 10
		default:
			return false
		}
		if n > 9 {
			rem = rem*100 + n
		} else {
			rem = rem*10 + n
		}
		rem %= 97
	}
	return rem == 1
}

func phone(value string) bool {
	n := len(digits(value))
	return n >= 8 && n <= 15
}

// ssnIssued refuses the ranges that were never given out: the pattern's
// (?!000|666|9\d\d), (?!00) and (?!0000).
func ssnIssued(value string) bool {
	area, rest, _ := strings.Cut(value, "-")
	group, serial, _ := strings.Cut(rest, "-")
	return area != "000" && area != "666" && !strings.HasPrefix(area, "9") &&
		group != "00" && serial != "0000"
}
