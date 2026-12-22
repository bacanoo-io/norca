<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Scheduler review plan: placement, reconciliation and the scaling numbers

Status: started 2026-12-22 with SR0. Written 2026-12-22 against `main` c1d453217.
This review runs **before** the block-by-block review of [code-review-plan.md](code-review-plan.md) (below: "the block plan").

The block plan reads the code package by package. A placement decision does not stay in one package: a wrong resource sum in `norca/structs` shows up as a rejected plan in the server package. This review therefore follows the numbers: from the resource arithmetic, through the scores and the counts, to the plan applier, the autoscaler, the rebalancer and the drainer.

These parts of the block plan stay in force and are not repeated here: the decisions D1-D12, the session (2.6), the impact check of a fix (2.7), the reviewer's model and effort (D10), the checklist (7), the finding format and severities (8), the tooling and its limits (10).

Paths are relative to `norca/`. `T/` stands for `norca/structs/`, `A/` for `norca/autoscaler/`, `S/` for `scheduler/`, `N/` for `norca/` (the server package). Line numbers are of c1d453217.

## 1. Goal and scope

**Goal.** For every number that decides where, how many and when something runs, show that:

1. the formula is the intended one, and the documentation says the same;
2. the code computes that formula for every allowed input, including 0, the limits and missing values;
3. the result depends on the state only, not on map order, on the order of groups, or on an earlier evaluation;
4. two places that compute the same thing agree (scheduler and plan applier, reconciler and drainer, quota usage and quota check).

**The error class to look for.** `evenSpreadScoreBoost` used 0 as "minimum not set yet" while walking a map. A real count of 0 was then taken for "not set", so the score of a node depended on the iteration order of the map. All 1,165 lines of spread tests passed. The fix is c150eb841 on `feat/rebalancer-phase3a`. It is typical: a sentinel inside the value range, a map, a plausible result, and tests that check one example each. Reading finds some of these; repeated runs and properties find the rest. Section 5 is therefore as important as the reading.

**In scope:** the files of section 2.

**Out of scope** (left to the block plan):

- RPC, ACL and audit of the endpoints, blocking queries, the codec, `Copy` completeness;
- leadership start and stop of the loops, goroutine leaks, write rate limits (B19, B21, B25, S3);
- the external autoscaler plugin protocol, the Prometheus client, config parsing (B21);
- the client: how it enforces resources, reconnects and reports health (C1-C3);
- the CLI and the UI.

## 2. Inventory

Lines are non-test lines; "tests" are the lines of the matching test files. `T/structs.go` is counted apart: about 1,350 of its 13,568 lines belong to this review.

| Area | Files | Lines | Tests | Block | Stage |
| --- | --- | --- | --- | --- | --- |
| Resource arithmetic | `T/funcs.go` 596, `network.go` 829, `devices.go` 145, `bitmap.go` 107, `alloc.go` 81; `T/structs.go` 4042-4200, 4244-4600 (Comparable, Add, Subtract, Max, Superset) | 1,758 + ~520 | funcs 1,232, network 1,098, devices 288, bitmap 85 | B07 | SR1 |
| Ranking and scores | `S/rank.go` 905, `spread.go` 294, `propertyset.go` 374, `select.go` 119, `alloc_affinity.go` 626, `alloc_affinity_plan.go` 105, `migrate_hint.go` 39, `device.go` 173, `device_mixed.go` 118, `stack.go` 595; `T/structs.go` 10052-10140, 10217-10245 (Affinity, Spread) | 3,348 + ~120 | rank 2,250, spread 1,165, select 371, alloc_affinity 636, stack 840, device 396, device_mixed 307, migrate_hint 415 | B18, B07 | SR2 |
| Feasibility and preemption | `S/feasible.go` 1,676, `context.go` 428, `network_policy.go` 87, `csi_snmw.go` 80, `preemption.go` 829; `N/csi_capacity.go` 368 | 3,468 | feasible 3,151, context 460, preemption 1,577, csi_capacity 223 | B18, S3 | SR3 |
| Quota | `S/quota.go` 221, `T/quota.go` 1,022, `N/state/state_store_quota.go` 555, `events_quota.go` 137, `N/plan_apply_quota.go` 67, `fsm_quota.go` 201, `job_endpoint_hook_quota.go` 179, `quota_endpoint.go` 368 | 2,750 | 239, 328, 370, 300, 428 | B18, B09, B16, S4-S6 | SR4 |
| Reconciler | `S/reconcile.go` 1,604, `reconcile_util.go` 847, `reconcile_gate.go` 105, `reconcile_scale.go` 92; `T/structs.go` 6655-6850, 10768-10850, 11133-11490, 11676-11745 (reschedule, disconnect, expiry) | 2,648 + ~710 | reconcile 6,263, util 1,416, gate 564 | B18, B07 | SR5 |
| Schedulers | `S/generic_sched.go` 1,108, `scheduler_system.go` 587, `system_util.go` 370, `util.go` 1,039, `annotate.go` 216, `scheduler.go` 156, `tracing.go` 115 | 3,591 | generic 7,544, scale 280 + 222, system 3,094, sysbatch 1,738, util 1,457, system_util 686, annotate 469 | B18 | SR6 |
| Evaluation queues | `N/worker.go` 946, `eval_broker.go` 1,086, `blocked_evals.go` 855, `_stats` 216, `_system` 98, `_affinity` 139 | 3,340 | 963, 1,632, 814, 463, 143 | S3 | SR7a |
| Plan and periodic | `N/plan_queue.go` 279, `plan_apply.go` 901, `_pool` 117, `_node_tracker` 214, `_oss` 37, `plan_endpoint.go` 83, `periodic.go` 608, `periodic_endpoint.go` 84; `UpsertPlanResults` in the state store | 2,323 | 203, 1,267, 67, 164, 202, 793, 201 | S3, B15 | SR7b |
| Job scaling, evaluator | `N/scaling_endpoint.go` 282, `job_endpoint_hook_scaling.go` 498, `autoscaler_usage.go` 36, `Job.Scale` in `job_endpoint.go`; `N/state/state_store_job_scale.go` 121; `T/scaling_check.go` 460, `scaling_decision.go` 87, `scaling_status.go` 63; `A/evaluator.go` 784, `check.go` 479, `schedule.go` 117, `samples.go` 89, `settle.go` 47, `coordination.go` 131, `executor.go` 286, `executor_object.go` 165, `target.go` 393, `target_object.go` 304 | 4,342 | scaling_endpoint 364, hook 534 + 1,275, scale 176 + 55, scaling_check 234, evaluator 778, check 134, schedule 261, samples 87, target 292, target_object 545 | S4, B15, B09, B21 | SR8a |
| Metrics and strategies | `A/metrics.go` 728, `metrics_reported.go` 424, `usage_apm.go` 435, `policies.go` 294, `processor.go` 242, `A/sdk/strategy.go` 203, the five built-in strategies in `A/plugins/strategy/*/` 1,102 | 3,428 | 988, 799, 298, strategies 1,417 | B21 | SR8b |
| Node scaling | `A/demand.go` 1,197, `demand_decision.go` 158, `scaledown.go` 264, `scaledown_balance.go` 132, `admission.go` 379, `packing.go` 203, `nodegroup_policy.go` 199, `_schedule` 102, `_health` 98, `_poolcap` 62, `datacenter_spread.go` 92, `reserve.go` 123, `capacity.go` 42, `scaled_groups.go` 186, `cluster_apm.go` 156; `T/node_scaling.go` 24; `N/metrics_store_blocked.go` 462, `nodescaling_kinds.go` 454, `scaled_groups.go` 183 | 4,516 | demand 1,365, scaledown 383, balance 169, nodegroup 558, spread 168, reserve 294, capacity 190, blocked 829, kinds 453 | B21, B09, S3, S6 | SR9 |
| Rebalancer, drainer, disruption, deployment counts | `N/rebalancer/planner.go` 361, `snapshot.go` 762, `move.go` 223, `model.go` 73, `reasons.go` 75, `T/rebalance.go` 328; `N/drainer/watch_jobs.go` 621, `drainer_util.go` 97, `migrate_hint.go` 83, `drain_heap.go` 163; `T/disruption.go` 342, `N/disruption.go` 172; `N/deploymentwatcher/deployment_watcher.go` 1,288 | 4,588 | rebalancer 5,258 (package), watch_jobs 1,279, heap 186, migrate_hint 108, disruption 255 + 221, watcher 2,123 | B25, B09, B19, S3 | SR10 |

