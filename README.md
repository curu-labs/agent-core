# vbot-runner (formerly `agent-core`, slimmed on `main` at `v0.4.0+`)

> [!NOTE]
> **Repository Scope & Rename Plan**
>
> - Starting at **`v0.4.0`**, this repository is the **pure-Rust VBot executor + C1 wire contract** (`crates/vbot-*` + `specs/agent-rpc/runner/`), with all Go Agent Loop packages and SWE `worktree.*` operations removed.
> - Historical tag **`v0.3.2`** remains immutable and intact for `vcoder-cloud`'s interim transition to headless `vcoder cli`. Once `vcoder-cloud` drops its `v0.3.2` pin, this GitHub repository will be renamed from `curu-labs/agent-core` to `curu-labs/vbot-runner`.
> - All downstream dependencies are strictly one-way into this repository (`vbot-controld`, `vbot-app`, and `vbot-deploy` consume it; it depends on none of them). See the workspace `ARCHITECTURE.md`.

## Layout

| Path | Language | Contents |
| :--- | :--- | :--- |
| `crates/vbot-protocol` | Rust | Wire types, `RUNNER_TOOLS` table (10 office operations), protocol version negotiation, golden-vector & tool-catalog contract tests |
| `crates/vbot-fs` | Rust | `WorkspaceGuard` path confinement, tracked read/write/edit with atomic writes and session history |
| `crates/vbot-search` | Rust | Confined `glob`, `grep`, and `workspace.snapshot` |
| `crates/vbot-sandbox` | Rust | Environment scrubbing, controlled `bash.exec`, and `BackgroundTaskPool` (`bash.task_output` / `bash.task_stop`) |
| `crates/vbot-pty` | Rust | PTY manager for remote terminal sessions |
| `crates/vbot-runner` | Rust | Outbound WebSocket JSON-RPC 2.0 daemon (`vbot-runner`), idempotency cache, concurrent execution & streaming |
| `specs/agent-rpc/runner/` | JSON / Markdown | **Single authoritative source for Contract C1**: 10 office runner tool definitions (`tools/*.json`) and `golden_vectors.json` |

## Consumers

- **`vbot-controld`** (PolyForm Noncommercial): consumes `specs/agent-rpc/runner/` (C1 contract guard) and builds/runs `vbot-runner` for real E2E tests.
- **`vbot-app`** (MIT): links `vbot-{fs,protocol,runner,sandbox,search}` via Cargo `git + tag` for the embedded "My Computer" connector inside `vbot-desktop`.
- **`vbot-deploy`** (MIT): builds/installs `vbot-runner` into the VBot persistent office cloud machine image (`machine.Dockerfile`).

## Using It

Rust (`Cargo.toml`):

```toml
[workspace.dependencies]
vbot-fs       = { git = "https://github.com/curu-labs/agent-core", tag = "v0.4.0" }
vbot-protocol = { git = "https://github.com/curu-labs/agent-core", tag = "v0.4.0" }
vbot-runner   = { git = "https://github.com/curu-labs/agent-core", tag = "v0.4.0" }
vbot-sandbox  = { git = "https://github.com/curu-labs/agent-core", tag = "v0.4.0" }
vbot-search   = { git = "https://github.com/curu-labs/agent-core", tag = "v0.4.0" }
```

Prebuilt `vbot-runner` binaries (`linux-amd64`, `linux-arm64`, `darwin-arm64`, each with a `.sha256` file) are attached to every `v0.4.0+` GitHub Release. Linux binaries are statically linked against musl.

Running the executor:

```sh
vbot-runner --connect ws://127.0.0.1:8787/ws/runner \
  --runner-id <id> --workspace <dir> --mode desktop|vm [--token <t>] [--once]
```

## Development

```sh
cargo test --locked --workspace --manifest-path crates/Cargo.toml
cargo build --locked --manifest-path crates/Cargo.toml -p vbot-runner
```

### Changing Contract C1

Read the compatibility rules in [`specs/agent-rpc/runner/README.md`](specs/agent-rpc/runner/README.md) first: new parameters are optional, a new runner operation requires a new capability, and an incompatible change bumps the protocol major.

1. Update `specs/agent-rpc/runner/tools/*.json` and `specs/agent-rpc/runner/golden_vectors.json`.
2. Update `crates/vbot-protocol` (`RUNNER_TOOLS` / `PROTOCOL_VERSION`) and `crates/vbot-runner` in the **same PR**.
3. Release a matching `vX.Y.Z` tag and bump downstream pins in `vbot-controld`, `vbot-app`, and `vbot-deploy`.

## Releasing

1. Bump `[workspace.package].version` in `crates/Cargo.toml`.
2. Tag `vX.Y.Z` on `main` and push the tag.

## License

MIT
