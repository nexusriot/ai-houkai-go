package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// A diary entry is an ordinary episodic memory with source "diary:<agent>", so
// it is searchable, it decays, and reflection condenses a run of them.

const (
	diaryScheme = "diary:"
	// CheckpointDedup is the similarity at which Checkpoint takes an item for
	// one the store already has.
	CheckpointDedup = 0.90
)

// DiaryEntry is one entry to append to an agent's diary.
type DiaryEntry struct {
	Agent      string
	Entry      string
	Topic      string
	Project    string
	Importance *float32
	Trust      TrustLevel
	// IdempotencyKey: a repeated key for the same agent returns the entry it
	// wrote the first time.
	IdempotencyKey string
}

var agentGaps = regexp.MustCompile(`[^a-z0-9._-]+`)

func agentName(agent string) (string, error) {
	name := strings.Trim(agentGaps.ReplaceAllString(strings.ToLower(strings.TrimSpace(agent)), "-"), "-")
	if name == "" {
		return "", validationErrorf("agent must contain at least one letter or digit")
	}
	return name, nil
}

// DiaryWrite appends an entry; it returns the entry and whether it was newly
// written. Without a key every call writes, even when the text is one the
// store has seen.
func (s *MemoryStore) DiaryWrite(ctx context.Context, e DiaryEntry) (Memory, bool, error) {
	m, fresh, err := s.diaryMemory(ctx, e)
	if err != nil || !fresh {
		return m, false, err
	}
	return m, true, s.addBuilt(ctx, []Memory{m}, nil)
}

// diaryMemory is the memory an entry makes, or, with false, the one an earlier
// write under its key made.
func (s *MemoryStore) diaryMemory(ctx context.Context, e DiaryEntry) (Memory, bool, error) {
	name, err := agentName(e.Agent)
	if err != nil {
		return Memory{}, false, err
	}
	idem := ""
	if e.IdempotencyKey != "" {
		sum := sha256.Sum256([]byte(name + "\n" + e.IdempotencyKey))
		idem = hex.EncodeToString(sum[:])[:32]
		found, err := s.backend.SearchMetadata(ctx, map[string]string{"idem_key": idem}, 1)
		if err != nil {
			return Memory{}, false, err
		}
		if len(found) > 0 {
			return itemsToMemories(found)[0], false, nil
		}
	}
	tags := []string{"diary", "agent:" + name}
	if e.Project != "" {
		tags = append(tags, "project:"+e.Project)
	}
	if e.Topic != "" {
		tags = append(tags, "topic:"+e.Topic)
	}
	m, err := s.buildMemory(e.Entry, RememberOpts{Type: Episodic, Tags: tags,
		Importance: e.Importance, Source: diaryScheme + name, Trust: e.Trust})
	if err != nil {
		return Memory{}, false, err
	}
	m.IdemKey = idem
	return m, true, nil
}

