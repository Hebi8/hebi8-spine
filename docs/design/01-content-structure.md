# 01 `spine` 的内容结构、不变式与存储规格

设计规格版本：v2 定稿 · SQLite 初始存储版本：`schema_version = 1`

本篇定义 `hebi8/spine` (`h8s`) 存储什么、不存什么、六块核心结构的精确约束、Go 单写者层的唯一配额真相源、XDG 目录布局，以及 `spine.db` 的完整 SQLite `schema_version = 1` DDL（共 **14 张标准表、0 张虚表、7 个宪法级不可变/禁删触发器**）。每一项约束均直接对应 [README.md](README.md) 中的五大目标 `G1 ~ G5`。

---

## 一、定死的八条不变式（Invariants）

以下八条是存储内核级铁律，由 **SQLite 结构约束 + 7 个宪法级触发器**与 **Go 单写者写入校验层**分工硬拦截，不依赖任何提示词自觉：

1. **无锚点不落盘，定论必绑人类权威确认（对应 G2 / G3）**：
   - 写入 `spine.db` 任意业务表（`slot_rules`、`open_works`、`trunk_nodes`、`event_notes`、`marks`、`threads`、`proposals`）的记录必须携带至少 1 个合法结构化出处锚点（`Anchor`）；运营与账本表（`meta`、`session_bindings`、`episodes`、`processed_ops`、`tombstones`）豁免业务锚点；
   - 每张 `status_tag == 'decided'` 的 `event_notes` 及每条写入 `slot_rules` 的规则，必须单独绑定指向真实 `author_kind == 'human'` 消息（或终端直敲的 `cli://` 操作、Hub 6 小时内回绑真人的 MCP 操作、已批准的 `proposal`、或 `legacy://` 存量迁移）的 `authority_anchor`；
   - `slot_rules` 的原话核验在写入/回绑期瞬时执行、不落库存储 `human_quote` 列；定论的真人确认消息净长 `< 12` 字时 `event_notes.human_quote` 强制置空且 `anchors_json` 同时绑定「紧邻的前一条助手方案锚点 + 该真人确认锚点」；后台提取的非空 `human_quote` 经 NFKC + 去全部空白归一化后若仍非 `clean_human_text` 子串，仅清空 `human_quote` 并记编译告警，保留 `decided` 不回滚、不降级。
2. **分层反腐化拦截，词边界凭据守卫（对应 G2）**：
   - 反腐化正则严格分层：语义化版本号、IP/端口与两级以上路径**仅拦截 `core_files`**（`self.md` / `counterpart.md`）；`slot_rules` 仅拦截凭据、混合十六进制提交 SHA 与瞬时工单状态词，合法放行 `intentional` 路径封条与 `lexicon` 词典语法；
   - 带 `\b` 词边界的凭据密钥拦截正则（Secret Guard）应用于**全库所有可写文本列**：显式 `h8s record` / `h8s_record` / `h8s core edit` 命中直接拒收，后台会话提取命中则原地替换为 `[REDACTED_SECRET]` 打码落库并记脱敏告警，不回滚隔离整条会话。
3. **起点不可变，心核以 `spine.db` 为唯一真相源，强开 `recursive_triggers`（对应 G1 / G5）**：
   - 取消容易分叉的嵌套 `core/.git` 副本；`core/{root,self,counterpart}.md` 全部以 `spine.db` 内的 `core_files` + `core_diffs` 为唯一事务真相源；
   - `root.md` 由 `core_root_immutable_insert` / `core_root_immutable_update` / `core_root_immutable_delete` 三个触发器永久锁死不可二次插入、不可修改、不可删除，同时将指纹写入 `meta['root_sha256']`；
   - Go 打开 `spine.db` 写连接的 DSN 必须强制附带 `_pragma=recursive_triggers(1)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)`，且全库 Go 代码**严禁使用 `INSERT OR REPLACE`**（防止 SQLite 默认 `recursive_triggers=0` 下绕过 `BEFORE DELETE` 篡改不可变表）。
4. **封口便签与主干支持不可逆原地脱敏，取代链执行权威等级门禁（对应 G2 / G3）**：
   - `event_notes` 与 `trunk_nodes` 均设行级 `redacted = 1` 形态 `CHECK`（同时覆盖 `INSERT` 与 `UPDATE`，包含锁死 `retracted_reason = ''`）、`BEFORE DELETE` 禁删触发器与 `BEFORE UPDATE` 不可变触发器；日常状态下锁死全部正文与结构列，消费遗忘事件将 `redacted` 从 `0` 置 `1` 时在同一 `UPDATE` 中把敏感文本原地覆写为 `'[redacted]'`（可选文本可置空）、清空 `authority_anchor = NULL` 与 `anchors_json = '[]'`，且 `old.redacted = 1 -> new.redacted = 0` 无条件拒绝；
   - `supersedes_id` 权威门禁：**只有有效（`retracted = 0 AND redacted = 0`）且 `status_tag == 'decided'` 的新卡**，才能在默认开场与 `h8s recall` 中遮蔽其指向的旧 `decided` 卡（`proposed_unconfirmed` / `implemented_unverified` 严禁遮蔽现行定论）。
5. **现行槽位规则按 `decided_at > 0` 单调防倒灌、等时退役优先、同句重放幂等（对应 G2）**：
   - `slot_rules` 以拍板消息真实时间 `decided_at` 为单调时钟，仅当 `excluded.decided_at > 0` 且满足单调条件（`excluded.decided_at > slot_rules.decided_at`，或同毫秒 `excluded.decided_at = slot_rules.decided_at AND slot_rules.active = 1`，保证同毫秒 `retract` 退役不被旧证据重放复活）时允许更新；仅同域且 `excluded.statement <> slot_rules.statement` 时将旧 `statement` 移入 `previous_statement`。换域时清空 `previous_statement`，并刷新 `active = 1, domain, category, scope_filter`；
   - 通过 `retract` 作用于 `slot:<slot_key>` 可将对应槽位 `active` 置 `0` 并刷新 `decided_at` 与 `authority_anchor`，打通红线/封条退役通道。
6. **开放式 `domain` 域划分与可见集硬隔离，主干统一无主语纪实句式按域向内折叠（对应 G1 / G2）**：
   - `slot_rules`、`open_works`、`trunk_nodes`、`event_notes`、`threads`、`proposals` 六张业务表全部携带显式非空 `domain` 列（SQLite DDL 仅约束 `length(trim(domain)) > 0` 且不设盲目默认值，严禁在 DDL 硬编码固定二元枚举；合法域集合 `domains` 如初始 `["work", "life"]`、确定性路由 `domain_routes`、`default_domain` 与场域可见集 `scope_visibility` 统一由 `config.json` 与 Go 单写者校验，后续扩充私人工程、生活、兴趣等细分域时**零建表迁移成本**）；进入受限场域（如 `repo:*` 默认仅允许 `["work"]`）时，`h8s open`（含全局 `*` 规则与本地 `outbox` 叠加项）及默认 `h8s recall` 全表硬过滤可见 `domains`，彻底杜绝非本域内容串味；
   - `trunk_nodes` 移除 `voice` 列，统一采用无主语干练纪实句式，天然适配 `companion` 与 `craft`，按 `(day_local, domain)` 独立折叠 `L0 -> L1 -> L2`。
