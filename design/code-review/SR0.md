<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR0 Harness and baseline

- **Stage:** SR0 of [scheduler-review-plan.md](../scheduler-review-plan.md). No review of production code: the findings below are what the harness found while it was built
- **Commit reviewed:** 3c5614d77; line numbers are of it. Branch: `review/scheduler`, commits d2187f377, 9907e4311, 2dbe54480, d23cc96ca, 8afcf4a20
- **Reviewer:** Claude Opus 5.6, 2026-12-22, one session
- `T/` is `norca/structs/`, `S/` is `scheduler/`, `N/` is `norca/`, as in the plan

## 1. The harness

`S/simtest` (only tests use it) and `N/scheduler_simulation_test.go`. The package documentation in `S/simtest/doc.go` is the reference; this is the short form.

| Part | What it is |
| --- | --- |
| `Generate`, `Gen` | random nodes, jobs and events from a seed |
| `Runner`, `Sim` | runs the events with the real schedulers, `evaluatePlan` of the plan applier, the real state store and its quota accounting |
| `simtest/check` | the independent checker; it imports `norca/structs` and the standard library only, and a test holds it to that |
| `Shrink` | cuts a failing list of events down |
| `NewState` | a random cluster with allocations that no scheduler placed |
| `props.go` | the properties of single formulas |
| `known.go` | the open findings, each with the condition under which it explains a violation |

### 1.1 Running it

From `norca/`, in the Linux container:

| Command | Does |
| --- | --- |
| `go test ./norca -run TestSchedulerSimulation` | the short run: 910 fixed seeds in three shapes, the open and the fixed findings; **17 to 21 s** with 4 to 6 CPUs |
| `NORCA_SCHED_TIME=4m` | random seeds of each shape for that time |
| `NORCA_SCHED_SEED=n` | the seed n, 20 times. Choose the shape with `-run 'TestSchedulerSimulation$/mixed'` |
| `NORCA_SCHED_ALL=1` | the open findings fail the run too |
| `NORCA_SCHED_RECORD=1` with `TestSchedulerSimulation_OpenFindings` | looks for a seed for a finding without a stored list of events |

A failure prints the seed, a short list of events as JSON and a trace with every plan. The JSON can be stored in `S/simtest/testdata`.

The shapes: `mixed` (all features), `single-group` (one group, no devices, mostly an even spread; P1 is strict there) and `large` (up to 50 nodes, 10 jobs, 200 events).

A seed fixes the events, the IDs, the clock and the random numbers. It does not fix the order in which Go walks a map, so a P1 failure may need several runs of its seed.

### 1.2 The properties

| Rule | In the simulation | Helper for single formulas |
| --- | --- | --- |
| P1 same state, same plan | each evaluation runs three times, plans and scores are compared | `Deterministic` |
| P2 order of the input | - | `OrderFree` |
| P3 sums | quota usage against a recount; an allocation holds what its group asks | `Conserved`, `SumOfParts` |
| P4 finite, in range | every score of every placement | `Finite` |
| P5 no wrap | queued counts not negative | `NoWrap` |
| P6 monotone | - | `Monotone` |
| P7 capacity | CPU, memory, disk, cores, devices, ports of every node | - |
| P8 applier accepts | a plan made on the same state is taken whole | - |
| P9 count | not above, not outside the names, nothing missing that fits, a blocked evaluation where it does not fit, no work left at rest, an end | - |
| P10 no leftover | - (in part by P1: the runs share the process) | `NoLeftover` |

Beside them: placements against constraints, `distinct_*`, `separate` and `colocate`; the limits of an update; the growth of a quota above its limit.

### 1.3 Adding to it

A later stage gives `Config` its own `Handlers` (what an event does to the state), `Sources` (how to make it) and `Checks` (after each event). See `doc.go`. A handler must do nothing when its node or job does not exist, or the shortening does not work.

**When a finding is fixed:** take its entry out of `known.go` and move its file from `testdata/open` to `testdata/fixed`. `TestSchedulerSimulation_OpenFindings` fails until this is done, so no exception outlives its defect.

### 1.4 Proof

