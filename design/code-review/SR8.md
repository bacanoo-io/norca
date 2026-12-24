<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR8 Job scaling, autoscaler checks and strategies

- **Stage:** SR8 of [scheduler-review-plan.md](../scheduler-review-plan.md); SR8a and SR8b complete; section 8 lists what stays unchecked
- **Commit reviewed:** 3c5614d77; line numbers are of it. Branch of the tests: `review/sr8-scaling`
- **Reviewer:** Claude Opus 5.6, 2026-12-22, two sessions
- `A/` is `norca/autoscaler/`, `N/` is `norca/`, `T/` is `norca/structs/`

Read whole: in `A/` the evaluator, check, schedule, samples, settle, coordination, executor, target, processor, policies, parser and usage files, `cluster_apm.go`, `nodegroup_poolcap.go`, `metrics.go`, `metrics_reported.go`, the five strategies, `sdk/`; `N/job_endpoint_hook_scaling.go`, `N/state/state_store_job_scale.go`, `Job.Scale`, `client/allocrunner/taskgroup_usage.go` up to `Flush`. In part: `A/admission.go`, `A/nodegroup_policy.go`, `A/nodegroup_schedule.go`, the Prometheus plugin, `client/taskgroup_usage.go`. Second session: the rest of the Prometheus plugin, `N/scaling_endpoint.go`, `T/scaling_check.go`, `N/bus_telemetry.go` (seeds, gauges), `N/metricsstore/` query, usage, gauge and application code in part, the scaling commands and HTTP handlers. Not read: the `nomadapm` plugin, the files of the time series database but for its range query.

## 1. Tooling baseline

| Command (in `norca/`, 3 CPUs) | Result |
| --- | --- |
| `gofmt -l`, `go vet` of `norca/autoscaler` | clean |
| all tests of `./norca/autoscaler/...` | pass (2.9 s, plugins 0.1 to 5.8 s) |
| `-race` of `./norca/autoscaler` | pass, no race (8.6 s) |
| tests of `norca/state` named ScaleJob, Scaling | pass |
| tests of `norca` named KeepScaledCounts, ScaleBlocked, JobEndpoint_Scale, JobScale_, ScalingEndpoint | pass (6.9 s) |
| the new tests with `NORCA_REVIEW_RED=1` | 17 tests fail, for 16 findings |
| 15 small changes of the code, one at a time, against the new tests | each makes a test fail |

Second session (2 CPUs):

| Command | Result |
| --- | --- |
| all tests of `./norca/autoscaler/...` and `./norca/metricsstore`, `go vet` of the changed packages | pass, clean |
| tests of `client/allocrunner` and `norca` named Review, TaskGroupUsage, MetricsStore, ScalingEndpoint, Seed | pass (`norca` 31.5 s) |
| `-race -run Review` of `norca/autoscaler`, `norca/metricsstore` | pass, no race |
| the new red tests | 15 tests fail, for SR8-017 to SR8-030; the fuzz target fails on its corpus file for SR8-030 |
| `FuzzReviewPolicyDocument`, 51 s and then 6 s | 155878 inputs without a failure, then SR8-030 |
| 14 small changes of the code | 13 make a test fail; the 14th changes nothing that can be seen (a value with no read has no weight) |
| `golangci-lint` v2.15.0 with the settings of the project | no issue in the review tests or other changed files; 1 older one in `client/allocrunner/alloc_runner.go:1611`; the project leaves out test files, so a second run took them in |

Not run: coverage, the other tests of `norca` and `client`, a cluster.

## 2. Answers

1. **Unit and population of every metric.**

| Value | Unit | Population and window | A gap |
| --- | --- | --- | --- |
| `norca.cpu`, `norca.memory`, `group.*` of them, `avg_*-allocated` | percent of the reservation of one allocation | mean over the samples of all nodes in the window; each allocation counts with its number of samples | left out, not zero; no sample in the window is "no value" |
| `norca.cpu_mhz`, `norca.memory_mb`, `avg_memory` | MHz, MiB, bytes, per allocation | the same | the same |
| `max_*` | as above | highest sample of one allocation in the window | the same |
| `sum_*` | total | mean of the window times the allocations that run **now** (SR8-014) | the same |
| `app.<name>` | per allocation | mean over the reads that gave a value | an allocation that did not answer is left out |
| `reported.<name>` | what the operator reports | the newest within its time to live | after it "no value" |
| `group.oom_kills`, `group.allocs_*` | totals | sum, or mean over the window | see the note in section 5 |
| external source | unknown to Norca | taken as per instance of what runs now (SR8-006) | the last point counts, however old |