7. **可调字数与条数配额统一收归 Go 单写者层，DDL 只守结构与宪法（对应 G2 / G4）**：
   - SQLite DDL 不写死可调字符长度 `CHECK`、域枚举 `CHECK` 与 `threads/proposals` 容量上限触发器，所有字数上限（按 `utf8.RuneCountInString` 计）与活跃条数上限、冷却锁、红线 Token 预算由 Go 单写者校验层作为**唯一配额真相源**统一强制，边缘 `h8s record` 与 Hub `h8s compile` 共用同一份配额配置，未来调参零重建表迁移成本。
8. **边缘快照物理只含 10 张契约表，`processed_ops` 终态对账消灭毒 `op`（对应 G3 / G5）**：
   - 彻底移除 FTS5 虚表与外挂同义词回路；Hub 对开启 `secure_delete = ON` 并完成原地脱敏的 `spine.db` 执行 `VACUUM INTO` 导出临时库，物理 `DROP` 4 张编译器内部表（`core_diffs`、`session_bindings`、`episodes`、`tombstones`）后再 `VACUUM + journal_mode=DELETE + fsync + quick_check` 生成严格只含 10 张契约表的快照（文件级 `sha256` 记入 `latest.meta.json`，消除自引用哈希悖论）；
   - `processed_ops` 同时记录 `status IN ('applied', 'rejected')` 与 `reason`，边缘端仅在安装新版 `snapshot.db` 并核对 `processed_ops` 终态后才加 `outbox.lock` 原子清理本地 `outbox.jsonl`，既消除同步空洞，也彻底消灭永久重传的“毒 `op`”。

---

## 二、贯穿全层的神经索：出处锚点（`Anchor`）

所有结构块通过统一 URI 锚点指回外部原片或下层证据，严格对齐上游 `h8c` 真实契约：`h8c` 的 `Session.Key` 已内含 `<agent>:<native_id>`（如 `claude-code:<id>`、`codex:<id>`、`antigravity:<id>`，同时兼容早期历史库中的 `antigravity-acp:<id>`），`h8c show --around` 要求 1-based 正整数 `Message.ID`，彻底废弃 `@g<gen>` 与双 `<agent>:` 前缀：

| 锚点类型 | 语法格式 | 示例 | 用途与直达方式 |
|---|---|---|---|
| **原片消息锚点（首选）** | `h8c://<node>/<session_key>#id<msg_id>`（可选带源修订号 `@r<rev>`） | `h8c://desk/claude-code:9cfd2ab1#id14`<br/>`h8c://desk/codex:3503b3@r53#id14` | 精确指向某次会话的 1-based `Message.ID`；直达：`h8c show <node>/<session_key> --around <msg_id> [--rev <rev>]` |
| **MCP 实时会话锚点（待回绑）** | `h8c://<node>/<session_key>@t<unix_ms>` | `h8c://laptop-pro/antigravity:551e70@t1796382000000` | 会话进行中调用 MCP `h8s_record` 时生成（当轮 `#id<msg_id>` 尚未入 `h8c`）；自首次入箱起 6 小时内核对原始工具调用。交接使用调用消息锚点，其他操作使用合规的真人消息锚点 |
| **CLI 人工操作锚点** | `cli://<node>@t<unix_ms>` | `cli://laptop-pro@t1796382000000` | 真人在终端直接执行 `h8s record` / `h8s core edit` 时生成，天然具备人类权威 |
| **通用会话流锚点** | `jsonl://<locator>#L<line>` | `jsonl://local/2026-12-04-a1.jsonl#L42` | 兼容非 `h8c` 的自定义 JSONL 会话源（1-based 行号） |
| **代码提交锚点** | `git://<repo_slug>@<commit_sha7..40>` | `git://acme/sync-bus@59398ea` | 佐证工程改动落地提交（**不可**单独充当 `decided` 的 `authority_anchor`） |
| **内部跨日证据锚点** | `note://<note_id>` | `note://n_20261204_a1b2c3` | 供心核 `self.md` / `counterpart.md` 与 `proposals` 引用封口便签 |
| **存量离线归档锚点** | `legacy://<archive_file>#L<line>`（可带记录 ID `legacy://<archive>:<id>#L<line>`） | `legacy://mem-archive-202612.jsonl#L142` | 一次性导入历史记忆时指向本地归档的 1-based 行号，旧系统停用后仍可离线定位原文 |

Go 写入层通用格式与按协议分流强校验正则（全部采用 Go 标准库 RE2 语法，不匹配即拒收）：
- 通用包络：`^[a-z][a-z0-9+.-]*://[^\s\[\],]+$`
- `h8c://` 原片消息锚点：`^h8c://[^/\s]+/[^:\s]+:[^@#\s]+(@r[1-9][0-9]*)?#id[1-9][0-9]*$`（严格拒绝 `#id0` 与旧式 `@g<gen>`）
- `h8c://` MCP 实时待回绑锚点（仅用于排队与回执。包括交接在内的新操作都须在写入主库前回绑为 `#id<msg_id>`，历史交接不批量改写）：`^h8c://[^/\s]+/[^:\s]+:[^@#\s]+@t[1-9][0-9]*$`
- `cli://` 终端人工锚点：`^cli://[^/@\s]+@t[1-9][0-9]*$`
- `git://`：`^git://[^@\s]+@[0-9a-f]{7,40}$`
- `note://`：`^note://n_[0-9]{8}_[a-z0-9]+$`
- `legacy://` 与 `jsonl://`：`^(legacy|jsonl)://[^#\s]+#L[1-9][0-9]*$`
- `core_files` 跨日锚点约束：Stage 2 自动微改 `self.md` / `counterpart.md` 的每处新增或修改行尾必须附带 `>= 2` 个日期前缀（`YYYYMMDD`）不同的 `note://` 锚点（人类经 `h8s core edit` 手改除外）。
- `trunk_nodes` 折叠继承约束：`L1`（周折）与 `L2`（月折）的 `anchors_json` 必须继承底层代表性叶子原片锚点（`h8c://...#id<N>` / `git://...` / `legacy://...`），严禁把节点自身 ID（如 `f_202611`）写成锚点。

---

## 三、`spine` 的六块核心内容结构与 Go 唯一配额真相源

### 1. Go 写入校验层默认配额表（唯一配额真相源）

所有字符上限均按 **`utf8.RuneCountInString`**（Unicode 字符数）统计，由 Go 单写者校验层在边缘 `h8s record` / `h8s_record` 与 Hub `h8s compile`（单写者事务提交前校验终态计数）共用同一份配置结构体强制执行，不再在 SQLite DDL 中硬编码可调长度 `CHECK` 或容量触发器：

