# hebi8/spine (`h8s`)：通用主体与连续性结构层设计

状态：v2 定版（2026-12-04）  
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
| **核心职责 ② · 收工后消化与自迭代** | 靠空闲反思循环或单文件追加总结 | 躯壳收工后，由单写者 `h8s compile` 将真实碰撞消化回同一根 `spine.db`；仅当真实新碰撞积累到算术阈值时，驱动一次三环自迭代闭环 |
| **写者边界** | 常驻进程直写状态库 | **严格单写者**：只有串行加锁的 `h8s compile` 写 `spine.db`；所有运行宿主只读本地 `snapshot.db` 并向 `outbox.jsonl` 幂等追加 |

---

## 一、五大设计目标（一切结构由此出发）

现有 Agent 记忆方案在跑过数周后普遍撞上四堵墙：扁平文档（`MEMORY.md`）越攒越长并被模型反复改写失真；自动向量库把「代理转发话术 / 未确认提议 / 试错废案 / 瞬时版本号」炼成假永久事实，检索时新旧混杂腐化；多终端切目录要么失忆成陌生客服、要么把私人生活经历串味进底层代码仓与第三方模型；纯被动档案没有痛觉反射与可证伪认知挂念，而按空闲时间盲醒的“反思”又只会在真空里自嗨烧 Token。

`spine` 的全部数据结构与机制严格由以下 **5 条目标**正向推导，不设任何无对应目标的装饰性部件：

### G1 · 跨躯壳、跨设备的连续同一性，同时按场域与域属性精准折射、不串味
- **目标**：使用者在任意设备、任意 CLI 或工作台打开会话，面对的都是共享同一条近期经历、协作默契与未完交接的同一个连贯主体（或在 `craft` 投影视图下，面对同一份零人格的纯粹工程基线）；切入具体代码仓（`repo:*`）时仅渲染 `domain = 'work'` 主干与该仓前情、彻底隔离个人生活隐私；派出纯执行子会话（`worker`）时自动蜕掉主体叙事、只留不可退让红线与踩坑直觉，收工后再把子会话的痛觉回传主干。
- **导出的结构**：
  1. `SessionStart` 一次性算出权威 `{session_key, node_id, host, scope, parent_ref, mode}` 并写入 `session_bindings`（正确处理 Git worktree 相对 `commondir`、`path_rules` monorepo 子路径与看板 `board:<name>`）；
  2. 主体优先的三段式开场拼装（段 ① 主体自身 → 段 ② 系统规则与当前场域 Lens → 段 ③ 待确认提案与当下坐标），按 `mode` 无损裁剪、按 `domain` 隔离代码仓；
  3. 轻量 `open_works` 进行中交接槽位，填平 45 分钟静置窗口期的跨机失忆空白。

### G2 · 长期逆熵不腐化，且开场上下文体积恒定
- **目标**：无论运行三个月还是五年，每次会话启动注入的上下文严格封顶在固定预算内（`companion` 约 `~1.6K ~ 2.0K tokens`，`craft` 约 `~1.0K ~ 1.3K tokens`），且绝不允许代理传话、未拍板草案、试错废案、凭据密钥或瞬时运行状态污染慢变层；红线与刻意保留封条永不在开场被静默裁剪。
- **导出的结构**：
  1. **按信息半衰期物理分表，严禁混写**：极慢变心核入 `core_files` + `core_diffs`（`spine.db` 唯一事务真相源，无嵌套 `.git`，字符硬封顶 + 冷却锁 + 反腐化与凭据正则拦截）；跨会话硬契约入 `slot_rules`（按拍板真实时间 `decided_at` 单调防倒灌 + 同句重放幂等保历史 + 红线预算写入期刚性封顶）；时序经历入 `trunk_nodes`（`L0 日 → L1 周 → L2 月` 向内折叠，禁删防篡改）；具体事件入 `event_notes`（五态标签 + 单卡权威确认硬锁 + `supersedes_id` 显式取代链 + 全列不可变防删锁）。
  2. **全轮次零 LLM 信封剥离流水线**：对所有 `seq >= 0` 的 `role == "user"` 消息逐条独立判定 `author_kind`（`human | agent | schedule | system`），内置不可关闭的 `<spine_context>` 剥离与末尾反向截断，物理隔离真人原话与机器/引用文本。

