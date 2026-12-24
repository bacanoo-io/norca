<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR4 Quota

- **Stage:** SR4 of [scheduler-review-plan.md](../scheduler-review-plan.md); blocks B18, B09, B16, S4-S6
- **Commit reviewed:** 3c5614d77; line numbers are of it. Branch of the tests: `review/sr4-quota`
- **Reviewer:** Claude Opus 5.6, 2026-12-22, one session
- `T/` is `norca/structs/`, `S/` is `scheduler/`, `N/` is `norca/`, `A/` is `norca/autoscaler/`

Read whole: `T/quota.go`, `S/quota.go`, `N/state/state_store_quota.go`, `N/state/events_quota.go`, `N/plan_apply_quota.go`, `N/fsm_quota.go`, `N/job_endpoint_hook_quota.go`, `N/quota_endpoint.go`. Read in part: the writes of allocations in `N/state/state_store.go`, the unblocks in `N/fsm.go`, `N/blocked_evals.go`, `N/plan_apply.go`, both schedulers, `S/stack.go`, `S/context.go`, `N/metrics_store_blocked.go`, `A/coordination.go`.

## 1. Tooling baseline

| Command (in `norca/`, 2 CPUs) | Result |
| --- | --- |
| `go vet` of the five packages below | clean |
| all tests of `norca/structs`, `norca/state`, `scheduler`, `norca/autoscaler` | pass (2 s, 10 s, 161 s, 2 s) |
| tests of `norca` named Quota, Blocked, MetricsStore, PlanApply, EvaluatePlan | pass (40 s) |
| the new tests with `NORCA_REVIEW_RED=1` | 15 tests fail, for 13 findings |
| 10 small changes of the code, one at a time, against the new tests | each makes a test fail |

Not run: the race detector, coverage, `golangci-lint`, fuzzing, the other tests of `norca`, a cluster.

## 2. Answers

1. **Do all checks use the same numbers?** Yes. The scheduler, the plan applier and the stored usage use `AllocQuotaResources` and `QuotaPlanDelta`, the same MHz per core and the same setting for `memory_max`. On the same snapshot the applier accepted every plan of the scheduler (random clusters, 583 plans), and refused 15 of the plans made on an old snapshot. Later plans never went over a limit.
2. **Is the stored usage a recount?** Yes, after each kind of write tried: plan, client update (also twice in one batch), garbage collection, namespace moved or deleted, quota changed, job purged, restore reconcile, snapshot and restore. The exception is a sum that overflows (SR4-002): both sides then hold the same wrong number.
3. **Does the scheduler see its own plan?** Yes, with its stops and preemptions. Over a limit that was lowered the order of stop and check gives another answer than the documentation (SR4-003).
4. **Who else reads quota numbers?** The autoscaler ceiling is too high while allocations are missing (SR4-012, lead 26). The check at submission leaves out cores (note). The blocked demand drops whole evaluations and adds up all tasks (SR4-005, SR4-007).

## 3. Checked formulas

"Doc" says whether the documentation agrees; "none" = it does not mention it.

| Formula | Place | Intended | Doc | Test |
| --- | --- | --- | --- | --- |
| limit 0 = no limit, below 0 = nothing, else value <= limit | `T/quota.go:464` | yes | yes | `TestQuotaLimit_CheckAdditional_Table` |
| refused = dimension grows and used + delta > limit | `T/quota.go:539` | yes, but SR4-002 | yes | the same |
| exhausted = used >= limit | `T/quota.go:477` | yes | yes | `TestQuotaLimit_Exhausted_Table` |
| ceiling = min over dimensions of floor(max(left, 0) / size) | `T/quota.go:579` | yes | yes | `TestQuotaRemaining_MaxAllocs_Table`, `_IsTheCeiling` |
| usage = sidecars + max(prestart, main + poststart, poststop) | `T/quota.go`, `aggregateQuotaTaskUsage` | yes | yes | `TestAllocQuotaResources_Table`, `_EqualsTheFit` |
| `memory_max` falls back to `memory` | the same | yes | yes | the same |
| cores = cores * MHz per core of the node | `TaskGroupQuotaResources` | yes; two phases: SR1-006 | yes | `TestTaskGroupQuotaResources_Cores`, `TestQuota_SchedulerAndApplier` |
| change of a plan = usage after - usage before | `QuotaPlanDelta` | yes | none | `TestQuotaPlanDelta_IsTheRecount` |
| stored usage = sum of the allocations that are not terminal | `N/state/state_store_quota.go:428` | yes | yes | `TestStateStore_QuotaUsage_IsTheRecount` |
| placed = floor(limit / size) | `S/quota.go` | yes | yes | `TestQuotaIterator_Limits_Table` |
| what the scheduler accepts, the applier accepts; what the quota refuses does not fit | `S/quota.go`, `N/plan_apply_quota.go` | yes | yes | `TestQuota_SchedulerAndApplier` |
| demand at submission = sum of count * group | `T/quota.go:806` | yes, without cores | cores not mentioned | `TestTaskGroupQuotaResources_Cores` |
| `task_defaults`, `task_max` | `N/job_endpoint_hook_quota.go:62,147` | yes, but SR4-009, SR4-010 | yes | `TestQuotaTaskDefaults_Table`, `TestQuotaTaskMax_Table` |
| Variables: bytes <= limit * 2^20; shown = MiB rounded up | `N/state/state_store_quota.go:527` | yes | rounding: none | `TestStateStore_QuotaVariables_Table`, `_IsTheRecount` |
| ceiling of the autoscaler = desired + fit | `A/coordination.go:68` | no: SR4-012 | "what still fits" | `TestAutoscaler_QuotaCeiling`, `_WhilePending` (red) |

