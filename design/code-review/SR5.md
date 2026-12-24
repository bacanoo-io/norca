<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR5 Reconciler

**Session 1 of 2.** Session 2 needs the harness of SR0 (last section).

- Commit reviewed: main 3c5614d77. Branch `review/sr5-reconciler`, tests only, no production code changed.
- Reviewer: Claude Opus 5.6. Date: 2026-12-22.
- Read: `S/reconcile.go`, `reconcile_util.go`, `reconcile_gate.go`, `reconcile_scale.go` completely; the reschedule, disconnect and expiry parts of `T/structs.go`; the parts of `S/generic_sched.go` that use the results; `N/state/state_store_job_scale.go`; the parts of the heartbeat, the evaluation broker and `Node.UpdateAlloc` that decide whether a finding can happen.
- Not read: the deployment watcher (only promotion), the drainer, the rebalancer.

Paths as in the plan: `S/` scheduler, `T/` norca/structs, `N/` norca. Line numbers are of 3c5614d77.

## Tooling baseline

| What | Result |
| --- | --- |
| `go vet ./scheduler/ ./norca/structs/` | clean |
| `go test ./scheduler/` (whole package, before the test of SR5-033 was added) | ok, 162 s |
| `go test ./norca/structs/` (before the test of SR5-032 was added) | ok, 2.3 s |
| `go test -race ./scheduler/ -run _Review_` | ok, 5.3 s |
| `go test ./scheduler/ ./norca/structs/ -run _Review_` at the end | ok, 44 tests skipped |
| the same with `NORCA_OPEN_FINDINGS=1` | all 44 fail as described below |
| 15 mutations of the formulas in the code | 14 found by the tables; the 15th is the boundary of SR5-032 |

Tests: `S/reconcile_review_{tables,properties,findings,helpers}_test.go`, `T/reschedule_review_test.go`. A test of an open finding is skipped with its ID; `NORCA_OPEN_FINDINGS=1` runs it.

## Counting table of `computeGroup`

"Stops" is `remove`, "places" is `existing`. A service group unless said otherwise.

| State of the allocation | Set | Stops | Places | Once in each? |
| --- | --- | --- | --- | --- |
| pending or running, node fine | untainted | 1 | 1 | yes |
| marked to migrate | migrate | 1 | 1 | yes |
| on a node that is down or gone | lost | 0 | replaced below `count` | yes |
| failed, due now | rescheduleNow | **0** | 1, placed above `count` too | **no: SR5-009** |
| failed, due later or no attempts left | untainted | 1, but can not be stopped | 1 | **no: SR5-007** |
| failed or complete, group with `max_client_disconnect`, never disconnected | ignore | 0 | 0 | **no: SR5-001** |
| complete (service) or stopped by the server | none | 0 | 0 | yes |
| complete (batch) | untainted | 1 | 1 | yes |
| running, client just disconnected | untainted or rescheduleNow | 1 or 0 | 1 | yes |
| unknown, not replaced | untainted | 0 | 1 | as intended |
| unknown, already replaced | untainted | 0 | 1, and its replacement 1 | **no: SR5-002** |
| unknown, expired | lost | 0 | replaced below `count` | yes |
| client is back | reconnect (untainted) or stop | 1 or 0 | 1 or 0 | yes |
| canary, not promoted | untainted, taken out through `canaries` | 0 | 0 | yes |
| canary, client disconnected or just back | untainted, **not** in `canaries` | **1** | **1** | **no: SR5-004** |
| canary, failed and due | rescheduleNow | 0 | **1** | **no: SR5-027** |
| canary, stopped | none, but still in `canaries` | - | counts as a canary that is there | **no: SR5-005** |

`filterByTainted` puts every allocation in exactly one set: checked for all 1,728 combinations of client status, desired status, time of the disconnect, migrate mark, node status and `max_client_disconnect`.

## Checked formulas

