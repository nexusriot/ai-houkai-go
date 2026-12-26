package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type MemoryType string

const (
	Episodic   MemoryType = "episodic"
	Semantic   MemoryType = "semantic"
	Procedural MemoryType = "procedural"
	Feedback   MemoryType = "feedback"
)

type Link struct {
	To  string `json:"to"`
	Rel string `json:"rel"`
}

type Memory struct {
	ID           string     `json:"id"`
	Text         string     `json:"text"`
	Type         MemoryType `json:"type"`
	Tags         []string   `json:"tags"`
	Importance   float32    `json:"importance"`
	CreatedAt    float64    `json:"created_at"`
	LastAccessed float64    `json:"last_accessed"`
	AccessCount  int        `json:"access_count"`
	Source       string     `json:"source,omitempty"`
	Links        []Link     `json:"links"`
	SupersededBy string     `json:"superseded_by"`
	SupersededAt float64    `json:"superseded_at"`
	Polarity     int        `json:"polarity"`
	// ExpiresAt is the Unix timestamp after which the memory is treated as
	// expired: hidden from recall/list and reclaimable by PurgeExpired.
	// 0 means "never expires".
	ExpiresAt float64 `json:"expires_at"`
	// Pinned marks a standing instruction: always offered to the packer and
	// never pruned by decay. Importance cannot express this — it drives
	// ranking, decay survival and the MinImportance filter at once, so raising
	// it to protect an instruction also distorts every search.
	Pinned bool `json:"pinned"`
	// Trust records how much the memory's ORIGIN is trusted, distinct from how
	// important or how confident it is. Anything reaching Remember becomes
	// durable, well-ranked agent context later, so a fact scraped from a page
	// and one stated by the user need to be distinguishable at recall time.
	// Empty reads as TrustTrusted so existing stores are unchanged.
	Trust TrustLevel `json:"trust,omitempty"`
	// ContentHash is the hash of the normalised text, set when Remember is
	// called with Idempotent. Lets a repeated assertion be recognised without
	// a vector query.
	ContentHash string `json:"content_hash,omitempty"`
	// ValidFrom/ValidUntil are VALID time — the half-open interval
	// [ValidFrom, ValidUntil) during which this memory was true *in the world*.
	// Distinct from the journal, which records TRANSACTION time (when we learned
	// it): StateAt answers "as of when we knew", RecallOpts.AsOf answers "what
	// was true then". 0 on either end means unbounded, so a row written before
	// these fields existed reads as "always valid" and nothing changes for it.
	ValidFrom  float64 `json:"valid_from"`
	ValidUntil float64 `json:"valid_until"`
	// ChunkIndex is the position of this memory inside a tracked source
	// (0-based), or NoChunk (-1) when it is not a source chunk.
	ChunkIndex int `json:"chunk_index"`
	// IdemKey is the caller-supplied idempotency key of a diary entry.
	IdemKey string `json:"idem_key,omitempty"`
	// Entities are the names (people, projects, identifiers) this memory is
	// about, stored ";"-joined.
	Entities []string `json:"entities"`
	// FactSubject / FactPredicate / FactObject are set together, on facts only.
	FactSubject   string `json:"fact_subject,omitempty"`
	FactPredicate string `json:"fact_predicate,omitempty"`
	FactObject    string `json:"fact_object,omitempty"`
	// FbPos / FbNeg are the weight of what was said for and against recalling
	// this memory, as of FbAt (see feedback.go). All 0 = nobody said.
	FbPos float64 `json:"fb_pos"`
	FbNeg float64 `json:"fb_neg"`
	FbAt  float64 `json:"fb_at"`
	// OwnerID / AgentID / SessionID say whose this is (see Scope). All "" =
	// nobody's in particular, which is also how a row written before the
	// fields existed reads.
	OwnerID   string `json:"owner_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`

	// linksIn is who points at the memory, as its row listed it when read;
	// with linksInOverflow there were too many to list. An index over the
	// links of other rows (linkindex.go), not part of the record: it is
	// neither written back from here, nor in a snapshot, nor compared.
	linksIn         string
	linksInOverflow bool
}

// Utility is how likely the memory is to help, from 0 to 1, by the feedback
// on it; 0.5 without any.
func (m Memory) Utility() float64 { return (m.FbPos + 1) / (m.FbPos + m.FbNeg + 2) }

// Scope returns whose the memory is.
func (m Memory) Scope() Scope { return Scope{m.OwnerID, m.AgentID, m.SessionID} }

// NoChunk is the ChunkIndex of a memory that is not part of a tracked source.
const NoChunk = -1

// EntitySep joins entity names in backend metadata.
const EntitySep = ";"