| 归属表 / 对象 | 校验项 | 默认硬上限 | 触发时机与超限处理 |
|---|---|---|---|
| `core_files` | `root.md` 正文 | `<= 200` 字 | `h8s init` 初始化一次性校验，落库后由 DB 3 触发器永久锁死 |
| `core_files` | `self.md` 正文 / 条目 / 单次改动 / 冷却 | `<= 350` 字，`<= 8` 非空行，单次 `<= 2` 行，冷却 `>= 72h` | Stage 2 与 `h8s core edit` 校验；Stage 2 超限时单子项剥离记日志，要求主动合并/淘汰旧认知 |
| `core_files` | `counterpart.md` 正文 / 条目 / 单次改动 / 冷却 | `<= 450` 字，`<= 10` 非空行，单次 `<= 2` 行，冷却 `>= 24h` | 同上 |
| `slot_rules` | `statement` / `premise` / 活跃总条数 | `statement <= 140` 字，`premise <= 90` 字，活跃总计 `<= 80` 条 | 边缘与 Hub 共检，超限拒收 |
| `slot_rules` | `redline + intentional` 单次开场生效集预算 | **`<= 250 tokens`**（按 `scope_filter = '*'` + 目标 `scope` 生效集计算） | 写入/批准前按确定性 Token 估算器硬算，超限拒收并提示先 `retract` 退役旧槽位 |
| `open_works` | `summary` / `next_step` / 自动陈旧与归档 | `summary <= 160` 字，`next_step <= 140` 字；`> 72h` 降权，`> 14d` 自动 `done` | 写入硬检长度；Stage 0/1 确定性推进超 14 天条目标记 `done` |
| `trunk_nodes` | `summary_text` / 活跃 `pinned` 上限 | `L0 <= 140` / `L1 <= 260` / `L2 <= 350` 字；活跃 `pinned = 1` `<= 8` 条 | `fold_trunk` 与钉选操作硬检 |
| `event_notes` | 五要素及撤回理由 | `title <= 60`、`decision <= 180`、`tech_why <= 180`、`human_quote <= 90`、`premise <= 100`、`pain_summary <= 120`、`retracted_reason <= 120` 字 | 提取与显式写入硬检 |
| `marks` | `lesson` | `<= 90` 字 | 提取与 Stage 2 升级硬检 |
| `threads` | 三栏与结案注 / 活跃上限 / 自动休眠 | `curiosity / expectation / falsify_if <= 90` 字，`resolution_note <= 120` 字；活跃 `open <= 5` 条；`> 30d` 无新证据自动 `dormant` | Stage 2 提交前校验终态计数（超限单子项剥离）；Stage 0/1 确定性休眠超期挂念 |
| `proposals` | `summary` / `resolution_note` / 活跃上限 / 自动过期 | `summary <= 160` 字，`resolution_note <= 120` 字；活跃 `pending <= 2` 条；`> 14d` 自动 `expired`；同目标驳回冷却 `7d` | Stage 2 提交前校验终态计数与冷却；Stage 0/1 确定性过期超期提案 |

**确定性 0-LLM Token 估算器（用于 `redline + intentional <= 250 tokens` 与 `h8s open` 分桶裁剪）**：
- 对待估算文本遍历每个 Unicode 码点：
  - 属于汉字（Han）、假名（Hiragana / Katakana）或韩文（Hangul）的字符，每个计 **`1 token`**；
  - 其余全部 ASCII / 拉丁字母 / 标点 / 空白汇总 UTF-8 字节数 $B_{\text{other}}$，计 **`ceil(B_other / 4)`**（即 `(B_other + 3) / 4`）。
- 零外部 tokenizer 依赖，纯 Go 纳秒级执行，在写入端与开场端结果完全一致。

### 2. 分层反腐化正则与词边界凭据拦截（Secret Guard）

**A. 反腐化正则硬闸（Anti-Staleness Guard，校验前先剥去行尾 `[note://...]` 引用）**：
- **针对 `core_files`（`self.md` / `counterpart.md`）——拦截全部 5 类瞬时污染**：
  1. 语义化版本号：`\bv?\d+\.\d+\.\d+(-[a-z0-9.]+)?\b`
  2. 混合十六进制提交 SHA：先用 RE2 匹配 `\b[0-9a-f]{7,40}\b`，再由 Go 判定**同时含至少 1 个数字 `[0-9]` 且至少 1 个小写字母 `[a-f]`**（避免误杀 `20261204` 或 `defaced` / `facade`）
  3. IP 地址与端口：`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?\b`
  4. 两级以上路径：`(/[a-zA-Z0-9._-]+){2,}`
  5. 瞬时工单状态词：`未\s*push|待合并|待提交|正在运行|容器内存|PR\s*#\d+|unpushed|pending\s+merge`
- **针对 `slot_rules`——仅拦截瞬时噪声与凭据，放行合法封条与词典**：
  - 仅拦截 **Secret Guard 凭据**、上述第 2 条**混合十六进制提交 SHA**与第 5 条**瞬时工单状态词**；
  - **显式放行**路径与 IP（如 `intentional` 路径例外封条 `/opt/custom/tool`）及 `lexicon` 的 `<简称>=<展开词1>|<展开词2>` 格式。

**B. 全库词边界凭据拦截正则（Secret Guard，应用于全库所有可写文本列）**：
```regexp
(?:\bsk-[A-Za-z0-9_-]{20,}|\bsk-ant-[A-Za-z0-9_-]{20,}|\bAIza[0-9A-Za-z_-]{35}|\bgh[pousr]_[A-Za-z0-9]{30,}|\bgithub_pat_[A-Za-z0-9_]{30,}|\bxox[baprs]-[A-Za-z0-9-]{10,}|\bAKIA[0-9A-Z]{16}|-----BEGIN [A-Z ]*PRIVATE KEY-----|\bBearer\s+[A-Za-z0-9._-]{24,})
```
- 所有词法前缀均带 `\b` 词边界，避免误杀 `mech:disk-usage-monitoring-script` 等正常 kebab-case 标识符（旧版无 `\b` 时子串 `sk-usage-monitoring-script` 会误触发 `sk-`）。
- **分路径处置策略**：
  - 显式写入（`h8s record`、`h8s_record`、`h8s core edit`）：命中即直接拒收并返回脱敏提示，绝不写入 `outbox.jsonl` 或 `spine.db`；
  - 后台会话编译（`extract_episode` / `fold_trunk`）：命中时原地将敏感片段替换为 **`[REDACTED_SECRET]`** 并记脱敏审计告警继续落库，不因原始聊天里贴过一次 Token 就回滚隔离整条会话。

---

### 3. 六块核心内容结构详解

#### 第 1 块：心核层（`Core` · `core_files` + `core_diffs` 表）
解决 **G1 / G2 / G4**。`core_files` 与 `core_diffs` 共同以 `spine.db` 为唯一事务真相源（无嵌套 `.git`）；人工审阅或手改走 `h8s core export` / `h8s core edit`。
1. **`root.md`（起点锚点，写入后永久不可改）**：实例诞生时的第一句话或最高准则（`<= 200` 字；`craft` 未设定时不插入该行，后续升级 `companion` 时可一次性写入并随即永久锁死），由 `core_root_immutable_insert/update/delete` 3 个触发器 + `meta['root_sha256']` 宪法锁死。
2. **`self.md`（主体自画像，`persona_core = true` 时启用）**：只存 `## 我眼下在意的`（`<= 3` 条宏观重心）与 `## 我知道自己的毛病`（`<= 5` 条经真碰撞暴露的思维盲区）；`<= 350` 字、`<= 8` 行、单次改动 `<= 2` 行、冷却 `>= 72h`，逼近上限强制合并或淘汰旧认知。
3. **`counterpart.md`（协作理解，`persona_core = true` 时启用）**：使用者跨周跨月反复体现的节奏偏好、阻力形状与协作默契；`<= 450` 字、`<= 10` 行、单次改动 `<= 2` 行、冷却 `>= 24h`。

