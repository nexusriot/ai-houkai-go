# AI-Houkai (Go) — Design

This document describes the internals of the Go implementation of AI-Houkai.
It also holds the full [usage reference](#usage-reference); to get started see
the [README](../README.md). The project began as
a port of the Python
[AI-Houkai](https://github.com/nexusriot/AI-Houkai) and keeps its data model
and remote surface; the choices made along the way are recorded under
[Design decisions](#design-decisions).

## Goals

1. **Single static binary per command** — `ai-houkai-mcp`, `ai-houkai-serve`,
   `ai-houkai-hook` and `houkai`, ~9–10 MB each, built with `CGO_ENABLED=0`: no runtime and no
   native dependencies, not even libc.
2. **Same model as the Python version** — episodic/semantic/procedural/feedback
   memories, hybrid recall, decay-based pruning, reflection clusters, link
   graph, conflict detection. Tool names preserved so external MCP clients
   keep working.
3. **Distro-native deployment** — ship as a Debian package with conffile,
   systemd user unit, and Ollama setup hint in the postinst.
4. **Embedder is pluggable.** Inference is delegated to Ollama (default),
   OpenAI, or DigitalOcean Serverless Inference. The binary never links a
   model.

## Component layout

```
cmd/ai-houkai-mcp ───┐
cmd/ai-houkai-serve ─┤── cli.ResolveConfig ──► embed.Embedder
cmd/houkai ──────────┘                      └─► vector.Backend  ──► memory.MemoryStore
                                                                        │
                                                                        ├─► decay.Engine
                                                                        ├─► reflect.Engine   (+ summarizers)
                                                                        ├─► maintenance.Tick  
                                                                        ├─► tui.Model        (Bubble Tea browser)
                                                                        ├─► mcpserver.New    (MCP tools)
                                                                        └─► httpserver.New   (JSON HTTP/REST API)
```

Side packages: `internal/ingest` (pure chunking functions for
`houkai ingest`), `internal/installer` (MCP-client config patchers) and
`internal/timeparse` (lenient epoch/ISO/relative-span parsing shared by the
CLI, MCP and HTTP front-ends) have no store dependency at all.

`cmd/ai-houkai-hook` opens no store at all; see "Session hooks" below. The other
three `cmd/` entry points are deliberately thin: each builds the same
`MemoryStore` object then attaches it to a front-end (MCP server, HTTP server,
or cobra CLI). `houkai serve` reuses the CLI-selected store as a fourth path
into `httpserver`.

### `internal/memory` — domain core

- `Memory`: a record (id, text, type, tags, importance, timestamps,
  access count, source, links, supersedence pointers, polarity, `expires_at`
  TTL, `pinned`, `trust`, `content_hash`, and the `valid_from` /
  `valid_until` validity window). Also exposes `ToDict()` / `MemoryFromDict()` for the journal and
  `.ahkai` payloads — these emit and consume Python's serialisation shape
  verbatim.
- `MemoryStore`: the only stateful object. Backed by a `vector.Backend` plus
  an `embed.Embedder`. All public operations are methods on it:
  `Remember`, `Recall`, `RecallPack`, `Forget`, `ListRecent`, `GetByID`,
  `UpdateMemory`, `Link`, `Unlink`, `Neighbors`, `Subgraph`, `FindConflicts`,
  `Supersede`, `Restore`, `Stats`, `AllRaw`, `Export`, `Import`, `Undo`,
  `PurgeExpired`, `History`, `StateAt`, `GetAt`, `Metrics`.
- `RecallPack` (`pack.go`): ranks via `Recall` (hybrid by default), then
  greedily packs `- (type) text` lines into a token budget. Token cost
  defaults to a ~4-chars/token estimate (`EstimateTokens`); callers can
  supply an exact `TokenCounter`. A candidate that doesn't fit sets
  `Truncated` but the loop keeps going — a smaller, lower-ranked item may
  still fit. The header is not counted against the budget.
- `ScoreImportance` (`importance.go`): heuristic importance scorer — regex
  tiers (0.90 instructions/corrections/preferences, 0.75 decisions, 0.60
  completions, 0.35 hedges; strongest tier wins) plus modifiers (+0.10
  procedural/feedback type, −0.15 question, −0.10 under-20-chars), clamped
  to [0.05, 0.98]. Deterministic by design. Wired in via
  `StoreConfig.ImportanceFn`, which `Remember` consults when
  `opts.Importance` is nil (an explicit `0` is honoured).
- `MetadataToMemory` / `MemoryToMetadata`: chromem-go only stores
  `map[string]string`, so every numeric / list / nested field is
  stringified at the boundary and parsed back on read. Links are stored as
  inline JSON. This is the only fragile serialisation surface in the
  codebase — touch with care.
- **ID resolution**: any caller may pass an 8-char prefix; `resolvePrefix`
  scans `backend.All()` and errors out on ambiguity. Matches Python behaviour.

### `internal/memory` — audit journal

`journal.go` defines `Journal` and `JournalEntry`. Every mutation on
`MemoryStore` (`remember`, `forget`, `edit`, `supersede`, `restore`, `link`,
`unlink`, `nuke`, plus the higher-level `import` / `export` / `undo` ops) is appended as one
JSON line to `journal.log` next to the store. Reflection and decay are *not*
op markers — they run through ordinary `remember` / `forget` / `link` entries
and are distinguished only by their `actor` tag (`reflection` / `decay`;
curation, trash and TTL purge likewise write under `curation` / `trash` /
`purge`).

Store-bound journals also carry a `Scope`: SHA-256 of the canonical absolute
store path, a NUL separator, and collection name, matching Python. `Read`
filters ownership before limits or timestamp lookup; `Undo` rejects entries
from another scope. Unscoped legacy entries are preserved but excluded from
store operations. A raw `NewJournal` reader has no scope and can inspect them
for explicit recovery. Changing the store path changes its history scope.

- **Best-effort writes.** `Journal.Append` swallows and logs all errors —
  a journal failure must never break the underlying memory op.
- **Size-based gzip rotation.** Hot file caps at `RotateMB` (64 by default);
  rotated archives carry an ISO timestamp suffix (`journal-YYYYMMDDThhmmss.log.gz`).
  Rotation truncates the live file in place so any concurrent writer's fd
  stays valid. Archives older than `KeepDays` (90) are pruned on the next
  rotation check.
- **Actor tagging.** Entries are written under a store-level `actor`
  field (not goroutine-local). `MemoryStore.AsActor(name)` swaps the actor and returns a
  closure that restores the previous value — call sites use it via
  `defer store.AsActor("reflection")()`. `reflect` and `decay` set this
  through an optional `actorScoped` interface assertion on the store, so
  the engines stay testable with smaller fake stores.
- **Reads tolerate truncation.** A crash mid-write leaves an un-parseable
  last line; `Journal.Read` silently skips it. The journal is forensics,
  not consistency.

`store.Undo(entry)` reverses one entry where the semantics are well-defined
— `remember` ↔ `forget`, `supersede` ↔ `restore`, `link` ↔ `unlink`, and
`edit` (restored from its `before` snapshot).
`reflect` / `decay` / `import` / `export` / `undo` themselves are not
undoable; the function returns `(false, nil)` for those. Undoing a
`supersede` is refused when the memory has since been superseded by a
different row. `Journal.FindByTS` (behind undo/show by timestamp) returns the
entry **closest** to the requested time within the tolerance — an exact match
wins, the earliest on a tie — because batch operations write several entries
microseconds apart.

A supersession lives only as long as its superseder: `Forget` of the
superseding memory clears `superseded_by` on the rows it superseded (journaled
as `restore`), and `Merge` re-points them at the merge target, leaving the
target live if the absorbed memory had superseded it. Same rules as Python.

### `internal/memory` — portable .ahkai export/import

The format is **gzipped JSONL** with a header line followed by one
memory row per line, in `created_at`-ascending order so two exports of
the same store are byte-identical modulo the header timestamp.

```
line 1     : {"format":"ai-houkai/export","version":1,"exported_at":…,
              "source":{"collection","embedding_model","embedding_dim","count"},
              "options":{"include_vectors","include_superseded","types","tags","since"}}
line 2..N  : {"id":…,"text":…,"meta":{full ToDict()},"vector":[…]?}
```

`Export(ctx, path, opts)` streams everything via `encoding/json.Encoder`
straight into a `gzip.Writer`, with type / tag / since / superseded
filters applied client-side. It writes to a temp file beside the target,
fsyncs, then renames, so a failed export never destroys an existing archive
at that path. `Import(ctx, path, opts)` reads back the
header, validates `format` and `version ≤ 1`, then decodes rows one at a
time. Four `OnConflict` policies — `skip` (default), `overwrite`,
`rename` (assigns a fresh UUID), `error` (collects collisions and raises
`ImportConflictError`). On embedding-model mismatch, the importer
refuses unless `RegenerateVectors=true`, in which case `addImported`
re-embeds text on the way in. The model label is `provider:model` (e.g.
`ollama:nomic-embed-text`), stamped by `cli.StoreConfig`, which all three
binaries use to build their store config. A row whose vector length differs
from the embedder's dimension is rejected per row.

`PeekExportHeader(path)` is used by `houkai info` to inspect a file
without instantiating a store.

### `internal/memory` — scoring

- `bm25.go`: pure-Go BM25 over the over-fetch pool returned by the vector
  backend. Min-max normalised to `[0, 1]`. IDF is computed locally on each
  query (no global term-frequency index) — fine for the small pool sizes
  involved.
- `hybrid.go`: linear combination `Cosine·0.55 + Lexical·0.20 + Recency·0.15 +
  Importance·0.10` (`DefaultWeights`, which also carries
  `PolarityWeight: 0.05` and `RecencyBasis: "created"`). Recency is
  `exp(-λ · age_days)`.
- `conflict.go`: candidate B conflicts with A iff (same type) ∧ (cosine ≥
  threshold) ∧ (tags overlap); expired rows are skipped. Within that filter,
  kind is `contradiction` when polarity differs or, failing that, when
  negation parity differs (or a custom classifier says so), else `duplicate`. Negation parity is a crude
  but effective bag-of-negation-words count mod 2.

### `internal/vector` — storage backend

`Backend` is an 11-method interface (`Add`, `Query`, `Get`, `All`,
`SearchDocuments`, `SearchMetadata`, `UpdateMetadata`,
`UpdateMetadataMany`, `Delete`, `Count`, `Close`). The only implementation is
`ChromemBackend` over [`philippgille/chromem-go`](https://github.com/philippgille/chromem-go),
configured with a no-op embedding function — the caller is expected to supply
pre-computed vectors. Two quirks worth knowing:

- **`UpdateMetadata` is read-patch-upsert**: chromem-go has no in-place
  mutation API, but `AddDocument` replaces an existing id, so there is no
  Delete first (a Delete+Add pair lost the document on a crash or failed Add,
  and this path runs on every recall touch). `UpdateMetadataMany` does several
  rows under one lock and one generation stamp, in order, and returns how many
  it wrote before an error.
- **`All()` queries with a zero vector** of the configured dimension to pull
  every document. Works because chromem-go's cosine query degenerates to "all
  docs" when the query is the origin. If `dim` is set wrong the call returns
  garbage scores but correct documents — and we throw the scores away.

**Several processes, one store.** chromem-go loads a store into memory once
and writes each document from that in-memory copy, while real deployments run
several processes on one store (an MCP server per agent session,
`ai-houkai-serve`, the maintenance daemon). Without coordination a recall in
one process rewrote stale rows over another's forgets and edits. So every
backend operation runs under an in-process mutex plus an exclusive flock on
`<store>/.houkai-store.lock`, and every write stamps a fresh token into
`<store>/.houkai-store.gen`; an operation that finds a token other than the
one it last loaded or wrote reloads the store from disk first. Atomicity is
per backend call (like Chroma's per-call transactions); a Store-level
read-then-write sequence can still interleave with another process between
its calls. On non-Unix platforms only the in-process mutex applies.

**Crash safety.**
- A write method returns `ctx.Err()` before changing anything; once started,
  the chromem call runs on a detached context, because chromem silently skips
  documents on a cancelled context — a client that hung up mid-request used
  to leave a journaled write that never happened.
- chromem-go refuses to open a store when any one `.gob` file fails to decode
  (a document truncated by a crash is enough). On open failure the
  undecodable files are moved to a `quarantine/` folder inside their
  collection directory, with a logged warning, and the open is retried; a
  damaged collection metadata file for our own collection is regenerated.
- The trash file is read one gzip member at a time, so a truncated member
  loses only itself; before such a file is rewritten its original bytes are
  preserved as `trash.jsonl.gz.corrupt-<ns>` (the rewrite is refused if that
  fails). Trash appends and rewrites fsync before close/rename.

Swapping backends (sqlite-vec, qdrant, etc.) means implementing the 11
methods and changing the constructor calls in `cmd/*/main.go` and
`internal/cli/root.go`.

Beyond the interface, `ChromemBackend` exposes collection-management
extras consumed by `houkai collections` (the CLI type-asserts to the
concrete type): `ListCollections`, `HasCollection`, `CreateCollection`,
`DeleteCollection`, and `CopyCollection` (which moves documents with their
embeddings — no re-embedding — via the same zero-vector retrieval trick).

### `internal/embed` — embedders

`Embedder` is two methods (`Dim` + `Embed`). Three implementations ship:

- `OllamaEmbedder` — POSTs to a local Ollama at `/api/embed`.
- `OpenAIEmbedder` — POSTs to `/v1/embeddings`. The base URL is a field, so
  the same struct is reused for any OpenAI-compatible host.
- `NewDigitalOcean` — thin constructor that returns an `OpenAIEmbedder`
  pointed at `https://inference.do-ai.run`. DO's Serverless Inference is
  wire-compatible with OpenAI's embeddings endpoint (same JSON request and
  response shapes, same `Bearer` auth), so no separate type is needed. Any
  future OpenAI-compatible provider (Together, vLLM, llamafile,
  `llama-server`) can be added the same way with one line.

All three lazily cache the dimension from the first response. With Ollama,
`ai-houkai-mcp` embeds one word in the background at startup so that the model
is loaded by the time it is needed. A hosted provider gets no such call: it has
nothing to load and would bill every session for it.

The `embed_dim` config value is the **vector backend's** dimension and must
match the embedder; if it doesn't, the zero-vector trick in `All()` is the
first thing that misbehaves.

### `internal/decay` — pruning

`Engine.Score(m) = importance · exp(-λ · days_since_last_access) ·
reinforcement`, where `reinforcement = 1 + FrequencyWeight · ln(1 +
access_count)`. With the default `FrequencyWeight = 0` the factor is exactly
`1.0` (recency-only behaviour); raising it makes frequently-recalled memories
age out more slowly than untouched ones of equal importance and age — the score
can then exceed `importance`, and `MinScore` is compared against the reinforced
value. Memories below `MinScore` are pruned (`Prune`), unless they are pinned or
their type is in `ProtectTypes` (default `[procedural]`). Pruned rows go to
the trash when the store supports it (retained for `trash_ttl_days`) and are
hard-deleted only as a fallback. The engine takes a narrow `Storable`
interface (`ListRecentPage` + `Forget`) so it's trivially testable. Exposed via
`houkai prune --frequency-weight`, the `maintenance_tick` MCP tool, and
`maintenance.Config`.

### `internal/reflect` — reflection

Greedy single-linkage clustering on episodic memories. For each unassigned
seed (highest importance first), absorb every other unassigned episodic with
`cosine(seed, other) ≥ threshold` (default 0.75). Clusters of size
≥ `MinClusterSize` (default 2) are summarised by `Summarizer` (the default
just concatenates with `|` separators and truncates at 512 chars). Each new
semantic memory is linked back to its sources via `derived_from`;
`consolidate` is `none`, `soft` (sources are superseded and linked) or `hard`
(sources are deleted). `houkai reflect` defaults to `none`; scheduled
maintenance defaults to `soft`, because with `none` every run would summarise
the same clusters again and pay the model each time.

LLM summarizers live in `summarizers.go`:
`BuildSummarizer("provider:model", fallback)` returns a `Summarizer` for
`extractive` (the built-in default), `ollama:` (OpenAI-compatible
`/v1/chat/completions`, `OLLAMA_BASE_URL`), `openai:` (`OPENAI_API_KEY`,
`OPENAI_BASE_URL`), or `anthropic:` (`/v1/messages`, `ANTHROPIC_API_KEY`,
`ANTHROPIC_BASE_URL`) — all via plain `net/http`, no SDKs. With
`fallback=true` (the usual case) LLM failures and empty outputs degrade to
the extractive summarizer with a logged warning, so unattended maintenance
never crashes. The spec comes from the `summarizer` config key /
`AI_HOUKAI_SUMMARIZER` env / `houkai reflect --summarizer`.

### `internal/ingest` — bulk-ingestion chunking

`ChunkText(text, maxChars, minChars)` is deterministic and dependency-free:
split on blank lines, glue markdown headings to the paragraph that follows
(so a stored memory keeps its context), re-pack paragraphs longer than
`maxChars` on sentence boundaries (a single oversized sentence is kept whole
— splitting mid-sentence would destroy the embedding's meaning), drop chunks
shorter than `minChars`. Go's RE2 has no lookbehind, so sentence boundaries
are located with `FindAllStringIndex` and re-assembled manually. Embedding
and storage happen in `MemoryStore.Ingest`. `ChunkExchanges` is its counterpart
for transcripts: one chunk per question and answer.

### Tracked sources

`MemoryStore.Ingest` keeps a manifest per source (`file:<path>`,
`transcript:<client>:<session>`, or any label) in `sources.<key>/` beside the
store: the hash of the text and which row holds which chunk. Ingesting again
compares chunks by content hash, so an edit writes only what changed. Missing
rows are not recreated by default, since decay or a merge may have removed them
on purpose. A run that stops half-way leaves the manifest `incomplete`, and the
next one continues. `Card` keeps one index memory per source, linked to its
chunks.

### Facts, diary, entities, automatic links

Facts are ordinary rows with `fact_subject` / `fact_predicate` / `fact_object`
metadata and a validity window. Asserting a new value for a single-valued
predicate supersedes the old row and closes its window, so `FactQuery` with
`AsOf` still finds it. Decay and reflection leave facts alone. Diary entries are
episodic rows under `diary:<agent>`. `WakeupPack` builds the block a session
starts with from pinned rows, the strongest knowledge and the last diary entry.

`internal/entities` finds names with patterns and a user-kept registry, no model.
`PlanAutolinks` proposes links between rows that share rare names. Plans (links,
topics, fact normalisation) carry a fingerprint of the store, and applying one to
a store that has changed since is refused unless forced.

### Session hooks: `hooks`, `spool`, `drain`

`ai-houkai-hook` must be fast and must never fail a session, so it only writes a
job file into the spool, one directory per store and collection. Whoever has the
store open files the jobs: `drain.Service` in the MCP and HTTP servers, the
maintenance tick, or `houkai spool drain`. At session end the hook starts
`spool drain --wait` detached. That command opens the store only after any server
has released its presence lock, because chromem-go reads the whole database at
open and would miss what the server wrote. Jobs carry idempotency keys, so filing
one twice is harmless; a job that keeps failing is set aside, not dropped. The
wake-up block is read from a snapshot file, never from the store.

### `internal/capabilities` — what a tool may do

`tool_capabilities.json` classes every tool as `read`, `write` or `maintenance`,
lists its HTTP routes and its profiles. The MCP gate, the HTTP middleware and the
MCP annotations all read it, so a new tool is refused in read-only mode by its
class and not by a list kept elsewhere. It is the same table as
`tool_capabilities` in `parity.json`, and a test compares the two.

### Embedder identity

`embedder.<key>.json` beside the store records which model wrote the vectors.
Recall and writes under another model are refused even when the width matches,
since the scores would be noise. `RebuildVectors` re-embeds every row, computing
all vectors before it writes any.

### `internal/tui` — interactive browser

Bubble Tea port of the Python Textual TUI. Split in two files on the same
boundary as Python's `tui/data.py` vs `tui/app.py`:

- `data.go` — pure view-models, no bubbletea import, fully unit-testable:
  `Row`, `View` (kind/title/rows/id8→Memory map), `DetailText`, and
  `Navigator`, a breadcrumb stack of views (`OpenRecent` resets the stack,
  `OpenSearch`/`OpenNeighbors` push, `Back` pops but never below the root).
- `app.go` — the `tea.Model`: `bubbles/table` list + `bubbles/viewport`
  detail pane side by side, `bubbles/textinput` search bar. Keys: `/`
  search, `n` neighbors, `b` back, `r` recent, `q` quit. Store calls are
  synchronous (embedding a search query blocks the UI briefly — same
  trade-off as the Python version).

### `internal/maintenance` — scheduled ticks

One synchronous entry point: `maintenance.Tick(ctx, store, store, cfg,
statePath, now)` runs a decay prune, (optionally) a reflection pass, and a
**TTL purge** (`store.PurgeExpired`, reached through an `expirable`
type-assertion so a bare `decay.Storable` fake need not implement it), then
persists `State` (last-run timestamps + totals, incl. `LastPurgeAt` /
`TotalPurged`) to a JSON state file. Jobs are gated on a schedule
(`DecayEvery` / `ReflectEvery` / `PurgeEvery`, seconds since the job's last
recorded run — mirroring Python's `MaintenanceScheduler`), and the
whole load→run→save cycle holds an exclusive **flock on `<state>.lock`** so a
daemon loop, a cron `houkai maintenance tick`, and the MCP `maintenance_tick`
tool can all target the same state file without double-running jobs. The
configured state path is a template: `maintenance.StatePathFor` derives the
per-store file `<stem>.<key><ext>` (key: first 12 hex of
`sha256(realpath(store) + "\n" + collection)`, identical to Python's
`state_path_for`), so tickers of different collections never suppress each
other's schedules and the lock file follows the state file. The CLI
drives it via `houkai maintenance` (`tick`/`run`/`start`/`stop`/`status`) and
`ai-houkai-mcp` wires the same config through `mcpserver.SetMaintenance`.

### `internal/mcpserver` — MCP surface

Wraps `mark3labs/mcp-go`. 55 tools:

```
remember        remember_many   recall          recall_pack     auto_context
get             edit            forget          list_recent     stats
metrics         ready           history         state_at        get_at
versions        link            unlink          neighbors       subgraph
find_path       find_conflicts  supersede       restore         merge
list_tags       rename_tag      merge_tags      delete_tag      trash
trash_list      trash_restore   trash_purge     purge_expired   undo
nuke            journal_tail    maintenance_tick                eval_recall
export          import          ingest          list_sources    forget_source
checkpoint      diary_write     diary_read      wakeup          spool_status
fact_assert     fact_retract    fact_query      fact_timeline
suggest_links   apply_links
```

Every handler converts inputs via `req.GetString/GetFloat/...`, calls the
corresponding `MemoryStore` method, and returns a JSON text result via
`jsonText`. `ConflictError` is unwrapped so callers see
`{stored: false, conflicts: [...]}` rather than an opaque error.

These 55 tools keep the tool names of the Python AI-Houkai, so MCP clients
written against either keep working. The list is *asserted* against
`parity.json` by `internal/parity` rather than maintained by hand. It covers
the `auto_context` tool, the
advanced `recall` / `recall_pack` parameters (`fusion=rrf`, diversity/MMR,
`dedup_threshold`, `min_cosine`, `touch`, `explain`, `recall_pack`
compression via `compress`/`compress_threshold`/`compress_min_group`), and the
recent additions — reranking (store-config `Reranker` func), TTL/expiry
(`ttl_seconds`/`expires_at`, `include_expired`, `purge_expired`), point-in-time
`history`/`state_at`/`get_at`, and `metrics` — are all implemented (see
`internal/memory/scoring.go`, `pack.go`, `autocontext.go`, `store.go`).
`maintenance_tick`'s `consolidate` is a tri-state string (`none|soft|hard`).
`export` / `import`
take a server-local file path — there's no streaming over MCP yet, and
binary payloads (the gzipped bytes) are kept off the JSON wire. `recall` /
`recall_pack` accept the `source` / `since` / `until` metadata filters
(`since`/`until` parsed through `internal/timeparse`, so they take epoch
seconds, an ISO date/datetime, or a relative span like `"7d"`), and
`maintenance_tick` accepts `frequency_weight` for recall reinforcement.

`remember` passes `importance` through as a pointer: a missing value is
`nil` = unset, so the store's `ImportanceFn` (enabled via
`default_importance = "auto"` or `AI_HOUKAI_AUTO_IMPORTANCE=1`) can
auto-score it, while an explicit value — **including `0`** — is honoured and
clamped to `[0, 1]`; the response echoes the resolved `importance`. The
default memory type is `semantic` (matching Python), and enum inputs are
validated in the store, so a typo like `mode="hybird"` comes back as a
descriptive error instead of silently degrading. `maintenance_tick` is
schedule-gated through `SetMaintenance` (see `internal/maintenance`). `maintenance_tick`'s reflection step uses the
summarizer spec injected at startup via `SetSummarizerSpec` (from the
`summarizer` config key).

### `internal/httpserver` — JSON HTTP/REST API

A standard-library front-end (`net/http` only — no router dependency) over the
same `MemoryStore`, for clients that cannot speak MCP. `Server.Handler()`
registers routes on a `http.ServeMux` using Go 1.22+ method+path patterns
(`GET /memories/{id}`), so a path that matches a row but not the verb yields
`405` and an unmatched path `404` for free. Each handler has the signature
`func(*http.Request) (status int, payload any, error)`; the `wrap` adapter
renders an `*httpError` with its status and any other error as a `500`, so a
single bad request never takes the server down. A middleware layer adds optional
bearer-token auth (every route except `/health` and `/ready`, compared with
`crypto/subtle.ConstantTimeCompare`), `panic`→`500` recovery, and a
buffering `captureWriter` that re-renders ServeMux's plain-text `404`/`405`
pages as the same `{"error": …}` JSON envelope. Bodies are capped at 4 MiB
and read in full **before** the store mutex is taken, so a client that stalls
mid-body cannot block every other request; the `http.Server` sets
`ReadHeaderTimeout` 10 s, `ReadTimeout` 60 s, `WriteTimeout` 10 min (it
covers handler time, and large imports/exports run long) and `IdleTimeout`
120 s.

Browser drive-by protection runs before auth, mirroring Python: any request
carrying an `Origin` header is refused with `403` (browsers add it to
cross-origin fetches and non-GET requests; API clients do not), and a
tokenless server refuses a `Host` that is not an IP literal, `localhost` or
`*.localhost` (`403`, DNS-rebinding protection). With a token configured any
`Host` is accepted.
`since`/`until` query and body values flow through `internal/timeparse`.

Exposed two ways, symmetric with the MCP server: `houkai serve` (reuses the
CLI-selected store, sets actor `"http"`) and the env-configured
`cmd/ai-houkai-serve` binary (`AI_HOUKAI_HTTP_{HOST,PORT,TOKEN}`). Binds
`127.0.0.1` by default. Driven in tests by a real `httptest.Server`.

### `internal/cli` — CLI front-end

`cobra` root + subcommands (about 60 leaves: 38 plain commands plus the
`journal {tail,show,undo,undo-last}`, `collections {list,create,delete,copy}`,
`install {claude-code,cursor,opencode}`,
`maintenance {tick,run,start,stop,status}`, `tags {list,rename,merge,delete}`
and `trash {put,list,restore,purge}` groups). The root's `PersistentPreRunE` is where the real work happens: it
resolves config, instantiates the embedder + backend + store (with
`Actor="cli"`, a qualified `EmbeddingModel` like
`openai:text-embedding-3-small` for the export header, and `ImportanceFn`
when `default_importance = "auto"`), and stuffs them into the command's
context via four typed keys (`storeKey`, `cfgKey`, `fmtKey`, `backendKey` —
the last giving `collections` access to the concrete `ChromemBackend`).
A command annotated `store: none` skips the store: `spool` and most of
`entities` only touch files. Subcommands pull them back out with `storeFromCtx` / `cfgFromCtx` /
`fmtFromCtx` / `backendFromCtx`. This keeps each command's `RunE` short and
free of construction boilerplate.

Output goes through `output.go`:
- `--format json` → encoder
- `--format tsv` → tab-separated
- `--format auto` → lipgloss-styled human output if stdout is a TTY, else TSV

### `internal/installer` — MCP client wiring

Three installers share the helpers in `common.go` (JSON load/merge/write,
binary resolution, the client-agnostic `MemoryGuide` instruction text):

- `ClaudeCodeInstaller` — merges an `mcpServers` entry into `~/.claude.json`
  (or `./.mcp.json` with `--project`), the two files Claude Code reads MCP
  servers from; it does not read them from `~/.claude/settings.json`. Because
  `~/.claude.json` also holds Claude Code's own state, this installer refuses
  to touch a file that does not parse. All installers write atomically (temp
  file + rename) and keep numbers and file mode as they found them.
- `CursorInstaller` — same `mcpServers` schema, but in `~/.cursor/mcp.json`
  (project: `.cursor/mcp.json`), default collection `cursor`. Also emits a
  `.cursor/rules/*.mdc` snippet (`CursorRuleSnippet`, `alwaysApply: true`).
- `OpenCodeInstaller` — OpenCode's own `mcp` schema (`type: "local"`,
  `command` *array*, `environment` map, `enabled` flag, top-level `$schema`)
  in `~/.config/opencode/opencode.json` (project: `opencode.json`), default
  collection `opencode`. Also emits an AGENTS.md snippet.

All merge rather than overwrite (existing keys and sibling servers are
preserved, as is what the user added to our own block, such as an API key in
its env). A file that is not plain JSON, comments included, is refused and
left as it is, and a symlinked one is written through the link. Each block
points at `ai-houkai-mcp` on PATH and sets `AI_HOUKAI_PATH` (the store this
CLI uses, as an absolute path) and `AI_HOUKAI_COLLECTION`. Verification
(`--verify`) checks that the block is there and that the program it names can
be run. Exposed as
`houkai install {claude-code|cursor|opencode}`; bare `houkai install` keeps
its historical Claude Code meaning.

## Config resolution

```
defaults → /etc/ai-houkai/config.toml
        → ~/.config/ai_houkai/config.toml
        → $AI_HOUKAI_CONFIG
        → AI_HOUKAI_* env vars
        → --store / --collection CLI flags
```

Implemented in [`internal/cli/config.go`](../internal/cli/config.go). Missing
files are silently skipped; a file that cannot be parsed is logged and skipped
(config should never break a working binary).

`default_importance` accepts a float or the literal string `"auto"` via a
custom `toml.Unmarshaler` (`ImportanceDefault{Value, Auto}`); `"auto"`
switches the store to the heuristic scorer. `summarizer` holds the
reflection summarizer spec (env override: `AI_HOUKAI_SUMMARIZER`). Note the
`summarizer` key is flat here, unlike Python's `[maintenance.reflect].summarizer`
table. There is a `[maintenance]` section (`interval_secs`, `decay_every_secs`,
`reflect_every_secs`, `purge_every_secs`, `trash_ttl_days`, `reflect`,
`consolidate`, `state_path`/`pid_path`/`log_path`) with a `[maintenance.decay]`
sub-table (`decay_rate`, `min_score`, `protect_types`, `frequency_weight`) that
`houkai prune`, `stats --health`, and the `maintenance` command group read.
The default state and pid paths are per store and collection.

The same resolver is used by `houkai`, `ai-houkai-mcp` and `ai-houkai-serve`,
and all three build their store config through `cli.StoreConfig`, so they see
identical settings and stamp the same embedding-model label into archives.


## Packaging

### Debian / Ubuntu

`scripts/build-deb.sh` produces a `.deb` per arch:

- Binaries → `/usr/bin/{ai-houkai-mcp, ai-houkai-serve, ai-houkai-hook, houkai}`
- Default config → `/etc/ai-houkai/config.toml` (marked as a **conffile** so
  upgrades preserve user edits)
- systemd user unit → `/usr/lib/systemd/user/ai-houkai-serve.service` (not
  enabled by default; for users who want the HTTP API in the background). The
  MCP server has no unit: it speaks over stdio to the client that starts it
- `postinst` runs `ollama pull all-minilm` when `ollama` is on `PATH`, and
  otherwise prints a hint to install it or switch to OpenAI

No declared `Depends:` — the binary is statically linked Go and Ollama is
installed out-of-band (it isn't a Debian-archive package). See the `postinst`
script for the runtime guidance.

Version policy: `git describe --tags --always --dirty` is mapped to a
dpkg-friendly form by replacing `-` with `~` (so `0.3.4-dirty` →
`0.3.4~dirty`, which sorts *before* `0.3.4`). The `~` is backslash-escaped in
the `${var//-/\~}` replacement to suppress bash's tilde expansion.

### macOS

`scripts/build-macos.sh` produces a `.tar.gz` per arch, intended for manual
install or Homebrew tap distribution:

- Cross-compiles from any host via the same `build.sh` (CGO disabled, so no
  Xcode / osxcross toolchain is required).
- Apple Silicon → `..._darwin_arm64.tar.gz`; Intel → `..._darwin_x86_64.tar.gz`
  (Homebrew naming, despite Go's `GOARCH=amd64`).
- Layout inside the archive: `bin/{ai-houkai-mcp, ai-houkai-serve, ai-houkai-hook, houkai}`,
  `share/ai-houkai/config.toml.example`, `README.txt`.
- A sibling `.sha256` file is emitted next to each tarball so Homebrew
  formulae can reference the hash without recomputing it.
- **No code signing / notarisation.** Users downloading via a browser hit
  Gatekeeper's quarantine bit; the bundled `README.txt` instructs them to
  `xattr -d com.apple.quarantine` after install. Adding `codesign` /
  `notarytool` is a future improvement when an Apple Developer ID is
  available.
- The original Linux `~` version-quoting trick is **not** needed here: tar
  filenames don't care about `~` or `-`.

## Request efficiency

Embedder and model requests cost money and a round trip; a backend call costs a
lock, a generation check and, for a write, a stamp that makes other processes
reload. So an operation on N rows must not make N of either.

| Rule | Where |
|---|---|
| Texts go to the embedder in batches of 128 | `RememberMany`, ingest, import, `rebuild-vectors`, fact normalisation; `houkai ingest` also shares requests between small files |
| A refused text is found by halving its batch | import: one bad row costs a few requests, not one per row |
| The vectors of the last 256 distinct queries are kept in memory | `recall`, `recall_pack`, `auto_context`, `eval_recall`; dropped by `rebuild-vectors`, never written to disk |
| A stored vector is used instead of embedding its text again | conflict check of one memory |
| Several metadata changes are one write | access times, tags, links, chunk positions, supersedes |
| A graph walk reads level by level, or everything once | `Neighbors`, `Subgraph`, expansion in `Recall` |

`internal/memory/efficiency_test.go` gives each operation a budget of requests
and backend calls and fails when it is exceeded. It also prints the costs and
times over a store of any size:

```bash
EFFICIENCY_ROWS=2000 go test ./internal/memory ./internal/cli -v \
    -run 'TestOperationCost|TestIngestingManySmallFiles' | grep ^ROW
```

The columns are requests, texts, reads, scans, writes and milliseconds. Before
these rules and after them, 2000 memories, 64-dimension vectors, embedder on
loopback (so a hosted one gains far more time than shown):

| Operation | Embedder requests | Backend calls | Time, ms |
|---|---|---|---|
| recall 10 | 1 → 1 | 11 → 2 | 3.6 → 2.2 |
| same question 5 times | 5 → 1 | 55 → 10 | 14.7 → 9.6 |
| recall with linked rows | 1 → 1 | 26 → 3 | 3.0 → 2.5 |
| conflicts of one memory | 1 → 0 | 2 → 2 | 1.2 → 0.9 |
| checkpoint: 10 items and a diary entry | 2 → 1 | 22 → 12 | 19.8 → 12.8 |
| import 300 rows without vectors | 300 → 3 | 600 → 4 | 148.7 → 60.2 |
| purge 100 expired | 0 → 0 | 301 → 4 | 134.1 → 17.4 |
| decay prunes 100 | 0 → 0 | 301 → 4 | 845.2 → 30.4 |
| rename a tag on 100 | 0 → 0 | 101 → 2 | 30.7 → 21.5 |
| neighbours, 2 hops both ways | 0 → 0 | 33 → 2 | 97.5 → 8.5 |
| subgraph of 21 | 0 → 0 | 21 → 3 | 0.5 → 0.1 |
| new paragraph atop a 100-chunk file | 1 → 1 | 102 → 3 | 36.6 → 28.4 |
| restate 40 facts | 40 → 1 | 201 → 201 | 96.3 → 75.2 |
| apply 100 suggested links | 0 → 0 | 301 → 2 | 32.7 → 23.1 |
| re-assert 50 known texts | 0 → 0 | 100 → 2 | 41.9 → 5.6 |
| ingest 201 files, first time | 202 → 4 | | |

## Testing strategy

124 test files / 1089 test functions across 32 packages, all offline
(`go test ./...` needs no network and no Ollama). The highlights below are a
guide to where each concern is covered, not an inventory — `ls
internal/*/*_test.go` is the inventory:

- `memory/store_test.go` — Remember→Recall→Supersede→Restore round-trips
  against a real chromem-go store in a tmpdir, using `stubEmbedder` (FNV
  hash → deterministic L2-normalised vector)
- `memory/bm25_test.go`, `memory/hybrid_test.go` — scoring known-answers
- `memory/conflict_test.go` — negation/duplicate cases
- `memory/links_test.go` — graph ops
- `memory/export_import_test.go` — `.ahkai` round-trip, conflict policies
- `memory/pack_test.go` — token budgets, truncation, rank-order
  preservation, custom token counters
- `memory/importance_test.go` — scoring tiers, modifiers, clamping, store
  wiring
- `ingest/ingest_test.go` — chunking: headings, sentence re-packing, CRLF,
  min-chars filtering
- `reflect/engine_test.go` — cluster boundaries;
  `reflect/summarizers_test.go` — spec parsing, all three providers against
  `httptest` servers, fallback-on-error/empty
- `decay/engine_test.go` — protected types, thresholds
- `vector/chromem_test.go` — backend round-trip + collection management
- `installer/*_test.go` — merge-don't-overwrite for all three clients, plus
  `common_test.go` over the shared block-merge / registration-check helpers
  the three now delegate to, and the one-guide check that keeps their
  instruction snippets from drifting apart again
- `parity/parity_test.go` — the MCP and HTTP surface against `parity.json`;
  its `docs_test.go` neighbour holds the line above to what is on disk (it
  had drifted to a third of the real figures) and holds the prose counts of
  tools and routes in `README.md` and `docs/DESIGN.md` to the same manifest
- `tui/data_test.go` — view-models and Navigator stack (no terminal needed)
- `cli/install_test.go` — each client through the one shared `install` body:
  config key, block schema, `--settings` beating `--project`, idempotence,
  and the per-client snippet flags
- `cli/config_test.go` — resolution-order precedence, `"auto"` importance,
  summarizer env override
- `embed/openai_test.go`, `embed/ollama_test.go` — request/response shapes

`e2e/` is separate (build tag `e2e`, run by `make e2e`). It drives the four
release binaries as processes in two containers without network, on a read-only
root and as an unprivileged user:

- **static** is `FROM scratch` with a deterministic stand-in for Ollama's
  `/api/embed`. It proves the binaries need nothing from the system.
- **model** holds Alpine's `ollama` package and `all-minilm`, the default model.
  The same suite runs on real embeddings, plus `model_test.go`, which asks in
  words the memories do not contain. The model files are fetched while building,
  by content hash, so neither the network nor a moved tag can change a result.

## Design decisions

The implementation started from a feasibility study of porting the Python
AI-Houkai. Everything except two pieces is plain logic that translates
directly (decay, reflection, BM25, hybrid scoring, conflict detection,
linking, installers). The two that do not are the vector store and the
embedding model, and the choices made for them shape the rest.

| Decision | Chosen | Considered and rejected | Why |
|---|---|---|---|
| Vector store | `chromem-go`: pure Go, in-process, file-backed, exact cosine search | `sqlite-vec` (needs CGO); embedded Qdrant (Rust FFI); `bbolt` with a hand-written HNSW; an external vector server | At the working scale of an agent memory (hundreds to low thousands of entries) exact search is sub-millisecond, and nothing else keeps the binary static. The store sits behind `vector.Backend`, so it can be swapped without touching `internal/memory` |
| Embeddings | HTTP only: Ollama (default), OpenAI, DigitalOcean Serverless Inference | ONNX Runtime with a MiniLM export (CGO plus a shared library); llama.cpp bindings (CGO); pure-Go transformer inference (no mature option) | A bundled model would have cost the single-static-binary goal. The price is that an embedding service must be reachable, and that vectors are not comparable with a store written by a different model |
| MCP SDK | `mark3labs/mcp-go` | `modelcontextprotocol/go-sdk` | Maturity at the time of writing. Tool registration is confined to `internal/mcpserver`, so a later switch is local |
| Migration from the Python store | The portable `.ahkai` export/import format, with `houkai import --regenerate-vectors` | A `houkai migrate --from-chroma` command reading ChromaDB's files directly | The archive format is simpler, works in both directions, and re-embedding is required anyway because the vector spaces differ |
| Installers | `houkai install <client>` subcommands | A third `ai-houkai-install` binary | One fewer artifact to ship |
| Packaging | Debian `.deb` (conffile and systemd user unit) and macOS tarballs, built by `scripts/` | GoReleaser | No Windows builds are produced |
| Remote transports | MCP over stdio, plus a separate JSON HTTP/REST API (`ai-houkai-serve` / `houkai serve`) | MCP over HTTP | The REST API covers non-MCP clients without changing the MCP transport |

The remote surface is declared in [`parity.json`](../parity.json): the MCP tool
list, the HTTP routes and the recall knobs. `internal/parity` asserts the
servers against it, so a tool or route added without updating the manifest
fails the build. The same manifest format is used by the Python project,
which is how the two stay wire-compatible while living in separate
repositories; a surface change intended for both is made to both manifests.

## Non-goals

- **No LLM inference inside the binary.** Embeddings, and the optional
  summaries, topics and cards, go over HTTP. Adding
  generation would mean dragging in an inference runtime, which contradicts
  goal #1.
- **No multi-user / multi-tenant store.** Single user per data directory.
  Use the `collection` knob to namespace within one user.
- **No binary compatibility with the Python store.** Use the portable
  `.ahkai` export/import bridge — the same gzipped-JSONL format in both
  projects.

## Known rough edges

- Links are stored on their source only, so `MemoryStore.Neighbors` with
  `direction in {in, both}` reads the whole collection once per walk. A
  reverse-link index would avoid that.
- `Recall` writes the access time of the memories it returns. It is one backend
  call, but still one document file per hit; `RecallOpts.NoTouch` / the
  `touch=false` MCP/HTTP param skips it.
- A bulk removal or a repeated batch reads the collection once where a single
  one uses a metadata filter: cheaper from two rows up, but it copies every row.
- `ChromemBackend.All()` relies on the zero-vector trick — see the
  `internal/vector` section above. If chromem-go ever changes its behaviour,
  this is the first thing to break.
- The maintenance daemon is exposed via the `houkai maintenance` command
  group (`tick` for a one-shot cron pass, `run` for a foreground loop, and
  `start`/`stop`/`status` for a detached daemon that persists a small JSON
  state file). The daemon holds a lock on its pid file; only a held lock counts
  as running, so a stale pid is never signalled. It can also be embedded via `maintenance.Tick`.

## Adding a new MCP tool

1. Add a method on `MemoryStore` (in `internal/memory/store.go`).
2. Add an `add<Name>` function in `internal/mcpserver/server.go` mirroring
   the existing tool wrappers.
3. Register the call inside `New()`.
4. Add the matching HTTP route in `internal/httpserver`.
5. Add the tool and the route to `parity.json` (lists stay sorted);
   `internal/parity` fails until they are there, and until the tool and route
   counts quoted in `README.md` and this file agree.
6. Class the tool in `internal/capabilities/tool_capabilities.json` and in
   `parity.json`.
7. Add a matching `houkai` subcommand in `internal/cli/commands.go` and wire
   it into `root.go`.

The split between CLI, MCP and HTTP is deliberately minimal — they are
surfaces over the exact same store, and divergence between them is what the
manifest exists to prevent.

---

## Usage reference

### Why Go?

The Python [AI-Houkai](https://github.com/nexusriot/AI-Houkai) is the original
implementation. This one exists to:

- **Ship a single static binary.** No `pip`, no venv, no ChromaDB native
  install — just `apt install ./ai-houkai_*.deb` and you're done.
- **Reduce footprint.** ~9–10 MB per binary vs. ~hundreds of MB of Python +
  PyTorch dependencies pulled in by `sentence-transformers`.
- **Run on small boxes.** Targets amd64 and arm64 (Raspberry Pi, uConsole,
  cheap VPS) without compiler toolchains.

Embeddings are delegated to a local **Ollama** instance, **OpenAI**, or
**DigitalOcean Serverless Inference** — the Go binary itself does no model
inference.

### Installation

#### Install (macOS — Apple Silicon or Intel)

Cross-compile produces a self-contained `.tar.gz` per arch. Both Apple
Silicon (M1/M2/M3/M4) and Intel are supported:

```bash
make macos-arm64                        # Apple Silicon (M-chips)
make macos-amd64                        # Intel
make macos                              # both

# install (on the Mac)
tar -xzf ai-houkai_*_darwin_arm64.tar.gz
cd ai-houkai_*_darwin_arm64
sudo install -m 0755 bin/* /usr/local/bin/

# if the tarball was downloaded via a browser, strip Gatekeeper quarantine:
xattr -d com.apple.quarantine /usr/local/bin/ai-houkai-mcp \
    /usr/local/bin/ai-houkai-serve /usr/local/bin/ai-houkai-hook \
    /usr/local/bin/houkai

# embedding model + register with Claude Code
brew install ollama && ollama pull all-minilm
houkai install
```

The archive includes the binaries, a sample config under
`share/ai-houkai/config.toml.example`, and a `README.txt` with the same
steps. A `.sha256` file is emitted alongside each tarball for Homebrew
formula authoring.

#### Manual registration

If you'd rather not run the installer (sandboxed environment, you want to
review the change first, or you're managing your config in dotfiles),
add the block below to `~/.claude.json` by hand (Claude Code does not read
`mcpServers` from `~/.claude/settings.json`). Merge it with any
existing `mcpServers` object — don't overwrite it.

```json
{
  "mcpServers": {
    "ai-houkai": {
      "command": "ai-houkai-mcp",
      "args": [],
      "env": {
        "AI_HOUKAI_PATH": "/home/YOU/.ai_houkai/.chroma",
        "AI_HOUKAI_COLLECTION": "ai_houkai"
      }
    }
  }
}
```

Notes:

- `command` must resolve on `PATH` from Claude Code's environment. If
  `ai-houkai-mcp` isn't on the default `PATH` (e.g. you installed via
  `make install-user` to `~/.local/bin`), use an absolute path:
  `"command": "/home/YOU/.local/bin/ai-houkai-mcp"`.
- `AI_HOUKAI_PATH` is the store directory itself (built-in default
  `~/.ai_houkai/.chroma`). The journal, backups and maintenance state are
  written beside it, in its parent directory. `AI_HOUKAI_COLLECTION` is the chromem-go collection
  name — keep `ai_houkai` unless you want multiple isolated stores.
- For per-project memory, put the same block in `./.mcp.json` in the project
  root with a project-local `AI_HOUKAI_PATH` (e.g. `"$PWD/.ai_houkai/.chroma"`
  resolved to absolute) and a distinct collection. A leading `~/` in
  `AI_HOUKAI_PATH` or `store_path` is expanded.
- Extra env vars (`AI_HOUKAI_EMBED_PROVIDER`, `AI_HOUKAI_OLLAMA_URL`,
  `AI_HOUKAI_OLLAMA_MODEL`, `AI_HOUKAI_DO_MODEL`, `OPENAI_API_KEY`,
  `DIGITALOCEAN_TOKEN`, `AI_HOUKAI_CONFIG`,
  `AI_HOUKAI_AUTO_IMPORTANCE`, `AI_HOUKAI_SUMMARIZER`) can be
  added to the same `env` map if you want to override the resolved config
  per-MCP-instance. See [configuration](#configuration) for the full
  list.
- Restart Claude Code (or run `/mcp` and re-add the server) for it to pick
  up the change. To verify the binary works in isolation, run
  `echo '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | ai-houkai-mcp`
  — you should see the 55 tool definitions on stdout.

To print the exact block the installer would write without touching any
file, run `houkai install --print`.

### CLI overview

`houkai --help` lists all subcommands:

```
remember <text>        Store a new memory (--auto-importance to score heuristically)
recall <query>         Semantic / hybrid search
pack <query>           Token-budgeted context block ready to inject into a prompt
auto-context <task>    Context block gathered by searching from several angles
wakeup                 The context a new session starts with
ingest [files...]      File documents and transcripts; again after an edit = update
sources list/forget    Ingested documents and transcripts
fact assert/retract/query/timeline/normalize
                       Structured facts with a history
diary write/read       An agent's own log
entities show/add/alias/block/backfill
                       Names used to filter, rank and link memories
links suggest/apply/prune-auto
                       Link memories that share names
topics propose/apply   One topic tag per memory
spool status/drain/retry-failed
                       The queue client hooks write to
list                   Browse recent memories
tui                    Interactive Bubble Tea browser (search, detail, link walking)
show <id>              Full record (8-char prefix OK)
edit <id>              Open in $EDITOR
forget <id>            Delete
tag / bump             Edit tags / importance
link / unlink          Build the knowledge graph
neighbors / graph      Traverse the graph
conflicts              Detect contradictions/duplicates
supersede / restore    Soft-delete + revive
prune                  Decay-based pruning (dry-run by default)
purge                  Delete TTL-expired memories (dry-run by default; --apply)
reflect                Cluster episodics into semantic memories (--summarizer provider:model)
collections            List / create / delete / copy store namespaces
export / import        Portable .ahkai round-trip (gzipped JSONL)
info <file>            Inspect an .ahkai header without touching the store
journal tail/show/undo/undo-last
                       Browse and reverse audit-journal entries
history / versions     Journaled timeline / past text states of one memory
state-at / get-at      Reconstruct the store, or one memory, at a past time
merge                  Fold one memory into another
path                   Shortest link path between two memories
tags list/rename/merge/delete
                       Curate tags across the collection
trash put/list/restore/purge
                       Soft-deleted memories (recoverable)
maintenance tick/run/start/stop/status
                       Scheduled decay + reflection + purge
eval <goldset.jsonl>   Score retrieval quality against a gold set
metrics                Runtime op counters and recall latency
nuke                   Delete every memory in the collection (guarded)
backup                 Snapshot the chromem-go directory
rebuild-vectors        Re-embed everything, e.g. after changing the model
stats                  Aggregate counters (--health for a decay/link/recall report)
doctor                 Diagnose store/embedder/config health (--json); non-zero exit on failure;
                       --audit reports on how well the memories are organised
config                 Show resolved config + search order
serve                  JSON HTTP/REST API over the store (optional bearer auth; /health + /ready probes)
install                Register MCP server (claude-code | cursor | opencode)
completion             Shell completion script
```

All commands accept `--store`, `--collection`, and `--format auto|json|tsv`.
Exceptions: `pack` and `auto-context` control their own output via
`-f`/`--output text|json` and ignore the global `--format`; `graph` has its own
`--format ascii|dot|json` (default `ascii`), and `ingest` its own
`--format auto|markdown|transcript`, which names the input.

#### Context packing

```bash
# assemble the most relevant memories into a ~800-token block
houkai pack "deploy process"

# tighter budget, no header, JSON metadata
houkai pack "testing rules" -b 300 --header "" -f json

houkai pack "deploy" --context 1       # with the chunks around each ingested hit
houkai pack "deploy" --fence           # marked as data, for a prompt
houkai pack "outage" --entity Packeta  # only what mentions this name
```

`pack` ranks with hybrid scoring, then greedily packs results until the token
budget (~4 chars/token estimate) is reached. The block goes to stdout (pipe it
into a prompt); a `[N memories · used/budget tokens]` summary goes to stderr.
The same feature is exposed to agents as the `recall_pack` MCP tool.

#### Bulk ingestion

```bash
# chunk markdown notes into memories (headings stay glued to their paragraph)
houkai ingest notes.md --type semantic -g ops --auto-importance --yes

# run it again after editing: only what changed is written, the rest keeps its
# id, links and history. Stale chunks go to the trash (--on-stale)
houkai ingest notes.md --yes

# agent transcripts and chat exports are recognised by content
houkai ingest ~/.claude/projects/*/*.jsonl --classify --yes

houkai sources list
houkai sources forget file:/path/notes.md --apply

# preview the chunk plan without writing
houkai ingest notes.md --dry-run

# from stdin
xclip -o | houkai ingest --yes
```

Ingesting used to write untracked rows under `ingest:<file>`. To replace them,
run `houkai ingest notes.md --adopt-legacy ingest:notes.md --yes` once. Passing
`--source LABEL` still writes untracked rows.

#### Facts

```bash
houkai fact assert "api gateway" owned_by platform-team --from 2026-03-01
houkai fact assert "api gateway" owned_by infra-team     # ends the previous one
houkai fact query "api gateway"                          # now
houkai fact query "api gateway" --as-of 2026-04-01       # then
houkai fact timeline "api gateway"
houkai fact retract "api gateway" owned_by
houkai fact normalize plan --out facts.json              # unify predicate spelling
```

A new value for a predicate that holds one value at a time ends the old one. A
fact cannot be inserted before one already recorded. Closed facts are superseded
rows, so `houkai export` needs `--include-superseded` to carry them.
`~/.config/ai_houkai/fact_predicates.json` adds or overrides predicates:
`{"reports_to": {"single_valued": true}}`.

#### Entities, automatic links and topics

```bash
houkai entities backfill --apply    # names in stored memories (auto_entities for new ones)
houkai entities add Packeta         # always recognise it
houkai entities alias pkt Packeta
houkai recall "outage" --entity Packeta

houkai links suggest --out links.json      # write a plan, read it, apply it
houkai links apply links.json
houkai links prune-auto --apply            # drop applied links whose names are gone

houkai topics propose --llm ollama:llama3.1 --out topics.json
houkai topics apply topics.json
```

A plan is refused if the store changed since it was written; make it again, or
pass `--force`. A model that is not on this machine or a private address needs
`--accept-external-llm`.

#### Session hooks (Claude Code)

Hooks save and offer memory without the agent having to remember to. They are
opt-in:

```bash
houkai install --hooks
houkai install --remove-hooks
```

| Moment | Effect |
| --- | --- |
| Every 15 of your messages, before compaction, at session end | A checkpoint in the diary: project, session, your latest requests |
| Session start | A short block with your identity (`~/.ai_houkai/identity.md`), standing instructions, strongest knowledge and the last session |

The hook only leaves a file in a queue (`~/.ai_houkai/spool`). A running MCP or
HTTP server, the maintenance tick or `houkai spool drain` files it. A failing
hook never interrupts the session; it writes to `~/.ai_houkai/hooks.log`.
`ingest_transcript = true` under `[hooks]` also stores the conversation itself.
Known credential shapes are redacted first, but that is pattern matching, not a
guarantee.

#### Read-only mode and tool profiles

`AI_HOUKAI_READ_ONLY=1` (or `--read-only` on `houkai serve` and `ai-houkai-mcp`)
hides and refuses everything that changes the store; recall stops recording
access too. `AI_HOUKAI_MCP_PROFILE` (or `ai-houkai-mcp --profile`) limits what an
MCP client is shown: `standard` leaves out administration such as `nuke`, `undo`,
export and import; `core` offers 13 everyday operations with their everyday
parameters, at about a third of the prompt size of `full`.

#### Auto-importance

`remember`/`ingest` can score importance heuristically (standing instructions
≈0.9, decisions ≈0.75, completions ≈0.6, hedges ≈0.35) instead of a flat
default:

```bash
houkai remember "Never push directly to main" --auto-importance
```

or set `default_importance = "auto"` in `config.toml`
(`AI_HOUKAI_AUTO_IMPORTANCE=1` does the same for the MCP server).

#### LLM summarizers for reflection

`reflect` condenses clusters with an extractive summarizer by default; an LLM
can write the summary instead:

```bash
houkai reflect --summarizer ollama:llama3.1 --apply
houkai reflect --summarizer anthropic:claude-haiku-4-5
```

or set `summarizer = "ollama:llama3.1"` in `config.toml`
(env: `AI_HOUKAI_SUMMARIZER`). LLM failures fall back to the extractive
summarizer, so unattended maintenance never crashes. `openai:` uses
`OPENAI_API_KEY`, `anthropic:` uses `ANTHROPIC_API_KEY`, `ollama:` honors
`OLLAMA_BASE_URL`.

#### Collections

```bash
houkai collections list
houkai collections create scratch
houkai collections copy ai_houkai scratch   # embeddings copied, no re-embed
houkai collections delete scratch --yes
```

#### Other MCP clients

```bash
houkai install cursor             # ~/.cursor/mcp.json (collection "cursor")
houkai install cursor --project   # ./.cursor/mcp.json
houkai install cursor --rule      # print a .cursor/rules/*.mdc snippet

houkai install opencode           # ~/.config/opencode/opencode.json
houkai install opencode --agents  # print an AGENTS.md snippet

houkai install <client> --verify  # smoke-test binary + registration
```

---

### CLI cookbook

#### Capturing memories

```bash
# simplest — defaults to type=semantic, importance=0.5 (default_type in config.toml)
houkai remember "Vlad prefers tabs over spaces in Go"

# tagged + higher importance
houkai remember "deploy script lives at ops/deploy.sh" \
    -g devops -g infra -i 0.8 --type procedural

# from stdin (so you can pipe long content)
git log -1 --format=%B | houkai remember -g commit --source git

# with provenance
houkai remember "user said the spinner blocks the UI" \
    --source slack --type feedback -i 0.9
```

#### Searching

```bash
# semantic recall — top 5 by default
houkai recall "how to deploy"

# narrow to a tag, raise the limit
houkai recall "rate limit" -k 20 --tag api

# hybrid mode (cosine + BM25 + recency + importance)
houkai recall "auth bug" --mode hybrid

# JSON output for piping into jq
houkai --format json recall "deploy" -k 3 | jq '.[].text'

# only high-importance memories
houkai recall "decisions" --min-importance 0.7

# filter by provenance and a creation-time window
# (--since/--until take an ISO date, an epoch, or a relative span like "7d")
houkai recall "auth" --source git --since 7d
houkai recall "decision" --since 2026-01-01 --until 2026-03-31
houkai pack  "deploy" --source runbook --since 30d --budget 500
```

#### Browsing and inspecting

```bash
# 20 most recent
houkai list

# filter by type + tag, include soft-deleted
houkai list --type semantic --tag api --include-superseded --limit 50

# full record (8-char prefix is enough if unambiguous)
houkai show a1b2c3d4

# pretty-print via fzf for interactive picking
houkai --format tsv list --limit 200 | fzf | cut -f1 | xargs houkai show
```

#### Editing in place

```bash
# launches $EDITOR with the memory text; saves + re-embeds on exit
houkai edit a1b2c3d4

# add/remove tags without re-embedding
houkai tag a1b2c3d4 --add backend,critical --remove draft

# set importance (=0.9 absolute, +0.2 / -0.1 relative)
houkai bump a1b2c3d4 =0.9
```

#### The knowledge graph

```bash
# link two memories with a typed relation
houkai link a1b2c3d4 e5f6g7h8 --rel refines

# walk 2 hops outwards
houkai neighbors a1b2c3d4 --depth 2 --direction out

# only follow one relation type
houkai neighbors a1b2c3d4 --rel derived_from

# dump the subgraph as JSON for visualisation
houkai graph a1b2c3d4 e5f6g7h8 --depth 2 --format json > graph.json

# remove a specific link (or all links if --rel omitted)
houkai unlink a1b2c3d4 e5f6g7h8 --rel related
```

Relation vocabulary: `supersedes`, `refines`, `derived_from`, `example_of`,
`contradicts`, `related`.

#### Conflicts and supersession

```bash
# scan the whole store for contradictions/duplicates
houkai conflicts --threshold 0.85

# check a specific memory
houkai conflicts a1b2c3d4

# replace one memory with another (soft-delete; reversible)
houkai supersede a1b2c3d4 e5f6g7h8

# bring a superseded memory back
houkai restore a1b2c3d4
```

#### Maintenance — pruning and reflection

```bash
# dry-run: show what decay would remove
houkai prune

# actually delete
houkai prune --apply

# tune the decay
houkai prune --decay-rate 0.05 --min-score 0.02 --apply

# reinforcement: let frequently-recalled memories resist decay (0 = off).
# score = importance × exp(−λ·days) × (1 + frequency_weight × ln(1 + access_count))
houkai prune --frequency-weight 0.2

# cluster episodic memories into semantic summaries (dry-run)
houkai reflect

# create the summaries for real
houkai reflect --apply

# create summaries AND retire the source episodics
#   soft = supersede + link them, hard = delete them
houkai reflect --apply --consolidate hard

# tighter clustering
houkai reflect --threshold 0.85 --min-cluster-size 3 --apply
```

#### Backup, export, import

Export uses the portable **`.ahkai`** format — gzipped JSONL with a header
line (format/version/source/options) followed by one memory per line.
Embeddings are included by default so an import can reuse them without
re-running the model. Format is wire-compatible with the Python version.

```bash
# binary snapshot of the chromem-go directory
houkai backup
# → <parent of the store>/backups/20260524T120415/
#   (~/.ai_houkai/backups/ with the default store path)

# everything (memories + vectors) → portable archive
houkai export dump.ahkai

# filter and shrink — omit embeddings for a smaller file
houkai export dump.ahkai --type episodic --tag project --no-vectors

# peek at an archive header without touching the store
houkai info dump.ahkai

# import — default policy skips id collisions
houkai import dump.ahkai --yes

# other conflict policies: overwrite | rename | error
houkai import dump.ahkai --on-conflict overwrite --yes

# re-embed text on import (required if the export's embedding model differs;
# the label is provider:model, e.g. ollama:nomic-embed-text)
houkai import dump.ahkai --regenerate-vectors --yes

# preview without writing anything
houkai import dump.ahkai --dry-run
```

#### Audit journal

Every mutation (`remember`, `forget`, `edit`, `supersede`, `restore`, `link`,
`unlink`, `import`, `export`, `undo`, `nuke`) is appended to an append-only JSONL
file next to the store (`journal.log`, rotated and gzipped at 64 MB, 90-day
retention by default). There is no `reflect`/`decay` op — reflection and
decay surface as ordinary `remember`/`forget`/`link` entries attributed to
their actor. Entries carry the actor (`cli` / `mcp` / `http` / `reflection` /
`decay` / `curation` / `trash` / `purge` / `import` / `lib`) plus `before`/`after` snapshots where applicable.
The `http` actor is set by the serve commands; `restore` is an op, not an
actor.

Each entry carries a `scope` derived from the canonical absolute store path
and collection. Journal commands, history, replay and undo only use matching
entries, including archives. Legacy entries without a scope remain on disk
but require explicit recovery through an unscoped `memory.NewJournal` reader;
their collection cannot be inferred safely. Moving the store path likewise
changes the scope used for history.

```bash
# tail recent entries (newest first)
houkai journal tail
houkai journal tail -n 50 --op supersede --actor reflection
houkai journal tail --all          # include rotated archives

# pretty-print one entry by timestamp (copy the ts= value from `tail`)
houkai journal show 1748284800.123456

# reverse a single operation
#   undoable ops: remember | forget | edit | supersede | restore | link | unlink
#   the timestamp selects the closest entry; undoing a supersede is refused
#   if the memory was superseded again since
houkai journal undo 1748284800.123456 --yes
```

#### Stats and config introspection

```bash
# counts, by-type breakdown, top tags, avg importance
houkai stats

# see what config the binary actually resolved (and from where)
houkai config
```

#### HTTP / REST API

For web apps, shell scripts, n8n flows or any non-MCP agent, `houkai serve`
(or the env-configured `ai-houkai-serve` binary) exposes the same store over a
small JSON HTTP API. It uses only the Go standard library — no extra runtime
dependency beyond the core memory layer.

```bash
houkai serve --port 8077                 # uses the --store / --collection in effect
# or, env-driven standalone binary (symmetric with ai-houkai-mcp):
AI_HOUKAI_HTTP_PORT=8077 ai-houkai-serve
```

Endpoints (all JSON in / JSON out):

| Method & path                                          | Purpose                                          |
| ------------------------------------------------------ | ------------------------------------------------ |
| `GET /health`                                          | liveness + memory count (always open)            |
| `GET /ready`                                           | readiness — backend + embedder probe, 200/503 (always open; minimal body, cached ~5s) |
| `GET /stats`                                           | store statistics                                 |
| `GET /memories?limit=&include_superseded=`             | recent memories                                  |
| `POST /memories`                                       | store a memory (`remember`) → 201, or 409        |
| `POST /memories/batch`                                 | bulk store (`remember_many`) → 201               |
| `GET /memories/{id}`                                   | fetch one                                        |
| `PATCH /memories/{id}`                                 | edit fields in place (journaled)                 |
| `DELETE /memories/{id}`                                | forget one                                       |
| `GET /memories/{id}/neighbors?rel=&direction=&depth=`  | linked memories                                  |
| `GET\|POST /recall`                                    | search — supports `source`, `since`, `until`     |
| `POST /recall_pack`                                    | token-budgeted context block                     |
| `POST /links` · `POST /unlink`                         | manage the link graph                            |
| `POST /supersede` · `POST /restore` · `POST /conflicts` · `POST /merge` | curation                        |
| `POST /auto_context`                                   | context block from a task description            |
| `POST /subgraph` · `POST /find_path`                   | graph traversal                                  |
| `GET /memories/{id}/history` · `/at` · `/versions`     | journaled timeline, point-in-time, text versions |
| `GET /state_at` · `GET /journal` · `POST /undo`        | point-in-time store, journal tail, undo          |
| `GET /tags` · `POST /tags/rename` · `POST /tags/merge` · `DELETE /tags/{tag}` | tag curation              |
| `GET\|POST /trash` · `POST /trash/restore` · `POST /trash/purge` | recoverable deletes                   |
| `POST /purge_expired` · `POST /nuke`                   | TTL purge; guarded wipe of the collection        |
| `POST /export` · `POST /import`                        | `.ahkai` archives at server-side paths           |
| `GET\|POST /facts` · `POST /facts/retract` · `GET /facts/timeline` | structured facts                    |
| `GET\|POST /diary` · `GET /wakeup` · `POST /checkpoint` · `GET /spool` | session memory and the hook queue  |
| `POST /ingest` · `GET /sources` · `POST /sources/forget` | tracked documents                              |
| `POST /links/suggest` · `POST /links/apply`            | links between memories that share names          |
| `GET /metrics`                                         | runtime counters and recall latency              |

[`parity.json`](../parity.json) holds the exact list of routes.

```bash
curl -s localhost:8077/health
curl -s 'localhost:8077/recall?query=auth&k=3&since=7d&source=git'
curl -s localhost:8077/memories -d '{"text":"remember this","type":"semantic"}'
curl -s localhost:8077/recall_pack -d '{"query":"deploy","token_budget":500}'
```

**Auth:** pass `--token <secret>` (or set `AI_HOUKAI_HTTP_TOKEN`) and every
request must carry `Authorization: Bearer <secret>`; `/health` and `/ready`
stay open for probes. The server binds `127.0.0.1` by default — set `--host 0.0.0.0`
(or `AI_HOUKAI_HTTP_HOST`) only behind a trusted network or reverse proxy.
Request bodies are capped at 4 MiB, and any handler error is rendered as a JSON
`{"error": …}` envelope so a single bad request never takes the server down.

**Browser protection:** requests that carry an `Origin` header (i.e. come from
a web page) are refused with 403, so a site you visit cannot drive a local
server with a no-preflight cross-origin POST. Without a token, the `Host`
header must also be an IP address or `localhost` (DNS-rebinding protection);
behind a reverse proxy that forwards a named `Host`, configure a token. API
clients (curl, SDKs, agents) are unaffected. A client that stalls mid-request
cannot block others: bodies are read before the store lock, and the server
enforces read/write/idle timeouts.

#### Multiple stores / projects

```bash
# pin a specific store + collection (overrides config + env)
houkai --store /srv/team-memory --collection backend list

# project-local memory via env vars
AI_HOUKAI_PATH="$PWD/.ai_houkai" AI_HOUKAI_COLLECTION=this-project \
    houkai remember "TODO: drop legacy v1 endpoint"
```

Several processes can share one store — an MCP server per agent session,
`ai-houkai-serve` and the maintenance daemon at once. Access is serialised
through `<store>/.houkai-store.lock`, and a process reloads the store when
another has written, so none of them can resurrect a memory another forgot or
revert its edits. Maintenance run history is kept per store + collection
(`maintenance_state.<key>.json` beside the store by default), so ticking one
collection never postpones another's decay or purge.

A handy shell function for per-project memory:

```bash
# ~/.bashrc
houkai-here() {
    AI_HOUKAI_PATH="$PWD/.ai_houkai" \
    AI_HOUKAI_COLLECTION="$(basename "$PWD")" \
    houkai "$@"
}
# usage:  houkai-here recall "the api thing"
```

#### Switching embedding providers ad hoc

```bash
# one-off recall against OpenAI without touching config files
AI_HOUKAI_EMBED_PROVIDER=openai OPENAI_API_KEY=sk-... houkai recall "x"

# same for DigitalOcean
AI_HOUKAI_EMBED_PROVIDER=digitalocean DIGITALOCEAN_TOKEN=dop_v1_... \
    houkai recall "x"
```

(Caveat: a store built with one provider's embeddings shouldn't be queried
with another's — the cosine scores will be meaningless. Use this only for
fresh stores, or run `houkai rebuild-vectors` after switching.)

#### Piping and scripting

```bash
# top 3 memories about "auth" as a bash array
mapfile -t hits < <(houkai --format tsv recall auth -k 3 | cut -f1)
for id in "${hits[@]}"; do houkai bump "$id" =0.9; done

# every memory tagged 'todo', oldest first
houkai --format json list --tag todo --limit 1000 \
  | jq -r 'sort_by(.created_at) | .[] | "\(.id)\t\(.text)"'

# bulk-tag everything from a particular source
houkai --format json list --limit 1000 \
  | jq -r '.[] | select(.source=="slack") | .id' \
  | xargs -I{} houkai tag {} --add from-slack
```

#### Claude Code integration

```bash
# user-scope (default)
houkai install

# project-scope, with a project-local store
houkai install --project --memory-path "$PWD/.ai_houkai/.chroma"

# point at a non-PATH binary
houkai install --binary /opt/ai-houkai/ai-houkai-mcp

# write to a custom settings file (useful for testing)
houkai install --settings /tmp/claude.json
```

### Configuration

Resolution order (later wins):

1. Built-in defaults
2. `/etc/ai-houkai/config.toml` (shipped as a dpkg conffile)
3. `~/.config/ai_houkai/config.toml`
4. `$AI_HOUKAI_CONFIG` (explicit override)
5. `AI_HOUKAI_*` env vars
6. CLI flags

```toml
collection         = "ai_houkai"
default_importance = 0.5             # or "auto" → heuristic importance scorer
summarizer         = ""              # reflection summarizer, e.g. "ollama:llama3.1"
embed_provider     = "ollama"        # "ollama" | "openai" | "digitalocean"
embed_dim          = 384             # 384/768/1024/1536 — must match the model
ollama_url         = "http://localhost:11434"
ollama_model       = "all-minilm"
openai_model       = "text-embedding-3-small"
do_model           = "qwen3-embedding-0.6b"
auto_entities      = false           # record the names each new memory mentions

[maintenance]
reflect     = false                  # true: summarise clusters on a schedule
consolidate = true                   # and supersede what a summary covers

[maintenance.autolink]
apply = false                        # true: link memories sharing names, unreviewed

[hooks]
save_interval       = 15             # your messages between checkpoints
checkpoint          = true
ingest_transcript   = false          # true: also store the conversation itself
wakeup              = true
wakeup_token_budget = 400

[llm]                                # topics, cards and fact normalisation
model          = "ollama:llama3.1"
allow_external = false               # true: memory text may leave this machine
```

Environment variables without a key above: `AI_HOUKAI_LLM` (model for topics,
cards and fact normalisation), `AI_HOUKAI_AUTO_ENTITIES=1`,
`AI_HOUKAI_SANITIZE_QUERY=0` (servers: search for an over-long query as given
instead of the question in it), `AI_HOUKAI_SPOOL` (directory of the hook queue)
and `AI_HOUKAI_ALLOW_EMBEDDER_MISMATCH=1` (see below).

#### Embedding providers

| Provider       | Default model              | Dim   | Auth env var          | Local? |
| -------------- | -------------------------- | ----- | --------------------- | ------ |
| `ollama`       | `all-minilm`               | 384   | —                     | yes    |
| `openai`       | `text-embedding-3-small`   | 1536  | `OPENAI_API_KEY`      | no     |
| `digitalocean` | `qwen3-embedding-0.6b`     | 1024  | `DIGITALOCEAN_TOKEN`  | no     |

DigitalOcean's [Serverless Inference](https://docs.digitalocean.com/reference/api/reference/embeddings/index.html.md)
is wire-compatible with OpenAI's `/v1/embeddings` — it's a thin wrapper over
the same client code, just pointed at `https://inference.do-ai.run`. To use
it:

```bash
export DIGITALOCEAN_TOKEN="dop_v1_..."
# either:
houkai --format json config | grep -i embed         # check
AI_HOUKAI_EMBED_PROVIDER=digitalocean houkai recall "test"
# or set it persistently:
cat >> ~/.config/ai_houkai/config.toml <<EOF
embed_provider = "digitalocean"
embed_dim      = 1024
do_model       = "qwen3-embedding-0.6b"
EOF
```

**Important:** `embed_dim` must match the chosen model. The store records which
model wrote its vectors and refuses to recall or write under a different one.
After switching, run `houkai rebuild-vectors` to re-embed everything. Set
`AI_HOUKAI_ALLOW_EMBEDDER_MISMATCH=1` if the two are one model under two names.

Run `houkai config` to see what was actually resolved.

### Layout

```
cmd/
  ai-houkai-mcp/    MCP server entry point (stdio)
  ai-houkai-serve/  HTTP/REST API server entry point
  ai-houkai-hook/   Claude Code hook entry point
  houkai/           CLI entry point
internal/
  memory/           MemoryStore, hybrid scoring, BM25, conflicts, links,
                    audit journal, portable .ahkai export/import, undo,
                    tracked sources, facts, diary, wake-up block, auto-links
  vector/           Backend interface + chromem-go implementation
  embed/            Embedder interface + Ollama/OpenAI/DigitalOcean clients
  decay/            Time-based pruning engine
  reflect/          Episodic → semantic clustering
  maintenance/      Schedule-gated prune + reflect + purge ticks (flock-guarded state)
  ingest/           Deterministic chunking of documents and transcripts
  transcripts/      Agent transcripts and chat exports → turns
  redact/           Masks credentials in transcripts
  kinds/ cards/     Decision/preference tags; one index memory per source
  entities/         Finds names, keeps their registry
  topics/ audit/    `houkai topics`; `houkai doctor --audit`
  llm/              Ollama/OpenAI/Anthropic text generation, consent check
  hooks/ spool/ drain/
                    Claude Code hooks, their queue, and what files it
  capabilities/     What each tool may do: read-only mode, tool profiles
  sanitize/ fence/  Question out of a pasted prompt; marking recalled text as data
  sidecar/ configfile/ inflight/
                    Small files beside the store; config lookup; crash marker
  tui/              Bubble Tea memory browser (navigator + view-models)
  mcpserver/        55 MCP tool definitions
  httpserver/       JSON HTTP/REST API (55 HTTP routes)
  eval/             retrieval-quality metrics for `houkai eval` / `eval_recall`
  cli/              cobra commands, config resolver, output formatting
  installer/        config patchers for Claude Code, Cursor, OpenCode
  timeparse/        lenient epoch / ISO / relative-span parsing
  parity/           tests asserting the surface and the docs against parity.json
  version/          ldflags-injected build info
scripts/            build.sh, build-deb.sh, build-macos.sh
                    (build-deb.sh generates the systemd user unit and postinst)
packaging/          conffile defaults (etc/ai-houkai/config.toml)
parity.json         manifest of MCP tools, HTTP routes and recall knobs
Makefile            build / install / package targets
docs/DESIGN.md      this document
```

Source files are kept small and unit-testable; the first part of this
document describes them.

### Building

```bash
make build         # current host
make release       # cross-compile for linux/{amd64,arm64} + darwin/{amd64,arm64}
make deb           # Debian/Ubuntu .deb for both Linux arches
make macos         # macOS .tar.gz for Apple Silicon + Intel
make test          # go test ./...
make e2e           # hermetic end-to-end suite: real binaries in Docker, no network (needs Docker)
make e2e-static    # only from a scratch image, with a stand-in embedder (quick)
make e2e-model     # only with Ollama and the real all-minilm model in the image
make vet           # go vet ./...
```

Per-arch shortcuts: `make deb-amd64`, `make deb-arm64`, `make macos-arm64`,
`make macos-amd64`.

Version is derived from `git describe --tags --always --dirty` and injected at
link time. Override with `VERSION=1.2.3 make build`. A `go build` without
`-ldflags` falls back to the in-source default in
[`internal/version/version.go`](../internal/version/version.go).

### Compatibility with the Python project

The on-disk store is **not** binary-compatible: the Python version uses a
ChromaDB SQLite store, the Go version uses
[`chromem-go`](https://github.com/philippgille/chromem-go)'s persistent format.
Use `houkai export` / `import` to migrate between them — the `.ahkai` format
(gzipped JSONL with a header line) is the same in both projects. Vectors are
not portable between different embedding models, so import with
`--regenerate-vectors`.

This project exposes **55 MCP tools and 55 HTTP routes**.
[`parity.json`](../parity.json) is the surface manifest, and
[`internal/parity`](../internal/parity) checks the `tools/list` output, the
route table and the recall knobs against it, so a tool or route added without
updating the manifest fails the build. The manifest was copied from the Python
project when the two repositories were separated and matches its surface as
of that copy; nothing synchronises the two files automatically.
`tools/list` on a running server is the authoritative inventory.

Included in that surface: the full advanced-retrieval knob set on
`recall`/`recall_pack` (`fusion=rrf`, diversity/MMR, `dedup_threshold`,
`min_cosine`, `graph`, `lexical_index=pool|corpus`, `touch`, `explain`,
`header`, and the flat `expand_*`
graph-walk parameters), the curation set (`merge`, `versions`, tag
rename/merge/delete, `find_path`), `trash`/`trash_list`/`trash_restore`/
`trash_purge`, `subgraph`, `undo`, guarded `nuke`, `ready`, and the read-only
`eval_recall` harness (`internal/eval`, reading a JSONL gold set).

Two ranking features are exposed as `graph` and `expand_rerank` on
`recall`/`recall_pack` (MCP and HTTP) and on `houkai eval`:
**graph-proximity fusion** (`HybridWeights.Graph`, a PPR-lite spread over
intra-pool links; `0` = no-op) and **gated graph expansion**
(`ExpandSpec.Rerank`, merges expanded neighbours into the candidate pool
before dedup/MMR/top-k instead of appending after). When calling the library
directly, pass explicit core weights alongside `Graph` — a lone
`HybridWeights{Graph: …}` zeroes cosine/lexical/recency/importance and is
rejected by `Recall`'s weight-sum guard.

Behavioural notes:

- The built-in default memory type is **`semantic`** — the store, MCP
  `remember`, HTTP `POST /memories`, and the CLI's `default_type`. Rows
  persisted without a type also read back as `semantic`. One exception:
  `houkai ingest` defaults `--type` to `episodic`.
- Enum-ish inputs (`type`, `rel`, `mode`, `fusion`, `on_conflict`,
  `direction`, import policy) are validated against closed vocabularies;
  polarity must be -1/0/+1 and tags must not contain commas. Bad values are
  rejected with a descriptive error (HTTP maps them to `400`) instead of
  silently degrading.
- `importance` distinguishes *unset* from an explicit `0`: omitting it uses
  the configured default (or the auto-importance heuristic), while an
  explicit value — including `0` — is honoured and clamped to `[0, 1]`.
- `edit` (MCP tool, `PATCH /memories/{id}`, and the CLI `edit`/`tag`/`bump`
  commands) updates fields in place, preserves links/supersede state/access
  tracking, re-embeds on text changes, and is journaled so `journal undo`
  can reverse it.

The audit journal is enabled by default and is plain JSONL, one entry per
line.
