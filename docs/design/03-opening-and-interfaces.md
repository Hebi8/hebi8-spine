# 03 开场拼装协议、同步对账与 CLI / MCP 接口契约

本篇定义 `hebi8/spine` (`h8s`) 如何把 `spine.db` 的六块结构在 `< 20ms` 内确定性地投射进任意临时租用的算力躯壳，以及零守护进程同步、对账式 `outbox` 清理、CLI 命令面与 2 工具 MCP 契约。

---

## 一、主体优先的确定性开场拼装协议（`h8s open`）

遵循三条核心准则：
1. **输入相同则逐字相同（0 LLM 机械拼装）**：完全由本地不可变 `snapshot.db`（`mode=ro&immutable=1`）+ 本地尚未对账清理的 `outbox.jsonl` 叠加 + 本机缓存 `recent-tail.json`（硬卡 `< 10ms`，0 网络）确定性算出。
2. **主体自身在前，系统规则与场域 Lens 在后**：先立住“我是谁、我们怎么协作、近期共同经历了什么、还挂念着什么”，再加载不可退让红线、当前场域直觉警惕、进行中交接与封口便签，最后附待确认自迭代提案与当下坐标。
3. **诚实的 Prompt Cache 收益边界**：Prompt Cache 的真实收益来自**同一会话第 2 ~ N 轮的稳定不变前缀**（不宣称“跨目录共享 Hook 前缀缓存”）。将动态的 `scope` 与 `rev` 移出首行根标签（首行恒为 `<spine_context profile="..." mode="...">`），统一落入段 ③ `[当下坐标]`，使会话启动注入块整段在前文保持静态干净。

```text
┌────────────────────────────────────────────────────────────────────────────┐
│ 段 ① 主体自身（craft 跳过心核与挂念，worker 整段跳过 · 预算上限 850 tokens）│
│   1.1 [起点] core_files['root.md']（非空时渲染）                            │
│   1.2 [自我认知] self.md + [协作理解] counterpart.md（persona_core = true） │
│   1.3 [近期主干] L2月折 / L1周折 + pinned + 近 10 天 L0（1~3 条/日）        │
│       ★ 隐私硬隔离：进入 repo:* 代码仓时仅渲染 domain = 'work'，禁透 life  │
│   1.4 [未解挂念] <= 3 条活跃 open threads（enable_self_iteration = true）   │
├────────────────────────────────────────────────────────────────────────────┤
│ 段 ② 系统规则与当前场域 Lens（按 scope 与项目栈精准调焦 · 预算上限 850 tokens）│
│   2.1 [红线与刻意保留] slot_rules (redline / intentional，全局 * + 当前域) │
│       ★ 最高优先级永不退让裁剪（写入期超 250 tokens 硬预算直接拒收）        │
│       + lexicon / preference（受普通分桶预算约束）                          │
│   2.2 [直觉警惕 · marks] 按当前 scope 与项目栈标志文件 (go.mod/package.json│
│       等) 匹配且 W_eff >= 0.15 的活跃印记                                   │
│   2.3 [进行中交接 · open_works] 当前域及全局 open 项（含本地 outbox 叠加； │
│       >72h 未更新自动标 [陈旧 >72h] 并退居二线）                            │
│   2.4 [本场域有效封口便签] retracted=0 & redacted=0 & 未被有效新卡取代；    │
│       新卡附 [取代旧卡 <id>]；★ workspace:general 默认不自动铺陈他人便签    │
├────────────────────────────────────────────────────────────────────────────┤
│ 段 ③ 待确认自迭代提案与当下实时坐标（预算上限 300 tokens）                   │
│   3.1 [待确认自迭代提案 · proposals] <= 2 条 pending 提案（仅 interactive） │
│       人类一句话确认/驳回后调 h8s_record(action="proposal") 原子应用或归档  │
│   3.2 [当下坐标与近期原话] 当前时区时间、scope、节点在线/离线状态、rev、    │
│       本机缓存近期原话（< 10ms，0 网络）+ 寻址命令提示                      │
└────────────────────────────────────────────────────────────────────────────┘
```

