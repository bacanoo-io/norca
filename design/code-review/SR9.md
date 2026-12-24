<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR9 Node scaling

- **Stage:** SR9 of [scheduler-review-plan.md](../scheduler-review-plan.md)
- **Commit reviewed:** c9ef5864d. Branch of the tests: `review/sr9-nodescaling`, two commits, tests only
- **Reviewer:** Claude Opus 5.6, 2026-12-23, one session
- `A/` is `norca/autoscaler/`, `N/` is `norca/`, `T/` is `norca/structs/`

Read whole or in the relevant parts: the files of "Node scaling" in section 2 of the plan, `BlockedEvals.Evals`, the scaling of custom objects in the state, and of the operator (`norca-platform/nodescaler/operator`) the counts, the status and the scale down. Pages compared: `features/node-scaling/_index.md`, `nodegroup.md`, `configuration/autoscaler.md`.

## 1. Tooling

| Command (container, 2 CPUs) | Result |
| --- | --- |
| `go test ./norca/ -run TestFleet_` | pass, 8 s |
| the same with `NORCA_REVIEW_RED=1` | each finding SR9-001 to SR9-012 has a test that fails |
| the same with `-race` | pass, no race |
| `TestFleet_RandomSingle`, `_RandomMixed`, `_RandomOpen`, 600 seeds each | 0, 32 and 70 runs with work that waits for ever |
| `TestFleet_RandomAddAndRemove`, 100 seeds, with and without the reserve | pass, 1409 nodes removed |
| all tests of `./norca/autoscaler/`; `./norca/` with `Blocked\|NodeScaling\|NodeGroup\|ScaledGroup\|SampleCapacity` | pass |
| `golangci-lint --new-from-rev=c9ef5864d ./norca/` | 0 issues |

**The central test** is `N/node_scaling_fleet_test.go` (the harness) and `N/node_scaling_review_test.go`. The blocked evaluations, `collectBlocked`, the autoscaler with its loop, the cluster gauges, the schedulers and the plan applier are the real ones, in virtual time. Only the operator is written in the test: machines join some looks later, the node with the fewest allocations is drained and deleted, and a raise gives it back. Whether a new node would take the work is asked of the checker of the simulation, which shares no code with the scheduler. `NORCA_SCHED_SEED=n` runs one seed, `NORCA_SCHED_FLEET=n` runs n.

Limits of the harness: the operator does not check `distinct_hosts` before a drain (the real one does), a drain has no deadline, and the gauges are the mean of the last 4 samples.

## 2. Answers

1. **Does the packing accept what the scheduler would?**
   - CPU, memory, disk, reserved resources, lifecycle and cores: yes. The size in the demand is that of the scheduler for every allocation compared (over 14000 with 600 seeds, prestart, sidecar, poststop and cores among them).
   - One kind of work: yes. In 600 runs all of it was placed; 3 nodes in groups that grew had no work at the end, 544 were added.
   - Several kinds: the packing is right, but the scheduler puts them on the nodes another way. The rest is then given up (SR9-001).
   - Not known to the packing: devices (SR9-001), system jobs (SR9-010), the class per task group (SR9-011).
2. **Work reported in several datacenters** is counted once (`collectDemandItems`, by pool and task group). Read, and seen in the random runs with several datacenters.
3. **Can adding and removing chase each other?** Headroom and reserve against `utilization_below`: no, without the balance. With the balance, which is on by default: yes (SR9-004). For work limited by a port, a device or disk: yes, for ever (SR9-003).
4. **After a removal** the work fits by CPU and memory. By the other rules of the scheduler it may not (SR9-003).
5. **Nodes that never arrive:** those that were created count as joining until `join.slow_after`, then one more is asked for, as documented (read). Those that the provider refuses are asked for again at every look (SR9-002). **Nodes of another class or kind:** the work is stuck two minutes after they joined (SR9-001).

## 3. Formulas

| Formula | Place | Intended | Documented | Test |
| --- | --- | --- | --- | --- |
| order: CPU + memory, largest first | `A/demand.go`, `scaleForDemand` | **no**, cores are missing: SR9-008 | "the largest first" | `TestFleet_CoresAreSortedSmall` (red) |
| first fit on virtual nodes, those on their way first | `fitIndex`, `place` | yes; the flag for a node of its own: SR9-007 | yes | `TestFleet_PackedIsPlaced`: 5 of 1500 MHz on 4000 are 3 nodes |
| size: CPU by phase + cores * MHz of a core | `N/metrics_store_blocked.go`, `sized` | yes | yes | `compareSizes`, in every fleet run |
| nodes on their way = `status.joining` | `readDemandGroups` | **no**, SR9-002 | yes | `TestFleet_NoMachines` (red) |
| add = min(max(blocked + headroom, min - spec), max - spec, step, pool) | `apply` | yes; the pool is looked at too late: SR9-006 | yes | min and max in every fleet run; step in `TestFleet_Stuck`; existing tests |
| headroom = ceil(wanted - (free + free on their way)) | `apply`, `aheadWanted` | yes | yes | existing tests, `TestFleet_RandomAddAndRemove` |
| reserve = largest share of the load of another datacenter | `setPoolReserve` | yes | yes | `TestSetPoolReserve` (existing), `TestFleet_RandomAddAndRemove/reserve_true` |
| removal: used / (nodes - 1) < 40 % | `unneeded` | yes for CPU and memory | yes | `TestFleet_RemovalKeepsThePlace`: 3600 MHz are 30 % of 3 nodes, 45 % of 2 |
| balance: ready - pool ready * weight / weights >= 1 | `overShare` | the share yes, what may go **no**: SR9-004 | yes | existing tests, `TestFleet_BalanceTakesTheHeadroom` (red) |
| `distinct_property`: limit - used, for each group | `Restrict` | **no**, SR9-009 | "capped at the room each group has" | `TestFleet_DistinctPropertyOfTwoGroups` (red) |

## 4. Invariants

| Invariant | Holds | Test |
| --- | --- | --- |
| the scale stays in `[min, max]` | yes | every fleet run |
| what caused the nodes is placed | one kind of work: yes; mixed work: **no**, SR9-001 | `TestFleet_RandomSingle`; `_RandomMixed`, `_RandomOpen` (red) |
| no addition after a removal without a change of the load | **no**, SR9-003, 004. A single raise is possible when the work of another group moves in (2 of 100 seeds) | `TestFleet_AddAndRemove` (red), `_RandomAddAndRemove` |
| work that fits nowhere does not add nodes for ever | yes, by the stuck rule; it can buy some once (SR9-010) | `TestFleet_SystemJobTakesTheRoom` (red for the first purchase) |
| a scale does not climb without machines | **no**, SR9-002 | `TestFleet_NoMachines` (red) |

## 5. Leads

| Lead | Result |
| --- | --- |
| 29 | confirmed, SR9-008 |
| `metrics_store_blocked.go` adds all tasks without the lifecycle formula | rejected, fixed: it uses `TaskGroupQuotaResources`; compared in every fleet run |
| system jobs raise the scale | rejected: `BlockedEvals.Evals` leaves them out (read) |
| the patterns of datacenters differ from those of the scheduler | rejected: the same library (read) |
| `max_step` with machines that join at once makes work stuck | rejected, `TestFleet_Stuck/max_step_with_machines_that_join_at_once` |
| headroom and removal chase each other by their formulas | rejected without the balance; with it SR9-004 |

## 6. Findings

3 high, 7 medium, 2 low. All open.

### SR9-001 [high] Work is given up for ever when the first nodes did not take all of it

- Where: `A/demand.go`, `demandRun.stuck`, `raisedRecord`
- What: one record for a task group holds one node group, its scale and `JobModifyIndex`. When those nodes are ready and any of the work is still blocked 2 minutes later, no group grows for it until the job changes. That part of it was placed, that another group fits, that the maximum was raised or that the count changed is not looked at. Cases:
  - *Mixed work:* a node of 4 cores takes two allocations of 2 cores, and is packed so. The scheduler puts small work there first, one of the two fits, and the rest waits (seed 54: 3 to 5 of 10).
  - *Devices:* the packing does not know them. 4 allocations of 1 GPU: one node is added instead of 3, 2 wait.
  - *The wrong group first:* a group of arm nodes without a node yet has the fewest and grows. The amd64 group is then not tried.
  - *A system job on each node* leaves room for 1 instead of 2: a scale of 3 instead of 5.
  - *The maximum* is raised from 2 to 10 later: nothing happens.
  - *A scaled job:* the count goes from 3 to 6. Scaling does not change `JobModifyIndex`.
- Effect: service allocations never run, though the group may grow. The event says that a check fails, which is wrong here.
- Likely: 32 of 600 random runs with work of CPU, memory, cores and disk only; 70 of 600 with constraints and devices (a few of those are unverifiable work, which is documented). Every group with GPUs that needs more than one node.
- Test: `TestFleet_Stuck` (5 cases), `_RandomMixed`, `_RandomOpen`
- Fix: keep the record per task group and node group. Drop it when fewer allocations are blocked than when it was made, or when the count, the maximum or the pool limit changed. When nothing was placed, leave out only this node group (as `IneligibleGroups` does). Also count the devices of a node in `vnode`.

### SR9-002 [high] The scale climbs to the maximum while no machine can be made

