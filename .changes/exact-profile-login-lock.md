---
category: Fixed
---

- **Waiting on the login lock** — a command that names its account exactly (`--profile <corpId>:<userId>`) no longer queues for the login lock shared by every dws process on the computer. Busy computers saw calls wait up to 27 seconds.