**Not checked:** the per-quota samples of the metrics store (only read), allocations of the form before `AllocatedResources` (only read), the quota commands of the CLI (not read), the ceiling with cores on nodes of different speed (only read).

## 4. Leads

| Lead | Result |
| --- | --- |
| 26 (ceiling, owned by SR8) | confirmed, SR4-012 |
| small lead `N/metrics_store_blocked.go:83` | confirmed, SR4-007 |

No lead of section 4 of the plan names SR4 as its stage. All other findings are new.

## 5. Findings

Red tests are skipped with the ID; `NORCA_REVIEW_RED=1` runs them. Evidence below is their output.

### SR4-001 [high] Quota freed on a node class the waiting job cannot use wakes nobody

- Where: `N/blocked_evals.go:549-611` (`unblock`), called by `N/fsm.go:1121` through `UnblockClassAndQuota`
- Kind: code defect
- Scenario: a job waits for quota and has a constraint that rules out node class X. An allocation of the same quota completes or fails on class X. The unblock carries class and quota together, and an evaluation whose class entry is false is skipped, although it waits for the quota and not for the node.
- Effect: the quota has room and the job stays blocked until some other event. A stop by a plan is not affected: it unblocks by quota alone. Can hurt a running cluster, most of all with batch work and constraints in one quota.
- Evidence: `TestQuotaFreed_OnAnIneligibleClass`: "1 of 2 allocations in use, and the evaluation still waits for the quota". The control on the other class is woken. `TestQuotaIterator_BlockedEvalNamesClasses` shows that the scheduler makes such an evaluation.
- Proposed fix: an evaluation that waits for exactly the freed quota is woken whatever the class.
- Links: SR7
- State: open

### SR4-002 [high] A demand that overflows passes the quota and can hide the usage of others

- Where: `T/quota.go:540` (`used.Add(delta)`), `Add`, `Mul` and the sums of `aggregateQuotaTaskUsage`; no upper bound in `Resources.Validate`
- Kind: missing validation. The cause in the fit check is SR1-003; this is its effect on quotas
- Scenario: two sidecars of 2^62 MHz beside a small main task. `Job.Validate` accepts the job. The sum is below 0, the dimension "does not grow", and the scheduler places it.
- Effect: the stored usage of the whole quota goes below 0, so every namespace of it can start work above the limit. Anyone who may submit jobs can do this, unless `task_max` is set for the resource. How long it lasts depends on what the client does with such a task; that was not run.
- Severity: rated high. The maintainer may call it critical, because a quota is the limit between teams. SR1-003 is rated medium; this is a reason to raise it.
- Evidence: `TestQuotaIterator_OverflowHidesOtherUsage`: 7 allocations instead of 2, "the quota shows -9223372036854772308 of 1000 MHz". Also `TestQuotaIterator_OverflowPassesTheQuota`, `TestQuota_SumOverflow` (with `enforce = "submit"`)
- Proposed fix: an upper bound for each resource and for the count at validation; sums that stop at the largest value.
- State: open

### SR4-003 [medium] Over a lowered limit the scheduler refuses updates that keep the usage

- Where: `S/quota.go`, `SetTaskGroup`; `T/quota.go:539`
- Kind: code and documentation differ
- Scenario: 3 allocations use 1500 MHz, the limit is lowered to 1000. The scheduler takes the stop of the old allocation into the usage first (1000) and then checks the new one as growth (1500 > 1000). The plan applier would accept the plan, as `quotas.md` says, but never gets it.
- Effect: a change that could be made in place becomes a replacement and waits; no version change arrives. A drain stops an allocation without a replacement. Can hurt a running cluster, only after a limit was lowered or a namespace was moved into a full quota.
- Evidence: `TestQuotaIterator_UpdateOverLoweredLimit`: 0 of 3 updated in place, 0 of 3 replaced, 2 of 3 left after the drain. With the limit at 1500 all pass.
- Proposed fix: decide first which is wanted. Either compare with the usage before the stops of the same group, or say in the documentation that updates wait too.
- State: open, decision of the maintainer