"Intended" is the reviewer's judgement against the documentation. "Yes, but" names the finding for the inputs where it fails.

| Formula | Code | Intended | Documented | Test |
| --- | --- | --- | --- | --- |
| stops = known untainted + migrating - count | `S/reconcile.go:1091` | yes, but SR5-003, 007, 008, 009 | no | CountTable, RandomStatesConverge |
| placements = rescheduled + lost up to count + the rest with new names | `S/reconcile.go:787-825` | yes, but SR5-002, 009, 027 | no | CountTable, RandomStatesConverge |
| update limit | `S/reconcile.go:736-775` | yes, but SR5-017 | `update`: max_parallel | UpdateLimitTable, RollingUpdateSteps |
| destructive updates now = min(old ones, limit - placements inside the deployment) | `S/reconcile.go`, `computeDestructiveUpdates` | yes, but SR5-020 | same | UpdateLimitTable |
| canaries wanted | `S/reconcile.go:630-655` | yes, but SR5-005, 016, 020 | `update`: canary | CanaryTable |
| desired total of a new deployment | `S/reconcile.go:528-570` | yes, but SR5-016, 021 | no | RollingUpdateSteps (no migration) |
| deployment complete | `S/reconcile.go:1029-1051` | yes, but SR5-018 | `update`: auto_revert | DeploymentCompleteTable |
| scale: indexes from count - ScaleAdded up are outside | `S/reconcile_scale.go` | yes, as long as the names have no gap (SR5-008) | autoscaler page | ScaleAddedTable |
| next reschedule = fail time + delay, within 1 s is now | `S/reconcile_util.go:497-545` | yes | the second of tolerance is not | RescheduleTimeTable |
| batches of 5 s | `S/reconcile.go`, `createLostLaterEvals` | yes | no | FollowupBatchTable |
| constant, exponential, fibonacci, max_delay | `T/structs.go:11445` | yes | yes, equal | DelayTable, DelayBounds |
| the delay goes back | `T/structs.go:11472` | partly: SR5-029, 032 | no | DelayReset |
| attempts in the interval | `T/structs.go:10805` | yes | yes, equal | AttemptsTable |
| validation of attempts, delay and interval | `T/structs.go:6759` | no: SR5-031 | no | RecommendedInterval |
| expiry = last unknown + max_client_disconnect | `T/structs.go:11676` | yes, but SR5-014 | yes, equal | ExpiredTable |
| client stop = lost + stop_after + max(5 s, kill timeouts) | `T/structs.go:11377` | yes, but SR5-010 | the page leaves out the kill timeout | ClientStopTable |
| batches of the disconnect timeout | `S/reconcile.go`, `createTimeoutLaterEvals` | yes, but SR5-013 | no | read only: the same loop as above |
| name index: next, highest, duplicates | `S/reconcile_util.go:640-847` | yes, but SR5-012, 026 | no | AllocNameIndex_Review_Table, _Properties |
| which one is kept after a reconnect | `S/reconcile.go`, `pickReconnectingAlloc` | see SR5-035 | `group`: best node score | ReconnectTable |

Not checked: the in-place updates by a table (read only); the desired total with migrations (only the red tests).

## Answers to the questions

1. **Counting:** the table above. Seven states are not counted exactly once.
2. **A set that differs from the counted one:** `computeStop` counts without unknown allocations and stops from a set with them (SR5-003). It draws names from an index that also holds lost, failed and rescheduled allocations, which it can not stop (SR5-007, 008). `requiresCanaries` counts stopped canaries (SR5-005).
3. **Map iterations that stop after n:** `computeDestructiveUpdates` and the migrations go by name. `computeStop` ends in a loop in map order whenever the names did not give enough (SR5-007, 008) or are not unique (SR5-003, 008). The choice of the lost allocations to replace is in map order too; they are equal except for the name.
4. **Names:** two live allocations can have one index: during a canary deployment (intended), for an unknown allocation and its replacement (intended), and for a second canary (SR5-026). An index with two or more duplicates is never released (SR5-012).
5. **`now`:** no. `reconcile_util.go:573`, `WaitClientStop` and `AppendState` read the clock themselves (SR5-014, 034).
6. **A state in which nothing happens any more:** yes: SR5-005, 006, 015, 021, 022, 028 and, until the follow-up evaluation, 033.

