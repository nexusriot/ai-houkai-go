package memory

// A cap on how many memories one collection holds.
//
// Off by default. With one, a write that does not fit is refused, or makes
// room by moving the least valuable memories to the trash. Room is made down
// to a mark below the cap, so choosing what goes, which reads every row, is
// paid for once per many writes.
//
// The count and the write are not one step for other processes: two writers
// may each find room for their batch and pass the cap by as much. The next
// write corrects that.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// QuotaPolicies are the values of StoreConfig.QuotaPolicy.
var QuotaPolicies = []string{"reject", "decay", "lru"}

const (
	// QuotaActor is who the journal and the trash say evicted a memory.
	QuotaActor = "quota"
	// QuotaExceededCode is the "code" of a refusal on every surface.
	QuotaExceededCode = "quota_exceeded"

	evictTries = 5
)

// QuotaExceededError says the collection is full. It is not a validation
// error: nothing is wrong with the request.
type QuotaExceededError struct {
	Collection        string
	Used, Max, Needed int
}

func (e *QuotaExceededError) Error() string {
	return fmt.Sprintf("collection '%s' holds %d memories of at most %d; there is no room for %d more",
		e.Collection, e.Used, e.Max, e.Needed)
}

// ToDict is the refusal as the HTTP and MCP surfaces give it.
func (e *QuotaExceededError) ToDict() map[string]any {
	return map[string]any{"error": e.Error(), "code": QuotaExceededCode, "used": e.Used, "max": e.Max}
}

// AsQuotaExceeded is the refusal in err, if it is one.
func AsQuotaExceeded(err error) (*QuotaExceededError, bool) {
	var q *QuotaExceededError
	ok := errors.As(err, &q)
	return q, ok
}

// Eviction is one memory that would go, and why.
type Eviction struct {
	ID     string  `json:"id"`
	Reason string  `json:"reason"` // "expired" | "superseded" | the policy
	Type   string  `json:"type"`
	Value  float64 `json:"value"` // what it was ranked by; the lowest go first
}

// DecayScore is what a memory is worth now to the decay engine, and to an
// eviction under the "decay" policy: its importance, falling with the days
// since it was last read, raised by how often it was recalled
// (frequencyWeight) and by the feedback on it (utilityWeight, never by less
// than a tenth).
func DecayScore(m Memory, now time.Time, decayRate, frequencyWeight, utilityWeight float32) float32 {
	lastAccess := time.Unix(int64(m.LastAccessed), 0)
	days := float32(now.Sub(lastAccess).Hours() / 24)
	base := m.Importance * float32(math.Exp(float64(-decayRate*days)))
	if frequencyWeight != 0 {
		base *= 1 + frequencyWeight*float32(math.Log1p(float64(max(m.AccessCount, 0))))
	}
	if utilityWeight != 0 {
		base *= float32(math.Max(0.1, 1+float64(utilityWeight)*(2*m.Utility()-1)))
	}
	return base
}

type quotaWaivedKey struct{}

// waiveQuota marks a context whose writes are not counted: there is room for
// them already, or they put back what was here.
func waiveQuota(ctx context.Context) context.Context {
	return context.WithValue(ctx, quotaWaivedKey{}, true)
}

func (s *MemoryStore) quotaPolicy() string {
	if s.cfg.QuotaPolicy == "" {
		return "reject"
	}
	return s.cfg.QuotaPolicy
}

// quotaSettings checks the cap's settings. A store cannot refuse to open, so
// a cap that is set wrongly refuses every write that would be counted.
func (s *MemoryStore) quotaSettings() error {
	if s.cfg.MaxMemories < 0 {
		return validationErrorf("max_memories must be a whole number >= 0, not %d", s.cfg.MaxMemories)
	}
	if err := validateChoice(s.quotaPolicy(), QuotaPolicies, "quota_policy"); err != nil {
		return err
	}
	if h := s.cfg.QuotaHeadroom; h < 0 || h > 1 {
		return validationErrorf("quota_headroom must be more than 0 and at most 1")
	}
	return nil
}

// quotaMark is how many rows an eviction leaves.
func (s *MemoryStore) quotaMark() int {
	headroom := s.cfg.QuotaHeadroom
	if headroom == 0 {
		headroom = 0.9
	}
	return int(float64(s.cfg.MaxMemories) * headroom)
}