**Total: 119 files, about 40,100 lines, plus about 1,350 lines of `T/structs.go`.** Phase 3a adds `S/placement_sim.go` and `placement_sim_state.go` (section 9).

**What the tests are.** Almost all are examples: one state, one expected plan. Of the packages above, only the blocked evaluation statistics have a property test (`N/blocked_evals_stats_test.go`, `testing/quick`). `scheduler`, `norca/structs` and `norca/autoscaler` have no property and no fuzz test. `S/benchmarks` measures time, not results.

## 3. Stages

| Stage | Name | Sessions | Depends on | Touched by 3a |
| --- | --- | --- | --- | --- |
| SR0 | Harness and baseline | 1 | | no |
| SR1 | Resource arithmetic | 1 | SR0 | no |
| SR2 | Ranking and scores | 1 | SR1 | **yes** |
| SR3 | Feasibility and preemption | 1 | SR1 | read by it |
| SR4 | Quota | 1 | SR1 | no |
| SR5 | Reconciler | 2 | SR0 | no |
| SR6 | Generic and system scheduler | 1 | SR2, SR3, SR5 | read by it |
| SR7 | Evaluation queues, plan applier, periodic | 2 | SR4, SR6 | no |
| SR8 | Job scaling, autoscaler checks and strategies | 2 | SR4 | no |
| SR9 | Node scaling | 1 | SR3, SR8 | no |
| SR10 | Rebalancer, drainer, disruption, deployment counts | 1 | SR5, SR6 | **yes** |
| SR11 | Whole simulation, documentation, closing | 1 | all | |

One session is one agent. SR2, SR3, SR4 and SR5 can run in parallel; so can SR7 and SR8.

Every stage delivers four things: the checked formulas (a table: formula, code place, intended yes/no, documentation yes/no), the new tests, the findings, and the rules that later stages may rely on.

### SR0 Harness and baseline

No review of production code. The session builds what section 5 describes: a random state builder, the property helpers, the simulation loop and an independent checker of a finished cluster. It also records the baseline of the block plan's section 10 for `scheduler`, `norca/autoscaler`, `norca/rebalancer`, `norca/drainer` and the test files of section 2 (tests, race detector, coverage per file).

**Done when** the harness finds the known `evenSpreadScoreBoost` defect on c1d453217, and finds nothing there with c150eb841 applied. A harness that does not find the known defect is not ready.

### SR1 Resource arithmetic

**Formulas as the code has them**

- Usage of an allocation (`Comparable`, `T/structs.go:4131`) per dimension: `max(prestart ephemeral, main + poststart, poststop) + prestart sidecars`. `MemoryMaxMB` falls back to `MemoryMB`.
- Fit (`AllocsFit`, `T/funcs.go:142`): sum over the allocations that are not client-terminal; no reserved core used twice; `node - reserved` covers the sum in CPU, cores, memory and disk; no port collision; devices only with `checkDevices`. The ranker passes `false`, the plan applier `true`.
- `free = 1 - used / (node - reserved)` for CPU and memory (`:214`). Binpack `20 - (10^freeCPU + 10^freeMem)` (`:238`), spread algorithm `10^freeCPU + 10^freeMem - 2` (`:265`), both clamped to [0, 18].

**Questions**

1. Is every dimension that is added also compared, subtracted and reported? Go through CPU, cores, memory, max memory, disk, ports, bandwidth and devices as a table of function against dimension.
2. What do `node - reserved = 0` and `reserved > node` give in each function (NaN, a negative number, a wrapped `uint64`)?
3. Cores and CPU shares: is a core ask counted once, also with reserved cores of the node?
4. Ports: which bounds does each entry point accept? Do the stochastic and the precise dynamic port search cover the same range? Can a port leak between two addresses or two uses of a pooled index?
5. Does the lifecycle formula equal what really runs at the same time, for every mix of hooks?

