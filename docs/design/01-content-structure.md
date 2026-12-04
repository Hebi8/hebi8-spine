# 01 `spine` 的内容结构、不变式与存储规格

本篇定义 `hebi8/spine` (`h8s`) 存储什么、不存什么、各层字段如何精确约束，以及底层的物理目录与 SQLite Schema。每一项字段与约束均直接对应 [README.md](README.md) 中的五大目标 `G1 ~ G5`。

---

## 一、定死的八条不变式（Invariants）

以下八条是存储内核级铁律，由 Go 写入层与 SQLite `CHECK / TRIGGER` 双重硬拦截，不依赖任何提示词自觉：

1. **无锚点不落盘（對應 G3）**：写入 `core/` 或 `mem.db` 任意业务表的记录，必须携带至少 1 个合法的结构化出处锚点（`Anchor`）。空锚点或格式非法直接拒绝事务。
2. **按半衰期物理隔离，慢变层禁存瞬时状态（对应 G2）**：瞬时运行指标、版本号、Git SHA 正文、未合并分支状态严禁进入 `core/` 与全局 `slot_rules`；Go 写入校验器在落盘前执行反腐化正则拦截。
3. **起点只读不可改（对应 G1 / G5）**：当实例启用 `core/root.md` 时，初始化写入后文件权限锁为 `0444`，数据库 `meta['root_sha256']` 记录内容指纹；任何编译或自醒流程均无修改 `root.md` 的代码路径。
4. **封口便签正文不可篡改，严禁整卡互相覆盖（对应 G2 / G3）**：`event_notes` 一旦封口落盘，其发生时间、标题、决定、技术理据、本人原话与成立前提由 SQLite `BEFORE UPDATE` 触发器锁死不可改（唯留 `learned_aliases` 与 `retracted` 两列可更新）；新决定只新增独立便签，不覆盖抹除旧便签的历史脉络。
5. **现行槽位规则单调时间戳防倒灌（对应 G2）**：`slot_rules` 按 `slot_key` 原地替换现行有效契约时，强制要求新事件的真实发生时间 `occurred_at >= existing.updated_at`，并将被替换的上一句原样存入 `previous_statement`，防止离线设备晚几天补传旧会话时把现行新规倒灌冲掉。
6. **主干只向内折叠，不物理删除（对应 G1 / G2）**：`trunk_nodes` 旧节点被周折（`L1`）或月折（`L2`）盖住时，仅设置 `folded_into = <fold_id>` 退出默认开场视图，原行永久保留在表内供逐层展开；内容纠错只能追加 `kind = 'correction'` 新行指向旧行。
7. **心核微改必须跨事件复现且受限速器约束（对应 G2 / G4）**：启用双轴心核时，`self.md` 与 `counterpart.md` 有硬字符数与行数上限（超限拒收，绝不静默腰斩）；新增或改写认知行必须附带 `>= 2` 个不同日期会话树的锚点，单次最多改动 `2` 行，且受最小冷却间隔限制。
8. **全文索引与边缘快照纯派生、可随时重算（对应 G3 / G5）**：`notes_fts` 与边缘 `snapshot.db` 均由权威源机械派生，损坏或丢失可一键无损重建，不构成独立真相源。

---

## 二、贯穿全层的神经索：出处锚点（`Anchor`）

所有结构块通过统一的 URI 锚点指回外部原片或下层证据，语法与数据源解耦：

| 锚点类型 | 语法格式 | 示例 | 用途与直达方式 |
|---|---|---|---|
| **消息级原片锚点（首选）** | `h8c://<node>/<agent>:<session_id>#m<seq>` | `h8c://workstation/claude:9cfd2ab1#m4` | 精确指向某次会话的第 `seq` 条消息；可由 `h8c show <ref> --around <seq>` 直接读回上下文 |
| **会话/通用流锚点** | `<source>://<locator>` | `jsonl://local/2026-12-04-a1.jsonl#L42` | 兼容非 `h8c` 的自定义会话导入源 |
| **代码提交锚点** | `git://<repo_slug>@<commit_sha7..40>` | `git://acme/sync-bus@59398ea` | 证明某项工程决定已实际落地提交 |
| **内部跨日证据锚点** | `note://<note_id>` | `note://n_20261204_a1b2c3` | 专供心核 `self.md` / `counterpart.md` 引用至少两张不同日期的封口便签 |
| **存量迁移锚点** | `legacy://<system>:<id>` | `legacy://mem-v0:a1b2c3d4` | 仅限从旧记忆系统一次性导入存量数据时标记历史来源 |

