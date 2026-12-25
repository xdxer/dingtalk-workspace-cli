---
category: Added
---

- **One-step LocalRunner setup** — `dws dev runner setup` picks an Orca Bot or the first of Codex, Claude Code and Qoder that answers, signs in when needed, opens Orca, connects in the background and installs the Skills. Running it again repairs the node or moves it to an upgraded dws with the same settings.
- **LocalRunner `auto` permission mode** — `connect --agent-permission-mode auto` lets Codex, Claude Code and Qoder work in their folder and leaves riskier steps to their own review. `setup` uses it for new nodes. The default of `connect` is unchanged.
- **LocalRunner finds desktop Agents** — the CLI inside the Codex desktop app and the one Qoder keeps under `~/.qoder` are used when none is on `PATH`. Background nodes keep a proxy address without a password after a restart.
- **Choice cards follow Orca** — when a question is answered in Orca, or no longer needs an answer, its card in the assistant chat closes and shows the option chosen. Servers without this ignore it.
- **Heartbeat pace set by the server** — a heartbeat answer may carry a new interval, which applies without a reconnect. After a failed heartbeat the next one comes within 10 seconds, so that a server restart does not show the computer as offline for a whole interval.
