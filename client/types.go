package client

// Memory is one memory as the server reports it.
type Memory struct {
	ID           string   `json:"id"`
	Text         string   `json:"text"`
	Type         string   `json:"type"`
	Tags         []string `json:"tags"`
	Importance   float64  `json:"importance"`
	Source       string   `json:"source"` // "" when the server sent null
	CreatedAt    float64  `json:"created_at"`
	LastAccessed float64  `json:"last_accessed"`
	AccessCount  int      `json:"access_count"`
	Utility      float64  `json:"utility"`
	Polarity     int      `json:"polarity"`
	Links        []Link   `json:"links"`
	SupersededBy string   `json:"superseded_by"` // "" while it is live
	SupersededAt float64  `json:"superseded_at"`
	ExpiresAt    float64  `json:"expires_at"` // 0: it does not expire
	Pinned       bool     `json:"pinned"`
	Trust        string   `json:"trust"`
	ValidFrom    float64  `json:"valid_from"` // 0 on either end: unbounded
	ValidUntil   float64  `json:"valid_until"`
	Entities     []string `json:"entities"`
	// Whose it is; the levels that are set.
	OwnerID   string `json:"owner_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// Link is a directed link from the memory that carries it.
type Link struct {
	To  string `json:"to"`
	Rel string `json:"rel"`
}

// Stored is the answer to a write of one memory. Stored is false when the
// store already had it (an idempotent repeat, a diary entry sent twice): the
// memory is then the one it had.
type Stored struct {
	Memory
	Stored bool `json:"stored"`
}

// Batch is the answer to RememberMany: every memory of the batch, and how
// many of them the call created.
type Batch struct {
	Stored   int      `json:"stored"`
	Memories []Memory `json:"memories"`
}

// MemoryList is a list of memories (ListRecent).
type MemoryList struct {
	Memories []Memory `json:"memories"`
}

// State is the store as it was at one moment (StateAt).
type State struct {
	TS       float64  `json:"ts"`
	Count    int      `json:"count"`
	Memories []Memory `json:"memories"`
}

// Hit is one memory a recall found.
type Hit struct {
	Memory
	Score   float64 `json:"score"`
	Explain Object  `json:"explain,omitempty"` // with explain
	// With context: the chunks filed next to this one.
	ContextBefore []NearChunk `json:"context_before,omitempty"`
	ContextAfter  []NearChunk `json:"context_after,omitempty"`
	ChunkIndex    *int        `json:"chunk_index,omitempty"`
}

// NearChunk is a chunk of the same source next to a hit.
type NearChunk struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	ChunkIndex int    `json:"chunk_index"`
	Trust      string `json:"trust"`
}

// Recalled is the answer to Recall and RecallGet: the hits, best first.
type Recalled struct {
	Results []Hit `json:"results"`
	// Query says what was done to the query (with explain), when the server
	// has something to say.
	Query any `json:"query,omitempty"`
}

// Pack is a block of context that fits a token budget (RecallPack,
// AutoContext, Wakeup).
type Pack struct {
	Text             string            `json:"text"`
	UsedTokens       int               `json:"used_tokens"`
	Budget           int               `json:"budget"`
	Truncated        bool              `json:"truncated"`
	Items            []PackItem        `json:"items"`
	Fenced           bool              `json:"fenced,omitempty"`
	OverheadTokens   int               `json:"overhead_tokens,omitempty"`
	CompressedGroups []CompressedGroup `json:"compressed_groups,omitempty"`
	Conflicts        []Object          `json:"conflicts,omitempty"` // with surface_conflicts
	ConflictsNoted   int               `json:"conflicts_noted,omitempty"`
	Queries          []string          `json:"queries,omitempty"` // AutoContext: what it searched for
}

// PackItem is one memory of a Pack.
type PackItem struct {
	Memory
	Score  float64 `json:"score"`
	Tokens int     `json:"tokens"`
}

// CompressedGroup is a run of similar memories a Pack folded into one text.
type CompressedGroup struct {
	IDs    []string `json:"ids"`
	Count  int      `json:"count"`
	Text   string   `json:"text"`
	Tokens int      `json:"tokens"`
}

// Neighbor is a memory linked to another, and by which relation.
type Neighbor struct {
	Memory
	Rel string `json:"rel"`
}

// Neighbors is the answer to Neighbors.
type Neighbors struct {
	Neighbors []Neighbor `json:"neighbors"`
}

// JournalEntry is one line of the audit journal.
type JournalEntry struct {
	Seq     int64   `json:"seq"`
	TS      float64 `json:"ts"`
	Op      string  `json:"op"`
	Actor   string  `json:"actor"`
	ID      string  `json:"id"`
	Before  Object  `json:"before"`
	After   Object  `json:"after"`
	Meta    Object  `json:"meta"`
	Summary string  `json:"summary"`
}

// Journal is the newest entries of the journal (JournalTail).
type Journal struct {
	Count   int            `json:"count"`
	Entries []JournalEntry `json:"entries"`
}

// History is the journal of one memory.
type History struct {
	ID      string         `json:"id"`
	History []JournalEntry `json:"history"`
}

// Change is one entry of the change feed.
type Change struct {
	Seq    int64   `json:"seq"`
	TS     float64 `json:"ts"`
	Kind   string  `json:"kind"`
	Op     string  `json:"op"`
	Actor  string  `json:"actor"`
	ID     string  `json:"id"`
	Meta   Object  `json:"meta"`
	After  Object  `json:"after,omitempty"`  // with include=after or full
	Before Object  `json:"before,omitempty"` // with include=full
}

// ChangePage is one answer of the change feed.
type ChangePage struct {
	Changes []Change `json:"changes"`
	Next    int64    `json:"next"` // pass as since on the next call
	Head    int64    `json:"head"` // the journal's head when the page was cut
	// Reset: list everything again, then apply Changes and carry on from Next.
	Reset bool `json:"reset"`
}

// Health is the liveness answer.
type Health struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
}

// Readiness is the readiness report. Ready is false when the server answered
// 503, which is an answer and not an error.
type Readiness struct {
	Ready  bool             `json:"ready"`
	Checks map[string]Check `json:"checks,omitempty"`
}

// Check is one dependency of the readiness report.
type Check struct {
	OK bool `json:"ok"`
}

// Metrics is the server's counters and latencies: Values for the JSON format,
// Text for the Prometheus one.
type Metrics struct {
	Values Object
	Text   string
}

// Gap is a question the store is known not to answer.
type Gap struct {
	ID         string   `json:"id"`
	Question   string   `json:"question"`
	Status     string   `json:"status"`      // open or resolved
	AnsweredBy string   `json:"answered_by"` // "" while it is open
	OpenedAt   float64  `json:"opened_at"`
	ResolvedAt float64  `json:"resolved_at"`
	Asked      int      `json:"asked"`
	Tags       []string `json:"tags"`
	New        bool     `json:"new,omitempty"` // GapOpen: it was not known before
}

// Gaps is the answer to GapList: the gaps asked for, and the state of all.
type Gaps struct {
	Gaps        []Gap    `json:"gaps"`
	Open        int      `json:"open"`
	Resolved    int      `json:"resolved"`
	AutoResolve bool     `json:"auto_resolve"`
	Threshold   *float64 `json:"threshold"`
	AutoOpen    bool     `json:"auto_open"`
	Miss        *float64 `json:"miss"`
	AutoOpened  struct {
		Open     int `json:"open"`
		Resolved int `json:"resolved"`
	} `json:"auto_opened"`
}
