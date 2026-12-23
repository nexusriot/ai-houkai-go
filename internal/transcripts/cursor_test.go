package transcripts

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func count(state map[string]any, _ []byte) {
	n, _ := state["n"].(int)
	state["n"] = n + 1
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func step(t *testing.T, path string, c *Cursor, recipe string) (*Cursor, string) {
	t.Helper()
	next, outcome, err := Advance(path, c, count, recipe)
	if err != nil {
		t.Fatal(err)
	}
	return next, outcome
}

func TestOnlyNewCompleteLinesAreRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	write(t, path, "a\nb\npart")
	first, outcome := step(t, path, nil, "lines/1")
	if first.State["n"] != 2 || first.Offset != 4 || outcome != OutcomeOK {
		t.Fatalf("got %+v, %s", first, outcome)
	}
	write(t, path, "a\nb\npartial\nd\n")
	var seen []string
	next, outcome, err := Advance(path, first, func(s map[string]any, line []byte) {
		seen = append(seen, string(line))
		s["n"] = 99
	}, "lines/1")
	if err != nil || outcome != OutcomeOK || !reflect.DeepEqual(seen, []string{"partial\n", "d\n"}) {
		t.Errorf("read %q, %s, %v", seen, outcome, err)
	}
	if next.State["n"] != 99 || first.State["n"] != 2 {
		t.Error("advancing changed the state of the cursor it started from")
	}
}

func TestCursorSurvivesARoundTrip(t *testing.T) {
	dir := t.TempDir()
	path, saved := filepath.Join(dir, "t"), filepath.Join(dir, "sub", "c.json")
	write(t, path, strings.Repeat("x\n", 5000))
	cur, _ := step(t, path, nil, "lines/1")
	cur.State["recent"] = []any{"<é> & co", 1.5, nil, map[string]any{"k": true}}
	if err := SaveCursor(saved, cur); err != nil {
		t.Fatal(err)
	}
	loaded := LoadCursor(saved)
	if !reflect.DeepEqual(loaded, cur) {
		t.Fatalf("loaded %+v, want %+v", loaded, cur)
	}
	if again, outcome := step(t, path, loaded, "lines/1"); outcome != OutcomeOK || !reflect.DeepEqual(again, cur) {
		t.Errorf("got %+v, %s", again, outcome)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "sub", ".*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// The file is shared with the Python hooks, so its layout is pinned.
func TestCursorFileLayout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	c := &Cursor{Recipe: "r/1", Offset: 4, AnchorSHA256: "ab", AnchorLen: 4, Dev: 1, Ino: 2, Size: 8,
		State: map[string]any{"count": 1, "recent": []string{"<é>"}}}
	if err := SaveCursor(path, c); err != nil {
		t.Fatal(err)
	}
	want := `{
  "recipe": "r/1",
  "offset": 4,
  "anchor_sha256": "ab",
  "anchor_len": 4,
  "dev": 1,
  "ino": 2,
  "size": 8,
  "state": {
    "count": 1,
    "recent": [
      "<é>"
    ]
  }
}
`
	if got := string(read(t, path)); got != want {
		t.Errorf("got %s", got)
	}
}

func TestUnusableCursorFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.json")
	if LoadCursor(path) != nil {
		t.Error("a missing file gave a cursor")
	}
	for _, text := range []string{`{"unknown": 1}`, `{"recipe": "r", "unknown": 1}`, `{"offset": 1}`,
		`{"recipe": "r", "offset": "1"}`, `{"recipe": "r", "state": null}`} {
		write(t, path, text)
		if LoadCursor(path) != nil {
			t.Errorf("%s gave a cursor", text)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was moved aside", text)
		}
	}
	write(t, path, `{"recipe": "r"}`)
	if c := LoadCursor(path); c == nil || c.Recipe != "r" || c.State == nil {
		t.Errorf("defaults were not filled in: %+v", c)
	}
	for _, text := range []string{"{half", "[1]"} {
		write(t, path, text)
		if LoadCursor(path) != nil {
			t.Errorf("%s gave a cursor", text)
		}
	}
	if kept, _ := filepath.Glob(path + ".corrupt-*"); len(kept) != 2 {
		t.Errorf("quarantined %v, want 2 files", kept)
	}
}

func TestAChangedFileIsCountedAgain(t *testing.T) {
	original := strings.Repeat("123456789\n", 10)
	for _, c := range []struct {
		why    string
		change func(t *testing.T, path string)
	}{
		{RescanShrunk, func(t *testing.T, path string) { write(t, path, original[:20]) }},
		{RescanAnchor, func(t *testing.T, path string) { write(t, path, original[:96]+"\nzz\n") }},
		{RescanInode, func(t *testing.T, path string) {
			if runtime.GOOS == "windows" {
				t.Skip("no inode numbers")
			}
			write(t, path+".new", original)
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
		}},
		{RescanRecipe, nil},
	} {
		t.Run(c.why, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "t")
			write(t, path, original)
			cur, _ := step(t, path, nil, "lines/1")
			recipe := "lines/2"
			if c.change != nil {
				recipe = "lines/1"
				c.change(t, path)
			}
			again, outcome := step(t, path, cur, recipe)
			if outcome != c.why {
				t.Errorf("outcome %s, want %s", outcome, c.why)
			}
			if want := bytes.Count(read(t, path), []byte("\n")); again.State["n"] != want {
				t.Errorf("counted %v lines, want %d", again.State["n"], want)
			}
		})
	}
}
