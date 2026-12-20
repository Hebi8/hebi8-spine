# Gemini Web Task 接手指南

**这是一份保留现状的实验分支，未合并，也未部署。** 已经用真实账号验证的是 Chrome 扩展给新 Task 注入 Spine 开场、收到回答和本地归档。Orbit 的换机、自动审批和 h8c 回流在隔离环境跑通，提供方网页与模型返回使用合成样例。

- 想直接使用网站或 Mac 客户端，先看[客户端操作、调查来源和已知限制](clients.md)。
- 想继续开发，先跑下面的四组联调，再看[执行器配置](../../examples/webtask/README.md)、[归档协议](../webchat.md)和[最早的离线回放实验](../../examples/webchat-poc/README.md)。
- 想确认哪些场景还缺证据，直接看[接手后的验收顺序](#接手后的验收顺序)。

## 三个仓库一起用

三个仓库都选 `poc/gemini-webtask`。下表链接固定在这次交接的实现提交，分支头另外补充了文档。基线是开始这项实验时使用的代码，未包含后来主线的全部修改。集成时从各自的最新目标分支移植增量，尤其要保留 Spine 的并发保存、身份绑定和编译修复，以及 Orbit 后续的会话和模块调整。

| 仓库 | 实验基线 | 对应源码 | 负责范围 |
|---|---|---|---|
| Spine | `91906aa` | [72f057c](https://github.com/Hebi8/hebi8-spine/tree/72f057ccdd92933ad8f9db7a42c269dab3573d28) | 扩展、开场渲染、独立浏览器、原生只读观察、审查与原片转交 |
| Orbit | `6d42bf3` | [358c2e6](https://github.com/Hebi8/hebi8-Orbit/tree/358c2e6ed56ae3a0bf7bf2dc463b9ee34c9cd604) | 任务页、Hub 状态与审批、Runner RPC、普通会话换机 |
| hebi8XC | `bee201b` | [344b131](https://github.com/Hebi8/hebi8XC/tree/344b131abd74ad803ca10bf2c5e843746935fbbb) | 本机写入口、修订、检索、同步与遗忘 |

### 从空目录复现

需要 Go 1.27.3 或更高版本、Node.js 22+、npm、pnpm 和 Chrome 或 Chromium。以下命令使用本次分支，适合在新的 macOS 开发目录执行。Linux 上将 `CHROME_PATH` 改为当地的浏览器可执行文件路径，使用短的临时目录。无需提供真实账户或模型密钥。

```sh
set -eu
branch=poc/gemini-webtask
git clone --branch "$branch" --single-branch https://github.com/Hebi8/hebi8-spine.git
git clone --branch "$branch" --single-branch https://github.com/Hebi8/hebi8-Orbit.git
git clone --branch "$branch" --single-branch https://github.com/Hebi8/hebi8XC.git

export ORBIT_SOURCE="$PWD/hebi8-Orbit" H8C_SOURCE="$PWD/hebi8XC"
cd hebi8-spine
export TMPDIR=/private/tmp
export ORBIT_TEST_BIN="$ORBIT_SOURCE/bin"
export H8C_TEST_BIN="$PWD/bin/h8c" H8S_TEST_BIN="$PWD/bin/h8s"
export WEBCHAT_TEST_BIN="$PWD/bin/h8s-webchat"
export CHROME_PATH="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
mkdir -p bin
(cd "$ORBIT_SOURCE" && pnpm --dir web install --frozen-lockfile && make build-web && CGO_ENABLED=0 go build -o bin/ ./cmd/h8o-hub ./cmd/h8o-runner)
(cd "$H8C_SOURCE" && CGO_ENABLED=0 go build -o "$H8C_TEST_BIN" ./cmd/h8c)
CGO_ENABLED=0 go build -o bin/ ./cmd/h8s ./cmd/h8s-webchat
npm --prefix examples/webtask ci --ignore-scripts
node examples/webtask/demo.cjs
```

验收命令会启动临时 Hub、三个本机 Runner、独立浏览器、h8c 和 Spine，结束后清理。**不要把演示 Hub 开放到局域网或公网。** 它只供本机开发使用，采用回环开发模式。四组成功输出依次表示：

1. 开场预览、唯一提交、确认卡可见。
2. 转交 B，拒绝不同账号和旧卡，关闭 A 的浏览器及 h8c 后仍可由 B 拿到完成回执。
3. 重启 Hub、来源执行器与 h8c 后成功补交，仅编译一次，能离线检索。
4. 并发任务、固定审查器、单任务全同意、人工例外和拒绝均按预期执行。

### 手动看一遍

在同一终端执行 `node examples/webtask/demo.cjs --serve`，打开输出的 `#/webtasks` 地址。以下图片只含离线样例。目录里的 [Demo.command](../../examples/webtask/Demo.command) 是打包入口，单独下载脚本不会带齐依赖。需要制包时，按上述步骤构建后运行 `examples/webtask/pack-demo.sh "$PWD/bin/WebTask-Demo"`，目标目录必须尚不存在。私有演示二进制、浏览器配置、令牌、真实会话及模型密钥均未上传。

1. 选 `desk-a`、Spine 开场和手动确认，输入虚构任务，核对预览后点击「运行演示」。
2. 等待确认卡。选择 `other-account` 应失败，选择 `desk-b` 会转交观察与审批，权限回到手动。另一客户端可打开同一任务地址处理卡片。
3. 点「允许一次」或「拒绝」，查看最终回复，展开过程。另开任务并选「自动审查」，输入 `review case` 可触发样例批准。选择「本任务全同意」需额外勾选，正文以 `[manual]` 结尾可模拟需要本人处理的操作。
4. 按 Control-C 结束。若要重放桌面和窄屏交互，另装 Python Playwright，再运行 [check-ui.py](../../examples/webtask/check-ui.py)，参数为该演示的回环地址。

![桌面新建任务及合成开场预览](start.png)

<details>
<summary>查看窄屏审批和桌面回执</summary>

![窄屏查看已转交的确认卡](mobile.png)

![桌面查看唯一审批与归档回执](receipt.png)

</details>

## 代码从哪里接

| 想修改的环节 | 入口与需要守住的行为 |
|---|---|
| 网页首轮 | [content.js](../../extension/content.js)、[providers.js](../../extension/providers.js)。按账号和路由验证编辑框提交，不能把网页按钮当作本人输入。 |
| 独立浏览器 | [worker.cjs](../../examples/webtask/worker.cjs)、[page.cjs](../../examples/webtask/page.cjs)。登录、任务模式、确认卡和结束条件均依赖可见界面，页面变化先补固定样例。 |
| macOS 只读观察 | [native_darwin.go](../../internal/webchat/native_darwin.go)、[native.go](../../internal/webchat/native.go)。先核对唯一选中项和已登记的会话，再匹配末条正式提问。 |
| 路由与审批 | [Orbit 设计说明](https://github.com/Hebi8/hebi8-Orbit/blob/358c2e6ed56ae3a0bf7bf2dc463b9ee34c9cd604/docs/architecture/webtasks.md)、[Hub](https://github.com/Hebi8/hebi8-Orbit/blob/358c2e6ed56ae3a0bf7bf2dc463b9ee34c9cd604/internal/hub/webtask.go)、[页面](https://github.com/Hebi8/hebi8-Orbit/blob/358c2e6ed56ae3a0bf7bf2dc463b9ee34c9cd604/web/src/pages/WebTasksPage.tsx)。旧版本、重复决定和跨账号转交都应失败。 |
| 自动审查 | [review.go](../../internal/webchat/review.go)。只在显式配置时调用模型。测试模型见 [model-fixture.cjs](../../examples/webtask/model-fixture.cjs)。 |
| 交付与编译 | [管道](../../internal/webchat/task.go)、[检查点](../../internal/webchat/sync.go)、[h8c 写入协议](https://github.com/Hebi8/hebi8XC/blob/344b131abd74ad803ca10bf2c5e843746935fbbb/docs/design.md#local-webchat-ingestion)、[真实接收端集成测试](../../internal/webchat/integration_test.go)。检查归档回执和编译结果时分开计数。 |

## 接手后的验收顺序

1. **先验证独立账号窗口。** 在全新的专用浏览器配置里手动登录，选手动确认。用无副作用的单轮问题核对 Task 模式、开场、唯一会话、独立助手回执和归档。真实账号验证过的扩展与本分支的独立执行器是两条路径。
2. **再做真实权限卡。** 记录控件类型和稳定 ID 能否取得即可。覆盖单次允许、拒绝、转去原应用处理、卡片变更、登录和持久授权。对照真实卡形态再评估是否开放自动处理。
3. **跨两台物理机验证。** 两台电脑分别通过了同机多 Runner 测试。仍需两台设备各自登录同一提供方账号，验证转交、来源离线、重启、恢复及不重复提交。手机实机还要单独检查断网重连和触控操作。
4. **再评估模型。** 用脱敏样本比较人工判断和实际审查模型，至少分开公开读取、混合读写、发布、删除和持久授权。固定模型输出只能验证控制流程。
5. **最后评估缺失内容。** 分别检查长对话虚拟滚动、折叠步骤、独立任务与 Agent 内嵌任务、Canvas、附件和输出文件。保留缺口，不能从一个完成标记推断产物确实存在。
6. **合并前核对基线。** 试验时还将 Spine 改动单独应用到 `cd3ffe7` 验证。普通分支和该副本的 Go 测试通过。Orbit 的 `TestBundleSwapRelaunch/client` 在 macOS 整套竞态测试中曾发生签名写权限错误，未改动的 `6d42bf3` 同样复现，单独复跑可通过。不要据此宣称整个套件全绿。
