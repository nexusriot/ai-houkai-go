package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/cards"
	"github.com/nexusriot/ai-houkai-go/internal/ingest"
	"github.com/nexusriot/ai-houkai-go/internal/kinds"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Tracked ingestion: file a source again and only what changed is written.
//
// Each source has a small manifest beside the store recording which chunk
// became which memory. Ingesting the same text twice reads that manifest and
// stops; ingesting an edited text embeds the new chunks, keeps the unchanged
// rows (and their ids, links and history) and retires the stale ones. The
// manifest also remembers chunks the store itself has since removed (pruned,
// merged, consolidated by reflection), so they are not filed again.
//
// Order makes it crash-safe without transactions: new rows are written before
// any old one is retired, and the manifest is marked complete last. Rows a
// crash left out of the manifest are recognised by their text on the next run.

// What happens to chunks that are no longer in their source.
const (
	StaleTrash     = "trash"
	StaleSupersede = "supersede"
	StaleKeep      = "keep"
)

var (
	// StalePolicies is the vocabulary for OnStale.
	StalePolicies = []string{StaleTrash, StaleSupersede, StaleKeep}
	// SourceSchemes are how a tracked source may be named.
	SourceSchemes = []string{"file:", "text:", "transcript:", "stdin:"}
)

const (
	// IngestMaxChars is the longest text one source may hold.
	IngestMaxChars = 8 * 1024 * 1024
	// IngestRemoteMaxChunks is the most new chunks one MCP call or HTTP request
	// may embed.
	IngestRemoteMaxChunks = 256

	TranscriptMaxImportance = 0.6
	maxSourceChars          = 4096
	ingestActor             = "ingest"
	defaultIngestBatch      = 256
)

// IngestResult reports one ingest.
type IngestResult struct {
	Source     string   `json:"source"`
	Status     string   `json:"status"`   // created | unchanged | updated | resumed
	Complete   bool     `json:"complete"` // false while a MaxChunks-limited ingest is unfinished
	Added      int      `json:"added"`    // chunks written as new memories
	Kept       int      `json:"kept"`     // chunks whose text was unchanged (row preserved)
	Retired    int      `json:"retired"`  // unchanged chunks the store had already removed; not re-added
	Removed    int      `json:"removed"`  // stale chunks trashed, superseded or detached
	ChunkTotal int      `json:"chunk_total"`
	IDs        []string `json:"ids"` // ids of live chunks, in chunk order
	Transforms []string `json:"transforms"`
	DryRun     bool     `json:"dry_run"`
	CardID     *string  `json:"card_id"`
	// NewTexts, on a dry run, are the chunks a real one would embed.
	NewTexts []string `json:"-"`
}

// SourceStatus is what the ledger says about a source.
type SourceStatus struct {
	Source     string  `json:"source"`
	State      string  `json:"state"` // complete | in_progress
	ChunkTotal int     `json:"chunk_total"`
	Live       int     `json:"live"`
	Retired    int     `json:"retired"`
	SourceHash string  `json:"source_hash"`
	UpdatedAt  float64 `json:"updated_at"`
	CardID     *string `json:"card_id"`
}

// ledgerEntry is one manifest line: a chunk's text hash, its memory, whether it
// is live.
type ledgerEntry struct {
	H     string `json:"h"`
	ID    string `json:"id"`
	State string `json:"state"`
}

const (
	entryLive    = "live"
	entryRetired = "retired"
)

func (e *ledgerEntry) live() bool { return e.State == entryLive }

type filedAs struct {
	Type     MemoryType `json:"type"`
	Trust    TrustLevel `json:"trust"`
	Classify bool       `json:"classify"`
}

type manifest struct {
	V          int      `json:"v"`
	Source     string   `json:"source"`
	State      string   `json:"state"`
	SourceHash string   `json:"source_hash"`
	Recipe     string   `json:"recipe"`
	Collection string   `json:"collection"`
	UpdatedAt  float64  `json:"updated_at"`
	Transforms []string `json:"transforms"`
	// FiledAs is what the existing rows were filed as; the last step of an
	// ingest brings it up to date.
	FiledAs *filedAs `json:"filed_as"`
	CardID  *string  `json:"card_id"`
	// CardStale is cleared once the card matches the chunks again, so an
	// interrupted ingest still ends with a correct one.
	CardStale bool           `json:"card_stale"`
	Chunks    []*ledgerEntry `json:"chunks"`
}