2. **Rounding.** A load at the target keeps the count, and with the default threshold the count settles after one or two rounds for every constant load tried. Rounding alone makes an endless up and down only with `threshold = 0`, which is allowed (SR8-013). All results are rounded up, so the load per instance ends at or below the target; `pass-through` rounds down.
3. **Order.** Schedule, target, settling (observed), approval gate and deployment, cooldown and suspension, then per check: restate, dead band, step limits, min and max; then the winner, `up_only`, settling (holds down), capacity (holds up), node group, quota, policy still active, oscillation, rate limit, `Job.Scale`. The documentation has the quota before the capacity; the count is the same, only the reason of a hold differs. Because min and max come after the step limits, a count far below the minimum jumps to it in one step.
4. **Cooldown.** It starts at the decision, not when the target has settled. The leader holds the later of its own end and the end computed from the newest scaling event (the time `Job.Scale` ran). A change by hand starts one too. A new leader has only the events: the same end within the time of the call, except after a changed policy (SR8-011) and for a dry run.
5. **Edge values.** Count 0: scaled up from zero by `ceil(value / target)`. `min = max`: the count never moves. `min > current`: raised only when a check asks for a change (SR8-009). NaN and infinite: a failed query. Negative: `target-value` gives a count below 0, raised to the minimum; `backlog` fails. Missing: SR8-001.
6. **Is a shared policy written?** Yes, but by one goroutine at a time (lead 43 below).

**Invariants of the plan:** "within min and max" holds for every request on a task group (not for node groups, SR8-010). "Higher value, never a lower count" holds for one check; not across a change of the winner in a group of checks (note). "Constant load settles" holds with the default threshold. "A failed or missing check never scales down" does **not** hold (SR8-001).

## 3. Checked formulas

| Formula | Place | Intended | Doc | Test |
| --- | --- | --- | --- | --- |
| target value: `ceil(count * value / target)`, from 0 `ceil(value / target)`, target 0 the value | `A/plugins/strategy/targetvalue/plugin.go:167` | yes, but SR8-013 | rounding up not said for a count above 0 | `TestReviewStrategy_Table`, `_Properties` |
| dead band `[1 - t, 1 + t]`, both ends inside | same file, `calculateDirection` | yes | yes | same |
| step limits `count - down`, `count + up`, held at the ends of the range | same file, `A/sdk/count.go` | yes | yes | same |
| threshold: `lower <= value < upper`, at least `within_bounds_trigger` points, in any order | `threshold/plugin.go` | yes | "maximum value" for the upper bound, which is outside | same |
| `count + delta`, `ceil(count * (1 + p / 100))`, value; not below 0 | same | yes, but SR8-013 | rounding up not said: -10% never lowers 10 or fewer | same |
| backlog: `ceil(value / target)`, down only below `1 - t` | `backlog/plugin.go:73` | yes, but SR8-013 | yes | same |
| pass-through: whole part; fixed value | their `plugin.go` | yes | yes | same |
| restate: `value * measured / desired` | `A/check.go:361` | for a load per instance; else SR8-006 | see SR8-006 | `_ThresholdOnLatency` (red), `_Properties`, the simulation |
| several checks: up, none, down; larger count; "none" left out in a group | `A/evaluator.go`, `A/sdk/strategy.go` | yes | yes | `TestReviewScaling_ChecksGiveOneCount` |
| cap to min and max | `A/sdk/strategy.go`, `CapCount` | yes for min <= max | yes | `_CountTable`, `_MinIsMax`, `_PropertyBoundsAndOrder` |
| quota ceiling `desired + fit` | `A/coordination.go:68` | only when nothing is missing: SR4-012 | "what still fits" | `_QuotaCeilingSettled`, `_QuotaCeilingWhileMissing` (red) |
| settling: scale down held until `settle_timeout` | `A/evaluator.go:422`, `A/settle.go` | yes, but SR8-008 | yes | `_SettleTimerOverSchedule` (red), the simulation |
| cooldown: blocked before its end, free at it | `A/executor.go:86`, `A/target.go:320` | yes, but SR8-011 | yes | `_CooldownBoundary`, `_ShortenedCooldown` |
| oscillation: 3 changes in 10 minutes, the oldest at exactly 10 minutes counts | `A/target.go:360` | yes | yes | `_OscillationTable` |
| schedule active in `[start, end)` or `[start, start + duration)` | `A/schedule.go:86` | yes, but SR8-005 | yes | `_ScheduleBoundaries` |
| pool limit of a node group's checks | `A/nodegroup_poolcap.go:37` | no when min is above it: SR8-010 | not read | `_PoolLimitBelowMinimum` (red) |
| usage: mean by samples, maximum, sum, instant, MiB to bytes | `A/metrics.go`, `A/usage_apm.go:143` | yes, but SR8-014 | yes | `TestReviewMetrics_Table`, `_SumAfterScaleUp` (red) |

