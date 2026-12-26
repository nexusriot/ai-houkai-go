package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestJournalCompactCommand(t *testing.T) {
	store := newCmdTestStore(t)
	if err := runCmd(t, store, newRememberCmd(), "first"); err != nil {
		t.Fatal(err)
	}
	mems, err := store.ListRecent(context.Background(), 1, false, false)
	if err != nil || len(mems) != 1 {
		t.Fatal(mems, err)
	}
	text := "second"
	if _, err := store.Edit(context.Background(), mems[0].ID, memory.EditOpts{Text: &text}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		cmd := newJournalCmd()
		cmd.AddCommand(newJournalCompactCmd(), newJournalVerifyCmd())
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		if err := runCmd(t, store, cmd, args...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}
	if out := run("compact"); !strings.Contains(out, "Nothing to fold") {
		t.Fatalf("the default keeps 30 days: %q", out)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(run("compact", "--keep-days", "0", "--format", "json")), &summary); err != nil {
		t.Fatal(err)
	}
	if summary["folded"] != 2.0 || summary["snapshots"] != 1.0 {
		t.Fatalf("%v", summary)
	}
	run("verify")
	if state, err := store.StateAt(context.Background(), float64(time.Now().Unix()+1)); err != nil || len(state) != 1 || state[0].Text != "second" {
		t.Fatal(state, err)
	}

	if err := runCmd(t, store, newRememberCmd(), "another"); err != nil {
		t.Fatal(err)
	}
	out := run("compact", "--before", "2999-01-01")
	if !strings.Contains(out, "Folded 3 entries into 2 (") || !strings.Contains(out, "History is whole from 20") {
		t.Fatalf("%q", out)
	}
}

func TestGrouped(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -1234: "-1,234"} {
		if got := grouped(n); got != want {
			t.Errorf("grouped(%d) = %q, want %q", n, got, want)
		}
	}
}