const (
	stateComplete   = "complete"
	stateInProgress = "in_progress"
)

func readManifest(path string) (*manifest, error) {
	raw, err := sidecar.ReadJSON(path)
	if err != nil || raw == nil {
		return nil, err
	}
	body, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var m manifest
	if err := json.Unmarshal(body, &m); err != nil {
		// The wrong shape is as good as no manifest: rows are recognised by
		// their text.
		sidecar.Quarantine(path)
		return nil, nil
	}
	return &m, nil
}

func (m *manifest) save(path string, entries []*ledgerEntry) error {
	m.UpdatedAt = nowFloat()
	m.Chunks = append([]*ledgerEntry{}, entries...)
	return sidecar.WriteJSON(path, m)
}

func (m *manifest) status() SourceStatus {
	out := SourceStatus{Source: m.Source, State: m.State, ChunkTotal: len(m.Chunks),
		SourceHash: m.SourceHash, UpdatedAt: m.UpdatedAt, CardID: m.CardID}
	for _, e := range m.Chunks {
		if e.live() {
			out.Live++
		} else {
			out.Retired++
		}
	}
	return out
}

// LedgerDir is where the manifests of one collection live.
func LedgerDir(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath), "sources."+sidecar.StoreKey(storePath, collection))
}

// DeleteLedger forgets every source of a collection whose memories are gone.
func DeleteLedger(storePath, collection string) error {
	return os.RemoveAll(LedgerDir(storePath, collection))
}

func ledgerFiles(storePath, collection string) ([]string, error) {
	return ledgerFilesIn(LedgerDir(storePath, collection))
}

// ledgerFilesIn lists the manifests kept in dir itself: those of a scope are
// in a directory of their own beneath it.
func ledgerFilesIn(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			out = append(out, filepath.Join(dir, f.Name()))
		}
	}
	return out, nil
}

// CopyLedger gives dst (a copy of src, ids included) the manifests of src.
func CopyLedger(storePath, src, dst, collectionID string) error {
	files, err := ledgerFiles(storePath, src)
	if err != nil {
		return err
	}
	for _, path := range files {
		m, err := readManifest(path)
		if err != nil {
			return err
		}
		if m == nil {
			continue
		}
		m.Collection = collectionID
		if err := sidecar.WriteJSON(filepath.Join(LedgerDir(storePath, dst), filepath.Base(path)), m); err != nil {
			return err
		}
	}
	return nil
}

// CollectionIdentifier is implemented by backends that can tell one life of a
// collection from the next.
type CollectionIdentifier interface {
	CollectionID(name string, create bool) (string, error)
}

func (s *MemoryStore) collectionID(create bool) (string, error) {
	if b, ok := s.rawBackend.(CollectionIdentifier); ok {
		return b.CollectionID(s.cfg.Collection, create)
	}
	return s.cfg.Collection, nil
}

func checkSource(source string) error {
	for _, scheme := range SourceSchemes {
		if rest, ok := strings.CutPrefix(source, scheme); ok && strings.TrimSpace(rest) != "" {
			if utf8.RuneCountInString(source) > maxSourceChars {
				return validationErrorf("source must be at most %d characters", maxSourceChars)
			}
			return nil
		}
	}
	return validationErrorf("source must be one of %s<id> — got %q",
		strings.Join(SourceSchemes, "<id>, "), source)
}

func (s *MemoryStore) manifestPath(source string) string {
	sum := sha256.Sum256([]byte(source))
	return filepath.Join(s.ledgerDir(), hex.EncodeToString(sum[:])[:24]+".json")
}

func lockPath(manifestPath string) string { return strings.TrimSuffix(manifestPath, ".json") + ".lock" }