- **The known defect.** With `S/spread.go` as it was before ae5bfaac7 (through `go test -overlay`) the short run fails at seed 18, in `mixed` and in `single-group`: the same state gives another node. (The shortening then uses up the time limit. An earlier run without that limit got further: 5 of the first 380 seeds of `mixed` and 3 of the first 61 of `single-group` failed so, partly in the score `allocation-spread`.) Shortened to 7 events, it is `testdata/fixed/spread-even-order.json`; that test fails with the old file and passes with the current one.
- **The current code** passes: the short run; random seeds: 19,699 of `mixed`, 5,741 of `single-group`, 259 of `large`; and the short run with the race detector.
- **The checker.** `simtest/check/check_test.go` gives every rule a state that is wrong on purpose, and one that is right. `props_test.go` does the same for the helpers.
- **The findings.** Each entry of `known.go` has a list of events that shows it when only its exception is taken away.

## 2. Tooling baseline

`norca-gotest` container, 4 CPUs for each run, `-count=1`.

| Command (in `norca/`) | Result |
| --- | --- |
| `go vet ./scheduler/... ./norca/...` | clean on linux (container), windows, darwin (without cgo) |
| `logcheck`, linux, `scheduler`, autoscaler, rebalancer, drainer, deployment watcher, `norca` | clean |
| `golangci-lint` v2.15.0, `./scheduler/... ./norca/...` | 23 warnings, none in the new code. In the scope of this review 7: `S/reconcile.go:464,465` value never used, `S/feasible.go:971` alias to inline, `N/rebalancer/rebalancer.go:368` empty critical section, `N/worker.go:192,260,611` comments |
| `staticcheck` alone | **not usable**: the installed v0.4.7 crashes with this Go version. golangci-lint runs its own |

| Tests | Tests passed | Time | With `-race` |
| --- | --- | --- | --- |
| `./scheduler` | 474 | 37 s | ok in three parts: 32 s, 2 s, 136 s |
| `./scheduler/simtest/...` | 16 | 9 s | ok, 37 s |
| autoscaler with plugins, rebalancer, drainer, deployment watcher | 505 | 5 s | ok, 7 s |
| `./norca/structs` | 519 | 2 s | ok, 4 s |
| `./norca/state` | 376 | 2 s | ok, 3 s |
| `./norca`: broker, blocked evaluations, workers | 88 | 3 s | ok, 4 s |
| `./norca`: plan, periodic, CSI capacity, disruption | 68 | 7 s | ok, 9 s |
| `./norca`: scaling, quota, blocked metrics | 67 | 3 s | **fails** (SR0-021) |
| `./norca`: the simulation | 3 | 21 s | ok, 42 s |

**Flaky:** with the race detector `TestScalingEndpoint_ListPolicies` and the tests beside it (SR0-021). No other failure in one run of each; one run does not show rare flakes.

**Slow:** `TestSpreadOnLargeCluster` (above 60 s for each case with the race detector, 13 s without), `TestServiceSched_StopAfterClientDisconnect` (26 s) and `TestServiceSched_Client_Disconnect_Creates_Updates_and_Evals` (10 s): the last two wait on the real clock.

**Skipped in the code:** `TestNetworkIndex_Overcommitted`, `TestBinPackIterator_Network_Failure`, `TestLoader_DriverWithExtension`, three `TestEventsFromChanges_*`.

### 2.1 Coverage

Statements, without the simulation; each file by the tests of its own package or group above.

| Files | Coverage |
| --- | --- |
| `S/`: `reconcile*.go`, `spread.go`, `stack.go`, `select.go`, `system_util.go`, `preemption.go`, `device*.go`, `migrate_hint.go`, `tracing.go` | 94-100% |
| `S/`: `context.go` 93, `placement_sim_state.go` 91, `alloc_affinity.go` 91, `util.go` 90, `placement_sim.go` 90, `feasible.go` 90, `rank.go` 89, `network_policy.go` 89, `alloc_affinity_plan.go` 88, `generic_sched.go` 87, `scheduler_system.go` 87 | 87-93% |
| `S/`: `propertyset.go` 84, `annotate.go` 83, `quota.go` 81, `csi_snmw.go` 76 | **76-84%** |
| `T/`: `bitmap.go` 95, `rebalance.go` 92, `alloc.go` 91, `disruption.go` 87, `devices.go` 84, `scaling_check.go` 84, `quota.go` 83, `network.go` 83, `funcs.go` **72** | 72-95% |
| `N/state/`: `state_store_job_scale.go` 82, `events_quota.go` 80, `state_store_quota.go` 79 | 79-82% |
| `N/`: `blocked_evals_stats.go` 100, `plan_apply_pool.go` 97, `eval_broker.go` 97, `metrics_store_blocked.go` 95, `blocked_evals_system.go` 94, `plan_queue.go` 94, `blocked_evals_affinity.go` 92, `job_endpoint_hook_scaling.go` 90 | 90-100% |
| `N/`: `worker.go` 85, `blocked_evals.go` 85, `job_endpoint_hook_quota.go` 85, `periodic.go` 83, `scaled_groups.go` 82, `plan_apply_quota.go` 81, `plan_endpoint.go` 81, `plan_apply.go` 80, `disruption.go` 80, `csi_capacity.go` 79, `quota_endpoint.go` 78, `periodic_endpoint.go` 75, `fsm_quota.go` 72 | 72-85% |
| `N/`: `plan_apply_oss.go` 69, `nodescaling_kinds.go` 69, `plan_apply_node_tracker.go` 69, `scaling_endpoint.go` **43**, `autoscaler_usage.go` **17** | 17-69% |
| `N/autoscaler/`: all other files 80-100; `plugins.go` 77, `processor.go` **71**, `config.go` **61** | 61-100% |
| `N/rebalancer/` 87-100; `N/deploymentwatcher/` 86-97 | 86-100% |
| `N/drainer/`: `drainer_util.go` 100, `drain_heap.go` 96, `watch_jobs.go` 85, `watch_nodes.go` 78, `draining_node.go` 72, `migrate_hint.go` **16**, `drainer.go` **0** | 0-100% |