#### 第 2 块：槽位规则与进行中交接层（`Rules & Open Works` · `slot_rules` + `open_works` 表）
解决 **G1 / G2 / G3**。全局基础行为守则留在各宿主 CLI 原生全局规则文件，不在 `h8s open` 重复注入。
1. **`slot_rules` 表（活跃 `<= 80` 条，含显式 `domain` 列）**：四类 `category`：`redline`（红线）、`intentional`（刻意保留例外封条）、`lexicon`（私人简称词典，`<简称>=<展开词1>|<展开词2>`）、`preference`（跨会话稳定偏好）。
   - 携带显式非空 `domain` 列，受场域 `scope_visibility` 约束（例如 `domain = 'life'` 的全局 `*` 偏好在只允许 `work` 的 `repo:*` 代码仓自动隐身）；主权威列命名为 **`authority_anchor`**，写入/回绑期瞬时核验人类原话，不落库存储 `human_quote` 列；
   - 同域正文变化时在原事务内将域和上一版正文的 SHA-256 摘要写到 `meta['slot_history:' + slot_key]`。换域或擦除时清除摘要，原句重放不补签。旧快照没有上一版的域，不能凭当前域推断。受限召回在搜索和返回结果前剔除未经同域核实的旧值，全域人工查询保留审阅入口。旧库内容不批量清除，表结构不变。
   - `redline + intentional` 按「单次开场生效集（可见 `domains` 下的 `scope_filter = '*'` + 目标 `scope`）」校验 `<= 250 tokens`，在 `h8s open` 享有最高优先级永不退让裁剪；
   - 支持经 `retract(target_id="slot:<slot_key>")` 置 `active = 0`（刷新 `decided_at` 与 `authority_anchor`）主动退役旧红线释放预算；后台 `extract_episode` 只允许更新已有 `redline / intentional` 槽位，禁止静默新建。
2. **`open_works` 表（进行中交接与活跃主线）**：
   - 字段包含 `work_key, scope, domain, node_id, actor, summary, next_step, anchor, updated_at, status`；
   - 显式非空 `domain` 参与场域可见集硬隔离；距 `updated_at` 超过 `72h` 在开场标 `[陈旧 >72h]` 并降权；超过 **`14 天`**由 Stage 0/1 确定性自动归档为 `status = 'done'`。

#### 第 3 块：折叠主干层（`Trunk` · `trunk_nodes` 表）
解决 **G1 / G2**：
- **统一无主语干练纪实句式（移除 `voice` 列）**：所有主干条目一律使用无主语客观纪实短句，天然兼容 `companion` 与 `craft` 视图，无切换选型时的历史口吻空窗。
- **状态幂等、按 `(day_local, domain)` 分域日折**：Stage 1 按 DB 状态查找存在「未被任何未取代且未脱敏 `L0`（`level = 0 AND superseded_by IS NULL AND redacted = 0`）覆盖的有效 `event_notes`」或「已覆盖便签发生撤回需重折」的 `(day_local, domain)`，按各 `domain` 独立调用 `fold_trunk` 生成 `1 ~ 3` 条 `L0`（`<= 140` 字），同事务把同日同域旧 `L0` 置 `superseded_by = <new_id>`。
- **三级向内折叠与不可逆原地脱敏**：近 10 天 `L0` 入开场；`> 14 天` 未钉住 `L0` 按自然周折 `L1`（`<= 260` 字，`L0` 置 `folded_into` 后仍保持对底层便签的已覆盖关系，绝不触发重复日折）；`> 90 天` `L1` 按自然月折 `L2`（`<= 350` 字）；`L1/L2` 的 `anchors_json` 继承底层代表性叶子原片锚点；`pinned = 1` 上限 `<= 8` 条；支持不可逆原地脱敏（`0 -> 1` 覆写 `summary_text = '[redacted]'`、`anchors_json = '[]'`，并将同周/月未受污染下层节点的 `folded_into` 置回 `NULL` 重折）。

#### 第 4 块：封口事件便签层（`Notes` · `event_notes` 表）
解决 **G2 / G3**，零 FTS5 虚表：
- **五要素 + 开放式域隔离 + 五态标签**：`decision / tech_why / human_quote / premise / pain_summary` + 显式非空 `domain`（由 `config.json` `domains` 校验）+ `status_tag IN ('decided', 'implemented_unverified', 'proposed_unconfirmed', 'abandoned_dead_end', 'paused_by_context')`；
- **单卡确认硬锁与取代链权威门禁**：`decided` 必绑人类 `authority_anchor`（`redacted = 1` 时豁免）；仅有效（`retracted=0 & redacted=0`）且 `status_tag == 'decided'` 的新卡可通过 `supersedes_id` 在默认视图中遮蔽旧 `decided` 卡；
- **原地脱敏与纯只读高召回检索**：`event_notes_immutable` 与行级 `CHECK` 锁死 `domain` 与全部结构骨架列，同时允许 `redacted: 0 -> 1` 不可逆原地擦除敏感文本、锚点与 `retracted_reason`；`h8s recall` 用可见域下的 `slot_rules(lexicon)` 展开后直接参数化多词大小写不敏感 `LIKE / instr` 全扫（数千条 `~1ms`，100% 命中 1/2/多字中文与特殊符号）。

#### 第 5 块：直觉印记层（`Marks` · `marks` 表）
解决 **G1 / G4**：
- 跨仓复现的机制特征键 `trigger_key` 经规范化 + `match_tokens` Jaccard `>= 0.5` 自动并键；
- 读取时按半衰期实时衰减：$W_{\text{eff}} = |\text{valence}| \times 0.5^{\frac{t_{\text{now}} - t_{\text{last\_hit}}}{86400000 \times \text{half\_life\_days}}}$，$W_{\text{eff}} < 0.15$ 自动退出开场；
- `is_self_friction = 1` 标记来自 `spine` 自身规则过时或注入摩擦的痛觉，命中新增且 `hit_count >= 3` 时驱动 Stage 2 提案。

#### 第 6 块：碰撞驱动自迭代层（`Threads & Proposals` · `threads` + `proposals` 表）
解决 **G4**（仅 `enable_self_iteration = true` 时激活，零空闲空醒）：
- **`threads`（活跃 `open <= 5` 条，含显式非空 `domain`）**：强制 `curiosity`、`expectation`、非空 `falsify_if`；超过 **`30 天`**无新证据自动由 Stage 0/1 置 `dormant`。
- **`proposals`（活跃 `pending <= 2` 条，含显式非空 `domain`）**：
  - 区分 **`kind`**（变更动作：`rule_add | rule_update | rule_retire | manual_tune`）与 **`reason`**（触发实证：`premise_falsified | stable_pattern | self_friction`）；
  - 超过 **`14 天`**未批复自动置 `expired`；被人类驳回的同 `target_key` 提案进入 **`7 天`冷却期**；
  - `payload_json` 结构约定如下：

