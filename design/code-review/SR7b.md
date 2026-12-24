<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR7 session b: plan queue, plan applier, UpsertPlanResults, periodic jobs

- **Stage:** SR7, questions 4-7, lead 41. Session a has the worker, the broker and the blocked evaluations
- **Commit reviewed:** c9ef5864d; line numbers are of it. Branch of the tests: `review/sr7b-plans`, commit 62b4e8f42
- **Reviewer:** Claude Opus 5.6, 2026-12-23, one session
- `N/` is `norca/`, `T/` is `norca/structs/`, `S/` is `scheduler/`

Read whole: `N/plan_apply.go`, `plan_apply_oss.go`, `plan_queue.go`, `plan_endpoint.go`, `periodic.go`, `periodic_endpoint.go`; `UpsertPlanResults` and `upsertAllocsImpl`. Read in part: `plan_apply_node_tracker.go`, the restore of the dispatcher in `leader.go`, the job entries of `fsm.go`, `SubmitPlan` in `worker.go`, the checkers in `S/feasible.go`, the CSI claims, `cronexpr` (external).

## 1. Tooling

| Command (Linux container, 2 CPUs) | Result |
| --- | --- |
| existing tests of these files before the work | pass, 39 s |
| the same with the new ones | pass, 41 s; `T/`: pass |
| the new tests with `NORCA_REVIEW_RED=1` | every skipped test fails, for the reason in its finding |
| the tests of the overlap three times with it | the same result each time |
| `golangci-lint --new-from-rev=c9ef5864d ./norca/ ./norca/structs/` | 0 issues |
| `go test -race`, new tests and `TestPeriodicDispatch_` | pass, no data race (the red tests skipped) |

Files: `N/plan_apply_pairs_test.go`, `N/plan_apply_overlap_test.go`, `N/periodic_launches_test.go`, `T/structs_periodic_wallclock_test.go`.

## 2. Answers

### 2.1 Question 4: which checks the applier repeats

"Two plans": two real schedulers ran on one snapshot, and the applier got their plans one after the other (`TestPlanApply_TwoPlansOfOneSnapshot`). "Node changed": the node changed after the snapshot (`TestPlanApply_NodeChangedSinceTheSnapshot`). In both, a control shows that the scheduler itself refuses on the newer state; for CSI claims it does not (see SR7-105).

| Check of the scheduler | Repeated by the applier | Shown by |
| --- | --- | --- |
| CPU, memory, disk, reserved cores | yes, `AllocsFit` | two plans: second refused |
| device instance, its health | yes | both |
| static port, also of a host network | yes | two plans |
| dynamic port | yes, the same index | `TestPlanApply_ParallelPlans_Properties` |
| bandwidth (`mbits`, deprecated) | no (SR1, 2.1) | read |
| quota | yes, for the whole plan and for the part | two plans; existing test for the part |
| `separate`, `colocate`, required | yes, for the whole plan and for the part | two plans, `TestPlanApply_ColocatePartnerStopped`; existing tests |
| `distinct_hosts`, `distinct_property` | no, **not needed**: they count one job, and the broker gives out one evaluation of a job at a time. `Plan.Submit` checks the token | read; the broker is session a |
| node exists, status | yes, but only when the plan is checked, not when it is written: SR7-103 | node changed: down |
| eligibility, drain (sets ineligible) | yes, except for updates in place | node changed: ineligible |
| node is smaller now | yes | node changed: smaller |
| **CSI: writers of a volume** | **no**: SR7-105 | two plans: both placed |
| **CSI: volumes per node of a plugin** | **no**: SR7-105 | two plans: both placed |
| **CSI: volume of one node, `single-node-multi-writer`** | **no**: SR7-105 | two plans: placed on two nodes |
| CSI: plugin health, topology, capabilities | no: SR7-106 | read |
| host volume | no: SR7-106. A host volume has no claims, so two plans cannot conflict | node changed: placed |
| host network exists | no: SR7-106 | node changed: placed |
| driver health | no: SR7-106 | node changed: placed |
| constraints, node pool, datacenter | no: SR7-106 | node changed: placed (constraint, pool) |
| network policy that is required | no, as SR7-106 | read |