写入层校验正则（不匹配直接报错回滚）：
```regexp
^([a-z][a-z0-9+.-]*://[^\s\[\],]+)$
```
且针对 `core/` 心核写入额外检查行尾方括号内必须包含 `>= 2` 个日期前缀不同的 `note://n_YYYYMMDD_...`（人类显式指令强制写入除外）。

---

## 三、`spine` 的六块核心内容结构详解

### 第 1 块：心核层（`Core` · 存放在 `core/*.md`，由本地 Git 追踪每次行级历史）

解决 **G1（同一个主体）** 与 **G2（防重写漂移）**。采用纯文本 Markdown 小文件而非塞进大表，方便人类随时直接打开审阅或手改：

1. **`core/root.md`（起点锚点，`0444` 只读）**
   - **存什么**：实例诞生时的第一句话或最高准则（`craft` 选型下可为空文件，空文件在开场中不渲染 `[起点]` 小节）。
   - **硬约束**：一旦 `h8s init` 创建即锁只读，后续只读不改。
2. **`core/self.md`（主体自画像，仅 `persona_core = true` 时启用）**
   - **存什么**：只存跨场域稳定成立的两小节——`## 我眼下在意的`（`<= 3` 条，近期宏观方向而非具体工单）与 `## 我知道自己的毛病`（`<= 5` 条，从多次碰壁或纠偏里总结出的自身思维偏差）。
   - **硬容量**：全文 `<= 350` 个 Unicode 字符，非空条目行 `<= 8` 行；单次编译/自醒改动 `<= 2` 行，冷却间隔 `>= 72 小时`。
3. **`core/counterpart.md`（对协作使用者的理解，仅 `persona_core = true` 时启用）**
   - **存什么**：使用者跨周跨月反复体现的工作节奏、认知习惯、阻力形状与沟通默契（单次偶发情绪只准留在当天便签的 `human_quote`，不准上升为性格标签写进心核）。
   - **硬容量**：全文 `<= 450` 个 Unicode 字符，非空条目行 `<= 10` 行；单次改动 `<= 2` 行，冷却间隔 `>= 24 小时`。

**慢变层禁存瞬时状态硬闸（Anti-Staleness Regex）**：
写入 `self.md` 或 `counterpart.md` 前（先剥去行尾 `[note://...]` 引用标记），若正文命中以下任一模式，直接拒收并打回：
- 语义化版本号（`\bv?\d+\.\d+\.\d+(-[a-z0-9.]+)?\b`）
- 裸十六进制哈希（`\b[0-9a-f]{7,40}\b`）
- IP 地址与端口（`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?\b`）
- 两级以上绝对/相对文件路径（`(/[a-zA-Z0-9._-]+){2,}`）
- 瞬时工单状态词（`未\s*push|待合并|待提交|正在运行|容器内存|PR\s*#\d+|unpushed|pending\s+merge`）

---

### 第 2 块：护栏与槽位规则层（`Guards` · `core/guardrails.md` + `slot_rules` 表）

解决 **G1（子会话共享安全底线）**、**G2（规则变更不留僵尸旧规）** 与 **G3（防呆封条与私人词典）**。

1. **`core/guardrails.md`**：人类维护的全局基础行为守则母本（亦可同步软链到各 CLI 全局规则文件，并作为冷机尚未拉到 `snapshot.db` 时的兜底开场）。
2. **`slot_rules` 表（上限 `<= 80` 条活跃规则）**：存结构化、按槽位唯一命名的跨会话硬约束，分五类 `category`：
   - `redline`：绝不可越过的操作红线（如生产环境禁令、未确认禁推远端）；
   - `intentional`：**刻意保留例外封条**（如某台测试机故意不装某工具、某配置故意留空——贴上封条并永远置顶在对应 `scope` 开场里，根治 Agent 每次看到都当成漏配反复提醒的毛病）；
   - `env`：跨项目共享的稳定环境拓扑事实；
   - `lexicon`：**私人简称与别名词典**（如内部代号 → 正式仓库名，`h8s recall` 检索前先过此表自动展开查询词）；
   - `preference`：明确的协作与输出偏好。
