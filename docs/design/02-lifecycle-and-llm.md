# 02 编译生命周期、双通道门控、碰撞自迭代与 `llm` 抽象层

本篇定义原始会话如何经过确定性清洗与二段式编译沉淀为 [01-content-structure.md](01-content-structure.md) 中的六块结构，以及全系统唯一用到大模型的薄抽象层。核心原则：**能用确定性算术、正则与状态机锁死的地方（身份剥离、单卡权威确认、防倒灌、碰撞阈值、容量与冷却硬闸）绝不交给模型自由发挥；模型只在冷路径做受限单轮结构化压缩与三环自迭代。**

---

## 一、抽象原片读取层（`source.Reader`）与按会话水位（`episodes`）

### 1. 为什么废除单标量 `source_watermarks`，改用按会话 `episodes` 表

在真实的 `h8c` 源码契约中，单标量游标（如全局 `archive_rev`）存在三处结构性硬伤：
1. `h8c` 的 `archive_rev` 不包含中心节点本机会话（中心本机会话该字段恒为 `0`），且在消息正文完全落盘之前就已递增；
2. 遇到 45 分钟静置窗口（quiet window）时，正在活跃中的会话不能推进全局标量水位，否则必然漏读后续消息；
3. 若单条会话出现格式异常或模型校验持续失败，单标量水位会卡死全局所有其他会话。

因此 v2 改为按 **`(source_id, node_id, session_key, gen, first_msg_id)`** 追踪每个工作单元的 **`episodes`** 表：

```go
type Reader interface {
    SourceID() string
    // ScanCandidates 返回消息已落盘且存在未编译新消息（max_msg_id > prev.last_msg_id 或 content_rev 变化）的会话候选
    ScanCandidates(ctx context.Context) ([]SessionCandidate, error)
    // LoadMessages 以毫秒级短只读事务将 [fromMsgID, toMsgID] 消息拷入内存并立即释放底层连接
    LoadMessages(ctx context.Context, ref SessionRef, fromMsgID int64) ([]RawMessage, error)
    // ScanForgotten 返回自上次检查以来被原片层遗忘/清除的会话或锚点列表，用于触发 redacted 脱敏
    ScanForgotten(ctx context.Context) ([]ForgottenRef, error)
}
```

### 2. 短只读事务、静置窗口与毒会话隔离

- **内置两个纯 Go 只读适配器**：
  1. **`h8c` 适配器（默认首选）**：直读 `h8c` SQLite 库（`mode=ro&_pragma=busy_timeout(3000)`）。**严禁跨 LLM 请求长时间持有 `h8c` 读事务**——每次仅在消息完整落盘且静置满窗口（默认 `45 分钟` 无新消息，或到达每日强制收口线）时，用毫秒级短只读事务将消息批量拷入内存，立即关闭读事务释放连接，避免锁死非 WAL 模式的 `sessions.db`。
  2. **`jsonl` 目录适配器**：扫描指定目录下的标准 JSONL 会话文件（行号 1-based 对应 `jsonl://...#L<line>`），供无 `h8c` 环境直接使用。
- **跨机 `session_bindings` 汇合**：`h8s compile` 启动时先消费所有已收到的 `outbox.jsonl` 记录（将 `session_bind` 写入 `session_bindings`，记录 `processed_ops`），编译候选会话时按 `(node_id, host, session_key)` 优先关联 `session_bindings` 获取权威 `scope`、`parent_ref` 与 `mode`；未命中时再按 `config.json` 的 `path_rules` 与消息头看板名做确定性兜底推导。
- **分段追加与毒会话隔离**：
  - 长会话在静置编译完 `first_msg_id=1..last_msg_id=18` 后若再次续聊（新消息 `19..30`），编译层自然开启新单元 `(..., first_msg_id=19)`，不修改旧单元记录。
  - 若单个单元在校验或提取环节失败，回滚该单元事务并在 `episodes` 中将 `retry_count + 1`；最多重试 **`2` 次**，第 **`3` 次**失败时标记 **`status = 'quarantined'`**、将诊断上下文写入 `logs/compile-YYYY-MM.jsonl`，随即继续处理其他会话，**绝不阻塞全局编译流水线**。

