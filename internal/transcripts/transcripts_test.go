package transcripts

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type snapshot struct {
	Source     string   `json:"source"`
	CWD        *string  `json:"cwd"`
	Transforms []string `json:"transforms"`
	Turns      []Turn   `json:"turns"`
}

// The expected files are the Python suite's own; their "chunks" belong to the
// chunker and are not looked at here.
func TestFixturesNormaliseExactly(t *testing.T) {
	inputs, _ := filepath.Glob("testdata/*.*")
	if len(inputs) != 6 {
		t.Fatalf("found %d fixtures, want 6", len(inputs))
	}
	for _, path := range inputs {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			var want []snapshot
			stem := strings.TrimSuffix(name, filepath.Ext(name))
			if err := json.Unmarshal(read(t, "testdata/expected/"+stem+".json"), &want); err != nil {
				t.Fatal(err)
			}
			found, err := NormalizeTranscripts(read(t, path), "")
			if err != nil {
				t.Fatal(err)
			}
			got := []snapshot{}
			for _, c := range found {
				s := snapshot{Source: c.Source(), Transforms: append([]string{}, c.Transforms...), Turns: c.Turns}
				if c.CWD != "" {
					s.CWD = &c.CWD
				}
				got = append(got, s)
			}
			if !reflect.DeepEqual(got, want) {
				g, _ := json.MarshalIndent(got, "", " ")
				w, _ := json.MarshalIndent(want, "", " ")
				t.Errorf("got %s\nwant %s", g, w)
			}
		})
	}
}

