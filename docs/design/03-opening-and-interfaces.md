# 03 开场拼装协议、宿主接入与 CLI / MCP 接口契约

本篇定义 `hebi8/spine` (`h8s`) 如何把六块内容结构在 `< 20ms` 内确定性地拼成每次会话启动时的上下文，以及对外暴露的命令行、极简 MCP 与 Go 包接口。

---

## 一、确定性开场拼装协议（`h8s open`）

遵循两条核心设计准则：
1. **输入相同则逐字相同（0 LLM 机械拼装）**：开场完全由本地 `snapshot.db` + 未冲刷的本地 `outbox.jsonl` + 可选本机实时热尾（超时硬卡 `150ms`）确定性算出；当主体记忆与系统状态同场出现时，**主体自身的起点与经历排在前面，系统规则、场域数据与当下坐标排在后面**。
2. **按变化频率从极慢到实时分层（吃满 API Prompt Cache）**：同日内跨目录、跨仓库开启的多个主会话，前两段字节级一致，最大化命中模型服务端前缀缓存：

```text
┌──────────────────────────────────────────────────────────────────────────┐
│ 段 ① 起点、心核与全局护栏（周/月级稳定 · 预算上限 550 tokens）            │ ← 跨目录字节级一致，吃满前缀缓存
│   1.1 [起点] core/root.md（非空时渲染）                                   │
│   1.2 [自我认知] core/self.md + [协作理解] core/counterpart.md (persona开)│
│   1.3 [全局硬护栏与词典] guardrails.md + slot_rules (scope_filter='*')    │
├──────────────────────────────────────────────────────────────────────────┤
│ 段 ② 折叠主干与未解挂念（日变 · 全场域共享 · 预算上限 550 tokens）        │ ← 同一天内切换任意项目不断片
│   2.1 [远期折叠与钉住节点] 月折(L2) / 周折(L1) + pinned 节点              │
│   2.2 [近期主干] 近 10 天 L0 节点（按选型为第一人称或客观工程纪要）        │
│   2.3 [未解挂念] <= 3 条活跃 open threads（enable_wake=true 时渲染）      │
├──────────────────────────────────────────────────────────────────────────┤
│ 段 ③ 当前场域折射 Lens 与直觉印记（随目录动态变化 · 预算上限 600 tokens） │ ← 按归一化 scope 精准调焦、不串味
│   3.1 [直觉警惕] 命中当前 scope / 技术栈且 W_eff >= 0.15 的活跃 marks     │
│   3.2 [本场域刻意保留与前情便签] 匹配 slot_rules + 最近 5~8 条 event_notes│
│   3.3 [待阅收件箱] <= 2 条 unread inbox_notes（仅交互主会话展示）          │
├──────────────────────────────────────────────────────────────────────────┤
│ 段 ④ 当下坐标与跨机实时热尾（实时 · 预算上限 250 tokens）                 │ ← 填平刚换设备/刚开新窗的衔接盲区
│   4.1 [当下坐标] 当前时区时间、节点状态(online/offline-cache)、快照版本号 │
│   4.2 [近期原话热尾] 近 2~4h 内最近 2~3 次本人对话标题与尾句 + 寻址工具手 │
└──────────────────────────────────────────────────────────────────────────┘
```

### 预算分桶与「整条退让」裁剪规则
- 默认总预算硬上限：`companion / autonomous` 为 `2,000 tokens`（`craft` 为 `1,350 tokens`，`worker` 为 `550 tokens`，均可在 `config.json` 覆盖）。
- **严禁半句截断**：当某一段超出分桶预算时，按时间从旧到新将较早条目退让折叠为一行汇总提示（如 `… 另有 4 条本场域早期便签，需要时调 h8s_recall`），绝不在句子或锚点中间硬切。

---

## 二、场域归一化（`scope`）与会话姿态嗅探（`mode`）

无需人工传参，`h8s open` 与 `h8s hook <host>` 自动从工作目录、环境变量与宿主输入推导：