3. **原地单句替换机制**：同一件事的规则变更写入同一个 `slot_key`（如 `policy:deploy-target`），旧 `statement` 自动移入同行的 `previous_statement` 列，且受 `excluded.updated_at >= slot_rules.updated_at` 保护。搜旧词能直接看到「现已改为 X（原为 Y）」，永不并存两条互相打架的规则。

---

### 第 3 块：折叠主干层（`Trunk` · `trunk_nodes` 表）

解决 **G1（不断片的时间纵深）** 与 **G2（跨年恒定体积）**，直接同构于 `Hebi8/hebi8` 的节点树与多层折叠模型：

- **入场门槛**：不是每次对话都写主干！每天只取经算术意外分 `Surprise(E)` 筛选出的 Top 3~5 件真正有波折、有转折或有关键拍板的事，生成 `level = 0` 日级节点（每条 `<= 140` 字符）。
- **双口吻兼容（`voice` 列）**：
  - `companion / autonomous` 模式写 `voice = 'first_person'`（如：`12-04 凌晨排掉反向代理 TLS 模式不匹配的 522 坑，切完 9 个演示站域名`）；
  - `craft` 模式写 `voice = 'objective'`（如：`12-04 完成 9 个演示域名迁移，定位并修复反向代理 TLS 522 配置冲突`）。
- **三级向内折叠节奏**：
  - 开场默认展示最近 **10 天**的未折叠 `L0` 日节点；
  - 超过 **14 天**的未钉住（`pinned = 0`）`L0` 节点，按自然周折叠为 1 条 `level = 1` 周节点（`<= 260` 字符，`covered_ids_json` 记下被盖住的 `L0` ID，旧行设 `folded_into`）；
  - 超过 **90 天**的 `L1` 周节点，按自然月折叠为 1 条 `level = 2` 月节点（`<= 350` 字符）。
  - 关键转折日可设 `pinned = 1`（硬上限 `<= 8` 条），永不随时间折入周/月摘要。

---

### 第 4 块：封口事件便签层（`Notes` · `event_notes` 表 + `notes_fts` 索引）

解决 **G2（试错与定论分离、禁整卡覆盖）** 与 **G3（事与人的动因同存、高召回寻址）**。这是日常开发与跨项目追查历史最核心的工作记忆表：

每张便签在工作单元静置收口时一次性生成封存，核心由**五要素 + 四态标签**构成：
1. **五要素字段**：
   - `decision`（`<= 180` 字）：最终定下了什么做法或得出了什么客观结论；
   - `tech_why`（`<= 180` 字）：技术或客观层面的原因、排除掉的死胡同；
   - `human_quote`（`<= 90` 字）：使用者本人在拍板或叫停那一刻的**逐字原话切片**（无本人原话则强制留空，严禁模型编造）；
   - `premise`（`<= 100` 字）：**成立前提**（在哪套环境、哪个阶段、什么约束下成立，提醒后人前提变了即可重议）；
   - `pain_summary`（`<= 120` 字）：若该单元经历过连续工具报错（含子会话踩坑），记录撞墙点与破局转折。
2. **四态显式定性签（`status_tag`）**：
   - `decided`：有本人原话拍板或真实 Git commit 落地的现行决定；
   - `proposed_unconfirmed`：仅模型/子代理提议、本人尚未表态的备选方案（检索时明确标灰，防当成既定事实）；
   - `abandoned_dead_end`：经实测走不通的技术死胡同（防后人重复踩坑）；
   - `paused_by_context`：因当时时间不够、缺条件或没心力而暂缓（条件变化时可重开，非技术不可行）。
3. **高召回双保险**：
   - 编译时生成 `search_gloss`（补齐双语同义词、口语叫法、关键报错码、核心文件名），连同正文建入 SQLite FTS5 `tokenize='trigram case_sensitive 0'` 索引（中英文任意 3 字符子串直接命中，无需向量模型常驻内存）；
   - 当 Agent 初搜未中、靠翻原片二跳查清某张便签后，可通过 `bind_alias` 将刚才扑空的口语词追加进唯一可变列 `learned_aliases`，下次同词一跳即中。

---

### 第 5 块：直觉印记层（`Marks` · `marks` 表）

解决 **G1（子会话继承主线痛觉）** 与 **G4（功能性效价与跨场域直觉反射）**：

