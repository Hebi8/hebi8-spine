# Orbit 里的 Gemini Web 任务

[三仓版本、截图与验收清单](../../docs/webtask/README.md) · [网站与 Mac 客户端实测](../../docs/webtask/clients.md)

打开 Orbit 的「新建线程 → Web 任务」。选设备和审批方式，填写正文，点「核对账号和开场」。确认目标账号、开场字数、是否回流 h8c 后，再选「发送任务」。启动真实任务会将正文和勾选的开场发给 Google。

本目录包含独立浏览器执行端、完全本地的提供方样例、模型样例和多进程验收。配合支持 `webtask.v1` 的 Orbit Hub/Runner 和支持 `--webchat` 的 h8c 使用。已经安装的旧版 Orbit 不会自动多出入口。这个实现没有安装登录启动项，也不要求更换日常浏览器插件。

## 先试离线演示

预构建 Mac 演示包见 [双击启动与自动验收](DEMO.md)。从源码运行需要 Go、Node.js 22 或以上、pnpm 和三个项目的联动分支。以下在 Spine 仓库根目录执行，`ORBIT_SOURCE` 和 `H8C_SOURCE` 指向对应源码目录。

```sh
if [ "$(uname -s)" = Darwin ]; then export TMPDIR=/private/tmp; fi
export ORBIT_TEST_BIN="$ORBIT_SOURCE/bin"
export H8C_TEST_BIN="$PWD/bin/h8c"
export H8S_TEST_BIN="$PWD/bin/h8s"
export WEBCHAT_TEST_BIN="$PWD/bin/h8s-webchat"
mkdir -p bin
CGO_ENABLED=0 go build -o bin/ ./cmd/h8s ./cmd/h8s-webchat
(cd "$H8C_SOURCE" && CGO_ENABLED=0 go build -o "$H8C_TEST_BIN" ./cmd/h8c)
(cd "$ORBIT_SOURCE" && pnpm --dir web install --frozen-lockfile && make build-web && CGO_ENABLED=0 go build -o bin/ ./cmd/h8o-hub ./cmd/h8o-runner)
npm --prefix examples/webtask ci --ignore-scripts
# 可换成本机 Chrome 的绝对路径，或安装 Playwright 对应的 Chromium。
export CHROME_PATH="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
node examples/webtask/demo.cjs
node examples/webtask/demo.cjs --serve
```

`demo.cjs` 使用随机回环端口、独立 HOME、独立 Chromium 目录、临时 h8c 控制套接字、一个真实 Hub 和三个本机 Runner。演示模式拦截浏览器请求，只返回本地页面，审查和编译均使用固定样例。不会登录 Google。只填写虚构任务。程序结束时删除该次临时目录。默认验收依次检查以下场景。

1. 预览只向 Hub 返回账号摘要、版本、字数和场域。开场注入一次，同一预览重复提交只产生一条任务。
2. 在 A 上看到确认卡，尝试转给不同账号后拒绝，转给 B 后恢复手动确认。旧卡、旧版本和重复点击都不能再批准。
3. 关闭 A 的浏览器执行端和 h8c，B 收到最终回复。重启 Hub、A 和 h8c，确认来源仍是 A，只有一条提问和一条回复。编译后能检索到一条有用户原话依据的便签，再跑一次不会重复扫描。
4. 并发执行自动审查、显式同意和人工接管。检查临时步骤、工具、审批、产物提示、回复和拒绝记录。

`--serve` 保持演示前台运行，访问打印出的 `#/webtasks` 地址。加 `--show` 可在可见的独立 Chromium 窗口直接操作样例确认卡。默认不开放局域网端口。测试可运行 `node --test examples/webtask/browser.test.cjs` 和 `TMPDIR=/private/tmp go test -count=1 ./internal/webchat`。后者需要上面的 h8c 环境变量才能覆盖真实接收端。macOS 上使用短临时路径，避免 Unix 套接字路径过长。

## 接真实浏览器

**仅在希望启用的设备上操作。** 一个执行器管理一个独立的浏览器配置目录。保留这个目录才能在重启后恢复已确认的会话。它含登录状态和本次提交的本地凭据，权限应为 0700。不要将其放入仓库、发送给其他人，或复制日常浏览器的登录态。首次登录由本人在独立窗口完成。

```sh
export TASK_HOME="$HOME/.local/share/orbit-webtask"
export H8O_WEBTASK_SOCKET="$TASK_HOME/tasks.sock"
node examples/webtask/worker.cjs --live --state "$TASK_HOME" --identify
```