- Where: `A/demand.go`, `readDemandGroups` (`pending = status.joining`), `A/nodegroup_health.go`, `unableReason`
- What: nodes that were asked for but not created are not in `joining`. With `Provisioned = False` for `Quota`, `NoCapacity` or `ProviderError`, or with the operator down, the next look sees no node on its way and adds the need again. One allocation waits, one node is enough: the scale goes 2, 3, 4, ... 20 in 19 looks (under 10 minutes).
- Effect: when capacity is back, the operator asks for all of them: 19 nodes for one allocation. Without a `scale_down` block they stay. Until then the group is never lowered, because its scale is not its ready nodes.
- Likely: every shortage of a zone or quota that lasts some minutes.
- Test: `TestFleet_NoMachines` (2 cases)
- Fix: `pending = max(joining, spec - ready)` when the operator has not yet handled the scale (`observedGeneration`) or reports `Provisioned = False`; slow nodes keep their rule. A group that is refused should count as degraded, so that a healthy group gets the work.

### SR9-003 [high] Nodes that are needed for a port, a device or disk are removed and asked for again, for ever

- Where: `A/scaledown.go`, `unneeded`; the operator's `Replaceable` looks at `distinct_hosts` only
- What: only the share of CPU and memory counts. 3 allocations with port 80 on 3 nodes at 5 %: a node is drained, its work has no place, the scale goes up again. The same with one GPU each, and with 15000 of 20000 MB disk.
- Effect: 12 removals in 4 hours, one each 20 minutes. Each stops an allocation that ran. The back-off exists only for the balance (`noteRaised`), and the guard against oscillation does not see it.
- Likely: a proxy or an inference service on a group with `scale_down`. The page says that the operator does not check other constraints; it does not say that this repeats.
- Test: `TestFleet_AddAndRemove` (3 cases), also seed 89 of the random run with disk
- Fix: remember each lowering. When blocked work raises the group within 30 minutes, do not lower it for some hours, longer each time, as `balanceOffFor`. Better, before lowering: check with `PlacementSim` that the work of the least busy node has a place.

### SR9-004 [medium] The balance takes a node of the headroom, which is bought again

- Where: `A/scaledown_balance.go`, `overShare` (calls `mayGo`, which does not look at the headroom or the reserve), `noteRaised`
- What: group a has 6 full nodes and a headroom of 2, group b has 6 empty nodes. For each node b can give, one of a goes first; the headroom raises a again after the cooldown. a: 8, 7, 8, 7, 8, ... 5 times. `noteRaised` is told of blocked work only.
- Effect: one node removed and bought for each node that b is too large, and the headroom is short for 5 minutes each time. It ends when b is at its minimum.
- Likely: several datacenters with a headroom or a reserve; the balance is on by default.
- Test: `TestFleet_BalanceTakesTheHeadroom`. The reserve goes the same way in the code, not run
- Fix: move the check of the headroom and the reserve from `unneeded` into `mayGo`.

### SR9-005 [medium] A dry run group takes the work from the groups that may grow

- Where: `A/demand.go`, the candidates in `scaleForDemand`
- What: groups with `enforce = false`, the default, are candidates like the others. Group a (2 nodes, enforced) and a new group b (0 nodes, dry run): `spread` gives the work to b at every look, and only an event is written. a stays at 2.
- Effect: adding a group as a dry run, as the page advises, stops the growth of its pool.
- Test: `TestFleet_DryRunGroup`
- Fix: pack for the enforced groups without the dry run ones; a second pass with all of them gives the decisions to report.

### SR9-006 [medium] Work goes to a pool that is at its maximum

- Where: `A/demand.go`, candidates against `apply`
- What: `max_nodes` is applied after the packing. A job with `node_pool = "all"` and two `spill` groups: the one in the full pool has the fewest nodes, gets part of the work at every look and may not grow. The scale of the other is 2 instead of 3.
- Test: `TestFleet_PoolAtItsMaximum`
- Fix: count the room of the pool in the `open` check, with what this look has added.

### SR9-007 [medium] Different jobs with nodes of their own do not share a node

- Where: `A/demand.go`, `vnode.exclusive`
- What: one flag for each virtual node. 4 jobs with 3 allocations each under `distinct_hosts`, 500 MHz each: 3 nodes are enough, the scale goes to 9, and 5 nodes stay empty. The same holds for different static ports (read). The page says "with its own kind".
- Effect: up to as many times the nodes as there are such jobs, when they start together or a datacenter is lost.
- Test: `TestFleet_JobsWithOwnNodes`
- Fix: keep the set of jobs (or groups) and of static ports on the virtual node.

### SR9-008 [medium] Work with cores is packed as if it were small (lead 29)

- Where: `A/demand.go`, the sort in `scaleForDemand`
- What: 5 allocations of 3 cores and 5 of 1000 MHz fill 5 nodes of 4000 MHz. The cores are not in the key, the small work goes first and shares a node: a scale of 6, one node empty.
- Effect: more nodes than needed, 1 in 5 here; nothing waits.
- Test: `TestFleet_CoresAreSortedSmall`
- Fix: sort by the largest share of a node (CPU with cores, memory, disk), which also ends the sum of MHz and MB.

### SR9-010 [medium] The room that system jobs take is not counted

- Where: `A/demand.go`, `readDemandGroups` (`size = status.allocatable`)
- What: a system job takes 500 of 4000 MHz on each node. For 3 allocations of 3800 MHz 3 nodes are bought; none can take them.
- Effect: nodes bought for nothing, once for each job version, and too few for work that shares (SR9-001).
- Test: `TestFleet_SystemJobTakesTheRoom`
- Fix: subtract the system jobs whose datacenters, pool and class match the group from the size of a virtual node.

### SR9-011 [medium] A group of the wrong kind grows for a job with several task groups

- Where: `N/metrics_store_blocked.go`, `ineligibleNodeGroups`; `ClassEligibility` is one answer for the whole job
- What: task group g needs amd64, task group any does not. The arm class is eligible for one of them, so it counts as eligible for g. The arm group grows to 3, one node stays empty, and g is stuck.
- Test: `TestFleet_ClassOfAnotherGroup`
- Fix: check the constraints of the task group against the nodes of the group, as `NodeDevicesSuffice` does for devices.

### SR9-009 [low] The room of a `distinct_property` counts once for each node group

- Where: `A/packing.go`, `Restrict`; `left` in `scaleForDemand`
- What: limit 3 in a datacenter, 1 placed, 4 wait, two groups in the datacenter: 4 nodes are bought instead of 2.
- Likely: two node groups in one datacenter and pool, and more work than the limit allows.
- Test: `TestFleet_DistinctPropertyOfTwoGroups`
- Fix: count `left` by the value of the property.

### SR9-012 [low] A group whose disk is not reported never grows

- Where: `A/demand.go`, `readDemandGroups`
- What: `disk` is optional in `status.allocatable` and `spec.node`; without it the size is 0 MB, and every group of a job asks for at least 10. The event says "0 MB".
- Test: `TestFleet_DiskIsNotReported`
- Fix: an unknown disk does not limit; or make it required in the schema and on the page.

## 7. Not checked

- The operator was read, not run; no lab. That the real one behaves as the one in the test (12 removals in 4 hours) is an inference.
- `admission.go`, `cluster_apm.go`, the threshold checks of a group and `scaled_groups.go`: read only.
- The windows of `spec.schedule`, the expanders `fill`, `priority` and `weighted`, and `max_nodes_counts`: existing tests only.
- Failures of the leader: `raisedFor` is in memory, so a new leader buys for stuck work once more (read).
- Scale: at most 3 groups and 40 nodes each. The limit of 5000 units a look only delays (read).
- Work that is partly larger than the maximum is marked as unhelped as a whole, which holds the policy of its task group (`apply`, `noHelp`); read, no test.

## 8. Rules that later stages may rely on

- The size of blocked work is that of the scheduler, with lifecycle and cores.
- Work in several datacenters is asked for once.
- The scale stays between the minimum and the maximum of the group.
- Without the balance, headroom, reserve and `utilization_below` do not chase each other.
- Do **not** rely on: work that is placed after its nodes joined, or a removal that leaves the work a place.

## 9. Decisions

1. SR9-001 and SR9-003 could both use a placement check on a hypothetical node instead of more rules in the packing. Recommended: first the small fixes (records, back-off), then the check.
2. SR9-012: is the disk of a node optional?

## 10. New

- The allocation of a drained node is stopped although its replacement has no place (seen in `TestFleet_AddAndRemove/static_port`: 2 of 3 run until the node is given back). That is the part of the drainer, SR10.

## 11. Review of the fixes

- **Reviewed:** `fix/sr9-nodescaling`, 482e542aa..b5c67e12e, 18 commits; the diff before `fix9.md`
- **Tests:** branch `review/sr9-fix9`, one commit on b5c67e12e (1c401fb40), tests only: `N/node_scaling_limits_test.go`, `A/scaledown_review_test.go`. The tests of open findings run with `NORCA_REVIEW_RED=1`