---

## 二、全轮次信封剥离与单便签级权威确认硬锁

为实现 **G2（绝不把代理传话、系统注入或引用代码炼成假事实）**，所有 `role == "user"` 消息在进入提取门控与 LLM 提炼前，必须经过**零 LLM 全轮次四步清洗器**：

### Step 1：会话级静默跳过
满足以下任一条件的会话直接写入 `episodes(status='skipped_quiet')`，0 Token 开销：
- 原片标记 `deleted == true` 或无有效消息；
- `session.app` 命中 `config.json` 中的 `ignore_apps`（如健康探针、纯定时抓取器）；
- 首条消息命中 `ignore_first_message_regex`（如自动化批处理前缀 `^TASK:\s*`）。

### Step 2：全轮次（`seq >= 0`）独立 `author_kind` 判定
不再只在 `seq == 0` 做一次判定，而是对**每一条 `seq >= 0` 的 `role == "user"` 消息**逐条独立判定 `author_kind ∈ {'human', 'agent', 'schedule', 'system'}`：
1. **不可关闭的内置防回音剥离**：先无条件剔除 `<spine_context>...</spine_context>` 块（不可在配置中关闭），彻底掐断 `spine` 自身开场注入被下轮再次编译的回音自激。
2. **系统消息识别（`system`）**：`kind == "meta"`、`sidechain != ""`，或匹配 `<SYSTEM_MESSAGE>`、上下文压缩交接封条（Handoff / Rollover Seal）、子任务回执信封的消息，判为 `author_kind = "system"`。
3. **跨轮次代理派发拦截与真人接管恢复（`agent` / `human`）**：
   - 任意轮次命中代理转发信封（内置支持 `[Lody] This message was sent by another agent`、ACP / Subagent 派发头等配置规则）→ 仅将该条消息判为 `author_kind = "agent"`（并提取 `parent_ref`）；
   - **子线程真人接管恢复**：即使某会话首条由代理派出，若后续轮次未命中代理信封且含真实用户输入，则该后续轮次照常判为 `author_kind = "human"`，不误杀真人在子会话里的当场拍板。
4. **定时模板识别（`schedule`）**：命中 `scheduled_first_message_regex` 的轮次判为 `author_kind = "schedule"`；若后续真人接话回复，后续轮次正常判为 `human`。

### Step 3：净荷提取（`clean_human_text`）与引用剥离（`quoted_context`）
对判定为 `human`（及需读取指令上下文的 `agent`）的消息按严格顺序执行清洗：
1. **先提取看板域再剥后缀**：若正文或工作目录（如 `~/.lody-oss/chats/<uuid>`）含看板上下文标识（如 `This session is a thread of Board "<name>"`），先提取归一化域 `board:<name>`（在 `session_bindings` 缺失时兜底生效），绝不在剥离后缀后丢失看板归属。
2. **解包与去前缀**：若命中包裹标签（如 `<USER_REQUEST>...</USER_REQUEST>`）则取内部文本；按 `strip_prefix_regexes` 剥除客户端固定前置门控文本（不强制依赖易被前缀顶失效的行首 `^`）。
3. **末尾反向匹配截断后缀（Reverse Tail-Match）**：执行 `strip_suffix_markers` 时，必须从消息**末尾反向查找**并逐层剥离尾部附加块（工具说明、看板规则尾注等）——绝不做正向 `strings.Index` 截断，防止用户在正文中讨论或引用某个 marker 字符串时被腰斩正文。
4. **拆分引用与代码噪声入 `quoted_context`**：将以下片段全部拆出存入独立的 `quoted_context` 字段，**不计入 `clean_human_text` 字数，也严禁作为 `human_quote` 候选池**：
   - Markdown 代码围栏（`` ```...``` ``）；
   - `<pasted_content>...</pasted_content>` 与 `<message-quote>...</message-quote>`；
   - Markdown 引用块（行首 `> `）；
   - CLI Slash 命令展开模板文本；
   - 超长日志行（如单行 `> 300` 字符的堆栈、JSON dump 或时间戳日志段）。