Tests without a full name start with `TestReviewScaling`.

Read and found right, without a new test: the average of the running instances over the window (`A/target.go`; canaries are left out), the counts kept by a new job version (`keepScaledCounts`), the write of the count and its check against the previous count and the job index, `ScaleAdded` (`max(added + delta, 0)`), the time to live of a reported value. They have older tests, which pass; their expected values were not calculated again.

Second session. `Metrics`, `Cluster`, `Store`, `Usage`, `Parser`, `Prometheus` stand for tests that start with `TestReview` and the name.

| Formula | Place | Intended | Doc | Test |
| --- | --- | --- | --- | --- |
| buckets of a range: those that overlap it; an instant query reads one bucket width back, so two buckets | `A/metrics.go`, `query`, `rangeLocked` | yes | "only the latest time bucket" | `Metrics_BucketsOfARange` |
| application value: mean by its own reads, a read of 0 counts, no read is no value | `A/metrics.go`, `addApp`, `aggregate` | yes | yes | `Metrics_AppAndKills` |
| OOM kills: the sum | `queryKills` | yes, but SR8-021, SR8-022 | yes | same, `Metrics_Properties` |
| reported value: mean of the reports within `min(ttl or 3 intervals, 5 m, window)`, ends at the time to live itself | `A/metrics_reported.go` | yes | yes | `Metrics_ReportedTable` |
| seeds after a leader change | `A/metrics.go`, `seed`; `N/metricsstore/store.go:860` | no: SR8-017, SR8-018 | "the checks continue at once" | `Metrics_SeedWeight`, `Metrics_SeededAtOnce` (red), `Store_UsageSince` |
| value of a long window: mean of the intervals of 30 s that start in `[from, to)` | `N/metricsstore/query.go:161` | no: SR8-019, SR8-020, SR8-029 | "the average over the allocations" | `Store_Summarize`; three red ones |
| cluster gauge: mean of the intervals, largest maximum | `N/bus_telemetry.go`, `autoscalerGaugeHistory` | yes up to 3 hours, then SR8-027 | yes | `Cluster_GaugeHistory`, `Cluster_GaugeHistoryLongWindow` (red) |
| cluster query: selectors, `op`, a window below 2 minutes is made 2 minutes | `A/cluster_apm.go` | yes | only for `instant` | `Cluster_QueryTable` |
| Prometheus step: `max(ceil(window / 10999), 1)` seconds | its `plugin.go`, `queryStep` | yes | yes | `Prometheus_Step` |
| Prometheus results: one series, no series is no data, NaN anywhere fails the query, infinite is refused later | same, `parseMatrix`, `parseSample` | yes | several series: yes; NaN: no | `Prometheus_Conversion` |
| client: mean and maximum by samples, percent of the reservation, not cut at 100 | `client/allocrunner/taskgroup_usage.go` | yes | yes | `Usage_Table`, `Usage_Properties` |
| document to policy: both forms of a check, defaults, order by name, refusals | `T/scaling_check.go`, `A/parser.go`, `A/processor.go`, `A/admission.go` | yes, but SR8-028, SR8-030 | yes | `Parser_Table`, `_Defaults`, `_Refused`, `FuzzReviewPolicyDocument` |

## 4. Leads

| Lead | Result |
| --- | --- |
| 26, SR4-012 (quota ceiling) | confirmed, with a test of the whole evaluation; see section 5 |
| 43 (policy written) | no race: a policy is evaluated by one worker at a time (`inFlight`), the loop reads only `EvaluationInterval`, `-race` is clean. Rejected as a race. The bounds of the last evaluation stay in the shared policy when the object cannot be read (note) |
| `Job.Scale` refuses `system`, not `sysbatch` | confirmed and worse for a policy: SR8-015. A scale by hand works: `count` is the number per node |

## 5. Findings

### SR8-001 [high] A check without a value lets another check scale the group down

- Where: `A/check.go:418`, `A/evaluator.go` (`calculateNewCount`)
- Kind: code defect against the documentation
- Scenario: the documented pair of an application check and a CPU check. The group runs 8, the application is at its target and holds them. Its endpoint, Prometheus or the reports stop to answer. With the default `on_check_error = "ignore"` the check is left out, the CPU check alone asks for 2.
- Effect: **can hurt a running cluster.** An application that is too loaded to answer in time loses most of its instances. The documentation promises the opposite ("A stopped endpoint therefore never scales a group down"). The same after a leader change without a metrics store, for the time of one window, when the other check has an external source.
- Evidence: `TestReviewScaling_MissingCheckDoesNotLower`
- Proposed fix: while a check is left out for an error, the others may raise the count but not lower it. `on_check_error = "fail"` avoids it today, but holds the scale ups too.
- State: open

