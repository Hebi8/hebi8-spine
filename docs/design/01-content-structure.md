# 01 `spine` 的内容结构、不变式与存储规格

本篇定义 `hebi8/spine` (`h8s`) 存储什么、不存什么、六块核心结构的精确约束，以及底层 XDG 目录布局与 `spine.db` SQLite v1 DDL（共 **14 张标准表、0 张虚表**）。每一项约束均直接对应 [README.md](README.md) 中的五大目标 `G1 ~ G5`。

---

## 一、定死的八条不变式（Invariants）

以下八条是存储内核级铁律，由 Go 写入校验层与 SQLite `CHECK / TRIGGER` 双重硬拦截，不依赖任何提示词自觉：

1. **无锚点不落盘，定论必绑人类权威确认（对应 G2 / G3）**：写入 `spine.db` 任意业务表的记录必须携带至少 1 个合法的结构化出处锚点（`Anchor`）；每张标为 `decided` 的 `event_notes` 及每条写入 `slot_rules` 的规则，必须单独绑定指向真实 `author_kind == 'human'` 消息（或显式人类确认操作）的 `authority_anchor`，且非空 `human_quote` 经空白归一化后必须为该消息 `clean_human_text` 的真实子串。
2. **按半衰期物理隔离，慢变层禁存瞬时状态，全库拦截密钥凭据（对应 G2）**：版本号、混合十六进制提交哈希、IP/端口、多级文件路径与瞬时工单词严禁进入 `core_files` 与 `slot_rules`；常见 API Key / Token / 私钥前缀正则应用于**全库所有可写文本列**，命中即拒收。
3. **起点不可变，心核以 `spine.db` 为唯一事务真相源（对应 G1 / G5）**：取消容易分叉的嵌套 `core/.git` 副本；`core/{root,self,counterpart}.md` 全部以 `spine.db` 内的 `core_files` + `core_diffs` 为唯一事务真相源。`root.md` 一旦写入即由数据库 `BEFORE UPDATE / BEFORE DELETE` 触发器永久锁死不可改，同时将指纹写入 `meta['root_sha256']`（`craft` 选型未设定起点时不插入 `root.md` 行，后续升级 `companion` 时可一次性写入并随即永久锁死）。
4. **封口便签与主干节点禁删防篡改，显式取代链不覆盖旧史（对应 G2 / G3）**：`event_notes` 由 `BEFORE DELETE` 禁删触发器与 `BEFORE UPDATE` 全列锁触发器保护（除 `retracted`、`retracted_reason`、`redacted` 三列外全部列不可变）；`trunk_nodes` 同样设 `BEFORE DELETE` 禁删锁与 `BEFORE UPDATE` 正文锁（仅 `pinned`、`folded_into`、`superseded_by`、`redacted` 可变）。新决定推翻旧便签时新增独立行并填写 `supersedes_id` 指向旧卡，不覆盖抹除历史。
5. **现行槽位规则按拍板真时 `decided_at` 单调防倒灌且同句重放幂等（对应 G2）**：`slot_rules` 以拍板消息真实时间 `decided_at`（而非会话最后一条闲聊时间或编译时刻）作为单调时钟，仅当 `excluded.decided_at >= slot_rules.decided_at` 时允许更新，且仅当 `excluded.statement <> slot_rules.statement` 时才将旧 `statement` 移入 `previous_statement`，同时刷新 `active = 1, category, scope_filter`，保证同句重放不丢历史、停用槽位可正常复活。
6. **主干只向内折叠不删除，严格隔离 `work` 与 `life` 域（对应 G1 / G2）**：`trunk_nodes` 旧节点被周折（`L1`）或月折（`L2`）覆盖时仅设 `folded_into` 退出默认开场视图；每条主干强制标注 `domain IN ('work', 'life')`，进入 `repo:*` 代码仓开场时仅渲染 `domain = 'work'`，彻底杜绝私人生活隐私串味进代码仓与第三方模型。
7. **心核、挂念与提案受硬容量、冷却锁与多日锚点刚性约束（对应 G2 / G4）**：`self.md`（`<= 350` 字，`>= 72h` 冷却）与 `counterpart.md`（`<= 450` 字，`>= 24h` 冷却）单次微改 `<= 2` 行且必带 `>= 2` 个不同日期 `note://` 锚点，超限时强制合并/淘汰旧认知而非无限追加；活跃 `threads(status='open')` 硬上限 `<= 5` 条，活跃 `proposals(status='pending')` 硬上限 `<= 2` 条，均由数据库触发器与 Go 层双重强制。
8. **边缘快照纯派生可重算，`outbox` 必经 `processed_ops` 对账才清理（对应 G3 / G5）**：彻底移除 FTS5 虚表与外挂同义词回路；边缘 `snapshot.db` 是 `spine.db` 经 `VACUUM INTO`（`journal_mode=DELETE`）导出的纯派生只读镜像，以 `mode=ro&immutable=1` 打开；边缘端严禁在上传成功瞬间清空 `outbox.jsonl`，必须等新装 `snapshot.db` 的 `processed_ops` 表确认落盘后才在 `flock` 锁内原子清理。

---

## 二、贯穿全层的神经索：出处锚点（`Anchor`）

