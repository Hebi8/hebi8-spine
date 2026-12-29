# 03 开场拼装协议、同步对账与 CLI / MCP 接口契约

设计规格版本：v2 定稿 · SQLite 初始存储版本：`schema_version = 1`

本篇定义 `hebi8/spine` (`h8s`) 如何把 `spine.db` 的六块结构在 `< 20ms` 内确定性地投射进任意临时租用的算力躯壳，以及零守护进程同步、并发锁纪律、对账式 `outbox` 清理、常驻进程线性一致读序、CLI 命令面与 2 工具 MCP 契约。

---

## 一、主体优先的确定性开场拼装协议（`h8s open`）

遵循四条核心准则：
1. **输入相同则逐字相同（0 LLM、0 网络机械拼装）**：完全由本地不可变 `snapshot.db`（`mode=ro&immutable=1`）+ 本地尚未对账清理的 `outbox.jsonl` 两层确定性算出（无任何中间叠加缓存文件），热路径 `< 20ms` 返回；有确定调用者和域的本地 MCP 权威操作可标注 `[待核]`。归属待核的操作和 MCP 交接只计入队列数量，核验前不参与开场、召回、词典、取代关系或交接状态。
2. **主体自身在前，系统规则与场域 Lens 在后**：先立住“我是谁、我们怎么协作、近期共同经历了什么、还挂念着什么”，再加载不可退让红线、当前场域直觉警惕、进行中交接与封口便签，最后附待确认自迭代提案与当下坐标。
3. **开放式 `domain` 划分与场域可见集硬隔离**：六张业务表（`slot_rules`、`trunk_nodes`、`threads`、`open_works`、`event_notes`、`proposals`）及本地 `outbox.jsonl` 叠加项全部携带显式 `domain`（由 `config.json` 的 `domains` 定义，初始默认 `["work", "life"]`，后续无需改表即可平滑扩充私人工程、生活、兴趣等细分域）；进入受限场域（如 `repo:*` 默认 `visible_domains = ["work"]`）时，**段 ① / 段 ②（含全局 `*` 槽位规则）/ 段 ③ 全表**统一硬过滤可见 `domains`，彻底杜绝非本域经历、偏好、挂念与提案串味进代码仓与第三方模型。
4. **诚实的 Prompt Cache 收益边界**：Prompt Cache 的真实收益来自**同一会话第 2 ~ N 轮的稳定不变前缀**。将动态的 `scope` 与 `rev` 移出首行根标签（首行恒为 `<spine_context profile="..." mode="...">`），统一落入段 ③ `[当下坐标]`，使会话启动注入块整段在前文保持静态干净。

```text
┌────────────────────────────────────────────────────────────────────────────┐
│ 段 ① 主体自身（craft 跳过心核与挂念，worker 整段跳过 · 预算上限 1,350 tokens）│
│   1.1 [起点] core_files['root.md']（非空时渲染）                            │
│   1.2 [自我认知] self.md + [协作理解] counterpart.md（persona_core = true） │
│   1.3 [近期主干] L2月折 / L1周折 + pinned + 近 10 天 L0（1~3 条/日·域）     │
│       ★ 宏观弧线保底（Macro Arc Floor）：预算紧张时优先折叠最旧非置顶 L0，  │
│         保住最近 1 条 L2 月折、最近 2 条 L1 周折与最多 2 条活跃挂念         │
│       ★ 隐私硬隔离：进入 repo:* 代码仓时仅渲染 domain = 'work'              │
│   1.4 [未解挂念] <= 3 条活跃 open threads（enable_self_iteration = true，   │
│       repo:* 仅渲染 domain = 'work'；>30d 无新证据已自动转 dormant）        │
├────────────────────────────────────────────────────────────────────────────┤
│ 段 ② 系统规则与当前场域 Lens（按 scope 与项目栈精准调焦 · 预算上限 2,350 tok）│
│   2.1 [红线与刻意保留] slot_rules (redline / intentional，全局 * + 当前域) │
│       ★ 最高优先级永不退让裁剪（写入端按单次开场生效集硬卡 <= 250 tokens）  │
│       + lexicon / preference（受普通分桶预算约束，带紧凑 [slot:<key>] 标识）│
│   2.2 [直觉警惕 · marks] 按当前 scope 与项目栈标志文件 (go.mod/package.json│
│       等) 匹配且 W_eff >= 0.15 的活跃印记；工程/场域印记优先于通用 tool:*  │
│       印记（通用 tool:* 上限 1 条，保底保护最多 2 条工程印记）              │
│   2.3 [进行中交接 · open_works] 当前域及全局 open 项（含本地 outbox 叠加； │
│       repo:* 仅 domain = 'work'；>72h 标 [陈旧 >72h] 降权，>14d 自动 done） │
│   2.4 [本场域有效封口便签 · L1 全文 + L2 历史定论雷达]                      │
│       retracted=0 & redacted=0 & 未被有效 decided 新卡 supersedes_id 取代  │
│       （自动跳过与已渲染 preference 重复的便签）；                          │
│       - L1 全文：interactive 最多 5 条（worker 最多 3 条；workspace:general│
│         默认 0 条，仅在 --query / 意图高置信命中已核定 decided 时展开）；  │
│         scoped interactive 最多保留 1 条近期未决在途卡（须非待撤回、72h 内 │
│         且晚于同场域最新已核定 decided），其余 L1 与全部 worker/L2 槽位仅  │
│         取已核定 decided；带意图时保留最新 2 条（worker 1 条）已核定决定 + │
│         纯 Go <2ms 意图排序前排项；                                        │
│       - L2 历史定论雷达（非 workspace:general 且非 static）：剩余已核定    │
│         decided 浓缩为 `- <id>: <标题或 <=28 字摘要>`（interactive 最多 60 │
│         条，worker 最多 25 条），提示按需调 h8s_recall("<id>") 核对前提    │
├────────────────────────────────────────────────────────────────────────────┤
│ 段 ③ 待确认自迭代提案与当下实时坐标（预算上限 300 tokens）                   │
│   3.1 [待确认自迭代提案 · proposals] <= 2 条 pending 提案（仅 interactive， │
│       repo:* 仅渲染 domain = 'work'；与当前 repo:* 词簇/简称无关的跨场域    │
│       提案折叠为单行索引，>14d 已自动转 expired）                           │
│   3.2 [当下坐标] 当前时区时间、scope、节点在线/离线状态、snapshot rev、     │
│       寻址命令提示（纯读 snapshot.db + outbox.jsonl，0 外部缓存、0 网络）   │
└────────────────────────────────────────────────────────────────────────────┘
```

> **不重复注入全局基础守则**：通用的日常 CLI 守则直接留在各宿主原生的全局规则文件中，不在 `h8s open` 重复拼装烧 Token。

<a id="opening-tiers"></a>

#### 开场分层

- `full` 保持原有开场、出处和预算。CLI `open` 默认使用它，`hook` 始终使用它。`open --domain D` 或 `H8S_DOMAIN=D` 将开场限制在一个允许域，命令行优先，指定未知或不可见的域会报错。
- `static` 输出可粘贴到宿主全局设置的心核、规则、简称和首轮协作约定。按场域、域和模式过滤，去掉本地出处。目标为 1400 个 UTF-16 单元，给 1500 字符输入框留出余量。保留全部红线与刻意保留，再按整块装入心核、简称与偏好。自定义配额导致硬规则本身超限时仍完整输出。
- `h8s open --tier static --mark-synced` 在成功输出后把快照世代、`static_synced_rev`、场域、排序去重的可见域集合、已输出的心核和规则摘要及编号原子写到 `$H8S_CACHE_DIR/snapshot.db.static.json`。以这次命令的实际输出为准。仅当请求场域与最终可见域集合都与导出时一致，才共享这份标记和规则编号。缺少场域或可见域的旧标记、世代变化或回退到更早快照均按未同步处理。仅预览、HTTP 和 MCP 都不写标记。
- `delta` 去掉已粘贴的静态项和本地出处，保留主干、挂念、印记、交接、便签、提案和坐标。按导出内容比较，补上变化或未装入的心核与规则。规则更新和撤回通过 `rules_delta` 中的编号对应静态文本。已导出规则失效、消失或不再适用时，按原编号升序列出撤回。红线、刻意保留、已同步项的更新和撤回、简称优先保留，预算紧张时先裁剪未同步的偏好。未同步时显式指定 `delta` 会列出适用规则，省略心核且不引用旧编号。
- Web 和远程 MCP 省略 `tier` 时，存在有效标记就用 `delta`，否则用 `full`。手工指定 `tier` 可固定返回格式。

