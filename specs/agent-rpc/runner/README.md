# VBot Runner Protocol Specification（契约 C1：`specs/agent-rpc/runner`）

- **协议版本**：`1.1`（随 `vbot-runner` `v0.4.0+` 演进；历史 Go + SWE 引擎冻结于 `v0.3.2` tag）
- **唯一权威源**：`curu-labs/agent-core`（后续重命名为 `curu-labs/vbot-runner`）下的 `specs/agent-rpc/runner/`（对应 [`ARCHITECTURE.md`](../../../../ARCHITECTURE.md) §1.3 C1）
- **两侧消费方**：
  - **Rust 执行器**（本仓 `crates/vbot-*`）：驱动桌面端内嵌“我的电脑”连接器（`mode: "desktop_local"`）并编译发布云端持久办公电脑内的 `vbot-runner` 静态二进制（`mode: "cloud_vm"`）；
  - **Go 控制面 Hub**（`vbot-controld/control/runner/protocol`）：通过本目录 `tools/*.json` 与 `golden_vectors.json` 做双向一致性门禁（客户端 API 与事件流另见 `vbot-controld/api/` 契约 C2）。

---

## 1. 裁剪范围与核心原则

1. **纯控制面 ↔ 执行器边界**：本规范仅定义 `/ws/runner` 上的双向 JSON-RPC 2.0 报文（`runner.register`、`runner.heartbeat`、`tool.execute`、`tool.cancel`、`tool.stream`、`workspace.snapshot`）及 10 个标准办公 Runner 操作（`tools/*.json`）。**已彻底移除 SWE 专属的 `worktree.enter` 与 `worktree.exit`**。
2. **出站连接零入站暴露**：云端办公电脑与用户桌面端均主动向 `vbot-controld` 发起受鉴权 WSS 连接（`/ws/runner`），执行侧不开任何入站端口，也不接收任何模型 API Key 或第三方 SaaS 明文凭据。
3. **线上只传标准操作名 + 幂等去重**：`tool.execute` 的 `tool_name` 固定传 `<域>.<动作>` 标准名（如 `fs.read`、`bash.exec`），携带稳定 `idempotency_key`（`<session_id>:<turn_id>:<tool_call_id>`），断线重连绝不重复执行副作用。
4. **“主云电脑”与“我的电脑连接器”同协议双挂载**：
   - 执行器本身不做审批弹窗决策，所有授权门禁（`Effect + Taint + DeviceGrant`）统一在 `vbot-controld` 侧判定；
   - 云端办公电脑（`mode: "cloud_vm"`, `sandboxed: true`）作为员工**唯一主工作区**（员工私有子目录 `/workspace/bots/<bot_id>/`，共享交付区 `/workspace/shared/`）；
   - 用户桌面电脑（`mode: "desktop_local"`, `sandboxed: false`）**绝不作为会话主 `runner_id`**，仅在在线且设备授权非 `never` 时以 `local__*` 连接器工具名暴露给模型，由控制面在调用时路由到桌面 `runner_id` 并转换为同一套标准操作名。

---

## 2. 标准操作目录与双端映射矩阵（`tools/*.json`）

| 标准操作名 (`tool_name`) | 所需 `capability` | `category` | `effect`（及升级规则） | 云电脑主工作区模型名 | “我的电脑”连接器模型名 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| `fs.read` | `fs.read` | `read` | `none` | `Read` | `local__read` |
| `fs.write` | `fs.write` | `edit` | `sandbox`（命中敏感路径升 `external`） | `Write` | `local__write` |
| `fs.edit` | `fs.edit` | `edit` | `sandbox`（命中敏感路径升 `external`） | `Edit` | `local__edit` |
| `search.glob` | `search.glob` | `read` | `none` | `Glob` | `local__glob` |
| `search.grep` | `search.grep` | `read` | `none` | `Grep` | `local__grep` |
| `bash.exec` | `bash.exec` | `exec` | `sandbox`（命中岗位 `require_rules` 升 `external`） | `Bash` | `local__bash` |
| `bash.task_output` | `bash.background` | `read` | `none` | *(由引擎 `tasks` 托管)* | *(由引擎 `tasks` 托管)* |
| `bash.task_stop` | `bash.background` | `exec` | `sandbox` | *(由引擎 `tasks` 托管)* | *(由引擎 `tasks` 托管)* |
| `fs.read_raw` | `fs.read` | `read` | `none` | *(仅控制面文件预览/下载内部调用)* | — |
| `fs.write_raw` | `fs.write` | `edit` | `sandbox`（命中敏感路径升 `external`） | *(仅控制面文件上传内部调用)* | — |

