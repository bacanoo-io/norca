<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR3 Feasibility and preemption

- **Stage:** SR3 of [scheduler-review-plan.md](../scheduler-review-plan.md); blocks B18, S3
- **Commit reviewed:** dfc9ceb3d. Branch of the tests: `review/sr3-feasibility`, one commit, tests only
- **Reviewer:** Claude Opus 5.6, 2026-12-23, one session
- `S/` is `scheduler/`, `T/` is `norca/structs/`, `N/` is `norca/`

Read whole: `S/feasible.go`, `context.go`, `network_policy.go`, `csi_snmw.go`, `preemption.go`, `device.go`, `device_group.go`, `device_mixed.go`, `N/csi_capacity.go`, `T/node_class.go`. Read in part: `BinPackIterator` in `S/rank.go`, `S/stack.go`, `evaluateNodePlan`, `CSIVolumesByNodeID`, the claims of `T/csi.go`, the client's fingerprints of drivers, networks, CNI and CSI plugins.

## 1. Tooling

| Command (container, 4 CPUs) | Result |
| --- | --- |
| all tests of `./scheduler/` with the new ones, in 4 parts | pass, 732 of 732 ended |
| the new tests with `NORCA_REVIEW_RED=1` | each finding SR3-001 to SR3-017 has a test that fails; the ordinary tests pass |
| `golangci-lint --new-from-rev=dfc9ceb3d ./scheduler/` | 0 issues |

Tests: `S/feasible_review_test.go`, `S/preemption_review_test.go`. Not run: race detector, the simulation, `./norca`, fuzzing, coverage.

## 2. Answers

1. **Class cache.** Constraints, meta, node class, datacenter, devices (number and health) and host volumes are right: the answer with the cache is that without it (60 seeds of 12 nodes each). Two checks in the cached part depend on more than the class: the health of a driver (SR3-001) and the networks of the node (SR3-002). Both the yes and the no are wrong for other nodes. Another group or job version no longer shares results (leads 24, 45 fixed).
2. **Operators.** All documented operators do what the documentation says, also for missing attributes (47 rows). Not in the documentation: an integer is compared with a float as numbers ("lexically otherwise" says something else), and `!=` between device attributes of types that cannot be compared is false. `${node.region}`: SR3-014.
3. **Devices.** On an empty node the check says yes exactly when a full search finds a way, and the assignment then finds one: 3000 random groups of 1-3 requests, generic, specific, `mixed_models`, model constraints, broken instances. Requests with overlapping sets of IDs are outside it; the code says that a way can be missed there. An operator on `${device.ids}` that is not symmetric: SR3-013.
4. **Volumes.** No. Those of the group and the plan are not counted, `per_alloc` ones never (SR3-011); one that is there counts again, and so do those of stopped and ended allocations (SR3-012).
5. **Preemption.**
   - *Sufficient:* yes. In 300 random nodes the applier's fit check with devices took every offer, and no offer came only when the node has no room without all that may go. This holds for CPU, memory, disk and GPUs of one model. For ports, IDs and broken devices a possible preemption can be missed (SR3-005, 008, 010), and for cores always (SR3-017); no wrong plan results.
   - *Minimal:* no. SR3-003, 004, 016.
   - *Stable:* yes, the same victims for each order of the allocations.
   - *Too close priority:* never taken. Checked at 79, 80, 81 against 90 for the group, the network and the devices, and on the random nodes.
6. **Score after preemption:** without the victims (lead 19 is fixed; `TestBinPackIterator_ScoreAfterPreemption` was there).

## 3. Formulas

| Formula | Place | Intended | Documented | Test |
| --- | --- | --- | --- | --- |
| candidates: job priority - allocation priority >= 10 | `filterAndGroupPreemptibleAllocs`, `PreemptForNetwork` | yes | yes | `TestPreemption_PriorityDelta` |
| distance sqrt(sum(((ask - used) / ask)^2)) | `basicResourceDistance` | yes | "how closely they fit" | `TestPreemption_Distance` |
| penalty 50 * (n + 1 - max_parallel) from n >= max_parallel | `scoreForTaskGroup` | yes, but n: SR3-006 | none | `TestPreemption_Distance` |
| network distance abs((needed - used) / needed) | `networkResourceDistance` | yes | none | `TestPreemptForNetwork_Holders` (one case) |
| lowest priority first, then the closest, then the newest | `PreemptForTaskGroup` | yes | yes, with an example | `TestPreemption_DocumentedExample` |
| second pass: farthest first until the ask is met | `filterSuperset` | **no**, SR3-003 | none | `TestPreemption_Minimal` (red) |
| CSI: refused when claimed volumes >= MaxVolumes | `CSIVolumeChecker` | **no**, SR3-011, 012 | none | `TestCSIVolumeChecker_MaxVolumes` |
| distinct_property: use below the limit | `propertyset.go` | reviewed by SR2 | yes | existing tests |
| GetCapacity: refuse below `capacity_min` | `N/csi_capacity.go` | yes | not compared | only read |

