package eval

import (
	"reflect"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestCasesFromGaps(t *testing.T) {
	opened := func(id, text string) memory.JournalEntry {
		return memory.JournalEntry{Op: "remember", ID: id, Actor: "mcp",
			After: map[string]any{"source": memory.GapSource, "text": text}}
	}
	closed := func(gap, answer, actor string) memory.JournalEntry {
		return memory.JournalEntry{Op: "supersede", ID: gap, Actor: actor, Meta: map[string]any{"new_id": answer}}
	}
	entries := []memory.JournalEntry{
		opened("g1", "where does staging run"),
		{Op: "remember", ID: "a1", After: map[string]any{"text": "in Frankfurt"}},
		closed("g1", "a1", "mcp"),
		opened("g2", "who owns billing"),
		closed("g2", "lost", "cli"), // the answer is gone
		opened("g3", "closed by the store"),
		closed("g3", "a1", memory.GapActor),
		opened("g4", "reopened since"),
		closed("g4", "a1", "mcp"),
		{Op: "restore", ID: "g4"},
		closed("m1", "a1", "mcp"), // a memory superseded, not a gap
		opened("g5", "closed twice"),
		closed("g5", "lost", "mcp"),
		{Op: "restore", ID: "g5"},
		closed("g5", "a1", "mcp"),
	}
	known := map[string]bool{"a1": true}
	want := []HarvestedCase{
		{Query: "where does staging run", RelevantIDs: []string{"a1"}, Tags: []string{"gap"}},
		{Query: "closed twice", RelevantIDs: []string{"a1"}, Tags: []string{"gap"}},
	}
	if got := CasesFromGaps(entries, known, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("cases = %+v", got)
	}
	// A gap opened before the first entry is known by its question only.
	late := []memory.JournalEntry{closed("old", "a1", "mcp")}
	if got := CasesFromGaps(late, known, nil); len(got) != 0 {
		t.Errorf("cases = %+v", got)
	}
	if got := CasesFromGaps(late, known, map[string]string{"old": "an old question"}); len(got) != 1 || got[0].Query != "an old question" {
		t.Errorf("cases = %+v", got)
	}
}
