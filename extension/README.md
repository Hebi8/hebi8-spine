# Spine 网页接入

在 Gemini、ChatGPT 和 Claude 中按登录账号选择开局透镜。网页原片保存在运行 `h8s web` 的机器上。启用注入后，开局内容会成为用户首条消息的一部分，随问题发给所选平台。

## 配对

1. 用包含 `web` 子命令的本地构建完成 `h8s init`。运行 `h8s web`，打开输出的本机地址。默认地址为 `http://127.0.0.1:17880`。
2. 在另一个终端运行 `h8s web --print-token`，把令牌粘贴到工作台。浏览器将令牌保存在该来源的 `localStorage` 中。点「断开」清除此份配对。
3. 在 Chrome 或 Chromium 的扩展管理页启用开发者模式，选择「加载已解压的扩展程序」，选中本目录。打开工作台，点「复制扩展配对信息」，将复制的内容粘贴到扩展弹窗的令牌框，点「保存并连接」。也可以手动填写地址和令牌。复制内容包含密钥，请勿转发。
4. 刷新已经打开的 AI 页面。输入框聚焦或悬停时，顶沿的 Spine 书签耳显示当前场域或 `off`，点开可以查看字数、段落摘要和折叠的原文预览。首次发现的账号会出现在工作台，默认使用手动注入和正常编译。按需先修改默认规则，再打开新账号。

`--listen 127.0.0.1:0` 会分配随机端口。`--token-file PATH` 可更改令牌位置，打印时使用相同参数。默认文件为 `$H8S_CONFIG_DIR/web.token`，首次使用时生成 32 字节随机值，文件权限为 `0600`。更换令牌时先停止服务，移走旧文件再重启，并重新配对工作台与扩展。

## 账号与透镜

- 扩展只读取页面上的账号控件、会话路径和已呈现的消息，不请求 Cookie 权限。账号键优先使用稳定标识或邮箱的摘要，其次使用去掉图标和套餐的显示名摘要。Gemini 还可使用 `/u/<n>` 槽位。身份未就绪时书签耳显示「等待账号」，暂停自动登记、注入和归档。此时仍可输入或切换别名，点击「自动识别」可解除别名。旧的 `<provider>:default` 仅用于查找别名。升级不会合并或删除已有账号与原片，首次识别出新键后请核对注入模式与场域。
- 工作台可直接修改每一行的注入模式、场域、域和回流策略。新发现的账号跟随默认规则，单独编辑后使用自己的规则。匹配顺序为精确账号、同平台 `*`、跨平台同名键、全局 `*/*`。`label` 仅用于显示。
- `auto` 默认挂载无历史新会话的首轮开局，点右侧 × 可跳过本轮。`manual` 在菜单中点「本轮挂载」后生效，可在发送前取消。切换账号、路由或新会话会重置本轮选择。`off` 和后续回合仅归档。
- 草稿保持原样，发送时才在提问前拼入开局。首轮发送时若账号尚未就绪，扩展最多等 500 毫秒。超时或连接失败时原消息照常发送。等待期间编辑草稿、切换账号或离开页面会取消本次挂载和发送。已发送的开局在用户气泡里折叠为一行，可随时展开。折叠只影响网页显示，平台收到的消息和本地原片都包含完整开局。
- 场域留空使用 `workspace:general`。域留空时，开局可见集沿用 `scope_visibility`，编译归属按 `domain_routes` 和默认域解析。显式选域会把开局限制在该可见域，并固定网页便签的编译域。心核与跨场域印记仍遵循通用开局契约。工作台可预览关闭注入的账号，扩展不会取得该账号的开局原文。
- 心核保存和提案审批先追加 `outbox.jsonl`，成功响应 `status=queued` 和 `op_id` 只表示本机已排队。当前标签页的 `sessionStorage` 暂存操作 ID 和对象标签（心核文件名，或提案目标与同意、驳回动作）。刷新时按 ID 分别显示仍排队及已确认的操作。驳回决定已确认表示账本采纳了该决定。账本拒收操作会另行提示。断开配对会清空标签页的跟踪列表。单机用 `h8s compile --stage0-only` 落账，云边部署按已有 `h8s sync` 流程上传并拉取后续快照。Hub 接收入箱后仍需编译处理。

已有 `config.json` 无须迁移。以下片段可合并到配置中。手动修改文件后重启服务，工作台内的修改即时生效。

```json
{
  "web": { "listen": "127.0.0.1:17880" },
  "web_accounts": [
    { "provider": "*", "account_key": "*", "inject_mode": "manual", "compile_policy": "compile" },
    { "provider": "gemini", "account_key": "gemini:u0", "label": "调研", "inject_mode": "auto" },
    { "provider": "chatgpt", "account_key": "chatgpt:default", "label": "绘图", "scope": "craft:3d", "domain": "work", "inject_mode": "off", "compile_policy": "archive_only" }
  ]
}
```

