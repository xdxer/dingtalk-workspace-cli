---
category: Fixed
---

- **Runner startup under login-lock contention** — keep `dws dev runner connect` running and repeat its event stream and calls when another dws process briefly holds the login lock. The runner also prints `[runner] orca_notify=on|off` when notification delivery changes, so a supervisor can tell it apart from being connected.