### Step 4：单便签级权威确认硬锁与取代链校验
同一父会话及其派出的 `worker` 子会话可关联为一个工作单元（Episode $E$），但**定论确认权精确到单张便签**，不搞整单元连坐或放水：
- **每张 `status_tag == 'decided'` 的 `event_notes`** 与 **每条写入 `slot_rules` 的规则**，必须单独绑定一个 `authority_anchor`：
  1. Go 写入层校验 `authority_anchor` 指向本次输入消息池中 `author_kind == 'human'` 的真实消息（或显式人类触发的 `h8s_record` / 已批准的 `proposal`）；
  2. 当 `human_quote` 非空时，Go 层将 `human_quote` 与目标消息的 `clean_human_text` 同做空白折叠与全半角引号归一化，**强校验 `human_quote` 必须是 `clean_human_text` 的真实子串**；未通过校验说明模型编造或误摘了机器/引用文本，直接打回或降级；
  3. **纯 Worker 提交降级铁律**：若仅有 `worker` / 代理的真实文件改动或 `git commit`，但无对应人类消息确认，即使模型输出 `decided`，Go 写入层**强制将其降级为 `implemented_unverified`**（`actor_kind = 'worker'` 或 `'main_agent'`），且严禁自动写入 `slot_rules`；既无落地也无人类确认的强制标 `proposed_unconfirmed`。
- **取代链校验**：若新便签声明推翻或修订某条既有有效便签，写入 `supersedes_id` 指向旧便签 `id`（Go 校验目标存在且非自身）。

---

## 三、双通道门控（提取门控 + 去重摩擦分 `Friction(E)`）与每日全批日折

v1 的单一算术 `Surprise(E)` 存在两大致命反转：**安静的重大人生/架构拍板（无报错、无改文件）得 0 分沉底**，而**死循环编译报错刷爆分数挤占主干**。v2 将其彻底拆分为相互解耦的双通道与全批择优日折：

### 通道 A：提取门控（Recall-First —— 宁可多抽短卡，绝不漏掉安静拍板）

非自动化静默会话只要满足以下 **4 个条件中的任意 1 条**，即进入 `extract_episode`（其余记 `episodes(status='skipped_quiet')` 跳过）：
1. **显式记录**：单元内发生过 `h8s_record` 调用；
2. **实质改动**：单元内存在真实文件修改或 `git commit`；
3. **有效人类交流或决断转向**：单元内 `author_kind == 'human'` 的 `clean_human_text` 满足任一：
   - 有效人类轮次 `>= 2` 轮；或
   - 累计 `clean_human_text` 净字数 `>= 40` 个 Unicode 字符；或
   - 在**任意轮次（含首句 `seq >= 0`）**命中词边界 / 句式级决断转向模式（默认中英模式：`决定了|定下来|全停|停掉|放弃|改用|改期|不做了|重来|撤回|(?i)\b(scratch that|abort|cancel all|switch to)\b`，可在 `config.json` 扩展；**严禁**裸子串匹配 `是不是 / 要不要 / 等等` 等高频口语疑问词造成误报）。由此保证**纯聊天一句话重大拍板（即使 0 文件改动、仅 1 轮对话）100% 入场**！
4. **工程受挫阈值**：去重摩擦分 `Friction(E) >= 1.2`。

### 通道 B：去重摩擦分 `Friction(E)`（捕捉真撞墙与痛觉沉淀）

先剔除检索工具自身（`h8s_recall`、`h8c_search`、`h8c_show`）防回音，并忽略常规非致命探测返回（如单次 `grep` / `rg` 未命中返回 exit 1）：

$$\text{Friction}(E) = F_{\text{err}}(E) + F_{\text{corr}}(E) \quad \in [0,\; 6.5]$$