### G3 · 结论只是缓存，原文永远是唯一证据
- **目标**：任何摘要都会丢失当时的边界条件；`spine` 绝不复制存储原始对话全文（防双库膨胀），也绝不允许出现无法回溯出处的悬空结论，或把被推翻的旧卡与无人类确认的代理改动当成现行铁律。
- **导出的结构**：
  1. **全层强制出处锚点（`Anchor`）与单卡确认硬锁**：消息锚点严格对齐 `h8c` 1-based `Message.ID`（`h8c://<node_id>/<agent>:<session_key>@g<gen>#id<msg_id>`），存量归档采用离线可定位行号（`legacy://<archive_file>#L<line>`）；每张 `decided` 便签与每条 `slot_rules` 必须绑定 `author_kind == 'human'` 的 `authority_anchor`，纯 worker `git commit` 只能标 `implemented_unverified`。
  2. **五要素同卡封存与取代链**：每张 `event_notes` 同时封存客观决定、技术理据、经子串核验的本人原话切片、成立前提（`premise`）与痛觉摘要；新决定推翻旧卡时通过 `supersedes_id` 显式接替，默认视图自动隐藏被取代旧卡。
  3. **零 FTS5 纯只读高召回寻址**：彻底砍掉会坏库且 2 字中文零命中的 FTS5 `trigram` 虚表与同义词自膨胀回路；`h8s recall` 纯只读执行 `lexicon` 展开 + 参数化多词 `LIKE / instr` 大小写不敏感子串过滤（数千条短便签全扫 `~1ms`，100% 命中 1/2/多字中文与特殊符号），深搜原话直转 `h8c search/show`。

### G4 · 碰撞驱动的三环自迭代闭环，彻底废除真空空闲空醒
- **目标**：保留主体在真实协作中长出直觉警惕、检验自身假设、新陈代谢心核并提出自身规则修正的能力；同时从架构上彻底消灭“无新事实时的空闲空醒自嗨”与“报错刷屏淹没安静重大拍板”的两大顽疾。
- **导出的结构**：
  1. **双通道提取与每日批量日折**：提取门控（Recall-First）保障纯聊天安静拍板 100% 入场；去重摩擦分 `Friction(E)` 捕捉真实撞墙并跨仓沉淀机制键 `marks`（键名归一化 + `match_tokens` Jaccard `>= 0.5` 自动并键 + 读取时半衰期衰减）；每日 `fold_trunk` 全批读取候选便签产出 `1 ~ 3` 条 `L0` 节点，优先保留人类方向性转向。
  2. **二段式 `h8s compile` 碰撞驱动自迭代（Stage 2 `iterate_subject`）**：彻底删除独立 `h8s wake` 与 `days_idle` 计时；仅当自上次自迭代以来积累的真实碰撞跨过算术阈值（新增 `decided / pitfall >= 4` 条、或含人类纠偏单元 `>= 2` 个、或 `is_self_friction` 印记新增并达 `>= 3` 次），才在 `compile` 同一单写者锁内调用 1 次主力模型闭环三层自迭代（**认知假设 `threads` 证伪核验 + 双轴心核 `core_files` 限容代谢 + 规则/摩擦调整 `proposals` 提案**）；无真实新碰撞时 **0 Token**。