| Command (container, 2 CPUs) | Result |
| --- | --- |
| `./norca/autoscaler/`, `./scheduler/simtest/...`, all tests | pass |
| `./norca/ -run TestFleet_`, with the new tests | pass, 33 s |
| `./norca/ -race -run 'TestFleet_\|NodeScaling\|Blocked'` | pass, no race, 185 s |
| `TestFleet_RandomLimits`, 150 seeds | pass, 567 nodes asked for |
| `golangci-lint`: `./norca/autoscaler/ ./scheduler/` from 482e542aa, `./norca/` from b5c67e12e | 0 issues |

### Commits

| Commit | For | Verdict |
| --- | --- | --- |
| df5a355e5 | 001 | ready; SR9-014 and the text of SR9-017 can follow |
| 104fae992, 6ed6c15ca, b5c67e12e | tests | ready |
| a13f8f3df | 002 | ready |
| e5f6a1c32 | 003 | **change:** SR9-016; SR9-015 needs a decision |
| d2117a8ae | 005 | **change:** SR9-013; the cost in SR9-017 |
| 157d214b7, 85b750709, a67279719, 8e218aa6d, f70f6a534 | 010, 011, 004, rounding, move | ready |
| ef74d991f, 2463acdb6, b681ec6ea, 956ab36ff, 77ff80441, 6ebb09cd6 | 006 to 009, 012, spreads | ready |

### Findings

**SR9-013 [medium] A dry run group takes a part of the reserve of the others, or all of it.** `A/reserve.go`, `setPoolReserve`; `A/scaledown_balance.go`, `overShare`. Older than the fix, but what d2117a8ae promises does not hold here.
- 4 full nodes in dc1, a group in dc2, `reserve_datacenter_loss`: 4 nodes in dc2. With a dry run of the same weight in dc3 they are 2. With one of weight 9, or one that waits for its nodes, it stays at 1. If dc1 is lost, its work has no place.
- Two reasons: the dry run counts in the weights, and one group that is degraded, short or of unknown use ends the reserve of the whole pool (`return`).
- Test: `TestFleet_DryRunAndReserve`, `TestFleet_DryRunChangesNothing` (4 of 25 seeds).
- Fix: leave dry runs out of `setReserves` for the enforced groups, and count only groups of the same kind in the shares of `overShare`. Tried: both tests pass, the second with 120 seeds. What the dry runs themselves report as a reserve needs a pass of its own.

**SR9-014 [medium] A group that was repaired stays given up when it has no node left.** `A/demand_raised.go`, `judge`. The same before the fix.
- The image is broken, 3 nodes are bought in vain, the scale down takes them away, a person repairs the image: 3 allocations still wait after 2 hours. Only a new version of the job or a higher maximum helps. With nodes left the operator replaces them, and the record is cleared by the first placement (read, not run).
- Test: `TestFleet_RepairedAfterScaleDown`.
- Fix: keep in the record what decides the nodes (class, datacenter, provider, parameters; not the replicas), and try again with one node when it changes.

**SR9-015 [medium] One allocation that cannot move keeps the whole group from shrinking.** `A/scaledown_moves.go`, `immovable`. New with e5f6a1c32.
- 5 nodes at 5 %, one allocation bound to `a-1`, the other 8 can run on any other node: it stays at 5, 3 would do. Before, it went down to 1 and the bound allocation lost its place, so the new behaviour is the safer one.
- Only the node that the operator would choose is looked at. The reason is told once, as an event `ScalingNodeBlocked` in the stream; the status of the object says nothing. Way out by hand: `norca.scale.protect = "true"` on that node (read).
- Test: `TestFleet_OneImmovableAllocation`.
- Fix: the servers name the node that may go, or the operator skips nodes whose work has no place. At least a condition in the status, and the way out in the documentation.

**SR9-016 [low] A failed canary deployment keeps the node though its work has a place.** `whyStays`, `ErrNotCurrentVersion`. The status of the deployment does not matter there, so it lasts until the job gets a new version, and by SR9-015 it holds the whole group. The scheduler would place the earlier version on another node (`downgradeNonCanary`).
- Test: `TestImmovable_CanaryDeployment/failed`.
- Fix: keep the node only while the deployment is active; else check the version that the allocation has.

**SR9-017 [low] Two small ones.**
- For a dry run pool with the balance the placement check runs at each look: 460 of 480 looks, 2 when enforced (counted with a temporary counter). At 10000 nodes that is 0.7 to 1.5 s each 30 s, by the numbers of the author. `staysFor(over)` comes before the test of `lastDown`. By reading, the same happens to an enforced group while the executor holds the action. Fix: the cheap tests first.
- When one group is given up and another is at its maximum, the event says only "every group that could take the work is at its maximum". Before, it named the group that was given up. Fix: add those reasons.

### Answers

1. **Waiting for ever.** The record goes when an allocation is placed, the limit rises, the job changes, or nothing was blocked for 10 minutes. A new leader reads it from the status: 12 leaders in an hour bought nothing more. A changed group: SR9-014. A removed group: its record stays in memory for at most 10 minutes (read).
2. **Buying round after round: no.** 10 allocations that no node of 3 groups can run bought 10 nodes: 4, 3 and 3. Six new versions of a job, while the idle nodes were still there, bought nothing. By reading, the worst case for each job version is the whole need once, 4 single nodes more in that group, and 5 in each further group.
3. **Refusal.** Capacity that returns after 1, 4 or 30 minutes: exactly the 2 missing nodes (before: 6 to 10). A scale set by hand while the provider refuses stays.
4. **The check before a removal** holds no lock and not the leader loop; it reads a snapshot in the demand loop, which waits for it. The snapshot is older than the drain by one reconcile of the operator, so work that arrives in between can take the place (read, rare). It asks the checks of the scheduler, a full quota included: a move frees its own usage. Spread is only a preference, and preemption does not count. Budgets are left to the drainer.
5. **Dry run:** the scale of a dry run never changed, and "would scale to" is written as an event on the object (read). What it changes for others: SR9-013.
6. **The 5 more unverifiable runs** of 600: six seeds came (48, 258, 376, 504, 543, 585) and one went. In all six the same work was unverifiable before, next to other work that was given up and is placed now. No new work waits.
7. **Limits:** 3 to 6 groups in 2 pools and 3 datacenters, with new leaders and a refusing provider. `min`, `max`, `max_nodes`, `max_step` and the maximum of a window held at each look.

### Not checked

A real operator or provider; the minimum of a window and `max_nodes_counts` in the random fleets; dry runs that have nodes in `TestFleet_DryRunChangesNothing`; the times at 10000 nodes; more than 100 records in a group.

## 12. Review of the second and third round

Judged: norca `b5c67e12e..3c0bd326c` and norca-platform `53b4e14..70ea830`, as one diff each. Tests: branch `review/sr9-round3` (from `3c0bd326c`, local). They need the tag `nodescaler` and a `go.work` with both repositories.

### Commits

| Commit | Result |
|---|---|
| norca `eb6db712d`, `ad44007c4`, `28c5220aa`, `678750c55`, `410365b13`, `96953e83c`, `78105b80e`, `c34e85336`, `61510c80a`, `54f9da84c`, `3c0bd326c` | ready |
| norca `3acf60dd2` | ready; SR9-023 (low) can follow |
| platform `05b929c` | ready; SR9-021 (low) can follow |
| platform `22c0386`, `1a061f3`, `40a0003`, `70ea830` | together: ready after SR9-022. `22c0386` alone does not protect the work |

### Findings

| No. | Severity | Where | What |
|---|---|---|---|
| SR9-022 | medium | platform `APINodes.Unplaced` | Batch work that the drain stops and that ends without a failure counts as "left", but the servers do not place it again: the job is `dead`, with no blocked evaluation. A deletion waits for it, a replacement keeps the old node with `RollBlocked`, and a scale down is vetoed, although nothing waits. By reading, this ends only when the job is collected or changed. A kill by a drain is not marked as failed by the client, so this is the usual case. Real server: `batch-exit0` and `batch-partly` (one of two had finished before). Fix: count only work whose job still has a blocked evaluation, or leave out a job that is `dead`. |
| SR9-025 | medium, was there before | scheduler `shouldFilter` | The other side of SR9-022: batch work that is stopped at the deadline of a drain, without another place, is taken as done and never runs again, also when the node is given back. "The work starts on it again" is true for service jobs and for batch work that failed. Needs a decision, outside this package. |
| SR9-021 | low | platform `nodesToChoose` | When the list does not count, the operator chooses freely and the drain stops work without another place. The node now stays, the work is down for 1 to 4 looks for each try. It repeats at 10, 20, 40 minutes up to 6 hours when the clock of the operator is more than 10 minutes ahead, or an operator does not follow the list; the group is then not lowered at all. Fix: refuse, not ignore, a list for the wanted scale that is too old. |
| SR9-023 | low | norca `3acf60dd2` | The template changes while empty nodes of the old one are still there, and they are not replaced. The last one is lowered and raised again every 41 looks for ever: the raise cancels its removal, so no new node joins that could be judged. No node is bought, one empty node stays. |
| SR9-024 | low | norca, `ScaleDownHeld` | The condition stays `True` when the group is set to `enforce = false`. |

### Answers