### 2.1 “我的电脑”（`desktop_local`）4 档授权判定矩阵

当控制面路由 `local__*` 调用到 `sandboxed: false` 的用户桌面设备时，按 `policy.Device`（**新设备默认 `ask`**）判定：

| 设备授权档位 (`grant`) | `category: "read"`<br>(`local__read/glob/grep`) | `category: "edit"`<br>(`local__write/edit`) | `category: "exec"`<br>(`local__bash`) | 命中敏感路径 / `require_rules` / 污点态 (`tainted=true`) |
| :--- | :---: | :---: | :---: | :---: |
| **`never`**（关闭） | 不挂载 / `deny` | 不挂载 / `deny` | 不挂载 / `deny` | `deny` |
| **`ask`**（**默认**） | `allow` | **`ask`（需审批）** | **`ask`（需审批）** | **`ask`（强制需审批，禁永久免审）** |
| **`edit`** | `allow` | `allow` | **`ask`（需审批）** | **`ask`（强制需审批，禁永久免审）** |
| **`all`** | `allow` | `allow` | `allow` | **`ask`（硬拦截如破坏性命令/强推直接 `deny`）** |

### 2.2 持久化后台命令托管约定（支撑数字员工 R2）

- 控制面执行 `bash.exec` 时，若需要跨 Pod 可取消与重启可恢复的后台托管（或前台等待满 30s 转后台），统一依托 Runner 的 `bash.background` 能力（返回 Runner 侧 `task_id`）：
  - **状态探活与拉取结果**：任意控制面 Pod 均可通过 `bash.task_output({ task_id, offset, block: false })` 秒级读取进程退出码与输出增量；
  - **跨 Pod 取消**：任意控制面 Pod 收到 `tasks(action="cancel")` 或客户端 `tasks.cancel` 时，直接通过 Hub 转发 `bash.task_stop({ task_id })` 杀死远端进程组；
  - **休眠豁免**：只要该办公云电脑上存在 `status == "running"` 的后台任务，控制面 `Sandboxes` 空闲回收器不得休眠（`Stop`）该云电脑。

### 2.3 审批前置快照防漂移（支撑数字员工 R3 防 TOCTOU）

- 对需进入 `agent_actions` 等待人工审批的 `fs.edit` / `fs.write`（及 `local__edit` / `local__write`），控制面在冻结参数时可先经 `fs.read_raw`（或文件 SHA-256 摘要）记录目标文件的 `precondition_hash`；用户批准执行前再次核对，若文件已被其他任务或用户本机修改，返回冲突错误并投递收件箱由员工重新读取确认，绝不盲目覆盖。

---

## 3. 版本协商与契约门禁

- **同主版本握手**：`runner.register` 携带 `protocol_version: "1.1"` 与 `sandboxed: boolean`；主版本不兼容时控制面返回错误码 **`-32010`**（含 `upgrade: "runner" | "server"`），Runner 立即退出不重连。
- **兼容性规则**：新增字段必须可选，新增 Runner 操作必须伴随新 `capability`，不兼容变更必须提升协议主版本号。
- **双向测试守卫**：
  1. 本仓 Rust `crates/vbot-protocol` 与 `crates/vbot-runner/tests/contract.rs` 读取本目录 `tools/*.json` 与 `golden_vectors.json` 跑全量解析与真实执行断言；
  2. Go `vbot-controld` CI 直接引用本仓 `specs/agent-rpc/runner` 的 `tools/*.json` 与 `golden_vectors.json` 校验 `protocol.Ops()` 与真实 `vbot-runner` E2E（单向依赖，不反向依赖 `vbot-app`）。