### SR4-004 [medium] An evaluation that waits for a quota misses room on a node

- Where: `N/blocked_evals.go:312` (`missedUnblock`), 549 (`unblock`)
- Kind: code defect
- Scenario: one group of a job waits for quota Q, another for room on a node. The evaluation carries Q. An allocation of another quota ends on a node the second group could use.
- Effect: the second group stays blocked until Q changes.
- Evidence: `TestQuotaAndNode_WaitTogether`, both while it waits and while it is scheduled; the control without a quota is woken
- Proposed fix: an evaluation with a quota is also woken by its classes when a group of it failed for nodes.
- Links: SR7; same place as SR4-001
- State: open

### SR4-005 [medium] A group at the quota hides the demand of the other groups from node scaling

- Where: `N/metrics_store_blocked.go:44`
- Kind: code defect
- Scenario: as SR4-004. `collectBlocked` skips the whole evaluation when it names a quota.
- Effect: no node is added for the group that waits for one. The documentation says only that work blocked by the quota is not counted.
- Evidence: `TestQuota_BlockedDemandOfTheOtherGroup`: 0 MHz instead of 1000
- Proposed fix: skip the groups with `QuotaExhausted` in their metric, not the evaluation.
- Links: SR9
- State: open

### SR4-006 [medium] A system job with cores does not wait for the quota

- Where: `S/quota.go:186` (`FilterNode`), `S/scheduler_system.go:407`
- Kind: code defect
- Scenario: with cores the quota is checked for each node and a refused node counts as filtered. The system scheduler takes a filtered node for one the constraints rule out.
- Effect: the job is shown as complete, without a blocked evaluation, and is not tried again when quota is freed. The same job without cores waits as documented.
- Evidence: `TestQuotaIterator_SystemJobWithCores`: 2 of 5 placed, no blocked evaluation, queued 0, no failed group
- Proposed fix: do not count the node as filtered, or look at `QuotaExhausted` first.
- State: open

### SR4-007 [medium] The blocked demand adds up tasks that never run together

- Where: `N/metrics_store_blocked.go:83`
- Kind: code defect (known small lead)
- Scenario: a prestart task of 1000 MHz and a main task of 500.
- Effect: node scaling sees 1500 MHz, the scheduler and the quota count 1000. Too many or too large nodes.
- Evidence: `TestQuota_LifecycleOfTheBlockedDemand`: 1500 instead of 1000
- Proposed fix: use the lifecycle formula of the quota.
- Links: SR9
- State: open

### SR4-014 [medium] With a quota the time to place a job grows with the square of its count

- Where: `S/quota.go`, `SetTaskGroup`: `QuotaPlanDelta` goes over the whole plan for each placement
- Kind: performance
- Effect: a worker is busy for longer, only for large jobs in a namespace with a quota.
- Evidence: `BenchmarkQuotaIterator_LargeJob`, 400 nodes, 3 runs each, 2 CPUs:

| Count | Without quota | With quota |
| --- | --- | --- |
| 500 | 0.05 s | 0.11 s |
| 1000 | 0.13 s | 0.37 s |
| 2000 | 0.28 s | 1.22 s |
| 4000 | 0.66 s | 4.94 s |

- Proposed fix: keep the change of the plan up to date instead of adding it up again.
- State: open

### SR4-012 [medium] The quota ceiling of the autoscaler counts missing allocations twice (lead 26)

- Where: `A/coordination.go:68`
- Kind: code defect
- Scenario: 3 are desired, 2 exist, the quota allows 4. The ceiling is 3 + (4 - 2) = 5.
- Effect: the count is set above the quota, and the rest waits as a blocked evaluation. The quota itself holds.
- Evidence: `TestAutoscaler_QuotaCeiling_WhilePending`: 5 instead of 4
- Proposed fix: take the allocations that count in the quota in place of `desired`.
- Links: SR8 owns it
- State: open

### SR4-008 [low] Some writes give quota back and wake nobody

- Where: `N/fsm.go:1121` (returns at the first missing node, before the other allocations), `N/fsm_restore_reconcile.go:173`, `N/fsm_quota.go:93` (does not look at updates in place)
- Kind: code defect
- Scenario: a batch of client updates that starts with an allocation of a removed node; allocations marked lost after a restore; an update in place that loses its `memory_max`.
- Effect: as SR4-001, but rare.
- Evidence: `TestQuotaFreed_WritesThatWakeNobody`, three cases; each shows that the usage went down. That the scheduler makes the third write after memory oversubscription is turned off was only read.
- State: open