// roomForItems is the gateway's own check, for a write nobody made room for.
// Rows written over themselves need none.
func (s *MemoryStore) roomForItems(ctx context.Context, items []vector.Item) error {
	return s.makeRoomOr(ctx, len(items), nil, nil, func() (int, error) {
		ids := make([]string, len(items))
		for i, it := range items {
			ids[i] = it.ID
		}
		there, err := s.rawBackend.Get(ctx, ids)
		return len(there), err
	})
}

// RoomFor makes room for n new memories before the first of them is written:
// all of a batch is written, or none, and it does not evict itself. keep
// names rows the operation still needs. Writes made with the returned context
// are not counted again.
func (s *MemoryStore) RoomFor(ctx context.Context, n int, keep []string) (context.Context, error) {
	if err := s.makeRoom(ctx, n, keep, nil); err != nil {
		return ctx, err
	}
	return waiveQuota(ctx), nil
}

// makeRoom sees that n more rows fit, or returns a *QuotaExceededError. evict
// overrides whether the policy may remove anything.
func (s *MemoryStore) makeRoom(ctx context.Context, n int, keep []string, evict *bool) error {
	return s.makeRoomOr(ctx, n, keep, evict, nil)
}

// makeRoomOr is makeRoom for rows some of which may be there already: when
// they do not all fit, present says how many of them need no room.
func (s *MemoryStore) makeRoomOr(ctx context.Context, n int, keep []string, evict *bool, present func() (int, error)) error {
	if err := s.quotaSettings(); err != nil {
		return err
	}
	limit := s.cfg.MaxMemories
	if limit == 0 || n <= 0 || ctx.Value(quotaWaivedKey{}) != nil {
		return nil
	}
	used, err := s.quotaUsed(ctx)
	if err != nil {
		return err
	}
	if used+n <= limit {
		return nil
	}
	if present != nil {
		there, err := present()
		if err != nil {
			return err
		}
		if n -= there; n <= 0 {
			return nil
		}
	}
	may := s.quotaPolicy() != "reject"
	if evict != nil {
		may = *evict
	}
	if may && n <= limit {
		// Another process may take the room before this one gets to it.
		for range evictTries {
			gone, err := s.evictTo(ctx, max(0, s.quotaMark()-n), keep)
			if err != nil {
				return err
			}
			if used, err = s.quotaUsed(ctx); err != nil {
				return err
			}
			if used+n <= limit || len(gone) == 0 {
				break
			}
		}
	}
	if used+n > limit {
		s.recordCall("quota_rejected")
		return &QuotaExceededError{Collection: s.cfg.Collection, Used: used, Max: limit, Needed: n}
	}
	return nil
}

// EvictionPlan is what would go, first to last, to leave until memories
// (nil: the mark below the cap), without removing anything.
//
// Expired memories go first, then superseded ones, then by the policy
// ("decay" under "reject", which has no order of its own). Pinned memories,
// protected types, facts and source cards never go, so the plan may be too
// short.
func (s *MemoryStore) EvictionPlan(ctx context.Context, until *int) ([]Eviction, error) {
	return s.evictionPlan(ctx, until, nil)
}

func (s *MemoryStore) evictionPlan(ctx context.Context, until *int, keep []string) ([]Eviction, error) {
	if err := s.quotaSettings(); err != nil {
		return nil, err
	}
	target := s.quotaMark()
	if until != nil {
		target = *until
	}
	if target < 0 {
		return nil, validationErrorf("until must be >= 0")
	}
	items, err := s.backend.All(ctx)
	if err != nil {
		return nil, err
	}
	excess := len(items) - target
	if excess <= 0 {
		return []Eviction{}, nil
	}
	now := time.Now()
	type ranked struct {
		stage      int
		importance float32
		Eviction
	}
	rows := make([]ranked, 0, len(items))
	for _, it := range items {
		m := MetadataToMemory(it.ID, "", it.Metadata)
		if slices.Contains(keep, m.ID) || s.quotaProtected(m) {
			continue
		}
		stage, reason, value := s.quotaRank(m, now)
		rows = append(rows, ranked{stage, m.Importance, Eviction{m.ID, reason, string(m.Type), value}})
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case a.stage != b.stage:
			return a.stage < b.stage
		case a.Value != b.Value:
			return a.Value < b.Value
		case a.importance != b.importance:
			return a.importance < b.importance
		}
		return a.ID < b.ID
	})
	plan := make([]Eviction, 0, min(excess, len(rows)))
	for _, r := range rows[:min(excess, len(rows))] {
		plan = append(plan, r.Eviction)
	}
	return plan, nil
}

