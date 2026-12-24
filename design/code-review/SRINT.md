# SRINT: what the joined branch changed by itself

Reviewed: fix/scheduler-round2, d6c60c1c1, base c9ef5864d. Tests: local branch `review/integration`, 3c56e99de, worktree `srint\norca`. Nothing pushed, no production code changed.

**Result: the joined branch is right as it is. No high or medium finding, no regression that has to be corrected before it is closed.** Two low findings and one of performance for the open list.

## Findings

| ID | Severity | What | Against c9ef5864d | Proof |
| --- | --- | --- | --- | --- |
| SRINT-001 | low, display | `job plan` of a system job with `max_parallel = 1` whose new version has no room on 5 nodes says 5 create/destroy updates. The plan replaces none, and a round may make one | the same number before: not a regression | red test |
| SRINT-002 | low | A batch allocation becomes unknown and gets a replacement, and the report that its work is done is stored just after that plan: no evaluation, the work is done twice | the same before | red test, order forced |
| SRINT-003 | low, performance | `job plan` of a system job compares each selected update with each destructive one | regression of this round (f644de339, d0075f059), small | measured |

**SRINT-001.** An update that found no room gives its place of the round back (`limits.giveBack`), so all 5 nodes are tried, and `computeJobAllocs` puts each into `diff.place`. fix6b.md, decision 3, says that a rolling update shows `1 create/destroy update, 4 ignore`. A service job in the same state does say 1 and 4 (`TestReview_ServicePlan_UpdatesWithoutRoom`). Without `max_parallel` both kinds of job say 5, which is consistent.
On c9ef5864d the run without `max_parallel` stopped all 5 without a replacement; now they stay. So the new behaviour is the better one, and only the number lags behind.
Tried: leaving out what `waits` gives `5 ignore`, but `TestSystemSched_Random` is then red (`annotation-place` in 12 seeds, `exact-stop` in 6), as it counts what waits. So it is a question of intended behaviour, not one more condition. Test: `TestReview_SystemPlan_UpdatesWithoutRoom`, with `NORCA_REVIEW_RED=1`.

**SRINT-002.** `Node.UpdateAlloc` accepts the report while the node is ready, and it is stored up to 50 ms later. If the node is taken for disconnected and the plan is stored in that time, `evalWorkDoneAfterPlan` skips the allocation, because it asks for `ServerTerminalStatus` and an unknown one still has the desired status run. The next evaluation of the job repairs it. How likely: by reading, very rare, as the node has to miss its heartbeat in the moment of its report. The code is the same on fix/sched-open-reconciler. With the report first, the plan writes unknown over complete: that is SR5-128, known and older. Test: `TestReview_WorkDoneWhilePlanned_Unknown`.

**SRINT-003.** See Measurements. A set of the IDs removes it: `srint\job-plan-set.patch`, 7 lines. The system, sysbatch and annotation tests pass with it.

## 1. evalWorkDoneBeforePlan in its own goroutine (80196a364)

Right. It has to be apart: `landed` is closed when `asyncPlanWait` returns, and `settledView` waits for that, so a raft write there would hold the next plan (read).

| Question | Answer | How |
| --- | --- | --- |
| Lost evaluation | None in 300 jobs for each run, plans and reports at the same time with offsets of 0 to 145 ms. On c9ef5864d 300 of 300 have none; without the goroutine 180 to 187 have none | 6 runs with the race detector on the final test, 3 before |
| Made twice | 1 to 4 jobs of 300 got two. Harmless: the broker runs one evaluation of a job at a time. The form on the reconciler's own branch has the same window (read) | the same runs |
| Order | The evaluation is written after the plan has landed, with an index of its own, so its scheduler sees plan and report | read |
| Data race | None. The goroutine only reads the result and the job of the plan | race detector, also with 4 real schedulers |
| Leader goes or stops | No panic, no goroutine left; raft ends the write with an error, which is logged. 0 or 1 of 14 to 17 applied plans had no evaluation. The commit message names this; the next evaluation repairs it | 3 servers, transfer and shutdown, 6 runs each |
| Nobody waits for it | True, and without effect: it ends with its one raft write | stacks searched after each run |
| Evaluations without end | An evaluation places nothing for work that is done, so it does not start another one | read |

`TestReview_WorkDoneWhilePlanned_Schedulers` (120 allocations, stopped and finished together) also passes without the goroutine. It shows that nothing breaks, not that the goroutine is needed.

