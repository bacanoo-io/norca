<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SRFABLE Node scaling, a review with fresh eyes

- **Reviewer:** Claude Fable 5.2, 2026-12-24, one session
- **Form 1:** fix/scheduler-round2 at `2c59a2af9` (worktree `int`), against main `c9ef5864d`
- **Form 2:** feat/node-scaling-model at `2065b0d5c` (worktree `scale`), and the rule of NODESCALING-2.md
- **Tests:** local branches `review/scale-fable-form1` (on `2c59a2af9`) and `review/scale-fable` (on `2065b0d5c`), worktrees `srfable\f1` and `srfable\f2`, one file each: `norca/norca/node_scaling_fable_test.go`. Red ones run with `NORCA_REVIEW_RED=1`.
- "Read" marks what was only read in the code. Main `c9ef5864d` has no fleet harness, so everything about main is read.

## 1. Form 1: may it go into the package? (written first, the package waits for it)

**One thing in it is worse than main: SRF-001.** It is a way to buy up to the maximum of a group. Everything else that I looked at is as on main or safer. My advice: the package can go with form 1 if SRF-001 is either fixed (one line was tried, below) or accepted by the user as a named limit; I would not let it go unnamed, because "buying without a limit" is the one thing the user asked about.

### SRF-001 [medium by how often, high by effect; regression against `c9ef5864d`] A group buys up to its maximum when its new machines are broken and its older nodes still take the work

- Where: `norca/autoscaler/demand_raised.go`, `lookAt` (`rec.isPlaced` is set by an allocation on **any** node of the group), `judge` (`isRefused := ... rec.idle == idleUnsound && !rec.isPlaced`, and `if rec.isPlaced { rec.vain, rec.isTrial = 0, false }`), `mayOpen` (returns -1, any number, when nothing is known and it is no trial).
- What happens: a group has one older node that runs the work. The machines that it makes now come up with an unhealthy driver (the same template: a bad image under the same name, a daemon that does not start). A service of 4 has one allocation on the old node and 3 that wait.
  1. 3 nodes are bought. They join, broken, and stay empty.
  2. The allocation on the old node fails and is placed again on the old node (a task that crashes; the reschedule policy does this by itself).
  3. `placedSince` finds an allocation of the task group on a node of the group after the index of the record: `isPlaced`. So the broken empty nodes are not "refused", the record is no trial, nothing is given up, and `mayOpen` allows any number.
  4. The 3 allocations still wait, the broken nodes do not count as room: 3 more are bought. Back to 2.
- Numbers (`TestFleet_FableNewMachinesDiffer`, form 1, 4 hours, maximum 30, 3 allocations wait):

| New machines | Work on the old node | Nodes made | |
|---|---|---|---|
| broken | runs quietly | 4 | right |
| broken | fails every 2 minutes, placed again after 30 s (constant delay) | **30**, the maximum, after 37 minutes | the same with `scale_down`: the group counts as needed and is not lowered |
| broken | fails every 2 minutes, default reschedule policy of a service (30 s, doubled, up to 1 h) | **22** (21 with `scale_down`) | |
| another sort (sound, a constraint leaves them out) | fails every 2 minutes, constant delay | 8: one each hour | the documented "one in an hour", but without any change of template or system job; without `scale_down` it ends only at the maximum |
| another sort | default policy | 6 | |

- Main, read: `demandRun.stuck` gives the work up 2 minutes after the nodes of the raise are ready and it is still blocked, whatever is placed meanwhile; the record is kept while the work is blocked. So main buys the 3 nodes once: 4 in all, in every row.
- How likely: it needs two things together: machines that come up unsound (driver, device or CSI plugin unhealthy) while older nodes of the same group are fine, and a new placement of the same task group on the group within about 4 minutes of each raise. The second is common: a task that crashes, a batch job whose instances end and are followed by waiting ones, a count that is raised in steps. The first is the kind of fault that node scaling should contain, not multiply.
- Cause confirmed, and a fix tried in a scratch copy (not committed): in `lookAt`, `rec.isPlaced = placed && isOnNew` (only an allocation on a node that joined after the raise says that the new nodes help). Rows 2 and 3 then give 4 and 6 nodes. The effect on the existing tests is in section 6.
- Test: `TestFleet_FableNewMachinesDiffer` on `review/scale-fable-form1`, red for the rows with a failing allocation.

### What else I checked in form 1, and found not worse than main

- **Removing nodes that work needs.** Main lowers by the use of CPU and memory alone. Form 1 adds the question to the drain plan before each lowering (`staysFor`, `mayLeave`) and the list of nodes that may go. Nothing new removes a node that main would keep. Read; and seen in the runs of section 1 with `scale_down`.
  - One older thing, the same on main (read) and seen in my run: an allocation that failed and waits for its reschedule delay is not on its node for that time. The node looks empty and may be chosen, the oldest first. In a group whose machines are alike this costs nothing. In the group of SRF-001 (other sort, default policy, `scale_down`) the old node, the only one that takes the work, was removed at tick 175, and the group went to 0. Low, older; noted as SRF-006.
- **Status and secrets.** `status.raisedFor` names namespace, job and task group of blocked work to who may read a NodeGroup. Main names the jobs already in `status.decision.reason` (`demandJobs`), so it is more of the same, not new in kind. `status.noPlaceFor` has a sum of 48 bits and sizes. `ScaleDownHeld` (node and allocation) is in FOLLOWUPS already. Read.
- **Writes of the status** by the autoscaler and by the operator are both check-and-set on the index of the object, and the autoscaler copies the fields it does not own (`writeGroupStatus`). Read.
- **Several groups on trial.** 6 groups at 0 and one job that no machine takes: 12 nodes in the first 2.4 hours, then none for two days (`TestFleet_FableGroupsOnTrial`). Bounded.
- **Work that every machine takes, after work that none takes**, at a group that went back to 0: 3 nodes at once, with and without a new leader (`TestFleet_FableOtherWorkAfterATrial`, green on form 1).

Not checked in form 1: see section 7.

## 2. The design of NODESCALING-2.md (section "Design", 2026-12-24)

Read from the text first, then the model (`scale/model/main.go`, `design.txt`, `no-spare.txt`).

**Verdict: build it with three named changes (C1 to C3).** The frame is right and smaller than what is there: no kept kind of node, a "no" only from machines that stand there, "took none" ended only by a node that joined after the purchase. I found no simpler rule that also bounds the cost; the pieces that I would take out or swap are the spare (C2) and the endless daily trial (C3), and one piece is missing (C1).

### Does it have the fault of SRF-001?

- **For one kind of work: no.** Line 6 ("took none" ends only by an allocation on a node that joined after the purchase) is exactly what form 1 lacks. The old node says yes, 3 are bought once, they take none, the record stays, and the allocation that is placed again on the old node changes nothing. Then one trial a day.
- **Form 2 as it is (`2065b0d5c`) has it, and worse than form 1: SRF-002.** `judge` enters "took" for an allocation of the kind on any node of the group (`placedOf` walks all members), "took" allows any number, and the kind is shared by all jobs of the same form.
- **Across kinds of work the design still has it: C1.** The author names it ("25 nodes in vain for 6 kinds"). It is not bounded by anything but the number of kinds, and a kind is a size: each job of another size buys its whole need once, as long as one older machine says yes.

### C1 (add): the newest machine that took nothing puts every older "yes" in doubt

