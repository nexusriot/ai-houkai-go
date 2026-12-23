package configfile

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLaterFilesOverrideSingleSettings(t *testing.T) {
	dir := t.TempDir()
	old := SystemPath
	SystemPath = filepath.Join(dir, "etc.toml")
	t.Cleanup(func() { SystemPath = old })
	t.Setenv("HOME", dir)
	t.Setenv("AI_HOUKAI_CONFIG", "")

	if got, err := Load(); err != nil || len(got) != 0 {
		t.Fatalf("no files: %v, %v", got, err)
	}
	write(t, SystemPath, "collection = \"a\"\n[hooks]\ntoast = true\nsave_interval = 3\n")
	write(t, filepath.Join(dir, ".config/ai_houkai/config.toml"), "[hooks]\nsave_interval = 4\n")
	extra := filepath.Join(dir, "extra.toml")
	write(t, extra, "collection = \"b\"\n")
	t.Setenv("AI_HOUKAI_CONFIG", extra)
	got, err := Load()
	want := map[string]any{"collection": "b",
		"hooks": map[string]any{"toast": true, "save_interval": int64(4)}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
	write(t, extra, "not toml")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), extra) {
		t.Fatalf("a broken file must be named: %v", err)
	}
}

func TestTable(t *testing.T) {
	if got, err := Table(map[string]any{}, "llm"); got != nil || err != nil {
		t.Fatalf("absent: %v, %v", got, err)
	}
	if _, err := Table(map[string]any{"llm": 5}, "llm"); err == nil {
		t.Fatal("a scalar is not a table")
	}
}
