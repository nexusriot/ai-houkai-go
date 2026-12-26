package decay

import (
	"context"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// Engine applies time-based decay to prune stale memories.
type Engine struct {
	store        Storable
	DecayRate    float32
	MinScore     float32
	ProtectTypes []memory.MemoryType

	// FrequencyWeight is the recall-reinforcement strength: the decay score is
	// multiplied by 1 + FrequencyWeight × ln(1 + access_count), so a
	// frequently-recalled memory ages out more slowly than an untouched one of
	// equal importance and age. 0 (the default) disables reinforcement — scores
	// match the recency-only behaviour. With it enabled the score can exceed
	// importance; MinScore is interpreted against the reinforced value.
	FrequencyWeight float32

	// UtilityWeight is how strongly feedback on a memory counts (see
	// MemoryStore.Feedback): the score is multiplied by
	// 1 + UtilityWeight × (2 × utility − 1), though never by less than 0.1 —
	// more for a memory that helped, less for one that did not. 0 (the
	// default) ignores feedback. Set it on the Engine New returns.
	UtilityWeight float32
}

// Storable is the subset of MemoryStore the Engine needs.
type Storable interface {
	ListRecentPage(ctx context.Context, o memory.ListRecentOpts) ([]memory.Memory, error)
	Forget(ctx context.Context, id string) (bool, error)
}

// actorScoped is implemented by *memory.MemoryStore; we use it to attribute
// journal entries to "decay" without making it required for tests.
type actorScoped interface {
	AsActor(name string) func()
}

// trashable is the recoverable-delete capability Prune prefers over Forget.
// Optional for the same reason as actorScoped: a fake need not grow a trash
// implementation. *memory.MemoryStore satisfies it, so real pruning is always
// recoverable.
type trashable interface {
	// TrashMany returns the ids that were there and are now in the trash.
	TrashMany(ctx context.Context, ids []string) ([]string, error)
}

func New(store Storable, decayRate, minScore float32, protectTypes []memory.MemoryType, frequencyWeight float32) *Engine {
	if decayRate == 0 {
		decayRate = 0.1
	}
	if minScore == 0 {
		minScore = 0.05
	}
	if protectTypes == nil {
		protectTypes = []memory.MemoryType{memory.Procedural}
	}
	return &Engine{
		store:           store,
		DecayRate:       decayRate,
		MinScore:        minScore,
		ProtectTypes:    protectTypes,
		FrequencyWeight: frequencyWeight,
	}
}

func (e *Engine) scoreAt(m memory.Memory, now time.Time) float32 {
	// One formula for pruning and for what a full store evicts first.
	return memory.DecayScore(m, now, e.DecayRate, e.FrequencyWeight, e.UtilityWeight)
}

// Prune removes memories below MinScore (unless protected). Returns pruned IDs.
// If dryRun is true, no deletions occur.
//
// Pruned memories go to the trash, not to Forget: decay is a heuristic driven
// by tunable constants, and a mis-set MinScore used to destroy data with no way
// back. They leave the live store either way, but stay restorable until the
// trash retention window closes (maintenance enforces it via TrashTTLDays).
func (e *Engine) Prune(ctx context.Context, dryRun bool) ([]memory.Memory, error) {
	// includeSuperseded=true so soft-deleted memories also age out — otherwise
	// every supersede leaves the old memory in the store forever and the
	// collection grows without bound (matches Python's score_all).
	// includeExpired=true so decay also considers TTL-expired rows.
	mems, err := e.store.ListRecentPage(ctx, memory.ListRecentOpts{
		IncludeSuperseded: true, IncludeExpired: true,
	})
	if err != nil {
		return nil, err
	}
	if !dryRun {
		if as, ok := e.store.(actorScoped); ok {
			defer as.AsActor("decay")()
		}
	}
	now := time.Now()
	var doomed []memory.Memory
	var ids []string
	for _, m := range mems {
		if !e.isProtected(m) && e.scoreAt(m, now) < e.MinScore {
			doomed, ids = append(doomed, m), append(ids, m.ID)
		}
	}
	if dryRun || len(doomed) == 0 {
		return doomed, nil
	}
	// Only report what actually left. A row can vanish between the listing and
	// here, and this slice is both the caller's audit trail and what the
	// scheduler adds to its cumulative total.
	gone := map[string]bool{}
	if bin, ok := e.store.(trashable); ok {
		trashed, err := bin.TrashMany(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, id := range trashed {
			gone[id] = true
		}
	} else {
		for _, id := range ids {
			gone[id], _ = e.store.Forget(ctx, id)
		}
	}
	var pruned []memory.Memory
	for _, m := range doomed {
		if gone[m.ID] {
			pruned = append(pruned, m)
		}
	}
	return pruned, nil
}

func (e *Engine) isProtected(m memory.Memory) bool {
	// A closed fact is never recalled again by design, yet the timeline and
	// as-of queries depend on it. Only Forget ends one.
	if m.IsFact() {
		return true
	}
	// A pinned memory is a standing instruction: decay must not reach it
	// however stale it looks. Without this the only way to protect one is to
	// inflate its importance, which distorts every search it appears in.
	if m.Pinned {
		return true
	}
	for _, t := range e.ProtectTypes {
		if m.Type == t {
			return true
		}
	}
	return false
}