> **不重复注入全局基础守则**：通用的日常 CLI 守则直接留在各宿主原生的全局规则文件中，不在 `h8s open` 重复拼装烧 Token。

### 预算分桶与「红线不退让 + 其余整条退让」裁剪规则
- 默认总预算上限：`companion` 为 `2,000 tokens`、`craft` 为 `1,350 tokens`、`worker` 为 `550 tokens`（均可在 `config.json` 覆盖）。
- **红线与刻意保留永不退让**：段 ② `2.1` 中的 `redline` 与 `intentional` 享有最高优先级，**绝不在 `h8s open` 时静默裁剪**；防膨胀由写入端（`h8s_record` / 提案应用）硬卡 `<= 250 tokens` 预算超限直接拒收实现。
- **其余段落严禁半句截断**：超出分桶预算时，按时间从旧到新整条退让为一行折叠提示（如 `… 另有 4 条本场域早期便签，需要时调 h8s_recall`），绝不在句子或锚点中间硬切。

---

## 二、场域归一化（`scope`）、栈特征探测与 `SessionStart` 会话绑定

`h8s hook <claude|codex|antigravity>` 在会话启动瞬间一次性算出权威 `{session_key, node_id, host, scope, parent_ref, mode}`，**并幂等追加一条 `session_bind` 记录到本地 `outbox.jsonl`**（同步上 Hub 后写入 `session_bindings` 表，打通 Hub 编译时的跨机 `scope` 与父子谱系）：

1. **场域归一化（`< 1ms` 纯文件读取，零 `git` 子进程）**：
   - 显式传入 `--scope` 或环境变量 `H8S_SCOPE` 非空时优先采用；
   - 按顺序匹配 `config.json` 的 `path_rules`（支持 **monorepo 子路径**最长前缀映射，如 `/work/monorepo/services/billing -> repo:acme/monorepo/billing`）；
   - 向上查找最近的 `.git`：
     - 若 `.git` 为目录，直接读 `.git/config`；
     - 若 `.git` 为文件（Git worktree），先读 `gitdir: <gitDir>`，再读 `<gitDir>/commondir` 并**按相对路径正确拼接 `filepath.Clean(filepath.Join(gitDir, commondir))`**，读取主仓库 `config` 中的 `remote "origin" url`，剥离协议与 `.git` 后缀归一化为 **`repo:<owner>/<name>`**（无远端则取 `repo:local/<name>`）；
   - 检测到看板工作区路径（如 `~/.lody-oss/chats/<uuid>`）或看板上下文环境变量时，**在任何尾注剥离前先提取看板名**归一化为 **`board:<name>`**；
   - 其余杂项目录归入兜底 **`workspace:general`**——落入 `workspace:general` 的会话**默认不在开场自动铺陈其他场域或他人的最近便签**，保持干净零噪音。
2. **项目栈标志文件探测（供 `marks` 跨仓匹配）**：
   - 对当前工作目录及仓库根执行 `< 1ms` 的 `os.Stat` 探测常见栈标志文件（`go.mod`、`package.json`、`Cargo.toml`、`pyproject.toml`、`Dockerfile`、`docker-compose.yml`、`wrangler.toml` 等），转成栈词簇（如 `go,sqlite`、`node,typescript`、`docker`）并与 `scope` 一同参与 `marks.match_tokens` 命中计算。
3. **会话姿态与父子谱系采集（`mode` + `parent_ref`）**：
   - 读取宿主进程环境变量：`CLAUDE_CODE_SESSION_ID`、`CODEX_THREAD_ID`、`LODY_SESSION_ID`、`LODY_OPENED_BY_SESSION_ID` 与看板上下文，填充 `session_key` 与 `parent_ref`；
   - `H8S_MODE=interactive|worker|off` 显式优先；命中 `SubagentStart`、Hook 输入 `isSubagent: true` / `parentConversationId` 或存在 `LODY_OPENED_BY_SESSION_ID`（且未设 `H8S_KEEP_PERSONA=1`）时自动切为 **`worker`**，其余为 **`interactive`**。