- **机制键绑定（Mechanism-Keyed）**：`trigger_key` 严禁写成单次任务名，必须抽象为可跨项目复现的机制特征（如 `mech:sqlite-wal-single-conn-lock`、`mech:reverse-proxy-tls-mode-mismatch`），并配逗号分隔的 `match_tokens`（如 `sqlite,busy_timeout,database is locked,WAL`）。
- **动态半衰期衰减**：表中只存 `valence`（`[-1.0, 1.0]`，负数为踩坑痛感警惕，正数为验证顺手的惯用解法）、`hit_count`、`half_life_days`（默认 `45` 天）与 `last_hit_at`。每次 `h8s open / recall` 读取时实时按公式计算有效强度：
  $$W_{\text{eff}} = |\text{valence}| \times 0.5^{\frac{t_{\text{now}} - t_{\text{last\_hit}}}{86400000 \times \text{half\_life\_days}}}$$
  $W_{\text{eff}} < 0.15$ 自动隐退不进开场；再次撞上同一机制则 `hit_count + 1`、刷新时间并抬升强度。
- **内部摩擦计数（`is_self_friction = 1`）**：当痛感来自 `spine` 自身规则、检索漏检或宿主注入摩擦时标为 `1`；同一 `trigger_key` 累计 `hit_count >= 3` 时，自动向 `inbox_notes` 投递一条 `kind = 'body_proposal'` 结构优化提案供使用者审阅。

---

### 第 6 块：可证伪挂念与脉搏层（`Threads & Wake` · `threads` + `wake_state` + `inbox_notes` 表）

解决 **G4（跨越被动问答的自主连续性，同时严防空转自嗨）**（仅在开启 `enable_wake` 的选型中激活）：

- **`threads`（活跃 `status = 'open'` 硬上限 `<= 5` 条）**：每条挂念强制拆成三栏，缺一不可：
  1. `curiosity`：基于近期哪件异常/变化，我在好奇或怀疑什么；
  2. `expectation`：如果我的判断对，接下来应该在真实会话或环境里观察到什么；
  3. `falsify_if`：**看到什么具体反例就证明我想错了、当场认错结案**。
- **`wake_state`（脉搏与三源分账）**：维护动态唤醒阈值 `threshold`（空醒指数退避）、连续空醒计数，以及互不相抵的三源累计分账：
  - `world_score`（外部客观任务成败回音）
  - `counterpart_ack_score`（使用者对便签/提案的采纳与回应）
  - `self_resolve_score`（自身挂念被新事实证实或诚实证伪结案）
- **`inbox_notes`（非打扰收件箱）**：自醒时若确有值得告知使用者的发现或身体改进提案，存入此表，仅在下一次交互会话开场末尾安静附上一行，绝不主动弹窗打断。

---

## 四、标准目录布局（遵循 XDG 规范）

```text
~/.config/hebi8-spine/                 # $H8S_CONFIG_DIR
  config.json                          # 0600: profile 选型、拓扑(local|hub-edge)、时区、llm 调用配置、自定义信封规则

~/.local/share/hebi8-spine/            # $H8S_DATA_DIR（单机或 Hub 中心端完整持有；纯 Edge 端仅用到 outbox/misses）
  secrets/
    llm.key                            # 0600: 可选，若不用环境变量则从本地密钥文件读取
    sync.token                         # 0600: hub-edge 模式下的快照拉取与 outbox 鉴权密钥
  core/                                # 自动初始化本地 Git 仓库，每次心核微改留存完整 commit 审计链
    root.md                            # 0444: 起点文本（craft 模式可为空文件）
    self.md                            # 0600: 主体自画像（<=350 字）
    counterpart.md                     # 0600: 协作对象理解（<=450 字）
    guardrails.md                      # 0644: 全局基础行为守则母本
  mem.db                               # 0600: SQLite WAL 权威主库
  snapshots/
    latest.db.zst                      # 每次写事务收口后 VACUUM INTO 导出并 zstd 压缩的只读快照
    latest.meta.json                   # {"rev": 12, "sha256": "...", "generated_at": 1796382000000}
  outbox.jsonl                         # 本地显式调用的 checkpoint / remark / bind_alias 幂等追加队列
  misses.jsonl                         # recall 0 命中查询词记录，供编译期补同义词
  logs/
    compile-YYYY-MM.jsonl              # 编译、意外分明细、被拒写入与自醒审计日志

~/.cache/hebi8-spine/                  # $H8S_CACHE_DIR（所有运行会话的本地毫秒级只读数据源）
  snapshot.db                          # 0600: 经 os.Rename 原子替换的完整只读快照库（含 core 镜像与 FTS5）
  sync.state.json                      # {"rev": 12, "sha256": "...", "last_checked_at": 1796382300000}
```