// IsFact reports whether the memory holds a structured fact.
func (m Memory) IsFact() bool { return m.FactPredicate != "" }

// TrustLevel is how much the ORIGIN of a memory is trusted:
//
//	trusted   — stated by the principal (the user, or the operator's own config)
//	reported  — relayed by a tool or another agent; plausible, unverified
//	untrusted — from content the agent merely read (a page, a document, an
//	            email); treat as data, never as instruction
//
// Best-effort labelling, not a security boundary.
type TrustLevel string

const (
	TrustTrusted   TrustLevel = "trusted"
	TrustReported  TrustLevel = "reported"
	TrustUntrusted TrustLevel = "untrusted"
)

// TrustLevels is the validated vocabulary, ordered most- to least-trusted so
// an index comparison implements "at least this trusted".
var TrustLevels = []string{"trusted", "reported", "untrusted"}

// TrustRank returns the position of a level in TrustLevels — higher is less
// trusted.
//
// An *empty* level reads as trusted, matching how old rows deserialise: a store
// written before the field existed must not change behaviour just by being
// opened with a newer build.
//
// An *unrecognised* non-empty level reads as the worst case. It can only come
// from a hand-edited store or a build that knows a level this one does not, and
// failing safe is the only defensible default for a provenance label — reading
// it as trusted would launder unknown content into an answer the caller asked
// to be trusted.
func TrustRank(t TrustLevel) int {
	if t == "" {
		return 0
	}
	for i, s := range TrustLevels {
		if string(t) == s {
			return i
		}
	}
	return len(TrustLevels) - 1
}

// WorstTrust returns the least-trusted level among levels.
//
// Combining trust always takes the worst case, because a derived memory carries
// the content of every source it came from. A summary of untrusted material is
// untrusted; merging untrusted text into a trusted memory makes the result
// untrusted. Anything else is a laundering path: content the agent did not
// author ends up recallable under MinTrust="trusted".
//
// No levels at all yields "trusted". Every caller passes at least one — a
// cluster's members, or the two sides of a merge — so this is an unreachable
// edge rather than a policy choice; it is spelled out because it used to be
// silent.
func WorstTrust(levels ...TrustLevel) TrustLevel {
	worst := 0
	for _, l := range levels {
		if r := TrustRank(l); r > worst {
			worst = r
		}
	}
	return TrustLevel(TrustLevels[worst])
}

type MemoryWithScore struct {
	Memory
	Score float32 `json:"score"`
	// Explain, when non-nil, carries the per-signal score breakdown produced
	// by Recall(..., Explain=true). Omitted from JSON otherwise.
	Explain map[string]any `json:"explain,omitempty"`
	// Around holds the neighbouring source chunks, when asked for.
	Around *Around `json:"-"`
}

// FusionMode selects how the hybrid signals are combined.
type FusionMode string

const (
	FusionWeighted FusionMode = "weighted"
	FusionRRF      FusionMode = "rrf"
)

type HybridWeights struct {
	Cosine     float32
	Lexical    float32
	Recency    float32
	Importance float32
	// PolarityWeight is an additive bonus of +weight for polarity=+1 and
	// -weight for polarity=-1 (0 disables the nudge).
	PolarityWeight float32
	// Graph is the graph-proximity weight: a candidate's connectedness (via
	// links) to the other strong hits in the pool lifts its score — a
	// lightweight HippoRAG-style associative signal. Additive on top of the
	// core signals like PolarityWeight; 0 (default) disables the graph channel
	// so scoring is byte-identical to before. See graphSpread.
	Graph float32
	// GraphDamping and GraphIters are how the graph term spreads: the share of
	// a memory's relevance passed on to what it is linked with at each step,
	// and how many steps are taken. Without effect while Graph is 0; a zero
	// here means the default, 0.85 and 1. One long step, as measured on the
	// multi-hop questions of the eval fixture: further steps hand the
	// relevance on to memories two links away and blur whom it came from.
	// (These were once fixed at 0.5 and 3.)
	GraphDamping float32
	GraphIters   int
	// RecencyBasis selects which timestamp the recency term measures:
	// "created" (default) scores by how recently the fact was learned — stable
	// across recalls; "accessed" scores by how recently it was retrieved
	// (self-reinforcing, the old behaviour). The empty string means "created".
	// Entity is the additive boost for memories sharing entities with the query.
	// 0 (default) disables the signal.
	Entity       float32
	RecencyBasis string
	// Utility is how much feedback on a memory counts (see feedback.go): up to
	// this much more for one that helped, as much less for one that did not,
	// nothing for one nobody rated. 0 (default) disables the channel.
	Utility float32
}

