# 02 编译生命周期、双通道门控、碰撞自迭代与 `llm` 抽象层

设计规格版本：v2 定稿 · SQLite 初始存储版本：`schema_version = 1`

本篇定义原始会话如何经过确定性清洗与**三段式 `h8s compile`**（Stage 0 落账 + Stage 1 提取与分域日折 + Stage 2 碰撞驱动自迭代）沉淀为 [01-content-structure.md](01-content-structure.md) 中的六块结构，以及全系统唯一用到大模型的薄抽象层。核心原则：**能用确定性算术、正则与状态机锁死的地方（身份剥离、单卡权威确认、防倒灌、碰撞阈值、容量与冷却硬闸）绝不交给模型自由发挥；模型只在冷路径做受限单轮结构化压缩与三环自迭代。**

---

## 一、抽象原片读取层（`source.Reader`）与基于 `seq` 的按会话水位（`episodes`）

### 1. 为什么废除单标量水位与 `@g<gen>`，改走 `control.sock` 与 `(source_id, node_id, session_key, first_seq)`

在真实的上游 `h8c` 契约中，单标量游标（如全局 `archive_rev`）与依赖 `gen`/`rowid` 的水位存在四处结构性硬伤：
1. `h8c` 的 `archive_rev` 不包含中心节点本机会话（本机会话恒为 `0`），且在消息正文完全落盘之前就已递增；
2. 遇到 45 分钟静置窗口（quiet window）时，活跃中会话不能推进全局标量水位，否则必然漏读后续消息；
3. `h8c` 的 `content.gen` 双缓冲换代会删除旧块，且 Wake 重建会话时可能造成底层 `rowid` 偏移，以 `(gen, first_msg_id)` 做主键极易在换代后漏读或重复抽取；
4. 单条毒会话校验失败若卡住单标量游标，会连带阻塞全局所有其他会话。

因此定稿规格采用以下统一接口与基于 `seq` 的按会话工作单元表 **`episodes`**（主键 **`(source_id, node_id, session_key, first_seq)`**）：

```go
type Reader interface {
    SourceID() string
    // ScanCandidates 返回消息已落盘、晚于 source.since 且存在未编译新消息
    //（updated_at_ms > prev.last_msg_time 或 messages > prev_compiled_count）的会话候选
    ScanCandidates(ctx context.Context, sinceUnixMs int64) ([]SessionCandidate, error)
    // LoadMessages 读取会话增量消息（含每条消息的 seq、1-based Message.ID、rev 与真实毫秒时间戳）；
    // 常态以 after=prev.last_msg_id 翻页，若遇 Wake 重建导致 rowid 偏移或需补读跨窗口上下文则回退 after=0 按 seq 切片
    LoadMessages(ctx context.Context, ref SessionRef, afterMsgID int64, fromSeq int64) ([]RawMessage, error)
    // ScanForgotten 仅返回原片层显式遗忘（purged = 1 或本机 pending_forget = 1）的会话/锚点；
    // 严禁把源端 30 天常规清理（deleted = 1 / gone = 1）误判为遗忘脱敏
    ScanForgotten(ctx context.Context) ([]ForgottenRef, error)
}
```

### 2. 纯 Go `control.sock` 适配器、遗忘墓碑路由、增量水位校验与毒会话隔离

- **内置两个纯 Go 只读适配器**：
  1. **`h8c` 适配器（默认首选 · 100% 纯 Unix Domain Socket，零底层库私耦合）**：
     - **会话列表、消息读取与遗忘墓碑统一走 `control.sock`**：通过纯 Go 标准库 `net` 请求本机 `h8c` 守护进程的 **`control.sock`**（`GET /v1/sessions`、`GET /v1/sessions/messages` 与 `GET /v1/sessions/purged`；严禁使用仅导出本机 `node = selfID` 且混用 `deleted` 语义的 `/v1/sessions/export`，也**绝不直接打开 `h8c` 内部私有的 `sessions.db`**），0 锁竞争统一读取本机源（Wake / ACP）、远端归档副本与显式遗忘墓碑。支持在 `config.json` 配置 `source.since` 初始时间戳水位，防止首次部署把数月存量历史全量重抽。
     - **线协议时间与增量字段契约**：`GET /v1/sessions?since=<unix_ms>` 入参 `since` 及消息体 `Message.time` 均为 `int64` Unix 毫秒，但列表项 `created_at` / `updated_at` 为 RFC 3339 字符串（按 `time.RFC3339Nano` 解析），且列表项仅含总条数 `messages`（源 `rev` 在 `GET /v1/sessions/messages` 顶层返回）；候选初筛在静置窗口满后以 `(updated_at_ms > prev.last_msg_time || entry.messages > prev_compiled_count)` 判定。
     - **显式遗忘墓碑扫描（`ScanForgotten` · `GET /v1/sessions/purged`）**：由于 `GET /v1/sessions` 默认过滤隐藏 `purged = 1` 会话且 `/v1/sessions/messages` 返回 `404`（源端 30 天自然过期表现为 `gone = 1, purged = 0`，有缓存副本时返回 `200`、缺失副本时返回 `503`，均绝不触发遗忘脱敏），`ScanForgotten()` 直接调用 `control.sock` 只读路由 **`GET /v1/sessions/purged?limit=<N>&after=<cursor>`**（跟随 `next` 游标翻页直至 `next == ""`），读取全部满足 `purged = 1 OR pending_forget = 1` 的显式遗忘条目（每项含 `{"node_id": "<16位hex>", "node": "<可读节点名>", "key": "<session_key>", "purged": true, "pending_forget": false}`，`h8c` 服务端已自动将本机 `self.ID` 补齐为 `self.Name`）。`episodes` 与 `session_bindings` 统一以不可变 16 位小写 hex `node_id` 为主键，脱敏时同时匹配 hex `node_id` 与 `h8c://<node_name>/...` 锚点，彻底杜绝本机墓碑或对端改名漏擦。
  2. **`jsonl` 目录适配器**：扫描指定目录下的标准 JSONL 会话文件（行号 1-based 对应 `jsonl://...#L<line>`），供无 `h8c` 环境直接使用。
     - 浏览器网页对话（`webchat:*`）不再由 `h8s` 内置采集或读取私有目录，而是由可选外部边车（如 `Hebi8/h8c-webchat`）统一写入 `h8c` 并经同一 `control.sock` 流入；Stage 1 按 `config.json` 中的 `web_accounts` 路由跳过 `archive_only` 会话并确定其余网页会话的场域与域，遗忘扫描与 MCP 授权回绑同样统一由 `h8c` 主源承担（详见 [04-desktop-and-stack.md](04-desktop-and-stack.md)）。