// python/cases.json holds [base64 input, result] pairs produced by the Python
// module on random malformed transcripts: values of the wrong type, odd
// whitespace, broken UTF-8, half-written tags.
func TestMalformedInputSameAsPython(t *testing.T) {
	var cases [][2]json.RawMessage
	if err := json.Unmarshal(read(t, "testdata/python/cases.json"), &cases); err != nil {
		t.Fatal(err)
	}
	type result struct {
		Format, Session, CWD, Source string
		Transforms                   []string
		Turns                        [][3]string
	}
	for _, c := range cases {
		var encoded, failure string
		if err := json.Unmarshal(c[0], &encoded); err != nil {
			t.Fatal(err)
		}
		data, _ := base64.StdEncoding.DecodeString(encoded)
		found, err := NormalizeTranscripts(data, "")
		if json.Unmarshal(c[1], &failure) == nil {
			var unknown *UnknownTranscriptFormat
			if err == nil || errors.As(err, &unknown) != (failure == "unknown") {
				t.Errorf("error %v, want %s for\n%s", err, failure, data)
			}
			continue
		}
		if err != nil {
			t.Errorf("%v for\n%s", err, data)
			continue
		}
		var want []result
		if err := json.Unmarshal(c[1], &want); err != nil {
			t.Fatal(err)
		}
		got := []result{}
		for _, f := range found {
			r := result{f.Format, f.SessionID, f.CWD, f.Source(), append([]string{}, f.Transforms...), [][3]string{}}
			for _, turn := range f.Turns {
				ts := "None"
				if turn.TS != nil {
					ts = str(*turn.TS)
				}
				r.Turns = append(r.Turns, [3]string{string(turn.Role), turn.Text, ts})
			}
			got = append(got, r)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("for %s\n got %q\nwant %q", data, got, want)
		}
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func jsonLine(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func TestSecretCutByTruncationDoesNotSurvive(t *testing.T) {
	key := "sk-" + strings.Repeat("Zq9", 12)
	pem := "-----BEGIN " + "PRIVATE KEY-----\n" + strings.Repeat("SECRETBODY\n", 60) + "-----END " + "PRIVATE KEY-----"
	row := func(kind string, block map[string]any) []byte {
		return jsonLine(t, map[string]any{"type": kind, "sessionId": "s",
			"message": map[string]any{"content": []any{block}}})
	}
	data := row("assistant", map[string]any{"type": "tool_use", "id": "1", "name": "Bash",
		"input": map[string]any{"command": strings.Repeat("x", 180) + " " + key}})
	data = append(data, row("user", map[string]any{"type": "tool_result", "tool_use_id": "1", "content": pem})...)
	got, err := NormalizeTranscript(data, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Turns) != 2 {
		t.Fatalf("got %d turns, want 2", len(got.Turns))
	}
	for _, turn := range got.Turns {
		if strings.Contains(turn.Text, "Zq9") || strings.Contains(turn.Text, "SECRETBODY") {
			t.Errorf("a secret survived in %q", turn.Text)
		}
	}
}

func TestUnknownInputIsRefused(t *testing.T) {
	for _, s := range []string{"", "just a note", "# md\n\n> one quote\n", "{}", "[]",
		`{"type": "user"}`, "[1, 2]", "\xff\xfe\x00"} {
		_, err := NormalizeTranscript([]byte(s), "")
		var unknown *UnknownTranscriptFormat
		if !errors.As(err, &unknown) {
			t.Errorf("%q: error %v, want UnknownTranscriptFormat", s, err)
		}
	}
}

func TestHintAndBundles(t *testing.T) {
	bundle := read(t, "testdata/chatgpt.json")
	if _, err := NormalizeTranscript(bundle, ""); err == nil || !strings.Contains(err.Error(), "2 conversations") {
		t.Errorf("a bundle read as one transcript: %v", err)
	}
	if _, err := NormalizeTranscript([]byte("x"), "slack"); err == nil ||
		!strings.Contains(err.Error(), "unknown transcript format 'slack'") {
		t.Errorf("an unknown hint: %v", err)
	}
	var unknown *UnknownTranscriptFormat
	if _, err := NormalizeTranscript(bundle, "codex"); !errors.As(err, &unknown) {
		t.Errorf("a wrong hint: %v", err)
	}
	if _, err := NormalizeTranscripts(read(t, "testdata/plain.txt"), "", "codex", "chatgpt"); !errors.As(err, &unknown) {
		t.Errorf("formats did not limit detection: %v", err)
	}
}

func TestProseThatMentionsNoiseIsKept(t *testing.T) {
	text := "> a\n> b\n> The <system-reminder> tag is what we strip, and … +3 lines too\n"
	got, err := NormalizeTranscript([]byte(text), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Turns[0].Text, "<system-reminder> tag") {
		t.Errorf("got %q", got.Turns[0].Text)
	}
}

func TestStripTag(t *testing.T) {
	for in, want := range map[string]string{
		"<t>x</t> \t\nrest":            "rest",
		"> <t a=\"1\">x\ny</t>\n> z":   "> z",
		"<t>one\n \nblank</t>":         "<t>one\n \nblank</t>",
		"<t>open\n\n<t>x</t>rest":      "<t>open\n\nrest",
		"<tx>x</t>":                    "<tx>x</t>",
		" <t>not at line start</t>":    " <t>not at line start</t>",
		"<t>a</t><t>b</t>":             "<t>b</t>",
		"<t>a</t>\n<t>b</t>\n<t>never": "<t>never",
	} {
		if got := stripTag(in, "t"); got != want {
			t.Errorf("stripTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQuotedTurnsTakesTheTextAsItIs(t *testing.T) {
	got := QuotedTurns("intro\r\n> ask\n>\n> password=hunter2222\nanswer\n")
	want := []Turn{{Role: Assistant, Text: "intro"},
		{Role: User, Text: "ask\n\npassword=hunter2222"}, {Role: Assistant, Text: "answer"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestTimestamp(t *testing.T) {
	for in, want := range map[any]float64{ // 0: no time
		"2026-01-05T10:01:00.000Z":         1767607260,
		"2026-01-05T10:01:00.123456+05:30": 1767587460.123456,
		"20260105T100100":                  1767607260,
		"2026-W02-1":                       1767571200,
		"2026-W02-1T10":                    1767607200,
		"2020-W53-7":                       1609632000,
		"2021-W53-1":                       0,
		"2026-01-05 10:01":                 1767607260,
		"2026-01-05":                       1767571200,
		"2026-01-05T":                      0,
		"2026-02-30":                       0,
		"2026-01-05T10:01:00+24:00":        0,
		"soon":                             0,
		integer("1700000000"):              1700000000,
		integer("1700000000123"):           1700000000.123,
		1.5:                                1.5,
		integer("0"):                       0,
		integer("-1"):                      0,
		true:                               0,
	} {
		got := timestamp(in)
		if (got == nil) != (want == 0) || got != nil && *got != want {
			t.Errorf("timestamp(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestPythonRendering(t *testing.T) {
	v, err := parseJSON(`{"b": [1, 1.0, 1e16, 1e-5, -0, true, null, NaN, 100000000000000000000],
		"a": "it's\n\u00e9\u200b", "b2": {}, "a": "\ud83d\ude00\"'"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := str(v), `{'b': [1, 1.0, 1e+16, 1e-05, 0, True, None, nan, 100000000000000000000], 'a': '😀"\'', 'b2': {}}`; got != want {
		t.Errorf("str:\n got %s\nwant %s", got, want)
	}
	if got, want := dumps(v), `{"a": "😀\"'", "b": [1, 1.0, 1e+16, 1e-05, 0, true, null, NaN, 100000000000000000000], "b2": {}}`; got != want {
		t.Errorf("dumps:\n got %s\nwant %s", got, want)
	}
	for _, bad := range []string{"", "01", "1.", "+1", "[1,]", "{\"a\":1,}", "\"\t\"", `"\x"`, `"\u12"`, "[1] 2", "{", "\ufeff{}",
		strings.Repeat("[", 1_000_000)} {
		if _, err := parseJSON(bad); err == nil {
			t.Errorf("parseJSON(%.20q) accepted", bad)
		}
	}
}

func TestDecodeReplace(t *testing.T) {
	for in, want := range map[string]string{
		"ok é": "ok é", "\xff\xfe": "\ufffd\ufffd", "a\xe2\x80": "a\ufffd",
		"\xf0\x9f\x98x": "\ufffdx", "\xed\xa0\x80": "\ufffd\ufffd\ufffd", "\xc3(": "\ufffd(",
	} {
		if got := decodeReplace([]byte(in)); got != want {
			t.Errorf("decodeReplace(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWhatCountsAsAUserMessage(t *testing.T) {
	user := func(content any, flags ...string) []byte {
		row := map[string]any{"type": "user", "sessionId": "s",
			"message": map[string]any{"role": "user", "content": content}}
		for _, f := range flags {
			row[f] = true
		}
		return jsonLine(t, row)
	}
	image := map[string]any{"type": "image"}
	for want, line := range map[string][]byte{
		"hello":           user("hello"),
		"look\n\n[image]": user([]any{map[string]any{"type": "text", "text": "look"}, image}),
	} {
		if got, ok := HumanMessage(line); !ok || got != want {
			t.Errorf("HumanMessage(%s) = %q, %v", line, got, ok)
		}
	}
	for _, line := range [][]byte{
		user([]any{map[string]any{"type": "tool_result", "tool_use_id": "1", "content": "out"}}),
		user("<system-reminder>\nx\n</system-reminder>"),
		user("<command-name>/clear</command-name>\n<command-args></command-args>"),
		user("[Request interrupted by user]"), user("[Request interrupted by user for tool use]"),
		user("sub", "isSidechain"), user("skill", "isMeta"), user("summary", "isCompactSummary"),
		user([]any{image}), user(""),
		[]byte(`{"type": "assistant", "message": {"content": "a \"user\" says"}}` + "\n"),
		[]byte("\"user\" not json\n"), []byte("[\"user\"]\n"),
		[]byte("{\"type\": \"user\", \"message\": {\"content\": \"\xff\"}}\n"),
	} {
		if got, ok := HumanMessage(line); ok {
			t.Errorf("HumanMessage(%s) = %q, want none", line, got)
		}
	}
}

func TestProjectNames(t *testing.T) {
	for cwd, want := range map[string]string{
		"/work/My Repo":                          "my-repo",
		"/work/repo/.claude/worktrees/fix":       "repo",
		"/work/repo/.claude/worktrees/fix/src":   "repo",
		"/w/repo--claude-worktrees-fix":          "repo",
		"repo/.claude/worktrees/fix":             "repo",
		"/.claude/worktrees/fix":                 "",
		`C:\code\App`:                            "app",
		`C:\code\repo\.claude\worktrees\fix\src`: "repo",
		`\\server\share`:                         "",
		`\\server\share\Dir`:                     "dir",
		"/":                                      "",
		"":                                       "",
	} {
		if got := ProjectFromCWD(cwd); got != want {
			t.Errorf("ProjectFromCWD(%q) = %q, want %q", cwd, got, want)
		}
	}
}
