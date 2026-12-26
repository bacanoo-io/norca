<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Batch jobs: what becomes of work

This document describes how the servers decide what becomes of the work of a batch job, which settings change that, and what changed against the original version.
Base of the work: norca 701d19ca3, approved 2026-12-23 (B1 to B5) and 2026-12-25 (failed work under `interrupted = "fail"`, BJ-006). The comparison and the measurements were made on the branch `int/batch-round`, which has the same changes as main. The findings of its reviews (BJ, BC, BS) are in [code-review/FIXES.md](code-review/FIXES.md).

## 1. The rule

Each index of a batch group is a piece of work of its own. `structs.SettleBatch` is the one place that says what became of it. Everybody else asks it.

| Answer | When | What follows |
| --- | --- | --- |
| done | An allocation of the name did the work: it ended by itself with success, or on the signal with `kill_exit_done` (section 3), and ran the tasks that the group has now (section 6) | Keeps the place. Never placed again |
| interrupted | Only with `interrupted = "fail"`. The allocation that had the place last may have been started, and was stopped, preempted, lost, or stopped by its client before its end | Holds the place. Not placed again |
| failed for good | Only with `interrupted = "fail"`. The allocation that had the place last failed by itself and has no attempt left | Holds the place. Not placed again |
| open | Everything else | The reconciler: it runs, waits for its delay, or is placed |

- **Failed comes before interrupted.** Work that failed by itself and is stopped afterwards, while it waits for its delay or because the job is stopped, has failed. Its attempts decide.
- **The one that had the place last** (`hadPlaceAfter`): the newest version of the job first; then one that neither the servers nor its client stopped and that has no replacement; then the newest.
  A replacement that was stopped because it was not needed does not hold the work.
- A running allocation of the name goes on, whatever happened to the ones before. One whose client is away (`max_client_disconnect`) is in none of the sets.

## 2. Who asks

| Place | What it asks | Effect |
| --- | --- | --- |
| Reconciler, `computeBatchGroup` | `SettleBatch` | Places only open work. With "fail" a running allocation with the same tasks gets the new version where it is (`genericAllocUpdateFn`) |
| Generic scheduler | - | Writes into `DesiredDescription` why work runs again |
| System scheduler (sysbatch) | `RanSuccessfully` | `kill_exit_done` counts. A changed version runs on each node again, as before |
| Plan applier, `batch_done.go` | `DidWork`, `StoppedStillDue` | An evaluation when work ended while its replacement was planned, or was never started |
| Node endpoint | `EndNeedsEval` | An evaluation when the report of a client changes the answer |
| Autoscaler | `SettleBatch`, `keepsPlace` | Held work keeps its place: no node is bought for it, and the quota counts right |
| Garbage collection | `SettleGroups` | Keeps one allocation for each name that is done or held (section 7) |
| Job summary | `SettleGroups` | "n of m done", interrupted, failed (section 5) |
| `Job.Evaluate` with force reschedule | `Held` | Places held work again |
| Periodic and dispatched jobs | - | Each launch is a job of its own. "Run again" and `-rerun` are refused for the parent, and the UI does not offer them for a launch |

A job whose rest is held is dead when nothing runs: the state of the job looks at allocations only.

## 3. `kill_exit_done` (B1)

- `task { kill_exit_done = false }`, `Task.KillExitDone`, for batch and sysbatch. Refused for service and system jobs.
- With it, an exit with code 0 and signal 0 after the kill signal is the end of the work (`TaskState.EndedByItself`).
- Never done: killed by force (the exit has a signal or another code), out of memory, a task that was to restart, one that did not run, and **an exit that the driver could not learn**.
  The driver then reports code 0 and an error; the client puts the error into the event (`exit_message`), and the servers read it.
- The job of the allocation decides, so a change does not judge old runs anew. The change is made in place.
- With several main tasks each needs the setting or has to end by itself. With a leader the leader alone decides.

## 4. `interrupted` (B2) and work that failed for good (BJ-006)

