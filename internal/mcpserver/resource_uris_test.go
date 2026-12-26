package mcpserver

import (
	"slices"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func changeOf(kind, id string, before, after map[string]any) memory.Change {
	return memory.Change{Seq: 1, TS: 1, Kind: kind, Op: "x", Actor: "t", ID: id, Before: before, After: after}
}

func TestURIsForANewMemory(t *testing.T) {
	got := urisFor(changeOf(memory.ChangeUpsert, "m1", nil, map[string]any{"text": "x"}))
	want := []string{"houkai://memory/m1", uriRecent, uriStats, uriWakeup}
	if !slices.Equal(got, want) {
		t.Errorf("urisFor = %v, want %v", got, want)
	}
}

func TestURIsForAPinnedMemoryOnEitherSide(t *testing.T) {
	yes, no := map[string]any{"pinned": true}, map[string]any{"pinned": false}
	for name, c := range map[string]memory.Change{
		"pinned now":     changeOf(memory.ChangeUpsert, "m1", nil, yes),
		"unpinned":       changeOf(memory.ChangeUpsert, "m1", yes, no),
		"deleted pinned": changeOf(memory.ChangeDelete, "m1", yes, nil),
	} {
		if !slices.Contains(urisFor(c), uriPinned) {
			t.Errorf("%s: the pinned resource is not named", name)
		}
	}
	if slices.Contains(urisFor(changeOf(memory.ChangeUpsert, "m1", nil, no)), uriPinned) {
		t.Error("a memory that is not pinned touched the pinned resource")
	}
}

func TestURIsForADiaryEntryAndAFact(t *testing.T) {
	found := urisFor(changeOf(memory.ChangeUpsert, "m1", nil,
		map[string]any{"source": "diary:scribe", "fact_subject": "Jane Doe/R&D"}))
	for _, want := range []string{"houkai://diary/scribe", "houkai://facts/Jane%20Doe%2FR%26D"} {
		if !slices.Contains(found, want) {
			t.Errorf("%s missing from %v", want, found)
		}
	}
	for _, uri := range urisFor(changeOf(memory.ChangeUpsert, "m1", nil,
		map[string]any{"source": "text:doc", "fact_subject": ""})) {
		if strings.Contains(uri, "diary") || strings.Contains(uri, "facts") {
			t.Errorf("unexpected %s", uri)
		}
	}
}

func TestURIsForOtherKinds(t *testing.T) {
	if got := urisFor(changeOf(memory.ChangeLink, "m1", nil, nil)); !slices.Equal(got, []string{"houkai://memory/m1", uriStats}) {
		t.Errorf("a link touched %v", got)
	}
	if got := urisFor(changeOf(memory.ChangeReset, "*", nil, nil)); !slices.Equal(got, fixedResources) {
		t.Errorf("a reset touched %v", got)
	}
	if got := urisFor(changeOf(memory.ChangeSignal, "m1", nil, nil)); len(got) != 0 {
		t.Errorf("a signal touched %v", got)
	}
	if got := urisFor(changeOf(memory.ChangeDelete, "a/b c", nil, nil)); !slices.Contains(got, "houkai://memory/a%2Fb%20c") {
		t.Errorf("the id is not escaped in %v", got)
	}
}

// What the store writes is what urisFor reads: the journal's own states.
func TestURIsForChangesOfTheStore(t *testing.T) {
	store := newJournaledStore(t)
	ctx := t.Context()
	mem, _, _, err := store.Remember(ctx, "something new", memory.RememberOpts{Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	entry, _, err := store.DiaryWrite(ctx, memory.DiaryEntry{Agent: "scribe", Entry: "a day"})
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.Changes(0, 100, "full")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, c := range page.Changes {
		for _, uri := range urisFor(c) {
			found[uri] = true
		}
	}
	for _, want := range []string{"houkai://memory/" + mem.ID, "houkai://memory/" + entry.ID,
		uriRecent, uriStats, uriWakeup, uriPinned, "houkai://diary/scribe"} {
		if !found[want] {
			t.Errorf("%s missing from %v", want, found)
		}
	}
	if len(found) != 7 {
		t.Errorf("touched %d resources, want 7: %v", len(found), found)
	}
}