// IngestCommon are the options shared by Ingest and IngestTranscript.
type IngestCommon struct {
	Tags []string
	// Classify tags decisions, preferences, milestones and problems.
	Classify bool
	OnStale  string // default StaleTrash
	// RestoreMissing files chunks again that the store has removed on its own.
	RestoreMissing bool
	BatchSize      int // default 256
	DryRun         bool
	// MaxChunks, when set, stops after that many new chunks with
	// Complete=false; repeat the call to continue.
	MaxChunks *int
	// Card also keeps one short index memory for the source, linked to its
	// chunks; once made it is kept up to date by every later ingest.
	Card bool
	// CardTopics replaces the built-in patterns that find a card's topics.
	CardTopics TopicsFn
	// Vectors are ready-made embeddings by chunk text, for filing many small
	// sources with few embedder requests (see NewTexts).
	Vectors map[string][]float32
}

// IngestOpts are the options of Ingest.
type IngestOpts struct {
	IngestCommon
	Source string
	Type   MemoryType // default Episodic
	// Importance nil = the store's default; AutoImportance scores each chunk.
	Importance     *float32
	AutoImportance bool
	Trust          TrustLevel
	Chunker        string // default markdown
	MaxChars       *int   // default 500, or 800 for the exchange chunker
	MinChars       *int   // default 30
}

type ingestJob struct {
	IngestCommon
	source, sourceHash, recipe string
	chunks                     func() []ingest.ChunkSpec
	typ                        MemoryType
	trust                      TrustLevel
	importance                 *float32
	auto                       bool
	maxImportance              float32
	transforms                 []string
}

// Ingest splits text into chunks and files them under o.Source.
//
// Call it again whenever the source changes: only new chunks are embedded,
// unchanged rows keep their id and history, and stale ones are handled by
// OnStale (trash, recoverable; supersede by the chunk now in their place; keep
// as an untracked memory). Unchanged text writes and embeds nothing.
//
// Source is "text:<your id>" or "file:<path>"; it is only a name and is never
// opened. Changing Tags or Importance affects chunks filed from then on.
func (s *MemoryStore) Ingest(ctx context.Context, text string, o IngestOpts) (IngestResult, error) {
	var none IngestResult
	if n := utf8.RuneCountInString(text); n > IngestMaxChars {
		return none, validationErrorf("text is %d characters; the limit is %d — split it into several sources",
			n, IngestMaxChars)
	}
	if o.Chunker == "" {
		o.Chunker = ingest.ChunkerMarkdown
	}
	if err := validateChoice(o.Chunker, ingest.Chunkers, "chunker"); err != nil {
		return none, err
	}
	maxChars, minChars := ingest.DefaultMaxChars(o.Chunker), ingest.DefaultMinChars
	if o.MaxChars != nil {
		maxChars = *o.MaxChars
	}
	if o.MinChars != nil {
		minChars = *o.MinChars
	}
	if maxChars < 1 {
		return none, validationErrorf("max_chars must be >= 1")
	}
	if minChars < 0 {
		return none, validationErrorf("min_chars must be >= 0")
	}
	if o.Type == "" {
		o.Type = Episodic
	}
	o.Trust = TrustOrDefault(o.Trust)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return s.ingestChunks(ctx, ingestJob{
		IngestCommon: o.IngestCommon, source: o.Source, sourceHash: ingest.ChunkHash(text),
		recipe: ingestRecipe(o.Chunker, maxChars, minChars, o.Classify, o.Type, o.Trust),
		chunks: func() []ingest.ChunkSpec { return ingest.ChunkSource(text, o.Chunker, maxChars, minChars) },
		typ:    o.Type, trust: o.Trust, importance: o.Importance, auto: o.AutoImportance, maxImportance: 1,
	})
}

func ingestRecipe(chunker string, maxChars, minChars int, classify bool, t MemoryType, trust TrustLevel) string {
	return ingest.RecipeHash(map[string]any{"chunker": chunker, "max_chars": maxChars,
		"min_chars": minChars, "classify": classify, "type": string(t), "trust": string(trust)})
}

