package sanitize

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

const question = "How do we roll back a release?"

func TestCases(t *testing.T) {
	data, err := os.ReadFile("testdata/sanitize_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Raw, Clean, Method string
		Pad                      int
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			raw := strings.Repeat("boilerplate ", c.Pad/12) + c.Raw
			want := Result{c.Clean, c.Method, utf8.RuneCountInString(raw), c.Method != Passthrough}
			if got := Query(raw); got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestLongPromptAndItsMetadata(t *testing.T) {
	raw := strings.Repeat("You are a careful assistant working on a big project. ", 60)[:2970] + "\n" + question
	want := fmt.Sprintf(`{"clean":%q,"method":"question_extraction","original_length":%d,"truncated":true}`,
		question, len(raw))
	for _, form := range []any{Query(raw), Query(raw).ToMap()} {
		if got, err := json.Marshal(form); err != nil || string(got) != want {
			t.Errorf("got %s (%v), want %s", got, err, want)
		}
	}
}

func TestTheSafeLengthCountsCharacters(t *testing.T) {
	raw := strings.Repeat("é", SafeQueryChars)
	if got := Query(raw); got != (Result{raw, Passthrough, SafeQueryChars, false}) {
		t.Errorf("got %+v", got)
	}
	if got := Query(raw + "é"); got.Method == Passthrough {
		t.Errorf("got %+v", got)
	}
}

func TestTailTruncationNeverSplitsAWord(t *testing.T) {
	words := make([]string, 200)
	for i := range words {
		words[i] = fmt.Sprintf("token%04d", i)
	}
	got := Query(strings.Join(words, " "))
	kept := strings.Fields(got.Clean)
	if got.Method != TailTruncation || !got.Truncated || len(got.Clean) > MaxQueryChars ||
		strings.Join(kept, " ") != strings.Join(words[len(words)-len(kept):], " ") {
		t.Errorf("got %+v", got)
	}
}

func TestAnUnbrokenBlobIsStillCapped(t *testing.T) {
	for _, c := range []string{"x", "語"} {
		if got := Query(strings.Repeat(c, 1000)); got.Clean != strings.Repeat(c, MaxQueryChars) {
			t.Errorf("%s: got %+v", c, got)
		}
	}
}

func TestAVersionNumberIsNotASentenceEnd(t *testing.T) {
	want := "What changed in v1.2 of the API?"
	if got := Query(strings.Repeat("context ", 40) + "\n" + want); got.Clean != want {
		t.Errorf("got %+v", got)
	}
}

func TestRemoteDefault(t *testing.T) {
	for value, want := range map[string]bool{
		"": true, "1": true, "0": false, "false": false, "OFF": false, " no ": false,
	} {
		t.Setenv(Env, value)
		if got := RemoteDefault(); got != want {
			t.Errorf("%q: got %v", value, got)
		}
	}
}
