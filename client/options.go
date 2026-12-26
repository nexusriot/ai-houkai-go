package client

// The options of the routes. A field left at its zero value is not sent, and
// the server's default applies; where a zero or a false is itself a value the
// field is a pointer (see Ptr). Moments (since, until, ts, as_of, before ...)
// are epoch seconds as a number, or a string the server parses: an ISO-8601
// date or a span back from now such as "7d". Extra is sent along as it is.

// RememberOptions are the fields of a memory besides its text.
type RememberOptions struct {
	Type       string   `json:"type"`
	Tags       []string `json:"tags"`
	Importance *float64 `json:"importance"`
	Source     string   `json:"source"`
	Polarity   int      `json:"polarity"`
	// OnConflict and Idempotent are read for a single memory; a batch takes
	// them once, in RememberManyOptions.
	OnConflict string         `json:"on_conflict"`
	Idempotent bool           `json:"idempotent"`
	Entities   []string       `json:"entities"`
	Pinned     bool           `json:"pinned"`
	Trust      string         `json:"trust"`
	ValidFrom  *float64       `json:"valid_from"`
	ValidUntil *float64       `json:"valid_until"`
	ExpiresAt  *float64       `json:"expires_at"`
	TTLSeconds *float64       `json:"ttl_seconds"`
	Extra      map[string]any `json:"-"`
}

// RememberItem is one memory of a batch or a checkpoint.
type RememberItem struct {
	Text string `json:"text"`
	RememberOptions
}

// RememberManyOptions apply to a whole batch.
type RememberManyOptions struct {
	BatchSize  int            `json:"batch_size"`
	OnConflict string         `json:"on_conflict"`
	Idempotent bool           `json:"idempotent"`
	Extra      map[string]any `json:"-"`
}

// ListOptions select what ListRecent lists.
type ListOptions struct {
	Limit             int            `json:"limit"`
	IncludeSuperseded bool           `json:"include_superseded"`
	IncludeExpired    bool           `json:"include_expired"`
	Extra             map[string]any `json:"-"`
}

// EditOptions are the fields to change; what is nil or empty stays as it is.
// Source set to a pointer to "" clears the source, ExpiresAt to 0 the TTL.
type EditOptions struct {
	Text       *string        `json:"text"`
	Type       string         `json:"type"`
	Tags       []string       `json:"tags"`
	Importance *float64       `json:"importance"`
	Polarity   *int           `json:"polarity"`
	Source     *string        `json:"source"`
	Entities   []string       `json:"entities"`
	Pinned     *bool          `json:"pinned"`
	Trust      string         `json:"trust"`
	ValidFrom  *float64       `json:"valid_from"`
	ValidUntil *float64       `json:"valid_until"`
	ExpiresAt  *float64       `json:"expires_at"`
	Extra      map[string]any `json:"-"`
}

// Expand follows links from the hits of a recall (the expand object).
type Expand struct {
	Rels    []string       `json:"rels"`
	Depth   int            `json:"depth"`
	Cap     int            `json:"cap"`
	Score   *float64       `json:"score"`
	Decay   *float64       `json:"decay"`
	Rerank  bool           `json:"rerank"`
	ScoreBy string         `json:"score_by"`
	Extra   map[string]any `json:"-"`
}

// RecallOptions are the knobs of Recall and RecallGet. RecallGet cannot send
// Expand, and the server reads fewer knobs from a query string than from a
// body: the ranking ones (Fusion, Graph, Diversity ...) need Recall.
type RecallOptions struct {
	K                 int            `json:"k"`
	Type              string         `json:"type"`
	Tag               string         `json:"tag"`
	MinImportance     float64        `json:"min_importance"`
	Source            string         `json:"source"`
	Since             any            `json:"since"`
	Until             any            `json:"until"`
	Mode              string         `json:"mode"`
	Overfetch         int            `json:"overfetch"`
	IncludeSuperseded bool           `json:"include_superseded"`
	IncludeExpired    bool           `json:"include_expired"`
	Fusion            string         `json:"fusion"`
	Graph             *float64       `json:"graph"`
	EntityWeight      *float64       `json:"entity_weight"`
	UtilityWeight     *float64       `json:"utility_weight"`
	Diversity         *float64       `json:"diversity"`
	DedupThreshold    *float64       `json:"dedup_threshold"`
	MinCosine         *float64       `json:"min_cosine"`
	Expand            *Expand        `json:"expand"`
	Touch             *bool          `json:"touch"`
	Explain           bool           `json:"explain"`
	MinTrust          string         `json:"min_trust"`
	LexicalIndex      string         `json:"lexical_index"`
	AsOf              float64        `json:"as_of"`
	SanitizeQuery     *bool          `json:"sanitize_query"`
	Entity            string         `json:"entity"`
	Context           int            `json:"context"`
	ExcludeTags       []string       `json:"exclude_tags"`
	Extra             map[string]any `json:"-"`
}