1. **去重碰壁项 $F_{\text{err}}$**：按 `(tool_name, normalized_error_signature)` 去重统计，防止同一条报错重试 20 次刷爆分数：
   $$F_{\text{err}} = \min\Big(3.0,\; 0.35 \times N_{\text{uniq\_err}} + 0.85 \times N_{\text{streak}}\Big)$$
   - $N_{\text{uniq\_err}}$：单元内（含关联 `worker` 子会话）不同 `(tool, error_signature)` 的报错种类数；
   - $N_{\text{streak}}$：同一 `(tool, error_signature)` 连续撞墙 $\ge 2$ 次的受挫串个数。
2. **人类中途纠偏/转向项 $F_{\text{corr}}$**：
   $$F_{\text{corr}} = \min\Big(3.5,\; 1.2 \times N_{\text{redirect}}\Big)$$
   - $N_{\text{redirect}}$：`seq > 0` 的 `clean_human_text` 命中句式级纠偏/否定转向模式（同样严禁裸匹配 `是不是 / 要不要 / 等等`）的轮次数；$N_{\text{redirect}} \ge 1$ 时同时在 `episodes` 记 `has_human_redirect = 1` 供 Stage 2 碰撞计数使用。

**子会话痛觉回传与防漂移并键**：只要关联的 `interactive` 或 `worker` 子会话出现 $N_{\text{uniq\_err}} \ge 2$ 或 $N_{\text{streak}} \ge 1$，`extract_episode` 将撞墙特征与破局点写入 `pain_summary`，并在 `enable_marks = true` 时更新 `marks`（初始效价 $-\min(1.0, 0.3 + 0.15 N_{\text{uniq\_err}} + 0.2 N_{\text{streak}})$）。Go 写入层对 `trigger_key` 归一化并计算与已有 `marks` 的 `match_tokens` Jaccard 相似度，**`>= 0.5` 自动并入旧键**。

### 每日全批择优日折（`fold_trunk`）

- **不再按算术报错分机械截断**：每日收口（以及补传历史日收口）时，把该日全部新产出的有效 `event_notes` 摘要（通常数条至十余条）**一次性整批**交给 `fold_trunk`。
- 生成当日 **`1 ~ 3` 条** `L0` 节点（每条 `<= 140` 字），确保近 10 天活跃 `L0` 总量稳稳装入开场预算分桶。
- 提示词契约强制规定：**优先保留人类方向性拍板、战略/生活重大转向与跨项目里程碑**，不让常规编译报错琐事挤占主干；每条 `L0`（以及周折 `L1`、月折 `L2`）显式标注 **`domain IN ('work', 'life')`**，供代码仓 `repo:*` 开场精准过滤。

---

## 四、双时间轴防倒灌、幂等 `slot_rules` Upsert 与 `h8c` 脱敏

1. **发现顺序与业务时间分离**：
   - `episodes` 按会话记录 `last_msg_id` 与 `content_rev`，离线移动设备晚几天同步上来的旧会话必然被 `ScanCandidates` 捕获；
   - `event_notes.occurred_at` 取该决策/事件对应消息的真实时间戳（转换到实例配置时区得 `day_local`），严禁用编译时刻 `time.Now()` 冒充；
   - 补录历史日若所在自然周已完成 `L1` 周折，则追加一条同周补充节点，不污染近两日主干。