> **注**：为保证边缘节点单文件同步原子性，`compile` 在导出 `snapshot.db` 前会将当时 `core/{root,self,counterpart,guardrails}.md` 的文本一并镜像写入 `mem.db` 的 `core_files` 表内。这样边缘节点只需拉取单个 `latest.db.zst` 文件即可完整拼装全部开场。

---

## 五、SQLite `mem.db` 完整建表 Schema（v1）

一次性建齐全部表、不可变触发器与 `trigram` 全文索引（未启用的选型对应表自然保持空表，升档零迁移）：

```sql
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA foreign_keys = ON;

-- 0. 元数据与 core 文件镜像表（供单文件 snapshot.db 自包含分发）
CREATE TABLE IF NOT EXISTS meta (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS core_files (
  name       TEXT PRIMARY KEY CHECK (name IN ('root.md', 'self.md', 'counterpart.md', 'guardrails.md')),
  content    TEXT NOT NULL,
  sha256     TEXT NOT NULL,
  updated_at INTEGER NOT NULL
) WITHOUT ROWID;

-- 1. 外部原片源增量扫描水位表（兼容 h8c archive/local 及其他导入源）
CREATE TABLE IF NOT EXISTS source_watermarks (
  source_id  TEXT PRIMARY KEY,
  epoch      TEXT NOT NULL DEFAULT '',
  last_rev   INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;

-- 2. 跨场域槽位规则、刻意保留封条与私人词典表（原地单句替换 + 时间戳防倒灌）
CREATE TABLE IF NOT EXISTS slot_rules (
  slot_key           TEXT PRIMARY KEY,
  category           TEXT NOT NULL CHECK (category IN ('redline', 'intentional', 'env', 'lexicon', 'preference')),
  scope_filter       TEXT NOT NULL DEFAULT '*',
  statement          TEXT NOT NULL CHECK (length(statement) <= 140),
  premise            TEXT NOT NULL DEFAULT '' CHECK (length(premise) <= 90),
  previous_statement TEXT DEFAULT NULL,
  never_expire       INTEGER NOT NULL DEFAULT 1 CHECK (never_expire IN (0, 1)),
  anchor             TEXT NOT NULL,
  updated_at         INTEGER NOT NULL,
  active             INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1))
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_slot_rules_active ON slot_rules(active, scope_filter, category)
  WHERE active = 1;

-- 3. 多级折叠主干表（L0 日 -> L1 周 -> L2 月，兼容客观与第一人称双口吻）
CREATE TABLE IF NOT EXISTS trunk_nodes (
  id               TEXT PRIMARY KEY,
  level            INTEGER NOT NULL CHECK (level IN (0, 1, 2)),
  kind             TEXT NOT NULL CHECK (kind IN ('entry', 'fold', 'wake', 'correction')),
  voice            TEXT NOT NULL CHECK (voice IN ('first_person', 'objective')),
  day_local        TEXT NOT NULL,
  occurred_at      INTEGER NOT NULL,
  covers_from      TEXT NOT NULL,
  covers_to        TEXT NOT NULL,
  summary_text     TEXT NOT NULL CHECK (
    (level = 0 AND length(summary_text) <= 140) OR
    (level = 1 AND length(summary_text) <= 260) OR
    (level = 2 AND length(summary_text) <= 350)
  ),
  surprise_score   REAL NOT NULL DEFAULT 0.0,
  anchors_json     TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1),
  covered_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(covered_ids_json)),
  pinned           INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
  folded_into      TEXT DEFAULT NULL,
  superseded_by    TEXT DEFAULT NULL,
  author_model     TEXT NOT NULL,
  created_at       INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_trunk_active ON trunk_nodes(level, day_local DESC, occurred_at DESC)
  WHERE folded_into IS NULL AND superseded_by IS NULL;
CREATE INDEX IF NOT EXISTS idx_trunk_pinned ON trunk_nodes(pinned, occurred_at DESC)
  WHERE pinned = 1 AND superseded_by IS NULL;

-- 4. 封口事件便签表（五要素 + 四态标签，封口后正文不可变）
CREATE TABLE IF NOT EXISTS event_notes (
  id              TEXT PRIMARY KEY,
  occurred_at     INTEGER NOT NULL,
  day_local       TEXT NOT NULL,
  sealed_at       INTEGER NOT NULL,
  scope           TEXT NOT NULL,
  kind            TEXT NOT NULL CHECK (kind IN ('decision', 'pitfall', 'exploration', 'milestone')),
  status_tag      TEXT NOT NULL CHECK (status_tag IN (
    'decided',
    'proposed_unconfirmed',
    'abandoned_dead_end',
    'paused_by_context'
  )),
  title           TEXT NOT NULL CHECK (length(title) <= 60),
  decision        TEXT NOT NULL CHECK (length(decision) <= 180),
  tech_why        TEXT NOT NULL DEFAULT '' CHECK (length(tech_why) <= 180),
  human_quote     TEXT NOT NULL DEFAULT '' CHECK (length(human_quote) <= 90),
  premise         TEXT NOT NULL DEFAULT '' CHECK (length(premise) <= 100),
  pain_summary    TEXT NOT NULL DEFAULT '' CHECK (length(pain_summary) <= 120),
  search_gloss    TEXT NOT NULL DEFAULT '' CHECK (length(search_gloss) <= 240),
  learned_aliases TEXT NOT NULL DEFAULT '' CHECK (length(learned_aliases) <= 240),
  surprise_score  REAL NOT NULL DEFAULT 0.0,
  anchors_json    TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1),
  retracted       INTEGER NOT NULL DEFAULT 0 CHECK (retracted IN (0, 1))
);
CREATE INDEX IF NOT EXISTS idx_notes_scope_time ON event_notes(scope, occurred_at DESC) WHERE retracted = 0;
CREATE INDEX IF NOT EXISTS idx_notes_time ON event_notes(occurred_at DESC) WHERE retracted = 0;

CREATE VIRTUAL TABLE IF NOT EXISTS notes_fts USING fts5(
  title, decision, tech_why, human_quote, premise, pain_summary, search_gloss, learned_aliases,
  content='event_notes', content_rowid='rowid',
  tokenize='trigram case_sensitive 0'
);

CREATE TRIGGER IF NOT EXISTS notes_fts_ai AFTER INSERT ON event_notes BEGIN
  INSERT INTO notes_fts(rowid, title, decision, tech_why, human_quote, premise, pain_summary, search_gloss, learned_aliases)
  VALUES (new.rowid, new.title, new.decision, new.tech_why, new.human_quote, new.premise, new.pain_summary, new.search_gloss, new.learned_aliases);
END;

CREATE TRIGGER IF NOT EXISTS notes_fts_ad AFTER DELETE ON event_notes BEGIN
  INSERT INTO notes_fts(notes_fts, rowid, title, decision, tech_why, human_quote, premise, pain_summary, search_gloss, learned_aliases)
  VALUES ('delete', old.rowid, old.title, old.decision, old.tech_why, old.human_quote, old.premise, old.pain_summary, old.search_gloss, old.learned_aliases);
END;

CREATE TRIGGER IF NOT EXISTS notes_fts_au AFTER UPDATE OF learned_aliases, retracted ON event_notes BEGIN
  INSERT INTO notes_fts(notes_fts, rowid, title, decision, tech_why, human_quote, premise, pain_summary, search_gloss, learned_aliases)
  VALUES ('delete', old.rowid, old.title, old.decision, old.tech_why, old.human_quote, old.premise, old.pain_summary, old.search_gloss, old.learned_aliases);
  INSERT INTO notes_fts(rowid, title, decision, tech_why, human_quote, premise, pain_summary, search_gloss, learned_aliases)
  SELECT new.rowid, new.title, new.decision, new.tech_why, new.human_quote, new.premise, new.pain_summary, new.search_gloss, new.learned_aliases
  WHERE new.retracted = 0;
END;

CREATE TRIGGER IF NOT EXISTS event_notes_immutable BEFORE UPDATE ON event_notes
WHEN old.title <> new.title OR old.decision <> new.decision OR old.tech_why <> new.tech_why
  OR old.human_quote <> new.human_quote OR old.premise <> new.premise
  OR old.pain_summary <> new.pain_summary OR old.occurred_at <> new.occurred_at
  OR old.status_tag <> new.status_tag OR old.anchors_json <> new.anchors_json
BEGIN
  SELECT RAISE(ABORT, 'sealed event_notes body is immutable; only learned_aliases or retracted may change');
END;

-- 5. 心核微改审计表、幂等记录表与防诈尸墓碑表
CREATE TABLE IF NOT EXISTS core_diffs (
  id                    INTEGER PRIMARY KEY AUTOINCREMENT,
  target_file           TEXT NOT NULL CHECK (target_file IN ('self.md', 'counterpart.md', 'guardrails.md')),
  changed_lines         INTEGER NOT NULL,
  unified_diff          TEXT NOT NULL,
  evidence_anchors_json TEXT NOT NULL CHECK (json_valid(evidence_anchors_json)),
  author_model          TEXT NOT NULL,
  created_at            INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS processed_ops (
  op_id        TEXT PRIMARY KEY,
  kind         TEXT NOT NULL,
  processed_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS tombstones (
  source_anchor TEXT PRIMARY KEY,
  reason        TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL
) WITHOUT ROWID;

-- 6. 直觉印记表（机制键绑定，读取时按半衰期实时算术衰减）
CREATE TABLE IF NOT EXISTS marks (
  trigger_key      TEXT PRIMARY KEY,
  match_tokens     TEXT NOT NULL,
  valence          REAL NOT NULL CHECK (valence >= -1.0 AND valence <= 1.0),
  hit_count        INTEGER NOT NULL DEFAULT 1,
  half_life_days   REAL NOT NULL DEFAULT 45.0,
  lesson           TEXT NOT NULL CHECK (length(lesson) <= 90),
  is_self_friction INTEGER NOT NULL DEFAULT 0 CHECK (is_self_friction IN (0, 1)),
  last_hit_at      INTEGER NOT NULL,
  anchors_json     TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1)
) WITHOUT ROWID;

-- 7. 可证伪挂念表、唤醒压力状态表与非打扰收件箱表
CREATE TABLE IF NOT EXISTS threads (
  id              TEXT PRIMARY KEY,
  status          TEXT NOT NULL CHECK (status IN ('open', 'confirmed', 'falsified', 'dormant')),
  curiosity       TEXT NOT NULL CHECK (length(curiosity) <= 90),
  expectation     TEXT NOT NULL CHECK (length(expectation) <= 90),
  falsify_if      TEXT NOT NULL CHECK (length(falsify_if) <= 90),
  heat            REAL NOT NULL DEFAULT 0.6 CHECK (heat >= 0.0 AND heat <= 1.0),
  opened_at       INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  resolved_at     INTEGER DEFAULT NULL,
  resolution_note TEXT NOT NULL DEFAULT '' CHECK (length(resolution_note) <= 120),
  anchors_json    TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1)
);
CREATE INDEX IF NOT EXISTS idx_threads_status ON threads(status, heat DESC, updated_at DESC);

CREATE TABLE IF NOT EXISTS wake_state (
  id                        INTEGER PRIMARY KEY CHECK (id = 1),
  threshold                 REAL NOT NULL DEFAULT 1.8,
  consecutive_empty_wakes   INTEGER NOT NULL DEFAULT 0,
  consecutive_ignored_tells INTEGER NOT NULL DEFAULT 0,
  last_wake_at              INTEGER NOT NULL DEFAULT 0,
  last_human_at             INTEGER NOT NULL DEFAULT 0,
  world_score               REAL NOT NULL DEFAULT 0.0,
  counterpart_ack_score     REAL NOT NULL DEFAULT 0.0,
  self_resolve_score        REAL NOT NULL DEFAULT 0.0
);
INSERT OR IGNORE INTO wake_state(id) VALUES (1);

CREATE TABLE IF NOT EXISTS inbox_notes (
  id           TEXT PRIMARY KEY,
  kind         TEXT NOT NULL CHECK (kind IN ('tell', 'body_proposal')),
  text         TEXT NOT NULL CHECK (length(text) <= 150),
  anchors_json TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1),
  status       TEXT NOT NULL DEFAULT 'unread' CHECK (status IN ('unread', 'shown', 'acked', 'ignored')),
  created_at   INTEGER NOT NULL,
  shown_at     INTEGER DEFAULT NULL
);
```