- **分页完整性校验、`after=last_msg_id` 增量翻页与 `prefix_hash` 自愈**：
  - `GET /v1/sessions/messages?node=<node_id>&key=<key>&after=<N>&limit=<M>` 按 **1-based `Message.ID`（`id > after`）**翻页（Wake 会话工具步推高 `id`，`next = 0` 表示当前可读副本末尾，字节预算满时即使条数 `< limit` 也会返回非零 `next`）。
  - 分页器统一跟随响应 `next` 直至 `next == 0`，并逐页校验 `stale != true`、`incomplete != true` 且顶层 `rev` 未发生跨页换版：若遇 `stale / incomplete` 副本仅保留待补状态不封口水位，跨页换版则重读当前会话；提取器同时识别消息级 `message.truncated`、调用级 `call.truncated` 与 `calls_dropped` 标记，不把裁剪副本误判为全量输出。
  - 常态增量拉取传入 `after = prev.last_msg_id`，校验首条返回消息满足 `seq > prev.last_seq`（兼容旧式 ACP 非连续跳号 `seq` 如 `0, 2, 7`，新单元记录实际首末 `first_seq..last_seq` 与 `first_msg_id..last_msg_id`）；
  - 若列表更新时间/计数变化但 `after = prev.last_msg_id` 返回为空，或返回 `seq <= prev.last_seq`（如 Wake 重建导致 `rowid` 偏移或跨窗口需补读前段末 `2` 条实际消息作只读 `prior_context`），则自动回退 `after = 0` 拉取，并用已编译前缀的有序内容摘要 `prefix_hash` 核验前缀是否被等长改写或截断：前缀一致时按 `seq > prev.last_seq` 切片；若检测到源消息被改写或缩短，记审计日志并走带取代关系的重提闭环。
- **跨机 `session_bindings` 汇合与晚到修正**：
  - `session_bindings` 主键为 **`(node_id, session_key)`**（`node_id` 为 16 位 hex ID，`node_name` 存可读名，`domain` 存确定性路由域，`persona_mode IN ('interactive', 'worker', 'off')`）；
  - 若某会话的 `session_bind` 晚于原片到达且权威 `scope / domain / persona_mode` 与兜底推导值不同，Stage 0 / Stage 1 自动更新 `session_bindings`、`episodes` 与 `open_works` 归属：若权威 `persona_mode == 'off'`，直接复用 `ScanForgotten` 原地脱敏与主干级联擦除；否则对尚未被外部引用的旧兜底 `event_notes` 标 `retracted = 1 (retracted_reason='session_rebound')`、将覆盖它的旧 `L0` 标脏重折，并按权威归属重提（以 `supersedes_id` 接替）。
- **毒会话隔离与跨轮次重试**：
  - 单个工作单元遇到非法请求、模型输出解析失败或业务校验失败时，回滚该单元全部业务表写入，并**以独立小事务**写入/更新 **`episodes(status = 'retry_pending', retry_count = retry_count + 1)`**；
  - 跨编译轮次累计失败满 **`3` 次**时，转为 **`status = 'quarantined'`** 并将脱敏诊断写入 `logs/compile-YYYY-MM.jsonl`，随即继续编译其他会话，**绝不阻塞全局编译流水线**。

---

## 二、全轮次信封剥离与单便签级权威确认硬锁

为实现 **G2（绝不把代理传话、系统注入、编译器自身或引用代码炼成假事实）**，所有 `role == "user"` 消息在进入提取门控与 LLM 提炼前，必须经过**零 LLM 全轮次四步清洗器**：

### Step 1：会话级静默跳过（含防自编译死循环铁律）
无任何可读消息（`len(messages) == 0`）的空会话（含源端 30 天常规清理 `deleted = 1` / `gone = 1` 且无可读副本的情况）直接在扫描游标跳过，不插入违反 `first_msg_id >= 1` 的空 `episodes` 行，也**绝不**触发历史脱敏；已有非空消息但满足以下任一条件的会话直接写入 `episodes(status = 'skipped_quiet')`，0 Token 开销：
- `session_bindings.persona_mode == 'off'`（`h8s hook` 在 `off` 模式下不输出开场，但仍追加 `session_bind(persona_mode='off')` 供编译器识别并静默跳过）；
- 会话系统提示或首条消息命中内置不可关闭的编译器哨兵 **`<!-- h8s:compiler-internal -->`**（彻底掐断 `llm.driver = "exec"` 调起本机 CLI 后把编译任务本身又录进 `h8c` 造成自编译死循环！）；
- 无可读有效消息（注：源端 30 天常规清理标记 `deleted = 1` / `gone = 1` 且无新消息可读时仅静默跳过，**绝不**触发历史脱敏；显式遗忘 `purged = 1` / `pending_forget = 1` 由 `ScanForgotten()` 处理）；
- `session.app` 命中 `config.json` 中的 `ignore_apps`；
- 首条用户消息解包并去除系统块和配置的文本块后，在**头部固定信封区**命中 `ignore_first_message_regex`（如自动化批处理前缀 `^TASK:\s*`）。

### Step 2：全轮次（`seq >= 0`）独立 `author_kind` 判定与头尾边界加固
对**每一条 `seq >= 0` 的 `role == "user"` 消息**逐条独立判定 `author_kind ∈ {'human', 'agent', 'schedule', 'system'}`：
1. **不可关闭的内置防回音剥离**：先无条件剔除 `<spine_context>...</spine_context>` 与 `<spine_turn_recall>...</spine_turn_recall>` 块（含独立首行闭合块，不可在配置中关闭），彻底掐断拍 ① 开场注入与拍 ② 瞬态补注被下轮再次编译的回音自激。
2. **系统消息识别（`system`）**。`kind == "meta"` 和非空 `sidechain` 直接判为系统消息。其余消息先在剥离系统块前识别当前轮次 `<turn_presence mode="...">` 属性，再解包可选的 `<USER_REQUEST>`，统一剔除系统引导行、`<SYSTEM_MESSAGE>`、`<ADDITIONAL_METADATA>`、`<USER_SETTINGS_CHANGE>`、`<turn_presence>...</turn_presence>` 和 `strip_block_regexes` 匹配的文本块。若正文为空，或去掉开头空白后在首字符命中内置交接/回执/宿主合成 Turn-0 指令信封（如 `# AGENTS.md instructions for `、`<environment_context>`）或 `system_message_regexes`，则将净文置空并判为系统消息。
3. **固定边界代理派发拦截、无人值守轮次判定与真人接管恢复（`agent` / `human`）**：
   - `agent_message_regexes`（在 `config.json` 配置的外层代理转发头或子代理派发头正则）与 `scheduled_first_message_regex` **严格锚定在消息头部固定信封区匹配**（如去掉可选包裹标签后的起始位置），防止真人在消息正文中粘贴、引用或讨论转发头文本时把整条真人消息误判为 `agent`；
   - **无人值守与唤醒轮次判定**：若某条 `role == "user"` 消息在活跃轮次携带 `<turn_presence mode="unattended">` 或 `<turn_presence mode="subscribed_wakeup">`（大小写不敏感），且未被 `system` / `schedule` 规则接管，则默认判为 `author_kind = "agent"`（`mode="human_present"` 或缺省时保持常规人类判定），且 `<turn_presence>` 指令正文始终从 `clean_human_text` 中剥除；
   - **会话首轮 `worker` 识别**：在会话首段（`!IsContinuation`），若 `persona_mode == "worker"` 或 `worker_first_message_regex` 命中跳过系统/合成 Turn-0 后的首条真实用户消息正文，标记 `DetectedWorker = true` 并将该首条消息判为 `author_kind = "agent"`（保留 `CleanText` / `QuotedContext` 供后续真人接管作上下文；无显式绑定模式时将对应 `episodes.mode` 归属为 `"worker"`，且首段失败重试复用首段清洗结果）；
   - 仅将命中代理/无人值守/首轮派发规则的单条消息判为 `author_kind = "agent"`（可用正则命名捕获组 `(?P<parent_ref>...)` 提取来源）；
   - **子线程真人接管恢复**：即使某会话首条由代理、worker 派单或定时任务派出，只要后续轮次未命中头部代理/定时信封与无人值守 `<turn_presence>` 且含真实用户输入，该后续轮次照常判为 `author_kind = "human"`，绝不误杀真人在子会话里的当场拍板。