**Invariants:** `Subtract(Add(a, b), b) = a`. `Superset(a, b)` and `Superset(b, a)` only for equal values. `AllocsFit` does not depend on the order of the allocations, and removing an allocation never turns "fits" into "does not fit". Scores are finite and in [0, 18]; binpack never falls and spread never rises when usage grows.

### SR2 Ranking and scores

**Formulas**

- Final score = mean of the scores that were **appended** (`S/rank.go:828`). A factor that appends nothing changes the divisor.
- Binpack or spread algorithm: `fit / 18`.
- Job anti-affinity: `-(collisions + 1) / count`, appended only when `collisions > 0`.
- Reschedule penalty: `-1` on a penalty node.
- Node affinity: `sum(weights that match) / sum(|weights|)`. Allocation affinity: the same form. Device affinity: the same form over the chosen devices; for mixed models `sum(matched weight * taken) / count`.
- Spread with targets: `desired = percent / 100 * count`; the rest goes into **one** common bucket `*`. `boost = (desired - (used + 1)) / desired * weight / sum(weights)`. A value without target and without `*`: `-1`. Desired 0: the lowest boost seen so far. The sum is appended only when it is not 0.
- Even spread, with `m` and `M` the smallest and largest count and `c` the node's own: `m = 0`: `-1` if `c > 0`, `+1` if `c = 0 < M`, `-1` if all are 0. `m > 0`: `(m - c) / m` if `c != m`; `-1` if `c = m = M`; `(M - m) / m` if `c = m < M`. Missing attribute: `-1`.
- Preemption: `1 / (1 + e^(0.0048 * (net - 2048)))`, `net = max priority + sum(priorities) / max priority`.
- Use per property value: `existing (not terminal) + proposed - cleared`, not below 0.
- Nodes scored: `max(2, ceil(log2 n))` for service, 2 for batch; with affinity, spread or preferred colocation `max(100, count)`. Up to 3 nodes with a score of 0 or less are put aside. The first of the best scores wins. Nodes are shuffled with a seed from the evaluation ID and the state index.

**Questions**

1. Which range does each score have? The mean only makes sense when they are comparable: `(M - m) / m` has no upper bound, the others stay in [-1, 1].
2. Which scores are left out when they are 0, and is this the same for all factors?
3. Which iterator keeps state between nodes, groups, `Reset`, `SetJob` and `SetTaskGroup`? List each field and who resets it.
4. Is the count per property value right with several stops, replacements, in-place updates and failed allocations in one plan?
5. Does the limit keep a feasible node from being found (it must only limit the choice, not the feasibility)?
6. Do the scores shown to the user equal those that decided?

**Invariants:** the same state gives the same node and scores in 100 runs. The scores of a node do not depend on which nodes came before it. The order of two groups in the job does not change the scores of either. If any node is feasible, a node is returned. More collisions never raise the anti-affinity score. With targets, a value below its share never scores lower than one above its share.

### SR3 Feasibility and preemption

**Formulas**

- Preemption candidates: `job priority - allocation priority >= 10` (`S/preemption.go:315`, `:726`).
- Distance: `sqrt(sum(((ask - used) / ask)^2))` over memory, CPU and disk, plus `50 * ((n + 1) - max_parallel)` when `n >= max_parallel`, `n` = allocations of the same group already preempted. Network: `|(needed - used) / needed|` of the bandwidth.
- `distinct_property`: a value is allowed while its use is below the limit (default 1). CSI: a node is refused when `claimed volumes of the plugin >= MaxVolumes`.

**Questions**

1. Class cache: is every check whose result depends on more than the node class outside the cached part? Is a cached "no" ever wrong for another node of the class, another group or another job version?
2. Constraint operands: the comparison of missing attributes, numbers, versions and sets, checked as a table against the documentation.
3. Devices: does the feasibility check accept exactly what the assignment can deliver, for generic and specific requests in one group, `${device.ids}` and mixed models?
4. Volumes: are the volumes of the same group, of the plan and of the node counted, each once?
5. Preemption: is the chosen set sufficient, minimal (no allocation could be left out) and stable? Is anything of equal or too close priority ever taken?
6. After preemption: does the score use the usage without the victims?

**Invariants:** the feasible set does not depend on the node order. Scheduling with the class cache equals scheduling without it. After removing the victims, the plan applier's `AllocsFit` accepts the node. Victims have a priority at least 10 lower. Removing any one victim breaks the fit.

### SR4 Quota

**Formulas**

- Change of a plan = sum over the touched allocations of `usage(final version) - usage(existing version)`. A plan is rejected only when a dimension **grows** beyond its limit. Limit 0 = unlimited, below 0 = nothing allowed.
- The check runs in the scheduler, for the whole plan in the plan applier, and again for the part that is committed.
- `MaxAllocs = min over dimensions of floor(max(remaining, 0) / size)`, -1 = unlimited.

**Questions**

1. Do the three checks use the same usage function, the same `perCore` and the same oversubscription setting?
2. Is the stored usage equal to a recount after every kind of write: plan, client update, garbage collection, job deregistration, namespace and quota change, snapshot restore?
3. Does the check of the ranker see the usage of the plan so far, including stops and preemptions?
4. Which consumers treat "existing" as "desired" (see lead 26)?

**Invariants:** stored usage = recount over all allocations, after every step of the simulation. Usage is never negative. No plan raises a dimension beyond its limit. A plan that only stops things is never rejected for quota.

### SR5 Reconciler

Session 1: `reconcile.go`, `reconcile_gate.go`, `reconcile_scale.go`. Session 2: `reconcile_util.go`, the names, the time parts of `T/structs.go`, and the model test (section 5.4).

**Formulas**

