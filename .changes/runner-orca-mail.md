---
category: Added
---

- **Mail to local Orca Bots** — `dws dev runner connect --channel orca` delivers `/orca` messages to the owner's main Bot within seconds and passes each of its replies on to the owner's chat, instead of keeping a task open until the Bot is done. The owner is also told when a Bot waits for an approval in Orca, has used up its limit, or has not been handed the message because its chat did not start. Notices are no longer cut at 1000 characters. A runner for Orca handles 8 tasks at once by default.
