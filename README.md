# agent-core

The agent core shared by the VBot cloud control planes. It contains three things that must change together:

| Path | Language | Contents |
| :--- | :--- | :--- |
| `/` (Go module `github.com/curu-labs/agent-core`) | Go | Agent Loop engine, model gateway, prompts, approval policy, command queue, runner hub, sessions/checkpoints, cluster coordination |
| `crates/` | Rust | `vcoder-runner` tool executor and its crates (`vcoder-protocol`, `vcoder-fs`, `vcoder-search`, `vcoder-pty`, `vcoder-sandbox`) |
| `specs/agent-rpc/` | JSON / Markdown | Wire contract between the Go brain and the Rust executor: the tool catalogue (`tools/*.json`) and `golden_vectors.json`, both checked by both sides' tests |

Consumers:

- **vbot-controld** (office AI colleagues, `Scenario = office`)
- **vcoder-cloud** (repository-level SWE tasks, `Scenario = swe`)
- **vbot-app** embeds `vcoder-runner` as the local executor
- **vbot-deploy** builds `vcoder-runner` into the cloud machine image

> **This repository is the only place where this code may be changed.** Downstream repos consume it through `go.mod` / Cargo `git + tag` (or the released runner binaries) and must not keep or patch their own copies of these packages or crates.

The engine itself does not depend on the scenario. A deployment differs only in its prompt, tool catalogue and orchestration. These are plugged in through `loop.BotHooks` and `loop.BotRuntimeProfile.Scenario`.

## Go packages

| Package | Responsibility |
| :--- | :--- |
| `loop` | Turn engine: streaming, tool dispatch, approval gates, checkpoint suspend/resume, auto-compaction, stuck detection, subagents. `BotHooks` is the only seam to business code. |
| `llm` | Provider abstraction, Anthropic/OpenAI streaming, tool specs (`CLIParityToolSpecs`, `OfficeBotToolSpecs`) |
| `prompt` | System and compaction prompts for both scenarios |
| `policy` | Command classification and approval verdicts; `EffectGate` is the effect-based rule engines move to in v0.3 |
| `queue` | Per-session command queue |
| `runner` | WebSocket hub for `vcoder-runner` connections, route leases, workspace identity |
| `protocol` | Go side of `specs/agent-rpc`: wire types, tool catalogue (`protocol.Tools()`), version negotiation |
| `session` | Event log, active-chain projection, checkpoints (memory / SQLite / PostgreSQL) |
| `cluster` | Multi-pod coordination (Redis Streams) |
| `tenant` | Principal and auth primitives used by the engine |
| `ecosystem` | Engine-facing hooks: MCP client, web search, audit events |

Business packages (SSO, bot roster, vault, Feishu, Coder orchestration, …) stay in their own repos and implement `loop.BotHooks`.

## Scenario

`BotRuntimeProfile.Scenario` selects:

| | `office` (default) | `swe` |
| :--- | :--- | :--- |
| Tool specs | `llm.OfficeBotToolSpecs` | `llm.CLIParityToolSpecs` |
| System prompt | `prompt.BuildOfficeBotSystemPrompt` | `prompt.BuildCliParitySystemPrompt` |
| Compaction | `prompt.GetOfficeCompactPrompt` | `prompt.GetCompactPrompt` |
| Task reminder | off | on |

An empty or unrecognised value is treated as `office`.

## Using it

Go:

```sh
go get github.com/curu-labs/agent-core@v0.2.1
```

Rust (both the Go and Rust sides take the same tag):

```toml
[dependencies]
vcoder-protocol = { git = "https://github.com/curu-labs/agent-core", tag = "v0.2.1" }
vcoder-runner   = { git = "https://github.com/curu-labs/agent-core", tag = "v0.2.1" }
```

Prebuilt `vcoder-runner` binaries (linux-amd64, linux-arm64, darwin-arm64, each with a `.sha256` file) are attached to every GitHub Release. Since v0.1.1 the Linux binaries are statically linked against musl, so they run on any distro regardless of its glibc version.

Running the executor:

```sh
vcoder-runner --connect ws://127.0.0.1:8787/ws/runner \
  --runner-id <id> --workspace <dir> --mode desktop|vm [--token <t>] [--once]
```

## Development

```sh
# Rust
cargo test --locked --workspace --manifest-path crates/Cargo.toml
cargo build --locked --manifest-path crates/Cargo.toml -p vcoder-runner

# Go (e2e/ spawns the real runner built above)
VCODER_RUNNER_BIN=$PWD/crates/target/debug/vcoder-runner go test -race ./...
```

Without `VCODER_RUNNER_BIN` the e2e tests are skipped. CI always sets it, so the Go brain and the Rust executor are tested at the same commit.

Set `VCODER_LEGACY_RUNNER_BIN` to the previous release's runner binary to also run the old-runner compatibility test; CI downloads it.

### Changing the wire contract

Read the compatibility rules in [`specs/agent-rpc/README.md`](specs/agent-rpc/README.md) first: new parameters are optional, a new tool needs a new capability, an incompatible change bumps the protocol major.

1. Edit `specs/agent-rpc/` (a new tool is a new `tools/<name>.json` with at least one example) and `golden_vectors.json`.
2. Update `protocol/` (Go) and `crates/vcoder-protocol` (Rust, `RUNNER_TOOLS`) in the **same PR**. Both test suites load the same files, and the runner examples are executed against the real runner on both sides.
3. Bump `protocol.ProtocolVersion` and `vcoder_protocol::PROTOCOL_VERSION` together when the protocol changes.

## Releasing

1. Bump `[workspace.package].version` in `crates/Cargo.toml` and `protocol.CoreVersion` (a test keeps them equal).
2. Tag `vX.Y.Z` on `main` and push the tag.

The `Release` workflow checks that the tag matches the crate version and runs the full test suite. It then builds the runner binaries and publishes the GitHub Release.

Downstream repos upgrade by bumping `go.mod` and the Cargo `tag` together.

## License

MIT
