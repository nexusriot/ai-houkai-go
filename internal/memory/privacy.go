package memory

import (
	"context"
	"slices"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/privacy"
)

// The privacy tier: what the store does about personal data in what it is
// given. "off" (the default) does nothing, "tag" marks a memory with what it
// holds, "redact" stores a placeholder in place of the value.
//
// Redaction happens before anything is embedded, journaled or written, so the
// value reaches nothing on disk. It is pattern-based and best-effort (package
// privacy), and it reads a memory's text, a fact's object and a question kept
// with feedback: not tags, sources, entity names or ids.

// privacyTier is the checked form of StoreConfig.Privacy and PIIKinds.
type privacyTier struct {
	mode  string
	kinds []string
	// err is why the settings cannot be used. A store built with them
	// refuses to write rather than keep what it was told to take out.
	err error
}

// CheckPrivacy reports what is wrong with the privacy settings of cfg, so
// that a binary can refuse to start with them.
func CheckPrivacy(cfg StoreConfig) error {
	return tierOf(cfg).err
}

func tierOf(cfg StoreConfig) privacyTier {
	mode := cfg.Privacy
	if mode == "" {
		mode = privacy.Off
	}
	t := privacyTier{}
	if t.mode, t.err = privacy.CheckMode(mode); t.err == nil {
		t.kinds, t.err = privacy.CheckKinds(cfg.PIIKinds)
	}
	if t.err != nil {
		// When unsure, redact: nothing read back through RedactText may
		// carry more than a working tier would have let through.
		t.mode, t.kinds, t.err = privacy.RedactMode, privacy.DefaultKinds(), validationErrorf("%s", t.err)
	}
	return t
}

// Privacy is the tier the store works in: "off", "tag" or "redact".
func (s *MemoryStore) Privacy() string { return s.privacy.mode }

// RedactText returns text as this store would keep it: unchanged unless the
// tier is "redact". It is for free text that is kept outside a memory's own
// text, such as a question logged with feedback.
func (s *MemoryStore) RedactText(text string) string {
	if s.privacy.mode != privacy.RedactMode {
		return text
	}
	out, _ := privacy.Redact(text, s.privacy.kinds)
	return out
}

// storedFacts is facts as RedactText leaves them, without the repeats that
// makes: two that differed only in a value now say the same.
func (s *MemoryStore) storedFacts(facts []string) []string {
	if s.privacy.mode != privacy.RedactMode {
		return facts
	}
	out := make([]string, 0, len(facts))
	for _, f := range facts {
		if f = s.RedactText(f); !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// private returns text and tags as they are to be stored. tags is not changed.
func (s *MemoryStore) private(text string, tags []string) (string, []string, error) {
	if s.privacy.err != nil {
		return "", nil, s.privacy.err
	}
	var kinds []string
	switch s.privacy.mode {
	case privacy.Off:
		return text, tags, nil
	case privacy.RedactMode:
		text, kinds = privacy.Redact(text, s.privacy.kinds)
	default:
		kinds = privacy.Kinds(text, s.privacy.kinds)
	}
	marked := tags
	for _, kind := range kinds {
		if tag := privacy.Tag + kind; !slices.Contains(marked, tag) {
			marked = append(slices.Clip(marked), tag)
		}
	}
	return text, marked, nil
}

// privateRow does the same for a row read from an archive. A row whose text
// changes loses its vector, which was made from the text as it was.
func (s *MemoryStore) privateRow(r *importRow) error {
	text, tags, err := s.private(r.mem.Text, r.mem.Tags)
	if err != nil {
		return err
	}
	r.mem.Tags = tags
	if text != r.mem.Text {
		r.mem.Text, r.mem.ContentHash, r.vec = text, ContentHash(strings.TrimSpace(text)), nil
	}
	// The value a fact is about, which FactAssert would have taken out too.
	r.mem.FactObject = s.RedactText(r.mem.FactObject)
	return nil
}

// PIIReport is what PIIScan found.
type PIIReport struct {
	Mode      string         `json:"mode"`
	Kinds     []string       `json:"kinds"`
	Scanned   int            `json:"scanned"`
	WithPII   int            `json:"with_pii"`
	ByKind    map[string]int `json:"by_kind"`
	Memories  []PIIMemory    `json:"memories"`
	Truncated bool           `json:"truncated"`
}

// PIIMemory names a memory that holds personal data, and of what kinds.
type PIIMemory struct {
	ID    string   `json:"id"`
	Kinds []string `json:"kinds"`
}

// PIIScan says which memories hold personal data, by the kinds this store
// looks for (or kinds, when not nil). It reads only, and a value is never
// returned: only which memory holds one, and of what kind. At most limit
// memories are listed.
func (s *MemoryStore) PIIScan(ctx context.Context, limit int, kinds []string) (PIIReport, error) {
	if limit < 0 {
		return PIIReport{}, validationErrorf("limit must be a non-negative integer")
	}
	wanted := s.privacy.kinds
	if kinds != nil {
		var err error
		if wanted, err = privacy.CheckKinds(kinds); err != nil {
			return PIIReport{}, validationErrorf("%s", err)
		}
	}
	mems, err := s.ListRecentPage(ctx, ListRecentOpts{IncludeSuperseded: true, IncludeExpired: true})
	if err != nil {
		return PIIReport{}, err
	}
	report := PIIReport{Mode: s.privacy.mode, Kinds: slices.Clone(wanted), Scanned: len(mems),
		ByKind: map[string]int{}, Memories: []PIIMemory{}}
	for _, m := range mems {
		held := privacy.Kinds(m.Text, wanted)
		if len(held) == 0 {
			continue
		}
		for _, kind := range held {
			report.ByKind[kind]++
		}
		if report.WithPII++; len(report.Memories) < limit {
			report.Memories = append(report.Memories, PIIMemory{ID: m.ID, Kinds: held})
		}
	}
	report.Truncated = report.WithPII > limit
	return report, nil
}