**Functions that decide something and have no or little coverage there:**

| Function | Covered | For stage |
| --- | --- | --- |
| `T/funcs.go:43` `AllocSubset` (the shortcut of the applier, SR0-015) | 0% by its own package | SR1, SR7 |
| `T/devices.go:137` `FreeCount` | 0% | SR1 |
| `S/quota.go:133` `namespaceInQuota` | 18% | SR4 |
| `N/state/state_store_quota.go:160` `NamespacesByQuota` | 0% | SR4 |
| `T/quota.go:432` `LimitForRegion` | 0% | SR4 |
| `N/csi_capacity.go:155` `pluginCapacityInterval` | 46% | SR3 |
| `N/blocked_evals.go:833` `pruneUnblockIndexes` | 0% | SR7 |
| `N/scaling_endpoint.go:170,214` `GetPolicyStatus`, `listAllNamespaces` | 0% | SR8 |
| `N/autoscaler/config.go:232` `Validate`, `processor.go:118` `validatePolicy` | 42%, 43% | SR8 |
| `N/drainer/drainer.go` `handleDeadlinedNodes`, `handleMigratedAllocs`, `batchDrainAllocs`, `drainAllocs`; `migrate_hint.go:39` `allocTransition` | 0% by the package; tests of the server package run them, not measured | SR10 |

## 3. Findings

Evidence "scenario" means `S/simtest/testdata/open/<ID>.json`, run by `TestSchedulerSimulation_OpenFindings/<ID>`. "Trial fix" means: with a fix through `-overlay` the scenario does not show the finding any more. All are open; none was fixed.

### SR0-005 [high] Only the first full node of a system job gets a blocked evaluation

- Where: `S/scheduler_system.go:440-464`. Block B18, stage SR6
- Kind: logic defect. Lead 4, confirmed.
- Scenario: a system job, two full nodes. The first failure of a group is recorded and calls `addBlocked`; for each further node the loop leaves before it. When room is freed on the second node, nothing evaluates the job, and the job stays missing there until something else touches it.
- Evidence: scenario, "no evaluation waits for the node" (P9/forgotten)
- Proposed fix: call `addBlocked` for every node that has no room.
- State: open

### SR0-011 [high] The applier refuses valid plans with a required separate or colocate rule

- Where: `S/alloc_affinity_plan.go:26-68`, used at `N/plan_apply.go:571`. Blocks B18, S3, stages SR2, SR7
- Kind: two places compute the same rule differently. New.
- Scenario: the scheduler checks a rule when it places, with the stops made so far. The applier takes away all stops of the plan first and then goes through the nodes in the order of their IDs. A rolling update of a group that is colocated with itself, or a colocated group whose neighbour comes later in the order, is refused although it was right when placed.
- Effect: the scheduler makes the same plan again. After 5 tries the evaluation fails; the job is never placed or updated. A single node is enough.
- Evidence: scenario (P8). Trial fix: check the placements in any order that works.
- Proposed fix: check the result, not the way to it: a placement is refused only if no order of the placements allows it. The scheduler and the applier should share the function.
- State: open

