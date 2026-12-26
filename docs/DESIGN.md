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
`houkai ingest`), `internal/installer` (MCP-client config patchers),
`internal/timeparse` (lenient epoch/ISO/relative-span parsing shared by the
CLI, MCP and HTTP front-ends), `internal/privacy` (the personal-data scanner),
`internal/encrypt` (AES-256-GCM and the key formats), `internal/prometheus`
(the text exposition format) and `internal/sidecar` (names, locks and the
registry of the files beside a store) have no store dependency at all.

`client` is the one public package besides the commands: a typed Go client
for the HTTP server that imports the standard library only (see
[`client`](#client--typed-http-client)).

`cmd/ai-houkai-hook` opens no store at all; see "Session hooks" below. The other
three `cmd/` entry points are deliberately thin: each builds the same
`MemoryStore` object then attaches it to a front-end (MCP server, HTTP server,
or cobra CLI). `houkai serve` reuses the CLI-selected store as a fourth path
into `httpserver`.

### `internal/memory` — domain core

- `Memory`: a record (id, text, type, tags, importance, timestamps,
  access count, source, links, supersedence pointers, polarity, `expires_at`
  TTL, `pinned`, `trust`, `content_hash`, the `valid_from` /
  `valid_until` validity window, the scope levels `owner_id` / `agent_id` /
  `session_id`, and the feedback evidence `fb_pos` / `fb_neg` / `fb_at`).
  Also exposes `ToDict()` / `MemoryFromDict()` for the journal and
  `.ahkai` payloads — these emit and consume Python's serialisation shape
  verbatim.
- `MemoryStore`: the only stateful object. Backed by a `vector.Backend` plus
  an `embed.Embedder`. All public operations are methods on it:
  `Remember`, `Recall`, `RecallPack`, `Forget`, `ListRecent`, `GetByID`,
  `UpdateMemory`, `Link`, `Unlink`, `Neighbors`, `Subgraph`, `FindConflicts`,
  `Supersede`, `Restore`, `Stats`, `AllRaw`, `Export`, `Import`, `Undo`,
  `PurgeExpired`, `History`, `StateAt`, `GetAt`, `Metrics`, and the newer
  `Changes`, `Feedback`, `GapOpen` / `GapResolve`, `PIIScan`, `Backup`,
  `CompactJournal`, `EraseScope`, `Scoped`, `QuotaStatus` / `Evict`,
  `LinksReindex`, `DistillTurns` / `ApplyDistill`, each described in its own
  section below.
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
`MemoryStore` is appended as one JSON line to `journal.log` next to the store:

```json
{"seq":1042,"ts":1748284800.123,"op":"supersede","actor":"reflection",
 "id":"72be7903-…","before":{…},"after":{…},"meta":{"new_id":"…"},
 "scope":"<store-and-collection-sha256>","crc":"9f3c01aa"}
```

- **seq** counts up by one across all collections of the store. It is the
  position to resume from: two entries can share a timestamp, never a number.
  A line starts with its number and ends with its checksum, so both are read
  without parsing what lies between. Entries written before numbering have
  none, and neither has one written when the journal lock could not be taken
  (the change it describes has already happened, and an entry without a
  number is better than none).
- **crc** is the CRC-32 of the line as it would be without it.
  `Journal.Verify` (`houkai journal verify [-f json]`) reports, per file,
  lines that no longer match, numbers that repeat or are missing, lines cut
  short and entries without a number. A gap in front of a `restore_backup`
  entry is not one: a restored journal carries on above the numbers of the
  journal it replaced.
- **op** is `remember`, `forget`, `edit`, `supersede`, `restore`, `link`,
  `unlink`, `nuke`, `import`, `export`, `undo`, `rebuild_vectors`, `feedback`,
  `backup`, `restore_backup`, `snapshot` and `compact` (journal compaction),
  `erase` and `erased` (erasure). Reflection and decay are *not* ops — they
  run through ordinary `remember` / `forget` / `link` entries and are
  distinguished only by their **actor** (`reflection` / `decay`; likewise
  `curation`, `trash`, `purge`, `ingest`, `import`, `fact`, `hook`,
  `entities`, `topics`, `autolink`, `corecall`, `distill`, `quota`, `gaps`,
  `implicit`, `compact`, `erasure`, beside the front-ends' `cli` / `mcp` /
  `http` / `lib`).

Store-bound journals also carry a `Scope`: SHA-256 of the canonical absolute
store path, a NUL separator, and collection name, matching Python. `Read`
filters ownership before limits or timestamp lookup; `Undo` rejects entries
from another scope. Unscoped legacy entries are preserved but excluded from
store operations. A raw `NewJournal` reader has no scope and can inspect them
for explicit recovery. Changing the store path changes its history scope.

- **Best-effort writes.** `Journal.Append` swallows and logs all errors —
  a journal failure must never break the underlying memory op.
- **Crash-safe appends.** A writer takes `journal.lock`, reads the last
  number and appends in one write (`AppendMany` numbers a batch in the order
  given). A line torn by a crash is closed off by the next writer, which
  starts on a new line, and is skipped by readers. The journal file is
  created with mode 0600.
- **Size-based gzip rotation.** The size is checked every 256 appends; beyond
  `RotateMB` (64 by default) the file becomes an archive with a timestamp in
  its name (`journal-YYYYMMDDThhmmss.log.gz`, `_001`… when two fall in one
  second). Archives older than `KeepDays` (90) are pruned on the same check;
  older history can also be folded into snapshots instead of dropped (see
  [Journal compaction](#journal-compaction)).
- **Crash-safe rotation.** The next number is written to `journal.seq`, then
  the active file is renamed (atomic) and the journal lock released, so
  appends go to a new file meanwhile and none is lost. The renamed file is
  compressed under `journal.pack.lock` through a temp name: a crash leaves the
  plain rotated `.log`, which readers still include, never a truncated
  archive.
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
— `remember` ↔ `forget`, `supersede` ↔ `restore`, `link` ↔ `unlink`,
`edit` (restored from its `before` snapshot) and `feedback` (what is left of
the signal is taken back, once).
`import` / `export` / `undo` / `nuke` / `snapshot` / `erase` and the other
whole-store ops are not undoable; the function returns `(false, nil)` for
those. An entry is named by its timestamp or, since entries are numbered, by
its number: `houkai journal undo --seq N`, MCP `undo(seq=)`,
`POST /undo {"seq": N}`. Undoing a
`supersede` is refused when the memory has since been superseded by a
different row. `Journal.FindByTS` (behind undo/show by timestamp) returns the
entry **closest** to the requested time within the tolerance — an exact match
wins, the earliest on a tie — because batch operations write several entries
microseconds apart.

A supersession lives only as long as its superseder: `Forget` of the
superseding memory clears `superseded_by` on the rows it superseded (journaled
as `restore`), and `Merge` re-points them at the merge target, leaving the
target live if the absorbed memory had superseded it. Same rules as Python.

#### The change feed

`MemoryStore.Changes(since, limit, include)` (`changes.go`) turns the journal
into something another program can follow: a cache, a search index, a sync
job. It answers a `ChangePage{changes, next, head, reset}`; each change
carries `seq`, `ts`, `kind`, `op`, `actor`, `id` and `meta`, plus the state
`after` (`include="after"`) or on both sides (`"full"`); the default `"ids"`
carries neither.

| Kind | Ops | What a follower does |
|---|---|---|
| `upsert` | `remember`, `import`, `edit`, `restore`, `supersede` | fetch the memory again |
| `delete` | `forget` | drop it |
| `link` | `link`, `unlink` | its edges changed |
| `signal` | `feedback` | informational |
| `reset` | `nuke`, `rebuild_vectors`, `restore_backup`, `snapshot`, `erase`, and any op this version does not know | list everything again |

`export`, `backup`, `compact` and `erased` are not reported. An `undo` is
reported as the kind of what it undid (the undo of a `remember` is a
`delete`), and the undo of a link names the edge in its `meta`.

Carry on from `next`. `reset` on the page means it cannot bring a copy up to
date: there is a reset among the changes (what led up to it is cut from the
page, since applied on top of a fresh listing it would bring back rows that
are gone), or the entries after `since` are no longer all on disk — rotated
away, folded by a compaction, or `since` is a number from another journal. A
store without a journal answers `reset` every time. The page is cut at the
head read before scanning, so what is written meanwhile is the next page's.

Surfaces: the `changes` MCP tool, `houkai changes [--since N] [-n 500]
[--include ids|after|full] [-F]` (one JSON object per line; without `--since`
the last 20 changes, with `--follow` only new ones), and
`GET /changes?since=&limit=&include=&wait=`. `limit` is 500 by default and
5000 at most over HTTP. `wait` holds the request for up to 25 s until the
journal has moved past `since`: the wait polls the journal file every 250 ms
*before* the request takes the store lock, so waiting clients hold up nobody;
there are at most 16 of them, and a seventeenth gets `429` with
`Retry-After: 1`. MCP clients are told through
[change notifications](#change-notifications) instead.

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

| Event | What the hook does |
|---|---|
| `stop` | Every `save_interval` user messages (15), queue a checkpoint |
| `pre-compact` | Queue a checkpoint and start a background drain |
| `session-end` | Queue what is unsaved and start a background drain |
| `session-start` | Print the wake-up snapshot, if it is younger than `wakeup_max_age_days` (7) |
| `prompt` | Cursor and OpenCode only: note the message, redacted |

**Three clients.** `internal/hooks/harness.go` holds one `harness` per client
(`ai-houkai-hook --harness claude-code|cursor|opencode --event …`): what its
payload fields are called, which of its events are which of ours, and how it
wants an answer. Nothing else in the hook knows which client it runs under.
`internal/hooks/testdata` holds a payload per client event, with where it came
from.

| | Claude Code | Cursor | OpenCode |
|---|---|---|---|
| Runs the hook | itself (`settings.json`) | itself (`hooks.json`) | our plugin (`plugins/ai-houkai.js`) |
| Its events | `Stop`, `SessionEnd`, `PreCompact`, `SessionStart` | `beforeSubmitPrompt`, `stop`, `sessionEnd`, `preCompact`, `sessionStart` | `prompt`, `session.execution.succeeded/failed/interrupted`, `session.deleted`, `compaction`, `context` |
| Counts messages by | reading the transcript | `prompt` events | `prompt` events |
| Wake-up block goes to | the session's context | the session's context, 10,000 characters at most (Cursor drops a longer one) | the system prompt |
| `ingest_transcript` | yes | no | no |

Cursor and OpenCode hand over no transcript that could be counted, so the hook
keeps a small state file per session under `hook_state/`: a count and the
latest requests. The requests go once a checkpoint holds them. The count
outlives the end of the session, because both clients let a user reopen one,
and is removed after 30 days. A prompt is redacted before it is kept: secrets
always, personal data as well when the store's privacy tier is `redact` (a
tier that cannot be told counts as `redact`). For Cursor a `stop` answer
carries no message: what it can return there would start another turn.

The OpenCode plugin (`internal/installer/opencode_plugin.js`, embedded in the
binary) supports the plugin interfaces of OpenCode 1 and 2 from one file. It
runs the hook detached with a 5 s timeout, one event of a session at a time
and in order, asks for the wake-up block once a session (text that changed
between turns would defeat the provider's prompt cache), skips subagent
sessions, and never throws. `ingest_transcript` set for a client that hands
over no transcript is said at install time (`has no effect in <client>: only
checkpoints are saved`).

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

### One gateway for writes, and the write lock

Every change to a row goes through one place, `guardedBackend`
(`internal/memory/guard.go`), which wraps the vector backend the store was
given. `Add`, `UpdateMetadata`, `UpdateMetadataMany` and `Delete` each: refuse
on a read-only store, check the embedder, check the cap (see [Quota](#quota)),
take the write lock, keep the incoming-link index, and only then call the
backend. No file but `guard.go`, `linkindex.go` and `quota.go` may call
`rawBackend`'s write methods; `TestNoFileWritesToTheBackendDirectly` and
`TestEveryPublicWriteUsesTheGateway` hold that. `RebuildVectors` used to write
past the guard and no longer does.

- **The lock.** Two files beside the store, in `sidecar.StoreParent(path)`:
  `write.<StoreKey>.lock` and `write.<StoreKey>.gate.lock`
  (`sidecar.WriteLock(path, shared, timeout)`, `sidecar.WriteLockPath`).
  Ordinary writes hold the first shared; an operation on the whole store holds
  both exclusively. A writer passes through the gate file on its way in, so a
  stream of writers cannot starve an exclusive waiter. Waiting polls every
  10 ms; a negative timeout waits for as long as it takes. On systems without
  `flock` the same is done in-process only.
- **Multi-step operations** (`remember`, `remember_many`, `edit`, `link`,
  `unlink`, `supersede`, `restore`, `merge`, `forget`, trash, import, undo,
  facts, ingest, feedback, auto-links, `nuke`, `rebuild_vectors`) take the lock
  once, shared, for their whole length (`s.whole(ctx)`), so that the rows and
  their journal entries are one step for whoever holds it exclusively.
- **Reentrancy is carried by the context.** The lock is not reentrant; the
  holder marks the context it hands on, and a write that finds the mark does
  not ask again. Every write made inside `whole` or `WithExclusiveWrites` must
  therefore be given that context. Access-counter writes (`asBookkeeping`) do
  not take the lock at all, as upstream.
- **Exclusive use.** `MemoryStore.WithExclusiveWrites(ctx, timeout, fn)` runs
  `fn` with every other writer, in this and other processes, kept out. When the
  writers do not let go within `timeout` it returns a `*StoreBusyError`
  (`errors.Is(err, memory.ErrStoreBusy)`), worded
  `collection '<name>' was being written for <N> s; try again`. HTTP answers
  503 `{"error", "code": "busy"}`. Its callers: `LinksReindex` (waits), journal
  compaction, journal encryption and erasure (`memory.WholeStoreLockTimeout`,
  30 s). Backup and restore work on every collection of the store, so they take
  the same lock file of each collection exclusively themselves, in name order.
- **Lock order:** write lock → trash lock → link-index lock
  (`links.<key>.lock`) → `journal.lock` → `journal.pack.lock`. `TrashRestore`
  used to take the trash lock first and no longer does.
- **A read-only store** takes no write lock and creates no lock file.

### Incoming links (`links_in`)

A row lists who links to it, so that neighbours, a subgraph, a path and the
repointing on merge do not read the whole collection
(`internal/memory/linkindex.go`, `linkwalk.go`).

- **What is stored.** Three metadata keys on the row a link points at:
  `links_in` (compact JSON `[{"from": id, "rel": rel}, …]`, empty when there
  are none), `links_in_count`, and `links_in_overflow` (`"true"` when the row
  has more than `memory.InboundCap` = 512 incoming links: it then lists none
  and is answered by a scan). They are derived: they are not in `ToDict`, in
  exports, in journal snapshots or in `MemoryToMetadata`.
- **Who keeps it.** The gateway. A write that changes a row's `links` is
  compared with what the row had (remembered from the last read or write of it
  through the gateway; one extra `Get` when it was never seen), and the other
  ends are updated in the same `UpdateMetadataMany` as the link itself, under
  `links.<key>.lock`, so two processes linking to one memory lose neither.
  `UpdateMetadataMany` merges keys, so a patch never drops the list; an `Add`
  over an existing row carries the list across. Deleting a row removes it from
  the lists of what it pointed at; links that still point at a deleted row
  stay on their sources, and a row that comes back (trash restore, undo of a
  forget, import) finds them again (`linksRestore`, one scan).
- **Import** collects its edge changes and applies their net result once, at
  the end; into a non-empty collection it also looks for links that waited for
  the rows it brought. A process that dies in between leaves its in-flight
  marker, and the index is dropped at the next open.
- **The record.** `links.<StoreKey>.json` beside the store:
  `{version, built_at, built_seq, checked_at, checked_seq, edges,
  unverifiable}`. Without it the collection is *not indexed*: every question is
  answered by a scan of `All()`, which is slower and never wrong, and writes do
  not touch `links_in`. A new, empty collection is marked indexed at its first
  write. The record is dropped (log: "… out of date …") when a process died
  while writing, when the journal holds entries without a number that could
  have changed links (written by a version from before the index), or when an
  update of the other end failed: the link is kept, the index is not trusted.
  Opening moves `checked_seq` forward every 1000 entries so the check stays
  cheap. A read-only store never removes the record; it only stops trusting it.
- **Rebuilding.** `MemoryStore.LinksReindex(ctx, check)` holds the store
  exclusively, reads every row once and writes the lists that differ;
  `check` only compares. `LinksStatus()` is `{indexed, edges, overflowed}`.
  Entry points: `houkai links reindex [--check]` (exit 1 when not built or
  differing), and the maintenance tick, which builds the index once for a
  collection that has none (`[maintenance] links_reindex`, default true; tick
  result `links_indexed`, `links_error`; summary `link index built (N)`).
  `stats` (CLI, HTTP, MCP) carries `"links": {indexed, edges, overflowed}`;
  `doctor` has a `link_index` check that never fails; the audit has
  `link_index` and `widely_linked`.
- **Reads.** `Neighbors` reads one batch of rows per hop. `FindPath` searches
  from both ends and no longer leads through a memory that was deleted while
  links to it remained. `SubgraphDirected(ids, depth, "out"|"in"|"both")` is
  the library form of upstream's `direction`; `Subgraph` and the surfaces
  follow links as drawn, as before.
- **Limits.** The Go backend cannot ask for "rows that have links", so the
  fallback scan and `linksRestore` read every row. A version of this port from
  between numbered journal entries and this index cannot be told from a current
  one by its journal; after running such a version, run `houkai links reindex`.
  With journaling off, writes by an older version go unnoticed (`doctor` says
  so).

### Quota

A cap on how many memories a collection holds (`internal/memory/quota.go`).
Off by default: without `max_memories` no row is counted.

- **Settings.** `[quota] max_memories` (`AI_HOUKAI_MAX_MEMORIES`; 0 = none),
  `policy` = `reject` (default) | `decay` | `lru` (`AI_HOUKAI_QUOTA_POLICY`),
  `headroom` (default 0.9), `protect_types` (default `["procedural"]`). The
  decay policy ranks with `[maintenance.decay]`'s `decay_rate`,
  `frequency_weight` and `utility_weight`. A bad policy, a negative cap or a
  headroom outside (0, 1] makes every counted write fail with a validation
  error: a store cannot refuse to open.
- **A write that does not fit.** Under `reject` it fails with
  `*QuotaExceededError`: `collection '<name>' holds <used> memories of at most
  <max>; there is no room for <n> more`, code `quota_exceeded`. HTTP: 507
  `{error, code, used, max}`. MCP: `{"stored": false, error, code, used, max}`
  from every tool that writes. CLI: exit code 3. Under `decay` or `lru` room is
  made first, down to `int(max × headroom) − n` rows, so that choosing what
  goes (which reads every row) is paid once per many writes; a write that made
  room reports `"evicted": n` (`remember`, `remember_many`, HTTP and MCP).
- **What goes, in order:** expired memories (deleted, as `purge_expired`
  would), then superseded ones (oldest first), then by policy: least recently
  read (`lru`), or lowest decay score (`decay`, also the order of a plan under
  `reject`). Ties by importance, then id. Never: pinned memories, the protected
  types, facts, source cards. What is not expired goes to the trash, detached
  from its source, with actor `quota` in the trash and the journal, and can be
  restored; a source does not file an evicted chunk again.
- **One score.** `memory.DecayScore(m, now, rate, frequencyWeight,
  utilityWeight)` = importance × e^(−rate × days since last read)
  × (1 + fw × ln(1 + access_count)) × max(0.1, 1 + uw × (2 × utility − 1)).
  `internal/decay` and the eviction both call it.
- **Batches** are written whole or not at all and never evict themselves:
  `remember_many`, an ingest (its own chunks are kept), a fact (its family is
  kept), a reflection (the memories it sums up are kept) make room first with
  `MemoryStore.RoomFor(ctx, n, keep)` and write under the context it returns.
  Rows written over themselves need no room. Putting back what was there
  (trash restore, undo, `rebuild_vectors`, the edit of a text) is not counted
  and may pass the cap.
- **Import** refuses what does not fit, whatever the policy, also on a dry
  run; `evict` (`--evict`, body/tool field `evict`) lets it make room, never
  from rows it is about to overwrite.
- **Looking and acting.** `QuotaStatus()` → `{max, used, pct, policy,
  evicted_total, rejected_total}` or nil; it is the `quota` block of `stats`
  on every surface, a `quota` check in `doctor` (with a note at 90 % under
  `reject`), and the quota families of the Prometheus page.
  `EvictionPlan(until)` and `Evict(until)`; `houkai quota status [--format
  auto|json]`, `quota plan [--to N]`, `quota evict [--to N] [--yes]`. The
  maintenance tick evicts when a cap was lowered below what is stored and the
  policy is not `reject` (tick result `evicted`, `quota_error`; summary
  `quota evicted N`).
- **Limits.** The count and the write are not one step across processes: two
  writers may each find room and pass the cap by a batch; the next write
  corrects it (an eviction is retried up to 5 times when another process takes
  the room). The counters are per process. The cap counts the whole
  collection; in a scoped store `QuotaStatus` reports the scope's rows.

### Scopes: owner / agent / session

A memory may carry up to three scope levels in its metadata: `owner_id`,
`agent_id`, `session_id` (`memory.Scope`). A store opened with
`StoreConfig.Scope` — or a view made with `MemoryStore.Scoped(scope)` — stamps
its levels on every row it writes and sees only rows that carry every level it
names. Matching is strict: a row with no scope keys belongs to no scope and is
seen only by an unscoped store. A store with no scope sees everything, and an
old store with no scope keys opened with no scope behaves exactly as before.

**One seam.** `MemoryStore` is a per-view struct (`cfg`, `actor`, `backend`,
`unscoped`, `journal`) over an embedded `*storeShared` (backend, locks, caches,
counters). `bindScope()` builds the view's backend as
`scopedBackend{guardedBackend{rawBackend}}` and its journal as a `Journal`
sharing the same `*journalFile` with a `visible` filter. Every read path
therefore narrows without knowing about scopes: recall, search, get, list,
graph walks, facts, diary, gaps, pii scan, stats, export, distill, feedback,
co-recall, quota counting. `scopedBackend.Query` uses
`vector.FilteredQuerier.QueryWhere` (chromem `where`), so k results are k
results of the scope. Writes: `Add` stamps and refuses (`ErrScope`) a row that
names another value for a level, or the id of a row outside the scope;
`UpdateMetadata` answers "not found" for a row outside; `UpdateMetadataMany` /
`Delete` skip them. Journal entries carry `meta.memory_scope`;
`journaledInScope` decides what history, versions, `state_at`, `get_at`,
`changes`, `undo` and the journal tail show (the entry's `memory_scope`, else
the row it carries). Trash entries are filtered by the row they hold; source
manifests live in `sources.<key>/scope.<sha256(scope json)[:24]>/`.

`Scoped` only narrows: naming a level that is already set to another value is
`ErrScope` (`owner_id is "alice" here and cannot be changed to "bob"`). Scope
values are at most 256 characters, with no control characters and no space at
either end. `ErrScope` is a validation error (HTTP 400).

**Whole-store operations refuse within a scope** through the single check
`refuseWithinScope(what)`: journal compaction, encrypt/decrypt of the journal,
import, backup, `rebuild_vectors`, `links_reindex`, `erase_scope`. A scoped
`Nuke` removes only the scope's rows, trash and manifests and journals a `nuke`
entry with `meta.memory_scope`. Maintenance skips link indexing in a scoped
store. `QuotaStatus` counts the scope's rows and adds `scope`; `Stats` adds
`scope`.

**Surfaces.** HTTP: `X-Houkai-Owner`, `X-Houkai-Agent`, `X-Houkai-Session`
narrow one request (the server swaps its store for a view while it holds the
store lock; a server already bound to a scope can only be narrowed further,
otherwise 400). MCP: the scope is the process's (`AI_HOUKAI_OWNER_ID` /
`_AGENT_ID` / `_SESSION_ID`), never a tool argument. CLI: `--owner`, `--agent`,
`--session` on every command, each winning over its environment variable. The
scope is never read from a config file. Records (`get`, list rows, HTTP memory
objects) carry the levels a row has.

**The leak test** (`internal/memory/scope_test.go`): two owners and an unscoped
row with distinct canaries; every public read is called as one owner and must
not show the other's canary or ids; every public method of `*MemoryStore` and
`*Journal` must be listed as narrowed, whole-store or exempt (reflection), so a
new method cannot be added without deciding; `TestNoFileReadsPastTheScope`
keeps `rawBackend` / `unscoped` / `wholeBackend()` / `journalFile` to an
allow-list of files.

### Privacy

Four things a store that holds what people said has to be able to do: redact,
erase, compact and encrypt. All are off or unused by default, and all are
best-effort engineering, not a compliance guarantee: each part says what it
does not reach.

#### The privacy tier

`StoreConfig.Privacy`, `privacy = "..."` in the config file,
`AI_HOUKAI_PRIVACY` (`internal/memory/privacy.go`):

| Mode | What happens to a memory that holds personal data |
|---|---|
| `off` (default) | nothing |
| `tag` | it gets a `pii:<kind>` tag per kind found; the text is kept |
| `redact` | each value is replaced by `[REDACTED:<kind>]` before anything else happens, and the tags are added |

The scanner (`internal/privacy`, standard library only, no store dependency)
knows these kinds, from the embedded `pii_patterns.json`:

| Kind | Recognised by |
|---|---|
| `email` | shape |
| `card` | 13–19 digits starting with 2–6, with spaces or dashes, that pass the Luhn check |
| `iban` | country, check digits and body that pass mod 97 |
| `phone` | international form with `+`, and the North American forms |
| `ssn` | US form, without the ranges never issued |
| `secret` | the credential patterns of `internal/redact` |
| `ip` | IPv4; **not** looked for unless listed in `pii_kinds` (`AI_HOUKAI_PII_KINDS`, comma-separated) |

The patterns file is the Python port's and leans on lookarounds, which Go's
RE2 lacks. What may not stand in front of a match, and what a match may not
begin with, is checked by hand; what may not follow one is made part of the
expression. A pattern RE2 still cannot run panics at start-up instead of
matching something else.

**Redaction comes first.** In `redact` mode the text is replaced before it is
hashed, embedded, checked for conflicts or journaled, so the vector, the
journal, the trash, an export and a backup are made from the placeholder.
Other ways in are covered too: a fact's object, the question kept with
feedback, a distilled fact, and the rows of an imported archive (a row whose
text changes loses its vector and is embedded again; its `fact_object` is
redacted as well). The client hooks read the same setting and add the scanner
to the secret redaction they always apply to the prompts they keep and queue;
they do not read `pii_kinds`.

- **Saying it again still matches.** The content hash is of the stored text,
  and a lookup redacts first, so `idempotent`, the content-hash lookup and a
  repeated `fact_assert` behave as without the tier.
- **What is not scanned:** tags, sources, entity names, idempotency keys, ids
  and scope values. A name, a postal address, a number written out in words
  or an address spelled "name (at) host" matches no pattern.
- **What was stored before** the tier was switched on is not rewritten.
  `PIIScan(limit, kinds)` (`houkai privacy scan [--kind K]... [--limit 50]
  [-f json]`, the `pii_scan` tool, `GET /privacy/scan`) lists the memories
  that hold something, by id and kind and never by value, superseded and
  expired rows included: `{mode, kinds, scanned, with_pii, by_kind, memories,
  truncated}`. `houkai privacy check "text"` shows what would be stored and
  touches no store.
- **Bad settings fail closed.** An unknown mode or kind makes the store act
  as `redact` for what it reads back and refuse every write
  (`NewMemoryStore` has no error to return). The binaries refuse to start
  instead: `cli.CheckPrivacy` runs before a store is opened, and it is strict —
  a config file that cannot be read in full is fatal for a command that opens
  a store unless `AI_HOUKAI_PRIVACY` sets the tier, because a file that fails
  to decode is taken as far as the decoder got and whether `privacy` made it
  is chance. A hook that cannot tell the tier redacts.

#### Erasing a scope

`MemoryStore.EraseScope(ctx, scope, EraseOpts{Apply, NoVerify})` removes
everything written within a scope from every file the store keeps. `forget`
keeps what a row said in the journal so that it can be undone; an erasure is
the opposite promise.

Without `Apply` it changes nothing and returns
`{applied: false, collection, scope_sha256, memories, trash, journal_entries}`.
With it, under `WithExclusiveWrites` (30 s, `ErrStoreBusy` → 503), in this
order:

1. **Find**: the scope's rows, its trash entries, and every journal entry
   written within the scope or carrying one of its rows — which includes rows
   forgotten long ago. Their ids are "the ids".
2. **Rows** are deleted through the gateway with no `forget` entries. From the
   rows that stay: links to an erased id are removed, `superseded_by` an erased
   id is cleared (the row comes back; a fact that ended when the erased one
   began is open again), and erased ids leave every list of incoming links
   (`linksForget`), whether or not the link index is trusted.
3. **Trash** is rewritten without the scope's entries.
4. **Journal** (`Journal.Rewrite`, current file and rotated archives, plain or
   sealed): an entry about the scope, about one of the ids, or naming one in
   its `meta` becomes a tombstone — `op: "erased"`, `actor: "erasure"`, the
   same `seq`, `ts` and collection, nothing else — so the numbering stays whole
   and `journal verify` passes. An entry of another memory that only carries an
   erased id inside a row (a link, `superseded_by`) is rewritten without it. A
   line that cannot be read and names one of the ids is dropped; other damaged
   lines are left.
5. **Records beside the store**: source manifests (of every scope) that name
   an erased id are deleted; recorded auto-links with an erased end are
   removed; co-recall pairs and "seen" (in memory and on disk) are dropped; the
   implicit recall log forgets the ids; the wake-up snapshot is deleted and
   `pinned_changed` is set.
6. An **`erase`** entry is journalled (`id ""`, meta = the counts,
   `scope_sha256`, `receipt`). `changes` reports `erase` as `reset`: a follower
   starts over. Nothing of an erasure can be undone.
7. **Verify** (unless `NoVerify`): every file under the store's parent
   directory — also unpacked, if gzipped; `.lock` and `.pid` passed over — is
   searched for the first 48 characters of the first line of up to 200 erased
   texts (as written, as Go and as ASCII-escaping JSON write them) and for
   every id. What still holds one is `residue: [{file, hits}]`.
8. A **receipt** `erasure-<UTC YYYYMMDDTHHMMSS>-<8 hex>.json` is written beside
   the store: `{v: 1, kind: "erasure", at, collection, scope_sha256: {level:
   sha256(value)}, memories, trash, journal_entries, sources, auto_links,
   corecall_pairs, ids_sha256, vector_store, verified, residue, complete,
   notes}`. It names nobody. The call returns it with `applied: true` and
   `receipt: <path>`. `complete` is false when residue was found.

Rules: an empty scope is refused (`erase_scope needs a scope: an owner, an
agent or a session (nuke removes a whole collection)`); a store within a scope
refuses (`ErrScope`); a read-only store counts but does not apply
(`ErrReadOnly`, HTTP 409).

**What it does not reach** (the receipt's `notes`): backups and exported
archives made before; the spool of pending hook jobs; what the file system
keeps of deleted files (chromem keeps one file per row and deletes it with the
row — there is no queue or index slack to scrub, so `vector_store` is
`{queue_rows: 0, vacuumed: false, index_files: 0, error: null}`, kept for wire
parity); and a process that stays up and still holds what it read before.

**Surfaces.** MCP `erase_scope(owner_id, agent_id, session_id, apply,
confirm)` — applying needs `confirm="ERASE"`, otherwise `{applied: false,
error: 'refusing to erase: pass confirm="ERASE"'}`. HTTP `POST /erase`
`{owner_id?, agent_id?, session_id?, apply?, confirm?, verify?}` — 400 without
`{"confirm": "ERASE"}` when applying, 400 for a missing/unusable scope or a
server/request bound to a scope, 409 read-only. CLI `houkai privacy erase
--owner/--agent/--session [--apply] [--yes] [--no-verify] [-f json]` — counts
first ("Would erase … Run again with --apply."), asks before erasing, exits
non-zero when the receipt is not complete. On this command
`--owner/--agent/--session` are its own flags (whom to erase), not the global
ones (whom to work as).

#### Journal compaction

The journal only grows until an archive ages out whole. `houkai journal compact
[--keep-days 30 | --before WHEN] [-f json]` (`compact_journal(keep_days?)`,
`POST /journal/compact {keep_days?, before?}`, `MemoryStore.CompactJournal`)
folds everything written before a moment into one `snapshot` entry per memory
that existed then, as `StateAt` would have reported it. One function (`replay`,
`internal/memory/replay.go`) is what both go by, so they cannot disagree.

- **What is kept is kept exactly.** Later lines are copied byte for byte.
  `StateAt`, `GetAt`, `History` and `Versions` answer the same for any time
  from the line on. Before it the journal no longer knows, and those entries
  cannot be undone (`Undo` of a `snapshot` returns false).
- **The numbering stays whole.** Snapshots take the last numbers of what they
  replace; `journal verify` passes. A `changes` reader that was inside the
  folded part gets `reset` (a `snapshot` is a `reset` change; a `since` below
  the oldest number left is "lost"). A reader past it carries on. A `compact`
  entry (not reported in the feed) records the summary.
- **Crash-safe.** The new archive is written beside the old ones
  (`<archive>.tmp`) and a plan, `journal.compact`
  (`{v, target, tmp, remove}`), is put down before anything is replaced or
  removed; whoever lists the journal's files next finishes an interrupted run.
  A plan can only name files of this journal in its own folder.
- **Scope of a run.** The journal is shared by the collections of a store and
  all of them are folded, each on its own. Only whole compressed archives are
  folded: the active file is rotated first when it starts before the line; a
  rotated file that was never compressed, and anything after it, is left.
  Damaged lines in the folded part are dropped and counted (`unreadable`).
  Running it twice with the same line does nothing. A store without archives
  and with nothing older than the line is not touched at all.
- **Refused** within a scope (`ErrScope`), on a read-only store
  (`ErrReadOnly`, HTTP 409), and for `keep_days` below zero (validation, 400).
  A store without a journal reports nothing folded.
- Summary fields: `folded`, `snapshots`, `unreadable`, `files_removed`,
  `bytes_before`, `bytes_after`, `before`, `kept_from`.
- Locks: the store exclusively (30 s, else busy / 503), then `journal.lock`,
  then `journal.pack.lock`, for the whole rewrite. There is no scheduled
  compaction (upstream has none either).

#### Encryption at rest

Optional, with a key in `AI_HOUKAI_KEY`, `AI_HOUKAI_KEY_FILE` or `key_file` in
the config file (first line of the file; `houkai privacy keygen` prints a new
one). AES-256-GCM (`internal/encrypt`), in the formats of the Python
implementation, so either port reads what the other wrote (a fixture written
by the Python port is opened in the tests, and the reverse was checked by
hand):

- **Key.** 64 hex characters are the key itself: the working key for a salt
  is HMAC-SHA256(key, salt). Any other text is a passphrase, stretched with
  scrypt (N=2^14, r=8, p=1, 32 bytes) once per salt. scrypt is written out in
  `internal/encrypt/scrypt.go` (checked against RFC 7914 and `hashlib.scrypt`)
  so that the module takes no new dependency.
- **The journal.** A sealed line is
  `{"seq":N,"scope":"…","enc":"<base64(nonce12 ‖ ciphertext ‖ tag16)>","crc":"…"}`:
  number, collection and checksum in the clear, which is all numbering,
  rotation, `verify` and a store move need; `enc` seals
  `{ts, op, actor, id, before, after, meta}` with the additional data `j<seq>`,
  so a line moved to another number does not open. Lines written before the
  key was set stay readable; `houkai journal encrypt` seals them
  (`EncryptJournal`), `houkai journal decrypt` writes everything plain again
  and removes the key record. Snapshots written by a compaction are sealed
  like any line.
- **The key record.** `keycheck.json` beside the journal holds
  `{v, cipher: "AES-256-GCM", salt, check}`: a salt and a sealed known value
  (additional data `keycheck`), never the key. It is written at the first
  opening with a key, not by a read-only opening.
- **Exported archives.** A store with a key seals what `export` writes
  (`ExportOpts.Encrypt` false / `--plain` to opt out; true insists and fails
  without a key) and opens such an archive on import; `ImportOpts.Key` /
  `houkai import --key-file` is for one sealed with another key. Format:
  `AHKAIENC1\n`, salt (16), nonce prefix (7), then pieces of at most 1 MiB,
  each `length (4, big-endian) ‖ ciphertext ‖ tag`, with the nonce
  `prefix ‖ index (4) ‖ last (1)` and the magic as additional data, so a
  piece cannot be dropped, repeated, moved or the file cut short unnoticed.
  The gzip is built in memory and never touches the disk plain; an archive is
  opened whole before a row is read. `houkai info` says of a sealed archive
  that its header is sealed. The `export` journal entry carries
  `encrypted: true`.

**A wrong key fails clearly and writes nothing.** A store opened with another
key, or with none once the record exists, fails with an error matching
`encrypt.ErrKey` ("the journal in … is encrypted and no key was given: set
AI_HOUKAI_KEY or AI_HOUKAI_KEY_FILE", "the encryption key does not match the
one … was encrypted with") before anything is touched. A damaged record is
"not a usable key record"; a missing record beside sealed lines is "its key
record, keycheck.json, is missing: put that file back from a backup": neither
is replaced. The binaries check this, and a key file that cannot be read,
before the vector store is opened (`cli.CheckEncryption`, called from
`cli.CheckPrivacy`); `memory.OpenMemoryStore` returns the error, and
`memory.NewMemoryStore`, which has none to return, panics with it. An import
with the wrong key fails before any row is read. A journal read without its
key says so (`Journal.Read`) instead of taking its lines for damaged ones, and
a compaction refuses to fold them away.

**Not encrypted:** the vector store itself (the chromem-go files under the
store path hold every text and vector), the trash, the records beside the
store (ledger, registry, facts, feedback, co-recall, spool), and the
collection archives inside a backup, which are written plain also for a store
with a key (a backup is what is left when the key is lost; its files are
readable by their owner only). The journal files in a backup are copies, so
sealed lines stay sealed there, with `keycheck.json` beside them. Encryption
here keeps history and exports unreadable to someone who gets those files; for
the rest, encrypt the disk. A lost key cannot be recovered, and changing the
key is done by decrypting and encrypting again. `EncryptJournal` is on the
library and the CLI only.

### Backup and restore

A backup is a whole store at one moment: every collection and every file beside
it that cannot be made again. It is the only supported way to copy a store that
is in use; `cp -r` of a live store can catch a collection half-written.

**Layout** (the same as upstream's, so the two read each other's manifests):

```
<stamp>.ahkbak/            or one <stamp>.ahkbak.tar
  manifest.json            written last; a backup without it is incomplete
  collections/<name>.ahkai the exporter's output: plain, with vectors, superseded rows included
  sidecars/<file>          journal, trash, keycheck, erasure receipts, embedder records,
                           sources, entities, autolinks, corecall, maintenance state
```

Collections are exported, not copied as chromem files: the archive is engine
neutral, is checked row by row, and restores into a store of another layout.
The manifest (`format: "ai-houkai/backup"`, `version: 1`) records for each
collection its row count, embedder, journal scope and sidecar keys, and for
every file its SHA-256 and size; `journal_head_seq` is the journal head the
snapshot corresponds to. Go adds `engine: "chromem-go"` and, per collection,
`shared_key` (the maintenance state is keyed differently from the other
sidecars here). Nothing in a backup says where the store was: the embedder
record's store path is blanked and journal scopes are hashes.

**Consistency.** `MemoryStore.Backup` takes the write lock of every collection
*exclusively*, in name order, then the trash, link and journal locks in the
usual order, so no writer is between its collection write and its journal
entry. A writer that does not let go within the timeout (30 s) fails the backup
with `collection 'x' was being written for N s; try again, or go ahead without
waiting (--no-lock)`; `NoLock` copies without waiting and marks the manifest
`quiesced: false` with a warning. The work happens in `<name>.partial` and is
renamed (or tarred) at the end; a `backup` journal entry is appended after.

**Which files.** `internal/sidecar/registry.go` is the one list of what may lie
beside a store: each `Spec` says whether it is backed up, derived (recalls,
link index, wake-up snapshot: rebuilt), a lock, a process file, temporary, or
quarantined, and what must be rewritten when it moves (`scope`, `store`,
`collection`). `TestEveryFileBesideAStoreIsAccountedFor` fails when a busy
store leaves a file no spec claims: a new sidecar must be added there.

**Restore** (`memory.RestoreBackup`, CLI only: there is no remote restore,
because it replaces the files under a running server):

1. verify: manifest complete, known format and version, every file's digest and
   size; a tar member may not name a path outside the archive;
2. refuse: a target that holds a store without `Force`; a target another
   process is serving; an embedder other than the one that made the vectors
   (unless `RegenerateVectors` or `AllowEmbedderMismatch`); a backup whose
   journal is encrypted, without its key;
3. build in `<target>.restoring-<pid>-<ts>`: import each archive, compare the
   row count, place the sidecars under the keys of the new path, rewrite the
   journal's scopes (checksums recomputed), re-key the embedder record;
4. try the built store (open, count), then swap: the old store and its sidecars
   move to `<target>.pre-restore-<stamp>` and are never deleted; a failure
   while moving puts everything back;
5. the journal continues after `journal_head_seq`, a `restore_backup` entry is
   appended (a reset for `changes` readers), and the link index is rebuilt.

Derived files are not restored; they are made again on first use.

**Rotation and schedule.** `PruneBackups(dir, store, keep, autoOnly)` keeps the
newest `keep` complete backups *of this store* (by `store_id`) and leaves
others, incomplete ones and plain copies alone. Maintenance makes a backup
every `[maintenance] backup_every_secs` seconds (−1, off, by default) into
`backup_dir` (`~/.ai_houkai/backups`), keeps `backup_keep` (7) of those it made
itself, and records `last_backup_at`; a second collection's schedule that finds
a recent automatic backup of the same store only notes it. A failed backup is
reported (`backup FAILED: ...`) and does not count as made, so the next tick
tries again. It runs before the tick's jobs that delete.

**Surfaces.** MCP `backup(path?, tar?)`; `POST /backup` (token required, like
`/export`; a blank or unusable path is 400, a busy store 503); CLI
`houkai backup [create] [DEST] [--tar --keep N --no-lock --timeout S --label L]`
(DEST defaults to `~/.ai_houkai/backups`), `backup list [DIR]`,
`backup verify ARCHIVE`,
`backup restore ARCHIVE [--to PATH -c NAME... --force --regenerate-vectors --dry-run]`.
A copied store directory made by the older `houkai backup` is listed as
`legacy (unverified)` and is not restored by the command (exit 2, with the
`cp -r` to use). A backup is of the whole store and is refused within a scope.

### Feedback

`access_count` says how often a memory came back, not whether it was of use.
`MemoryStore.Feedback(ids, "helpful" | "unhelpful" | "wrong", opts)`
(`feedback.go`) records that, as two weights on the row that fade (`fb_pos`,
`fb_neg`, as of `fb_at`):

```
utility = (fb_pos + 1) / (fb_pos + fb_neg + 2)      0.5 when nobody said anything
```

- **It fades**, with a half-life of 90 days, and a memory holds at most 20
  signals' worth. A bounded number of opposite signals therefore turns any
  verdict around, a mistaken or hostile one included.
- **`wrong` counts three times** an `unhelpful`, and the reply suggests
  superseding or forgetting the memory. Nothing is removed by feedback alone.
- **One call** rates at most 50 memories; unknown ids are left out; `weight`
  (0 to 1, clamped, default 1) makes a signal count for less. It is one
  metadata write, no embedding, and one `feedback` journal entry per memory
  carrying the change it made, which is what `undo` takes back (what is left
  of it after fading, and only once).
- **It changes nothing by itself.** `HybridWeights.Utility` (the
  `utility_weight` recall knob, `--utility-weight` on `houkai eval`) and
  `decay.Engine.UtilityWeight` (`[maintenance.decay] utility_weight`) are 0 by
  default. In decay and eviction the factor is
  `max(0.1, 1 + uw × (2 × utility − 1))`.
- **Questions are private.** `query` is kept, in the journal, only with
  `feedback_log_queries` (`AI_HOUKAI_FEEDBACK_LOG_QUERIES`), redacted first
  under the privacy tier. `houkai eval harvest [--since 30d] [-o FILE]` turns
  those into a gold set.

Surfaces: the `feedback` tool, `POST /feedback`, `houkai feedback <id>...
--helpful | --unhelpful | --wrong [--weight W] [--query Q]`.
`FeedbackStatus()` (library only) is how many memories are rated and their
mean utility.

**Experimental.** On the committed gold set (see [Retrieval
evaluation](#internaleval--retrieval-evaluation)), with simulated feedback
that agrees with the answers, a weight of 0.05 moves nDCG@5 from 0.7334 to
0.7371; with feedback that contradicts them it falls to 0.7166. The harm is
several times the gain, the gain is below the 0.02 asked of a recommended
setting, and real feedback has not been measured. Measure on your own gold set
first.

### Known gaps

A gap is a question the store could not answer, kept so that the next search
for it finds "this is not known" instead of nothing (`internal/memory/gaps.go`).
Opening and closing by hand is ordinary; the two automatic halves are
experimental and off.

- **What it is.** A gap is an ordinary memory with `source = "gap"` and the tag
  `gap` (type semantic). There is no sidecar: it is journaled, exported,
  redacted and scoped like any other memory. `GapReport` is how it is shown:
  `{id, question, status: open|resolved, answered_by, opened_at, resolved_at,
  asked, tags}`; `asked` is `access_count + 1`.
- **Opening.** `GapOpen(question, tags, importance)` returns the gap and whether
  it is new. Asking an open gap again (same normalised text, compared after
  redaction under the privacy tier) stores nothing and counts one more asking.
  A closed gap can be asked again; that opens a new one.
- **Closing.** `GapResolve(gap, answer)` supersedes the gap by its answer, so
  the answer gets a `supersedes` link to the question, the gap leaves the
  working set, `restore` reopens it, and it reopens by itself when the answer
  is forgotten. A gap cannot answer a gap. Errors: `no gap '<id>'`,
  `answer_id '<id>' not found` (both not-found, HTTP 404).
- **Closing by itself (experimental, off).** With `gap_resolve` (config key;
  `true` = 0.65, or the similarity itself; `AI_HOUKAI_GAP_RESOLVE`;
  `StoreConfig.GapThreshold`) every write (`remember`, `remember_many`, diary,
  facts, ingested chunks) is compared with the open gaps (newest 500) by cosine
  of the stored vectors; the closest new row at or above the threshold
  supersedes the gap, journaled with actor `gaps`. Only trusted, unexpired rows
  of the gap's own scope may close one; a gap, a source card, or an
  untrusted/reported row never does. The write is stored and journaled first: a
  failure while closing is logged and never reaches the caller. Nothing is
  embedded twice.
- **Opening by itself (experimental, off).** With `gap_on_miss` (`true` = 0.3;
  `AI_HOUKAI_GAP_ON_MISS`; `StoreConfig.GapOnMiss`) a recall or pack made
  through a surface, whose first five results are all further than that from
  the query, opens a gap tagged `auto` (actor `gaps`). Not for a query of fewer
  than 3 or more than 60 words, a search narrowed by a filter (type, tag,
  min_importance, source, since/until, entity, as_of, exclude_tags,
  include_superseded, include_expired), a read with `touch=false`, an
  `auto_context` task, or a read-only store. At most 200 such gaps are open at
  once. A failure is logged and never reaches the recall.
- **Measuring.** `GapStatus` gives `{open, resolved, auto_resolve, threshold,
  auto_open, miss, auto_opened: {open, resolved}}`. `GapMatches(text,
  threshold)` lists the open gaps a text would close, changing nothing.
  `GapReplay(threshold, since)` replays the gaps closed by hand through
  automatic closing from the journal and the stored vectors (nothing is
  embedded): `{threshold, gaps, right, wrong, missed, answered_earlier,
  precision, recall}`.
- **Entry points.** MCP `gap_open(question, tags?, importance?)`,
  `gap_list(status?, limit?)`, `gap_resolve(gap_id, answer_id)` (standard and
  full profiles; answers carry `ok`). HTTP `POST /gaps` (201 new, 200 asked
  again), `GET /gaps?status=&limit=`, `POST /gaps/{id}/resolve {answer_id}`.
  CLI `houkai gap open|list|resolve|check`, `houkai eval gaps [-t ...]
  [--since] [--json]`, and `houkai eval harvest --gaps` (gold-set lines
  `{query, relevant_ids, tags: ["gap"]}` from gaps closed by hand whose answer
  still exists; gaps the store closed itself are left out).
- **Limits.** `gap list --status` has no `-s` shorthand (`-s` is the store
  path on every command). Gaps are not part of `stats`, `wakeup` or the change
  feed beyond being memories.

### Implicit feedback

Experimental, off by default (`implicit_feedback = true`,
`AI_HOUKAI_IMPLICIT_FEEDBACK`; `StoreConfig.ImplicitFeedback`;
`internal/memory/implicit.go`). What an agent does with the results of a recall
becomes weak feedback, journaled as `feedback` entries with actor `implicit`
and `meta.via = "implicit:<how>"`, so it fades, is capped, shows in history and
can be undone like any other.

| how | signal | weight | when |
|---|---|---|---|
| `opened` | helpful | 0.25 | a result is fetched by id (`get`, `GET /memories/{id}`, `show`) |
| `linked` | helpful | 0.5 | a result is linked to something |
| `echoed` | helpful | 0.25 | a new memory is within cosine 0.6 of a result (stored vectors; nothing embedded) |
| `superseded` | unhelpful | 0.5 | a result is superseded |
| `forgotten` | unhelpful | 0.5 | a result is forgotten (said before it goes) |
| `reasked` | unhelpful | 0.1 | the question is asked again in other words within 2 minutes (word overlap ≥ 0.5): for the results not used and not returned again |

- The surfaces tell the store: `NoteRecall`/`NoteRecalled`/`NotePacked`/
  `NotePackedTask` after a recall, pack or auto-context (not with
  `touch=false`), `NoteUse(ids, how)` and `NoteWrite(ids)`/`NoteWritten`. The
  store's own methods do not, because they are also called from inside.
- A use is credited only for a result a recall showed in the same scope within
  the last 10 minutes, once per recall. The first 5 results of a recall and the
  first 20 of a pack count as read. The last 64 recalls are remembered.
- A server keeps them in memory. The CLI, where every command is a process,
  keeps them in `recalls.<store-key>.json` beside the store
  (`StoreConfig.KeepRecallsOnDisk`, set for actor `cli`; mode 0600, written
  under `<file>.lock`): ids, times, the scope's hash and hashes of the words
  asked, never a question, and nothing older than 10 minutes. A damaged file is
  set aside and started again. So feedback drawn through the file carries no
  `query`; in a server it carries one only with `feedback_log_queries`
  (redacted under the privacy tier).
- With it off, nothing is recorded, journaled or written.
- `houkai eval signals [--since 30d] [--json]` holds the drawn signals against
  the last thing said outright about the same memory (`{explicit, implicit,
  by: {how: {signals, compared, agree, rate}}, compared, agree, rate}`).
  `eval harvest` leaves drawn feedback out unless `--implicit`.
- `ImplicitStatus()` reports `{enabled, recalls, signals}` for this process.

### Distilling a conversation

Filing a transcript keeps all of it and finds little: the line that mattered
sits among fifty that did not. `MemoryStore.DistillTurns(turns, model, opts)`
(`internal/memory/distill.go`) asks a language model for the few statements
worth keeping and decides for each what the store should do:

| Route | When | Applying it |
|---|---|---|
| `add` | nothing like it is known | `remember` |
| `update` | it contradicts a memory | `remember`, then `supersede`: the old memory stays, with its history |
| `merge` | it is about the same thing as a memory and adds to it | the text is appended to that memory, which keeps its id |
| `noop` | the store says it already: inside an existing memory, or nearly identical (cosine ≥ 0.95) | nothing |

- **The model extracts; the store routes.** Routing uses the rules that find
  conflicts on a write (same type, overlapping tags, cosine at or above the
  store's conflict threshold) against the 12 nearest live memories, so it is
  repeatable and costs no second call. Those rules see a contradiction only
  where there is a negation or a polarity; `Judge` (`--judge`) asks the model
  to choose among the up to three memories nearest each fact (cosine ≥ 0.30)
  instead, and an answer naming something it was not shown leaves the rule's
  route in place.
- **Plan, then apply.** `DistillTurns` returns a `DistillPlan` and writes
  nothing unless `Apply`; `ApplyDistill(plan)` carries one out, edited or not.
  Each entry is checked against the store as it is at that moment: a fact
  known in the meantime is left (`unchanged`), and an `update` or `merge`
  whose memory has changed, gone or been superseded since is counted as
  `stale` and not applied. Distilling the same conversation again plans only
  `noop`, and applying a plan twice writes nothing. Writes run under actor
  `distill` and are not stopped halfway by a cancelled context.
- **What is never changed from here:** facts (they have their own history),
  chunks of an ingested document and their cards.
- **Trust.** What is added is `reported` by default: a model said so, not the
  user. A merge lowers the memory it adds to accordingly.
- **The conversation is data.** Both prompts say so, replies are parsed as JSON
  and everything beyond a list of short strings is dropped. On the CLI the
  conversation leaves the machine only for a local model or with
  `--accept-external-llm`, like every other model feature. Under the privacy
  tier facts are redacted before they are compared.
- **Bounds.** At most 40 facts of 400 characters, from the last six
  8,000-character pieces of the dialogue.

`houkai distill propose talk.jsonl [--judge --type --tag --trust --source
--max-facts --out distill.plan.json --apply]` reads any transcript
`houkai ingest` reads, or plain `role: text` lines, prints the routes and
writes a plan; `houkai distill apply <plan>` carries it out. Like topics and
fact normalisation it is on the library and the CLI only: the MCP and HTTP
servers hold no model.

### Saying so in a packed block

A store may hold both sides of a contradiction: `on_conflict` is `ignore` by
default, and a pair found later is not resolved by finding it. Packed into one
block they reach a model as two facts that agree. `RecallPack` with
`SurfaceConflicts` (`pack_conflicts.go`) compares the memories it packed, by
the conflict rules and their stored vectors (read once, every pair compared),
and adds a line per contradicting pair:

```
- (conflict) "We deploy on Fridays." and "We do not deploy on Fridays." contradict each other; the second is newer.
```

- **It chooses nothing.** The same memories are packed in the same order as
  without it; neither side is dropped, and the note takes no side beyond saying
  which is newer (by `valid_from`, else by when it was stored). Each quote is
  cut to 80 characters.
- **The notes are paid for.** Each comes out of what is left of the token
  budget after the memories. One that does not fit is left out (a shorter one
  further on may still fit); `conflicts` in the answer lists every pair either
  way (`{a, b, reason, similarity}`), and `conflicts_noted` says how many are
  in the text.
- **Contradictions only.** Duplicates are what `dedup_threshold` and
  `diversity` are for.
- **Off by default**, and a response says nothing about conflicts unless asked:
  `surface_conflicts` on the `recall_pack` tool and `POST /recall_pack`,
  `houkai pack --surface-conflicts`. `auto_context` does not offer it.

### Links from co-recall

Off by default (`corecall = true`, `AI_HOUKAI_CORECALL`;
`StoreConfig.Corecall`; `internal/memory/corecall.go`). Each recall notes which
of its best five results appeared side by side, source cards left out, in a
sidecar of counts, `corecall.<key>.json`. Nothing is linked by that:

- `SuggestLinks(basis="corecall")` / `PlanCorecallLinks(minCount, maxLinks,
  maxPerMemory)` proposes `related` links for the pairs seen together at least
  `min_count` times (3), strongest first: by how often, then by how much of the
  two memories' recalls were shared. Pairs already linked either way, by
  anyone, are left out; the later memory points back at the earlier one.
- `ApplyLinkPlan` creates the links left in the plan. A co-recall plan is
  checked link by link, so `force` does not apply to it.
- A link on a row carries no origin, so these are recorded beside the links
  made from shared names (`autolinks.<key>.json`), marked as coming from here.
  That record is their namespace: `PruneCorecallLinks` takes exactly these
  links away again and never one made by hand.
- The counts are an estimate. A long-lived process writes them every 5 s and
  as it stops; two processes writing at once may lose a few, and a crash loses
  the last seconds. At most 5000 pairs are remembered; the least seen are
  forgotten first. A read-only store counts nothing.

Surfaces: `suggest_links(basis="corecall", min_count?)` and `apply_links` on
MCP, `POST /links/suggest {"basis": "corecall"}` and `POST /links/apply`,
`houkai links suggest --corecall [--min-count 3]`, `links apply`,
`links prune-auto --corecall`. Experimental: upstream measured no gain from
such links on the committed gold set, and this port has not measured it
separately.

### Sidecar files

Named by `internal/sidecar`, keyed by a hash of store path and collection, and
listed in `sidecar.Specs` (`registry.go`), which a backup, a restore and the
deletion of a collection go by. All sit beside the store (in its parent
directory) except the spool, which is under `~/.ai_houkai/spool/`
(`AI_HOUKAI_SPOOL`) so a hook finds it without knowing the store.

| File | Holds | In a backup | If lost |
|---|---|---|---|
| `journal.log`, `journal-*.log[.gz]` | the audit journal and its archives | yes | history, undo and the change feed before that point |
| `journal.seq` | the next journal number, for a journal that starts afresh | yes | taken from the journal files |
| `trash.jsonl.gz` | soft-deleted memories | yes | what was in the trash |
| `keycheck.json` | that the journal is encrypted, and a way to check a key | yes | sealed journal lines cannot be opened, and the store refuses to open: put it back from a backup |
| `erasure-*.json` | the receipt of an erasure | yes | the record that it happened |
| `embedder.<key>.json` | the embedding model | yes | adopted again on next use |
| `sources.<key>/` | ingest manifests, per scope | yes | rows stay; the next ingest matches them by text |
| `entities.<key>.json` | your registry of names | yes | your corrections |
| `autolinks.<key>.json` | which links were automatic (shared names, co-recall) | yes | they count as yours |
| `corecall.<key>.json` | how often memories were recalled together | yes | the counts start again |
| `maintenance_state.<key>.json` | when each scheduled job last ran | yes | every job is due |
| `links.<key>.json` | that incoming links are indexed | no | reads scan until the next tick rebuilds it |
| `wakeup.<key>.md` | the session-start block | no | rebuilt by the next drain |
| `recalls.<key>.json` | what the CLI showed in the last ten minutes, for implicit feedback; ids and hashes, no text | no | uses of those results are not credited |
| `journal.compact` | the plan of a compaction in progress | no | present only while one runs |
| `write.<key>.lock`, `write.<key>.gate.lock`, other `*.lock` | nothing; writers and whole-store operations lock them | no | made again |
| `maintenance.<key>.pid`, `maintenance.log`, `.write-in-flight.<key>.*` | a running process, or what one left | no | — |
| `*.corrupt-*`, `*.rebuild.ahkai` | what could not be read, kept for a person to look at | no | — |

### `internal/eval` — retrieval evaluation

`internal/eval` scores a ranking against a gold set; it is reached from
`houkai eval <goldset.jsonl>` (also `houkai eval run`) and the read-only
`eval_recall` MCP tool.

Gold sets are JSONL, one case per line. A case has exactly one of
`relevant_ids` (8-char prefixes accepted), `judgments` (graded 0..3), `spans`
or `expect_no_results`, and may carry `k`, `min_cosine`, `type`, `tag`,
`source` and `tags`. An id or span that names nothing is an error, not a zero
score, because a typo would otherwise look exactly like a ranking regression.
Recall runs without touching, so evaluating never perturbs access counts or
recency.

- **Metrics:** recall@k, precision@k, MRR, MAP, nDCG@k, hit rate,
  no-result accuracy and latency.
- **`spans`** name an answer by what it says, not by id:
  `{"source": "docs/api.md", "text": "five attempts"}` is any memory filed
  from that source whose text contains that text (whitespace collapsed), so a
  gold set survives rechunking. `eval_recall` resolves them against the store
  too.
- **By tag.** `--tag` scores the cases of one tag; `--by-tag`
  (`eval.MetricsByTag`) adds a table over the cases of each, which is how a
  set says *which kind of question* a ranking is weak at. The MCP tool reports
  the whole set only.
- **Baselines.** `--write-baseline FILE` records a run;
  `--check-baseline FILE [--tolerance 0.02]` exits 1 when a gated metric fell
  below it.
- **From use.** `houkai eval harvest [--since 30d] [--gaps] [--implicit]
  [-o FILE]` makes gold-set lines from feedback that kept its question
  (`feedback_log_queries`), and from gaps closed by hand; `eval gaps` and
  `eval signals` measure the two experimental features (see [Known
  gaps](#known-gaps), [Implicit feedback](#implicit-feedback)).

#### The committed gate

`internal/eval/testdata/` holds upstream's fixture: a corpus with precomputed
vectors (`corpus.ahkai`, from `all-MiniLM-L6-v2`, so the gate needs no model),
a gold set split into dev and test, and `baseline.json`. `gate_test.go` scores
six configurations against it and fails when one falls below the baseline
(`TestRankingHasNotRegressed`), holds every kind of question to its own
baseline with tolerance 0.05 (`TestNoCategoryHasRegressed`), and holds the
ranking to the Python port's recorded metrics to 1e-6
(`TestRankingMatchesThePythonPort`), so the two ports cannot drift apart
inside the tolerance.

The set has 317 queries over 485 memories, each of one kind: paraphrase,
entity, span, lexical (exact identifiers), multihop (answers one link away),
temporal (one of several dated reports) and noanswer. The corpus is invented:
the numbers compare configurations with each other, they do not predict your
store. On the test split:

| Configuration | hit rate@5 | recall@5 | nDCG@5 |
|---|---|---|---|
| semantic | 0.760 | 0.739 | 0.646 |
| hybrid | 0.827 | 0.804 | 0.733 |
| hybrid + RRF | 0.764 | 0.740 | 0.659 |
| hybrid + entity weight 0.15 | 0.827 | 0.804 | 0.732 |
| hybrid + source cards | 0.827 | 0.806 | 0.735 |
| hybrid + graph 0.15 (`memory.GraphWeights()`) | 0.861 | 0.841 | 0.758 |

**Graph tuning.** The graph spread used to run 3 steps at damping 0.5, set by
intuition. With the gate to measure against it now takes its shape from the
weights — `HybridWeights.GraphDamping` and `GraphIters`, 0.85 and 1 by default
(`DefaultGraphDamping`, `DefaultGraphIters`; damping must lie in [0, 1], and
there are at most 50 steps). `memory.GraphWeights()` is the default profile with the graph term
at 0.15: it lifts multi-hop nDCG@5 from 0.166 to 0.271 with no kind down
(`TestTheGraphProfileEarnsItsRecommendation`). It is a recommendation, not the
default — the graph weight stays 0 — because it rests on the links being good
ones. It only reorders the pool; reaching an answer the search did not return
takes graph expansion.

### Runtime metrics

`Stats` reports content; `Metrics` is the operational view — process-local
counters and recall latency since the store object was created:
`uptime_seconds`, `count`, `calls` per op, `recall_latency_ms` (`count`,
`sum`, `avg`, `max`, `p50`/`p95`/`p99` over the last 1024 recalls) and
`recall_stage_ms`. In memory, per process, reset on restart.
Exposed as the `metrics` MCP tool, `GET /metrics` and `houkai metrics`.

**Where recall spends its time.** `recall_stage_ms` splits the latency by
stage (`stagetimer.go`): `query` (embedding the question and the vector
search), `lexical`, `score`, `expand`, `rerank`, `select`, `touch` and
`context`, each `{count, sum, avg, max}`. A stage that did not run in a call
records nothing, so each count says how often it ran. Stages are counted also
for a recall that failed part-way.

**Prometheus.** `GET /metrics?format=prometheus` and `houkai metrics
--prometheus` render the same numbers in the text exposition format, written
by `internal/prometheus` with no client library. Durations are in seconds.

| Metric | Type | Labels |
|---|---|---|
| `ai_houkai_uptime_seconds`, `ai_houkai_memories` | gauge | |
| `ai_houkai_calls_total` | counter | `op` |
| `ai_houkai_recall_latency_seconds` (+ `_sum`, `_count`) | summary | `quantile` |
| `ai_houkai_recall_latency_max_seconds` | gauge | |
| `ai_houkai_recall_stage_seconds_sum`, `…_count` | summary | `stage` |
| `ai_houkai_recall_stage_max_seconds` | gauge | `stage` |
| `ai_houkai_quota_max_memories`, `ai_houkai_quota_used_memories` | gauge | only when a cap is set |
| `ai_houkai_quota_evicted_total`, `ai_houkai_quota_rejected_total` | counter | only when a cap is set |

The MCP `metrics` tool stays JSON: a scraper speaks HTTP. Any other `format`
is a 400.

### Input hardening and readiness

- **Half a character.** A text that is not valid UTF-8 is refused by the store
  (`encodable`, `roughinput.go`): `<param> has a broken character at position
  N (not valid UTF-8)`. The journal, an export and every embedder speak JSON,
  which replaces such bytes, so the row, its content hash and its vector would
  each be of a different text. The HTTP server also refuses a JSON body that
  is not UTF-8 or carries one half of a surrogate pair as an escape (400),
  which Go's decoder would otherwise replace with U+FFFD without a word. Over
  MCP that cannot be refused: the SDK's decoder has substituted the character
  before a handler sees it.
- **Numbers that are not numbers.** NaN and the infinities are refused where a
  range check would let them through (`finite`, `unit`, `finiteWeights`): an
  importance, every hybrid weight. Over HTTP a count too large for an int is
  read as "as many as there are", not as an overflow.
- **Failures say little.** A 500 body is `{"error": "internal server error",
  "request_id": "<12 hex>"}`; the cause is in the server's log under that id.
  An embedder that refused a text is a 400; an embedder that is down is a 503
  `the embedding service is not available`, its address kept in the log.
  A path the file system refuses on `/export`, `/import` or `/backup` is the
  caller's 400, a full or failing disk is not.
- **`/ready` has a deadline.** The embedder probe runs on a goroutine of its
  own with at most one in flight, and `/ready` waits for it
  `AI_HOUKAI_READY_TIMEOUT` seconds (environment only, default 5; a value that
  is not a positive number means 5). An embedder that has not answered by then
  is reported not ok (503) instead of holding the probe; later callers wait
  only for what is left of the deadline. A ready answer is cached for 5 s, a
  not-ready one for 1 s. The deadline is on the HTTP route only, as upstream;
  the `ready` MCP tool waits for the embedder.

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

A tick also does three newer jobs: a scheduled **backup** of the whole store
(`backup_every_secs`, off by default; before anything that deletes), the
**link index** of a collection that has none (`links_reindex`, on; skipped in
a scoped store), and an **eviction** when a cap was lowered below what is
stored and the policy is not `reject`. The `maintenance_tick` answer carries
`backup_path`, `links_indexed` / `links_error` and `evicted` / `quota_error`;
the CLI summary says `backup FAILED: …` when one failed. Decay takes
`utility_weight` beside `frequency_weight`.

### `internal/mcpserver` — MCP surface

Wraps `mark3labs/mcp-go`. 64 tools, 4 MCP resources, 3 resource templates and
6 prompts:

```
remember        remember_many   recall          recall_pack     auto_context
get             edit            forget          list_recent     stats
metrics         ready           history         state_at        get_at
versions        link            unlink          neighbors       subgraph
find_path       find_conflicts  supersede       restore         merge
list_tags       rename_tag      merge_tags      delete_tag      trash
trash_list      trash_restore   trash_purge     purge_expired   undo
nuke            journal_tail    changes         compact_journal maintenance_tick
eval_recall     export          import          backup          ingest
list_sources    forget_source   checkpoint      diary_write     diary_read
wakeup          spool_status    fact_assert     fact_retract    fact_query
fact_timeline   suggest_links   apply_links     feedback        gap_open
gap_list        gap_resolve     pii_scan        erase_scope
```

Every handler converts inputs via `req.GetString/GetFloat/...`, calls the
corresponding `MemoryStore` method, and returns a JSON text result via
`jsonText`. `ConflictError` is unwrapped so callers see
`{stored: false, conflicts: [...]}` rather than an opaque error.

These 64 tools keep the tool names of the Python AI-Houkai, so MCP clients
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

Argument shapes are checked in one place (`args.go`) before a handler runs, so
a list given as a lone string or a weight that is not a number comes back as
`{error}` in the same words from every tool. A write that does not fit under
a cap answers `{"stored": false, error, code: "quota_exceeded", used, max}`.
The scope of an MCP server is its process's (`AI_HOUKAI_OWNER_ID` /
`_AGENT_ID` / `_SESSION_ID`), never a tool argument.

#### Resources and prompts

Next to the tools, which the model calls, MCP has resources, which a client
attaches, and prompts, which a user picks (`resources.go`, `prompts.go`).

| Resource | Holds | Type |
|---|---|---|
| `houkai://wakeup` | what a new session starts with | markdown |
| `houkai://pinned` | the standing instructions | markdown |
| `houkai://recent` | the 20 newest memories, one line each | markdown |
| `houkai://stats` | what the `stats` tool answers (the resource calls the tool's handler, so the two cannot drift), and the quota if there is one | JSON |
| `houkai://memory/{id}` | one memory, by its exact id | template |
| `houkai://diary/{agent}` | an agent's latest 10 diary entries | template |
| `houkai://facts/{subject}` | what holds about a subject now | template |

| Prompt | Asks the agent to | Needs |
|---|---|---|
| `recall-first` | look in memory before starting a task | `auto_context` |
| `checkpoint-session` | save what this session decided and learned | `checkpoint` |
| `remember-decision` | record one decision with its reason | `remember` |
| `what-do-you-know` | say what memory holds on a topic | `recall`, `fact_query` |
| `review-conflicts` | go through contradictions with the user | `find_conflicts`, `supersede` |
| `curate-topic` | tidy the memories on a topic | `recall`, `supersede`, `link` |

Reading a resource changes nothing: no access is counted and nothing is
journaled, so a client that refreshes one does not keep it from decaying. It
is read under the store lock, like a tool call. Text from memory is fenced as
recorded data and held to 800 tokens, because a resource goes into the context
whole. A prompt quotes no memory; it names the tools to call. The prompt texts
are in `internal/mcpserver/mcp_prompts.json`.

`internal/capabilities/mcp_surface.json` says which profile offers which: the
`core` profile has `houkai://pinned`, `houkai://wakeup`, `recall-first` and
`checkpoint-session`; `standard` and `full` have everything. A prompt whose
tools the active mode hides (read-only, or a narrower profile) is hidden with
them, and a listed-out resource or prompt that is asked for anyway is refused.
`parity.json` lists the resources, templates and prompts
(`mcp_resources`, `mcp_resource_templates`, `mcp_prompts`) and `internal/parity`
holds the server to it.

#### Change notifications

A client that has attached `houkai://pinned` to a conversation wants to know
when it is stale. `internal/mcpserver/notify.go` tells it, from the change feed:

```
journal ──▶ changeWatcher.look() ──▶ urisFor(change) ──▶ notifications/resources/updated {uri}
            every AI_HOUKAI_NOTIFY_INTERVAL s,            to each session that sent
            only while somebody is subscribed             resources/subscribe for that uri
```

| A change to | Touches |
|---|---|
| any memory (stored, edited, forgotten, restored) | `houkai://memory/{id}`, `houkai://recent`, `houkai://stats`, `houkai://wakeup` |
| a pinned one, before or after | also `houkai://pinned` |
| a diary entry | also `houkai://diary/{agent}` |
| a fact | also `houkai://facts/{subject}` |
| a link | `houkai://memory/{id}` and `houkai://stats` |
| everything (`nuke`, an erasure, a restore, a compaction or a journal that lost the reader's place, a backlog over 20 pages of 500) | the four fixed resources |

- The server declares `resources.subscribe: true` and never `listChanged`: the
  lists of tools, resources and prompts do not change while a server runs.
- **Fed from the journal, not from the tool calls**, so a change made by the
  CLI, the HTTP server or a hook draining its queue is told too. The journal of
  another collection in the same file is not this one's.
- **It says that, not what.** A notification carries the address; the client
  reads the resource again. Nothing is replayed: the watcher takes its place at
  the journal's head when the first client subscribes, and a client that was
  away reads again when it returns. Changes of one interval are coalesced: an
  address is told once per look however many changes touched it.
- **No cost when nobody listens.** One goroutine reads the feed (under the
  store lock, like a tool call; the lock is released before anybody is told).
  It starts with the first subscription and ends with the last, or when the
  session is unregistered, so an unsubscribed server reads nothing and runs
  nothing. `Serve` waits for it to end before returning.
- **The mode holds.** Any address may be subscribed to, as the protocol asks,
  but a session is told only of resources `capabilities.RefuseSurface` lets the
  server's profile read (the core profile: `houkai://pinned` and
  `houkai://wakeup`). A read-only server still tells: reading is allowed, and
  somebody else may write.
- At most 1024 distinct addresses are kept; a subscription beyond that is
  acknowledged and not kept.
- `AI_HOUKAI_NOTIFY_INTERVAL` is the seconds between looks (default 1, least
  0.05); `0` switches notifications off (subscriptions are acknowledged and
  nothing is watched). A value that is not a non-negative number stops
  `ai-houkai-mcp` from starting. `mcpserver.WithNotifyInterval` sets it in code.

**Left out:** after a reset only the four fixed resources are announced, not
each subscribed `memory`, `diary` or `facts` address, so follow `houkai://stats`
beside them. A store without a journal has no feed: every look says the four
fixed resources changed. The 2026 protocol's `subscriptions/listen` is not
served (mcp-go 0.54 has `resources/subscribe` only). A notification that does
not fit the session's outgoing queue (100) is dropped, not retried. The HTTP
server has `GET /changes?wait=` for the same purpose and no push.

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

Statuses beyond the usual 400/404/405: `403` with `code: "read_only"` or
`"not_in_profile"` from the capability gate, `409` for the store's own
read-only refusal and for a conflict on `POST /memories`, `429` for a
seventeenth waiting `GET /changes`, `503` with `code: "busy"` when a
whole-store operation could not get the store to itself, `503` when the
embedder is down, and `507` with `code: "quota_exceeded"`, `used` and `max`
when a write does not fit under the cap. A `500` carries a request id and
nothing of the cause (see [Input hardening and
readiness](#input-hardening-and-readiness)).

`X-Houkai-Owner`, `X-Houkai-Agent` and `X-Houkai-Session` narrow one request
to a scope (`scope.go`): the server swaps its store for a view while it holds
the store lock. `/export`, `/import` and `/backup` read and write the
server's own file system and are served only by a server with a token.

Exposed two ways, symmetric with the MCP server: `houkai serve` (reuses the
CLI-selected store, sets actor `"http"`) and the env-configured
`cmd/ai-houkai-serve` binary (`AI_HOUKAI_HTTP_{HOST,PORT,TOKEN}`). Binds
`127.0.0.1` by default. Driven in tests by a real `httptest.Server`.

### `internal/cli` — CLI front-end

`cobra` root + subcommands (114 leaves: 41 plain commands plus the groups
`backup {create,list,verify,restore}`, `collections {list,create,delete,copy}`,
`diary {write,read}`, `distill {propose,apply}`,
`entities {show,add,alias,block,backfill}`, `eval {run,harvest,gaps,signals}`,
`fact {assert,retract,query,timeline,normalize plan|apply}`,
`gap {open,list,resolve,check}`, `install {claude-code,cursor,opencode}`,
`journal {tail,show,undo,undo-last,verify,compact,encrypt,decrypt}`,
`links {suggest,apply,prune-auto,reindex}`,
`maintenance {tick,run,start,stop,status}`,
`privacy {check,scan,erase,keygen}`, `quota {status,plan,evict}`,
`sources {list,forget}`, `spool {status,drain,retry-failed}`,
`tags {list,rename,merge,delete}`, `topics {propose,apply}` and
`trash {put,list,restore,purge}`). The root's `PersistentPreRunE` is where the real work happens: it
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

Before a store is opened the root runs `cli.CheckPrivacy` (which calls
`cli.CheckEncryption`): a privacy tier that is not in effect, a key file that
cannot be read or a key that does not match the journal stops the command
before the vector store is touched. The global `--owner`, `--agent` and
`--session` flags (each winning over `AI_HOUKAI_OWNER_ID` / `_AGENT_ID` /
`_SESSION_ID`) open the store within a scope. A long-lived command flushes the
co-recall counts as it stops. Exit codes: 1 for a failure, 3 for a write
refused by the quota (`cli.ExitCode`), 2 for a legacy backup `backup restore`
will not restore; `links reindex --check`, `eval --check-baseline` and an
incomplete `privacy erase` exit non-zero.

Validity is set from the CLI too: `remember --valid-from/--valid-until`,
`edit <id> --valid-from/--valid-until` (which leaves the editor closed and
changes only the window; `0` clears a bound), and `recall` / `pack --as-of`
for what was true at a moment. All take an ISO date, an epoch or a span such
as `7d` (`validity.go`).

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

Session hooks are installed per client by `houkai install <client> --hooks`
and removed by `--remove-hooks`; `--verify` and `--print` keep their meaning:

| Client | Where | How |
|---|---|---|
| Claude Code | `~/.claude/settings.json` (project: `.claude/settings.json`; `--settings` names the file) | hook groups appended to the user's own |
| Cursor | `~/.cursor/hooks.json` (project: `.cursor/hooks.json`; `--hooks-path`) | entries appended, `"version": 1` added to a new file |
| OpenCode | `~/.config/opencode/plugins/ai-houkai.js` (project: `.opencode/plugins/ai-houkai.js`; `--hooks-path`) | one plugin file of ours, pointed at this store |

A hooks file is the user's own, so it is edited as an ordered object: others'
entries stay where they are, ours are recognised by the command they run and
replaced. The store is named in the hook command because a hook gets no env
block. The OpenCode plugin starts with a marker line (`// ai-houkai plugin
v…`); a file without it is someone else's and is neither replaced nor removed.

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

### `client` — typed HTTP client

`github.com/nexusriot/ai-houkai-go/client` is a Go client for `houkai serve`,
the port of upstream's `ai_houkai/client.py`. It is the one public package of
the module besides the commands, and it imports the standard library only: a
program that talks to a server links nothing of the store, the vector backend
or the MCP SDK. `TestItNeedsNothingButTheStandardLibrary` holds that.

```go
houkai, err := client.New("http://127.0.0.1:8077", client.WithToken(token))
mem, err := houkai.Remember(ctx, "The staging cluster runs in Frankfurt",
    &client.RememberOptions{Tags: []string{"infra"}})
found, err := houkai.Recall(ctx, "where is staging", &client.RecallOptions{K: 3})
```

**One method per route.** `client.Routes` maps each method name to its
`"METHOD /path"`; `internal/parity/client_test.go` holds the table against
`parity.json` (`http_routes`) in both directions and, by reflection, against
the method set of `*client.Client`, so a route added to the server without a
method fails the build. Methods are named as the MCP tool that does the same
(`Remember`, `RecallPack`, `GapOpen`, `EraseScope`, `PIIScan` ...); the two
that have no tool are `Health` and `RecallGet` (the GET twin of `Recall`).
`TestClientEveryRouteAnswers` calls every method against the real
`internal/httpserver` handler and checks that every manifest route was reached.

**Arguments.** A method takes `ctx` first, then what the route requires, then
a pointer to an options struct (nil for none) whose JSON tags are the server's
field names. A field at its zero value is not sent, so the server's default
applies; where zero or false is itself a value the field is a pointer
(`client.Ptr(false)`). An empty non-nil slice is sent as `[]`. Every options
struct has `Extra map[string]any`, sent along unchanged (a nil value as JSON
`null`), so an option the server gains is usable before the package knows it;
`Client.Do(ctx, method, path, query, body, out)` reaches a route it does not
know at all. In a query string a bool is `true`/`false` and a list is joined
with commas; an object (`expand`) cannot be sent that way and is refused
before the request is made. Path ids are escaped as one segment.

**Answers.** Answers with a settled shape are small structs of the package
(`Memory`, `Stored`, `Batch`, `Recalled`/`Hit`, `Pack`, `Neighbors`, `History`,
`Journal`, `ChangePage`, `Gap`/`Gaps`, `Health`, `Readiness`, `State`); the
rest are `client.Object` (`map[string]any`), the server's JSON as it is.
Special cases, as upstream: `Get` returns `nil, nil` for an unknown id;
`Ready` treats 503 as an answer (`Ready: false`), not an error;
`Metrics(ctx, "prometheus")` returns the text exposition in `Metrics.Text`,
any other format the JSON in `Metrics.Values`; `EraseScope` always sends
`apply`.

**Errors.** An error status is a `*client.Error` with `Status`, `Message` (the
server's `error`), `Code` (`read_only`, `not_in_profile`, `quota_exceeded`,
`busy`), `Hint`, `RequestID` (the id of a 500 in the server's log), `Used`/`Max`
(the counts of a 507 `quota_exceeded`) and `Body` (everything sent, or the text
of a non-JSON answer such as a proxy's error page). Helpers: `IsNotFound`,
`IsUnauthorized`, `IsReadOnly` (403 `read_only`, or the store's own 409),
`IsQuotaExceeded`. No answer at all (refused connection, timeout, not HTTP) is
a `*client.ConnectionError` that names the method and URL without its query
string and unwraps to the cause, so `errors.Is(err, context.DeadlineExceeded)`
works.

**Connection.** `New(baseURL, opts...)`: `""` is `http://127.0.0.1:8077`; the
address must be http(s) with a host and no query or fragment. Options:
`WithToken` (sent as `Authorization: Bearer`), `WithTimeout` (default 30 s, for
the whole request), `WithOwner`/`WithAgent`/`WithSession` (the
`X-Houkai-Owner`/`-Agent`/`-Session` scope headers, sent as UTF-8),
`WithTrustEnv`, `WithTransport`. The client reads no environment variable, as
upstream's does not: the token and address are the caller's to pass. Proxies
from the environment are not used unless `WithTrustEnv`. Redirects are not
followed (one would carry the token elsewhere); the 3xx comes back as an
`*Error`. Nothing is retried: whether a write that got no answer happened is
for the caller to decide. `Changes` with `Wait` gives the request the wait plus
10 s when that is longer than the client's timeout; a shorter deadline on the
caller's context still wins. Answers over 256 MiB are refused.

**Limits.** `GET /recall` reads fewer knobs than `POST /recall` (no fusion,
weights, diversity, expand); `RecallGet` sends what it is given and the server
ignores the rest. Export, import and backup paths are the server's, and those
routes need a server with a token.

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

Keys added with the features above (each section says what its key does):

| Key | Env | Default | For |
|---|---|---|---|
| `privacy` | `AI_HOUKAI_PRIVACY` | `"off"` | the privacy tier: `off` / `tag` / `redact` |
| `pii_kinds` | `AI_HOUKAI_PII_KINDS` (comma-separated) | every kind but `ip` | the kinds the scanner looks for |
| `key_file` | `AI_HOUKAI_KEY_FILE`; `AI_HOUKAI_KEY` holds the key itself and wins | none | encryption at rest; the key is never in the config file |
| `feedback_log_queries` | `AI_HOUKAI_FEEDBACK_LOG_QUERIES` | `false` | keep the question with feedback |
| `corecall` | `AI_HOUKAI_CORECALL` | `false` | count which memories are recalled together |
| `gap_resolve` | `AI_HOUKAI_GAP_RESOLVE` | off; `true` = 0.65, or a similarity in (0, 1] | close a gap by its answer |
| `gap_on_miss` | `AI_HOUKAI_GAP_ON_MISS` | off; `true` = 0.3, or a similarity | open a gap when a recall finds nothing close |
| `implicit_feedback` | `AI_HOUKAI_IMPLICIT_FEEDBACK` | `false` | feedback drawn from use |
| `[quota] max_memories` | `AI_HOUKAI_MAX_MEMORIES` | 0 (none) | the cap |
| `[quota] policy` | `AI_HOUKAI_QUOTA_POLICY` | `"reject"` | `reject` / `decay` / `lru` |
| `[quota] headroom`, `protect_types` | | 0.9, `["procedural"]` | how far an eviction goes, and what it never takes |
| `[maintenance] links_reindex` | | `true` | build the incoming-link index on a tick |
| `[maintenance] backup_every_secs`, `backup_keep`, `backup_dir` | | −1 (off), 7, `~/.ai_houkai/backups` | scheduled backups |
| `[maintenance.decay] utility_weight` | | 0 | how much feedback counts in decay and eviction |

Environment only: `AI_HOUKAI_OWNER_ID` / `AI_HOUKAI_AGENT_ID` /
`AI_HOUKAI_SESSION_ID` (the scope, also `--owner` / `--agent` / `--session`;
never read from a config file), `AI_HOUKAI_READY_TIMEOUT` (seconds `/ready`
waits for the embedder, default 5) and `AI_HOUKAI_NOTIFY_INTERVAL` (seconds
between looks of the MCP change watcher, default 1, `0` = off). The boolean
variables take `1` / `true` / `yes` / `on`.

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
| Texts go to the embedder in batches of 128 (the surfaces hand `remember_many` and ingest over 256 rows at a time, as upstream) | `RememberMany`, ingest, import, `rebuild-vectors`, fact normalisation; `houkai ingest` also shares requests between small files |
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

206 test files / 1793 test functions across 35 packages, all offline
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
- `parity/parity_test.go` — the MCP and HTTP surface against `parity.json`,
  resources, templates and prompts included;
  its `docs_test.go` neighbour holds the line above to what is on disk (it
  had drifted to a third of the real figures; it counts `internal/*/*_test.go`,
  so `client/`'s own tests are not in it) and holds the prose counts of
  tools and routes in `README.md` and `docs/DESIGN.md` to the same manifest;
  `client_test.go` holds `client.Routes` and the methods of `*client.Client`
  to the route list, and calls every method against the real handler
- `memory/scope_test.go` — the leak test: every public read called as one
  owner looking for another's canary, and every public method classified
- `memory/erasure_test.go` — after an erasure neither the canary nor any id
  of the scope is in any file under the store directory, plain and with an
  encrypted journal
- `memory/*` for the gateway (`TestNoFileWritesToTheBackendDirectly`,
  `TestEveryPublicWriteUsesTheGateway`), the link index, quota, backup and
  restore (`TestEveryFileBesideAStoreIsAccountedFor`), compaction, sealing
  (with a fixture written by the Python port), gaps, feedback, distillation
- `eval/gate_test.go` — the committed ranking gate: six configurations, each
  kind of question, and the Python port's metrics to 1e-6
- `mcpserver/notify_test.go` — the change watcher and subscriptions;
  `mcpserver/rough_input_test.go`, `httpserver/rough_input_test.go` — broken
  characters, NaN, oversized counts, failures that say little
- `privacy/`, `encrypt/`, `prometheus/` — scanner known-answers, key and file
  formats (RFC 7914 vectors for scrypt), the exposition format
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

- Links are stored on their source; who links *to* a row is kept in the
  derived `links_in` index. A collection whose index was never built, or was
  dropped as untrusted, is answered by a scan of every row until
  `houkai links reindex` or the next maintenance tick rebuilds it.
- The quota's count and the write are not one step across processes, and its
  counters are per process.
- Encryption covers the journal and exports, not the vector store, the trash
  or the other records beside the store.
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
7. Add a method for the route to `client` (`methods.go`, and its line in
   `client.Routes`); `internal/parity/client_test.go` fails until it is there.
8. Add a matching `houkai` subcommand in `internal/cli/commands.go` and wire
   it into `root.go`.

A write goes through the gateway (`s.backend`, never `rawBackend`) and, when it
is more than one backend call, inside `s.whole(ctx)`. A new public method of
`MemoryStore` must be classified in the scope test (narrowed, whole-store or
exempt). A new file beside the store needs a `Spec` in
`internal/sidecar/registry.go`. A new resource or prompt goes into
`internal/capabilities/mcp_surface.json` and `parity.json`.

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
  `~/.ai_houkai/.chroma`). The journal and maintenance state are
  written beside it, in its parent directory; backups go to
  `~/.ai_houkai/backups` unless told otherwise. `AI_HOUKAI_COLLECTION` is the chromem-go collection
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
  — you should see the 64 tool definitions on stdout.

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
links suggest/apply/prune-auto/reindex
                       Link memories that share names or are recalled together;
                       index incoming links
topics propose/apply   One topic tag per memory
spool status/drain/retry-failed
                       The queue client hooks write to
distill propose/apply  Facts from a conversation, filed against what is known
feedback <id>...       Say whether recalled memories helped (--helpful | --unhelpful | --wrong)
gap open/list/resolve/check
                       Known gaps: what the store is known not to hold
changes                What changed in the store, one JSON object per line (--follow)
quota status/plan/evict
                       The cap on how many memories are kept
privacy check/scan/erase/keygen
                       Personal data: find it, erase a scope, make an encryption key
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
journal tail/show/undo/undo-last/verify/compact/encrypt/decrypt
                       Browse, reverse, check, fold and seal the audit journal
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
eval <goldset.jsonl>   Score retrieval quality against a gold set (--by-tag);
                       eval harvest/gaps/signals: gold sets and measures from use
metrics                Runtime op counters and recall latency (--prometheus)
nuke                   Delete every memory in the collection (guarded)
backup create/list/verify/restore
                       Back up the whole store, and put it back
rebuild-vectors        Re-embed everything, e.g. after changing the model
stats                  Aggregate counters (--health for a decay/link/recall report)
doctor                 Diagnose store/embedder/config health (--json); non-zero exit on failure;
                       --audit reports on how well the memories are organised
config                 Show resolved config + search order
serve                  JSON HTTP/REST API over the store (optional bearer auth; /health + /ready probes)
install                Register MCP server (claude-code | cursor | opencode)
completion             Shell completion script
```

All commands accept `--store`, `--collection`, `--format auto|json|tsv`, and
`--owner` / `--agent` / `--session` (see [Scopes](#scopes)).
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

#### Session hooks

Hooks save and offer memory without the agent having to remember to. They are
opt-in, for Claude Code, Cursor and OpenCode:

```bash
houkai install --hooks             # Claude Code: ~/.claude/settings.json
houkai install cursor --hooks      # Cursor: ~/.cursor/hooks.json
houkai install opencode --hooks    # OpenCode: a plugin in ~/.config/opencode/plugins/
houkai install <client> --remove-hooks
```

| Moment | Effect |
| --- | --- |
| Every 15 of your messages, before compaction, at session end | A checkpoint in the diary: project, session, your latest requests |
| Session start | A short block with your identity (`~/.ai_houkai/identity.md`), standing instructions, strongest knowledge and the last session |

The hook only leaves a file in a queue (`~/.ai_houkai/spool`). A running MCP or
HTTP server, the maintenance tick or `houkai spool drain` files it. A failing
hook never interrupts the session; it writes to `~/.ai_houkai/hooks.log`.
`ingest_transcript = true` under `[hooks]` also stores the conversation itself
(Claude Code only: Cursor and OpenCode hand over no transcript, so there the
hook counts your messages itself and saves checkpoints only).
Known credential shapes are redacted first, and personal data too when
`privacy = "redact"`, but that is pattern matching, not a guarantee.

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
# the whole store at one moment: every collection, the journal, the trash
# and the records beside it. Safe while servers are running.
houkai backup                          # → ~/.ai_houkai/backups/<stamp>.ahkbak/
houkai backup /mnt/nas --tar --keep 7  # one .ahkbak.tar; keep the newest 7 of this store
houkai backup list
houkai backup verify ~/.ai_houkai/backups/20260524T120415.ahkbak

# put it back. Stop every server using the store first; the old store is
# moved aside (<store>.pre-restore-<stamp>), never deleted
houkai backup restore 20260524T120415.ahkbak --dry-run
houkai backup restore 20260524T120415.ahkbak --force
houkai backup restore backup.ahkbak.tar --to /srv/memory/.chroma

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

A backup is of the whole store, where an export is of one collection. `cp -r`
of a store in use can catch a collection half-written; `houkai backup` waits
for writers (30 s, `--timeout`; `--no-lock` goes ahead and says so in the
manifest). Scheduled backups: `backup_every_secs` under `[maintenance]`.
There is no restore over MCP or HTTP. With an encryption key set, `export`
seals the archive (`--plain` to opt out) and `import` opens it
(`--key-file` for one sealed with another key); `import --evict` makes room
under a quota instead of refusing.

#### Audit journal

Every mutation (`remember`, `forget`, `edit`, `supersede`, `restore`, `link`,
`unlink`, `import`, `export`, `undo`, `nuke`, `feedback`, `backup`, …) is
appended, numbered and checksummed, to an append-only JSONL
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
houkai journal undo --seq 1042 --yes      # or by the entry's number

# check numbering, checksums and torn lines
houkai journal verify

# follow the store from another program: one JSON object per change
houkai changes --since 1042
houkai changes --follow --include after

# fold history older than 30 days into one entry per memory
# (what is folded can no longer be undone)
houkai journal compact --keep-days 30
```

#### Encryption at rest

```bash
houkai privacy keygen > ~/.ai_houkai/key && chmod 600 ~/.ai_houkai/key
export AI_HOUKAI_KEY_FILE=~/.ai_houkai/key   # or key_file = "..." in config.toml

houkai journal encrypt    # seal the lines written before the key was set
houkai journal decrypt    # write everything plain again, stop asking for the key
```

With a key, new journal lines and exported archives are sealed
(AES-256-GCM). The vector store itself, the trash and the other files beside
the store are **not** encrypted: for those, encrypt the disk. A lost key
cannot be recovered, and a store opened with the wrong key, or without one,
refuses before it touches anything.

#### Scopes

```bash
# see and write only one owner's memories (also AI_HOUKAI_OWNER_ID etc.)
houkai --owner alice remember "Prefers metric units"
houkai --owner alice --agent planner recall "units"

# over HTTP, per request
curl -s localhost:8077/recall -H 'X-Houkai-Owner: alice' -d '{"query":"units"}'

# remove everything written for an owner, from every file the store keeps
houkai privacy erase --owner alice           # counts only
houkai privacy erase --owner alice --apply   # asks, erases, writes a receipt
```

A memory written within a scope is seen only within it; a memory without a
scope is seen only by an unscoped store. An MCP server's scope is its
process's (`AI_HOUKAI_OWNER_ID` / `AI_HOUKAI_AGENT_ID` /
`AI_HOUKAI_SESSION_ID` in its `env` block). An erasure cannot be undone and
does not reach backups and exports made before it: read the receipt.

#### Privacy tier

```bash
houkai privacy check "mail me at jo@example.org"   # what would be stored; touches no store
houkai privacy scan                                # which memories hold personal data
houkai privacy scan --kind email --kind phone -f json
```

`privacy = "tag"` marks a memory with `pii:<kind>` tags; `privacy = "redact"`
stores `[REDACTED:<kind>]` in place of each value, before the text is
embedded or journaled. Kinds: `email`, `card`, `iban`, `phone`, `ssn`,
`secret`, and `ip` when listed in `pii_kinds`. It is pattern matching: a name
or a postal address passes through, and what was stored before is not
rewritten.

#### Quota

```toml
[quota]
max_memories = 20000
policy       = "decay"     # reject (default) | decay | lru
```

```bash
houkai quota status
houkai quota plan --to 18000     # what an eviction would remove
houkai quota evict --to 18000 --yes
```

Under `reject` a write that does not fit fails (CLI exit code 3, HTTP 507).
Under `decay` or `lru` room is made first: expired memories are deleted,
the rest goes to the trash and can be restored. Pinned memories, protected
types, facts and source cards are never evicted.

#### Feedback and known gaps

```bash
houkai feedback a1b2c3d4 --helpful
houkai feedback a1b2c3d4 e5f6g7h8 --wrong      # counts three times an --unhelpful

houkai gap open "Which region does the EU staging cluster run in?"
houkai gap list
houkai gap resolve <gap-id> <answer-id>        # `houkai restore <gap-id>` reopens it
houkai gap check "Staging runs in Frankfurt"   # which open gaps would this close?
```

Feedback fades (half-life 90 days) and changes no ranking unless a weight is
set: `utility_weight` on recall, or under `[maintenance.decay]`. A gap is an
ordinary memory tagged `gap`, so the next search for the question finds that
it is not known. `gap_resolve`, `gap_on_miss` and `implicit_feedback` in the
config make the store close gaps, open them and draw feedback from use by
itself; all three are experimental and off.

#### Distilling a conversation

```bash
houkai distill propose talk.jsonl --llm ollama:llama3.1   # writes distill.plan.json
houkai distill apply distill.plan.json
```

A model picks out what is worth keeping; the store decides for each fact
whether to add it, supersede a memory it contradicts, append it to one it
adds to, or leave it. Nothing is written until the plan is applied.

#### Evaluating retrieval

```bash
houkai eval goldset.jsonl --by-tag                 # which kind of question is weak
houkai eval goldset.jsonl --graph 0.15 --write-baseline base.json
houkai eval goldset.jsonl --check-baseline base.json   # exit 1 on a regression
houkai eval harvest --since 30d -o harvested.jsonl # a gold set from feedback given
houkai eval gaps                                   # would automatic gap closing be right?
houkai eval signals                                # does implicit feedback agree with explicit?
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
| `GET /metrics`                                         | runtime counters and recall latency; `?format=prometheus` |
| `GET /changes?since=&limit=&include=&wait=`            | the change feed; `wait` holds up to 25 s for something new |
| `POST /feedback`                                       | say whether recalled memories helped             |
| `GET\|POST /gaps` · `POST /gaps/{id}/resolve`          | known gaps                                       |
| `GET /privacy/scan`                                    | which memories hold personal data                |
| `POST /journal/compact`                                | fold older history into one entry per memory     |
| `POST /backup`                                         | back up the whole store to a server-side path (needs a token) |
| `POST /erase`                                          | remove everything written within a scope (`confirm: "ERASE"` to apply) |

[`parity.json`](../parity.json) holds the exact list of the 64 HTTP routes.
`X-Houkai-Owner` / `X-Houkai-Agent` / `X-Houkai-Session` headers narrow a
request to a scope. Beyond 400/404: 409 read-only store or conflict, 503
`busy` (try again) or embedder down, 507 `quota_exceeded`. From Go, the
[`client`](#client--typed-http-client) package has one method per route:

```go
houkai, _ := client.New("http://127.0.0.1:8077", client.WithToken(token))
found, err := houkai.Recall(ctx, "where is staging", &client.RecallOptions{K: 3})
```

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
privacy            = "off"           # "off" | "tag" | "redact" personal data
# pii_kinds        = ["email", "phone"]   # default: every kind but "ip"
# key_file         = "~/.ai_houkai/key"   # encrypt the journal and exports
feedback_log_queries = false         # keep the question with feedback (for eval harvest)
corecall           = false           # count which memories are recalled together
gap_resolve        = false           # experimental: true (0.65) or a similarity
gap_on_miss        = false           # experimental: true (0.3) or a similarity
implicit_feedback  = false           # experimental: feedback drawn from use

[quota]
max_memories  = 0                    # 0 = no cap
policy        = "reject"             # "reject" | "decay" | "lru"
headroom      = 0.9                  # an eviction goes down to this share of the cap
protect_types = ["procedural"]

[maintenance]
reflect     = false                  # true: summarise clusters on a schedule
consolidate = true                   # and supersede what a summary covers
links_reindex     = true             # build the incoming-link index when it is missing
backup_every_secs = -1               # e.g. 86400: back the store up daily
backup_keep       = 7
backup_dir        = "~/.ai_houkai/backups"

[maintenance.decay]
utility_weight = 0.0                 # how much feedback counts in decay and eviction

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
instead of the question in it), `AI_HOUKAI_SPOOL` (directory of the hook queue),
`AI_HOUKAI_ALLOW_EMBEDDER_MISMATCH=1` (see below), `AI_HOUKAI_KEY` (the
encryption key itself; `AI_HOUKAI_KEY_FILE` names a file),
`AI_HOUKAI_OWNER_ID` / `AI_HOUKAI_AGENT_ID` / `AI_HOUKAI_SESSION_ID` (the
scope), `AI_HOUKAI_READY_TIMEOUT` (seconds `/ready` waits for the embedder,
default 5) and `AI_HOUKAI_NOTIFY_INTERVAL` (seconds between looks of the MCP
change watcher, default 1; `0` = no notifications). Each new key above has a
variable too: `AI_HOUKAI_PRIVACY`, `AI_HOUKAI_PII_KINDS`,
`AI_HOUKAI_FEEDBACK_LOG_QUERIES`, `AI_HOUKAI_CORECALL`,
`AI_HOUKAI_GAP_RESOLVE`, `AI_HOUKAI_GAP_ON_MISS`,
`AI_HOUKAI_IMPLICIT_FEEDBACK`, `AI_HOUKAI_MAX_MEMORIES`,
`AI_HOUKAI_QUOTA_POLICY`.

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
client/             Typed Go client for the HTTP server (public; standard library only)
cmd/
  ai-houkai-mcp/    MCP server entry point (stdio)
  ai-houkai-serve/  HTTP/REST API server entry point
  ai-houkai-hook/   Client hook entry point (Claude Code, Cursor, OpenCode)
  houkai/           CLI entry point
internal/
  memory/           MemoryStore, hybrid scoring, BM25, conflicts, links,
                    audit journal, portable .ahkai export/import, undo,
                    tracked sources, facts, diary, wake-up block, auto-links,
                    write gateway, link index, quota, scopes and erasure,
                    change feed, compaction, backup/restore, feedback, gaps,
                    distillation, privacy tier
  vector/           Backend interface + chromem-go implementation
  embed/            Embedder interface + Ollama/OpenAI/DigitalOcean clients
  decay/            Time-based pruning engine
  reflect/          Episodic → semantic clustering
  maintenance/      Schedule-gated prune + reflect + purge ticks (flock-guarded state)
  ingest/           Deterministic chunking of documents and transcripts
  transcripts/      Agent transcripts and chat exports → turns
  redact/           Masks credentials in transcripts
  privacy/          Finds personal data in a text (pii_patterns.json) and takes it out
  encrypt/          AES-256-GCM for the journal and exports; keys, scrypt
  prometheus/       Metrics in the Prometheus text format
  kinds/ cards/     Decision/preference tags; one index memory per source
  entities/         Finds names, keeps their registry
  topics/ audit/    `houkai topics`; `houkai doctor --audit`
  llm/              Ollama/OpenAI/Anthropic text generation, consent check
  hooks/ spool/ drain/
                    Client hooks (a harness per client), their queue, and what files it
  capabilities/     What each tool may do: read-only mode, tool profiles
  sanitize/ fence/  Question out of a pasted prompt; marking recalled text as data
  sidecar/ configfile/ inflight/
                    Small files beside the store, their registry and the write
                    lock; config lookup; crash marker
  tui/              Bubble Tea memory browser (navigator + view-models)
  mcpserver/        64 MCP tool definitions, resources, prompts, change notifications
  httpserver/       JSON HTTP/REST API (64 HTTP routes)
  eval/             retrieval-quality metrics for `houkai eval` / `eval_recall`,
                    gold sets from use, the committed ranking gate
  cli/              cobra commands, config resolver, output formatting
  installer/        config and hook patchers for Claude Code, Cursor, OpenCode
  timeparse/        lenient epoch / ISO / relative-span parsing
  parity/           tests asserting the surface and the docs against parity.json
  version/          ldflags-injected build info
scripts/            build.sh, build-deb.sh, build-macos.sh
                    (build-deb.sh generates the systemd user unit and postinst)
packaging/          conffile defaults (etc/ai-houkai/config.toml)
e2e/                end-to-end suite over the release binaries (build tag e2e)
parity.json         manifest of MCP tools, resources, prompts, HTTP routes and recall knobs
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

This project exposes **64 MCP tools and 64 HTTP routes**, plus 4 MCP
resources, 3 resource templates and 6 prompts.
[`parity.json`](../parity.json) is the surface manifest, and
[`internal/parity`](../internal/parity) checks the `tools/list` output, the
route table and the recall knobs against it, so a tool or route added without
updating the manifest fails the build. The manifest was copied from the Python
project when the two repositories were separated and matches its surface as
of that copy, and was brought up to upstream's surface again with the features
described in this document; nothing synchronises the two files automatically.
`tools/list` on a running server is the authoritative inventory.

Included in that surface: the full advanced-retrieval knob set on
`recall`/`recall_pack` (`fusion=rrf`, diversity/MMR, `dedup_threshold`,
`min_cosine`, `graph`, `lexical_index=pool|corpus`, `touch`, `explain`,
`header`, and the flat `expand_*`
graph-walk parameters), the curation set (`merge`, `versions`, tag
rename/merge/delete, `find_path`), `trash`/`trash_list`/`trash_restore`/
`trash_purge`, `subgraph`, `undo`, guarded `nuke`, `ready`, and the read-only
`eval_recall` harness (`internal/eval`, reading a JSONL gold set), and the
newer `changes`, `feedback`, `gap_open` / `gap_list` / `gap_resolve`,
`pii_scan`, `backup`, `compact_journal` and `erase_scope` with their routes,
and the `utility_weight` recall knob.

Two ranking features are exposed as `graph` and `expand_rerank` on
`recall`/`recall_pack` (MCP and HTTP) and on `houkai eval`:
**graph-proximity fusion** (`HybridWeights.Graph`, a PPR-lite spread over
intra-pool links, one step at damping 0.85 by default; `0` = no-op) and **gated graph expansion**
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

The audit journal is enabled by default and is JSONL, one numbered and
checksummed entry per line, plain unless an encryption key is set.

### Differences from the Python implementation

The data model, the remote surface (`parity.json`), the archive, backup,
journal and encryption formats and the ranking (held to the Python port's
metrics to 1e-6 by the eval gate) are the same. What differs:

**Not ported, deliberately**

| Upstream | Here |
|---|---|
| The Python `mcp` 2.x SDK and what the port to it changed (`GatedMCP`, declared tool errors, worker threads, snake-case result fields, serving both the 2025 and 2026 handshakes) | The server is built on `mark3labs/mcp-go` 0.54; none of that applies. What a client sees — tools, resources, prompts, subscriptions — is the same, with the error-code differences below |
| `ai_houkai/client.py` (`HoukaiClient`) | `client/`, a Go package with the same one-method-per-route shape; there is no Python client here |
| LangChain and LlamaIndex adapters (`ai_houkai/integrations/`) | none: they are Python framework glue. A Go program uses `client` or the MCP server |
| `AsyncMemoryStore` | none: there is no coroutine wrapper to port; `MemoryStore` methods take a `context.Context` |
| The wheel-install test, extras and console-script wiring | none: the artefacts are static binaries, tested by `e2e/` |
| ChromaDB, pluggable embedding backends in-process, `sentence-transformers` | `chromem-go` and HTTP embedders only (see [Design decisions](#design-decisions)) |

**MCP resources, prompts and notifications**

- A handler error leaves mcp-go as JSON-RPC `-32603` with upstream's message
  text; upstream answers `-32602` / `-32600` with a `data.code`. There is no
  structured `data` on a refusal. A URI that matches no resource or template
  is answered by the library itself: `-32002`, in its own words.
- JSON resource bodies have sorted keys; the `houkai://stats` body is the Go
  `stats` tool's answer. `houkai://memory/{id}` takes an exact id only. Pack
  lines follow the Go tools (continuation lines indented).
- `subscriptions/listen` of the 2026 protocol is not served; only
  `resources/subscribe`. Holding notifications to the server's profile is an
  addition here.
- Which profile offers what is in `internal/capabilities/mcp_surface.json`,
  the prompt texts in `internal/mcpserver/mcp_prompts.json`.

**Journal, compaction, backup**

- When the compaction line falls exactly between two archives, upstream copies
  the later archive's lines into the folded one as well (they are then on disk
  twice and `verify` reports duplicates); this port leaves the later archive
  alone.
- The backup manifest adds `engine: "chromem-go"` and, per collection,
  `shared_key`. Collections are exported, not copied as engine files. A plain
  copy of a store directory made by the older `houkai backup` is listed as
  `legacy (unverified)` and not restored by the command.
- Erasure: there is no vector-store queue or index slack to scrub, so the
  receipt's `vector_store` block is constant, kept for wire parity.
- `StateAt` and compaction share one `replay` function. Without `flock` the write lock and the journal lock hold within one process
  only.

**Links and quota**

- The Go backend cannot ask for "rows that have links", so the fallback scan
  and the repair after a row comes back read every row.
- `SubgraphDirected` is the library form of upstream's `direction`; the
  surfaces follow links as drawn.
- A store cannot refuse to open, so bad quota settings fail every counted
  write, and bad privacy settings every write, instead.

**Privacy and encryption**

- `cli.CheckPrivacy` is strict: a config file that cannot be read in full is
  fatal for a command that opens a store, unless `AI_HOUKAI_PRIVACY` is set.
- An imported fact also has its `fact_object` redacted (upstream: the row
  text only). Hooks do not read `pii_kinds` (as upstream).
- `pii_patterns.json` is upstream's file; its lookarounds are checked by hand
  because RE2 has none.
- scrypt is written out in `internal/encrypt` so the module takes no new
  dependency. `memory.NewMemoryStore` panics on a wrong key, having no error
  to return; `memory.OpenMemoryStore` returns it.

**Feedback, gaps, eval**

- No clock hook for tests. `houkai show` reports utility in its JSON form
  only. `houkai eval` prints JSON through the global `--format json`, not a
  `--json` flag (`eval gaps` and `eval signals` have `--json`).
- The `judgments` keys of a harvested gold set are sorted.
- MCP shape errors (ids as a lone string, a weight that is not a number) come
  from the central argument check as `{error}`.
- `spans` in a gold set is this port's own design; upstream's `eval.py` has
  none. `gap list --status` has no `-s` shorthand, which is the store path.

**Metrics and input hardening**

- `/ready`'s deadline is on the HTTP route only (as upstream), and
  `AI_HOUKAI_READY_TIMEOUT` is read from the environment only.
- MCP cannot refuse half a character: the SDK's decoder substitutes U+FFFD
  before a handler runs. HTTP refuses it.
- The broken-character message ends "(not valid UTF-8)". Stage timings are
  counted even for a recall that failed.

**Hooks**

- The OpenCode plugin is embedded in the binary and written by the installer;
  the hook itself is the static `ai-houkai-hook` binary, not a Python module.

**Wire and files**

- `/stats` and the `stats` tool report `count` (upstream's name) beside
  `total`, which older Go clients read.
- A 405 answers `Allow: GET, HEAD, POST`: Go's router also serves HEAD.
- The HTTP server does not embed the query before taking the store lock
  (upstream's `_embed_ahead`), and an import has no cap on the length of a line.
- An import reads rows line by line: a row that is not a JSON object is
  reported as `line:N` and skipped under every policy, and an archive damaged
  in the middle or cut short is refused whole before anything is written.
- The sidecar registry also knows the source manifests of a scope
  (`sources.<key>/scope.<hash>/*.json`), so a backup holds them. Upstream's
  registry does not know these files, and may refuse a backup that has them.
- `collections delete` removes every sidecar of the collection through the
  registry. An OpenAI-compatible base URL may end in `/v1`.
- Collection archives inside a backup are plain even for a store with a key,
  as upstream; the journal copies stay sealed.
- File locking in `internal/maintenance` is build-tagged, so the tree builds
  for Windows; there the tick state and pid file have no cross-process lock.