// PackOptions are the knobs of RecallPack.
type PackOptions struct {
	TokenBudget       int            `json:"token_budget"`
	MaxItems          int            `json:"max_items"`
	Type              string         `json:"type"`
	Tag               string         `json:"tag"`
	MinImportance     float64        `json:"min_importance"`
	Source            string         `json:"source"`
	Since             any            `json:"since"`
	Until             any            `json:"until"`
	Mode              string         `json:"mode"`
	IncludeSuperseded bool           `json:"include_superseded"`
	IncludePinned     bool           `json:"include_pinned"`
	Fusion            string         `json:"fusion"`
	Graph             *float64       `json:"graph"`
	EntityWeight      *float64       `json:"entity_weight"`
	UtilityWeight     *float64       `json:"utility_weight"`
	Diversity         *float64       `json:"diversity"`
	DedupThreshold    *float64       `json:"dedup_threshold"`
	MinCosine         *float64       `json:"min_cosine"`
	Expand            *Expand        `json:"expand"`
	Compress          bool           `json:"compress"`
	CompressThreshold *float64       `json:"compress_threshold"`
	CompressMinGroup  int            `json:"compress_min_group"`
	MinTrust          string         `json:"min_trust"`
	LexicalIndex      string         `json:"lexical_index"`
	AsOf              float64        `json:"as_of"`
	SanitizeQuery     *bool          `json:"sanitize_query"`
	Fence             bool           `json:"fence"`
	Header            *string        `json:"header"` // a pointer to "" for no heading
	Entity            string         `json:"entity"`
	Context           int            `json:"context"`
	ExcludeTags       []string       `json:"exclude_tags"`
	Touch             *bool          `json:"touch"`
	SurfaceConflicts  bool           `json:"surface_conflicts"`
	Extra             map[string]any `json:"-"`
}

// AutoContextOptions are the knobs of AutoContext.
type AutoContextOptions struct {
	TokenBudget       int            `json:"token_budget"`
	MaxPhrases        int            `json:"max_phrases"`
	Mode              string         `json:"mode"`
	MinCosine         *float64       `json:"min_cosine"`
	Graph             *float64       `json:"graph"`
	EntityWeight      *float64       `json:"entity_weight"`
	UtilityWeight     *float64       `json:"utility_weight"`
	Compress          bool           `json:"compress"`
	CompressThreshold *float64       `json:"compress_threshold"`
	CompressMinGroup  int            `json:"compress_min_group"`
	MinTrust          string         `json:"min_trust"`
	LexicalIndex      string         `json:"lexical_index"`
	SanitizeQuery     *bool          `json:"sanitize_query"`
	Fence             bool           `json:"fence"`
	Header            *string        `json:"header"`
	Touch             *bool          `json:"touch"`
	Extra             map[string]any `json:"-"`
}

// FeedbackOptions qualify a rating.
type FeedbackOptions struct {
	Weight *float64       `json:"weight"`
	Query  string         `json:"query"` // what was being looked for
	Extra  map[string]any `json:"-"`
}

// GapOpenOptions describe a gap besides its question.
type GapOpenOptions struct {
	Tags       []string       `json:"tags"`
	Importance *float64       `json:"importance"`
	Extra      map[string]any `json:"-"`
}