Line 2 lets any machine that stands there say yes. When the machines made now differ from the older ones (same template), each new kind of work pays its whole need once. Keep one fact for the group in `status.trials`: the highest CreateIndex of a node that was bought on a sure yes and took none of it (`refusedFrom`). While no node that joined after it has taken work, a yes of a machine that joined before it is doubt, for every kind. It ends by the first newer node that takes work, or a new template. One field, one writer (the verdict "took none"), and it survives the scale down of the bad machines, which "only the newest machine says yes" does not (the author's own objection).
- Sequence that it closes, on the text: old node o (yes for all), the maker turns to another sort. Kind K1 (3 wait): sure yes by o, 3 bought, none taken, record K1 "took none". Kind K2 (other size, 5 wait): no record, o says yes: 5 bought. K3 ... Kn: the same. With C1: after K1 the yes of o is doubt; K2 to Kn share the one trial of the day.
- The model cannot see this: it has two kinds, and its bound (b) leaves out "nodes bought on a sure yes" by its own wording. It counts `sure` for one look only (`maxSure`), not in vain over time. That is the question the model does not ask.

### C2 (swap): no spare; the 24 hours belong to the kind, with a small cap for the group

The spare (line 5) is there so that work B does not pay a day for the vain trial of work A. It has three values and two rules for when it is back, and it leaves cases open that the author names (B never bought for; B ended before its node joined). A plainer rule does the same: **a kind is tried again 24 hours after its own last trial that took none; a group buys at most 3 trials that took none in 24 hours; none while N idle.** Then B never waits for A, unless three different kinds failed in the group on that day. The price is the same order as the author's sentence (b), which already allows 4 in a day. It needs the last three times in the group in place of `last`, `lastKind` and `spare`.
- The fault it answers is real on `2065b0d5c` after a change of the leader: SRF-003, red test. FOLLOWUPS has it as a limit; with line 2 of the design (a group at 0 is always doubt) it would be the daily case without line 5 or C2.

### C3 (decide): a trial a day for ever, in each small group

Line 3 needs N = 3 machines for a sure no, and nothing is kept (open question 2). So a job that the machines of a group cannot take costs one node a day for ever in each group of its pool with fewer than 3 nodes, and in each group at 0: SR9-045 back as "1 a day", by the author's own table. In a pool of 10 small groups that is 10 machines a day for one job with a wrong constraint, until a person sees it. Two ways, the user should choose:
- double the wait of a kind after each trial that took none and that the scheduler itself refused on a sound node (1, 2, 4 days, at most 7). One counter in the record. A repaired image of the same name is then found within a week, or at once with `rolling.generation`.
- or accept one a day, and say it in the documentation with the number of groups.
I would take the first.

### Other sequences tried on the text

| Sequence | Result |
|---|---|
| provider makes no machine for the trial | taken back, no trial (line 4). Holds |
| machine never joins | counts as idle after an hour; at most N. Holds; the work waits for ever at N, named in the new sentence (a) |
| repaired image of the same name, 3 or more old nodes that refuse | sure no for ever; form 1 and main wait too (read). `rolling.generation`. Not worse |
| headroom or minimum of 3 or more idle nodes that refuse | no trial for ever (the author's point 4). Not worse than form 1 |
| new template while 50 nodes run | nothing stands there: one node first, then the rest. One join time for each change of the template; a pipeline that changes `spec.node` often pays it each time. Acceptable, say it in the documentation |
| new leader | nothing decided from memory but the 2 minutes. Holds on the text |
| restore of an older snapshot | not tried. Read: indexes in the records are those of the snapshot, nodes that join again have higher ones and count as new, which errs to "took" or to one trial |
| several jobs of one form | line 7. Holds for `distinct_property`, colocate, separate, volumes. A quota is left out on purpose |
| balance, minimum | nodes bought for them stand there and answer like any other. No effect found (read) |

## 3. Form 2 as it is (`2065b0d5c`)

### SRF-002 [high, new, missed before] An allocation on an old node opens the buying again: the group goes to its maximum

- Where: `norca/autoscaler/node_trials.go`, `judge` (`g.placedOf(d, kind).last > rec.index` gives `eventRuns`), `placedOf` (all members of the group), `nextState` (none + runs = took), `mayBuy` (took: any number).
- The fleet of SRF-001 on form 2, 4 hours, maximum 30, 3 allocations wait: **30 nodes after 28 minutes**, for broken machines and for machines of another sort, with and without `scale_down`, also with the default reschedule policy (30 after 50 minutes). Form 1: 30 / 22 for broken ones, 8 / 6 for another sort. Main: 4 (read).
- It is SR9-059 with a clock: there it was "once for each job", here once for each placement. And the kind is shared: any job of the same form that lands on an old node opens it for all.
- The design closes it for one kind (line 6); see C1 for the rest.
- Test: `TestFleet_FableNewMachinesDiffer` on `review/scale-fable`.

### SRF-003 [medium, known as a limit; general under the proposed rule] Work that every machine takes waits a day for the trial of other work

- Group at 0 with `scale_down`. Job `odd` (a constraint that no machine meets) gets the trial, the node goes. New leader. An hour later job `plain` of 3 comes: it waits until 24 hours after the trial of `odd` ("nobody knows what its nodes are like ... not before 2000-01-02T00:01"). Without the new leader: 3 nodes at once, from the memory of the leader. Form 1: 3 at once in both cases.
- Test: `TestFleet_FableOtherWorkAfterATrial` on `review/scale-fable`, red with a new leader; the same test is green on form 1.

### SRF-004 [low, read] Smaller things in `2065b0d5c`

- `hasAlloc` (`nodegroup_nodes.go`) reads the live state, the rest of the look its snapshot: a node can be "empty" and "full" in one look. Form 1 has the same.
- `tryItem` gives one trial to **each** group that may have one, for one job: 6 groups at 0 bought 6 nodes at once (`TestFleet_FableGroupsOnTrial`; none on day 2, as the leader remembers the kinds). "One for the group" holds; the pool pays the number of its groups. With the design (nothing remembered) this is the 10 a day of C3.
- The time of the last trial is wall time of the leader, in seconds; two leaders whose clocks differ shift the day by that much. Harmless.

## 4. The operator (`fix/scale-down-node-choice` `6bff60b`): where the two sides meet

Read only, the seam only: `status.go` (`writeStatus`), `scaledown_list.go` (`nodesToChoose`), and on the other side `writeGroupStatus`, `writeLetGo`, `writeHeld`, `followsList`.
- Both sides write the whole status with the index they read, and set only their own fields on what they read; the operator reads again after a conflict and asks for its lead first. Fields of form 1 (`raisedFor`, `noPlaceFor`, `decision`, `scaleDownNodes`, the condition `ScaleDownHeld`) and of form 2 (`trials`) pass through the operator untouched. No lost update found.
- The list is for one scale and has a time; the operator ignores one for another scale and refuses one that is too old. The autoscaler writes it before it lowers the scale (`lower`). The order is right.
- **SRF-006 [low, older, same on main by reading]:** both sides count the allocations on a node. One that failed and waits for its reschedule delay is on no node. The oldest of the emptiest goes first, so in a group whose machines differ the one node that runs the work can go while its allocation waits (seen in the fleet of SRF-001: scale 1, then 0, at tick 145 and 175). The drain plan has nothing to ask about, as nothing runs there. A fix would be to count an allocation whose follow-up evaluation waits as work of its last node.
- Nothing new found beyond what sections 12 to 19 of SR9 have.

## 5. Findings, ranked

| No. | Severity | Form | Regression | What |
|---|---|---|---|---|
| SRF-002 | high | 2 as it is | new with the form | a placement on an old node opens the buying again: 30 nodes for 3 allocations in 28 minutes |
| SRF-001 | medium by how often, high by effect | 1 | **yes, against c9ef5864d** (main read) | broken new machines, and the task group is placed again on an old node: 30 or 22 nodes for 3 allocations; main 4 |
| C1 | high if left out | design | | each new kind of work buys its whole need once while an old machine says yes; the model does not count it |
| SRF-003 | medium | 2 as it is; design without line 5 | limit named in FOLLOWUPS | work that every machine takes waits a day after the trial of other work |
| C3 | medium | design | SR9-045 back, milder | one node a day for ever in each group below 3 nodes for a job that cannot run there |
| C2 | simplification | design | | per kind 24 hours and a cap of 3 for the group, in place of the spare |
| SRF-004 | low | 2 | | live state beside the snapshot; one trial in each group of the pool; wall time |
| SRF-006 | low | 1 and operator | older | the node of an allocation that waits for its reschedule delay looks empty |

## 6. Runs

Container, 2 CPUs, `DT_BUILD=0`.

| Command | Result |
|---|---|
| form 1, `NORCA_REVIEW_RED=1 go test ./norca -run TestFleet_FableNewMachinesDiffer -v` | red in 4 of 16 rows (crash, broken and other sort with constant delay over the bound; table of section 1), 16 s |
| form 2, the same | red in 8 of 16 rows (all with a failing allocation), 16 s |
| form 2, `TestFleet_FableOtherWorkAfterATrial` | red with a new leader, green without |
| form 1, the same | green, both |
| `TestFleet_FableGroupsOnTrial` | form 1: 12 nodes, none after tick 286 of 5760; form 2: 6, none after tick 51 |
| form 1 with the one line of SRF-001 in a scratch copy: `./norca/autoscaler/` | 1 test fails, `TestRaised_NodesTakenByOthers` (it expects that work placed on an older node keeps the record from "in vain"); the rest passes |
| the same copy: `./norca -run 'TestFleet_\|TestNodeScaling'` | pass, 58 s |
| the same copy: `TestFleet_FableNewMachinesDiffer` | broken with constant delay 4 nodes, default policy 6 and 9 (with `scale_down`), other sort unchanged (8, 6) |

The scratch change is not committed; the branches have tests only.

## 7. Not checked

- Main `c9ef5864d` by a run: it has no fleet harness. What I say of it is read in `demandRun.stuck` and `apply`.
- Form 1 as a whole: I read `demand_raised.go`, `nodegroup_no_place.go`, `demand_pack.go`, `demand.go`, `scaledown*.go`, `nodegroup_nodes.go`, `nodegroup_refused.go` and the collection of blocked work; not `nodegroup_system.go`, `nodegroup_disk.go`, `datacenter_spread.go`, `reserve.go`, the executor, admission, or the UI. No random fleets of my own, no `-race`, no lint, not the whole package `./norca`.
- The model of the design: read for what it counts, not run again, its numbers not repeated.
- The operator: read at the seam only, not run; no real provider, no lab.
- A restore, an older snapshot, rights with a real token, times at 5000 or 10000 nodes, more than one pool, quotas.
- Whether a late CSI plugin or device on a new node (usable later than 2 minutes after ready) slows a group of form 1 to one node an hour from its second burst on: it follows from `giveUp`, `gotPlace` and `mayRetry` by reading (the node is no longer "new" once the verdict moved the index), main would buy all at once; no test written. Worth one fleet test before the documentation promises anything about CSI.

## 8. The fix of SRF-001 (`29d847a3b` on fix/srf-001, one commit after `2c59a2af9`)

**It may go onto the joined branch.** Tests: local branch `review/scale-fable-srf001` (worktree `srfable\f3`), `TestFleet_FableFixed`, 4 CPUs.

1. **Closed.** The 16 rows of section 1: broken machines with a failing allocation give 4 (constant delay) and 6 or 9 nodes (default policy, without and with `scale_down`), before 30 and 22. 80 more fleets (seeds 2 to 6, constant and default delay, broken and another sort, one and two groups, a new leader every 3.5 minutes, with and without `scale_down`, 4 hours): 4 to 12 nodes for one group, at most 18 for two; none climbs. "A crash on the new node too" was not run as a case of its own: `AllocFail` fails every allocation that runs, but in these fleets none runs on a new node.
   - What is left in the runs with `scale_down` is older and the same on `2c59a2af9`: once the old node is gone (SRF-006), the empty group gets one node after each one that left, about one in 20 minutes. `TestFleet_FableBrokenAtZero` (a broken group at 0, no failing allocation) gives the same scales before and after the fix and stops after tick 451 of 960. I did not find out by which rule it stops; it is not from `newFrom`.
2. **Can `newFrom` hold work back?** Read, case by case:
   - A node that joins very late, a node added by headroom, a minimum or by hand, a replaced node: all join after `newFrom`, so work on them counts. `newFrom` only moves forward when one of these nodes took the work, or with a new template, so it errs to "counts". A record that was forgotten starts new with `newFrom` at the raise, as before. A record of an older status has `newFrom` 0: every node counts, which is the behaviour of `2c59a2af9`.
   - **Two cases wait longer than on `2c59a2af9`, both narrower than main, which gives up after 2 minutes:** (a) other jobs take every node that was added for the work, five raises in a row, and the work itself only ever lands on older nodes: the group is given up after the fifth raise, before it never was (`TestRaised_NodesTakenByOthers`, the accepted change). (b) A group given up for broken machines, the image is repaired under the same name, and the work lands on an old node: before that ended "given up" with a trial, now only the job, the template, the maximum or `rolling.generation` does. That way in was the hole of SRF-001, so I see no reason against it; the event text says it.
   - A new template while nodes join: nodes made between the change of the spec and the next look (30 seconds) do not count as new. At most one trial node more. Negligible.
3. **The late usable node: right by the code, not by luck.** `giveUp` calls `startAgain`, `countFrom` leaves `newFrom` where it was as nothing was placed, so the node that becomes usable later still joined after `newFrom`; the placement gives `isOnNew`, and `gotPlace` drops the entry of `noPlaceFor` in place of marking it outdated. That closes the last point of section 7.

## 9. The declared form (NODESCALING-3.md, section "Design"), before the build

Verdict: **build it, with changes A and B.** Both replace a part of the rule; neither adds a record that has values of nodes in it. Without A the design has the fault of form 1 again in a common case (X1, X5 below).

How I checked: the text first, then the model. I copied `scale/model3` to `srfable/model3x` (the original is untouched), added five worlds (X1 to X5) and variants of the rule to `sim.go`, and ran `go run . sim` in a container (2 vCPU, about 20 s). The result is in `srfable/model3x/out.txt`. Column D is the rule of the design. The code of the scheduler and of the object store was read, not run. My variants are quick ones in a model of 10-minute steps; the author should replay them in `main.go` before they count.

In vain on day 1 / the latest good job ran after, `scale_down` on:

| World | D, the design | I = D with change A | J = I with change B |
|---|---|---|---|
| X1 declared yes on a key that the machines lack; other good work of 2 each hour; 20 jobs of 5 ask the key | **60** / 0.2 h | 3 / 0.2 h | 3 / 0.2 h |
| X5 the same, nothing declared, an old busy node has the key | **60** / 0.2 h | 3 / 0.2 h | 3 / 0.2 h |
| X2 the same machines, 5 jobs ask the key in 5 hours, then a job of 5 that the machines take | 8 / **19.3 h** | 8 / 19.3 h | 8 / 0.3 h |
| X3 as X2, nothing declared, an old busy node has both keys | 8 / **19.3 h** | 8 / 19.3 h | 9 / 0.3 h |
| X4 declared no on a key that the machines have, a busy node stands there, a job of 5 asks it | waits **for ever** | 0 / 0.2 h | 0 / 0.2 h |
| the 13 worlds of `sim.txt` | as in `sim.txt` | the same in all 13 | 24 for 8 in two worlds, see B |

### 9.1 The rule

- **X1 and X5: the doubt ends too early.** Any work on a newer node ends it. Where a group runs other good work, each new job that asks the missing key buys its whole need once: 60 machines on day 1 in the model, and a kind of work is a job with its sizes and priority (`kindOf`, `node_model.go:416` of 2065b0d5c), so "a new kind" is every new job. The package does not do this: its record is by what the work asks.
- **X2 and X3: good work waits 19 h.** Three tries in vain for the missing key use up the 3 a day. The group is in doubt, so work with a sure yes needs "one node first", and that node is held by the same limit. On the package this work gets its nodes at once.
- **When the doubt ends:** with the next node that takes any work. A repaired image ends it within 24 hours. It never ends where the group is at its maximum, or where 3 nodes stand idle and `scale_down` is off; the design names the second case.
- **The 14 hours.** I found no order that is fairer at the same price. One try in vain in 8 hours in place of 3 in a day (one time stamp, not three) cuts 14.3 h to 6.3 h, but the case "8 jobs at once, then 3 good ones" goes from 0.3 h to 5 h. No gain; leave the 3 a day.

**Change A, in place of "declared is sure" against a node, and of "any node that stands there shows it":** a key on which a node of the present template contradicts the declaration, or on which such nodes disagree with each other, is read from the newest node. The name of the key is remembered until the template or the declaration changes (names only; they are in the declaration or in the job). With no node, such a key is "one node first". This takes out the word "sound" and the question whether a node that differs "counts as a node that took nothing" (the rule at the top of the file still says so, the design and the model do not). `NodesAsDeclared` stays as a message only.

**Change B:** the first node of a sure yes in a group in doubt is not held by the 3 a day. The price in the model: 24 machines in place of 8 on day 1 where machines take nothing and show no reason, and in "an old node has it, new ones not" (there my variant reads the old node as the newest after the new ones are gone; a build has to read only nodes that joined after the disagreement). One machine a day afterwards, as now. If the user does not want this price, X2 has to be written down as a known wait of up to a day.

### 9.2 Is the declared answer the answer of a real node (read)

- **Drivers:** yes, as designed. With no entry in `Drivers` the attribute decides (`feasible.go:726-741`, `hasDriverAttribute` at 675). The comparison "node as declared" has to read the health from `Drivers` of the real node, not its attribute: an unhealthy driver keeps `driver.x = 1`.
- **Operators (`version`, `semver`, `regexp`, `set_contains`):** the same code on a string, so the answer is the same only when the declared string is the string of the node. A declared `kernel.version` or `driver.docker.version` is wrong after each patch of the image, in both directions, and by the design it stays sure with only a condition. Change A makes this harmless.
- **Keys that pass when missing** (`!=`, `is_not_set`): covered by "every key is declared". The list of keys must take both sides of a constraint and the property of `distinct_property`, which refuses a node that lacks it.
- **Computed class:** `ComputeClass` hashes datacenter, attributes, meta, class, pool and devices (`node_class.go:46-95`). Compute it after the declaration is laid over, or leave it empty; both are safe for one question about one node. I found no path where the class of the model node meets that of a real one.
- **Escaped constraints (`unique.`):** not declarable, right. `is_set` or `regexp` on a unique key is no on the model and yes on every real node; it must go to "one node first", never to a sure no. The table "What the declaration cannot do" says "no node is bought" for all of them; that is right only for `=` on a name or ID.
- **Reserved:** ports and cores that the image's client configuration reserves are in no template. A job with a static port that the nodes reserve gets a yes at 0 nodes: the whole need once, then rule 4. Low.
- **Which counts for work on nodes that stand there:** the scheduler reads only the real node. The packing of waiting work onto free room of nodes that stand there has to do the same, never the declaration.

### 9.3 A wrong declared "no"

An event is not enough where nodes stand there that show the opposite (X4: for ever). With change A the node counts and the work runs. At 0 nodes nothing can see it; there the event is all there is, and it is the user's own sentence. The event with the declared value belongs to the node group; the reason on the job should name the key only, because who may read a job need not be allowed to read node groups.

### 9.4 Rights and checks (read)

- A node group is a cluster object; the write asks the object right on its kind (`object_endpoint.go:691-697`). Who has it can set minimum, maximum and provider already, so a declaration gives no new power to buy. It never reaches the scheduler.
- Size: only the 256 KiB of an object (`structs/objects.go:43`). `nodeStringMap` (`nodescaling_kinds.go:32`) has no limit on keys or lengths. Each key is read for each kind of work in each look: set `maxProperties` (64 is plenty) and a length for key and value, and the same for devices.
- `unique.` refused: right. Refuse also the keys that Norca sets itself on a node of a group (`ownKeys`).
- Secrets: the declaration is readable with the group, as `meta` and `parameters` are today. Say in the documentation that it is no place for them. Nothing seen on a node goes to the status; change A keeps that (names of keys only).

### 9.5 What stays outside the five lines

Right to stay: a purchase that the provider does not make is taken back and is no try (SR9-002), a node on its way out is waited for (023), the 2 minutes and the hour to join. They count machines; they do not answer whether a machine fits. Rule 4 leans on two of them, so write it into the rule: "took none" starts 2 minutes after the node is ready, and a node that never joins counts after the hour (in the model, "no node joins" costs 25 on day 1 for this reason).

Of the 1685 lines, by what I read of the package earlier (not checked against the list of lines):
- the index from which nodes are new (29d847a3b); the design keeps it;
- the status is written with a check of the index, and a new leader reads the records before it buys (SRF-003);
- a node that is ineligible or draining by hand is neither "idle" for the 3 idle nor "took none" (`IneligibleGroups`, `demand_pack.go:216`, `demand_raised.go:301`); the model has no such node;
- `Unverifiable` (`packing.go:60`, `demand_pack.go:164`): work that no node which does not exist yet can be shown to pass is told so and buys nothing. In the new form this is "one node first"; the message to the user must not be lost.

### 9.6 Simpler still

Nothing that gives a sure no at 0 nodes without a declaration. Change A is the simplification I see: one order for every fact (the node that stands there, then the declaration), which is the order the design already has for `capacity`. `devices` and `cores` are the costly part of the parity (instances, units, health, MHz of a core); "one node first" already starts such a group at the price of one join time, so they can come as a second step without a change of the rule.

### 9.7 Not checked

No program was built or run beside the model. `main.go` (the search over all sequences) was not rerun with the changes. The operator's side (`spec.go:255`, the one-time roll of every group when `capacity` leaves the revision) was not read. Limits on the cost of a look were not measured.

## 10. Final review of the built declared form (`feat/node-scaling-declared`, 6c4dd4102 on 29d847a3b)

Verdict: **not good for the package as it stands. One high finding, SRF-010.** It is a fault of the bookkeeping, not of the five lines, and it sits in one place; whether that is repaired and looked at again, or the package keeps 29d847a3b, is the user's choice. Everything else I found is medium or low, and where I attacked hardest (machines without end, X1 to X5, the cases of section 8) the build is better than the package.

Tests: local branch `review/scale-declared`, commit ae59b7f4e, worktree `srfable\f4` (`norca/norca/node_scaling_fable2_test.go`, `node_scaling_fable_test.go`, `norca/norca/autoscaler/node_fable_test.go`). The same fleet file was run on the package form in `srfable\f3` (29d847a3b) for the comparison. All runs native on Windows, caches on E:, at most 12 CPUs.

### 10.1 Findings

| ID | Severity | What | Package at 29d847a3b | Test |
|---|---|---|---|---|
| SRF-010 | **high** | Work is stopped before the nodes bought for it join; the same work is started again 20 to 50 minutes later, when the group is at 0 again. It gets no node until 24 hours after the first purchase. | not there: nodes at once in every row | `TestFleet_FableStoppedAndStartedAgain`, `NORCA_REVIEW_RED=1` |
| SRF-011 | medium | A group that says nothing buys one machine a day for work that its standing node of the same template refuses, for as long as the work waits. | not there: 0 machines | `TestFleet_FableNoByAStandingNode`, `NORCA_REVIEW_RED=1` |
| SRF-012 | medium | A node showed that work has no room beside a system job, and is gone. The system job is made smaller or removed: the nodes come a day later, not at once. | not there: 5 nodes at once | the author's `TestFleet_WhatTheNodeShowed`, expectation changed from 5 to 1 |
| SRF-013 | low | `status.raisedFor` and `status.noPlaceFor` of a group that exists are not removed; the status is not checked against the schema, so nothing fails (read only). | does not apply | none |
| SRF-014 | low | "A yes brings all nodes from 0" needs the keys of the constraints that the server adds to be declared too; the text for the documentation (declared.md, section 6) does not say it (read only). | does not apply | none |

**SRF-010 in steps.** Group at 0, `scale_down` on, a job of 2. Tick 1: the group is raised. The job is stopped and purged. The node joins, stands empty, and leaves at tick 41. `web2`, the same work under another name, is registered:
- nothing declared, after 40, 60 or 100 ticks: `1@1 0@41`, nothing more in the 2 hours that follow; `trials` has `none:true`, `doubt:true` and a try;
- declared (`driver.exec`, `kernel.name`), after 100 ticks, when the second node has left: `2@1 1@41 0@71`, nothing more;
- after 10 ticks (the nodes still stand) and after 130 ticks (the record is forgotten after an hour) it runs. With `scale_down` off it runs in every row.

Cause (read): `noteBought` keeps a record for the kind of work with the time and index of the purchase (`node_trials.go:468`). It is dropped only when a new node takes that work (`tookWork`, 239) or an hour after the work was last blocked (`forgetWork`, 518). Here neither happens. With the group empty again, `isMissing` (311) says that no node joined, although one did and found no work; `mayBuy` (356) then holds the work by the 24 hours of the record, and after the hour `lostNodes` (302) sets "took none" and the doubt. The reason shown, "the nodes that it got for the work did not join, or are gone and did not take it", is not true. The same record stays when the work found its place on an older node or in another group before the bought node joined, and is blocked again within the hour; I did not run that variant. No line of the rule asks for this: a node that found no waiting work is not "a new node that took none of the work".

**SRF-011 in numbers.** Two groups of one pool, nothing declared, one node each. b is of the sort the job asks for and at its maximum; a is of the other sort. 3 days: with `scale_down` a makes 3 machines (ticks 5, 2885, 5765, each leaves after 20 minutes); without it 2, and they stay (the rule stops at 3 idle). The package makes 0. With `cpu.sort` declared on a: 0. This is the last sentence of rule 3 ("the same for a no that only a node showed") as written, and it is where the author's 391 empty nodes against 67 come from, together with "one node first in each group" for what nobody knows. The author's `TestFleet_SystemJobTakesTheRoom` (1 to 2 nodes) is the same sentence: a node stands there with the system job on it, and one more is still bought to see it. My judgement: for a group that exists today and declares nothing this is a new running cost with nothing to gain, since a standing node of the same template is the best witness there is; only an image repaired under the same name gains, and the package asks for `rolling.generation` there. The limit holds (3 a day for a group), so it is medium. The cure without code is to declare; the cure in the rule is to drop that sentence.

### 10.2 What held

- **Machines without end:** none found. SRF-001 world (old node takes the work, new ones do not, the allocation fails every 2 minutes): 4 machines in all 12 rows with a service, with the package 4 to 9. 80 further fleets (seeds 2 to 6, two groups, new leaders, `scale_down`): 4 machines in each. A broken group at 0 with `scale_down`, 8 hours: 1 machine; the package made one about every 20 minutes up to tick 451.
- **X1 and X5** (wrong yes, or an old node has the key, with good work beside it; 8 new jobs of 3 in 8 hours; with and without new leaders): 8 or 9 machines for 8 good allocations, no good work waits. The package: 11.
- **X2, X3** in the build: `TestFleet_FableOtherWorkAfterATrial` green: the other work gets one node at tick 125 and the rest at tick 129, with and without a new leader.
- **Declaration changed while 3 nodes are on their way** (one key more, a wrong value, nothing; at tick 2, 6 and 11): 3 machines in all 9 rows, nothing waits.
- **Model node against a real node** (`TestFableSaidNodeAnswersAsARealOne`, 17 rows): `=`, `!=`, `version`, `semver`, `regexp`, `set_contains`, `set_contains_any`, `is_set`, `is_not_set`, a key declared as missing, an unhealthy driver whose attribute stays: the same answer. Devices with units and cores: the author's `TestDeclaredDevicesAndCores` (23 rows), green; `distinct_property` and the server's constraints were read only (`node_sim.go:196-287`).
- **The author's suites:** `./norca/autoscaler` whole, `./scheduler -run 'NodeSim|Sim'`, `./norca -run 'TestFleet_|TestNodeScaling|TestNodeGroup'` (287 s, with the rights test `TestNodeScaling_StatusSaysNothingOfNodes`): all green.
- **Rules outside the five in the code:** `forgetAfter` (1 hour), `maxTrialKinds` (100), `maxDisputed` (100), the wait while a node is on its way in or out (`node_trials.go:385`), `buyFirst` beside the nodes of other groups. All are limits or counts of machines; only `forgetAfter` is part of SRF-010 and none is in the text of the rule.

### 10.3 The changed expectations

Read as diffs: `NewLeaders` (3 to 1), `TemplateChangedWithNodesLeft` (1+3+1 to 1+1+1), `WorkOfManySizes` (5 to 1 at once, 2 to 3 later), `SystemJobChangesOften` (2 to 10, now 1), `GivenUpIsNamed` (text), `UselessNodes`, `NextDay`: the new rule, and fewer machines. `SystemJobTakesTheRoom`: SRF-011. `WhatTheNodeShowed`: SRF-012, a lost guarantee that the author names in declared.md. `NextDay` asks the next work 7 hours later; SRF-010 lies in the first hour, which no test of the author covers. `TemplateOfOldNodes` and `SmallWorlds`: only the heads were read.

### 10.4 Rights and checks (read, and the author's test)

The write refuses `unique.` keys, the six own keys, more than 64 keys, long keys and values, wrong driver values, devices without type (`nodescaling_kinds.go`). The condition names the node and the names of facts. The declared value is only in the event of the group. `status.trials` has sums, indexes, times and names of facts. Numbers of the status are read back as int or float (`asInt`), so a status that went through the codec reads the same; I did not run a snapshot and restore.

### 10.5 Not run

`-race`, the Linux-only tests, the whole `./norca` and `./scheduler` packages, lint: they wait for the container. Not repeated: the 400 seeds behind 391 against 67, the times of a look, the 5-day mode of `UselessNodes`, the real operator, a provider that makes nothing (the author's `UselessNodes` "no capacity" rows ran green in the suite), system jobs added or changed beyond the author's tests. No test binary was held back by the virus scanner. E: had 112 GB free at the end.

## 11. Review of "a node group always has a node" (`feat/node-scaling-minimum`, 261bb6f27 on 8db0a33a3)

2026-12-24. Read: NODESCALING-4.md, reports/minimum.md, the diff of `norca/norca/autoscaler` and `nodescaling_kinds.go` against 8db0a33a3, the author's standby and static tests, the operator at norca-platform 6bff60b (`repair.go`, `spec.go`). My tests: local branch `review/scale-minimum` (b1cff2a6c, worktree `srfable\f5`), the same files on the base as `review/scale-minimum-base` (6dbf8e619, `srfable\f6`). All runs in the container, 12 CPUs at the most. Logs: `srfable\f5-*.log` (new form), `srfable\f6-*.log` (base).

**Verdict: good for the package, on two conditions.** No high finding. SRF-015 has to be closed or accepted in words before a cluster that holds node groups gets this binary; SRF-016 is the rule itself and needs a yes of the user to the exact sentence, as the author's sentence of it is too narrow. Machines without end: none found. The SRF-010 world of the dropped form is green.

### 11.1 Findings

| ID | Severity | What | On 8db0a33a3 too | Test |
|---|---|---|---|---|
| SRF-015 | medium | A node group that is stored with `min = 0` can no longer be scaled, its status can no longer be written, and no other field of it can be changed: each write answers 400 "a node group has at least one node". 0 was the default until now, so that is each group that was written without `min`. The autoscaler clamps the value when it reads (`minNodes`), but its own scale write and the status write of the operator go through the rule of the kind and are refused. Nothing at the object says so, as the status is what cannot be written; only the log of the leader does. | no (all three writes pass) | `TestFable3_GroupThatExistsWithMinZero` with `NORCA_REVIEW_RED=1`: fails on f5, passes on f6 |
| SRF-016 | medium, by rule 2 | Work waits for ever when all nodes of the only group that can take it are down. One node down: the operator replaces it after 15 minutes (`repair` is on by default), so the work waits that long and the join. Two or more nodes, all down: the operator holds the repair ("half or more are down", `RepairHeld`), so no node comes and the work waits for a person, with `repair` on too. minimum.md names this only for "`repair` off". The base bought: 4 nodes for one dead node, 6 for three. The reason is said each round (`unhealthy/<group>`: "none of its nodes is ready"). | no (base buys, work runs) | `TestFleet_Fable3TheOnlyNode`, rows "fails", "leaves the state", "all three fail", with `NORCA_REVIEW_RED=1`: fail on f5, pass on f6. (The row "never joins" fails on both: no form can help there.) |
| SRF-017 | low | The limit of `RandomAddAndRemove` ("up once after it went down") is passed in more than one seed. Seeds 0 to 2999, 4 hours: 35 of 6070 groups go up 2 to 4 times after they went down (72 once). Seeds 800000 to 800399, one day: 5 of 801 groups, 3 times at the most. In each of these groups the purchases are fewer than the nodes that left the other groups of the fleet at the same time (checked from the logs: 0 exceptions), and no group of the 6871 changes its scale in the last quarter of the run. With the same headroom of 2 nodes in every group (seeds 0 to 1499): no group at all. So it is bounded as the author says, a move of work into the group with the standby and not a swing; the count of seeds in minimum.md is too small. The test should check the real bound (purchases of a group at most the nodes that left the others) and not skip a seed. | no: on the base no group of the same 6070 goes up more than once (62 once); 68 raises against 319 here, 20943 nodes removed against 18206 | `TestFleet_Fable3AddAndRemove` (logs only), `NORCA_SCHED_FABLE_FIRST`, `_SEEDS`, `_TICKS`, `_HEAD` |
| SRF-018 | low | `replicas` below `min` is taken at the write: `replicas = 0` with `min = 3` is accepted. A group with `enforce = false` (the default) is a dry run, so nobody raises it again, and the operator drains to what was written. The base refused the write. The rule cannot be kept in the kind, as a write does not see the static nodes (M1). | no (refused) | same test, last step (log line "replicas 0 with min 3") |
| SRF-019 | low, known | A group whose minimum is covered by static nodes and that has no `replicas` yet: the autoscaler wants 0 own nodes and so writes nothing, the operator reads the missing `replicas` as `min` and makes `min` own nodes. More machines than the rule asks for, no harm to work. The author names it (minimum.md, section 6). | not there (no static nodes) | read only |

SRF-015 is medium and not high only because nothing was released: it hits the clusters of the user and the lab that are upgraded in place. Ways out, for the author: the rule as a rule of change (refuse 0 only when `min` or `max` is written or changed), or the leader writes `min = 1` into stored groups once; and a test with a stored object.

### 11.2 What was taken out (point 1)

`needsBareNode`, `knownRoom`, `knownWithoutNode`, `commonNetworks` and `judgeUnknown` on the base all hang on `len(g.members) == 0`; `isCoreUnknown` is read only in `needsBareNode`. A group without a member now gets no node for work at all (`candidates`: `noReadyNode`) or one first node (`isFirst`, only static nodes there), so nothing asks these any more. A group whose members are all not ready has members, so the base did not use them there either: that case went through `degradedReason` ("only when no healthy group can take it") and that sentence is what changed: SRF-016. I found no other case that still needed them.

### 11.3 Machines and waiting (point 2), measured

- My SRF-001 rows (`FableNewMachinesDiffer`, 16 rows): 4 to 8 nodes in the 12 service rows, 30 in the 4 batch rows, as on the base; the base went to 0 and bought again in two rows (9 and 6 nodes), the new form stays at 1 (6 and 5). `FableFixed`, 80 fleets: pass, 4 to 11 nodes (base 4 to 18). `FableGroupsOnTrial`: 6 nodes in two days, one a group (base 12). `FableBrokenAtZero`: 1 node in 8 hours (base 8).
- `Fable3StoppedAndStartedAgain` (SRF-010 of the dropped form), 10 rows: green, the same scales as the base in every row.
- The only node of a group: sound 3 nodes; cordoned or drained 4 nodes at once (as the base); fails and returns after an hour: 3 nodes when it is back (base 4 at once); first node joins after 30 minutes: 3 nodes when it is there (base at once, by the size the group says); fails for good, or gone from the state, or all three fail: SRF-016.
- Standby (`Fable3StandbyStandsStill`, one day, 5 full nodes, headroom 2, windows 02:00 to 05:00 of 4, 04:00 to 07:00 of 1, 10:00 to 12:00 of 0): with `scale_down` the scale is 7, 9 in the first window, 6 when only the second holds, 7, 5, 7: each change at an edge of a window, the larger of two overlapping windows holds, no purchase between. Without `scale_down`: 9 and stays. A job that takes a standby node each second hour: one purchase a job (12 jobs, 11 to 14 raises). The base ignores `headroom_nodes` of a window (new field).
- `Fable3PackedTogether` (nodes that become a third full): ends at 5, 5 and 6 nodes with a headroom of 0, 1, 2 (base 5, 5, 5: there the headroom was free capacity, here whole nodes). Half empty nodes are still packed together.
- Broken standby, the maximum of the group and of the pool, a first node that is refused: the author's tests (`StandbyIsBroken`, `StandbyAtTheMaximum`, `StaticAndTheLimits`, `StaticFirstNodeIsRefused`) cover them; read, not run again.

### 11.4 Static nodes, rights (points 4 and 6), read

- `norca.scale_standby` counts only for a ready node of the same pool and datacenter that no provider made. A holder of `node:write` can so cover the minimum and the headroom of any group there: with `scale_down` the last own node of the group goes after the node was ready for an hour and the work has a place, and the standby is not bought. That is less than the same right can do today (drain any node). Wrong names: one event without node names, 20 names at the most.
- The hour is memory of the leader: a new leader waits a further hour, which only delays the removal. One node for several groups: when work takes it, each of the groups buys one; the author's `StaticForGroups` and `StaticOverlap` show it.
- Only static nodes and blocked work: one own node, the rest when it is ready. A burst after a quiet time so gets its nodes one join later than on the base; that is rule 5.
- Names in the status: `status.decision.work` names jobs on c9ef5864d already. `status.raisedFor` (jobs) and `status.scaleDownNodes` (nodes) are in the status since the package (8db0a33a3), not on c9ef5864d, where the first was memory of the leader. This branch adds none and takes the node and the allocation out of `ScaleDownHeld`. So against c9ef5864d the package shows node names to a reader of node groups; this branch makes that smaller, not larger.

### 11.5 The changed expectations (point 7)

New rule, with fewer machines: the groups that end at 1 and not 0, `WhatTheNodeShows`, `WorkOfManySizes`, `SystemJobChangesOften`, `NewLeaders`, `GivenUpIsNamed`, `WorstCasePurchase` 12 to 6, `NewVersionsOfStuckWork`, `TemplateChangedWithNodesLeft`, `DistinctPropertyOfTwoGroups` 3 to 4 (the minimum of the other group), the headroom tests, `ScaleDownHeld` without names. Lost guarantees: `UnhealthyGroups` "only group" 9 to nothing (SRF-016), `replicas below min` (SRF-018).


### 11.6 Not run

Not repeated, as I had no doubt of them: the author's suites (`./norca/autoscaler`, `./scheduler`, the `TestFleet_`, `TestNodeScaling`, `TestNodeGroup` sets with `-race`), the day tables, the real operator with 250 fleets, the author's static and standby tests. Not run by anybody yet: `-race` on the whole `./norca`, `client`, `command`, `api`, the lab, the whole package after 261bb6f27. Not tested by me, read only: static nodes (11.4), a new leader, the pool limit below the sum of the minimums, meta set at run time. The operator was read at 6bff60b, not run. `gofmt` of my test files: clean but for the older `node_scaling_fable_test.go`; no lint run on them.

## 12. The round after section 11 (norca 261bb6f27..6838c98bc, norca-platform 6bff60b..12ab61d)

2026-12-24. Read: the two diffs and what they touch. Run in the container, 8 CPUs at the most, about 35 minutes: my tests of section 11 with `NORCA_REVIEW_RED=1` on the new tip, and new worlds. Branches, local: `review/scale-minimum-2` (2f4e1028a on 6838c98bc, worktree `srfable\f7`), the base worlds on `review/scale-minimum-base` (efc9e02a5, `srfable\f6`). Logs `srfable\f7-*.log`, `f6-g.log`, `f6-h.log`, `f5-g.log`. The operator was read, not run.

**Verdict: not good for the package as it stands.** The four findings of section 11 that were to be closed are closed. But the node beside down nodes does not stay one (SRF-020, new in this round, in the default setting), it can be missing for ever (SRF-021), and work that a static node refuses buys a machine for each new job in one setting (SRF-022). SRF-020 is the one that holds the package; it is a small change of the rule, not of the design.

### 12.1 The findings of section 11

| ID | State | How I know |
|---|---|---|
| SRF-015 | closed | `TestFable3_GroupThatExistsWithMinZero` with RED passes: scale, status and another maximum of a stored `min = 0` are written. The rule refuses only a new 0 (`oldSelf`). Read: a stored 0 is read as 1 for `min`, `max` and the windows. |
| SRF-016 | closed for the first time the nodes are down; see SRF-020 and SRF-021 | `Fable3TheOnlyNode` with RED: "fails", "leaves the state", "all three fail" pass (1, then 2 more nodes after 4 and 6 minutes). Only the control row "never joins" fails, as on the base. |
| SRF-017 | closed | The author's test now checks the bound that I measured (no more nodes than the other groups gave up, and still in the last quarter); read. My 60 seeds give the numbers of section 11. |
| SRF-018 | no fault, as you say | - |
| SRF-019 | closed, with SRF-023 | Read: with `enforce = true` and the built-in engine the operator asks for nothing and removes nothing while `replicas` is missing, and `Provisioned` says so. |

### 12.2 New findings

| ID | Severity | What | On 8db0a33a3 too | Test |
|---|---|---|---|---|
| SRF-020 | medium, holds the package | The one node beside down nodes is followed by the rest of what the work needs as soon as it is ready, and when the old nodes come back all of them stay. After an hour with all nodes ready the record is dropped, so the next outage does it again. Three nodes with three allocations, all nodes down for 10 minutes each two hours, two days: without `scale_down` (the default) the group goes 3, 6, 9 and so on to its maximum of 40; with `scale_down` it swings between 4 and 7 and 75 machines are made. An outage needs only to be longer than `unreadyAfter`, 2 minutes: a cut between a datacenter and the servers, which is when new machines help least. The author's `ComeBack` test has outages each 10 minutes, inside the hour, so it does not see this. | no: the base buys 3 at the first outage and none at the 23 that follow (6 made; with `scale_down` back to 4) | `TestFleet_Fable5OutageEachTwoHours` (logs; f7 against f6) |
| SRF-021 | medium | The node beside down nodes can be missing for ever. Three nodes fail for good, one allocation waits, one node is added and takes it. The repair stays held (3 of 4 are down), so the group is never whole and `status.addedBeside` is never dropped. When that one node fails too, 30 minutes, 3 hours or 12 hours later, no other one comes: "nor the one that was added beside them". The same in all six rows, with and without `scale_down`. A person has to lower the scale or change the template. | no (the base buys each time) | `TestFleet_Fable5BesideFailsLater` with RED |
| SRF-022 | medium | Work that the static node refuses buys one machine for each new job, in each group the node stands by for, while the image of the own nodes is broken and the group has `scale_down`. A job with a device that comes each half hour, three groups, one day: 144 machines (129 when the jobs are stopped again), against 3 with a sound image. A broken node keeps no answer (`noteRefusals` notes only for a sound one), the group goes back to none of its own, and the next job is "unseen" again. With one job that stays: 1 machine. Before this round device work bought nothing there. For ordinary work the same world gives 48 a day on 261bb6f27 already (a trial for each new job, decision 4 of minimum.md); without a static node, new tip and base both buy none. | not there (no static nodes) | `TestFleet_Fable5StaticRefusesInGroups` with RED; controls `Fable5StaticAndBrokenImage`, `Fable6NewJobsBesideABrokenImage`, `Fable6NewJobsAndABrokenImage` |
| SRF-023 | low | A group with `enforce = true` and no `replicas` stays empty for as long as the autoscaler writes none: the autoscaler of the servers is switched off, the group is paused (`enabled = false`), or the limit of the pool is reached. Before, the operator made `min`. The message of `Provisioned` says what it waits for. | no | read only (`spec.go`, `undecided`) |

For the author, not a design: SRF-020 and SRF-021 are the same record. It should end when a node of the group has been ready for a while (not only when all are), and the nodes "once it is ready" should not come while the old nodes may be back, or go again when they are. SRF-022: keep the answer of a broken node too, for the group and its template.

### 12.3 What held

- `status.addedBeside` with new leaders, changing jobs and nodes that go and come inside the hour: one node (the author's `Bounds` and `ComeBack`, read; the record is in the status and is read back). No work waits, the group at its maximum, a restart shorter than 2 minutes, another group that can take the work: none.
- Work that a static node refuses, with a sound image: 20 kinds, a job each half hour for a day, three groups with new leaders: one node a group (3). One job that stays, device or size, broken or sound image, with and without `scale_down`: 1 or 2 nodes in a day.
- `FableNewMachinesDiffer`, `FableFixed` (80 fleets), `FableGroupsOnTrial`, `FableBrokenAtZero`, `Fable3StoppedAndStartedAgain`, `Fable3StandbyStandsStill` on the new tip: pass. `Fable3PackedTogether` ends at 5 nodes as on the base (my limit of 4 in the RED row was too tight, no finding).

### 12.4 Not run

The author's suites on the new tip, `-race`, the operator tests, the lab. SRF-022 for device work on 261bb6f27 is from reading (unverifiable work returned without a node there), not from a run. Static nodes beside nodes that are down, and a window of the schedule together with `addedBeside`: not looked at.

## 13. The round "replace, do not add" (norca 50d8dd26b, new 9de085151 and 7026de2ff; norca-platform 9c5f84b on 12ab61d)

2026-12-24. Read: the diff of the autoscaler since 6838c98bc, the operator diff 12ab61d..9c5f84b, minimum.md section 9. Run, about 45 minutes, 8 CPUs at the most: my red tests in the container on the new tip, and worlds with the real operator, natively through the author's workspace `scale\minimum\op` with my files laid over (`srfable\op8\ov.json`; nothing in the author's worktree changed). Branch, local: `review/scale-minimum-3` (worktree `srfable\f8`). Logs: `srfable\f8-a.log`, `f8-op.log`, `f8-op2.log`, `f8-9.log`, `f7-9.log`.

**Verdict: not good for the package as it stands, for one finding.** SRF-020, 021 and 022 are closed. SRF-024 is new in this round: the mark `all` stops a group that works. It is small to mend. SRF-025 is the design as the author states it and needs the user's yes. One thing I saw I could not place in the time (13.3).

### 13.1 The findings of section 12

| ID | State | How I know |
|---|---|---|
| SRF-020 | closed | `Fable5OutageEachTwoHours` on the new tip: 3 made, scale 3, with and without `scale_down`. The author's `TestNodeOperator_Outages` and `OldNodesAreCutOff` with the real operator: pass (run again by me). |
| SRF-021 | closed, but see SRF-025 | The author's `ReplacementFailsLater`, `AllAreDown`, `TheOnlyNode` with the real operator pass (run again). In the server harness my rows still fail, as it has no repair; that is right. |
| SRF-022 | closed | `Fable5StaticRefusesInGroups` with RED: 3 machines a day in all four rows (was 129 and 144). |

The rows you asked for, with the real operator (`Fable8LeavesOrNeverJoins`): the only node leaves the state: replaced, 4 made, work runs. All three leave the state: nothing is made and the work waits, `JoinFailing/TooManyFailures`: the three instances without a node count as three joins that failed. Never joins, and joins after two hours: 3 machines, then `JoinFailing`, the work waits also after new machines could join. All of that is the join rule of the operator (`join.max_failures`, until the template changes or `join.resume_generation` is raised), not of this round, and the repair acts 15 minutes after a node is down, long before the servers forget it. No finding.

### 13.2 New findings

| ID | Severity | What | Before this round | Test |
|---|---|---|---|---|
| SRF-024 | medium, holds the package | The mark `all` holds back a group that works, for ever. A static node stands by for the group; the own node of the group is ready and runs the work, and one other driver of it is detected and not healthy (the same for one device instance or one CSI plugin: `isSound`). Then `lookAtOwn` sets the mark ("its last own node was broken or did not join"), and the group gets no node for any work. After 24 hours the mark is dropped and set again in the same look, with a new date. Three days: 1 node, 4 allocations wait, where 6838c98bc buys 5 nodes and all run. Without the static node the new tip buys 5 as well. The mark was meant for a node that takes no work; it asks only whether a ready own node is sound. | no (5 nodes, nothing waits) | `TestFleet_Fable9OtherDriverIsSick` with RED: fails on f8 with the static node, passes without it and on f7 |
| SRF-025 | medium, the design as stated | One replacement that never joins keeps the group down for ever. Three nodes dead for good, the one replacement is a dud for a reason of its own, later machines would join: 4 made in two days, `RepairHeld/ReplacementFailed`, the work waits. The addition (it is kept while the hold lasts) does not change that: without it the place would stay open the same way ("no other one until fewer than half are down or the template changes"). The condition says what to do. On 6bff60b the operator repaired nothing there. | the same or worse | `TestNodeOperator_Fable8ReplacementIsADud` with RED |

For the author: SRF-024: set the mark only when no own node runs work of the group, or when what is broken is what the work asks for; and do not set it again with a new date while nothing changed. SRF-025: a further try after a long time (a day) would end "for ever"; the user decides whether one machine a day is worth it.

### 13.3 The other questions

- **A replacement that is kept, when the hold is over.** `Fable8ReplacementDoesNotJoin`, 10 rows: the replacement does not reach the servers for an hour, then new machines join, or the old nodes are back, or `replicas` is raised, or the template changes, or there is a new leader. In all rows the work runs and the scale is the one that was set (6, 4, 7, 6, 6 machines made). The kept machine joins or is deleted after `join.deadline`; none stays beside the scale.
- **Down nodes counted as coming** (`isReplacing`): only while the reason is `TooManyDown`, that is while a replacement is asked for or joining. With `ReplacementFailed` or `NotReplaced` the work buys as before. I found no state in which `TooManyDown` stays without a replacement on its way but a request to the provider that is never answered, and a purchase would wait for the same provider.
- **Crash of the operator**, read: `status.repair` written and nothing deleted: the next look finds no newer instance and none missing and drops the record (`replacementOf`, "the instance was not deleted"). Deleted and not yet created: one is missing and the last request is the recorded one, so it counts as coming and is asked for. The author's `TestRepair_LostWrites` covers lost writes; not run by me.
- **A new leader:** the autoscaler keeps nothing of the repair in its memory; the mark `all` is in the status. Row above: no change.
- **Deletion of the group during the hold:** not run. Read: `awaited` guards only the deletion for the join deadline, not the path of a deletion.
- **The mark `all` and work it never saw:** it holds all work of the group, also new jobs, until a sound own node is ready, the template changes, or 24 hours. A group that went back to no own node waits the 24 hours and then gets one node: one machine a day. Longer than 24 hours only as in SRF-024.
- **Seen, not placed** (`Fable8HalfAreDown`): two of four nodes down, six allocations. When new machines join: scale 4 to 8 at once and it stays 8, also with `scale_down`, 10 made. When new machines do not join for three hours: the scale goes 8, 12, 16, 20 (the maximum), 22 made. The purchases are beside ready nodes and nothing of this round is in their path by reading, but I did not run it on the base or on 12ab61d, and in my hook the down nodes were due for repair at once (down since 0). For the author to check before the package closes.

### 13.4 Not run

The author's suites and `-race` on the new tips, the operator's own tests, the lab, the 250 random fleets. Deletion of a group and a change of `replicas` downwards during the hold. The base with the real operator.

## 14. Closing look (norca 50d8dd26b..f9bfcbe5c, norca-platform 9c5f84b..44f1ce3)

2026-12-24. Read: the two diffs, minimum.md section 10. Run, 3 CPUs at the most, about 40 minutes: my tests in the container on the new tip, and worlds with the real operator through the author's workspace with my files laid over (`srfable\op8\ov9.json`; nothing of the author changed). Branch, local: `review/scale-minimum-4` (worktree `srfable\f9`). Logs: `srfable\f9-a.log`, `f9-op.log`, `f9-op2.log`.

**Verdict: good for the package.** SRF-024 and SRF-025 are closed, the growth I saw in section 13.3 is gone, and I found nothing new that holds it. One older rule of the operator shows in my worlds and belongs into the docs (14.3). As no finding holds the package, the question of the state without the held repair does not arise; I would not go back to it: there three dead nodes waited for a person in every case.

### 14.1 SRF-024 and the broken image

- `Fable9OtherDriverIsSick` with RED passes: with the static node the group buys 5 nodes in three days as without it, nothing waits. The mark is not set once a node of the template has taken work (`hasWorked`).
- A broken image stays bounded, also with new templates (`Fable11BrokenImageAndTemplates`: static node, `scale_down`, a new job each half hour for three days, ordinary work and work for a device): no change of template 3 machines (one a day), a new template each 12 hours 6, each 6 hours 12: one machine for a template or a day, whatever the number of jobs.
- `Fable5StaticRefusesInGroups`: 3 a day in all rows; `Fable5OutageEachTwoHours`: 3 made, scale 3; `Fable6`: 1.

### 14.2 SRF-025, `repair.retry_after`

`Fable10RetryAfter`: three nodes dead for good, no replacement joins for two days, then machines join; with and without `scale_down`.

| `retry_after` | machines made in the two days | without a node at one time | after machines join again |
|---|---|---|---|
| left out (1h) | 41 | 1 at the most | work runs, scale 3 |
| 10m | 116 | 1 at the most | work runs, scale 3 |
| 1h | 41 | 1 at the most | work runs, scale 3 |
| 24h | 5 | 1 at the most | work runs, scale 3 |

The time counts from when the replacement is seen as failed, so a try comes each `retry_after` plus the join deadline (10m gives one in 25 minutes). `Fable8ReplacementIsADud` with RED passes: 7 made in two days, work runs. `Fable8ReplacementDoesNotJoin`, 10 rows: as in section 13, nothing waits. The write refuses values outside 10m to 24h (read, and the author's test). A user who sets 10m buys about 58 machines a day while nothing joins; that is the setting, and the docs should give the number.

### 14.3 Half the nodes down, slow nodes

- The author's `HalfAreDown` and my `Fable8HalfAreDown`: the scale goes 4 to 6, or to 8 with two more allocations, and stays; it no longer goes 12, 16, 20. Nothing waits at the end. With new machines cut off for three hours 14 and 16 machines are made (replacements and those deleted for their join); my limit of 14 in the RED row was a guess, no finding.
- Can work wait for ever by the new rule (`nodesAreSlow`)? Not that I found. It holds only work that has a record in the group, and only while `status.nodes` has a slow node. A slow node joins, or is deleted at `join.deadline`; the one that is kept longer is the replacement during a hold, and that ends with `retry_after` or with a node that joined for the work. New work has no record and may buy, by the code; my row shows it only for the job that came with the first work (scale 4 to 7), as the later ones came after `JoinFailing` (below). Other work that takes the nodes: they have joined then, so nothing is slow.
- **What does stop the work in these worlds is the older rule `join.max_failures`:** in `Fable10SlowNodes` new machines do not join for three hours and then could. After three or four machines the group has `JoinFailing/TooManyFailures`, no instance is asked for until the template changes or `join.resume_generation` is raised, and the work waits for the rest of the day, with and without `scale_down`. The same in `Fable8LeavesOrNeverJoins` ("joins after two hours", "all three leave the state"). This is in the operator at 6bff60b as well (read, not run there) and the condition says what to do. With nodes that are down the new repair goes on in spite of it (`retry_after`), so a group with dead nodes comes back by itself and a group that only grows does not. For the docs, and for the user to know; not a finding of this branch.
- Not followed: in the half-down worlds with `scale_down` the group stays at 6 nodes for 4 allocations, and at 8 for 6, for the 9 hours of the run. I did not look why, and it costs nodes, not work.

### 14.4 Not run

The author's suites, `-race`, the operator's own tests, the lab, the base with the real operator. A crash of the operator around the deletion of a failed replacement (`retryRepair` writes the status first, as before; read only). `rolling.generation` as a start of a try.
