<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# SR1 Resource arithmetic

- **Stage:** SR1 of [scheduler-review-plan.md](../scheduler-review-plan.md); blocks B07 (structs) and, for some findings, B18, B21, C1
- **Commit reviewed:** 3c5614d77; line numbers are of it. Branch of the tests: `review/sr1-resources`
- **Reviewer:** Claude Opus 5.6, 2026-12-22, one session
- `T/` is `norca/structs/`, `S/` is `scheduler/`, as in the plan

Read whole: `T/funcs.go` 142-275 and 517-596, `T/network.go`, `T/devices.go`, `T/bitmap.go`, `T/alloc.go`, the resource types in `T/structs.go` 2590-4600. Read in part: `BinPackIterator` in `S/rank.go`, `S/preemption.go` 60-460 and 720-829, the evaluation of a node plan in `N/plan_apply.go`, the lifecycle coordinator, the CPU and network fingerprints and the client metrics.

## 1. Tooling baseline

| Command (in `norca/`, 2 CPUs) | Result |
| --- | --- |
| `go test` of the existing tests of these files, together with the new ones | pass |
| `go vet` and all tests of `norca/structs`, `scheduler` and `client/config` | pass (17 s, 159 s, below 1 s) |
| the same new tests with `NORCA_REVIEW_RED=1` | 17 tests fail, one for each finding |
| each of the three fuzz targets for 60 s, 2 workers | pass: `FuzzParsePortRanges` 153,543 runs, `FuzzAllocsFit` 219,805, `FuzzScoreFit` 210,470 |

Not run here: the race detector, coverage, `golangci-lint` (baseline of SR0).

## 2. Answers

### 2.1 Every dimension against every function

"yes" = handled, "-" = not handled.

| Dimension | `Comparable` | `Add` | `Subtract` | `Max` | `Superset` | `AllocsFit` | Score | Reported |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| CPU (MHz) | yes | yes | yes | larger | yes | yes | yes | client, sampler, rebalancer |
| Cores | union | union | difference | union | **skipped when the node side is empty** (SR1-010) | yes, and twice in two allocations | - | - |
| Memory | yes | yes | yes | larger | yes | yes | yes | as CPU |
| Max memory | yes | yes, memory when 0 | yes, memory when 0 | larger | - | - | - | only in quotas |
| Disk | yes | yes | yes | shared, no lifecycle | yes | yes | - | client, sampler |
| Ports | group networks into `Flattened.Networks`, not `Shared.Ports` | appended | - | appended | - | `NetworkIndex`, with a gap (SR1-002) | - | - |
| Bandwidth | with the networks | yes | - | **added, not the larger** | - | **never** (`Overcommitted` returns false) | - | client |
| Devices | yes | appended | - | appended | - | only with `checkDevices` | - | - |

- Max memory is not compared on purpose: `memory` places, `memory_max` is a limit. The documentation says so.
- Bandwidth is compared in one place only: the ranker, for the deprecated network of a task (`T/network.go:623`). The plan applier does not repeat it, and a group network ignores `mbits`.
- `Subtract` leaves networks and devices alone; for `Flattened` its comment says so. `Shared.Networks` are subtracted by pointer, so a copy is not found.

### 2.2 Nothing left, or more reserved than there is

| Function | `node - reserved = 0` | `reserved > node` |
| --- | --- | --- |
| `Superset`, `AllocsFit` | refuses every ask above 0 | negative room, signed: refuses everything, also an empty node |
| `computeFreePercentage`, usage 0 | `0/0` = NaN (SR1-012) | free part 1: as an empty node |
| the same, usage above 0 | minus infinity, `10^-inf` = 0: binpack 18, spread 0 | free part above 1: binpack falls to 0, spread is cut at 18, **the best score** |
| rebalancer, sampler | 0 | negative capacity |

No unsigned value is used, so nothing wraps here. The scores of the last column are never asked for: the ranker scores after `AllocsFit`, or after a preemption that needs the same room.

### 2.3 Cores and MHz

A core ask counts once in MHz (`cores * MHz per core`, `S/rank.go:525`) and once as a set. Three places do not fit together: SR1-005, SR1-006 and SR1-007.

### 2.4 Ports

