---
category: Added
---

- **One-step LocalRunner setup** — `dws dev runner setup` picks an Orca Bot or the first of Codex, Claude Code and Qoder that answers, signs in when needed, opens Orca, connects in the background and installs the Skills. Running it again repairs the node or moves it to an upgraded dws with the same settings.
- **LocalRunner `auto` permission mode** — `connect --agent-permission-mode auto` lets Codex, Claude Code and Qoder work in their folder and leaves riskier steps to their own review. `setup` uses it for new nodes. The default of `connect` is unchanged.
- **LocalRunner finds desktop Agents** — the CLI inside the Codex desktop app and the one Qoder keeps under `~/.qoder` are used when none is on `PATH`. Background nodes keep a proxy address without a password after a restart.