### 2.2 Question 5: the snapshot with the plan before

- **Contents:** right. The applier writes the *result*, not the plan, with the request that goes to Raft. After each of the plans of 150 random runs (657 nodes refused, so many partial commits) it had the same allocations as the state.
- **Use:** wrong in three ways. It is dropped when it must not be (SR7-101), it is kept when the plan before failed (SR7-102), and its index is lower than the real one (SR7-104).

### 2.3 Question 6: the shortcuts

| Shortcut | Verdict |
| --- | --- |
| only stops on the node: fits | sound |
| only notes in allocations that ended on their client | sound: it asks the state, not the plan |
| only "unknown" on a node that is disconnected or down | sound |
| only updates in place that use no more than before | sound: `AllocsUseNoMore` compares CPU, memory, disk, cores, devices, ports, networks. Lead 41 |
| updates in place on an ineligible node | intended |

An update of an allocation that was evicted since is no "existing" one. It is checked like a new one, and brings the evicted one back if there is room (SR7-107).

### 2.4 Question 7: periodic jobs

| Topic | Result |
| --- | --- |
| missed launches | one launch by the new leader, however many were missed. But also launches that were not missed (SR7-111), and a missed one can be forgotten (SR7-110) |
| daylight saving time, both changes | as documented (skipped hour: not run; repeated hour: twice) for New York, Budapest, Santiago (change at midnight), UTC, with 9 expressions. Lord Howe: SR7-112 |
| time zones | kept through a snapshot: `TestFSM_PeriodicJob_TimeZoneOfASnapshot` |
| `prohibit_overlap` | right for 7 of 8 states of an allocation; SR7-115. A forced launch ignores it, as documented |
| after a change of the leader | the dispatcher is emptied and filled again; SR7-110, 111 |

## 3. Invariants

| Invariant | Holds | Test |
| --- | --- | --- |
| the applier accepts the plan of an unchanged snapshot whole | yes | `TestPlanApply_ParallelPlans_Properties`, 150 seeds |
| after parallel plans no node is over its resources, no port, core or device twice | yes for plans checked in turn; **no** in the overlap with Raft: SR7-101 | the same; `TestPlanApply_Overlap_SnapshotWithoutThePlanBefore` (red) |
| the snapshot has what the plan before commits | contents yes | the same |
| a refused plan gets an index that shows the reason | no: SR7-104 | `TestPlanApply_Overlap_RefreshIndex` (red) |
| all servers have the same state after an entry | no for periodic jobs: SR7-109, 110 | `TestFSM_PeriodicJob_SameOnAllServers` (red) |
| a launch for each minute that matches the wall clock | yes, but SR7-112 | `TestPeriodicConfig_Next_WallClock` |

## 4. Lead

**41 rejected: it was fixed since the plan was written.** `AllocSubset` still compares IDs only, but the shortcut now also needs `AllocsUseNoMore`; an update that takes more goes through the whole check as a new allocation. Covered by the existing `TestPlanApply_EvalNodePlan_UpdateResources` and `_UpdateWithoutRoom`.

## 5. Findings

1 high, 8 medium, 8 low. All open.

### SR7-101 [high] A plan is checked without the plan before it, and overbooks the node

