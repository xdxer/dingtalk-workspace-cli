# 小钉本地 Runner

## 一键接入

装好 dws，并且 Codex、Qoder 或 Claude Code 至少有一个已经登录。然后在要接入的电脑上执行：

```sh
dws dev runner setup
```

也可以直接对 Codex 或 Qoder 说：“执行 `dws dev runner setup --yes`，把这台电脑接入小钉。”

连上后，在小钉单聊里说“<节点名> 帮我看看当前目录有哪些文件”。节点名在命令的输出里。

它替你做了这些决定：

- **用哪个 Agent**：在 Agent 里执行就用这个 Agent。否则依次试 Codex、Claude Code、Qoder，先问一句，用第一个能回答的。只装了桌面版 Codex 也可以。指定用 `--channel qoder`。
- **在哪里工作**：在项目目录里执行，就在这个项目里工作。在别处执行，用 `~/Xiaoding`。指定用 `--agent-workdir <目录>`，换目录时再执行一次并带上它。
- **能做什么**：Agent 在工作目录里直接做。超出范围的操作由 Agent 自带的审核决定，不会停下来等人点确认。要更严或更宽，用下面的 `connect` 并指定 `--agent-permission-mode ask` 或 `bypass`。Qoder 在 `ask` 下只能聊天，不能读写文件。
- **装了 Orca**：改为接 Orca Bot，没打开会先打开。有多个 Bot 时选一个默认接收消息的，在脚本里用 `--orca-bot '<Bot 名>'` 指定。

没有登录钉钉会先引导登录。在脚本里执行加 `--yes`。Windows 上连接会占用当前窗口，关掉窗口就断开。

**连接异常，或升级 dws 之后，再执行一次同一条命令。** 它沿用原来的节点和设置，不会多出一个节点。后台进程用的是连接时的 dws 版本，不重新执行就不会更新。

| 提示 | 处理 |
|---|---|
| 还没有登录，或登录已失效 | `dws auth login`，选小钉所在的企业 |
| Codex 或 Qoder 没有回答 | 在终端打开它，登录并确认能正常对话 |
| 本机有多个登录身份 | 加 `--profile <corpId:userId>`，用 `dws profile list` 查看 |
| 当前账号未开放 | 账号还没有开通，联系管理员 |
| Orca 还没启用 Bots | 在 Orca 的 Settings › Bots 里打开并创建一个 Bot |
| 还没连上 | 后台会一直重试。原因看 `dws dev runner status` 的 `lastError` |

几条建议：

- 一台电脑保留一个后台连接。每人跨企业最多 10 个绑定，离线的也算。
- 把 Orca 设为开机启动。Orca 没开时连接会等它，但小钉派来的消息到不了 Bot。
- 电脑合盖休眠时收不到消息，唤醒后自动重连。需要随时可用时，接一台不休眠的电脑。
- 新建 Bot 后再执行一次，让新 Bot 也装上技能。
- 接入前后都不需要把密钥写进命令或环境变量，登录信息由 dws 保管。

## 自定义接入

在要执行任务的电脑上运行 `dws dev runner detect`，查看可用的本地 Agent。以 Codex 为例，在希望 Agent 使用的工作目录执行：

```sh
dws dev runner connect --type dq --channel codex --name WorkMac-Codex --agent-workdir .
```

`--type dq` 选择接入小钉，`--channel codex` 选择执行任务的本地 Agent。保持前台进程运行，按 `Ctrl+C` 优雅停止并注销本次在线会话。使用多台设备时，给绑定取不同的名字，便于指定目标。

- `dws dev runner list` 查看当前账号已注册的设备（可加 `--include-offline` 包含离线节点）。
- `dws dev runner unbind --name WorkMac-Codex --dry-run` 预览解绑步骤；确认后移除 `--dry-run` 执行解绑（也可用 `--binding-id` 清理远端节点）。

同一台设备的多个 Runner 共用本机设备级的任务通知通道与订阅（格式 `<edition>-lr-<12位hex>`，开源版如 `open-lr-...`），多台设备各自独立接收唤醒事件。停止前台进程会保留本机共享订阅，供同机其他 Runner 和以后重连使用。如果该设备的所有 Runner 都已停用，可在 `~/.dws/events/<edition>/personal_stream/*/bus.meta`（配置目录以 `DWS_CONFIG_DIR` 为准）中读取对应 `source_id`，再执行 `dws event status --stream-source-id <source_id> --format json` 查到订阅 ID，并用 `dws event stop --as user --stream-source-id <source_id> <subscribe_id>` 取消（断连后的闲置连接也会由服务端自动回收）。从旧版升级后，原默认来源（开源版为 `open`）的旧订阅仍通过默认 `dws event status --format json` 查询；清理前请先核对是否仍有普通 `dws event consume` 或旧版 Runner 在用，按具体 `<subscribe_id>` 取消，避免误停其他监听。

## 在后台常驻