## Findings

Every finding has a red test unless it says otherwise. "Hurts a running cluster" means: seen by users without an unusual setup of the test. Impact and State: all are open, no fix was made.

### SR5-001 [high] With `max_client_disconnect` a failed allocation is replaced at once and without limit, and a completed batch allocation runs again

- Where: `S/reconcile_util.go:328` (filterByTainted)
- Kind: logic defect. New. Block B18.
- Scenario: a group sets `max_client_disconnect`. An allocation that never lost its client fails. As it is terminal and not reconnecting, it goes to `ignore`; its place is empty and is filled at once. There is no delay, no attempt is counted, and `attempts = 0` does not stop it: a job that crashes restarts across the nodes without a pause. A completed batch allocation goes the same way: every later evaluation of the job runs it again.
- Evidence: `MaxDisconnectFailedAllocKeepsRescheduleDelay`, `MaxDisconnectFailedAllocNoReschedule`, `MaxDisconnectCompletedBatchNotRunAgain`. `N/node_endpoint.go:1689` creates the evaluation on the failure.
- Proposed fix: ignore only allocations the server has stopped. Two existing cases of `TestReconciler_Disconnected_Client` expect today's behaviour ("ignore-reconnect-completed", "keep-original-alloc-and-stop-failed-replacement"). After the fix a failed replacement of an allocation that comes back is counted again; `reconcileReconnecting` then has to stop it, or a healthy allocation stops in its place.
- Hurts a running cluster: yes, every group with `max_client_disconnect`.

### SR5-002 [high] While an allocation is unknown and replaced, a lost one is not replaced and a scale up does nothing

- Where: `S/reconcile.go:802` (computePlacements)
- Kind: logic defect. New.
- Scenario: count 3, one client is disconnected and its allocation replaced: 4 allocations count as existing. Another node goes down: 3 are left, so nothing is placed, and 2 run until the client is back or `max_client_disconnect` (hours) is over. The same for a scale up by 1.
- Evidence: `UnknownDoesNotHideLost`, `UnknownDoesNotHideScaleUp`
- Proposed fix: do not count an unknown allocation whose replacement is live.
- Hurts a running cluster: yes, with `max_client_disconnect`.

### SR5-010 [high] Any other evaluation ends the wait of `stop_after_client_disconnect`

- Where: `S/reconcile_util.go:571`, `S/reconcile.go`, computeGroup
- Kind: logic defect (time and ordering). New.
- Scenario: a node goes down; the allocation is marked lost and stopped, and its replacement has to wait for 95 s. The next evaluation of the job, whatever its reason, finds a stopped allocation, which is in no set, and fills the place at once. Two allocations run at the same time. The page names the setting for "allocations requiring exclusive access to an external resource".
- Evidence: `StopAfterDisconnectHoldsForAllEvals`; with the whole scheduler `StopAfterDisconnectSecondEval`
- Proposed fix: look at stopped lost allocations without a replacement until `WaitClientStop` is over.
- Hurts a running cluster: yes: two writers on one resource.

### SR5-003 [medium] An unknown allocation is stopped in place of a known one (lead 2, confirmed)

- Where: `S/reconcile.go:1091-1185`
- Scenario: count 3 to 2 with web[2] unknown and replaced. One has to stop; if the unknown one is first in the map, 3 keep running and no evaluation follows.
- Evidence: `StopsKnownNotUnknown` (100 runs)

### SR5-004 [medium] A canary whose client disconnects or comes back makes an old allocation stop

