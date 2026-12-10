# agent-core

The shared agent runtime engine, wire contract, and reusable tool/executor library powering Curu control planes and local runners. It contains three parts that evolve together in lockstep:

| Path | Language | Contents |
| :--- | :--- | :--- |
| `/` (Go module `github.com/curu-labs/agent-core`) | Go | Pure turn engine (`loop`, `scenario`, `policy`, `llm`, `session`, `runner`, `cluster`) + opt-in shared profiles, ecosystem tools, and storage/bus adapters |
| `crates/` | Rust | `vcoder-runner` tool executor and its crates (`vcoder-protocol`, `vcoder-fs`, `vcoder-search`, `vcoder-pty`, `vcoder-sandbox`) |
| `specs/agent-rpc/` | JSON / Markdown | Wire contract between the Go brain and the Rust executor: the tool catalogue (`tools/*.json`) and `golden_vectors.json`, verified by contract tests on both sides |

Consumers:

- **vbot-controld** (office & knowledge-work AI colleagues, supplying domain `scenario.Profile`s and reusing shared extensions)
- **vcoder-cloud** (repository-level software engineering, built on `profiles/coding`)
- **vbot-app** (embeds `vcoder-runner` as the local desktop executor)
- **vbot-deploy** (packages `vcoder-runner` into cloud workspace machine images)

> **This repository is the single source of truth for the core runtime.** Downstream repositories consume it via `go.mod` and Cargo `git + tag` (or released `vcoder-runner` binaries) and must not fork or vendor copies of these packages or crates.

## Architecture: Core Engine vs. Shared Extensions

`agent-core` strictly separates **engine mechanisms** from **scenario policies, shared tool implementations, and infrastructure drivers**:

1. **Zero-Domain, Zero-Driver Core Engine**:
   - Importing `loop`, `scenario`, `llm`, `policy`, `prompt`, `protocol`, `runner`, `session`, `cluster`, `queue`, or `tenant` pulls in **zero** scenario prompts/branding, **zero** `ecosystem` or `profiles/coding` dependencies, and **zero** SQL (`pgx`, `modernc.org/sqlite`) or Redis drivers.
   - `llm` carries zero hardcoded commercial model IDs or currency pricing; deployments inject `DefaultModel` and a hot-reloadable `*llm.ModelCatalog`.
   - `runner.Hub` authenticates via the `tenant.TokenVerifier` interface and `loop.Engine` enforces optional rate caps via `tenant.QuotaLimiter` (`NoopLimiter` by default).
   - Every non-runner capability — including Web Search (`ecosystem.WebSearchManager.Tool`) and MCP servers (`ecosystem.McpManager.Tools`) — enters the engine as a standard `scenario.Tool` (`scenario.ToolHandler`), undergoing uniform `policy.Gate` checks and patched-argument re-validation.
2. **Batteries-Included Shared Extensions & Drivers**:
   - Because multiple downstream services share common capabilities, `agent-core` ships opt-in reusable subpackages (`profiles/coding`, `ecosystem`, `session/sqlite`, `session/postgres`, `cluster/redis`, and default HS256/token-bucket implementations in `tenant`) that sit cleanly **on top of** the core interfaces without polluting the engine dependency graph.

### Core Engine Packages

