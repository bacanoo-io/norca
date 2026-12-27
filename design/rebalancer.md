<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Drain-based rebalancer

**Status:** design and plan, written 2026-12-18, revised 2026-12-22. Phases 4 (the relay) and 5 (the direct
path inside a datacenter) are built and merged (2026-12-20/21). Phase 1 is built and merged (2026-12-21).
Phase 2 (the operator surface) is built and merged (2026-12-21, plan `design/rebalancer-phase2-plan.md`, final
lab run 20261221-223727, 110/0, norca 9aa7d6e4d). Phase 3 is split: 3a (the scheduler's checks and scores, the
datacenter report) is built and merged (2026-12-22, plan `design/rebalancer-phase3a-plan.md`, final lab run
20261222-042634, 151/0, norca 8d5b9ef75); 3b is merged (2026-12-22, norca d33a1238e, lab 20261222-131601, 305/0), 3c is dropped.
Related designs: [scheduling-autoscaling-and-disruption.md](scheduling-autoscaling-and-disruption.md)
(disruption budgets, the drainer gate), [embedded-nats-system-bus.md](embedded-nats-system-bus.md),
[backup-architecture.md](backup-architecture.md), [final-regional-deployment.md](final-regional-deployment.md),
and the node scaling plan (`norca-doc/content/docs/design/cluster-scaling-plan.md`).

## 1. Intent, goals, non-goals

The scheduler optimizes placement only when an allocation is placed. Over time the free capacity of a node pool
is spread over many nodes, a little on each, and a large allocation fits on no node although the pool has
enough in total. The rebalancer finds a lightly used node whose allocations fit on the other nodes, drains it
with the built-in drainer, and gives the empty node back to the pool as one large free slot.

**Goals**

- A leader-only loop, off by default, with a dry run. It never moves an allocation itself: it starts a drain,
  watches it and ends it; the drainer and the scheduler do the moves, under the job's `migrate` block and its
  [disruption budget](scheduling-autoscaling-and-disruption.md#5-disruption-budgets--safe-node-draining-norcanorcadisruptiongo-drainer).
- **Opt-in per job, default false**: a node is a candidate only when every allocation that would move belongs
  to a task group that allows rebalancing (section 5).
- Works per node pool **and datacenter** by default: a region spans several datacenters, and a move keeps
  its work in its datacenter. A setting (`scope = "region"`) lets the rebalancer move work into another
  datacenter of the region that the job allows; a job or group can narrow it back (section 4, R3).
- Manual moves: an operator can ask for one node to be emptied the same way (`norca operator rebalancer move`)
  or for one allocation to be moved to a named node or datacenter (`norca alloc move`).
- Visible: events, metrics in Norca's naming, a status API, the CLI and the UI show what it did and why.
- Data of `ephemeral_disk { migrate = true }` follows the moved allocation across nodes and datacenters:
  through the servers, or directly between the clients of one datacenter (section 6).

**Non-goals**

- No action across regions. Every region runs its own rebalancer on its own leader, on its own nodes. Nothing
  reads or writes another region.
- No change to the scheduler's placement algorithm, the drainer, or the plan applier, apart from one
  placement hint: the replacement of an allocation can be limited to a datacenter or a node, and the drainer
  sets it for a rebalance drain (R13). Phase 3a also fixed a fault of the even spread score (section 8).
- No removal of nodes. Removing capacity is the job of the node scaler (`norca-nodescaler`); the rebalancer may
  leave an emptied node ineligible for it, nothing more.
- No forced moves: a rebalance never overrides a disruption budget (section 4, R6).
- Batch, sysbatch and system allocations are not moved (system ones stay on the node; batch ones never opt in).

## 2. How the rebalancer works

### 2.0 Operating modes, from the operator's side

| Mode | Setting | What happens |
| --- | --- | --- |
| Off | `enabled = false` (default) | No pass runs and no metric moves. The loop starts no new drain; it keeps a goroutine only while a drain of the rebalancer is left (started before the loop was turned off, or by a manual move), supervises and restores it, and stops itself when none is left. A new leader and a reload into `enabled = false` probe the nodes once. With `dry_run = true` a completed drain waiting for its restore is no work, so the goroutine does not stay for it. |
| Dry run | `enabled = true`, `dry_run = true` | Every pass measures and plans, publishes `Rebalance` events and keeps the status report; nothing is written. The recommended first step on a cluster. |
| Active | `enabled = true`, `dry_run = false` | As dry run, and the planned drains are started, supervised, cancelled or restored. |

Jobs take part only when a group says `migrate { rebalance = true }`; a node is protected by its meta
`norca.rebalance.protect = "true"`. A typical life of one rebalance:

```text
pass n     measure F per pool x datacenter -> F above threshold -> planner picks node N (all allocs opted in,
           the scheduler could place each elsewhere, none loses too much of its score, the largest free
           block grows enough; with trigger = "blocked": blocked work fits on N afterwards)
           -> event "planned" -> N read again, unchanged -> Node.UpdateDrain(N, no deadline) as "rebalancer"
           -> event "started", drain meta norca.rebalance.*
drainer    moves N's allocations at the pace of each group's migrate block and disruption budget;
           the scheduler places the replacements (normal placement; with scope "datacenter" only in N's
           datacenter, through the placement hint of R13)
pass n+1.. supervise: blocked evaluation of a moved job? -> cancel, N eligible, event "cancelled"
           drain longer than drain_timeout? -> cancel, N eligible, back off, event "cancelled"
done       drain complete -> N eligible again (after_drain = "eligible") -> event "restored";
           N is one large free slot; N is in cooldown for node_cooldown
```

**Manual moves.** Two commands use the same machinery on request, also while the automatic loop is off
(`enabled = false`):

- `norca operator rebalancer move -node <id> [-scope datacenter|region] [-dry-run]` empties one node with
  the node checks of an automatic pass and the same drain life cycle (supervision, cancel, restore, events,
  drain meta). **The checks of a move.** It applies: the node checks (ready, eligible, not draining,
  protection, no active or waiting deployment, no sysbatch, pins, opt-in in both job versions), the
  concurrency rules of R7 (`max_concurrent_drains`, no other drain in the unit), the simulation with the
  scheduler's checks (section 2.2; an infeasible move would leave work stopped), the check right before the
  start, and never a forced drain. It does **not** apply the cooldown, the fragmentation threshold,
  `max_candidate_utilization`, the acceptance (`min_improvement`, "no dimension grows", `would_grow`, and
  `max_score_loss`: the plan shows the loss) or the unit skips (`node_pools`, `min_pool_nodes`, `spread`,
  node groups): the operator named the node.
  `-scope` overrides the server's scope, and a group's `rebalance_scope` still narrows it. A node that holds
  an allocation of a group that did not opt in is refused with the reason; `norca node drain` remains the way
  to empty it regardless. Under `dry_run = true` a move that is not itself a dry run is refused, because
  nothing would supervise or restore its drain. Needs `node:write`; forwarded to the leader with the
  operator's token and written there by the rebalancer's identity, so the drain is marked as the rebalancer's
  and carries `norca.rebalance.requested_by`. The answer is the plan, or a refusal with its kind and text
  (and the plan when one was simulated); a refusal is a decision, not an error (the CLI exits 0 for a start
  or a dry run, 2 for a refusal, 1 for an error). A move counts in `drains_started`.
- `norca alloc move [-node <id> | -datacenter <dc>] [-dry-run] [-force] [-detach] [-json] <alloc>` moves one
  allocation. The operator names the allocation, so no opt-in is needed, as for `alloc stop`. Without a target
  it goes to the best other node of its datacenter by the scheduler's score. The target is checked with the
  scheduler's feasibility checks first (constraints, ports, devices, volumes, the job's `datacenters`); an
  infeasible target is refused and the allocation keeps running. The replacement is placed with a **soft**
  placement hint (R13): when the target was taken in the meantime, it goes to another node in the same
  evaluation, and the command says so. Data: `ephemeral_disk { migrate = true }` moves through the servers
  (section 6). `-force` accepts three things and shows all of them in the refusal: data that would be lost
  (`sticky` without `migrate`, host volumes), a batch allocation that starts over, and a replacement of another
  version than the one that runs. It never passes an infeasible target, the disruption budget, an active
  deployment, a group that is blocked, or an allocation whose client is unknown. Needs the namespace's
  `alloc-lifecycle` capability. **Exit codes:** 0 the replacement is where it was asked for, 2 refused and
  nothing changed, 1 an error, or stopped and placed elsewhere or not at all, or the mark was lost to an
  update of the job planned before. An error of the write whose outcome is unknown says so; nothing repeats a
  move by itself.

Three parts, all in the server package `norca/norca/rebalancer` and its server glue:

- a **planner**: a function of its arguments only, over a simplified model of the nodes and allocations of one
  pool x datacenter (CPU MHz, memory MB) and a simulation of the scheduler's placement
  (`scheduler.PlacementSim`, section 2.2), that proposes at most one drain;
- a **controller** on the leader: a loop that takes a state snapshot every `interval`, supervises its own
  drains, restores finished ones and starts new ones within its limits;
- an **applier**: the writes, through the node endpoints with the rebalancer's own system identity (R2).

The controller's `Reconcile(ctx, StateReader)` is exported and deterministic, so tests call it directly with a
real state store. `StateReader` (what the scheduler reads, the quota and network policy lookups included, plus
`EvalsByJob` and `CustomObjects`) is met by the state store and by a snapshot.

### 2.1 Fragmentation

For every schedulable node (ready, eligible, not draining) of a pool x datacenter (with `scope = "region"`: of
a pool, over every datacenter of the region), its free CPU and free memory;
per dimension the share of the free capacity that is **not** on the node with the most, and the larger of the two:

```text
F = max over d in {cpu, mem} of ( 1 - max_i free(i,d) / sum_i free(i,d) )
```

0 means all free space is on one node; near 1 means it is spread over many. No free capacity gives 0.

### 2.2 One pass, per pool x datacenter

