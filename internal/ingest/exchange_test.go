package ingest

import (
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

func turn(role, text string) transcripts.Turn {
	return transcripts.Turn{Role: transcripts.Role(role), Text: text}
}

func chunkTexts(chunks []ChunkSpec) []string {
	out := make([]string, len(chunks))
	for i, c := range chunks {
		out[i] = c.Text
	}
	return out
}

func TestChunkExchangesPairsQuestionAndAnswer(t *testing.T) {
	ts := 12.0
	first := turn("user", "How do I deploy?\nAsking for staging.")
	first.TS = &ts
	chunks, continued := ChunkExchanges([]transcripts.Turn{
		first, turn("assistant", "Run make deploy."), turn("assistant", "Then check the logs."),
		turn("user", "And how do I roll a release back?"), turn("assistant", "Run make rollback."),
	}, 800, 30)
	if continued || len(chunks) != 2 {
		t.Fatalf("chunks = %q, continued %v", chunkTexts(chunks), continued)
	}
	if want := "> How do I deploy?\n> Asking for staging.\n\nRun make deploy.\n\nThen check the logs."; chunks[0].Text != want {
		t.Errorf("first = %q, want %q", chunks[0].Text, want)
	}
	if chunks[0].CreatedAt == nil || *chunks[0].CreatedAt != ts {
		t.Errorf("created at %v, want the question's time", chunks[0].CreatedAt)
	}
	if u := *chunks[0].UserText; strings.Contains(u, "make deploy") || !strings.Contains(u, "How do I deploy?") {
		t.Errorf("the user's own words = %q", u)
	}
}

func TestChunkExchangesJoinsAShortOne(t *testing.T) {
	chunks, _ := ChunkExchanges([]transcripts.Turn{
		turn("user", "Where are the invoices stored these days?"), turn("assistant", "In postgres."),
		turn("user", "ok"),
	}, 800, 30)
	if len(chunks) != 1 || !strings.HasSuffix(chunks[0].Text, "\n\n> ok") {
		t.Errorf("chunks = %q", chunkTexts(chunks))
	}
}

func TestChunkExchangesSlicesWithoutLoss(t *testing.T) {
	words := make([]string, 200)
	for i := range words {
		words[i] = "wörd" + strings.Repeat("x", i%7)
	}
	answer := strings.Join(words, " ")
	chunks, continued := ChunkExchanges([]transcripts.Turn{
		turn("user", "Tell me everything"), turn("assistant", answer)}, 200, 30)
	if !continued || len(chunks) < 3 {
		t.Fatalf("%d chunks, continued %v", len(chunks), continued)
	}
	whole := ""
	for i, c := range chunks {
		if n := len([]rune(c.Text)); n > 200 {
			t.Errorf("chunk %d has %d characters", i, n)
		}
		text := c.Text
		if i > 0 {
			var ok bool
			if text, ok = strings.CutPrefix(text, "> Tell me everything… (cont.)\n\n"); !ok {
				t.Errorf("chunk %d does not open with the question: %q", i, c.Text)
			}
		}
		whole += text
	}
	if whole != "> Tell me everything\n\n"+answer {
		t.Error("slicing lost text")
	}
}

func TestChunkSourceByChunker(t *testing.T) {
	text := "> Where do the invoices live nowadays?\n\nIn postgres.\n"
	if got := ChunkSource(text, ChunkerExchange, 800, 1); len(got) != 1 || got[0].UserText == nil {
		t.Errorf("as an exchange = %+v", got)
	}
	if got := ChunkSource("one\n\ntwo", "markdown", 500, 1); len(got) != 2 || got[0].UserText != nil {
		t.Errorf("as markdown = %+v", got)
	}
	if DefaultMaxChars(ChunkerExchange) != 800 || DefaultMaxChars("markdown") != 500 {
		t.Error("default sizes changed: every ingested source would be chunked anew")
	}
}

func TestHashes(t *testing.T) {
	if ChunkHash("Text") == ChunkHash("text") || len(ChunkHash("x")) != 32 {
		t.Error("a chunk hash must see case")
	}
	a := RecipeHash(map[string]any{"max": 1, "min": 2})
	if a != RecipeHash(map[string]any{"min": 2, "max": 1}) || a == RecipeHash(map[string]any{"max": 1, "min": 3}) {
		t.Error("a recipe hash must depend on the values and not on their order")
	}
}