- Stops: `remove = |untainted without unknown| + |migrate| - count`.
- Placements: rescheduled now, plus lost ones up to `count`, plus `count - (|untainted| + |migrate| + |reschedule|)` with new names.
- Update limit: `count` without an update block or with nothing to replace or migrate; `max_parallel` without a deployment; 0 while paused, failed, with canaries in progress or with any unhealthy allocation; else `max_parallel - (allocations of the deployment not yet healthy)`, not below 0. Destructive updates now: `min(|destructive|, limit - placements inside the deployment)`.
- Canaries wanted: `|destructive| > 0`, fewer canaries than `canary`, not promoted.
- Deployment complete: nothing left to do, `healthy >= max(desired total, desired canaries)`, and promoted where canaries are used.
- Scale during a deployment: indexes from `count - ScaleAdded` up are outside the deployment.
- Reschedule: `next = fail time + delay`; constant, exponential (last * 2) or fibonacci (sum of the last two), at most `max_delay`, back to `delay` when the last run was longer than `max_delay`. Allowed when unlimited, or when `attempts in the interval < attempts` and `delay < interval`. Failures within 5 s share one evaluation.
- Disconnect: expiry = `last unknown + max_client_disconnect`. Client stop: `lost time + stop_after_client_disconnect + kill timeout`.

**Questions**

1. Write the counting table of `computeGroup`: for each input state of an allocation (running, failed, lost, unknown, reconnecting, migrating, canary, terminal on one side) in which set it ends, and whether each formula above counts it exactly once.
2. Where is a set used that differs from the set the count was taken from?
3. Does every map iteration that stops after `n` elements choose by a rule and not by chance?
4. Names: can two live allocations keep one index, and can a freed index stay taken?
5. Is `now` one value for the whole evaluation?
6. Can a group end in a state in which nothing happens any more (no placement, no follow-up evaluation, not complete)?

**Invariants:** running the reconciler again on its own applied result gives an empty plan (it converges). After convergence the live, known allocations number exactly `count`, with the names `0..count-1`, each once. Unavailable allocations during an update never exceed `max_parallel`. Counts are never negative. Exchanging the order of groups changes nothing.

### SR6 Generic and system scheduler

**Formulas:** system rolling update limit = `max_parallel` when the update block is rolling. Attempts per evaluation: read the constants and what counts as progress. An in-place update keeps ports and devices and re-checks the fit.

**Questions**

1. `tasksUpdated`: is every field that changes the running task in the comparison? Go through all fields of `TaskGroup`, `Task` and `Resources`.
2. In-place update: is the old allocation out of the fit check exactly once, and are count, spread and quota unchanged?
3. A failed placement: which blocked evaluations are created, and does every node that may take the work later wake one of them?
4. Downgrade to the old job version (canaries, failed deployment): which parts of the stack still hold the new version?
5. System jobs: nodes that become feasible, infeasible, ineligible, drained and disconnected; the queued counts and annotations.
6. Do `job plan` and the real run give the same numbers for the same state?

**Invariants:** placed + failed = asked, per group. The queued count equals what is missing. A system job has at most one live allocation per node and group. The annotations add up to the plan.

### SR7 Evaluation queues, plan applier, periodic

Session a: worker, broker, blocked evaluations. Session b: plan queue and applier, `UpsertPlanResults`, periodic.

**Questions**

1. Broker: at most one evaluation per job in flight; the priority order; the delay heap; nothing lost on nack, on the delivery limit and on a leader change.
2. Blocked: is an evaluation unblocked by every event that can make it placeable (class, quota, node, affinity partner, pool change), also when the event came between its snapshot and its blocking?
3. Statistics: do the sums over job, class and datacenter equal the blocked evaluations, and return to 0?
4. Plan applier: list every check of the scheduler and whether the applier repeats it (resources, ports, devices, cores, volumes, quota, `separate`, node status and eligibility). For each one that it does not repeat: what happens with two parallel plans?
5. The optimistic snapshot of the next plan: does it contain exactly what the pending plan will commit, also after a partial commit?
6. The shortcuts of `evaluateNodePlan` (`N/plan_apply.go:828`, `:861`): is every skipped check really not needed?
7. Periodic: missed launches, time zones and daylight saving time, `prohibit_overlap`, the launch after a leader change.

**Invariants:** what the scheduler places on an unchanged snapshot, the applier accepts completely. After any mix of parallel plans no node is over its resources and no port, core or device is used twice. Every evaluation ends in exactly one of: complete, blocked, failed, cancelled.

### SR8 Job scaling, autoscaler checks and strategies

Session a: from the check result to the count in the state. Session b: metrics, aggregation, strategies.

**Formulas**

- Target value: `factor = value / target` (target 0: `value`); nothing happens inside `[1 - threshold, 1 + threshold]`; `new = ceil(count * factor)`, from 0: `ceil(factor)`; then `max_scale_up` and `max_scale_down`.
- Threshold: when enough samples are in `[lower, upper)`: `count + delta`, `ceil(count * (1 + percent / 100))`, or a fixed value.
- Backlog: `ceil(value / target)`, down only when `value / (count * target) < 1 - threshold`. Pass-through: `trunc(value)`.
- A value measured over other instances than the desired ones is restated: `value * measured / desired * (1 - 1e-9)`.
- Several checks: up beats none, none beats down; within one direction the higher count wins. Then the count is cut to `[min, max]`.
- Quota ceiling: `desired + MaxAllocs(group)`. Oscillation: 3 changes of direction in 10 minutes suspend for 15 minutes.

**Questions**

1. Unit and population of every metric: per instance or total, over which instances, which window, and what a gap means.
2. Rounding: does a load exactly at the target keep the count? Can rounding alone produce an endless up and down?
3. In which order do dead band, step limits, min/max, quota and cooldown apply, and is it the documented order?
4. Does each cooldown start at the decision, at the write or when the target has settled? What does a leader change do to it?
5. `count = 0`, `min = max`, `min > current`, a missing metric, NaN, Inf, a negative value.
6. Is a policy object, shared between rounds, ever written?

**Invariants:** the new count is always in `[min, max]`. A higher value never gives a lower count. With constant total load the count reaches a fixed point within a few rounds. A failed or missing check never scales down.

### SR9 Node scaling

**Formulas**

- Nodes needed for unplaced work: sort by `CPU + memory`, largest first; first fit onto virtual nodes, pending nodes first.
- `add = min(max(blocked + headroom, needed for min), max - spec, max step - added in the pool, max nodes - pool total - added)`; `headroom = ceil(wanted - (free + pending free))`, `wanted = max(headroom_nodes, headroom_percent * nodes, reserve)`.
- `reserve` = the maximum over the lost datacenters of `their load in own nodes * weight / sum(weights of the others)`.
- Removal: `used / (nodes - 1) * 100 < 40` (default) for 10 minutes, 10 minutes after the last addition, one node per pool. Balance: move when `ready - pool ready * weight / sum(weights) >= 1`.