- `reschedule { interrupted = "rerun" | "fail" }`, `ReschedulePolicy.Interrupted`. Empty means "rerun". Refused for service and system jobs, a warning for sysbatch, where nothing stopped starts again anyway.
- **May have started** (`MayHaveStarted`): a task other than a poststop task reported a start, or the client has not reported yet, or it lost track of the allocation and says so without any event of a task.
  When the client reports the end and nothing was started, the work is placed again.
- Every stop before the end counts: drain, preemption, loss of the node, `stop_after_client_disconnect`, `alloc stop`, a move, a scale down.
- **A new version that leaves the tasks alone does not stop running work,** also when the node does not meet a new constraint, a datacenter or a pool. The allocation stays as far as the group allows it: a lower count still stops it.
  The same holds when its client was away while the version came, and is back.
  The allocation is updated in place, with the resources that it has, and the node is not asked: it may be full, stop the allocation before, drain, or suit the group no more. So the `kill_exit_done` and `preemptible` of the new version hold at once.
  The decision is in `genericAllocUpdateFn`, which decides about every update. The plan applier accepts such a plan, as the update uses no more than before (`AllocsUseNoMore`).
  "The tasks" are what `TasksUpdated` compares, over all versions since that of the allocation (`Job.WorkVersions`, `Allocation.HasWorkOf`):

  | Changed in the group or job | Running work with "fail" |
  | --- | --- |
  | constraints (job, group, task), datacenters, node pool, `colocate`, `separate`, affinities, spreads | Goes on in place. They choose the node of the next placement |
  | count, priority, `reschedule`, `max_client_disconnect`, `preemptible`, `kill_exit_done`, `sticky` and `migrate` of the disk | Goes on in place, the new value holds |
  | size of the ephemeral disk | Stopped and run again |
  | network: mode, bandwidth, host name, DNS, any port, its host network or target; none any more | Stopped and run again |
  | volumes: added, removed, any field of the request; the mounts of a task | Stopped and run again |
  | CPU, cores, memory, `memory_max`, count or constraint of a device; more or less makes no difference | Stopped and run again |
  | driver, config, env, templates, artifacts, secrets, identity, lifecycle and so on | Stopped and run again |

- **Stopped or failed:** only for a batch group with "fail". `TaskState.lastRun` walks the events of a task in order and says how its last run ended: with success, with a failure, killed from outside, killed from inside, or that it still runs or never started. The leader alone tells it for the allocation, else the main tasks: it was stopped when one of them was killed from outside and none failed.
  The client writes `Killing` for every task when it stops an allocation, also for one that has ended: after the end it changes nothing. `Killed` it writes only for a run that the kill ended. The reason comes before the signal ("Sibling Task Failed", "Leader Task Dead", "Main Tasks Dead"), and stays when the task runs again in between, as in the `shutdown_delay` of a group; without one the kill came from outside. `Restarting` begins a new run only before the signal: a kill is final, and a `Restarting` after it says that the kill kept the task from running again. A dead task never counts as running.
  So a poststop task that fails after a stop leaves the work interrupted, and one that fails after the work was done makes it failed work, which uses an attempt. A main task that failed by itself is a failure, also when its siblings were killed for it.
  With "rerun", and in service, system and sysbatch jobs, nothing of this is asked: an allocation has failed when its client says so.
  The events in the tests are those of the real allocation runner (`norca/structs/testdata/task_ends.json`), and every state of the walk with every event is in `TestTaskState_lastRun_AllPairs`.
  With `fail` the client keeps the first reason of a kill also when its event has dropped out of the 10 that it keeps. A task that ends in its own `shutdown_delay`, after no kill, has ended by itself.
- **Failed for good:** the `reschedule` block of the job as it is now decides, not the block of the version that failed.

### What ends the hold

| What happens | Interrupted work | Work that failed for good |
| --- | --- | --- |
| The tasks of the group change | runs again, like all work of the group | runs again |
| `job run -rerun` | runs again, also what is done | runs again |
| `job eval -force-reschedule` | runs again | runs again |
| New version with `interrupted = "rerun"` | runs again | runs again |
| New version with more `attempts`, or `unlimited` | held | runs again when an attempt is left by the new number |
| New version with fewer `attempts` | held | held; a running one goes on |
| New version with another count, priority or constraint | held | held |
| `job stop`, then `job run` of the same file | held | held |
| Garbage collection of allocations | held | held |
| The job is purged or collected | not known any more: all work runs | the same |

