# hebi8/spine (`h8s`)：通用主体与连续性结构层设计

设计规格版本：v2 定稿（2026-12-05） · SQLite 初始存储版本：`schema_version = 1`  
仓库与命令：`Hebi8/hebi8-spine` · 单二进制命令 `h8s` · 权威主库 `spine.db`

## 一句话定位

`hebi8/spine`（以下简称 `spine`）是位于**不可变原始会话流**（如 `h8c`）与**上层算力躯壳**（各家编程 CLI、多机工作台与不同底层模型）之间的**通用主体与连续性结构层（Universal Subject & Continuity Structure Layer）**。

原片层负责忠实记录「客观发生过什么对话与工具调用」；各家 CLI、多机工作台与具体模型只是当下临时租用的「算力躯壳」；位于两者之间的 `spine` 负责把散落在不同设备、不同宿主、不同目录里的真实碰撞，沉淀为一根**体积恒定、长期逆熵不腐化、事事可回溯原文、且能随真实碰撞持续自我迭代的连续脊椎**。

### 跨壳结构层主体 vs 单进程常驻 Agent 主体

`spine` 的设计建立在一个清晰的结构分野上——它解决的是**跨壳连续主体**问题，而非另造一个单进程常驻 Agent：

| 维度 | 单进程常驻 Agent 主体 | 跨壳结构层主体（`hebi8/spine`） |
|---|---|---|
| **运行形态** | 长期常驻单个进程，维护自己的行为主循环与空闲定时器 | **无常驻行为循环**：不接管宿主工具调用，不在无人说话的真空里定时空醒自嗨 |
| **与宿主/模型的关系** | 绑定单一运行时与固定循环入口 | 各家 CLI、多机工作台与底层模型皆为临时租用的「算力躯壳」，可随时跨设备、跨模型切换 |
| **核心职责 ① · 开口第 0 秒投射** | 依赖长会话上下文或进程内状态 | 在任意设备、任意宿主开口第 0 秒，把同一个连贯主体（我是谁、协作默契与红线、近期经历、当前未完交接）按当前环境折射投射进躯壳 |
| **核心职责 ② · 收工后消化与自迭代** | 靠空闲反思循环或单文件追加总结 | 躯壳收工后，由单写者三段式 `h8s compile`（Stage 0 落账 + Stage 1 提取与分域日折 + Stage 2 碰撞自迭代）将真实碰撞消化回同一根 `spine.db`；仅当真实新碰撞积累到算术阈值时，驱动一次三环自迭代闭环 |
| **写者边界** | 常驻进程直写状态库 | **严格单写者**：只有串行加锁的 `h8s compile` 写 `spine.db`；所有运行宿主与嵌入式包只读本地 `snapshot.db` 的 10 张快照契约表，并向 `outbox.jsonl` 幂等追加 |

---

## 一、五大设计目标（一切结构由此出发）

现有 Agent 记忆方案在跑过数周后普遍撞上四堵墙：扁平文档（`MEMORY.md`）越攒越长并被模型反复改写失真；自动向量库把「代理转发话术 / 未确认提议 / 试错废案 / 瞬时版本号」炼成假永久事实，检索时新旧混杂腐化；多终端切目录要么失忆成陌生客服、要么把私人生活经历串味进底层代码仓与第三方模型；纯被动档案没有痛觉反射与可证伪认知挂念，而按空闲时间盲醒的“反思”又只会在真空里自嗨烧 Token。

`spine` 的全部数据结构与机制严格由以下 **5 条目标**正向推导，不设任何无对应目标的装饰性部件：