### Step 3：净荷提取（`clean_human_text`）、尾注整段截除与引用剥离
对判定为 `human`（及需读取任务上下文的 `agent`）的消息按严格顺序执行清洗：
1. **先执行自定义 `scope` 提取再剥后缀**：若 `session_bindings` 缺失且 `config.json` 配置了通用 `scope_extract_regexes`（每项含 `pattern` 与 `scope_template`，如 `$1` 捕获组替换），先在原始消息文本上提取自定义 `scope` 字符串作兜底归属，绝不在剥离尾注后丢失场域线索。
2. **去前缀**。在已解包并判定作者的正文上，按 `strip_prefix_regexes` 剥除客户端固定前缀。
3. **尾注标记整段截除（Tail-Marker Truncation）**：执行 `strip_suffix_markers` 时，在消息尾部区域**从末尾查找任一已知尾注起始标记的最后一次出现位置，命中后将该标记至消息末尾整段截除**（并按需重复直至无匹配尾注标记）——既防止正文中提及某标记字符串时正文被正向 `Index` 腰斩，也防止宿主在已知尾注后新增段落时漏剥残留。
4. **分离折叠历史**。取所有非空 `context_split_markers` 中最后出现的分界线。把此前的历史置于 `quoted_context` 最前面，对此后的当前轮再次去除文本块和前缀。原判真人的当前轮若为空或命中系统头，改判为 `system`，净文置空。
5. **拆分引用与代码噪声入 `quoted_context`**：将以下片段全部拆出存入独立的 `quoted_context` 字段，**不计入 `clean_human_text` 字数，也严禁作为 `human_quote` 候选池**：
   - Markdown 代码围栏（`` ```...``` ``）；
   - `<pasted_content>...</pasted_content>` 与 `<message-quote>...</message-quote>`；
   - Markdown 引用块（行首 `> `）；
   - CLI Slash 命令展开模板文本；
   - 超长日志行（如单行 `> 300` 字符的堆栈、JSON dump 或时间戳日志段）。

宿主扩展只从 `config.json` 读取。所有 `envelope_rules` 和 `scope_extract_regexes` 正则在加载时校验。可选的[社区适配示例](../../examples/adapters/lody.envelope.json)只含 `envelope_rules`，按需合并到配置即可。

### Step 4：单便签级权威确认硬锁、极短拍板双锚点与取代链权威门禁
同一父会话及其派出的 `worker` 子会话可关联为一个工作单元（Episode $E$），但**定论确认权精确到单张便签**：
- **每张 `status_tag == 'decided'` 的 `event_notes`** 与 **每条写入 `slot_rules` 的规则**，必须单独绑定一个 `authority_anchor`：
  1. Go 写入层校验 `authority_anchor` 指向本次输入消息池中 `author_kind == 'human'` 的真实原片消息 `h8c://<node>/<session_key>[@r<rev>]#id<msg_id>`（或终端人工 `cli://`、Hub 已回绑真人的 MCP 操作、已批准 `proposal`、`legacy://`）；
  2. **极短人类拍板（`< 12` 字）双锚点规则**：当确认消息的净长 `utf8.RuneCountInString(clean_human_text) < 12`（如「可以」「按照b吧」「行」「同意」）时：
     - `authority_anchor` 指向该真人确认消息；
     - `human_quote` 强制置空 `""`（避免展示毫无语境的“行”）；
     - `anchors_json` **强制同时纳入「紧邻的前一条助手方案消息锚点 + 该真人确认消息锚点」**，使回溯原文一步看到完整方案与拍板；
  3. **后台提取的非空 `human_quote` 宽容归一化核验**：当 `human_quote` 非空时，Go 层将 `human_quote` 与目标消息的 `clean_human_text` 同做 **Unicode NFKC + 去全部空白字符**（及全半角引号）归一化并做子串判定；若仍非子串，**仅清空 `human_quote = ""` 并记编译告警，保留 `status_tag = 'decided'` 不回滚、不降级**（因为 `authority_anchor` 本身已铁证真实人类在场确认）；
  4. **纯 Worker 提交降级铁律**：若仅有 `worker` / 代理的真实文件改动或 `git commit`，无对应人类消息确认，即使模型输出 `decided`，Go 写入层**强制将其降级为 `implemented_unverified`**（`actor_kind = 'worker'` 或 `'main_agent'`），且严禁自动写入 `slot_rules`；既无落地也无人类确认的强制标 `proposed_unconfirmed`。
- **`supersedes_id` 权威等级门禁**：
  - 新便签声明推翻或修订某条既有有效便签时写入 `supersedes_id`（Go 校验目标存在且非自身）；
  - **只有有效（`retracted = 0 AND redacted = 0`）且 `status_tag == 'decided'` 的新卡**，才能在默认开场与 `h8s recall` 中遮蔽其指向的旧 `decided` 卡；`proposed_unconfirmed` / `implemented_unverified` 严禁遮蔽现行定论！

---

## 三、双通道门控、极短拍板闭环与状态幂等分域日折

为彻底消灭“安静重大拍板得 0 分沉底”与“编译报错刷屏挤占主干”的反转，采用相互解耦的双通道门控与基于 DB 状态的分域日折：

提取分片以 40 条消息、24,000 个净文字符和 60 KiB 实际渲染字节为界，整条消息不拆开。Antigravity 的 `call_mcp_tool` 按内部工具名参与门控，预览显示 `mcp:<server>/<tool>` 或 `mcp:<tool>` 和紧凑的 `Arguments`。门控检查所有调用，每条消息最多展示 24 项，优先保留错误、工作区变更、首尾调用及不同工具，按原顺序输出并注明省略数量。跨分片的两条只读上下文保留原文和锚点，省去已处理的工具预览。