- Where: `S/reconcile.go:726`: only the untainted canaries stay in `canaries`
- Kind: logic defect. New.
- Scenario: count 3 and one canary. The canary's client disconnects: 4 allocations count, and one healthy allocation of the old version is stopped. It is not placed again before the promotion, because a placement without a lost allocation waits for it. A second canary is placed as well.
- Evidence: `DisconnectedCanaryStopsNoOther`, `ReconnectingCanaryStopsNoOther`
- Hurts a running cluster: yes, with canaries and `max_client_disconnect`.

### SR5-005 [medium] A canary that was stopped still counts, and no other is placed

- Where: `S/reconcile.go:634, 726`
- Kind: logic defect. New.
- Scenario: the node of the only canary goes down while no other node has room. The stop is written. When a node joins, the stopped canary counts as one of one. The deployment can not be promoted and fails at its progress deadline; with `progress_deadline = 0` it stays.
- Evidence: `StoppedCanaryIsReplaced`; with the whole scheduler `CanaryAfterLackOfNodes`
- Hurts a running cluster: yes, in a full cluster.

### SR5-006 [medium] A lost allocation that finds no node at first is not replaced before the promotion, the resume or the approval

- Where: `S/reconcile.go`, computeReplacements: only placements with a previous allocation pass while the deployment holds
- Kind: logic defect. New; the general case behind a part of lead 47.
- Scenario: while canaries wait, a node goes down and the cluster has no room. The lost allocation is stopped; the blocked evaluation sees only an empty place, and an empty place waits. The old version runs with fewer allocations for as long as the operator takes. The gate page promises the replacement.
- Evidence: `LostUnplacedIsPlacedLater`, `LostUnplacedIsPlacedLaterAtGate`. For a paused deployment and for a migration whose replacement finds no node: read only.
- Hurts a running cluster: yes, in a full cluster.

### SR5-007 [medium] A scale down stops a running allocation and keeps the place of a failed one

- Where: `S/reconcile.go:1091, 1096, 1147`
- Kind: logic defect. New.
- Scenario: count 3 to 2; web[2] failed and has no attempts left, two run. The failed one is counted but can not be stopped, so one of the two running ones stops, chosen in map order. 1 of 2 runs, and nothing follows.
- Evidence: `ScaleDownKeepsRunning`
- Hurts a running cluster: yes, with limited attempts.

### SR5-008 [medium] A scale down stops a random allocation when the highest names are lost or used twice

- Where: `S/reconcile.go:1147-1185`
- Kind: logic defect, not deterministic. New.
- Scenario: count 5 to 3 while web[4] is lost: the name to stop is web[4], which is stopped already, so any of the four others stops. The names get a gap, and `reconcile_scale.go` finds the allocations of a scale up by their names. The same with two allocations web[2].
- Evidence: `ScaleDownWithLostStopsHighest`, `ScaleDownWithDuplicatesStopsHighest` (100 runs each)
- Proposed fix for 003, 007 and 008 together: choose from the allocations that can be stopped, ordered by index, not from names.

### SR5-009 [medium] A rescheduling is placed although the count is reached

- Where: `S/reconcile.go:787, 1091`
- Kind: logic defect. New.
- Scenario: web[0] failed and waits for a node; the count goes from 3 to 2, and web[1] and web[2] run. Nothing stops, and web[0] is placed: 3 run with count 2, until something else evaluates the job.
- Evidence: `RescheduleNotAboveCount`

### SR5-011 [medium] While a lost allocation waits, a failed one is stopped without a replacement

- Where: `S/reconcile.go:561, 865`
- Kind: logic defect. New.
- Scenario: `stop_after_client_disconnect`, one allocation lost, one failed and due. The placements of the group are left out, the stop of the failed one is not. Its replacement comes later as a new allocation without the reschedule tracker: delays and attempts start again.
- Evidence: `DelayedLostKeepsFailed`