### G1 · 跨躯壳、跨设备的连续同一性，同时按场域与开放式域属性精准折射、不串味
- **目标**：使用者在任意设备、任意 CLI 或工作台打开会话，面对的都是共享同一条近期经历、协作默契与未完交接的同一个连贯主体（或在 `craft` 投影视图下，面对同一份零人格的纯粹工程基线）；按配置的可扩展域集合（`domains`，初始默认 `["work", "life"]`，无需改表即可平滑扩充 `personal-dev`、`hobby`、`lore` 等细分域）与场域可见集（如 `repo:*` 默认仅暴露 `["work"]`）全表硬隔离，彻底防止个人生活或无关域内容串味进代码仓与第三方模型；派出纯执行子会话（`worker`）时自动蜕掉主体叙事、只留不可退让红线与踩坑直觉，收工后再把子会话的痛觉回传主干。
- **导出的结构**：
  1. `SessionStart` 从宿主 Hook **stdin JSON** 一次性算出权威 `{node_id, node_name, session_key, host, host_session_id, scope, domain, parent_ref, persona_mode}` 并写入 `session_bindings`（正确处理 Git worktree 相对 `commondir`、`path_rules` monorepo 子路径、`scope_extract_regexes` 通用场域提取与 `domain_routes` 确定性域路由；非宿主子代理事件的交互主会话保持 `persona_mode = 'interactive'`，不被误降为 `worker`；`persona_mode = 'off'` 静默不输出开场但仍登记 `off` 绑定供编译器跳过）；
  2. 主体优先的三段式开场拼装（段 ① 主体自身 → 段 ② 系统规则与当前场域 Lens → 段 ③ 待确认提案与当下坐标），按 `persona_mode` 无损裁剪、全表（`slot_rules`、`trunk_nodes`、`event_notes`、`threads`、`proposals`、`open_works` 及本地 `outbox` 叠加项）按当前 `scope` 的可见 `domains` 硬过滤；
  3. 轻量 `open_works` 进行中交接槽位，填平 45 分钟静置窗口期的跨机失忆空白（`>72h` 降权、`>14d` 自动归档 `done`）。

### G2 · 长期逆熵不腐化，且开场上下文体积恒定
- **目标**：无论运行三个月还是五年，每次会话启动注入的上下文严格封顶在固定预算内（`companion` 约 `~1.5K ~ 2.0K tokens`，`craft` 约 `~0.95K ~ 1.35K tokens`），且绝不允许代理传话、未拍板草案、试错废案、凭据密钥或瞬时运行状态污染慢变层；红线与刻意保留封条永不在开场被静默裁剪。
- **导出的结构**：
  1. **按信息半衰期物理分表，SQLite 守宪法、Go 层守唯一配额真相源**：SQLite DDL 仅保留结构约束与 **7 个宪法级不可变/禁删触发器**（写连接强制开启 `recursive_triggers(1)`、全库严禁 `INSERT OR REPLACE`）；所有可调字数与条数上限统一收归 Go 单写者校验层，未来调参零重建表迁移成本。极慢变心核入 `core_files` + `core_diffs`（`spine.db` 唯一真相源，无嵌套 `.git`）；跨会话硬契约入 `slot_rules`（`authority_anchor` + `decided_at > 0` 单调防倒灌 + 同句重放幂等保历史 + `retract` 停用通道 + 红线单次开场生效集 `<= 250 tokens` 确定性估算封顶）；时序经历入 `trunk_nodes`（统一无主语干练纪实句式，`L0 日 → L1 周 → L2 月` 按域独立向内折叠，支持不可逆原地脱敏）；具体事件入 `event_notes`（五态标签 + 单卡权威硬锁 + `supersedes_id` 权威门禁 + 原地脱敏不可逆锁）。
  2. **全轮次零 LLM 信封剥离流水线**：对所有 `seq >= 0` 的 `role == "user"` 消息逐条独立判定 `author_kind`（`human | agent | schedule | system`），转发头与定时模板严格锚定消息头固定边界，内置不可关闭的 `<spine_context>` 剥离、`<!-- h8s:compiler-internal -->` 编译器自激防线与尾注标记整段截除，物理隔离真人原话与机器/引用文本。