| `proposals.kind` | `target_key` | `payload_json` 必填字段 | 批准（`verdict="approve"`）后的原子动作 |
|---|---|---|---|
| `rule_add` | 新 `slot_key` | `{"category": "redline\|intentional\|lexicon\|preference", "scope_filter": "*\|repo:...", "statement": "...", "premise": "..."}` | 校验红线 250 tokens 预算与活跃条数后插入/Upsert `slot_rules`（`authority_anchor` 绑定人类批复锚点） |
| `rule_update` | 已有 `slot_key` | `{"category": "...", "scope_filter": "...", "statement": "...", "premise": "..."}` | 校验目标规则未被更新覆盖后 Upsert `slot_rules`（保留 `previous_statement`） |
| `rule_retire` | 已有 `slot_key` | `{"retire_reason": "..."}` | 将目标 `slot_rules.active` 置 `0`，刷新 `decided_at` 与 `authority_anchor` |
| `manual_tune` | 配置项或模块键 | `{"target_surface": "config\|envelope\|hook\|core", "suggested_change": "..."}` | 标为 `approved` 并记入待执行审计日志（提示人工修改 `config.json` 或 `h8s core edit`，不越权改配置） |

---

## 四、标准目录布局（跨平台统一遵循字面量 XDG 规范）

> **跨平台路径约定**：`h8s` 在 Linux 与 macOS 上统一采用字面量 XDG 路径（优先读取 `$H8S_{CONFIG,DATA,CACHE}_DIR`，其次 `$XDG_{CONFIG,DATA,CACHE}_HOME/hebi8-spine`，否则回退 `~/.config/hebi8-spine`、`~/.local/share/hebi8-spine`、`~/.cache/hebi8-spine`，不把自身目录塞入含空格的 `~/Library/Application Support`）；而在定位外部上游 `h8c` 目录时，优先读 `$HEBI8XC_DIR`，否则调用 `filepath.Join(os.UserConfigDir(), "hebi8xc")`（再回退 `~/.config/hebi8xc`），精准兼容 Linux `~/.config/hebi8xc` 与 macOS `~/Library/Application Support/hebi8xc`。

```text
~/.config/hebi8-spine/                 # $H8S_CONFIG_DIR
  config.json                          # 0600: profile(companion|craft|custom)、topology(local|hub-edge)、
                                       #       node_id、timezone、source(h8c control.sock / since)、
                                       #       path_rules、llm 单模型配置、envelope_rules

~/.local/share/hebi8-spine/            # $H8S_DATA_DIR（单机或 Hub 持有 spine.db + inbox；纯 Edge 仅持 outbox）
  secrets/
    llm.key                            # 0600: 可选，openai_compat 驱动若不用环境变量时读取
    sync.token                         # 0600: 仅启用可选 HTTP serve-sync 时使用（默认 SSH stdio-sync 无需）
  spine.db                             # 0600: SQLite WAL 唯一权威主库（含 core_files + core_diffs，无嵌套 core/.git）
  compile.lock                         # 单写者互斥文件锁（h8s compile Stage 0/1/2 独占）
  inbox/                               # 仅 Hub：stdio-sync 原子落盘的待消费操作队列（<op_id>.json，绝不争抢 compile.lock）
  snapshots/
    latest.db.zst                      # 原生 VACUUM INTO (journal_mode=DELETE) 校验后 zstd 压缩的只读快照
    latest.meta.json                   # {"schema_version":1,"min_reader_version":1,"epoch":"...","rev":24,"sha256":"...","generated_at":1796382000000}
  outbox.jsonl                         # 本地显式记录/交接/session_bind 幂等追加队列
  outbox.lock                          # flock 文件锁：先拿锁再 open(O_APPEND)；session_bind 先无锁判重且免硬件 fsync，显式 record 与对账替换强刷 fsync
  logs/
    compile-YYYY-MM.jsonl              # 编译明细、剥离告警、被拒写入、毒会话 quarantined 与自迭代审计日志

~/.cache/hebi8-spine/                  # $H8S_CACHE_DIR（所有运行会话的本地毫秒级只读数据源，严格仅 snapshot.db + outbox.jsonl 两层）
  snapshot.db                          # 0600: 经 os.CreateTemp + 校验 + os.Rename 原子替换的只读快照（mode=ro&immutable=1）
  recent_sessions.json                 # 本机 Hook 关联，最多 64 项，不进入快照和远端收件箱
  sync.lock                            # flock(LOCK_EX|LOCK_NB) 防止多终端并发 sync 竞态
  sync.state.json                      # {"schema_version":1,"epoch":"...","rev":24,"sha256":"...","last_synced_at":1796382300000,"last_attempted_at":1796382300000}
```

---

## 五、SQLite `spine.db` 完整建表 Schema（`schema_version = 1` · 14 张标准表 · 0 虚表 · 7 宪法触发器）

### 1. 两层平面划分与写连接强制纪律

全部 **14 张标准表（0 张虚表）**显式划分为两层平面，上层只读包严格隔离内部实现：
- **A. 只读快照契约平面（10 张）**：`meta`、`core_files`、`slot_rules`、`open_works`、`trunk_nodes`、`event_notes`、`marks`、`threads`、`proposals`、`processed_ops`——构成 `pkg/spine` 与 `pkg/opening` 的稳定只读契约（导出临时 `snapshot.db` 在 `VACUUM` 前会物理清理 `trunk_nodes` 中已 `superseded_by` 取代的废弃中间节点并重建 `trunk_nodes_no_delete` 触发器，保留 `folded_into` 叶子行供 `h8s recall` 检索，权威主库 `spine.db` 保持全量不可删）；
- **B. 编译器内部账本平面（4 张）**：`core_diffs`、`session_bindings`、`episodes`、`tombstones`——纯属 Hub 编译内部状态，`pkg/spine` 只读接口不向外暴露其内部耦合。

**Go 写连接强制纪律（防触发器旁路与迁移漏列）**：
1. Go 打开 `spine.db` 写连接时，DSN **必须强制附带**：
   `_pragma=recursive_triggers(1)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)`。
   原因：SQLite 默认 `recursive_triggers = 0`，此时 `INSERT OR REPLACE` 内部删除冲突行**不会**触发 `BEFORE DELETE` 触发器，会直接绕过 `core_root_immutable_delete`、`trunk_nodes_no_delete` 与 `event_notes_no_delete` 篡改不可变数据。
2. 全库 Go 代码**严禁出现 `INSERT OR REPLACE`**，一律使用显式 `INSERT` 或受控 `INSERT ... ON CONFLICT DO UPDATE`。
3. `trunk_nodes_immutable` 与 `event_notes_immutable` 在 Go 代码中由统一的**可变列白名单**生成器产出；未来任意 `schema_version` 升级向这两张表加列时，必须在同一迁移事务内执行 `DROP TRIGGER` + `CREATE TRIGGER` 重建，并由「全列不可变自动化单测」锁死每个新建列不会漏锁。

### 2. 完整 SQLite `schema_version = 1` DDL