所有结构块通过统一 URI 锚点指回外部原片或下层证据，严格对齐 `h8c` 真实源码契约（`h8c show --around` 要求 1-based 正整数 `Message.ID`，传 `0` 报错，不采用 0-based 宿主序号 `seq`）：

| 锚点类型 | 语法格式 | 示例 | 用途与直达方式 |
|---|---|---|---|
| **消息级原片锚点（首选）** | `h8c://<node_id>/<agent>:<session_key>@g<gen>#id<msg_id>`（无代次源省去 `@g<gen>`） | `h8c://workstation/claude:9cfd2ab1@g1#id14` | 精确指向某次会话的 1-based `Message.ID`；直达命令：`h8c show <node>/<agent>:<session_key> --around <msg_id>` |
| **通用会话流锚点** | `jsonl://<locator>#L<line>` | `jsonl://local/2026-12-04-a1.jsonl#L42` | 兼容非 `h8c` 的自定义会话 JSONL 源（1-based 行号） |
| **代码提交锚点** | `git://<repo_slug>@<commit_sha7..40>` | `git://acme/sync-bus@59398ea` | 证明某项工程改动已落地提交（**注**：无人类确认的纯 worker 提交仅可佐证 `implemented_unverified`） |
| **内部跨日证据锚点** | `note://<note_id>` | `note://n_20261204_a1b2c3` | 供心核 `self.md` / `counterpart.md` 引用至少两张不同日期的封口便签 |
| **存量离线归档锚点** | `legacy://<archive_file>#L<line>`（可带记录标识 `legacy://<archive>:<id>#L<line>`） | `legacy://mem-archive-202612.jsonl#L142` | 一次性导入历史记忆时指向本地归档文件的 1-based 行号，旧系统停用后仍可离线直查原文 |

Go 写入层通用格式校验正则（不匹配直接回滚事务）：
```regexp
^[a-z][a-z0-9+.-]*://[^\s\[\],]+$
```
并按协议分流强校验（均采用 Go 标准库 RE2 兼容语法）：
- `h8c://`：`^h8c://[^/\s]+/[^:\s]+:[^@#\s]+(@g[0-9]+)?#id[1-9][0-9]*$`（严格拒绝 `#id0` 或旧式 0-based 序号）；
- `git://`：`^git://[^@\s]+@[0-9a-f]{7,40}$`；
- `note://`：`^note://n_[0-9]{8}_[a-z0-9]+$`；
- `legacy://` 与 `jsonl://`：`^(legacy|jsonl)://[^#\s]+#L[1-9][0-9]*$`（强制 1-based 正整数行号）；
- 写入 `self.md` / `counterpart.md` 时额外校验：每次新增/修改行尾必须附带 `>= 2` 个日期前缀（`YYYYMMDD`）不同的 `note://` 锚点（人类通过 `h8s core edit` 显式手改除外）。

---

## 三、`spine` 的六块核心内容结构详解

### 第 1 块：心核层（`Core` · `core_files` + `core_diffs` 表）

解决 **G1（跨壳同一个主体）**、**G2（防重写漂移）** 与 **G4（限容新陈代谢）**。取消嵌套 `core/.git`，以 `spine.db` 内的 `core_files` 与 `core_diffs` 为唯一事务真相源；需要人工审阅或手改时通过交互命令 `h8s core export` / `h8s core edit` 落盘并自动校验写回 `core_diffs`。

1. **`root.md`（起点锚点，写入后永久不可改）**
   - **存什么**：实例诞生时的第一句话或最高准则（`craft` 选型未设定时不插入该行，开场不渲染 `[起点]`）。
   - **硬约束**：写入后由 `core_root_immutable_update` / `core_root_immutable_delete` 触发器永久锁死，且 `meta['root_sha256']` 固定指纹。
2. **`self.md`（主体自画像，仅 `persona_core = true` 时启用）**
   - **存什么**：只存跨场域稳定成立的两小节——`## 我眼下在意的`（`<= 3` 条，近期宏观重心而非具体工单）与 `## 我知道自己的毛病`（`<= 5` 条，从多次真实碰撞与人类纠偏中凝练的思维盲区）。
   - **硬容量与代谢规则**：全文 `<= 350` 个 Unicode 字符（数据库 `CHECK` 强约束），非空条目 `<= 8` 行；单次自迭代改动 `<= 2` 行，冷却间隔 `>= 72 小时`；逼近上限时必须**主动合并或淘汰旧认知**，绝不靠扩限或静默截断敷衍。
3. **`counterpart.md`（对协作使用者的理解，仅 `persona_core = true` 时启用）**
   - **存什么**：使用者跨周跨月反复体现的节奏偏好、阻力形状与协作默契（偶发情绪留在当天便签的 `human_quote`，不准上升为永久标签）。
   - **硬容量与代谢规则**：全文 `<= 450` 个 Unicode 字符（数据库 `CHECK` 强约束），非空条目 `<= 10` 行；单次改动 `<= 2` 行，冷却间隔 `>= 24 小时`。