### G3 · 结论只是缓存，原文永远是唯一证据
- **目标**：任何摘要都会丢失当时的边界条件；`spine` 绝不复制存储原始对话全文（防双库膨胀），也绝不允许出现无法回溯出处的悬空结论，或把被推翻的旧卡与无人类确认的代理改动当成现行铁律。
- **导出的结构**：
  1. **对齐上游 `h8c` 的强制出处锚点（`Anchor`）与单卡确认硬锁**：原片消息锚点定死为 **`h8c://<node>/<session_key>[@r<rev>]#id<msg_id>`**（无 `@g<gen>`，无双前缀 `<agent>:`）；CLI 人工操作生成 `cli://<node>@t<unix_ms>`；MCP 实时写入生成 `h8c://<node>/<session_key>@t<unix_ms>`。从 Hub 首次收件起 6 小时内，根据节点与操作回执确认实际调用，交接绑定该调用，其余操作核验调用之前的真人授权并回绑 `#id<msg_id>`；存量归档采用离线可定位行号 `legacy://...#L<line>`。极短人类拍板（`< 12` 字）自动置空 `human_quote` 并强制双锚点绑定（前一条助手方案 + 真人确认）；纯 worker `git commit` 只能标 `implemented_unverified`。
  2. **五要素同卡封存与取代链权威门禁**：每张 `event_notes` 同时封存客观决定、技术理据、经归一化子串核验的本人原话切片、成立前提（`premise`）与痛觉摘要；**仅有效（`retracted=0 & redacted=0`）且 `status_tag == 'decided'` 的新卡**才能经 `supersedes_id` 遮蔽旧 `decided` 卡。
  3. **零 FTS5 纯只读高召回寻址与原地脱敏**：彻底砍掉 FTS5 虚表与同义词自膨胀回路；`h8s recall` 纯只读执行 `lexicon` 展开 + 参数化多词 `LIKE / instr` 大小写不敏感子串过滤（数千条短便签全扫 `~1ms`，100% 命中 1/2/多字中文与特殊符号），深搜原话直转 `h8c show / search`。`h8c` 显式遗忘（仅识别 `purged=1` / `pending_forget=1`，绝不误判 30 天常规 `deleted/gone`）触发原地擦除文本并沿 `covered_ids_json` / `note://` 级联清理，原生 `VACUUM INTO` 即可零残留导出快照。

### G4 · 碰撞驱动的三环自迭代闭环，彻底废除真空空闲空醒
- **目标**：保留主体在真实协作中长出直觉警惕、检验自身假设、新陈代谢心核并提出自身规则修正的能力；同时从架构上彻底消灭“无新事实时的空闲空醒自嗨”与“报错刷屏淹没安静重大拍板”的两大顽疾。
- **导出的结构**：
  1. **双通道提取与状态幂等分域日折**：通道 A 提取门控（Recall-First）保障纯聊天安静拍板、首句为代理后的真人接管与极短拍板回复（自动补读上一分段末尾 2 条只读上下文）100% 入场；通道 B 去重摩擦分 `Friction(E)` 捕捉真实撞墙并跨仓沉淀机制键 `marks`（键名归一化 + `match_tokens` Jaccard `>= 0.5` 自动并键 + 读取时半衰期衰减）；`fold_trunk` 基于 DB 未覆盖状态按 `(day_local, domain)` 分域幂等日折，同事务取代旧活跃 `L0`。
  2. **三段式 `h8s compile` 碰撞驱动自迭代（Stage 0 / Stage 1 / Stage 2 `iterate_subject`）**：彻底删除独立 `h8s wake` 与 `days_idle` 计时；Stage 0 在 `<= 60s` 内 0-LLM 快速落账 `inbox/` 显式操作与动态表到期收口；Stage 1 增量提取与分域日折；Stage 2 仅当基于 `meta['last_iteration_at']` 的纯状态 SQL 跨过碰撞阈值（新增 `decided / pitfall >= 4` 条、或含人类纠偏 `episodes >= 2` 个、或 `is_self_friction` 印记新增命中且 `hit_count >= 3` 且未处于驳回 7 天冷却）时，才在同一单写者锁内调用 1 次主力模型闭环三层自迭代（**认知假设 `threads` 证伪核验 + 双轴心核 `core_files` 限容代谢 + 规则/摩擦调整 `proposals` 提案**）；无真实新碰撞时 **0 Token**。

