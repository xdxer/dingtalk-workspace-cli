---
category: Changed
---

- **Talk to local Orca Bots in their own chat** — words from DingTalk go straight into the Bot's main chat with `orca agent send`. No mailbox terminal, and so no extra tab, is opened in Orca. With a server that supports it, a message is delivered within seconds and the answer follows on its own, instead of keeping a task open until the Bot is done.
- **Only questions are pushed** — a node connected through Orca no longer reports finished items, automation results and chat turns by itself. The owner still gets every question that waits for them. For anything else, ask the Bot to send it with `dws event send-local`. A runner for Orca handles 8 tasks at once by default.