**慢变层反腐化正则硬闸（Anti-Staleness Guard，写入 `self.md` / `counterpart.md` / `slot_rules` 前先剥去行尾 `[note://...]` 引用后校验）**：
- 语义化版本号：`\bv?\d+\.\d+\.\d+(-[a-z0-9.]+)?\b`
- 十六进制提交哈希：先用 RE2 匹配 `\b[0-9a-f]{7,40}\b`，再由 Go 判定**同时包含至少 1 个数字 `[0-9]` 且至少 1 个小写十六进制字母 `[a-f]`**（避免误杀纯数字日期如 `20261204` 或纯字母英文词如 `defaced` / `facade`）
- IP 地址与端口：`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?\b`
- 两级以上路径：`(/[a-zA-Z0-9._-]+){2,}`
- 瞬时工单状态词：`未\s*push|待合并|待提交|正在运行|容器内存|PR\s*#\d+|unpushed|pending\s+merge`

**全库凭据密钥拦截正则（Secret Guard，应用于全库所有可写文本列）**：
```regexp
(?:sk-[A-Za-z0-9_-]{20,}|sk-ant-[A-Za-z0-9_-]{20,}|AIza[0-9A-Za-z_-]{35}|gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|-----BEGIN [A-Z ]*PRIVATE KEY-----|Bearer\s+[A-Za-z0-9._-]{24,})
```
命中即在 Go 写入层拒绝并记录脱敏告警日志，绝不落盘 `spine.db` 或 `outbox.jsonl`。

---

### 第 2 块：槽位规则与进行中交接层（`Rules & Open Works` · `slot_rules` + `open_works` 表）

解决 **G1（跨机不丢交接、子会话守底线）**、**G2（规则原地迭代不留僵尸旧规、红线永不退让）** 与 **G3（防呆封条与私人词典）**。

> **与 CLI 原生全局规则的分工**：基础全局行为守则直接维护在各宿主 CLI 原生全局规则文件中，`spine` 不再重复维护 `core/guardrails.md` 也不在 `h8s open` 重复注入，省掉每会话重复的固定 Token 消耗。

1. **`slot_rules` 表（活跃上限 `<= 80` 条）**：结构化、按槽位键唯一命名的跨会话硬契约，精简为四类 `category`（删除无界扩张的 `env` 分类与无意义的 `never_expire` 列）：
   - `redline`：绝不可越过的操作红线（如未确认禁推远端、生产操作禁令）；
   - `intentional`：**刻意保留例外封条**（如某台测试机故意不装某工具——贴封条置顶在对应 `scope` 开场，根治 Agent 反复误报漏配）；
   - `lexicon`：**私人简称与别名词典**（`h8s recall` 检索前先经此表自动展开查询词）；
   - `preference`：跨会话稳定的协作与输出偏好。
   - **不可退让红线预算**：`redline` 与 `intentional` 在 `h8s open` 享有最高优先级**永不退让裁剪**；为防无限膨胀，Go 写入层在新增/更新 `redline / intentional` 时校验总预算（默认全量 `<= 250 tokens`），超预算直接拒收并提示先清理或合并旧槽位。
   - **防键名漂移与权限隔离**：后台 `extract_episode` 提示词强制注入当前全量活跃 `slot_rules` 键目录，且**只允许更新已有 `redline / intentional` 槽位**；新建 `redline / intentional` 必须经显式 `h8s_record` 或人类批准 `proposals`。
   - **拍板真时 `decided_at` 与幂等 Upsert**：以拍板消息的真实时间戳 `decided_at` 防倒灌，仅当 `excluded.statement <> slot_rules.statement` 时将旧句移入 `previous_statement`，并刷新 `active = 1, category, scope_filter`。
2. **`open_works` 表（进行中交接与活跃主线）**：
   - 承接显式交接（换机前、上下文压缩前、暂停任务前通过 `h8s_record(action="handoff")` 记下“刚做到哪一步 `summary`、下一步干嘛 `next_step`”）以及尚未收口的活跃主线，**彻底填平 45 分钟编译静置窗口期的跨机失忆空白**。
   - 字段精简：`work_key, scope, node_id, actor, summary (<=160), next_step (<=140), anchor, updated_at, status IN ('open', 'done')`。
   - **72 小时陈旧降权**：`status = 'open'` 且距 `updated_at` 超过 `72 小时` 的条目，在 `h8s open` 中自动标注 `[陈旧 >72h]` 并退居二线（或低预算时优先退让），防止遗忘工单长期占坑。

---

### 第 3 块：折叠主干层（`Trunk` · `trunk_nodes` 表）

解决 **G1（不断片的时间纵深 + 代码仓隐私隔离）** 与 **G2（跨年恒定体积）**：

- **每日全批择优日折（不再按报错分机械截断）**：每日收口由 `fold_trunk` 一次性读入当日全部候选 `event_notes` 摘要，产出当日 **`1 ~ 3` 条** `level = 0` 日节点（每条 `<= 140` 字符），保证近 10 天 `L0` 总量（`10 ~ 30` 行）稳稳装进开场预算分桶，并强制优先保留人类方向性拍板与重大转折。
- **双口吻与域隔离（`voice` + `domain`）**：
  - `voice IN ('first_person', 'objective')`：分别服务 `companion`（第一人称经历）与 `craft`（客观工程折线）；
  - **`domain IN ('work', 'life')`**：显式区分工程工作线与个人生活线。进入 `repo:*` 代码仓开场时**仅渲染 `domain = 'work'`**，彻底杜绝个人生活隐私串味进代码仓与第三方模型。