### SR8-003 [high] A `threshold` check on a built-in metric never fires with the default trigger

- Where: `A/plugins/strategy/threshold/plugin.go:36`, `A/usage_apm.go` (`Query` returns one point), `A/cluster_apm.go`
- Kind: code defect (missing check at submission)
- Scenario: `metric = "norca.cpu"`, `lower = 70`, `delta = 1`. The source gives one point, `within_bounds_trigger` is 5. Submission refuses this only for `query_window = "instant"`.
- Effect: the policy is accepted and silently never scales; its status says "none". The group stays overloaded.
- Evidence: `TestReviewScaling_ThresholdOnBuiltinMetric`: with a trigger of 1 it gives 3, with the default nothing
- Proposed fix: take 1 as the default for sources with one point, or refuse the policy.
- State: open

### SR8-002 [medium] A decision overwrites a count set while it was made

- Where: `A/executor.go:188`
- Kind: code defect
- Scenario: a policy reads 2 and queries a slow source. Meanwhile an operator scales to 8. The policy then asks for 4, and `Job.Scale` checks that against its own, newer snapshot. The bounds, the job index and the previous count all match.
- Effect: **can hurt a running cluster.** A scale up by hand in an emergency is taken back, and the cooldown keeps it so. Custom objects are guarded against this (ASC-7), task groups are not. The window is the time of the queries.
- Evidence: `TestReviewScaling_DecisionOverNewerCount`: 4 instead of 8
- Proposed fix: send the count the decision was made on, and refuse the scaling when it is another one.
- State: open

### SR4-012 [medium] The quota ceiling counts missing allocations twice (lead 26)

- Where: `A/coordination.go:68`
- Settled here: 3 are asked for, 2 exist, the quota allows 4; the whole evaluation asks for 5. The opposite case is safe: when more run than were asked for, the ceiling is too low until they stop.
- Evidence: `TestReviewScaling_QuotaCeilingWhileMissing`
- Proposed fix: the allocations of the group that count in the quota, plus `fit`.
- State: open

### SR8-004 [medium] `dry-run` of a custom object target is dropped and the object is scaled

- Where: `A/policies.go:247`
- Scenario: `target "custom-object" { ... dry-run = "true" }`. The policy is accepted; the option does not reach the executor.
- Effect: an operator who wants to look first scales a real object. The documentation names the option only for the group target.
- Evidence: `TestReviewScaling_ObjectDryRun`
- Proposed fix: hand it on (the executor can do a dry run of an object), or refuse it.
- State: open

### SR8-005 [medium] A schedule whose start never comes is always active

- Where: `A/schedule.go:86`
- Scenario: `start = "0 0 30 2 *"`, `duration = "1h"`. `Next` gives the zero time, which is not after now. With an `end` the same start is never active.
- Effect: the policy runs all the time in place of never. Only for a wrong start, which submission accepts.
- Evidence: `TestReviewScaling_ScheduleThatNeverStarts`
- Proposed fix: a zero time is not active; refuse such a start.
- State: open

### SR8-006 [medium] A value that is not a load per instance is restated for the missing ones

- Where: `A/check.go:361`, `A/evaluator.go` (`loadCheckRunners`: every external value has the scope "running")
- Kind: design defect
- Scenario: 9 are asked for, 5 run, the latency is 0.4 and more than 0.35 adds one. The value is taken as 0.4 * 5 / 9 = 0.22: nothing is done. When more run than asked for, a good latency looks bad. A Prometheus total is cut in the same way.
- Effect: while instances are missing, a policy on a latency, a queue length or a rate does not scale up. This is when it is needed.
- Evidence: `TestReviewScaling_ThresholdOnLatency`
- Proposed fix: a setting of the check that says "total" or "per instance"; `threshold` never restates.
- State: open, decision of the maintainer

### SR8-007 [medium] The query cache gives an instant check the value of a window

- Where: `A/check.go:114`: the key has no `QueryInstant`, and an instant check keeps the default window of 1 minute
- Scenario: two checks of one query, one `instant`, one over 1 minute. The second gets the value of the first.
- Effect: the count depends on the order of the checks: 4, or no change.
- Evidence: `TestReviewScaling_InstantAndWindowCheck`
- Proposed fix: put it into the key.
- State: open

### SR8-008 [medium] The settle time goes on while the policy is not evaluated

- Where: `A/evaluator.go:422` (after the returns for the schedule and for a target that is not ready), `A/settle.go`
- Scenario: a policy active 30 minutes a day. One allocation was missing in yesterday's window. Another is missing at the start of today's. The tracker says "not settled for 24 hours".
- Effect: the scale down is made at once, on fewer instances than were asked for; `settle_timeout` protects nothing.
- Evidence: `TestReviewScaling_SettleTimerOverSchedule`
- Proposed fix: forget the time when the policy is outside its schedule or the target is not ready.
- State: open