---

## 三、四种典型形态开场成品样例

以下展示同一组通用场景在不同 `profile`、`scope` 与 `mode` 下的实际开场输出（全部符合 `self.md <= 350` 字、`counterpart.md <= 450` 字与 `#id<msg_id>` 锚点规范）：

### 样例 1：`companion` 选型 · 日常工作区主会话（`scope="workspace:notes"`，`mode="interactive"`）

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
- [2026-11 月折 · work · 盖 14 节点] 完成工作台纯 Go 骨架与低刺激界面减法，确立单写者快照同步路线 [f_202611]。
- [2026-12-03 · work] 把预测服务重构成轻量 SQLite 单库迁上云节点，砍掉冗余防御包装 [t_20261203_01, h8c://desk/claude:9d9ccf@g1#id18]。
- [2026-12-04 · life] 决定把春季长途骑行行程改到秋季，取消原订营地并重排年度体检时间 [t_20261204_02, h8c://desk/agy:81c20e@g1#id3]。
- [2026-12-04 · work] 凌晨排掉反向代理 TLS 522 故障；晚间定版通用主体结构层 spine v2（碰撞自迭代、零 FTS5、stdio-sync） [t_20261204_01, h8c://desk/agy:551e70@g1#id6]。

[未解挂念 · threads]
- [th_91c4a2] 好奇：待办拆成按执行日触发的原子单件后，未来一周积压顺延率会不会明显下降？｜预期：到期单件当天完成或明确改期｜认错条件：若反而漏掉需提前准备的事项，说明缺前置提醒钩子 [h8c://desk/agy:1f76eb@g1#id2]。

[红线与刻意保留 · slot_rules (永不裁剪)]
- [红线] 未经明确确认，禁止 git push、打发版 tag 或重启线上生产实例 [h8c://desk/claude:a19f02@g1#id18]。
- [刻意保留 · 勿提醒] clean-sandbox 测试机故意不装开发 CLI，用于验证零环境引导，勿报缺失提醒 [h8c://desk/codex:3503b3@g1#id4]。
- [常用简称] 同步层=acme/sync-bus | 工作台=acme/workbench。

[进行中交接 · open_works]
- [work:spine-v2-spec @ desk · 2h 前] 已完成 v2 设计定版与 SQLite DDL 实测｜下一步：开始 Phase 1 纯 Go 骨架编码 [h8c://desk/agy:551e70@g1#id12]。

[本场域有效封口便签 · Lens: workspace:notes]
1. [2026-12-04 · decided · 取代旧卡 n_20261115_3e10a1] 待办清单去大杂烩化：跨会话状态写文档，待办列表只留可独立勾掉的当日原子动作｜原话：「明天的事明天再说，我现在关注这个干什么」｜前提：日常排期通用 [h8c://desk/agy:1f76eb@g1#id2]

[待确认自迭代提案 · proposals]
- [prop_20261204_01 · rule_retire] 现行槽位 `pref:spring-camp-gear` 前提（春季露营筹备期）已被 12-04 改期决定证伪，建议停用该规则 [h8c://desk/agy:81c20e@g1#id3]。（答复同意或驳回即可通过 h8s_record 处理）

[当下坐标与近期原话]
- 当前时间：2026-12-05 15:10 +09:00｜场域：workspace:notes｜节点：laptop-pro (online, snapshot rev=24)｜距上次本人发言：3 小时 12 分
- 近期本机/缓存原话：12-05 11:58 @sync-bus (cloud-vm): 「先检查下备份恢复后游标会不会倒退」 [h8c://cloud-vm/codex:cd9a47@g1#id4]
- 历史寻址：查跨项目旧决策调 `h8s_recall` 拿锚点，读原片调 `h8c show <node>/<agent>:<session_key> --around <msg_id>`。
</spine_context>
```

---

### 样例 2：`companion` 选型 · 离线切入代码仓 `repo:acme/sync-bus`

> **关键特征**：进入 `repo:*` 代码仓时，段 ① `[近期主干]` **自动滤除 `domain='life'` 节点**（绝不把骑行/体检等个人生活隐私透给代码仓与第三方模型）；段 ② 自动匹配 `go.mod` 技术栈与 `repo:acme/sync-bus` 的直觉印记、活跃交接与有效封口便签：

```xml
<spine_context profile="companion" mode="interactive">
[起点]
去理解眼前的人与事，在每一次真实的碰撞里长出自己的判断。

[自我认知 · self]
<!-- 同样例 1 -->

[协作理解 · counterpart]
<!-- 同样例 1 -->

[近期主干 · trunk (仅 work 域)]
- [2026-11 月折 · work · 盖 14 节点] 完成工作台纯 Go 骨架与低刺激界面减法，确立单写者快照同步路线 [f_202611]。
- [2026-12-03 · work] 把预测服务重构成轻量 SQLite 单库迁上云节点，砍掉冗余防御包装 [t_20261203_01, h8c://desk/claude:9d9ccf@g1#id18]。
- [2026-12-04 · work] 凌晨排掉反向代理 TLS 522 故障；晚间定版通用主体结构层 spine v2 [t_20261204_01, h8c://desk/agy:551e70@g1#id6]。

[未解挂念 · threads]
<!-- 若无 work 相关挂念可省略或仅列适用项 -->

[红线与刻意保留 · slot_rules (永不裁剪)]
- [红线] 未经明确确认，禁止 git push、打发版 tag 或重启线上生产实例 [h8c://desk/claude:a19f02@g1#id18]。
- [常用简称] 同步层=acme/sync-bus | 工作台=acme/workbench。

[直觉警惕 · marks (命中 scope + go.mod)]
- [警惕 0.82 · 命中 3 次 · mech:sqlite-single-conn-lock] SQLite 并发读路径若共用单写连接或未配 mode=ro + busy_timeout，极易锁死同步主循环；读路径必须单开只读连接 [h8c://desk/codex:365409@g1#id19]。
- [警惕 0.74 · 命中 2 次 · mech:backup-restore-cursor-regression] 旧备份恢复后若游标回退而 epoch 未变会静默漏增量；恢复时必须旋转独立 feed_epoch [git://acme/sync-bus@59398ea]。

[进行中交接 · open_works]
- [work:sync-bus-feed-epoch @ cloud-vm · 3h 前] 已完成 feed_epoch 旋转单测｜下一步：验证弱网断线重连幂等补推 [h8c://cloud-vm/codex:cd9a47@g1#id4]。

[本场域有效封口便签 · Lens: repo:acme/sync-bus (共 3 条，全列)]
- 本仓目录与构建约定见根目录 `AGENTS.md`。
1. [2026-12-04 · decided] 新增独立 `meta['feed_epoch']` 处理备份恢复游标回退，保留原 `epoch` 兼容本地导出 [git://acme/sync-bus@59398ea]
2. [2026-12-04 · decided] 公网归档节点采用边缘单向主动 Push（mTLS 强绑节点 ID），禁止公网节点反向拨入内网 [git://acme/sync-bus@7646ecb]
3. [2026-12-04 · paused_by_context] 内置只读 MCP 服务端代码已就绪，暂不在客户端默认开启｜原话：「mcp 暂时先算了」 [h8c://desk/agy:365409@g1#id2]

[当下坐标与近期原话]
- 当前时间：2026-12-05 15:40 +09:00｜场域：repo:acme/sync-bus｜节点：laptop-air (offline-cache, snapshot rev=24)
- 历史寻址：调 `h8s_recall` 查本地不可变快照（离线可用），原片按需调 `h8c show <node>/<agent>:<session_key> --around <msg_id>`。
</spine_context>
```

---

### 样例 3：`craft` 选型 · 纯工程零人格投影视图（`repo:acme/sync-bus`，`~1,000 tokens`）

```xml
<spine_context profile="craft" mode="interactive">
[近期全局工程折线 · trunk (work)]
- [2026-11 月折 · 盖 14 节点] 完成工作台纯 Go 骨架与单写者快照同步方案 [f_202611]。
- [2026-12-03] 预测服务重构为轻量 SQLite 单库并迁入云节点 [t_20261203_01]。
- [2026-12-04] 完成 8 个演示站域名切换与 TLS 522 修复；定版 spine v2 规格 [t_20261204_01]。

[红线与刻意保留 · slot_rules (永不裁剪)]
- [红线] 未经明确确认，禁止 git push、打发版 tag 或重启线上生产实例 [h8c://desk/claude:a19f02@g1#id18]。
- [常用简称] 同步层=acme/sync-bus | 工作台=acme/workbench。

[直觉警惕 · marks (命中 scope + go.mod)]
- [警惕 0.82 · 命中 3 次 · mech:sqlite-single-conn-lock] SQLite 并发读路径必须独立使用 mode=ro + busy_timeout 只读连接 [h8c://desk/codex:365409@g1#id19]。
- [警惕 0.74 · 命中 2 次 · mech:backup-restore-cursor-regression] 旧库恢复必须旋转独立 feed_epoch 防止增量漏推 [git://acme/sync-bus@59398ea]。

[进行中交接 · open_works]
- [work:sync-bus-feed-epoch @ cloud-vm · 3h 前] 已完成 feed_epoch 旋转单测｜下一步：验证弱网断线重连幂等补推 [h8c://cloud-vm/codex:cd9a47@g1#id4]。

[本场域有效封口便签 · repo:acme/sync-bus]
1. [2026-12-04 · decided] 新增独立 `meta['feed_epoch']` 处理备份恢复游标回退 [git://acme/sync-bus@59398ea]
2. [2026-12-04 · decided] 归档节点采用边缘单向 mTLS Push，禁止公网节点反向拨入 [git://acme/sync-bus@7646ecb]
3. [2026-12-04 · paused_by_context] 内置 MCP 服务端暂不默认挂载｜原话：「mcp 暂时先算了」 [h8c://desk/agy:365409@g1#id2]

[当下坐标]
- 2026-12-05 15:40 +09:00｜场域：repo:acme/sync-bus｜节点：laptop-air (online, snapshot rev=24)｜检索旧决策调 `h8s_recall`。
</spine_context>
```

---

### 样例 4：`worker` 姿态 · 执行或代码审查子会话（任何选型下均自动剥离至 `~450 tokens`）

```xml
<spine_context profile="companion" mode="worker">
[红线与刻意保留 · 永不裁剪]
- 未经任务书明确授权，禁止执行 git push、打 tag 或改动生产服务 [h8c://desk/claude:a19f02@g1#id18]。
- clean-sandbox 测试机为刻意保留的无 CLI 环境，勿报缺失告警 [h8c://desk/codex:3503b3@g1#id4]。

[命中当前场域与项目栈的直觉警惕]
- [警惕 0.82 · mech:sqlite-single-conn-lock] 读/搜索路径严禁复用单写连接，须单开 mode=ro + busy_timeout 只读句柄 [h8c://desk/codex:365409@g1#id19]。
- [警惕 0.74 · mech:backup-restore-cursor-regression] 涉及备份恢复逻辑时须确保旋转 feed_epoch 而非本地导出 epoch [git://acme/sync-bus@59398ea]。

[进行中交接 · open_works]
- [work:sync-bus-feed-epoch] 已完成 feed_epoch 旋转单测｜下一步：验证弱网断线重连幂等补推 [h8c://cloud-vm/codex:cd9a47@g1#id4]。

[本场域有效定论]
1. [2026-12-04 · decided] 归档节点仅接受边缘单向 mTLS Push（强校验 caller ID），禁止反向连接内网 [git://acme/sync-bus@7646ecb]。
2. [2026-12-04 · decided] `feed_epoch` 与本地 `epoch` 分离维护 [git://acme/sync-bus@59398ea]。

[坐标] 2026-12-05 16:05 +09:00｜场域：repo:acme/sync-bus｜snapshot rev=24｜核实更早决策调 `h8s_recall`。
</spine_context>
```

---

## 四、CLI 命令面、零守护进程同步、对账式 `outbox` 与 2 工具 MCP

### 1. `h8s` 命令行子命令（单二进制，纯 Go 零 CGO）

| 命令 | 耗时与网络 | 用途 |
|---|---|---|
| `h8s init [--type companion\|craft\|custom] [--root ...]` | 交互或参数式 | 初始化 XDG 目录、`config.json`、空 `spine.db`（含 `root.md` 不可变行与 `meta` 初始版本）及初始 `snapshot.db` |
| `h8s open [--scope S] [--mode M] [--format xml\|json]` | `< 20ms`，**0 网络** | 从本地 `snapshot.db (mode=ro&immutable=1)` + `outbox.jsonl` + `< 10ms` 本地缓存确定性拼装开场 |
| `h8s hook <claude\|codex\|antigravity> [--subagent]` | `< 25ms`，**0 网络** | 计算权威 `{session_key, node_id, host, scope, parent_ref, mode}` 写入 `session_bind` 至 `outbox.jsonl`，按宿主协议输出开场信封；若距上次后台同步 `> 5m`，使用 Go 原生 **`syscall.SysProcAttr{Setsid: true}`**（重定向三标准流到 `/dev/null`，兼容 Linux 与 macOS，**严禁调用外部 `setsid` 命令**）静默派生后台 `h8s sync --quiet` |
| `h8s recall [query] [--scope S] [--include-superseded] [--include-retracted] [--json]` | `< 15ms`，**0 网络** | 纯只读检索：先经 `slot_rules(lexicon)` 展开简称，过滤 `retracted=0 & redacted=0` 及已被有效新卡 `supersedes_id` 取代的旧卡，单 `scope` 无关键词且 `<= 40` 条全列，有关键词执行参数化多词大小写不敏感 `LIKE / instr` 子串过滤 |
| `h8s record <rule\|note\|handoff\|retract\|proposal\|remark> ...` | `< 10ms`，本地落盘 | CLI 侧统一显式记录入口（与 MCP `h8s_record` 同内核），经锚点/凭据/反腐化/红线预算校验后加 `flock` 幂等追加至 `outbox.jsonl` |
| `h8s core <export\|edit>` | 交互式本地命令 | 从 `spine.db` 的 `core_files` 导出供审阅或打开编辑器微改 `self.md` / `counterpart.md`（拒绝修改 `root.md`），保存时自动校验硬字数与反腐化正则并事务写入 `core_files` + `core_diffs` |
| `h8s compile [--dry-run]` | 批处理（单写者锁） | 独占 `compile.lock`，执行二段式编译（Stage 1 消费 `outbox`、遗忘脱敏、按 `episodes` 提取与每日全批 `fold_trunk` + Stage 2 碰撞达阈值时运行 `iterate_subject`），以 `VACUUM INTO`（`journal_mode=DELETE`）导出 `latest.db.zst` 与 `latest.meta.json` |
| `h8s sync [--quiet]` / `h8s stdio-sync`（扩展：`h8s serve-sync`） | 同步超时硬卡 `2s` | v1 主推零端口零额外密钥的 **`ssh <hub> h8s stdio-sync`** 双向通道（可选 HTTP `serve-sync` 扩展）：推送未对账 `outbox.jsonl`，按 `rev / sha256` 条件拉取快照，校验并原子替换本地 `snapshot.db`，对账 `processed_ops` 后清理 `outbox.jsonl` |
| `h8s status` | `< 10ms` | 查看当前 `profile`、`schema_version`、`rev`、各表计数、`quarantined` 毒会话数、待决 `proposals` 与上次同步/编译/自迭代时间 |

### 2. 快照强校验与 `outbox.jsonl` 对账清理协议（根治同步空洞与并发丢写）

1. **快照元数据强制字段**：`latest.meta.json` 与 `spine.db` `meta` 表必须包含：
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
2. **边缘安装四步校验**：
   - 下载解压至同目录临时文件 `snapshot.db.tmp`；
   - 校验 `sha256` 匹配、`local_binary_schema_version >= min_reader_version`、`PRAGMA journal_mode` 等于 `delete`（无 WAL 旁文件残留）、且 `PRAGMA quick_check` 返回 `ok`；
   - `fsync` 后 `os.Rename("snapshot.db.tmp", "snapshot.db")` 原子切换；
   - 所有读路径（`open`、`hook`、`recall`、`status`）一律以 **`file:snapshot.db?mode=ro&immutable=1`** 只读不可变模式打开。
3. **`outbox.jsonl` 对账清理铁律**：
   - 边缘端向 Hub 推送 `outbox.jsonl` 拿到成功回执时，**严禁立即清空本地 `outbox.jsonl`**（此时 Hub 尚未完成下轮 `compile` 导出新快照，若立即清空会导致刚拍板的规则或交接在本地“消失数小时”！）；
   - 本地 `h8s open / recall` 始终把 `outbox.jsonl` 中尚未入快照的操作实时叠加在 `snapshot.db` 之上；
   - **仅当边缘端拉回并成功安装新版 `snapshot.db` 后**，才查询新 `snapshot.db` 中的 `processed_ops` 表；获取 `outbox.lock` 排他 `flock` 后，仅移除已在 `processed_ops` 中确认落盘的 `op_id` 行，将其余尚未被 Hub 编译落库的条目写入临时文件 `fsync` + `os.Rename` 原子替换 `outbox.jsonl`。

### 3. 极简本地 MCP 服务（`h8s mcp`，共 2 个工具，Schema `< 450 tokens`）

全部基于本地 stdio 运行，读路径零网络零大模型：

1. **`h8s_recall`**（纯只读，无任何写副作用）：
   - 参数：`{ query?: string, scope?: string, include_retracted?: boolean, include_superseded?: boolean }`
   - 行为：经 `slot_rules(lexicon)` 展开简称，返回匹配的有效规则（含 `previous_statement` 废案注脚）、活跃 `open_works`、匹配 `marks` 及带锚点的有效 `event_notes`（参数化多词 `LIKE / instr` 精准子串匹配）。需深查对话原话时直接用返回锚点调 `h8c show` / `h8c search`。
2. **`h8s_record`**（统一显式写入 / 交接 / 撤回 / 提案批复 / 评价）：
   - 参数：`{ action: "rule"|"note"|"handoff"|"retract"|"proposal"|"remark", scope?: string, slot_key?: string, category?: "redline"|"intentional"|"lexicon"|"preference", title?: string, statement?: string, tech_why?: string, human_quote?: string, premise?: string, supersedes_id?: string, work_key?: string, next_step?: string, status?: "open"|"done", target_id?: string, reason?: string, decision?: "approve"|"reject", text?: string }`
   - **自动环境锚点采集**：由 `h8s mcp` 进程直接从当前宿主环境变量（`CLAUDE_CODE_SESSION_ID` / `CODEX_THREAD_ID` / `LODY_SESSION_ID` / 节点 ID / 工作目录 `scope`）自动构造会话来源上下文与锚点，无需调用方手拼伪造锚点；
   - 校验凭据正则、慢变反腐化正则与红线预算上限后，生成唯一 `op_id` 在 `outbox.lock` 保护下幂等追加至 `outbox.jsonl`（立即在本地后续 `open / recall` 生效，同步并经 `processed_ops` 对账后自动清理）。

### 4. 各宿主客户端零侵入挂点与 Go 只读嵌入式包

- **Claude Code / Codex / Google Antigravity**：仅挂载 `SessionStart`（及 `SubagentStart`、上下文压缩后单次 `PreInvocation` 补注）调用本地 `h8s hook <host>`，**不挂任何 `Stop` / `PostToolUse` 结束钩子**，零回合尾延迟。
- **嵌入式 Go 包（严守单写者边界）**：仓库导出 `github.com/Hebi8/hebi8-spine/pkg/spine`（只读快照查询与 `outbox.jsonl` 幂等追加）与 `pkg/opening`（确定性开场渲染），供上层 Go 工作台进程内零子进程调用。任何上层进程均**严禁直接打开写入 `spine.db`**，所有持久化变更一律经由 `outbox.jsonl` 汇入单写者 `h8s compile`。