### SR5-013 [medium] One allocation with `max_client_disconnect = 0` drops the timeouts of the whole group (lead 27, confirmed)

- Where: `S/reconcile_util.go:598`, `S/reconcile.go`, createTimeoutLaterEvals
- Scenario: the old version of the job had 0, the new one an hour, and both have an allocation on the client that disconnects. The error is logged, and no allocation of the group becomes unknown.
- Evidence: `ZeroMaxDisconnectOfOneAlloc`. The page does not say what 0 means.

### SR5-014 [medium] The evaluation of the disconnect timeout can run before the timeout

- Where: `S/reconcile.go`, createTimeoutLaterEvals; `T/structs.go:11509` (AppendState)
- Kind: time. New.
- Scenario: the evaluation waits until `now + max_client_disconnect`, but the expiry counts from the later moment at which AppendState reads the clock. The gap is small; the same happens when the clock of the server that evaluates is behind. The allocation is not expired, and no other evaluation is made. It goes on when the heartbeat timer turns the node to down, which other groups with a longer timeout can hold back.
- Evidence: `DisconnectTimeoutEvalFindsExpired`
- Proposed fix: one `now` for both, and the tolerance of 1 s that rescheduling has.

### SR5-015 [medium] A delayed evaluation names a follow-up evaluation and does not create it

- Where: `S/generic_sched.go:338, 357` (block B18, stage SR6)
- Kind: logic defect. New.
- Scenario: the delayed evaluation of web[0] runs when web[1] has just failed. It writes the ID of a new evaluation into web[1], but creates none, because it was delayed itself. The evaluation of web[1]'s own failure then sees that web[1] waits for another one. web[1] stays failed until something else evaluates the job.
- Evidence: `FollowupOfDelayedEval` (whole scheduler)
- Hurts a running cluster: yes; needs two failures close together, more likely with many evaluations waiting.

### SR5-028 [medium] An allocation whose follow-up evaluation was cancelled is never rescheduled

- Where: `S/reconcile_util.go:537`; `N/eval_broker.go:648` cancels the older pending evaluations of a job
- Kind: logic defect. New. Links: SR7a.
- Scenario: a batch covers failures of 5 s. Its evaluation becomes due while another one of the job runs and a newer one waits; the broker keeps the newer one. It reschedules what is due, but not the allocation that is due up to 5 s later: that one names an evaluation that is cancelled.
- Evidence: `CancelledFollowup`. The cancelled evaluation is written into the state by the test; the way through the broker is read only.
- Proposed fix for 015 and 028: make a new follow-up evaluation when the named one is not waiting.

### SR5-033 [medium] A follow-up evaluation takes the place of the blocked one, however late it is

- Where: `S/generic_sched.go:338-341` (stage SR6)
- Kind: logic defect. New.
- Scenario: one allocation has just failed and is rescheduled in an hour; another one of the job finds no node in the same evaluation. No blocked evaluation is made. A node that joins a minute later wakes nothing. With only a disconnect timeout as the follow-up, the wait is `max_client_disconnect`.
- Evidence: `BlockedNextToFollowup` (whole scheduler)

### SR5-016 [medium] A version replaces migrating allocations without a canary or a deployment

- Where: `S/reconcile.go:528-540, 633, 999`
- Kind: logic defect. New; the case without a gate of lead 44.
- Scenario: count 1 with `canary = 1`; the node drains when the new version is registered. Nothing is left to update destructively, so there is no canary and no deployment: the new version replaces the old one unchecked, and `auto_revert` has nothing to revert. With some of the allocations migrating, the desired total is too low by their number.
- Evidence: `CanaryWhenAllMigrate`, `DeploymentWhenAllMigrate`
- Hurts a running cluster: yes, mostly groups with count 1.

### SR5-017 [medium] A migrating allocation that is not healthy yet gives its place of `max_parallel` back