2. **现行槽位规则拍板真时防倒灌与 100% 幂等 Upsert**：
   - `slot_rules.decided_at` 必须取**拍板那条消息本身的真实时间戳**（绝不取会话末尾闲聊时间戳！）；
   - 执行以下幂等 Upsert SQL：
   ```sql
   INSERT INTO slot_rules (
     slot_key, category, scope_filter, statement, premise,
     previous_statement, anchor, decided_at, active
   ) VALUES (?, ?, ?, ?, ?, NULL, ?, ?, 1)
   ON CONFLICT(slot_key) DO UPDATE SET
     previous_statement = CASE
       WHEN excluded.statement <> slot_rules.statement THEN slot_rules.statement
       ELSE slot_rules.previous_statement
     END,
     category     = excluded.category,
     scope_filter = excluded.scope_filter,
     statement    = excluded.statement,
     premise      = excluded.premise,
     anchor       = excluded.anchor,
     decided_at   = excluded.decided_at,
     active       = 1
   WHERE excluded.decided_at >= slot_rules.decided_at;
   ```
   - 效果保障：① 首次写入 `A` → 更新为 `B` 时 `previous_statement` 记录 `A`；② 幂等重放相同 `B` 时 `excluded.statement <> slot_rules.statement` 为假，`previous_statement` 依然完好保留 `A` 不丢失；③ 停用槽位（`active = 0`）写入新规 `C` 时 `active` 正常复活为 `1` 且同步刷新 `category` 与 `scope_filter`；④ 晚传的更旧拍板因 `decided_at` 更小被 `WHERE` 直接拦截，只留历史 `event_notes` 不倒灌现行规则。
3. **防键名漂移约束**：
   - `extract_episode` 与 `iterate_subject` 的 Prompt 强制注入当前全量活跃 `slot_rules` 键目录（`<= 80` 条）与活跃 `marks` 键目录；
   - 后台编译（`extract_episode`）**只允许更新已有 `redline / intentional` 槽位**（且必须带人类 `authority_anchor`）；**新建** `redline / intentional` 槽位必须走显式 `h8s_record` 或经人类批复的 `proposals`。
4. **消费 `h8c` 遗忘/清除事件的 `redacted` 脱敏机制**：
   - `compile` 每次先调 `Reader.ScanForgotten()`，对已遗忘/清除的会话或锚点写入 `tombstones`（防止后续重编译诈尸），并将引用该锚点的既有 `event_notes` 与 `trunk_nodes` 置 `redacted = 1`；
   - 所有读取查询自动排除 `redacted = 1` 行，且导出 `snapshot.db` 时跳过/清洗 `redacted = 1` 行，使敏感记录从边缘快照中彻底消失。

---

## 五、二段式 `h8s compile` 与碰撞驱动三环自迭代（`iterate_subject`）

v2 彻底删除按空闲天数（`days_idle`）触发的独立 `h8s wake` 命令、`wake_state` 表、空醒退避倍率与全文只加不读的三源积分列（`world_score` 等），改为**同一单写者锁（`compile.lock`）内的二段式 `h8s compile`**：

### Stage 1：确定性提取、应用人类操作与每日折叠
1. 消费所有边缘/本机提交的 `outbox.jsonl`（写入 `session_bindings`、`open_works`、显式 `slot_rules`、`event_notes`、撤回 `retracted`、以及人类对 `proposals` 的批复——批复 `approved` 时在同一事务内原子应用 `payload_json` 到目标表！），并在 `processed_ops` 记账；
2. 消费 `ScanForgotten()` 执行 `tombstones` 与 `redacted = 1` 脱敏；
3. 按 `episodes` 扫描静置候选会话 → 短只读事务拷消息 → 全轮次信封清洗 → 双通道门控 → `extract_episode` 落盘 `event_notes` / `marks` / 已有规则更新；
4. 对新增有效便签的日期批量执行 `fold_trunk` 生成 `1 ~ 3` 条 `L0`（以及到期自然周 `L1` / 自然月 `L2` 折叠）。

### Stage 2：碰撞驱动的三环自迭代（`iterate_subject`，仅 `enable_self_iteration = true`）

- **纯算术碰撞触发门控（0 Token 检查，无真碰撞绝不调用模型）**：
  统计自 `meta['last_iteration_at']` 以来新落盘的实质碰撞，**仅当满足以下任一阈值**时才发起 **1 次** `iterate_subject` 调用：
  1. 新增有效 `event_notes` 中 `status_tag = 'decided'` 或 `kind = 'pitfall'` 累计 **`>= 4` 条**；或
  2. 新增 `episodes` 中含人类纠偏/转向（`has_human_redirect = 1`）的工作单元累计 **`>= 2` 个**；或
  3. 任意一条 `marks(is_self_friction = 1)` 在本批编译中再次被命中刷新且累计 **`hit_count >= 3`**。
  - 若三天没人说话、没有新碰撞：满足条数为 0，**0 Token 直接跳过，绝不在真空里空闲空醒自嗨**。

