# 02 编译生命周期、防污染门控与抽象 `llm` 调用层

本篇定义原始会话如何一步步变成 [01-content-structure.md](01-content-structure.md) 中的六块结构，以及全系统唯一用到大模型的抽象调用层。核心原则是：**能用纯确定性算术和状态机锁死的地方（身份剥离、意外分筛选、防倒灌、唤醒阈值、格式护栏）绝不交给模型自由发挥；模型只做高度受限的单轮结构化压缩。**

---

## 一、抽象原片读取层（`source.Reader`）

`spine` 不关心底层对话是怎么录下来的，只通过只读游标接口消费增量会话与消息：

```go
type Reader interface {
    SourceID() string
    // ScanUpdated 按单调递增游标返回自 afterRev 以来有新增/更新的会话元信息与当前 epoch
    ScanUpdated(ctx context.Context, afterRev int64) (epoch string, batch []RawSessionMeta, nextRev int64, err error)
    // LoadMessages 按需加载单个会话的有序消息与结构化工具调用记录
    LoadMessages(ctx context.Context, sessionRef string) ([]RawMessage, error)
}
```

内置两个纯 Go 只读实现：
1. **`h8c` 适配器（默认首选）**：直读 `h8c` SQLite 库（`mode=ro&_pragma=busy_timeout(3000)`）或本地 `control.sock`，利用 `archive_rev`（中心归档节点）或本地 `rev` 做增量扫描，并检测 `epoch / feed_epoch` 旋转。
2. **`jsonl` 目录适配器**：扫描指定目录下的标准会话 JSONL 文件，供尚未部署 `h8c` 的独立环境直接使用。

---

## 二、可配置信封剥离流水线（防代理传话与机器提示词污染）

为实现 **G2（绝不把代理转发或系统注入炼成假事实）**，所有 `role == "user"` 的原始消息在进入意外度计算与 LLM 提炼前，必须经过**零 LLM 四步清洗器**：

### Step 1：会话级静默跳过
满足以下任一条件的会话直接推进游标跳过，0 开销：
- `deleted == true` 或有效消息数为 `0`；
- `session.app` 命中配置中的 `ignore_apps`（如健康探针、纯定时抓取器）；
- 首条消息命中配置中的 `ignore_first_message_regex`（如自动化批处理固定前缀 `^TASK:\s*`）。

### Step 2：父子派发谱系与定时触发识别
检查 `seq == 0` 的首条消息：
1. **代理派发子会话（`delegated_child`）**：命中编排器派发头规则（内置支持 ACP / Lody / Subagent 派发信封并提取 `parent_session_id`）→ 该会话标记为 `is_delegated_child = true`，首条任务书标记为 `author_kind = "agent"`（即便任务书里引用了人类的话，也绝不当作新的本人拍板）。
2. **定时触发会话（`scheduled`）**：命中定时任务模板头规则 → 首条提示词标记为 `author_kind = "schedule"`；但若后续轮次（`seq > 0`）出现真实人类回复，后续轮次正常按 `human` 处理。

### Step 3：单条消息信封剥离（内置宿主预设 + 用户自定义规则）
对剩余的 `role == "user"` 消息依次执行配置的 `EnvelopeRules`：
1. **整条剔除**：`kind == "meta"`、`sidechain != ""`，或匹配子任务回执头、上下文交接封条（Handoff / Rollover Seal）、系统通知块（`<SYSTEM_MESSAGE>`）的消息，标记为 `author_kind = "system"`。
2. **提取净荷（`clean_human_text`）**：
   - 若配置了包裹标签（如 `<USER_REQUEST>...</USER_REQUEST>`），仅截取标签内部；
   - 按 `strip_prefix_regexes` 剥除客户端固定前置门控文本；
   - 按 `strip_suffix_markers` 截断丢弃客户端追加在消息末尾的工具说明或工作区规则尾块；
   - 将引用块（如 `<message-quote>...</message-quote>`）拆入独立的 `quoted_context` 字段，剩余部分即为 100% 纯净的使用者本人原话 `clean_human_text`。