### SR4-009 [low] The default memory of a quota can make a valid job invalid

- Where: `N/job_endpoint_hook_quota.go:62`
- Scenario: a task sets `memory_max = 400` and no `memory`; `task_defaults.memory` is 512.
- Effect: the job is refused with a message about values the user did not write. With the built-in default of 300 it is valid.
- Evidence: `TestQuotaTaskDefaults_MemoryAboveMemoryMax`
- State: open

### SR4-010 [low] `task_max.memory_max` does not see a task without `memory_max`

- Where: `N/job_endpoint_hook_quota.go:147`
- Scenario: maximum 1000, a task with `memory = 2000` only. In the limit such a task counts with its memory.
- Effect: the maximum can be passed by leaving `memory_max` out; `task_max.memory` closes it.
- Evidence: `TestQuotaTaskMax_MemoryMaxNotSet`
- State: open, decision of the maintainer

### SR4-011 [low] No `QuotaFreed` when the limit block of a full quota is removed

- Where: `N/state/events_quota.go:61`: goes over the limits of the new specification only
- Effect: a subscriber believes that the quota is still exhausted. The usage is right.
- Evidence: `TestEventsFromChanges_QuotaLimitRemoved`
- State: open

### SR4-013 [low] The gauge of evaluations blocked by a quota only grows

- Where: `N/blocked_evals.go`, `processBlockJobDuplicate`: replaces an evaluation without lowering `TotalQuotaLimit`
- Effect: `total_quota_limit` and `norca.sched.blocked_quota_limit` are too high until the leader changes.
- Evidence: `TestQuota_BlockedGaugeAfterDuplicates`: 3 instead of 1. The same for system evaluations in `Untrack` was only read.
- Links: SR7
- State: open

### Notes

- `JobQuotaDemand` leaves out reserved cores, because the node is not known. With `enforce = "submit"` and a cpu limit below 0, a job that asks only for cores is accepted and waits.
- The usage is released when an allocation is asked to stop. Until its tasks end, more runs than the quota allows. The fit check of the nodes counts them.
- `QuotaCountMemoryMax` (`T/quota.go:66`) is a variable that nothing sets. The documentation gives the answer (false), so it can go.
- The comment of `QuotaPlanDelta` on the order of the maps does not match the state store, which applies preemptions last. No plan was found where it matters.
- SR1-006: cores of two phases count their MHz once, also in the quota. SR1-009: the quota check treats a node with 0 cores as a demand of 0 MHz; the ranker panics.

## 6. Documentation

| Page | Documentation | Code | Right side |
| --- | --- | --- | --- |
| `features/quotas.md`, Scheduling | a plan that keeps the usage of an over-committed quota is allowed | true for the plan applier only (SR4-003) | maintainer |
| `features/quotas.md`, Freeing | blocked evaluations are retried when an allocation stops | not always (SR4-001, SR4-008) | documentation |
| `features/quotas.md`, Limits | placements of system jobs are limited; blocked ones are retried | not with cores (SR4-006) | documentation |
| `features/quotas.md`, `other-specifications/quota.md`, `submit` | total demand | without reserved cores | code; add it to the page |
| `features/autoscaler/_index.md`, Coordination | capped at what still fits | too high while allocations are missing (SR4-012) | documentation |
| `configuration/autoscaler.md:318` | work blocked by the quota is not counted | other groups of the job are left out too (SR4-005) | documentation |
| `operations/metrics-reference.md`, `total_quota_limit` | count of blocked evaluations | grows (SR4-013) | documentation |

Compared and equal: the meaning of 0 and of negative limits; which allocations count; `memory` against `memory_max` and memory oversubscription; cores in MHz; the lifecycle; the built-in defaults 100 and 300; when `memory_max` is filled in; quota before preemption; the order of admission in `features/admission-control.md` for the quota steps; the fields of the usage in `api/quotas.md`.

## 7. Contracts offered

Later stages may rely on these, for demands that do not overflow:

1. The stored usage equals a recount of the allocations after every write.
2. `AllocQuotaResources` equals the CPU, memory and max memory of `ComparableResources`, and the estimate from the job equals the usage of the placed allocation.
3. On the same snapshot the plan applier accepts, for the quota, what the scheduler accepted. No applied plan lets a dimension grow above its limit.
4. A plan that only stops is never refused for the quota.
5. For a new job without cores, a refusal means that one more allocation does not fit.
6. `MaxAllocs` is exact: that many fit and one more does not.

Later stages must **not** rely on these:

1. Freed quota does not always wake those that wait for it (SR4-001, SR4-008).
2. `QuotaLimitReached` does not mean that every failed group waits for the quota (SR4-004, SR4-005).
3. `NodesFiltered` can also count nodes refused for the quota (SR4-006).
