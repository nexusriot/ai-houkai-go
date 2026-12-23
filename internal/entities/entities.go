// Package entities finds the names a memory mentions: products, people, files,
// identifiers.
//
// Pure pattern matching over a table (entities.en.json), so the same text always
// gives the same list. What makes the result usable is mostly what it leaves
// out: a name every project has ("utils", "README", "app.js") says nothing about
// which memories belong together.
package entities

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Limits on a memory's list, and the separator it is stored with.
const (
	MaxEntities  = 25
	MaxNameChars = 120
	Separator    = ";"
)

// Env switches automatic extraction on or off, over the configuration.
const Env = "AI_HOUKAI_AUTO_ENTITIES"

// RE2's \w and \s are ASCII-only; these are the Unicode-aware members of a
// character class.
const (
	word  = `\p{L}\p{N}_`
	space = `\s\x0b\x1c-\x1f\x{85}\p{Z}`
)

// mask stands where a name was taken out, so that nothing is found twice and
// no two neighbours are read as one.
const mask = " \ufffc "

var (
	plainWord  = regexp.MustCompile(`^[a-z]{2,12}$`)
	constant   = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,15}$`)
	oneSegment = regexp.MustCompile(`^/[` + word + `-]+/?$`)
	opaque     = regexp.MustCompile(`^[A-Za-z0-9+/=_-]{24,}$`)
	hexDigits  = regexp.MustCompile(`^[0-9a-fA-F-]{7,}$`)
	twoWords   = regexp.MustCompile(`[A-Za-z]{4,}[_-][A-Za-z]{3,}`)

	// For these, group 1 is what matched; anything after it stands in for the
	// lookahead RE2 lacks (see substitute).
	url        = regexp.MustCompile(`(https?://[^` + space + `]+)`)
	quoted     = regexp.MustCompile("(`[^`" + space + "]{2,80}`)")
	identifier = regexp.MustCompile(strings.ReplaceAll(`(`+
		`[~.]{0,2}/?(?:[\w.-]+/)+[\w.-]+\.[A-Za-z][A-Za-z0-9]{0,5}`+ // a/path.ext
		`|[A-Za-z_][\w-]*(?:\.[A-Za-z_][\w]*)+`+ // dotted.name, file.ext
		`|[A-Za-z][A-Za-z0-9]*_[\w]+`+ // snake_case
		`|[A-Za-z]*[a-z0-9][A-Z][\w]*`+ // CamelCase
		`)(?:[^\w/]|$)`, `\w`, word))

	// What precedes the first word of a sentence. The second form is for a
	// window that opens the text.
	afterStop   = regexp.MustCompile(`(?:[.!?:;][` + space + `]+|\n)` + sentenceGap)
	onlyBullets = regexp.MustCompile(`^` + sentenceGap)

	possessive = regexp.MustCompile(`['’]s$`)
)

const (
	sentenceGap  = `[` + space + `>*#\-\p{Nd}.)("'“‘\[]*$`
	windowRunes  = 40 // how far back a sentence start is looked for
	trimmedPunct = `.,;:()[]{}'"`
)

//go:embed entities.en.json
var tableJSON []byte

type set map[string]bool

type patterns struct {
	extensions, stoplist, namespaces, notNames set
	properNoun                                 *regexp.Regexp
}

var table = loadTable()

func loadTable() patterns {
	var raw struct {
		Extensions []string `json:"source_extensions"`
		Stoplist   []string `json:"stoplist"`
		Namespaces []string `json:"library_namespaces"`
		NotNames   []string `json:"not_names"`
		ProperNoun string   `json:"proper_noun"`
	}
	if err := json.Unmarshal(tableJSON, &raw); err != nil {
		panic("entities: entities.en.json: " + err.Error())
	}
	toSet := func(items []string) set {
		s := make(set, len(items))
		for _, i := range items {
			s[i] = true
		}
		return s
	}
	return patterns{
		extensions: toSet(raw.Extensions),
		stoplist:   toSet(raw.Stoplist),
		namespaces: toSet(raw.Namespaces),
		notNames:   toSet(raw.NotNames),
		// \w only ever appears inside a class there.
		properNoun: regexp.MustCompile(strings.ReplaceAll(raw.ProperNoun, `\w`, word)),
	}
}

// Fold returns s with case differences removed (full Unicode case folding).
func Fold(s string) string { return strings.Map(foldCherokee, cases.Fold().String(s)) }

// foldCherokee undoes the lower-casing of the one script that Unicode folds to
// upper case; x/text gets it the other way round.
func foldCherokee(r rune) rune {
	switch {
	case r >= 0xab70 && r <= 0xabbf:
		return r - 0xab70 + 0x13a0
	case r >= 0x13f8 && r <= 0x13fd:
		return r - 8
	}
	return r
}