// GapListOptions select gaps: Status is open (the default), resolved or all.
type GapListOptions struct {
	Status string         `json:"status"`
	Limit  int            `json:"limit"`
	Extra  map[string]any `json:"-"`
}

// NeighborsOptions select links: Direction is out, in or both.
type NeighborsOptions struct {
	Rel       string         `json:"rel"`
	Direction string         `json:"direction"`
	Depth     int            `json:"depth"`
	Extra     map[string]any `json:"-"`
}

// SubgraphOptions bound a subgraph.
type SubgraphOptions struct {
	Depth int            `json:"depth"`
	Extra map[string]any `json:"-"`
}

// FindPathOptions bound a path search.
type FindPathOptions struct {
	MaxDepth int            `json:"max_depth"`
	Extra    map[string]any `json:"-"`
}

// SuggestLinksOptions shape a link plan: Basis is entities or corecall.
type SuggestLinksOptions struct {
	Basis        string         `json:"basis"`
	MinCount     int            `json:"min_count"`
	MaxLinks     int            `json:"max_links"`
	MaxPerMemory int            `json:"max_per_memory"`
	Extra        map[string]any `json:"-"`
}

// MergeOptions say how two texts are joined.
type MergeOptions struct {
	Separator string         `json:"separator"`
	Extra     map[string]any `json:"-"`
}

// ConflictOptions narrow a conflict scan to one memory, or change its threshold.
type ConflictOptions struct {
	MemoryID  string         `json:"memory_id"`
	Threshold *float64       `json:"threshold"`
	Extra     map[string]any `json:"-"`
}

// ListTagsOptions select what is counted.
type ListTagsOptions struct {
	IncludeSuperseded bool           `json:"include_superseded"`
	Extra             map[string]any `json:"-"`
}

// TrashPurgeOptions name what to drop for good: one memory, or everything
// trashed longer ago than OlderThanDays. Not both.
type TrashPurgeOptions struct {
	MemoryID      string         `json:"memory_id"`
	OlderThanDays *float64       `json:"older_than_days"`
	Extra         map[string]any `json:"-"`
}

// JournalOptions select journal entries.
type JournalOptions struct {
	N     int            `json:"n"`
	Op    string         `json:"op"`
	Since any            `json:"since"`
	Extra map[string]any `json:"-"`
}

// ChangesOptions shape a page of the change feed. With Wait the server holds
// the request up to that many seconds for something to happen (it caps the
// wait itself), and the call is given that much longer than the client's
// timeout allows. Include is ids (the default), after or full.
type ChangesOptions struct {
	Wait    float64        `json:"wait"`
	Limit   int            `json:"limit"`
	Include string         `json:"include"`
	Extra   map[string]any `json:"-"`
}

// UndoOptions name the change to reverse: by journal number, by its time, or
// the latest one of a memory. With none of them it is the latest change.
type UndoOptions struct {
	Seq      *int64         `json:"seq"`
	TS       *float64       `json:"ts"`
	MemoryID string         `json:"memory_id"`
	Extra    map[string]any `json:"-"`
}

// IngestOptions say how a long text is filed.
type IngestOptions struct {
	Tags           []string       `json:"tags"`
	Type           string         `json:"type"`
	Importance     *float64       `json:"importance"`
	Trust          string         `json:"trust"`
	Chunker        string         `json:"chunker"`
	MaxChars       *int           `json:"max_chars"`
	MinChars       *int           `json:"min_chars"`
	MaxChunks      int            `json:"max_chunks"`
	Classify       bool           `json:"classify"`
	Card           bool           `json:"card"`
	OnStale        string         `json:"on_stale"`
	RestoreMissing bool           `json:"restore_missing"`
	DryRun         bool           `json:"dry_run"`
	Extra          map[string]any `json:"-"`
}

// ForgetSourceOptions: the server only counts unless DryRun points to false.
type ForgetSourceOptions struct {
	DryRun *bool          `json:"dry_run"`
	Hard   bool           `json:"hard"`
	Extra  map[string]any `json:"-"`
}

