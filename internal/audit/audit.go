// Package audit reports how well a store is organised: read-only checks that
// need no embedding.
package audit

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/entities"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
)

const (
	maxExamples   = 5
	collapseShare = 0.6
	collapseMin   = 10
	staleJobAge   = 24 * time.Hour
)

// Values of Check.Status.
const (
	OK        = "ok"
	Attention = "attention"
	NotUsed   = "n/a" // the feature is not in use
)

// Check is one finding: how many it found, examples and what fixes it.
type Check struct {
	Name     string   `json:"name"`
	Status   string   `json:"status"`
	Count    int      `json:"count"`
	Examples []string `json:"examples"`
	Fix      string   `json:"fix"`
}

func check(name string, found []string, fix string, used bool) Check {
	c := Check{Name: name, Status: OK, Examples: []string{}}
	switch {
	case !used:
		c.Status = NotUsed
	case len(found) > 0:
		c.Status, c.Count, c.Fix = Attention, len(found), fix
		c.Examples = found[:min(len(found), maxExamples)]
	}
	return c
}

// oneEditApart reports whether two different tags differ by one letter.
func oneEditApart(x, y string) bool {
	a, b := []rune(x), []rune(y)
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(b)-len(a) > 1 || x == y {
		return false
	}
	i := 0
	for i < len(a) && a[i] == b[i] {
		i++
	}
	if len(a) == len(b) {
		// Numbered tags are a series, not misspellings of each other.
		return slices.Equal(a[i+1:], b[i+1:]) && !unicode.IsDigit(a[i]) && !unicode.IsDigit(b[i])
	}
	return slices.Equal(a[i:], b[i+1:]) && !unicode.IsDigit(b[i])
}

// similarTags finds pairs that look like one tag spelled twice, as (rarer,
// more used).
func similarTags(counts map[string]int) [][2]string {
	groups := map[string][]string{}
	tags := make([]string, 0, len(counts))
	for tag := range counts {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	for _, tag := range tags {
		plain := strings.NewReplacer("-", "", "_", "").Replace(entities.Fold(tag))
		if strings.HasSuffix(plain, "s") && utf8.RuneCountInString(plain) > 3 {
			plain = plain[:len(plain)-1]
		}
		groups[plain] = append(groups[plain], tag)
		// Structured tags (project:x) and short ones differ on purpose.
		if r := []rune(tag); !strings.Contains(tag, ":") && len(r) >= 5 {
			for i := range r {
				key := "\x00" + string(r[:i]) + string(r[i+1:])
				groups[key] = append(groups[key], tag)
			}
			groups["\x00"+tag] = append(groups["\x00"+tag], tag)
		}
	}
	found := map[[2]string]bool{}
	for key, group := range groups {
		for i, a := range group {
			for _, b := range group[i+1:] {
				if a == b || strings.HasPrefix(key, "\x00") && !oneEditApart(a, b) {
					continue
				}
				if counts[a] > counts[b] || counts[a] == counts[b] && a > b {
					found[[2]string{b, a}] = true
				} else {
					found[[2]string{a, b}] = true
				}
			}
		}
	}
	pairs := make([][2]string, 0, len(found))
	for p := range found {
		pairs = append(pairs, p)
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i][0] != pairs[j][0] {
			return pairs[i][0] < pairs[j][0]
		}
		return pairs[i][1] < pairs[j][1]
	})
	return pairs
}

func short(id string) string { return id[:min(8, len(id))] }

// Run makes every check.
func Run(ctx context.Context, store *memory.MemoryStore) ([]Check, error) {
	mems, err := store.ListRecentPage(ctx, memory.ListRecentOpts{IncludeSuperseded: true, IncludeExpired: true})
	if err != nil {
		return nil, err
	}
	var live []memory.Memory
	known, counts := map[string]bool{}, map[string]int{}
	for _, m := range mems {
		known[m.ID] = true
		if m.SupersededBy == "" {
			live = append(live, m)
			for _, t := range m.Tags {
				counts[t]++
			}
		}
	}
	checks := append(tagChecks(live, counts), linkChecks(mems, known)...)
	indexChecks, err := linkIndexChecks(ctx, store, mems)
	if err != nil {
		return nil, err
	}
	checks = append(checks, indexChecks...)
	for _, part := range []func() ([]Check, error){
		func() ([]Check, error) { return sourceChecks(store, live, known) },
		func() ([]Check, error) { return factChecks(ctx, store) },
		func() ([]Check, error) { return autolinkChecks(ctx, store) },
		func() ([]Check, error) { return spoolChecks(store) },
	} {
		more, err := part()
		if err != nil {
			return nil, err
		}
		checks = append(checks, more...)
	}
	return checks, nil
}