`setup` 会自动用后台方式连接。自己写 `connect` 时，加 `--daemon` 后连接留在后台，可以关掉终端：

```sh
dws dev runner connect --channel orca --orca-bot '<主 Bot 名>' --max-concurrency 8 --daemon
dws dev runner status
dws dev runner stop
```

- 断网、休眠、Orca 没开时一直重试，间隔最长 60 秒，不会放弃。进程异常退出也会重新拉起。
- macOS 重新登录后自动恢复，平时每 5 分钟检查一次，后台进程被结束也会重新拉起。配置在 `~/Library/LaunchAgents/com.dingtalk.dws.runner.<bindingId>.plist`，里面只有 `PATH`、代理地址和 Runner 自己的参数，没有登录凭证。`--daemon` 因此不接受 `--client-secret` 和带账号密码的 `--proxy`，带账号密码的代理环境变量也不会保留。Windows 不支持 `--daemon`，Linux 重启后需要再执行一次。
- 重复执行会用新参数替换原来的后台连接。升级 dws 后也这样做。同一个节点如果还有前台窗口在跑，请先按 `Ctrl+C` 停掉。
- `status` 里 `connected` 是已连接，`reconnecting` 是正在重连，原因在 `lastError`。
- 不再使用时，在这台电脑执行 `dws dev runner stop`，或用 `dws dev runner unbind` 同时释放云端名额。只在小钉里或别的电脑上解绑，后台连接会重新连上。
- 通过 Orca 接入时，后台连接只推送要你拍板的事项、完成的事项和定时任务结果，不推送每一轮对话。同一个 Bot 一分钟内完成的事项合成一条。你在小钉里交给 Bot 的话，它每次回信都会推送；它停在 Orca 里等你确认时也会告诉你。回信前后 30 秒内完成的事项不再另发完成通知。要恢复逐轮推送，连接前设置 `DWS_ORCA_CHAT_TURN_NOTIFY=1`。

本机 Agent 怎样交回结果、请主人拍板、主动通知，写在 [`dingtalk-runner`](../skills/multi/dingtalk-runner/SKILL.md) Skill 里，用 `dws skill setup` 安装。

## 其他 Agent

要使用其他 DWS 已支持的本地 Agent（如 Claude Code、OpenCode、Qoder 等），将 `--channel codex` 替换为对应渠道名，完整列表见 `dws dev runner detect`。Qoder 和 QoderWork 支持普通派单与本机会话记忆。首版不回传这两个渠道的会话 ID，显式指定 ID 严格续聊时返回 `RESUME_FAILED`。

[Paseo](paseo-agent.md) 需显式指定 `--channel paseo`，支持流式进度、取消和 `externalSessionId`。严格续聊会核对绑定、provider、工作目录，并确认会话已停止且没有待审批权限。权限由本机 Paseo 管理。

[OpenCode v2](opencode2-agent.md) 使用 `--channel opencode2`，支持流式进度、取消和 `externalSessionId` 回传。默认禁用工具，严格续聊要求原生会话属于该绑定且工作目录一致。

[T3 Code](t3code-agent.md) 使用 `--channel t3code`，通过 `t3 thread` CLI 执行任务并回传 `externalSessionId`（一次性回复，权限由本机 T3 Code 管理，严格续聊核验线程存在、未归档、非只读且属于当前项目）。

[Antigravity CLI](agy-agent.md) 使用 `--channel agy`，支持流式进度、取消与 `externalSessionId` 回传；默认 `ask` 受限模式禁用本地工具，严格续聊在流式解析前即核对 `conversation_id` 防漂移。

Runner 固定使用连接时选择的 DWS 企业账号（多账号电脑可用 `--profile` 指定）。`--agent-workdir` 默认使用当前工作目录，权限模式默认 `ask`，可通过 `--dry-run` 预览生效配置。

## 通过 Orca 接入本机 Chat

在本机启动 Orca 并打开项目目录。在该目录执行 `orca agent installed` 查看可用的 Agent ID，再从 `dws profile list` 复制目标账号的 `corpId:userId`。将下面的占位值替换为实际值。

```sh
dws --profile '<corpId:userId>' dev runner connect --type dq --channel orca --orca-agent codex --name WorkMac-Codex --agent-workdir .
```

要同时接入另一个 Agent，在另一个终端将 `--orca-agent` 改为已安装的 ID（如 `opencode2`），并指定不同的节点名。省略 `--orca-agent` 时优先使用 `DWS_ORCA_AGENT`，再使用 Orca 默认值。操作审批由 Orca 管理。

同一会话的后续任务会尝试恢复原 Chat。若提示结果待确认，请先在 Orca 查看执行记录。Runner 不会自动重发已提交的任务。

多账号环境中新建默认绑定时请显式指定 `--profile`。切换默认账号不会改变已有连接。换企业时请使用目标账号重新连接并省略 `--binding-id`，原企业的绑定和会话仍归原账号所有。