## 4. Invariants

| Invariant | Holds | Test |
| --- | --- | --- |
| feasible set does not depend on the node order | yes for constraints and devices; no with SR3-001, 002 | `TestFeasibility_NodeOrder` |
| with the class cache as without | no, SR3-001, 002 | `TestFeasibility_ClassCache` |
| the applier accepts the node without the victims | yes | `TestPreemption_Properties` |
| victims at least 10 lower | yes | `TestPreemption_Properties`, `_PriorityDelta` |
| without any one victim it does not fit | **no**: 77 of 221 random preemptions with 2 or more victims | `TestPreemption_MinimalRandom` (red) |

## 5. Leads

| Lead | Result |
| --- | --- |
| 7 | rejected, fixed by fb13bced6; `TestDevices_FeasibleIsAssignable` |
| 8 | confirmed for the count: SR3-011, 012. The nil `NodeInfo` is rejected: a node plugin always reports it, also when its first fingerprint fails, and then it is not healthy. Only read |
| 19 | rejected, fixed by f2d742868 |
| 20 | confirmed, SR3-010. The node is refused, no wrong plan |
| 21 | rejected, fixed by d4985124f; `TestPreemption_Properties` |
| 22 | confirmed, SR3-006 |
| 23 | rejected, fixed (`slices.Clip` in `answersFor`) |
| 24, 45 | rejected, fixed: results are kept per version of the job |
| 34 | rejected for preemption: with 0 MBits the distance is NaN, but then only holders of ports are in the list, the sort leaves them in order and all are kept. `count = 0` and affinity weights belong to SR2 |
| 35 | rejected: stored allocations have their job, and those of the plan without one are of the placing job, which are left out first. Only read |

## 6. Findings

1 high, 11 medium, 5 low. All open. The place is in `S/` unless named.

### SR3-001 [high] One node with an unhealthy driver decides for its whole class

- Where: `stack.go` (`taskGroupDrivers` among the cached checks), `DriverChecker`
- What: the class holds the attribute `driver.docker`, not the health. The client keeps the attribute while the driver is detected but not healthy (the docker daemon does not answer). If that node is looked at first, all nodes of the class are refused. If a healthy one is first, the node with the broken driver is accepted.
- Effect: a job is not placed although nodes are free, or it is placed where it cannot start. The blocked evaluation has the class as ineligible, and `N/blocked_evals.go` skips it for this class: when docker is back, nothing wakes the job.
- Likely: one broken docker daemon in a uniform cluster; the same way as SR0-018.
- Test: `TestFeasibility_ClassCache/health_of_a_driver` (seed 0: refused alone, accepted with the cache), `TestFeasibility_BlockedByDriver` (class ineligible after one evaluation). That the wake-up is skipped was read, not run
- Fix: cache only whether the driver is detected; check the health per node, beside the devices and volumes (`tgAvailable`).

### SR3-002 [medium] Host networks and CNI networks are cached for the class

- Where: `stack.go`, `NetworkChecker`; `T/node_class.go`
- What: the class has no networks of the node. Two otherwise equal nodes, one with `host_network "public"` or with `cni/mesh`: the first one decides for both. A `host_network` name from `${meta.unique...}` is cached too (read).
- Effect: as SR3-001. A wrong yes for a host network is caught by the ranker ("network"), one for CNI is not: the allocation fails on its client (read). `bridge` differs in an attribute, so it is not affected.
- Test: `TestFeasibility_ClassCache/host_networks`, `/CNI_networks`
- Fix: check the network per node, outside the cached part.

### SR3-003 [medium] Work is stopped that could stay

