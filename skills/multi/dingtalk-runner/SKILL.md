---
name: dingtalk-runner
description: 本机 Agent（含 Orca Bot）和主人的千问小钉互通。Use when 收到小钉派来的任务要交回结果、要主人在钉钉里拍板、主人说「发到小钉/钉钉」「做完告诉我」、有进展或告警要主动通知主人，或要把这台电脑接入小钉、查看、停止、排查连接。命令前缀：dws dev runner、dws event send-local。
metadata:
  category: product
  requires:
    bins:
      - dws
---

# 本机 Agent 与千问小钉互通

> 执行 `dws` 前先读 [`dingtalk-shared`](../dingtalk-shared/SKILL.md)。

主人在钉钉里，看不到你本机的窗口。**只有两样会自动发到小钉：你对主人派来的话的回答，和要主人拍板的事项。**完成了事项、跑完了定时任务，主人都不会收到，需要说就自己发。同一件事只说一次。

| 情况 | 做法 |
|---|---|
| 小钉派来的任务，这一轮能做完 | 直接在最后一条回复里写结果，会自动发回小钉 |
| 任务要跑很久，这一轮做不完 | 先回复「在做什么、做完告诉你」，做完用 `dws event send-local` 发结果 |
| 要主人选择或确认 | Orca Bot 把事项设为 needs-you 并给出选项，主人在小钉里点选。其他 Agent 把问题和选项写在最后一条回复里，主人引用回复 |
| 主人说过「做完告诉我」「有变化告诉我」，或有告警 | `dws event send-local` |

## 标识自己

主人可能有好几个 Bot。用 `send-local` 时，`--message` 以 `Orca · <你的 Bot 名>：` 开头；不是 Orca 的 Agent 写 `<节点名>：`，节点名看 `dws dev runner status`。

## 交回结果

最后一条回复就是主人收到的内容。中间说的话主人看不到，也不要再用 `send-local` 重复发一遍。

主人在手机上看，只需要做判断：

- 先说结论，五句以内。要展开就给链接。
- 不写过程、命令、提交号和内部编号，不贴日志和大表格。
- 需要主人定的事放最后，一次只问一件。

## 请主人拍板

```sh
orca bot item set <编号> --status needs-you --comment '评审人周一才回来' \
  --ask '不等评审，直接合并吗？' --option '现在合并' --option '等到周一' --recommended 2
```

以上命令只有 Orca Bot 能用。主人一般一分钟内收到选项卡。点选后，答案会作为评论回到这个事项，你在原会话继续。一次只问一件事，选项写短。多选和一次多个问题会显示成文字，主人引用回复即可。

## 主动通知

```sh
dws event send-local --type task_completed --type-description '主人交办的事做完了' \
  --message 'Orca · 架构师：竞品报告写好了，结论是先做移动端' --yes --format json
```

- 返回 `ACCEPTED` 或 `DUPLICATE` 表示已接收。小钉整理成一条消息，约一分钟送达。
- 重试时用 `--event-id` 带上原来的 ID，避免重复。
- 主人要求过才发，告警除外。平时完成的事不发。一条一两句话，写法同上，不发密钥、口令和内部地址。
- 主人想长期收某类消息（如每天的定时任务结果），就把「完成后用 `dws event send-local` 告诉主人」写进那个任务的提示词。

## 接入和排查

```sh
dws dev runner setup
```

主人让你接入时，加 `--yes` 执行。它会用你自己和当前项目，在后台连接并安装技能（装了 Orca 就用 Orca Bot，有多个 Bot 时加 `--orca-bot '<主 Bot 名>'`）。这条命令要联网，也要写主目录，在沙箱里请先申请放行。提示没有登录时，执行 `dws auth login`，请主人在浏览器里确认，再执行一次。最后把输出里的节点名告诉主人。断网、休眠后自动重连，macOS 登录后自动恢复。连接异常、升级 dws 后再执行一次，会沿用原来的节点。

| 现象 | 处理 |
|---|---|
| 小钉说找不到本机节点 | `dws dev runner status`。没有记录就执行 `dws dev runner setup`；`reconnecting` 看 `lastError` |
| `lastError` 说登录失效 | 主人执行 `dws auth login`，之后会自动连上 |
| `lastError` 说找不到 Orca 主 Bot | 打开 Orca，之后会自动连上 |
| 能派活，但收不到选项卡 | 看日志（`logPath`）里最后一条 `orca_notify=`。是 `off` 说明账号还没开通主动通知，告诉主人 |
| 不想再被调度 | 在这台电脑上执行 `dws dev runner stop`。释放云端名额用 `dws dev runner unbind`，它会同时停掉这台电脑的后台连接 |

停止和解绑先问主人。任务就跑在这个节点上时，不要自己重连或停止，请主人在终端执行。