### 通道 A：提取门控（Recall-First —— 宁可多抽短卡，绝不漏掉安静拍板与极短确认）

满足以下任意条件的非静默单元进入 `extract_episode`（其余记 `episodes(status = 'skipped_quiet')`）：
1. **显式记录**：单元内发生过 `h8s_record` 调用；
2. **首句为代理/定时但后续有真人接管**：首条消息为 `agent` 或 `schedule`，且后续出现 **`>= 1` 条 `author_kind == 'human'`** 轮次 → **100% 入场**；
3. **有效人类交流、极短拍板回复或决断转向**：单元内 `author_kind == 'human'` 的 `clean_human_text` 满足任一：
   - 有效人类轮次 `>= 2` 轮；或
   - 累计 `clean_human_text` 净字数 `>= 40` 个 Unicode 字符；或
   - **紧跟在助手提问或列方案轮之后的短人类回复**；或
   - 命中日常极短拍板词模式：`^(行|好|可以|同意|批准|驳回|算了)[。！!]*$|按(照)?\s*[A-Za-z0-9一二三四]`；或
   - 在**任意轮次（含首句 `seq >= 0`）**命中句式级决断转向模式（默认：`决定了|定下来|全停|停掉|放弃|改用|改期|不做了|重来|撤回|(?i:\b(scratch that|abort|cancel all|switch to)\b)`，可在 `config.json` 扩展；**严禁**裸匹配 `是不是 / 要不要 / 等等` 等高频口语疑问词）；
4. **实质改动或工程受挫**：
   - 有真人参与的会话发生真实文件修改、`git commit` 或去重摩擦分 `Friction(E) >= 1.2`；
   - **纯自动 / 纯 `worker` 会话噪音禁令**：**零人类轮次（`human_turns == 0`）的纯自动或纯 `worker` 会话，绝不产出无主 `event_notes` 噪音**——仅当去重摩擦分 `Friction(E) >= 1.2`（或 $N_{\text{uniq\_err}} \ge 2$ / $N_{\text{streak}} \ge 1$）时入场，且只允许沉淀/更新 `marks` 机制印记。

**跨静置窗口续聊自动补读只读上下文**：
- 当一个长会话跨越静置窗口产生新分段（`first_seq > 0`），例如前一分段末尾助手刚列出 A/B/C 三个方案、一小时后真人只回了一句「按照 b 吧」：调用 `extract_episode` 时，Go 层自动从 `source.Reader` 补读**上一分段末尾 `2` 条消息**放入独立的只读 `prior_context` 栏（Prompt 明令**禁止为 `prior_context` 重复提取旧便签，仅用于消解“按 B 吧”指代内容及提供前一条助手方案锚点**）。

### 通道 B：去重摩擦分 `Friction(E)`（捕捉真撞墙与痛觉沉淀）

先剔除检索工具自身（`h8s_recall`、`h8c_search`、`h8c_show`）防回音，并忽略常规非致命探测返回（如单次 `grep` / `rg` 未命中返回 exit 1）：

$$\text{Friction}(E) = F_{\text{err}}(E) + F_{\text{corr}}(E) \quad \in [0,\; 6.5]$$

1. **去重碰壁项 $F_{\text{err}}$**：按 `(tool_name, normalized_error_signature)` 去重统计，防止同一条报错重试 20 次刷爆分数：
   $$F_{\text{err}} = \min\Big(3.0,\; 0.35 \times N_{\text{uniq\_err}} + 0.85 \times N_{\text{streak}}\Big)$$
   - $N_{\text{uniq\_err}}$：单元内（含关联 `worker` 子会话）不同 `(tool, error_signature)` 的报错种类数；
   - $N_{\text{streak}}$：同一 `(tool, error_signature)` 连续撞墙 $\ge 2$ 次的受挫串个数。
2. **人类中途纠偏/转向项 $F_{\text{corr}}$**：
   $$F_{\text{corr}} = \min\Big(3.5,\; 1.2 \times N_{\text{redirect}}\Big)$$
   - $N_{\text{redirect}}$：`seq > 0` 的 `clean_human_text` 命中句式级纠偏/否定转向模式（严禁裸匹配 `是不是 / 要不要 / 等等`）的轮次数；$N_{\text{redirect}} \ge 1$ 时在 `episodes` 记 `has_human_redirect = 1` 供 Stage 2 碰撞计数使用。

**子会话痛觉回传与防漂移并键**：只要关联的 `interactive` 或 `worker` 子会话出现 $N_{\text{uniq\_err}} \ge 2$ 或 $N_{\text{streak}} \ge 1$，有真人参与的单元将撞墙特征写入 `pain_summary`、无真人 `worker` 单元仅沉淀 `marks`（初始效价 $-\min(1.0, 0.3 + 0.15 N_{\text{uniq\_err}} + 0.2 N_{\text{streak}})$）。Go 写入层对 `trigger_key` 归一化并计算与已有 `marks` 的 `match_tokens` Jaccard 相似度，**`>= 0.5` 自动并入旧键**。

### 状态幂等、按 `(day_local, domain)` 分域日折（`fold_trunk`）

- **完全基于 DB 状态判定（分离“覆盖判定”与“展示活跃态”，消除周折后重折与撤回脏留存）**：
  - 每次 Stage 1 直接查 `spine.db` 找出全部待折 **`(day_local, domain)`** 分组，触发条件为满足以下任一：
    1. **新增未覆盖便签**：存在有效（`retracted = 0 AND redacted = 0`）且未被任何**未取代、未脱敏 `L0` 节点**（`level = 0 AND superseded_by IS NULL AND redacted = 0`——注意**不要求** `folded_into IS NULL`，从而保证旧 `L0` 被周折进 `L1` 后依然维持对底层便签的已覆盖关系，绝不触发死循环重折！）的 `covered_ids_json` 覆盖的 `event_notes`；
    2. **撤回标脏重折**：某条未取代、未脱敏 `L0` 的 `covered_ids_json` 中包含了后来被标为 `retracted = 1` 的便签（若该日该域已无剩余有效便签，则直接将该旧 `L0` 标记取代退场，无需调模型）。
  - 对每个待折 `(day_local, domain)` 分组，读取该日该域**全部**当前有效 `event_notes` 摘要，按各 **`domain` 独立调用** `fold_trunk`，产出该日该域 **`1 ~ 3` 条**无主语干练纪实 `L0` 节点（`<= 140` 字，无 `voice` 列，优先保留人类方向性拍板与重大转折）；
  - 在**同一 SQLite 事务**内插入新 `L0` 节点（`covered_ids_json` 记入全部被覆盖的 `event_notes.id`），并把该 `(day_local, domain)` 下此前已有的未取代旧 `L0` 批量更新 **`superseded_by = <new_l0_id>`**（若所在自然周已有活跃 `L1`，同步重折该周同域 `L1`），保证日内多次编译永不叠罗汉、崩溃重启 100% 幂等补齐。