The unit of a pass is the pool x datacenter with `scope = "datacenter"` (the default) and the pool, over all
its datacenters, with `scope = "region"`. The steps below say "pool x datacenter"; read "pool" for the region
scope.

1. **Scope.** Skip the pool x datacenter when the pool is not listed in `node_pools` (empty = all), has fewer
   schedulable nodes than `min_pool_nodes`, uses the `spread` scheduler algorithm, or is covered by an enabled
   `NodeGroup` of the node scaler: there the node scaler already consolidates (`least_busy` scale-down) and adds
   nodes for blocked work, and a rebalance drain would fight it. Running there with `after_drain =
   "ineligible"`, so that the scaler removes the empty node, can come later as a per-pool choice.
2. **Threshold.** Nothing to do when F < `fragmentation_threshold`. F grows with the number of nodes, so the
   threshold filters only small units; in a larger one nearly every state passes, and step 5 decides. With
   `trigger = "blocked"` it is not used (below).
3. **Candidates.** A schedulable node that is not protected (`norca.rebalance.protect = "true"`), not in its
   cooldown, has a utilization (the larger of the CPU and memory shares) of at most `max_candidate_utilization`,
   holds no pinned allocation (R4), holds only allocations whose groups opted in (section 5), holds no
   allocation of a job with an active or waiting deployment or of a group that is blocked (`blocked_group`: the
   scheduler would stop it and not try its replacement; a group that has all its allocations again does not
   count), and has at least one allocation to move. Order: least utilized first, then node ID.
4. **Simulation.** Place the candidate's movable allocations, largest first (memory, then CPU, then ID), on the
   other schedulable nodes of the same pool x datacenter, each target filled to at most
   `max_target_utilization` of its capacity. With the region scope, an allocation's targets are the nodes of the
   pool in the datacenters its job allows, and in its own datacenter only when its group narrows the scope
   (`migrate { rebalance_scope = "datacenter" }`, section 5). System allocations stay on the candidate. A
   candidate is simulated twice:
   - **By CPU and memory only**, best fit, with the acceptance of step 5. This is cheap and refuses most
     candidates. It may refuse one that the scheduler's checks would accept; that only leaves a node alone.
   - **By the scheduler.** `scheduler.PlacementSim` runs the scheduler's generic stack on one allocation and one
     named node at a time, on the snapshot of the pass with the moves planned so far on top, for the job's
     current version: datacenters, drivers, constraints, devices, ports, volumes, network policy, quotas,
     `distinct_*`, `separate`/`colocate`, without preemption. The feasible target with the highest score wins,
     bin packing included, because that predicts the scheduler's pick; equal scores fall back to best fit. No
     target refuses the candidate (`no_fit`, with the most frequent reasons), and so does a job whose current
     version the scheduler would not place yet (`deployment`: canaries not promoted, a version held at the
     approval gate).
5. **Acceptance.** Every allocation must fit, and none may lose more of its score than `max_score_loss`
   (`score_loss`, section 2.4). With `after_drain = "eligible"` the emptied node stays in the pool, and the
   **largest free block** of the unit (the most CPU, or the most memory, that is free on one node) must grow by at
   least `min_improvement` of the drained node in one dimension; with `"ineligible"` the node leaves the pool,
   and the largest free block of the nodes that stay may not shrink in any dimension (`would_grow`). F stays the
   gauge and the threshold of step 2. The growth of the block is the same in a unit of any size: the drop of F,
   the measure until phase 3b, is about 1/N of it, so with the default of 0.1 nothing was ever drained in a unit
   of more than about 6 equal nodes. A candidate with too little gain is refused before the scheduler's checks.
   With an empty node of the same size in the unit nothing is gained: one free block per unit is the goal.
6. **Result.** The first accepted candidate is the plan of that pool x datacenter. Plans of all pairs are sorted
   by expected improvement and started while drains are allowed (R7: `max_concurrent_drains` counts every
   draining node).
7. **Check before the start.** The simulation takes seconds, so the state is read once more right before each
   start. The drain does not start when the node is no candidate any more, or its allocations, their resources
   or the versions of their jobs changed (`start_changed`), when `max_concurrent_drains` nodes drain by now, or
   when another node of the unit does. Changes of the targets are not looked at: the scheduler places by the
   state it finds, and `cancel_on_blocked_evals` is the net.

**Blocked work (`trigger = "blocked"`).** A drain starts only when it makes room for work that waits: a group of a
service or batch job with a blocked evaluation. The steps above change as follows.

- *What waits* is read from the state, by priority, then the longest wait. System and sysbatch work is left out,
  and work whose job cannot run in the unit. A group that needs five allocations is served one node after the
  other.
- *Not used:* `fragmentation_threshold`, `min_improvement` and `would_grow`. All that protects running work holds,
  and `after_drain` must be `"eligible"`.
- *Acceptance:* after the simulated moves the scheduler's checks for one more allocation of the group must find room
  on the emptied node (`blocked_work_no_fit`, `no_blocked_work`): the reconciler and the stack of the scheduler
  itself, quota included. Work that fits without a drain only waits for its evaluation and is left out. The
  question goes to every ready node of the region, those of skipped units too; the planning asks at most 20000
  times a pass for nodes outside the unit, and the check before the start asks all of them, without a limit.
- *Priority* (user, 2026-12-22): work is never moved for blocked work of a lower priority; equal priority is
  allowed (`blocked_work_priority`).
- *One drain per work.* The key of the work (`<namespace>/<job>/<group>@<version>`) is in the drain meta, and the
  work is **held** for `max(node_cooldown, drain_timeout)` from the start of the drain, or until an allocation of
  the group was created on that node. The node is no candidate for as long. The hold is read from the nodes, so a
  new leader comes to the same answer, and it survives the node's own shutdown drain (`CountedBlockedWork`). An
  operator who cancels the drain ends it, and a node that is down holds nothing until it is back.
- *Promised room.* The planning and the check before a start place the planned and the held work on their nodes
  first, so work that fits there too gets no drain of its own (`fits_drained`), and two works of one quota do not
  start two drains.
- *At most 10 works per unit and pass:* the first by rank always, the other nine move on when every candidate had
  its turn without a plan.
- *Nothing is reserved.* Other work can take the emptied node first.

The status lists each waiting work with one state (`planned`, `held`, `fits_now`, `fits_drained`, `no_fit`,
`not_checked`) and a reason.

**The budget and the turns.** A pass has 100000 scheduler checks per unit and 200000 over all its units. At 1000
nodes a check takes about 25 us for a plain group, 150 us with a spread over the node name and 200 us with
`distinct_property` on it too, so a full budget takes from about 3 s to about 20 s per unit. The units take turns
over the passes. The supervision of the running drains waits for the
pass; manual moves (below) and a loss of leadership do not. The start of the checks of an allocation and its
score where it runs count as 100 each, since rules between allocations make them slow. A candidate starts only
while budget is left, and then finishes. The others are skipped with `simulation_limit`, and the next pass tries
the candidates that the scheduler's checks refused already after them, so every candidate has its turn. The turns
are kept while a plan waits for a slot or the unit is skipped, a node refused with `start_changed` goes to the
end of its round, and a new loop starts from the beginning.

**A manual move stops a pass that plans.** The operator does not wait for the simulation of every unit: the pass
stops at the next allocation, publishes nothing of its planning and starts no drain (its cancels and restores
stay). After the move it starts over at once on a fresh snapshot, not after `interval`. Stopped twice in a row,
it plans to its end. Once a pass begins to start drains, a move waits for it.

**What stays approximate.** The scheduler ranks a random part of the nodes, so its pick can be another feasible
node; the drainer moves in batches and in its own order; the quota counts the growth of the moves planned before
(a current job version that asks for more than the running one) and never a move that shrinks; the volume limit of
a CSI plugin does not count the planned moves; `max_target_utilization` and F use the sizes of the running version; a rule of
another group that selects a moved allocation is not looked at.

### 2.3 Drain life cycle

The rebalancer recognizes its own drains by `LastDrain.AccessorID = "rebalancer"` (set by the endpoint from its
identity, R2) and never touches a drain someone else started. Each pass, in this order:

1. **Supervise running drains.** **Protection first:** a protected node's running rebalance drain is
   canceled at the next pass with `node protected: norca.rebalance.protect = "true"`; it is checked before
   the blocked evaluation and the timeout, and only the state at the pass counts. With
   `cancel_on_blocked_evals`, when a job that had an allocation on the node
   (system and sysbatch excepted) got a blocked evaluation after the drain started, the drain is cancelled, the
   node made eligible, and `norca.rebalance.cancel_reason` recorded. A drain that runs longer than
   `drain_timeout` is cancelled the same way and the node backs off (R6).
2. **Restore finished drains.** With `after_drain = "eligible"`, a node whose rebalance drain completed is made
   eligible again, unless an operator changed its eligibility since (R9).
3. **Report changed datacenters.** An allocation that a drain of the rebalancer moved and whose replacement runs
   in another datacenter is listed in the status (`DatacenterChanges`) and published once per run of the loop
   (`RebalanceDatacenterChanged`), also under `dry_run` and in a pass that only supervises. It counts when the
   node's last drain is the rebalancer's and runs, or changed last less than the longer of one hour and two
   intervals ago; when the drainer marked the allocation (`DesiredTransition.Migrate`); and when its direct
   replacement (`NextAllocation`) was not created before the drain started. All of it is read from the state,
   so a new leader reports without a memory. **Known gap:** a placement from a blocked evaluation has no link to
   the allocation it stands in for (R13), so its change of datacenter is not reported, and not guessed by name
   and time. With the loop off, a replacement placed after the loop stopped is not reported either.
4. **Measure and plan.** Update `norca.rebalancer.fragmentation` per pool x datacenter, run the planner, and
   start drains up to the concurrency limit.

Drains start with `Deadline = 0` (never forced) and `IgnoreSystemJobs`. Drain meta:

| Key | Set | Content |
| --- | --- | --- |
| `norca.rebalance` | at start and cancel | `"true"` |
| `norca.rebalance.reason` | at start | pool, datacenter, fragmentation now and expected, utilization, allocations to move, the change of their score |
| `norca.rebalance.fragmentation` | at start | for example `"0.652->0.565"` |
| `norca.rebalance.scope` | at start | `"datacenter"` or `"region"`, the scope the drain was planned with |
| `norca.rebalance.cancel_reason` | at cancel | blocked evaluation (job, namespace), the timeout, or protection |
| `norca.rebalance.blocked_work` | at start with `trigger = "blocked"` | the key of the work the node is drained for (section 2.2) |
| `norca.rebalance.requested_by` | at start of a manual move | the requester's accessor, `anonymous` without an identity; the state store's takeover strips it with the other `norca.rebalance.*` keys |

Other guards: **cooldown** (the same node is not drained again within `node_cooldown`, measured from the start of
the node's last counted drain; see below); **protection** (`norca.rebalance.protect = "true"` in the node
meta keeps the node from being drained, it may still receive moved allocations; it can be set at run time);
**dry run** (every decision is logged, published as an event and kept for the status report, nothing is written).

**The cooldown rule.** `node_cooldown` counts from the start of the node's last drain when the rebalancer or
an operator started it. "Operator" means any caller but the node itself: a token, the node scaler, a workload
identity, or no identity with ACLs off. Cancelled drains count. A rebalance drain that an operator took over
keeps the rebalancer's start time and counts; a later operator drain starts a new cooldown. The client's own
shutdown drain (`drain_on_shutdown`) neither starts nor ends a cooldown. The status lists a node in its
cooldown also while the counted drain still runs, with `DrainBy`.

**The self-drain mark.** `Node.UpdateDrain` marks a request that carries the target node's own secret with
`UpdatedBy = "node:<node ID>"`, whatever the ACL setting, as it marks the rebalancer by its secret. No caller
can set the mark: the endpoint overwrites `UpdatedBy`, and an operator cannot produce it without the node's
secret. An update by anyone else replaces the mark, so an operator drain never looks like a self drain. The
mark is given only when the node is not draining, or its current drain is already its own
(`SelfDrainMarkApplies`). The endpoint checks this on its snapshot, and the FSM checks it again at the apply,
writing the bare node ID instead when it no longer holds. So a shutdown during another drain keeps that
drain's attribution, and its cooldown.

**The cooldown survives the node's own drain.** `DrainMetadata.CountedStartedAt` (a field with a codec
change) holds the start of the counted drain. When a self drain replaces a counted `LastDrain`, the FSM copies
the counted start into the new drain, and `cooldownEnd` counts from it. A first registration of a node drops
`LastDrain` entirely (clients never send it). For a cooldown carried across a self drain the status names the
last drain's accessor (`node:<id>`) as `DrainBy`, with no back-off and no cancel reason.

### 2.4 Settings

The agent block `server { rebalancer { ... } }`, the same on every server (the leader can change; the deployer
writes it), reloaded on SIGHUP, like the autoscaler's block. If pools need different settings later, a per-pool
switch in the node pool meta (`norca.rebalance = "true"`) can be added on top; Raft-stored settings changeable
from the UI are not planned.

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `enabled` | bool | `false` | Whether the rebalancer plans and starts drains. With `false` the loop still supervises and restores the rebalancer's own drains (also those of a manual move) until none is left, then stops |
| `dry_run` | bool | `false` | Decide and report, write nothing. A manual move that is not a dry run is refused; with the loop off, nothing is supervised |
| `interval` | duration | `"5m"` | Time between passes |
| `max_concurrent_drains` | int | `1` | Draining nodes allowed at once per region, every kind of drain counted |
| `drain_timeout` | duration | `"1h"` | A rebalance drain still running after this is cancelled (never forced) |
| `trigger` | `"fragmentation"` / `"blocked"` | `"fragmentation"` | What starts a drain: a fragmented unit, or only blocked work that fits on the emptied node (section 2.2). `"blocked"` needs `after_drain = "eligible"` |
| `fragmentation_threshold` | float 0-1 | `0.5` | Fragmentation from which candidates are searched; not used with `trigger = "blocked"` |
| `min_improvement` | float 0-1 | `0.1` | By how much the largest free block of CPU or of memory on one node must grow, as a share of the drained node (`eligible` mode); not used with `trigger = "blocked"` |
| `max_candidate_utilization` | float 0-1 | `0.4` | Highest utilization of a node that may be emptied |
| `max_target_utilization` | float 0-1 | `0.85` | Upper bound of the simulated fill of the targets, on top of the scheduler's checks |
| `max_score_loss` | float >= 0 | `0.5` | The most one allocation may lose, by a drain the rebalancer plans, of the score the scheduler gives it for its own preferences (below). A manual move shows the loss and is not refused. The loss has no upper bound (below), so `10` does not turn the refusal off; `1000000` allows every loss in practice |
| `node_cooldown` | duration | `"6h"` | Minimum time between the starts of two counted drains of one node; the drains of the rebalancer and of operators count (takeovers included), the node's own shutdown drain does not (section 2.3) |
| `node_pools` | list(string) | `[]` | Only these pools (empty = all) |
| `min_pool_nodes` | int | `3` | Pools x datacenters with fewer schedulable nodes are skipped |
| `cancel_on_blocked_evals` | bool | `true` | Cancel a drain when a moved job gets a blocked evaluation |
| `after_drain` | `"eligible"` / `"ineligible"` | `"eligible"` | What happens to the emptied node: `eligible` returns it to the pool as one large free slot; `ineligible` only makes sense together with the node scaler (section 2.2, step 1) |
| `scope` | `"datacenter"` / `"region"` | `"datacenter"` | Where moved work may go: the candidate's datacenter only, or any datacenter of the region that the job allows. A group can narrow it with `migrate { rebalance_scope = "datacenter" }`, never widen it |

Validation (the agent refuses to start otherwise): `interval` of at least 30 seconds; `max_concurrent_drains` >= 1; the four ratios
in 0-1; `max_candidate_utilization` < `max_target_utilization`; `max_score_loss` a finite number of at least 0;
`min_pool_nodes` >= 2; `drain_timeout` > 0
(R6 relies on it); `node_cooldown` not negative (0 = no cooldown);
`after_drain`, `scope` and `trigger` one of their values, and `after_drain = "eligible"` with
`trigger = "blocked"`.
Errors are reported in a stable order.

**What `max_score_loss` compares.** Each allocation by itself, on the sum of the scheduler's score parts without
bin packing (affinities, spreads, preferred `separate`/`colocate`, sharing a node with others of its group):
the sum on the node it runs on, less the sum on the target.

- *Not the normalized score.* It is a mean that includes bin packing, so an emptier candidate hides a lost
  affinity better, and those are the nodes the rebalancer picks; and in a mean a small new penalty halves an
  affinity that was kept. How full the nodes are is judged by `min_improvement`.
- *Not a total over the drain.* It grows with the number of allocations, and the gain of one hides the loss of
  another.
- *The score before is the higher of two states*, with and without the moves planned before this one; the score
  after always has them. Either state alone hides a loss. Without the moves, a drain that takes a spread over
  two racks from 2/1 to 0/3 passes at any limit and is reported as a gain. With them only, a preferred
  `colocate` partner that moved first is no longer there to be missed. The cost is that some harmless drains
  are refused, and that the reported change leans to the pessimistic side. An allocation whose own node is
  feasible in neither state has no score and loses nothing.

*The effect of 0.5:* losing the only affinity costs 1 and is refused. An allocation that leaves no other of its
group on the drained node and is the `k`-th of the group on its target (2 or more) loses `k` / `count`: as the
second one there it is refused with a count of 2 or 3 and allowed with a count of 4. A group that leaves
together is judged the same way: both allocations of a count of 2 that go from one node to another are refused,
although they shared a node before. An allocation that leaves others of its group behind loses only the
difference, because its score before is negative already. So a drain can still put more than half of a group on
one node: with a count of 5 on three nodes as 2, 2 and 1, it is planned and 3 of the 5 end on one node. Small
groups often stay, and a spread over the node name keeps its group in place. A higher limit or a manual move
moves them.

*The loss has no upper bound.* The part of an even spread is (min - current) / min over the counts of its values,
so it grows with the imbalance: a loss of 12.89 was measured with a count of 9, 2 and 7 allocations in two racks.

Metrics (family `rebalancer`): `norca.rebalancer.fragmentation` (gauge, labels `node_pool`, `datacenter`),
`norca.rebalancer.drains_started`, `drains_canceled`, `drains_restored` (counters), `norca.rebalancer.reconcile`
(duration of a pass).

## 3. Challenges and how the design meets them