| Entry point | Accepts |
| --- | --- |
| `ParsePortRanges` (agent, `SetNode`) | 1-65535 |
| `min_dynamic_port`, `max_dynamic_port` in the agent | 0-65535, minimum not above maximum; 0 is the default |
| `SetNode`, dynamic range of a node | minimum up to 65535, maximum up to 65536 (harmless); **minimum above maximum passes** (SR1-016) |
| old `node.Reserved` ports, `AddReserved`, `AddReservedPorts`, `reservedPortMapping`, `AssignTaskNetwork` | 0-65535 |
| job validation of a static port | up to 65535, **negative ones too** (SR1-014) |

The two searches do not cover the same range (SR1-013); together they do. No port leaks between two addresses or through the pool in the way the callers use the index; the index itself allows it (SR1-015).

### 2.5 Lifecycle

The client runs three phases: prestart tasks with the sidecars; sidecars, main and poststart tasks; poststop tasks when **all** others, sidecars included, are dead. The formula is never less than the largest phase. It is more in one case: when the poststop tasks are the largest, the sidecars are counted beside them. Safe, so a note and no finding.

## 3. Checked formulas

"Doc" says whether the documentation agrees; "none" = it does not mention it.

| Formula | Place | Intended | Doc | Test |
| --- | --- | --- | --- | --- |
| usage = sidecars + max(prestart, main + poststart, poststop) | `T/structs.go:4131` | yes | yes (`upgrades.md`, `quotas.md`) | `TestAllocatedResources_Comparable_Table`, `_CoversTheClient` |
| cores = union of all phases | `T/structs.go:4417` | yes, MHz do not follow: SR1-006 | yes | existing `_Lifecycles`; `TestAllocsFit_CoresOfTwoPhases` (red) |
| max memory falls back to memory | `T/structs.go:4438` | yes | yes | both `Comparable` tests, `_AddSubtract` |
| `Add` then `Subtract` gives the start | `T/structs.go:4547` | yes, for CPU, cores, memory, disk | none | `TestComparableResources_AddSubtract` |
| `Superset` | `T/structs.go:4576` | yes, but SR1-010 | none | `TestComparableResources_SupersetBothWays`, `TestAllocsFit_Limits` |
| `AllocsFit`: sum <= node - reserved; core, port, device once | `T/funcs.go:142` | yes, but SR1-002, 003, 010, 011 | in part | `TestAllocsFit_Limits`, `_Properties`, `FuzzAllocsFit` |
| free = 1 - used / (node - reserved) | `T/funcs.go:214` | yes, but SR1-012 | none | `TestScoreFit_Table` |
| binpack 20 - (10^f + 10^g), in [0, 18] | `T/funcs.go:238` | yes | only "how full" | `TestScoreFit_Table`, `_Properties`, `FuzzScoreFit` |
| spread 10^f + 10^g - 2, in [0, 18] | `T/funcs.go:265` | yes | none | the same |
| MHz per core = MHz / cores, rounded down | `T/structs.go:3733` | yes, but SR1-009 | yes (`quotas.md`) | `TestNodeCpuResources_SharesPerCore` |
| list of ports and ranges, ends included | `T/funcs.go:523` | yes | yes | `TestParsePortRanges_Table`, `FuzzParsePortRanges` |
| dynamic port from the range, both ends included | `T/network.go:698,743` | yes | yes | `TestNetworkIndex_AssignPorts_UsesTheWholeRange`, `_Properties` |
| device used once; unknown ones ignored | `T/devices.go:64` | ignored only for running ones: SR1-011 | none | `TestAllocsFit_Limits`, `_UnusableDevice` (red) |
| ranker offers => fit check accepts | `S/rank.go:543` | yes | none | `TestBinPackIterator_AcceptedByFit` (CPU, one node); the rest waits for the harness |

**Not checked:** bandwidth (deprecated, only read); the `mbits` part of preemption (SR3); the pre-0.9 forms of nodes and allocations (only read).

## 4. Leads

| Lead | Result |
| --- | --- |
| 1 (port 65536) | fixed. The fix covers every entry point found: both agent settings, the reserved ports of the agent and of each host network, `SetNode` for both, the old form and the dynamic range, and all four functions that take a port. The two callers that ignore the error of `SetNode` (`S/rank.go:355,425`) run after a call that succeeded on the same node |
| 31 (0/0) | confirmed in the function, SR1-012, low: not reachable through the ranker |
| 32 (`Superset` without cores) | confirmed, SR1-010 |
| 33 (last port) | confirmed, SR1-013, low: the precise search covers it |

## 5. Findings

Red tests are skipped with the ID; `NORCA_REVIEW_RED=1` runs them. Evidence below is their output.

### SR1-001 [high] Ranking with preemption changes the node in the state store