- **周折 `L1` / 月折 `L2` 锚点继承**：到期折叠 `L1`（`> 14d` 未钉选 `L0`）与 `L2`（`> 90d` `L1`）同样按各 `domain` 独立执行；生成的 `L1 / L2` 节点 `anchors_json` 必须继承底层代表性叶子原片锚点（`h8c://...#id<N>` / `git://...` / `legacy://...`），`covered_ids_json` 记录被覆盖的下层节点 ID 供级联脱敏追踪。

---

## 四、双时间轴防倒灌、MCP 延迟回绑与原地脱敏级联

### 1. 发现顺序与业务时间分离
- `episodes` 按会话记录 `(first_seq, last_seq, last_msg_time)`，离线移动设备晚几天同步上来的旧会话必然被 `ScanCandidates` 捕获；
- `event_notes.occurred_at` 取决策/事件对应消息的真实时间戳（按实例配置时区换算得 `day_local`），严禁用编译时刻 `time.Now()` 冒充；
- 补录历史日若所在自然周已完成 `L1` 周折，则触发该周同域的补充节点或取代周折，不污染近两日主干。

### 2. `slot_rules` 拍板真时 `decided_at > 0` 幂等 Upsert、等时退役优先与 `retract` 退役
- `slot_rules.decided_at` 必须取**拍板那条消息或操作本身的真实时间戳**（Go 层拒绝新建 `decided_at <= 0` 的规则；当 `WHERE` 单调条件不满足被跳过时，显式 `op` 记入 `processed_ops(status='rejected', reason='stale_decided_at')`）：
```sql
INSERT INTO slot_rules (
  slot_key, domain, category, scope_filter, statement, premise,
  previous_statement, authority_anchor, decided_at, active
) VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?, 1)
ON CONFLICT(slot_key) DO UPDATE SET
  previous_statement = CASE
    WHEN excluded.domain <> slot_rules.domain THEN NULL
    WHEN excluded.statement <> slot_rules.statement THEN slot_rules.statement
    ELSE slot_rules.previous_statement
  END,
  domain           = excluded.domain,
  category         = excluded.category,
  scope_filter     = excluded.scope_filter,
  statement        = excluded.statement,
  premise          = excluded.premise,
  authority_anchor = excluded.authority_anchor,
  decided_at       = excluded.decided_at,
  active           = 1
WHERE excluded.decided_at > 0
  AND (
    excluded.decided_at > slot_rules.decided_at
    OR (excluded.decided_at = slot_rules.decided_at AND slot_rules.active = 1)
  );
```
- **规则退役（`retract` 作用对象 `slot:<slot_key>`）**：
```sql
UPDATE slot_rules
SET active = 0,
    authority_anchor = ?,
    decided_at = ?
WHERE slot_key = ?
  AND ? > 0
  AND ? >= decided_at;
```
- 效果保障：① 同域 `A -> B` 时 `previous_statement` 记为 `A`；② 同句重放 `B` 时 `previous_statement` 仍保 `A`；③ 同毫秒内 `retract` 置 `active = 0` 后，同时间戳旧写入重放被 `AND slot_rules.active = 1` 拦截，严格保证**等时退役优先**；④ 写入严格更晚 `decided_at > slot_rules.decided_at` 的新规 `C` 时 `active` 正常复活为 `1` 并刷新 `domain / category / scope_filter`。
- **防键名漂移**。`extract_episode` 与 `iterate_subject` 都接收当前全量活跃 `slot_rules`（`<= 80`）。前者接收 `marks` 键目录，后者按下文的优先级选取至多 32 条印记。后台 `extract_episode` 只允许更新已有 `redline / intentional`，禁止静默新建。

### 3. MCP 原始操作核验与六小时期限

人工终端 `origin=cli` 沿用 `cli://` 即时处理。MCP 的 `@t` 是临时定位信息。Stage 0 先处理同批 Hook，再依次核验每个操作。单机同步只把这类操作放入收件箱，和远端同步一样保留第一次收到的 `received_at`。仅编译阶段可读原片，热路径不访问归档。

1. **先确定调用。** 已绑定的连接只能在本会话内核验。旧版提示和占位身份由可选的 `source.RecordLocator` 按稳定节点 ID 与随机 `op_id` 查找。内置适配器只走 `control.sock` 的 `GET /v1/sessions/search?node=…&q=…`，候选来源不支持搜索时完整枚举。命中摘要没有授权效力。搜索须报告目标节点的 `nodes[].id`（兼容 `node_id`）及完整的 `live` 或 `archive` 覆盖。缺节点、仅 `copies`、`none`、`partial`、超过上限或 `scanned_since` 晚于写入时刻均待核。重读 `/v1/sessions/messages`，检查节点、会话、消息地址、完整性和唯一性。同批缓存低于命中修订号时重读。后续轮次推进修订号后，只要每个命中仍在原地址且含该操作 ID，便可继续核验。同一个操作在召回结果、历史叙述或其他工具里出现，不算写入。
2. **核对成功回执。** 仅接受助手的直接 `h8s_record` 工具调用或真实的 MCP 转发封装。解开嵌套 JSON 字符串和完成日志前缀，对照回执中的操作 ID、动作、临时锚点与请求中的目标键、正文、引文、提案版本和批复动作。失败调用不能作为证据。整批、命中消息或授权证据不全时保持待核。输入和输出共用截断标记，截断调用不能作为核准证据。对截断的记录调用或工具名无法还原的转发调用，只有完整 JSON 输出能排除关联。记录回执须明确指向另一笔操作，未知工具的转发结果须不含本笔 `op_id`。空输出、半截输出或含本笔 `op_id` 的截断结果仍待核。同一可信调用 ID 的输出互相矛盾时，无论是否截断都须待核。无关工具或其他轮次长正文的截断不影响完整回执。普通 `exec`、`wait` 的命令文本和输出均无回执效力。只有上游归档提供独立的结构化 MCP 调用才可核验。若客户端省略输出，只有同时具备已确认调用者、同会话绑定、参数匹配和独立的调用边界才可继续。适配器可将同一唯一的字符串调用 ID（至少 16 字节）作为 JSON-RPC 请求 ID 和归档的 `call` 字段。队列只记摘要。普通数字请求序号和引文都不提供这个能力。
3. **再判断权限。** 显式遗忘、`off`、编译器内部或被忽略会话不能提供来源。worker 和归档标记的子会话不能提供真人授权。交接只需证明调用来源，锚点取包含该调用的助手消息。其余操作以该调用所在消息为界，在前缀中执行全轮信封清洗，只核对最近的真人回合。后续消息不参与，时间容差不用于选择授权人。长回复中的引文按规范化子串及 ASCII 词边界核对，跨会话纠正时保留 8 字的有效引文下限。非定论便签没有引文时只绑定最近真人回合，即使指令很短也不作拍板处理。短确认向前跳过系统、工具、元数据与旁链消息，必须在下一个真人、派单或定时回合之前找到紧邻的主链助手方案。该方案需要提及目标，提供引文时还要整句相符，写便签时清空短引文并保留双锚点。单调时钟取拍板消息的实际时间。
4. **同时校正归属。** `note` 与 `handoff` 分别记录 `scope_inferred`、`domain_inferred`，`rule` 记录 `domain_inferred`。只用已证实来源的绑定修正推断值，无需找到旧绑定。同一个原生键重入时，已由 Hook 确认且实际回执同源的写入沿用调用当时的场域和域，后一次重入不能改变之前待核内容的去向。已绑定操作还须检查调用当代的关闭回执。即使当前代已经重新开启，已关闭代的待核操作仍然拒绝。无可信代次的操作先按回执确认实际来源，若该来源有关闭记录且写入不晚于重新绑定，也不核准。重开不会移除遗忘墓碑或恢复已擦除内容。关闭、遗忘和 worker 限制始终作用于实际来源，旧版未证实的提示键不作为拒绝的依据。没有标志的存量字段按显式值处理。目标必须满足原连接上限、来源场域和目标场域的可见性。归属缺失时不发布。
5. **区分排队和终态。** 扫描失败、原片不全或缺少来源时，保留入箱文件，不写终态。两个合规调用指向同一操作会被拒绝为 `ambiguous_record_receipt`。已定位调用却没有授权时拒绝为 `missing_human_authority`。自收件满 6 小时仍未处理的操作拒绝为 `source_verification_timeout`，即使此时才见到回执也不再核准。离线创建时间不消耗这六小时。终态为 `processed_ops.applied` 或 `rejected`，边缘依据安装后的快照对账。