- Where: `N/plan_apply.go`, `planApply`: the block `if snap != nil` and the snapshot after it
- What: while plan A is on its way through Raft, B is checked on a snapshot that has A. Its index is `AppliedIndex + 1`, but A gets a higher one when other entries are in flight before it. When the scheduler of B has seen one of those (`B.SnapshotIndex` above the number), the applier drops the snapshot and takes one from the state, where A is missing. It then waits for A, but does not check B again.
- Numbers: node of 1000 MHz, three entries in flight, A and B with 600 MHz each. Both are placed: 1200 MHz. The same holds by reading for ports, cores, devices, the quota and the `separate` rules, as all use this snapshot.
- How likely: needs two or more entries in flight when A is submitted, and a plan B whose scheduler read the state between those entries and A. The window is one round of Raft (disk and network). Rare in a quiet cluster, to be expected under load with slow disks. How often was not measured.
- Severity: "a bypass of a limit" is critical by the rules. Rated high, because the timing cannot be forced from outside. The maintainer may raise it.
- Test: `TestPlanApply_Overlap_SnapshotWithoutThePlanBefore`; the control `_PlanBeforeOnTheSnapshot` passes
- Fix: when the snapshot has to go while a plan is outstanding, wait for that plan first (`idx := <-planIndexCh`), then take the snapshot. This also covers the case of SR7-102 for a plan that is checked after the failure.

### SR7-103 [medium] An allocation is placed on a node that went down, and nothing looks at it

- Where: `N/plan_apply.go`, `planApply`, "Ensure any parallel apply is complete"; the comment "XXX: There is a potential race" in `evaluateNodePlan`
- What: B is checked, then waits for A. The node goes down in this time. Its evaluations are made from the allocations it has then, so without B. B is written afterwards: pending on a node that is down. Until another evaluation of the job, or the return of the node, the job has one allocation less (that nothing else looks at it is read, not run).
- How likely: rare; the window is one round of Raft per plan, more often when many nodes fail at once under load
- Test: `TestPlanApply_Overlap_NodeDownWhileThePlanWaits`: 600 MHz on the node that is down
- Fix: after the wait, check the plan again when an index of `nodes` or `allocs` changed otherwise than by A. For the rest of the window: when the state store writes a plan, create an evaluation for each job that got a new allocation on a node that is not ready.

### SR7-104 [medium] A refused plan is sent to a state that does not show why

- Where: `N/plan_apply.go`, `applyPlanTraced` (`AppliedIndex() + 1`), `evaluatePlan`, `planApply` ("Fast-path the response")
- What: B is refused whole because of A. The answer goes out at once with the index of the snapshot: 6 in the test, while A gets 9. The scheduler refreshes to a state without A and makes the same plan. A batch job has 2 attempts, a service job 5; then the evaluation is blocked for too many plans although there is room elsewhere (the attempts are read, not run). Partial results are right: they wait for their own index.
- Test: `TestPlanApply_Overlap_RefreshIndex`
- Fix: hold back a refusal while a plan is outstanding, and answer with the larger of the two indexes.

### SR7-105 [medium] Two jobs get one CSI volume, or one place for a volume

- Where: `N/plan_apply.go`, `evaluateNodePlan`; `S/feasible.go`, `CSIVolumeChecker.isFeasible`
- What: the applier does not look at volumes. Two jobs that write to a `multi-node-single-writer` volume are both placed; so are two volumes on a node whose plugin takes one; and a `single-node-multi-writer` volume gets allocations of two jobs on two nodes.
- The window is not only that of two plans: the claim is made by the client when the allocation starts, so until then the scheduler does not see the first allocation either.
- Effect: the client tries the refused claim again for up to 24 hours (`client/allocrunner/csi_hook.go`), and the allocation stays pending and holds its room. For the volume of one node the claim can never succeed there while the first runs. Read, not run.
- Test: `TestPlanApply_TwoPlansOfOneSnapshot`, the three CSI cases
- Links: SR3-011, SR3-015 are the count and the readers inside one evaluation; the pin of a volume to its node looks at the own job only
- Fix: one function that tells the claims of a volume from its claims *and* from the live allocations that ask for it without a claim; used by the checker and by the applier.

### SR7-108 [medium] A cron expression without a further launch stops all of `crons`