// IngestTranscript files a parsed agent transcript, one chunk per exchange.
//
// Chunks are episodic, so decay and reflection apply to them, and reported: an
// assistant's words and tool output are not assertions the user made. Each is
// dated when its question was asked. Filing a longer version of the same
// session adds only what is new.
func (s *MemoryStore) IngestTranscript(ctx context.Context, t transcripts.NormalizedTranscript, o IngestCommon) (IngestResult, error) {
	maxChars := ingest.DefaultMaxChars(ingest.ChunkerExchange)
	chunks, continued := ingest.ChunkExchanges(t.Turns, maxChars, ingest.DefaultMinChars)
	transforms := append([]string{}, t.Transforms...)
	if continued {
		transforms = append(transforms, "exchange_continuation_prefix")
	}
	ident := []rune(t.Ident())
	auto := []string{"transcript", "session:" + string(ident[:min(8, len(ident))])}
	if project := t.Project(); project != "" {
		// A tag may not hold a comma.
		auto = append(auto, "project:"+strings.TrimSpace(strings.ReplaceAll(project, ",", "_")))
	}
	o.Tags = unionTags(auto, o.Tags)
	body, err := json.Marshal(t.Turns)
	if err != nil {
		return IngestResult{}, err
	}
	return s.ingestChunks(ctx, ingestJob{
		IngestCommon: o, source: t.Source(), sourceHash: ingest.ChunkHash(string(body)),
		recipe: ingestRecipe(ingest.ChunkerExchange, maxChars, ingest.DefaultMinChars, o.Classify, Episodic, TrustReported),
		chunks: func() []ingest.ChunkSpec { return chunks },
		typ:    Episodic, trust: TrustReported, auto: true, maxImportance: TranscriptMaxImportance,
		transforms: transforms,
	})
}

// SourceStatusOf is what the ledger says about source, or nil if it was never
// ingested.
func (s *MemoryStore) SourceStatusOf(source string) (*SourceStatus, error) {
	m, err := readManifest(s.manifestPath(source))
	if err != nil || m == nil {
		return nil, err
	}
	st := m.status()
	return &st, nil
}

// ListSources returns every tracked source whose name starts with prefix, most
// recently ingested first. It reads the ledger only, so counts are as of each
// source's last ingest.
func (s *MemoryStore) ListSources(prefix string) ([]SourceStatus, error) {
	files, err := ledgerFilesIn(s.ledgerDir())
	if err != nil {
		return nil, err
	}
	out := []SourceStatus{}
	for _, path := range files {
		m, err := readManifest(path)
		if err != nil {
			return nil, err
		}
		if m != nil && strings.HasPrefix(m.Source, prefix) {
			out = append(out, m.status())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].Source < out[j].Source
	})
	return out, nil
}

// ForgetSource removes every chunk filed under source; returns how many.
//
// The chunks go to the trash, or are deleted for good with hard. Memories that
// merely carry the same source label (written by hand, or detached by
// OnStale=keep) stay. The source's card, if any, goes too and is not counted.
func (s *MemoryStore) ForgetSource(ctx context.Context, source string, dryRun, hard bool) (int, error) {
	if err := checkSource(source); err != nil {
		return 0, err
	}
	path := s.manifestPath(source)
	if !dryRun {
		if err := s.refuseIfReadOnly(); err != nil {
			return 0, err
		}
		release, err := sidecar.Lock(lockPath(path))
		if err != nil {
			return 0, err
		}
		defer release()
	}
	all, err := s.rowsOf(ctx, source)
	if err != nil {
		return 0, err
	}
	var rows []Memory
	for _, m := range all {
		if m.ChunkIndex >= 0 {
			rows = append(rows, m)
		}
	}
	if dryRun {
		return len(rows), nil
	}
	count := len(rows)
	index, err := s.rowsOf(ctx, cards.Source(source))
	if err != nil {
		return 0, err
	}
	for _, m := range index {
		if contains(m.Tags, cards.Tag) {
			rows = append(rows, m)
		}
	}
	defer s.AsActor(ingestActor)()
	if hard {
		_, err = s.forgetRows(ctx, rows)
	} else {
		_, err = s.trashRows(ctx, rows, false)
	}
	if err != nil {
		return 0, err
	}
	return count, removeIfExists(path)
}