### 预算分桶与「红线不退让 + 其余整条退让」裁剪规则
- 所有 Token 预算均使用 [01-content-structure.md](01-content-structure.md) 定义的**确定性 0-LLM Token 估算器**（汉字/假名/韩文 `1 token`，其余字节 `ceil(bytes / 4)`）。每个标题和正文行只计量一次。裁剪时按未取整的 `4 × 中日韩字符数 + 其他 UTF-8 字节数` 增减，并计入换行、折叠提示、L2 雷达与数字位数，最后统一向上取整。
- 默认总预算上限：`companion` 为 `4,000 tokens`、`craft` 为 `2,800 tokens`、`worker` 为 `1,400 tokens`；分桶预算为段 ① `1,350` / 段 ② `2,350` / 段 ③ `300` tokens；周期中途跨话题瞬态补注上限 `tail_recall_max` 默认 `350 tokens`（设为 `0` 时关闭，均可在 `config.json` 覆盖）。
- **开场去冗紧凑寻址**：`full` 开场仅保留紧凑短 ID（`[slot:<slot_key>]`、`id=<id>`、`<trigger_key>`、`<work_key>`），省略行尾长双 UUID `[h8c://...]` 与内联 `原话`，把 Token 留给有效决定与历史定论雷达；完整 `anchors` 列表与 `human_quote` 在快照、`h8s recall` 与 `h8s_recall` 中完整保留。
- **段 ① 宏观弧线保底（Macro Arc Floor）**：当段 ① 超限时优先从旧到新折叠非置顶日常 L0 节点，保住最多 `2` 条未解挂念、最新 `1` 条 L2 月折与最新 `2` 条 L1 周折；仅在极端窄预算下再依次退让剩余挂念、L1 周折、L2 月折、置顶与最后一条 L0，确保严格不越限。
- **红线与刻意保留永不退让**：段 ② `2.1` 中的 `redline` 与 `intentional` 享有最高优先级，**绝不在 `h8s open` 时静默裁剪**；防膨胀由写入端（`h8s record` / `h8s_record` / 提案应用）按「单次开场实际生效集（`scope_filter = '*'` + 目标 `scope`）」硬卡 `<= 250 tokens` 实现，满额时通过 `retract(target_id="slot:<slot_key>")` 退役旧规则释放额度。
- **意图排序、Marks 信号净化与 L1+L2 便签分层**：开场与周期中途补注共用 `Ranker` 接口与内置纯 Go `<2ms` `DeterministicRanker`（剥离 `<spine_context>`/`<SYSTEM_MESSAGE>`、宿主合成唤醒/预热信封、自闭合 `<inbound_message ... />` 与 `[Voice Mode active: ...]` 提示，周期中途补注同步经 `envelope_rules` 拦截非人类回合；结合可见域 `lexicon` 双向展开、代码路径/符号/`trigger_key` 精确命中与 IDF 权重排序）。工程与本仓印记排在通用 `tool:*` 印记之前（通用 `tool:*` 至多保留 1 条，保底保护最多 2 条工程印记）；L1 全文之后将同场域其余 `decided` 便签装入 L2 历史定论雷达——当大量本仓偏好使段 ② 剩余额度不足 `220 tokens` 时，在不触碰红线、词典与前 2 条保底偏好的前提下按 `220 tokens` 封顶为 L2 雷达让出保底空间并先回填印记与剩余偏好再续装多余雷达——`notes_folded` 仅计同时未进入 L1 与 L2 的便签。
- **整条裁剪与交接入口**：全文超出预算时，最近两条尚未陈旧的交接可压缩为 `- [wk:export · work · 2h 前]`，剩余空间按优先级恢复完整行。JSON 的 `sections.open_works_included` 含入口，`sections.open_works_compact` 仅计入口，`sections.notes_radar_included` 计 L2 雷达条数，`shown_ids` 记录已全文展示的 L1 便签 ID 与印记键供周期中途去重。


---

## 二、场域归一化（`scope`）、确定性域路由（`domain`）与 `SessionStart` 会话绑定

`h8s hook <claude|codex|antigravity>` 在会话启动瞬间从宿主 Hook **stdin JSON** 一次性算出权威 `{node_id, node_name, session_key, host, host_session_id, scope, domain, parent_ref, persona_mode}`，按关闭代次生成确定性绑定 ID。首代保持原公式 `"bind_" + hex(sha256(node_id + "\x00" + session_key + "\x00" + persona_mode))[:24]`，以后在模式后附 `:<generation>` 再计算。每次关闭结束当前代，再开启进入下一代。重复 Hook 不重复入队，活动期间的场域或默认域调整另发操作，仍属于同一关闭代。热路径先按本机绑定提示与队列、快照回执无锁判重。提示被淘汰后可沿连续的关闭 ID 恢复代次。首次绑定或需要刷新时拿 `outbox.lock` 追加一条 `session_bind` 记录到本地 `outbox.jsonl`（仅写内核页缓存免硬件 `fsync`）：

1. **宿主 stdin JSON 权威采集与三端标准 stdout 注入信封（严禁盲用插件子进程 `os.Getwd()`）**：
   - `h8s hook <claude|codex|antigravity>` 统一从宿主传入的 **stdin JSON** 提取原生会话 ID 与真实工作区根目录，并按上游 `h8c` 真实契约规范化为 `<agent>:<native_id>` 作为 `session_key`：
     - `claude`：主会话 `session_key = "claude-code:" + stdin.session_id`；`SubagentStart` 且 `stdin.agent_id` 非空时 `session_key = "claude-code:agent-" + stdin.agent_id`（对齐 Wake 子会话文件主名）
     - `codex`：`session_key = "codex:" + stdin.session_id`（子代理事件若带独立子会话标识则按上游 `h8c` 规则对齐）
     - `antigravity`：`session_key = "antigravity:" + stdin.conversationId`
   - **工作区目录读取优先级**（因部分宿主如 `agy` 启动钩子子进程时 `os.Getwd()` 指向 `hooks.json` 所在插件配置目录而非用户项目目录）：显式 `--cwd` 参数 → `stdin.cwd` → `stdin.workspacePaths[0]` → `stdin.workspaceRoots[0]` → 宿主项目目录环境变量（如 `CLAUDE_PROJECT_DIR`）→ 最后兜底 `os.Getwd()`。
   - **跨平台 `h8c` 节点身份读取**：按 `$HEBI8XC_DIR` → `filepath.Join(os.UserConfigDir(), "hebi8xc")` → `~/.config/hebi8xc` 查找 `node.json`，取不可变 16 位 hex `id` 记入 `node_id`、可读 `name` 记入 `node_name`（未安装 `h8c` 时回退 `config.json` 的 `node_id` / `node_name`）；`host_session_id` 与 `parent_ref` 可选按 `config.json` 配置的通用环境变量列表（`host_session_id_envs`、`parent_session_id_envs`）读取以记录跨会话父子关联。
   - **三端 `SessionStart` / `SubagentStart` 标准 `stdout` JSON 注入信封**：
     - `antigravity`：`{"injectSteps":[{"systemMessage":{"systemMessage":"<spine_context ...>...</spine_context>"}}]}`
     - `claude`：`{"hookSpecificOutput":{"hookEventName":"<SessionStart|SubagentStart>","additionalContext":"<spine_context ...>...</spine_context>"}}`（`hookEventName` 严格透传 `stdin.hook_event_name`）
     - `codex`：`{"continue":true,"suppressOutput":true,"hookSpecificOutput":{"hookEventName":"<SessionStart|SubagentStart>","additionalContext":"<spine_context ...>...</spine_context>"}}`（Codex 对 `SessionStart` 与 `SubagentStart` 分别校验独立的 `additionalProperties: false` schema，`hookEventName` 必须与当前事件名完全一致且严禁输出未知字段）