### G5 · 本地毫秒级离线可用，零守护进程同步，对厂商与人格保持通用中立
- **目标**：会话启动热路径在断网与休眠唤醒下 `< 20ms` 返回、0 网络阻塞；边缘机无需维护本地编译环境与长驻服务端；作为 Apache-2.0 通用结构层，不绑任何厂商 SDK，不硬编码个人角色名或私有规则。
- **导出的结构**：
  1. **单写者 `spine.db` + 物理 10 表只读 `snapshot.db` + 纯粹单向的同步传输**：中心端经原地脱敏后通过 `VACUUM INTO` 导出临时库并物理 `DROP` 4 张编译器内部表（严格只下发 10 张快照契约表），再经 `VACUUM + journal_mode=DELETE + fsync + quick_check` 生成 `< 1 MiB` 压缩快照（`sha256` 记入 `latest.meta.json`）；同步严格保持纯粹单向 Client → Hub（`sync.transport ∈ {"local", "http", "ssh", "none"}`，并支持 `H8S_SYNC_URL` 环境变量临时覆盖目标地址：既可直连 `h8s serve-sync` HTTP 端点，也可走免端口 `ssh <hub> <remote_cmd>` `stdio-sync`，设为 `"none"` 时日常绝不发起任何后台出站同步，单向网络隔离完全交由外部隧道/Infra 承接）；边缘端加 `sync.lock`、用 `os.CreateTemp` 写随机临时文件、校验 `epoch/rev` 单调性与 `sha256 / quick_check` 后原子替换 `snapshot.db`（`mode=ro&immutable=1`），核对新快照 `processed_ops` 终态后加 `outbox.lock` 原子清理本地 `outbox.jsonl`。常驻 `h8s mcp` 与 `pkg/spine` 遵循 `outbox -> Stat(dev,ino) -> snapshot.db` 无锁线性一致读序。
  2. **极薄 2 驱动 `llm.Generator` 与 2 工具 MCP**：热路径 0 LLM；冷路径默认单模型配置块，内置 `exec`（固定注入 `H8S_MODE=off` + 编译器哨兵防自编译死循环）与 `openai_compat` 两个纯标准库零依赖驱动；`h8s mcp` 收敛为只读 `h8s_recall` 与 5 动作显式记录 `h8s_record`（`rule | note | handoff | retract | proposal`）。

---

## 二、目标 → `spine` 内容结构总映射

每一块结构都严格对应上述目标，去掉任意一块都会导致至少一条目标失效：

