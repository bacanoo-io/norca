<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR7 session a: worker, eval broker, blocked evaluations

- **Stage:** SR7, questions 1 to 3, lead 30. Session b (plan queue, applier, periodic) is not part of it
- **Commit reviewed:** adb4b6dc1 (base dfc9ceb3d and 9 commits). Branch of the tests: `review/sr7a-queues`, tests only
- **Reviewer:** Claude Opus 5.6, 2026-12-23
- `N/` is `norca/`, `S/` is `scheduler/`, `T/` is `norca/structs/`

Read whole: `N/blocked_evals*.go`, `eval_broker.go`, `fsm_quota.go`, `fsm_node_resync.go`, `S/network_policy.go`. In part: `worker.go` (150 to 940), the FSM functions that write what a scheduler reads, `eval_endpoint.go` (Dequeue, Reblock), `leader.go` (restore and reaping).

## Part A: the commits

| Commit | Verdict | Remarks |
| --- | --- | --- |
| 42251a6ea wake-ups around a leader change | ready | An index is either in the state when it is looked up, or the FSM notes it in the tracker that is already on. No write falls between the two (reasoned for each order of read, note and block). Nothing is retried twice: the second try has a newer snapshot |
| eddfe299a per_alloc volumes | ready | Costs one try per release. Its known gap (the first failure names no volume) stays |
| 4477251cf autoscaler | ready | Uses the same `IsReplaced` as the scheduler. The loop over replacements ends also with a cycle |
| 04bbf52c5 job restart | ready | One more evaluation per restart of a system job, which can place missing allocations before the first stop. Harmless |
| c485ec655 lost replacement | ready | `getsLost` keeps the rule for clients that are waited for |
| ba5a3cecd unusable volumes | ready | Same function as at the node. The reasons of skipped ones are not recorded, as it was before for those after the first failure |
| 10f3d30a5 score without room | ready | |
| fafc10e57 simulation | ready | Test tool only |
| adb4b6dc1 nodes, allocations, quotas | ready | See below |

On adb4b6dc1:

- **Waits for ever:** none found that the running tracker would wake. `concerns` says yes when it does not know. The size used for a quota is a lower bound (no cores, no `memory_max`), so it does not say "no room" wrongly.
- **Loop:** no. `concerns` is used for the restore only, and each index noted is below the snapshot of the next try. A server that is behind by several entries can try more than once until it has caught up, as before.
- **Lock:** the three passes over nodes, allocations and quotas run without the lock. `concerns` reads the state under it, for one evaluation at a time (0.4 ms on average from the author's figure of 1.9 s for 5000, not measured again). These reads take no lock of the tracker or broker, so no deadlock.
- **Race:** `classes`, `quotas` and `namespaces` belong to the goroutine of the restore; a second restore has its own. The race detector finds nothing.
- **Missing, not a regression:** an allocation that the servers marked lost on a ready node is not counted as an end (only complete and failed are). That happens after a restore of the state only; it belongs to SR7-004.
- **Missing test:** none that has to come first. The fixes of SR7-001 to 003 need a row in `lastChange` and in `TestBlockedEvals_ChangedBeforeRestore` each.

## Part B

### 1. Tooling

| Command (container, 3 CPUs) | Result |
| --- | --- |
| `./norca -run 'TestBlockedEvals_\|TestFSM_EndedByServers\|TestEvalBroker_\|TestBlockedStats_\|TestLeader_Restore\|TestBlockedResource'` | ok, 33 s |
| the new tests with `NORCA_REVIEW_RED=1` | each finding SR7-001 to 010 has a test that fails; the ordinary ones pass |
| `-race ./norca`, nearly the same selection | ok, no race |
| `./scheduler`, `simtest`, `./norca/structs`, `./norca/autoscaler`, `./command`, the tests named by the 9 commits | ok |
| `golangci-lint --new-from-rev=fafc10e57 ./norca/` | 0 issues |

Tests: `N/blocked_evals_events_test.go`, `N/eval_broker_review_test.go`.

### 2. Answers

**Question 1, broker.**

- *One evaluation per job in flight:* holds (200 random runs, `TestEvalBroker_Properties`).
- *Priority:* right inside one queue with different job IDs. Wrong between types (SR7-005) and between jobs of the same ID in two namespaces (SR7-006).
- *Nack, delivery limit:* nothing is lost in the random runs: each evaluation was acked, cancelled or went to the failed queue. The nack changes the evaluation itself (SR7-007) and one number (SR7-008).
- *Delay heap:* read, and covered by existing tests. Note 1.
- *Leader change:* the broker is flushed, tokens of before are refused, and the state is enqueued again (read).

**Question 2, blocked.** The table. "Late" is an evaluation whose snapshot is older than the event and that blocks after it.

| Event | What wakes it | Tracked | Late | Test |
| --- | --- | --- | --- | --- |
| node registers, grows, changes class or attributes | `Unblock(class)` in `applyUpsertNode` | yes | yes | `Events`: new node, larger node, other class |
| node ready, eligible, end of a drain | `Unblock(class)`, `UnblockNode` | yes | yes | `Events` |
| host volume on a node | `Unblock(class)`; checked per node | yes | yes | `Events` |
| driver healthy again, host or CNI network added | nothing, the class is ineligible | no | no | SR3-001, SR3-002, fixed elsewhere; not tested here |
| allocation ends by a report of its client | `UnblockClassAndQuota`, `UnblockNode` | yes | yes | `Events` |
| allocation stopped by a plan | its quota and `separate` at once; the room when the client reports, which is when it is free | yes | yes | existing |
| allocation marked lost by a resync of its client | **quota, separate: nothing**; the room comes with the ready node | no | no | SR7-004 |
| allocation ended by the reconcile after a restore | quota; **room, separate: nothing** | partly | partly | SR7-004 |
| quota raised, used less, namespace taken off it | `UnblockQuota` | yes | yes | `Events` |
| quota deleted | refused while in use (read) | - | - | - |
| namespace deleted | `UnblockQuota` | read | read | - |
| colocate partner placed or changed in place | `UnblockAllocAffinity` | yes | yes | `Events`, existing |
| separate neighbour ends or changes its meta | `UnblockSeparated` | yes | yes | `TestFSM_EndOfNeighbour_Unblocks` |
| CSI volume registered or changed | `Unblock` for the classes with its plugin | yes | yes | `Events` |
| CSI claim released | `UnblockWaiting` | yes | yes | existing |
| CSI node plugin healthy | `Unblock(class)`; checked per node | yes | yes | `Events` |
| CSI controller healthy, on a node the job can use or never saw | `Unblock(class)` | read | read | - |
| **CSI controller healthy, on a node the job excludes** | nothing | no | no | SR7-002 |
| preemption turned on | `UnblockWaiting` | yes | yes | `Events` |
| **a running job gets a lower priority** | nothing | no | no | SR7-003 |
| **network policy deleted, changed to `best_effort`** | nothing | no | no | SR7-001 |
| memory oversubscription ends (region, pool) | `UnblockWaiting` | yes | yes | existing |
| scheduler algorithm, pool settings otherwise | nothing: no node fits that did not before | - | - | `TestBlockedEvals_WokenByPreemption` |
| too many plan attempts | `UnblockFailed`, by time | yes | - | existing |
| the job itself changes | its new evaluation | yes | yes | existing |

A successful evaluation that is written and tracked again keeps no hole: an event between the two writes is found by the second one (read; `ReblockEval`).

**Question 3, statistics.** The sum of a job is that of its blocked evaluation, the total is the number of tracked ones, and all return to 0 (2000 random steps, `TestBlockedStats_Properties`). The sums by datacenter and class are too high, SR7-009.

### 3. Formulas

| Formula | Place | Intended | Documented | Test |
| --- | --- | --- | --- | --- |
| delay after nack n: initial for n = 1, (n - 1) * subsequent after | `nackReenqueueDelay` | yes | not compared | `TestEvalBroker_Nack_Delay` |
| failed after `deliveryLimit` deliveries | `Nack` | yes | not compared | `TestEvalBroker_DeliveryLimit` |
| ready: highest priority, then lowest create index | `ReadyEvaluations.Less` | **no**, SR7-006 | "priority ordering" | `TestEvalBroker_PriorityAcrossNamespaces` (red) |
| pending: the one with the highest priority, then modify index stays, the others are cancelled | `MarkForCancel` | yes | none | existing |
| missed: snapshot index < index of the event | `missedUnblock`, `missedWait` | yes, but SR7-010 | none | `Events` |
| demand by datacenter and class | `generateResourceStats` | **no**, SR7-009 | "requested by blocked evals" | `TestBlockedStats_ByClassOfGroup` (red) |

### 4. Invariants

| Invariant | Holds | Test |
| --- | --- | --- |
| at most one evaluation of a job at a worker | yes | `TestEvalBroker_Properties` |
| no evaluation is lost by the broker | yes | `TestEvalBroker_Properties` |
| the highest priority first | in one queue with different job IDs | `TestEvalBroker_Properties`; red: SR7-005, 006 |
| each event that makes room wakes who waits, tracked or late | no: SR7-001 to 004 | `TestBlockedEvals_Events`, `TestFSM_EndedByServers_Unblocks` |
| the statistics return to 0 | tracker yes; broker no, SR7-008 | `TestBlockedStats_Properties` |

### 5. Leads

- **30:** confirmed, SR7-009, red test.

### 6. Findings

0 critical, 0 high, 4 medium, 6 low.

#### SR7-001 [medium] The end of a required network policy wakes nobody

- Where: `N/fsm_network_policy.go`; `S/network_policy.go` (checked for the class)
- What: a job in host mode is selected by a policy with `enforcement = "required"`, so each node is refused and its class noted as ineligible. The policy is deleted or set to `best_effort`: no function of the FSM tells the tracker. A later change of a node of the class does not wake the job either, as the class is ineligible. The job waits until it is evaluated for another reason.
- Likely: whoever sees the job pending corrects the policy, and expects that it starts.
- Admin policies go the same way (read).
- Test: `TestBlockedEvals_Events/network_policy_*`: not woken in 5 s, placed by a forced evaluation
- Fix: a new `blockedWait` "network policy", read from the reason of the checker, woken by each upsert or delete of a policy or admin policy; for the restore, the index of the two tables. A deletion leaves no object, so the index of the table is what is needed.

#### SR7-002 [medium] A CSI controller that is healthy again wakes nobody when the job excludes its node

- Where: `applyUpsertNode`; `CSIVolume.Schedulable`
- What: a volume whose plugin needs a controller takes no work without a healthy one. The controller runs on infrastructure nodes, the job has a constraint on others. The class of the controller's node is ineligible for the job, so its report wakes nobody.
- Likely: controllers on nodes of their own are a common setup; the job has to be placed while the controller is away.
- Test: `TestBlockedEvals_Events/CSI_controller_*`
- Fix: when a plugin gets its first healthy controller by a write of a node, wake the `volumeWait` of the volumes of the plugin ("takes no work" is among the reasons already; the one for readers comes with the fix of SR3-015). For the restore, the modify index of the plugin.

#### SR7-003 [low] A running job with a lower priority wakes nobody that could preempt it

- Where: `applyPlanResults`
- What: priority 80 waits for room that priority 75 has (10 apart are needed). The running job is registered with priority 20, updated in place. The waiting one stays blocked.
- Test: `TestBlockedEvals_Events/lower_priority_of_a_running_job`
- Fix: `applyPlanResults` compares the priority before and after for updates in place, as `metaChangedInPlace` does for meta, and wakes the `preemptionWait` of each type that may preempt.

#### SR7-004 [low] Allocations that the servers end do not wake all who wait

- Where: `N/fsm_node_resync.go`, `applyRestoreReconcile`
- What: a resync of a client marks its allocations lost and frees their quota, and wakes neither those that wait for the quota nor those with a `separate` rule. The reconcile after a restore wakes for the quota only, not for the room on the node nor for `separate`.
- Likely: rare; often the replacement takes the quota again.
- Test: `TestFSM_EndedByServers_Unblocks`, 6 of 8 cases red
- Fix: one function for "these allocations ended" (class, node, quota, separate), called by the three places. Count lost ones on ready nodes in `missedWaits.noteUnblocks` too.

#### SR7-005 [medium] The priority between the types of evaluations is taken from the wrong end of the queue

- Where: `ReadyEvaluations.Peek`
- What: it returns the last element of the heap, the first is the one that goes next. Service evaluations of priority 90 and 10 and a batch one of 50 wait: the service queue is judged by its 10, and the batch evaluation goes first. The longer the queue, the more often its last element is a low one.
- Likely: each worker takes all types by default. It shows when evaluations wait for workers, which is when the priority matters: a node failure, a new leader. More so since adb4b6dc1, which can put thousands of evaluations into the queue at a change of the leader.
- Test: `TestEvalBroker_PriorityAcrossTypes`
- Fix: return `r[0]`.

#### SR7-006 [medium] Jobs with the same ID in two namespaces are not ordered by priority

- Where: `ReadyEvaluations.Less`
- What: it compares the priority only when the job IDs differ. `web` in `dev` with priority 10 goes before `web` in `prod` with 90 when it is older. The order is not transitive then, so the heap can be wrong for others too (by reasoning).
- Likely: the same job in several namespaces is common; it shows as SR7-005.
- Test: `TestEvalBroker_PriorityAcrossNamespaces`
- Fix: compare the priority always. The queue never holds two evaluations of one job.

#### SR7-007 [low] A nack writes its delay into the evaluation

- Where: `Nack`, `e.Wait = ...`
- What: the evaluation is the object of the state store, which others read without a lock. When a blocked one that was nacked once blocks again, its `Wait` goes with it, and each later wake-up is delayed by it (the second part: read).
- Test: `TestEvalBroker_NackKeepsEvaluation`
- Fix: give the delay to `processWaitingEnqueue` as an argument.

#### SR7-008 [low] The unacked numbers are wrong after a nack of a failed evaluation

- Where: `Nack`; `Ack` picks the queue, `Nack` does not
- What: `_failed` keeps 1 too many, the type of the job has 1 too few, below 0.
- Test: `TestEvalBroker_StatsOfFailed`
- Fix: the same choice of the queue as in `Ack`.

#### SR7-009 [low] The demand by datacenter and class is too high (lead 30)

- Where: `generateResourceStats`
- What: web asks for 100 MHz on class a, db for 200 on class b. Both classes show 300. Metrics only; node scaling does not use it (read).
- Test: `TestBlockedStats_ByClassOfGroup`
- Fix: book each group for its own datacenters and classes. A group that several classes could take still counts for each; the documentation should say so.

#### SR7-010 [low] A change of any quota counts as a class that was not seen

- Where: `missedUnblock`; `unblock` leaves it out already
- What: quotas and classes share one map. An evaluation that waits for room is tried again when any quota changed while the scheduler had it, for example by each plan that stops an allocation in a namespace with a quota. With such changes more often than one try takes, it is retried again and again.
- Test: `TestBlockedEvals_OtherQuotaMeanwhile`
- Fix: a map of its own for the quotas.

#### Notes

1. After a flush the watcher of the delay heap can take the due evaluation once more if the broker is on again at once; the same evaluation could then be ready twice. By reading, not reproduced.
2. When the write that cancels duplicates fails, they stay blocked in the state until the next leader. By reading.
3. An evaluation with a `separate` or `colocate` rule is tried again when anything ended or was placed in the namespace while the scheduler had it. In a namespace with constant change it is tried constantly. The change of a class does the same, by design.

### 7. Contracts for later stages

- A new reason to refuse a node that is no property of the node or its class needs a `blockedWait`, its event in the FSM, and a case in `lastChange`.
- What is checked per class must depend on nothing but the class. Network policies are the exception that is left (with SR3-001, 002 fixed).

### 8. Not checked

- No real change of the leader, no server that is behind, no lab run.
- System and sysbatch jobs in the table: the rows use service jobs. `UnblockNode` by existing tests and by reading.
- The pause, resume and stop of a worker, and its core scheduler: read, no new test.
- The whole `./norca` package; the cost figures of the author; the restore benchmark.
- How often SR7-005 and 010 happen under real load.

## Part C: review of the fixes (b9d546d30..d9775e1a6)

Commit reviewed: d9775e1a6 (`fix/sched-open-rest`), 2026-12-23. The diff was judged before the author's report. Nothing was changed on the branch; the tests below marked "throwaway" are not kept.

| Commit | Verdict | Remarks |
| --- | --- | --- |
| b9d546d30, 652fc1750, 9d2850d2b, d9775e1a6 tests | ready | |
| 4ac01d371 changelog | ready | |
| fc5d0c726 priority between types | ready | See "Order" |
| 7f8deb314 same ID in two namespaces | ready | The order is total now but for equal create indexes, which was so before |
| 394f9f04d network policies | ready | Any write of a policy wakes all that wait for one: one try each |
| 76cc45da4 CSI controller | ready | For readers only together with SR3-015, as the author says |
| 5dd60dac1 ended by the servers | ready, one improvement proposed | See below |
| 10ba3bfd9 other quotas | **change** | SR7-011: it loses a wake-up that was there before |
| c20ac73f9, 25256f031, 8a8351409 | ready | |
| e970a31c7 lower priority | ready | See below |

### SR7-011 [low] One that waits for a quota of reserved cores misses a new node

- Where: `missedUnblock`, the early `return false` for an evaluation that waits for its quota only
- What: a quota counts reserved cores with the MHz they have on a node. A job of 3 cores and a quota of 5000 MHz: 9000 on the only node, which is fast, so the quota refuses it. A slower node (3 * 1200 = 3600) registers while the scheduler has the evaluation. A tracked evaluation is woken by the new class; one that blocks after the event is not, and waits until something else changes.
- For an evaluation that escaped the classes (a constraint on a unique attribute) this is **new with 10ba3bfd9**: before, the comparison at the end of the function tried it again. For the others it is older, and my table above missed it. The same comparison is used for the restore on a new leader (by reading).
- Shown by a throwaway test of the tracker on both revisions (late, escaped: tried again before, tracked now; late, not escaped: tracked on both), and on a server for the not escaped one (not placed in 3 s, placed by a forced evaluation).
- Likely: rare. It needs `cores`, a quota, nodes of different speed and the event within one try.
- Fix: the check per node records `ConstraintFiltered["quota exhausted"]`, the check that does not depend on the node does not. An evaluation with that reason is compared with `nodeIndexes` too: a node that changed, not each allocation that ends. The needless tries that SR7-010 is about do not come back.

The other questions on 10ba3bfd9 (by reading):

- *A quota that the namespace gets later:* it only takes room away, so nothing has to wake. A change from quota A to B wakes those that wait for A. The quota is looked up anew in each try.
- *A job in two groups, one at the quota and one without room:* `waitsForNode` is true, so both the quota and the classes are compared. A namespace has one quota, so one name is enough.
- *Restore:* `concerns` gets the own quota only. Right.

### 5dd60dac1, what the servers end

- The three places give the same wake-ups now. Allocations that ended before are left out by the status before the write. No wake-up of the old code is lost.
- After a resync the class is woken while the node is not ready yet: a try for nothing, once, and the ready node wakes again.
- **Cost:** each ended allocation looks up its quota and sends one update for its class, also when thousands ended on the same class. A reconcile after a restore, applied by the state machine, with 5000 evaluations waiting for other classes (throwaway test, 3 CPUs, one run each):

| Ended | Before | After | Worked off after |
| --- | --- | --- | --- |
| 1000 | 0.06 s | 0.16 s | 0.27 s |
| 5000 | 0.32 s | 0.98 s | 1.45 s |
| 20000 | 1.31 s | 4.74 s | 6.63 s |

  Raft applies nothing else meanwhile. It is a rare operation, so this does not hold the merge. Proposed: collect the pairs of class and quota and the nodes first, and unblock each once. A resync ends the allocations of one node only and does not matter.

### e970a31c7, lower priority

- Right for the running tracker: the priority before is read before the write, and only updates in place of live allocations count.
- Restore: the lookup of the versions is done once, and only when an evaluation waits for preemption that is on. 0.1 s more in the worst case of the author (127 to 228 ms, not measured again) is acceptable.
- A lowering that is older than the kept versions of the job, all of them made while no tracker was on, is missed. Not worth more.

### Order: does anything starve?

- **Garbage collection and other core evaluations:** no. Their priority is 32767, above each allowed job priority (at most 32766, 100 by default). They go first in all cases now; before, `Peek` could put them behind.
- **Failed evaluations:** no. They have a queue and a reader of their own.
- **Evaluations of nodes, drains, deployments, periodic jobs, restores:** each has the priority of its job; no place creates one without a priority. So the replacement of a low priority allocation on a lost node waits behind a stream of higher ones. This was so inside a type; it now holds between types, for example for a system job of priority 50 behind service jobs of 80. It is the documented order.
- **What to watch (by reading):** a woken evaluation keeps its age and priority. Many waiting jobs of a high priority that are woken all the time, by ends of allocations in a busy class, can keep all schedulers busy and hold back all lower ones, of every type now. Before, a few of another type got through (6 of 1000 in the author's stream). No change asked for; if it shows, a small share for the oldest evaluation is the usual way out, and a decision on the design.

### Runs

- Race detector, `./norca -run 'TestBlocked|TestFSM_EndedByServers|TestEvalBroker_|TestLeader_Restore|TestFSM_.*(Resync|Restore)|TestNodeResync|TestRestoreReconcile'`: ok, 91 s, no race. It includes the former red tests, which are no longer skipped.
- Not run: the rest of `./norca`, the author's benchmarks, lint, a merge with the other branches. The conflict with `fix/sr3-feasibility` that the author names was not checked.