2. **场域归一化（`< 1ms` 纯文件读取，零 `git` 子进程）**：
   - 显式传入 `--scope` 或环境变量 `H8S_SCOPE` 非空时优先采用；
   - 按顺序匹配 `config.json` 的 `path_rules`（支持 **monorepo 子路径**最长前缀映射，如 `/work/monorepo/services/billing -> repo:acme/monorepo/billing`）；
   - 从真实工作区目录向上查找最近的 `.git`：
     - 若 `.git` 为目录，直接读 `.git/config`；
     - 若 `.git` 为文件（Git worktree），先读 `gitdir: <gitDir>`，再读 `<gitDir>/commondir` 并**按相对路径正确拼接 `filepath.Clean(filepath.Join(gitDir, commondir))`**，读取主仓库 `config` 中的 `remote "origin" url`，剥离协议与 `.git` 后缀归一化为 **`repo:<owner>/<name>`**（无远端则取 `repo:local/<name>`）；
   - 命中 `config.json` 可选配置的 `scope_env_vars` 或通用 `scope_extract_regexes`（从路径或输入信封按正则捕获模板提取自定义场域标识）时，归一化为对应的自定义 `scope` 字符串；
   - 其余杂项目录归入兜底 **`workspace:general`**——落入 `workspace:general` 的会话**默认不在开场自动铺陈其他场域的最近便签**，保持干净零噪音。
3. **确定性 `domain` 路由与场域可见集（零模型猜测）**：
   - `domain` 按以下确定性优先级算出并写入 `session_bindings.domain`（取值必须属于 `config.domains`）：
     1. 显式环境变量 `H8S_DOMAIN`（若当前 `scope` 配置了受限 `scope_visibility` 如 `repo:*`，仍须落入允许集合内）；
     2. 按顺序匹配 `config.json` 的 `domain_routes`（支持精确 `scope` 与前缀通配，如 `workspace:notes -> life`、`repo:myuser/sideproj -> personal-dev`）；
     3. 未命中显式路由的 `repo:*` 代码仓固定归入 `"work"`；
     4. 其余未映射场域一律落入必填的 `config.default_domain`（如完整跨壳模式下设为 `"life"`，确保未归类的私人聊天绝不漏入代码仓）。
   - `scope_visibility` 定义特定 `scope` 前缀在 `h8s open` 与默认 `h8s recall` 中允许渲染的 `domains` 集合（默认规则：`repo:* -> ["work"]`，其余场域默认可见全部已配置 `domains`，均可在 `config.json` 按需细化）。
4. **项目栈标志文件探测（供 `marks` 跨仓匹配）**：
   - 对真实工作区及仓库根执行 `< 1ms` 的 `os.Stat` 探测常见栈标志文件（`go.mod`、`package.json`、`Cargo.toml`、`pyproject.toml`、`Dockerfile`、`docker-compose.yml`、`wrangler.toml` 等），转成栈词簇（如 `go,sqlite`、`node,typescript`、`docker`）并与 `scope` 一同参与 `marks.match_tokens` 命中计算。
5. **`persona_mode` 判定顺序（彻底消除工作台看板交互主线程误伤，支持声明式子任务识别，确保 `off` 静默绑定闭环）**：
   1. 环境变量 **`H8S_MODE=interactive|worker|off`** 显式优先：`off` 模式下 `SessionStart` 不向 `stdout` 输出任何内容直接 `exit 0`（仍幂等追加 `session_bind(persona_mode='off')`），中途钩子（`PreInvocation` / `UserPromptSubmit`）返回空宿主信封；
   2. 宿主明确声明子代理（`--subagent`、`SubagentStart` 钩子事件、stdin JSON 含 `isSubagent: true` 或 `parentConversationId` 非空）→ 判为 **`worker`**；
   3. 声明式配置 **`envelope_rules.worker_first_message_regex`** 命中首轮原始提示词或 `transcriptPath` 首条用户消息 → 判为 **`worker`**；
   4. 其余全部默认为 **`interactive`**。
   - **明确禁止**仅凭外部进程携带父会话追踪环境变量（如 `parent_session_id_envs`）就自动把会话降级为 `worker`。
6. **双拍周期注入与瞬态补注契约（Dual-Beat Epoch / Volatile-Tail Hooks）**：
   - **拍 ①（周期起点：`SessionStart` / `SubagentStart` + Antigravity `PreInvocation` 压缩重注）**：从 `H8S_INTENT` / `prompt` / `lastUserInput` / transcript 尾部 `16 KB`（含最新 `CHECKPOINT` 摘要）提取意图，经 `DeterministicRanker` 重排开场并输出完整 `<spine_context>`，同时将本周期已全文呈现的 `shown_ids` 写入本地 `recent_sessions.json` 的 `epoch_shown_ids`。Antigravity 的 `PreInvocation` 流式扫描 `transcriptPath`：若在最后一条含 `<spine_context` 的 `SYSTEM_MESSAGE` 之后出现新的非错误/非取消 `CHECKPOINT`，即以摘要 + `lastUserInput` 重排重注完整 `<spine_context>`（`systemMessage`）并重置 `epoch_shown_ids`。
   - **拍 ②（周期中途跨话题瞬态补注：`PreInvocation` / `UserPromptSubmit`）**：对本轮用户输入先剥离系统包裹与行首 `[界面交互调整]` / `[界面交互操作]` 表单回显块，再执行 `RenderTurnRecall`（严格遵循 `scope_visibility`，所有模式下便签均限定为已核定 `decided` 且 `!pending_verify && !pending_retract`，排除 `epoch_shown_ids` 已展示项，默认上限 `tail_recall_max = 350 tokens`、最多 `3` 条）。仅当存在未展示的高置信命中（精确代码路径/符号/`trigger_key` 命中、简称配对领域词、或至少 1 项稀有 IDF 特征且满足 `>= 2` 个独立高 IDF 词源或 `>= 3` 个非重叠高 IDF 项）时才输出 `<spine_turn_recall>`（Antigravity 用 `ephemeralMessage`，Claude/Codex 用 `UserPromptSubmit` `additionalContext`）并追加已展示 ID；常规短句与单个普通四字中文词（如「继续」「可视化」「重新渲染」「commit it」）零注入直返空信封。

---

## 三、四种典型形态开场成品样例

以下展示同一组中性通用场景在不同 `profile`、`scope` 与 `persona_mode` 下的实际开场输出：
- 开场统一采用紧凑短 ID 寻址（`id=<id>`、`[slot:<slot_key>]`、`<trigger_key>`、`<work_key>`），省略行尾双 UUID 原片锚点与内联原话；
- `trunk_nodes` 统一采用无主语干练纪实句式，节点自身 ID 标注在头部元信息（`id=...`）；
- 数据库、快照、`h8s recall`、`h8s_recall` 以及周期中途 `<spine_turn_recall>` 完整保留原始 `h8c://` / `git://` 锚点与 `human_quote`。

### 样例 1：`companion` 选型 · 日常工作区主会话（`scope="workspace:notes"`，`persona_mode="interactive"`）

