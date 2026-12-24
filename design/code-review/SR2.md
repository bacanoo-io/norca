<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR2 Ranking and scores

- **Stage:** SR2 of the scheduler review plan; block B18
- **Commit reviewed:** dfc9ceb3d; line numbers are of it. Branch of the tests: `review/sr2-ranking`
- **Reviewer:** Claude Opus 5.6, 2026-12-23, one session
- `S/` is `scheduler/`. All tests named here are in `S/rank_scores_test.go`

Read whole: `rank.go`, `spread.go`, `propertyset.go`, `select.go`, `stack.go`, `alloc_affinity.go`, `alloc_affinity_plan.go`, `migrate_hint.go`, `device.go`, `device_mixed.go`, `device_group.go`, `placement_sim.go`, `placement_sim_state.go`. Read in part: the placement loop of `generic_sched.go`, `StaticIterator`, `AllocMetric.ScoreNode`, `ScoreFit*`, the validation of affinities, spreads and device requests, the hint of the drainer.

No production code is changed. "With the proposal" below means a scratch patch that is **not** on the branch.

## 1. Tooling

| Command | Result |
| --- | --- |
| whole package `scheduler` on the branch, 4 parts of 2 CPUs, two at once | 724 pass, 17 skipped (the red tests among them), none fail, of 741 |
| the new tests with `NORCA_REVIEW_RED=1` | the tests of SR2-001 to SR2-014 fail, each with the message quoted at its finding; the others pass |
| `golangci-lint run --new-from-rev=dfc9ceb3d ./scheduler/` | 0 issues |
| the whole package with the scratch patch (before the new test file existed) | 702 pass, 6 fail. Five compare today's values: `TestScoreNormalizationIterator`, `TestSpreadIterator_EvenSpread`, `TestJobAntiAffinity_PlannedAlloc`, `TestEvenSpreadScoreBoost_ZeroCount`, `TestNodeAntiAffinity_PenaltyNodes`. `TestSpreadOnLargeCluster` failed because its job has a spread of weight 0, which the validation refuses and which the patch divides by; with weight 50 it passes |
| the new tests with the scratch patch | the red ones pass; `TestPreemptionScore_Table` fails, because the patch changes that formula. `TestEvenSpread_Table` came later and also states today's values |

The scratch patch was not run through the whole package again after its last change. Not run: the race detector, coverage, the lab.

## 2. Answers

### 2.1 Ranges

| Score | Range | Comparable with the others |
| --- | --- | --- |
| binpack / spread algorithm | [0, 1] | yes |
| job anti-affinity | `-(c+1)/count`: from `-2/count` down, no lower bound; -2 for count 1 and c = 1 | weak for a large count, dominant for a small one |
| reschedule penalty | -1 | yes |
| node, allocation, device affinity | [-1, 1] | yes |
| spread with targets | up to 1, no lower bound: (2-7)/2 = -2.5 | no, below |
| even spread | no bound on either side: 1 and 10 give 9 and -9 | no (SR2-005) |
| preemption | 0.99992 to 0.99994 for all victims of ordinary priority | a constant (SR2-009) |

### 2.2 Scores that are left out when they are 0

Not the same for all factors. Left out: anti-affinity without a collision, reschedule penalty, a spread sum of 0, preemption without victims. Counted as 0: node affinity and allocation affinity, once the group has one. This is what makes SR2-001 and SR2-011: a mean over a different number of scores for each node.

### 2.3 State that is kept

| Field | Set by | Reset by | Result |
| --- | --- | --- | --- |
| `StaticIterator.offset` | each `Next` | `SetNodes` | kept between placements on purpose; lost too often: SR2-007 |
| `LimitIterator.limit` | `SetNodes`, `Select` | only `SetNodes` | SR2-014 |
| `SpreadIterator.sumSpreadWeights` | each new group | never | SR2-002 |
| `SpreadIterator.jobSpreads` | `SetJob`, if the job has any | never | SR2-010 |
| `SpreadIterator.lowestSpreadBoost` | first use | `Reset`, `SetTaskGroup` | right |
| `SpreadIterator.groupPropertySets`, `tgSpreadInfo` | `SetTaskGroup` | `SetJob` | right |
| affinities, penalty nodes | per `Select` | `Reset` | right |
| `BinPackIterator` job, group, evict | per `Select` | overwritten | right |
| counts of the allocation rules | `SetJob`, plan | follow the plan | right, `TestCounts_Recount` |