func (s *MemoryStore) ingestChunks(ctx context.Context, job ingestJob) (IngestResult, error) {
	var none IngestResult
	if err := checkSource(job.source); err != nil {
		return none, err
	}
	if job.OnStale == "" {
		job.OnStale = StaleTrash
	}
	if err := validateChoice(job.OnStale, StalePolicies, "on_stale"); err != nil {
		return none, err
	}
	if job.BatchSize == 0 {
		job.BatchSize = defaultIngestBatch
	}
	if job.BatchSize < 1 {
		return none, validationErrorf("batch_size must be >= 1")
	}
	if job.MaxChunks != nil && *job.MaxChunks < 1 {
		return none, validationErrorf("max_chunks must be >= 1")
	}
	if job.transforms == nil {
		job.transforms = []string{}
	}
	// Validates type, trust and tags before anything is read.
	half := float32(0.5)
	if _, err := s.buildMemory("probe", RememberOpts{Type: job.typ, Tags: job.Tags,
		Importance: &half, Source: job.source, Trust: job.trust, Entities: []string{}}); err != nil {
		return none, err
	}
	path := s.manifestPath(job.source)
	if job.DryRun {
		return s.runIngest(ctx, path, job)
	}
	if !s.ReadOnly() {
		// One writer per source, across processes: two would each add the
		// chunks the other is about to record.
		release, err := sidecar.Lock(lockPath(path))
		if err != nil {
			return none, err
		}
		defer release()
	}
	defer s.AsActor(ingestActor)()
	result, err := s.runIngest(ctx, path, job)
	if err != nil || !result.Complete {
		return result, err
	}
	result.CardID, err = s.keepCard(ctx, path, job, result.IDs)
	return result, err
}

// keepCard brings the card in line with a complete source, if it has or wants
// one.
func (s *MemoryStore) keepCard(ctx context.Context, path string, job ingestJob, ids []string) (*string, error) {
	m, err := readManifest(path)
	if err != nil || m == nil {
		return nil, err
	}
	due := job.Card
	if m.CardID != nil {
		due = m.CardStale
	}
	if !due {
		return m.CardID, nil
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return nil, err
	}
	if m.CardID, err = s.syncCard(ctx, job.source, ids, job.CardTopics); err != nil {
		return nil, err
	}
	m.CardStale = false
	return m.CardID, sidecar.WriteJSON(path, m)
}