### SR0-015 [high] An in-place update takes other cores, and two of them the same ones

- Where: `S/util.go:737-745` and `:937-1002`, `N/plan_apply.go:861`. Blocks B18, S3, stages SR6, SR7
- Kind: logic defect. Lead 41, confirmed.
- Scenario: an in-place update keeps the networks and devices of the allocation, but asks for cores again. Two updates in one plan can get the same core. The applier does not check the fit of a node that has only in-place updates (`AllocSubset` compares IDs).
- Effect: running tasks change their cores; one core belongs to two allocations that asked for it alone. From then on `AllocsFit` refuses the node, so **nothing can be placed there any more**.
- Evidence: scenario (P7/cores). Trial fix: keep the cores.
- Proposed fix: keep the cores as the devices are kept; let the shortcut of the applier compare the resources.
- State: open

### SR0-018 [high] Nodes with a different number of devices share a class

- Where: `T/node_class.go:88` (`HashInclude` of the devices), `S/feasible.go:1342`. Blocks B07, B18, stage SR3
- Kind: logic defect. New.
- Scenario: the class of a node contains vendor, type, name and attributes of its devices, not how many it has or how many are healthy. The device check counts the healthy ones, and its answer is cached for the class. Two nodes that are otherwise equal, with 1 and 2 GPUs, and a job that asks for 2: if the node with 1 comes first, the other one is not looked at. One broken GPU in a uniform cluster is enough.
- Effect: a job is not placed although a node has room; the blocked evaluation holds the class as ineligible, so new room in it does not wake it.
- Evidence: scenario with a system job; the same with a service job. Trial fix: the healthy count in the class.
- Proposed fix: check only the kind of device per class, and the number per node.
- State: open

### SR0-020 [high] An evaluation can go round for ever

- Where: `S/util.go:94-124` (`retryMax`, `progressMade`), with SR0-008 or SR0-017. Block B18, stage SR6
- Kind: missing limit. New.
- Scenario: a plan that contains a stop counts as progress, and progress sets the attempts back to 0. If the stop is one that is repeated each time (a finished allocation of a changed sysbatch job, or of a removed group) and the applier refuses the placement of the plan each time (for example SR1-008), the limit is never reached.
- Effect: one worker is lost to this evaluation, and each round writes a plan result: in a server, one Raft entry after the other. In the harness the state got to index 217,848 before the run was stopped.
- Evidence: scenario, more than 100 plans of one evaluation (P9/looping). Trial fix: stops alone are no progress. About 1 of 5,000 random runs meets it.
- Proposed fix: count as progress only what changes the state, and give the attempts an upper limit in any case.
- Links: SR0-008, SR0-017, SR1-008
- State: open

### SR0-001 [medium] The reconciler works through groups and allocations in map order

- Where: `S/reconcile.go:260, 363, 787-806`. Block B18, stage SR5
- Kind: not deterministic. Extends lead 36; SR5-024 and SR5-008 are other effects of it.
- Scenario: a job with two groups and room for one: which one is placed is random. The same for the lost and the rescheduled allocations, and for which surplus ones stop.
- Evidence: scenario (P1)
- Proposed fix: walk the groups in the order of the job, the allocations by name and ID.
- State: open

### SR0-002 [medium] The system scheduler works through nodes and groups in map order

- Where: `S/system_util.go:236, 328`. Block B18, stage SR6
- Kind: not deterministic. New.
- Scenario: two groups that do not both fit on a node, or a limit of the update or the quota that is reached: what is placed is random.
- Evidence: scenario (P1)
- Proposed fix: sort the nodes, and take the groups in the order of the job.
- State: open

### SR0-003 [medium] Devices are given to the requests one after the other in map order

- Where: `S/feasible.go:1381`, `S/device.go:53`. Block B18, stages SR2, SR3
- Kind: logic defect, not deterministic. Leads 6 and 7, confirmed.
- Scenario: a task asks for 2 of "gpu" and 1 of "nvidia/gpu/t4"; the node has 2 t4 and 2 a100. If the first request takes the t4, nothing is left for the second one, and the node "has no devices", although the a100 would do for the first. The answer is cached for the class.
- Evidence: scenario
- Proposed fix: the most specific request first, a fixed order of the devices, and a real matching if constraints overlap.
- State: open

### SR0-004 [medium] The victims of a preemption are chosen in map order