| Challenge | Why it is hard | How the design meets it |
| --- | --- | --- |
| **The simulation is not the scheduler** | The scheduler checks far more than CPU and memory: constraints, affinities, `datacenters`, `distinct_*`, `separate`/`colocate`, devices, ports, volumes and CSI topology. A drain the simulation accepts can leave a replacement with no place. | The simulation runs the scheduler's own checks and scores (section 2.2); nodes with anything they cannot answer are pinned (R4); the state is read again right before the start; a blocked evaluation of a moved job cancels the drain and restores the node. |
| **A move is a restart** | A drain stops an allocation before its replacement is healthy; for a count-1 group that is an outage, for a stateful one possibly data loss. | Opt-in per group, default false (section 5); disruption budgets apply to the drain; never forced (R6); registration warnings for `count = 1` without a budget and for sticky disks without `migrate`. |
| **Data on the node** | Ephemeral disks, host volumes and CSI volumes tie an allocation to a node. | `ephemeral_disk { migrate = true }` moves with the allocation (section 6, phases 4 and 5); host volumes, CSI volumes whose claim or topology the scheduler cannot settle in advance and sticky disks without `migrate` are pinned (R4). |
| **Oscillation** | Consolidating can undo a deliberate spread, and two passes can move the same work back and forth. | Spread pools are skipped; `max_score_loss` keeps the affinities and spreads of a job; `fragmentation_threshold` and `min_improvement` require a real gain; `node_cooldown` per node; one plan per pool x datacenter per pass; `max_concurrent_drains`. |
| **Other actors move work too** | Operator drains, the node scaler (scale-down, rolling replacement), deployments, autoscaling change the same nodes. | Every draining node counts against the limit (R7); pool x datacenter pairs under an enabled `NodeGroup` are skipped; jobs with an active or waiting deployment are not touched; the rebalancer only ever touches drains marked as its own. |
| **Datacenters** | A region spans datacenters; free space in one does not help a job limited to another, and a move across them changes latency and topology-aware discovery. | By default everything per pool x datacenter, and the replacements are held in the candidate's datacenter by the placement hint (R3, R13). `scope = "region"` opts into moves across datacenters, a group can narrow it back; replacements that changed datacenter are reported (section 2.3). |
| **Leader changes** | The loop runs on the leader; a new leader must know which drains are its own and must not run two passes at once. | Ownership is in Raft (`LastDrain.AccessorID = "rebalancer"`, drain meta); the loop stops and waits on leadership loss (R8). |
| **Overriding people** | An automatic process that changes eligibility can undo an operator's decision. | Restore only when the last eligibility change is the drain's completion (R9); protected nodes are never drained. |
| **Trust and visibility** | Operators must see why a node was drained, and be able to try it without risk. | Dry run; `Rebalance` events for every decision; drain meta with the reason; status API, CLI and UI (phase 2); metrics. |
| **Least privilege** | A control loop with the leader's management token could do anything, unaudited. | Its own identity with `node:write` only, through the normal endpoints, audited (R2). |
| **Cost of a pass** | Every pass reads all nodes and allocations of the region, and a scheduler check costs, per allocation and target at 1000 nodes, about 25 us for a plain group, 150 us with a spread over the node name and 200 us with `distinct_property` on it too. | One state snapshot per `interval` (default 5 minutes), linear in nodes plus allocations; the simulation is per pool x datacenter, checks CPU and memory first, stops at the first accepted candidate and has a budget per unit and per pass (section 2.2): from about 3 s to about 20 s per unit at 1000 nodes, about 10 s for a pass over 5000 nodes that refuses every candidate, and about 30 s when the groups have a spread over the node name. The supervision waits for the pass, moves and a loss of leadership do not. |

## 4. Requirements on Norca's machinery

- **R1 Metrics.** Use `github.com/hashicorp/go-metrics`, the library whose global sink Norca's agent configures
  (command/agent/command.go:36, 1172); `github.com/armon/go-metrics` is only an indirect dependency, its global
  is a blackhole, and metrics sent to it are dropped without an error. Norca names families by the first key
  element (`helper/telemetry/names.go`): keys start with `rebalancer`. Add the family to the comment in
  `names.go` and to `norca-doc/.../operations/metrics-reference.md`.
