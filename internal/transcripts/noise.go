package transcripts

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/redact"
)

// transcript_noise.json is a copy of the Python data file.
//
//go:embed transcript_noise.json
var noiseJSON []byte

type noiseTable struct {
	Tags              []string `json:"tags"`
	LinePatterns      []string `json:"line_patterns"`
	InlinePatterns    []string `json:"inline_patterns"`
	SyntheticPrefixes []string `json:"synthetic_user_prefixes"`

	patterns []noisePattern
}

// noisePattern is a regexp with a literal every match contains. RE2 is slow to
// find that a long message has no match; looking for the literal is not.
type noisePattern struct {
	re      *regexp.Regexp
	literal string
}

// toRE2 gives the shorthands in the table their Unicode meaning. RE2 has no
// Unicode \b; every use in the table is a \b.* tail after a letter, which is
// the same as "a non-word character and the rest, or nothing before the end".
var toRE2 = strings.NewReplacer(
	`\b.*`, `(?:[^\p{L}\p{N}_\n].*)?$`,
	`\d`, `\p{Nd}`,
	`\s`, `[`+wsClass+`]`,
)

var noise = sync.OnceValue(func() *noiseTable {
	t := &noiseTable{}
	if err := json.Unmarshal(noiseJSON, t); err != nil {
		panic("transcripts: embedded transcript_noise.json: " + err.Error())
	}
	add := func(before, pattern, after string) {
		pattern = toRE2.Replace(pattern)
		literal, _ := regexp.MustCompile(pattern).LiteralPrefix()
		t.patterns = append(t.patterns, noisePattern{regexp.MustCompile(before + pattern + after), literal})
	}
	for _, p := range t.LinePatterns {
		add(`(?m)^(?:> )?`, p, `\n?`)
	}
	for _, p := range t.InlinePatterns {
		// Leading blanks are optional, so the literal is what follows them.
		blanks := `[ \t]*`
		if rest, ok := strings.CutPrefix(p, blanks); ok {
			add(blanks, rest, "")
		} else {
			add("", p, "")
		}
	}
	return t
})

var (
	blankLine   = regexp.MustCompile(`\n[` + wsClass + `]*\n`)
	manyNewline = regexp.MustCompile(`\n{4,}`)
)

// ledger names the lossy steps that changed something, in first-use order.
type ledger struct {
	names []string
}

func (l *ledger) add(name string) {
	for _, n := range l.names {
		if n == name {
			return
		}
	}
	l.names = append(l.names, name)
}

func (l *ledger) clean(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	out := text
	for _, tag := range noise().Tags {
		out = stripTag(out, tag)
	}
	for _, p := range noise().patterns {
		if strings.Contains(out, p.literal) {
			out = p.re.ReplaceAllLiteralString(out, "")
		}
	}
	if out != text {
		l.add("noise_stripped")
	}
	collapsed := manyNewline.ReplaceAllLiteralString(out, "\n\n")
	if collapsed != out {
		l.add("newline_collapse")
	}
	return strip(l.redact(collapsed))
}

func (l *ledger) redact(text string) string {
	text, hit := redact.Secrets(text)
	if hit {
		l.add("secrets_redacted")
	}
	return text
}

// stripTag removes every <tag ...>...</tag> element that starts a line,
// optionally quoted, with the blanks and the newline after it.
//
// The element must start a line and its body may not cross a blank line, so
// prose that mentions a tag is left alone and a stray open tag cannot swallow
// the messages after it. Written by hand because the body rule is a negative
// lookahead.
func stripTag(text, tag string) string {
	open, shut := "<"+tag, "</"+tag+">"
	var b strings.Builder
	done := 0  // copied or dropped up to here
	close := 0 // the first closing tag at or after the body, found lazily
	blank := 0 // a body that starts by here crosses a blank line before close
	for pos := 0; ; {
		i := strings.Index(text[pos:], open)
		if i < 0 {
			break
		}
		i += pos
		pos = i + len(open)

		start := i
		if start-2 >= done && text[start-2:start] == "> " {
			start -= 2
		}
		if start > 0 && text[start-1] != '\n' {
			continue
		}
		body := pos
		if r, _ := utf8.DecodeRuneInString(text[pos:]); r != '>' {
			gt := strings.IndexByte(text[pos:], '>')
			if gt < 0 {
				break
			}
			if !isSpace(r) {
				continue
			}
			body += gt
		}
		body++
		if close < body {
			c := strings.Index(text[body:], shut)
			if c < 0 {
				break
			}
			close = body + c
			blank = -1
			// Once per closing tag: many open tags may share one.
			if all := blankLine.FindAllStringIndex(text[body:close], -1); all != nil {
				last := text[body : body+all[len(all)-1][1]-1]
				blank = body + strings.LastIndexByte(last, '\n')
			}
		}
		if body <= blank {
			continue
		}
		end := close + len(shut)
		for end < len(text) && (text[end] == ' ' || text[end] == '\t') {
			end++
		}
		if end < len(text) && text[end] == '\n' {
			end++
		}
		b.WriteString(text[done:start])
		done, pos = end, end
	}
	if done == 0 {
		return text
	}
	b.WriteString(text[done:])
	return b.String()
}
