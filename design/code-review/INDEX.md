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
| B01 core helpers and libraries | 1 | reviewed, the file follows with the fixes | Claude Opus 5.6, high effort | 1 | | | | | | 2026-12-26 |
| B03 secret store core | 1 | reviewed, the file follows with the fixes | Claude Opus 5.6, high effort | 1 | | | | | | 2026-12-26 |
| [B05](B05.md) build tools and generators | 1 | reviewed | Claude Opus 5.6, high effort | 1 | 0 | 0 | 8 | 11 | 19 | 2026-12-26 |

The numbers count the findings in the files; notes are not counted. The fixes of both rounds are merged since 2026-12-24; "Open" is the number when the file of the stage was written. The state of each finding after the fixes, and what is still open of the fixes themselves, is in [FIXES.md](FIXES.md); the files of the stages describe the code before them. SR0-008 and SR5-019 are the same defect and are counted in both.