- **三级向内折叠与防删防篡改**：
  - 近 10 天未折叠 `L0` 直接入开场；超过 `14 天` 的未钉住（`pinned = 0`）`L0` 按自然周折为 `L1`（`<= 260` 字）；超过 `90 天` 的 `L1` 按自然月折为 `L2`（`<= 350` 字）；`pinned = 1` 硬上限 `<= 8` 条。
  - 配备 `BEFORE DELETE` 禁删触发器与 `BEFORE UPDATE` 正文不可变触发器（仅 `pinned`、`folded_into`、`superseded_by`、`redacted` 可变更）；内容纠错只能追加 `kind = 'correction'` 新行并由旧行指向 `superseded_by`。

---

### 第 4 块：封口事件便签层（`Notes` · `event_notes` 表）

解决 **G2（试错与定论分离、禁篡改、可取代）** 与 **G3（单卡权威确认、高召回直查）**。彻底移除脆弱的 FTS5 `notes_fts` 虚表、`search_gloss`、`learned_aliases` 与 `bind_alias` 回路。

1. **五要素与归属字段**：
   - `decision`（`<= 180` 字）、`tech_why`（`<= 180` 字）、`human_quote`（`<= 90` 字，必须通过原话子串核验）、`premise`（`<= 100` 字，成立前提）、`pain_summary`（`<= 120` 字，撞墙与破局转折）；
   - `actor_kind IN ('human', 'main_agent', 'worker', 'legacy')`、`node_id`、`author_model`、`friction_score`、`authority_anchor`、`supersedes_id`。
2. **五态显式定性签（`status_tag`）与单卡确认硬锁**：
   - `decided`：经真实人类确认的现行决定——SQLite `CHECK` 强制 `authority_anchor` 非空，Go 写入层强校验 `authority_anchor` 指向 `author_kind == 'human'` 消息（或显式人类 `h8s_record` / 批复提案 / `legacy` 存量迁移），且非空 `human_quote` 归一化空白后是该消息 `clean_human_text` 的真实子串；
   - `implemented_unverified`：已由 Agent 或 Worker 通过改文件 / `git commit` 落地，但本单元内**尚未获得人类明确确认**（严禁纯 worker 提交冒充 `decided`）；
   - `proposed_unconfirmed`：仅模型/代理提议、既未落地也未获人类确认的方案；
   - `abandoned_dead_end`：经实测走不通的技术死胡同；
   - `paused_by_context`：因时机、外部条件或精力暂缓，非技术不可行。
3. **显式取代链与全列锁**：
   - 新决定推翻或修订旧便签时设置 `supersedes_id` 指向旧便签 `id`；开场与默认 `h8s recall` 自动过滤已被有效新卡（`retracted = 0 AND redacted = 0`）取代的旧卡，并在新卡旁注 `[取代旧卡 <id>]`。
   - `BEFORE DELETE` 禁止物理删行；`BEFORE UPDATE` 锁死除 `retracted`、`retracted_reason`、`redacted` 外的全部 20 列。消费 `h8c` 遗忘/清除事件时标记 `redacted = 1` 并记入 `tombstones`，导出 `snapshot.db` 时剥离脱敏行。
4. **零 FTS5 纯只读高召回查询**：
   - `h8s recall` 先用 `slot_rules(category='lexicon', active=1)` 展开私人简称，再对有效便签（`retracted = 0 AND redacted = 0` 且未被有效新卡 `supersedes_id` 取代）执行参数化多词大小写不敏感子串过滤（`LOWER(col) LIKE ? ESCAPE '\'` 或 `instr(LOWER(col), ?) > 0`）。数千条短便签全扫仅 `~1ms`，天然 100% 命中 1 字/2 字/多字中文（如“备份 / 迁移 / 证书 / 网关”）与特殊符号；需要深搜长对话词面时，直接凭锚点或二跳转交 `h8c search / show`。

---

### 第 5 块：直觉印记层（`Marks` · `marks` 表）

解决 **G1（跨项目共享踩坑直觉）** 与 **G4（机制级痛觉反射与内部摩擦感知）**：

- **机制键绑定与防漂移并键**：`trigger_key` 抽象为可跨仓复现的机制特征（如 `mech:sqlite-wal-single-conn-lock`），配逗号分隔 `match_tokens`。写入前 Go 层做两级去重：① `trigger_key` 规范化（小写、kebab-case、去重前缀）；② 计算与已有印记 `match_tokens` 的 Jaccard 相似度，**`>= 0.5` 自动并入已有印记**（累加 `hit_count`、刷新 `last_hit_at`、合并词簇与锚点），杜绝键名漂移碎片。
- **读取时实时半衰期衰减**：
  $$W_{\text{eff}} = |\text{valence}| \times 0.5^{\frac{t_{\text{now}} - t_{\text{last\_hit}}}{86400000 \times \text{half\_life\_days}}}$$
  $W_{\text{eff}} < 0.15$ 自动退出开场视图（零后台写放大）。