### Step 4：定论归属代码硬锁
- 同一父会话及其派出的 `is_delegated_child` 子会话归并为一个**工作单元（Episode $E$）**。
- **硬拦截**：若单元 $E$ 内没有任何非空 `clean_human_text` 确认，也没有关联的真实 Git commit 锚点，即使 LLM 输出了 `status_tag = "decided"`，Go 落盘层也**强制将其降级改写为 `"proposed_unconfirmed"`**，并禁止其写入 `slot_rules` 或触发 `core/` 修改。

---

## 三、纯算术意外分（`Surprise Score`）与子会话痛觉回传

人类与生物大脑只对**「预期违背（Prediction Error）」**分配长期记忆权重。`spine` 在工作单元 $E$ 静置满窗口（默认 `45 分钟` 无新消息，或到达每日编译时刻）后，先剔除记忆查询工具自身（`h8s_recall`、`h8c_search`、`h8c_show`）防止检索回音室自激，再用纯算术公式算出 $E$ 的意外分：

$$\text{Surprise}(E) = F_{\text{err}}(E) + F_{\text{corr}}(E) + F_{\text{span}}(E) + F_{\text{dec}}(E) \quad \in [0,\; 9.5]$$

1. **碰壁与连续受挫项 $F_{\text{err}}$**（区分单次探测失败与假设撞墙）：
   $$F_{\text{err}} = \min\Big(3.0,\; 0.25 \times N_{\text{err}} + 0.85 \times N_{\text{streak}}\Big)$$
   - $N_{\text{err}}$：单元内（含全部子会话）工具调用 `error == true` 的总数；
   - $N_{\text{streak}}$：同一工具或同一目标路径连续报错 $\ge 2$ 次的受挫串个数。
2. **人类中途纠偏/转向项 $F_{\text{corr}}$**：
   $$F_{\text{corr}} = \min\Big(3.5,\; 1.2 \times N_{\text{redirect}}\Big)$$
   - $N_{\text{redirect}}$：`seq > 0` 的 `clean_human_text` 命中转向/否定词表（内置中英默认词簇：如 `不对 / 不是 / 算了 / 等等 / 先别 / 反了 / 重来 / 不要 / wait / no, / scratch that / revert`，可在配置中扩展）的轮次数。
3. **战线异常拉长项 $F_{\text{span}}$**：
   $$F_{\text{span}} = \max\left(0.0,\; \min\left(2.0,\; \ln\frac{N_{\text{calls}} + 1}{M_{\text{scope}} + 12}\right)\right)$$
   - $N_{\text{calls}}$ 为单元总工具调用数，$M_{\text{scope}}$ 为该 `scope` 近 30 天单元调用数的中位数（冷启动默认 `20`）。
4. **实质落地拍板项 $F_{\text{dec}}$**：
   - 单元内存在实际文件修改记录且 `clean_human_text` 累计有效字符 $> 80$ 时取 $1.0$，否则为 $0$。

**由 `Surprise(E)` 驱动的三级分流**：
- **静默沉底（`Surprise < 1.2` 且无显式拍板信号）**：顺风顺水的日常格式修改或跑腿查询，不调 LLM、不建便签、不进主干（原片留在外部源随时可搜）。
- **封存便签与痛觉回传（`Surprise >= 1.2` 或含拍板信号）**：调用一次提取器生成 `event_notes`；若内部任意会话（含剥离心核的 `worker` 子会话）出现 $N_{\text{err}} \ge 3$ 或 $N_{\text{streak}} \ge 1$，把撞墙工具特征与破局转折句写入 `pain_summary`，并当 `enable_marks = true` 时更新对应机制键的 `marks`（效价初值 $-\min(1.0, 0.3 + 0.15 N_{\text{err}})$）。
- **竞争入主干（当 `trunk_style != "off"` 时）**：每日收口按 `Surprise(E)` 降序取 **Top 3~5** 单元写入 `trunk_nodes (level=0)`，确保主干只记真正重要的节点。

---

## 四、双时间轴分离：离线设备晚补传旧会话的防倒灌规则

移动设备断网数日后恢复连接，把几天前的会话同步进原片源时，系统严格分离**「发现顺序」**与**「业务时间」**：