// DiaryRead returns an agent's latest entries, newest first. project "" means
// any; since 0 means no limit.
func (s *MemoryStore) DiaryRead(ctx context.Context, agent string, lastN int, project string, since float64) ([]Memory, error) {
	if lastN < 0 {
		return nil, validationErrorf("last_n must be >= 0")
	}
	name, err := agentName(agent)
	if err != nil {
		return nil, err
	}
	rows, err := s.rowsOf(ctx, diaryScheme+name)
	if err != nil {
		return nil, err
	}
	now := nowFloat()
	out := []Memory{}
	for _, m := range rows {
		if m.SupersededBy == "" && (m.ExpiresAt == 0 || m.ExpiresAt > now) &&
			(project == "" || contains(m.Tags, "project:"+project)) && m.CreatedAt >= since {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out[:min(lastN, len(out))], nil
}

// CheckpointError is one item that could not be stored; Index is nil for the
// diary entry.
type CheckpointError struct {
	Index *int   `json:"index"`
	Error string `json:"error"`
}

// CheckpointConflict is a stored item that seems to contradict a memory.
type CheckpointConflict struct {
	ID         string  `json:"id"`
	OtherID    string  `json:"other_id"`
	OtherText  string  `json:"other_text"`
	Similarity float64 `json:"similarity"`
	Reason     string  `json:"reason"`
}

// CheckpointResult reports Checkpoint.
type CheckpointResult struct {
	Added      int                  `json:"added"`
	Duplicates int                  `json:"duplicates"`
	IDs        []string             `json:"ids"` // one per item stored or matched
	Conflicts  []CheckpointConflict `json:"conflicts"`
	Errors     []CheckpointError    `json:"errors"`
	DiaryID    *string              `json:"diary_id"`
}

// CheckpointItem is one memory to file, or why it could not be read.
type CheckpointItem struct {
	RememberItem
	Err error
}

// Checkpoint stores several memories and one diary entry in a single call.
//
// An item the store already has, exactly or at least threshold similar, only
// counts as a recall of the existing memory. One that seems to contradict a
// memory is stored and reported, never resolved. A bad item is reported in
// Errors and does not stop the others.
func (s *MemoryStore) Checkpoint(ctx context.Context, items []CheckpointItem, diary *DiaryEntry,
	threshold float32) (CheckpointResult, error) {
	out := CheckpointResult{IDs: []string{}, Conflicts: []CheckpointConflict{}, Errors: []CheckpointError{}}
	if !(threshold >= 0 && threshold <= 1) {
		return out, validationErrorf("dedup_threshold must be between 0 and 1")
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return out, err
	}
	var entry []Memory // the diary entry, if one is to be written
	var diaryID *string
	var problem error
	if diary != nil {
		m, fresh, err := s.diaryMemory(ctx, *diary)
		switch {
		case err == nil:
			diaryID = &m.ID
			if fresh {
				entry = append(entry, m)
			}
		case IsValidationError(err):
			problem = err
		default:
			return out, err
		}
	}
	if err := s.checkpointItems(ctx, items, entry, threshold, &out); err != nil {
		return out, err
	}
	out.DiaryID = diaryID
	if problem != nil {
		out.Errors = append(out.Errors, CheckpointError{Error: "diary: " + problem.Error()})
	}
	return out, nil
}

// checkpointItems files items, and also as they are, embedded and written
// along with them.
func (s *MemoryStore) checkpointItems(ctx context.Context, items []CheckpointItem, also []Memory, threshold float32, out *CheckpointResult) error {
	var built []Memory
	for i, it := range items {
		err := it.Err
		var m Memory
		if err == nil {
			m, err = s.buildMemory(it.Text, it.RememberOpts)
		}
		if err != nil {
			index := i
			out.Errors = append(out.Errors, CheckpointError{&index, err.Error()})
			continue
		}
		built = append(built, m)
	}
	// Texts the store lacks, embedded in one call. By hash, not id: a repeated
	// item shares them.
	digests := make([]string, len(built))
	for i, m := range built {
		digests[i] = m.ContentHash
	}
	same, err := s.findByContentHashes(ctx, digests)
	if err != nil {
		return err
	}
	if same == nil {
		same = map[string]Memory{}
	}
	vectors := map[string][]float32{}
	var hashes, texts []string
	for _, m := range built {
		if _, ok := same[m.ContentHash]; !ok && !contains(hashes, m.ContentHash) {
			hashes, texts = append(hashes, m.ContentHash), append(texts, m.Text)
		}
	}
	for _, m := range also {
		texts = append(texts, m.Text)
	}
	var alsoVecs [][]float32
	if len(texts) > 0 {
		vecs, err := s.embed(ctx, texts)
		if err != nil {
			return err
		}
		for i, h := range hashes {
			vectors[h] = vecs[i]
		}
		alsoVecs = vecs[len(hashes):]
	}

	var added []Memory
	var addedVecs [][]float32
	touched := map[string]bool{}
	var touch []*Memory
	for _, m := range built {
		twin, dup := same[m.ContentHash]
		var found []Conflict
		if !dup {
			vec := vectors[m.ContentHash]
			hits, err := s.backend.Query(ctx, vec, 12)
			if err != nil {
				return err
			}
			// Items of this call are not in the store yet, so they are compared
			// here, as if each had been written before the next.
			near := hitsToMemoriesWithScore(hits)
			for i, a := range added {
				near = append(near, MemoryWithScore{Memory: a, Score: vector.CosineSim(vec, addedVecs[i])})
			}
			sort.SliceStable(near, func(i, j int) bool { return near[i].Score > near[j].Score })
			found = detectConflicts(m, near, threshold, s.cfg.ConflictFn)
			for _, c := range found {
				if c.Kind == KindDuplicate {
					twin, dup = c.B, true
					break
				}
			}
		}
		if dup {
			if !touched[twin.ID] {
				touched[twin.ID] = true
				kept := twin
				touch = append(touch, &kept)
			}
			out.Duplicates++
			out.IDs = append(out.IDs, twin.ID)
			continue
		}
		added, addedVecs = append(added, m), append(addedVecs, vectors[m.ContentHash])
		same[m.ContentHash] = m
		out.Added++
		out.IDs = append(out.IDs, m.ID)
		for _, c := range found {
			text := []rune(c.B.Text)
			out.Conflicts = append(out.Conflicts, CheckpointConflict{m.ID, c.B.ID,
				string(text[:min(200, len(text))]), math.Round(float64(c.Similarity)*1e4) / 1e4, c.Reason})
		}
	}
	if err := s.addBuilt(ctx, append(added, also...), append(addedVecs, alsoVecs...)); err != nil {
		return err
	}
	return s.touchMany(ctx, touch)
}

// addBuilt embeds (unless vecs are given), stores and journals new memories.
func (s *MemoryStore) addBuilt(ctx context.Context, mems []Memory, vecs [][]float32) error {
	if len(mems) == 0 {
		return nil
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return err
	}
	if vecs == nil {
		texts := make([]string, len(mems))
		for i, m := range mems {
			texts[i] = m.Text
		}
		var err error
		if vecs, err = s.embed(ctx, texts); err != nil {
			return err
		}
	}
	if len(vecs) != len(mems) {
		return fmt.Errorf("embedder returned %d vectors for %d texts", len(vecs), len(mems))
	}
	items := make([]vector.Item, len(mems))
	for i, m := range mems {
		items[i] = vector.Item{ID: m.ID, Content: m.Text, Embedding: vecs[i], Metadata: MemoryToMetadata(m)}
	}
	ctx, done, err := s.whole(ctx)
	if err != nil {
		return err
	}
	defer done()
	if err := s.backend.Add(ctx, items); err != nil {
		return err
	}
	for _, m := range mems {
		s.recordCall("remember")
		s.journalEntry("remember", m.ID, nil, m.ToDict(), nil)
	}
	s.gapsAnswered(ctx, mems, vecs)
	return nil
}