- Where: `S/preemption.go:347, 414, 523, 585`. Block B18, stage SR3
- Kind: not deterministic. Lead 21, confirmed.
- Scenario: two allocations of equal priority and size: which one is stopped is random.
- Evidence: scenario (P1)
- Proposed fix: a tie-break by the create index and the ID.
- State: open

### SR0-007 [medium] The scheduler still counts what the server has stopped

- Where: `S/context.go:177-215` (`ProposedAllocs`). Block B18, stage SR3
- Kind: two places count differently. New.
- Scenario: an allocation is stopped, its client has not reported yet. `ProposedAllocs` leaves out only what the client ended; the fit of the plan applier leaves out what the server stopped. A new allocation on the same port counts as a collision.
- Effect: "port collision" events that say the state is broken, and a node that is skipped although the applier would take the plan.
- Evidence: scenario (P7/collision-event). It is the most frequent finding of the runs.
- Proposed fix: decide which one is meant. If the port has to wait for the client, the applier is wrong and the event is noise; if not, the scheduler is.
- State: open

### SR0-010 [medium] distinct_property counts too low after a stop in the same plan

- Where: `S/propertyset.go:185-219`. Block B18, stage SR2
- Kind: logic defect. Leads 9 and 10, confirmed.
- Scenario: a failed or lost allocation is replaced: it is taken off the count although it was never counted, and the value takes one allocation more than allowed.
- Evidence: scenario (placement/distinct)
- Proposed fix: take off only what was counted.
- State: open

### SR0-012 [medium] A system job that a separate or colocate rule keeps off a node does not wait for it

- Where: `S/scheduler_system.go:400-464`. Block B18, stage SR6
- Kind: logic defect. New.
- Scenario: the rule filters the node, and a filtered node counts as one the job does not want. When the neighbour comes or goes, the job is not evaluated. Also when a later group of the same plan is the neighbour.
- Effect: the documentation says that the job is tried again.
- Evidence: scenario (P9/forgotten)
- Proposed fix: a blocked evaluation for the node, as for exhausted ones. SR4-006 is the same gap for the quota.
- State: open

### SR0-013 [medium] One failed placement hides the others of its group

- Where: `S/generic_sched.go:659`. Block B18, stage SR6
- Kind: logic defect. New.
- Scenario: after one failure the other placements of the group are only counted. But they are not alike: the replacement of an allocation that is updated can use the room of the one it replaces, and preferred nodes or stops can make room.
- Effect: updates that fit do not happen until the next evaluation of the job.
- Evidence: scenario (P9/outdated, P9/unplaced). A trial fix that never skips replacements made it rarer, but not zero.
- Proposed fix: skip only placements without a previous allocation, and only while the plan has not freed anything since the failure.
- State: open

### SR0-014 [medium] Preemption may stop the neighbour that the placement needs

- Where: `S/preemption.go:203-270`. Block B18, stage SR3
- Kind: logic defect. New.
- Scenario: a system job with a required `colocate` on app1; the only app1 allocation has a low priority and takes the room. The scheduler stops it to place the job beside it.
- Effect: the applier refuses the plan 5 times, the evaluation fails.
- Evidence: scenario, written by hand (P8)
- Proposed fix: check the rules again after the victims are chosen, or do not offer such victims.
- State: open

### SR0-016 [medium] Rules between allocations go by the current job, not by the job of the allocation

- Where: `S/propertyset.go:148`, `S/alloc_affinity.go:285`, `S/csi_snmw.go:69`. Block B18, stage SR2
- Kind: logic defect. New.
- Scenario: a job is purged and its allocations are not stopped yet, or it was registered again. `separate` and `colocate` go through the job table, `distinct_property` through the allocations of the current registration. The allocations still run, but do not count. The same when the job only has a new version: `collect` takes the groups and the `meta` of the current version, so a running allocation of a removed or renamed group is not seen. The documentation says "the `meta` of the allocation's job".
- Evidence: scenario, written by hand (placement/neighbours); for the new version seed 764478803396 of `mixed`. The place in `csi_snmw.go` was only read.
- Proposed fix: go through the allocations and match the job and group each one carries.
- State: open

### SR0-019 [medium] Rules between jobs are not checked for the part of a plan that is applied

- Where: `N/plan_apply.go:571-611`. Block S3, stage SR7
- Kind: missing check. New.
- Scenario: a plan stops the neighbour of a `separate` rule on one node and places the job on another node of the same scope. The first node is refused, so the neighbour stays; the placement is applied. The quota is checked again for the part, the rules are not.
- Effect: two allocations run together that must not.
- Evidence: scenario (placement/neighbours). Trial fix: the check a second time, for the part.
- Proposed fix: as the trial.
- State: open