**Questions**

1. Does the packing accept what the scheduler would (reserved resources, lifecycle, cores, devices, constraints)? Compare `N/metrics_store_blocked.go:83` (plain sums over the tasks) with the lifecycle formula of SR1.
2. Is work that is reported in several datacenters counted once in the end?
3. Can adding and removing chase each other (headroom against `utilization_below`, reserve against balance)?
4. After a removal: does the drained work fit on the rest, by the scheduler's rules and not by the sums alone?
5. Pending nodes that never arrive; nodes that arrive in another class.

**Invariants:** the count stays in `[min, max]` and under the pool limit. With the added nodes, all work that caused them is placeable in the simulation. No addition right after a removal without a change of load. Work that fits nowhere never adds nodes for ever.

### SR10 Rebalancer, drainer, disruption, deployment counts

Reads phase 3a as merged. The controller loop, leadership and drain ownership stay with B25 and K2.

**Formulas**

- Fragmentation per dimension: `1 - largest free / sum of free`, 0 when nothing is free. A move is refused when one dimension grows by more than 1e-9 or the best gain is below `min_improvement`. Target: least free memory left, then CPU, then ID; `used + moved <= max_target_utilization * capacity`.
- Drainer: `min(|drainable|, healthy - (count - max_parallel))`.
- Disruption budget: `max(0, healthy - required - reserve)`, `reserve = min(remaining of the deployment, max(0, max_parallel - in flight))`.
- Deployment watcher: read and write down the counts for progress, failure and automatic promotion.

**Questions**

1. "Healthy" exists at least twice: `HasHealth` in the drainer, `HealthyForDisruption` in the budget. Make a table of every counter of healthy allocations and its definition.
2. Can drain, preemption, rebalancer and deployment together take more than one budget, because each counts from its own snapshot?
3. Does the plan of the rebalancer still hold when only a part of the moves is done?
4. `PlacementSim`: does it answer as the real scheduler does?

**Invariants:** at every step of a drain at least `min(healthy before, count - max_parallel)` allocations are healthy. The budget is never exceeded by any mix of the four. Repeated rebalancer passes on a quiet cluster stop.

### SR11 Whole simulation, documentation, closing

Runs the simulation of section 5.4 over everything, finishes the documentation table (section 6), repeats the harness on the fixed code, and writes the list of rules that the block plan's reviewers take as given (section 8).

## 4. Leads

Seen while this plan was written. **Read** = the code path was read and does what is described; no test shows it yet. **Suspected** = the place was seen, but whether the input can occur, or the effect, was not checked. The stage reproduces each lead with a red test first, or rejects it in writing. The list is a start, not the result: the files of section 10 were not read.

### 4.1 Confirmed by reading

| # | Place | What it does | Stage |
| --- | --- | --- | --- |
| 1 | `T/funcs.go:546,569,586`, `T/network.go:259` | `ParsePortRanges` accepts 65536 (`>` where the message says "must be <"), and the agent checks `reserved_ports` only with it. `SetNode` then sets bit 65,536 of a bitmap with 65,536 bits (`T/bitmap.go:44`): index out of range. The schedulers recover, so **every evaluation that ranks this node fails**. The plan applier's workers (`N/plan_apply_pool.go:101`) have no recover; whether a plan can reach them is only suspected (a node that registers again between plan and apply) and would stop the leader's process | SR1 |
| 2 | `S/reconcile.go:1074-1145` | The number of stops is counted without unknown allocations, "so they won't be stopped", but the names and the loops use the set that contains them. An unknown allocation can be stopped in place of a known one | SR5 |
| 3 | `N/drainer/watch_jobs.go:448,481` | `HasHealth` is true for unhealthy allocations too. They count as healthy, so more allocations are drained than `max_parallel` allows | SR10 |
| 4 | `S/scheduler_system.go:440-464` | After the first node on which a group fails, further failing nodes leave the loop before `addBlocked`. Only the first full node gets a blocked evaluation | SR6 |
| 5 | `S/device.go:95-107` | The offer is not checked for `assigned == count`. With a `${device.ids}` constraint fewer devices than asked can be returned | SR2 |
| 6 | `S/device.go:53,78` | Walks a map and replaces the offer on an equal score: the choice is random | SR2 |
| 7 | `S/feasible.go:1381` | Requests take devices greedily in map order. With a generic and a specific request the answer depends on the order, and it is cached for the node class | SR3 |
| 8 | `S/feasible.go:313-334` | The volume limit counts the volumes claimed on the node, not those of the same group or of the plan. A volume that is already on the node counts again. `NodeInfo` is dereferenced here, and checked for nil only later (`:350`) | SR3 |
| 9 | `S/propertyset.go:185` | Stopped allocations are taken without a terminal filter, existing ones with one. A failed allocation that is replaced is subtracted although it was never counted: `distinct_property` and spread count too low. *Phase 3b:* `PlacementSim.Group` runs the same code for blocked work, so its yes can be wrong the same way | SR2 |
| 10 | `S/propertyset.go:210-219` | The correction for "cleared and proposed" works only above 1; the branch for 0 cannot occur. One stop and one placement on a value differ from two and two. *Phase 3b:* as lead 9 | SR2 |
| 11 | `S/spread.go:64,189,199` | `lowestSpreadBoost` is never reset. The score of a value with target 0 depends on the nodes seen before. *Phase 3b:* the simulation asks one node at a time with a new stack, so it does not meet it | SR2 |
| 12 | `S/spread.go:186,291` | `sumSpreadWeights` adds up over groups and job versions. The spread of later groups weighs less | SR2 |
| 13 | `S/spread.go:80` | `SetJob` keeps the old job's spreads when the new version has none | SR2 |
| 14 | `S/spread.go:205` | A spread sum of exactly 0 is left out of the mean, which changes the divisor for that node only | SR2 |
| 15 | `S/spread.go:169` | Even spread ignores `weight`, and `(M - m) / m` has no upper bound | SR2 |
| 16 | `S/spread.go:290` | The details are stored per attribute. A job spread and a group spread on the same attribute collapse into the job's, but both weights count. Validation does not refuse it | SR2 |
| 17 | `S/stack.go:210` | The node limit raised for one group is not lowered for the next | SR2 |
| 18 | `S/rank.go:641` | Collisions compare job ID and group without the namespace; `distinct_hosts` compares it | SR2 |
| 19 | `S/rank.go:543,573` | After preemption the binpack score uses the usage with the victims still in it | SR3 |
| 20 | `S/preemption.go:761-788` | The second pass for the network stops when the bandwidth is met. It can drop the victim that holds the needed port | SR3 |
| 21 | `S/preemption.go:347,414,523,585,630,761` | Devices are chosen in map order, and sorts without a tie-break | SR3 |
| 22 | `S/preemption.go:173-192` | The `max_parallel` penalty does not count victims chosen in the same pass | SR3 |
| 23 | `S/context.go:299-301` | `append` on `tg.Constraints` of an object from the state: with spare capacity it writes into shared memory | SR3 |
| 24 | `S/context.go:293` | `SetJob` keeps the class results of the previous job version. *Phase 3b:* the simulation uses no class cache | SR3 |
| 25 | `S/reconcile_util.go:751` | `UnsetIndex` lowers a local copy. An index with two or more duplicates is never released | SR5 |
| 26 | `A/coordination.go:68` | The ceiling is `desired + fit`, but the usage behind `fit` holds only existing allocations. While some are pending it is too high by their number | SR8 |
| 27 | `S/reconcile_util.go:598` | One allocation with `max_client_disconnect = 0` (allowed by the validation) makes the function return an error; the caller then drops the timeouts of the whole group | SR5 |
| 28 | `S/generic_sched.go:988-996`, `T/structs.go:11329` | The reschedule policy is used before, or beside, its own nil check. Whether it can be nil there is suspected | SR5 |
| 29 | `A/demand.go:739` | The sort key is `CPU + memory`; reserved cores are not in it, so core work is packed as if it were small | SR9 |
| 30 | `N/blocked_evals_stats.go:110-116` | The sum over all groups is booked for every pair of datacenter and class. Sums over the pairs are too high (metrics only) | SR7 |