func (s *MemoryStore) runIngest(ctx context.Context, path string, job ingestJob) (IngestResult, error) {
	var none IngestResult
	old, err := readManifest(path)
	if err != nil {
		return none, err
	}
	collection, err := s.collectionID(!job.DryRun && !s.ReadOnly())
	if err != nil {
		return none, err
	}
	sameCollection := old != nil && old.Collection == collection
	var entries []*ledgerEntry
	if old != nil {
		entries = old.Chunks
	}
	if sameCollection && old.State == stateComplete && old.SourceHash == job.sourceHash && old.Recipe == job.recipe {
		st := old.status()
		if !job.RestoreMissing || st.Retired == 0 {
			live := []string{}
			for _, e := range entries {
				if e.live() {
					live = append(live, e.ID)
				}
			}
			return IngestResult{Source: job.source, Status: "unchanged", Complete: true, Kept: st.Live,
				Retired: st.Retired, ChunkTotal: len(entries), IDs: live,
				Transforms: append([]string{}, old.Transforms...), DryRun: job.DryRun}, nil
		}
	}

	// Bring the manifest in line with the rows that really exist.
	all, err := s.rowsOf(ctx, job.source)
	if err != nil {
		return none, err
	}
	rows := map[string]Memory{}
	var present []Memory
	for _, m := range all {
		if m.ChunkIndex >= 0 && m.SupersededBy == "" {
			rows[m.ID] = m
			present = append(present, m)
		}
	}
	if old != nil && !sameCollection && len(rows) == 0 {
		// The collection was recreated empty: these are another life's chunks.
		old, entries = nil, nil
	}
	known := map[string]bool{}
	for _, e := range entries {
		known[e.ID] = true
		if m, ok := rows[e.ID]; ok {
			e.State, e.H = entryLive, ingest.ChunkHash(m.Text)
		} else {
			e.State = entryRetired
		}
	}
	sort.Slice(present, func(i, j int) bool {
		if present[i].ChunkIndex != present[j].ChunkIndex {
			return present[i].ChunkIndex < present[j].ChunkIndex
		}
		return present[i].ID < present[j].ID
	})
	for _, m := range present {
		if !known[m.ID] {
			entries = append(entries, &ledgerEntry{ingest.ChunkHash(m.Text), m.ID, entryLive})
		}
	}

	// Match chunks to entries by text, duplicates in order.
	var chunks []ingest.ChunkSpec
	for _, c := range job.chunks() {
		if c.Text = strings.TrimSpace(c.Text); c.Text != "" {
			chunks = append(chunks, c)
		}
	}
	type slot struct {
		h     string
		state string
	}
	pool := map[slot][]*ledgerEntry{}
	for _, e := range entries {
		pool[slot{e.H, e.State}] = append(pool[slot{e.H, e.State}], e)
	}
	matched := map[*ledgerEntry]bool{}
	take := func(at slot) *ledgerEntry {
		left := pool[at]
		if len(left) == 0 {
			return nil
		}
		pool[at] = left[1:]
		matched[left[0]] = true
		return left[0]
	}
	placed := make([]*ledgerEntry, len(chunks))
	var todo, kept []int
	retired := 0
	for i, c := range chunks {
		h := ingest.ChunkHash(c.Text)
		e := take(slot{h, entryLive})
		if e == nil && !job.RestoreMissing {
			e = take(slot{h, entryRetired})
		}
		placed[i] = e
		switch {
		case e == nil:
			todo = append(todo, i)
		case e.live():
			kept = append(kept, i)
		default:
			retired++
		}
	}
	var stale []Memory
	for _, e := range entries {
		if e.live() && !matched[e] {
			stale = append(stale, rows[e.ID])
		}
	}

	status := "created"
	if old != nil && old.State == stateInProgress {
		status = "resumed"
	} else if old != nil || len(entries) > 0 {
		status = "updated"
	}
	result := IngestResult{Source: job.source, Status: status, Complete: true, Added: len(todo),
		Kept: len(kept), Retired: retired, Removed: len(stale), ChunkTotal: len(chunks),
		IDs: []string{}, Transforms: job.transforms, DryRun: job.DryRun}
	if job.DryRun {
		if status == "updated" && len(todo) == 0 && len(stale) == 0 {
			result.Status = "unchanged"
		}
		for n, i := range todo {
			if job.MaxChunks != nil && n == *job.MaxChunks {
				break
			}
			result.NewTexts = append(result.NewTexts, chunks[i].Text)
		}
		return result, nil
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return none, err
	}
	// A source does not evict its own chunks to file the rest of them.
	chunkIDs := make([]string, 0, len(rows))
	for id := range rows {
		chunkIDs = append(chunkIDs, id)
	}
	n := len(todo)
	if job.MaxChunks != nil {
		n = min(*job.MaxChunks, n)
	}
	roomy, err := s.RoomFor(ctx, n, chunkIDs)
	if err != nil {
		return none, err
	}

	filed := filedAs{job.typ, job.trust, job.Classify}
	m := &manifest{V: 1, Source: job.source, State: stateInProgress, SourceHash: job.sourceHash,
		Recipe: job.recipe, Collection: collection, Transforms: job.transforms, FiledAs: &filed}
	refile := false
	if old != nil {
		m.CardID, m.CardStale = old.CardID, old.CardID != nil
		if old.FiledAs != nil {
			m.FiledAs, refile = old.FiledAs, *old.FiledAs != filed
		}
	}
	if err := m.save(path, entries); err != nil {
		return none, err
	}

	now := todo
	if job.MaxChunks != nil {
		now = todo[:min(*job.MaxChunks, len(todo))]
	}
	for start := 0; start < len(now); start += job.BatchSize {
		batch := now[start:min(start+job.BatchSize, len(now))]
		mems := make([]Memory, len(batch))
		for n, i := range batch {
			if mems[n], err = s.buildChunk(job, chunks[i], i); err != nil {
				return none, err
			}
		}
		if err := s.addBuilt(roomy, mems, job.vectorsOf(mems)); err != nil {
			return none, err
		}
		for n, i := range batch {
			placed[i] = &ledgerEntry{ingest.ChunkHash(mems[n].Text), mems[n].ID, entryLive}
			entries = append(entries, placed[i])
		}
		if err := m.save(path, entries); err != nil {
			return none, err
		}
	}
	var final []*ledgerEntry
	at := map[int]string{}
	for i, e := range placed {
		if e == nil {
			continue
		}
		final = append(final, e)
		if e.live() {
			at[i] = e.ID
			result.IDs = append(result.IDs, e.ID)
		}
	}
	if len(now) < len(todo) {
		result.Complete, result.Added, result.Removed = false, len(now), 0
		return result, nil
	}

	if refile {
		var changes []change
		for _, i := range kept {
			mem := rows[placed[i].ID]
			before := mem.ToDict()
			mtype, mtags := job.shape(chunks[i])
			var tags []string
			for _, t := range mem.Tags {
				if !strings.HasPrefix(t, kinds.TagPrefix) {
					tags = append(tags, t)
				}
			}
			for _, t := range mtags {
				if strings.HasPrefix(t, kinds.TagPrefix) {
					tags = append(tags, t)
				}
			}
			if mem.Type != mtype || TrustOrDefault(mem.Trust) != job.trust || !sameStrings(mem.Tags, tags) {
				mem.Type, mem.Trust, mem.Tags = mtype, job.trust, tags
				changes = append(changes, change{before: before, mem: mem})
			}
		}
		if err := s.saveEdits(ctx, changes); err != nil {
			return none, err
		}
	}
	var moved []vector.MetadataPatch
	for _, i := range kept {
		if id := placed[i].ID; rows[id].ChunkIndex != i {
			moved = append(moved, chunkIndexPatch(id, i))
		}
	}
	if _, err := s.backend.UpdateMetadataMany(ctx, moved); err != nil {
		return none, err
	}
	if err := s.retireStale(ctx, stale, job.OnStale, at); err != nil {
		return none, err
	}

	m.State, m.FiledAs = stateComplete, &filed
	if err := m.save(path, final); err != nil {
		return none, err
	}
	if status == "updated" && len(todo) == 0 && len(stale) == 0 && len(moved) == 0 && !refile {
		result.Status = "unchanged"
	}
	return result, nil
}