The two rules on a new version were chosen as the least surprising: who raises `attempts` or writes "rerun" asks for more runs, and who lowers a number never causes one.

Shown: `DesiredDescription` in the answer about one allocation (that its work was interrupted, or failed, and is not done again), the columns `Interrupted, not run again` and `Failed, not run again` in `job status`,
the annotations of `job plan`, the API (`TaskGroupSummary`, `DesiredUpdates`) and the UI.

## 5. Work done, and why it runs again (B4)

- **Computed, not stored.** `Job.Summary` counts with `SettleGroups` over the allocations of one job. The numbers follow from the allocations, so garbage collection and a restore cannot make them wrong, the FSM does nothing
  for it, and nothing is counted when nobody asks. The list of jobs does not have the numbers.
- The servers remember the last count of the jobs that somebody watches (`batchWorkCounter`, in memory). A change counts only the names again that it touches. A blocking query answers only when a number, or the stored summary, has moved. A report of a client that moves none does not wake it.
- Why work runs again is in `DesiredDescription` of the new allocation, which was empty: "runs again, allocation X was lost with its node", "was preempted", "failed", "was stopped before its end",
  "had other work than version N of the job", "failed or was interrupted, and an operator asked for the work" and so on (`whyAgain`).

## 6. Finished work stays done (B5)

- `Job.WorkVersions`: for a group, the version since which its tasks are the same. It has an entry only when that is an older version. The state store sets it when a version is stored, from the version before (`TasksUpdated`),
  and with `-rerun` to the new version. An allocation of that version or a later one has the work of the group (`HasWorkOf`).
- Stored, because every asker then gets the same answer from two numbers, also when the old version is gone. Tasks that change from A to B and back to A run again.
- It is on the job and not on the group, so no diff and no JSON of a job file shows it. What a client sends in it is cleared.
- Only the tasks are compared. A node, a datacenter, a constraint, the count and the priority do not matter for finished work. `meta` of the job does, as it does for a running allocation.
- `-rerun` is a flag of one registration, not a field of the job file, which would run everything again at each later registration. With it the counts of the file are taken; `-preserve-counts` keeps the running ones, and "Run again" in the UI keeps them always.

## 7. How long the servers know (BS-001, BJ-001)

- **One rule for all garbage collection** (periodic, `system gc`, by job): as long as the job is there, also stopped or dead, one allocation is kept for each name that is done or held. All others go by the thresholds as before.
- It ends when the job is collected (`job_gc_threshold`, 4 hours after its last evaluation by default) or purged. After that `job run` does all work.
- So the growth is bounded by the number of names, not by the number of versions or failures.

100 versions of a job with 100 instances, all thresholds over, `TestReviewBatch_GCGrowth` (in process, a measurement, not in the tree):

| What each version changes | 701d19ca3: placed / allocations left / evaluations left | First round (09f6569ec) | Now |
| --- | --- | --- | --- |
| Priority, all work ends well | 10000 / 100 / 1 | not measured | 100 / 100 / 1 |
| Priority, each allocation fails and is tried once more | 20000 / 200 / 2 (the setting does not exist) | "fail": **10100 allocations, 101 evaluations left** (reviewer) | "fail": 200 / 100 / 1 |
| The tasks, all work ends well | 10000 / 100 / 1 | not measured | not measured |
| The tasks, each fails and is tried once more | 20000 / 200 / 2 | not measured | "fail": 20000 / 200 / 2 |
| `-rerun`, each fails and is tried once more | does not exist | not measured | "fail": 20000 / 200 / 2 |
| The count, 100 and 200 in turn | 15000 / 200 / 1 | not measured | 200 / 200 / 2 |

## 8. `preemptible` (B3)