- **Two programs together.** The real Reconciler, autoscaler and schedulers ran on one state. Normal, clock 9 minutes ahead, clock an hour behind: the node of the pinned work is never chosen. Clock 11 minutes ahead, list ignored (as by an older operator), operator away for 30 minutes, a person who sets 3: the node stays, SR9-021. 240 random runs at the first heads and 30 at the last ones, with failed writes (0, 20, 50 %), new leaders and clocks up to 5 minutes apart: the pinned work was never down.
- **An operator that is really older** has no check after the drain. With `supports` left behind the instance is deleted and the work is lost (seen at `05b929c`, which acted the same). There is no released version, so I count it as low.
- **Work left.** Right on the real server: a service job, failed batch work, a job scaled to 0, stopped, or moved by a change, `system` jobs, finished batch work. Wrong: SR9-022. A placed but pending allocation counts as placed (read).
- **Rights.** Without `read-job` in a namespace its allocations are left out of the answer without an error, so that work is not protected (read). `nodegroup.md` asks for the right in every namespace.
- **New node of a replacement that is given up.** One is bought and it goes again 4 looks later; no second one in 8 hours with the autoscaler running.
- **Memory of a node.** It ends when the work is gone or elsewhere, or the template or the generation changes. It does not end when only a place comes up: the node stays outdated and `RollBlocked` stays `True` until a person acts, or the hard limit (read). Say so in the documentation.
- **Hard limit.** The node goes and `WorkStopped` names the work (read, tests of the author pass). With `max_surge = 0` stopped work does not hold the node.
- **Deletion.** It waits as long as the work has no place; the work is down and the machine is paid for meanwhile. `status.deletion.waiting` names it.
- **`ScaleDownHeld`** ends when `min` is raised, the block is removed or the selector is `empty`. 1 status write and 1 event in 8 hours.
- **Schedule window.** `nodegroup.md` promises "lowered a node at a time, whatever its use". The group now stays above the maximum when no work can move. The code is right, that paragraph has to name the exception.
- **Endless trials.** No purchase loop: 96 changes of a label in 8 hours, also A/B, bought nothing while an empty node was there. With the group at 0 one change gives one trial node.
- **3.6 s on the leader.** It runs in the loop for blocked work: that waits, by 3.6 s for each pool that is checked in the same look. The schedulers, and a loss of the leadership, do not wait. `Stop` does (read).
- **Schema.** An object with the old schema and unknown status fields are both valid.

### Runs

At `54f9da84c`: random fleets, limits and dry run with 100 seeds, autoscaler with `-race`, lint of autoscaler and scheduler: clean. At the last heads: operator tests with `-race`, placement simulation, `TestDrainer_NodeGivenBack`: pass.

Not checked: the 150 seeds of the round before, random headroom and spread targets below 100 % as a test of their own, the full `./norca` package, a real provider, a token with fewer rights on a real server.

## 13. Review of the fourth round

norca `3c0bd326c..d206dd94b` (4 commits), norca-platform `70ea830..3713948` (3). Tests of this review: local branch `review/sr9-round4` (`952ce9516`, on `d206dd94b`).

| Commit | Result |
|---|---|
| norca `7cb6215cc` check as a package | ready |
| norca `cedd3c184` `Node.DrainPlan` | ready for one node at a time; SR9-026 before nodes go together |
| norca `9ebf2c89d` old node first | ready |
| norca `d206dd94b` dry run ends `ScaleDownHeld` | ready |
| platform `fbfc21b` asks before a drain | ready together with SR9-026; SR9-027 can follow |
| platform `7b86311` list that is too old | ready |
| platform `3713948` batch work at a drain | ready; merge with `fix/scheduler-round2` (`7c8c7ce35`), see SR9-025 |

### Findings

| No. | Severity | Where | What |
|---|---|---|---|
| SR9-026 | medium | norca `Node.DrainPlan`, used by the deletion and by `max_unavailable` above 1 | Nodes that go together are promised the same place. The answer for the second node does not count the work of the first one, which drains and is still on it. The drain then stops work without a place. Numbers below. |
| SR9-027 | low | platform `APINodes.Unplaced` | It looks for a newer allocation of the same name. In a group that was already below its count (quota or `distinct_property` full) the scheduler gives the freed place to another name. As many work as before, but the operator takes the node for one that left work. A replacement is given back, a deletion waits until the group is full. 46 of 1029 random drains meet the rule (counted with the rule rewritten in the test, not with the operator). Fix: subtract the newer allocations of the group, whatever their name. |
| SR9-028 | low | norca `drainPlans` | The two slots of a server are shared by all tokens with `node:read`. Someone who asks for slow plans all the time keeps the operator at 429. After 5 minutes a replacement is canceled with `DrainNotChecked` (read, not run). It never becomes a "yes". |

### Same rule as the real drain

The plan was made on a snapshot, then all allocations of the node were marked and the real schedulers ran. "Wrong" compares the working allocations of each group before and after.

| Fleets | Runs | Right | Wrong "has a place" | Wrong "none" |
|---|---|---|---|---|
| all marked at once (as at the deadline) | 1029 | 1026 | 1 | 2 |
| one at a time (as `max_parallel` 1 or a budget) | 1029 | 1026 | 1 | 2 |
| preemption on | 1029 | 1020 | 1 | 8 |
| host and CSI volumes, 3 to 6 nodes | 2705 | 2685 | 16 | 4 |

The fleets have batch, system, colocate, separate, `distinct_*`, quotas, devices, ports. The 16 wrong answers with volumes all lose one of two or three allocations: the other one took the place first, so it is the packing and not the volumes. The 8 with preemption are the documented limit. A disruption budget itself was not run, only the order it causes. The first version of my count said 47 wrong; that was the count by name of SR9-027, not the plan.

### Several nodes together (SR9-026)

Share of the runs in which two or more nodes were drained and work was stopped without a place. The fleets are small and rather full, so real ones will see less.

| | Now | Count the draining nodes | One after the other |
|---|---|---|---|
| 2 nodes | 34 of 293 (11.6 %) | 3 of 261 (1.1 %) | 2 of 261 (0.8 %) |
| 3 nodes | 55 of 243 (22.6 %) | 6 of 218 (2.8 %) | 3 of 220 (1.4 %) |

**Proposed:** the server first simulates the places of the allocations that are still on draining nodes, then those of the asked node, and reports only the latter. No change of the API or the operator. The answer gets slower by that work and keeps its 10 seconds. One gap stays: a node of an edge group that got its yes and first leaves the load balancers is ineligible but does not drain yet, so it is not counted. One after the other is a little better but makes the deletion of a group as long as the sum of its drains.

### Answers

- **Rights**, with real tokens over HTTP: none, unknown and `read-job` alone get 403, for an unknown node too. `node:read` gets only `Hidden {"no_place": 2}`. With `read-job` in `default` one is named and the other is counted. Management sees both. Unknown ID and prefix: 404, only with `node:read`. `?stale` gives the same. Another region: 400, "every region is its own cluster", nothing is forwarded. ACL off: names everything, as the other endpoints (read; the drain test ran with ACL off).
- **What can be inferred.** `Hidden` and `Unchecked` give a `node:read` token the number of foreign allocations without a place, or not looked at. That is the agreed "number and kind". Reasons come only from the job's own rules, its own quota and its volumes. A `separate` or `colocate` rule that names another namespace says whether such work is there; its placement failures say that already.
- **A cut answer** says how many were not looked at, not which. It is enough for the operator: with something without a place it is a no, otherwise an error. For people the documentation says "only an answer with 0 is complete". Naming them is not needed.
- **429, timeout, older server.** None becomes a yes. A server at `3c0bd326c` answers 500 "UUID must be 36 characters" for the path, also for a node that does not exist, and 403 without the right; the operator reads both correctly. 404 is only an unknown node.
- **Load.** 3000 nodes, 300 jobs without a place, two plans all the time on 3 CPUs: 60 new jobs were placed in 0.26 to 0.31 s against 0.15 s alone (one sample; the first run alone took 11 s, right after the start of the server, and is left out). All 4 plans were cut, 34 calls refused. The operator does not ask with `stale`, so the plans run on the leader and take up to 2 cores there. No stall was seen.
- **Deletion.** `nodegroup.md` gets "All nodes of the group take no new work at once" (fix9, section 8). Missing: what it means. Work that is held runs on, but an allocation that fails for good, a new version or a higher count finds no place on these nodes, and blocked work of other jobs cannot use them (read). Add: "Until the group is gone, work that has to be placed again needs a node outside the group."
- **SR9-025: the author is right.** I ran the drain on a real server with `d206dd94b` picked onto `e6067df62` (no conflict), with exit codes. Killed at the deadline: waits, and runs again when the node is given back. Exit code 0 before the kill: neither. On `fix/sr9-nodescaling` alone the killed work is still lost. My old list was wrong because the test sent no exit codes.
- **SR9-021 to 024.** The real operator with the planner never stops the pinned work now, in any of the 7 cases (before: 1 to 4 looks for each try) and in 120 random runs with failed writes and new leaders. The fleet tests, with the red ones, pass.

### Runs

Operator, drainplan, autoscaler and the endpoint with `-race`; lint of drainplan and autoscaler: clean. Not run: the full `./norca` package, the `api` module, lint of `./norca`, a rolling replacement with `max_unavailable` above 1 with the real operator (the rate is from the planner and the schedulers), 429 against the real operator.

## 14. Review of the fifth round

