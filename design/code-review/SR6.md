<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR6 Generic and system scheduler

- **Stage:** SR6 of [scheduler-review-plan.md](../scheduler-review-plan.md); block B18
- **Commit reviewed:** 0d068e8e5 (joined branch of this round). Branch of the tests: `review/sr6`, tests only
- **Compared with:** main c9ef5864d, unpacked beside it, with the same tests
- **Reviewer:** Claude Opus 5.6, 2026-12-23
- `S/` is `scheduler/`, `N/` is `norca/`, `T/` is `norca/structs/`, `C/` is `client/`

Read whole: `S/generic_sched.go`, `generic_sched_failures.go`, `scheduler_system.go`, `system_util.go`, `util.go`, `annotate.go`. In part: `S/stack.go`, `N/node_endpoint.go`, `N/blocked_evals.go`, `N/fsm.go`, `N/job_endpoint.go` (plan), `C/allocrunner/taskrunner/`.

**Every finding is on main too. None of them came with this round.** The round's changes to these files are small; `scheduler_system.go`, `system_util.go` and `annotate.go` have none.

## 1. Tooling

| Command (container, 3 CPUs) | Result |
| --- | --- |
| all tests of `./scheduler/` in 3 parts | 797 of 797 ended, 1 failure: `TestBatchSched_StopOnDownNode`, in 200 of 200 repeats. Known and not from these tests: the test lacks a task event on 0d068e8e5, and the next commit fdacc783c corrects it (see int.md, conflict 7) |
| the new tests with `NORCA_REVIEW_RED=1` | SR6-001 to SR6-016 each have a test that fails; the ordinary ones pass |
| the same tests on main | the same findings fail; `TestSystemSched_UnhealthyDriverOfOneNode` fails there too, and is fixed here by 2503c20bb |
| `TestGenericSched_RandomCounts`, seeds 0 to 1199 | no violation |
| `TestSystemSched_Random`, seeds 0 to 699 | nothing but the open findings 001, 005, 006, 012 |
| `golangci-lint --new-from-rev=0d068e8e5` on `./scheduler/ ./norca/` | 0 issues |

The linter could not check the types of the client package on this machine; its one new test file was only compiled and run.

Tests: `S/sr6_system_test.go`, `S/sr6_system_random_test.go`, `S/sr6_generic_random_test.go`, `S/tasks_updated_fields_test.go`, `N/system_node_change_test.go`, `C/allocrunner/taskrunner/update_in_place_test.go`.

The random tests skip a fault that an open finding explains and count it. For `annotation-stop`, `annotation-none` and `annotation-below-0` this goes by the kind of fault, so another defect of the same kind would be hidden until 001 and 012 are fixed. The seeds fix the events, not the IDs of nodes and allocations.

## 2. Answers

**1. Is `tasksUpdated` complete?** No: SR6-011 (fields that the client does not take) and SR6-016 (restarts without need). `TestTasksUpdated_EveryField` walks every field of `TaskGroup` by reflection, with Task, Resources, Service and Volume below it. Each is compared, or named with a reason. A new field fails the test until someone decides. The reasons in the table are from reading.

**2. In-place update.** Right. The old allocation leaves the fit check once, ports and resources stay, and nothing is placed or stopped: `TestGenericSched_InPlaceKeepsAllocs`, 3 x 1200 of 3900 MHz. The quota was only read. Devices and cores were only read.

**3. Failed placement.** Generic: placed + failed = asked. System: one blocked evaluation for the job, which waits for full nodes, quota, `separate` and `colocate`. It does not wait for CSI volumes and network policies (008). Not every node change makes an evaluation (007, 008, 015).

**4. Downgrade to an old version.** The stack and the node list are set to the old job and back. Only the preferred node of a sticky disk still looks at the new job (010).

**5. System jobs and nodes**

| Case | Result |
| --- | --- |
| attribute, meta, driver health, host volume, datacenter, size of the node changes | evaluated and placed, `TestSystemJob_NodeCanRunItLater` |
| node pool changes | not evaluated: 007 |
| CSI plugin, CSI volume, network policy | not evaluated: 008 |
| devices, networks | compared in `shouldCreateNodeEval`, read only |
| ineligible, drained, down | right in the random test |
| disconnected and back | right, but for 005 |
| several groups, one not feasible on a node; preemption; pools; changed constraint | right in the random test, but for the annotations (001) |
| `max_parallel` | 002, 003, 004, 014 |
| canaries | not supported for system jobs, as documented |

**6. Is `job plan` the real run?** The plan is the same in both random tests: placed, stopped, in place, queued and failed per group. The test runs the scheduler twice on the same state, with and without annotations; the endpoint `Job.Plan` itself was only read. What is shown is not right: the counts of system jobs (001, 012) and the marks on tasks (013).

**Drain without room.** The old allocation is stopped before its replacement has a place. This is as documented: `migrate.md` leaves `count - max_parallel` running, and the drainer marks no more than that. `TestGenericSched_DrainWithoutRoom`: 2 of 3 run on, one evaluation waits. With `max_parallel = 1` a group of 1 is down until there is room; the documentation could say so. The drain deadline was not tested.

**Sysbatch questions of SR0.** A new node makes no evaluation: 015. An ended allocation is not repeated, as documented.

## 3. Formulas

| Formula | Place | Intended | Documented | Test |
| --- | --- | --- | --- | --- |
| updates per evaluation = `max_parallel` of the job when rolling | `S/scheduler_system.go`, `computeJobAllocs` | **no**: per evaluation, not per `stagger` (003) | "at a rate of `max_parallel`, waiting `stagger`" | `TestSystemSched_StaggerBetweenEvaluations` (red) |
| next round after `stagger` | `NextRollingEval` | yes, but one chain per evaluation (003) | yes | same |
| attempts: service 5, batch 2, system 5, sysbatch 2 | constants | yes | not compared | existing |
| at most 10 x attempts plans, then 1 minute | `maxAttemptsFactor`, `outOfTriesWait` | yes | not compared | existing, read only |
| `Place -= 1` for each filtered node | `computePlacements` | **no**: also for updates, which `Place` does not hold (001) | - | `TestSystemSched_PlanCountsFilteredUpdates` (red) |

## 4. Invariants

| Invariant | Holds | Test |
| --- | --- | --- |
| placed + failed = asked per group | yes, 1200 seeds | `TestGenericSched_RandomCounts` |
| queued = what is missing | generic: yes. System: no with 005, 006 | both random tests |
| at most one live system allocation per node, group and index | yes, 700 seeds | `TestSystemSched_Random` |
| annotations = plan | generic: placements yes; stops only checked as "not fewer than the plan". System: no, 001 and 012 | both |
| `job plan` = run | yes for the plan | both |
| no node over its CPU | yes | both |

About half of the evaluations of the generic test have a failed placement (1315 of 2600), 920 of them place. It has no `update` block, so deployments are not in it.

## 5. Leads

