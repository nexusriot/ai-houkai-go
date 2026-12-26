<p align="center">
  <img src="logo.png" alt="AI-Houkai Go logo" width="240">
</p>

# AI-Houkai (Go)

Persistent long-term memory for AI agents: an MCP server for Claude Code and
other clients, a CLI and an HTTP API over one local store. Static binaries, no
runtime to install. A Go port of
[AI-Houkai](https://github.com/nexusriot/AI-Houkai).

- Hybrid recall (vectors, BM25, recency, importance, links), token-budgeted
  context packs, facts with a history, a diary, reflection and decay
- 64 MCP tools, 4 MCP resources, 3 resource templates and 6 prompts; the same
  operations as 64 HTTP routes, and a typed Go client for them
- A numbered, checksummed audit journal: undo, point-in-time queries, a change
  feed, compaction, optional AES-256-GCM encryption
- Scopes per owner, agent and session, with erasure of a scope; a privacy
  tier that tags or redacts personal data
- Backup and restore of a store in use, a quota, feedback and known gaps
- Session hooks for Claude Code, Cursor and OpenCode

## Install

You need [Ollama](https://ollama.com) for local embeddings, or an OpenAI or
DigitalOcean key.

```bash
ollama pull all-minilm
```

```bash
make deb-amd64 && sudo apt install ./dist/ai-houkai_*.deb   # Debian/Ubuntu (or deb-arm64)
make build && make install-user                             # anywhere, Go 1.25+ → ~/.local/bin
```

macOS packages are described in the [reference](docs/DESIGN.md#installation).

## Connect to Claude Code

```bash
houkai install            # register the MCP server
houkai install --hooks    # optional: save and offer memory by itself
```

Restart Claude Code. For other clients: `houkai install cursor`,
`houkai install opencode` (both take `--hooks` too).

## Use

```bash
houkai remember "Deploys go through ops/deploy.sh" -g infra
houkai recall "how do I deploy?"
houkai ingest notes.md
houkai serve --port 8077    # HTTP API
houkai doctor               # check the setup
```

`houkai --help` lists everything else. Some of it:

```bash
houkai backup                          # the whole store, safe while servers run
houkai backup restore <backup> --force # the old store is moved aside, not deleted
houkai quota status                    # the cap ([quota] max_memories) and its use
houkai feedback <id> --helpful         # or --unhelpful, --wrong
houkai gap open "Which region is staging in?"   # record what is not known
houkai privacy scan                    # which memories hold personal data
houkai privacy erase --owner alice --apply      # remove everything of one owner
houkai --owner alice recall "units"    # --owner/--agent/--session: work within a scope
houkai journal verify                  # numbering and checksums
houkai journal compact --keep-days 30  # fold older history
houkai journal encrypt                 # with AI_HOUKAI_KEY_FILE set (houkai privacy keygen)
houkai changes --follow                # what changed, as JSON lines
houkai eval goldset.jsonl --by-tag     # also: eval harvest | gaps | signals
```

Go programs can talk to `houkai serve` through the
[`client`](docs/DESIGN.md#client--typed-http-client) package, which needs
nothing but the standard library:

```go
houkai, _ := client.New("http://127.0.0.1:8077", client.WithToken(token))
found, err := houkai.Recall(ctx, "how do I deploy?", &client.RecallOptions{K: 3})
```

Redaction, erasure and encryption are best-effort and say what they do not
reach; see the [reference](docs/DESIGN.md#privacy).

## Configure

The defaults work with a local Ollama. To change them, create
`~/.config/ai_houkai/config.toml`, for example for OpenAI (the key comes from
`OPENAI_API_KEY`):

```toml
embed_provider = "openai"
openai_model   = "text-embedding-3-small"
embed_dim      = 1536    # must match the model
```

After changing the model of an existing store, run `houkai rebuild-vectors`.
`houkai config` shows what is in effect; all settings are in the
[reference](docs/DESIGN.md#configuration).

## Develop

```bash
make test    # unit tests
make e2e     # end-to-end in Docker, without network
```

Architecture, the full CLI, HTTP and configuration reference, and the design
decisions are in [docs/DESIGN.md](docs/DESIGN.md).

## License

MIT. See [LICENSE](LICENSE).
