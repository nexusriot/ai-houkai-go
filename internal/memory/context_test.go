package memory

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var srcWords = []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf"}

// srcWordStore holds one source of seven chunks, one per word.
func srcWordStore(t *testing.T) (*srcStore, []string) {
	t.Helper()
	s := srcNew(t)
	var parts []string
	for _, w := range srcWords {
		parts = append(parts, fmt.Sprintf("Paragraph %s has its own words about the %s subject matter.", w, w))
	}
	res := s.file(strings.Join(parts, "\n\n"), func(o *IngestOpts) { o.MaxChars = srcPtr(70) })
	if res.Added != len(srcWords) {
		t.Fatalf("filed %d chunks", res.Added)
	}
	return s, res.IDs
}

func srcAround(h MemoryWithScore) string {
	word := func(cs []NearChunk) string {
		var out []string
		for _, c := range cs {
			out = append(out, strings.Fields(c.Text)[1])
		}
		return strings.Join(out, " ")
	}
	return word(h.Around.Before) + " | " + word(h.Around.After)
}

func TestContextChunks(t *testing.T) {
	s, ids := srcWordStore(t)
	s.add("a memory written by hand", RememberOpts{})
	_, err := s.Edit(srcCtx, ids[3], EditOpts{Tags: []string{"mine"}})
	srcOK(t, err)
	for _, c := range []struct {
		name, query string
		opts        RecallOpts
		index       int
		want        string
	}{
		{"in source order", s.get(ids[3]).Text, RecallOpts{Context: 2}, 3, "bravo charlie | echo foxtrot"},
		{"at the start", s.get(ids[0]).Text, RecallOpts{Context: 2}, 0, " | bravo charlie"},
		{"without a source", "a memory written by hand", RecallOpts{Context: 2}, NoChunk, " | "},
		{"scope filters do not hide a neighbour", s.get(ids[3]).Text, RecallOpts{Context: 1, Tag: "mine"}, 3, "charlie | echo"},
	} {
		t.Run(c.name, func(t *testing.T) {
			hit := s.find(c.query, 1, c.opts)[0]
			srcEq(t, "around", srcAround(hit), c.want)
			srcEq(t, "index", hit.Around.ChunkIndex, c.index)
		})
	}

	text := s.get(ids[3]).Text
	for _, h := range s.find(text, 3, RecallOpts{}) {
		if h.Around != nil {
			t.Error("context nobody asked for")
		}
	}
	for _, h := range s.find(text, 8, RecallOpts{Context: 1}) {
		srcEq(t, "a hit repeated as context", srcAround(h), " | ")
	}
	for _, bad := range []int{-1, ContextLimit + 1} {
		if _, err := s.Recall(srcCtx, "x", 3, RecallOpts{Context: bad}); !IsValidationError(err) {
			t.Errorf("context %d: %v", bad, err)
		}
	}
}

func TestANeighbourMustBeAdmissible(t *testing.T) {
	past := fmt.Sprint(time.Now().Unix() - 5)
	for name, hide := range map[string]func(*srcStore, string) error{
		"expired": func(s *srcStore, id string) error {
			return s.db.UpdateMetadata(srcCtx, id, map[string]string{"expires_at": past})
		},
		"ended": func(s *srcStore, id string) error {
			return s.db.UpdateMetadata(srcCtx, id, map[string]string{"valid_until": past})
		},
		"superseded": func(s *srcStore, id string) error {
			return s.Supersede(srcCtx, id, s.add("something else", RememberOpts{}).ID)
		},
		"untrusted": func(s *srcStore, id string) error {
			_, err := s.Edit(srcCtx, id, EditOpts{Trust: srcPtr(TrustUntrusted)})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, ids := srcWordStore(t)
			srcOK(t, hide(s, ids[4]))
			hit := s.find(s.get(ids[3]).Text, 1, RecallOpts{Context: 1, MinTrust: TrustReported})[0]
			srcEq(t, "around", srcAround(hit), "charlie | ")
		})
	}
}

func TestReadingContextIsNotARecall(t *testing.T) {
	s, ids := srcWordStore(t)
	text := s.get(ids[3]).Text
	s.emb.calls = nil
	s.find(text, 1, RecallOpts{Context: 2})
	srcEq(t, "embedder calls", len(s.emb.calls), 1)
	for i, id := range ids {
		want := 0
		if i == 3 {
			want = 1
		}
		srcEq(t, "access count of "+srcWords[i], s.get(id).AccessCount, want)
	}
}

