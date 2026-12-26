package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestChangesAndJournalVerifyCommands(t *testing.T) {
	store := newCmdTestStore(t)
	for _, text := range []string{"from the shell", "again"} {
		if err := runCmd(t, store, newRememberCmd(), text); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newChangesCmd()
		if args[0] == "journal" {
			cmd, args = newJournalCmd(), args[1:]
			cmd.AddCommand(newJournalVerifyCmd())
		}
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := runCmd(t, store, cmd, args...)
		return out.String(), err
	}
	rows := func(out string) []map[string]any {
		var parsed []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			var row map[string]any
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatalf("%q: %v", line, err)
			}
			parsed = append(parsed, row)
		}
		return parsed
	}

	out, err := run("--since", "1")
	if got := rows(out); err != nil || len(got) != 1 || got[0]["seq"] != 2.0 || got[0]["kind"] != "upsert" {
		t.Fatalf("changes --since 1: %q %v", out, err)
	}
	if out, _ := run("--limit", "500"); len(rows(out)) != 2 {
		t.Fatalf("changes: %q", out)
	}
	if out, _ := run("--since", "99"); rows(out)[0]["kind"] != "reset" {
		t.Fatalf("changes --since 99: %q", out)
	}
	if _, err := run("--include", "all"); err == nil {
		t.Fatal("a bad --include was accepted")
	}

	if _, err := run("journal", "undo", "--seq", "2", "--yes"); err != nil {
		t.Fatalf("journal undo --seq: %v", err)
	}
	if _, err := run("journal", "undo", "--yes"); err == nil {
		t.Fatal("journal undo without a timestamp or --seq was accepted")
	}
	if out, err := run("journal", "verify"); err != nil || !strings.Contains(out, "journal.log: 4 entries") ||
		!strings.Contains(out, "seq 1–4: ok") {
		t.Fatalf("verify: %q %v", out, err)
	}

	path := store.Journal().Path
	raw, _ := os.ReadFile(path)
	os.WriteFile(path, bytes.Replace(raw, []byte("from the shell"), []byte("from a sheel!"), 1), 0o600)
	out, err = run("journal", "verify", "-f", "json")
	var report struct {
		OK    bool `json:"ok"`
		Files []struct {
			BadCRC []int64 `json:"bad_crc"`
		} `json:"files"`
	}
	if jerr := json.Unmarshal([]byte(out), &report); err == nil || jerr != nil || report.OK ||
		len(report.Files[0].BadCRC) != 1 || report.Files[0].BadCRC[0] != 1 {
		t.Fatalf("verify of a damaged journal: %q %v %v", out, err, jerr)
	}
	if out, err := run("journal", "verify"); err == nil || !strings.Contains(out, "altered since written: seq 1") ||
		!strings.Contains(out, "damaged") {
		t.Fatalf("verify text of a damaged journal: %q %v", out, err)
	}
}