### 4. 消费 `h8c` 显式遗忘的原地脱敏、全表级联与 10 表快照导出
- `ScanForgotten()` **仅识别 `session_state.purged = 1`（及本机 `pending_forget = 1`）**，绝不误判源端 30 天常规清理（`deleted = 1` / `gone = 1`）；
- 对命中的遗忘会话或锚点，在开启 `PRAGMA secure_delete = ON` 的同一编译事务内执行五级清理：
  1. **墓碑登记**：写入会话级/锚点级 `tombstones`，防止后续重编译诈尸；
  2. **原地擦除便签与 `L0` 主干**：利用单向脱敏通道（`old.redacted = 0 -> new.redacted = 1`），在同一 `UPDATE` 中把命中的 `event_notes`（文本覆写为 `'[redacted]'` 或 `''`、`authority_anchor = NULL`、`anchors_json = '[]'`、`retracted_reason = ''`）与 `L0` `trunk_nodes`（`summary_text = '[redacted]'`、`anchors_json = '[]'`、`pinned = 0`）原地擦除；
  3. **派生与关联表全量级联清理**：
     - 沿 `trunk_nodes.covered_ids_json` 递归查找覆盖了被擦除便签或下层节点的 `L1 / L2` 折叠主干执行原地脱敏，**同时将该 `L1 / L2` 下其余未脱敏兄弟子节点的 `folded_into` 重置为 `NULL`**，使其重新参与展示或重折，避免整周/整月无辜主干消失；
     - 对 `authority_anchor` 命中遗忘源的 `slot_rules`，将其停用并擦除文本（`active = 0, statement = '[redacted]', premise = '', previous_statement = NULL`；若仅历史值来自该会话则清空 `previous_statement = NULL`）；
     - 将引用被擦除便签或遗忘源的 `proposals` 置 `status = 'expired'` 并清空 `summary = '[redacted]', payload_json = '{}', anchors_json = '[]'`；从 `open_works / threads / marks` 的锚点集中剪除失效锚点（若剪除后锚点集为空则删除该派生行），并同步删除编译器内部表 `core_diffs` 中引用该证据的审计 diff 行；
     - 若 `core_files`（`self.md` / `counterpart.md`）某行引用了被擦除的 `note://<id>`，记入编译告警并在修订前暂停向外部边缘发布含该行的心核变更；
  4. **导出物理 10 表只读快照（消除内部表外泄与 `sha256` 自指）**：Hub 先执行 `VACUUM INTO '<raw_tmp>'`，随后在 `<raw_tmp>` 上执行 `DROP TABLE core_diffs; DROP TABLE session_bindings; DROP TABLE episodes; DROP TABLE tombstones; VACUUM; PRAGMA journal_mode = DELETE;`，确保导出的快照**物理上严格只包含 10 张快照契约表**；对关闭后的快照文件执行 **`fsync + PRAGMA quick_check (== ok)`** 并计算文件字节 `sha256` 写入 `latest.meta.json`（库内 `meta` 只存 `schema_version / min_reader_version / epoch / rev`，不写自指文件哈希），同时原子更新 Hub 本机 `~/.cache/hebi8-spine/snapshot.db` 并对账清理本机 `outbox.jsonl`。

---

## 五、三段式 `h8s compile` 与碰撞驱动三环自迭代（`iterate_subject`）

彻底删除按空闲天数（`days_idle`）触发的独立 `h8s wake`、`wake_state` 表与空醒退避倍率，全部收归同一单写者锁（`compile.lock`）内的**三段式 `h8s compile`**（支持 `--stage0-only` 快速落账模式）：

### Stage 0：0-LLM 确定性快速落账与逆熵收口（收到新 `inbox/` 文件后 `<= 60s` 内执行，毫秒级）
1. **同步解耦**：Hub 端 `h8s stdio-sync`（或 `h8s serve-sync`）收到边缘 `outbox` 后，**只做一件事——按 `op_id` 原子写入 `$H8S_DATA_DIR/inbox/<op_id>.json`**（绝不等待或抢占 `compile.lock`）；
2. **消费就绪操作**：Hub 守护循环检测到新 `inbox/` 文件（或本机 `outbox.jsonl` 有新增）后，获取 `compile.lock` 执行 Stage 0：
   - 跳过已在 `processed_ops` 中的重复 `op_id`（幂等）；
   - 消费就绪的 `session_bind`、`handoff`、`rule`、`note`、`retract`、`proposal`（批复 `verdict = "approve"` 时校验 `expected_created_at` 与目标规则未漂移后同事务原子应用 `payload_json`）、`core_edit`；
   - 对原片或归属尚未到位的全部 MCP `@t<unix_ms>` 操作保留在 `inbox/` 中等待回绑（收件满 6 小时转 `rejected`）；
   - 无论成功应用还是校验拒绝（超预算、缺人类权威、目标过期、凭据拦截），均落盘 `processed_ops(op_id, kind, status='applied'|'rejected', reason, processed_at)`，彻底消灭毒 `op`；
   - 若晚到的 `session_bind` 权威 `scope / persona_mode` 推翻了先前兜底归属，按 Section I.2 修正；