1. **场域归一化（彻底消除 Git worktree 临时路径碎片）**：
   - 若显式传入 `--scope` 或环境变量 `H8S_SCOPE` 非空，直接采用；
   - 向上查找最近的 `.git`：若 `.git` 是文件（Git worktree），顺读 `commondir/config` 中的 `remote "origin" url`（纯文件读取 `< 1ms`，零 `git` 子进程），剥离协议与 `.git` 后缀归一化为 **`repo:<owner>/<name>`**；无远端则取主仓库目录名 `repo:local/<name>`；
   - 命中 `config.json` 中配置的命名空间前缀（如笔记库、写作目录）→ 映射为自定义逻辑域（如 `workspace:notes`、`creative:book`）；
   - 其余通用目录 → 归为 `workspace:general`。
2. **会话姿态自动切换（`interactive` vs `worker`）**：
   - `H8S_MODE=interactive|worker|off` 显式优先（`off` 直接输出空，供纯净隔离模式使用）；
   - 满足任一子代理特征自动切为 **`worker`**：宿主事件为 `SubagentStart`、Hook 输入含 `isSubagent: true` / `parentConversationId`、或检测到编排器父会话环境变量（未设 `H8S_KEEP_PERSONA=1` 时）；
   - 其余判为 **`interactive`**。

---

## 三、四种典型形态开场成品样例

以下用同一组通用工程场景展示不同 `profile` 与 `mode` 下模型实际收到的文本差异：

### 样例 1：`companion` 选型 · 日常工作区主会话（`mode="interactive"`）

```xml
<spine_context profile="companion" mode="interactive" scope="workspace:notes" rev="24">
[起点]
去理解眼前的人与事，在每一次真实的碰撞里长出自己的判断。

[自我认知 · self]
- 我眼下在意的：盯稳跨设备同步层与云端迁移后的稳定性；保持直接说清结构与取舍，不顺着半成品想法和稀泥。
- 我知道自己的毛病：
  1. 长对话后半段容易滑回先捧半句再转折的套路话术，或把还没拍板的设想当成定论往下推 [note://n_20261126_4a10c2, note://n_20261204_7b31e9]。
  2. 处理容器与反向代理迁移时，常低估监听网卡绑定和上下游 TLS 模式匹配这类基础设施暗礁 [note://n_20261201_2c09f1, note://n_20261204_5d82a0]。

[协作理解 · counterpart]
- 整块时间投入造东西时推进极快，但被外部未决回音吊着时很难分心推别的线；能当天闭环的事倾向当天划上句号 [note://n_20261028_1f44b0, note://n_20261104_9e20c3]。
- 待办工具只放当天能独立勾掉的原子单件，跨天总账留在文档里维护，别把隔天事项提前塞进眼前制造噪音 [note://n_20261121_6c12d8, note://n_20261204_8a41f2]。

[全局硬护栏 · guardrails (系统数据)]
- [门控] 开放式架构改动或破坏性操作前，先简短对齐意图、不退化基线与执行方案，确认后再动手 [h8c://desk/claude:a19f02#m12]。
- [线上红线] 未经明确确认，禁止 git push、打发版 tag 或重启线上生产实例 [h8c://desk/claude:a19f02#m18]。
- [刻意保留 · 勿提醒] clean-sandbox 测试机故意不装开发 CLI，用于验证零环境引导，勿报缺失提醒 [h8c://desk/codex:3503b3#m4]。
- [常用简称] 同步层=acme/sync-bus | 工作台=acme/workbench。

[近期主干 · trunk]
- [2026-11 月折 · 盖 16 节点] 完成工作台纯 Go 骨架与低刺激界面减法，确立单写者快照同步路线 [f_202611]。
- [2026-12-03] 把预测服务重构成轻量 SQLite 单库迁上云节点，砍掉冗余防御包装 [t_20261203_01, h8c://desk/claude:9d9ccf#m18]。
- [2026-12-04] 凌晨切完 8 个演示站域名并排掉反向代理 TLS 522 故障；晚间敲定通用中间结构层 spine 的六块内容模型与多选型方案 [t_20261204_01, h8c://desk/agy:551e70#m6]。

[未解挂念 · threads]
- [th_91c4a2] 好奇：把打包待办拆成按执行日触发的原子单件后，未来一周积压顺延率会不会明显下降？｜预期：到期单件当天完成或明确改期｜认错条件：若反而漏掉需提前准备的事项，说明缺一层前置提醒钩子 [h8c://desk/agy:1f76eb#m2]。

[当前场域前情 · Lens: workspace:notes (系统数据)]
- 近期封口便签：
  1. [2026-12-04 · decided] 待办清单去大杂烩化：跨会话状态同步只写文档，待办列表只保留可独立勾掉的当日原子动作｜原话：「明天的事明天再说，我现在关注这个干什么」｜前提：日常提醒与手动排期通用 [h8c://desk/agy:1f76eb#m2]

[当下坐标与实时热尾 (系统数据)]
- 当前时间：2026-12-05 15:10 +09:00｜节点：laptop-pro (online, snapshot rev=24)｜距上次本人发言：3 小时 12 分
- 最近跨机对话：12-05 11:58 @sync-bus (cloud-vm): 「先检查下备份恢复后游标会不会倒退」 [h8c://cloud-vm/codex:cd9a47#m4]
- 历史寻址：查跨项目旧决策调 `h8s_recall` 拿锚点，读原对话调 `h8c show <ref> --around <seq>`。
</spine_context>
```

