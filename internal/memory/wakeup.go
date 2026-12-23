package memory

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/fence"
)

// The block a new session starts with is built from metadata alone: nothing
// here embeds or searches, so it can be rebuilt after every drain and read
// back by a hook in milliseconds.

const (
	// WakeupBudget is the default token budget of WakeupPack.
	WakeupBudget = 400

	identityChars        = 1200
	wakeupKnowledgeLimit = 20
	wakeupScanLimit      = 2000
	wakeupHeader         = "## What you remember"
	wakeupDecayRate      = 0.1
)

// identityText is who the user says they are.
func identityText() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(home, ".ai_houkai", "identity.md"))
	if err != nil {
		return ""
	}
	text := []rune(strings.TrimSpace(strings.ToValidUTF8(string(raw), "\uFFFD")))
	return string(text[:min(len(text), identityChars)])
}

// inProject reports whether tags name no project or the given one.
func inProject(tags []string, project string) bool {
	named := false
	for _, t := range tags {
		if t == "project:"+project {
			return true
		}
		named = named || strings.HasPrefix(t, "project:")
	}
	return project == "" || !named
}

// clipEntry is the head of a diary entry and as many of its last lines as fit.
func clipEntry(text string, budget int, count func(string) int) string {
	if count(text) <= budget {
		return text
	}
	lines := strings.Split(text, "\n")
	clip := func(from int) string {
		return strings.Join(append([]string{lines[0], "…"}, lines[from:]...), "\n")
	}
	from := len(lines)
	for from > 1 && count(clip(from-1)) <= budget {
		from--
	}
	if clipped := clip(from); count(clipped) <= budget {
		return clipped
	}
	return ""
}

// WakeupOpts are the arguments of WakeupPack. TokenBudget is taken literally.
type WakeupOpts struct {
	TokenBudget int
	MinTrust    TrustLevel // "" = reported
	Project     string     // leaves out memories tagged for a different one
}

// WakeupPack tells who the user is, their standing instructions, and what
// still matters.
//
// In order: ~/.ai_houkai/identity.md, pinned trusted memories, other pinned
// memories, the strongest non-episodic memories, and the latest diary entry.
// The first two are the user's own words and are not charged to TokenBudget;
// the rest is fenced as recalled data. Nothing below MinTrust is included.
func (s *MemoryStore) WakeupPack(ctx context.Context, o WakeupOpts) (PackResult, error) {
	if o.TokenBudget < 0 {
		return PackResult{}, validationErrorf("token_budget must be >= 0")
	}
	if o.MinTrust == "" {
		o.MinTrust = TrustReported
	}
	if err := validateChoice(string(o.MinTrust), TrustLevels, "min_trust"); err != nil {
		return PackResult{}, err
	}
	floor := TrustRank(o.MinTrust)
	pinned, err := s.PinnedMemories(ctx)
	if err != nil {
		return PackResult{}, err
	}
	var standing []Memory
	var body []MemoryWithScore
	for _, m := range pinned {
		switch rank := TrustRank(m.Trust); {
		case rank > floor:
		case rank == 0:
			standing = append(standing, m)
		case inProject(m.Tags, o.Project):
			body = append(body, MemoryWithScore{Memory: m, Score: 1})
		}
	}
	known, latest, err := s.wakeupCandidates(ctx, floor, o.Project)
	if err != nil {
		return PackResult{}, err
	}
	return assembleWakeup(o.TokenBudget, standing, append(body, known...), latest), nil
}

func assembleWakeup(budget int, standing []Memory, noted []MemoryWithScore, latest *Memory) PackResult {
	count := EstimateTokens
	out := PackResult{Items: []PackedMemory{}, Budget: budget}
	var sections []string
	if identity := identityText(); identity != "" {
		sections = append(sections, identity)
	}
	if len(standing) > 0 {
		lines := []string{fence.StandingHeader}
		for _, m := range standing {
			line := packLine(m, true)
			lines = append(lines, line)
			out.Items = append(out.Items, PackedMemory{Memory: m, Score: 1, Tokens: count(line)})
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	for _, text := range sections {
		out.OverheadTokens += count(text)
	}

	lastLine := ""
	if latest != nil {
		// Packed first so a long list of facts cannot crowd it out, but capped
		// at half so it cannot crowd them out either.
		entry := indentRest(latest.Text)
		text := clipEntry(entry, max(budget/2-8, 0), count)
		if text != "" {
			lastLine = "Last session" + trustMark([]Memory{*latest}) + ":\n" + text
			out.UsedTokens = count(lastLine)
		}
		out.Truncated = text != entry
	}
	var body []string
	for _, r := range noted {
		line := packLine(r.Memory, false)
		cost := count(line)
		if out.UsedTokens+cost > budget {
			out.Truncated = true
			continue
		}
		out.UsedTokens += cost
		body = append(body, line)
		out.Items = append(out.Items, PackedMemory{Memory: r.Memory, Score: r.Score, Tokens: cost})
	}
	if lastLine != "" {
		body = append(body, lastLine)
		out.Items = append(out.Items, PackedMemory{Memory: *latest, Score: 1, Tokens: count(lastLine)})
	}
	if len(body) > 0 {
		sections = append(sections, fence.Block(wakeupHeader, strings.Join(body, "\n")))
		out.OverheadTokens += count(fence.Block(wakeupHeader, ""))
		out.Fenced = true
	}
	out.Text = strings.Join(sections, "\n\n")
	return out
}

// wakeupCandidates finds the strongest standing knowledge and the latest diary
// entry.
func (s *MemoryStore) wakeupCandidates(ctx context.Context, floor int, project string) ([]MemoryWithScore, *Memory, error) {
	items, err := s.backend.All(ctx)
	if err != nil {
		return nil, nil, err
	}
	now := nowFloat()
	var known []Memory
	var latest *Memory
	for _, m := range itemsToMemories(items) {
		if m.SupersededBy != "" || TrustRank(m.Trust) > floor ||
			(m.ExpiresAt > 0 && m.ExpiresAt <= now) || !isValidAt(m, now) || !inProject(m.Tags, project) {
			continue
		}
		if strings.HasPrefix(m.Source, diaryScheme) {
			if latest == nil || m.CreatedAt > latest.CreatedAt {
				entry := m
				latest = &entry
			}
		} else if m.Type != Episodic && !m.Pinned && !contains(m.Tags, cards.Tag) {
			known = append(known, m)
		}
	}
	sort.SliceStable(known, func(i, j int) bool { return known[i].CreatedAt > known[j].CreatedAt })
	known = known[:min(len(known), wakeupScanLimit)]
	ranked := make([]MemoryWithScore, len(known))
	for i, m := range known {
		days := max(0, now-m.LastAccessed) / 86400
		ranked[i] = MemoryWithScore{Memory: m, Score: m.Importance * float32(math.Exp(-wakeupDecayRate*days))}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Score != ranked[j].Score {
			return ranked[i].Score > ranked[j].Score
		}
		return ranked[i].ID < ranked[j].ID
	})
	return ranked[:min(len(ranked), wakeupKnowledgeLimit)], latest, nil
}