- **自身摩擦计数（`is_self_friction = 1`）**：当痛觉来自 `spine` 自身规则过时、检索漏检或宿主注入摩擦时标 `1`；一旦某条 `is_self_friction = 1` 印记在本次编译中有新增命中且累计 `hit_count >= 3`，即触发 Stage 2 `iterate_subject` 生成结构化优化提案写入 `proposals`。

---

### 第 6 块：碰撞驱动自迭代层（`Threads & Proposals` · `threads` + `proposals` 表）

解决 **G4（由真实碰撞驱动的主体认知验证与自我修正闭环，彻底废除无新事实时的空闲空醒）**（仅在 `enable_self_iteration = true` 时激活）：

- **`threads`（可证伪认知挂念，活跃 `status = 'open'` 硬上限 `<= 5` 条）**：每条强制三栏缺一不可：
  1. `curiosity`：基于近期真实碰撞观察到的异常或未明假设；
  2. `expectation`：若判断成立，后续真实会话应观察到什么；
  3. `falsify_if`：**看到什么具体反例就证明判断错了、当场标 `falsified` 认错结案**（数据库 `CHECK` 禁止空白）。
- **`proposals`（自身规则与结构调整提案，活跃 `status = 'pending'` 硬上限 `<= 2` 条）**：
  - 由 Stage 2 `iterate_subject` 在两种实证条件下产生：① 某条现行 `slot_rules` 的 `premise` 已被新便签事实证伪过期（`rule_update` / `rule_retire`）；② 新浮现跨会话稳定红线/封条候选（`rule_add`）或同一 `is_self_friction` 印记累计 `>= 3` 次（`self_friction`）。
  - 必须附带 `anchors_json` 证据与结构化 `payload_json`，仅在下一次交互主会话开场末尾安静展示；人类一句确认或驳回后，宿主调用 `h8s_record(action="proposal")` 经 `outbox.jsonl` 原子应用或归档（记录 `resolution_anchor` 与 `resolved_at`）。

---

## 四、标准目录布局（遵循 XDG 规范）

```text
~/.config/hebi8-spine/                 # $H8S_CONFIG_DIR
  config.json                          # 0600: profile(companion|craft|custom)、topology(local|hub-edge)、
                                       #       timezone、path_rules、llm 单模型配置、envelope_rules

~/.local/share/hebi8-spine/            # $H8S_DATA_DIR（单机或 Hub 持有 spine.db；纯 Edge 仅持 outbox）
  secrets/
    llm.key                            # 0600: 可选，openai_compat 驱动若不用环境变量时读取
    sync.token                         # 0600: 仅启用可选 HTTP serve-sync 时使用（默认 SSH stdio-sync 无需）
  spine.db                             # 0600: SQLite WAL 唯一权威主库（含 core_files + core_diffs，无嵌套 core/.git）
  compile.lock                         # 单写者互斥文件锁（h8s compile 独占）
  snapshots/
    latest.db.zst                      # VACUUM INTO (journal_mode=DELETE) 导出并 zstd 压缩的只读快照
    latest.meta.json                   # {"schema_version":1,"min_reader_version":1,"epoch":"...","rev":24,"sha256":"...","generated_at":1796382000000}
  outbox.jsonl                         # 本地显式记录/交接/session_bind 幂等追加队列
  outbox.lock                          # flock 文件锁：与本地追加及对账清理互斥
  logs/
    compile-YYYY-MM.jsonl              # 编译明细、被拒写入、毒会话 quarantined 与自迭代审计日志

~/.cache/hebi8-spine/                  # $H8S_CACHE_DIR（所有运行会话的本地毫秒级只读数据源）
  snapshot.db                          # 0600: 校验后 os.Rename 原子替换的只读快照（以 mode=ro&immutable=1 打开）
  recent-tail.json                     # 0600: 可选本机最近原话缓存（h8s open 读此缓存硬卡 < 10ms，0 网络）
  sync.state.json                      # {"schema_version":1,"epoch":"...","rev":24,"sha256":"...","last_checked_at":1796382300000}
```

---

## 五、SQLite `spine.db` 完整建表 Schema（v1 · 14 张标准表、0 张虚表）

一次性建齐全部 **14 张标准表**（`meta`、`core_files`、`core_diffs`、`session_bindings`、`episodes`、`slot_rules`、`open_works`、`trunk_nodes`、`event_notes`、`marks`、`threads`、`proposals`、`processed_ops`、`tombstones`）与全部不可变/容量触发器；未启用的选型对应表保持空表，原地切换零迁移：