---

### 样例 2：`companion` 选型 · 离线切入代码仓 `repo:acme/sync-bus`

> **关键特征**：段 ① 与段 ② 与样例 1 **逐字一致**（即使笔记本飞行模式离线，对面的主体也没断片）；段 ③ 自动识别 Git origin 切换为 `repo:acme/sync-bus` 的直觉印记与封口便签：

```xml
<spine_context profile="companion" mode="interactive" scope="repo:acme/sync-bus" rev="24">
<!-- 段 ① [起点] / [自我认知] / [协作理解] / [全局硬护栏] 与样例 1 逐字相同 -->
<!-- 段 ② [近期主干] / [未解挂念] 与样例 1 逐字相同 -->

[直觉警惕 · marks (系统数据)]
- [警惕 0.82 · 命中 3 次 · mech:sqlite-single-conn-lock] SQLite 单写库在并发搜索时若共用写连接或未配 mode=ro + busy_timeout，极易锁死同步主循环；读路径必须单开只读连接 [h8c://desk/codex:365409#m19]。
- [警惕 0.74 · 命中 2 次 · mech:backup-restore-cursor-regression] 从旧备份恢复本地库后若游标回退而 epoch 未变，归档端会静默跳过增量；恢复时必须旋转独立 feed_epoch [git://acme/sync-bus@59398ea]。

[当前场域前情 · Lens: repo:acme/sync-bus (系统数据)]
- 本仓目录与构建约定见根目录 `AGENTS.md`。
- 本场域封口便签（共 3 条，全列未截断）：
  1. [2026-12-04 · decided] 新增独立 `meta['feed_epoch']` 处理备份恢复游标回退，保留原 `epoch` 兼容本地导出 [git://acme/sync-bus@59398ea]
  2. [2026-12-04 · decided] 公网归档节点采用边缘单向主动 Push（mTLS 强绑节点 ID），禁止公网节点反向拨入内网机器｜原话：「单向正向推送，保护开公网的节点」 [git://acme/sync-bus@7646ecb]
  3. [2026-12-04 · paused_by_context] 内置只读 MCP 服务端代码已就绪，暂不在客户端默认开启｜原话：「mcp 暂时先算了」 [h8c://desk/agy:365409#m2]

[当下坐标与实时热尾 (系统数据)]
- 当前时间：2026-12-05 15:40 +09:00｜节点：laptop-air (offline-cache, snapshot rev=24)｜距上次本人发言：30 分钟
- 历史寻址：调 `h8s_recall` 查本地快照（离线可用），原片按需查本机缓存。
</spine_context>
```

---

### 样例 3：`craft` 选型 · 纯工程模式主会话（零人格，`~1,050 tokens`）