```mermaid
flowchart TB
  subgraph Raw["外部不可变原片层 (source.Reader · 默认 h8c control.sock)"]
    RAW_SESS["跨机原始会话 / 工具调用 / Git 提交 (GB 级，spine 零拷贝引用)"]
  end

  subgraph Spine["hebi8/spine (h8s) · spine.db 六块核心内容结构 (14 张标准表: 10 快照 + 4 内部 · 0 虚表 · 7 宪法触发器)"]
    direction TB
    ANCHOR["贯穿神经索：强制出处锚点 Anchor (G3)<br/>h8c://node/session_key[@rRev]#idM · cli://node@tMs · git://...@sha · note://... · legacy://...#Lline"]
    CORE["① 心核 Core (G1, G2, G4)<br/>core_files (root/self/counterpart) + core_diffs (内部)<br/>spine.db 唯一真相源 · Go 统一配额 200/350/450 · root 3 触发器锁死"]
    RULES["② 槽位规则与进行中交接 Rules & Open Works (G1, G2, G3)<br/>slot_rules (authority_anchor + decided_at>0 幂等 + retract 退役)<br/>open_works (domain 隔离 · >72h 降权 · >14d 自动 done)"]
    TRUNK["③ 折叠主干 Trunk Nodes (G1, G2)<br/>统一无主语纪实句式 · 按 (day_local, domain) 幂等分域日折 L0->L1->L2<br/>支持不可逆原地脱敏与 covered_ids_json 级联"]
    NOTES["④ 封口事件便签 Event Notes (G2, G3)<br/>五要素 + 五态标签 + domain 隔离 + 单卡权威硬锁 + supersedes_id 权威门禁<br/>不可逆原地脱敏 · 纯只读 LIKE/instr 精准匹配 (零 FTS5)"]
    MARKS["⑤ 直觉印记 Marks (G1, G4)<br/>机制键归一化 + match_tokens Jaccard>=0.5 并键<br/>读取时半衰期实时衰减 · is_self_friction 计数"]
    ITER["⑥ 碰撞驱动自迭代 Threads & Proposals (G4)<br/>Stage 2 iterate_subject 仅在真碰撞达阈值时触发 (空闲 0 Token)<br/>threads (<=5, domain, >30d dormant) + proposals (<=2, domain, >14d expired)"]
  end

  subgraph Runtime["上层临时租用的算力躯壳 (只读 snapshot.db 10 表 + 追加 outbox.jsonl · G1, G5)"]
    INTER["交互主会话 (CLI / 工作台)<br/>主体优先三段式开场 + 全表 domain 隔离 Lens + 待确认提案"]
    WORKER["纯执行子会话 (Worker / Subagent)<br/>剥离心核主干与提案 · 仅注不可退让红线 + 匹配直觉印记 + 有效定论"]
    EMBED["嵌入式宿主 (Go pkg/spine · pkg/opening)<br/>线性一致读序 outbox -> Stat(dev,ino) -> snapshot.db (零直写 spine.db)"]
  end

  RAW_SESS ==>|"control.sock + episodes(seq) 水位 + 全轮次信封剥离 + 双通道门控"| Spine
  ANCHOR -.->|"逐条反向定位"| RAW_SESS
  Spine ==>|"h8s open (<20ms 本地只读快照)"| INTER
  Spine ==>|"h8s open --mode worker"| WORKER
  Spine ==>|"只读 pkg/opening + outbox 追加"| EMBED
```

### 与周边组件的严格边界
1. **原片层（如 `h8c`）**：只管客观采集、跨机同步与显式遗忘清除原始会话，不含主观摘要、不含 LLM 调用。
2. **主体与连续性结构层（`hebi8/spine` · `h8s`）**：单写者维护 `spine.db` 的六块核心结构与出处锚点，不复制原始对话全文，不维护常驻行为循环，也不造第二套项目文件树或日常待办系统。
3. **宿主原生规则与单仓契约**：全局基础行为守则直接留在各 CLI 的原生全局规则文件（不通过 `h8s open` 重复注入烧 Token）；单个项目的目录结构与构建命令留在各仓库根目录 `AGENTS.md`；日程与待办留在用户自己的任务工具/文档中。

---

## 三、接入选型预设（Profiles）与无损投影视图

作为通用结构层，`spine` 代码中**不包含任何预设角色名、固定人设或特定工作流硬编码**：开场统一使用 `<spine_context>` 标签，协作对象键统一命名为中性的 `counterpart.md`。

底层 **SQLite 14 张标准表（10 张只读快照契约 + 4 张编译器内部账本，0 张虚表）完全统一**，`trunk_nodes` 统一采用无主语干练纪实句式（移除 `voice` 列），天然同时适配 `companion` 与 `craft`，彻底消除切换选型时的历史口吻空窗。`h8s init --type <profile>` 通过组合 4 个正交开关提供两档标准选型与自由定制模式：

