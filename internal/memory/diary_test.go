package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
)

func fkDiary(t *testing.T, s *MemoryStore, e DiaryEntry) (Memory, bool) {
	t.Helper()
	m, created, err := s.DiaryWrite(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	return m, created
}

func TestADiaryEntryIsAnOrdinaryMemory(t *testing.T) {
	s := fkStore(t)
	m, created := fkDiary(t, s, DiaryEntry{Agent: "Claude Code", Entry: "shipped it", Topic: "release", Project: "app"})
	fkEq(t, "created", created, true)
	m = fkGet(t, s, m.ID)
	fkEq(t, "source", m.Source, "diary:claude-code")
	fkEq(t, "type", m.Type, Episodic)
	fkEq(t, "tags", m.Tags, []string{"diary", "agent:claude-code", "project:app", "topic:release"})
	fkEq(t, "text", m.Text, "shipped it")
}

func TestDiaryKeys(t *testing.T) {
	s := fkStore(t)
	for range 2 {
		_, created := fkDiary(t, s, DiaryEntry{Agent: "c", Entry: "standup"})
		fkEq(t, "without a key", created, true)
	}
	first, _ := fkDiary(t, s, DiaryEntry{Agent: "a", Entry: "one", IdempotencyKey: "k"})
	again, created := fkDiary(t, s, DiaryEntry{Agent: "A", Entry: "two", IdempotencyKey: "k"})
	fkEq(t, "repeated key", created, false)
	fkEq(t, "id", again.ID, first.ID)
	fkEq(t, "text", again.Text, "one")
	_, created = fkDiary(t, s, DiaryEntry{Agent: "b", Entry: "one", IdempotencyKey: "k"})
	fkEq(t, "another agent", created, true)
	// sha256("a\nk"), as Python derives it.
	fkEq(t, "key", fkGet(t, s, first.ID).ToDict()["idem_key"], "a319f4b905e19269dfda54a7e8b3f81e")
}

func TestReadingTheDiary(t *testing.T) {
	s, ctx := fkStore(t), context.Background()
	for i := range 4 {
		fkDiary(t, s, DiaryEntry{Agent: "a", Entry: fmt.Sprint("entry ", i), Project: []string{"y", "x"}[i%2]})
	}
	fkDiary(t, s, DiaryEntry{Agent: "b", Entry: "other"})
	for _, c := range []struct {
		last    int
		project string
		since   float64
		want    string
	}{
		{2, "", 0, "entry 3,entry 2"}, {10, "x", 0, "entry 3,entry 1"}, {10, "", nowFloat() + 60, ""}, {0, "", 0, ""},
	} {
		var got []string
		for _, m := range fkMust[[]Memory](t)(s.DiaryRead(ctx, "a", c.last, c.project, c.since)) {
			got = append(got, m.Text)
		}
		fkEq(t, fmt.Sprint(c), strings.Join(got, ","), c.want)
	}
	_, err := s.DiaryRead(ctx, "a", -1, "", 0)
	fkInvalid(t, err, "last_n")
}

func TestBadDiaryEntries(t *testing.T) {
	s := fkStore(t)
	for _, e := range []DiaryEntry{{Agent: "", Entry: "x"}, {Agent: "!!", Entry: "x"}, {Agent: "a"}} {
		_, _, err := s.DiaryWrite(context.Background(), e)
		fkInvalid(t, err, "")
	}
	fkEq(t, "count", fkCount(t, s), 0)
}

func fkCheckpoint(t *testing.T, s *MemoryStore, diary string, threshold float32, items ...string) CheckpointResult {
	t.Helper()
	raw := make([]json.RawMessage, len(items))
	for i, it := range items {
		raw[i] = json.RawMessage(it)
	}
	return fkMust[CheckpointResult](t)(s.CheckpointJSON(context.Background(), raw, json.RawMessage(diary), threshold))
}

func TestCheckpointCountsRepeats(t *testing.T) {
	s := fkStore(t)
	known := fkRemember(t, s, "the service listens on port 8080", RememberOpts{Type: Semantic})
	// 0.999: the stub embedder makes unrelated texts look alike.
	res := fkCheckpoint(t, s, `{"agent": "claude-code", "entry": "learned the layout"}`, 0.999,
		`"the service listens on port 8080"`, `"deploys run from the main branch"`,
		`{"text": "prefers short answers", "type": "feedback"}`,
		`"deploys run from the main branch"`, `"tests use a temporary directory"`)
	fkEq(t, "added, duplicates, errors", [3]int{res.Added, res.Duplicates, len(res.Errors)}, [3]int{3, 2, 0})
	fkEq(t, "ids", len(res.IDs), 5)
	fkEq(t, "repeated ids", [2]string{res.IDs[0], res.IDs[3]}, [2]string{known.ID, res.IDs[1]})
	fkEq(t, "count", fkCount(t, s), 5)
	fkEq(t, "type", fkGet(t, s, res.IDs[2]).Type, Feedback)
	fkEq(t, "diary", fkGet(t, s, *res.DiaryID).Text, "learned the layout")
	for _, id := range res.IDs[:2] {
		fkEq(t, "access count", fkGet(t, s, id).AccessCount, 1)
	}
}

func TestCheckpointKeepsGoingPastABadItem(t *testing.T) {
	s := fkStore(t)
	res := fkCheckpoint(t, s, `{"agent": "a", "entry": "e", "colour": "red"}`, 0.999,
		`"good"`, `{"text": ""}`, `{"nope": 1}`, `5`, `null`, `"also good"`)
	fkEq(t, "added", res.Added, 2)
	fkEq(t, "diary id", res.DiaryID, (*string)(nil))
	var at []int
	for _, e := range res.Errors {
		if e.Index == nil {
			at = append(at, -1)
		} else {
			at = append(at, *e.Index)
		}
	}
	fkEq(t, "errors at", at, []int{1, 2, 3, 4, -1})
	if last := res.Errors[4].Error; !strings.Contains(last, "colour") {
		t.Errorf("diary error = %q", last)
	}
	fkEq(t, "a bad agent", len(fkCheckpoint(t, s, `{"entry": "e"}`, 1).Errors), 1)
	fkEq(t, "no diary", len(fkCheckpoint(t, s, `null`, 1).Errors), 0)
}

func TestCheckpointReportsAContradictionWithoutResolvingIt(t *testing.T) {
	s := fkStore(t)
	s.embedder = fkFlatEmbedder{}
	old := fkRemember(t, s, "the user wants tabs", RememberOpts{Polarity: 1, Type: Feedback})
	res := fkCheckpoint(t, s, ``, 0.5, `{"text": "the user wants tabs always", "polarity": -1, "type": "feedback"}`)
	fkEq(t, "added", res.Added, 1)
	fkEq(t, "conflicts", len(res.Conflicts), 1)
	c := res.Conflicts[0]
	fkEq(t, "conflict", []string{c.ID, c.OtherID, c.OtherText}, []string{res.IDs[0], old.ID, old.Text})
	fkEq(t, "still live", fkGet(t, s, old.ID).SupersededBy, "")
}

// fkFlatEmbedder finds every text the same.
type fkFlatEmbedder struct{}

func (fkFlatEmbedder) Dim() int { return 16 }
func (fkFlatEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = make([]float32, 16)
		out[i][0] = 1
	}
	return out, nil
}

func TestCheckpointFindsNearDuplicatesWithinTheCall(t *testing.T) {
	s := fkStore(t)
	s.embedder = fkFlatEmbedder{}
	res := fkCheckpoint(t, s, ``, CheckpointDedup, `"one wording"`, `"another wording"`)
	fkEq(t, "added, duplicates", [2]int{res.Added, res.Duplicates}, [2]int{1, 1})
	fkEq(t, "ids", res.IDs[1], res.IDs[0])
	fkEq(t, "access count", fkGet(t, s, res.IDs[0]).AccessCount, 1)
}

func TestCheckpointThreshold(t *testing.T) {
	s := fkStore(t)
	for _, bad := range []float32{2, -0.1, float32(math.NaN())} {
		_, err := s.Checkpoint(context.Background(), nil, nil, bad)
		fkInvalid(t, err, "dedup_threshold")
	}
}