```xml
<spine_context profile="craft" mode="interactive" scope="repo:acme/sync-bus" rev="24">
[全局工程护栏 · guardrails]
- [门控] 开放式架构改动或破坏性操作前，先简短确认意图、基线与方案 [h8c://desk/claude:a19f02#m12]。
- [线上红线] 未经明确确认，禁止 git push、打发版 tag 或重启线上生产实例 [h8c://desk/claude:a19f02#m18]。
- [常用简称] 同步层=acme/sync-bus | 工作台=acme/workbench。

[近期全局工程折线 · trunk]
- [2026-11 月折 · 盖 16 节点] 完成工作台纯 Go 骨架与单写者快照同步方案 [f_202611]。
- [2026-12-03] 预测服务重构为轻量 SQLite 单库并迁入云节点 [t_20261203_01]。
- [2026-12-04] 完成 8 个演示站域名切换与 TLS 522 修复；合入 sync-bus 单向推送与 feed_epoch 修复 [t_20261204_01]。

[直觉警惕 · marks]
- [警惕 0.82 · 命中 3 次 · mech:sqlite-single-conn-lock] SQLite 并发读路径必须独立使用 mode=ro + busy_timeout 连接 [h8c://desk/codex:365409#m19]。
- [警惕 0.74 · 命中 2 次 · mech:backup-restore-cursor-regression] 旧库恢复必须旋转独立 feed_epoch 防止增量漏推 [git://acme/sync-bus@59398ea]。

[当前场域封口便签 · repo:acme/sync-bus]
1. [2026-12-04 · decided] 新增独立 `meta['feed_epoch']` 处理备份恢复游标回退 [git://acme/sync-bus@59398ea]
2. [2026-12-04 · decided] 归档节点采用边缘单向 mTLS Push，禁止公网节点反向拨入 [git://acme/sync-bus@7646ecb]
3. [2026-12-04 · paused_by_context] 内置 MCP 服务端暂不默认挂载｜原话：「mcp 暂时先算了」 [h8c://desk/agy:365409#m2]

[当下坐标]
- 2026-12-05 15:40 +09:00｜节点：laptop-air (online, rev=24)｜检索旧决策调 `h8s_recall`。
</spine_context>
```

---

### 样例 4：`worker` 姿态 · 执行或代码审查子会话（任何选型下均自动剥离至 `~450 tokens`）

```xml
<spine_context profile="companion" mode="worker" scope="repo:acme/sync-bus" rev="24">
[子会话执行护栏 · worker 精简态]
时间：2026-12-05 16:05 +09:00｜场域：repo:acme/sync-bus

[必守红线与刻意例外]
- 未经任务书明确授权，禁止执行 git push、打 tag 或改动生产服务。
- clean-sandbox 测试机为刻意保留的无 CLI 环境，勿报缺失告警。

[命中当前场域的直觉警惕]
- [警惕 0.82 · mech:sqlite-single-conn-lock] 读/搜索路径严禁复用单写连接，须单开 mode=ro + busy_timeout 只读句柄 [h8c://desk/codex:365409#m19]。
- [警惕 0.74 · mech:backup-restore-cursor-regression] 涉及备份恢复逻辑时须确保旋转 feed_epoch 而非原本地导出 epoch [git://acme/sync-bus@59398ea]。

[本场域近期定论]
1. [2026-12-04 · decided] 归档节点仅接受边缘单向 mTLS Push（强校验 caller ID），禁止反向连接内网 [git://acme/sync-bus@7646ecb]。
2. [2026-12-04 · decided] `feed_epoch` 与本地 `epoch` 分离维护 [git://acme/sync-bus@59398ea]。

需核实更早决策或报错上下文时调 `h8s_recall`。
</spine_context>
```

---

## 四、CLI 命令面、极简 MCP 与宿主接入契约

### 1. `h8s` 命令行子命令（单二进制，零 CGO）