### G5 · 本地毫秒级离线可用，零守护进程同步，对厂商与人格保持通用中立
- **目标**：会话启动热路径在断网与休眠唤醒下 `< 20ms` 返回、0 网络阻塞；边缘机无需维护本地编译环境与长驻服务端；作为 Apache-2.0 通用结构层，不绑任何厂商 SDK，不硬编码个人角色名或私有规则。
- **导出的结构**：
  1. **单写者 `spine.db` + 只读不可变 `snapshot.db` + 对账式 `outbox.jsonl`**：中心端以 `VACUUM INTO`（`journal_mode=DELETE`）导出 `< 1 MiB` 压缩快照；边缘端主推免端口免额外密钥的 `ssh <hub> h8s stdio-sync`，校验 `schema_version / min_reader_version / sha256 / quick_check` 后原子替换并以 `mode=ro&immutable=1` 打开；**仅当新装 `snapshot.db` 的 `processed_ops` 确认已落盘对应 `op_id` 后**，才在 `flock` 锁内原子清理本地 `outbox.jsonl`，彻底杜绝同步空洞。
  2. **极薄 2 驱动 `llm.Generator` 与 2 工具 MCP**：热路径 0 LLM；冷路径默认单模型配置块，内置 `exec` 与 `openai_compat` 两个纯标准库零依赖驱动；`h8s mcp` 收敛为只读 `h8s_recall` 与统一显式记录 `h8s_record` 两个工具。

---

## 二、目标 → `spine` 内容结构总映射

每一块结构都严格对应上述目标，去掉任意一块都会导致至少一条目标失效：

```mermaid
flowchart TB
  subgraph Raw["外部不可变原片层 (source.Reader · 默认 h8c)"]
    RAW_SESS["跨机原始会话 / 工具调用 / Git 提交 (GB 级，spine 零拷贝引用)"]
  end

  subgraph Spine["hebi8/spine (h8s) · spine.db 六块核心内容结构 (14 张标准表 · 0 虚表)"]
    direction TB
    ANCHOR["贯穿神经索：强制出处锚点 Anchor (G3)<br/>h8c://node/agent:key@gN#idM · git://...@sha · note://... · legacy://...#Lline"]
    CORE["① 心核 Core (G1, G2, G4)<br/>core_files (root/self/counterpart) + core_diffs<br/>spine.db 单一真相源 · 字数硬限 350/450 · 冷却锁 · 反腐化与凭据拦截"]
    RULES["② 槽位规则与进行中交接 Rules & Open Works (G1, G2, G3)<br/>slot_rules (redline/intentional/lexicon/preference · decided_at 幂等)<br/>open_works (跨机交接与活跃主线 · 72h 陈旧标示)"]
    TRUNK["③ 折叠主干 Trunk Nodes (G1, G2)<br/>每日全批择优 1~3 条 L0 -> L1周 -> L2月 · 禁删防篡改<br/>双口吻 (first_person / objective) + 域隔离 (work / life)"]
    NOTES["④ 封口事件便签 Event Notes (G2, G3)<br/>五要素 + 五态标签 + 单卡人类 authority_anchor 硬锁 + supersedes_id 取代链<br/>全列不可变 · 纯只读 LIKE/instr 精准匹配 (零 FTS5)"]
    MARKS["⑤ 直觉印记 Marks (G1, G4)<br/>机制键归一化 + match_tokens Jaccard>=0.5 并键<br/>读取时半衰期实时衰减 · is_self_friction 计数"]
    ITER["⑥ 碰撞驱动自迭代 Threads & Proposals (G4)<br/>Stage 2 iterate_subject 仅在真碰撞达阈值时触发 (空闲 0 Token)<br/>threads (<=5 必填 falsify_if) + proposals (<=2 待人类一句话批复)"]
  end

  subgraph Runtime["上层临时租用的算力躯壳 (只读 snapshot.db + 追加 outbox.jsonl · G1, G5)"]
    INTER["交互主会话 (CLI / 工作台)<br/>主体优先三段式开场 + 场域 Lens + 待确认提案"]
    WORKER["纯执行子会话 (Worker / Subagent)<br/>剥离心核主干与提案 · 仅注不可退让红线 + 匹配直觉印记 + 有效定论"]
    EMBED["嵌入式宿主 (Go pkg/spine · pkg/opening)<br/>纯只读 snapshot.db + 幂等追加 outbox.jsonl (零直写 spine.db)"]
  end

  RAW_SESS ==>|"episodes 按会话水位 + 全轮次信封剥离 + 双通道门控"| Spine
  ANCHOR -.->|"逐条反向定位"| RAW_SESS
  Spine ==>|"h8s open (<20ms 本地只读快照)"| INTER
  Spine ==>|"h8s open --mode worker"| WORKER
  Spine ==>|"只读 pkg/opening + outbox 追加"| EMBED
```