- Where: `preemption.go`, `filterSuperset`
- What: the second pass sorts the victims by distance, the farthest first, and takes them until the ask is met. A small one comes first and is never dropped. 1000 MHz are asked for, 0 are free: 300 MHz of priority 10 and 1000 of priority 20 both go, 1000 alone is enough.
- Likely: 77 of 221 random preemptions with 2 or more victims on full nodes. Preemption is on by default for system jobs. A candidate for "high".
- Test: `TestPreemption_Minimal`, `_MinimalRandom`
- Fix: go through the chosen ones from the highest priority down and drop each one without which the ask still fits.

### SR3-004 [medium] Free devices are forgotten when victims are dropped

- Where: `preemption.go`, `selectBestAllocs`
- What: the first loop counts the free instances, the filter does not. 4 GPUs, 1 free, 3 asked for: the allocations with 1 and with 2 both go, the one with 2 is enough.
- Test: `TestPreemptForDevice_Minimal`
- Fix: hand over the count that is still missing (asked - free).

### SR3-005 [medium] Devices that the request cannot use count as won

- Where: `preemption.go`, `PreemptForDevice`
- What: each instance of a victim counts, also a broken one or one that a constraint on `${device.ids}` leaves out. The free ones count the same way. The newer allocation holds the broken GPU, the older the good one: the newer is chosen, no device is won, the node is refused although the older would do.
- Test: `TestPreemptForDevice_UsableInstances`
- Fix: count only healthy instances that match the request.

### SR3-007 [medium] A running allocation goes although a stopping one gives the room

- Where: `preemption.go`, `SetCandidates`
- What: an allocation that the servers stopped is a candidate until its client reports the end, but no better one than a running one. Equal in all else, the newest goes. Its job is stopped for room that comes in any case.
- Likely: until the end of `kill_timeout` of a stop; a rolling update or a drain beside a system job.
- Test: `TestPreemption_StoppingFirst`
- Fix: take those that are stopping first, whatever their distance. Only those of a low enough priority, as now.

### SR3-008 [medium] The holder of the port on another host network is chosen

- Where: `preemption.go`, `PreemptForNetwork`, `usedPortToAlloc`
- What: the map has the port number only. One allocation has 80 on `public`, another 80 on `default`; 80 on `default` is asked for. The older of the two is chosen, whichever it is. When it is the wrong one, the port stays taken and the node is refused. When another port is asked for too, the wrong one could also go beside the right ones (read).
- Test: `TestPreemptForNetwork_Holders/the_port_on_another_host_network`
- Fix: `hostPort` as the key, as for the ports that cannot be freed.

### SR3-011 [medium] A node gets more CSI volumes than its plugin allows

- Where: `CSIVolumeChecker.isFeasible`, `N/state/state_store.go`, `CSIVolumesByNodeID`
- What: each volume of the group is compared with the same count, and the plan is not looked at. With a limit of 1, a group with two volumes is placed, and so are two allocations in one plan. The lookup takes the source of a `per_alloc` volume without its index, finds nothing, and adds nil; the loop ends at the nil, so volumes behind it are not counted either, in map order (the nil: read).
- Effect: the volume cannot be attached and the allocation fails on its client (read).
- Test: `TestCSIVolumeChecker_MaxVolumes`, three cases
- Fix: one set of volumes: of the proposed allocations of the node with the index of `per_alloc` ones, and of the group; refuse when it is larger than the limit.

### SR3-012 [medium] A node with room for a CSI volume is refused

- Where: as SR3-011
- What: at the limit, a second allocation with a volume that is already there is refused. So is one whose place the plan frees: an update of a job on a node at its limit cannot replace the allocation there. An allocation that ended on its client but was not stopped by the servers (each finished batch allocation) counts until it is collected.
- Test: `TestCSIVolumeChecker_MaxVolumes`, three cases
- Fix: that of SR3-011 covers it.

### SR3-015 [medium] A reader is placed on a volume that takes no more claims

- Where: `CSIVolumeChecker.isFeasible`, the branch for `read_only`
- What: a writer is checked with `HasFreeWriteClaims`, a reader only with `ReadSchedulable`. A `single-node-reader-only` or `single-node-writer` volume with one claim refuses the claim of the next reader: "max claims". Its allocation is placed, fails, and is rescheduled. The checker's own message says "or has exhausted its available reader claims".
- Test: `TestCSIVolumeChecker_ReadClaims`: placed, and the claim is refused
- Fix: `HasFreeReadClaims`, with the exception for claims of the own job that writers have.