Added on 2026-12-22 from phase 3a and from the fix of lead 1:

| # | Place | What it does | Stage |
| --- | --- | --- | --- |
| 44 | `S/reconcile_gate.go`, `computeGateHold` | **A gated version can run without approval.** With count 1, when the only allocation is migrating at the first evaluation of the gated version, the dry run does not count its replacement as a change: no deployment is created and the new version is placed. Seen in a scratch test on the harness (not committed) | SR5 |
| 45 | `S/context.go`, class eligibility per group name | Extends lead 24, seen on the harness: when one evaluation places two versions of a job (a canary and a replacement with the version before, or a gated version), both share the results per node class. Version 0 was placed on a node it forbids; in the gate case the replacement was blocked with `computed class ineligible`. *Phase 3b:* a move is refused while a deployment runs or waits, which avoids it | SR3 |
| 46 | `S/reconcile.go`, `DesiredTotal` | A gated version that lowers the count while all allocations migrate at its first evaluation (3 to 1, 1 to 0): after the approval the deployment never succeeds, because `DesiredTotal` adds every migrating allocation. Seen on the harness | SR5 |
| 47 | `S/reconcile.go`, `S/reconcile_gate.go` | While a version waits for approval, a lost allocation is not replaced when the version lowers the count, or when the group has `stop_after_client_disconnect`. Seen on the harness. `job-specification/gate.md` promises the replacement | SR5 |
| 48 | `S/reconcile_gate.go`, `N/drainer` | A group that the waiting version removes is not migrated, so its allocation stays on the draining node (seen). The drainer also takes the count of the waiting version: a scale up can hold a drain until its deadline (read only) | SR5, SR10 |
| 49 | `N/deploymentwatcher/deployments_watcher.go:175,416` | `createUpdate` reads `allocUpdateBatcher` without the lock under which the step-down of the leader sets it to nil: a data race | B19 |
| 50 | `N/drainer/watch_jobs.go`, `N/eval_endpoint.go` | An allocation marked for migration that lost its evaluation is never stopped, and nothing clears the mark or gives it a new evaluation: a drain without a deadline hangs. Seen with `norca eval delete` while the eval broker is paused; with count 1 on every version, with a larger count since the fix of lead 42, because the mark holds its slot of `max_parallel`. A deadline or the next evaluation of the job ends it. *Phase 3b:* a move (`Alloc.Move`) writes the mark and its evaluation in one entry; when that evaluation is deleted the same happens, and `norca alloc move` then ends after 30 s with `it is marked to move, but did not stop` | SR10 |

Lead 42 is confirmed (a lab run stopped both allocations of a group of 2 with `max_parallel = 1`) and fixed on `main` (8d5b9ef75). Lead 1 is fixed on `main` (7d7d3cc8c). Lead 44 is fixed on `main` (bc750f614). It was worse than described above: a test showed that the plan applier is reached and the leader's process stops. The same comparison in `min_dynamic_port` and `max_dynamic_port` (`command/agent/command.go:420,424`) is fixed there too.

Small ones, also read: the port index is not released on some failure paths of `S/rank.go`; errors of `setJob` are ignored in both schedulers; `S/reconcile_util.go:573` takes `time.Now` instead of the evaluation's time; `Job.Scale` refuses `system` but not `sysbatch` (`N/job_endpoint.go:1231`); `N/metrics_store_blocked.go:83` adds up all tasks without the lifecycle formula.

### 4.2 Suspected