| Lead | Result |
| --- | --- |
| 4 | rejected, fixed by ec1273b1e; only read here |
| 39 | rejected by reading: `DesiredTGUpdates` has every group for which something is placed |
| 40 | confirmed: SR6-010 |
| handed on: the driver of one node hides its class | fixed by 2503c20bb. For system jobs main is worse than reported: in 1 of 4 tries the job ran on 0 of 3 healthy nodes. Now an ordinary test |
| handed on: a tracker wakes evaluations for classes of other pools | not looked at again |

## 6. Findings

3 high, 9 medium, 4 low. All open, all older than this round.

### SR6-002 [high] An update without room stops the old system allocation

- Where: `evictAndPlace`, `S/system_util.go`; `computePlacements`
- What: 3 nodes of 3900 MHz, the new version asks for 5000. Each round stops one allocation; after 3 rounds 0 of 3 run. A service job keeps all 3.
- Likely: more memory for an agent on full nodes, when nothing of lower priority can be preempted.
- Documentation: `update.md`: "An allocation for whose new version no node has room keeps running in the old one." The sentence stands under `max_parallel`, in a list that is mostly about deployments, so the maintainer has to say whether it is meant for system jobs.
- Test: `TestSched_UpdateWithoutRoomKeepsOldAllocs/system`
- Fix: take the stop back when the placement fails, as the generic scheduler does with `PopUpdate`. Price: the old version stays on full nodes, and the failed update should not use up `max_parallel`.

### SR6-003 [high] Each evaluation during the stagger updates another set

- Where: `S/scheduler_system.go`, the limit in `computeJobAllocs` and `NextRollingEval`
- What: 6 nodes, `max_parallel = 1`, `stagger = 30s`. The registration and 3 node events update 4 allocations at once instead of 1, and leave 4 chains of follow-up evaluations, each of which updates one more every 30 s.
- Likely: any node event during the update of a system job; more nodes, more events.
- Documentation: `update.md`: "waiting `stagger` duration before the next set of updates".
- Test: `TestSystemSched_StaggerBetweenEvaluations`
- Fix: take off the limit what this version replaced within the last `stagger`, and make a follow-up only when none is pending. Price: some more work per evaluation, no new state.

### SR6-009 [high] `alloc stop` leaves the node without its system allocation

- Where: `diffSystemAllocsForNode` (a migrating allocation counts as existing), `N/node_endpoint.go` `UpdateAlloc` (no evaluation for a completed one)
- What: the allocation is stopped, its client reports the end, and nothing replaces it within 10 s. Nothing is queued and no evaluation waits. The service job is replaced.
- Documentation: `commands/alloc/stop.md`: "When the allocation has been shut down, it is rescheduled."
- Test: `TestSystemJob_StoppedAllocIsReplaced/system`
- Fix: place the replacement in the same evaluation when the node is ready and does not drain. Price: old and new overlap until the old one has ended, as for service jobs.

### SR6-001 [medium] `job plan` shows 18446744073709551614 creates

- Where: `computePlacements`, `S/scheduler_system.go:560`
- What: 3 nodes run the job, the new constraint leaves 1. `Place` is 0 and is lowered twice, below zero.
- Likely: any narrower constraint on a system job. Only the display is wrong.
- Test: `TestSystemSched_PlanCountsFilteredUpdates`
- Fix: for a filtered update lower `DestructiveUpdate` and raise `Stop`; for a new placement lower `Place`.

### SR6-004 [medium] A new job name replaces all system allocations at once

- Where: `materializeSystemTaskGroups`, names from `job.Name`
- What: same ID, other `name`, 5 nodes, `max_parallel = 1`: 5 stopped in one evaluation.
- Documentation: the rate of `max_parallel` in `update.md`.
- Test: `TestSystemSched_RenamedJobKeepsRate`
- Fix: compare by group and index, not by the whole name. Price: a renamed job keeps old allocation names until they are replaced.

### SR6-005 [medium] An allocation that reconnects on an ineligible node is stopped and not replaced

- Where: `diffSystemAllocsForNode`, the reconnect case comes before the check for ineligible nodes
- What: disconnected, new version registered, node made ineligible, node back: 0 live, 1 queued, no evaluation waits. Without the disconnect the old version runs on.
- Test: `TestSystemSched_ReconnectOnIneligibleNode/reconnected`
- Fix: on such a node only record the reconnect, without the update.

### SR6-007 [medium] A node that changes its pool gets no evaluation

- Where: `shouldCreateNodeEval`, `N/node_endpoint.go:316`
- What: the agent restarts with another `node_pool` before its heartbeat is missed, so its status stays ready. The system job of the new pool is not placed, that of the old pool runs on. An evaluation of the job by hand places it.
- Documentation: `schedulers.md`: "system jobs run on all nodes of the pool used by the job".
- Test: `TestSystemJob_NodeCanRunItLater/node_pool`, `TestSystemJob_NodeLeavesPool`
- Fix: compare `NodePool`. One line.

### SR6-008 [medium] A system job does not wait for CSI volumes and network policies

- Where: `refusedForNow`, `S/scheduler_system.go`; `shouldCreateNodeEval`
- What: the volume is registered, the node plugin gets healthy, or a required policy is deleted after the job was registered: not placed within 10 s. An evaluation by hand places it. A service job is woken in all three cases.
- Likely: a system job with a volume registered soon after the CSI plugin itself.
- Test: `TestSystemJob_NodeCanRunItLater`, three cases
- Fix: count these reasons in `refusedForNow`, and compare the CSI plugins in `shouldCreateNodeEval`. Price: such a node then shows as a failed placement, and `job run` ends with exit code 2; `schedulers.md` needs the addition.

### SR6-011 [medium] Changes that a running task never takes are updated in place

- Where: `tasksUpdated`, `S/util.go:285`
- What: `lifecycle`, `leader`, `restart`, `kill_timeout`, `kill_signal`, `logs.max_files`, `logs.max_file_size`. The job shows the new version, the task keeps the old values.
  - `lifecycle` also breaks the arithmetic: two main tasks of 500 MHz, one becomes `poststop`. The allocation then counts 500 instead of 1000, so other work can be placed on CPU that is in use.
  - Shown on the client: `restart` stays 0 instead of 5 attempts, `kill_timeout` 1 s instead of 20 s. `RestartTracker.SetPolicy` exists and is never called.
  - `leader`, `kill_signal` and the log sizes: client only read.
- Test: `TestTasksUpdated_LifecycleKeepsResources`, `TestTaskRunner_UpdateInPlace`, `TestTasksUpdated_EveryField`
- Fix: `lifecycle` and `leader` destructive; `restart`, `kill_timeout` and `kill_signal` taken over by an update hook of the client; the log sizes either way. Price: a changed `lifecycle` restarts the tasks.

### SR6-013 [medium] `job plan` marks tasks with the wrong kind of update