### SR3-016 [medium] The victims of the steps are not compared

- Where: `S/rank.go`, `BinPackIterator.Next`
- What: ports, devices and CPU choose one after the other. 2 GPUs in use, 1 GPU and 2000 MHz asked for: the newer allocation (100 MHz) goes for the GPU, then the older (3000 MHz, 1 GPU) for the CPU. The older alone is enough.
- Test: `TestPreemption_MinimalOverSteps`
- Fix: at the end, try for each victim of an earlier step whether the group fits without it. The ports and devices have to be offered again then.

### SR3-017 [medium] Nothing is preempted for `cores`

- Where: `S/rank.go`, "TODO preemption"
- What: a job of priority 10 has all cores; a job of priority 90 that asks for one is refused, "cores". The documentation of preemption names no exception.
- Test: `TestPreemption_Cores`
- Fix: choose victims by the cores as for devices. The least: say it in the documentation.

### Low

| ID | Where | What | Test | Fix |
| --- | --- | --- | --- | --- |
| SR3-006 | `getNumPreemptions` | The penalty counts what the plan preempted before, not the victims of the same pass. Two of a group with `migrate.max_parallel = 1` go, although one of another group costs the same | `TestPreemption_MaxParallelInOnePass` | count the chosen ones too |
| SR3-009 | `PreemptForNetwork` | An allocation with two of the static ports is a victim twice: twice in the plan, and its priority counts twice in the score (read) | `_Holders/two_ports_of_one_allocation` | add it once |
| SR3-010 | `PreemptForNetwork` | Possible preemptions are missed: (a) a static port in the dynamic range that another one got as a dynamic port; (b) the holder has the port by the deprecated network of a task, and another allocation has a group network; (c) lead 20: the second pass looks at the bandwidth only and drops the holder of the port | `_Holders/a_dynamic_port`, `/the_holder_has_it_by_its_task`, `TestPreemptForNetwork_KeepsTheHolder` | look for holders in all networks first, and keep them in the second pass |
| SR3-013 | `deviceIDMatchesConstraint` | It swaps the sides: the ID is taken as the pattern. `regexp` on `${device.ids}` passes the check of the model and then finds no instance | `TestDevices_ConstraintOnIDs/regexp` | ID on the left for `regexp`, or refuse the operator in the validation |
| SR3-014 | documentation, `runtime/interpolation.md` | `${node.region}` is listed for constraints; the validation refuses it, and the scheduler does not know it | `TestConstraint_NodeRegion` | correct the documentation; the test then goes |

### Notes

- The distance compares with the whole ask, not with what is missing. With 1900 of 2000 MHz free, an allocation of 2000 goes rather than one of 100 of the same priority. The set is minimal and the documentation fits it ("the job's required capacity"), so no finding. Read only.
- `selectBestAllocs` adds each priority once: ten victims of priority 10 cost less than one of 20. The comment says it is meant.

## 7. Documentation

| Page | Documentation | Code |
| --- | --- | --- |
| `concepts/scheduling/preemption.md` | the delta of 10, the lowest priority first, the example, the newest among equals | the same |
| the same | nothing about `cores` | SR3-017 |
| `job-specification/constraint.md` | integers and floats, "lexically otherwise" | an integer and a float are compared as numbers |
| `runtime/interpolation.md` | `${node.region}` in constraints | SR3-014 |
| `job-specification/device.md` | requests are matched together | the same |

## 8. Contracts

Later stages may rely on:

1. A victim has a priority at least 10 lower and is not of the placing job.
2. What the ranker offers after a preemption passes the fit check of the applier (CPU, memory, disk, GPUs of one model).
3. The victims depend on the state only.
4. The device check and the assignment agree on an empty node, without constraints on IDs.

They must not rely on: a class answer for drivers and networks (SR3-001, 002; SR7 and SR9 read `ClassEligibility`), a smallest set of victims, a different ID for each victim (SR3-009), the count of CSI volumes.

## 9. Not checked

- The race detector, the simulation with preemption, `./norca` tests, fuzzing.
- The client side of SR3-001, 002, 011: that the allocation fails there is read, not run.
- Random preemptions with ports, several device models, cores or `colocate`; preemption in the service scheduler through a whole evaluation.
- `N/csi_capacity.go` and `network_policy.go`: read only, nothing found. The rules of `distinct_property` and `colocate`: SR2.