| 配置维度 \ 选型预设 | `companion`（完整跨壳主体模式） | `craft`（纯工程零人格投影视图） | `custom`（自由组合） |
|---|---|---|---|
| **定位与场景** | 跨设备 CLI、工作台与不同底层模型面对**同一个连贯主体**：有起点、有双轴心核、有连续主干、有碰撞驱动的三环自迭代；子会话自动退回纯工程态 | 同一底层承诺与经历账本上的**纯工程零人格投影视图**：只要跨机防踩坑、查历史拍板、守红线与接续工作，完全不渲染人格心核与挂念 | 按需单独开关 4 个正交能力 |
| **`core_files['root.md']`（起点）** | 可手写起点话、填可选名字或选内置中性模板，初始化后由 DB 3 个触发器永久锁死不可改 | 可留空（为空时开场不渲染 `[起点]` 小节），或填一句工程基线 | 自由输入或 `--root-file` |
| **`persona_core`（双轴心核）** | `true`（启用 `self.md` + `counterpart.md` 限容代谢） | `false`（不维护、不渲染心核） | `true \| false` |
| **`enable_trunk`（折叠主干）** | `true`（开场渲染为 `[近期主干 · trunk]`，按可见 `domains` 过滤） | `true`（开场渲染为 `[近期全局工程折线 · trunk]`，无口吻空窗） | `true \| false` |
| **`enable_marks`（直觉印记）** | `true`（跨项目机制暗礁预警与交互摩擦计数） | `true`（跨项目工程报错/暗礁直觉预警） | `true \| false` |
| **`enable_self_iteration`（Stage 2 三环自迭代）** | `true`（碰撞达阈值时驱动 `threads`、`core_files`、`proposals` 闭环；空闲 0 Token） | `false`（仅跑 Stage 0 落账与 Stage 1 提取、日折、`marks` 沉淀） | `true \| false` |
| **主会话开场典型体积** | `~1,500 ~ 2,000 tokens` | `~950 ~ 1,350 tokens` | 按预算上限整条退让裁剪 |

**原地无损切换**：`craft` 并非另一套独立数据库，而是同一份 `spine.db` 承诺与经历账本上的纯工程零人格投影视图。使用者可先以 `craft` 起步，数月后随时写入 `root.md` 并将 `profile` 切为 `companion`（或反之临时切回 `craft`）——此前积累的全部 `event_notes`、`slot_rules`、`open_works`、`marks` 与无主语纪实 `trunk_nodes` 原封不动无缝复用，零迁移成本、零口吻断层。

---

## 四、部署拓扑：单机模式与云边快照模式同构

剥离原始对话且去掉 FTS5 索引后，运行数年的全量 `spine.db` 体积仅 **`1 ~ 6 MiB`**（`zstd` 压缩后 **`0.3 ~ 1.0 MiB`**）。基于这一物理事实，`spine` 用同一套「单写者编译导出 `snapshot.db` + 读路径只查本地不可变快照 + 显式写入进 `outbox.jsonl` 并经 `processed_ops` 对账清理」机制覆盖两种拓扑：

1. **`local` 单机模式（零网络、零常驻进程）**
   - 适合只有一台主力机的个人开发者。
   - 本机定时（systemd timer / launchd）或手动运行三段式 `h8s compile`，消费本机 `outbox.jsonl` 与会话源，串行更新 `spine.db`，经 `VACUUM INTO`（`journal_mode=DELETE`）+ `fsync + quick_check + sha256` 校验后原子刷新 `~/.cache/hebi8-spine/snapshot.db`。