// Key is the form in which two spellings of one name are equal.
//
// Case and spacing do not count, and neither does the directory or the known
// extension of a source file: "src/Main.zig" and "main" are the same.
func Key(name string) string {
	text := collapse(Fold(norm.NFC.String(name)))
	leaf := strings.TrimRight(strings.ReplaceAll(text, `\`, "/"), "/")
	leaf = leaf[strings.LastIndexByte(leaf, '/')+1:]
	dot := strings.LastIndexByte(leaf, '.')
	if dot > 0 && table.extensions[leaf[dot+1:]] {
		return leaf[:dot]
	}
	if strings.Contains(text, "/") && dot >= 0 {
		return leaf
	}
	return text
}

// IsGeneric reports whether name is one that every project has.
func IsGeneric(name string) bool {
	text := strings.TrimFunc(name, isSpace)
	low := lower(strings.TrimRight(text, "/"))
	hasDigit := strings.ContainsAny(text, "0123456789")
	switch {
	case utf8.RuneCountInString(text) < 2,
		table.stoplist[low],
		plainWord.MatchString(text),
		constant.MatchString(text),
		oneSegment.MatchString(text),
		!strings.ContainsFunc(text, unicode.IsLetter),
		hasDigit && opaque.MatchString(text) && !twoWords.MatchString(text),
		hasDigit && hexDigits.MatchString(text):
		return true
	}
	leaf := low[strings.LastIndexByte(low, '/')+1:]
	dot := strings.LastIndexByte(leaf, '.')
	if dot < 0 {
		return false
	}
	if table.extensions[leaf[dot+1:]] {
		return table.stoplist[leaf[:dot]] || table.stoplist[leaf]
	}
	head, _, _ := strings.Cut(low, ".")
	return leaf == low && table.namespaces[head]
}

// Extract returns the names text mentions, sorted, at most MaxEntities.
// registry may be nil.
func Extract(text string, registry *Registry) []string {
	var names []string
	if registry != nil {
		if known := registry.pattern(); known != nil {
			text = substitute(known, text, func(prev rune) bool { return !isWord(prev) },
				func(m string) { names = append(names, registry.Canonical(m)) })
		}
	}
	for _, name := range candidates(text) {
		if registry != nil {
			name = registry.Canonical(name)
		}
		if !strings.Contains(name, Separator) &&
			utf8.RuneCountInString(name) <= MaxNameChars && !IsGeneric(name) {
			names = append(names, name)
		}
	}
	if registry != nil {
		names = slices.DeleteFunc(names, registry.IsBlocked)
	}
	return Normalize(names)
}

// Auto returns the extractor a front end should use, or nil for none: the
// environment decides, then its configuration.
func Auto(configured bool) func(string) []string {
	on := configured
	if raw := lower(strings.TrimFunc(os.Getenv(Env), isSpace)); raw != "" {
		on = slices.Contains([]string{"1", "true", "yes", "on"}, raw)
	}
	if !on {
		return nil
	}
	return func(text string) []string { return Extract(text, nil) }
}

// candidates returns names found by shape alone, in order of appearance per
// kind.
func candidates(text string) []string {
	var found []string
	take := func(name string, atLeast int) {
		name = strings.Trim(name, trimmedPunct)
		if utf8.RuneCountInString(name) >= atLeast {
			found = append(found, name)
		}
	}
	text = substitute(url, text, func(prev rune) bool { return !isWord(prev) }, nil)
	text = substitute(quoted, text, nil, func(m string) { take(m[1:len(m)-1], 2) })
	text = substitute(identifier, text,
		func(prev rune) bool { return !isWord(prev) && !strings.ContainsRune(`./\-`, prev) },
		func(m string) { take(m, 4) })

	var opening []string // single words that a capital may only begin
	counts := map[string]int{}
	for _, at := range table.properNoun.FindAllStringIndex(text, -1) {
		words := strings.FieldsFunc(text[at[0]:at[1]], isSpace)
		for i, w := range words {
			words[i] = strings.Trim(possessive.ReplaceAllString(w, ""), "-'’&+")
		}
		first := opensSentence(text[:at[0]])
		for len(words) > 0 && table.notNames[lower(words[0])] {
			words = words[1:]
			first = false
		}
		for len(words) > 0 && table.notNames[lower(words[len(words)-1])] {
			words = words[:len(words)-1]
		}
		name := strings.Join(words, " ")
		if utf8.RuneCountInString(name) < 2 {
			continue
		}
		counts[name]++
		if first && len(words) == 1 {
			opening = append(opening, name)
		} else {
			found = append(found, name)
		}
	}
	for _, name := range opening {
		if counts[name] > 1 {
			found = append(found, name)
		}
	}
	return found
}

// opensSentence reports whether what follows before starts a sentence, judged
// by the last windowRunes characters.
func opensSentence(before string) bool {
	start := len(before)
	for i := 0; i < windowRunes && start > 0; i++ {
		_, size := utf8.DecodeLastRuneInString(before[:start])
		start -= size
	}
	return afterStop.MatchString(before[start:]) ||
		start == 0 && onlyBullets.MatchString(before)
}

// substitute replaces every match of re's first group by mask and passes it to
// take. It supplies the lookarounds RE2 lacks: a match counts only where after
// accepts the character before it (nil accepts all, and so does the start of
// the text), and whatever re matches beyond group 1 is looked at but not
// consumed.
func substitute(re *regexp.Regexp, text string, after func(rune) bool, take func(string)) string {
	var out strings.Builder
	copied, pos := 0, 0
	for pos < len(text) {
		at := re.FindStringSubmatchIndex(text[pos:])
		if at == nil {
			break
		}
		start, end := pos+at[2], pos+at[3]
		if ok := func(i int) bool {
			if after == nil || i == 0 {
				return true
			}
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			return after(prev)
		}; !ok(start) {
			// Skip on to the next place a match may start, not just by one
			// character: a long token would cost its length squared.
			for pos = start; pos < len(text) && !ok(pos); {
				_, size := utf8.DecodeRuneInString(text[pos:])
				pos += size
			}
			continue
		}
		if take != nil {
			take(text[start:end])
		}
		out.WriteString(text[copied:start])
		out.WriteString(mask)
		copied, pos = end, end
	}
	out.WriteString(text[copied:])
	return out.String()
}

// Normalize deduplicates names by Key, keeping the first spelling, then sorts
// and caps them. The result is never nil.
func Normalize(names []string) []string {
	seen := make(set, len(names))
	type entry struct{ fold, name string }
	kept := make([]entry, 0, len(names))
	for _, name := range names {
		if key := Key(name); !seen[key] {
			seen[key] = true
			kept = append(kept, entry{Fold(name), name})
		}
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].fold != kept[j].fold {
			return kept[i].fold < kept[j].fold
		}
		return kept[i].name < kept[j].name
	})
	out := make([]string, 0, min(len(kept), MaxEntities))
	for _, e := range kept[:cap(out)] {
		out = append(out, e.name)
	}
	return out
}

// Check validates and normalizes a caller's own list; the error names the
// problem.
func Check(names []string) ([]string, error) {
	clean := make([]string, 0, len(names))
	for _, name := range names {
		collapsed := collapse(name)
		if collapsed == "" {
			return nil, errors.New("entities must be non-empty strings")
		}
		if strings.Contains(name, Separator) || strings.Contains(name, "\n") {
			return nil, fmt.Errorf("entity %s must not contain '%s' or a newline", quote(name), Separator)
		}
		if utf8.RuneCountInString(name) > MaxNameChars {
			return nil, fmt.Errorf("entity names are limited to %d characters", MaxNameChars)
		}
		clean = append(clean, collapsed)
	}
	return Normalize(clean), nil
}

// quote shows name on one line, in single quotes.
func quote(name string) string {
	q := strconv.Quote(name)
	return "'" + strings.ReplaceAll(q[1:len(q)-1], `\"`, `"`) + "'"
}

// Overlap is how much of a query's names one member of a pool mentions.
type Overlap struct {
	Share float64  // between 0 and 1
	Names []string // in query order, as the member spells them
}

// IDFOverlap scores each member of pool against the query's names. A name
// weighs more the fewer members mention it, counted over the pool itself.
func IDFOverlap(query []string, pool [][]string) []Overlap {
	rows := make([]map[string]string, len(pool))
	for i, names := range pool {
		rows[i] = make(map[string]string, len(names))
		for _, n := range names {
			rows[i][Key(n)] = n
		}
	}
	var keys []string
	idf := map[string]float64{}
	total := 0.0
	for _, name := range query {
		key := Key(name)
		if _, dup := idf[key]; dup {
			continue
		}
		df := 0.0
		for _, row := range rows {
			if _, ok := row[key]; ok {
				df++
			}
		}
		keys = append(keys, key)
		idf[key] = math.Log(1 + (float64(len(rows))-df+0.5)/(df+0.5))
		total += idf[key]
	}
	out := make([]Overlap, len(rows))
	for i, row := range rows {
		out[i].Names = []string{}
		share := 0.0
		for _, key := range keys {
			if name, ok := row[key]; ok {
				share += idf[key]
				out[i].Names = append(out[i].Names, name)
			}
		}
		if total > 0 {
			out[i].Share = share / total
		}
	}
	return out
}

// isSpace is unicode.IsSpace plus the four ASCII separators Python also counts.
func isSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// collapse trims s and turns every run of whitespace into one space.
func collapse(s string) string { return strings.Join(strings.FieldsFunc(s, isSpace), " ") }

// lower is strings.ToLower, except that a dotted capital I keeps its dot and so
// never equals a plain "i".
func lower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "İ", "i\u0307"))
}