norca `d206dd94b..87b724d87` (3 commits), norca-platform `3713948..cd0fbf7` (3). Red tests: norca-platform, local branch `review/sr9-round5` (`review_sr9_test.go`, run with `NORCA_REVIEW_RED=1`).

| Commit | Result |
|---|---|
| norca `94c2af1cd` work of nodes that go first | ready; SR9-036 can follow |
| norca `99d5edbb2` queue | ready |
| norca `87b724d87` speed-up | ready |
| platform `3351bfd` mark of an edge node | ready; SR9-035 can follow |
| platform `86adc74` other names | **change: SR9-034** |
| platform `cd0fbf7` waits through 429 | ready |

### Findings

| No. | Severity | Where | What |
|---|---|---|---|
| SR9-034 | medium | platform `otherNames` | Work that the drain stopped is missed. `g[2]` failed 10 s before the drain and waits for its reschedule delay. The drain stops `g[0]`. `g[2]` is replaced 20 s later and takes the place that was found for `g[0]`. `g[2]` had ended before the drain, so its replacement counts as "another name": `Unplaced` is empty, the instance is deleted and `g[0]` waits for a node. This is a likely way to lose a place after a "yes". Only a failure after the start of the drain is covered now. Fix: a name whose earlier allocation ended as failed or lost was in use, whenever that was. Shown with the real `Unplaced` on made-up API answers, not on a real server. |
| SR9-035 | low | platform `drainForDeletion` | The wait for a late mark depends on the order of the instances. The later node of the list got its yes; at the next look the earlier one is asked before the loop comes to the mark that is missing, and both get the same place. It needs the minute of the earlier node to end within the 5 to 10 s of the mark. Fix: look for late marks before the loop. |
| SR9-036 | low | norca autoscaler `whyStays` | When many nodes drain, each check of a node ends after 10 s, and a look goes on to the next node, up to 5. So one group can hold the look for 50 s, and the next group again (read). The work of the draining nodes is the same for all of them. Fix: end the check of the look at the first node that ran out of time. |

### Answers

- **Speed-up.** 46106 questions in 3000 new random clusters, before and after half of the nodes drain, 7847 with work without a place: the same allocations and kinds each time. In 2 the shown reason or number of nodes differs (`cpu` on 3 instead of 4 nodes; `cpu` instead of `distinct_property`). Only the text is affected.
- **Drain comparison** at the new heads (the same 1500 seeds as before, so that the numbers compare). One node: 1026 of 1029 right, unchanged. Two nodes: 3 of 260 (1.2 %, was 11.6 %). Three: 4 of 218 (1.8 %, was 22.6 %). The numbers of the author are confirmed. With 1500 new seeds: one node 1055 of 1058 right (2 wrong "has a place", 1 wrong "none"); two nodes 5 of 242 (2.1 %), one after the other 5 of 243 (2.1 %); three nodes 9 of 225 (4.0 %), one after the other 3 of 223 (1.3 %).
- **The mark that never comes.** Bounded. A node that is down is not waited for in a deletion. When writing the mark fails, or the load balancers do not let go, the node is drained after `drain_deadline`, counted from its own start now. Until then no other node of the group is asked for. The worst case is a deletion of edge nodes whose clients do not answer while the servers still see them as ready: one drain deadline for each (read).
- **429 up to the hard limit.** Visible: `Rolling` says it, with one event. The replacement keeps its place in `max_unavailable` and its new node, and the group is not scaled down meanwhile, as in every replacement. Scaling up goes on (read). A group without a hard limit waits as long as the servers are busy.
- **Queue.** In order, bounded by 8 and 5 s, ends at shutdown; 20 s of the operator cover 5 + 10. Ten requests at a time from one token still fill it; the result is a longer wait and no wrong answer.
- **500 draining nodes.** It ends. 3000 nodes, 500 draining with 4 allocations each, all of different jobs, one of the four without a place, 3 CPUs: 18.4 s without the limit, cut at 10.0 s with everything unchecked. That is smaller than the case of the author, since different jobs share no result. The operator goes on as drains end. Drains without a deadline whose work has no place never end, and hold the answers for the whole region as long (read): name that in the documentation.
- **Edge node of a deleted group.** Its time to leave starts with its own yes, and it is not asked again. Right.
- **SR9-027.** With the real `Unplaced` on 1000 fleets: 34 false holds by name, 4 now, none let go while work is missing. These fleets have no failure shortly before the drain, so they do not see SR9-034.

### The tests that join both repositories

Worth keeping: they found SR9-021 and show the 429 and the nodes that go together with the real programs.

- `drain_plan_random_test.go` needs no operator: into norca, `norca/`, without the hook, as a measurement that is skipped by default.
- `node_scaling_operator_test.go`, `zz_two_test.go`, `zz_unplaced_test.go` (with proper names): into **norca-lab**, for example under `cases/nodescaler`, with a script that copies them into a norca checkout, writes the `go.work` and runs them with the tag `nodescaler`. They use private test helpers of the package `norca`, so they compile only there; norca itself should not depend on norca-platform. They also need the hooks in `node_scaling_fleet_test.go` (branch `review/sr9-round4`), which belong into norca.

### Runs

norca-platform `nodescaler/...`, drainplan, autoscaler and the endpoint with `-race`: pass. Fleet tests and the real operator (7 cases, 30 random runs, 2 and 3 nodes together, 60 looks of 429): pass. Not run: the full `./norca` package, lint, a real edge node with a late mark.

## 15. Review of four commits of the joined branch

`fix/scheduler-round2` at `ba6e7ca42`. Red tests: norca, local branch `review/sr9-round6` (`c3067dbb8`, run with `NORCA_REVIEW_RED=1`).

| Commit | Result |
|---|---|
| `ad34bfa56` use counted for each interval | ready |
| `dda7af836` target of 0 percent | ready; SR9-039 can follow |
| `c72f76e01` system jobs, trial node | **change: SR9-037** |
| `e6067df62` new version of stuck work | ready |

### Findings

| No. | Severity | Where | What |
|---|---|---|---|
| SR9-037 | medium | `needsBareNode` | **The trial node never goes again.** It is bought to see whether the system job runs there. When it does, the system job counts as use, and a group with one node goes down only at a use of 0. One job that is too large beside an agent costs 1 node with 1 group and 20 nodes with 20 groups; all are still there after 8 hours, also when the job is stopped. Before the commit: none. The test of the author checks how many are bought, not that they go. **With SR9-038 fixed alone it becomes a loop:** what the node told is forgotten when it goes, so each new job tries again. With a trial fix of SR9-038: 16 new jobs, one each half hour, bought 16 nodes; one each 5 minutes 23 nodes in 8 hours; a new version each half hour 17. Fix both together: keep in the status of the group which system jobs ran on its last node, for the same template and the same versions of these jobs, and take their room off while the group is empty. |
| SR9-038 | medium, was there before | `unneeded` in `scaledown.go` | A group on which a system job runs never gets to 0, whatever its `min`: with one node only a use of exactly 0 counts. With a light agent 5 nodes go to 1 and stay. With one of 30 % two nodes stay at 2, as its share is counted as work that has to move. Fix: the use of system jobs does not count, or at least a group whose nodes have no other work counts as unused. |
| SR9-039 | low | `preferByJob` | The datacenter with 0 percent is still offered when no other one is below its share. Example: `dc1` 0, `dc2` 50, `dc3` 50, and `dc3` has no group or is full: for 5 of 10 allocations the expander chooses between `dc1` and `dc2`. The scheduler puts `dc1` last. Fix: leave the ones with 0 out of the fallback, unless there is no other. |

### Answers

- **Use for each interval.** With the same number of nodes the result is the old one: largest difference 9e-14 nodes in 10000 random cases, below the rounding tolerance. An interval in which one of the three gauges is missing is left out as a whole; before, each gauge had its own mean. No interval at all is "not known", as before, so a new leader without samples does nothing new (read).
- **Trial node, how often.** One for each blocked task group and node group. A new leader each 11 looks buys none. New versions buy none while the node stands. 5 jobs at the same time bought 5 nodes in one group, 4 of them were left.
- **0 percent.** Beside 30 for another one: 3 and 7 of 10. Alone: the others share evenly. Beside an even spread over 4: 4 each in the other three. All at 0: all are offered, so the work gets its nodes. Nodes without the attribute do not matter: node scaling reads only spreads on the datacenter, which each node has. The comment "whatever the other blocks say" is not exact: beside a spread of weight 99 that wants `dc1`, a 0 of weight 1 does not make it last in the scheduler (read). Such a job contradicts itself.
- **A version that can run now** is still tried: driver repaired and a new version at look 31, one node at once, the other 2 or 10 four looks (2 minutes) later. A new version while healthy nodes join costs no delay. A version that cannot run costs one node each time, although empty nodes of the last try are there; `max` bounds it.
- **Drain question and veto.** A node with only system jobs has nothing to move, so the drain plan never holds it (read). The trial node stays because of its use, not because of these.

### Runs

New seeds 700000 to 700149 at `ba6e7ca42`: random single, mixed and open fleets: no work waits, 0, 23 and 22 empty nodes of 126, 600 and 590. Adding and removing with each combination of balance and reserve: 3896 nodes removed, no group went up more than once after it went down. Limits and dry run: clean. Packages autoscaler, metricsstore, drainplan pass; lint of autoscaler: clean. Not run: the real operator on this tip, `-race`, the full `./norca` package.