1. **发现不漏（按单调 `source_rev`）**：后同步到达的旧会话拥有新的 `source_rev > watermark.last_rev`，编译器必然扫到，绝不因会话创建于三天前而遗漏。
2. **落位归原（按事件真实时间 `occurred_at`）**：
   - 单元的 `occurred_at` 取其最后一条有效消息的真实时间戳（转换到实例配置时区计算 `day_local`），**严禁使用编译运行时的 `time.Now()` 作为事件时间**。
   - 封口便签与补录主干节点按 `occurred_at` 自动落回三天前的时间线位置（若三天前所在自然周已完成周折，则追加一条同周补充节点，不污染最近两天的活跃主干）。
3. **现行契约防倒灌锁**：更新 `slot_rules` 时执行：
   ```sql
   INSERT INTO slot_rules (...) VALUES (...)
   ON CONFLICT(slot_key) DO UPDATE SET
     previous_statement = slot_rules.statement,
     statement          = excluded.statement,
     premise            = excluded.premise,
     anchor             = excluded.anchor,
     updated_at         = excluded.updated_at
   WHERE excluded.updated_at >= slot_rules.updated_at;
   ```
   三天前离线会话里的旧决定只会留下一张带历史日期的 `event_notes`，绝不会覆盖昨天刚拍板的新规则。

---

## 五、算术压力自醒与四道防自嗨护栏（`enable_wake = true` 时启用）

为防止后台 Agent 定时空转烧钱或陷入无病呻吟的自省回音室，自醒采用**「零 Token 算术门控 + 实证认错硬约束」**：

1. **零 Token 脉搏检查（`h8s wake --check`）**：
   - 硬冷却：距上次真醒 `< 12 小时`、或当日已醒 `>= 2 次`、或配置的月度预算消耗 `>= 85%` 时直接退出。
   - 压力算式：
     $$P = 0.25 \sum_{E \in \text{unwoken}} \text{Surprise}(E) + 0.30 \sum_{t \in \text{open\_threads}} t.\text{heat} + 0.20 \cdot \min\left(5.0,\; \Delta_{\text{days\_idle}}\right)$$
   - 仅当 $P \ge \text{wake\_state.threshold}$（初始 `1.8`）时，才发起 **1 次** `WakeReflect` 模型调用。
2. **四道防自嗨硬护栏**：
   - **允许并鼓励空醒（指数退避）**：若模型检查新便签后返回 `{"action": "noop"}`（无新事实可推进），记一次空醒并将阈值调高为 `min(4.5, threshold * 1.5)`，越没事越少醒；一旦有新高意外事件或使用者主动交互，阈值回落至 `1.8`。
   - **反例优先核对**：Prompt 强制先将新增 `event_notes` 与每条活跃 `thread.falsify_if` 逐条比对；命中反例必须将挂念标为 `falsified` 并加计 `self_resolve_score`（诚实证伪与证实同等计入自身满足分，不鼓励死撑错误猜想）。
   - **无锚点输出作废**：任何新开挂念、心核微改提案或 `inbox_notes` 必须带已落盘的真实锚点，校验不过该子项直接丢弃。
   - **单向不打扰**：若 `inbox_notes` 连续 `2` 条在开场展示后未获任何 `h8s_remark` 或显式回应，自动暂停生成新的 `tell`，杜绝刷屏求关注。

---

## 六、抽象 `llm` 调用层设计（`internal/llm`）

### 1. 为什么只需要单轮结构化生成接口

纵观整个 `spine`：
- **所有实时热路径**（`h8s open`、`h8s hook`、`h8s recall`、`h8s checkpoint`、`h8s remark`、`h8s sync`、`h8s wake --check`）**100% 零 LLM 调用**；
- **所有后台冷路径**（`h8s compile` 与 `h8s wake`）全都不需要多轮对话状态、不需要流式输出、也不需要模型自主调工具——它们全都是**「输入清洗好的确定性数据包 + 严格 JSON Schema → 拿回一段结构化 JSON，再由 Go 代码做硬护栏校验后写入 SQLite 事务」**。