## 原片与编译

扩展在当前网页上观察消息，生成结束并静置 1.6 秒后提交增量。重开历史会话会补报已渲染的回合。只在手机上存在、从未打开或尚未加载到网页的内容无法采集。离线时不会把原片另存到浏览器，恢复连接后可在原页面重试或重新打开历史会话。未提供消息时间的页面采用本次采集时间。站点更新 DOM 后可能需要调整 `providers.js`。

- 每个会话是 `$H8S_DATA_DIR/webchats/<provider>/<safe_account>/<safe_conversation>.jsonl` 下的明文原片，保留注入块和原始元数据。路径段中不适合作文件名的键会转为摘要。`id` 对应物理行，`turn_key` 用来去重，`seq` 记录显示顺序。纯追加保留旧字节，定稿修订按原行号原子替换。`jsonl://...#L<n>` 锚点相对于 `webchats/`。
- 长会话分段加载时，扩展优先使用页面提供的全局回合序号。只有局部序号时，扩展会随增量附上相邻的已知消息，服务端按重叠的 `turn_key` 对齐。没有重叠且缺少更早时间证据时，整段按采集顺序追加，无法推断真实先后。
- `archive_only` 跳过整个会话，保留原片。改回 `compile` 后，未编译的历史可在下次扫描进入原有静置窗口、提取门控和折叠流程。切换策略不会抹去以前已编译的结论。编译前会剥离注入块。
- 默认 `h8c` 主源继续使用 `control.sock`，并在 Stage 1 追加本地网页源。主源不可用时仍会报告主源错误。无 `h8c` 的单机可将 `source.driver` 设为 `jsonl` 并将 `source.jsonl_dir` 指向该网页原片目录。完整编译沿用已配置的冷路径模型。现有边缘同步只传操作与快照，网页原片和账号表留在本机。

## 本地 HTTP 接口

全部业务请求都要求 `Authorization: Bearer <token>`。Host 必须匹配本次监听地址。允许本机页面同源请求及 Chrome、Firefox 扩展来源，预检只对合法来源开放。扩展后台通过标准 CORS 访问回环，避免主机权限导致浏览器省略 GET 的 Origin。令牌不放在 URL 中。

| 接口 | 输入与结果 |
|---|---|
| `GET /api/v1/state` | 有效账号路由、可选域、当前修订、待批提案、可编辑心核及配额。可重复传 `op_id`，`receipts` 仅返回所查 ID 在当前快照中的终态 `applied` 或 `rejected` |
| `GET /api/v1/open` | 用 `provider` 与 `account_key` 选择账号，或传 `scope`、`domain` 自定义透镜。`mode` 可为 `interactive` 或 `worker`。`tier` 可为 `full`、`static` 或 `delta`，省略时随[本机同步标记](../docs/design/03-opening-and-interfaces.md#opening-tiers)自动选择完整或增量开场。返回 `xml`、`characters`、`estimated_tokens` 和 `snapshot_rev` |
| `PUT /api/v1/accounts` | 每次提交一条完整账号规则。仅发现时传身份、标签及 `discovered: true`，保留已有设置 |
| `POST /api/v1/webchats/sync` | `provider`、`account_key`、`account_label`、`conversation_id`、`title`、`model`、`updated_at_ms` 和 `messages`。每条含 `id` 或 `turn_key`，以及 `seq`、`role`、`text`、`time_ms`。全局序号另标 `global_seq: true`，省略时按局部序号合并 |
| `PUT /api/v1/core` | `target_file` 仅允许 `self.md` 或 `counterpart.md`，另传 `content` 和可选的 `expected_updated_at` |
| `POST /api/v1/proposals/verdict` | `target_id`、`expected_created_at`、`verdict`（`approve` 或 `reject`）和可选的 `reason` |

## 打包与验证

从仓库根目录执行以下命令。扩展运行时无第三方依赖，打包仅用 Python 标准库。Firefox 桌面包面向 140 及以上版本，使用后台脚本列表，并按 [Mozilla 内置数据授权分类](https://extensionworkshop.com/documentation/develop/firefox-builtin-data-consent/)声明会传给本机服务的账号标识、对话、页面内容和会话访问记录。

```sh
python3 extension/package.py /tmp/spine-chromium.zip
python3 extension/package.py --firefox /tmp/spine-firefox.zip
node --test extension/test/*.test.cjs
```

浏览器测试另需本机可用的 `playwright` 模块、支持加载扩展的 Chromium 或 Chrome for Testing，以及 `unzip`。可设置 `CHROME_PATH` 指定可执行文件。脚本在临时目录启动随机端口服务和独立浏览器，拦截三家站点请求并使用本地页面样本。

```sh
work=$(mktemp -d)
CGO_ENABLED=0 go build -o "$work/h8s" ./cmd/h8s
H8S_TEST_BIN="$work/h8s" node extension/test/smoke.cjs
```