// DiaryOptions are the fields of a diary entry besides agent and text.
type DiaryOptions struct {
	Topic          string         `json:"topic"`
	Project        string         `json:"project"`
	Importance     *float64       `json:"importance"`
	IdempotencyKey string         `json:"idempotency_key"`
	Extra          map[string]any `json:"-"`
}

// DiaryEntry is the diary entry of a checkpoint.
type DiaryEntry struct {
	Agent string `json:"agent"`
	Entry string `json:"entry"`
	DiaryOptions
}

// CheckpointOptions go with the items of a checkpoint.
type CheckpointOptions struct {
	Diary          *DiaryEntry    `json:"diary"`
	DedupThreshold *float64       `json:"dedup_threshold"`
	Extra          map[string]any `json:"-"`
}

// DiaryReadOptions select entries of an agent's diary.
type DiaryReadOptions struct {
	LastN   int            `json:"last_n"`
	Project string         `json:"project"`
	Since   any            `json:"since"`
	Extra   map[string]any `json:"-"`
}

// WakeupOptions shape the context a session starts with.
type WakeupOptions struct {
	TokenBudget int            `json:"token_budget"`
	Project     string         `json:"project"`
	MinTrust    string         `json:"min_trust"`
	Extra       map[string]any `json:"-"`
}

// FactOptions qualify a fact.
type FactOptions struct {
	ValidFrom    any            `json:"valid_from"`
	SingleValued *bool          `json:"single_valued"`
	Importance   *float64       `json:"importance"`
	Trust        string         `json:"trust"`
	Source       string         `json:"source"`
	Extra        map[string]any `json:"-"`
}

// FactRetractOptions narrow a retraction to one value, and date it.
type FactRetractOptions struct {
	Object string         `json:"object"`
	Ended  any            `json:"ended"`
	Extra  map[string]any `json:"-"`
}

// FactQueryOptions select facts.
type FactQueryOptions struct {
	Subject        string         `json:"subject"`
	Predicate      string         `json:"predicate"`
	AsOf           any            `json:"as_of"`
	IncludeHistory bool           `json:"include_history"`
	MinTrust       string         `json:"min_trust"`
	Extra          map[string]any `json:"-"`
}

// FactTimelineOptions bound a timeline.
type FactTimelineOptions struct {
	Limit int            `json:"limit"`
	Extra map[string]any `json:"-"`
}

// ExportOptions select what goes into an archive.
type ExportOptions struct {
	Types             []string       `json:"types"`
	Tags              []string       `json:"tags"`
	Since             any            `json:"since"`
	IncludeVectors    *bool          `json:"include_vectors"`
	IncludeSuperseded bool           `json:"include_superseded"`
	Extra             map[string]any `json:"-"`
}

// ImportOptions say how an archive is read: OnConflict is skip, overwrite or
// error.
type ImportOptions struct {
	OnConflict        string         `json:"on_conflict"`
	RegenerateVectors bool           `json:"regenerate_vectors"`
	DryRun            bool           `json:"dry_run"`
	Extra             map[string]any `json:"-"`
}

// BackupOptions: Path is a directory on the server ("" for its default), Tar
// asks for one archive file instead of a directory.
type BackupOptions struct {
	Path  string         `json:"path"`
	Tar   bool           `json:"tar"`
	Extra map[string]any `json:"-"`
}

// CompactOptions say how much journal history stays whole: the last KeepDays
// (30 unless given), or everything from Before on.
type CompactOptions struct {
	KeepDays *float64       `json:"keep_days"`
	Before   any            `json:"before"`
	Extra    map[string]any `json:"-"`
}

// PIIScanOptions bound the report.
type PIIScanOptions struct {
	Limit int            `json:"limit"`
	Extra map[string]any `json:"-"`
}

// EraseOptions name the scope to erase. The server only counts unless Apply
// is set, which it accepts with Confirm "ERASE".
type EraseOptions struct {
	OwnerID   string         `json:"owner_id"`
	AgentID   string         `json:"agent_id"`
	SessionID string         `json:"session_id"`
	Apply     bool           `json:"-"` // always sent
	Confirm   string         `json:"confirm"`
	Verify    *bool          `json:"verify"`
	Extra     map[string]any `json:"-"`
}