| Package | Responsibility |
| :--- | :--- |
| `loop` | Turn engine (`engine.go`, `turn.go`, `dispatch.go`, `checkpoint.go`, `compact.go`, `subagent.go`, `model.go`): streaming, tool dispatch, approval gates, checkpoint suspend/resume, adaptive auto-compaction, stuck detection, subagents |
| `scenario` | Scenario contract (`Profile`, `ProfileResolver`, `Tool`, `ToolHandler`, `Rules`, `Lifecycle`, `ModelResolver`, `SubagentRouter`, `TierRouter`, `HookSource`, `AuditRecorder`) |
| `llm` | Vendor- & billing-neutral provider abstraction (Anthropic / OpenAI-compatible streaming), concurrency-safe `ModelCatalog`, `ToolSpec` |
| `policy` | Command classification and effect-based approval gates (`Gate`, `EffectGate`, `DeviceGate`) |
| `prompt` | Scenario-neutral context compaction wrapper and `<analysis>`/`<summary>` formatter |
| `protocol` | Go side of `specs/agent-rpc`: wire types (including `hook.exec`), tool catalogue (`protocol.Tools()`), bounded precompiled regex cache, version negotiation |
| `queue` | Per-session command and urgent-steering priority queue |
| `runner` | WebSocket hub for `vcoder-runner` connections, route leases, workspace identity |
| `session` | Driver-free event log, active-chain projection, turn leases, checkpoints, and pure-Go `MemoryStore` |
| `cluster` | Driver-free multi-pod coordination interfaces and in-memory implementations (`RunnerDirectory`, `EventBus`, `SequenceAdvancer`) |
| `tenant` | `Principal` identity context, `TokenVerifier` (`TokenVerifierFunc`) and `QuotaLimiter` (`NoopLimiter`) interfaces, plus reusable HS256 `Authenticator` and token-bucket `Limiter` |

### Shared Reusable Extensions & Drivers (Opt-In)

| Package | Responsibility |
| :--- | :--- |
| `profiles/coding` | Shared software-engineering (`coding`) profile: coding prompts (brand-configurable via `Options.Identity`), `ToolSpecs`, `Explore`/`Plan`/`general-purpose` subagents, task reminders, and optional `WebSearch` / `MCP` wiring |
| `ecosystem` | Shared pluggable tools and hooks: `McpManager` (`Tools()`, enterprise server policy), `WebSearchManager` (`Tool()`), `HookRegistry` (`scenario.HookSource`), `AuditSink` (`scenario.AuditRecorder`) |
| `session/sqlstore` | Generic `database/sql` session store engine shared by SQL dialect adapters |
| `session/sqlite` | Opt-in SQLite session store adapter (`modernc.org/sqlite`) |
| `session/postgres` | Opt-in PostgreSQL session store adapter (`jackc/pgx/v5`) |
| `cluster/redis` | Opt-in Redis Streams / RESP multi-pod coordination adapter |

## Using It

Go:

```sh
go get github.com/curu-labs/agent-core@v0.3.1
```

Rust (both the Go and Rust sides take the same tag):

```toml
[dependencies]
vcoder-protocol = { git = "https://github.com/curu-labs/agent-core", tag = "v0.3.1" }
vcoder-runner   = { git = "https://github.com/curu-labs/agent-core", tag = "v0.3.1" }
```

Prebuilt `vcoder-runner` binaries (`linux-amd64`, `linux-arm64`, `darwin-arm64`, each with a `.sha256` file) are attached to every GitHub Release. Linux binaries are statically linked against musl so they run on any distribution regardless of glibc version.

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

Without `VCODER_RUNNER_BIN` the `e2e/` tests are skipped. CI always sets it so the Go brain and the Rust executor are verified together at the same commit.

Set `VCODER_LEGACY_RUNNER_BIN` to the previous release's runner binary to also run the old-runner compatibility test.

### Changing the Wire Contract

Read the compatibility rules in [`specs/agent-rpc/README.md`](specs/agent-rpc/README.md) first: new parameters are optional, a new runner tool needs a new capability, and an incompatible change bumps the protocol major.

1. Edit `specs/agent-rpc/` (a new tool is a new `tools/<name>.json` with at least one example) and `golden_vectors.json`.
2. Update `protocol/` (Go) and `crates/vcoder-protocol` (Rust, `RUNNER_TOOLS`) in the **same PR**. Both test suites load the same files, and runner examples are executed against the real runner on both sides.
3. Bump `protocol.ProtocolVersion` and `vcoder_protocol::PROTOCOL_VERSION` together when the protocol changes.

## Releasing

1. Bump `[workspace.package].version` in `crates/Cargo.toml` and `protocol.CoreVersion` (verified equal by `protocol/catalog_test.go`).
2. Tag `vX.Y.Z` on `main` and push the tag.

The `Release` workflow verifies that the tag matches the crate version, runs the full Rust + Go E2E suite, builds the runner binaries, and publishes the GitHub Release.

Downstream repos upgrade by bumping `go.mod` and the Cargo `tag` together.

## License

MIT