- **单次 `iterate_subject` 闭环三层自迭代（全部在 Go 硬护栏校验后落入同一事务）**：
  1. **环 ① · 认知假设自迭代（`threads` 表，活跃 `open <= 5` 条）**：
     - 强制先拿本批真实新便签逐条核对所有 `status = 'open'` 的 `threads.falsify_if`：命中反例当场标 `falsified` 诚实认错结案；命中预期标 `confirmed`；若本批跨事件浮现值得持续追踪的新异常，在 `<= 5` 限额内立新 `thread`（必填可证伪条件 `falsify_if` 与真实锚点）。
  2. **环 ② · 双轴心核新陈代谢（`core_files` 的 `self.md` / `counterpart.md`）**：
     - 严格执行硬字数上限（`self.md <= 350` 字，`counterpart.md <= 450` 字）、单次改动 `<= 2` 行、冷却锁（`self.md >= 72h`、`counterpart.md >= 24h`）、新增/改写行必带 `>= 2` 个不同日期 `note://` 锚点、以及反腐化 + 凭据正则硬闸；
     - **强制代谢**：接近字数上限时必须主动合并或淘汰已过时的旧认知，绝不允许突破硬限；每轮变更同步写入 `core_diffs` 审计表。
  3. **环 ③ · 痛觉泛化与自身规则/结构调整提案（`marks` + `proposals` 表，活跃 `pending <= 2` 条）**：
     - 将跨项目复现的机制暗礁或交互摩擦泛化升级写入/并入 `marks`；
     - 当本批新事实证伪某条现行 `slot_rules` 的 `premise`（规则已过时），或某条 `is_self_friction = 1` 印记累计 `>= 3` 次，或跨多日浮现应升格为红线/封条的稳定模式时，生成带锚点证据与结构化 `payload_json` 的调整提案写入 `proposals`（超过 `pending <= 2` 硬上限时拒收，先等人类处理存量提案）；
     - 提案只在下一次交互主会话开场末尾安静展示，经人类一句话确认或驳回（通过 `h8s_record(action="proposal")`）后原子应用或归档。

Stage 1 + Stage 2 完成后，递增 `meta['rev']`（并更新 `meta['last_iteration_at']` 若触发了 Stage 2），用 `VACUUM INTO`（`journal_mode=DELETE`）导出只读快照、压缩为 `snapshots/latest.db.zst` 并原子刷新 `snapshots/latest.meta.json`。

---

## 六、抽象 `llm` 调用层设计（`internal/llm`）

### 1. 无状态单轮结构化接口

全系统所有实时热路径（`h8s open`、`h8s hook`、`h8s recall`、`h8s record`、`h8s sync`）**100% 零 LLM**；冷路径（`h8s compile`）全部是单轮「确定性输入包 + 严格 JSON Schema → 结构化 JSON → Go 硬护栏校验落库」。因此不引入任何厂商 SDK，仅定义薄接口：

```go
package llm

type Generator interface {
    GenerateJSON(ctx context.Context, req Request) (Response, error)
}

type Request struct {
    TaskName    string          // "extract_episode" | "fold_trunk" | "iterate_subject"
    System      string          // 简短任务契约
    Prompt      string          // 组装好的纯文本输入包
    JSONSchema  json.RawMessage // 严格输出结构定义
    MaxTokens   int             // 硬上限
    Temperature *float64        // 默认低温以保稳定
}

type Response struct {
    RawJSON      []byte
    ModelID      string // 实际响应的模型标识，记入 author_model 审计列
    InputTokens  int
    OutputTokens int
}
```

### 2. 两个内置零依赖驱动与单模型默认配置

v1 仅内置 **2 个纯 Go 标准库零依赖驱动**，并采用**默认单模型配置块**（同一实例用同一个主力模型跑提取、日折与自迭代，配置极简且保持主体文风一致）：