### 与周边组件的严格边界
1. **原片层（如 `h8c`）**：只管客观采集、跨机同步与遗忘清除原始会话，不含主观摘要、不含 LLM 调用。
2. **主体与连续性结构层（`hebi8/spine` · `h8s`）**：单写者维护 `spine.db` 的六块核心结构与出处锚点，不复制原始对话全文，不维护常驻行为循环，也不造第二套项目文件树或日常待办系统。
3. **宿主原生规则与单仓契约**：全局基础行为守则直接留在各 CLI 的原生全局规则文件（不通过 `h8s open` 重复注入烧 Token）；单个项目的目录结构与构建命令留在各仓库根目录 `AGENTS.md`；日程与待办留在用户自己的任务工具/文档中。

---

## 三、接入选型预设（Profiles）与无损投影视图

作为通用结构层，`spine` 代码中**不包含任何预设角色名、固定人设或特定工作流硬编码**：开场统一使用 `<spine_context>` 标签，协作对象键统一命名为中性的 `counterpart.md`。

底层 **SQLite 14 张标准表（0 张虚表）完全统一**，`h8s init --type <profile>` 通过组合 4 个正交开关提供两档标准选型与自由定制模式：

| 配置维度 \ 选型预设 | `companion`（完整跨壳主体模式） | `craft`（纯工程零人格投影视图） | `custom`（自由组合） |
|---|---|---|---|
| **定位与场景** | 跨设备 CLI、工作台与不同底层模型面对**同一个连贯主体**：有起点、有双轴心核、有第一人称主干、有碰撞驱动的三环自迭代；子会话自动退回纯工程态 | 同一底层承诺与经历账本上的**纯工程零人格投影视图**：只要跨机防踩坑、查历史拍板、守红线与接续工作，完全不渲染人格心核与挂念 | 按需单独开关 4 个正交能力 |
| **`core_files['root.md']`（起点）** | 可手写起点话、填可选名字或选内置中性模板，初始化后由 DB 触发器永久锁死不可改 | 可留空（为空时开场不渲染 `[起点]` 小节），或填一句工程基线 | 自由输入或 `--root-file` |
| **`persona_core`（双轴心核）** | `true`（启用 `self.md` + `counterpart.md` 限容代谢） | `false`（不维护、不渲染心核） | `true \| false` |
| **`trunk_style`（主干口吻）** | `"first_person"`（第一人称折叠经历） | `"objective"`（无主语客观工程折线） | `"off" \| "objective" \| "first_person"` |
| **`enable_marks`（直觉印记）** | `true`（跨项目机制暗礁预警与交互摩擦计数） | `true`（跨项目工程报错/暗礁直觉预警） | `true \| false` |
| **`enable_self_iteration`（Stage 2 三环自迭代）** | `true`（碰撞达阈值时驱动 `threads`、`core_files`、`proposals` 闭环；空闲 0 Token） | `false`（仅跑 Stage 1 提取、日折与 `marks` 沉淀） | `true \| false` |
| **主会话开场典型体积** | `~1,500 ~ 2,000 tokens` | `~950 ~ 1,350 tokens` | 按预算上限整条退让裁剪 |

**原地无损切换**：`craft` 并非另一套独立数据库，而是同一份 `spine.db` 承诺与经历账本上的纯工程零人格投影视图。使用者可先以 `craft` 起步，数月后随时写入 `root.md` 并将 `profile` 切为 `companion`（或反之临时切回 `craft`）——此前积累的全部 `event_notes`、`slot_rules`、`open_works`、`marks` 与主干节点原封不动继承，零迁移成本。