### SR8-010 [medium] A check raises a node group past the limit of its pool when the minimum is above it

- Where: `A/evaluator.go:381`, `A/sdk/strategy.go` (`CapCount` with min above max)
- Scenario: a group of 2 with `min = 3` in a pool with `max_nodes = 2`. The load is **low**: the check asks for 1, which is raised to 3. With a high load the result is 2.
- Effect: one node more than the pool allows, only for a minimum above the limit.
- Evidence: `TestReviewScaling_PoolLimitBelowMinimum`
- Proposed fix: the limit of the pool goes before the minimum. SR9 checks the same in the demand loop.
- State: open

### SR8-015 [medium] A policy on a `sysbatch` job counts all nodes against the count of one

- Where: `command/agent/job_endpoint.go:443` and `N/job_endpoint.go:1230` refuse `system` only; `S/system_util.go:29` runs `count` allocations on every node
- Scenario: count 1, 5 nodes, each at its target. 5 run and 1 is asked for: the value is taken times 5.
- Effect: the group goes to its maximum on every node.
- Evidence: `TestReviewScaling_SysbatchPolicy`
- Proposed fix: refuse a `scaling` block in a `sysbatch` job.
- State: open

### SR8-016 [medium] The latency example of the documentation scales the wrong way

- Where: `job-specification/scaling.md:166`
- Kind: documentation
- Scenario: `upper_bound = 0.3`, `delta = 1`. This adds an instance while the latency is **below** 0.3, and does nothing above it.
- Effect: a copied example runs a healthy service to its maximum and leaves a slow one alone.
- Evidence: the rows "only an upper bound" of `TestReviewStrategy_Table`
- Proposed fix: `lower_bound = 0.3`.
- State: open

### SR8-009 [low] A count outside the bounds stays while the checks ask for no change

- Where: `A/check.go:441`: only the count of a vote is capped
- Scenario: an object with 2, a policy of 5 to 10, the load at its target. A task group gets there only by a bound changed without a registration, which was not found.
- Effect: the documentation ("a count below the minimum of the policy is raised to the minimum") does not hold for objects.
- Evidence: `TestReviewScaling_CountBelowMinimum`
- State: open

### SR8-011 [low] The leader keeps the cooldown of the old policy version

- Where: `A/executor.go:86`, `:216`: the end is stored, not the start
- Scenario: a cooldown of 1 hour is set to 1 minute after a scaling. This leader waits the hour, a new leader does not.
- Evidence: `TestReviewScaling_ShortenedCooldown`
- State: open

### SR8-012 [low] A check whose strategy failed votes "none" instead of being left out

- Where: `A/check.go:186`
- Scenario: a backlog of -1 with `ignore`. The status shows "none", and the vote stops the scale down of the others; a failed query is left out. For the safety of SR8-001 the "none" is the better one.
- Evidence: `TestReviewScaling_FailedStrategyIsLeftOut`
- State: open, fix together with SR8-001

### SR8-013 [low] One instance too many when the product is just above a whole number

- Where: the three `math.Ceil` of `target-value`, `threshold` and `backlog`
- Scenario: 100 plus 10% is 111. 25 * 14 / 50 is 8, not 7. A backlog of 2.1 with a target of 0.3 is 8, not 7.
- Effect: one instance more. With `threshold = 0` a constant load can swing for ever: 4.2 with a target of 0.7 gives 7, 6, 7, 6. `restateRounding` prevents it only for restated values.
- Evidence: `TestReviewStrategy_PercentageRounding`, `TestReviewStrategy_ZeroThresholdSettles`
- Proposed fix: one rounding helper in `sdk` with the same small tolerance.
- State: open

### SR8-014 [low] A `sum` takes the mean of the window times what runs now

- Where: `A/usage_apm.go:143`
- Scenario: 2 ran at 100% for a minute (200), 8 more just started: the sum is 1000.
- Effect: with `backlog` or `pass-through` on a sum and a cooldown shorter than the window, a scale up asks for the next one. The documentation defines the sum so.
- Evidence: `TestReviewMetrics_SumAfterScaleUp`
- Proposed fix: times the average number that ran in the window (`runningAverage`).
- State: open

### SR8-017 [medium] After a leader change one live sample weighs as much as 30 seconds of the whole group

- Where: `N/metricsstore/store.go:876` (`UsageSince` gives every interval one sample), `A/metrics.go` (`seed`)
- Kind: code defect
- Scenario: 10 allocations use 40%. A new leader is seeded: one sample for each 30 s. Then one node reports 100% with its 10 samples. The old leader sees 41% for the last minute, the new one 90%.
- Effect: for the first window after a leader change the average is that of the last few seconds. A short peak or dip changes the count.
- Evidence: `TestReviewMetrics_SeedWeight`
- Proposed fix: store the number of samples of an interval, or scale the seeds by the samples of the first live reports.
- State: open