### Low

| ID | Where | What | Evidence |
| --- | --- | --- | --- |
| SR0-006 | `S/util.go:862`, B18, SR6 | Queued allocations go below 0: an allocation that is updated in place before anything else changed it still has CreateIndex = ModifyIndex and counts as new | scenario (P5) |
| SR0-008 | `S/reconcile.go:421-429`, B18, SR5 | The allocations of a removed group are stopped again by every evaluation. **The same as SR5-019**, which owns it; here because the harness needs a name and because of SR0-020 | scenario |
| SR0-009 | `T/structs.go:3418`, B07, SR3 | The validation accepts a device with `count = 0`. No node satisfies it, the job waits for ever | `TestRequestedDevice_NoCount`, skipped; fails without the skip |
| SR0-017 | `S/system_util.go:241-253`, B18, SR6 | A changed sysbatch job "stops" its finished allocation in every evaluation until it is replaced. Harmless alone, see SR0-020 | scenario |
| SR0-021 | `N/scaling_endpoint_test.go:176-185`, S4 | Test defect: the test writes to policies that are in the state store already, while the loop of the server reads them. With the race detector 2 of 20 runs fail | baseline; repeated with `-race -count=5` |

### Findings of other stages that the harness shows too

- **SR1-008** (preemption leaves out the job's own allocations) is worse than its text says: the applier refuses the plan every time, so a system job is never placed on the node.
- **SR4-006** (a system job with cores does not wait for the quota): shown as described.
- **SR5-008** (a scale down leaves a gap in the names): also when the allocation with the highest index is migrating. SR5 takes that case for intended. The documentation says that the index goes "from 0 to (count - 1)": one of the two has to change.

### Questions

1. An allocation on a node without the `scope` property is in no domain. The scheduler places the "first" one of a group that selects itself although such a neighbour exists; the documentation says "when nothing matches yet". The checker follows the code. Say it in the documentation?
2. The schedulers call `time.Now` themselves (also SR5-034). The harness gets around it with a fake clock. Proposal: pass `now`.
3. Do servers evaluate a sysbatch job when a node joins, and should an ended sysbatch allocation be replaced after its node is lost? The checker does not look at it (for SR6).

## 4. Contracts offered

Later stages may rely on this, within what section 5 leaves out.

1. After every plan the harness applied, no node was above its capacity in CPU, memory, disk, devices and ports; in cores only through SR0-015.
2. The stored usage of a quota was equal to the sum of its allocations after every event, and no plan brought it above its limit.
3. Placements followed the node constraints, the data center and the pool. `distinct_*`, `separate` and `colocate` were broken only by SR0-010, 016 and 019.
4. For one group without devices the plan and the scores depend on the state only, except which allocations stop (SR0-001) and which ones a preemption takes (SR0-004).
5. No update stopped more than `max_parallel` at once, as `check.Updates` counts it.
6. Scores were finite.

These are results of random runs, not proofs. A rare cause can still turn up: the last one before this was written came once in 18,678 seeds (SR0-016). The fixed seeds of the short run do not change, so it stays green except for the map order.

## 5. What it does not cover

- **P1 has broad exceptions.** SR0-001 and SR0-002 explain every difference of jobs with two or more groups, and of system jobs with two or more nodes. Another cause of randomness hides behind them until they are fixed. The shape `single-group` is strict.
- **Exceptions follow a job.** After a plan was refused because of an open finding, what is missing of that job is not reported.
- **Features not made:** canaries, gates, automatic promotion and revert, progress deadlines, disconnected clients, volumes, networks of tasks, several addresses, device constraints, mixed models, `memory_max`, `regexp`, `version` and `semver`, `distinct_*` on system jobs, periodic and parameterized jobs. `doc.go` has the list.
- **Events not made:** failing, finishing and unhealthy allocations (so no rescheduling), disconnects, changes of deployments, quotas or the scheduler configuration.
- **Server parts not run:** broker, blocked evaluation tracker, drainer, deployment watcher, garbage collection. The simulation never loses an unblock: SR7 has to check that the server does not either.
- **A drain** marks all allocations at once; `max_parallel` of a drain is not tested (SR10).
- P2, P6 and P10 have helpers only.
- The coverage of `N/drainer` by server tests was not measured. The complete test suite of `./norca` was not run.