---

## 四、部署拓扑：单机模式与云边快照模式同构

剥离原始对话且去掉 FTS5 索引后，运行数年的全量 `spine.db` 体积仅 **`1 ~ 6 MiB`**（`zstd` 压缩后 **`0.3 ~ 1.0 MiB`**）。基于这一物理事实，`spine` 用同一套「单写者编译导出 `snapshot.db` + 读路径只查本地不可变快照 + 显式写入进 `outbox.jsonl` 并经 `processed_ops` 对账清理」机制覆盖两种拓扑：

1. **`local` 单机模式（零网络、零常驻进程）**
   - 适合只有一台主力机的个人开发者。
   - 本机定时（systemd timer / launchd）或手动运行 `h8s compile`，消费本机 `outbox.jsonl` 与会话源，串行更新 `spine.db`，再通过 `VACUUM INTO`（`journal_mode=DELETE`）+ `os.Rename` 原子刷新 `~/.cache/hebi8-spine/snapshot.db`。
2. **`hub-edge` 云边多机模式（中心单写者 + 零守护进程同步 + 边缘离线全功能）**
   - 适合有一台常在线中心节点（Hub）与多台随身工作机的多设备场景。
   - **中心端（Hub）**：单点串行加锁运行二段式 `h8s compile`，彻底杜绝多机 SQLite 锁竞争与写冲突；v1 主推免端口、免额外密钥的 **`ssh <hub> h8s stdio-sync`** 复用既有 SSH / 内网信任通道（亦可选配 `h8s serve-sync` HTTP 扩展）。
   - **边缘端（Edge）**：后台静默执行 `h8s sync --quiet`（通过 SSH `stdio-sync` 上传 `outbox.jsonl` 并按 `rev / sha256` 条件拉取 `< 1 MiB` 压缩快照），校验完整性后原子替换本地 `snapshot.db`（`mode=ro&immutable=1`），并核对新快照内 `processed_ops` 后才原子清理对应 `outbox` 条目。**`h8s open` / `h8s hook` / `h8s recall` 严禁发起任何网络请求**，断网飞行模式下切仓照样毫秒级折射 Lens 与检索历史。

---

## 五、文档结构索引

| 文档 | 内容范围 |
|---|---|
| **[01-content-structure.md](01-content-structure.md)** | **核心内容结构与存储规格**：8 条定死的不变式、对齐 `h8c` 的锚点语法、6 块内容结构（心核 / 槽位规则与进行中交接 / 折叠主干 / 封口便签 / 直觉印记 / 碰撞自迭代）的字段与护栏、修正后的反腐化与凭据拦截正则、XDG 目录树、以及完整 `spine.db` v1 SQLite DDL（14 张标准表、0 张虚表） |
| **[02-lifecycle-and-llm.md](02-lifecycle-and-llm.md)** | **编译生命周期与碰撞自迭代规格**：`source.Reader` 与按会话 `episodes` 水位、短只读事务与毒会话隔离、全轮次信封剥离与末尾反向截断、单便签级人类 `authority_anchor` 硬锁、双通道门控（Recall-First 提取门控 + 去重 `Friction(E)`）、`slot_rules` 拍板时间幂等 Upsert、二段式 `h8s compile` 碰撞驱动 `iterate_subject` 三环闭环、以及 2 驱动单模型 `llm.Generator` |
| **[03-opening-and-interfaces.md](03-opening-and-interfaces.md)** | **开场拼装、同步对账与外部接口规格**：主体优先的三段式开场拼装、不可退让红线预算与 `work/life` 域隔离、Git worktree `commondir` 与 `SessionStart` 绑定、4 份完整成品样例、`h8s` CLI 命令面、`stdio-sync` 与 `outbox` 对账清理协议、以及 2 工具极简 MCP（`h8s_recall`、`h8s_record`） |
