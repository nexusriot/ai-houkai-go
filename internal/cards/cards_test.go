package cards

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

const source = "text:runbook"

var parts = []Chunk{
	{Text: "# Release runbook\nWe deployed the payment gateway and fixed the login page.",
		Entities: []string{"Kestrel"}},
	{Text: "## Rolling back\nRun the rollback target with the previous version tag again.",
		Entities: []string{"Hetzner"}, CreatedAt: 86400},
	{Text: "Afterwards we removed the old build cache, because it was never used at all.",
		Entities: []string{"kestrel", "Falcon"}, CreatedAt: 2 * 86400},
	{Text: "The last paragraph talks about nothing in particular, only to be long enough.",
		CreatedAt: 3 * 86400},
}

func TestTheTextIsBuiltFromTheChunks(t *testing.T) {
	want := "Release runbook\n" +
		"Topics: Rolling back, payment gateway, login page, old build cache\n" +
		"Mentions: Kestrel, Falcon, Hetzner\n" +
		"Span: 1970-01-01 – 1970-01-04, 4 chunks"
	got := BuildText(source, parts, nil)
	if got != want {
		t.Errorf("got %s", got)
	}
	if names := Mentions(got); !slices.Equal(names, []string{"Kestrel", "Falcon", "Hetzner"}) {
		t.Errorf("mentions read back: %q", names)
	}
}

func TestGivenTopicsReplaceTheFoundOnes(t *testing.T) {
	got := BuildText(source, parts, []string{" release  procedure. ", "Release Procedure", "RELEASE runbook"})
	if line := strings.Split(got, "\n")[1]; line != "Topics: release procedure" {
		t.Errorf("got %q", line)
	}
	if got := BuildText(source, parts, []string{}); strings.Contains(got, "Topics:") {
		t.Errorf("got %s", got)
	}
}

func TestTitles(t *testing.T) {
	for _, c := range []struct{ source, text, title string }{
		{"file:/a/b/notes.md", "no headings here", "notes.md"},
		{"file:/a/b/./", "no headings here", "b"},
		{"file:/", "no headings here", ""},
		{"text:my-id", "no headings here", "my-id"},
		{"transcript:claude:1", "> how do I\nanswer", "how do I"},
		{"transcript:claude:1", "# not a heading", "claude:1"},
		{"text:x", "### Closed form ##", "Closed form"},
		{"text:x", "# " + strings.Repeat("é", 100), strings.Repeat("é", TitleChars-1) + "…"},
	} {
		got, _, _ := strings.Cut(BuildText(c.source, []Chunk{{Text: c.text}}, nil), "\n")
		if got != c.title {
			t.Errorf("%s: got %q, want %q", c.source, got, c.title)
		}
	}
}

func TestACardIsShort(t *testing.T) {
	var headings, names []string
	for i := range 40 {
		headings = append(headings, fmt.Sprintf("## A rather long heading number %d on things", i))
	}
	for i := range 20 {
		names = append(names, fmt.Sprintf("Some Quite Long Name %d", i))
	}
	got := BuildText(source, []Chunk{{Text: strings.Join(headings, "\n"), Entities: names}}, nil)
	if utf8.RuneCountInString(got) > MaxChars || !strings.Contains(got, "Span:") {
		t.Errorf("got %s", got)
	}
}

func TestDoneThings(t *testing.T) {
	for text, want := range map[string][]string{
		"Fixed the login page and more":       {"login page"},
		"prefixed the page, éfixed the page":  nil,
		"we fixed été début. then left":       {"été début."},
		"fixed\nthe page":                     nil,
		"built added things":                  {"added things", "things"},
		"replaced one two three four five":    {"one two three four"},
		"removed \u00a0 nothing: not a blank": nil,
	} {
		if got := doneThings(text); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

func TestNoChunksNoCard(t *testing.T) {
	if got := BuildText(source, nil, nil); got != "" {
		t.Errorf("got %q", got)
	}
}
