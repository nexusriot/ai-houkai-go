package hooks

import (
	"bytes"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

const (
	foldRecipe = "human-messages/1"
	recentKept = 10
	lineChars  = 160
)

// foldMessages counts user messages and keeps the latest ones, shortened.
func foldMessages(state map[string]any, line []byte) {
	if !bytes.Contains(line, []byte(`"user"`)) {
		return
	}
	text, ok := transcripts.HumanMessage(line)
	if !ok {
		return
	}
	addPrompt(state, text)
}

// addPrompt is the same for a host that hands over the prompt itself.
func addPrompt(state map[string]any, text string) {
	recent, _ := state["recent"].([]any)
	// A fresh slice, because the cursor this state was copied from shares it.
	recent = append(recent[:len(recent):len(recent)], shorten(text))
	state["count"] = number(state, "count") + 1
	state["recent"] = recent[max(0, len(recent)-recentKept):]
}

func isSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

// shorten puts text on one line of at most lineChars characters.
func shorten(text string) string {
	flat := strings.Join(strings.FieldsFunc(text, isSpace), " ")
	if runes := []rune(flat); len(runes) > lineChars {
		return strings.TrimRightFunc(string(runes[:lineChars-1]), isSpace) + "…"
	}
	return flat
}

func number(state map[string]any, name string) int {
	n, _ := state[name].(int)
	return n
}

// checkpointEntry builds a diary entry from what the user asked: no model, no
// tokens spent.
func checkpointEntry(project, session string, count int, recent []any, now time.Time) string {
	plural := "s"
	if count == 1 {
		plural = ""
	}
	if runes := []rune(session); len(runes) > 8 {
		session = string(runes[:8])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "CHECKPOINT %s | project %s | session %s | %d message%s\nRecent requests:",
		now.Format("2006-01-02"), project, session, count, plural)
	for _, m := range recent {
		fmt.Fprintf(&b, "\n- %v", m)
	}
	return b.String()
}