- Where: `T/structs.go:6065`, `PeriodicConfig.Next`
- What: no further launch is the zero time, which is before every other time. `crons = ["0 12 * * *", "0 0 1 1 * 2026"]` never runs again from 2026 on; with a third expression behind it, only that one counts. In the other order it works.
- How likely: needs an expression with a year, which the linked documentation of the expressions offers
- Test: `TestPeriodicConfig_Next_SeveralSpecs`
- Fix: skip a zero `t` in the loop.

### SR7-109 [medium] The validation accepts expressions that cannot be launched, and the servers then differ

- Where: `T/structs.go`, `PeriodicConfig.Validate`; `N/fsm.go:859`
- What: `0 0 * 12-1 *` (December to January) passes the validation, but `Next` fails. The job is stored; then the entry ends with an error on the leader, before it notes the launch time. The followers, whose dispatcher is off, go on and note it. The user gets an error for a job that is there, and the state of the servers differs. A new leader logs an error and never launches the job.
- Also: the ranges `15-0` (hours), `30-10` (minutes), `31-1` (days), `6-1` (weekdays), and `0 0 31 2 *` are accepted and never have a launch, without a word.
- Severity: a state that differs between servers is critical in the block plan. Rated medium: one row that only the dispatcher reads.
- Test: `TestPeriodicConfig_ValidateNext`, `TestFSM_PeriodicJob_SameOnAllServers/range_over_the_end_of_the_year`
- Fix: `Validate` asks for the next launch and refuses an error; no launch at all is a warning. In the state machine, an error of the dispatcher is logged and does not end the entry.

### SR7-110 [medium] A server that reads its log again forgets a missed launch

- Where: `N/fsm.go:885`, `Launch: time.Now()`
- What: the time of the registration, from which a new leader finds missed launches, is the time at which each server applies the entry. A server that starts at 02:10 and reads the entry of a job registered at 01:00 notes 02:10. If it becomes the leader, the launch of 02:00 is not made up for. Until the first launch only; afterwards the time of the launch is stored.
- How likely: a restart of all servers over the time of a first launch, for entries after the last snapshot
- Test: `TestFSM_PeriodicJob_SameOnAllServers/later`: 1 second apart, two times
- Fix: take the time from the entry (`Job.SubmitTime`).

### SR7-111 [medium] A new leader launches jobs that missed nothing

- Where: `N/leader.go:742`, `restorePeriodicDispatcher`
- What: it takes the next launch after the last one, by the present schedule. Three cases give a launch at a time that is in no schedule: (a) a job that was stopped and has just been started again; (b) a job whose schedule was changed, here from yearly to hourly; (c) with `prohibit_overlap`, a launch that was skipped because the one before still ran, and that has ended since.
- Example: a job that ran on 1 January and was changed today to run each night at 02:00 starts at the next election, at any time of the day.
- Test: `TestLeader_PeriodicDispatcher_Restore_NotMissed`; one launch instead of none in each case. The controls (three missed: one launch; none missed: none) pass
- Fix: (a), (b): note the time of the registration as the last launch when the job becomes active or its `periodic` block changes. (c): note a skipped launch too, or decide that a skipped launch is made up for, and then always.

### SR7-115 [medium] `prohibit_overlap` starts an instance beside one that is being stopped

- Where: `N/periodic.go`, `RunningChildren`: `alloc.TerminalStatus()`
- What: an allocation with the desired status "stop" counts as ended while its tasks still run, up to `kill_timeout`. After `norca job stop` of a hanging instance the next launch can run beside it.
- Test: `TestServer_RunningChildren_Allocations/stop_running`
- Fix: `ClientTerminalStatus`; an allocation on a node that is down becomes "lost" and does not hold the job.

### Low