`--identify` 最多等五分钟，只依据可见账号控件计算与扩展兼容的账号键，无法确认身份时停止。不会以账号槽位、昵称、会话标题或相同问题猜测账号。核对 [账号路由与归档来源](../../docs/webchat.md) 后，将账号键设为本机的 `TASK_ACCOUNT`，再运行执行器。

```sh
node examples/webtask/worker.cjs --live --state "$TASK_HOME" \
  --account "$TASK_ACCOUNT" --socket "$H8O_WEBTASK_SOCKET" \
  --collector "$WEBCHAT_TEST_BIN"
```

在另一终端使用相同的 `H8O_WEBTASK_SOCKET` 环境启动配套的 Orbit Runner。一个进程监听本机私有套接字，另一个维持 Runner 到 Hub 的既有连接。没有配置套接字的 Runner 不会出现在候选范围。通过已配对的 Orbit 页面在桌面或手机操作，不要将套接字、浏览器调试口或演示 Hub 暴露到网络。

## 手动与自动审批

- 手动模式为默认值。只有在当前任务的独立页面里找到可唯一归属的一次性确认卡，Orbit 才显示「允许一次」与「拒绝」。页面没有可靠标识、存在多张卡、只提供永久许可、需登录或系统确认时，保留给本人在原应用处理。只观察到卡片消失会记录缺口。
- 「自动审查」需要执行器显式启用 `--reviewer spine`，或指定一个本机可信程序的绝对路径。默认不调用模型。启用 spine 后，`h8s-webchat --review` 使用当前配置里的 `llm` 生成器，支持 `exec` 与 `openai_compat`。请先核对模型、费用和数据去向。模型能看到任务正文、可见动作及最近至多 12 条过程摘要。开场块不会作为审查输入发送。模型需返回 decision、risk、reason，只有明确的 read + allow 才能请求一次放行，未知、写入风险或模型失败会停下来。检测到的敏感卡仍需人工处理。模型不是可信的授权来源，接入真实账号前先用低风险操作验证。
- 外部审查器通过 stdin 接收 `{"prompt":"…","action":"…","events":[{"kind":"step","text":"…"}]}`，stdout 返回 `{"decision":"manual","reason":"…"}`。可用决定为 allow、deny、manual。它是操作者主动选择的可执行策略，输出会直接用于本任务的可处理卡，不要把网页提供的命令接到此处。
- 「本任务全同意」需明确勾选，只适用于本任务可自动处理的单次动作。换机、暂停后恢复、决定没有收到确认时均回到手动。不会改动 Gemini 的「始终允许」、macOS 权限或其他会话的授权。

## 恢复、归档与限制

预览冻结五分钟内本次要发送的开场，提交前重查配置和快照。遇到账号、场域、版本变化或开场已关闭，停止发送。接收任务后，Hub 先保存提交意图，再由执行器在独立窗口打开 Task。进程在点击附近中断时只允许恢复观察，禁止盲目再发。若既没有已确认的会话标识，也没有原窗口，需要本人核实平台状态。

Web 任务可转交给登录相同账号、能核实同一会话首轮的另一个执行器。转交的是观察和审批，不移动 Google 的计算进程、文件或登录态。已确认的会话可以由专用浏览器重新打开，日常浏览器可以退出。执行设备休眠、页面虚拟化、短暂的离线间隔、服务端不再展示已完成步骤都可能产生缺口。程序不读取隐藏推理、浏览器 Cookie 或非公开接口。只支持能可靠定位的新任务首轮；后来新增的独立提问会让本次绑定失效。

Orbit Hub 记录任务正文、可见事件、确认状态、用户选择和最终回复。开场原文留在来源机、提供方和符合策略的原片中。请只在可信的个人 Hub 使用。h8c 转交需来源机及编译机配置同一明确的 `web_archives` 来源、`new_only` 和允许编译的账号。来源机不可用时保留待转交记录，接收端返回成功才确认，遗忘或策略关闭会停止回灌。真实编译仍按 h8s 既有编译计划执行。

真实页面控件会随版本、语言、账号和地区变化。原扩展在 Mac 上完成过一次真实首轮注入和本地归档；独立执行器对真实 Gemini 的提交、自动审批、跨物理机接管和长时运行仍需要独立验收。离线运行中用的动作、样例产物和模拟模型结论不能证明这些能力已经在提供方上线。

使用 Python Playwright 时，可在演示前台运行期间执行 `python3 examples/webtask/check-ui.py URL`，URL 使用演示打印的回环地址。脚本会新建样例任务，在另一个 390 像素宽的窗口转交、批准后立即关闭，检查原窗口的回执与审批次数。