func tagChecks(live []memory.Memory, counts map[string]int) []Check {
	const merge = "houkai tags merge <tag to keep> <other tags>"
	tags := make([]string, 0, len(counts))
	for t := range counts {
		tags = append(tags, t)
	}
	sort.Slice(tags, func(i, j int) bool {
		if counts[tags[i]] != counts[tags[j]] {
			return counts[tags[i]] > counts[tags[j]]
		}
		return tags[i] < tags[j]
	})
	var collapsed, once, similar []string
	for _, t := range tags {
		if len(live) >= collapseMin && float64(counts[t]) > collapseShare*float64(len(live)) {
			collapsed = append(collapsed, fmt.Sprintf("%s: %d of %d memories", t, counts[t], len(live)))
		}
		if counts[t] == 1 {
			once = append(once, t)
		}
	}
	for _, p := range similarTags(counts) {
		similar = append(similar, p[0]+" ~ "+p[1])
	}
	used := len(counts) > 0
	return []Check{
		check("tag_collapse", collapsed, "houkai topics propose", used),
		check("tags_used_once", once, merge, used),
		check("similar_tags", similar, merge, used),
	}
}

func linkChecks(mems []memory.Memory, known map[string]bool) []Check {
	var orphans, odd []string
	used := false
	for _, m := range mems {
		seen := map[memory.Link]bool{}
		for _, l := range m.Links {
			used = true
			line := fmt.Sprintf("%s → %s (%s)", short(m.ID), l.To, l.Rel)
			if !known[l.To] {
				orphans = append(orphans, line)
			}
			if l.To == m.ID || seen[l] {
				odd = append(odd, line)
			}
			seen[l] = true
		}
	}
	const fix = "houkai unlink <from> <to>"
	return []Check{check("orphan_links", orphans, fix, used), check("self_or_repeated_links", odd, fix, used)}
}

func sourceChecks(store *memory.MemoryStore, live []memory.Memory, known map[string]bool) ([]Check, error) {
	sources, err := store.ListSources("")
	if err != nil {
		return nil, err
	}
	var unfinished, broken []string
	for _, s := range sources {
		if s.State != "complete" {
			unfinished = append(unfinished, s.Source)
		}
	}
	hasCards := false
	for _, m := range live {
		if !slices.Contains(m.Tags, cards.Tag) {
			continue
		}
		hasCards = true
		missing := 0
		for _, l := range m.Links {
			if l.Rel == memory.RelDerivedFrom && !known[l.To] {
				missing++
			}
		}
		if missing > 0 {
			broken = append(broken, fmt.Sprintf("%s: %d missing", m.Source, missing))
		}
	}
	const fix = "houkai ingest <file>"
	return []Check{check("incomplete_sources", unfinished, fix, len(sources) > 0),
		check("cards_with_missing_chunks", broken, fix+" --cards on", hasCards)}, nil
}

func factChecks(ctx context.Context, store *memory.MemoryStore) ([]Check, error) {
	facts, err := store.OpenFacts(ctx)
	if err != nil {
		return nil, err
	}
	vocab, err := memory.LoadFactVocabulary()
	if err != nil {
		return nil, err
	}
	used := map[string]int{}
	var unknown, once []string
	for _, m := range facts {
		used[m.FactPredicate]++
		if _, ok := vocab[m.FactPredicate]; !ok {
			unknown = append(unknown, m.Text)
		}
	}
	for p, n := range used {
		if n == 1 {
			once = append(once, p)
		}
	}
	sort.Strings(once)
	const fix = "houkai fact normalize plan"
	return []Check{check("fact_vocabulary", unknown, fix, len(facts) > 0),
		check("predicates_used_once", once, fix, len(facts) > 0)}, nil
}

func autolinkChecks(ctx context.Context, store *memory.MemoryStore) ([]Check, error) {
	found, err := store.PruneAutolinks(ctx, false)
	if err != nil {
		return nil, err
	}
	var stale []string
	for _, e := range found.Stale {
		stale = append(stale, short(e.Src)+" → "+short(e.Dst))
	}
	cfg := store.Config()
	_, err = os.Stat(memory.AutolinksPath(cfg.Path, cfg.Collection))
	return []Check{check("stale_auto_links", stale, "houkai links prune-auto --apply", err == nil)}, nil
}

func spoolChecks(store *memory.MemoryStore) ([]Check, error) {
	cfg := store.Config()
	failed, err := spool.Failed(cfg.Path, cfg.Collection)
	if err != nil {
		return nil, err
	}
	pending, err := spool.Pending(cfg.Path, cfg.Collection)
	if err != nil {
		return nil, err
	}
	var failures, old []string
	for _, j := range failed {
		failures = append(failures, j.Kind+": "+j.Error)
	}
	limit := float64(time.Now().Add(-staleJobAge).Unix())
	for _, j := range pending {
		if j.CreatedAt < limit {
			old = append(old, j.Kind)
		}
	}
	_, err = os.Stat(spool.Dir(cfg.Path, cfg.Collection))
	return []Check{check("failed_hook_jobs", failures, "houkai spool retry-failed", err == nil),
		check("old_hook_jobs", old, "houkai spool drain", err == nil)}, nil
}