| ID | Where | What | Test | Fix |
| --- | --- | --- | --- | --- |
| SR7-102 | `N/plan_apply.go`, `asyncPlanWait` | An error of the state machine is in `future.Response()`, and only `future.Error()` is read. When the state store refuses a plan (its evaluation or a stopped allocation was deleted in between), the scheduler gets "all placed" and nothing was stored. The next plan was checked with it: 600 MHz that were not freed, 1200 on 1000. The applier then waits for an index that the state gets with the next write only, up to 10 s. Needs a forced deletion within milliseconds | `TestPlanApply_Overlap_StateRefusesThePlan`, `_PlanBeforeFails` | read the response too; after a failure check the waiting plan again |
| SR7-106 | `evaluateNodePlan` | A change of the node since the snapshot is not seen for driver, host volume, host network, constraint, pool. The allocation fails on its client and is rescheduled, or, for a constraint or pool, runs where it should not, as one does whose node changes later | `TestPlanApply_NodeChangedSinceTheSnapshot` | refuse the node when its `ModifyIndex` is above the snapshot of the plan and its computed class or pool changed |
| SR7-107 | `upsertAllocsImpl` | An update in place from an older snapshot takes back an eviction. The applier lets it through only when there is room for both, and an eviction happens because there is none | `TestPlanApply_UpdateOfAnEvictedAllocation` | leave out updates of allocations that are to stop |
| SR7-112 | `cronexpr` (external) | Lord Howe (half an hour): `30 2 * * *` is not run on the day of the change to summer time, although 02:30 exists | `TestPeriodicConfig_Next_WallClock/Australia/Lord_Howe` | none; external libraries are left to their maintainers. Then the test goes |
| SR7-113 | `N/periodic.go`, `dispatch` | A job stopped or changed between the end of the timer and the lock is launched once more; a changed one also stays in the queue in its old version until the next registration | `TestPeriodicDispatch_StaleLaunch` | under the lock, take the job from `tracked` and compare it |
| SR7-114 | `derivedJobID` | Two launches in one second have the same ID: the second registers the first again instead of a new instance. Two forced launches, or one beside a regular one | `TestPeriodicDispatch_TwoLaunchesOfOneSecond` | take the next free second |
| SR7-116 | `N/leader.go:376`, `Dequeue` | A server that loses the leadership and gets it back while its applier waits (up to 10 s for an index) has two appliers from then on, which do not see each other's plans | `TestPlanApply_Overlap_LeaderAgain` | end the applier with the `stopCh` of the leadership, and start the next one after it |
| SR7-117 | documentation, `job-specification/periodic.md` | The example of `crons` has expressions of 4 fields (`*/5 * * *`), which the validation refuses. `prohibit_overlap`: "should wait until previous instances have completed"; the launch is skipped, not delayed | read | `*/5 * * * *`; "skips the launch while an instance runs" |

### Notes

- `Worker.SubmitPlan` sends the index of the first snapshot also after a refresh (read). Session a has the file.
- An error of the write into the snapshot answers the plan with an error although its entry is already in Raft, and the next plan does not wait for it (read). Both writes fail for the same reasons, so no case was found.
- `upsertDeploymentUpdates`: its error is ignored in `UpsertPlanResults` (read).
- A failed `DispatchJob` is logged and the launch is lost until the next change of the leader, which makes up for it (read).
- After a long stop of the leader's process, the dispatcher launches every missed time in turn; a new leader launches one (read).

## 6. Contracts

Later stages may rely on:

1. Plans that the applier checks one after the other never overbook CPU, memory, disk, cores, ports, devices or a quota, nor break a required rule.
2. The applier accepts the plan of an unchanged snapshot whole.
3. A partial result has the index of its own commit.

They must not rely on: the same during the overlap with Raft (SR7-101 to 104), volumes (SR7-105), the node being as the scheduler saw it (SR7-106).

## 7. Not checked

- SR7-101 to 104 in a real cluster of several servers: the tests slow down the log and the state machine of one server. How often it happens under load was not measured.
- The client side of SR7-105 and 106: read only.
- `plan_apply_pool.go`, the numbers of the tracker of bad nodes (threshold, rate) and the plan queue beyond its existing tests: read in part or not at all.
- The whole `./norca` package, and the simulation with new seeds.
- Preemption, system jobs and volumes in the random parallel plans.
- The old form of the plan entry (`Alloc`, `NodePreemptions`).