### 2.4 Count per property value

Right. `TestCounts_Recount` compares it with a recount over 150 random states with 6 steps each (stops, failed allocations, updates in place, preemptions, placements).

### 2.5 The limit and feasible nodes

The limit cuts the choice only. `TestLimitIterator_Properties` (2000 random lists): it returns `min(limit, n)` options, each once.

### 2.6 Shown scores

They are those that decided. A 0 of anti-affinity, reschedule penalty or spread is shown or missing but does not count in the divisor, and nothing says so, so a user cannot recompute the final score without knowing it. `TestScores_ShownAreThoseThatDecide`.

## 3. Formulas

"Doc": whether the documentation agrees; "none" = not mentioned.

| Formula | Place | Intended | Doc | Test |
| --- | --- | --- | --- | --- |
| final = mean of the appended scores | `S/rank.go:887` | in part: SR2-001, SR2-011 | the example of `affinity.md` is old | `TestScores_ShownAreThoseThatDecide`; `TestScoreNormalization_PenaltyLowers` (red) |
| binpack = fit / 18 | `S/rank.go:229` | yes | none | SR1 |
| anti-affinity `-(c+1)/count` | `S/rank.go:708` | yes, but SR2-003 | yes | `TestJobAntiAffinity_Table` |
| reschedule penalty -1 | `S/rank.go:753` | yes, but SR2-001 | none | `TestServiceSched_RescheduleElsewhere` (red) |
| node affinity: matching / sum of absolute weights | `S/rank.go:640` | yes | yes | `TestNodeAffinity_Table` |
| allocation affinity, the same form | `S/rank.go:842` | yes | yes | `TestCounts_Recount` |
| device affinity, by instances for mixed models | `S/device.go`, `device_mixed.go` | yes | yes | `TestDeviceAffinity_Table` |
| spread with targets, `(desired - used) / desired * w / sum(w)` | `S/spread.go:203,218` | yes, but SR2-002, 006, 008, 012, 013 | yes | `TestTargetSpread_Table`, `_BelowShareIsBetter` |
| even spread, all cases | `S/spread.go:249` | no: SR2-001, 004, 005 | the weight differs | `TestEvenSpread_Table` (today's values) |
| preemption `1/(1+e^(0.0048(net-2048)))` | `S/rank.go:954` | form yes, scale no: SR2-009 | none | `TestPreemptionScore_Table` |
| nodes scored: `max(2, ceil(log2 n))`, batch 2 | `S/stack.go:105` | yes, but SR2-014 | none | `TestStack_LimitTable` |

## 4. Invariants

| Invariant | Holds | Test |
| --- | --- | --- |
| the same state gives the same nodes and scores | yes | `TestServiceSched_SameChoice`, 100 runs |
| a score does not depend on the nodes before it | yes; read, and the simulation, which asks one node at a time, gives the same score | `TestStack_GroupAfterAnother` |
| the order of two groups changes no score | **no** for spread with targets (SR2-002) | the same test; plain, affinity, separate and even spread hold |
| `PlacementSim` and the scheduler give the same score | **no**, same cause | the same test |
| a feasible node is returned if there is one | yes, for the limit | `TestLimitIterator_Properties` |
| more collisions never raise the anti-affinity score | the score itself: yes. The **final** score: **no** (SR2-001) | `TestJobAntiAffinity_Table`, `TestScoreNormalization_PenaltyLowers` (red) |
| a value below its share never scores lower than one above | the boost: yes. The final score can invert it near 0 (SR2-011) | `TestTargetSpread_BelowShareIsBetter`, `_ZeroCounts` (red) |

## 5. Leads

| Lead | Result |
| --- | --- |
| 5 (fewer devices than asked) | rejected, fixed on main. `TestDeviceAllocator_ChoiceIsFixed` |
| 6 (random device) | rejected, fixed on main; ties go by name. The same test, 100 rounds |
| 9, 10 (count per value) | rejected, fixed on main. `TestCounts_Recount` |
| 11 (`lowestSpreadBoost` kept) | rejected, fixed on main: it comes from the counts now (`S/spread.go:225`). `TestStack_GroupAfterAnother` does not have a 0 % target; this is by reading |
| 12 (sum of weights) | confirmed, SR2-002 |
| 13 (spreads of the old version) | confirmed in the stack, SR2-010 |
| 14 (sum of exactly 0) | confirmed, SR2-011 |
| 15 (weight, no bound) | confirmed, SR2-005 |
| 16 (one attribute twice) | confirmed, SR2-006 |
| 17 (limit kept) | confirmed, SR2-014 |
| 18 (namespace) | confirmed, SR2-003 |
| 34 (division by 0) | rejected for this stage by reading: a group with count 0 is not ranked, and the validation refuses weight 0 for affinities, device affinities and spreads. The bandwidth of preemption belongs to SR3 |

## 6. Findings

Ordered by what they do to a cluster. Red tests are skipped with the ID; `NORCA_REVIEW_RED=1` runs them. All numbers are of one evaluation on equal nodes of 4000 MHz and 8 GB, unless said.

### SR2-001 [high] A spread puts the instances of a job on a few nodes

- Where: `S/rank.go:887` (mean) with `S/spread.go:283` (-1 for an even state) and `S/rank.go:707,751` (penalties counted only when they apply)
- Kind: logic defect
- What happens: with an even state each node has a spread score of -1. An empty node has the mean of (binpack, -1), about -0.48. A node that already runs an instance has a third score, `-2/30 = -0.07`. That is a penalty, but it is **above** the mean, so it raises the result to about -0.34. The node that has the job wins, and wins more with each instance.
- Numbers, count 30 on 60 empty nodes:

| Job | Nodes used | Most on one node |
| --- | --- | --- |
| no spread | 30 | 1 |
| `spread` over the datacenter, region with 1 datacenter | **1** | **30** |
| the same, 3 datacenters | 21 | 10 |
| affinity with weight -100 that all nodes match | 1 | 30 |

- On 60 nodes with random load of 90 other allocations, mean of 30 seeds (scratch test, not on the branch):

| Count | No spread | 1 datacenter | 3 datacenters | With the proposal, 1 / 3 datacenters |
| --- | --- | --- | --- | --- |
| 5 | 5.0 nodes | 4.5 | 4.9 | 5.0 / 5.0 |
| 10 | 10.0 | 4.1 | 7.6 | 10.0 / 10.0 |
| 30 | 28.8 | 3.5 | 19.8 | 23.6 / 27.1 |

- The counts per datacenter stay even (10/10/10). What is lost is the separation of nodes: with count 30 in one datacenter, one failed node takes the whole job. Count 3 is not affected.
- The reschedule penalty has the same fault: count 1, four datacenters with 25 % each. The boost is -3, the failed node gets (bp-3-1)/3 = about -1.27, a clean one (bp-3)/2 = about -1.4. **The replacement goes back to the node it failed on.**
- How likely: common. `spread` over the datacenter is the first example of the documentation, and an even state occurs in each round.
- Evidence: `TestServiceSched_InstancesApart` ("30 instances on 1 of 60 nodes"), `TestServiceSched_RescheduleElsewhere` ("placed again on the node it failed on"), `TestScoreNormalization_PenaltyLowers`
- Proposed fix: (1) an even state scores 0 and is counted. (2) Penalties are kept apart from the preferences. With m the mean of n preferences and k penalties of sum p: for m > 0 `(n*m + p) / (n + k)`, as today; for m <= 0 `m + (p + k*m) / (n + k)`. Both parts are needed: (1) alone leaves the negative affinity and the reschedule case.
- Work around: the constraint `distinct_hosts`
- State: open

### SR2-002 [medium] The spread of later groups loses its weight

- Where: `S/spread.go:323`, never reset. Lead 12
- What happens: the weight is divided by the sum over all groups seen so far. For the 8th group a single spread counts 1/8.
- Numbers: 8 groups of 10, target 50/50, dc0 busier: 7/3 for the first group, 8/2 for the second, **10/0 for the third to eighth**. With the proposal 7/3 for all.
- The simulation has a new stack per question, so its score is another one: 0.38 against 0.21 of the scheduler for the same node, in `TestStack_GroupAfterAnother`.
- How likely: each job with several groups and a spread with targets. Even spreads ignore the weight and are not affected.
- Evidence: `TestSpread_GroupsAlike`, `TestStack_GroupAfterAnother/spread_with_targets`
- Proposed fix: one sum per group, kept with its details.
- State: open

### SR2-003 [medium] A job of the same name in another namespace counts as the same job

- Where: `S/rank.go:700`. Lead 18
- What happens: the anti-affinity compares job ID and group only.
- Numbers: 20 nodes, 4 with an ssd. Job `db`, count 1, affinity 100 to the ssd. The namespace `dev` runs its own `db` on these 4. The penalty is -2, and the job lands on a node without an ssd.
- How likely: the same job file in the namespaces `dev` and `prod` is ordinary; it matters most for a small count.
- Evidence: `TestJobAntiAffinity_Namespace`
- Proposed fix: compare the namespace, as `distinct_hosts` does.
- State: open

### SR2-004 [medium] An even spread fills a nearly empty datacenter before an empty one

- Where: `S/spread.go:264-295`
- What happens: a value that has no allocation yet is not among the counts. It scores `(m-0)/m = 1`. The smallest one in use scores `(M-m)/m`, 19 for 20 and 1.
- Numbers: dc0 has 20, dc1 has 1, dc2 is new; 9 more instances: **all 9 go to dc1** (20/10/0). Even is 20/5/5.
- How likely: a new datacenter or rack is added to a running job, then the job is scaled.
- Evidence: `TestEvenSpread_NewDatacenter`, `TestEvenSpread_FewerIsBetter`
- Proposed fix: with SR2-005. The minimum should be 0 as soon as a candidate node has an unused value.
- State: open

### SR2-005 [medium] An even spread has no bound and ignores its weight

- Where: `S/spread.go:172-176,277,293`. Lead 15
- What happens: counts 1 and 10 give 9 and -9. One uneven spread then outvotes affinity, bin packing and all other spreads. The -1 for a missing attribute or a value without a target is not weighted either.
- Numbers: 20 instances, `spread` over the datacenter with weight 100 and over the rack with weight 1; dc1 has one of ten racks: 13/7 instead of about 10/10.
- Evidence: `TestEvenSpread_Weight`, `TestEvenSpread_Range`
- Proposed fix: `(m + M - 2c) / (M - m)`, 0 when `m = M`, times `weight / sum(weights)`. It is in [-1, 1] and falls with c.
- State: open

### SR2-006 [medium] A spread of the job replaces that of the group over the same attribute

- Where: `S/spread.go:322`. Lead 16
- What happens: the details are stored per attribute, the job's come last. The validation accepts both blocks.
- Numbers: group target 80/20 with weight 100, count 10: 8/2 alone, **5/5** when the job has an even spread of weight 1 over the same attribute.
- How likely: a job with a general spread and one group with its own.
- Evidence: `TestSpread_JobAndGroupOneAttribute`
- Proposed fix: details per block. Decision needed, see section 10.
- State: open

### SR2-007 [medium] Instances that move together land on a few nodes

- Where: `S/stack.go:177-184,265-267,289-291`: `SetNodes` for a part of the nodes and back sets the rotation of `StaticIterator` to 0
- What happens: each placement looks at the first 7 nodes of the shuffled list instead of the next 7.
- Numbers: 40 instances that move in one evaluation, 100 free nodes: 40 nodes normally, **10 nodes** (up to 6 on one) with a migrate hint, and the same with a sticky disk whose old node is refused.
- How likely: needs a hint (drains and moves of the rebalancer) or a sticky disk, and many instances in one plan. `max_parallel` limits it: with 1 nothing happens.
- Evidence: `TestGenericStack_AllNodesInTurn`
- Proposed fix: keep the offset over the detour: a separate source for the partial list, or save and restore.
- State: open

### SR2-008 [medium] Nodes without the attribute take part in an even spread

- Where: `S/spread.go:260,283`
- What happens: a missing attribute scores -1, which the comment calls the maximum penalty. An even state scores -1 too, so each time the counts are even such a node is as good.
- Numbers: 40 nodes, 20 without `meta.rack`, 12 instances on different nodes, room in the racks for all: 5 of 12 outside of the racks. With the proposal 0.
- How likely: metadata that is not set on all clients.
- Evidence: `TestEvenSpread_NodesWithoutTheAttribute`
- Proposed fix: solved by part (1) of SR2-001.
- State: open

### SR2-009 [medium] The priority of the victims does not decide between nodes

- Where: `S/rank.go:954-963`
- What happens: the middle of the curve is at a net priority of 2048, job priorities are 1 to 100. Net 11 gives 0.99994 and net 81 gives 0.99992. Any difference in bin packing is larger.
- Numbers: a job of priority 90 can stop a job of priority 10 on one node, or one of 80 on the other, which is 300 MHz fuller: it stops the one of **80**.
- How likely: only with preemption for service or batch jobs, or system jobs with a choice, and victims of different priority.
- Documentation: "selected starting from the lowest priority" holds within a node; across nodes nothing is said.
- Evidence: `TestPreemption_LowerPriorityNode`
- Proposed fix: a scale for 1-100, for example rate 0.048 and middle 50. The numbers need a decision, as `net` grows with the count of victims.
- Links: the choice of victims within a node is SR3
- State: open

### SR2-012 [medium] A single target of 0 % does not keep instances away

- Where: `S/spread.go:317`
- What happens: `target "dc2" { percent = 0 }` alone has a sum of 0, so no share is made for the rest. All other values then score -1, the same as dc2.
- Numbers: 12 instances over 3 datacenters: 4/4/4. With the proposal none in dc2.
- Evidence: `TestTargetSpread_OnlyZeroPercent`
- Proposed fix: make the rest whenever there is a target and the sum is below the count.
- State: open

### SR2-015 [medium] The time of an even spread grows with the square of the count, with many values with its cube

- Where: `S/spread.go:225,250`, `propertyset.go` (`GetCombinedUseMap`): the map of all values is built again for each node and placement, and nodes scored = the count
- Numbers, 1000 nodes, 4 CPUs, placements only, one run each:

| Count | No spread | `${node.datacenter}` | `${node.unique.id}` |
| --- | --- | --- | --- |
| 100 | 7 ms | 73 ms | 128 ms |
| 200 | 14 ms | 273 ms | 686 ms |
| 400 | 27 ms | 1.1 s | 4.3 s |
| 800 | 54 ms | 5.1 s | **31.5 s** |

- How likely: a spread over the node is a natural way to ask for one instance per node. A worker is busy for that time.
- Evidence: `BenchmarkServiceSched_Spread`. No red test: there is no limit to compare with.
- Proposed fix: build the map once per placement.
- State: open

### SR2-010 [low] The spreads of an old job version stay

- Where: `S/spread.go:85`. Lead 13
- `SetJob` keeps the spreads when the new version has none. It needs a plan that places the old version (a canary deployment that lost an instance) and a change that removes all spreads. The current version then gets the old scores: -0.48 instead of 0.05.
- Evidence: `TestSpread_VersionWithout`, on the stack. Not shown with a whole evaluation, hence low.
- Proposed fix: always assign.
- State: open

### SR2-011 [low] A boost of exactly 0 counts as no score

- Where: `S/spread.go:208`. Lead 14
- Count 10, 50/50, dc0 has 4 and dc1 has 3: the boost is 0 and 0.2. The mean is bp/1 = 0.217 and (bp + 0.2)/2 = 0.209, so the fuller dc0 wins.
- Changes the order of placements more than the final counts.
- Evidence: `TestTargetSpread_ZeroCounts`
- Proposed fix: append it always when the group has a spread.
- State: open

### SR2-013 [low] Targets with a sum of 100 % can leave a tiny rest

- Where: `S/spread.go:317`
- 144 of the 4753 ways to share 100 % over three values leave a rest at count 10, such as 1, 5 and 94. Other values then have a share near 0 and a boost of -5.6e14 instead of -1. They are avoided, as wanted, but among them no other score has any effect.
- Evidence: `TestTargetSpread_NoRest`
- Proposed fix: calculate the rest from the whole percents.
- State: open

### SR2-014 [low] The node limit of one group is used for the next

- Where: `S/stack.go:237`. Lead 17
- After a group with a spread, one without scores 100 nodes instead of 7. Slower, and the choice is better, not worse.
- Evidence: `TestStack_LimitOfTheNextGroup`
- Proposed fix: set the limit at the start of each `Select`.
- State: open

### Notes

- Two even spreads balance each attribute alone, not the pairs. The example of the documentation (datacenter and rack) with count 20 gave 10 in dc0/r1 and 10 in dc1/r0, nothing elsewhere (scratch test, not on the branch). The proposal does not promise the pairs either (7, 7, 3, 3).
- `PlacementSim.Group` does not look at penalty nodes; its comment says so.
- `TestSpreadOnLargeCluster` uses a spread without weight, which the validation refuses, and two of its cases named `allocs=50` place 500.

## 7. Documentation

| Page | Documentation | Code | Right side |
| --- | --- | --- | --- |
| `job-specification/spread.md`, `weight` | default 0, 0 to 100 | default 50, 1 to 100 | code |
| the same | the weight is a relative preference | ignored for even spreads (SR2-005) | documentation |
| the same, example with two spreads | even racks inside each datacenter | each attribute alone | code; the text should say so |
| the same, job and group level | "inherited by all task groups" | the job's replaces the group's (SR2-006) | decision |
| the same, `target` | the rest is shared among the other values | one common share for them | code; describe it |
| `job-specification/affinity.md:265` | affinity 0, final score = binpack | an affinity of 0 counts, the final score is half | code |
| `job-specification/affinity.md:78`, `api/json-jobs.md:941,969` | ordering is lexical | integers, then floats, then lexical | code; `constraint.md` is right |
| `features/placement-rules.md:86` | instances are spread over the nodes when there is room | not with a spread (SR2-001) | documentation |

## 8. Contracts offered

1. The same state and evaluation ID give the same nodes and scores.
2. The counts per property value and of the allocation rules are those that hold after the plan.
3. The limit never hides the only feasible node.
4. Node, allocation and device affinity are in [-1, 1].

Later stages must **not** rely on these:

1. A penalty lowers the final score (SR2-001).
2. The score of the simulation equals that of the scheduler for a job with several groups and a spread with targets (SR2-002).
3. The scores of two nodes are means over the same number of factors.

## 9. Not checked

- Constraints, feasibility and the choice of victims within a node (SR3).
- The operands of affinities one by one; only read.
- The system scheduler's use of the scores; it has one node per choice.
- A real cluster: all numbers come from the scheduler with a state store, mostly equal empty nodes, one evaluation. More than 1000 nodes only in the existing `TestSpreadOnLargeCluster`.
- SR2-010 in a whole evaluation; lead 11 and 34 by reading only.
- The effect of the proposal on clusters that are nearly full, and its cost.

## 10. New, and decisions

New, outside the leads: SR2-001, 004, 007, 008, 009, 012, 013, 015.

Decisions for the maintainer:

1. SR2-001 changes the scores that users see, and where jobs with a spread are placed.
2. SR2-006: do both spreads count, or does the group's replace the job's?
3. SR2-009: the scale of the preemption score.