- Where: `S/reconcile.go:756`
- Kind: logic defect. New.
- Scenario: `max_parallel = 1`; the first updated allocation is not healthy yet and its node drains. Its replacement and the next update start together: 2 of 3 are down.
- Evidence: `MigratingUpdateHoldsMaxParallel`

### SR5-018 [medium] A deployment succeeds before its last allocation is healthy

- Where: `S/reconcile.go:1043`; `N/state/state_store.go`, updateDeploymentWithAlloc
- Kind: logic defect. New. Links: SR10.
- Scenario: `HealthyAllocs` never goes down when a healthy allocation is lost or migrates. Its replacement counts again, so 3 of 3 are "healthy" while the last one has just started. The version becomes stable, and a failure afterwards reverts nothing.
- Evidence: `LostHealthyNotCountedTwice`

### SR5-020 [medium] A group with count 0 starts an allocation while an old one is unknown (from lead 38)

- Where: `S/reconcile.go`, computeUpdates, computeDestructiveUpdates, computeCanaries
- Kind: logic defect. New.
- Scenario: a client is disconnected; a new version sets the count to 0. The unknown allocation is not stopped, counts as one to update, and its replacement starts.
- Evidence: `CountZeroPlacesNothing`; with the whole scheduler `CountZeroWithUnknown`

### SR5-021 [medium] A gated version with a lower count waits for more allocations than it has (lead 46, confirmed)

- Where: `S/reconcile.go:536`. Evidence: `GateDesiredTotalLowerCount`

### SR5-022 [medium] A lost allocation is not replaced while a version waits, with a lower count or with `stop_after_client_disconnect` (lead 47, confirmed)

- Where: `S/reconcile.go:802` compares with the count of the waiting version. Evidence: `GateLostWithLowerCount`, `GateLostWithStopAfter`

### SR5-023 [medium] A group that the waiting version removes does not migrate (lead 48, confirmed for the reconciler)

- Where: `S/reconcile.go:423`. A lost allocation of the group is not replaced either (read only). The part about the drainer belongs to SR10. Evidence: `GateRemovedGroupMigrates`

### SR5-025 [medium] A retried evaluation replaces an unknown allocation a second time

- Where: `S/reconcile_util.go:423, 520`
- Kind: idempotence. New.
- Scenario: the evaluation that replaces an unknown allocation is applied in part and tries again. The allocation still names this evaluation and is not terminal, so it is rescheduled again although it has a replacement.
- Evidence: `RetryPlacesNoSecondReplacement`

### SR5-027 [medium] A canary that is rescheduled hides a lost allocation

- Where: `S/reconcile.go:802`. New. The lost one is not replaced now, and because of SR5-006 not later either.
- Evidence: `FailedCanaryDoesNotHideLost`

### Low

| ID | Where | What | Lead | Test |
| --- | --- | --- | --- | --- |
| SR5-012 | `S/reconcile_util.go:756` | `UnsetIndex` lowers a local copy; an index with two or more duplicates is never released | 25 | UnsetIndexManyDuplicates |
| SR5-019 | `S/reconcile.go:428` | The stopped allocations of a removed group are stopped again in each evaluation: the plan is never empty | new | RemovedGroupConverges |
| SR5-024 | `S/reconcile.go:1003` | Whether a group is in a new deployment depends on the map order of the groups. Needs an in-place update in one group while another already runs the version without a deployment; no way to that state was found | 36 | DeploymentNotByGroupOrder |
| SR5-026 | `S/reconcile_util.go:813` | With more canaries than `count`, a new canary can get the name of one that runs | new | NextCanariesNoDuplicate |
| SR5-029 | `T/structs.go:11460` | A fibonacci series that starts again adds the last delay of the old one: 45 s instead of 5 s | new | FibonacciAfterReset |
| SR5-030 | `T/structs.go:11329` | `NextRescheduleTime` reads the policy before its nil check; `updateRescheduleTracker` does the same. Not reachable: the validation refuses a service or batch group without a policy | 28 | NextRescheduleTimeNoPolicy |
| SR5-031 | `T/structs.go:6759` | "Set the interval to at least X" with X set is refused (exponential) | new | RecommendedInterval |
| SR5-032 | `T/structs.go:11472` | The delay goes back only when the next one would be above `max_delay`; an allocation that fails once a month climbs step by step | new | DelayResetBelowCeiling |

