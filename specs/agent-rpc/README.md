# Agent & Bot RPC Specification (`specs/agent-rpc/`)

本目录定义 **Desktop 客户端 ↔ 云端控制面（`bot-controld` / `vcoder-cloudd`）↔ 同构执行器（`vcoder-runner`）** 的唯一公开协议契约：

| 文件 | 内容 |
| :--- | :--- |
| `tools/*.json` | 工具目录：每个操作一个文件，文件名即标准操作名 |
| `golden_vectors.json` | 线上报文黄金样本（注册、版本协商、执行、流式、事件） |
| `embed.go` | 把上面两者嵌入 Go 包 `agentrpc`，Go 端读到的字节与 Rust 端读盘的完全一致 |

当前协议版本 **1.1**（agent-core v0.2.0 起）。Go 端常量 `protocol.ProtocolVersion`，Rust 端 `vcoder_protocol::PROTOCOL_VERSION`，两者由测试强制一致。

## 核心契约原则

1. **出站连接零入站暴露**：桌面本地 Runner 与云端持久 Machine Runner 均主动向控制面发起受鉴权 WSS 连接（`/ws/runner`），沙箱不开任何入站端口。
2. **副作用严格幂等**：所有 `tool.execute` 请求携带稳定 `idempotency_key`（`<session_id>:<turn_id>:<tool_call_id>`），断线重连对账绝不重复执行写操作或 Shell 命令。
3. **单一单调 `seq` 事件源**：会话消息、流式增量、工具输出、统一待办（`approval` / `question` / `takeover`）与队列状态共享单调递增 `seq`；历史快照返回 `snapshot_seq`，实时订阅从 `snapshot_seq + 1` 无缝续接。
4. **线上只传标准操作名**：`tool.execute` 的 `tool_name` 只用标准名（`fs.read`、`bash.exec`）。模型看到的名字（`Read`、`Bash`）由 Profile 决定，Hub 发出前用工具目录转换，调用方传哪种名字都行。

## 工具目录（`tools/*.json`）

| 字段 | 含义 |
| :--- | :--- |
| `name` | 标准操作名，`<域>.<动作>`，线上唯一使用的名字 |
| `model_names` | Profile 暴露给模型的名字，如 `Read` |
| `legacy_name` | 协议 1.0 Runner 认的旧名（只有 1.1 改了名的操作才有），控制面对 1.0 Runner 自动降级 |
| `executor` | `runner`（`tool.execute`）、`engine`（Agent Loop 自己处理）、`service`（控制面服务） |
| `capability` | Runner 必须在注册时上报的能力；非 runner 工具为空 |
| `since` | 起始协议版本 |
| `effect` | `none` 只读；`sandbox` 只改 Runner 的工作区；`external` 影响沙箱外 |
| `effect_escalation` | `require_rules`：调用命中岗位 `require_rules` 时按 `external` 处理（`bash.exec`）；`sensitive_paths`：写 `.git/hooks`、`.git/config`、`.ssh/`、`*.env` 时按 `external` 处理（`fs.write`、`fs.edit`、`fs.write_raw`） |
| `category` | 仅 runner 工具：`read`（读文件、搜索、读任务输出，即 effect=none 的那些）、`edit`（写文件）、`exec`（运行或停止命令、切换 worktree）。"我的电脑"的授权级别按它判断 |
| `activity` | `activity` 事件里 `step` 的默认模板（英文），如 `Reading {file_path}`。`{参数名}` 必须是 `args` 的顶层参数，取值只取第一行、最多 80 字符。调用参数带 `description`、或 Profile 提供了 `DescribeActivity` 时，优先用它们 |
| `args` / `result` | 参数与返回的 JSON Schema |
| `examples` | 黄金调用。runner 工具的样例带 `expect`，Rust 单测和 Go e2e 都会对真实 Runner 执行并校验 |

### 审批规则（effect）