func (s *MemoryStore) quotaProtected(m Memory) bool {
	protect := s.cfg.QuotaProtectTypes
	if protect == nil {
		protect = []string{string(Procedural)}
	}
	return m.Pinned || slices.Contains(protect, string(m.Type)) || m.IsFact() || slices.Contains(m.Tags, cards.Tag)
}

func (s *MemoryStore) quotaRank(m Memory, now time.Time) (int, string, float64) {
	if m.ExpiresAt != 0 && m.ExpiresAt <= float64(now.UnixNano())/1e9 {
		return 0, "expired", m.ExpiresAt
	}
	if m.SupersededBy != "" {
		return 1, "superseded", m.SupersededAt
	}
	if s.quotaPolicy() == "lru" {
		return 2, "lru", m.LastAccessed
	}
	rate := s.cfg.QuotaDecayRate
	if rate == 0 {
		rate = 0.1
	}
	return 2, "decay", float64(DecayScore(m, now, rate, s.cfg.QuotaFrequencyWeight, s.cfg.QuotaUtilityWeight))
}

// Evict carries out EvictionPlan and returns what went.
//
// Expired memories are deleted, as PurgeExpired would; the rest go to the
// trash and can be restored from there.
func (s *MemoryStore) Evict(ctx context.Context, until *int) ([]Eviction, error) {
	if until == nil && s.cfg.MaxMemories == 0 {
		return nil, validationErrorf("no quota is set: say how many memories to leave")
	}
	return s.evictTo(ctx, until2(until, s.quotaMark()), nil)
}

func until2(until *int, mark int) int {
	if until != nil {
		return *until
	}
	return mark
}

func (s *MemoryStore) evictTo(ctx context.Context, until int, keep []string) ([]Eviction, error) {
	if err := s.refuseIfReadOnly(); err != nil {
		return nil, err
	}
	plan, err := s.evictionPlan(ctx, &until, keep)
	if err != nil || len(plan) == 0 {
		return plan, err
	}
	ctx, done, err := s.whole(waiveQuota(ctx))
	if err != nil {
		return nil, err
	}
	defer done()
	ids := make([]string, len(plan))
	for i, e := range plan {
		ids[i] = e.ID
	}
	mems, err := s.GetMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	rows := byID(mems)
	var expired, rest []Memory
	left := plan[:0:0]
	for _, e := range plan {
		m, ok := rows[e.ID]
		if !ok {
			continue
		}
		left = append(left, e)
		if e.Reason == "expired" {
			expired = append(expired, m)
		} else {
			rest = append(rest, m)
		}
	}
	defer s.AsActor(QuotaActor)()
	if _, err := s.forgetRows(ctx, expired); err != nil {
		return nil, err
	}
	// A chunk of a source comes back, if it does, as a memory of its own; the
	// source's ledger finds its row gone and does not file it again.
	if _, err := s.trashRowsAs(ctx, rest, true, QuotaActor); err != nil {
		return nil, err
	}
	s.metricMu.Lock()
	s.metricCalls["quota_evicted"] += len(left)
	s.metricMu.Unlock()
	return left, nil
}

// QuotaEvicted is how many memories this store object has evicted.
func (s *MemoryStore) QuotaEvicted() int {
	s.metricMu.Lock()
	defer s.metricMu.Unlock()
	return s.metricCalls["quota_evicted"]
}

// QuotaStatus is the cap and how much of it is used; nil without one.
func (s *MemoryStore) QuotaStatus(ctx context.Context) (map[string]any, error) {
	if s.cfg.MaxMemories == 0 {
		return nil, nil
	}
	used, err := s.backend.Count(ctx)
	if err != nil {
		return nil, err
	}
	s.metricMu.Lock()
	evicted, rejected := s.metricCalls["quota_evicted"], s.metricCalls["quota_rejected"]
	s.metricMu.Unlock()
	status := map[string]any{
		"max": s.cfg.MaxMemories, "used": used,
		"pct":    math.Round(1000*float64(used)/float64(s.cfg.MaxMemories)) / 10,
		"policy": s.quotaPolicy(), "evicted_total": evicted, "rejected_total": rejected,
	}
	// Within a scope the cap is counted over that scope's rows.
	if !s.cfg.Scope.IsZero() {
		status["scope"] = s.cfg.Scope.AsMap()
	}
	return status, nil
}

// quotaUsed is how many rows count against the cap: the scope's when the
// store works within one, else the collection's.
func (s *MemoryStore) quotaUsed(ctx context.Context) (int, error) {
	if s.cfg.Scope.IsZero() {
		return s.rawBackend.Count(ctx)
	}
	return s.backend.Count(ctx)
}