- Where: `annotateTask`, `S/annotate.go:155`; `Task.Diff`
- What: 34 paths differ from what the scheduler does.
  - Says in place, but restarts: `volume_mount`, `csi_plugin`, `restart.render_templates`. This is the harmful direction.
  - Says create/destroy, but is in place: `affinity`, `leader`, `kill_signal`, `shutdown_delay`, secret access, and fields the user does not set.
- Test: `TestAnnotate_AgreesWithTasksUpdated`
- Fix: let `tasksUpdated` decide per task and use its answer; add the missing objects to `Task.Diff`.

### SR6-014 [medium] The `update` block of a group is ignored for system jobs

- Where: `S/scheduler_system.go`, only `job.Update` is read
- What: group with `max_parallel = 3`, `stagger = 10s`: 1 is updated, not 3. Validation accepts the block. No warning was found by reading.
- Documentation: `update.md` names `job -> group -> update` as a place, and says that both fields are enforced for system jobs.
- Test: `TestSystemSched_UpdateBlockOfGroup`
- Fix: a limit per group, or a warning at registration and a sentence in the documentation. The second is cheap.

### SR6-015 [medium] A sysbatch job does not run on a node that joins

- Where: `nodeEvals`, `N/node_endpoint.go:2033`, looks up only `system` jobs
- What: the new node gets nothing within 5 s. By reading, any later evaluation of the job would place it there, so it depends on chance.
- Documentation: "run to completion on all clients that meet the job's constraints", "similarly to the `system` scheduler". Not explicit for new nodes: **a question for the maintainer.**
- Test: `TestSysBatchJob_NewNode`
- Fix: also look up `sysbatch` jobs that are not stopped, or document that new nodes are left out. Price of the first: old one-off jobs run on each new node.

### SR6-006 [low] An ended sysbatch allocation on an ineligible node is queued for ever

- Where: `diffSystemAllocsForNode`, the terminal case does not look at the node
- What: the node still runs another group of the job. A new version: 1 queued, no evaluation waits. By reading it also uses a place of `max_parallel`.
- Test: `TestSysBatchSched_EndedOnIneligibleNode`
- Fix: check the node before the terminal case.

### SR6-010 [low] The sticky disk of an old version is looked for outside its datacenters

- Where: `findPreferredNode`, `S/generic_sched.go:1261`, checks `s.job` (lead 40)
- What: version 0 allows dc1, version 1 dc1 and dc2 and waits for its canary. The node of version 0 moved to dc2. The replacement, of version 0, is placed in dc2.
- Test: `TestGenericSched_StickyDiskOfOldVersion`
- Fix: hand over the job that is placed.

### SR6-012 [low] Lost system allocations are not in the annotations

- Where: `desiredUpdates`, `S/util.go:859`
- What: a node is down, one allocation is stopped, `job plan` shows no stop. By reading, disconnecting ones are missing too, and updates held back by `max_parallel` are all shown.
- Test: `TestSystemSched_PlanCountsLost`
- Fix: count `lost` as `Stop`.

### SR6-016 [low] Restarts without need

- Where: `tasksUpdated`
- What: `ephemeral_disk.sticky`, `ephemeral_disk.migrate` and the `affinity` of a device restart the tasks. They matter only for the next placement or the next allocation.
- Test: `TestTasksUpdated_NoNeedlessRestart`
- Fix: compare only the size of the disk, and devices without their affinities.

**Note, no finding:** `connectServiceUpdated` starts from the services of the new version, so a removed `connect` block alone is not noticed there. With a sidecar the number of tasks changes. For `native` no effect was looked for.

## 7. For later stages

- The generic scheduler accounts for every placement: placed + failed = asked, and queued = failed.
- `job plan` and the run give the same plan for the same state.
- The queued count of a system job may be above 0 without a blocked evaluation (005, 006).
- `max_parallel` of a system job is no limit per time (003). Do not build on it.

## 8. Not checked

- Deployments and canaries in the random test of the generic scheduler; `reconcile_random_test.go` has them.
- Random runs with devices, cores, ports, CSI, quota, `separate` and `colocate`.
- Conflicts between plans, attempts and progress: read only.
- `stop_after_client_disconnect` of system jobs, clocks that differ, clusters of real size, the lab.
- The proposed fixes were not tried.

## 9. Review of the fixes (fix/sr6-updates, 7cc394ac9..8d29eac26)

Read before the report of the author, on 8d29eac26, tests on the local branch `review/sr6b` (one commit). New findings are SR6-017 to SR6-022. All were there before the branch. The tests of findings are skipped without `NORCA_REVIEW_RED=1`; `TestClient_UpdateInPlace_AfterReconnect`, the tests of the client below and `TestJobEndpoint_Plan_Random` run always.

### Verdicts

| Commit | Verdict |
|---|---|
| 7215aee87, 127db464f (tests) | ready |
| d905f8139, e6e92c013 (numbers of system jobs) | ready; the example of a rolling update in `plan.md` has to change with it, see below |
| c03b25213 (`stop_after_client_disconnect`) | ready; its own hook holds no lock while it waits. The hook beside it can hang, SR6-018 |
| 6a30f9e02 (restart, kill, log sizes) | ready |
| 54ee52c38 (sticky, migrate, device affinity) | ready |
| 04a16ff7c (`job plan` and disconnected clients) | ready |
| 95f44d9b8 (marks) | ready; one case is left, SR6-019 |
| 8d29eac26 (kind of a task) | ready |

### What was tried

- **Running tasks, real task runners, race detector** (`client/allocrunner/taskrunner/sr6b_test.go`, `client/allocrunner/sr6b_test.go`): no race, no hang, no hook error.
  - The task fails every 3 ms while updates with new restart, kill and log values and restarts by a user come for 5 s, 8 runs: the last policy decides.
  - 200 updates during a kill, 30 kills at different moments: the task ends and is not started again.
  - 50 updates after a prestart, a poststart and another task have ended: they stay dead, no new events, the main task runs on.
  - A task that waits for its next attempt keeps the delay it started with, and is judged by the new policy at the next failure. With `mode = "delay"` that can be up to one old interval. This agrees with the text proposed for `restart.md`.
- **Restart of the agent:** the tests of the branch. By reading: the client stores the updated allocation before it hands it to the runner.
- **Client away during the change** (`TestClient_UpdateInPlace_AfterReconnect`, server and client): the reconnect itself brings only indexes, the evaluation after it brings the job. The task has the new `kill_timeout`, for a service and for a system job.
- **`Job.Plan` against the run** (`TestJobEndpoint_Plan_Random`): 2500 random states, two changes each, service and system jobs, clients that are ready, down or disconnected. Of 5000 plans about 4690 had no failed placement and were compared in all numbers. Creates, stops and updates in place agree except in 3 to 4 cases a run, which are SR6-020. No task marked `in-place` was replaced, also not in the next 6 evaluations of a rolling update. (Some system jobs lose allocations with this mark, SR6-019.)
- **Classification.** Traced in the client code: `metrics` (read from the allocation at each sample), `max_client_disconnect`, `secret_access`, `scaling`, `count` (not used by the client), `update` and `migrate` (the health hook takes the new allocation), `shutdown_delay`, `dispatch_payload`, `service` blocks. **One entry is wrong:** `.Services[].Connect.SidecarService.Proxy`, SR6-017.
- **Stored jobs:** `TestTasksUpdated_StoredJob` was read and run. The newly compared fields existed before, so nothing restarts without a change. An older client ignores the new values until its task starts again; the user sees the new version and no hint, as before the fix.

