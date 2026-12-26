package eval

import (
	"reflect"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestSignalAgreement(t *testing.T) {
	ts := 0.0
	said := func(id, signal, via string) memory.JournalEntry {
		ts++
		meta := map[string]any{"signal": signal}
		if via != "" {
			meta["via"] = "implicit:" + via
		}
		return memory.JournalEntry{Op: "feedback", ID: id, TS: ts, Meta: meta}
	}
	entries := []memory.JournalEntry{
		said("a", "helpful", "opened"),
		said("b", "helpful", "linked"),
		said("c", "unhelpful", "reasked"),
		said("a", "helpful", ""),
		said("b", "wrong", ""),
		said("c", "unhelpful", ""),
		said("d", "helpful", ""),
	}
	takenBack := said("c", "helpful", "")
	entries = append(entries, takenBack, memory.JournalEntry{Op: "undo", ID: "c", TS: ts + 1,
		Meta: map[string]any{"of": takenBack.TS, "of_op": "feedback"}})

	rate := func(v float64) *float64 { return &v }
	want := SignalReport{Explicit: 4, Implicit: 3, Compared: 3, Agree: 2, Rate: rate(0.6667),
		By: map[string]SignalRow{
			"linked":  {Signals: 1, Compared: 1, Agree: 0, Rate: rate(0)},
			"opened":  {Signals: 1, Compared: 1, Agree: 1, Rate: rate(1)},
			"reasked": {Signals: 1, Compared: 1, Agree: 1, Rate: rate(1)},
		}}
	if got := SignalAgreement(entries); !reflect.DeepEqual(got, want) {
		t.Errorf("report = %+v", got)
	}
	if got := SignalAgreement(nil); !reflect.DeepEqual(got, SignalReport{By: map[string]SignalRow{}}) {
		t.Errorf("of nothing = %+v", got)
	}

	// The newer signals are counted on their side.
	ts = 0
	more := SignalAgreement([]memory.JournalEntry{
		said("a", "unhelpful", "superseded"), said("b", "unhelpful", "forgotten"), said("c", "helpful", "echoed"),
		said("e", "helpful", "opened"), // nobody said anything about it outright
		said("a", "wrong", ""), said("b", "helpful", ""), said("c", "helpful", ""),
	})
	wantBy := map[string]SignalRow{
		"echoed":     {Signals: 1, Compared: 1, Agree: 1, Rate: rate(1)},
		"forgotten":  {Signals: 1, Compared: 1, Agree: 0, Rate: rate(0)},
		"superseded": {Signals: 1, Compared: 1, Agree: 1, Rate: rate(1)},
		"opened":     {Signals: 1},
	}
	if !reflect.DeepEqual(more.By, wantBy) || more.Compared != 3 || more.Agree != 2 {
		t.Errorf("report = %+v", more)
	}
}