## 2. The other three places

- **2d54e173b**: the same. `computeDestructiveUpdates` sorted with `nameOrder()` itself on the base (read).
- **ad1db73ec**: true, only the reason depends on the order. Each block needs an empty reason and only sets it, and one evaluation follows. Both hold together only for an allocation that ended. The two reasons are treated alike in the generic and the system scheduler, and no other code asks for either (searched).
- **24fe72ddb**: right. `existing()` and what the scheduler places add up to the count in 9000 random batch groups (`TestReview_ExistingAndPlaced`, 3 seeds). A first version of the test was red for two allocations of one index without a link between them; I took that for a state that the servers do not make, by reading.

## 3. System scheduler and feasibility

- 71b5dddd5, f644de339, d0075f059, 938a15e2f: `countFiltered` is asked exactly for what does not wait, and no number goes below zero. Apart from SRINT-001 and 003 nothing found. Against fix/sr6-system the file differs only by the node order and the numbers of fix/sr6-updates.
- 833ca9570, e05ec55a5: one check for claims, for the node check, `volumeUnusable` and the plan applier. The reasons of a missing or claimed volume and what wakes their evaluations come from one list. Claims that are not made yet are in the volume before the check, so readers wait for them too, and their end wakes them (`unblockEnded`, `volumeLastChange`). `TestBlockedEvals_ClaimAndController`: 6 of 6 with the race detector.
- ccf709ba0: `NodeDevicesSuffice` has no caller left, `NodeKindSuffices` uses `NewNodeDevices(node).Fits(tg)`.

## 4. Own code commits (read)

- 7fd7f58b2: the kept plugins live as long as the volumes of one state, with a lock. Right.
- c72f76e01, 32584ecff, e6067df62, dda7af836, 4c491a2de, ad34bfa56, 3e531deec, b4f30ec01: nothing found. `commonNetworks` is shared by all groups and nothing writes to it. I ran no tests of my own for these; those of int.md cover them. feat/node-scaling-model replaces part of this code.

## 5. Lost or doubled

Nothing. For each of the 10 branches: commits by subject, `git range-diff` for five of them, and each line that the branch adds or removes compared with the final files.
- No subject is there twice. One is missing: 2429daeb1 of sr7 (a test that did not build) is inside 0e56b55d6; the file is the same as on its branch. So int.md's "27 the same" is 26 and this one.
- Each line that is gone was changed by a later commit that names it, or is a conflict that int.md describes. The two calls of `unblockUnclaimedVolumes` of sr7 after a resync and a restore are in `unblockEnded`, and a mark by hand still wakes nobody.
- Changelog: five entries differ from a branch. Three have a newer text, one was replaced (the `separate` rules of system jobs), one was taken back on purpose (the index above the count).

## 6. Measurements: job plan of a system job

A new version replaces all allocations at once, one group, 4 vCPU, median of 15 runs, other work on the machine. "Alone" is the evaluation without writing the plan into the state; job plan does write it into its snapshot ("whole").

| Nodes | c9ef5864d alone | tip alone | c9ef5864d whole | tip whole |
| --- | --- | --- | --- | --- |
| 500 | 18.9 ms | 19.2 ms | 77 ms | 75 ms |
| 1000 | 42.7 ms | 45.7 ms | 155 ms | 161 ms |
| 2000 | 94.9 ms | 113 ms | 338 ms | 396 ms |
| 5000 | 267 ms | 342 ms | 1.03 s | 1.05 s |

The tip without annotations takes 99 ms at 2000 nodes and 247 ms at 5000, so the comparison costs about 14 ms and 95 ms. With the set: 96 ms and 257 ms. The whole times vary by more than that (0.9 to 3 s at 5000).
**It is a regression, and it does not matter below 5000 nodes.** It is about a tenth of a job plan at 5000 and lost in the noise below 2000. The run of a job does not have it, only job plan. From the square, about 0.4 s at 10000 nodes (calculated, not measured).

## Not checked

- The full suites, the simulation, the lab, the UI and lint: not run again.
- Own commits of node scaling: only read. feat/node-scaling-model: not looked at.
- range-diff for sched-open-rest, sr3, sr10, sr9 and sr2: compared by lines and subjects only.
- A leader that fails between raft's commit and its answer, forced exactly there: only by random timing.