## Recheck of the fixes (fix/sr7-plans, 62b4e8f42..fcc0448b4)

The diff was judged before `fix7.md` was read. Nothing was changed on the branch. The tests of this
recheck are in a scratch directory (to run them: drop `.txt`, the first two
into `norca/norca/`, the last one into `norca/api/`).

### Per commit

| Commit | Finding | Verdict |
| --- | --- | --- |
| 64e956eb2 | 101 | ready |
| 236d793e6 | 102 | ready |
| ccd530f80 | 104 | ready |
| 35690bb9b | 103 | ready |
| 0276031b0 | 116 | ready |
| ae6924fef | 105 | access modes ready; the number of volumes of a node is still counted wrong (SR7-118) |
| fcc0448b4 | 105 | ready |
| c2021069e | 108 | servers ready; the same line in `api/jobs.go` is missing (SR7-119) |
| 7312b1b95 | 109 | ready |
| d5497294f | 110 | ready |
| 9f9c5bcb7 | 111 | ready |
| b22f7e8af | 115 | ready |
| 26ed996a4 | 113 | ready |
| 7b1cebc59 | 114 | ready |
| 9c1322576 | 106 | ready |
| 528fde296 | 107 | ready |
| b056a4510 | 112 | ready (test only) |

### New findings

**SR7-118, medium: the limit of volumes of a node (`MaxVolumes` of the plugin) is counted wrong.**
Not made by the branch: `CSIVolumesByNodeID` (`norca/state/state_store.go:2762`) and the count in
`scheduler/feasible.go` (from line 306) are as before. But the changelog of ae6924fef says that an
allocation counts for this limit from its placement on, and that holds only for the simple case.
Each case was run on a node that takes one volume:

1. An allocation that completed and released its claim still counts, as its desired status is `run`.
   A job with another volume is not placed. By the code it counts until the allocation is garbage collected.
2. `per_alloc`: the lookup uses the source without the number (`a`, not `a[0]`), finds no volume and
   puts nil into the iterator. A second job got a second volume onto the node. By the code, the nil
   also ends the count of the volumes behind it.
3. The allocations of the same plan do not count: `per_alloc` with count 3 put three volumes onto the
   node, two groups with one volume each put two.

To change: count allocations that are not terminal at the client, use `VolumeID(alloc.Name)`, leave out a
volume that is not found, and add the volumes of the plan. Or take the sentence out of the changelog and
make this a finding of its own.

**SR7-119, low: `norca job run` and `norca job status` show a wrong next launch.** `PeriodicConfig.Next`
in `api/jobs.go:826` has the line that c2021069e corrected in `structs.go`. With
`crons = ["0 12 * * *", "0 0 1 1 * 2020"]` it returns the zero time; in the other order it is right.
That both commands print it was read, not run.

### Answers

- **Order of plans, lost leadership.** Test `TestZZ_Terms`: 3 runs of 8 seconds, 6 schedulers, 4 nodes,
  nodes that go down and up, evaluations that are deleted under their plan, and a plan queue that is
  switched off and on every 0 to 60 ms with a new applier each time. No node overbooked, no plan without
  an answer, no index that did not come, every applier ended; again with the race detector, no race.
  About 1270 plans were applied, 5200 refused, 1630 ended with an error of the state store or a flushed queue.
  Raft itself never lost its leadership here (one server): that part, with the barrier, was only read.
- **Volumes and preemption.** Test `TestZZ_VolumesPreemption`: 250 seeds, 8 jobs, 4 volumes, 3 nodes,
  clients that claim, fail and release in between. 885 claims, none refused; 1296 nodes refused, 112
  preemptions, no node over its resources. After all allocations had ended, each volume took a new job
  (with the limit of volumes raised, because of SR7-118).
- **An allocation that never claims** holds the volume only while it is live: a lost client, a stop, a
  failure or a preemption ends that. That each of them wakes who waits was read, and is in the test of
  the author. With the volume deregistered there is nothing to hold (read).