因此代码完全不引入任何厂商庞大 SDK，只定义极薄的无状态接口：

```go
package llm

type Generator interface {
    GenerateJSON(ctx context.Context, req Request) (Response, error)
}

type Request struct {
    TaskName    string          // "extract_episode" | "fold_trunk" | "wake_reflect"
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
    CostUSD      float64
}
```

### 2. 内置四个零依赖适配器与双槽位配置

`config.json` 中只暴露 `llm` 配置块，支持按任务分槽（`extractor` 负责抽客观便签，可选快而便宜的模型；`writer` 负责写主干与自醒，建议在同一实例内保持固定以维持连贯文风，未单独配 `extractor` 时默认复用 `writer`）：

```json
{
  "profile": "companion",
  "topology": "hub-edge",
  "timezone": "Asia/Tokyo",
  "llm": {
    "writer": {
      "driver": "gemini",
      "model": "gemini-4-carbon",
      "effort": "high",
      "api_key_env": "GEMINI_API_KEY",
      "timeout_sec": 60
    },
    "extractor": {
      "driver": "openai_compat",
      "base_url": "https://api.openai.com/v1",
      "model": "gpt-4.1-mini",
      "api_key_file": "~/.local/share/hebi8-spine/secrets/llm.key",
      "timeout_sec": 45
    }
  }
}
```

四个内置纯 Go 适配器（仅用标准库 `net/http` 与 `os/exec`）：
1. **`openai_compat`**：标准 Chat Completions / Responses `json_schema` 模式，一行 `base_url` 兼容 OpenAI、OpenRouter、DeepSeek、本地 Ollama / vLLM / llama.cpp；
2. **`gemini`**：直调 Google REST / Interactions 结构化输出接口（支持 `thinking_level / effort` 参数）；
3. **`anthropic`**：直调 Anthropic `/v1/messages`（通过单 tool 强制 schema 或 JSON prefill 输出）；
4. **`exec`**：启动本地命令（如 `claude -p --output-format json --json-schema ...` 或自定义脚本），把 `Prompt` 写入 `stdin`、从 `stdout` 读回 JSON，方便个人用户在无独立 API Key 时直接复用本机已登录 CLI 订阅。

### 3. 全系统仅有的三份结构化生成契约与失败原子性

| 契约名 | 调用时机 | 输入给模型什么 | 模型输出 JSON 结构 | Go 落盘前的硬校验 |
|---|---|---|---|---|
| **`extract_episode`** | `h8s compile` 扫到 `Surprise >= 1.2` 或带拍板的工作单元 | 已剥离信封的 `clean_human_text` 序列 + 关键文件改动列表 + 报错/转折摘要 + 候选锚点清单 | `{ notes: [...], candidate_rules: [...], candidate_marks: [...] }` | 校验锚点真实存在于输入候选池；无人类原话/commit 强制改标 `proposed_unconfirmed`；字数超限字段报错重试一次 |
| **`fold_trunk`** | `h8s compile` 每日收口写 `L0` 节点，或周日/月初折叠 `L1/L2` | 当日入选的 Top 3~5 `event_notes`（或待折的下层 `trunk_nodes` 全文）+ 当前 `trunk_style`（`objective` 或 `first_person`） | `{ summary_text, anchors, covered_ids }` | 校验字符数上限（140/260/350）、锚点非空；客观模式下拦截第一人称代词 |
| **`wake_reflect`** | `h8s wake` 压力超阈值时（或编译顺风车核对挂念时） | 当前开场只读视图 + 上次醒后新增 `event_notes` + 当前活跃 `threads` | `{ action: "noop"\|"act", thread_updates: [...], new_threads: [...], core_line_edits: [...], inbox_tell?: {...} }` | 校验 `open threads <= 5`、`falsify_if` 非空、`core` 修改 `<= 2` 行且过冷却锁与禁存现状正则 |

**故障零脏写保证**：若网络抖动、额度耗尽或模型输出未通过 Schema 校验，当前单元事务直接回滚，`source_watermarks.last_rev` 保持原位不动，下次 `compile` 自动从断点幂等重跑，绝不生成残缺便签或推进假水位。