- Where: `T/structs.go:4565` (`ComparableResources.Copy`), 3507 (`NodeResources.Comparable`); used at `S/preemption.go:219,240,769` and in `filterSuperset`. Blocks B07, B18
- Kind: code defect (shared memory)
- Scenario: `Comparable` puts the network list of the node into the result, `Copy` copies only the outer struct, and `Add` adds the networks of each candidate to the entry with the same device name. That entry is the node's own object in the state store. The group network of an allocation has no device name, and neither has the `bridge` entry that every client with the bridge module reports. So each time the ranker looks for victims on such a node, `MBits` and the port list of the node grow, also when the plan is dropped. Preemption is on by default for system jobs.
- Effect: the node differs from server to server, goes into snapshots and API answers, and its port list grows until the client registers again; workers write to memory that others read. With a task network the entry is that of `eth0`, and the node then seems to have more bandwidth. CPU, memory, disk and group ports are not affected.
- Severity: "a state that differs between servers" is critical in the block plan. Rated high, because the changed fields decide almost nothing. The maintainer may raise it.
- Evidence: `TestPreemption_NodeUnchanged`: after 3 rankings the entry has `MBits: 60` and the same port 6 times, from one allocation with 10 and one port
- Proposed fix: `Copy` copies deeply, and `Comparable` of a node leaves the networks out or copies them.
- Links: lead for SR3 and SR10 (the placement simulation uses the same ranker)
- State: open

### SR1-002 [medium] Task ports are not counted when the group has ports

- Where: `T/network.go:358` (`AddAllocs`). Block B07
- Kind: logic defect
- Scenario: a group with a `network` block with ports and a task with the deprecated `resources.network`. The validation accepts both. The index reads `Shared.Ports` and then skips the tasks, so the next allocation can get the same port of the same address, and the plan applier accepts it. The task fails to bind.
- Evidence: `TestAllocsFit_GroupAndTaskPorts`: two allocations with port 9000 of one address fit
- Proposed fix: count the task networks in both cases.
- State: open

### SR1-003 [medium] The sum of huge asks overflows and counts as 0

- Where: `T/structs.go:4244,4398` (`Add`); no upper bound in `Resources.Validate`. Block B07
- Kind: numeric overflow
- Scenario: a group with two tasks of `cpu = 4611686018427387904` (2^62). The sum of the main tasks wraps to -2^63, `Max` keeps 0. The job passes the validation, fits every node with 0 MHz and gets the best spread score. The code for memory is the same (not tested). In a cluster of several tenants a user can overbook a node on purpose.
- Evidence: `TestAllocsFit_SumOverflow`: "fits with a CPU sum of 0; validation of the task says: nil"; `Job.Validate` of such a job returned nil in a scratch test
- Proposed fix: an upper bound for `cpu`, `memory`, `memory_max`, `cores` and the disk in the validation.
- Links: SR4 (the quota adds the same way), SR9
- State: open

### SR1-004 [medium] One offer can hold the same port of one address twice

- Where: `T/network.go:514` (`AssignPorts`), 585 (`reservedPortMapping`); `S/rank.go:367` ignores the collision. Block B07
- Kind: logic defect
- Scenario: a `host_network "public"` on the default interface gives its address two names, `default` and `public`. A group asks for static 8080 on both. The validation compares names only (nor can it see two templates with the same value). The ranker offers the port twice, the plan applier refuses the plan every time, and the evaluation ends blocked with a plan conflict instead of a clear reason.
- Evidence: `TestNetworkIndex_AssignPorts_OneAddressTwoNetworks`: offer `[{a 8080 0 10.0.0.1} {b 8080 0 10.0.0.1}]`; the refusals of the applier and the blocked evaluation are reasoned from `TestAllocsFit_Limits/port_twice`
- Proposed fix: `reservedPortMapping` skips an address on which the offer has the port already.
- State: open

### SR1-005 [medium] The ranker offers a core that is reserved for the host

- Where: `S/rank.go:499`; `client/fingerprint/cpu.go:116`. Blocks B18, C1
- Kind: two calculations that disagree
- Scenario: a client with `reservable_cores = "0-3"` and `reserved { cores = "0" }`. The fingerprint subtracts the reserved cores only when it finds the cores itself. The ranker takes the lowest free core of the node, 0, without subtracting; `AllocsFit` subtracts and refuses. The core stays free, so it is offered again each time: the node never takes a task with `cores`.
- Evidence: `TestBinPackIterator_ReservedCoreOfNode`: "3 free cores, and no place for a task with one"
- Proposed fix: the ranker subtracts the reserved cores.
- State: open