func TestContextIsBounded(t *testing.T) {
	s := srcNew(t)
	var parts []string
	for i := range 5 {
		parts = append(parts, fmt.Sprintf("Part %d ", i)+strings.Repeat("word ", 300))
	}
	res := s.file(strings.Join(parts, "\n\n"), func(o *IngestOpts) { o.MaxChars = srcPtr(1600) })
	hit := s.find(s.get(res.IDs[2]).Text, 1, RecallOpts{Context: 2})[0]
	size, at := 0, []int{}
	for _, c := range hit.Around.all() {
		size += utf8.RuneCountInString(c.Text)
		at = append(at, c.ChunkIndex)
	}
	if size > contextMaxChars || !slices.Equal(at, []int{1, 3}) {
		t.Errorf("%d characters from chunks %v", size, at)
	}
}

func srcCount(text string) int { return len(strings.Fields(text)) }

// The chunk between two hits is rendered once.
func TestAPackJoinsNeighbouringHits(t *testing.T) {
	s, ids := srcWordStore(t)
	ranked := []MemoryWithScore{{Memory: *s.get(ids[1]), Score: 0.9}, {Memory: *s.get(ids[3]), Score: 0.8}}
	srcOK(t, s.attachContext(srcCtx, ranked, 1, func(Memory) bool { return true }))
	res := packRanked(ranked, packSpec{budget: 500, countFn: srcCount, runs: true})
	var order []string
	for _, w := range strings.Fields(res.Text) {
		if slices.Contains(srcWords, w) {
			order = append(order, w)
		}
	}
	var want []string
	for _, w := range srcWords[:5] {
		want = append(want, w, w)
	}
	srcEq(t, "order", order, want)
	srcEq(t, "marks", [2]int{strings.Count(res.Text, "▸"), strings.Count(res.Text, "- (episodic)")}, [2]int{2, 1})
	srcEq(t, "items", len(res.Items), 2)
	srcEq(t, "used", res.Items[0].Tokens+res.Items[1].Tokens, res.UsedTokens)
}

func TestGroupRunsKeepsRankOrder(t *testing.T) {
	hit := func(source string, i int) MemoryWithScore {
		return MemoryWithScore{Memory: Memory{ID: fmt.Sprint(source, i), Source: source, ChunkIndex: i},
			Around: &Around{ChunkIndex: i}}
	}
	loose := MemoryWithScore{Memory: Memory{ID: "loose", ChunkIndex: NoChunk}, Around: &Around{}}
	var got [][]string
	for _, run := range groupRuns([]MemoryWithScore{hit("a", 5), loose, hit("b", 6), hit("a", 9), hit("a", 6)}) {
		got = append(got, srcIDs(run))
	}
	srcEq(t, "runs", got, [][]string{{"a5", "a6"}, {"loose"}, {"b6"}, {"a9"}})
}

func TestAPackWithContextKeepsItsBudget(t *testing.T) {
	s, ids := srcWordStore(t)
	text := s.get(ids[3]).Text
	for _, fenced := range []bool{false, true} {
		for budget := 0; budget < 160; budget += 7 {
			res, err := s.RecallPack(srcCtx, text, PackOpts{TokenBudget: budget, TokenCounter: srcCount,
				Context: 1, Header: srcPtr(""), Fence: fenced, NoTouch: true})
			srcOK(t, err)
			sum := 0
			for _, it := range res.Items {
				sum += it.Tokens
			}
			if res.UsedTokens > budget || sum != res.UsedTokens || !fenced && srcCount(res.Text) > budget {
				t.Errorf("fence %v, budget %d: used %d, items %d, text %d", fenced, budget,
					res.UsedTokens, sum, srcCount(res.Text))
			}
		}
	}
}

func TestARunTooBigForTheBudgetFallsBackToTheHit(t *testing.T) {
	s, ids := srcWordStore(t)
	m := *s.get(ids[3])
	res, err := s.RecallPack(srcCtx, m.Text, PackOpts{TokenBudget: srcCount(packLine(m, false)),
		TokenCounter: srcCount, Context: 2, Header: srcPtr("")})
	srcOK(t, err)
	if !res.Truncated || strings.Contains(res.Text, "▸") || !strings.Contains(res.Text, m.Text) {
		t.Errorf("truncated %v, text %q", res.Truncated, res.Text)
	}
}

// A doubtful neighbour marks the entry, whatever the hit itself is.
func TestAPackMarksTheLeastTrustedPart(t *testing.T) {
	for _, c := range []struct {
		chunk int
		trust TrustLevel
	}{{3, TrustReported}, {4, TrustUntrusted}} {
		s, ids := srcWordStore(t)
		_, err := s.Edit(srcCtx, ids[c.chunk], EditOpts{Trust: &c.trust})
		srcOK(t, err)
		res, err := s.RecallPack(srcCtx, s.get(ids[3]).Text, PackOpts{TokenBudget: 400, MaxItems: 1,
			TokenCounter: srcCount, Context: 1, Header: srcPtr("")})
		srcOK(t, err)
		if want := fmt.Sprintf("- (episodic) [%s] ", c.trust); !strings.HasPrefix(res.Text, want) {
			t.Errorf("text %q, want prefix %q", res.Text, want)
		}
	}
}