## 16. Review of the sixth round of fixes (SR9-034 to 036)

Read at norca `aa8e2a9e1`, norca-platform `f4fca0f`, norca-lab `5506fe3`. Red tests: norca `review/sr9-round7`, norca-platform `review/sr9-round7`, run with `NORCA_REVIEW_RED=1`.

| Commit | Verdict |
|---|---|
| `a90e9d5` | Fixes SR9-034 at the time of the drain. SR9-042 to 044 are left, none blocks |
| `f4fca0f` | Ready, the red test of SR9-035 passes |
| `f5ab69039` | Has to change: SR9-041, a regression |
| `6f3e4837e`, `aa8e2a9e1` | Ready |
| lab `5506fe3` | Ready |

### SR9-041 (medium, regression of f5ab69039): one slow group holds the scale down of all pools behind it, for ever

`staysFor` says that a group without time is checked at the next look. But `scaleDown` deletes `unneededSince` for each group that stays, also for this one, so it waits `unneeded_for` again. The slow group in front waits just as long, and both are due in the same look again, always in the same order (pools by name).

Two pools with one unneeded group each, the first with work that gets no answer in time, the second with empty nodes, 2880 looks of 30 seconds (a day): 261 looks were late, and the second group was never lowered. With the late mark switched off it is lowered. No event and no condition tells of it. The test of the commit calls `staysFor` directly and so does not see it. It needs a check of more than 10 seconds each time, so a large region.

Fix, tried: in `scaleDown` keep `unneededSince` when the group stays only because the look was late. The second group is then lowered. By reading, not tried: a slow group in front that is due at each look (`unneeded_for` of 30 seconds or less), or about 20 slow groups with 10 minutes, still hold the rest. A group whose check was late should come last in the next look.

### SR9-042 (low): the answer changes when the servers forget the allocation that was lost before the drain

g[2] is lost 10 minutes before the drain and replaced after it, g[0] waits. Right after the drain the node is held. The servers collect the lost allocation after an hour, about 10 minutes before the drained one. In that time g[2] looks like a name that was never used, and the node may go while g[0] waits. Only a deletion holds a node that long. Shown with the list of allocations as it is then, not with a run of the collector; `allocGCEligible` lets a stopped one go.

### SR9-043 (low): a scale after the drain began is not a new version

The comment of `otherNames` says that a higher count is known by the version of the job. A scale keeps the version (`Job.Scale`). Count 2, scaled to 3 after the drain began, g[2] gets the place, g[0] waits: the node may go. As many run as before the drain, so nothing is lost against then, but the node could have been given back for the third. Older than this round.

### SR9-044 (low): needless holds of a deletion that do not end by themselves

1. A name counts as in use when any of its earlier allocations ended for another reason than "not needed". After one rolling update, a lower and a higher count, the free name is not free until the old ones are collected. Only the last one before the drain should count.
2. When the drained allocation itself is collected, its version is not known and the answer is 0 for ever, also when a free name gets a place later.

Proposal for 042 and 044 together: at the first look after the drain, write the version and the names in use into the status, as is done with the allocations, and decide with these.

### Answers

- **Does each hold end?** Replacement: yes, the node is given back after a minute and asked again after 10 minutes, and the hard limit ends it. Deletion: not by time. It ends when the group runs its count, the job changes, or with the policy `terminate`. A needless hold needs a full quota, and then it can last as long as the quota is full. The status names the work.
- **Count lowered and raised before the drain:** right (except SR9-044). **Registered again as a new version:** held, right.
- **run.sh:** no secrets, no local paths. No copied file and no temporary directory is left after success, a wrong flag, SIGTERM and SIGINT. A file that is there already is not touched (exit 2). `go.mod` and `go.sum` stay as they were. The container has Go 1.27.4 and the checkouts want 1.27.5, so I ran a copy with that one line changed.

### Runs

Own red tests of SR9-034 and 035 pass, the enumeration of the author gives 0 of 2020 wrong. Real operator, 1500 clusters: 1028 drains, none let go while work is missing, 11 held without need. The other real-operator tests pass. `-race` of autoscaler, drainplan and operator passes, lint has no issues. `TestFleet_RandomLimits`, `TestDrainPlan_Random` and `TestDrainPlan_Several` pass with 900 seeds.

## 17. Review of the fixes of SR9-037 to 040 (fix/scheduler-round2 at `1afbfc32a`)

Red tests: norca `review/sr9-round8`, run with `NORCA_REVIEW_RED=1`.

| Commit | Verdict |
|---|---|
| `3e531deec` (038) | Ready. SR9-046 is a question of intent |
| `b4f30ec01` (037) | Has to change: SR9-045 |
| `4c491a2de` (039) | Ready (read) |
| `32584ecff` (040) | Ready (read) |

### SR9-045 (medium, new with b4f30ec01): one job that waits buys a node again and again, for ever

Work is given up while the group has a node, and `isKeptOut` is noted with what that node tells. When the node is gone, `judge` asks `isKeptOut` again, now with only what the status keeps. When that is less, the answer turns to "not kept out", the record starts again, one node is bought, and so on. One job with 4 allocations, one group, 8 hours, nodes made:

| Case | ba6e7ca42 | 1afbfc32a |
|---|---|---|
| The system job reserves a core (`cores`): the MHz of a core is known only with a node | 4, two of them stay | **24**, 4 at once, then one each 21 minutes |
| The system job never gets past `pending` on the client | 1, stays | **23** |
| The system job is the 101st of the status | not run | **23** (with 100: 1) |

With `cores` the first 4 nodes were bought at once before this commit too: an empty group does not count the room of such a job.

Proposal, not tried: end `keptOut` only when something changed, not when less is known: keep with the record which system jobs (with `JobModifyIndex`) kept the work out, and start again when one of them is gone or has a new version. Keep the MHz of a core in `status.systemJobs`, so that an empty group counts the cores too.

### SR9-046 (low, new with 3e531deec): `utilization_below: 0` holds a group no more

0 is allowed by the schema. Until now it kept a group as it is, also with empty nodes. Now a group of 3 without work goes to 0 (3, 2, 1, 0 in 40 minutes). Either leave the new rule out at 0, or say so in the documentation.

### SR9-047 (low, older, by reading): the last seconds of a system job are cut off

The drain ends as soon as the system allocations are told to stop, not when they have stopped. `Detail` of the operator leaves them out, so the instance can be deleted at the next look. An agent that needs longer for its last logs, or a volume that is still to be unmounted, may lose that. It is so for each node that goes; now it also meets the last nodes of a group.

### Answers

- **Real work counted as system work:** no. Only the types system and sysbatch of the allocation's own job count so; a service, a batch job and a plugin that runs as a service hold the group. All nodes have to be known. A sysbatch allocation that runs is waited for up to `drain_deadline`.
- **Back from 0:** yes. A service of 3 that fits beside the system job gets 3 nodes in the first look, and all of it is placed.
- **101:** those in the status stay, further ones are left out, and then SR9-045.
- **When an entry is forgotten:** system job stopped, purged or changed, template changed. A smaller waiting job is compared with the room afresh, so the entry does not hold it. An entry can stay untrue when the machines change without the template (an image under the same name, the configuration of the client). The work then waits until the system job or the template changes; `rolling.generation` is part of the template and is the way out. Worth a sentence in the documentation.
- **Older snapshot:** right by reading and by the test of the author. A record given up before has no `keptOut` and waits as it did.
- **My two buying tests with a new version of the system job each 2 hours:** 5 nodes for 5 versions, with 16 jobs and with 16 versions, and 0 at the end. As documented.
- **RandomOpen 50707:** the integration worker is right. The same result at `ba6e7ca42`. With 50 rounds in place of 5, two more nodes are added and all work is placed. So the test has to leave out work that was given up after `maxVain` rounds. The rule itself gives up work here that would fit; that is documented, and one seed in 1000.

## 18. Final review of the area "drain by the operator"

norca-platform `9b92d4e`, norca `e3631ea8c`, norca-lab `a678c08`, against norca-platform main `53b4e14` and norca `c9ef5864d`. Tests: norca-platform `review/sr9-round9`, the red ones with `NORCA_REVIEW_RED=1`.

**Verdict:** 2db12de and 9b92d4e go back for one small thing (SR9-049, a regression). 9bd94b6, 7c752754a, e3631ea8c and lab a678c08 are ready.

### 1. The sentence

"What decides is written down before the drain, and the instance goes when nothing runs on the node, or when a named limit is over."

- **First half: not as it is written.** `drain` reads what decides before the drain, starts the drain, and the status is written at the end of the look. When that write is lost, nothing is kept (SR9-048).
- **Second half: holds after a drain.** The limit is `drain_deadline` and 5 minutes, or the hard limit of the node. It does not hold for a replacement that waits without a drain (SR9-049), which has no limit unless the node has a hard limit.

### 2. Worse than main?

One thing: SR9-049. Main does not look at all whether drained work found a place and deletes the instance as soon as the drain is complete, so also the worst case of SR9-048 is what main always does.

A deletion of a group can now be held by work without a place, where main went on. That is intended, and it is told (see 4).

### SR9-049 (low, regression of this round: 2db12de and 9b92d4e): a replacement for age can wait for ever, and does not say for what