### SR1-006 [medium] Cores of two phases are taken, their MHz only once

- Where: `T/structs.go:4417` (`AllocatedCpuResources.Max`). Block B07
- Kind: logic defect
- Scenario: 4 cores of 1000 MHz; a prestart task with 2 cores and a main task with 2 others. All 4 cores stay with the allocation for its life, but 2000 MHz count. A task with `cpu = 2000` is placed beside it, and no unreserved core is left for it.
- Evidence: `TestAllocsFit_CoresOfTwoPhases`: "cores [0 1 2 3] taken, but only 4000 MHz counted with the 2000 of b"
- Proposed fix: count the MHz of all cores of the union, or give the phases the same cores. The first one changes what fits.
- Links: SR4 and SR9 use the same sum
- State: open

### SR1-007 [medium] `reserved.cores` leaves the MHz of these cores on offer

- Where: `command/agent/agent.go:929`, `T/structs.go:4042`. Blocks A1, B07
- Kind: question to the maintainer; the documentation says only "the cpuset of CPU cores to reserve"
- Scenario: `reserved { cores = "0-1" }` on 4 cores of 1000 MHz and no `reserved.cpu`: tasks with `cpu` can still use 4000 MHz.
- Evidence: `TestAllocsFit_ReservedCoresTakeCPU`
- Proposed fix: subtract the MHz of the reserved cores, or document that `reserved.cpu` must be set too.
- State: open

### SR1-008 [medium] Preemption leaves out the usage of the job's own allocations

- Where: `S/preemption.go:151-170,207-211`. Block B18, stage SR3
- Kind: logic defect
- Scenario: allocations of the same job are no candidates, and only candidates are subtracted from the room of the node. With 3900 MHz, 2000 used by the job itself and 1800 by a low priority job, an ask of 3000 stops the low one and is offered the node, which would then have 5000 in use. Nothing checks the fit again; the plan applier refuses the plan.
- Evidence: `TestPreemption_CountsOwnJob`: "1 allocation preempted, but cpu has 5000 of 3900 in use"
- Proposed fix: subtract all proposed allocations, choose only among the candidates.
- State: open

### SR1-009 [medium] MHz per core divides by a core count of 0

- Where: `T/structs.go:3733`, called at `S/rank.go:525`. Block B07
- Kind: crash
- Scenario: a node that offers cores but whose core count was not detected (the CPU fingerprint only logs that error; `reservable_cores` or the cgroup still gives the cores). An evaluation with `cores` that ranks this node panics; the scheduler recovers and the evaluation fails. The quota iterator and the autoscaler guard against 0, the ranker does not. How often a client reports this was not tested.
- Evidence: `TestBinPackIterator_CoresWithoutCoreCount`
- Proposed fix: such a node offers no cores.
- State: open

### SR1-010 [medium] The core check is skipped when the node side has no cores

- Where: `T/structs.go:4581`. Block B07. Lead 32
- Kind: logic defect
- Scenario: the ranker checks the cores itself, the plan applier has only this check. A node that registers without cores between plan and apply, or whose cores are all reserved, takes an allocation with a reserved core. A node that lost only some cores refuses.
- Evidence: `TestAllocsFit_CoresNodeWithout`: both cases fit
- Proposed fix: compare always. Before that, check what running allocations do to a node that lost its cores.
- State: open

### SR1-011 [medium] The plan applier accepts an unhealthy or missing device

- Where: `T/devices.go:64`. Block B07
- Kind: logic defect
- Scenario: instances that are unhealthy or gone are ignored, which is right for running allocations. For a new one, planned just before the device failed, it means that the last check passes. The client then fails the allocation, and it is rescheduled.
- Evidence: `TestAllocsFit_UnusableDevice`; the client side was not tested
- Proposed fix: the applier refuses unknown instances of new allocations only.
- State: open

### SR1-012 [low] A score of NaN when all CPU or memory is reserved

- Where: `T/funcs.go:228`. Block B07. Lead 31
- Needs a usage of 0 in the same dimension. The ranker scores with the new allocation in the sum, and the validation asks for at least 1 MHz and 10 MB, so it is not reachable today.
- Evidence: `TestScoreFit_NoRoom`
- Proposed fix: no room is a free part of 0.
- State: open

### SR1-013 [low] The random port search never offers the last port