### SR8-019 [medium] A window longer than `metrics_window` averages the intervals, not the allocations

- Where: `N/metricsstore/query.go:182`
- Kind: code defect against the documentation
- Scenario: a load of 90% of one instance, first on 1 and then on 9 instances. By allocations the mean is 18%, times the 5 that ran on average it is the load again. The store gives 50%, so 2.8 times the load.
- Effect: a check with `query_window` above 5 minutes counts the time with few instances too high, and asks for too many after every scale up. The same check with a shorter window is right.
- Evidence: `TestReviewStore_MeanOverAllocations`
- Proposed fix: with the samples of SR8-017, weigh the intervals by them.
- State: open

### SR8-020 [medium] The metrics store never has the last minute, which is the default window

- Where: `N/metricsstore/store.go:488` (an interval is written one interval after its end), read by `A/usage_apm.go` (`stateValue`, `fromHistory`)
- Kind: code defect
- Scenario: a check on `group.allocs_queued` or `group.allocs_running` with the default window of 1 minute. The store has no point, so the check gets the count of this moment, not the documented mean. The cluster source reads 2 minutes for this reason.
- Effect: a short queue during a rollout is taken for a lasting one. A longer window works, but without its last minute. The fallback of a new leader without a full window finds nothing either (SR8-018).
- Evidence: `TestReviewStore_LastMinute`
- Proposed fix: read the intervals not written yet too, as `UsageSince` does.
- State: open

### SR8-022 [medium] OOM kills are counted again after each restart

- Where: `client/allocrunner/taskgroup_usage.go:131`, `Flush`; `client/taskgroup_usage.go:241`
- Kind: code defect
- Scenario: a killed task waits 15 s for its restart (the default) and its allocation is pending. The client looks at running allocations only, and forgets one it did not see in a window of 10 s. When the task runs again, all kills still in its events count again. The same when the client starts again.
- Effect: the second kill counts as 2, the third as 3. A check on `group.oom_kills` and the graph show more kills than there were.
- Evidence: `TestReviewUsage_KillsAcrossRestartDelay`, `_KillsAfterClientRestart`
- Proposed fix: at the first look count only kills after the start of the window, and remember an allocation until it is gone.
- State: open

### SR8-023 [medium] A check uses the newest point of its window, however old it is

- Where: `A/check.go`, `queryMetrics`; the strategies take the last point
- Kind: design defect
- Scenario: a Prometheus check with `query_window = "1h"`. The exporter stops with a load of 100 at a target of 50. Prometheus answers with the old points for an hour.
- Effect: **can hurt a running cluster.** Each cooldown doubles the count up to the maximum (the test: 3 steps in 20 minutes), or a low last value shrinks the group to its minimum. With the default window of 1 minute it is one step at most.
- Evidence: `TestReviewScaling_StalePoint`
- Proposed fix: a last point older than a limit (some evaluation intervals) is no data.
- State: open

### SR8-025 [medium] A token reads the scaling policy of a namespace it has no rights in

- Where: `N/scaling_endpoint.go`, `GetPolicy`
- Kind: security
- Scenario: a token with `read-scaling-policy` in `default` asks for a policy of `other` by its ID, with `default` as the namespace. It gets it. `GetPolicyStatus` compares the namespaces and refuses.
- Effect: queries, addresses in labels and bounds are readable. The ID is random and not listed, so it must be known.
- Evidence: `TestReviewScalingRead_PolicyOfAnotherNamespace`
- Proposed fix: the comparison of `GetPolicyStatus`. `norca scaling policy info` must then send the namespace of the policy; today its status is silently missing for a policy of another namespace.
- State: open

### SR8-030 [medium] A policy with an unknown target is accepted and never evaluated

- Where: `A/admission.go`, `validatePolicy`; refused only in `A/processor.go`, `validatePolicy`
- Kind: code defect (missing check at submission)
- Scenario: `target "custom_object"` in place of `custom-object`, or the target of an external autoscaler, with the built-in engine. The job is accepted. The leader logs a warning and does nothing.
- Effect: the group never scales, and neither the job nor the policy says why.
- Evidence: `TestReviewParser_UnknownTarget`; found by the fuzz target
- Proposed fix: the same check at submission.
- State: open

### SR8-018 [low] A new leader has no built-in value for up to 30 seconds