3. **三张动态开场表自动逆熵收口（0-LLM 确定性推进）**：
   - `open_works`：`status = 'open'` 且 `now - updated_at > 14d` → 自动归档为 `status = 'done'`（`> 72h` 在 `h8s open` 自动降权并标 `[陈旧 >72h]`）；
   - `proposals`：`status = 'pending'` 且 `now - created_at > 14d` → 自动置 `status = 'expired'`；
   - `threads`：`status = 'open'` 且 `now - updated_at > 30d` 无新证据 → 自动置 `status = 'dormant'`；
4. 若本轮 Stage 0 有任何状态变更，递增 `meta['rev']` 并导出经 `fsync + quick_check + sha256` 校验的新快照，使跨机交接与人工拍板规则在 1 分钟内全网同步。

### Stage 1：增量原片提取与状态幂等分域日折
1. 消费 `Reader.ScanForgotten()` 执行原地脱敏与级联清理，并复检 `inbox/` 中等待原片回绑的 MCP 权威操作；
2. 按 `episodes` 扫描静置候选会话 → 通过 `control.sock` 分页读消息 → 全轮次信封清洗 → 双通道门控 → `extract_episode`（跨窗口分段自动补读前段末 2 条只读上下文，凭据命中原地打码 `[REDACTED_SECRET]`）落盘 `event_notes` / `marks` / 已有规则更新；**每处理完一个工作单元间隙，在同一进程与 `compile.lock` 内顺手调用一次 Stage 0 消费新入箱 `inbox/` 文件并刷新快照**，确保多单元长编译期间 Stage 0 `<= 60s` 快速落账承诺永不被饿死；
3. 按 DB 覆盖与撤回标脏状态查出全部待折 `(day_local, domain)` 分组，按各 `domain` 独立执行 `fold_trunk`（同事务插入新 `L0` 并批量 `superseded_by` 旧 `L0`）及到期自然周 `L1` / 自然月 `L2` 折叠。

### Stage 2：碰撞驱动的三环自迭代（`iterate_subject`，仅 `enable_self_iteration = true`）

- **纯状态 SQL 碰撞触发门控（0 Token 检查，无真碰撞绝不调用模型）**：
  若 `meta['stage2_backoff_until']` 晚于当前时间则跳过。试运行仅报告触发状态。读取 `last_iter = CAST(COALESCE((SELECT v FROM meta WHERE k = 'last_iteration_at'), '0') AS INTEGER)`，**仅当以下 3 条纯状态 SQL 中任一条达标**时，才发起 **1 次** `iterate_subject` 调用（若三天没人说话或无新碰撞：满足数为 0，**0 Token 直接跳过，零空闲空醒**）：
  ```sql
  -- 条件 ①：新增有效决断或踩坑便签 >= 4 条
  SELECT COUNT(*) FROM event_notes
  WHERE sealed_at > :last_iter
    AND retracted = 0 AND redacted = 0
    AND (status_tag = 'decided' OR kind = 'pitfall');

  -- 条件 ②：新增含人类中途纠偏/转向的已编译工作单元 >= 2 个
  SELECT COUNT(*) FROM episodes
  WHERE updated_at > :last_iter
    AND status = 'compiled'
    AND has_human_redirect = 1;

  -- 条件 ③：存在自上次迭代后新增命中且累计 hit_count >= 3 的自身摩擦印记
  --         （且 Go 层核验距上次为该 trigger_key 生成提案后有新增命中，且同 target_key 不处于驳回 7 天冷却期）
  SELECT COUNT(*) FROM marks
  WHERE last_hit_at > :last_iter
    AND is_self_friction = 1
    AND hit_count >= 3;
  ```
- **显式能力标志注入与单子项剥离事务提交**：
  - 调用 `iterate_subject` 前，Go 层按冷却锁与当前配额算出并显式向 Prompt 注入三个布尔/整数标志：**`self_edit_allowed`**、**`counterpart_edit_allowed`**、**`remaining_proposal_slots`**。`persona_core = false` 或 `craft` 模式下两项心核权限均关闭。`root.md` 始终只读，即使没有初始化也不能由 Stage 2 创建。
  - 在上次水位之后封存的有效便签中，优先选定论或踩坑，再按封存时间和 ID 降序取至多 32 条，按封存时间和 ID 升序展示。从其余有效便签中补充至多 30 条本地日期早于今天的定论或踩坑，优先覆盖不同日期。首次迭代和大量补录时也能引用往日证据。每条便签均提供可核验的 `note://` 引用。
  - 印记优先选累计命中至少 3 次的自身摩擦，再按最近命中时间降序、键名升序取至多 32 条。新便签和印记的 `anchors` 数组仅展示前两个锚点，证据校验仍查主库完整记录。规则目录含前提，提案目录含待决项与驳回冷却中的目标键。
  - 单次调用闭环三层自迭代：
    1. **环 ① · 认知假设自迭代（`threads`，活跃 `open <= 5`，标注 `domain`）**：先拿本批新便签逐条核验全部 `open` `threads.falsify_if`，命中反例当场标 `falsified` 认错结案，命中预期标 `confirmed`；在配额内可立新 `thread`；
    2. **环 ② · 双轴心核新陈代谢（`core_files` 的 `self.md` / `counterpart.md`）**：受 Go 唯一配额层硬字数（`350 / 450`）、单次改动 `<= 2` 行、冷却锁（`72h / 24h`）、`>= 2` 跨日 `note://` 锚点及 `core_files` 反腐化 + 凭据正则硬闸约束，同步写 `core_diffs`。每个文件每轮至多改一次，逐条新增或改写的非空、非标题行和 `evidence_anchors` 各自都要引用至少两天的便签。所有引用均须指向未撤回、未脱敏的实体便签。
    3. **环 ③ · 痛觉泛化与调整提案（`marks` + `proposals`，活跃 `pending <= 2`，标注 `domain`、`kind`、`reason`）**：原位细化已有机制印记，保留 `hit_count` 和 `last_hit_at`。在前提证伪（`premise_falsified`）、稳定模式浮现（`stable_pattern`）或自身摩擦达标（`self_friction`）时产出带结构化 `payload_json` 的提案（同 `target_key` 被驳回后 `7` 天内禁止重复提案）；
  - **提交**。五组输出均为必填数组。提案的 `payload` 采用固定七个字符串字段，未用字段填空串。Go 层按动作提取对应字段，预检目标规则、配额与红线预算。每个子项使用独立 `SAVEPOINT`，违规项回滚并记 `stage2_item_stripped`。合规变更与 `last_iteration_at` 的推进、失败次数和退避时间的清零在同一事务内提交。仅有业务变更时才将 `rev` 增加一次。
  - **水位与故障退避**。Stage 1 结束后、检查碰撞前取时，成功时以此时间推进迭代水位。生成失败或整批输出无法解析时记录 `stage2_error`，保留原水位，单独递增 `stage2_fail_streak`。从实际失败时刻起计算 `stage2_backoff_until`，依次退避 5、15、30、60 分钟，后续以 60 分钟为上限。此前已提交的变更照常导出。