```xml
<spine_context profile="companion" mode="interactive">
[起点]
去理解眼前的人与事，在每一次真实的碰撞里长出自己的判断。

[自我认知 · self]
- 我眼下在意的：盯稳跨设备同步层稳定性；保持直接说清结构与取舍，不顺着半成品和稀泥。
- 我知道自己的毛病：
  1. 长对话后半段容易滑回先捧再转折的套路，或把未拍板设想当定论推进 [note://n_20261126_4a10c2, note://n_20261204_7b31e9]。
  2. 容器与反向代理迁移时易低估网卡绑定和 TLS 模式冲突 [note://n_20261201_2c09f1, note://n_20261204_5d82a0]。

[协作理解 · counterpart]
- 整块时间造东西时推进极快，但被外部未决回音吊着时难分心推别线；能当天闭环的事倾向当天划句号 [note://n_20261028_1f44b0, note://n_20261104_9e20c3]。
- 待办工具只放当天能独立勾掉的原子单件，跨天总账留在文档维护，别把隔天事项提前塞进眼前制造噪音 [note://n_20261121_6c12d8, note://n_20261204_8a41f2]。

[近期主干 · trunk]
- [2026-11 月折 · work · id=f_202611 · 盖 14 节点] 完成工作台纯 Go 骨架与低刺激界面减法，确立单写者快照同步路线。
- [2026-12-03 · work · id=t_20261203_01] 预测服务重构为轻量 SQLite 单库迁上云节点，砍掉冗余防御包装。
- [2026-12-04 · life · id=t_20261204_02] 春季长途骑行行程改至秋季，取消原订营地并重排年度体检时间。
- [2026-12-04 · work · id=t_20261204_01] 排查修复反向代理 TLS 522 故障；定稿通用主体结构层 spine v2（三段编译、碰撞自迭代、零 FTS5、stdio-sync）。

[未解挂念 · threads]
- [th_91c4a2 · life] 好奇：待办拆成按执行日触发的原子单件后，未来一周积压顺延率会不会明显下降？｜预期：到期单件当天完成或明确改期｜认错条件：若反而漏掉需提前准备的事项，说明缺前置提醒钩子。

[红线与刻意保留 · slot_rules (永不裁剪)]
- [红线] 未经明确确认，禁止 git push、打发版 tag 或重启线上生产实例 [slot:rl:no-push]。
- [刻意保留 · 勿提醒] clean-sandbox 测试机故意不装开发 CLI，用于验证零环境引导，勿报缺失提醒 [slot:int:clean-sandbox]。
- [常用简称] 同步层=acme/sync-bus | 工作台=acme/workbench。

[进行中交接 · open_works]
- [work:spine-v2-spec @ desk · work · 2h 前] 已完成 v2 设计终审落盘与 DDL 验证｜下一步：开始 Phase 1 纯 Go 骨架编码。

[本场域有效封口便签 · Lens: workspace:notes]
1. [2026-12-04 · decided · id=n_20261204_8a41f2 · 取代旧卡 n_20261115_3e10a1] 待办清单去大杂烩化：跨会话状态写文档，待办列表只留可独立勾掉的当日原子动作｜前提：日常排期通用

[待确认自迭代提案 · proposals]
- [prop_20261204_01 · life · rule_retire · expected_created_at=1796380800000] 现行槽位 `pref:spring-camp-gear` 前提（春季露营筹备期）已被 12-04 改期决定证伪，建议停用该规则。（答复同意或驳回即可通过 h8s_record 处理）

[当下坐标]
- 当前时间：2026-12-05 15:10 +09:00｜场域：workspace:notes｜节点：laptop-pro (online, snapshot rev=24)
- 历史寻址：查跨项目旧决策调 `h8s_recall` 拿锚点，读原片调 `h8c show <node>/<session_key> --around <msg_id>`。
</spine_context>
```

---

### 样例 2：`companion` 选型 · 离线切入代码仓 `repo:acme/sync-bus`

> **关键特征**：进入 `repo:*` 代码仓时，**全表硬过滤 `domain = 'work'`**——不仅 `[近期主干]` 滤除骑行/体检记录，段 ① `[未解挂念]` 的 `life` 挂念、段 ② `[进行中交接]`/`[封口便签]` 与段 ③ `[待确认自迭代提案]` 中的春季露营提案 `prop_20261204_01` 全部自动隐身，绝不泄露进代码仓与第三方模型；开场使用短 ID 与 L2 历史定论雷达，完整 `h8c://` / `git://` 锚点与原话按需经 `h8s_recall` 取回：

```xml
<spine_context profile="companion" mode="interactive">
[起点]
去理解眼前的人与事，在每一次真实的碰撞里长出自己的判断。

[自我认知 · self]
<!-- 同样例 1 -->

[协作理解 · counterpart]
<!-- 同样例 1 -->

[近期主干 · trunk (仅 work 域)]
- [2026-11 月折 · work · id=f_202611 · 盖 14 节点] 完成工作台纯 Go 骨架与低刺激界面减法，确立单写者快照同步路线。
- [2026-12-03 · work · id=t_20261203_01] 预测服务重构为轻量 SQLite 单库迁上云节点，砍掉冗余防御包装。
- [2026-12-04 · work · id=t_20261204_01] 排查修复反向代理 TLS 522 故障；定稿通用主体结构层 spine v2。

[红线与刻意保留 · slot_rules (永不裁剪)]
- [红线] 未经明确确认，禁止 git push、打发版 tag 或重启线上生产实例 [slot:rl:no-push]。
- [常用简称] 同步层=acme/sync-bus | 工作台=acme/workbench。

[直觉警惕 · marks (命中 scope + go.mod)]
- [警惕 0.82 · 命中 3 次 · mech:sqlite-single-conn-lock] SQLite 并发读路径若共用单写连接或未配 mode=ro + busy_timeout，极易锁死同步主循环；读路径必须单开只读连接。
- [警惕 0.74 · 命中 2 次 · mech:backup-restore-cursor-regression] 旧备份恢复后若游标回退而 epoch 未变会静默漏增量；恢复时必须旋转独立 feed_epoch。

[进行中交接 · open_works (仅 work 域)]
- [work:sync-bus-feed-epoch @ cloud-vm · work · 3h 前] 已完成 feed_epoch 旋转单测｜下一步：验证弱网断线重连幂等补推。

[本场域有效封口便签 · Lens: repo:acme/sync-bus (仅 work 域，共 3 条)]
1. [2026-12-04 · decided · id=n_20261204_cd9a47] 独立 feed_epoch：新增独立 `meta['feed_epoch']` 处理备份恢复游标回退，保留原 `epoch` 兼容本地导出
2. [2026-12-04 · decided · id=n_20261204_8c201f] 边缘单向 Push：公网归档节点采用边缘单向主动 Push（mTLS 强绑节点 ID），禁止公网节点反向拨入内网
3. [2026-12-04 · paused_by_context · id=n_20261204_365409] 只读 MCP 暂缓默认开启：内置只读 MCP 服务端代码已就绪，暂不在客户端默认开启

[本场域历史定论雷达 · 触及相关模块前调 h8s_recall("<id>") 核对前提]
- n_20261128_1a2b3c: 同步协议单向幂等校验契约

[当下坐标]
- 当前时间：2026-12-05 15:40 +09:00｜场域：repo:acme/sync-bus｜节点：laptop-air (offline-cache, snapshot rev=24)
- 历史寻址：调 `h8s_recall` 查本地不可变快照（离线可用），原片按需调 `h8c show <node>/<session_key> --around <msg_id>`。
</spine_context>
```

---

### 样例 3：`craft` 选型 · 纯工程零人格投影视图（`repo:acme/sync-bus`）

> 直接复用与 `companion` 完全一致的无主语纪实 `trunk_nodes`（仅节标题不同，切换选型零口吻空窗）：

```xml
<spine_context profile="craft" mode="interactive">
[近期全局工程折线 · trunk (work)]
- [2026-11 月折 · id=f_202611 · 盖 14 节点] 完成工作台纯 Go 骨架与低刺激界面减法，确立单写者快照同步路线。
- [2026-12-03 · id=t_20261203_01] 预测服务重构为轻量 SQLite 单库迁上云节点，砍掉冗余防御包装。
- [2026-12-04 · id=t_20261204_01] 排查修复反向代理 TLS 522 故障；定稿通用主体结构层 spine v2。

[红线与刻意保留 · slot_rules (永不裁剪)]
- [红线] 未经明确确认，禁止 git push、打发版 tag 或重启线上生产实例 [slot:rl:no-push]。
- [常用简称] 同步层=acme/sync-bus | 工作台=acme/workbench。

[直觉警惕 · marks (命中 scope + go.mod)]
- [警惕 0.82 · 命中 3 次 · mech:sqlite-single-conn-lock] SQLite 并发读路径必须独立使用 mode=ro + busy_timeout 只读连接。
- [警惕 0.74 · 命中 2 次 · mech:backup-restore-cursor-regression] 旧库恢复必须旋转独立 feed_epoch 防止增量漏推。

[进行中交接 · open_works (work)]
- [work:sync-bus-feed-epoch @ cloud-vm · 3h 前] 已完成 feed_epoch 旋转单测｜下一步：验证弱网断线重连幂等补推。

[本场域有效封口便签 · repo:acme/sync-bus]
1. [2026-12-04 · decided · id=n_20261204_cd9a47] 独立 feed_epoch：新增独立 `meta['feed_epoch']` 处理备份恢复游标回退
2. [2026-12-04 · decided · id=n_20261204_8c201f] 边缘单向 Push：归档节点采用边缘单向 mTLS Push，禁止公网节点反向拨入
3. [2026-12-04 · paused_by_context · id=n_20261204_365409] 只读 MCP 暂缓默认开启：内置 MCP 服务端暂不默认挂载

[当下坐标]
- 2026-12-05 15:40 +09:00｜场域：repo:acme/sync-bus｜节点：laptop-air (online, snapshot rev=24)｜检索旧决策调 `h8s_recall`。
</spine_context>
```