- **What worked before.** Update, reschedule after a failure and loss of the node, each with and without
  `per_alloc`, and a canary, each with and without a claim: the own job goes on, and a second job that
  waits does not get in between.
- **Flapping node.** 10 flaps under a plan gave 10 evaluations, one for each plan that landed on the node
  while it was down. The evaluation itself makes no further one.
- **Same state.** 25 random logs of 40 entries (registration, stop, purge, skip, instance, also with
  expressions that are refused now) on a leader, a follower and a server that restarts from snapshots:
  same launches and jobs after each entry.
- **Skipped launches** are one Raft entry and one event each: 1440 a day for a job each minute whose
  instance runs for a day, 5760 for the `*/15 * * * * *` of the documentation (calculated). Small entries,
  no reason to hold the fix.
- **Refused now:** what `cronexpr` parses but cannot launch, such as the months `12-1`. Such a job in
  the state stays, is not tracked, does not stop a new leader (read), and can be stopped. It cannot be
  forced any more (read), and a new registration needs another expression.

### Checked

- The tests of the area (plan applier, queue, periodic, FSM, blocked evaluations, CSI, leader) in
  `norca` and `norca/structs`: pass. No test of the review is skipped any more.
- `fix7.md` agrees with the diff. It does not name SR7-118 and SR7-119.

### Not checked

A real loss of the leadership with several servers, the client side of the volumes, the lab, the merge with the
sibling branches, the linter and the numbers of the measurements (both only in `fix7.md`).

## Recheck of the second round and of the join

fcc0448b4..f0d92927c (6 commits) and the join fa292d214 on fdacc783c. Tests in `reports\sr7b-recheck\join_*.txt`.

**Verdict.** The join is right: no behaviour of either parent is lost. Five of the six commits are ready.
1a94d6125 has to change (SR7-120 and SR7-121), and with it its copy in the join.

### Findings

**SR7-120, medium, 1a94d6125 is not complete: a drain without a deadline does not end after a late allocation.**
`TestZZ_LateDrain`, real server: node with job A, drain without a deadline, then a plan entry places
job B on the node. 1a94d6125 moves B, both allocations end at the client, B last. The node still drained
45 seconds later. When A ends last the drain ends. Cause: `NodeDrainer.Update` registers the jobs of the
node once, when the drain starts or changes (`drainer/watch_nodes.go:80`); B is not watched, so its end
does not lead to `IsDone`. On fcc0448b4 the late allocation was not stopped at all, so the drain hung there
too: no regression, but the commit message and the changelog ("Before, ... a drain without a deadline did not end")
say that it is fixed. A deadline ends it (read). To change: register the job of an
allocation that comes onto a draining node, or check the draining nodes again when such an allocation ends.

**SR7-121, low, new with 1a94d6125: a late allocation of a system job is stopped where system jobs stay.**
`TestZZ_LateSystemServer`: on a node that was only made ineligible, and on one that drains with
`-ignore-system`, the late system allocation is stopped ("alloc not needed due to job update") and has
no replacement; the system allocation from before stays. On fcc0448b4 both stayed. The documentation of
`node drain` says that `-ignore-system` does not stop system jobs. To change: do not mark allocations
of system jobs in these two cases, and add the test. Without `-ignore-system`
the drainer stops them itself at the end of the drain (read).

### Answers

- **Join.** All hand edits read against `git merge-tree` of both parents. The 24 patches are the tree (same patch IDs).
  The resync by hand ends no allocation and wakes nobody, as before. The changelog keeps all lines of both
  sides; one sentence was corrected on purpose.
- **TestBlockedEvals_ClaimAndController: the change of the test is right.** The documentation says that tasks do not
  start until the volume is claimed, so a pending owner without a claim will still claim. The 8 cases are all there.
  I ran the same 8 with an owner that stays pending, gives the claim back and then fails: the job that waits is
  placed in all. Nothing waits for ever. One gap by design: a pending owner that gave its claim back and then
  reports `running` without a new claim wakes nobody until it ends; then the job is placed. A client
  does not do that, as it claims before its tasks run (documentation).