- Where: `T/network.go:759` (`rand.Intn(max - min)`). Block B07. Lead 33
- The precise search follows and includes it, so no ask fails. The last port is given only when the random one fails.
- Evidence: `TestDynamicPorts_SameRange`
- Proposed fix: `max - min + 1`, together with a limit for a maximum of 65536.
- State: open

### SR1-014 [low] A negative static port passes the validation

- Where: `T/structs.go:7379` (`validateNetworks`). Block B07
- The job is accepted and can never be placed.
- Evidence: `TestTaskGroup_ValidateNetworks_NegativeStaticPort`
- State: open

### SR1-015 [low] The network index does not keep what its comments promise

- Where: `T/network.go:104,181,215`. Block B07
- `Copy` of an index without ports shares its map with the original. `SetNode` is called idempotent and adds the networks twice. `Release` is said to clear the ports and keeps bitmaps that already belong to the pool. All callers make a new index, so nothing happens today.
- Evidence: `TestNetworkIndex_CopyAndReuse`
- State: open

### SR1-016 [low] The default client configuration exchanges the dynamic ports

- Where: `client/config/config.go:942`. Block C1
- Minimum 32000, maximum 20000. The agent overwrites both, so only programs and tests that start a client without the agent have it. Such a node has one dynamic port, 32000, and `SetNode` does not refuse the range.
- Evidence: `TestDefaultConfig_DynamicPorts`
- State: open

### SR1-017 [low] The message for a reversed port range says the opposite

- Where: `T/funcs.go:565`. Block B07
- `8-7` gives "starting value (7) less than ending (8)".
- Evidence: `TestParsePortRanges_ReversedMessage`
- State: open

### Notes

- `AllocsFit` does not see one core given to two tasks of the same allocation: it gets their union. The ranker prevents it.
- `Allocation.ComparableResources` panics on an allocation without any resources; the rebalancer and the client guard against it, `AllocsFit` does not. No way to such an allocation was found.
- The sampler (`N/metrics_store_sample.go:256`) leaves out allocations that are asked to stop but still run; the fit counts them. The reported room is then larger than the real one.
- `S/rank.go` does not release the index when devices or cores are missing (449, 477, 518). That costs memory for the collector, not correctness.
- No bound was found for negative values in `client.reserved`; they would enlarge the node. Only read.

## 6. Documentation

| Page | Documentation | Code | Right side |
| --- | --- | --- | --- |
| `job-specification/network.md` | `mbits`: "the bandwidth required" | ignored in a group network; in a task network checked by the ranker only | code; the page should say that it is ignored |
| `configuration/client.md`, `reserved.cores` | reserves the cores | the MHz stay on offer (SR1-007) | maintainer |
| `configuration/client.md`, `reservable_cores` | not described | works, and clashes with `reserved.cores` (SR1-005) | documentation to be added |
| `job-specification/resources.md`, `cores` | "will not share cpu time with any other tasks" | can be left without room for the others (SR1-006) | documentation |
| `concepts/scheduling` | names bin packing, no formula or range | binpack in [0, 1] after the division by 18 | no contradiction |

Compared and equal: the dynamic port range and its defaults 20000 and 32000; the form of `reserved_ports` and that the global ones also hold on each host network; `cpu_total_compute`; defaults 100 MHz and 300 MB; `cpu` and `cores` not together; the meaning of `memory` and `memory_max`; the disk of the node less `reserved.disk`; the lifecycle sentence of `upgrades.md`.

## 7. Contracts offered

Later stages may rely on these:

1. The usage of an allocation is never less than what the client runs at one time.
2. `AllocsFit` does not depend on the order of the allocations, and without one of them what fitted still fits, for asks that do not overflow.
3. What `AllocsFit` accepts with a nil index is within CPU, memory and disk, and has no core, group port or known device twice. Exceptions: SR1-002, 003, 010, 011.
4. With a given index, `AllocsFit` does not check ports at all: the caller must look at the collision result of `AddAllocs` and `AddReservedPorts`.
5. Both scores are finite and in [0, 18] when the node has room; binpack never falls and spread never rises with more usage.
6. A dynamic port ask succeeds as long as one port of the range is free on one address of the network.
7. `ParsePortRanges` returns sorted, different ports from 1 to 65535.

Later stages must **not** rely on these:

1. A `ComparableResources` from a node, or its `Copy`, may not be added to: it shares the networks with the state store (SR1-001).
2. A released `NetworkIndex` may not be used again.
3. Bandwidth is not part of the fit.
