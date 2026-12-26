package httpserver_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestJournalCompactRoute(t *testing.T) {
	ts := newTestServerWith(t, func(*memory.StoreConfig) {})
	id := rememberHTTP(t, ts.URL, `{"text":"first"}`)
	if resp := doJSON(t, "PATCH", ts.URL, "/memories/"+id, `{"text":"second"}`); resp.StatusCode != 200 {
		t.Fatalf("edit: %d", resp.StatusCode)
	}
	time.Sleep(2 * time.Millisecond)

	if status, kept := postObj(t, ts.URL+"/journal/compact", map[string]any{}); status != 200 || kept["folded"] != 0.0 {
		t.Fatalf("the default keeps 30 days: %d %v", status, kept)
	}
	status, summary := postObj(t, ts.URL+"/journal/compact", map[string]any{"keep_days": 0})
	if status != 200 || summary["folded"] != 2.0 || summary["snapshots"] != 1.0 {
		t.Fatalf("%d %v", status, summary)
	}
	for _, key := range []string{"unreadable", "files_removed", "bytes_before", "bytes_after", "before", "kept_from"} {
		if _, ok := summary[key]; !ok {
			t.Errorf("the summary has no %s", key)
		}
	}
	status, tail := getObj(t, ts.URL+"/journal?limit=5&include_archives=true")
	if entries, _ := tail["entries"].([]any); status != 200 || len(entries) == 0 {
		t.Fatalf("%d %v", status, tail)
	}
	rememberHTTP(t, ts.URL, `{"text":"another"}`)
	if status, again := postObj(t, ts.URL+"/journal/compact", map[string]any{"before": "2999-01-01"}); status != 200 || again["folded"] == 0.0 {
		t.Fatalf("before: %d %v", status, again)
	}
	for _, bad := range []map[string]any{{"keep_days": -1}, {"keep_days": true}, {"keep_days": "soon"}, {"before": "no time at all"}} {
		if status, got := postObj(t, ts.URL+"/journal/compact", bad); status != 400 {
			t.Errorf("%v: %d %v", bad, status, got)
		}
	}
}

// A server opened with a key: its journal is sealed on disk and read as
// usual over HTTP, compaction included.
func TestAServerWithAKeySealsItsJournal(t *testing.T) {
	var journal string
	ts := newTestServerWith(t, func(c *memory.StoreConfig) {
		c.EncryptionKey = encrypt.GenerateKey()
		journal = filepath.Join(filepath.Dir(c.Path), "journal.log")
	})
	rememberHTTP(t, ts.URL, `{"text":"ZEBRAQUARTZ lives behind the sealed door"}`)
	raw, err := os.ReadFile(journal)
	if err != nil || bytes.Contains(raw, []byte("ZEBRAQUARTZ")) || !bytes.Contains(raw, []byte(`"enc":"`)) {
		t.Fatalf("%s %v", raw, err)
	}
	status, tail := getObj(t, ts.URL+"/journal")
	entries, _ := tail["entries"].([]any)
	if status != 200 || len(entries) != 1 {
		t.Fatalf("%d %v", status, tail)
	}
	if body, _ := json.Marshal(entries[0]); !strings.Contains(string(body), "ZEBRAQUARTZ") {
		t.Fatalf("%s", body)
	}
	time.Sleep(2 * time.Millisecond)
	if status, summary := postObj(t, ts.URL+"/journal/compact", map[string]any{"keep_days": 0}); status != 200 || summary["snapshots"] != 1.0 {
		t.Fatalf("%d %v", status, summary)
	}
	if status, page := getObj(t, ts.URL+"/changes?since=0"); status != 200 || page["reset"] != true {
		t.Fatalf("%d %v", status, page)
	}
}