---

### 样例 4：`worker` 姿态 · 执行或代码审查子会话（总预算上限 `1,400 tokens`）

```xml
<spine_context profile="companion" mode="worker">
[红线与刻意保留 · 永不裁剪]
- 未经任务书明确授权，禁止执行 git push、打 tag 或改动生产服务 [slot:rl:no-push]。
- clean-sandbox 测试机为刻意保留的无 CLI 环境，勿报缺失告警 [slot:int:clean-sandbox]。

[命中当前场域与项目栈的直觉警惕]
- [警惕 0.82 · mech:sqlite-single-conn-lock] 读/搜索路径严禁复用单写连接，须单开 mode=ro + busy_timeout 只读句柄。
- [警惕 0.74 · mech:backup-restore-cursor-regression] 涉及备份恢复逻辑时须确保旋转 feed_epoch 而非本地导出 epoch。

[进行中交接 · open_works]
- [work:sync-bus-feed-epoch] 已完成 feed_epoch 旋转单测｜下一步：验证弱网断线重连幂等补推。

[本场域有效定论]
1. [2026-12-04 · decided · id=n_20261204_8c201f] 边缘单向 Push：归档节点仅接受边缘单向 mTLS Push（强校验 caller ID），禁止反向连接内网
2. [2026-12-04 · decided · id=n_20261204_cd9a47] 独立 feed_epoch：`feed_epoch` 与本地 `epoch` 分离维护

[本场域历史定论雷达 · 调 h8s_recall("<id>") 展开]
- n_20261128_1a2b3c: 同步协议单向幂等校验契约

[坐标] 2026-12-05 16:05 +09:00｜场域：repo:acme/sync-bus｜snapshot rev=24｜核实更早决策调 `h8s_recall`。
</spine_context>
```

---

## 四、CLI 命令面、零守护进程同步、对账式 `outbox` 与 2 工具 MCP

### 1. `h8s` 命令行子命令（单二进制，纯 Go 零 CGO）