- `group { preemptible = true }`, `TaskGroup.Preemptible`, for all job types. It is always set when an admission rule sees the job: `request.namespace == 'training' || job.TaskGroups.all(g, g.Preemptible)`.
- `Preemptor.SetCandidates` is the one entrance for processor, memory, disk, cores, ports, bandwidth and devices. A protected allocation stays, and its resources stay in use. One that the servers have stopped already goes in any case.
- `NodesHeld`: the exhausted nodes on which protected allocations hold some of what is missing. Each resource is judged alone, so such a node can lack something else too.
- The rebalancer and a drain are not affected: they move or stop, and do not preempt.
- A protected job can block a system job. It ends by `job stop`, by its own end, or by a version with `preemptible = true`, which works in place.

## 9. What changed against the original version

The old behaviour is that of the import commit 4af32f07e596. **Run** means: the same test, with the same nodes, events and reports of the client, ran on the schedulers of three trees: that commit, `int/batch-round`,
and 701d19ca3 (section 10). For the original tree one missing helper file (`helper/backoff.go`, our own) was added so that it builds. Three cases (exit code 0 without room, another priority of the version, a job of priority 29) ran on the original tree only;
for Norca the tests of the branch have them (`TestBatchSched_StoppedRunsAgain`, the tests of work versions and of preemption). **Read** means: only the code of the import commit was read.

Setting names in the last column: E = `kill_exit_done = true`, F = `interrupted = "fail"`, P = `preemptible = false`.

| Point | Situation | Original version (1.6.5) | Norca, by default | Norca, with the setting | Checked |
| --- | --- | --- | --- | --- | --- |
| B1 | A drained task ends with exit code 0 on the kill signal | The replacement does the work again | The same | E: done, and the replacement is stopped | run |
| B1 | The same, and no node has room for the replacement then | Counts as done. The replacement never comes | Runs when there is room | E: done | run |
| B2 | A drained task is killed before its end, there is room | Runs again | Runs again | F: held as interrupted | run |
| B2 | The same, and there is room only later | **Counts as done, the work is lost without a word** | Runs when there is room | F: held as interrupted, and shown | run |
| B2 | Stopped before it started, room only later | **Counts as done, the work is lost** | Runs when there is room | F: the same as the default, as nothing was started | run |
| B2 | The node is lost while the task runs | Runs again on another node | The same | F: held as interrupted | run |
| B2 | The node of running work does not meet the job any more, and a new version changes only the count | The work is stopped and starts on another node | The same | F: it goes on where it is, in the new version | run |
| B2 | The client is away (`max_client_disconnect`), a new version with the same tasks comes, and the client is back with the work still running | When no evaluation saw the new version while the client was away, the allocation is stopped and the work starts again. Else it goes on | The same | F: it goes on in both cases | run |
| B3 | A job with a priority higher by 10 or more needs the room, preemption is on | The work is preempted and runs again | The same | P: it goes on, and the other job waits. F: held as interrupted | run with a service job and processor (priority 20 against 90 and 29); the other resources and job types read |
| B4 | How much of a batch job is done | `job status` shows counts of allocations by state. A replaced one counts too | `n of m` done for each group, in CLI, API and UI | F: also interrupted and failed | read |
| B4 | Why work runs again | The new allocation says nothing | Its description says it | The same | run |
| B5 | Finished, then a new version with another count or priority | **All finished work runs again** | Stays done | `-rerun`: all runs again | run |
| B5 | Finished, then `job stop` and `job run` of the same file | **Runs again** | Stays done until the job is collected or purged | `-rerun`: all runs again | run |
| B5 | Finished, then a new version with other tasks | Runs again | Runs again | - | run |
| B5 | Garbage collection of the finished allocations of older versions of a job that lives | Collected, as they count for nothing | One is kept for each name, as long as the job is there | F: also one for each held name | read |
| BJ-006 | Failed, no attempt left | Stays failed | The same | F: the same, counted as failed work | run |
| BJ-006 | The same, then a new version with another count | Runs again | Runs again | F: held as failed | run |
| Open list, 4094c2dd8 | The task finished by itself, and a plan made before the report takes its node for lost | The end is overwritten with "lost", and **the work is done twice** | Done, and the replacement is stopped | F: done, and no replacement | run |
| Before this work | The task finished by itself before the signal of a drain, and the replacement is placed already | The replacement does the work a second time | Done, and the replacement is stopped | F: no replacement | run |