In the phase `emptying` the operator waits for `isEmpty`, which now counts also what was told to stop and has not stopped. A client that never reports the stop (a container that cannot be killed, on a node that is ready) keeps the old instance. Shown: `max_node_age` of 10 days, no hard limit, 2 instances for a scale of 1 after 9 more days. Main deletes the old one. The condition `Rolling` says only "replacing <node> (age, emptying)".

A long sysbatch run holds it in the same way. That is intended, as for batch work, but it is not named either.

Proposal: in `emptying` wait for what was told to stop only as long as after a drain (`drain_deadline` and 5 minutes), and name in `Rolling` what is waited for.

### SR9-048 (low, older than this round): a lost status write after the start of a drain

The operator restarts, or loses its lead, between the start of the drain and the write of the status. If the drain is complete before the next look:

| Way | What the next look does | Result |
|---|---|---|
| Scale down | Takes the node again and drains it a second time | The servers give the drain a new start, so the work that the first drain stopped is not seen any more: the instance goes though the work has no place |
| Replacement | Is still in `leaving`, drains it a second time | The same |
| Deletion | Sees the drained node and does not drain again | The node is held. What was kept is gone, so a group with a free name holds it until its count is full |

If the drain still runs at the next look, its start stays, the free names are read later, and names that got work by then do not count as free: that errs to the held side. The same second drain was in f4fca0f (by reading). A form that makes the sentence true: write the phase and what is kept first, and start the drain at the next look, as the deletion does with `isKept`.

### 3. Restart and older objects

- Restart or new leader after the status was written: right, all of it is in the status, for all three ways (test of the author).
- Between the drain and the write: SR9-048.
- An object of an older operator without `before` (by reading): nothing is kept, so each drained allocation needs a successor of its name. A scale down and a replacement give the node back, a deletion holds it. No node goes wrongly. The old field `drained` is ignored. An older operator that reads the new status holds as well.

### 4. Can an instance stay for ever, paid for?

| Way | For ever? | Visible why? |
|---|---|---|
| Scale down | No, the node is given back and stays in the scale | `ScaleDownBlocked` |
| Replacement with a drain | No, given back; the hard limit ends it | `RollBlocked` |
| Replacement that waits for an empty node | Yes, without a hard limit (SR9-049) | Only "emptying" |
| Deletion, work without a place | Yes, while the group runs less than its count | `DeletionBlocked` after `drain_timeout`, with the work, the full quota and the policies that end it |
| Deletion, an allocation that never stops | No, `drain_deadline` and 5 minutes | `status.deletion.waiting` |

A group that lacks more than 16 names is always held (the names above that count as work that ran). On the safe side.

### Runs

- Own random histories through the real calls `Before` and `Unplaced` (collected, failed, lost, replaced, count changed, several allocations of a group on the node, the status written and read in between): 40000, none goes while work is missing, 1490 held without need, 27965 held rightly.
- Real operator with the real schedulers, 1500 clusters: 1028 drains, none goes wrongly, 6 held without need. The other real-operator tests pass.
- SR9-041: my red test passes with 7c752754a. `-race` of `nodescaler/...` and of the autoscaler passes, lint of the operator has no issues.

## 19. Last look at the drain by the operator

norca-platform `9b92d4e..25add11`, norca `fb698d14b`, norca-lab `a678c08`. Tests: norca-platform `review/sr9-round10`.

**Verdict:** 51f2e60 and 25add11 are ready, no regression. One older hole of the same kind stays open (SR9-050, low). It is one line.

### 1. SR9-048: each call goes wrong once

4640 runs over scale down, replacement and deletion. In each run one call to the servers (each status write, Detail, Drain, SetIneligible, SetEligible, CancelDrain, Unplaced) is refused, or done without an answer. The operator goes on, or stops there. It is a new operator at each look. The drain ends after 1 or 3 looks, the work has a place or not, and the scale is raised again or not. `Before` and the calls for the load balancers were not made to fail.

| | 9b92d4e | 25add11 | 25add11 with the line of SR9-050 |
|---|---|---|---|
| Drained a second time while its work waits | yes | only SR9-050 | none |
| Instance goes with work that has no place | yes | only SR9-050 | none |
| Out of service, and the status does not name it | yes | only SR9-050 | none |
| Drained and not in the status | most runs | 8 runs, deletion only (below) | the same 8 |

**SR9-050 (low, older, also on main by reading): the answer of a drain is lost in the first look of a scale down.** `scaleDown` returns on the error before `res.removal = m`. The write at the end of the same look then removes `status.removal`, with the mark that `drain` had just stored. The servers drain the node.
- The work has no place: the node is taken again and drained a second time, and the instance goes (the harm of SR9-048).
- The scale is raised again: the node stays out of service, paid for, and nobody gives it back.
- When the operator stops at that moment it is right, as the last write is missing too. So it is a timeout of one call, not a restart.
- Line: `res.removal = m` after `m.Phase = phaseLeaving`, before `r.drain`. Tried in a copy: the three rows above are empty and the other tests of the operator pass.

**Deletion, 8 runs, no harm found (older, by reading):** when `Detail` fails in `takeOut` and answers a moment later in `drainForDeletion`, the node is drained without the question whether its work has a place, and the status does not name it. The next look finds the drain, and work without a place holds the instance.

Leader change: `writeStatus` asks for the lead, so an operator that lost it starts no drain. Not covered: the lead is lost between that write and the drain (by reading, a very small window).

### 2. SR9-049: does anything still wait for ever?

| Waits for | Limit |
|---|---|
| Work told to stop, all three ways | `drain_deadline` and 5 minutes. After a drain from its start, without one from the last change of the allocation. A client that goes on reporting would move that; its attempts to stop a task end (by reading) |
| A running sysbatch, replacement without a drain | none, intended, named in `Rolling` |
| Running service or batch work, replacement for age without a hard limit | none, as before, named in `Rolling` now |
| Deletion, work without a place | none, known (section 18), named |

### 3. Runs

- My red tests of 048 and 049 pass. The one of 048 now loses the write after the drain.
- 40000 random histories: 0 go while work is missing, 1490 held without need, 27965 held rightly (as before).
- Real operator with the real schedulers, 1500 clusters: 1028 drains, 0 wrong, 7 held without need (6 before, with an older norca). The other real-operator tests pass, 100 random runs.
- `nodescaler/...` with `-race`: pass.

### 4. Worse than main

Nothing found. One more status write for each drain.

## 20. Final review of the node model and the trials (feat/node-scaling-model `133d998e9..ef7181a99`)

**Result: not onto the joined branch yet.** One high regression (SR9-051) and the rights (SR9-052) go back. The rest goes to the open list.

### 1. Findings

**SR9-051 (high, regression against `133d998e9`): one node that is not like the others stops the whole group, for ever.**
- The newest sound node alone is the model (`nodeModel.renewed`). A driver that is not detected counts as sound (`isSound` looks only at detected drivers), so a machine whose driver did not start becomes the model after one minute. The answer is then a sure "no", and a sure "no" gets no trial.
- Fleet: 3 nodes, the newest without its driver, then a job of 6. `ef7181a99` buys 0 nodes, 5 of 6 wait; `133d998e9` buys 5 and all run. The same with a newest node that is another sort of machine (an attribute differs).
- It does not heal: `node.CreateIndex < next.index` ends the search, so the good nodes are not looked at after the bad one is gone either. Looked at for 25 hours after its removal, also with a new leader: 0 bought. Only a newer node or another template helps, and nothing buys the newer node.
- An unhealthy driver (detected) is right: 5 bought. A first node that shows its driver late is right too, 0 to 10 looks late.
- Proposal, not tried: the "no" of the model is sure only when no other ready, sound node of this template would take the work as an empty node (the same question to the scheduler, one per computed class). Otherwise it is in doubt, and one node on trial is bought. The healthy newcomer is then the model.
- Red test: `TestFleet_OneNodeIsDifferent`, local branch `review/sr9-round11` (norca). It passes on `133d998e9`.
- `c9ef5864d`: not run, its tests have no fleet. By reading, it knows no model of a group.

**SR9-052 (medium, has to be decided before it goes on): who may read a NodeGroup reads the nodes.** Shown with a server with ACLs:

| Token | NodeGroup | Node |
|---|---|---|
| `namespace "*" { object "norca.io/NodeGroup" { capabilities = ["read"] } }` | shows the meta set by users and the path of a host volume, also in the event stream | permission denied |
| `namespace "*" { policy = "write" }` | permission denied | not tried |

- In it: all attributes and meta but `unique.*`, so cloud and Consul/Vault facts, versions, meta of users; paths of host volumes; CIDR and interface of host networks; attributes of drivers. Not in it: SecretID, HTTP address, links, IPs of the resources.
- **An address is in it by mistake:** `norca.alloc_migrate.address` (IP and port of each client with TLS). The scheduler's own rule for what is unique (`HashIncludeMap`) names it, `kindOfNode` does not.
- UI: the object page prints the full status. `operator debug` takes it only with `-event-topic`. A snapshot has the state anyway. The CLI prints the status.
- The scheduler does not ask for the paths, the host network blocks, or the driver attributes (by reading `feasible.go`): they can go. Attributes and meta cannot be cut to what jobs ask now, as a missing one would be a false "no".
- Proposal: (1) leave out what is not asked, and use the scheduler's own rule for what is unique; (2) `Get` and `List` leave out `status.nodeModel` for a token without `node:read`, as is done for the content of a release revision, and events never have it; (3) `UpdateStatus` keeps the stored model when the writer did not send it, or an operator without `node:read` erases it, as it writes the whole status back. If the user rather accepts the reading, it has to be in the documentation of the right.