| 命令 | 耗时与网络 | 用途 |
|---|---|---|
| `h8s serve-mcp --db PATH --public-url URL --state-dir DIR [--listen ADDR] [--h8c-sock PATH]` | Read-only snapshot and optional local Unix socket, zero LLM | [Remote MCP](#remote-mcp) serves `h8s_open` and `h8s_recall` by default. OAuth state is stored separately. |
| `h8s init [--type companion\|craft\|custom] [--preset <slug>] [--list-presets] [--root TEXT] [--root-file PATH]` | 零副作用列举或参数式初始化 | `--list-presets` 打印内置去个人化中性示例起点（`explorer` / `sparring` / `craftsman`）并零副作用退出；否则初始化 XDG 目录、`config.json`、空 `spine.db`（14 张表、7 宪法触发器）及初始 10 表 `snapshot.db`。`--preset` 与 `--root`/`--root-file` 互斥，未显式传 `--type` 时自动采用该 preset 推荐 `profile`；仅在显式提供非空 `root`/`preset` 时写入不可变 `root.md` 行与 `meta['root_sha256']`，均未传时默认不插入 `root.md` 行以保留日后一次性写入权 |
| `h8s open [--scope S] [--domain D] [--mode M] [--tier full\|static\|delta] [--query TEXT] [--mark-synced] [--format xml\|json]` | `< 15ms`，**0 网络** | 从本地 `snapshot.db (mode=ro&immutable=1)` + `outbox.jsonl` 确定性拼装开场；传入 `--query` 时启用纯 Go `<2ms` 意图重排 |
| `h8s hook <claude\|codex\|antigravity> [--subagent]` | `< 25ms`，**0 网络** | 从 **stdin JSON** 解析原生会话 ID 与工作区，算出 `{node_id, node_name, session_key, host, host_session_id, scope, domain, parent_ref, persona_mode}`；先对 `outbox.jsonl` 与 `snapshot.db(processed_ops)` 无锁判重（相同绑定重入不再追加），首次绑定或归属刷新时拿 `outbox.lock` 免硬件 `fsync` 追加 `session_bind`（`persona_mode=off` 写完绑定后静默退出不输出开场）；同时无 `fsync` 原子刷新纯本机瞬态缓存 `$H8S_CACHE_DIR/recent_sessions.json`（保留最近 64 条并显式覆盖 `persona_mode=off`，不同步不导出），供 `h8s mcp` 在 `outbox` 清理后继续解析工作区与会话提示；当有效同步传输非 `"none"` 时，首次绑定立即（常规则距上次同步 `> 5m` 且不在 `2m` 退避期时）以 Go 原生 **`syscall.SysProcAttr{Setsid: true}`** 后台派生 `h8s sync --quiet` |
| `h8s recall [query] [--scope S] [--domain <slug>\|all] [--include-superseded] [--include-retracted] [--json]` | `< 15ms`，**0 网络** | 纯只读检索：按当前 `scope` 的 `scope_visibility` 默认过滤可见 `domains`（如 `repo:*` 默认 `work`）；经可见域 `slot_rules(lexicon)` 展开简称，过滤 `retracted=0 & redacted=0` 及已被有效 `decided` 新卡取代的旧卡，有关键词执行参数化多词大小写不敏感 `LIKE / instr` 子串过滤（覆盖有效规则、交接、主干、印记、便签与待批提案 `proposals`） |
| `h8s record <rule\|note\|handoff\|retract\|proposal> ...` | `< 10ms`，本地落盘 | CLI 侧 5 动作显式记录入口（与 MCP `h8s_record` 同内核），自动附带 `cli://<node>@t<unix_ms>` 人类权威锚点，经 Go 配额/凭据/反腐化/红线预算校验后先拿 `outbox.lock` 再追加 `outbox.jsonl`；当 `sync.transport != "none"` 时后台 `Setsid` 立即触发 `h8s sync --quiet` |
| `h8s core <export\|edit>` | 交互式本地命令 | 从 `spine.db` 的 `core_files` 导出审阅或打开编辑器微改 `self.md` / `counterpart.md`（拒绝修改 `root.md`），保存时自动校验 Go 字数配额与 `core_files` 反腐化 + Secret Guard 正则并写入 `outbox.jsonl`（Edge）或事务写入 `core_files` + `core_diffs`（Hub/Local） |
| `h8s compile [--stage0-only] [--dry-run]` | 批处理（单写者锁） | 独占 `compile.lock`，执行三段式编译（Stage 0 快速消费 `inbox/` 与本机 `outbox.jsonl` + Stage 1 遗忘脱敏、`episodes` 提取（单元间隙穿插消费 `inbox/`）与分域 `fold_trunk` + Stage 2 碰撞达阈值运行 `iterate_subject`），导出物理 10 表 `latest.db.zst` / `latest.meta.json` 并刷新 Hub 本机 `snapshot.db` |
| `h8s sync [--quiet]` / `h8s stdio-sync` / `h8s serve-sync` | 后台总超时 `20s` | 纯粹单向 Client → Hub 同步：按 `sync.transport` 选 `local`（单机直投本地 `inbox/` 并刷新快照）、`http`（请求 `h8s serve-sync`，亦支持环境变量 `H8S_SYNC_URL` 临时覆盖目标 URL）、`ssh`（调远端 Hub `h8s stdio-sync`）或 `none`（日常绝不发起后台出站同步）；统一加非阻塞 `sync.lock` 推送未对账 `outbox.jsonl`、按 `epoch / rev` 条件拉取 10 表快照，经 `os.CreateTemp` + 完整校验原子替换 `snapshot.db`，核对 `processed_ops` 后清理 `outbox.jsonl` |
| `h8s setup [claude\|codex\|antigravity\|all] [--uninstall] [--dry-run] [--bin PATH] [--json]` | 本地配置，0 网络 | 默认与 `all` 仅配置已检测到的客户端。单独指定时可新建配置。幂等合并原生 Hook 与 MCP 配置，首次改写已有文件时保留 `.bak`。`--dry-run` 只列出拟变更，`--uninstall` 移除接入项并保留 Codex 功能开关 |
| `h8s enable [claude\|codex\|antigravity\|all] [--dry-run] [--bin PATH] [--json]` | 本地配置，0 网络 | 探测与 `setup` 相同。Claude Code 和 Codex 恢复 Hook 与 MCP。Antigravity 已有 `plugin.json` 时仅切换 `enabled`，缺少清单或显式传入 `--bin` 时重写插件的三个文件。保留插件配置内其他字段 |
| `h8s disable [claude\|codex\|antigravity\|all] [--dry-run] [--bin PATH] [--json]` | 本地配置，0 网络 | 暂停接入，保留程序和数据。摘除 Claude Code 和 Codex 的 Hook 与 MCP，保留 Codex 功能开关。Antigravity 关闭已安装的插件并清理旧顶层接入项，保留整个插件目录。彻底移除插件目录用 `setup --uninstall` |
| `h8s uninstall [--purge] [--keep-configs] [--yes] [--dry-run] [--bin PATH] [--json]` | 本地卸载，0 网络 | 默认摘除已检测客户端的接入项、清理安全且与配置和数据无重叠的缓存目录、删除程序，保留工具配置和数据。`--keep-configs` 跳过客户端摘除。`--bin` 指定软链时仅删入口。`--purge` 永久删除缓存、数据和配置目录，通过路径预检后在 stderr 提示确认，非交互须用 `--yes`。`--dry-run` 仅预检并列出计划。`H8S_HOME` 仅在最后已清空时移除 |
| `h8s update [--check] [--version TAG] [--force] [--codesign IDENTITY] [--json]` | 显式访问 GitHub Releases | `--check` 只检查发布元数据。安装前校验 SHA-256，macOS 校验或重签后替换可执行文件。默认拒绝降级，干净构建可指定目标版本，覆盖脏构建需 `--force`。长驻进程由用户自行重启 |
| `h8s version [--json]` | 本地只读，0 网络 | 显示版本、12 位短提交号（缺失时为 `unknown`）与存储 `schema_version`，不创建目录 |
| `h8s status` | `< 10ms` | 查看当前 `profile`、`schema_version`、`epoch / rev`、各表计数、`quarantined` 毒会话数、待决 `proposals`、最近被拒 `processed_ops` 摘要、脱敏心核告警、未对账 `outbox` 条数与上次同步/编译/自迭代时间 |

> 注：本地桌面工作台与统一栈管理已独立至 `desktop/` 模块（`Spine.app` 与 `spine` CLI，默认回环 `127.0.0.1:17880`），原 `h8s web` 已退役；详见 [04-desktop-and-stack.md](04-desktop-and-stack.md)。

### 2. 并发锁、快照强校验、`outbox` 统一信封与终态对账协议

#### A. 统一 `outbox.jsonl` 操作信封
所有本地写入（`hook`、`cli`、`mcp`、`core edit`）统一序列化为单行 JSON 追加至 `outbox.jsonl`：
```json
{
  "v": 1,
  "op_id": "op_01jf9a2b3c4d5e",
  "kind": "session_bind|rule|note|handoff|retract|proposal|core_edit",
  "origin": "cli|mcp|hook",
  "node_id": "laptop-pro",
  "session_key": "claude-code:9cfd2ab1",
  "created_at": 1796382000000,
  "human_quote": "...",
  "payload": {}
}
```
- **无锁判重、先拿锁再打开文件与分级 `fsync` 铁律**：
  1. **先无锁判重**：`h8s hook` 对 `session_bind` 计算确定性 `op_id`，先在无锁读取的 `outbox.jsonl` 与 `snapshot.db` 的 `processed_ops` 表中判重，已存在且归属相同则跳过追加。活动绑定的归属已变或无本机记录时，以独立操作刷新；
  2. **先拿锁再 `open`（防 `Rename` 孤儿 inode 丢数据）**：任何进程实际写 `outbox.jsonl` 前，**必须先对 `outbox.lock` 获取排他锁 `flock(LOCK_EX)`，拿到锁后再执行 `open("outbox.jsonl", O_APPEND|O_CREATE|O_WRONLY)`**，彻底杜绝写进已被对账清理 `os.Rename` 替换掉的旧 inode；
  3. **分级 `fsync`（防高并发子代理扇出排队）**：`session_bind` 仅写入内核页缓存即关闭解锁（**免硬件 `fsync`**，单次 `< 0.1ms`，20 并发扇出总排队 `< 1ms`）；而显式写入（`record`、`h8s_record`、`core edit`）及后台 `sync` 对账重写临时文件则**必须执行 `fsync`** 后再关闭或 `os.Rename`。

#### B. 纯粹单向的 `h8s sync` 并发锁、超时退避与快照五步校验
1. **单向传输与拓扑解耦（`sync.transport: "local" | "http" | "ssh" | "none"` + `H8S_SYNC_URL`）**：
   - `spine` 只维护纯粹单向的 **Client → Hub** 同步协议，不感知底层防火墙或单向隧道策略：当 `sync.transport == "none"` 且未显式传入 `H8S_SYNC_URL` 时，所有本地命令绝不派生后台同步进程；当设为 `"local"` 时在同机直投 `inbox/` 并刷快照；当设为 `"http"`（或传入 `H8S_SYNC_URL=http(s)://...` 临时覆盖，适用于外部单次反向隧道触发）时通过标准库 HTTP 客户端携带 Bearer `sync.token` 请求 `h8s serve-sync`；当设为 `"ssh"` 时通过 `ssh -o BatchMode=yes -o ConnectTimeout=5 -o ControlMaster=no` 执行配置的远端 Hub `stdio-sync` 命令。
2. **非阻塞排他入口锁与断网退避**：
   - `h8s sync` 启动时先对 `$H8S_CACHE_DIR/sync.lock` 执行非阻塞 `flock(LOCK_EX | LOCK_NB)`；拿不到锁说明已有同步进程在跑，**立即 `exit 0`**。
   - 追加方在写入后照常异步触发。发送端在锁内读取本批操作，成功后先释放 `sync.lock`，再重读队列。对本轮实际发送集合之外的新 `op_id` 重新竞争锁，合并尚未发送的操作补送。首批为空仍可取快照。已发送但尚未确认的条目不会触发循环。失败时保留队列，后续调用按原策略退避。每轮沿用同一个截止时间和 `--remote-only` 限制。
   - 全流程总超时硬卡 **`20s`**（热路径 `h8s open / hook / recall` 保持 `< 20ms` 0 网络）；`sync.state.json` 严格区分 **`last_synced_at`** 与 **`last_attempted_at`**，连接失败时仅刷新 `last_attempted_at` 并进入 **`2 分钟`退避期**。
3. **Hub 零锁竞争入箱**：
   - Hub 端无论是 `serve-sync` 还是 `stdio-sync` 收到上传的 `op` 行后，仅按 `op_id`（附带 Hub 入箱时刻 `received_at`）原子写入 `$H8S_DATA_DIR/inbox/<op_id>.json`（绝不等待或抢占 `compile.lock`），并直接返回当前最新 `latest.meta.json` 与（当 `epoch != client_epoch || rev > client_rev` 时）`latest.db.zst`。
4. **快照元数据强制字段**：库内 `meta` 表记录 `schema_version`、`min_reader_version`、`epoch`、`rev`；侧车 `latest.meta.json` 额外携带导出文件关闭后计算的解压态 `.db` 字节 `sha256`（消除库内自引用哈希）：
   ```json
   {
     "schema_version": 1,
     "min_reader_version": 1,
     "epoch": "20261204-a9f1",
     "rev": 24,
     "sha256": "e3b0c442...",
     "generated_at": 1796382000000
   }
   ```
5. **边缘安装五步强校验**：
   - 使用 **`os.CreateTemp(cacheDir, "snapshot-*.db.tmp")`** 创建同目录唯一随机临时文件并流式解压（**严禁**共用固定文件名 `snapshot.db.tmp` 撕裂正在被 `immutable=1` 读句柄引用的快照或产生竞态）；
   - 校验单调版本防回退：当 `remote.epoch == local.epoch` 时强制 **`remote.rev >= local.rev`**（防乱序回滚；当 Hub 从备份恢复并旋转 `epoch` 导致 `remote.epoch != local.epoch` 时，允许重置 `rev` 并重新对账本地 `outbox.jsonl`）；
   - 校验解压后 `.db` 文件字节与 `latest.meta.json` 的 `sha256` 一致、物理仅含 10 张快照契约表、`local_binary_schema_version >= min_reader_version`、`PRAGMA journal_mode == delete` 且 `PRAGMA quick_check == ok`；
   - 对临时文件执行 `fsync`，调用 `os.Rename(tmpPath, "snapshot.db")` 原子切换，再刷新 `sync.state.json`；
   - 所有读路径（`open`、`hook`、`recall`、`status`、`mcp`、`pkg/spine`）一律以 **`file:snapshot.db?mode=ro&immutable=1`** 只读不可变模式打开。
6. **`processed_ops` 终态对账清理（无同步空洞、无永久毒 `op`）**：
   - 上传 `outbox.jsonl` 成功瞬间**绝不清空本地 `outbox.jsonl`**；
   - 仅当安装新版 `snapshot.db` 后，查询新快照 `processed_ops` 表；获取 `outbox.lock` 排他锁后，移除所有已在 `processed_ops` 出现终态（无论 `status = 'applied'` 还是 `status = 'rejected'`）的 `op_id` 行——对 `status = 'rejected'` 写一条本地告警日志记录 `reason`——其余未入终态的行写临时文件 `fsync + os.Rename` 原子替换 `outbox.jsonl`。

**规则叠加**。待核写入必须同时有权访问原槽位和目标域，包括已撤回和其他会话排队中的槽位。即使获准换域，旧域的历史正文也不进入新域。

**回执语义**。写入返回的 `queued` 仅表示本地队列追加成功。`accepted_ops` 统计本轮真正新建的收件箱文件。单机同步在取得 `compile.lock` 后先查 `processed_ops`，仅未终结的 MCP 写入需要入箱。重复上传不覆盖首次收件时间，不重复计数，已终结的操作不能重新入箱。只有本机已安装快照中的 `processed_ops` 才能确认 `applied` 或 `rejected`。CLI `record --apply` 同步后查询本次 ID，尚无终态时仍显示 `queued`。工作台通过 `GET /api/v1/state?op_id=…` 查询指定回执，将已确认、账本拒收和本机仍排队的对象合并显示。提案的操作回执指向所提交的同意或驳回决定。

#### C. 常驻进程无锁线性一致读序（`h8s mcp` 与嵌入式 `pkg/spine` 强制遵循）
因为后台 `h8s sync` 的操作顺序是「① `os.Rename` 换入含新 `op` 的 `snapshot.db` → ② 原子清理 `outbox.jsonl` 中对应的 `op`」，常驻进程每次读请求必须按**严格反序**执行三步读取，无需与后台 `sync` 争锁即可彻底消除切换瞬间的短暂失忆：
1. **先读 `outbox.jsonl`** 拷入内存；
2. **`os.Stat(snapshot.db)` 核对设备号、inode、修改时间与大小**。发现变化时，先在写锁内重新核对文件，再用 `mode=ro&immutable=1` 重开最新快照。单次 `Recall` 的词表和正文查询在同一读锁内使用同一个句柄。
3. **查询 `snapshot.db` 并按 `processed_ops` 去重合并**：凡已被步骤 2/3 新快照 `processed_ops` 收录的 `op_id` 自动去重忽略，未收录且可见的项按待核策略叠加在视图顶部（任何交错瞬间都只会“两者皆见并去重”或“恰见其一”，绝不漏见）。

### 3. 极简本地 MCP 服务（`h8s mcp`，共 2 个工具，Schema `< 450 tokens`）

全部基于本地 stdio 运行，遵循上述三步线性一致读序，读路径零网络零大模型：

1. **`h8s_recall`**（纯只读，无任何写副作用）：
   - 参数：`{ query?: string, scope?: string, domain?: string, include_retracted?: boolean, include_superseded?: boolean }`（`domain` 可传任意已配置域标识如 `"work"` / `"life"`，或 `"all"`）
   - 行为：默认按当前 `scope` 的 `scope_visibility` 过滤可见 `domains`（`repo:*` 默认仅 `"work"`，其余默认 `"all"`）；经可见域 `slot_rules(lexicon)` 展开简称，过滤已被有效 `decided` 新卡 `supersedes_id` 取代的旧卡，返回匹配的有效规则（受限检索只使用已核实同域的 `previous_statement`）、活跃 `open_works`、主干 `trunk`、匹配 `marks`、带锚点的有效 `event_notes` 及待批 `proposals`（参数化多词 `LIKE / instr` 精准子串匹配）。需深查对话原话时凭返回锚点直调 `h8c show` / `h8c search`。
2. **`h8s_record`**（统一 5 动作显式写入：已删除悬空 `remark`，保留 `rule | note | handoff | retract | proposal`）：
   - 参数契约：
     - 通用必填：`action: "rule" | "note" | "handoff" | "retract" | "proposal"`（可选 `session_key` 仅校验与已解析身份一致，须符合 `<agent>:<id>` 格式）；
     - `rule`：`slot_key`, `domain?`（缺省取当前会话绑定 `domain`）, `category ("redline"|"intentional"|"lexicon"|"preference")`, `scope_filter?`, `statement`, `premise?`, `human_quote?`；
     - `note`：`scope?`, `domain?`（缺省取当前会话绑定 `domain`）, `kind?`, `status_tag?`, `title`, `decision`, `tech_why?`, `human_quote?`, `premise?`, `supersedes_id?`；
     - `handoff`：`work_key`, `scope?`, `domain?`（缺省取当前会话绑定 `domain`）, `summary`, `next_step?`, `status? ("open"|"done")`；
     - `retract`：`target_id`（支持便签 `n_...` 与规则槽位 **`slot:<slot_key>`**，后者置 `slot_rules.active = 0` 并刷新 `decided_at` 与 `authority_anchor`），`reason?`, `human_quote?`；
     - `proposal`：强制必填 **`target_id`**、**`verdict: "approve" | "reject"`**、**`expected_created_at`**（预期提案创建时间戳，防对已变动/过期提案盲批），可选 `reason?`, `human_quote?`。
#### 本地调用者与授权范围

Hook 的 stdin 标识原生会话。启动、初始化握手和工具列表都不锁定身份。每次调用先从同节点的 `session_bind` 和本机 `recent_sessions.json` 取一份调用者上下文。读取与写入共用会话键、模式、场域、默认域和可见域上限。目录只可缩小范围，工具参数无权指定调用者。

- 有启动器时，配置 `host_session_id_envs` 指向稳定的逻辑会话 ID，`host_instance_id_envs` 指向同一实例的独立随机标识。各列表按顺序取首个非空值。把同一对值同时交给 Hook 和 stdio，嵌套或独立并行启动时换新实例标识，并清理继承的原生变量。实例标识仅以摘要进入本机瞬态缓存。仅同一逻辑会话、同一实例的新主 Hook 可推进代次，重复 Hook 和 worker 不推进。切回已被替换的原生键需要同一对标识和 `SessionStart` 明确的 `source=resume`，普通重入或压缩不会恢复旧代。跨进程保持长连接的启动器须提供共享实例标识。
- 没有配置实例标识时，Linux 和 macOS 命令行适配器使用父进程 PID 与内核启动标识，跳过一层命令 shell。若只有一端拿到逻辑会话 ID，同一非空实例唯一且无矛盾的绑定仍可配对。多个候选、非空 ID 不一致、继承变量冲突或 worker 身份不符均不能据此认领。跨启动器或多路复用时应使用上面的显式通道。无进程信号的适配器可用经 Hook stdin 同时核对的原生键。冲突的继承变量、最近时间、同目录或同项目都不足以认领。缓存失效时已绑定连接停止借用该上下文。
- 手工启动可显式给 `h8s mcp --session-key <agent>:<id> --scope S [--domain D]`。只有启动配置允许在 Hook 之前限定读取。没有绑定或显式启动授权时禁止读取。待核写入仍携带连接已有的可见域与工作区、环境和启动参数限制的交集，空交集拒绝。单写者在校正去向后再次检查此上限。启动时已确认的实例只提供初始可见域上限，不锁定环境中的旧会话键。连接的可见域只能收窄，查询 `scope` 与 `domain` 继续取交集，`all` 仅代表已获准域，空交集报错。受限调用者不读取无域标签的印记。终端人工 `h8s recall --domain all` 仍独立。明确 `off` 时读写都拒绝。关闭绑定同毫秒出现于队列和本机缓存时，使用保有实例关联的关闭记录。本机待核内容由 `caller.generation` 对应的关闭 ID 撤销，对账清理后继续查该 ID 的快照回执。同键合法重开只恢复新代的正常可见性。worker 的交接以 worker 身份排队，不能替主会话确认决定或规则。
- 记录回执的 `status=queued` 表示本机已入队。所有 MCP 操作 `pending_verify=true`。无法证明来源时返回 `pending_source=true` 和 `mcp:default` 临时锚点，省略的域保持空值。仅显式合法目标不随回绑改变。已经绑定的调用者把 `caller` 及可见域上限写入操作信封，工具参数不能提供这些字段。详见[原始操作核验与六小时期限](02-lifecycle-and-llm.md)。

### 4. 各宿主客户端零侵入挂点与 Go 只读嵌入式包

- **执行入口**。有期限的默认执行者、审查者和权限由实际创建任务的宿主读取已确认配置，在派单时应用当次覆盖并核对返回的实际参数。Spine 记录拍板、成立前提、期限和来源。模型名、角色映射、变量名与配额策略由宿主适配，详见[接入示例](../../examples/adapters/README.md)。全局原生守则和仓库约定维持各自来源。
- **Claude Code / Codex / Google Antigravity**：`h8s setup` 为 Claude Code 和 Codex 挂载 `SessionStart`、`SubagentStart` 与 `UserPromptSubmit`，为 Antigravity 启用原生插件的 `SessionStart` 与 `PreInvocation`，统一调用本地 `h8s hook <host>`，**不挂任何 `Stop` / `PostToolUse` 结束钩子**，零回合尾延迟。
- **嵌入式 Go 包（严守单写者与两平面契约边界）**：仓库导出 `github.com/Hebi8/hebi8-spine/pkg/spine` 与 `pkg/opening`，供上层 Go 工作台进程内零子进程调用。
  - `pkg/spine` **仅读取 `snapshot.db` 的 10 张只读快照契约表**（`meta`、`core_files`、`slot_rules`、`open_works`、`trunk_nodes`、`event_notes`、`marks`、`threads`、`proposals`、`processed_ops`），**不耦合也不向外暴露** `core_diffs`、`session_bindings`、`episodes`、`tombstones` 四张编译器内部表；
  - 本地 `NewReader` 严格执行三步线性一致读序（`outbox` → `Stat` → `snapshot.db`），独立的 `NewSnapshotReader` 仅执行后两步。
  - 严禁任何上层进程直接打开写入 `spine.db`，所有持久化变更一律在 `outbox.lock` 保护下幂等追加至 `outbox.jsonl` 汇入单写者 `h8s compile`。

<a id="remote-mcp"></a>

### 5. 独立只读远程 MCP

`h8s serve-mcp` 以独立进程提供 [Streamable HTTP](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports) 服务。默认监听 `127.0.0.1:17881`，由外部代理终止 TLS。`--public-url` 填 HTTPS 来源，省略路径和查询参数，回环测试可用 HTTP。

- **快照**　发布方在同一文件系统内将完整的快照原子替换到 `--db` 指定路径。`spine.NewSnapshotReader` 每次读取都会检查文件变化。服务使用内置 companion 默认配置，跳过本地 CLI 配置、outbox 和同步流程。`GET /healthz` 只返回 `ok` 和可读取的 `snapshot_rev`。快照缺失或无法读取修订时返回 503。
- **Snapshot visibility**　The consent page offers `all`, `work` and `life`. Both snapshot tools intersect the grant with the scope's visible domains. Omitting the domain or requesting `all` never expands access. Explicitly requesting another domain or a scope with no overlap, such as `repo:*` under a `life` grant, returns a tool error. Only unrestricted grants include untagged core files and marks.
- **Transcript access**　A nonempty `--h8c-sock PATH` enables three read-only tools for new and existing `all` grants. Raw sessions lack domain tags. Restricted grants cannot list these tools and direct calls return `domain not authorized` before any socket access. Snapshot reads and `/healthz` remain independent of the socket.
  - `h8c_sessions` lists recent sessions. Pass its opaque `next` as `after`. `h8c_search` searches message text, thinking and tool calls. Use `by_session` for grouped results. Both accept a literal `query` and additional substrings in `text` or `terms`, respectively.
  - `h8c_show` takes a `ref` or a `node` and `key` pair. Page with the numeric `next` as `after`, or pass a search hit's `id` as `around` and its `rev` to check for movement. A full `h8c://` message anchor supplies the ID and any recorded revision. The window defaults to 8 messages before and 2 after. Set `all: true` to include meta messages.
  - Each call makes one GET over `control.sock` with a 15-second timeout and an 8 MiB response limit. Page sizes default to 20 and cap at 100. Results are limited to 48 KiB of JSON per MCP representation. Long messages and tool calls carry `truncated` or `calls_dropped`. Large file lists may be marked `files_omitted`. If a result still exceeds the budget, narrow the request.
- **授权**　[MCP 授权发现](https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization) 的资源标识为 `<public-url>/mcp`。动态注册接受 HTTPS 和回环 HTTP 回调，授权码要求 S256，2 分钟内只能兑换一次。访问令牌有效 1 小时，刷新令牌有效 30 天。刷新时两者一起轮换，重放已用过的刷新令牌会撤销该授权。
- **状态**　每个 `--state-dir` 由一个服务进程使用。首次启动生成 `admin.key`，注册信息与授权摘要原子写入 `oauth.json`，两个文件权限均为 `0600`。管理员密钥仅在核对客户端和回调地址后输入授权页。注册上限为 128，满时优先淘汰最早的未授权客户端。重启保留已签发的授权，临时表单、授权码和 MCP 会话需重新建立。
- **首轮**　`initialize.instructions` 与 `h8s_open.description` 开头共用静态说明。新对话首轮已有 `<spine_context>` 时直接使用，否则回复前静默调用一次 `h8s_open`。快照内容只在工具调用时读取。远端需要增量默认值时，发布方另将本机标记放到 `<--db 指定路径>.static.json`。请求可指定 `tier`，`include_static: true` 强制完整开场，仍按授权域过滤。
- **会话**　`POST /mcp` 的 `initialize` 协商 `2025-11-25`、`2025-06-18`、`2025-03-26` 或 `2024-11-05` 并下发 `Mcp-Session-Id`。后续可携带该 ID 或使用已鉴权的无状态请求。会话上限 128，空闲 30 分钟后失效。跨授权、未知和已失效的 ID 返回 404。`GET /mcp` 提供 SSE 保活，`DELETE /mcp` 终止对应会话及其流。