- **R2 Its own system identity.** `Node.UpdateDrain` resolves the caller and sends `UpdatedBy`, and the FSM never
  sees a token (`node_endpoint.go:949-951`, `fsm.go:608-611`). So the rebalancer calls the real endpoints with a
  **system identity of its own, like the built-in autoscaler** (`autoscaler_server.go`: an in-memory secret, a
  synthetic token, a minimal policy): `AccessorID: "rebalancer"`, policy `node { policy = "write" }`, calls
  `Node.UpdateDrain` and `Node.UpdateEligibility`. That gives the audit log (`auditCall`),
  `LastDrain.AccessorID = "rebalancer"` as an ownership mark nobody can set through the API (the drain meta can
  be set by anyone with `node write`), the standard node events and evaluation creation, exactly as for an
  operator. No raw `raftApply`, no leader management token. With ACLs off no token resolves, so
  `Node.UpdateDrain` sets `UpdatedBy = "rebalancer"` whenever the request carries the rebalancer's in-memory
  secret, whatever the ACL setting (as the autoscaler's request is recognized), so the ownership mark exists
  in every cluster. The endpoint recognizes **two secrets** now, the rebalancer's (`UpdatedBy =
  "rebalancer"`) and the target node's own (`UpdatedBy = "node:<node ID>"`, section 2.3), both independent of
  ACLs.
- **R3 Datacenters.** A region spans datacenters (1 datacenter = 1 availability zone). Free space in `dc-b` does
  not help a job limited to `dc-a`, and a move from `dc-a` to `dc-b` changes the job's `spread` and the
  topology-aware discovery (`prefer = "datacenter"`, `min_local`). With `scope = "datacenter"` (the default),
  group by **pool x datacenter** (the key the node scaler and the cluster gauges already use), simulate targets
  in the candidate's datacenter only, and hold the replacements there with the placement hint of R13: without
  it the scheduler could place a replacement in any datacenter the job allows. With `scope = "region"`, group
  by pool, simulate each allocation against the datacenters its job allows (its own only when its group sets
  `rebalance_scope = "datacenter"`), and give the hint only to those narrowed allocations. The status report
  names replacements that changed datacenter (section 2.3).
- **R4 Pinned allocations.** A node holding a pinned allocation is no candidate. **A pin goes when the
  scheduler checks the thing itself, and stays when data, or knowledge about data, sits on the node.** The
  version the allocation runs and the current version of its job both count.

  | What the allocation has | Pinned | Why |
  | --- | --- | --- |
  | Static ports, devices, `distinct_hosts`, `distinct_property`, required `separate` | no (phase 1: yes) | Checked per target, the earlier moves of the drain included |
  | Required `colocate` | no (phase 1: yes) | Checked per target. The partner must already run off the drained node: the drainer has its own order, and the first of a pair that leaves together could stay blocked. So a pair that lives only on this node keeps it out (`no_fit`) |
  | CSI volume with topologies returned by its provider | no (phase 1: yes) | The scheduler matches them against the target; the data is not on the node |
  | CSI volume with requested topologies only | yes | The scheduler does not check requested topologies |
  | CSI volume with single-node access, or the write claim of a `multi-node-single-writer` volume | yes | The claim is freed only after the old allocation stopped, so the replacement would be blocked. A reader of the second kind moves freely |
  | Host volumes | yes | The check proves that the target has a volume of that name, not that it has the data |
  | `ephemeral_disk { sticky = true }` without `migrate` | yes | The data is lost on any move |
  | Client status `unknown` (its node is disconnected) | yes | Nobody knows whether it still runs |

  System allocations (including CSI plugins of system jobs) are not pinned: the drain
  ignores them and they stay. A CSI plugin of any other job type moves with the drain like any allocation, so it
  needs the opt-in of its group. A **running sysbatch allocation** makes the node no candidate: the drainer does not ignore it, so a
  drain with `Deadline = 0` would not complete until it ends.
- **R5 Opt-in.** Only groups that allow rebalancing move (section 5).
- **R6 Never forced.** A drain deadline sets `ForceDeadline`, and at the deadline the drainer force-stops the
  rest **regardless of the disruption budget** (`drainer.go`, `handleDeadlinedNodes`). An optimization must not
  do that. Start rebalance drains with `Deadline = 0` (no force; `DrainStrategy.DeadlineTime`: 0 = infinite,
  negative = force) and let the rebalancer cancel its own drain after `drain_timeout`, make the node eligible
  and back the node off, the way the node scaler handles a stuck drain (`DrainStuck`).
- **R7 Concurrency.** Operator drains, node scaler scale-down and rolling replacement, and `drain_on_shutdown`
  take capacity too. `max_concurrent_drains` counts every draining node, and nothing starts in a pool x
  datacenter where another drain runs. Both the loop and a manual move take their snapshot **after** locking
  the pass mutex, so neither plans on state that the other has just changed. A waiting move stops a pass that
  still plans, and both read the state again right before a start (section 2.2). A move whose write has an
  unknown outcome (a write timeout) is treated as own work: the controller sets the pending mark, starts
  supervision, and holds the loop up until a pass whose snapshot is taken at least `Deps.WriteHold` (the
  enqueue limit of Raft plus the write timeout) after the failure, which closes the window of a late apply.
- **R8 Life cycle.** Turning it off (leadership lost, reload) waits for the running pass (a `sync.WaitGroup` or a
  done channel); `Reconcile` takes a context checked before each write, so two passes never overlap after a
  leadership flap. Set up beside the autoscaler: `s.autoscaler.SetLeader(true/false)` (leader.go:470, 1256).
- **R9 Restore without overriding an operator.** Restore eligibility only when the node's last eligibility change
  is the drainer's completion (no later node event of the eligibility kind), or record the restore in the drain
  meta on completion; never within a fixed window regardless of what an operator did.
- **R10 Events.** Norca publishes an event for every state change. The drain itself produces `Node` events
  through the FSM; the decisions (planned, skipped with the reason, started, canceled, restored; event types
  `RebalancePlanned`, `RebalanceSkipped`, `RebalanceStarted`, `RebalanceCanceled`, `RebalanceRestored`) and the
  report `RebalanceDatacenterChanged` (section 2.3) go on a new leader-published topic `Rebalance`, the way
  `publishScalingEvent` publishes `Scaling` (not in Raft), readable
  with `node:read` (a `stream/topics_rebalance.go` like `topics_scaling.go`). On the system bus the topic is an
  admin topic readable with `node:read`, like `Node`, and its events carry their time in the unique key, so two
  decisions at the same Raft index are not dropped as duplicates. A planned or started drain carries the
  expected change of score and the largest loss of one allocation. Every skip, refusal and cancel has a
  `ReasonKind` from a fixed list, and the event carries `RequestedBy` for a manual move. A skip is published
  again only when its kind changes (the deduplication key is pool, datacenter, node and kind); the text keeps
  the live numbers, and the event and the status carry both. A manual move is never deduplicated: it
  publishes a refusal as `RebalanceSkipped`, a dry run as `RebalancePlanned`, and a start as
  `RebalancePlanned` plus `RebalanceStarted`. A request that fails with an error (bad input, unknown node,
  not the leader) is no decision: it gets an audit entry (`Operator.RebalancerMove`) and no event. The status
  RPC does not block; clients poll it.
- **R11 Configuration.** Its own `config_rebalancer.go` in `norca/command/agent`, converted and validated in
  `config_norca_blocks.go` (`norcaServerBlocks`) with the other Norca blocks (autoscaler, backup, bus, metrics
  store); durations kept as strings parsed at conversion (as `AutoscalerConfig.MinEvalInterval`), so no
  `durationConversionMap` entries; unknown keys reported through the block's own `ExtraKeysHCL`. Reload on
  SIGHUP (`Rebalancer.SetConfig` from `Server.Reload`, like `Autoscaler.SetConfig`).
- **R12 Names.** Node meta and drain meta follow Norca's `norca.<area>.<key>` convention (`norca.scale.protect`,
  `norca.scale.replace`): `norca.rebalance.protect`, `norca.rebalance`, `norca.rebalance.reason`,
  `norca.rebalance.fragmentation`, `norca.rebalance.scope`, `norca.rebalance.cancel_reason`,
  `norca.rebalance.requested_by` (a manual move); metrics in the family `norca.rebalancer.*`.
- **R13 Placement hint.** The one scheduler feature added for the rebalancer. `DesiredTransition` gets two
  fields, `MigrateDatacenter` and `MigrateNode` (pointers, merged field by field by `DesiredTransition.Merge` like the others, so the
  drainer's later `Migrate = true` keeps them). The scheduler places the replacement of an allocation that
  carries one only on a node of that datacenter, or on that node, as a hard filter beside the job's own
  `datacenters`; when no such node fits, the placement is blocked like any other: as in any drain the
  migrating allocation stays stopped, and the later placement from the blocked evaluation has no previous
  allocation and so no hint (the hint is hard for the replacement's own placement only). The rebalancer's
  simulation keeps this rare, and `cancel_on_blocked_evals` cancels the drain at the first blocked
  evaluation, so at most one migration batch is affected. For a rebalance drain the
  **drainer** sets it: when the node's drain is the rebalancer's (`LastDrain.AccessorID = "rebalancer"`) and
  its drain meta says `norca.rebalance.scope = "datacenter"`, or the allocation's group narrows its scope
  (`rebalance_scope = "datacenter"`), the drainer puts `MigrateDatacenter` = the node's datacenter in the same
  `DesiredTransition` update that sets `Migrate = true` (R3). So no allocation endpoint is loosened for the
  rebalancer's `node:write` identity, and an allocation that a cancelled drain did not reach never carries a
  hint. `norca alloc move` sets either field and the migration itself, in the eviction entry, which also checks the
  disruption budget. Its hint is **soft** (`MigrateHintSoft`): when no node meets it, the scheduler selects again
  without it in the same evaluation, so an allocation is never left stopped although some node has room. The
  drainer's hint stays hard. The first mark wins: a drain that reaches an allocation already marked by a move
  keeps the hint of the move, and a mark that is taken back takes its hint along. The hint applies to the next
  placement only and is not copied to the replacement. The rebalancer does not hint at the node it simulated:
  a change on that one node would then block the replacement.

Checked and fine as they are in Norca:

- **Disruption budgets** apply to rebalance drains with no change: the drainer gate (`watch_jobs.go`,
  `disruptableAllocs`) is in the drain path.
- **Approval gate.** While a gated deployment waits for approval, replacements keep the version they replace
  (`scheduler/reconcile_gate.go`, `KeepPreviousVersion`), so a rebalance drain cannot place an unapproved
  version. The rebalancer still skips nodes holding allocations of a job with an active or waiting deployment
  (fewer moving parts during a rollout), and of a job whose current version is not placed yet (section 2.2).
- **Quotas.** A migration stops and places in the same plan; `evaluatePlanQuota` refuses only plans that raise
  usage, so moves are quota-neutral, unless the current job version asks for more than the running one
  (section 2.2). Admission policies run at registration, not on drains.
- **Version gate.** Norca has no released version, so no `ServersMeetMinimumNorcaVersion` gate beyond what the
  autoscaler pattern already does.
- **Node status.** Built in phase 2: `norca node status -verbose` shows a `Last Drain` section (status, times,
  `Started By`, `Requested By`, the meta in key order), and `Counted Start` when the last drain is the node's
  own and a cooldown is carried across it.

## 5. The job-level opt-in

### 5.1 The shape

```hcl
job "web" {
  migrate {
    rebalance = true          # every group of the job may be moved by the rebalancer
  }

  group "api" { ... }         # inherits rebalance = true

  group "session" {
    migrate {
      rebalance_scope = "datacenter"   # may be moved, but only inside its datacenter
    }
  }

  group "cache" {
    migrate {
      rebalance = false       # this group may not
    }
  }
}
```

- Field `rebalance` (bool, **default false**) in the `migrate` block, at job and group level.
- Field `rebalance_scope` (`"datacenter"` or `"region"`, default unset = the server's `scope`), at job and
  group level, merged like the other fields. It can only narrow: `"datacenter"` keeps the group's moves in
  its datacenter even when the server runs with `scope = "region"`; `"region"` under a server scope of
  `"datacenter"` changes nothing. It also bounds `norca operator rebalancer move -scope region`; `norca alloc
  move -datacenter` is an explicit operator request and is not bound by it.
- A node is a candidate only when **every** allocation on it that a drain would move (all but system and
  sysbatch) has `rebalance = true`, read from **both** the job version the allocation runs and the job's
  current version (a version that turns it off wins at once, an allocation still on an old version that
  allowed it does not move after the job forbade it).
- Service jobs only, because `migrate` is service-only (`structs.go:7171-7183`). Batch allocations never opt
  in.

**Why the `migrate` block.**

1. It is the block that already says *how a group is moved off a draining node* (`max_parallel`,
   `health_check`, `min_healthy_time`, `healthy_deadline`); the rebalancer moves only by draining, so whether
   an automatic drain may move the group belongs beside how it is moved.
2. It exists at job and group level with field-wise merge already (`api/tasks.go` `MigrateStrategy.Merge`,
   `TaskGroup.Canonicalize` lines 542-548): "the job says it, a group overrides it" costs nothing new.
3. Its job-type rule (service only) is exactly the rule the rebalancer needs.
4. Both job parsers already read the block; HCL v1 needs one key in its list, HCL v2 reads the API tag.

Group granularity matters: a job often has a stateless group (fine to move) and a stateful or count-1 group
(a move is a short outage, since a drain stops the old allocation before the replacement is healthy unless the
disruption budget keeps others up). Job-level only would force all-or-nothing.

### 5.2 Everything it touches

**norca (Go)**

| Area | File | Change |
| --- | --- | --- |
| API struct | `norca/api/tasks.go` | `MigrateStrategy.Rebalance *bool` with `mapstructure:"rebalance" hcl:"rebalance,optional"` and `MigrateStrategy.RebalanceScope *string` (`rebalance_scope`); `Canonicalize` default `false` and unset; `Merge` copies both; `Copy` unchanged (value copy). `DesiredTransition` gains `MigrateDatacenter` and `MigrateNode` (R13). |
| Server struct | `norca/norca/structs/structs.go` | `MigrateStrategy.Rebalance bool`, `RebalanceScope string` (validated: empty, `datacenter`, `region`); `DefaultMigrateStrategy` false; helper `(*TaskGroup).AllowsRebalance()` / `(*Allocation).AllowsRebalance()`; `DesiredTransition.MigrateDatacenter`, `MigrateNode` with `Merge`. |
| Scheduler | `norca/scheduler` | The placement hint of R13: a hard filter for the replacement of an allocation with `MigrateDatacenter` or `MigrateNode`; tests in the generic scheduler for both fields, an infeasible hint (blocked), and a hint that is not carried over to the replacement. |
| Codec | `norca/norca/structs/structs.generated.go` | Regenerate (`generate.sh`, in WSL as before). |
| HCL v1 | `norca/jobspec/parse.go` `parseMigrate` | Add `"rebalance"` and `"rebalance_scope"` to the valid keys; tests in `jobspec/parse_test.go` + a fixture. |
| HCL v2 | `norca/jobspec2` | Nothing in code (decodes the API struct); a test in `jobspec2/parse_test.go`. |
| Conversion | `norca/command/agent/job_endpoint.go` `ApiTgToStructsTG` (line 1064) | Copy `Rebalance` and `RebalanceScope`; `job_endpoint_test.go` round trip. |
| Validation | `norca/norca/structs/structs.go` / a job endpoint hook | No error (a bool). **Warnings** at registration (`job_endpoint_hooks.go` warnings): `rebalance = true` with `count = 1` and no disruption budget (a move is an outage); with a pin of the job itself, that is host volumes or `ephemeral_disk.sticky` and no `migrate` (the rebalancer will never move it). |
| Diff | `norca/norca/structs/diff.go` `TaskGroup.Diff` | `Migrate` is diffed as a primitive object already, so the two new fields show in `norca job plan` with no code change; `diff_test.go` gets cases for both. |
| Rebalancer | `norca/norca/rebalancer/snapshot.go` | Candidate filter reads the opt-in (section 5.1). |
| CLI | `norca/command/job_inspect` (JSON, automatic); `norca/command/job_status.go` | Optional line `Rebalance = allowed` per group in `-verbose`. |
| HTTP/API docs | none in code | Job JSON carries it automatically. |
| Admission | none | Admission policies see the job JSON, so a namespace can require `rebalance = false` without new code. |

**UI** (`norca/ui`)

- `app/components/jobs/placement.js` / `.hbs`: the placement panel already reads the job definition
  (`TaskGroups[].Disruption`); add a row "Rebalancing: allowed / not allowed" per group from
  `TaskGroups[].Migrate.Rebalance`, with a short help text. Tests in `tests/integration`.
- Client page (`templates/clients/client/index.hbs`, `components/clients/drain-details.hbs`,
  `models/node.js`): show who started the drain (`LastDrain.AccessorID`, "rebalancer") and the
  `norca.rebalance.reason`; this needs a `lastDrain` fragment on the node model (the UI has none today).
- After the UI change: `UiProd` and the tracked `bindata_assetfs.go` in norca-test, UI tests in the
  `norca-uitest:chromium` container, and `design/ui-design-review.md` updated when the feature is done.

**Docs** (`norca-doc`)

- `content/docs/job-specification/migrate.md`: the `rebalance` parameter, default, inheritance, and what makes
  a node a candidate. `job-specification/hcl2/` if it lists `migrate` keys. `api/json-jobs.md`: `Migrate.Rebalance`.
- New `content/docs/features/rebalancer.md` (what it does, opt-in, guards, the relation to the node scaler and
  disruption budgets), `configuration/rebalancer.md` (the `rebalancer` block, linked from
  `configuration/server.md` like the autoscaler's), `operations/metrics-reference.md`,
  the event stream page (topic `Rebalance`), `commands/operator/rebalancer.md` (phase 2).
- `norca/CHANGELOG.md` `## Unreleased` entries.

**norca-deployer** (`E:\orchestrate\norca-deployer`)

- Jobs: the deployer submits no jobs of its own with `migrate` blocks (its workbook examples under
  `examples/workbook/` may show the field; optional).
- Server configuration: a top-level plan block `rebalancer:` (like `bus:` and `metrics_store:`,
  `pkg/plan/types.go`), validated in `pkg/plan`, written by `internal/engine/generator.go` into the
  `server { rebalancer { ... } }` block of every server (the same settings on every server, since the leader
  can change). Until then `server_settings.extra` already works. Docs in `doc/configuration.md`, synced into
  norca-doc's Deployer section.
- Node protection: `client_settings.meta: { norca.rebalance.protect: "true" }` works today; document it in
  `doc/node-labels-and-pools.md`.
- Node pools: if a per-pool switch is added later (section 2.4), `NodePoolConfig` gets the meta key.
- Data movement (section 6): no change. The relay needs no new port, and the firewall keeps the client HTTP
  port closed between clients.

**Rigger** (`E:\orchestrate\norca\rigger`)

- **No code change.** Rigger decodes job blocks with Norca's own `jobspec2.DecodeJob`
  (`rigger/cli/norcaapi/jobdecoder.go`) into Norca's API job, through local `replace` directives
  (`rigger/cli/go.mod` lines 77-81), so `migrate { rebalance = true }` in a module's job passes through and
  release drift compares it like any field. Add one decode test in `rigger/cli/norcaapi`.
- Modules (`norca-registry/modules`): stateless service modules (for example `traefik`, `otel-collector`,
  `openobserve`) may expose a variable such as `rebalance` (default false) that sets the field. Stateful ones
  (`postgres`, `nats`, `seaweedfs`, `rustfs`) should not. A module change needs a version bump and signing.
  Optional, after phase 1.

## 6. Data movement

### 6.1 How it works today

`ephemeral_disk { migrate = true }` (which implies `sticky`) makes the scheduler prefer the previous node
(`scheduler/generic_sched.go` `findPreferredNode`). When the replacement lands on another node, its client
(`client/allocwatcher/alloc_watcher.go`, `remotePrevAlloc`):

1. waits for the previous allocation to be terminal (`Alloc.GetAlloc` RPC to the servers);
2. asks the servers for the previous node (`Node.GetNode`) and takes its `HTTPAddr`;
3. calls `GET https://<old node>:4646/v1/client/allocation/<id>/snapshot` **directly on the old client's
   HTTP API**, with the client certificate of the node, `TLSServerName = client.<region>.norca`, and the
   migrate token (an HMAC of the alloc ID with the old node's secret, `NodeClientAllocsResponse.MigrateTokens`);
4. streams the tar into a temporary alloc dir and moves `local/` and `alloc/data` in.

A failure is soft (`client/allocrunner/migrate_hook.go`): the client logs a warning, empties the directory and
starts the task with no data. No task event, no alloc status says so.

The data path itself was the inherited one, with one Norca change (the TPM key for the client certificate). What changed is **the network the code runs in**:

- A region spans datacenters joined by a VPN (`cluster_address`, `cluster_cidrs`), and the deployer's firewall
  (`internal/platform/firewall/firewall.go` `Rules`, doc `networking-and-tuning.md#firewall`) opens on
  **servers** HTTP 4646 (from `api_cidrs`), RPC, Serf and the bus ports; on **clients** only the allocation
  port range (and `extra_ports`). **The client HTTP port is opened nowhere**, within a datacenter or across
  them. With `default_deny` the snapshot request cannot connect, the migration soft-fails, and the data is
  lost silently. norca-doc `getting-started/production/requirements.md` still says the clients must reach each
  other's HTTP port for this, and `job-specification/ephemeral_disk.md` promises a best-effort migration
  "even if the previous allocation was on another client".
- Norca's direction is that clients talk to servers only (RPC 4647 and the bus 4649 over mTLS), servers
  route to each other, and cross-datacenter traffic between clients is workload traffic only. Opening every
  client's full HTTP API (which also serves exec, fs and the proxied server API) to every other node to move a
  tar file goes against that.
- Two more problems of the current path, independent of the network: **(a)** a node that a drain empties can be
  deleted by the node scaler as soon as the drain completes, before the new client pulled the data (the drain
  completes when the allocations are stopped, not when their data has been taken); **(b)** the receiver used to
  write `filepath.Join(dest, hdr.Name)` and follow symlinks it had just created (`streamAllocDir`). (b) is fixed
  since 2026-12: the receiver checks every entry name and symlink target and writes through an `os.Root` of the
  destination. Every channel keeps that check.

For the rebalancer this meant that allocations with `migrate = true` had to be pinned until the data path
worked. Phases 4 and 5 built it (sections 6.4 and 6.5), so they are not pinned: their data follows them.

### 6.2 The options

**A. System bus, JetStream object store.** A per-region object store bucket on the servers (precedent: the
Rigger bundles store, `rigger_bundles.go`, `CreateOrUpdateObjectStore`, `MaxBytes` carved from
`bus.max_storage`). The old client uploads the alloc dir when its allocation stops; the new client downloads it.

**B. Relay through the servers over RPC (no storage).** A new client streaming RPC
`Allocations.Snapshot`, registered like `Allocations.Exec` and `FileSystem.Stream` (`client/alloc_endpoint.go`,
`client/fs_endpoint.go`): the new client calls it through `RemoteStreamingRpcHandler` (`client/rpc.go`); a
server forwards it over the old node's existing RPC session (`NodeStreamingRpc`, `norca/norca/client_rpc.go:282`)
with the migrate token as the check; the tar comes back over the same connections. This is not "the bus" but
the other channel Norca already has between nodes and servers; it answers the network problem without storing
anything.

(A variant of A without storage, a core-NATS relay node -> node, was rejected: nodes have no subscribe
right on the bus by decision S1 of the bus review, per-transfer publish grants would need a reconnect, and
core NATS has no flow control beyond disconnecting a slow consumer at 64 MiB pending.)

A store-and-forward through an S3 bucket (presigned URLs, the old client uploading before it reports the
allocation terminal) would also survive the deletion of the old node, problem (a). It is set aside for now:
the relay covers the rebalancer's case, where the old node stays up during the drain.

### 6.3 Comparison of the data paths

| | A. Bus object store | B. RPC relay |
| --- | --- | --- |
| Reach across datacenters | Yes (clients reach the bus of any server) | Yes (clients reach servers on 4647) |
| New ports / firewall | None | None |
| Security | Nodes have **no JetStream rights** (bus review S1); object store subjects carry random chunk IDs, so per-allocation grants are impossible; would need server-mediated upload/download anyway | mTLS end to end on existing sessions; the servers admit only the node that runs the replacement; the migrate token is checked by the old client; nothing at rest |
| Size limits | Bounded by `bus.max_storage` (default 4 GiB **shared** with events, telemetry, Consul KV, Rigger bundles); data replicated `min(3, servers)` times on the **servers' disks**, next to Raft | None at rest; bandwidth of one server per transfer |
| Load on the control plane | High: bulk data in the servers' process and disks, over the routes between datacenters three times | Data passes through one server's network and memory buffers (streamed, no disk) |
| Old node gone after the drain (node scaler deletes it) | Works if the upload finished before the allocation was reported terminal | **Fails**: the old node must be up when the new one pulls |
| Old node lost unexpectedly | Lost (nothing was uploaded) | Lost |
| Cleanup | Server deletes; bucket TTL | Nothing to clean |
| Failure modes | Bus not ready, storage full (would refuse other streams' writes); JetStream meta leader change mid-upload | Server restart mid-stream (retry from start), old client busy |
| Fits Norca's rules | Against the bus design ("internal, bounded, never starve the control plane", section 6 of the bus design) | Yes; same pattern as exec and fs streaming |

### 6.4 The data path

1. **B, the relay through the servers**, for every allocation with `migrate = true`, replacing the direct
   client-to-client HTTP pull. It needs no store, no port and no setting, and works across the datacenters of a
   region under the deployer's firewall. It covers the rebalancer's case fully: during a drain the old node is
   up.
2. **Authorization.** Only a node may ask, by its node secret, and only for the previous allocation of an
   allocation it runs that migrates its data; an ACL token or a workload identity, even a management token, is
   refused. The servers do not pass the caller's secret on; the old node checks the migrate token.
3. **Failures.** A migration that fails stays soft (the task starts without the data), but no longer silently:
   a task event "Previous data not migrated: <reason>". A cut or idle stream, or a server restart in the middle,
   is retried from the start a bounded number of times.
4. **Metrics** `norca.client.allocs.migrate.{bytes,duration,failed}`; the direct path of 6.5 adds the label
   `path`.
5. **The client HTTP snapshot endpoint is removed** (`GET /v1/client/allocation/<id>/snapshot`) together with
   the HTTP pull; its only caller was the alloc watcher. The Raft and CSI snapshots are other endpoints and stay.
6. **Not A** for bulk data.
7. Docs: `requirements.md` and `ephemeral_disk.md` say that clients need not reach each other, and that the old
   node must still be up and connected when the replacement pulls; the node scaler's scale-down deletes a node
   right after its drain, so a node whose allocations migrate data should carry `norca.scale.protect` or live
   outside a node group (problem (a)).

### 6.5 The direct path inside a datacenter

The relay carries every byte through one or two servers. For large alloc dirs that loads the control plane,
and inside one datacenter it is a detour: the two clients sit on the same network. A second path copies the
same snapshot directly from the old client to the new one, **inside a datacenter only**. Between datacenters
the data always takes the relay; no client port is opened across them.

**Modes.** The new client chooses, by its agent setting:

```hcl
client {
  alloc_migrate {
    mode = "auto"     # "auto" (default), "direct" or "relay"
    port = 4651       # the listener of the direct path
  }
}
```

| Mode | Old node in the same datacenter | Old node in another datacenter |
| --- | --- | --- |
| `auto` | Direct; if the connection cannot be made (refused, a connect timeout of 5s, a refused TLS handshake or certificate, no direct address published) or the old node answers busy (503), forbidden (403) or not found (404), the relay for this attempt and the rest of the migration | The relay, at once; the direct path is not tried |
| `direct` | Direct only; a failure is retried like a relay failure and ends with the task event | No migration: the task event "Previous data not migrated: direct mode, the previous allocation is in datacenter <dc>" |
| `relay` | The relay | The relay |

A failure after the first byte (a cut stream) is retried on the same path; only a failure to connect or a
busy, forbidden or not-found answer makes `auto` switch to the relay: the relay has no transfer cap and the
servers check the token again, so a busy old node or a stale address does not cost the data. Both paths count in the same
`norca.client.allocs.migrate.*` metrics, which get the label `path` (`direct`, `relay`); the task event names
the path of the last attempt, and the receiving client logs the path of a migration that brought the data.

**The listener.** Every client opens a TLS listener on `alloc_migrate.port` (default 4651, beside the bus ports
4649, 4650 and 4652) that serves **only** the snapshot of an allocation: no exec, no file system, no proxied
server API. It uses the client's agent certificate and requires a client certificate of the region
(`client.<region>.norca`; an agent that runs a server and a client carries this name beside the server name,
which the deployer issues). With TLS off in the agent, the listener is not opened and `auto` uses the relay. The
node publishes the address (the host of its advertised HTTP address with this port; a client advertises no RPC
address of its own) in the node attribute `norca.alloc_migrate.address`; the servers pass it to the new client
with the direct token.

**Authorization: a direct token that only a same-datacenter replacement gets.** The servers make a second
token beside the migrate token, the *direct token*: an HMAC of the allocation ID, a fixed purpose string and
the datacenter of the old node, keyed with the old node's secret. `Node.GetClientAllocs` gives it to a node only
for a replacement in the **same datacenter** as the previous allocation. The old client accepts a direct
request only with a valid direct token for its own datacenter, so a node in another datacenter cannot use the
direct path even when the network would let it through, with or without the deployer's firewall. The mTLS
client certificate keeps everyone but the region's nodes off the port.

**Data.** The same tar of `allocFS.Snapshot` in the same frames with the end frame as the relay, and the same
receiver with its `os.Root` path check; only the transport differs.

**Firewall (deployer).** The deployer opens the port on clients only, and only to the clients of the same
datacenter: a new firewall setting `migrate_cidrs`, per datacenter (default: the addresses of the plan's
client hosts in that datacenter). Machines that a node group creates later have addresses the plan does not
know, so a datacenter with node groups needs `migrate_cidrs` set to its client network; without it those
nodes reach each other only by the relay, which `auto` handles.

**Problem (a) stays.** The direct path, like the relay, needs the old node up; the deletion by the node scaler
right after the drain is not changed by it.

## 7. Comparison of implementations

### 7.1 Ways to build it in Norca

| | A. **Drain-based rebalancer** (recommended) | B. Per-allocation eviction (descheduler) | C. Trigger on blocked work only | D. Node scaler consolidation | E. Placement-time preemption |
| --- | --- | --- | --- | --- | --- |
| What it does | Empties one node through the drainer; the scheduler places the replacements | Evicts single allocations (`Alloc.Evict`) chosen by a policy; the scheduler places them again | Like A, but only when blocked work exists that the emptied node would fit | Drains the least busy node of a `NodeGroup` and deletes the machine | When a large allocation does not fit, stops lower-priority allocations to make room |
| End state | One node empty, returned to the pool | Allocations spread differently; no node is guaranteed empty | One node empty, the waiting work placed | One machine fewer | The large allocation runs; others are stopped or wait |
| Disruption budgets | Applied by the drainer gate | Must be checked per eviction | Applied by the drainer gate | Applied by the drainer gate | Not applied: preemption is by priority |
| Replacements landing back | Impossible (node draining) | Likely, unless the node is made ineligible, which turns it into A with more steps | Impossible | Impossible (node removed) | n/a |
| Works on fixed hardware | Yes | Yes | Yes | No (needs a cloud `NodeGroup`) | Yes |
| Idle clusters get consolidated | Yes | Yes | No | Only where node groups exist | No |
| Reuses existing machinery | Drainer, scheduler, node endpoints, events | Eviction endpoint, scheduler | As A plus `collectBlocked` | All of it exists | Scheduler preemption |
| Main risk | Simulation and scheduler disagree (met by the scheduler's own checks, pins, blocked-eval cancel) | Churn without a clear end state | Needs a faithful simulation to know the waiting work fits | Only cloud capacity | Kills work that was running fine |
| Verdict | **Phase 1** | Later, if partial consolidation is wanted | **Phase 3b**, as a mode of A | Complementary: A where there are no node groups (section 2.2, step 1) | Not for this goal |

### 7.2 How other orchestrators approach it

| System | Mechanism | Opt-in / opt-out | Disruption control | Lesson for Norca |
| --- | --- | --- | --- | --- |
| Kubernetes descheduler | A separate controller evicts pods by strategy (for example low or high node utilization, duplicates, topology spread violations); the scheduler places them again | Opt-out per pod by annotation; namespaces can be excluded | PodDisruptionBudgets on every eviction | Eviction without simulating where the pod goes can evict pods that then stay pending: A simulates first and cancels on blocked work |
| Kubernetes Cluster Autoscaler scale-down | Finds an underused node, simulates placing its pods elsewhere, drains and deletes it | Opt-out per pod and per node by annotation | PodDisruptionBudgets; pods with local storage are not moved by default | Same simulate-then-drain shape as A, but its goal is removing capacity; Norca's node scaler plays this role |
| Karpenter consolidation | Simulates removing or replacing nodes with cheaper ones, then drains them | Opt-out per pod or node (`do-not-disrupt`) | PodDisruptionBudgets plus node disruption budgets | Shows the value of a disruption budget at node level: `max_concurrent_drains` counted over every kind of drain (R7) |

Norca's choice differs in one deliberate way: rebalancing is **opt-in** per group, where the systems above
are opt-out. Norca's scheduler places once and never revisits a placement, so jobs today are written with that
promise; moving them without their consent would change it silently.

## 8. Phased plan

Each phase ships on its own, default off or invisible to jobs that do not opt in. Phases 4 and 5 did not
depend on 1-3 and went first, because they fixed a gap that existed; both are built. Go work follows the Go skills; commits
are signed off (`-s`) and name failing checks and causes.

### Phase 1: opt-in and the rebalancer core (default off)

- `norca/api/tasks.go`, `norca/norca/structs/structs.go`, `structs.generated.go`, `norca/jobspec/parse.go`,
  `norca/command/agent/job_endpoint.go`, `norca/norca/structs/diff.go` (+ the missing `Migrate` diff),
  registration warnings (`norca/norca/job_endpoint_hooks.go` or a new `job_endpoint_hook_rebalance.go`).
- `norca/norca/rebalancer/{config,planner,snapshot,rebalancer}.go`: section 2 with the requirements R1-R13 of
  section 4.
- `norca/norca/rebalancer_server.go`: setup, system identity (`rebalancerACLToken`, in-memory secret set at
  leadership like `setAutoscalerSecret`), the applier on `Node.UpdateDrain` / `Node.UpdateEligibility`,
  `publishRebalanceEvent`; `norca/norca/stream/topics_rebalance.go`; `structs.TopicRebalance`.
- `norca/norca/leader.go` (SetLeader beside the autoscaler), `server.go` (setup beside `setupAutoscaler()`,
  `Reload`), `config.go` (`Config.Rebalancer`, beside `Config.Autoscaler`).
- `norca/command/agent/config_rebalancer.go`, `config_norca_blocks.go`, `config.go` (field, Copy, Merge).
- `norca/helper/telemetry/names.go` comment (family `rebalancer`).
- The `scope` setting and `migrate { rebalance_scope }`; the placement hint of R13 in `DesiredTransition`
  and the scheduler, set by the drainer for a rebalance drain with `scope = "datacenter"` and for narrowed
  groups (R13).
- Interaction with node scaling: skip pool x datacenter covered by an enabled `NodeGroup` (section 2.2).
- Tests: planner unit tests (fragmentation, opt-in, pins, datacenters, spread pool, concurrency with other
  drains), `Reconcile` with a real state store, a server test with ACLs (audit entry, `LastDrain.AccessorID
  == "rebalancer"`, events received through an event stream subscription), jobspec v1/v2 parse, diff, agent
  config parse/merge/reload, the placement hint in the scheduler (both scopes, a narrowed group, an
  infeasible hint). `-race` on the rebalancer package.
- Docs: `features/rebalancer.md`, `configuration/server.md`, `job-specification/migrate.md`,
  `api/json-jobs.md`, metrics reference, event stream topic; CHANGELOG.
- Deployer: plan block `rebalancer:` and generator; doc + norca-doc sync (deployer pushed before norca-doc).
- Lab (`E:\orchestrate\norca-lab`): new case `rebalance`: one pool, one datacenter, 4 clients sized so the
  free space fragments; jobs A (opted in, count 6, disruption `max_unavailable = 1`) and B (not opted in).
  Checks: dry run reports and starts nothing; real mode drains only a node holding A only; B never moves; the
  budget holds during the drain; a blocked evaluation cancels the drain and restores eligibility; after
  completion the node is eligible and a large job fits; `norca.rebalancer.*` metrics in `/v1/metrics`;
  `Rebalance` events on the bus events stream. A second datacenter in the case checks that with
  `scope = "datacenter"` no replacement leaves its datacenter, and that with `scope = "region"` a replacement
  may, except for a group with `rebalance_scope = "datacenter"`.

### Phase 2: operator surface

Built 2026-12-21 (plan file `design/rebalancer-phase2-plan.md`; final lab run 20261221-223727, 110/0, norca
9aa7d6e4d).

- RPC `Operator.RebalancerStatus` (operator read, always answered by the leader, never blocking),
  `GET /v1/operator/rebalancer`, `api.Operator().RebalancerStatus`, `norca operator rebalancer status
  [-json]`: the live configuration and mode, last pass, fragmentation per pool x datacenter, plans, skips
  with their kinds and reasons, active, backed-off and cooldown nodes. Lists are never null.
- `norca node status -verbose`: the last drain, who started it, who requested it, its meta, and the counted
  start of a cooldown carried across the node's own drain.
- Manual node move (section 2.0): RPC `Operator.RebalancerMove` (node write, forwarded to the leader),
  `PUT /v1/operator/rebalancer/move`, `api.Operator().RebalancerMove`, `norca operator rebalancer move -node
  <id> [-scope datacenter|region] [-dry-run]`. It applies the checks of Decision 2 (section 2.0: the node
  checks, R7 and the simulation; not the cooldown, the threshold, `max_candidate_utilization`, the acceptance
  or the unit skips) for that node only, also with the automatic loop off, and starts the same kind of drain
  (marked as the rebalancer's, supervised, restored); it is refused under `dry_run` unless it is itself a dry
  run. The answer names the plan or the reason of a refusal. An event and an audit entry for each request, as
  in R10 (a request that fails with an error gets only the audit entry).
- Supervision with the loop off (section 2.0, Off): the loop runs while the server leads and either
  `enabled = true` or drains of the rebalancer exist.
- The cooldown rule, the self-drain mark and `DrainMetadata.CountedStartedAt` (section 2.3); the cancel of a
  running drain on protection; the meta `norca.rebalance.requested_by` (R12).
- A drainer fix found on the way (9393e032d): a new leader's job watcher restarted its query from index 1
  after a job registration, so a drain could hang.
- UI: rebalancer card on the servers page; client page drain origin and last drain; placement panel row.
  UiProd + `bindata_assetfs.go`; UI tests in the container; `ui-design-review.md`. The UI shows and does not
  act, and is region-local.
- Docs: `commands/operator/rebalancer.md`, UI docs; the deployer's `rebalancer:` rows `enabled` and
  `node_cooldown` follow the two rules above.
- Lab: step `rebalance-manual` (loop off: a refused move, a dry run, a real move with supervision and restore,
  the `node status -verbose` check); `rebalance-dry` and `rebalance-active` read the status API and CLI.

### Phase 3a: the scheduler's checks and scores, the datacenter report

Built and merged (2026-12-22, plan file `design/rebalancer-phase3a-plan.md`).

- `norca/scheduler/placement_sim.go`: `PlacementSim`, the checks and the score of one allocation on one named
  node (section 2.2). Its only input is a snapshot with the moves so far, so 3b can ask it about one
  allocation and one target. It refuses to answer for a job
  whose current version the scheduler would not place yet.
- The planner ranks and checks the targets with it, after the CPU and memory filter; the pins it covers are
  lifted (R4). The budget and the turns, the check right before a start, and the stop of a planning pass for
  a manual move (section 2.2).
- `max_score_loss` (section 2.4), per allocation and without bin packing. The refusal names the allocation, the
  node and the part of the score that lost most. A manual move gets the feasibility checks and not this
  refusal: the operator named the node, and the plan shows the loss.
- Colocated groups do not move as a unit: that needs an order in the drainer, which is not part of phase 3.
- The report of replacements that changed datacenter (section 2.3): a list in the status and an event per
  allocation, no metric.
- A fix of the scheduler itself: the score of an even spread depended on the map order when a value had no
  allocation left, for example after a planned stop. Without the fix the score, and so a refusal, would be
  random. It changes real placements, so it is a commit of its own.
- The scores and the datacenter changes in the plan, the events, the status API, `norca operator rebalancer
  status` and `move`, and the card of the UI; the deployer key `max_score_loss`; the docs list what the
  rebalancer weighs and what it does not.
- Lab: `rebalance-feasible` (static ports and a required `separate`: a refused and a real manual move),
  `rebalance-score` (`score_loss` with the default limit), and the datacenter report in `rebalance-region`.
  Final run 20261222-042634, 151/0, norca 8d5b9ef75. The case also found that a drain could stop more
  allocations of a group than `migrate.max_parallel` allows (older than 3a, fixed in 8d5b9ef75).

### Phase 3b: the manual allocation move and the blocked-work mode

Plan: `design/rebalancer-phase3b-plan.md`, with "Changed while it was built". Built before the fixes of the scheduler
review (user, 2026-12-22); the plan names the review leads that touch it. It closes the rebalancer.

- **The improvement** is the growth of the largest free block (section 2.2, step 5) instead of the drop of F.
- **One budget** of scheduler checks for the whole pass, in place of phase 3c.
- **`trigger = "blocked"`** (section 2.2). The blocked work comes from the stored evaluations, not from
  `collectBlocked`: the tracker of the leader knows no groups and is empty after a change of leader.
- **Manual allocation move** (section 2.0): RPC `Alloc.Move` (namespace `alloc-lifecycle`), `PUT
  /v1/allocation/<id>/move` (a body with an unknown key is refused), `api.Allocations().Move`, `norca alloc move`.
  Events: `AllocationEvicted` and a `Rebalance` event, `RebalanceAllocMoved`, with the requester and the target.
- The deployer writes `rebalancer.trigger`; the card of the UI shows the trigger and the blocked work.
- Lab: the steps `rebalance-move` and `rebalance-blocked` of the case `rebalance`
  Final run 20261222-131601, 305/0, phase 3b plus the fix of the evaluation broker (`fix/eval-broker-notifier`).

### Phase 3c: evaluation on an observer (dropped)

The idea was to run the repeated evaluation on an observer (`prefer_observer`), so that the leader works only when a
drain is needed. The user dropped it on 2026-12-22: by the measurements a pass costs the leader a few seconds per
interval at 5000 nodes, against a second path through the pass, a server RPC, a fallback and a key to maintain. Phase 3b
caps the scheduler checks of a pass instead. The plan with the measurements stays in
`design/rebalancer-phase3c-plan.md`.

### Phase 4: alloc data through the servers (relay)

Built, merged 2026-12-20.

- Client: streaming RPC `Allocations.Snapshot` on the old side (migrate token check, the existing
  `allocFS.Snapshot`, frames of at most 64 KiB with an explicit end frame, so a stream cut at a tar block
  boundary is not taken for a complete one); `remotePrevAlloc` calls it through `RemoteStreamingRpcHandler`
  instead of the HTTP API, with bounded retries and an idle timeout; the path check of `streamAllocDir` stays.
- Server: `ClientAllocations` relays it over the old node's session, or through the server that holds that
  session; it admits only the node that runs the replacement (6.4, point 2) and drops the caller's secret
  before it forwards.
- `Node.GetClientAllocs` answers with an index that covers a replacement whose previous node is gone, so the
  client sees it at once.
- A task event when previous data was not migrated; metrics `norca.client.allocs.migrate.*`.
- The HTTP snapshot endpoint and the HTTP pull are removed.
- Rebalancer: phase 1 does not pin `migrate = true` (R4).
- Docs: `ephemeral_disk.md`, `requirements.md`, `concepts/filesystem.md`, metrics reference, the allocation
  API page (the new event type), the node group page (the deletion limit of 6.1 (a)).
- Tests: client and server streaming tests (with TLS, in the Linux test container because of the TLS
  interception on the workstation), the refusals (no token, management token, workload identity, another
  node, another region), retries, a tar with `../` and symlink entries refused, the event through a
  subscription.
- Lab: extend `multidc`: a job with `ephemeral_disk { migrate = true }` writes a file, the node is drained,
  the replacement on another node in another datacenter reads it, with the deployer firewall on
  (`default_deny`) and the old node's HTTP port closed; a lost replacement node gives the task event.

### Phase 5: the direct path inside a datacenter

Built, merged 2026-12-21.

- Client: the `alloc_migrate` block (`mode`, `port`; validated: the three modes, a port 1-65535 that is not one
  of the agent's other ports); the snapshot listener (TLS, client certificate of the region, the snapshot
  only, a bound on concurrent transfers); the node attribute with its address; the choice of path in
  `remotePrevAlloc` by mode and datacenter, with the switch to the relay in `auto`.
- Server: the direct token in `structs` (beside `GenerateMigrateToken` / `CompareMigrateToken`), given by
  `Node.GetClientAllocs` only for a replacement in the datacenter of its previous allocation.
- Metrics: the `path` label on `norca.client.allocs.migrate.*`; the task event names the path.
- Deployer: the client firewall rule for the port, sources `migrate_cidrs` per datacenter (default the plan's
  client hosts of that datacenter); the plan key and its docs; the `client { alloc_migrate { } }` block from
  `client_settings` (or typed keys) on every client.
- Docs: `ephemeral_disk.md`, `configuration/client.md` (`alloc_migrate`), `requirements.md` (the port, inside a
  datacenter only), metrics reference; deployer `networking-and-tuning.md` (the rule and `migrate_cidrs`).
- Tests: the mode table (same and other datacenter, connect failure, cut stream), the direct token (another
  datacenter, another allocation, wrong node secret), the listener refuses a request without a region client
  certificate and any other RPC, TLS off means no listener, the receiver shared with the relay.
- Lab: extend `multidc-migrate`: two clients in one datacenter (or a second client VM in one of the three),
  a migration there takes the direct path (`path="direct"` in the client's metrics or log), one across
  datacenters takes the relay; with the port closed, `auto` falls back to the relay; with `mode = "direct"`
  a cross-datacenter migration gives the task event.