2. **`hub-edge` 云边多机模式（中心单写者 + 传输中立同步 + 边缘离线全功能）**
   - 适合有一台常在线中心节点（Hub）与多台随身工作机/远端节点的多设备场景。
   - **中心端（Hub）**：单点串行加锁运行三段式 `h8s compile`（Stage 0 在收到新 `inbox/` 或本机 `outbox.jsonl` 后 `<= 60s` 快速落账并出 10 表快照，Stage 1 在单元间隙穿插消费 `inbox/` 防长编译阻塞；Stage 1/2 定时提取日折与碰撞自迭代，并同步刷新 Hub 本机 `snapshot.db` 与清理本机 `outbox.jsonl`）；同时提供 `h8s stdio-sync`（不争抢 `compile.lock`，仅原子写 `inbox/<op_id>.json`）与可选轻量 HTTP `h8s serve-sync`。
   - **边缘端（Edge）**：同步严格保持单向 Client → Hub 且与底层网络拓扑解耦，按 `config.json` 的 `sync.transport` 选择 `http`（请求 `h8s serve-sync`）、`ssh`（调用 `stdio-sync`）或 `none`（纯本地/被动边缘，日常绝不发起任何后台出站同步；外部隧道就绪时可通过 `H8S_SYNC_URL` 临时覆盖目标地址单次执行标准 `h8s sync`）。无论哪种传输，边缘端均经 `os.CreateTemp` + 完整校验原子替换本地 `snapshot.db`（`mode=ro&immutable=1`），核对新快照 `processed_ops` 后才加 `outbox.lock` 原子清理对应 `outbox` 条目；**`h8s open` / `h8s hook` / `h8s recall` 严禁发起任何网络请求**，断网飞行模式下切仓照样 `< 20ms` 毫秒级折射 Lens 与检索历史。

---

## 五、文档结构索引

| 文档 | 内容范围 |
|---|---|
| **[01-content-structure.md](01-content-structure.md)** | **核心内容结构与存储规格（设计 v2 / SQLite `schema_version = 1`）**：8 条定死的不变式、对齐 `h8c` 的锚点语法（含 `cli://` 与 MCP `@t<unix_ms>`）、6 块内容结构（心核 / 槽位规则与进行中交接 / 折叠主干 / 封口便签 / 直觉印记 / 碰撞自迭代）、Go 单写者唯一配额真相源与确定性 Token 估算器、分层反腐化与词边界凭据正则、XDG 目录树、两平面表划分、强制 `recursive_triggers(1)` DSN 纪律、以及完整 `spine.db` SQLite DDL（14 张标准表、0 张虚表、7 个宪法触发器） |
| **[02-lifecycle-and-llm.md](02-lifecycle-and-llm.md)** | **编译生命周期与碰撞自迭代规格**：纯 `h8c` `control.sock`（含只读 `/v1/sessions/purged` 墓碑路由，零直读底层 `sessions.db`）`source.Reader` 与基于 `seq` 的 `episodes` 水位（`after=last_msg_id` 翻页 + `seq` 自愈回退）、全轮次信封剥离（头尾固定边界 + 尾注整段截除 + 编译器防自激哨兵）、单便签级人类 `authority_anchor` 硬锁（含极短拍板双锚点与 MCP 6h 延迟回绑）、双通道门控与跨窗口补读上下文、状态幂等分域 `fold_trunk`、原地脱敏与派生级联、`slot_rules` `decided_at > 0` 幂等 Upsert、三段式 `h8s compile`（Stage 0/1/2）与动态表自动收口、以及 2 驱动单模型 `llm.Generator` |
| **[03-opening-and-interfaces.md](03-opening-and-interfaces.md)** | **开场拼装、同步对账与外部接口规格**：主体优先的三段式开场拼装、不可退让红线预算与开放式 `domain` 可见集硬隔离、stdin JSON `SessionStart`/`SubagentStart` 绑定与 `persona_mode` 判定、4 份完整成品样例、`h8s` CLI 命令面、`http / ssh / none` 可插拔同步与 `outbox` 终态对账协议、常驻进程 `pkg/spine` 线性一致读序、以及 2 工具 5 动作极简 MCP（`h8s_recall`、`h8s_record`） |
| **[04-desktop-and-stack.md](04-desktop-and-stack.md)** | **桌面工作台（`Spine.app`）与四组件栈管理规格**：独立 Go 模块 `desktop/` 边界、回环 `127.0.0.1:17880` 配对鉴权与 WS 失效广播、五骨 FlightStage 与开场棱镜（Opening Prism）、CLI Hook 与 `h8c` Skill 串行同步、四组件 GitHub Release 安装与 macOS 代码签名保护，以及零守护进程 `?preview=1` 离线预览契约 |
