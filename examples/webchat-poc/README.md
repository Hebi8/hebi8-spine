# Gemini WebChat 归档验证

这是早期回放实验。后续的独立浏览器和真实 h8c 接收端见[三仓接手指南](../../docs/webtask/README.md)。

目标是让用户在离开浏览器后仍能拿到已采内容和晚到回执，并知道哪些中间步骤没有证据。此目录是隔离演示，未接入已安装的扩展、h8s 或 h8c 服务。

## 运行

从仓库根目录执行。默认使用合成会话和临时目录，退出即清理。

```sh
CGO_ENABLED=0 go run ./examples/webchat-poc
CGO_ENABLED=0 go test -v ./examples/webchat-poc
```

第一条命令演示收端提交后回执丢失、采集端重开、另一设备重复补交和晚到回复。预期显示 13 条唯一事件，编译 1 次，重放扫描 0 次，离线检索命中 1 条。演示用固定生成器替代模型，在临时 Unix socket 上模拟 h8c 读取协议。实际执行的是项目的 H8CReader、compile.Run、快照发布、原话授权核验与 Reader.Recall。输出的锚点只在演示期间有效。

本机已有 Playwright 和配套 Chromium 时，可以再跑离线页面。可用环境变量 `CHROME_PATH` 指定浏览器可执行文件。

```sh
node examples/webchat-poc/browser.cjs
```

测试会启动两次独立 Chromium 和四次 Go 回放进程。第一次浏览器退出后，进程把可见事件放入离线队列。两个浏览器都未运行时，合成的原生回执和队列一起交付。第二次浏览器打开后补齐正文，再重放一次。断言两张有效待确认卡、零点击、一个回执、一条正文。切换账号、会话或任务后拒绝旧视图，禁用按钮、隐藏卡片和工具正文不进入回答。缺少卡片身份时记录缺口。

## 哪些数据可信

| 证据 | 用途 | 边界 |
| --- | --- | --- |
| 网页或原生端已确认归属的正文 | 按会话、轮次和修订号合并 | 不用会话标题、视口下标或抓取时间判断同一条消息 |
| 运行中的可见步骤、卡片、产物 | 按任务保留事件，允许一个会话下有多个任务 | 关闭、隐藏或消失不代表同意。没有采到的步骤记录为缺口 |
| Agent 自述的完成回执 | 显示为来源为 agent 的证据 | 单独列出独立验收。示例中的产物及其核验均为合成数据 |
| 旧版 JSONL | 保留原行锚点，读取完整行，拒绝混入其他账号或会话 | 历史 user 行还需独立确认是用户输入。示例用已知输入 ID，生产端尚需采集提交依据 |
| 原生单轮探针 | 在已匹配提示词和回答控件之间检查单独一行的结束标记 | 只返回计数。依赖本次观察的中文辅助功能树格式，未实现常驻桌面采集 |

只将确认过的用户正文和助手正文交给编译器。步骤、审批、工具结果与回执保留在归档时间线中。测试还会调用真实的 SyncWebChat 生成旧档，检查原文件未变、同时间同条数的编辑生效，以及旧档和模拟接收端共存时只有一次编译。

## 传输与重放

`-replay` 读取标准输入中的合成 JSONL 事件并输出接收端当前时间线，不调用模型或编译器。演示只接收 `demo` 账号。在同一个私有临时目录下执行即可跨进程复现。下例使用示意时间。

```sh
work=$(mktemp -d)
printf '%s\n' '{"account_key":"demo","conversation_id":"chart","task":"render","id":"step1","version":1,"order":1,"kind":"step","text":"校对图例","origin":"web","observed_ms":1000}' |
  go run ./examples/webchat-poc -replay -offline -dir "$work"
printf '%s\n' '{"account_key":"demo","conversation_id":"chart","id":"assistant:reply","version":1,"order":2,"kind":"assistant","text":"已导出","origin":"native","observed_ms":2000}' |
  go run ./examples/webchat-poc -replay -dir "$work"
go run ./examples/webchat-poc -replay -dir "$work" </dev/null
```

预期先得到空数组，再得到两条事件，最后仍为两条。指定 `-dir` 会在该目录保留两份 PoC 数据库。仅使用合成数据，输入字段白名单不能识别正文里夹带的敏感信息。

- 发送端持久化事件和已确认游标。接收端以账号、会话、任务、事件 ID 和修订号去重。回执丢失时从首个未确认事件重发，修订沿用首次锚点。同版异文返回冲突，暂停该队列，避免猜测哪个副本更新。
- 两端都检查 `archive_only`。离线期间改为仅归档的事件在下次排空时跳过。接收端收到显式删除后保留墓碑，拒绝离线副本回灌，并让编译器处理已派生便签。没有实现远程删除传播或从界面消失推断删除。
- 读取适配器使用独立的 `web-poc` 来源，只处理演示数据，避免同时扫描旧 JSONL。生产整合仍需在 h8c 增加原片入口、保留账号路由与旧锚点映射，按会话切换唯一编译来源，并保留其他提供方的既有读取路径。

## 采集边界

[Google 任务说明](https://support.google.com/gemini/answer/17094507?hl=en)区分远端执行与本机 Chrome 执行。[Agent Activity](https://support.google.com/gemini/answer/19051148?hl=en) 还承载持续对话内的后台任务。原生侧栏、网页正文和任务面板各自覆盖部分视图。

[gemini-pstack 的会话恢复说明](https://github.com/klarkxy/gemini-pstack/blob/c35ded43063f69a977d2e83c4b4529580e780b27/skills/pstack/references/playbooks/session-pickup.md#L13)提供了 Gemini 内部任务读取线索。一次只读探针报告能列举和翻页，但返回扁平转录，未验证逐轮 ID、工具原文、普通 Chat 或完整历史。此演示不调用内部接口。授权卡形态参考[公开的界面观察代码](https://github.com/Krittof/gemini-web-bridge-cli/blob/8d9dd2b2eab9aa6695a9ec009b90f22f55dcde9c/extension/src/content/bridge-dom.js#L156-L191)，未引入自动点击。

实机单轮观察中，离开对话后可以回来读取最终回答，运行中看见的三条进度在完成后的默认视图中均未出现。全程无人值守、锁屏或休眠期间的补采，真实跨机传输、真实页面的稳定任务标识及修订号、Canvas 和完整工具结果仍待验证。离线测试提供的账号绑定、稳定标识、修订号与排序都是已知输入。