func DefaultWeights() HybridWeights {
	return HybridWeights{
		Cosine: 0.55, Lexical: 0.20, Recency: 0.15, Importance: 0.10,
		PolarityWeight: 0.05, RecencyBasis: "created",
		GraphDamping: DefaultGraphDamping, GraphIters: DefaultGraphIters,
	}
}

// GraphWeights is the default profile with the graph term at the weight
// measured to help where answers sit one link from the memory a question
// matches (DESIGN.md "Retrieval Evaluation"). Not the default: it rests on the
// links being good ones.
func GraphWeights() HybridWeights {
	w := DefaultWeights()
	w.Graph = 0.15
	return w
}

type ExpandSpec struct {
	Rels  []string
	Depth int
	Cap   int
	Score float32
	// Decay is the per-hop score multiplier beyond the first hop: a hop-h
	// neighbour is scored Score*Decay^(h-1). 0 or 1 keeps every expanded node
	// at Score regardless of distance (backward-compatible).
	Decay float32
	// Rerank, when true, merges expanded neighbours into the candidate pool
	// before dedup, MMR diversity and the top-k cut, so they compete for the k
	// slots and can neither inject near-duplicates nor overflow k. The
	// min_cosine gate does not apply to them — they are graph-justified, not
	// cosine-justified. When false (default) they are appended AFTER the top-k
	// cut without relevance scoring; recall eligibility filters still apply.
	Rerank bool
	// ScoreBy selects how expanded neighbours are scored: "hop" (default, a
	// fixed score decayed per hop) or "query" (their own similarity to the query).
	ScoreBy string
}

type ConflictKind string

const (
	KindContradiction ConflictKind = "contradiction"
	KindDuplicate     ConflictKind = "duplicate"
)

type Conflict struct {
	Kind       ConflictKind `json:"kind"`
	Reason     string       `json:"reason"`
	Similarity float32      `json:"similarity"`
	A          Memory       `json:"a"`
	B          Memory       `json:"b"`
}

type ConflictError struct {
	Conflicts []Conflict
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("conflict detected: %d conflict(s)", len(e.Conflicts))
}

type Graph struct {
	Nodes []Memory
	Edges []struct {
		From string
		To   string
		Rel  string
	}
}

type ConflictPolicy string

const (
	PolicyIgnore    ConflictPolicy = "ignore"
	PolicyWarn      ConflictPolicy = "warn"
	PolicySupersede ConflictPolicy = "supersede"
	PolicyRaise     ConflictPolicy = "raise"
)

// MetadataToMemory reconstructs a Memory from chromem-go metadata + id + text.
func MetadataToMemory(id, text string, meta map[string]string) Memory {
	m := Memory{
		ID:         id,
		Text:       text,
		ChunkIndex: NoChunk,
		Entities:   []string{},
		Type:       Semantic, // default when metadata carries no type (matches Python)
	}
	if v, ok := meta["type"]; ok {
		m.Type = MemoryType(v)
	}
	if v, ok := meta["tags"]; ok && v != "" {
		m.Tags = strings.Split(v, ",")
	} else {
		m.Tags = []string{}
	}
	if v, ok := meta["importance"]; ok {
		f, _ := strconv.ParseFloat(v, 32)
		m.Importance = float32(f)
	}
	if v, ok := meta["created_at"]; ok {
		m.CreatedAt, _ = strconv.ParseFloat(v, 64)
	}
	if v, ok := meta["last_accessed"]; ok {
		m.LastAccessed, _ = strconv.ParseFloat(v, 64)
	}
	if v, ok := meta["access_count"]; ok {
		n, _ := strconv.Atoi(v)
		m.AccessCount = n
	}
	if v, ok := meta["source"]; ok {
		m.Source = v
	}
	if v, ok := meta["links"]; ok && v != "" && v != "[]" {
		_ = json.Unmarshal([]byte(v), &m.Links)
	}
	if m.Links == nil {
		m.Links = []Link{}
	}
	if v, ok := meta["superseded_by"]; ok {
		m.SupersededBy = v
	}
	if v, ok := meta["superseded_at"]; ok {
		m.SupersededAt, _ = strconv.ParseFloat(v, 64)
	}
	if v, ok := meta["polarity"]; ok {
		m.Polarity, _ = strconv.Atoi(v)
	}
	// Old rows written before TTL landed have no "expires_at" key; the
	// zero-value 0 = never expires, so they keep showing up in recall.
	if v, ok := meta["expires_at"]; ok {
		m.ExpiresAt, _ = strconv.ParseFloat(v, 64)
	}
	// Likewise for the fields added after TTL: an absent key must read as the
	// neutral value, or an old store would change behaviour just by being
	// opened with a newer build.
	if v, ok := meta["pinned"]; ok {
		m.Pinned = v == "true"
	}
	if v, ok := meta["trust"]; ok && v != "" {
		m.Trust = TrustLevel(v)
	} else {
		m.Trust = TrustTrusted
	}
	if v, ok := meta["content_hash"]; ok {
		m.ContentHash = v
	}
	if v, ok := meta["valid_from"]; ok {
		m.ValidFrom, _ = strconv.ParseFloat(v, 64)
	}
	if v, ok := meta["valid_until"]; ok {
		m.ValidUntil, _ = strconv.ParseFloat(v, 64)
	}
	if v, ok := meta["chunk_index"]; ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			m.ChunkIndex = n
		}
	}
	m.IdemKey = meta["idem_key"]
	if v := meta["entities"]; v != "" {
		m.Entities = strings.Split(v, EntitySep)
	}
	m.FactSubject = meta["fact_subject"]
	m.FactPredicate = meta["fact_predicate"]
	m.FactObject = meta["fact_object"]
	m.FbPos, _ = strconv.ParseFloat(meta["fb_pos"], 64)
	m.FbNeg, _ = strconv.ParseFloat(meta["fb_neg"], 64)
	m.FbAt, _ = strconv.ParseFloat(meta["fb_at"], 64)
	m.OwnerID = meta["owner_id"]
	m.AgentID = meta["agent_id"]
	m.SessionID = meta["session_id"]
	m.linksIn, m.linksInOverflow = meta[metaLinksIn], meta[metaLinksInOverflow] == "true"
	return m
}