A user who comes from the original version notices two changes without any setting:

1. **A new version of a finished job does not do the work again.** `job run -rerun` does.
2. **Killed work runs again also when there was no room at first.** Before, it was lost without a word. The price is the running time of the second run. Who must not have a second run sets `interrupted = "fail"`.

## 10. What had changed before 701d19ca3

The test of section 9 ran on 701d19ca3 too. These rows differed from the original version there already, by fixes of the scheduler review (`code-review/FIXES.md`):

| Behaviour | Fixes |
| --- | --- |
| Work that the servers stopped is not taken for done: it runs again when there is room | SR5-114 (7c8c7ce35), SR5-115 and SR5-121 (client: bf0893d4f, c5aeb561a) |
| Work that ended by itself counts, also when its allocation was stopped, preempted, lost or replaced | SR5-102 (3d44c95ed), SR5-111 (7ea5a6be4, 4544a45c8), SR5-112, f7f3de137 |

More fixes of the same review changed batch behaviour in situations that section 9 does not have. They are listed from the log, not run on the original version:

| Behaviour | Fixes |
| --- | --- |
| A batch group is decided by index: each index below the count is done, lives, or is placed once | SR5-116, SR5-117, SR5-123, SR5-125 (2d54e173b, dd4f78e21, c4dac74bf) |
| Work that finished between the snapshot and the plan makes an evaluation | SR5-120 (80196a364) |
| With `max_client_disconnect` the reschedule block still counts, and a completed allocation does not run again | SR5-001 (3cb8746f4) |
| Work that `stop_after_client_disconnect` stopped runs again | SR5-119 (ad1db73ec, 02ecb7139) |
| A complete allocation above a lowered count keeps no place | N-A26 (37138060b) |
| The autoscaler counts finished batch work for the quota | N-M7 (1366e185d), 680b69b7b, 1f9682a53 |
| Sysbatch: runs on a node that joins, a drain sees its end, no built-in policy with checks | SR6-015, SR10-009, SR8-015 |

## 11. Measurements

| What | 701d19ca3 | Now |
| --- | --- | --- |
| `Job.Summary` asked again, nothing changed | 2.0 us, 1.4 kB | 3.3 to 3.4 us, 2.65 kB |
| First question after a report of a client, 100 / 1000 / 10000 allocations | 11.4 to 12.9 us, 1.5 kB | 28 us / 92 us / 0.86 ms; 9.5 / 25 / 318 kB |
| Answers of a blocking query for 50 reports that move no number | 0 | 0 |
| One evaluation, 1000 allocations, all done | 1.89 to 2.39 ms | 1.94 to 2.32 ms |

Work done twice in the random simulation (`batch-rules`, seeds 0 to 4999, first round of this work): with `kill_exit_done` in every group 109 of 21117, without it 487 of 21489; with work versions 284 of 20867, without them 621 of 21366.

## 12. Limits

- `job eval -force-reschedule` starts all held work of the job, and the failed work of groups with attempts. One instance cannot be chosen. Failed work of a group with `attempts = 0` and "rerun" is left out.
- After the job was collected or purged nothing is known: `job run` does all work again.
- A task can finish and the servers may never learn it, when its node is lost for good. With "fail" the work is held as interrupted, and somebody has to look. At least once and at most once cannot both hold.
- A drain and a lost node interrupt protected work too.
- With "fail" a node that a new constraint excludes keeps its work until that ends. To move it, change the tasks, or stop it and ask for the work.

## 13. Tests

- `structs`: tables for `SettleBatch`, `MayHaveStarted`, `EndedByItself`, `EndNeedsEval`.
- `scheduler`: `TestReconciler_BatchByIndex` enumerates the states of each index with both values of `interrupted`; the model of the reconciler (`reconcile_batch_index_test.go`, `reconcile_model_test.go`) has the rules written without the code of the scheduler.
- `norca`: the simulation with the shape `batch-rules`, and its checks in `scheduler/simtest/check` (`interrupt.go`, `count.go`); reports of a client between plan and storage; garbage collection by all paths; events by subscription.
- Client, autoscaler, admission, command, api, jobspec2 and the UI have tests for their part.