```sql
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA secure_delete = ON;
PRAGMA foreign_keys = ON;
PRAGMA recursive_triggers = ON;

-- ============================================================================
-- A. 只读快照契约平面（10 张表：pkg/spine 与 pkg/opening 的稳定只读契约）
-- ============================================================================

-- 0. 实例元数据表（schema_version / min_reader_version / epoch / rev / root_sha256 / last_iteration_at / stage2_fail_streak）
CREATE TABLE IF NOT EXISTS meta (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
) WITHOUT ROWID;

-- 1. 心核正文表（spine.db 内唯一事务真相源；字数上限由 Go 写入层校验，root.md 由 3 个宪法触发器永久锁死）
CREATE TABLE IF NOT EXISTS core_files (
  name       TEXT PRIMARY KEY CHECK (name IN ('root.md', 'self.md', 'counterpart.md')),
  content    TEXT NOT NULL,
  sha256     TEXT NOT NULL,
  updated_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TRIGGER IF NOT EXISTS core_root_immutable_insert BEFORE INSERT ON core_files
WHEN new.name = 'root.md' AND EXISTS (SELECT 1 FROM core_files WHERE name = 'root.md')
BEGIN
  SELECT RAISE(ABORT, 'core root.md already initialized and cannot be overwritten');
END;

CREATE TRIGGER IF NOT EXISTS core_root_immutable_update BEFORE UPDATE ON core_files
WHEN old.name = 'root.md'
BEGIN
  SELECT RAISE(ABORT, 'core root.md is immutable once initialized');
END;

CREATE TRIGGER IF NOT EXISTS core_root_immutable_delete BEFORE DELETE ON core_files
WHEN old.name = 'root.md'
BEGIN
  SELECT RAISE(ABORT, 'core root.md cannot be deleted');
END;

-- 2. 跨场域槽位规则、刻意保留封条与私人词典表（显式 domain + authority_anchor + decided_at 单调防倒灌 + retract 退役）
CREATE TABLE IF NOT EXISTS slot_rules (
  slot_key           TEXT PRIMARY KEY,
  domain             TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  category           TEXT NOT NULL CHECK (category IN ('redline', 'intentional', 'lexicon', 'preference')),
  scope_filter       TEXT NOT NULL DEFAULT '*',
  statement          TEXT NOT NULL,
  premise            TEXT NOT NULL DEFAULT '',
  previous_statement TEXT DEFAULT NULL,
  authority_anchor   TEXT NOT NULL CHECK (length(authority_anchor) > 0),
  decided_at         INTEGER NOT NULL CHECK (decided_at >= 0),
  active             INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1))
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_slot_rules_active ON slot_rules(active, domain, scope_filter, category)
  WHERE active = 1;

-- 3. 进行中交接与活跃主线槽位表（开放式非空 domain 硬隔离；>72h 降权，>14d 自动归档 done）
CREATE TABLE IF NOT EXISTS open_works (
  work_key   TEXT PRIMARY KEY,
  scope      TEXT NOT NULL,
  domain     TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  node_id    TEXT NOT NULL,
  actor      TEXT NOT NULL,
  summary    TEXT NOT NULL,
  next_step  TEXT NOT NULL DEFAULT '',
  anchor     TEXT NOT NULL CHECK (length(anchor) > 0),
  updated_at INTEGER NOT NULL,
  status     TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'done'))
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_open_works_active ON open_works(status, domain, scope, updated_at DESC)
  WHERE status = 'open';

-- 4. 多级折叠主干表（L0 日 -> L1 周 -> L2 月；统一无主语干练纪实句式，无 voice 列；支持不可逆原地脱敏）
CREATE TABLE IF NOT EXISTS trunk_nodes (
  id               TEXT PRIMARY KEY,
  level            INTEGER NOT NULL CHECK (level IN (0, 1, 2)),
  kind             TEXT NOT NULL CHECK (kind IN ('entry', 'fold', 'correction')),
  domain           TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  day_local        TEXT NOT NULL,
  occurred_at      INTEGER NOT NULL,
  covers_from      TEXT NOT NULL,
  covers_to        TEXT NOT NULL,
  summary_text     TEXT NOT NULL,
  anchors_json     TEXT NOT NULL CHECK (
    json_valid(anchors_json) AND
    (redacted = 1 OR json_array_length(anchors_json) >= 1)
  ),
  covered_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(covered_ids_json)),
  pinned           INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
  folded_into      TEXT DEFAULT NULL,
  superseded_by    TEXT DEFAULT NULL,
  redacted         INTEGER NOT NULL DEFAULT 0 CHECK (redacted IN (0, 1)),
  author_model     TEXT NOT NULL,
  created_at       INTEGER NOT NULL,
  CHECK (redacted = 0 OR (summary_text = '[redacted]' AND anchors_json = '[]'))
);
CREATE INDEX IF NOT EXISTS idx_trunk_active ON trunk_nodes(level, domain, day_local DESC, occurred_at DESC)
  WHERE folded_into IS NULL AND superseded_by IS NULL AND redacted = 0;
CREATE INDEX IF NOT EXISTS idx_trunk_pinned ON trunk_nodes(pinned, domain, occurred_at DESC)
  WHERE pinned = 1 AND superseded_by IS NULL AND redacted = 0;

CREATE TRIGGER IF NOT EXISTS trunk_nodes_no_delete BEFORE DELETE ON trunk_nodes
BEGIN
  SELECT RAISE(ABORT, 'trunk_nodes rows cannot be deleted; use folded_into, superseded_by, or redacted');
END;

CREATE TRIGGER IF NOT EXISTS trunk_nodes_immutable BEFORE UPDATE ON trunk_nodes
BEGIN
  SELECT CASE
    WHEN old.redacted = 1 AND new.redacted = 0 THEN
      RAISE(ABORT, 'redacted rows cannot be un-redacted')
    WHEN old.id IS NOT new.id
      OR old.level IS NOT new.level
      OR old.kind IS NOT new.kind
      OR old.domain IS NOT new.domain
      OR old.day_local IS NOT new.day_local
      OR old.occurred_at IS NOT new.occurred_at
      OR old.covers_from IS NOT new.covers_from
      OR old.covers_to IS NOT new.covers_to
      OR old.covered_ids_json IS NOT new.covered_ids_json
      OR old.author_model IS NOT new.author_model
      OR old.created_at IS NOT new.created_at THEN
      RAISE(ABORT, 'trunk_nodes structural skeleton is immutable')
    WHEN new.redacted = 0 AND (
      old.summary_text IS NOT new.summary_text
      OR old.anchors_json IS NOT new.anchors_json
    ) THEN
      RAISE(ABORT, 'trunk_nodes content is immutable unless redacting; only pinned, folded_into, superseded_by, or redacted may change')
    WHEN old.redacted = 0 AND new.redacted = 1 AND (
      new.summary_text <> '[redacted]'
      OR new.anchors_json <> '[]'
    ) THEN
      RAISE(ABORT, 'redacting trunk_nodes must overwrite summary_text to [redacted] and anchors_json to []')
    WHEN old.redacted = 1 AND new.redacted = 1 AND (
      old.summary_text IS NOT new.summary_text
      OR old.anchors_json IS NOT new.anchors_json
    ) THEN
      RAISE(ABORT, 'already redacted trunk_nodes content cannot be modified')
  END;
END;

-- 5. 封口事件便签表（五要素 + 开放式非空 domain 隔离 + 五态标签 + 单卡权威硬锁 + 取代链 + 不可逆原地脱敏）
CREATE TABLE IF NOT EXISTS event_notes (
  id               TEXT PRIMARY KEY,
  occurred_at      INTEGER NOT NULL,
  day_local        TEXT NOT NULL,
  sealed_at        INTEGER NOT NULL,
  scope            TEXT NOT NULL,
  domain           TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  kind             TEXT NOT NULL CHECK (kind IN ('decision', 'pitfall', 'exploration', 'milestone')),
  status_tag       TEXT NOT NULL CHECK (status_tag IN (
    'decided',
    'implemented_unverified',
    'proposed_unconfirmed',
    'abandoned_dead_end',
    'paused_by_context'
  )),
  actor_kind       TEXT NOT NULL CHECK (actor_kind IN ('human', 'main_agent', 'worker', 'legacy')),
  node_id          TEXT NOT NULL DEFAULT '',
  author_model     TEXT NOT NULL DEFAULT '',
  title            TEXT NOT NULL,
  decision         TEXT NOT NULL,
  tech_why         TEXT NOT NULL DEFAULT '',
  human_quote      TEXT NOT NULL DEFAULT '',
  premise          TEXT NOT NULL DEFAULT '',
  pain_summary     TEXT NOT NULL DEFAULT '',
  friction_score   REAL NOT NULL DEFAULT 0.0 CHECK (friction_score >= 0.0),
  anchors_json     TEXT NOT NULL CHECK (
    json_valid(anchors_json) AND
    (redacted = 1 OR json_array_length(anchors_json) >= 1)
  ),
  authority_anchor TEXT DEFAULT NULL,
  supersedes_id    TEXT DEFAULT NULL REFERENCES event_notes(id),
  retracted        INTEGER NOT NULL DEFAULT 0 CHECK (retracted IN (0, 1)),
  retracted_reason TEXT NOT NULL DEFAULT '',
  redacted         INTEGER NOT NULL DEFAULT 0 CHECK (redacted IN (0, 1)),
  CHECK (redacted = 1 OR status_tag <> 'decided' OR (authority_anchor IS NOT NULL AND length(authority_anchor) > 0)),
  CHECK (supersedes_id IS NULL OR supersedes_id <> id),
  CHECK (
    redacted = 0 OR (
      title = '[redacted]'
      AND decision = '[redacted]'
      AND tech_why IN ('[redacted]', '')
      AND human_quote IN ('[redacted]', '')
      AND premise IN ('[redacted]', '')
      AND pain_summary IN ('[redacted]', '')
      AND anchors_json = '[]'
      AND authority_anchor IS NULL
      AND retracted_reason = ''
    )
  )
);
CREATE INDEX IF NOT EXISTS idx_notes_scope_time ON event_notes(scope, domain, occurred_at DESC)
  WHERE retracted = 0 AND redacted = 0;
CREATE INDEX IF NOT EXISTS idx_notes_time ON event_notes(domain, occurred_at DESC)
  WHERE retracted = 0 AND redacted = 0;
CREATE INDEX IF NOT EXISTS idx_notes_supersedes ON event_notes(supersedes_id)
  WHERE supersedes_id IS NOT NULL AND retracted = 0 AND redacted = 0;

CREATE TRIGGER IF NOT EXISTS event_notes_no_delete BEFORE DELETE ON event_notes
BEGIN
  SELECT RAISE(ABORT, 'event_notes rows cannot be deleted; use retracted or redacted');
END;

CREATE TRIGGER IF NOT EXISTS event_notes_immutable BEFORE UPDATE ON event_notes
BEGIN
  SELECT CASE
    WHEN old.redacted = 1 AND new.redacted = 0 THEN
      RAISE(ABORT, 'redacted rows cannot be un-redacted')
    WHEN old.id IS NOT new.id
      OR old.occurred_at IS NOT new.occurred_at
      OR old.day_local IS NOT new.day_local
      OR old.sealed_at IS NOT new.sealed_at
      OR old.scope IS NOT new.scope
      OR old.domain IS NOT new.domain
      OR old.kind IS NOT new.kind
      OR old.status_tag IS NOT new.status_tag
      OR old.actor_kind IS NOT new.actor_kind
      OR old.node_id IS NOT new.node_id
      OR old.author_model IS NOT new.author_model
      OR old.friction_score IS NOT new.friction_score
      OR old.supersedes_id IS NOT new.supersedes_id THEN
      RAISE(ABORT, 'event_notes structural skeleton is immutable')
    WHEN new.redacted = 0 AND (
      old.title IS NOT new.title
      OR old.decision IS NOT new.decision
      OR old.tech_why IS NOT new.tech_why
      OR old.human_quote IS NOT new.human_quote
      OR old.premise IS NOT new.premise
      OR old.pain_summary IS NOT new.pain_summary
      OR old.anchors_json IS NOT new.anchors_json
      OR old.authority_anchor IS NOT new.authority_anchor
    ) THEN
      RAISE(ABORT, 'sealed event_notes columns are immutable unless redacting; only retracted, retracted_reason, or redacted may change')
    WHEN old.redacted = 0 AND new.redacted = 1 AND (
      new.title <> '[redacted]'
      OR new.decision <> '[redacted]'
      OR new.tech_why NOT IN ('[redacted]', '')
      OR new.human_quote NOT IN ('[redacted]', '')
      OR new.premise NOT IN ('[redacted]', '')
      OR new.pain_summary NOT IN ('[redacted]', '')
      OR new.anchors_json <> '[]'
      OR new.authority_anchor IS NOT NULL
      OR new.retracted_reason <> ''
    ) THEN
      RAISE(ABORT, 'redacting event_notes must overwrite sensitive text to [redacted]/empty and clear authority_anchor, anchors_json, and retracted_reason')
    WHEN old.redacted = 1 AND new.redacted = 1 AND (
      old.title IS NOT new.title
      OR old.decision IS NOT new.decision
      OR old.tech_why IS NOT new.tech_why
      OR old.human_quote IS NOT new.human_quote
      OR old.premise IS NOT new.premise
      OR old.pain_summary IS NOT new.pain_summary
      OR old.anchors_json IS NOT new.anchors_json
      OR old.authority_anchor IS NOT new.authority_anchor
    ) THEN
      RAISE(ABORT, 'already redacted event_notes content cannot be modified')
  END;
END;

-- 6. 直觉印记表（机制键归一化 + match_tokens Jaccard >= 0.5 自动并键 + 读取时半衰期衰减）
CREATE TABLE IF NOT EXISTS marks (
  trigger_key      TEXT PRIMARY KEY,
  match_tokens     TEXT NOT NULL,
  valence          REAL NOT NULL CHECK (valence >= -1.0 AND valence <= 1.0),
  hit_count        INTEGER NOT NULL DEFAULT 1 CHECK (hit_count >= 1),
  half_life_days   REAL NOT NULL DEFAULT 45.0 CHECK (half_life_days > 0.0),
  lesson           TEXT NOT NULL,
  is_self_friction INTEGER NOT NULL DEFAULT 0 CHECK (is_self_friction IN (0, 1)),
  last_hit_at      INTEGER NOT NULL,
  anchors_json     TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1)
) WITHOUT ROWID;

-- 7. 可证伪认知挂念表（开放式非空 domain 硬隔离；活跃上限 <= 5 由 Go 写入层校验；>30d 无新证据自动 dormant）
CREATE TABLE IF NOT EXISTS threads (
  id              TEXT PRIMARY KEY,
  domain          TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  status          TEXT NOT NULL CHECK (status IN ('open', 'confirmed', 'falsified', 'dormant')),
  curiosity       TEXT NOT NULL,
  expectation     TEXT NOT NULL,
  falsify_if      TEXT NOT NULL CHECK (length(trim(falsify_if)) > 0),
  heat            REAL NOT NULL DEFAULT 0.6 CHECK (heat >= 0.0 AND heat <= 1.0),
  opened_at       INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  resolved_at     INTEGER DEFAULT NULL,
  resolution_note TEXT NOT NULL DEFAULT '',
  anchors_json    TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1)
);
CREATE INDEX IF NOT EXISTS idx_threads_status ON threads(status, domain, heat DESC, updated_at DESC);

-- 8. 碰撞驱动规则与结构自迭代提案表（开放式非空 domain 硬隔离；活跃上限 <= 2 由 Go 写入层校验；>14d 自动 expired）
CREATE TABLE IF NOT EXISTS proposals (
  id                TEXT PRIMARY KEY,
  domain            TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  kind              TEXT NOT NULL CHECK (kind IN ('rule_add', 'rule_update', 'rule_retire', 'manual_tune')),
  reason            TEXT NOT NULL CHECK (reason IN ('premise_falsified', 'stable_pattern', 'self_friction')),
  target_key        TEXT NOT NULL DEFAULT '',
  summary           TEXT NOT NULL,
  payload_json      TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(payload_json)),
  anchors_json      TEXT NOT NULL CHECK (
    json_valid(anchors_json) AND
    (status = 'expired' OR json_array_length(anchors_json) >= 1)
  ),
  status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'expired')),
  created_at        INTEGER NOT NULL,
  resolved_at       INTEGER DEFAULT NULL,
  resolution_note   TEXT NOT NULL DEFAULT '',
  resolution_anchor TEXT DEFAULT NULL
);
CREATE INDEX IF NOT EXISTS idx_proposals_pending ON proposals(status, domain, created_at DESC)
  WHERE status = 'pending';

-- 9. 本地 outbox 幂等操作终态账本（applied/rejected 均落账，边缘端安装新快照后统一清理，消灭永久重传毒 op）
CREATE TABLE IF NOT EXISTS processed_ops (
  op_id        TEXT PRIMARY KEY,
  kind         TEXT NOT NULL,
  status       TEXT NOT NULL CHECK (status IN ('applied', 'rejected')),
  reason       TEXT NOT NULL DEFAULT '',
  processed_at INTEGER NOT NULL
) WITHOUT ROWID;

-- ============================================================================
-- B. 编译器内部账本平面（4 张表：Hub 编译内部状态，pkg/spine 只读接口不向外暴露）
-- ============================================================================

-- 10. 心核微改审计表（行级 diff、跨日证据锚点与冷却锁依据）
CREATE TABLE IF NOT EXISTS core_diffs (
  id                    INTEGER PRIMARY KEY,
  target_file           TEXT NOT NULL CHECK (target_file IN ('self.md', 'counterpart.md')),
  changed_lines         INTEGER NOT NULL CHECK (changed_lines >= 1),
  unified_diff          TEXT NOT NULL,
  evidence_anchors_json TEXT NOT NULL CHECK (json_valid(evidence_anchors_json) AND json_array_length(evidence_anchors_json) >= 1),
  author_model          TEXT NOT NULL,
  created_at            INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_core_diffs_target_time ON core_diffs(target_file, created_at DESC);

-- 11. 会话启动绑定表（由 h8s hook 从 stdin JSON 写入 outbox.jsonl 后汇聚；node_id 取稳定 hex ID，主键 (node_id, session_key)）
CREATE TABLE IF NOT EXISTS session_bindings (
  node_id         TEXT NOT NULL,
  node_name       TEXT NOT NULL DEFAULT '',
  session_key     TEXT NOT NULL,
  host            TEXT NOT NULL,
  host_session_id TEXT NOT NULL DEFAULT '',
  scope           TEXT NOT NULL,
  domain          TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  parent_ref      TEXT NOT NULL DEFAULT '',
  persona_mode    TEXT NOT NULL CHECK (persona_mode IN ('interactive', 'worker', 'off')),
  bound_at        INTEGER NOT NULL,
  PRIMARY KEY (node_id, session_key)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_session_bindings_scope ON session_bindings(scope, bound_at DESC);
CREATE INDEX IF NOT EXISTS idx_session_bindings_host_sid ON session_bindings(host_session_id)
  WHERE host_session_id <> '';

-- 12. 按会话工作单元水位与编译状态表（主键基于实际首 seq，prefix_hash 防等长重写；last_msg_id 供 control.sock after= 增量翻页）
CREATE TABLE IF NOT EXISTS episodes (
  source_id          TEXT NOT NULL,
  node_id            TEXT NOT NULL,
  session_key        TEXT NOT NULL,
  first_seq          INTEGER NOT NULL CHECK (first_seq >= 0),
  last_seq           INTEGER NOT NULL CHECK (last_seq >= first_seq),
  first_msg_id       INTEGER NOT NULL CHECK (first_msg_id >= 1),
  last_msg_id        INTEGER NOT NULL CHECK (last_msg_id >= first_msg_id),
  last_msg_time      INTEGER NOT NULL DEFAULT 0 CHECK (last_msg_time >= 0),
  content_rev        INTEGER NOT NULL DEFAULT 0 CHECK (content_rev >= 0),
  prefix_hash        TEXT NOT NULL DEFAULT '',
  scope              TEXT NOT NULL,
  domain             TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  mode               TEXT NOT NULL CHECK (mode IN ('interactive', 'worker', 'scheduled', 'automated', 'off')),
  status             TEXT NOT NULL CHECK (status IN ('compiled', 'skipped_quiet', 'retry_pending', 'quarantined')),
  retry_count        INTEGER NOT NULL DEFAULT 0 CHECK (retry_count >= 0),
  tool_calls         INTEGER NOT NULL DEFAULT 0 CHECK (tool_calls >= 0),
  has_human_redirect INTEGER NOT NULL DEFAULT 0 CHECK (has_human_redirect IN (0, 1)),
  occurred_at        INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  PRIMARY KEY (source_id, node_id, session_key, first_seq)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_episodes_status ON episodes(status, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_episodes_session ON episodes(source_id, node_id, session_key, last_seq DESC);

-- 13. 防诈尸墓碑表（仅承接 h8c 显式 purged=1 / pending_forget=1 遗忘事件，绝不误判 30 天常规 deleted/gone）
CREATE TABLE IF NOT EXISTS tombstones (
  source_anchor TEXT PRIMARY KEY,
  reason        TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL
) WITHOUT ROWID;
```
