<p align="center">
  <img src="logo.png" alt="AI-Houkai Go logo" width="240">
</p>

# AI-Houkai (Go)

Persistent long-term memory for AI agents: an MCP server for Claude Code and
other clients, a CLI and an HTTP API over one local store. Static binaries, no
runtime to install. A Go port of
[AI-Houkai](https://github.com/nexusriot/AI-Houkai).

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
`houkai install opencode`.

## Use

```bash
houkai remember "Deploys go through ops/deploy.sh" -g infra
houkai recall "how do I deploy?"
houkai ingest notes.md
houkai serve --port 8077    # HTTP API
houkai doctor               # check the setup
```

`houkai --help` lists everything else.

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