| # | Place | Question | Stage |
| --- | --- | --- | --- |
| 31 | `T/funcs.go:228` | `0 / 0` when a node has reserved all its CPU or memory: NaN passes the clamp, and a NaN that comes first is never beaten in the maximum | SR1 |
| 32 | `T/structs.go:4581` | `Superset` skips the core check when the node side has no cores | SR1 |
| 33 | `T/network.go` | The stochastic port search leaves out the last port of the range, the precise one includes it | SR1 |
| 34 | `S/rank.go:646`, `S/device.go:141`, `S/preemption.go:683` | Division by 0 with `count = 0`, device affinity weights of sum 0, 0 bandwidth | SR2, SR3 |
| 35 | `S/preemption.go:159` | `alloc.Job` nil | SR3 |
| 36 | `S/reconcile.go:996` | `updatingSpec` contains the in-place updates of **all** groups so far, and groups are walked in map order: whether a deployment is created may depend on the order | SR5 |
| 37 | `S/reconcile.go:1305` | `pickReconnectingAlloc` compares scores of two different evaluations | SR5 |
| 38 | `S/reconcile_util.go` | `uint(count) - 1` in the name index with `count = 0` | SR5 |
| 39 | `S/generic_sched.go:1101` | An annotation is used without a nil check | SR6 |
| 40 | `S/generic_sched.go`, `findPreferredNode` | Checks the current job, not the downgraded one | SR6 |
| 41 | `N/plan_apply.go:861` | The shortcut for in-place updates skips the fit check, and `AllocSubset` (`T/funcs.go:43`) compares only IDs. Can an in-place update carry more resources than the existing allocation? | SR7 |
| 42 | `N/drainer/watch_jobs.go:448` | Allocations already marked to migrate, but still running, count as healthy | SR10 |
| 43 | `A/evaluator.go`, `evaluatePolicy` | Writes min and max into a policy that is documented as immutable | SR8 |

### 4.3 Read and found sound

Not a proof, but no reason to start there: the quota change of a plan and the second check of the committed part, `ScaleJob` and `ScaleAdded`, the NaN, Inf and overflow guards of the five strategies, the reserve and balance arithmetic of node scaling, the planner arithmetic of the rebalancer.

## 5. How a calculation is checked

Reading alone is not enough for "checked". Each formula of section 3 gets at least one of 5.1 and 5.2; the pairs of 5.3 get the differential test.

### 5.1 Tables calculated by hand

The reviewer calculates the expected values **from the formula or the documentation, not from the code**, and writes the calculation into the test's comment. Each table contains 0, 1, the limit, the limit + 1, a missing value, and one ordinary case. Used for: all scores, even spread (all six cases), reschedule delays, update limits, strategies, quota, headroom and reserve, fragmentation.

### 5.2 Properties and fuzzing

Random inputs from a fixed seed that is printed on failure. Common properties, applied wherever they make sense:

| Property | Meaning |
| --- | --- |
| P1 deterministic | 100 runs on the same state give the same result. Go changes the map order on each walk, so this finds dependence on it |
| P2 order-free | exchanging nodes, groups, allocations or tasks in the input changes nothing; a seeded shuffle is held fixed |
| P3 conserved | what is added and then removed leaves the start value; parts add up to the whole |
| P4 finite | no NaN, no Inf, in the documented range |
| P5 no wrap | no unsigned value below 0, no `int` overflow at the largest allowed inputs |
| P6 monotone | more load, more collisions or less room never gives the better score or the lower count |
| P7 no overcommit | no node over its resources; no port, core or device twice |
| P8 accepted | the applier accepts a plan made on the same snapshot completely |
| P9 count | the group reaches `count`, never passes it beyond the update rules, and then stays |
| P10 no leftover | no result depends on an earlier evaluation, group or job version |

Go fuzz targets for the parsers and pure functions: `ParsePortRanges`, constraint comparison, `AllocsFit`, `ScoreFit*`, the delay functions, each strategy, `CapCount`. The normal test run executes the saved inputs only.

### 5.3 Two calculations of the same thing

| A | B | Must hold |
| --- | --- | --- |
| ranker: `AllocsFit` without devices + device assignment | plan applier: `AllocsFit` with devices | A accepts ⇒ B accepts |
| class cache on | class cache off | same feasible nodes |
| device feasibility | device assignment | the same answer on an empty node |
| `PlacementSim` (3a) | the real scheduler limited to that node | same feasibility, same scores |
| stored quota usage | recount | equal |
| quota check of the scheduler | of the applier | scheduler accepts ⇒ applier accepts |
| `job plan` | the real run | same numbers |
| packing of node scaling | scheduler on the added nodes | what was packed is placed |
| drain limit | disruption budget | the stricter one holds at each step |
| lifecycle sum in the scheduler | in the quota and in the blocked demand | equal |

### 5.4 The simulation

One test program without network and Raft: the state store, both schedulers, the real plan applier function and the quota accounting, driven by a list of random events. The events: register, change, scale, stop a job; a node joins, drains, fails, disconnects, reconnects; an allocation starts, becomes healthy or unhealthy, fails, finishes; a deployment is promoted, paused, failed; time passes; two evaluations run on the same snapshot.

- Time is a value of the simulation. Code that calls `time.Now` itself is recorded as a finding of kind "note", with a proposal how to pass the time in.
- After **each** event an independent checker, which shares no code with the scheduler, checks P7, the quota recount and the update rules. After the events stop, it checks P9 and that no evaluation is left over without a reason.
- A failing run is cut down to the shortest event list that still fails, and that list becomes the red test.
- Sizes: 5-50 nodes, 1-10 jobs, up to 200 events; many small runs find more than a few large ones.
- Limits: section 10.3 of the block plan (5 minutes per run, 24 vCPU in total).

SR0 builds it with register, scale, stop and node events. SR5, SR6 and SR10 add the events of their area. SR11 runs all of them.

## 6. Documentation against code

Every formula and default that `norca-doc` (`content/docs`) names is compared with the code. Differences found so far (`norca-doc` 714c435):

| Page | Documentation | Code |
| --- | --- | --- |
| preemption | a priority delta of **more than** 10 | 10 or more |
| job specification, `spread` | `weight` default 0, range 0-100 | default 50 (`api/tasks.go:310`), range 1-100 |
| `spread` | the weight is used for scoring | ignored for even spread (lead 15) |
| `spread` | the remaining allocations are spread among the other datacenters | one common bucket, no balance inside it |
| job specification, `migrate` | `count - max_parallel` healthy allocations keep running | unhealthy ones count too (lead 3) |
| quotas, autoscaler | scales up to the quota ceiling | can pass it while allocations are pending (lead 26) |
| job specification, `affinity` | ordering is lexical | integers, then floats, then lexical (`S/feasible.go:924`) |