1. **`exec`**：通过标准库 `os/exec` 启动本机已登录的 CLI 或封装脚本（如 `agy` / `claude -p` / `codex` 等，复用本机已有订阅，零额外 API Key 计费），将 `Prompt` 与 Schema 传入、从 `stdout` 读回严格 JSON；
2. **`openai_compat`**：通过标准库 `net/http` 调用标准 OpenAI 兼容 `json_schema` 接口，一行 `base_url` 通吃 OpenAI、Gemini OpenAI 兼容端点、DeepSeek、OpenRouter 及本地 Ollama / vLLM / llama.cpp。

```json
{
  "profile": "companion",
  "topology": "hub-edge",
  "timezone": "Asia/Tokyo",
  "llm": {
    "driver": "openai_compat",
    "base_url": "https://api.example.com/v1",
    "model": "your-primary-model",
    "api_key_env": "H8S_LLM_API_KEY",
    "timeout_sec": 60
  }
}
```

使用本机已登录 CLI 订阅时，将 `llm` 换为 `exec` 驱动即可：

```json
{
  "llm": {
    "driver": "exec",
    "command": ["my-cli-json-wrapper", "--model", "your-primary-model"],
    "timeout_sec": 90
  }
}
```

### 3. 全系统三份结构化生成契约与失败隔离

| 契约名 | 调用时机 | 输入给模型什么 | 模型输出 JSON 结构 | Go 落盘前的硬校验 |
|---|---|---|---|---|
| **`extract_episode`** | Stage 1：非自动化会话命中提取门控 4 选 1 | 清洗后的消息序列（标明 `author_kind` 与 `h8c://...#id<N>` 锚点）+ 文件改动/提交与报错摘要 + **当前全量活跃 `slot_rules`（`<=80`）与 `marks` 键目录** + 同 `scope` 近期有效便签摘要（供填 `supersedes_id`） | `{ notes: [...], rule_updates: [...], marks: [...] }` | 校验锚点来自候选池；每张 `decided` 与规则更新强制校验 `authority_anchor` 为 `human` 且非空 `human_quote` 是 `clean_human_text` 真实子串；纯 worker 提交强降 `implemented_unverified`；禁止新建 `redline/intentional`；`marks` 归一化+Jaccard `>=0.5` 并键；全库凭据正则与慢变反腐化正则拦截 |
| **`fold_trunk`** | Stage 1：当日有新有效便签（或到期自然周 `L1` / 自然月 `L2` 折叠） | **该日全部候选 `event_notes` 摘要整批输入**（或待折下层 `trunk_nodes`）+ `trunk_style` | `{ nodes: [{ summary_text, domain, anchors, covered_ids }] }`（每日 `1~3` 条 `L0`） | 校验条数 `1~3`、字符上限（`140/260/350`）、`domain ∈ {work, life}`、锚点非空、凭据正则；`objective` 模式下拦截第一人称代词 |
| **`iterate_subject`** | Stage 2：仅当真碰撞跨过算术阈值且 `enable_self_iteration = true` | 当前 `core_files` + 本批新增有效 `event_notes` + 当前活跃 `threads`（`<=5`）+ 活跃 `slot_rules` 与 `marks`（含 `is_self_friction`）+ 当前 `pending` `proposals` | `{ thread_updates: [...], new_threads: [...], core_edits: [...], mark_upgrades: [...], proposals: [...] }` | 校验 `open threads <= 5` 且 `falsify_if` 非空；`core` 字数 `<= 350/450`、改动 `<= 2` 行、冷却锁（`72h/24h`）、`>= 2` 跨日 `note://` 锚点、反腐化+凭据正则；`pending proposals <= 2` 且锚点有效 |

**单单元故障隔离保证**：单个工作单元在 `extract_episode` 遇网络抖动、额度耗尽或校验不通过时，仅回滚该单元事务并在 `episodes` 记 `retry_count + 1`（满 3 次标 `quarantined` 并记日志），不污染其他已成功落盘的单元，也绝不卡死全局编译进度。