- Where: `A/metrics.go`, `query`: the oldest seed must be a whole window old, and the store gives the intervals that start within it
- Scenario: leadership begins 17 s after an interval began. The oldest seed is 4 m 47 s old: "insufficient data" for 13 s.
- Effect: one to three evaluations without the check. With a second check of another source SR8-001 follows: a scale down on that one alone.
- Evidence: `TestReviewMetrics_SeededAtOnce`
- Proposed fix: read the seeds from one interval earlier, or allow one interval.
- State: open

### SR8-021 [low] OOM kills of a window without a sample are dropped

- Where: `A/metrics.go` (`record`), `N/metricsstore/store.go:366`; the client sends them
- Scenario: a task is killed before its first statistics, and nothing else of the group runs on the node.
- Effect: a group that dies at its start shows no kills.
- Evidence: `TestReviewMetrics_KillsWithoutSample`
- State: open

### SR8-024 [low] A cluster gauge without samples is no lack of data

- Where: `A/cluster_apm.go`, `Query`; `A/status.go:84`
- Effect: no `ScalingCheckNoData` event for a cluster check whose store is off or whose pool is empty.
- Evidence: `TestReviewCluster_NoSamplesIsNoData`
- State: open

### SR8-026 [low] The list of all namespaces ignores the job filter

- Where: `N/scaling_endpoint.go`, `listAllNamespaces`
- Scenario: `norca scaling policy list -namespace '*' -job api` shows the policies of every job. A prefix in one namespace leaves out the job and the type in the same way (read).
- Evidence: `TestReviewScalingRead_ListFilters`
- State: open

### SR8-027 [low] Over more than 3 hours the mean of a cluster gauge is that of uneven steps

- Where: `N/bus_telemetry.go`, `autoscalerGaugeHistory`: 360 steps, and the mean of the steps
- Scenario: 4 hours are steps of 40 s with 2, 1 and 1 intervals. A gauge that swings between 0 and 100 each minute gives 66.7, not 50.
- Effect: small for a steady gauge.
- Evidence: `TestReviewCluster_GaugeHistoryLongWindow`
- Proposed fix: a summary of the intervals, as for groups.
- State: open

### SR8-028 [low] A cooldown of 0 is accepted and means another one

- Where: `A/admission.go:168`, `A/processor.go`, `applyPolicyDefaults`
- Scenario: `cooldown = "10m"`, `cooldown_on_scale_up = "0s"` waits 10 minutes after a scale up. The documentation refuses a value below the lower bound of the server.
- Evidence: `TestReviewParser_CooldownOfZero`
- State: open

### SR8-029 [low] A range that ends at the newest point holds it

- Where: `internal/tstorage/memory_partition.go:236`: `end >= maxTimestamp`, should be `>`
- Effect: the end is exclusive everywhere else, also in the API. One interval too many, only for a range that ends exactly there and only until the points are on disk.
- Evidence: `TestReviewStore_EndAtNewestPoint`
- State: open

### Notes (read, no test unless named)

- In a group of checks "none" is left out, as documented. So a group where one check moves from "down 5" to "none" and another says "down 3" goes from 5 to 3 with a higher load.
- When two checks ask for the same count, the name in the event can differ from run to run.
- A group set to 0 by hand while its old allocations still run is scaled up from their value, `ceil(value / target)`, without their number.
- A scale down of a `batch` group: finished allocations do not run, so the group is not settled and its values are restated for them.
- The state keeps 20 scaling events for a group. Events with only a message can push out the last change, and a new leader then knows no cooldown.
- A dry run of an object starts no cooldown: one event at each evaluation.
- `percentage = -10` never lowers a count of 10 or less.
- `group.cpu_throttled` counts a report without two measurements as 0, so a short client window pulls it down.
- The extra nanosecond in `A/schedule.go:86` ends a duration one nanosecond early.
- `target = 0` multiplies the count by the value at each round, up to the maximum. Documented.
- One second without traffic (0 / 0) in a Prometheus window is NaN, and the whole check fails until it has left the window. Safe alone, but see SR8-001.
- The leader keeps 0 as the maximum of an application or reported value that is always negative. No query can read it.
- For a window above 15 minutes the running instances of the window are not counted (`maxRunningAverageWindow`); the value is then laid on those that run now.
- An unknown key of a policy document (`cooldwon`) is ignored without a warning.

## 6. Documentation