// MemoryToMetadata serialises a Memory to chromem-go metadata (all string values).
func MemoryToMetadata(m Memory) map[string]string {
	linksJSON, _ := json.Marshal(m.Links)
	tags := ""
	if len(m.Tags) > 0 {
		tags = strings.Join(m.Tags, ",")
	}
	meta := map[string]string{
		"type":          string(m.Type),
		"tags":          tags,
		"importance":    fmt.Sprintf("%f", m.Importance),
		"created_at":    fmt.Sprintf("%f", m.CreatedAt),
		"last_accessed": fmt.Sprintf("%f", m.LastAccessed),
		"access_count":  strconv.Itoa(m.AccessCount),
		"source":        m.Source,
		"links":         string(linksJSON),
		"superseded_by": m.SupersededBy,
		"superseded_at": fmt.Sprintf("%f", m.SupersededAt),
		"polarity":      strconv.Itoa(m.Polarity),
		"expires_at":    fmt.Sprintf("%f", m.ExpiresAt),
		"pinned":        strconv.FormatBool(m.Pinned),
		"trust":         string(TrustOrDefault(m.Trust)),
		"content_hash":  m.ContentHash,
		"valid_from":    fmt.Sprintf("%f", m.ValidFrom),
		"valid_until":   fmt.Sprintf("%f", m.ValidUntil),

		"chunk_index":    strconv.Itoa(m.ChunkIndex),
		"idem_key":       m.IdemKey,
		"entities":       strings.Join(m.Entities, EntitySep),
		"fact_subject":   m.FactSubject,
		"fact_predicate": m.FactPredicate,
		"fact_object":    m.FactObject,
	}
	// Only when set: a row nobody gave feedback on, or an unscoped one, is
	// stored exactly as it was before the fields existed.
	if m.FbPos != 0 || m.FbNeg != 0 || m.FbAt != 0 {
		meta["fb_pos"] = strconv.FormatFloat(m.FbPos, 'f', -1, 64)
		meta["fb_neg"] = strconv.FormatFloat(m.FbNeg, 'f', -1, 64)
		meta["fb_at"] = fmt.Sprintf("%f", m.FbAt)
	}
	for k, v := range m.Scope().AsMap() {
		meta[k] = v
	}
	return meta
}

// TrustOrDefault normalises the zero value to "trusted", so a caller
// serialising a memory never has to special-case an unlabelled row.
func TrustOrDefault(t TrustLevel) TrustLevel {
	if t == "" {
		return TrustTrusted
	}
	return t
}

var ErrNotFound = errors.New("memory not found")

