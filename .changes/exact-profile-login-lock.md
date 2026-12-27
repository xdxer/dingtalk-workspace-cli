---
category: Fixed
---

- **Waiting on the login lock** — a process that names its account exactly (`--profile <corpId>:<userId>`) and has its token already, such as a running `dws dev runner connect`, no longer queues for the login lock shared by every dws process on the computer. Busy computers saw calls wait up to 27 seconds.