Compared and equal: the number of scored nodes, two choices for batch, the 40 % example of the scale down, the tables of the backlog and target value strategies.

Each difference is a finding. It names which side is right (decision 4), and the correction goes to that side.

## 7. Output, fixes, estimate

**Output.** One file per stage in `design/code-review/` (`SR1.md` to `SR11.md`) in the format of section 8.2 of the block plan, with IDs such as `SR2-003`, and one row per stage in its `INDEX.md`. The file has one more part, "Checked formulas" (section 3). A finding names the block that owns the code, so the block's reviewer finds it.

**Fixes** follow D9 and D11: after the stage, on a branch of their own (`fix/<stage>-<topic>`), one cause per commit, the red test first. Three additions:

- A fix that changes a score or a count moves allocations in running clusters. It says so in the CHANGELOG, and the simulation runs before and after it.
- Several leads touch the same formula (11-16 in `spread.go`). They are fixed together, after the intended formula is written down, not one by one.
- A performance check with `S/benchmarks` for fixes in the node loop.

**Tests** stay in the repository next to the code they check; the harness goes into a test-only package (decision 3).

**Estimate**

| What | Sessions |
| --- | --- |
| SR0 harness | 1 |
| SR1-SR10 | 13 |
| SR11 | 1 |
| Reserve for re-checks | 2 |
| **Total** | **17** |

Longest chain: SR0, SR1, SR2 or SR3, SR6, SR7 or SR10, SR11; 7 sessions with SR7. The fixes are not in the numbers. Against it, the block plan gets shorter by roughly 5 sessions (section 8; a rough number, counted again with the block plan).

**Exit criteria**

1. Every formula of section 3 is in a "Checked formulas" table with its test.
2. Every lead of section 4 is reproduced, or rejected with a reason.
3. No open critical or high finding; medium ones are fixed or parked by the maintainer.
4. The harness passes P1-P10 with 1,000 seeds on the fixed code, within the time limits.
5. Every row of section 5.3 has a test.
6. The documentation table has no open row.
7. The list of rules for the block plan is written.

## 8. What the block plan does afterwards

| Block | Covered here | The block review still does |
| --- | --- | --- |
| B18 | all files of `scheduler` | changes since this review, the links (N18), and the checklist points not about results: logging, tracing, metrics names, API of the package. About 1 session instead of 3 |
| B07 | `funcs.go`, `network.go`, `devices.go`, `bitmap.go`, `alloc.go` and the listed parts of `structs.go` | the rest, and `Copy` and `Equal` of these types |
| B09 | `quota.go`, `scaling_*.go`, `node_scaling.go`, `rebalance.go`, `disruption.go` | the rest; validation messages and codec of these |
| B15, B16 | `UpsertPlanResults`, `state_store_job_scale.go`, `state_store_quota.go`, `events_quota.go` (their numbers) | transactions, indexes, events, restore |
| B19 | the counts of the drainer and the deployment watcher | leadership, batching, deadlines, retries |
| B21 | the calculation files of SR8 and SR9 | plugin protocol, config, parser, status, leadership. About 1 or 2 sessions instead of 3 |
| B25 | planner, snapshot, move | the controller loop, applier, leadership |
| S3 | worker, broker, blocked evaluations, plan queue and applier, periodic | the endpoints, garbage collection, heartbeats; of the covered files the locks and the leader change only |
| S4-S6 | the numbers in the scaling and quota hooks and endpoints | authorization, forwarding, FSM rules |

The block review takes the rules written by SR11 as "contracts used". It does not check the covered formulas again, unless a file changed since the commit named in the stage's file. The rebalancer blocks still run in their place.

## 9. When it starts

Phase 3a of the rebalancer changes `S/spread.go` (the fix c150eb841), adds `PlacementSim` to `scheduler`, and makes the planner use it.

- **Can run next to 3a:** SR0, SR1, SR4, SR5, SR8.
- **After the merge of 3a:** SR2 and SR10 (3a changes their files); SR3 and SR6 (3a calls their code, and their fixes would move under it); SR7 and SR9, which follow SR6 and SR3; and the `PlacementSim` row of section 5.3. `PlacementSim` drives the scheduler's own iterators, so findings there change its answers too. At the time of writing its uncommitted code resets `lowestSpreadBoost` itself: a workaround for lead 11 that goes away with the fix.
- **Phase 3b** builds on the scores and on `PlacementSim`. The user decided on 2026-12-22 to build it before SR2 and SR3; its plan says how each lead touches it. SR2, SR3, SR6, SR7, SR9 and SR10 start after its merge. Phase 3c is dropped.

A stage names the commit it read. If `main` changes one of its files before its findings are fixed, the changed part is read again.

## 10. What this plan has not read

Counted, but not read while the plan was written; no lead means nothing here: `worker.go`, `eval_broker.go`, `blocked_evals.go` with `_system` and `_affinity`, `plan_queue.go`, `periodic.go`, most of `csi_capacity.go`, the scaling hook, the deployment watcher, the controller, snapshot and move files of the rebalancer, the metric and aggregation files of the autoscaler, `annotate.go`, `csi_snmw.go`, `network_policy.go`, the first 310 lines of `generic_sched.go`, parts of `quota.go` and `scaling_check.go`.

No test was run for this plan, and no lead has a red test yet.

## 11. Decisions for the maintainer

1. **When does it start?** Recommended: SR0 and SR1 now, next to phase 3a; SR4, SR5 and SR8 in the order of section 3; the rest after the merge of 3a. The alternative, everything after 3a, is simpler but leaves the harness unavailable for 3a's own tests.
2. **Which leads are fixed before the review?** Recommended: only lead 1 (port 65536), because one wrong line in a client's configuration makes evaluations fail across the cluster, and the fix is small and certain. All others wait for their stage (D9).
3. **Do the harness and the property tests stay in the repository and in CI?** Recommended: yes; a short run with fixed seeds in the normal tests (at most 1 minute), the long run with random seeds on request.
4. **Which side wins when the documentation and the code differ?** Recommended: the documented meaning, because users rely on it, with two exceptions to decide one by one: the preemption delta (keep "10 or more" and correct the page) and the rest bucket of `spread` (balance inside it is a new feature, so correct the page).
