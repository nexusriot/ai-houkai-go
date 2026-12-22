# AI-Houkai (Go) — Design

This document describes the internals of the Go implementation of AI-Houkai.
For the user-facing overview see [README.md](README.md). The project began as
a port of the Python
[AI-Houkai](https://github.com/nexusriot/AI-Houkai) and keeps its data model
and remote surface; the choices made along the way are recorded under
[Design decisions](#design-decisions).

## Goals

1. **Single static binary per command** — `ai-houkai-mcp`, `ai-houkai-serve`,
   and `houkai`, ~9–10 MB each, built with `CGO_ENABLED=0`: no runtime and no
   native dependencies, not even libc.
2. **Same model as the Python version** — episodic/semantic/procedural/feedback
   memories, hybrid recall, decay-based pruning, reflection clusters, link
   graph, conflict detection. Tool names preserved so external MCP clients
   keep working.
3. **Distro-native deployment** — ship as a Debian package with conffile,
   systemd unit, and Ollama setup hint in the postinst.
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

The three `cmd/` entry points are deliberately thin: each builds the same
`MemoryStore` object then attaches it to a front-end (MCP server, HTTP server,
or cobra CLI). `houkai serve` reuses the CLI-selected store as a fourth path
into `httpserver`.

### `internal/memory` — domain core

- `Memory`: 19-field record (id, text, type, tags, importance, timestamps,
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

`Backend` is a 10-method interface (`Add`, `Query`, `Get`, `All`,
`SearchDocuments`, `SearchMetadata`, `UpdateMetadata`, `Delete`, `Count`,
`Close`). The only implementation is
`ChromemBackend` over [`philippgille/chromem-go`](https://github.com/philippgille/chromem-go),
configured with a no-op embedding function — the caller is expected to supply
pre-computed vectors. Two quirks worth knowing:

- **`UpdateMetadata` is read-patch-upsert**: chromem-go has no in-place
  mutation API, but `AddDocuments` replaces an existing id, so there is no
  Delete first (a Delete+Add pair lost the document on a crash or failed Add,
  and this path runs on every recall touch).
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

Swapping backends (sqlite-vec, qdrant, etc.) means implementing the 10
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

All three lazily cache the dimension from the first response. A "warmup"
call is made by `ai-houkai-mcp` at startup so `Dim()` is correct before the
first real request.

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
`consolidate` is `none` (default), `soft` (sources are superseded and linked)
or `hard` (sources are deleted).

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
and storage happen at the caller (`houkai ingest`, one `Remember` per chunk,
actor `import`, source `ingest:<filename>`).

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

Wraps `mark3labs/mcp-go`. 41 tools:

```
remember        remember_many   recall          recall_pack     auto_context
get             edit            forget          list_recent     stats
metrics         ready           history         state_at        get_at
versions        link            unlink          neighbors       subgraph
find_path       find_conflicts  supersede       restore         merge
list_tags       rename_tag      merge_tags      delete_tag      trash
trash_list      trash_restore   trash_purge     purge_expired   undo
nuke            journal_tail    maintenance_tick                eval_recall
export          import
```

Every handler converts inputs via `req.GetString/GetFloat/...`, calls the
corresponding `MemoryStore` method, and returns a JSON text result via
`jsonText`. `ConflictError` is unwrapped so callers see
`{stored: false, conflicts: [...]}` rather than an opaque error.

These 41 tools keep the tool names of the Python AI-Houkai, so MCP clients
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
Subcommands pull them back out with `storeFromCtx` / `cfgFromCtx` /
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
preserved; unparseable files are replaced). Each block points at
`ai-houkai-mcp` on PATH and sets `AI_HOUKAI_PATH` / `AI_HOUKAI_COLLECTION`
env vars. Verification (`--verify`) checks the binary is reachable plus a
membership check on the merged map. Exposed as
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

Implemented in [`internal/cli/config.go`](internal/cli/config.go). Missing
files are silently skipped; unparseable TOML errors are also swallowed
(matches Python behaviour — config should never break a working binary).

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

The same resolver is used by `houkai`, `ai-houkai-mcp` and `ai-houkai-serve`,
and all three build their store config through `cli.StoreConfig`, so they see
identical settings and stamp the same embedding-model label into archives.

## Packaging

### Debian / Ubuntu

`scripts/build-deb.sh` produces a `.deb` per arch:

- Binaries → `/usr/bin/{ai-houkai-mcp, ai-houkai-serve, houkai}`
- Default config → `/etc/ai-houkai/config.toml` (marked as a **conffile** so
  upgrades preserve user edits)
- systemd unit → `/lib/systemd/system/ai-houkai-mcp.service` (not enabled by
  default; for users who want a background MCP daemon)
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
- Layout inside the archive: `bin/{ai-houkai-mcp, ai-houkai-serve, houkai}`,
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

## Testing strategy

63 test files / 676 test functions across 15 packages, all offline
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
  tools and routes in `README.md` and `DESIGN.md` to the same manifest
- `tui/data_test.go` — view-models and Navigator stack (no terminal needed)
- `cli/install_test.go` — each client through the one shared `install` body:
  config key, block schema, `--settings` beating `--project`, idempotence,
  and the per-client snippet flags
- `cli/config_test.go` — resolution-order precedence, `"auto"` importance,
  summarizer env override
- `embed/openai_test.go` — request/response shapes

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
| Packaging | Debian `.deb` (conffile and systemd unit) and macOS tarballs, built by `scripts/` | GoReleaser | No Windows builds are produced |
| Remote transports | MCP over stdio, plus a separate JSON HTTP/REST API (`ai-houkai-serve` / `houkai serve`) | MCP over HTTP | The REST API covers non-MCP clients without changing the MCP transport |

The remote surface is declared in [`parity.json`](parity.json): the MCP tool
list, the HTTP routes and the recall knobs. `internal/parity` asserts the
servers against it, so a tool or route added without updating the manifest
fails the build. The same manifest format is used by the Python project,
which is how the two stay wire-compatible while living in separate
repositories; a surface change intended for both is made to both manifests.

## Non-goals

- **No LLM inference inside the binary.** Embeddings only, via HTTP. Adding
  generation would mean dragging in an inference runtime, which contradicts
  goal #1.
- **No multi-user / multi-tenant store.** Single user per data directory.
  Use the `collection` knob to namespace within one user.
- **No binary compatibility with the Python store.** Use the portable
  `.ahkai` export/import bridge — the same gzipped-JSONL format in both
  projects.

## Known rough edges

- `MemoryStore.Neighbors` with `direction in {in, both}` does a full
  `backend.All()` scan per BFS step. Fine at ≤10⁴ memories; O(n·d) at scale.
  A reverse-link index would fix it.
- `Recall` bumps access tracking via `touchMany` on the returned memories
  (one metadata write per hit; `RecallOpts.NoTouch` / the `touch=false`
  MCP/HTTP param skips it for read-only recall). Still a write per hit —
  chromem has no true batch-update, so this remains a candidate for a real
  bulk write if chromem gains one.
- `ChromemBackend.All()` relies on the zero-vector trick — see the
  `internal/vector` section above. If chromem-go ever changes its behaviour,
  this is the first thing to break.
- The maintenance daemon is exposed via the `houkai maintenance` command
  group (`tick` for a one-shot cron pass, `run` for a foreground loop, and
  `start`/`stop`/`status` for a detached pidfile-managed daemon that persists
  a small JSON state file). It can also be embedded via `maintenance.Tick`.

## Adding a new MCP tool

1. Add a method on `MemoryStore` (in `internal/memory/store.go`).
2. Add an `add<Name>` function in `internal/mcpserver/server.go` mirroring
   the existing tool wrappers.
3. Register the call inside `New()`.
4. Add the matching HTTP route in `internal/httpserver`.
5. Add the tool and the route to `parity.json` (lists stay sorted);
   `internal/parity` fails until they are there, and until the tool and route
   counts quoted in `README.md` and this file agree.
6. Add a matching `houkai` subcommand in `internal/cli/commands.go` and wire
   it into `root.go`.

The split between CLI, MCP and HTTP is deliberately minimal — they are
surfaces over the exact same store, and divergence between them is what the
manifest exists to prevent.