### Held back by `max_parallel` is `ignore`

It agrees with the service jobs, and `job plan` still ends with exit code 1. It does **not** agree with `commands/job/plan.md`: the example "Update an existing job such that it would cause a rolling update" shows `3 create/destroy update` together with `Rolling update, next evaluation will be in 10s`. The page explains `ignore` nowhere. The decision is fine when the text of the author goes into the page at the same time.

### SR6-018 [high] The client hangs when it adds an allocation while another one is due

- Where: `addAlloc`, `client/client.go`, holds `allocLock` and calls `heartbeatStop.allocHook`, which waits for `watch`. `watch` can be in `stopDue`, which asks `getAllocRunner` for the same lock.
- What: both wait for ever. The client starts no allocations any more, and everything that needs the lock hangs.
- When: allocations with `stop_after_client_disconnect` are added while the interval of another one is over, so around the end of a disconnection. Rare: the check has to fall into one `addAlloc`. The test uses an interval of 3 ms and hangs at the 8th allocation; how often it happens with real intervals was not measured.
- Test: `TestHeartbeatStop_AddWhileDue`
- The same send without `shutdownCh` is "New" 4 of the author. By reading it also blocks `Shutdown`, whose last step takes the lock.
- Fix: call `allocHook` after the lock is released, and give it the `select` with `shutdownCh` that `updateHook` has. Price: a few lines.

### SR6-017 [medium] A task keeps the old address of a Connect upstream

- Where: `connectSidecarServiceUpdated`, `S/util.go`: a change of `proxy` is in place
- What: `local_bind_port` 8080 becomes 9090. The variable `NORCA_UPSTREAM_ADDR_<name>` of the group is 127.0.0.1:9090 now, the running task was started with 8080. By reading, the proxy gets its new listener from Consul, so the task calls a port where nothing listens. An added upstream has no variable in the task.
- Documentation: `upstreams.md` and `environment.md` tell the user to find the upstream by this variable.
- Test: `TestTasksUpdated_UpstreamVariables`. No run with Consul and Envoy.
- Fix: compare the name and `local_bind_port` of the upstreams. Price: such a change restarts the tasks of the group, also when they do not use the variables.

### SR6-019 [low] The mark says in-place where a system job loses its allocation

- Where: `groupRestarts`, `S/annotate.go`
- What: a new constraint of a system job excludes one of three nodes. The numbers say `1 destroy, 2 in-place update`, the task is marked `forces in-place update`. For a service job the same change is marked `forces create/destroy update`.
- Test: `TestJobEndpoint_Plan_SystemConstraintMark`
- Fix: let the plan say that an update was filtered, and mark by it. `Stop` alone is not enough, it also counts lost allocations. Price: one more value in the annotations.

### SR6-020 [low] Two plans of the same system job can differ

- Where: `diffSystemAllocs` takes the ready nodes in the shuffled order it gets
- What: with `max_parallel = 1` and a new constraint, the first node is one that fits or one that does not: `1 create/destroy update` or `1 destroy`. 9 of 5000 random cases, also between `job plan` and the run.
- Test: `TestJobEndpoint_Plan_Random` reports it (with `NORCA_REVIEW_RED=1` as an error, else only in the log)
- Fix: sort the nodes for the updates. Price: a rolling update then always starts with the same nodes.

### SR6-021 [low] A change of the first of two `device` blocks of a name is not seen

- "New" 3 of the author, proven: `count` 1 to 2 restarts nothing.
- Where: `ResourceDevices.Equal`, `norca/structs/structs.go`
- Test: `TestTasksUpdated_TwoDevicesOfAName`
- Fix: compare by position. Price: another order of the blocks restarts the task.

### SR6-022 [low] A log file is rotated before it is full

- "New" 1 of the author, proven: lines of 100 bytes in writes of 32 kB, files of 1 MiB end at 992000 bytes (5 % early).
- Where: `FileRotator.Write`, `currentWr += int64(n)`
- Test: `TestFileRotator_LinesFillTheFile`
- Fix: add `nw`.

### The other "New" points

- 2, logmon and one closed output: the pipe is closed and opened again, as the author says, but in 8 runs with a writer at full speed no line was lost and no write failed (`TestLogmon_StartAgain_OneOutputClosed`). No finding; a write just between the two stays possible.
- 4: real, part of SR6-018.
- 5, `Task.Copy` shares `RestartPolicy`: true, no writer in the client was found. A trap, no finding.
- 6, `TestClient_ReconnectAllocs`: **only the test.** It writes to the state at an index above that of raft, so a later plan gets a lower or the same index. The same mistake in a test of this review gave a client that never saw the update; with proper indexes it is right.
- 7, `NewHarnessWithState`: only tests. By reading, the harness in `norca/fsm.go` (queued counts of the job summaries) has the same setting, so disconnected allocations count as lost there. Not tested.

### Runs

On the head, Linux container, 3 vCPU, all green:
- `./scheduler/...` whole
- `./client/`, `./client/allocrunner/...`, `./client/logmon/...` whole, with -race, no data race
- `./norca/structs/` whole, `./norca/` with `Job|Plan|Gate`
- lint of the new tests in `./scheduler/ ./norca/ ./client/logmon/...`: 0 issues

At 7cc394ac9 the tests of 017, 018, 021 and 022 are red too. For 019 and 020 this was only read.

### Not checked

- Consul with Envoy, drivers other than the mock driver, Windows, the lab.
- An agent that is replaced by a newer program while its log process runs on.
- Canaries, preemption, batch and sysbatch in `TestJobEndpoint_Plan_Random`.
- The proposed fixes were not tried.

## 10. Review of the fixes (fix/sr6-system, 7cc394ac9..08b9d0e86)

Read: the whole diff, before the author's report. Tests of this review: branch `review/sr6c` (local). Judged as a whole, not commit by commit.

### Verdict

| Findings | State |
|---|---|
| SR6-003, 004, 005, 006, 007, 008, 009, 010, 014 | ready |
| SR6-002 (f45ea83c8, no room) | works; one case is stuck for ever: SR6-023 |
| SR6-015 (050c17a72, finished) | works as decided; one side effect to decide: SR6-024 |

Neither finding loses an allocation. The branch can be merged when 023 and 024 are fixed or accepted. Together with fix/sr6-updates there is also a red test, see "The merge".

