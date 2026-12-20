# Gemini 会话补采与 h8c 归档

[三仓接手指南](webtask/README.md) · [网站与 Mac 客户端实测](webtask/clients.md)

这条链路默认关闭。开启后，浏览器扩展先将已显示的回合保存到本机，独立命令 `h8s-webchat` 再通过本机 `control.sock` 交给 h8c。浏览器可以退出。若开启原生补采，采集器还能从正在运行的 Gemini.app 读取当前选中会话的可见进度和晚到回复。

[Orbit 联动演示与独立浏览器操作说明](../examples/webtask/README.md)覆盖从 Orbit 发起新任务、切换观察机、人工与自动审批及回执补传。普通扩展和原生只读采集器继续独立使用。原生补采仅接受稳定且已经提交验证的最后一条提问。若其后多了无法核实的授权气泡，本轮停止匹配，避免把授权提示当作提问。

## 先看适用范围

| 场景 | 行为 |
| --- | --- |
| Gemini 已显示稳定的提问气泡，回答仍在生成 | 扩展核对可信提交动作、账号、会话、气泡 ID 和正文。匹配时优先保存提问，不保存流式半截回答 |
| 关闭浏览器，本机 h8c 暂不可用 | 未确认的事件保留在数据目录中。下次运行或前台轮询恢复时重发 |
| 浏览器关闭，Gemini.app 仍在运行 | 可尝试读取主窗口已选中的会话。需要系统已允许采集器读取辅助功能，侧栏提供选中项和会话 ID，且本地末条提问与窗口中唯一的一条同文提问匹配 |
| 机器休眠、锁屏、App 退出、切到其他对话 | 不会启动 App、切回原窗口或唤醒机器。恢复后仅能读取仍然显示的内容。消失的中间步骤无法保证恢复 |
| 多个账号出现相同会话 ID、末条提问重复、页面缺少可靠 ID | 不猜测归属。缺少稳定轮次 ID 的网页记录只上传缺口标记 |
| 权限卡、工具输入和产物 | 未经编辑框提交核对的 user 气泡按 `prompt` 元数据归档。采集器不点击权限按钮。完整工具结果、Canvas 文件和审批历史没有自动回放保证 |

## 配置

1. 用支持 `--webchat` 的 h8c 构建作为采集机的来源节点。接收端仅在 `h8c up` 启用 `--webchat` 时开放本机写入口。停用该参数可关闭写入，已入库内容仍按 h8c 的信任与归档机制共享。先更新消费端，再启用采集端。旧版 Spine 不识别新增的账号归属。
2. 在仓库根目录构建 `CGO_ENABLED=0 go build -o bin/h8s-webchat ./cmd/h8s-webchat`。更新[本机工作台和扩展](../extension/README.md)，并保留原有配对。独立命令不安装服务。macOS 通过 purego 加载系统辅助功能框架，普通 `h8s` 命令不加载它。
3. 在采集端和编译端各自的配置中设置同一来源节点及账号。以下是需要合并的字段。账号键从现有 `web_accounts` 复制，`node_id` 用采集机的 `h8c id` 输出中的不可变 ID。示例均为虚构值。

```json
{
  "source": {"driver": "h8c"},
  "web_accounts": [{
    "provider": "gemini",
    "account_key": "gemini:sample",
    "scope": "repo:sample/chart",
    "domain": "work",
    "compile_policy": "compile"
  }],
  "web_archives": [{
    "provider": "gemini",
    "account_key": "gemini:sample",
    "node_id": "0123456789abcdef",
    "new_only": true
  }]
}
```

`new_only` 只登记配置生效后，扩展在新对话中观察到的首次正式提交。已有文件、旧对话的后续消息、编辑旧消息、临时路由和授权按钮都不能触发登记。工作台使用加载的配置，手动改配置后要让工作台重新加载。每个账号使用一个来源节点。不要使用通配账号或随登录顺序变化的账号槽位。

只归档一个已有会话时，可把 `"new_only": true` 换成 `"conversation_id": "sample-thread"`。**这会提交该会话已有的合格原片**。未部署过来源标记的旧档无法追溯当初的账号策略，启用前确认范围。新版本在仅归档期间写入的内容会保留本机限制。现有普通本地 JSONL 账号的策略切换规则保持不变。

## 运行和验证

```sh
bin/h8s-webchat --check-native
bin/h8s-webchat
bin/h8s-webchat --native --watch 5s
```

第一条只检查 macOS 辅助功能访问，不请求授权。第二条执行一次本地转交。第三条在前台持续观察，按 Ctrl-C 结束。没有辅助功能权限时浏览器转交仍可执行，原生读取会报错。机器重启后需要重新运行采集器。当前没有安装登录启动项或定时任务。

`captured` 是新增待传事件数，`delivered` 是收端确认数，含幂等重放。`native_matched` 表示原生视图匹配，不能据此推断交付成功。查询原片用 `h8c sessions --agent webchat --json`，再用返回的引用执行 `h8c show NODE/KEY --all --json`。消息中的 `web` 字段保留来源、版本、采集时间和可用的旧锚点。只有明确的发生时间才写进消息的 `time`。跨设备同步沿用 h8c 的现有策略。

- 默认数据目录下的 `webchat-delivery/` 存放权限为 0600 的逐会话检查点。新事件先原子落盘，再检查套接字的节点 ID，收端提交并回传正确的节点、会话、计数与版本后才清掉已确认正文。409 表示修订冲突，保留队列。410 表示已遗忘，停止该会话的回灌。不要删检查点来重置版本。
- 同一提问下的首条网页回复可以修订原生补到的回复，保留消息 ID。顺序依据已观察到的稳定回合，不能恢复未见过的绝对顺序。原 JSONL 不搬移。h8c 遗忘不删除原网页文件或提供方对话。
- 编译端只接收匹配节点和账号的正文，过滤元数据、未核实的输入和 `archive_only`。已交给 h8c 的新会话不再从本机 JSONL 编译。显式接入已编译过的历史时，原 JSONL 保留编译归属，避免重复生成便签。采集和编译分开运行，普通 `h8s sync` 不携带网页原片。
- 不读取浏览器 Cookie、登录凭据或隐藏推理。页面正文可能含敏感文本，转交前会使用 Spine 现有凭据规则脱敏，规则无法识别任意私密内容。

## 隔离验收

指定已构建的三个二进制绝对路径。测试会创建一次性目录，启动禁用发现、禁用 Web、只监听回环的 h8c 节点，使用合成对话与固定生成器。浏览器用例需要 Playwright 和配套 Chromium，可通过 `CHROME_PATH` 指定。

```sh
export H8C_TEST_BIN=/path/to/h8c
export H8S_TEST_BIN=/path/to/h8s
export WEBCHAT_TEST_BIN=/path/to/h8s-webchat
go test -count=1 -v ./internal/webchat
node extension/test/webchat.cjs
```

未提供 `H8C_TEST_BIN` 时，Go 测试跳过跨程序用例。原生解析测试使用合成辅助功能树，实机授权和真实账号的端到端验收需另行进行。