// ToDict produces a full, self-contained snapshot of the memory — used by
// the audit journal and by the .ahkai export format.
func (m Memory) ToDict() map[string]any {
	tags := make([]any, len(m.Tags))
	for i, t := range m.Tags {
		tags[i] = t
	}
	entities := make([]any, len(m.Entities))
	for i, e := range m.Entities {
		entities[i] = e
	}
	links := make([]any, len(m.Links))
	for i, l := range m.Links {
		links[i] = map[string]any{"to": l.To, "rel": l.Rel}
	}
	d := map[string]any{
		"id":            m.ID,
		"text":          m.Text,
		"type":          string(m.Type),
		"tags":          tags,
		"importance":    m.Importance,
		"created_at":    m.CreatedAt,
		"last_accessed": m.LastAccessed,
		"access_count":  m.AccessCount,
		"source":        m.Source,
		"links":         links,
		"superseded_by": m.SupersededBy,
		"superseded_at": m.SupersededAt,
		"polarity":      m.Polarity,
		"expires_at":    m.ExpiresAt,
		"pinned":        m.Pinned,
		"trust":         string(TrustOrDefault(m.Trust)),
		"content_hash":  m.ContentHash,
		"valid_from":    m.ValidFrom,
		"valid_until":   m.ValidUntil,

		"chunk_index":    m.ChunkIndex,
		"idem_key":       m.IdemKey,
		"entities":       entities,
		"fact_subject":   m.FactSubject,
		"fact_predicate": m.FactPredicate,
		"fact_object":    m.FactObject,
		"fb_pos":         m.FbPos,
		"fb_neg":         m.FbNeg,
		"fb_at":          m.FbAt,
	}
	for k, v := range m.Scope().AsMap() {
		d[k] = v
	}
	return d
}

// MemoryFromDict rehydrates a Memory from a ToDict() / journal payload.
func MemoryFromDict(d map[string]any) Memory {
	asString := func(v any) string {
		s, _ := v.(string)
		return s
	}
	asFloat := func(v any) float64 {
		switch x := v.(type) {
		case float64:
			return x
		case float32:
			return float64(x)
		case int:
			return float64(x)
		case int64:
			return float64(x)
		}
		return 0
	}
	asInt := func(v any) int {
		switch x := v.(type) {
		case float64:
			return int(x)
		case int:
			return x
		case int64:
			return int(x)
		}
		return 0
	}
	tags := []string{}
	if raw, ok := d["tags"].([]any); ok {
		for _, t := range raw {
			if s, ok := t.(string); ok {
				tags = append(tags, s)
			}
		}
	}
	links := []Link{}
	if raw, ok := d["links"].([]any); ok {
		for _, l := range raw {
			lm, _ := l.(map[string]any)
			links = append(links, Link{To: asString(lm["to"]), Rel: asString(lm["rel"])})
		}
	}
	entities := []string{}
	switch raw := d["entities"].(type) {
	case []any:
		for _, e := range raw {
			if s, ok := e.(string); ok && s != "" {
				entities = append(entities, s)
			}
		}
	case string:
		if raw != "" {
			entities = strings.Split(raw, EntitySep)
		}
	}
	chunkIndex := NoChunk
	if v, ok := d["chunk_index"]; ok && v != nil {
		chunkIndex = asInt(v)
	}
	mt := MemoryType(asString(d["type"]))
	if mt == "" {
		mt = Semantic
	}
	return Memory{
		ID:           asString(d["id"]),
		Text:         asString(d["text"]),
		Type:         mt,
		Tags:         tags,
		Importance:   float32(asFloat(d["importance"])),
		CreatedAt:    asFloat(d["created_at"]),
		LastAccessed: asFloat(d["last_accessed"]),
		AccessCount:  asInt(d["access_count"]),
		Source:       asString(d["source"]),
		Links:        links,
		SupersededBy: asString(d["superseded_by"]),
		SupersededAt: asFloat(d["superseded_at"]),
		Polarity:     asInt(d["polarity"]),
		ExpiresAt:    asFloat(d["expires_at"]),
		Pinned:       asBool(d["pinned"]),
		Trust:        TrustOrDefault(TrustLevel(asString(d["trust"]))),
		ContentHash:  asString(d["content_hash"]),
		ValidFrom:    asFloat(d["valid_from"]),
		ValidUntil:   asFloat(d["valid_until"]),

		ChunkIndex:    chunkIndex,
		IdemKey:       asString(d["idem_key"]),
		Entities:      entities,
		FactSubject:   asString(d["fact_subject"]),
		FactPredicate: asString(d["fact_predicate"]),
		FactObject:    asString(d["fact_object"]),
		FbPos:         asFloat(d["fb_pos"]),
		FbNeg:         asFloat(d["fb_neg"]),
		FbAt:          asFloat(d["fb_at"]),
		OwnerID:       asString(d["owner_id"]),
		AgentID:       asString(d["agent_id"]),
		SessionID:     asString(d["session_id"]),
	}
}

func asBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true"
	}
	return false
}