**SR9-053 (medium, worse than before, open list): without `scale_down` a group gets one useless node each day.** A trial is bought although the empty node of the last one is still there. Broken driver, 5 days: 6 nodes and growing up to the maximum; before: 4, and no more. A machine that never joins: the scale goes to 4 in 3 days and stays. With `scale_down` the node goes again. Idea: no trial while an empty node of the same template stands there.

**SR9-054 (low, open list): each node that joins makes a new model.** The meta of the operator (`norca.instance`, `norca.request`, `norca.created_at`, `norca.cert_expires`) and the address of SR9-052 are one node's own. 21 nodes: 22 models written instead of 1, each one a status write and an event, and the kept answers of the group are dropped. The cost is small (see time). It goes away with (1) of SR9-052 and these keys.

**SR9-055 (low, open list, by reading):** a look does not check its context: `Stop` waits for it, and after a lost lead it may still write (the writes have a CAS). The sums of the kinds contain the environment and stand in the status (48 bits: a weak secret could be guessed offline).

### 2. The seven questions

1. **The sentence holds for buying.** 24 runs of 5 days (broken driver, never joins, no capacity; with and without scale down; quiet, a new leader each 10 minutes, a model that changes each 10 minutes, a system job deployed each 10 minutes): every trial is one node and 24 hours after the last one. The status brings a new leader through each of these. What fails is the other side: work that a new node would take gets none (SR9-051).
2. **Copied rules:** none left that answers yes or no. The packing still counts by its own arithmetic (size, cores, devices, static ports, distinct_property); it decides only how many. The 2 nodes that stay empty (seed 11) are bought once in 30 minutes and are of the kind of SR9-053.
3. **The rows that buy more:** 247 to 274 and 95 to 114 confirmed, and the author is right. Seeds 25, 33 and 48 place 12, 2 and 10 allocations more, and in the runs of 4 hours seeds 25, 48 and 58 place 8, 8 and 4 more: work that waited for ever before. Two fleets buy 2 less. Seed 11 buys 2 for nothing.
4. **Time**, 200 kinds, 20 groups, 10 system jobs, 2 CPUs: 1000 nodes: first look 130 ms, next 15 ms; 5000 nodes: 175 and 22 ms. A node joined in each group: 158 ms. A system job deployed: 138 ms, so each deployment is a first look, and that is no trouble. The look has its own goroutine and a snapshot, no lock of the state or the plan applier (by reading). There is no limit in time; only 5000 kinds with 100 groups come to 13 s and more (the author's number, not repeated).
5. Rights: SR9-052.
6. **Status:** the model has 5 KB with 100 attributes; at most 100 records. The operator of norca-platform copies the whole status and writes with CAS, unknown fields stay (by reading). Not run: a snapshot of an older version, the generated codec, the size of 100 records.
7. **Real operator** `6bff60b` with `ef7181a99`: all pass. 1500 clusters, 1028 drains, 0 wrong, 7 held without need; 100 random runs of node scaling.

### 3. Runs

`./norca/autoscaler` with `-race`, `NodeSim` in `./scheduler`, `TestFleet_*` and `TestNodeScaling*` in `./norca`: pass. The whole package `norca/norca` was not run.

## 21. Second look at the node model: the corrections (`2065b0d5c`)

**Result: the branch stays out of the package.** Two regressions are left (SR9-056, SR9-057), against `133d998e9` by test and against `c9ef5864d` by reading. As there is no further round of patches, the joined branch goes without `feat/node-scaling-model`. Red tests: local branch `review/sr9-round12` (norca), `TestFleet_FirstMachineHasNoDriver` and `TestFleet_JobsOfOneForm`; both pass on `133d998e9`.

### 1. Findings

**SR9-056 (high, regression; what is left of SR9-051): one sick first machine stops a group for ever.** The group is at 0. The driver of its first machine is never detected, each later machine is right, and a job of 4 waits.

| | `133d998e9` | `2065b0d5c` |
|---|---|---|
| without `scale_down`, 3 days | 4 bought, 3 of 4 run | 1 bought, 0 run |
| with `scale_down`, 3 days | 4 bought, 3 of 4 run | 1 bought, goes after 20 minutes, group at 0, 0 run |

- The only kind that the group showed says a sure "no", and a sure "no" gets no trial. The kind stays in the memory of the leader when the machine is gone.
- A new leader forgets it: with `scale_down` the group then goes on, 24 hours after the first trial. So two leaders decide differently on the same state. Without `scale_down` the new leader reads the sick node again and nothing changes.
- With a second, sound node in the group SR9-051 is closed.
- `c9ef5864d`, by reading: nothing is known of a group without nodes, so it buys all 4 at once, as `133d998e9` does.
- Tried in a copy: a "no" is in doubt while no node shows any kind. Then the group with `scale_down` goes on after 24 hours. The one without does not, and 3 unit tests that expect the sure "no" of an empty group fail (`TestDemandClass_NoGroupHasTheClass`, `TestDemand_IneligibleGroupIsNotGrown`, `TestDemand_Rules`). So it needs a ruling, not only a line.

**SR9-057 (medium, regression): two jobs of one form get one answer.** The kind of work has neither the job nor its meta, but the answer depends on them for `distinct_property` (counted for each job) and `colocate` (whether the job selects itself, by its meta).
- `distinct_property` on `${node.datacenter}`, limit 1: job a has its allocation and waits with two more, rightly. Job b of the same form asks for one: it gets a's "no" and waits for ever. `133d998e9` buys its node; `c9ef5864d` counts for each job too (by reading).
- The other order buys right for a limit, and one node in vain for `colocate`. Alone, each job is right.
- It was in `ef7181a99` too; I did not see it in section 20.
- Tried in a copy: when `AsksAboutOthers`, the job ID, the name of the task group and both metas go into the kind. One line; both cases are right, and the autoscaler package and `TestFleet_*` pass.

**SR9-058 (medium, worse than `133d998e9`, open list): only five kinds.** Work that only the sixth kind takes waits for ever.
- 6 or 8 sorts with one node each, work for the oldest: 0 bought; before: 3. Up to 5 sorts: right.
- 15 nodes that each differ in one attribute (`memory.totalbytes`), the 5 newest of another sort: the work that the 10 others take gets nothing. Then the most common sort is not among the five. How often attributes differ between machines of one type was not looked at on real hosts.

**SR9-059 (medium, worse than `133d998e9`, open list): it buys for a kind that is not made any more.** An old kind stays a sure "yes" under the same template. 6 jobs of different sizes that need the old sort: 24 nodes bought in vain (4 for each job, once); before: 4 in all. A new leader stops it when no old node is left.

### 2. The six questions

1. **Section 20:** 051 closed only when a sound node is there too (056). 052 closed: `Get`, `List` and the event stream carry nothing of a node; the UI and the CLI use the same endpoints, the debug bundle the same stream (by reading). 053 closed: no further node while an empty one stands there, 5 days. 054 closed for the keys of the operator; a meta of the user with a value for each node still makes a kind for each. 055 closed: nothing is written after the context has ended; one answer that runs is not cut off.
2. **Leader:** each run makes a new memory, also for a leader that comes back (by reading). The author's test with a new leader at 18 times passes. Bought twice: only when the leader goes between the raise and its record (named by the author). Never: 056. The two rulings are kept. Sums: 48 bits, a chance collision does not matter; the template sum is over fields that the reader sees anyway. A restore of a snapshot was not run.
3. **Kinds:** see 058 and 059. The packing uses the first kind that takes the work, the most common one first.
4. **Network policy:** right. The kind is made anew in each look, so labels and namespaces count at once, and both policy tables renew the answers. Scheduler configuration and node pools are in the settings. Quotas are left out on purpose. Volumes are asked in each look, by name. **Missing: the job and its meta (057).**
5. **A trial put off by an empty node:** yes, for ever, but not worse than before. Broken image, repaired without a new template, 3 days:

| Group | `133d998e9` | `2065b0d5c` |
|---|---|---|
| no node ahead, `scale_down` | runs after 1 hour | runs after 24 hours |
| no node ahead, no `scale_down` | waits for ever | waits for ever |
| headroom 1 or minimum 1, with and without `scale_down` | waits for ever | waits for ever |

   `c9ef5864d` waits too while every node is filtered out (by reading). With headroom it takes a group whose empty nodes all refuse the work. A sound empty node takes the work itself, so a healthy group is not touched. The event says it, and a new `rolling.generation` ends it. Steady growth was not run.
6. **Real operator** `6bff60b` with `2065b0d5c`: all pass; 1500 clusters, 1028 drains, 0 wrong, 7 held without need; 100 random runs of node scaling.

### 3. Runs

`./norca/autoscaler` with `-race`, `NodeSim`, `TestFleet_*` and `TestNodeScaling*`: pass on the clean commit. Not run: the whole package `norca/norca`, a restore, anything on `c9ef5864d` (it has no fleet tests).
