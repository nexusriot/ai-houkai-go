package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode"

	"github.com/nexusriot/ai-houkai-go/internal/redact"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

// Version is part of every recipe: bump it when a chunker or parser change
// moves a chunk boundary, and every source is chunked again on its next ingest.
const Version = 1

// Chunker names.
const (
	ChunkerMarkdown = "markdown"
	ChunkerExchange = "exchange"
)

// Chunkers is the vocabulary for the chunker argument.
var Chunkers = []string{ChunkerMarkdown, ChunkerExchange}

// DefaultMinChars drops noise shorter than this.
const DefaultMinChars = 30

// continuationChars is how much of the question a continuation chunk repeats.
const continuationChars = 80

// DefaultMaxChars is the chunk size used when the caller names none.
func DefaultMaxChars(chunker string) int {
	if chunker == ChunkerExchange {
		return 800
	}
	return 500
}

// ChunkSpec is one chunk to file.
type ChunkSpec struct {
	Text      string
	CreatedAt *float64 // authored time; nil = now
	UserText  *string  // the user's own words in it; nil = all of it
}

// ChunkHash hashes the exact chunk text. Unlike the store's content hash it
// keeps case and whitespace, so an edit of only those is still a change.
func ChunkHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:32]
}

// RecipeHash hashes everything that decides what a source's chunks look like.
func RecipeHash(shape map[string]any) string {
	full := map[string]any{"ingest": Version, "redaction": redact.Version}
	for k, v := range shape {
		full[k] = v
	}
	raw, _ := json.Marshal(full) // map keys are sorted
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

type span struct{ start, end int }

// splitWindow returns slices covering text exactly, cut after the last
// whitespace in the back half of each window.
func splitWindow(text []rune, first, rest int) []span {
	var spans []span
	start, room := 0, first
	for len(text)-start > room {
		end := start + room
		cut := end
		for i := end - 1; i >= start+room/2; i-- {
			if unicode.IsSpace(text[i]) {
				cut = i + 1
				break
			}
		}
		spans = append(spans, span{start, cut})
		start, room = cut, rest
	}
	return append(spans, span{start, len(text)})
}

func quoteLines(s string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l == "" {
			lines[i] = ">"
		} else {
			lines[i] = "> " + l
		}
	}
	return strings.Join(lines, "\n")
}

// ChunkExchanges chunks a conversation by exchange: a user turn and the
// replies to it.
//
// An exchange over maxChars is sliced without losing text, and each later
// slice opens with the start of the question. One under minChars joins the
// chunk before it when it fits. continued reports whether any slice was given
// that repeated opening.
func ChunkExchanges(turns []transcripts.Turn, maxChars, minChars int) (chunks []ChunkSpec, continued bool) {
	var units [][]transcripts.Turn
	for _, t := range turns {
		if t.Role == "user" || len(units) == 0 {
			units = append(units, nil)
		}
		units[len(units)-1] = append(units[len(units)-1], t)
	}
	for _, unit := range units {
		asked, replies := "", unit
		if unit[0].Role == "user" && unit[0].Text != "" {
			asked, replies = unit[0].Text, unit[1:]
		}
		quoted := quoteLines(asked)
		texts := make([]string, len(replies))
		for i, t := range replies {
			texts[i] = t.Text
		}
		body := quoted
		if answer := strings.Join(texts, "\n\n"); answer != "" {
			if body != "" {
				body += "\n\n"
			}
			body += answer
		}
		runes := []rune(body)
		if n := len(chunks); len(runes) < minChars && n > 0 &&
			runeLen(chunks[n-1].Text)+2+len(runes) <= maxChars {
			last := &chunks[n-1]
			last.Text += "\n\n" + body
			user := *last.UserText + "\n" + quoted
			last.UserText = &user
			continue
		}
		lead := ""
		if asked != "" {
			flat := strings.Join(strings.Fields(asked), " ")
			lead = "> " + strings.TrimRightFunc(flat[:runeOffset(flat, continuationChars)],
				unicode.IsSpace) + "… (cont.)\n\n"
		}
		room := max(maxChars-runeLen(lead), maxChars/2, 1)
		quotedLen := runeLen(quoted)
		for _, sp := range splitWindow(runes, max(maxChars, 1), room) {
			text := string(runes[sp.start:sp.end])
			if strings.TrimSpace(text) == "" {
				continue
			}
			if sp.start > 0 && lead != "" {
				continued = true
				text = lead + text
			}
			user := ""
			if end := min(sp.end, quotedLen); end > sp.start {
				user = string(runes[sp.start:end])
			}
			chunks = append(chunks, ChunkSpec{Text: text, CreatedAt: unit[0].TS, UserText: &user})
		}
	}
	return chunks, continued
}

// ChunkSource splits plain text with the named chunker.
func ChunkSource(text, chunker string, maxChars, minChars int) []ChunkSpec {
	if chunker == ChunkerExchange {
		chunks, _ := ChunkExchanges(transcripts.QuotedTurns(text), maxChars, minChars)
		return chunks
	}
	parts := chunkText(text, maxChars, minChars)
	out := make([]ChunkSpec, len(parts))
	for i, p := range parts {
		out[i] = ChunkSpec{Text: p}
	}
	return out
}
