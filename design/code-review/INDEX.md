<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Code review: index

The state of each stage of [scheduler-review-plan.md](../scheduler-review-plan.md) and each block of [code-review-plan.md](../code-review-plan.md). States: planned, in review, reviewed, fixing, stable, reopened.

| Block | Stage | State | Reviewer | Sessions used | Critical | High | Medium | Low | Open | Last change |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| [SR0](SR0.md) harness and baseline | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 5 | 11 | 5 | 0 | 2026-12-23 |
| [SR1](SR1.md) resource arithmetic | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 1 | 10 | 6 | 1 | 2026-12-23 |
| [SR2](SR2.md) ranking and scores | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 1 | 10 | 4 | 15 | 2026-12-23 |
| [SR3](SR3.md) feasibility and preemption | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 1 | 11 | 5 | 17 | 2026-12-23 |
| [SR4](SR4.md) quota | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 2 | 7 | 5 | 0 | 2026-12-23 |
| [SR5](SR5.md) reconciler, [session 2](SR5-2.md) | scheduler review | reviewed | Claude Opus 5.6 | 2 | 0 | 7 | 29 | 26 | 29 | 2026-12-23 |
| [SR6](SR6.md) generic and system scheduler | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 4 | 15 | 11 | 30 | 2026-12-23 |
| SR7 evaluation queues ([a](SR7a.md)), plan applier and periodic ([b](SR7b.md)) | scheduler review | reviewed | Claude Opus 5.6 | 2 | 0 | 1 | 14 | 19 | 34 | 2026-12-23 |
| [SR8](SR8.md) job scaling, autoscaler | scheduler review | reviewed | Claude Opus 5.6 | 2 | 0 | 2 | 17 | 12 | 0 | 2026-12-23 |
| [SR9](SR9.md) node scaling | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 7 | 27 | 24 | 57 | 2026-12-23 |
| [SR10](SR10.md) rebalancer, drainer, disruption, deployments | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 3 | 9 | 3 | 15 | 2026-12-23 |
| [SRINT](SRINT.md) the joined branch of the fixes | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 0 | 0 | 3 | 3 | 2026-12-24 |
| [SRFABLE](SRFABLE.md) node scaling, second opinion | scheduler review | reviewed | Claude Fable 5.2 | 1 | 0 | 3 | 11 | 8 | 22 | 2026-12-24 |
| SR11 whole simulation, documentation, closing | scheduler review | reviewed | Claude Opus 5.6 | 1 | 0 | 0 | 0 | 0 | 0 | 2026-12-24 |
| [B01](B01.md) core helpers and libraries | 1 | reviewed | Claude Opus 5.6, high effort | 1 | 3 | 2 | 8 | 10 | 9 | 2026-12-27 |
| [B02](B02.md) local storage engines | 1 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 10 | 11 | 4 | 1 | 2026-12-27 |
| [B03](B03.md) secret store core (uBixVault subtree) | 1 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 0 | 2 | 12 | 12 | 2026-12-27 |
| [B04](B04.md) API client module | 1 | reviewed | Claude Opus 5.6, high effort | 2 | 0 | 2 | 13 | 18 | 15 | 2026-12-27 |
| [B05](B05.md) build tools and generators | 1 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 0 | 8 | 11 | 10 | 2026-12-27 |
| [B06](B06.md) spec parsers and controller SDK | 2 | reviewed | Claude Opus 5.6, high effort | 1 | 2 | 1 | 16 | 11 | 9 | 2026-12-27 |
| [B07](B07.md) core model in `norca/structs` | 2 | reviewed | Claude Opus 5.6, high effort | 1 | 2 | 2 | 3 | 11 | 11 | 2026-12-27 |
| [B08](B08.md) CSI, ACL, services and the job diff in `norca/structs` | 2 | reviewed | Claude Opus 5.6, high effort | 1 | 2 | 4 | 9 | 14 | 13 | 2026-12-27 |
| [B09](B09.md) platform types in `norca/structs` | 2 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 0 | 2 | 9 | 8 | 2026-12-27 |
| [B10](B10.md) shared config, TLS, RPC pool, telemetry, auth | 3 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 1 | 7 | 14 | 6 | 2026-12-27 |
| [B11](B11.md) admission, object schemas, seal, secret engines | 3 | reviewed | Claude Opus 5.6, high effort | 1 | 1 | 0 | 10 | 10 | 0 | 2026-12-27 |
| [B12](B12.md) system bus, event stream and metrics store | 3 | reviewed | Claude Opus 5.6, high effort | 1 | 2 | 7 | 5 | 6 | 5 | 2026-12-27 |
| [B13](B13.md) plugin SDK: base, device, CSI, logmon | 3 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 2 | 10 | 7 | 5 | 2026-12-27 |
| [B14](B14.md) test fixtures with non-test code | 3 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 0 | 2 | 4 | 0 | 2026-12-27 |
| [B15](B15.md) state store: schema, core tables, events | 4 | reviewed | Claude Opus 5.6, high effort | 1 | 1 | 1 | 10 | 7 | 0 | 2026-12-27 |
| [B16](B16.md) state store: Norca tables | 4 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 1 | 1 | 1 | 0 | 2026-12-27 |
| [B17](B17.md) client base: allocation directory, cgroups, plugin managers | 4 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 6 | 13 | 13 | 0 | 2026-12-27 |
| B18 scheduler: reviewed as SR0 to SR11 above, no file of its own | 5 | reviewed | Claude Opus 5.6 | - | - | - | - | - | - | 2026-12-24 |
| [B19](B19.md) leader-side watchers, backup, secret storage | 5 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 2 | 13 | 9 | 0 | 2026-12-27 |
| [B20](B20.md) driver interface, task environment, services, Consul | 5 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 4 | 9 | 8 | 1 | 2026-12-27 |
| [B21](B21.md) autoscaler for applications | 5 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 3 | 7 | 7 | 0 | 2026-12-27 |
| [B22](B22.md) executor, exec, raw_exec, exec2, java, qemu | 6 | reviewed | Claude Opus 5.6, high effort | 1 | 4 | 7 | 9 | 9 | 0 | 2026-12-27 |
| [B23](B23.md) docker driver, driver and device managers | 6 | reviewed | Claude Opus 5.6, high effort | 1 | 4 | 2 | 16 | 4 | 1 | 2026-12-27 |
| [B24](B24.md) client state, check store, allocation health | 6 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 1 | 11 | 10 | 0 | 2026-12-27 |
| [B25](B25.md) rebalancer | 5 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 0 | 3 | 7 | 0 | 2026-12-27 |

The numbers count the findings in the files; notes are not counted. The fixes of both rounds are merged since 2026-12-24; "Open" is the number when the file of the stage was written. The state of each finding after the fixes, and what is still open of the fixes themselves, is in [FIXES.md](FIXES.md); the files of the stages describe the code before them. SR0-008 and SR5-019 are the same defect and are counted in both.

For the blocks from B01 on "Open" is the number after the fixes that were merged until 2026-12-27; what was fixed is in the file of the block.