### SR6-023 [medium] A new version with a `separate` rule against its own job never starts

- New with the branch. Three nodes of one zone run v1. v2 has another CPU value and `separate { selector = its own meta, scope = "${meta.zone}", required = true }`.
- Expected: one v2 runs, two nodes wait. That is what 7cc394ac9 gives. Got: three v1, no v2, after six rounds. Each v2 is refused by the v1 on the other nodes, and each v1 waits for its v2. With and without `max_parallel`.
- Breaks: "The node counts as a failed placement ... for as long as that lasts. The job runs on the other nodes" (concepts/schedulers.md); here it never ends by itself.
- It is visible (3 queued, exit code 2). The way out is to stop the job, or `alloc stop` on the nodes.
- The author lists it under "What got worse". A larger new version under a full quota is held in the same way (by reading), but that is the rule "no room keeps the old one".
- Test: `TestSystemSched_NewVersionAgainstOld`, last case
- Fix: when a `separate` rule refuses an update only because of older allocations of the same job, stop the old one as before the branch. Price: the scheduler has to know which allocations refuse; the tracker has only counts per domain. Or accept it and write it in separate.md.

### SR6-024 [medium] A periodic sysbatch job stops launching when one group fits no node

- New with the branch. `prohibit_overlap = true`, two groups, the second with a constraint that no node meets (such as a group for Windows). The first group ran and ended on its nodes.
- At 7cc394ac9 the child is then dead, and the next launch runs. Now the child stays `pending` with a blocked evaluation, `RunningChildren` is true, and **every later launch is skipped**, also of the group that has nodes. Only a debug line says so.
- Follows from the rule "a group that no node could take: not finished". A `batch` job has a blocked evaluation in that case too (read).
- By reading, without `prohibit_overlap` each launch leaves one more pending child with a blocked evaluation, which is not collected; when such a node joins, all of them run on it.
- Test: `TestPeriodicSysBatch_GroupWithoutNode`
- Fix: a group that no node could take keeps the job unfinished only as long as no other group ran, or not for children of a periodic job. Price: a node for that group that joins later gets nothing from that launch. This is a decision for the maintainer, because it limits the one on 015.

### The four tables, enumerated

`TestSystemSched_Enumerate`: 12 states of an allocation (none, running, pending, complete, failed, stop asked, stopped, lost, unknown, expired, back, marked) x version x 8 states of the node (ready, no room, constraint, ineligible, draining, down, disconnected, other pool) x no, destructive or in-place change x system or sysbatch x with and without `max_parallel` 1 for the destructive change. Count 1 on two nodes, count 2 on one node.