// chunkIndexPatch: position is bookkeeping, like an access count, and is not
// journaled.
func chunkIndexPatch(id string, i int) vector.MetadataPatch {
	return vector.MetadataPatch{ID: id, Meta: map[string]string{"chunk_index": fmt.Sprint(i)}}
}

// vectorsOf are the ready-made vectors of mems, or nil unless all are there.
func (job *ingestJob) vectorsOf(mems []Memory) [][]float32 {
	out := make([][]float32, len(mems))
	for i, m := range mems {
		if out[i] = job.Vectors[m.Text]; out[i] == nil {
			return nil
		}
	}
	return out
}

// shape is the type and tags a chunk is filed with.
func (job *ingestJob) shape(c ingest.ChunkSpec) (MemoryType, []string) {
	if !job.Classify {
		return job.typ, job.Tags
	}
	kind := ""
	if c.UserText != nil {
		kind = kinds.ClassifyTurn(c.Text, *c.UserText)
	} else {
		kind = kinds.Classify(c.Text)
	}
	if kind == "" {
		return job.typ, job.Tags
	}
	typ := job.typ
	if t := kinds.TypeFor(kind); t != "" {
		typ = MemoryType(t)
	}
	return typ, unionTags(job.Tags, []string{kinds.Tag(kind)})
}

func (s *MemoryStore) buildChunk(job ingestJob, c ingest.ChunkSpec, index int) (Memory, error) {
	typ, tags := job.shape(c)
	importance := job.importance
	if job.auto {
		score := min(ScoreImportance(c.Text, typ, tags), job.maxImportance)
		importance = &score
	}
	m, err := s.buildMemory(c.Text, RememberOpts{Type: typ, Tags: tags, Importance: importance,
		Source: job.source, Trust: job.trust})
	if err != nil {
		return m, err
	}
	m.ChunkIndex = index
	if c.CreatedAt != nil {
		// LastAccessed stays now: decay measures from it, and an old transcript
		// must not be pruned the hour it is filed.
		m.CreatedAt = *c.CreatedAt
	}
	return m, nil
}

