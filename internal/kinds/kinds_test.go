package kinds

import (
	"encoding/json"
	"os"
	"testing"
)

func TestCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/kind_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Text, Kind string
		User       *string
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range cases {
		seen[c.Kind] = true
		got := Classify(c.Text)
		if c.User != nil {
			got = ClassifyTurn(c.Text, *c.User)
		}
		if got != c.Kind {
			t.Errorf("%q: got %q, want %q", c.Text, got, c.Kind)
		}
	}
	for _, kind := range append([]string{""}, All...) {
		if !seen[kind] {
			t.Errorf("no case for %q", kind)
		}
	}
}

func TestOnlyTheUserCanStateAPreference(t *testing.T) {
	said := "> I prefer short commit messages, always.\n\nUnderstood, will do."
	if got := ClassifyTurn(said, "> I prefer short commit messages, always."); got != Preference {
		t.Errorf("said by the user: %q", got)
	}
	heard := "> What will you do about the logs?\n\nI prefer to check them first."
	if got := ClassifyTurn(heard, "> What will you do about the logs?"); got != "" {
		t.Errorf("said by the assistant: %q", got)
	}
	if got := ClassifyTurn("I prefer tabs", ""); got != "" {
		t.Errorf("an empty user part still counts as one: %q", got)
	}
}

func TestTypesAndTags(t *testing.T) {
	want := map[string]string{Decision: "semantic", Preference: "feedback", Milestone: "", Problem: "", "": ""}
	for kind, typ := range want {
		if got := TypeFor(kind); got != typ {
			t.Errorf("TypeFor(%q) = %q, want %q", kind, got, typ)
		}
	}
	if Tag(Decision) != "kind:decision" {
		t.Error(Tag(Decision))
	}
}

// Expected values taken from the Python implementation.
func TestUnicodeBoundaries(t *testing.T) {
	for text, want := range map[string]string{
		"the été bug is here":             Problem,
		"ébug is not a word on its own":   "",
		"bugé is not a word on its own":   "",
		"İ prefer tabs over spaces":       Preference,
		"we let’s go with the other one":  Decision,
		"x\u2028``` \u2028an error\u2028": "", // fenced, whatever breaks the line
		"été.début(an error)":             "", // reads as a call
		"\u00a0$ an error":                "",
	} {
		if got := Classify(text); got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}