- **All 249264 cases pass**: the end is what the tables say, no update is stopped without a new one, at most one update per round, never two waiting evaluations, no endless rounds, and a last evaluation changes nothing. No state is missing in the tables.
- The test bites: with the withdrawal of a stop taken out it fails at once.
- Not in it: count 2 on two nodes, several groups (they are in the author's random test), volumes, devices.

### The other questions

- **No room, for ever or blocking rounds?** The same static port, two groups that swap ports, a full node and a full quota with a new version of the same size: all updated. When another job makes room, the new version starts (server test). Of the swap with `max_parallel` 1, 7cc394ac9 updated only a part.
- **Rounds:** each update ended, also with count 2 and down nodes. By reading: after a change of the leader the wait starts again, so a round comes at most one stagger later; a clock that jumps delays by at most two staggers.
- **alloc stop:** on a draining or ineligible node nothing new starts (enumerated). The disruption budget does not apply: the block is refused for all but service jobs.
- **Rigger hook:** none that passed before is a timeout now. The hook always needed one completed allocation in each group, so a group without a node failed before too. Now it fails after `pack.hook_timeout` (5 minutes) and not at once (read).
- **Kept allocations:** a job that stays unfinished keeps one per node that ever ran it. One new node an hour is 8760 allocations a year for each such job (calculated), and each evaluation reads them all. An ordinary job is finished long before. Those of nodes that are gone could be collected, as nothing asks for them again.
- **Lost, drained or stopped sysbatch allocations are not repeated:** documented for lost ones ("not run again while the job is unchanged", operations/backup-restore.md) and for stopped ones ("explicitly stopped by an operator", concepts/schedulers.md). **Open for the maintainer: the drain.** "Run to completion on all clients" speaks for a repeat once the node is eligible again; no sentence settles it. The branch did not change this.

### The slower round on 5000 nodes

All of it is in `computePlacements`. `updateLimits.wait` sorts the places in use once for **each** update that is held back (4990 times), about 4 ms of the 10. Asking once per group after the loop takes 233500 allocations of memory down to 193600 (before the branch: 173600), and by the profile saves that part; the times themselves were too noisy to show it (patched 53, 53 ms; before the branch 41 to 50; branch 47 to 54). The rest is the work list per node and `SetNodes` for nodes on which every update is held back. Worth the first change, no reason to hold the branch.

### The merge with fix/sr6-updates

Tried in a scratch tree with aad0d8bba, the head of that branch now (7 commits after the reviewed 8d29eac26; **those were not reviewed**). The author's notes are right and enough for the code. Resolved so: this branch's side in `scheduler_system.go`, plus the two changes of the notes.

- `TestGenericSched_RandomCounts` 600 seeds and `TestSystemSched_Random` 1500 seeds pass, with the checks of the annotations on.
- Two of those checks (stop, in-place) had to be widened to a range, for three cases: an update without room is counted as destructive but stops nothing; one whose old allocation was stopped before is a create; one that is held back and whose client is back gets only its status and is counted as ignored.
- `./scheduler/...` passes but for `TestSystemSched_RollingUpdateNodes`. **It is red on aad0d8bba alone too**, three of three runs: since 7b3bc32a3 the first try after a registration takes the nodes by their ID, and the test expects other nodes for another evaluation with that trigger. The test has to use another trigger.
- `./norca/` with `Job|Plan|Gate|SysBatch|System|CoreSched|NodeEvals`, with the random test of `job plan` of section 9: green.
- The comment of `desiredUpdates` still names `evictAndPlace`, which is gone.
- The two resolved files: `sr6\out\merged_scheduler_system.go` and `merged_sr6_system_random_test.go`. The scratch trees are removed.

### Runs

On 08b9d0e86 with the tests of this review, Linux container, 4 vCPU, all green:
- `./scheduler/...` whole with -race, no data race; `./norca/state/` and `./norca/structs/` whole
- `./norca/` with `Job|Plan|SysBatch|System|CoreSched|Node|Blocked|Periodic`
- `TestSystemSched_Random`, 3000 seeds from 500000
- lint of `./scheduler/ ./norca/` against 7cc394ac9: 0 issues

023 and 024 are skipped without `NORCA_REVIEW_RED=1`. At 7cc394ac9 both tests pass.

### Not checked

- The commits of fix/sr6-updates after 8d29eac26, beyond the runs above.
- A real change of the leader during a round, real clocks that jump, the lab.
- Max volumes, single-node CSI writers, reserved cores and devices between an old and a new version.
- The cost of the kept allocations was calculated, not measured. The proposed fixes of 023 and 024 were not tried.

## 11. Review of round 2 (fix/sr6-updates, 8d29eac26..da5f0c372)

Read: all 13 diffs, before "Round 2" of fix6b.md. Tests of this review: branch `review/sr6d` (local).

### Verdict

**Ready: 12 of 13 commits. One has to change: 456a5b04e (reconcile summaries), SR6-025.** SR6-017 to 022 are fixed.

| Commit | What was tried |
|---|---|
| cad4f62c2 (018, the hang) | Ready. A loop that adds, updates and removes 120 allocations with intervals of 2 to 6 ms while others are due, and the same with a shutdown in the middle: no hang, no data race (8 runs with -race), and every allocation that is due is stopped. By reading: adds and updates come from one goroutine, so no update can overtake the registration; `Destroy` does not wait for the tasks, so the loop is not held up; an allocation whose time ran out before the watcher knows it is stopped at the next check, at most 5 s later. |
| 653759195 (017) | Ready. No restart: unchanged, another order, optional fields filled or left out, an empty `proxy` for none. Restart: name, port, one more or less, two ports that change places. An API client that leaves the port out was no valid job before either (read). |
| 1c7d52b41 (021), 81c14e0d9, aad0d8bba (019) | Ready (read, and the tests of the author). |
| e56fe6d34 (022) | Ready. 1500 seeds, files of 1 to 200 bytes or around 32 kB, lines that end on and across the border: nothing lost, no file above its size, no line cut that fits into a file. |
| 7b3bc32a3 (020) | Ready. Three of six nodes, first in the order, are down, ineligible, draining, full or refused by a new constraint: the other three are updated in every case, `max_parallel` 1, also when each round is a registration. On the branch alone the old allocation on a full node is still stopped (SR6-002, of the other branch). |
| 456a5b04e | **Change**, SR6-025. |
| The other six | Ready (tests and lint). |

### SR6-025 [medium] Two servers store different numbers from one log entry

- New with 456a5b04e, for `max_client_disconnect`. The "New" 4 of the author, proven and worse than written there: this case is not older than the branch.
- Two servers with the same state apply the same `ReconcileJobSummaries` entry 3 s apart, and `max_client_disconnect` (2 s) ends between: one stores 0 queued, the other 1. At 8d29eac26 both store the same number (a wrong one). It needs no wrong clock: a slow follower is enough, and **a server that restarts reads the entry again** much later.
- The answer "all servers are new enough" makes the scheduler compare the time since the disconnection with `time.Now()`.
- Effect: `job status`, metrics and the autoscaler depend on the server that answers, until the next evaluation of the job. Placement is not touched.
- The same test with a reschedule delay (2 s) stores the same number on both.
- Test: `TestFSM_ReconcileSummaries_TwoServers`
- Fix: the leader works out the numbers in the RPC and writes them into the log entry. Price: a new field in the request, and jobs that change in between must be left out by their index. Smaller: count an unknown allocation as not queued without asking for the time. Price: one whose time is over is counted only after its evaluation, which comes by itself.

### SR6-026 [low] A reconnecting client keeps the old `stop_after_client_disconnect`

- Older than the branch (red at 8d29eac26 too).
- The job changes from 1 h to 1 min while the client is away, and the allocation is updated by the message with which it reconnects. `updateAlloc` returns after `Reconnect`, before `updateHook`: the client watches with 1 h until the next update.
- Breaks the text for update.md in fix6b.md: `stop_after_client_disconnect` is taken over by the running tasks.
- Test: `TestHeartbeatStop_UpdateByReconnect`
- Fix: call `updateHook` in that branch too. No price seen.

### SR6-027 [low] A client that starts again forgets an allocation that is due

- The "New" 5 of the author, proven; older than the branch. `restoreState` calls `stopAlloc` before the runner is in the list, so it finds none, logs an error and goes on without the runner. The client then has no runner for the restored task.
- Low, because the last contact is set to the start of the client: the interval has to be shorter than the restore. It does not cover SR5-119, which is about what the servers do with such an allocation; both touch the same feature, so the worker of the reconciler should know of it.
- Test: `TestClient_RestoreDueAlloc` (interval 1 ns)
- Fix: destroy the runner at hand (`ar.Destroy()`), and keep it in the list so that it runs to its end and reports. Not tried.

### The author's five "New" points

| Point | Real? | Severity |
|---|---|---|
| 1, logmon opens the open pipe again | yes, no line lost in 38 runs | none so far |
| 2, `Task.Copy` shares `RestartPolicy` | yes, no writer found | trap only |
| 3, `NewHarnessWithState` says the servers are old | yes, tests only | none |
| 4, the clock in reconcile summaries | yes | medium, SR6-025 |
| 5, `restoreState` | yes | low, SR6-027 |

One more, by reading: a line with its end that is longer than a whole log file makes `FileRotator.Write` open new files for ever. It cannot happen now, as a file has at least 1 MB and a write from the pipe is far smaller. The limit was not changed by the branch.

### The merge of both branches

da5f0c372 with 08b9d0e86 (without the commits for 023 and 024) and the five files of `fix6b\merged`, in a scratch tree, removed since. `scheduler_system.go` there is the same as the one of section 10. All green:
- `TestSystemSched_Random` and `TestGenericSched_RandomCounts`, 3000 new seeds each (from 900000), with the author's exact check of the numbers
- `./scheduler/...` whole, with every 11th case of the enumeration of section 10 and the test of the order of the nodes
- `./norca/` with `Endpoint_Plan|FSM_|SysBatch|System|CoreSched`

### Runs

On da5f0c372 with the tests of this review, Linux container, 4 vCPU, all green:
- `./client/` with `HeartbeatStop|Reconnect`, 8 times, and `./client/logmon/...`, twice, with -race: no data race
- `./scheduler/...` and `./norca/structs/` whole; `./norca/` with `Job|Plan|FSM|System|Reconcile|Summar`
- lint of `./scheduler/ ./norca/`: 0 issues. The client packages could not be type-checked on this machine, so their lint says nothing.

025, 026 and 027 are skipped without `NORCA_REVIEW_RED=1`. Not checked: the whole client package (the author ran it), Consul with Envoy, a real disconnection, Windows, the lab. The proposed fixes were not tried.

## 12. Final review of "system and sysbatch" (fix/sr6-system 08b9d0e86..70176d760)

Tests on the local branch review/sr6e. Base = 08b9d0e86, main = c9ef5864d.

**(1) The tables of fix6a.md hold, except one line.** All 249264 combinations of `TestSystemSched_Enumerate` pass, and the red tests of 023 and 024. 3000 new seeds (770000 on) of `TestSystemSched_Random` and of `TestGenericSched_RandomCounts` pass; only the known 001 and 012 of the other branch are met. The enumeration has one group on one or two nodes, so it does not see the finding below.

**SR6-028, medium to high, regression of 1ecc9cee6: goes back.** Table 1 says "stopped within the round; the new one is placed in the same plan, or waits for more of them". `withoutOlder` counts the updates that `max_parallel` holds back as gone, also those of **another group**. When the new version of group a fits only beside the new version of group b, and the limit of b is used, a is stopped and has to wait until the turn of b comes to that node. Its own places get free after each stagger, so more and more of a is stopped. Without the stop nothing would be lost: when both have a free place, `placeTogether` changes both in one plan.

`TestSystemSched_FewestDuringUpdate`, ten nodes of 3900 MHz, a 1500 to 2500, b 1500 to 1000. The fewest live allocations of a during the update:

| Case | base | 70176d760 | main |
| --- | --- | --- | --- |
| one update block, max_parallel 1, a and b on all nodes | 10 | 10 | 6 |
| the same, a on five nodes only | 5 | **3** | 4 |
| a max_parallel 2, b 1 | 10 | **5** | 10 (ignores the blocks of groups, all at once) |
| a max_parallel 5, b 1 | 10 | **2** | 10 (the same) |
| a without a limit, b 1 | 10 | **1** | 10 (the same) |

Each case is one run; which nodes come first is random. The second row is an ordinary job with one update block. In all cases the update ends complete, on the base too and in as many rounds. With a stagger of 30 s and 100 nodes, a would be away on most nodes for up to 50 minutes (calculated).
Proposed form: an update that is held back counts as gone only for allocations of its **own group**. Price: the question is asked for each group instead of once for the job, and one sentence in table 1. The rule for a zone, a quota and count 2 stays, since they are within one group. A rule or quota shared by several groups then waits until both groups have a free place.

**(2) Compared with main:** nothing else got worse beyond what fix6a.md lists.

**(3)** Yes to the first part. Beside 028 there is one more case, which is older: groups a and b each fit alone without the older ones, but not both (1500 + 1500 to 2500 + 2500). Both are stopped, one is placed, the other waits for good. On ten nodes 20 become 10, on main too; the base kept 20. Not a regression against main: open list. The number of stops never went above `max_parallel` for a group within a stagger; the limit is not one for a zone, so with max_parallel 3 a zone of three can be stopped in one round. That is the documented meaning.

**(4)** No work that waits lost its evaluation. The random test had one more check for this run: after each evaluation, stored in the order of the servers, a blocked evaluation exists exactly when something is queued; 3000 seeds. By reading: `BlockedEval` is empty only when `addBlocked` was not called, that is when no node refused for want of room; an evaluation that failed is not complete and cancels nothing; a second try of a plan sets the field again.

**Influences.** Came: `BlockedEval` is now read by the state store and the state machine (one function, `NothingBlocked`), and the limits of one group act on another one (028). Went: `selection.waits()` no longer reads metrics that change later.

**Checks of section 12:** scheduler package (one failure, my own test of 028 before it was gated), `norca/state`, `norca/structs`, server tests of system, sysbatch, blocked evaluations and collection: pass. golangci-lint from 08b9d0e86: 0 issues. No -race run in this round (the author has one).

## 13. Final review of "updates and job plan" (fix/sr6-updates da5f0c372..20459adce)

Tests on the local branch review/sr6f (norca/norca/sr6f_test.go). **No finding.**

**(1) One log entry gives one state on every server: holds.** The state machine reads only the entry and its own tables; the clock, the random choices and the scheduler are on the leader.

| Case | Result |
| --- | --- |
| applied later, when timeouts have ended | same tables, 1000 random regions |
| entry from before, with the fields of the call | decoded; each job keeps its queued number, the rest is counted (`EntryWithoutNumbers`) |
| job or summary changes between counting and storing | the indexes differ, the job keeps the number it has then |
| leader changes in between | the entry of the old leader is refused by raft, the call returns the error as before; two entries counted from one state: the second changes no number that came since (`TwoLeaders`) |
| new leader whose state is behind | its indexes are older, so its numbers are dropped (by reading) |
| the count itself | writes nothing into the state (`ReadsOnly`) |
| call to a follower, no token, token without management, unknown region, right token | leader, denied, denied, not served, both servers have the number (`ForwardAndACL`) |

A job that the scheduler cannot count makes the call fail before anything is written; before, the summaries were rewritten first.

**(2) Nothing worse than c9ef5864d found.** ce8c78585 and d7c5cff60: my tests of 025 to 027 pass. The runner of an allocation that is due stays in the list until `Run`, which is started right after the restore, so its destroy ends.

**(3) The codec is what `go generate` makes:** `generate.sh` and `go generate ./client/structs/` in the container with codecgen v1.1.5 give the same sha256 for both files.

**Checks:** client, log rotation, state, structs and scheduler tests of the changed parts pass (with the open findings switched on only SR6-005 is red, which the other branch fixes); server tests pass; golangci-lint from da5f0c372: 0 issues. No -race run.

## 14. Last look at the system jobs (fix/sr6-system 70176d760..1c38794bc)

Tests on the local branch review/sr6g (scheduler/sr6g_test.go, norca/sr6g_test.go). **No finding, no wrong sum.** The later change of the rules (system jobs refuse `separate` and `colocate`, sysbatch jobs take them without effect) is not in these commits.

**(1) The sentence holds.** `TestSystemSched_RandomGroupsKeepOld`: 1500 updates of jobs with 1 to 3 groups, count 1 or 2, on 1 to 4 nodes, with sizes that fit alone, together, or only new beside new, static ports that are exchanged, a new constraint, and a limit for each group. No allocation is stopped without its new one in the same plan or a constraint against the node, no round stops more than `max_parallel` of a group, all rounds end. 1214 updates end complete, 286 wait.
The same 600 updates on three versions:

| Compared with | Result |
| --- | --- |
| 08b9d0e86 | the same numbers for each seed, except one (320) that gives 10 or 11 updated on both, by the order of the nodes |
| c9ef5864d | never fewer live allocations, on the way or at the end; in 104 updates more. Those are the ones that wait: main stops all the old ones and loses some for good |

`TestSystemSched_FewestDuringUpdate` (SR6-028) is green: 10 of 10 (5 of 5) stay in each case. SR6-028 is closed.

**(2) Ways in, system jobs.** Register, plan, validate and revert refuse `separate`. All others end in `Job.Register`: restore from a backup, releases and operator modules (by reading). The mutators run before the check, so a default or a webhook cannot add a rule after it. A system job cannot be scaled, dispatched or periodic, and automatic revert is for service jobs only. Only a state or log that has such a job already goes past it. That one is harmless: a server evaluated, registered without the rule and stopped it, with `separate` and with `colocate`, and no evaluation failed; an update keeps the old allocations.

**(3) The sum of the quota is right.** Scratch tree in which the old full count ran beside the kept sum after every append, withdraw, rewind and preemption, at every question of the scheduler, before the plan is submitted, and in the plan applier, and stopped the program at a difference. Jobs without a quota kept a sum over all namespaces too, so every plan was compared. Whole scheduler package with 1200 new seeds of each random test, the simulation tests, and the server tests of quota, plan applier, drain, preemption, rebalancer, system and sysbatch: no difference. A plan that is applied in part gets a new count of the part (`committed`); nothing else in the code writes the lists of a plan after a sum is kept. In structs only `TestQuotaPlanDelta` failed there, as it counts the lookups, which the comparison adds to.

**(4) Nothing is left of the exception.** Against 08b9d0e86 the scheduler differs only by 024, the wait counted once, `job plan`, and the used-up quota on a node that a constraint leaves out.

**(5) CSI volumes held by the older version** (`TestSystemSched_NewVersionWithVolumes`, 3 nodes, claims in the state):

| Claims | Now | main |
| --- | --- | --- |
| of the job itself: many writers, many readers, one writer, one reader, single writer of many nodes | 3 replaced | the same |
| of the job, single-node-multi-writer (one allocation) | 1 replaced, 2 wait | 1 replaced, the 2 others not queued |
| one volume per node allowed, the same or another volume in the new version | 3 replaced | 3 stopped, none placed |
| of another job, or of a collected allocation | 3 old ones stay, 3 queued, an evaluation waits | 3 stopped, none placed |

So the claims of the own older version are never in the way of an update: "the claims of a CSI volume" in the known limits of fix6a.md is stricter than what happens in these cases.

**Checks:** all 249264 combinations of `TestSystemSched_Enumerate` pass; my scheduler tests also with -race; golangci-lint from 70176d760: 0 issues.

## 15. The blocks without effect and the CSI claims (fix/sr6-system 1c38794bc..6400dacd8)

Tests on the local branch review/sr6h (norca/norca/sr6h_*_test.go). No regression. One low finding (SR6-029) and one gap in the tests, both older than this round.

**(1) "No effect" holds in the scheduler, not in node scaling.** `Job.NeighbourRules` decides for colocate and separate in placement, plan applier, preemption, placement simulation and job plan (blocked evaluations follow, as they read the reasons of the failed placement). Affinity and spread are not read by the system stack. A stored system job with a rule is evaluated, runs on 3 of 3 nodes, is registered without the rule and stopped; revert to it is refused. Rules of service jobs that name allocations of these jobs: tests of the author, green; simulation, see (3).

**SR6-029 [low, older than the round: main has the same code] Node scaling follows the affinity and spread of a sysbatch job.** `collectBlocked` (metrics_store_blocked.go) gives `datacenterSpread` and `preferredDatacenters` for each job type, and `preferByJob` narrows the node groups by them. The warning says "no effect in a sysbatch job". Effect: only which of several fitting groups gets the node; work is never left without one. Red: `TestSR6H_NodeScalingWithoutPreferencesOfSysBatch`. Proposal: ask the same owner (`choosesNodes`, exported) there; a few lines. Under CLOSING.md this goes to "Open".

By reading: a sysbatch rule still has two side effects at register: the ACL check of the other namespace, and the warning "refers to nonexistent namespace" beside the new one. After the merge with fix/scheduler-round2 `AsksOf` (nodegroup_no_place.go) also reads the raw rules, only to recognise equal work.

**(2) The warning.** One text at register, plan and validate for plain, periodic and parameterized jobs, none without the blocks; exit codes 0, 1, 0 as without them (tests of the author, green). Periodic launch and dispatch: their answers have no field for warnings (by reading). Releases and operator modules only show or record warnings; nothing in this repository or in norca-deployer was found that makes an error of them (by reading).

**(3) Service and batch plan the same.** 1500 new scenarios of the simulation, written once and run on 1c38794bc and 4da99e712 with the plan applier, compared by all that each evaluation did (stops, placements with node and score, deployments, evaluations). In 109 a system or sysbatch job has a rule, which is what changed. The other 1391 (31403 evaluations, 23879 placements, 541 with rules of service or batch jobs) are identical.

**(4) CSI volumes with one claim, 4 nodes, a real server with its plan applier, claims by the RPC of the client.** The same on c9ef5864d, on 4da99e712 and on the merge with fix/scheduler-round2 (9b59b7141):

| Access mode | system | sysbatch | service, count 4 |
| --- | --- | --- | --- |
| single-node-writer, single-node-reader-only, multi-node-single-writer (write) | 4 placed in one plan, none queued, 1 claim accepted | the same | refused at register: "allows only one ..." |
| multi-node-multi-writer | 4 placed, 4 accepted | the same | the same |

So it is no effect of the harness. The own job is not counted by design (csi_unclaimed.go says so). The check at register looks at `count`, which is 1 for a system job. What the other 3 do in a cluster (by reading csi_hook.go; the client itself did not run): "volume max claims reached" is retried with backoff for up to 24 hours before the tasks start, so they stay pending, and fail then. If the holder ends and its claim is released, one of them goes on. Not fixed, only reported.

**(5) The merge.** With 08b9d0e86 as the base only two files conflict: `scheduler_system.go` (`!sel.waits` as a field, with `countFiltered`), and `simtest/check/check_test.go` (keep the `moved` of round2, drop `twoRules`, `between`, `waitFor`); `scheduler_system.go` also needs the import `strings`. A plain merge has 13 conflicts, as round2 holds the older commits as copies. Whole scheduler package, and server tests of system, sysbatch, blocked evaluations, plan, CSI volumes, state machine and simulation: green (`TestShrink_OfFinding` with 6400dacd8).

**(6) The deleted fixed findings.** Each fix undone at 6400dacd8, scheduler and server tests of rules, preemption, plan applier and simulation:

| Finding | Undone | Red |
| --- | --- | --- |
| SR0-011 | order of the plan in the applier | `TestAllocAffinityChecker_Order` (6 cases, service job), `TestSchedulerSimulation` |
| SR0-014 | keeping the needed neighbour | `TestPreemption_KeepsNeighbour` (3 cases), `..._TwoSteps` (2), service jobs |
| SR0-019 | rules checked for the part that is applied | `TestPlanApply_SeparateRuleOfThePart`, service job |
| SR0-019, second half | `Steps` of that part | **nothing** |

So 011, 014 and 019 are covered without the deleted files. The last row is an older gap: with the four files still valid (06ecadf3b^) nothing turns red either. Without `Steps` a valid part is refused as a whole and planned again. `TestSR6H_ColocateRuleOfThePart` is red without it and green with it; the author can take it over. SR0-011-neighbour.json has a system job without rules, so it does not test 011 itself.

**Checks at 4da99e712 or later:** scheduler, structs, simulation, job restart and the warning commands: green, except `TestShrink_OfFinding`, which 6400dacd8 fixes. golangci-lint from 1c38794bc: 0 issues. No -race run.