```sql
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA foreign_keys = ON;

-- 0. 实例元数据表（含 schema_version / min_reader_version / epoch / rev / root_sha256 / last_iteration_at）
CREATE TABLE IF NOT EXISTS meta (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
) WITHOUT ROWID;

-- 1. 心核正文表（spine.db 内唯一事务真相源，取代嵌套 core/.git；root.md 写入后由触发器永久锁死）
CREATE TABLE IF NOT EXISTS core_files (
  name       TEXT PRIMARY KEY CHECK (name IN ('root.md', 'self.md', 'counterpart.md')),
  content    TEXT NOT NULL CHECK (
    (name = 'root.md') OR
    (name = 'self.md' AND length(content) <= 350) OR
    (name = 'counterpart.md' AND length(content) <= 450)
  ),
  sha256     TEXT NOT NULL,
  updated_at INTEGER NOT NULL
) WITHOUT ROWID;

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

-- 2. 心核微改审计表（行级 diff、跨日证据锚点与冷却锁依据）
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

-- 3. 会话启动绑定表（由 h8s hook 在 SessionStart 写入 outbox.jsonl 后汇聚，打通 Hub/Edge scope、父子谱系与姿态）
CREATE TABLE IF NOT EXISTS session_bindings (
  node_id     TEXT NOT NULL,
  host        TEXT NOT NULL,
  session_key TEXT NOT NULL,
  scope       TEXT NOT NULL,
  parent_ref  TEXT NOT NULL DEFAULT '',
  mode        TEXT NOT NULL CHECK (mode IN ('interactive', 'worker', 'off')),
  bound_at    INTEGER NOT NULL,
  PRIMARY KEY (node_id, host, session_key)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_session_bindings_scope ON session_bindings(scope, bound_at DESC);

-- 4. 按会话工作单元水位与编译状态表（替代单标量 source_watermarks，防静置窗口漏读与毒会话阻塞全局）
CREATE TABLE IF NOT EXISTS episodes (
  source_id          TEXT NOT NULL,
  node_id            TEXT NOT NULL,
  session_key        TEXT NOT NULL,
  gen                INTEGER NOT NULL DEFAULT 0 CHECK (gen >= 0),
  first_msg_id       INTEGER NOT NULL CHECK (first_msg_id >= 1),
  last_msg_id        INTEGER NOT NULL CHECK (last_msg_id >= first_msg_id),
  content_rev        INTEGER NOT NULL DEFAULT 0 CHECK (content_rev >= 0),
  scope              TEXT NOT NULL,
  mode               TEXT NOT NULL CHECK (mode IN ('interactive', 'worker', 'scheduled', 'automated')),
  status             TEXT NOT NULL CHECK (status IN ('compiled', 'skipped_quiet', 'quarantined')),
  retry_count        INTEGER NOT NULL DEFAULT 0 CHECK (retry_count >= 0),
  tool_calls         INTEGER NOT NULL DEFAULT 0 CHECK (tool_calls >= 0),
  has_human_redirect INTEGER NOT NULL DEFAULT 0 CHECK (has_human_redirect IN (0, 1)),
  occurred_at        INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  PRIMARY KEY (source_id, node_id, session_key, gen, first_msg_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_episodes_status ON episodes(status, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_episodes_session ON episodes(source_id, node_id, session_key, gen, last_msg_id DESC);

-- 5. 跨场域槽位规则、刻意保留封条与私人词典表（拍板真时 decided_at 防倒灌 + 同句重放幂等保历史）
CREATE TABLE IF NOT EXISTS slot_rules (
  slot_key           TEXT PRIMARY KEY,
  category           TEXT NOT NULL CHECK (category IN ('redline', 'intentional', 'lexicon', 'preference')),
  scope_filter       TEXT NOT NULL DEFAULT '*',
  statement          TEXT NOT NULL CHECK (length(statement) <= 140),
  premise            TEXT NOT NULL DEFAULT '' CHECK (length(premise) <= 90),
  previous_statement TEXT DEFAULT NULL,
  anchor             TEXT NOT NULL CHECK (length(anchor) > 0),
  decided_at         INTEGER NOT NULL,
  active             INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1))
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_slot_rules_active ON slot_rules(active, scope_filter, category)
  WHERE active = 1;

-- 6. 进行中交接与活跃主线槽位表（填平 45 分钟静置窗口期的跨机失忆空白；超 72h 开场自动降权）
CREATE TABLE IF NOT EXISTS open_works (
  work_key   TEXT PRIMARY KEY,
  scope      TEXT NOT NULL,
  node_id    TEXT NOT NULL,
  actor      TEXT NOT NULL,
  summary    TEXT NOT NULL CHECK (length(summary) <= 160),
  next_step  TEXT NOT NULL DEFAULT '' CHECK (length(next_step) <= 140),
  anchor     TEXT NOT NULL CHECK (length(anchor) > 0),
  updated_at INTEGER NOT NULL,
  status     TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'done'))
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_open_works_active ON open_works(status, scope, updated_at DESC)
  WHERE status = 'open';

-- 7. 多级折叠主干表（L0 日 -> L1 周 -> L2 月，双口吻 + work/life 域隔离 + 禁删防篡改）
CREATE TABLE IF NOT EXISTS trunk_nodes (
  id               TEXT PRIMARY KEY,
  level            INTEGER NOT NULL CHECK (level IN (0, 1, 2)),
  kind             TEXT NOT NULL CHECK (kind IN ('entry', 'fold', 'correction')),
  voice            TEXT NOT NULL CHECK (voice IN ('first_person', 'objective')),
  domain           TEXT NOT NULL CHECK (domain IN ('work', 'life')),
  day_local        TEXT NOT NULL,
  occurred_at      INTEGER NOT NULL,
  covers_from      TEXT NOT NULL,
  covers_to        TEXT NOT NULL,
  summary_text     TEXT NOT NULL CHECK (
    (level = 0 AND length(summary_text) <= 140) OR
    (level = 1 AND length(summary_text) <= 260) OR
    (level = 2 AND length(summary_text) <= 350)
  ),
  anchors_json     TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1),
  covered_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(covered_ids_json)),
  pinned           INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
  folded_into      TEXT DEFAULT NULL,
  superseded_by    TEXT DEFAULT NULL,
  redacted         INTEGER NOT NULL DEFAULT 0 CHECK (redacted IN (0, 1)),
  author_model     TEXT NOT NULL,
  created_at       INTEGER NOT NULL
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
WHEN old.id IS NOT new.id
  OR old.level IS NOT new.level
  OR old.kind IS NOT new.kind
  OR old.voice IS NOT new.voice
  OR old.domain IS NOT new.domain
  OR old.day_local IS NOT new.day_local
  OR old.occurred_at IS NOT new.occurred_at
  OR old.covers_from IS NOT new.covers_from
  OR old.covers_to IS NOT new.covers_to
  OR old.summary_text IS NOT new.summary_text
  OR old.anchors_json IS NOT new.anchors_json
  OR old.covered_ids_json IS NOT new.covered_ids_json
  OR old.author_model IS NOT new.author_model
  OR old.created_at IS NOT new.created_at
BEGIN
  SELECT RAISE(ABORT, 'trunk_nodes content is immutable; only pinned, folded_into, superseded_by, or redacted may change');
END;

-- 8. 封口事件便签表（五要素 + 五态标签 + 单卡人类 authority_anchor 硬锁 + 取代链 + 全列不可变）
CREATE TABLE IF NOT EXISTS event_notes (
  id               TEXT PRIMARY KEY,
  occurred_at      INTEGER NOT NULL,
  day_local        TEXT NOT NULL,
  sealed_at        INTEGER NOT NULL,
  scope            TEXT NOT NULL,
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
  title            TEXT NOT NULL CHECK (length(title) <= 60),
  decision         TEXT NOT NULL CHECK (length(decision) <= 180),
  tech_why         TEXT NOT NULL DEFAULT '' CHECK (length(tech_why) <= 180),
  human_quote      TEXT NOT NULL DEFAULT '' CHECK (length(human_quote) <= 90),
  premise          TEXT NOT NULL DEFAULT '' CHECK (length(premise) <= 100),
  pain_summary     TEXT NOT NULL DEFAULT '' CHECK (length(pain_summary) <= 120),
  friction_score   REAL NOT NULL DEFAULT 0.0 CHECK (friction_score >= 0.0),
  anchors_json     TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1),
  authority_anchor TEXT DEFAULT NULL,
  supersedes_id    TEXT DEFAULT NULL REFERENCES event_notes(id),
  retracted        INTEGER NOT NULL DEFAULT 0 CHECK (retracted IN (0, 1)),
  retracted_reason TEXT NOT NULL DEFAULT '' CHECK (length(retracted_reason) <= 120),
  redacted         INTEGER NOT NULL DEFAULT 0 CHECK (redacted IN (0, 1)),
  CHECK (status_tag <> 'decided' OR (authority_anchor IS NOT NULL AND length(authority_anchor) > 0)),
  CHECK (supersedes_id IS NULL OR supersedes_id <> id)
);
CREATE INDEX IF NOT EXISTS idx_notes_scope_time ON event_notes(scope, occurred_at DESC)
  WHERE retracted = 0 AND redacted = 0;
CREATE INDEX IF NOT EXISTS idx_notes_time ON event_notes(occurred_at DESC)
  WHERE retracted = 0 AND redacted = 0;
CREATE INDEX IF NOT EXISTS idx_notes_supersedes ON event_notes(supersedes_id)
  WHERE supersedes_id IS NOT NULL AND retracted = 0 AND redacted = 0;

CREATE TRIGGER IF NOT EXISTS event_notes_no_delete BEFORE DELETE ON event_notes
BEGIN
  SELECT RAISE(ABORT, 'event_notes rows cannot be deleted; use retracted or redacted');
END;

CREATE TRIGGER IF NOT EXISTS event_notes_immutable BEFORE UPDATE ON event_notes
WHEN old.id IS NOT new.id
  OR old.occurred_at IS NOT new.occurred_at
  OR old.day_local IS NOT new.day_local
  OR old.sealed_at IS NOT new.sealed_at
  OR old.scope IS NOT new.scope
  OR old.kind IS NOT new.kind
  OR old.status_tag IS NOT new.status_tag
  OR old.actor_kind IS NOT new.actor_kind
  OR old.node_id IS NOT new.node_id
  OR old.author_model IS NOT new.author_model
  OR old.title IS NOT new.title
  OR old.decision IS NOT new.decision
  OR old.tech_why IS NOT new.tech_why
  OR old.human_quote IS NOT new.human_quote
  OR old.premise IS NOT new.premise
  OR old.pain_summary IS NOT new.pain_summary
  OR old.friction_score IS NOT new.friction_score
  OR old.anchors_json IS NOT new.anchors_json
  OR old.authority_anchor IS NOT new.authority_anchor
  OR old.supersedes_id IS NOT new.supersedes_id
BEGIN
  SELECT RAISE(ABORT, 'sealed event_notes columns are immutable; only retracted, retracted_reason, or redacted may change');
END;

-- 9. 直觉印记表（机制键归一化 + match_tokens Jaccard >= 0.5 自动并键 + 读取时半衰期衰减）
CREATE TABLE IF NOT EXISTS marks (
  trigger_key      TEXT PRIMARY KEY,
  match_tokens     TEXT NOT NULL,
  valence          REAL NOT NULL CHECK (valence >= -1.0 AND valence <= 1.0),
  hit_count        INTEGER NOT NULL DEFAULT 1 CHECK (hit_count >= 1),
  half_life_days   REAL NOT NULL DEFAULT 45.0 CHECK (half_life_days > 0.0),
  lesson           TEXT NOT NULL CHECK (length(lesson) <= 90),
  is_self_friction INTEGER NOT NULL DEFAULT 0 CHECK (is_self_friction IN (0, 1)),
  last_hit_at      INTEGER NOT NULL,
  anchors_json     TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1)
) WITHOUT ROWID;

-- 10. 可证伪认知挂念表（活跃 open 硬上限 <= 5 条，碰撞驱动 Stage 2 自迭代核验）
CREATE TABLE IF NOT EXISTS threads (
  id              TEXT PRIMARY KEY,
  status          TEXT NOT NULL CHECK (status IN ('open', 'confirmed', 'falsified', 'dormant')),
  curiosity       TEXT NOT NULL CHECK (length(curiosity) <= 90),
  expectation     TEXT NOT NULL CHECK (length(expectation) <= 90),
  falsify_if      TEXT NOT NULL CHECK (length(falsify_if) <= 90 AND length(trim(falsify_if)) > 0),
  heat            REAL NOT NULL DEFAULT 0.6 CHECK (heat >= 0.0 AND heat <= 1.0),
  opened_at       INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  resolved_at     INTEGER DEFAULT NULL,
  resolution_note TEXT NOT NULL DEFAULT '' CHECK (length(resolution_note) <= 120),
  anchors_json    TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1)
);
CREATE INDEX IF NOT EXISTS idx_threads_status ON threads(status, heat DESC, updated_at DESC);

CREATE TRIGGER IF NOT EXISTS threads_open_cap_insert BEFORE INSERT ON threads
WHEN new.status = 'open' AND (SELECT COUNT(*) FROM threads WHERE status = 'open') >= 5
BEGIN
  SELECT RAISE(ABORT, 'active open threads hard cap (5) exceeded');
END;

CREATE TRIGGER IF NOT EXISTS threads_open_cap_update BEFORE UPDATE OF status ON threads
WHEN old.status <> 'open' AND new.status = 'open'
  AND (SELECT COUNT(*) FROM threads WHERE status = 'open') >= 5
BEGIN
  SELECT RAISE(ABORT, 'active open threads hard cap (5) exceeded');
END;

-- 11. 碰撞驱动规则与结构自迭代提案表（活跃 pending 硬上限 <= 2 条，人类一句话确认后原子应用或归档）
CREATE TABLE IF NOT EXISTS proposals (
  id                TEXT PRIMARY KEY,
  kind              TEXT NOT NULL CHECK (kind IN ('rule_update', 'rule_retire', 'rule_add', 'self_friction')),
  target_key        TEXT NOT NULL DEFAULT '',
  summary           TEXT NOT NULL CHECK (length(summary) <= 160),
  payload_json      TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(payload_json)),
  anchors_json      TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1),
  status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'expired')),
  created_at        INTEGER NOT NULL,
  resolved_at       INTEGER DEFAULT NULL,
  resolution_note   TEXT NOT NULL DEFAULT '' CHECK (length(resolution_note) <= 120),
  resolution_anchor TEXT DEFAULT NULL
);
CREATE INDEX IF NOT EXISTS idx_proposals_pending ON proposals(status, created_at DESC)
  WHERE status = 'pending';

CREATE TRIGGER IF NOT EXISTS proposals_pending_cap_insert BEFORE INSERT ON proposals
WHEN new.status = 'pending' AND (SELECT COUNT(*) FROM proposals WHERE status = 'pending') >= 2
BEGIN
  SELECT RAISE(ABORT, 'active pending proposals hard cap (2) exceeded');
END;

CREATE TRIGGER IF NOT EXISTS proposals_pending_cap_update BEFORE UPDATE OF status ON proposals
WHEN old.status <> 'pending' AND new.status = 'pending'
  AND (SELECT COUNT(*) FROM proposals WHERE status = 'pending') >= 2
BEGIN
  SELECT RAISE(ABORT, 'active pending proposals hard cap (2) exceeded');
END;

-- 12. 本地 outbox 幂等操作账本（边缘端安装新 snapshot.db 后核对此表再清理本地 outbox.jsonl）
CREATE TABLE IF NOT EXISTS processed_ops (
  op_id        TEXT PRIMARY KEY,
  kind         TEXT NOT NULL,
  processed_at INTEGER NOT NULL
) WITHOUT ROWID;

-- 13. 防诈尸墓碑表（承接 h8c 遗忘/清除事件与永久跳过锚点）
CREATE TABLE IF NOT EXISTS tombstones (
  source_anchor TEXT PRIMARY KEY,
  reason        TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL
) WITHOUT ROWID;
```