### Notes

- **SR5-034**: `time.Now` instead of the time of the evaluation: `S/reconcile_util.go:573`, `WaitClientStop`, `AppendState`. Proposal: pass `now`. Known from the plan.
- **SR5-035** (lead 37, confirmed by reading): the scores compared after a reconnect come from two evaluations with different cluster states. The page says "best node score", so the code does what is written. A question for the maintainer, not a defect of the arithmetic. No red test.
- **Lead 38, rejected as written**: `uint(0) - 1` makes the range the whole bitmap, which is bounded; the names are right (`NextCanariesCountZero`, green). That count 0 gets there at all is SR5-020.
- A scale down with a migrating allocation stops the migrating one, whatever its index. So the names can have a gap by design, and "names 0 to count - 1" does not hold as an invariant.
- The comment in `NextCanaries` says that count 3 with 5 canaries uses the indexes 4 and 5. The code uses 3 and 4.
- The batches let a rescheduling run up to 5 s, and the tolerance 1 s, before its `delay`.
- `viableAttempts` with `fibonacci` makes a slice of `attempts` elements without a limit on `attempts` (read only, not measured).

## Documentation against code

`norca-doc` b61e0db.

| Page | Documentation | Code | Right side |
| --- | --- | --- | --- |
| group, `stop_after_client_disconnect` | the server reschedules after `heartbeat_grace` + 90 s | + the largest kill timeout, 5 s at least (105 s in the example) | code |
| group, `max_client_disconnect` | replacements follow the reschedule policy | true for disconnected ones; failed ones ignore it (SR5-001) | page |
| group, `max_client_disconnect` | nothing about 0 | 0 is accepted and breaks the timeouts (SR5-013) | to decide |
| group, `max_client_disconnect` | the warning speaks of version 1.3.0 of another product | Norca has no such version | correct the page |
| reschedule | nothing about when the delay goes back | after a run longer than `max_delay`, only at the ceiling (SR5-032) | add to the page |
| reschedule | `delay` is the time to wait | up to 5 s less in a batch, 1 s less by the tolerance | add to the page |
| update, `canary` | canaries for every destructive change, without stopping others | not when the allocations migrate (SR5-016); others can stop (SR5-004) | page |
| update, `max_parallel` | updated at the same time | can be more (SR5-017) | page |
| update, `auto_revert` | stable when all allocations were healthy | can be earlier (SR5-018) | page |
| migrate, `max_parallel` | must be less than `count` | not checked | page: a warning at registration |
| gate | a lost allocation is replaced, a draining node is left | not always (SR5-006, 022, 023) | page |

Compared and equal: the defaults of `update`, `migrate` and both `reschedule` policies; the fibonacci example (5, 5, 10, 15, 25); `max_delay` ignored for `constant`; attempts and interval; `max_parallel = 0`; the blue/green example; the scaling section of the autoscaler page (`ScaleAdded`, failed and paused deployments).

## Contracts offered

- `filterByTainted` is a partition.
- For a group without a deployment and without failed, unknown or duplicate allocations, one evaluation reaches `count` and the next one does nothing (1,000 random states; with lost ones only when no scale down is needed). The result does not depend on the order of the allocations.
- Without in-place updates, the order of the groups changes nothing (200 random jobs, 10 orders each).
- A rolling update takes ceil(count / max_parallel) steps when each step becomes healthy (all counts to 12).
- Not offered: names without a gap after a scale down.

## Waits for the harness (session 2)

Listed with the events and checks in the work report, `wt\schedrev\reports\SR5.md`.