| Page | Says | Code | Fix |
| --- | --- | --- | --- |
| `job-specification/scaling.md:166` | latency example with `upper_bound` | scales up when the latency is good (SR8-016) | documentation |
| `features/autoscaler/_index.md`, failed read | a stopped endpoint never scales a group down | it does with a second check (SR8-001) | code |
| `features/autoscaler/_index.md`, versions of a job | a scaling holds for the job it was checked on | not for a count changed before the write (SR8-002) | code |
| `features/autoscaler/_index.md`, how a policy decides | totals are used as they are | a total of an external source is restated (SR8-006) | code, then the text |
| `features/autoscaler/_index.md`, second diagram | quota, then capacity | capacity, then quota | documentation |
| `reference/plugins/strategy/_index.md` | a count below the minimum is raised | only when a check asks for a change (SR8-009) | either |
| `reference/plugins/strategy/threshold.md`, `job-specification/scaling.md` | trigger 5; must be 1 for `instant` | must be 1 for every built-in metric (SR8-003) | code or documentation |
| `threshold.md` | the upper bound is the maximum value within bounds; nothing on rounding | the upper bound itself is outside; percentages round up | documentation |
| `target-value.md` | rounding up only from a count of 0 | always | documentation |
| `reference/plugins/apm/nomad.md` | the window is limited to `metrics_window`, and a longer one reads the store | the second | documentation |
| `reference/plugins/apm/nomad.md` | with `ignore` the group is not scaled on partial data | the other checks scale it (SR8-001) | code |
| `job-specification/scaling.md:19` | not supported in `system` jobs | `sysbatch` is accepted (SR8-015) | code, then the text |
| `reference/policy.md:190` | a policy without a check is refused | it is accepted and only bounds the count, as `job-specification/scaling.md` says | documentation |
| `reference/policy.md`, validation | a cooldown below the lower bound is refused | not 0 (SR8-028); an unknown target is accepted (SR8-030) | code |
| `reference/plugins/apm/nomad.md` | `allocs_*`: the mean over the window; the checks continue at once after a leader change | SR8-020; SR8-018 | code |
| `reference/plugins/apm/norca.md` | only `instant` reads two minutes | every window below two minutes, so the default one | documentation |
| `reference/plugins/apm/prometheus.md` | nothing on the point used, NaN, or old points | the newest point; NaN fails the query; SR8-023 | documentation |
| `api/scaling-policies.md` | `list-scaling-policies` or `read-scaling-policy` | also `list-jobs` with `read-job`; status of an unknown ID or another namespace is 404 | documentation |
| `api/scaling-policies.md` | `job` filters the list | not for all namespaces (SR8-026) | code |
| `api/jobs.md`, scale | `Error` is a text; one of `Message` or `Error` is needed | `Error` is true or false, a text is refused with 400, and neither is needed; `Error` with a `Count` is refused | documentation |
| `commands/scaling/policy-list.md`, `policy-info.md` | needs `read-job` and `list-jobs` | the scaling capabilities are enough | documentation |
| `commands/scaling/policy-list.md` | example without `Type`, target with `Task` | has a column `Type`; a group policy has no task | documentation |
| `commands/scaling/_index.md` | "new in Nomad 1.0" | no such version of this program | documentation |
| `commands/job/scaling-events.md` | message "submitted using the Nomad CLI" | "submitted using the Norca CLI" | documentation |

`job-specification/metrics.md` and the scale status part of `api/jobs.md` agree with the code in everything compared (rules of the block, addresses, limits, age of a counter). The rules of its parser for odd lines were not compared one by one.

## 7. Contracts offered

Later stages may rely on these:

1. A request of the autoscaler for a task group is within the bounds the policy had when it was compiled, and is never the count the group had when it was read.
2. One policy is evaluated by one worker at a time.
3. The result does not depend on the order of the checks, unless an instant check and a window check share a query (SR8-007).
4. With one check, more load never gives a lower count.
5. With the default threshold a constant load reaches a count that is not changed again.
6. NaN and infinite values never reach a strategy.
7. The count, its evaluation and its event are written together, on the job they were checked on.
8. What submission accepts compiles on the leader, but for an unknown target (SR8-030).
9. The checks of a policy are evaluated in the order of their names.
10. A reported value is never read after its time to live.

Later stages must **not** rely on these:

1. A missing value does not stop a scale down (SR8-001).
2. The count written is not always decided on the count it replaces (SR8-002).
3. The scale of a node group set by a check can be above the limit of the pool (SR8-010). For SR9.
4. The quota ceiling can be above what the quota allows (SR4-012).
5. A value of a check is not always recent (SR8-023), nor the same for a short and a long window (SR8-019).
6. The first minutes of a new leader do not decide as the old one did (SR8-017, SR8-018).

## 8. What stays unchecked

- A cluster: nothing of SR8 was run with real nodes, a real bus or a real Prometheus. The report lists what waits for the harness.
- The metrics store beyond its reads: retention, limits of series, restart in the middle of an interval.
- The parser of the application endpoints (`client/appmetrics`): only its limits were compared with the page.
- The `nomadapm` plugin and external plugins.
- The bus between client and leader: lost, late and repeated usage reports.
- The strategies have a table and properties, but no fuzz target of their own; the fuzz target of the documents runs each of them on one value.