Stage 1 / Stage 2 有变更完成后，按 §IV.4 导出物理 10 表只读快照（`VACUUM INTO` + `DROP` 4 张内部表 + `VACUUM` + `journal_mode=DELETE` + `fsync + PRAGMA quick_check`），压缩更新 `snapshots/latest.db.zst` 与 `snapshots/latest.meta.json`，并同步刷新 Hub 本机 `snapshot.db`。

---

## 六、抽象 `llm` 调用层设计（`internal/llm`）

### 1. 无状态单轮结构化接口

全系统所有实时热路径（`h8s open`、`h8s hook`、`h8s recall`、`h8s record`、`h8s sync`）与 Stage 0 **100% 零 LLM**；冷路径（Stage 1/2）全部是单轮「确定性输入包 + 严格 JSON Schema → 结构化 JSON → Go 硬护栏校验落库」。不引入任何厂商 SDK，仅定义薄接口：

```go
package llm

type Generator interface {
    GenerateJSON(ctx context.Context, req Request) (Response, error)
}

type Request struct {
    TaskName    string          // "extract_episode" | "fold_trunk" | "iterate_subject"
    System      string          // 首行强制硬编码 <!-- h8s:compiler-internal --> 不可关闭哨兵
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

### 2. 两个内置零依赖驱动、单模型默认配置与 `exec` 子进程协议

内置 **2 个纯 Go 标准库零依赖驱动**，并采用**默认单模型配置块**（同一实例用同一主力模型跑提取、日折与自迭代，保持配置极简与文风一致）：

1. **`exec`（本机 CLI / 外部封装脚本标准驱动）**：
   - **子进程标准契约**：Go 通过 `os/exec` 启动配置的 `command`，将序列化后的 **`llm.Request` JSON 写入子进程 `stdin`**；从 **`stdout` 读取严格结构化 JSON**（支持直接返回符合 `JSONSchema` 的纯业务 JSON，或返回 `{"raw_json": {...}, "model_id": "...", "input_tokens": N, "output_tokens": M}` 包装对象；特定外部 CLI 的参数传参或响应解包全部由外部 wrapper 脚本自行适配，不耦合进 `spine` 核心）；若进程返回非零退出码，读取 `stderr` 作为诊断错误返回。
   - **硬锁防自编译死循环**：`exec` 驱动固定向子进程环境注入 **`H8S_MODE=off`**（关闭开场输出），且所有编译任务的 `System` / `Prompt` 首行由核心代码硬编码不可关闭的 **`<!-- h8s:compiler-internal -->`** 哨兵；Step 1 遇到两者之一即无条件静默跳过，彻底掐断外部 CLI 会话被原片源收录后造成自编译死循环。
2. **`openai_compat`（标准 OpenAI 兼容 HTTP 驱动）**：
   - 通过标准库 `net/http` 调用标准 OpenAI 兼容 `json_schema` 接口，一行 `base_url` 通吃 OpenAI、OpenAI 兼容云端点、OpenRouter 及本地 Ollama / vLLM / llama.cpp。

```json
{
  "profile": "companion",
  "topology": "hub-edge",
  "timezone": "Asia/Tokyo",
  "domains": ["work", "life"],
  "default_domain": "life",
  "source": {
    "driver": "h8c",
    "since": "2026-12-01T00:00:00+09:00"
  },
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
| **`extract_episode`** | Stage 1：非静默会话命中通道 A 提取门控 | 清洗后的消息序列（标明 `author_kind` 与 `h8c://<node>/<session_key>#id<N>` 锚点；`first_seq > 0` 时附前段末 2 条只读 `prior_context`）+ 文件改动/提交与去重报错摘要 + **当前全量活跃 `slot_rules`（`<=80`）与 `marks` 键目录** + 同 `scope` 近期有效便签摘要 | `{ notes: [{ ..., domain }], rule_updates: [...], marks: [...] }` | 校验锚点来自候选池；**`domain` 由 Go 按会话绑定确定性路由覆盖/钳制于当前场域允许的 `config.domains` 子集内**（不盲信模型猜测）；零人类轮次纯自动/worker 禁止产 `event_notes`；每张 `decided` 与规则更新强检人类 `authority_anchor`（`< 12` 字置空 `human_quote` 并强制双锚点；非空 `human_quote` NFKC 去空白不匹配仅清空记告警不降级）；纯 worker 提交强降 `implemented_unverified`；禁止新建 `redline/intentional`；`marks` 归一化+Jaccard `>=0.5` 并键；凭据命中原地打码 `[REDACTED_SECRET]` |
| **`fold_trunk`** | Stage 1：DB 查出存在未被活跃 `L0` 覆盖的有效 `event_notes` 的 `(day_local, domain)`（或到期 `L1/L2`） | **该日该域全部有效 `event_notes` 摘要整批输入**（或待折下层同域 `trunk_nodes`） | `{ nodes: [{ summary_text, anchors, covered_ids }] }`（每日每域 `1~3` 条无主语纪实 `L0`） | 校验条数 `1~3`、Go 配额字符上限（`140/260/350`）、`anchors` 为合法原片锚点（`L1/L2` 继承代表性叶子锚点）、凭据打码；同事务插入新 `L0` 并批量 `superseded_by` 旧活跃 `L0` |
| **`iterate_subject`** | Stage 2：纯状态 SQL 达标且 `enable_self_iteration = true` | 当前 `core_files` + 显式能力标志（`self_edit_allowed` / `counterpart_edit_allowed` / `remaining_proposal_slots`）+ 本批新增有效 `event_notes` 与跨日证据目录 + 当前活跃 `threads`（`<=5`）+ 活跃 `slot_rules` 与 `marks` + 当前 `pending` `proposals` | `{ thread_updates: [...], new_threads: [...], core_edits: [...], mark_upgrades: [...], proposals: [{ domain, kind, reason, target_key, summary, payload, anchors }] }` | Go 配额校验（`open threads <= 5`、`falsify_if` 非空、`core` `350/450` 字 + `<=2` 行 + 冷却 + `>=2` 跨日 `note://` + `core_files` 反腐化正则、`pending proposals <= 2` + 7 天驳回冷却）；**违规子项单子项剥离记日志**，合规子项连同 `meta['rev']` 与 `meta['last_iteration_at']` 同事务提交 |

**临时故障与单元重试**。HTTP 429、502、503、504，临时网络错误、模型调用超时及明确的限流、过载、额度耗尽信号会终止本轮后续模型调用。提取和折叠分别只记一次 `llm_transient_abort` 或 `fold_trunk_transient_abort` 并返回警告。未完成部分不增加 `retry_count`，不进入隔离，也不推进会话水位。已提交的分片和 Stage 0 变更照常导出。非法输入、结构错误等单元级失败仍按三次重试规则隔离。