func (s *MemoryStore) retireStale(ctx context.Context, mems []Memory, policy string, at map[int]string) error {
	var gone []Memory
	var detached []vector.MetadataPatch
	for _, m := range mems {
		next, replaced := at[m.ChunkIndex]
		switch {
		case policy == StaleKeep:
			detached = append(detached, chunkIndexPatch(m.ID, NoChunk))
		case policy == StaleSupersede && replaced:
			if err := s.Supersede(ctx, m.ID, next); err != nil {
				return err
			}
		default:
			gone = append(gone, m)
		}
	}
	if _, err := s.backend.UpdateMetadataMany(ctx, detached); err != nil {
		return err
	}
	// Parked as untracked memories, so restoring one is not undone by the next
	// ingest.
	_, err := s.trashRows(ctx, gone, true)
	return err
}

// syncCard creates or refreshes the card of a complete source; returns its id,
// or nil when the source is too small to have one.
func (s *MemoryStore) syncCard(ctx context.Context, source string, chunkIDs []string, topicsFn TopicsFn) (*string, error) {
	rows, err := s.rowsOf(ctx, cards.Source(source))
	if err != nil {
		return nil, err
	}
	var card *Memory
	for i := range rows {
		m := &rows[i]
		if m.SupersededBy == "" && contains(m.Tags, cards.Tag) &&
			(card == nil || m.CreatedAt < card.CreatedAt || m.CreatedAt == card.CreatedAt && m.ID < card.ID) {
			card = m
		}
	}
	if len(chunkIDs) < cards.MinChunks {
		if card != nil {
			_, err = s.Trash(ctx, card.ID)
		}
		return nil, err
	}
	found, err := s.GetMany(ctx, chunkIDs)
	if err != nil {
		return nil, err
	}
	have := byID(found)
	var chunks []Memory
	var parts []cards.Chunk
	var texts, projects []string
	var trust []TrustLevel
	total := float32(0)
	for _, id := range chunkIDs {
		m, ok := have[id]
		if !ok {
			continue
		}
		chunks = append(chunks, m)
		parts = append(parts, cards.Chunk{Text: m.Text, Entities: m.Entities, CreatedAt: m.CreatedAt})
		texts, trust = append(texts, m.Text), append(trust, m.Trust)
		total += m.Importance
		for _, t := range m.Tags {
			if strings.HasPrefix(t, "project:") && !contains(projects, t) {
				projects = append(projects, t)
			}
		}
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("the chunks of %q disappeared while its card was made", source)
	}
	var topics []string
	if topicsFn != nil {
		if topics, err = topicsFn(ctx, strings.Join(texts, "\n\n")); err != nil {
			return nil, err
		}
		if topics == nil {
			topics = []string{}
		}
	}
	text := cards.BuildText(source, parts, topics)
	sort.Strings(projects)
	tags := append([]string{cards.Tag}, projects...)
	importance := min(total/float32(len(chunks)), cards.MaxImportance)
	worst := WorstTrust(trust...)
	links := make([]Link, min(cards.MaxLinks, len(chunks)))
	for i := range links {
		links[i] = Link{To: chunks[i*len(chunks)/len(links)].ID, Rel: RelDerivedFrom}
	}
	names := cards.Mentions(text)
	if card == nil {
		m, err := s.buildMemory(text, RememberOpts{Type: Semantic, Tags: tags, Importance: &importance,
			Source: cards.Source(source), Trust: worst, Entities: names})
		if err != nil {
			return nil, err
		}
		m.Links = links
		return &m.ID, s.addBuilt(ctx, []Memory{m}, nil)
	}
	m, err := s.Edit(ctx, card.ID, EditOpts{Text: &text, Tags: tags, Trust: &worst,
		Importance: &importance, Entities: names})
	if err != nil {
		return nil, err
	}
	before := m.ToDict()
	for _, l := range m.Links {
		if l.Rel != RelDerivedFrom {
			links = append(links, l)
		}
	}
	same := len(links) == len(m.Links)
	for i := range links {
		same = same && links[i] == m.Links[i]
	}
	if !same {
		m.Links = links
		err = s.saveEdits(ctx, []change{{before: before, mem: m}})
	}
	return &m.ID, err
}