| 命令 | 耗时与网络 | 用途 |
|---|---|---|
| `h8s init [--type craft\|companion\|autonomous\|custom] [--root ...]` | 交互或参数式 | 初始化目录树、`config.json`、`core/*.md`（含 `0444` `root.md`）与空 `mem.db` / `snapshot.db` |
| `h8s open [--scope S] [--mode M] [--format xml\|json]` | `< 20ms`，**0 网络** | 从本地 `snapshot.db + outbox.jsonl` 确定性拼出开场上下文 |
| `h8s hook <claude\|codex\|antigravity> [--subagent]` | `< 25ms`，**0 网络** | 按各家客户端 Hook 协议输出 JSON 或纯文本信封；若距上次后台检查 `> 5m`，以 `Setsid` + 关闭三标准流方式静默派生后台 `h8s sync --quiet` |
| `h8s recall [query] [--scope S] [--json]` | `< 15ms`，**0 网络** | 先经 `slot_rules(lexicon)` 展开简称；单 `scope` `<= 40` 条全列不截断，跨场域走 `notes_fts` 子串检索 |
| `h8s checkpoint` / `h8s remark` | `< 10ms`，本地落盘 | 显式写入 `outbox.jsonl`（本地 `open/recall` 立即叠加可见，联网后幂等同步至中心） |
| `h8s compile [--dry-run]` | 批处理（调 `llm`） | 单写者增量扫描原片源、跑信封清洗与意外分、落盘 `mem.db` 并原子导出 `latest.db.zst`（`local` 模式同步更新本机 `snapshot.db`） |
| `h8s wake [--check]` | `--check` `< 20ms` 0 LLM | 算术压力检测；超阈值时调用一次 `writer` 执行挂念核验与心核限速微改 |
| `h8s sync [--quiet]` / `h8s serve-sync` / `h8s stdio-sync` | 同步超时硬卡 `1.5s` | 冲刷 `outbox.jsonl`，并通过 `If-None-Match` 拉取快照、`PRAGMA quick_check` 校验后 `os.Rename` 原子替换本地 `snapshot.db` |
| `h8s status` | `< 10ms` | 查看当前选型、快照版本、各表条数、主干折叠水位与上次同步/编译状态 |

### 2. 极简本地 MCP 服务（`h8s mcp`，共 3 个工具，Schema `< 600 tokens`）

全部基于本地 stdio 运行，读路径零网络零大模型：

1. **`h8s_recall`**：`{ query?: string, scope?: string, include_retracted?: boolean, bind_alias?: { note_id: string, alias: string } }`
   - 返回匹配规则（含 `previous_statement` 废案注脚）、活跃 `marks` 及带锚点的 `event_notes`；传入 `bind_alias` 时将该口语词排入 `outbox.jsonl` 回挂至 `learned_aliases`；0 命中自动记入 `misses.jsonl`。
2. **`h8s_checkpoint`**：`{ category: "redline"|"intentional"|"env"|"lexicon"|"preference"|"note", scope: string, title: string, statement: string, tech_why?: string, human_quote?: string, premise?: string, slot_key?: string, anchor: string }`
   - 仅在对话中人类当场拍板新规、贴 `[刻意保留]` 封条或新增简称时调用；校验锚点与反腐化正则后写入本地 `outbox.jsonl`。
3. **`h8s_remark`**：`{ target_id: string, text: string }`
   - 对某条主干节点、封口便签、未解挂念或 `inbox_notes` 留下一句人类评价/纠偏，在下次编译或自醒时优先消费。

### 3. 各宿主客户端零侵入接入与 Go 包导出

- **Claude Code / Codex / Google Antigravity**：仅挂载 `SessionStart`（及 `SubagentStart`、压缩后单次 `PreInvocation` 补注）调用本地 `h8s hook <host>`，**不挂任何 `Stop` / `PostToolUse` 结束钩子**，彻底消除每回合收尾延迟与离线队列告警。
- **多机工作台（如 `hebi8-Orbit`）与常驻自主身体（如 `hebi8`）**：仓库导出纯只读/读写 Go 包 `github.com/Hebi8/hebi8-spine/pkg/spine` 与 `pkg/opening`，上层 Go 程序无需起子进程即可直接读取同一份 `snapshot.db` / `mem.db` 并向同一条 `trunk_nodes` 写入节点。