是否需要用户确认看三件事：调用在哪台电脑上、调用的 effect、这一轮是否被污染（读入过外部不可信内容）。实现为 `policy.Gate`，判定顺序：

1. 硬拦截，任何情况都生效：破坏性命令、向受保护分支 push 或强推（PreToolUse hook 的拒绝在此之前）。
2. plan 模式：只放行 effect=none 的调用；`plan.exit` 需确认；其余拒绝。
3. 会话主电脑（云端沙箱）和服务层工具按 effect 判定（`policy.EffectGate`）：
   - `none`、`sandbox`：不确认（Runner 实际上报 `sandboxed=false` 时，`sandbox` 也要确认）
   - `external`：要确认；岗位 `allow_rules` 可以放行，但被污染的回合不能放行，命中 `require_rules` 的调用也不能放行
4. 用户自己的电脑（桌面 Runner，`sandboxed=false`）从 v0.3 起作为"我的电脑"连接器，按用户对设备的授权级别和 `category` 判定（`policy.DeviceGate`，见 `docs/design/v0.3-engine.md` 第 4.3 节）。

## 版本协商

`runner.register` 增加三个可选字段：

| 字段 | 说明 |
| :--- | :--- |
| `protocol_version` | Runner 说的协议版本，`MAJOR.MINOR`；缺省视为 `1.0`（v0.1.x Runner） |
| `runner_version` | Runner 的 agent-core 版本 |
| `sandboxed` | 工作区是否是隔离沙箱；缺省时 `cloud_vm` 视为 true，`desktop_local` 视为 false |

控制面：

- 主版本号不在 `protocol.SupportedProtocolMajors` 内 → 返回错误码 **`-32010`**，`message` 说明该升级 Runner 还是控制面，`data` 带 `upgrade: "runner" | "server"`。Runner 收到后直接退出，不再重连。
- 接受时返回真实 `server_version`；Runner 上报了 `protocol_version` 才回 `protocol_version`，1.0 Runner 收到的报文与以前完全相同。
- 1.0 Runner 没有上报 `bash.background`、`worktree` 两个能力但实际支持（旧名 `TaskOutput` 等），控制面按协议版本补齐。
- 协商结果（能力、协议版本、sandboxed）写进集群路由，任何 Pod 都能按能力过滤工具。
- Runner 不具备某工具的能力时，模型看不到该工具；即使有调用方直接请求，Hub 也不会发给 Runner，而是返回带升级提示的错误结果。

## 兼容规则

1. **新参数必须可选**，次版本号递增，旧的一方忽略即可。
2. **新工具 = 新能力**：在目录里新增文件并声明新的 `capability`；旧 Runner 不上报它，模型就看不到这个工具。
3. **不兼容的改动升主版本号**；控制面在一个发布周期内同时支持新旧两个主版本（`SupportedProtocolMajors` 里保留旧值）。
4. **改名保留旧名一个次版本**：Rust 端 `RUNNER_TOOLS` 的 `aliases` 继续接受模型名与 1.0 旧名，协议 1.2 删除。

## 契约测试

| 测试 | 校验 |
| :--- | :--- |
| `protocol/catalog_test.go` | 目录结构、名字不冲突、样例参数符合 schema、协商与降级逻辑、Go/Rust 版本一致 |
| `protocol/protocol_test.go` | 黄金样本在 Go 端可解析，拒绝报文与 `CheckRunnerProtocol` 输出逐字一致 |
| `crates/vcoder-protocol` 单测 | 黄金样本在 Rust 端可解析；`RUNNER_TOOLS` 与目录双向一致 |
| `crates/vcoder-runner/tests/contract.rs` | 目录里每个 runner 样例对真实 `RunnerEngine` 执行 |
| `e2e/contract_test.go` | 经 Hub 用标准名驱动本次构建的 Runner 二进制跑全部样例；上一个发布版 Runner（CI 下载 v0.1.1）连新控制面；协议不兼容时 Runner 退出并给出升级提示 |