- **516311369: same answers.** `TestZZ_SharedUsesAsBefore`: 1500 random states with six access modes, released
  claims (the mode changes), `per_alloc`, two volumes: 72132 answers, 24695 of them no, all equal to counting every user.
  For 4500 nodes of plans with two groups the shared count gave the answer of one checker for each allocation, except that
  differences are not reported when a group asks for single-node-multi-writer. `TestZZ_VolumesPreemption` with several groups:
  250 seeds, 1274 claims, 1915 nodes refused, 169 preemptions, no node over MaxVolumes. No race.
  The "53 claims refused" of that test are of the own job or of allocations that had ended.
- **1a94d6125.** On a node that was only made ineligible, the allocations that are there stay; only one written after
  the change is moved. That fits the documentation, with the sentence proposed in `fix7.md`.
  Disruption budget (read): the new allocation is not healthy yet, so the mark takes nothing from the budget.
- **d5281faf1**: ready; its test and the FSM and periodic tests pass. **f0d92927c**: SR7-119 is fixed, in both orders.
- **MaxVolumes in the join (SR7-118): fixed.** One plan with count 3: 1 volume; second job with `per_alloc`: not planned;
  two groups: 1 volume; an allocation that ended and released: the next job is planned.

### Checked

In the join: `go vet` of both packages, all of `scheduler`, in `norca` and `norca/drainer` the tests of plans,
FSM, periodic, blocked evaluations, CSI and drain: pass. Race detector on the plan and volume tests: no race.

### Not checked

Whether plans whose groups ask for single-node-multi-writer differ between the two ways (the test leaves them out and
does not count them), the disruption budget on a server, a late
CSI plugin allocation, a sysbatch job, a real change of the leader with several servers, the generated-file step in CI,
the linter, the lab.

## Last recheck: SR7-120 and SR7-121

8c2d112a3 and eaf8d47cc, and their copies in the join (1987a2b3b, 1cc80e318). The copies differ from the branch in one
line only: round 2 has no call of `deregisterJob` for system jobs. Tests in `reports\sr7b-recheck\last_*.txt`, run in the join.

**Verdict: ready, both commits and the join. SR7-120 and SR7-121 are fixed. No new finding.**

- **Goroutines** (`TestZZ_Load`): one for each draining node. It ends when the drain ends, is taken back, or the node is
  deleted, and when the leadership is lost; a changed drain keeps its one, and 20 changes of the leadership leave none behind.
  In a run of the whole package 3 more stay from the start: by reading, from the test helper, whose context never ends. Not in a server.
- **Load**: 200 nodes that drain with 20 allocations each, 400 writes a second for 10 seconds: 4.7 and 5.1 s CPU,
  the commit before 4.7 s. The end of 4200 allocations, the late ones last: all 200 drains over at once, as before.
  Some nodes get the event of the completed drain twice: 1 and 62 of 200 in two runs, 3 in the one run of the commit before.
  Harmless and older; the tests of the drainer know it.
- **Race with a pass**: closed. A pass can end the watch only if no job was registered since it took its query context, and
  the next one starts from the first index. `TestZZ_RegisterRace`: 240 drains in which a late allocation comes
  within 3 ms of the end of the last one of its job: none hung, also with the race detector.
- **Limits** (`TestZZ_LateLimits`, server, count 3 and a late one more): `max_parallel` 1 and a budget with
  `min_healthy` 2 never went below 2 healthy; the deadline stops all, the late one too, as documented.
- **sysbatch late**: stopped, the drain waits for its end and then ends, with and without `-ignore-system`. A new node does not get
  the job by itself, as the registration of a node evaluates only jobs of the type system (older, not part of this).
- **Race detector**: `norca/drainer` on the branch and in the join, the drain tests of `norca` in the join: no race.

Not checked: several servers, the lab, the linter, a restore of a snapshot during a drain.
