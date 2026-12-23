package memory

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestJournalSummary(t *testing.T) {
	long := strings.Repeat("ж", 100)
	for _, tc := range []struct {
		e    JournalEntry
		want string
	}{
		{JournalEntry{Op: "remember", ID: "0123456789", After: map[string]any{"text": "hello"}}, "remember 01234567 «hello»"},
		{JournalEntry{Op: "forget", ID: "0123456789", Before: map[string]any{"text": long}},
			"forget 01234567 «" + strings.Repeat("ж", 60) + "»"},
		{JournalEntry{Op: "supersede", ID: "0123456789", Meta: map[string]any{"new_id": "abcdefghij"}}, "supersede 01234567 → abcdefgh"},
		{JournalEntry{Op: "link", ID: "a", Meta: map[string]any{"dst_id": "b", "rel": "refines"}}, "link a → b (refines)"},
		{JournalEntry{Op: "edit", ID: "a"}, "edit a"},
	} {
		if got := tc.e.Summary(); got != tc.want || !utf8.ValidString(got) {
			t.Errorf("summary = %q, want %q", got, tc.want)
		}
	}
}

func TestEntryTouches(t *testing.T) {
	link := JournalEntry{Op: "link", ID: "a", Meta: map[string]any{"dst_id": "b"}}
	for id, want := range map[string]bool{"a": true, "b": true, "c": false} {
		if EntryTouches(link, id) != want {
			t.Errorf("EntryTouches(%q) = %v", id, !want)
		}
	}
}

func TestFactMaps(t *testing.T) {
	render := func(m Memory) map[string]any { return map[string]any{"id": m.ID} }
	got := FactAnswer{Active: []Memory{{ID: "a"}}, ResolvedFrom: "API"}.ToMap(render)
	if !reflect.DeepEqual(got["active"], []map[string]any{{"id": "a"}}) || got["resolved_from"] != "API" {
		t.Errorf("answer = %v", got)
	}
	// Clients read these as lists, so an empty one must not become null.
	if v, ok := got["future"].([]map[string]any); !ok || v == nil {
		t.Errorf("future = %#v", got["future"])
	}
	if (FactAnswer{}).ToMap(render)["resolved_from"] != nil {
		t.Error("resolved_from must be null when the subject was found as given")
	}
}

type replyModel struct {
	reply string
	err   error
	asked string
}

func (m *replyModel) Complete(_ context.Context, _, prompt string, _ bool) (string, error) {
	m.asked = prompt
	return m.reply, m.err
}

func TestModelTopics(t *testing.T) {
	m := &replyModel{reply: `{"topics": ["billing", 3, "deploys"]}`}
	got, err := ModelTopics(m)(context.Background(), strings.Repeat("ж", cardModelChars+5))
	if err != nil || !reflect.DeepEqual(got, []string{"billing", "deploys"}) {
		t.Errorf("topics = %v, %v", got, err)
	}
	if n := utf8.RuneCountInString(m.asked); n != cardModelChars {
		t.Errorf("the model was sent %d characters", n)
	}
	for _, bad := range []*replyModel{{reply: `{"other": 1}`}, {reply: "sorry"}, {err: errors.New("down")}} {
		if _, err := ModelTopics(bad)(context.Background(), "x"); err == nil {
			t.Errorf("reply %q was accepted", bad.reply)
		}
	}
}
