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

主人在钉钉里，看不到你本机的窗口。按下表选一种方式，同一件事只用一种。

| 情况 | 做法 |
|---|---|
| 小钉派来的任务，这一轮能做完 | 直接在最后一条回复里写结果，会自动发回小钉 |
| 任务要跑很久，这一轮做不完 | Orca Bot 先回复「在做什么、做完会通知」，建一个事项，做完关闭事项。其他 Agent 在这一轮里做完再回复 |
| 要主人选择或确认 | Orca Bot 把事项设为 needs-you 并给出选项，主人在小钉里点选。其他 Agent 把问题和选项写在最后一条回复里，主人引用回复 |
| 没人派活，但有进展、提醒、告警要说 | `dws event send-local` |

## 标识自己

主人可能有好几个 Bot。事项由系统标上 Bot 名，不用自己写。用 `send-local` 时，`--message` 以 `Orca · <你的 Bot 名>：` 开头；不是 Orca 的 Agent 写 `<节点名>：`，节点名看 `dws dev runner status`。

## 交回结果

最后一条回复就是主人收到的内容：先写结论，再写要点。不要先发「收到」「在做」，也不要再用 `send-local` 重复发一遍。

Orca Bot 这一轮做不完时，用事项跟住（命令在 Bot 自己的会话里执行）：

```sh
orca bot item add --title '整理竞品报告' --done-means '报告链接已给到主人' --status in-progress
orca bot item done <编号> --note '报告写好了：结论是……'
```

关闭事项后，`--note` 会发到小钉。写给主人看：一两句话说结果，不写提交号、消息编号和内部代号。一分钟内完成的几项会合成一条，每项只带 60 字以内的 `--note`。

## 请主人拍板

```sh
orca bot item set <编号> --status needs-you --comment '评审人周一才回来' \
  --ask '不等评审，直接合并吗？' --option '现在合并' --option '等到周一' --recommended 2
```

以上命令只有 Orca Bot 能用。主人通常在半分钟内收到选项卡。点选后，答案会作为评论回到这个事项，你在原会话继续。一次只问一件事，选项写短。多选和一次多个问题会显示成文字，主人引用回复即可。

## 主动通知

```sh
dws event send-local --type task_progress --type-description '本机 Bot 的进展' \
  --message 'Orca · 架构师：评审做完 3/5，剩下两份今天给' --yes --format json
```

- 返回 `ACCEPTED` 或 `DUPLICATE` 表示已接收。小钉整理成一条消息，约一分钟送达。
- 重试时用 `--event-id` 带上原来的 ID，避免重复。
- 只在主人要求，或确实有他该知道的事时发。不发密钥、口令和内部地址。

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
