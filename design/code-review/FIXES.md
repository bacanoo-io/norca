<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Code review: fixes of the scheduler review

The state of every finding of SR0, SR1, SR4, SR5 and SR8 after the fixes of 2026-12-22 and 2026-12-23, and in a second table that of SR2, SR3, SR5 session 2, SR7, SR9 and SR10. The files of the stages describe the code as it was before the fixes; this table is the current state. "On main" marks the fixes that were merged before the others.

## Findings

| Finding | Severity | Title | State |
| --- | --- | --- | --- |
| SR0-001 | medium | The reconciler works through groups and allocations in map order | fixed: ff7c048cc |
| SR0-002 | medium | The system scheduler works through nodes and groups in map order | fixed: ff7c048cc |
| SR0-003 | medium | Devices are given to the requests one after the other in map order | fixed: fb13bced6 |
| SR0-004 | medium | The victims of a preemption are chosen in map order | fixed: d4985124f |
| SR0-005 | high | Only the first full node of a system job gets a blocked evaluation | fixed: ec1273b1e |
| SR0-006 | low | Queued allocations go below 0: an allocation that is updated in place before anything else changed it still has CreateIndex = ModifyIndex and counts ... | fixed: 50c2c30b0 |
| SR0-007 | medium | The scheduler still counts what the server has stopped | fixed: 3f7983ef0 |
| SR0-008 | low | The allocations of a removed group are stopped again by every evaluation. **The same as SR5-019**, which owns it; here because the harness needs a ... | fixed: 5c4a9e2c5 |
| SR0-009 | low | The validation accepts a device with `count = 0`. No node satisfies it, the job waits for ever | fixed: 540d9dfbc |
| SR0-010 | medium | distinct_property counts too low after a stop in the same plan | fixed: 5f78e59cf |
| SR0-011 | high | The applier refuses valid plans with a required separate or colocate rule | fixed: 2f5d536e6, ff7c048cc |
| SR0-012 | medium | A system job that a separate or colocate rule keeps off a node does not wait for it | fixed: 34766016d; the rules are refused for system jobs since f674da75e, so the case is gone |
| SR0-013 | medium | One failed placement hides the others of its group | fixed: 54592f116 |
| SR0-014 | medium | Preemption may stop the neighbour that the placement needs | fixed: 659f93a1e |
| SR0-015 | high | An in-place update takes other cores, and two of them the same ones | fixed: ae7343a19, ac01b7ae2 |
| SR0-016 | medium | Rules between allocations go by the current job, not by the job of the allocation | fixed: afb1129f3 |
| SR0-017 | low | A changed sysbatch job "stops" its finished allocation in every evaluation until it is replaced. Harmless alone, see SR0-020 | fixed: 5c4a9e2c5 |
| SR0-018 | high | Nodes with a different number of devices share a class | fixed: dda99a442 |
| SR0-019 | medium | Rules between jobs are not checked for the part of a plan that is applied | fixed: ca4ef7ee6 |
| SR0-020 | high | An evaluation can go round for ever | fixed: b3a91e1bd, 21b032758 |
| SR0-021 | low | Test defect: the test writes to policies that are in the state store already, while the loop of the server reads them. With the race detector 2 of 20 ... | fixed: 137ee19e3 |
| SR1-001 | high | Ranking with preemption changes the node in the state store | fixed: a95afd8f5 |
| SR1-002 | medium | Task ports are not counted when the group has ports | fixed: 561eda71d |
| SR1-003 | medium | The sum of huge asks overflows and counts as 0 | fixed, on main: da6326b17 |
| SR1-004 | medium | One offer can hold the same port of one address twice | fixed: 576d436cf |
| SR1-005 | medium | The ranker offers a core that is reserved for the host | fixed: 4dcf86b1d |
| SR1-006 | medium | Cores of two phases are taken, their MHz only once | fixed: 417f8b432 |
| SR1-007 | medium | `reserved.cores` leaves the MHz of these cores on offer | fixed: a00cac634, a3bbd043e |
| SR1-008 | medium | Preemption leaves out the usage of the job's own allocations | fixed: b3a91e1bd |
| SR1-009 | medium | MHz per core divides by a core count of 0 | fixed, on main: da6326b17 |
| SR1-010 | medium | The core check is skipped when the node side has no cores | fixed: 1089a9d4a |
| SR1-011 | medium | The plan applier accepts an unhealthy or missing device | fixed: 0ef3b9306 |
| SR1-012 | low | A score of NaN when all CPU or memory is reserved | fixed: f98d9725f; was not reachable through the ranker |
| SR1-013 | low | The random port search never offers the last port | fixed: 4c7ca7fe7 |
| SR1-014 | low | A negative static port passes the validation | fixed: 49b757517 |
| SR1-015 | low | The network index does not keep what its comments promise | fixed: 8aff4a215 |
| SR1-016 | low | The default client configuration exchanges the dynamic ports | fixed: 0819868d8 |
| SR1-017 | low | The message for a reversed port range says the opposite | fixed: aa8e8bee5 |
| SR4-001 | high | Quota freed on a node class the waiting job cannot use wakes nobody | fixed: 00aa14236 |
| SR4-002 | high | A demand that overflows passes the quota and can hide the usage of others | fixed, on main: da6326b17 |
| SR4-003 | medium | Over a lowered limit the scheduler refuses updates that keep the usage | fixed: a43ee0852 |
| SR4-004 | medium | An evaluation that waits for a quota misses room on a node | fixed: 00aa14236 |
| SR4-005 | medium | A group at the quota hides the demand of the other groups from node scaling | fixed: 9eed7a6bc |
| SR4-006 | medium | A system job with cores does not wait for the quota | fixed: ec1273b1e, ec87272d6 |
| SR4-007 | medium | The blocked demand adds up tasks that never run together | fixed: a3d482c62 |
| SR4-008 | low | Some writes give quota back and wake nobody | fixed: e9effe29d |
| SR4-009 | low | The default memory of a quota can make a valid job invalid | fixed: d6f4dd834 |
| SR4-010 | low | `task_max.memory_max` does not see a task without `memory_max` | fixed: a5f504d28 |
| SR4-011 | low | No `QuotaFreed` when the limit block of a full quota is removed | fixed: 465f313e3 |
| SR4-012 | medium | The quota ceiling counts missing allocations twice | fixed: 8bf7352fc |
| SR4-013 | low | The gauge of evaluations blocked by a quota only grows | fixed: 6a29e5c85 |
| SR4-014 | medium | With a quota the time to place a job grows with the square of its count | closed after a measurement, no change |
| SR5-001 | high | With `max_client_disconnect` a failed allocation is replaced at once and without limit, and a completed batch allocation runs again | fixed: 3cb8746f4 |
| SR5-002 | high | While an allocation is unknown and replaced, a lost one is not replaced and a scale up does nothing | fixed: da246fc50 |
| SR5-003 | medium | An unknown allocation is stopped in place of a known one | fixed: da246fc50 |
| SR5-004 | medium | A canary whose client disconnects or comes back makes an old allocation stop | fixed: 1176aad3c |
| SR5-005 | medium | A canary that was stopped still counts, and no other is placed | fixed: 1176aad3c |
| SR5-006 | medium | A lost allocation that finds no node at first is not replaced before the promotion, the resume or the approval | fixed: 5d9089e04, ae709e43a |
| SR5-007 | medium | A scale down stops a running allocation and keeps the place of a failed one | fixed: 410cca82c |
| SR5-008 | medium | A scale down stops a random allocation when the highest names are lost or used twice | fixed: ff7c048cc, b2c7ce383, de46ebdd4 |
| SR5-009 | medium | A rescheduling is placed although the count is reached | fixed: 410cca82c |
| SR5-010 | high | Any other evaluation ends the wait of `stop_after_client_disconnect` | fixed: 71e471db8, f9bb3526b |
| SR5-011 | medium | While a lost allocation waits, a failed one is stopped without a replacement | fixed: 71e471db8 |
| SR5-012 | low | `UnsetIndex` lowers a local copy; an index with two or more duplicates is never released | fixed: 5f87267c7 |
| SR5-013 | medium | One allocation with `max_client_disconnect = 0` drops the timeouts of the whole group | fixed: 59a351951 |
| SR5-014 | medium | The evaluation of the disconnect timeout can run before the timeout | fixed: 41ac2351a |
| SR5-015 | medium | A delayed evaluation names a follow-up evaluation and does not create it | fixed: 0d71a9c9b, 9090c5f4d |
| SR5-016 | medium | A version replaces migrating allocations without a canary or a deployment | fixed: d1bedac93 |
| SR5-017 | medium | A migrating allocation that is not healthy yet gives its place of `max_parallel` back | fixed: ea37d5b13 |
| SR5-018 | medium | A deployment succeeds before its last allocation is healthy | fixed: 60a97926e |
| SR5-019 | low | The stopped allocations of a removed group are stopped again in each evaluation: the plan is never empty | fixed: 5c4a9e2c5 |
| SR5-020 | medium | A group with count 0 starts an allocation while an old one is unknown | fixed: da246fc50 |
| SR5-021 | medium | A gated version with a lower count waits for more allocations than it has | fixed: 0473ec664 |
| SR5-022 | medium | A lost allocation is not replaced while a version waits, with a lower count or with `stop_after_client_disconnect` | fixed: 5d9089e04, 0473ec664 |
| SR5-023 | medium | A group that the waiting version removes does not migrate | fixed: aa867683d |
| SR5-024 | low | Whether a group is in a new deployment depends on the map order of the groups. Needs an in-place update in one group while another already runs the ... | fixed: ff7c048cc |
| SR5-025 | medium | A retried evaluation replaces an unknown allocation a second time | fixed: da246fc50 |
| SR5-026 | low | With more canaries than `count`, a new canary can get the name of one that runs | fixed: 20ae0b068 |
| SR5-027 | medium | A canary that is rescheduled hides a lost allocation | fixed: 193f2f211 |
| SR5-028 | medium | An allocation whose follow-up evaluation was cancelled is never rescheduled | fixed: 0d71a9c9b |
| SR5-029 | low | A fibonacci series that starts again adds the last delay of the old one: 45 s instead of 5 s | fixed: 0494d4b3a |
| SR5-030 | low | `NextRescheduleTime` reads the policy before its nil check; `updateRescheduleTracker` does the same. Not reachable: the validation refuses a service ... | fixed: e73e82d09 |
| SR5-031 | low | "Set the interval to at least X" with X set is refused (exponential) | fixed: 3a347bcc7 |
| SR5-032 | low | The delay goes back only when the next one would be above `max_delay`; an allocation that fails once a month climbs step by step | fixed: d3aeb1b37 |
| SR5-033 | medium | A follow-up evaluation takes the place of the blocked one, however late it is | fixed: cde265bf7 |
| SR8-001 | high | A check without a value lets another check scale the group down | fixed, on main: 86acc3821 |
| SR8-002 | medium | A decision overwrites a count set while it was made | fixed: 97a0ff619 |
| SR8-003 | high | A `threshold` check on a built-in metric never fires with the default trigger | fixed, on main: 5b6a9e237 |
| SR8-004 | medium | `dry-run` of a custom object target is dropped and the object is scaled | fixed: 088f3c254 |
| SR8-005 | medium | A schedule whose start never comes is always active | fixed: ddfa32529 |
| SR8-006 | medium | A value that is not a load per instance is restated for the missing ones | fixed, on main: 44f34aca2 |
| SR8-007 | medium | The query cache gives an instant check the value of a window | fixed: 00c23c508 |
| SR8-008 | medium | The settle time goes on while the policy is not evaluated | fixed: ef6711cde |
| SR8-009 | low | A count outside the bounds stays while the checks ask for no change | fixed: 72df076cb |
| SR8-010 | medium | A check raises a node group past the limit of its pool when the minimum is above it | fixed: 5a7b9ae6c |
| SR8-011 | low | The leader keeps the cooldown of the old policy version | fixed: 4e29b2b07 |
| SR8-012 | low | A check whose strategy failed votes "none" instead of being left out | fixed, on main: 86acc3821 |
| SR8-013 | low | One instance too many when the product is just above a whole number | fixed: 36deaf7bd |
| SR8-014 | low | A `sum` takes the mean of the window times what runs now | fixed: 9270ff108 |
| SR8-015 | medium | A policy on a `sysbatch` job counts all nodes against the count of one | fixed: 9acf5558f |
| SR8-016 | medium | The latency example of the documentation scales the wrong way | fixed in the documentation (norca-doc) |
| SR8-017 | medium | After a leader change one live sample weighs as much as 30 seconds of the whole group | fixed: cea232db9 |
| SR8-018 | low | A new leader has no built-in value for up to 30 seconds | fixed: b63ee9367 |
| SR8-019 | medium | A window longer than `metrics_window` averages the intervals, not the allocations | fixed: 3939ff095 |
| SR8-020 | medium | The metrics store never has the last minute, which is the default window | fixed: b56e4acce |
| SR8-021 | low | OOM kills of a window without a sample are dropped | fixed: 8284e3ed6 |
| SR8-022 | medium | OOM kills are counted again after each restart | fixed: 99e65e6e0 |
| SR8-023 | medium | A check uses the newest point of its window, however old it is | fixed: 16d3e9916 |
| SR8-024 | low | A cluster gauge without samples is no lack of data | fixed: f79d633fe |
| SR8-025 | medium | A token reads the scaling policy of a namespace it has no rights in | fixed: c358cad78 |
| SR8-026 | low | The list of all namespaces ignores the job filter | fixed: 8ca17aef3, 933ff2cfe |
| SR8-027 | low | Over more than 3 hours the mean of a cluster gauge is that of uneven steps | fixed: 933ff2cfe |
| SR8-028 | low | A cooldown of 0 is accepted and means another one | fixed: adc9c74a5 |
| SR8-029 | low | A range that ends at the newest point holds it | fixed: f7ca80a13, 933ff2cfe |
| SR8-030 | medium | A policy with an unknown target is accepted and never evaluated | fixed: 57a4df335 |

115 findings: 113 fixed, 2 without a change. The note SR5-035 stays as it is, by decision.

### Second round (2026-12-23)

The findings of SR2, SR3, session 2 of SR5, SR7, SR9 and SR10. Their fixes are on the branch `fix/scheduler-round2` of norca (tip 8fd1c943c) and `feat/node-scaling-minimum` of norca-platform (tip 44f1ce3), merged 2026-12-24 (norca #66, norca-platform #2, norca-deployer #64, norca-doc #62, norca-lab #12). The names are those of these branches.

| Finding | Severity | Title | State |
| --- | --- | --- | --- |
| SR2-001 | high | A spread puts the instances of a job on a few nodes | fixed: f5268124e |
| SR2-002 | medium | The spread of later groups loses its weight | fixed: fa262ef89 |
| SR2-003 | medium | A job of the same name in another namespace counts as the same job | fixed: 885b28501 |
| SR2-004 | medium | An even spread fills a nearly empty datacenter before an empty one | fixed: 689179d7a, 90c5d713e, 7cc394ac9 |
| SR2-005 | medium | An even spread has no bound and ignores its weight | fixed: 689179d7a, 90c5d713e, 7cc394ac9 |
| SR2-006 | medium | A spread of the job replaces that of the group over the same attribute | fixed: 272fcf65d |
| SR2-007 | medium | Instances that move together land on a few nodes | fixed: 83c773926 |
| SR2-008 | medium | Nodes without the attribute take part in an even spread | fixed: f5268124e |
| SR2-009 | medium | The priority of the victims does not decide between nodes | fixed: 08d4a597d |
| SR2-010 | low | The spreads of an old job version stay | fixed: 5fb77a994 |
| SR2-011 | low | A boost of exactly 0 counts as no score | fixed: f5268124e |
| SR2-012 | medium | A single target of 0 % does not keep instances away | fixed: 9ea83ed79 |
| SR2-013 | low | Targets with a sum of 100 % can leave a tiny rest | fixed: 417d06a52 |
| SR2-014 | low | The node limit of one group is used for the next | fixed: 6663d1a92 |
| SR2-015 | medium | The time of an even spread grows with the square of the count, with many values with its cube | fixed: 3896a4103 |
| SR3-001 | high | One node with an unhealthy driver decides for its whole class | fixed: 2503c20bb |
| SR3-002 | medium | Host networks and CNI networks are cached for the class | fixed: 2503c20bb |
| SR3-003 | medium | Work is stopped that could stay | fixed: 986506419 |
| SR3-004 | medium | Free devices are forgotten when victims are dropped | fixed: 3a7dbe8c6 |
| SR3-005 | medium | Devices that the request cannot use count as won | fixed: 3a7dbe8c6 |
| SR3-006 | low | Two of a group with `migrate.max_parallel = 1` go in one pass | fixed: bdaa6a4e0, 110136b9a |
| SR3-007 | medium | A running allocation goes although a stopping one gives the room | fixed: 063785a17 |
| SR3-008 | medium | The holder of the port on another host network is chosen | fixed: 630ca3f1b |
| SR3-009 | low | An allocation with two of the ports is a victim twice | fixed: 630ca3f1b |
| SR3-010 | low | Possible preemptions for ports are missed | fixed: 630ca3f1b |
| SR3-011 | medium | A node gets more CSI volumes than its plugin allows | fixed: 833ca9570 |
| SR3-012 | medium | A node with room for a CSI volume is refused | fixed: 833ca9570 |
| SR3-013 | low | A constraint on device IDs has its sides swapped | fixed: 7d3853046 |
| SR3-014 | low | `${node.region}` is documented for constraints, the validation refuses it | fixed: norca-doc docs/scheduler-round2 |
| SR3-015 | medium | A reader is placed on a volume that takes no more claims | fixed: e05ec55a5 |
| SR3-016 | medium | The victims of the steps are not compared | fixed: aa5d1c11d, 110136b9a |
| SR3-017 | medium | Nothing is preempted for `cores` | fixed: 46e394ce1 |
| SR5-101 | high | A healthy allocation that fails later is not rescheduled in a deployment | fixed: f78b7978f |
| SR5-102 | low | Batch work finished while lost is done again | fixed: 3d44c95ed |
| SR5-103 | medium | The delay after a long run does not start again for a disconnected allocation | fixed: 368402228 |
| SR5-104 | low | At the gate a failed allocation starts without a place | fixed: b5eea8d3a |
| SR5-105 | low | At the gate one that is back on a draining node stops without a replacement | fixed: 2d76ef25c |
| SR5-106 | low | A deployment does not wait for its own allocation above the scale-up index | fixed: e011815fb |
| SR5-107 | medium | A preempted allocation is not replaced while a deployment waits | fixed: 2642fb264 |
| SR5-108 | low | A deployment waits for an allocation that is not part of it | fixed: dfab92f7d |
| SR5-109 | medium | A disconnected allocation above the count takes the place of another | fixed: 11132766e |
| SR5-110 | low | The unfinished allocation is kept when its replacement has finished | fixed: 606bc68f1 |
| SR5-111 | high | Batch work of another allocation is stopped and lost, when a preempted allocation finishes before it is killed (since 7c8c7ce35, found in the review of the fixes) | fixed: 7ea5a6be4, 4544a45c8 |
| SR5-112 | low | The work starts a third time when an allocation that is back and its stopped replacement have both finished (found in the review of the fixes, older) | fixed: 7ea5a6be4 |
| SR5-113 | low | The check of the places in the simulation is too loose (since fad1fc973, found in the review of the fixes) | fixed: ab1908ab8 |
| SR5-114 | high | Batch work that the servers stopped (drain, `alloc stop`, lost node, scale down) counts as done, and is lost when its replacement finds no room (found during the fixes) | fixed: 7c8c7ce35 |
| SR5-115 | medium | The same when the client restarts while the allocation is being stopped and a task exits with 0 on the signal (found during the fixes) | fixed: bf0893d4f |
| SR5-116 | high | Finished batch work above the count still replaces a lower index that was never placed or was stopped as not needed, so its work is lost (third review of the fixes) | fixed: 2d54e173b, dd4f78e21 |
| SR5-117 | medium | The replacement of a batch allocation gets the name of a finished one, whose work starts again (third review of the fixes) | fixed: 2d54e173b, c4dac74bf |
| SR5-118 | medium | Two clients go within 5 s while a deployment ends: the second allocation gets no replacement until `max_client_disconnect` is over (since a512e3eed) (third review of the fixes) | fixed: 3601180af |
| SR5-119 | medium | Batch work that `stop_after_client_disconnect` stopped is not done again (client) (third review of the fixes) | fixed: ad1db73ec, 02ecb7139 |
| SR5-120 | low | Work that ends between the snapshot and the plan makes no evaluation and is done again (third review of the fixes) | fixed: 80196a364 |
| SR5-121 | low | A task that is killed while it restarts counts as finished (client) (third review of the fixes) | fixed: c5aeb561a |
| SR5-122 | low | A restart that was asked for is forgotten when the client restarts (client, by reading) (third review of the fixes) | fixed: 34ad9dbc3 |
| SR5-123 | low | With a lower count an index above it stays while a lower one waits (third review of the fixes) | fixed for batch jobs: 2d54e173b; for service jobs a documented limit: a running one goes on (137cd5763) |
| SR5-124 | low | Two checks of the tests do not see SR5-116 (third review of the fixes) | fixed: 3edfc76c4 |
| SR5-125 | low | An index above the count stays live when two lower ones whose clients are away are lost one after the other (found on the joined branch, older) | fixed for batch jobs; taken back for service jobs, as it stopped a running one for one that waits (2fa3ec1cb, 137cd5763) |
| SR5-126 | low | Three more faults of the reconciler: a replaced allocation whose client is away migrates, a preempted index comes after one that gave up, a lost one above the count is replaced (found during the fixes) | fixed: b9e4c7da8, 601dc1221, 76387dd8c |
| SR5-127 | low | The node of a disconnected client is purged and then the deployment ends: the plan is refused once, with `all_at_once` the end of the deployment is lost too (since 3601180af, final review) | fixed: 24487082b |
| SR5-128 | low | Batch work that is reported in the moment in which its node is taken for lost is done again (older) | fixed: 4094c2dd8 |
| SR5-129 | low | With a paused or failed deployment one placement is made instead of two, when one lower index waits since a preemption, drain or loss and an allocation above the count is lost (final review; partly older) | fixed: 9fb1450e6 |
| SR6-001 | medium | `job plan` shows 18446744073709551614 creates | fixed: 71b5dddd5 |
| SR6-002 | high | An update without room stops the old system allocation | fixed: a0d91b0be |
| SR6-003 | high | Each evaluation during the stagger updates another set | fixed: 08adb03d3, 7827da1de, cefe82de2 |
| SR6-004 | medium | A new job name replaces all system allocations at once | fixed: 56e3bcf3a |
| SR6-005 | medium | An allocation that reconnects on an ineligible node is stopped and not replaced | fixed: 94f8bd1cc |
| SR6-006 | low | An ended sysbatch allocation on an ineligible node is queued for ever | fixed: 66c9197a0 |
| SR6-007 | medium | A node that changes its pool gets no evaluation | fixed: 5c7be169a |
| SR6-008 | medium | A system job does not wait for CSI volumes and network policies | fixed: 7f6f7d88f |
| SR6-009 | high | `alloc stop` leaves the node without its system allocation | fixed: 5e17cec79 |
| SR6-010 | low | The sticky disk of an old version is looked for outside its datacenters | fixed: 3606f7d71 |
| SR6-011 | medium | Changes that a running task never takes are updated in place | fixed: db394c743, 088fc4760, bf3acd186 |
| SR6-012 | low | Lost system allocations are not in the annotations | fixed: f644de339 |
| SR6-013 | medium | `job plan` marks tasks with the wrong kind of update | fixed: 9721b557a, 1d471d173 |
| SR6-014 | medium | The `update` block of a group is ignored for system jobs | fixed: 5749b2619 |
| SR6-015 | medium | A sysbatch job does not run on a node that joins | fixed: 6348e6763, bb59ba5b0 |
| SR6-016 | low | Restarts without need | fixed: ddf987268 |
| SR6-017 | medium | A new `local_bind_port` of a Connect upstream is updated in place, the task keeps the old address (older, found in the review of the fixes) | fixed: 653759195 |
| SR6-018 | high | The client can hang for ever when it adds an allocation while one with `stop_after_client_disconnect` is due (older, found in the review of the fixes) | fixed: 8a55020e4 |
| SR6-019 | low | `job plan` marks a system job whose new constraint stops an allocation as an update in place (older, found in the review of the fixes) | fixed: a365a34c3 |
| SR6-020 | low | Two plans of the same system job can differ with `max_parallel` and a new constraint (older, found in the review of the fixes) | fixed: a13f9d237 |
| SR6-021 | low | A change of the first of two `device` blocks of one name is not seen (older, found in the review of the fixes) | fixed: 2852cf726, 10de6279f |
| SR6-022 | low | Log files are rotated about 5 % too early (client) (older, found in the review of the fixes) | fixed: e0a1a9484, fc66c529b |
| SR6-023 | medium | An update of a system job that adds a `separate` rule against its own job over a wider scope never starts (since a0d91b0be) (found in the review of the fixes) | fixed: `separate` and `colocate` are refused for system jobs and have no effect for sysbatch jobs (59f8fe5f7, 938a15e2f; the warning f2bdc8502); the exception of bcf81697a is out (5eef0d65c); with a quota it is a documented limit |
| SR6-024 | medium | A group of a sysbatch job that fits no node keeps the job pending, so `prohibit_overlap` skips every later launch (since 6348e6763) (found in the review of the fixes) | fixed: 0f374ce4f |
| SR6-025 | medium | Two servers that apply the same `reconcile summaries` entry at different times store different queued numbers (since d0c9ffe01) (found in the review of the fixes) | fixed: 133621fea |
| SR6-026 | low | A client that reconnects with a changed `stop_after_client_disconnect` keeps the old time (older) (found in the review of the fixes) | fixed: 2bb5c49c6 |
| SR6-027 | low | A client that starts forgets to stop an allocation whose `stop_after_client_disconnect` is over (older) (found in the review of the fixes) | fixed: 523c603a5 |
| SR6-028 | medium | An update of a system job with two groups stops allocations of one group for new ones that wait for the turn of the other, more in each round (since bcf81697a, final review) | fixed: 5eef0d65c |
| SR6-029 | low | `job plan` leaves out a node that waits for the next round, and a used up quota keeps an old allocation on a node that the new version does not want (found by the random test) | fixed: d0075f059, 4cacc7eb1 |
| SR6-030 | medium | One evaluation of a system job with a quota takes 23 to 40 s at 5000 nodes, and up to 53 s since this round; the limit is 60 s | fixed: 34fe138ea |
| SR7-001 | medium | The end of a required network policy wakes nobody | fixed: f1ddb4449 |
| SR7-002 | medium | A CSI controller that is healthy again wakes nobody when the job excludes its node | fixed: 1e4bac4b0 |
| SR7-003 | low | A running job with a lower priority wakes nobody that could preempt it | fixed: 18dde0ab6 |
| SR7-004 | low | Allocations that the servers end do not wake all who wait | fixed: 742a9e228 |
| SR7-005 | medium | The priority between the types of evaluations is taken from the wrong end of the queue | fixed: 575d418f9 |
| SR7-006 | medium | Jobs with the same ID in two namespaces are not ordered by priority | fixed: e33348af7 |
| SR7-007 | low | A nack writes its delay into the evaluation | fixed: a2cff1683 |
| SR7-008 | low | The unacked numbers are wrong after a nack of a failed evaluation | fixed: 0e1a53562 |
| SR7-009 | low | The demand by datacenter and class is too high (lead 30) | fixed: 93305214c |
| SR7-010 | low | A change of any quota counts as a class that was not seen | fixed: 4581e2437 |
| SR7-011 | low | An evaluation blocked only by a quota on reserved cores misses a slower node that registers meanwhile (found in the review of the fix of SR7-010) | fixed: 8b0e01577 |
| SR7-101 | high | A plan is checked without the plan before it, and overbooks the node | fixed: d6da84557 |
| SR7-102 | low | The error of a plan that the state store refuses is not read | fixed: c553128a2 |
| SR7-103 | medium | An allocation is placed on a node that went down, and nothing looks at it | fixed: 1f65e8b91 |
| SR7-104 | medium | A refused plan is sent to a state that does not show why | fixed: 73e866b63 |
| SR7-105 | medium | Two jobs get one CSI volume, or one place for a volume | fixed: 80ee32f46, 6c678c727 |
| SR7-106 | low | A change of the node since the snapshot is not seen for driver, host volume, host network, constraint and pool | fixed: 8c9e4605e |
| SR7-107 | low | An update in place from an older snapshot takes back an eviction | fixed: 41768b94c |
| SR7-108 | medium | A cron expression without a further launch stops all of `crons` | fixed: 51e877bcf |
| SR7-109 | medium | The validation accepts expressions that cannot be launched, and the servers then differ | fixed: e4e81518f |
| SR7-110 | medium | A server that reads its log again forgets a missed launch | fixed: 5a7ceb0ff |
| SR7-111 | medium | A new leader launches jobs that missed nothing | fixed: 17fcccaec |
| SR7-112 | low | Lord Howe (half an hour): one launch is missed on the day of the change to summer time | no change: an external library |
| SR7-113 | low | A periodic job that is stopped or changed at the moment of its launch is launched once more | fixed: 1299bba05 |
| SR7-114 | low | Two launches in one second have the same ID | fixed: d5eb7ecbe |
| SR7-115 | medium | `prohibit_overlap` starts an instance beside one that is being stopped | fixed: 68a4a0576 |
| SR7-116 | low | A server that gets the leadership back at once can have two plan appliers | fixed: 212582a2c |
| SR7-117 | low | The examples of `crons` have 4 fields, which the validation refuses | fixed: norca-doc docs/scheduler-round2 |
| SR7-118 | medium | The volume limit of a node counts released claims and not `per_alloc` volumes, and one plan can pass it (found in the review of the fixes; the same as SR3-011 and SR3-012) | fixed: 833ca9570; the plan applier follows when the branches are together |
| SR7-119 | low | The API client returns no next launch when an expired expression is last in `crons` (found in the review of the fixes) | fixed: 46bb5189c |
| SR7-120 | medium | A drain without a deadline hangs when an allocation that was placed in the same moment ends last (found in the review of the fixes, older) | fixed: 8e5f140a1 |
| SR7-121 | low | A late allocation of a system job on an ineligible node is stopped without a replacement (since 7bd20b4b2, found in the review of the fixes) | fixed: 8e92fc671 |
| SR7-122 | low | An allocation placed just as its node becomes ineligible or drains is not moved; an instance whose parent job was purged can lose its evaluation; the list of message types for the tools was stale, 39 of 102 missing (found during the fixes) | fixed: 7bd20b4b2, c4e54901c, aeb47cea1 |
| SR7-123 | low | `job run` and `job status` show an empty time, "-2562047h47m16s from now", when no launch is left (found during the fixes) | fixed: 400a360ef |
| SR9-001 | high | Work is given up for ever when the first nodes did not take all of it | fixed: ccf709ba0 |
| SR9-002 | high | The scale climbs to the maximum while no machine can be made | fixed: 86ed6772d |
| SR9-003 | high | Nodes that are needed for a port, a device or disk are removed and asked for again, for ever | fixed: 0aaf799d8 |
| SR9-004 | medium | The balance takes a node of the headroom, which is bought again | fixed: 386b8d977 |
| SR9-005 | medium | A dry run group takes the work from the groups that may grow | fixed: 94ae3fd5d |
| SR9-006 | medium | Work goes to a pool that is at its maximum | fixed: d7ee1d2c6 |
| SR9-007 | medium | Different jobs with nodes of their own do not share a node | fixed: 091225451 |
| SR9-008 | medium | Work with cores is packed as if it were small (lead 29) | fixed: 38cc3c7a6 |
| SR9-009 | low | The room of a `distinct_property` counts once for each node group | fixed: 2f8a83cc8 |
| SR9-010 | medium | The room that system jobs take is not counted | fixed: 6edc2e273 |
| SR9-011 | medium | A group of the wrong kind grows for a job with several task groups | fixed: 081e832ae |
| SR9-012 | low | A group whose disk is not reported never grows | fixed: e22d8eb75 |
| SR9-013 | medium | A dry run takes the reserve for the loss of a datacenter from the enforced groups (found in the review of the fixes, older) | fixed: 5ac78a50e |
| SR9-014 | medium | A group that was given up stays so after its image is repaired (found in the review of the fixes, older) | fixed: 20ea0a60c |
| SR9-015 | medium | One allocation that cannot move keeps the whole group from shrinking (since 0aaf799d8; before, it was stopped) | fixed: 4669e693e and norca-platform 05b929c |
| SR9-016 | low | A failed canary deployment keeps its node (since 0aaf799d8) | fixed: 63108e51e |
| SR9-017 | low | The placement check runs at nearly every look for a pool in a dry run with balance (since 0aaf799d8) | fixed: 683e17500, 8287c4b5a |
| SR9-018 | medium | A group whose headroom is there exactly buys a node and removes it in turn, by the rounding of the numbers (found during the fixes) | fixed: 0600f002b |
| SR9-019 | high | At a scale down the operator deletes the instance at the end of the drain although its work has no other place: the servers stop the work at the deadline, and it waits (norca-platform, found during the fixes) | fixed: norca-platform 22c0386, 70ea830 |
| SR9-020 | high | The same at the replacement of a node and at the deletion of a group (norca-platform) | fixed: norca-platform 1a061f3, 40a0003, 70ea830 |
| SR9-021 | low | With an old list of nodes the operator chooses freely, and work is stopped for a moment at each try (found in the review of the fixes) | fixed: norca-platform 7b86311 |
| SR9-022 | medium | Batch work that ended at the drain counts as left: it holds the deletion, the replacement and the scale down (norca-platform, found in the review of the fixes) | fixed: norca-platform 3713948 |
| SR9-023 | medium | After a change of the template the scale goes between 0 and 1 for ever while old empty nodes stay (since 20ea0a60c) | fixed: 409e6b828 (more than a flip: with a repaired template the work waited for ever) |
| SR9-024 | low | The condition `ScaleDownHeld` stays after `enforce = false` | fixed: 4cd978426 |
| SR9-025 | medium | Batch work that a drain stopped does not run again when the node is given back (the same as SR5-114, 7c8c7ce35, which the reviewed branch does not have) | no change: checked on a real server with the joined branch, killed batch work waits and runs again, finished work does not |
| SR9-026 | medium | When several nodes are drained together, the question before the drain promises two of them the same place (found in the review) | fixed: bfa8d06da, ba6e7ca42, norca-platform 3351bfd |
| SR9-027 | low | A node is held for work of a group that was below its count before the drain (norca-platform, found in the review) | fixed: norca-platform 86adc74 |
| SR9-028 | low | A replacement is given up when the servers refuse the question for 5 minutes because of others (norca-platform, by reading) | fixed: 1b934a94d, norca-platform cd0fbf7 |
| SR9-030 | low | The headroom of one group takes the last room of the pool before the blocked work of another; targets of a spread below 100 % count 0 for the other datacenters (found during the fixes) | fixed: 86e86005b, a9ed072b9 |
| SR9-031 | medium | Node groups with balance and reserve go down and up for hours (found on the joined branch, `TestFleet_RandomAddAndRemove`, seed 74) | fixed: ad34bfa56 |
| SR9-032 | medium | The node scaling counts system jobs that cannot run on a group, so blocked work can wait for ever (found on the joined branch) | fixed: c72f76e01 |
| SR9-033 | low | The share of a spread with only a target of 0 % is wrong (since a9ed072b9, found on the joined branch) | fixed: dda7af836 |
| SR9-034 | medium | A replacement of work that failed shortly before a drain takes the place found for drained work and hides that this one waits (norca-platform) (found in the review of the fixes) | fixed: norca-platform a90e9d5 |
| SR9-035 | low | In a deletion of edge nodes a node can be asked before the late mark of a later one is seen (norca-platform) (found in the review of the fixes) | fixed: norca-platform f4fca0f |
| SR9-036 | low | With many draining nodes the autoscaler can spend 50 s for each group in one look (by reading) (found in the review of the fixes) | fixed: a031ea326 |
| SR9-037 | medium | A node bought on trial for work that does not fit beside a system job never goes away (since c72f76e01) (found in the review of the fixes) | fixed: b4f30ec01 |
| SR9-038 | medium | A node group with a system job on its nodes never goes down to 0 (older) (found in the review of the fixes) | fixed: 3e531deec |
| SR9-039 | low | A datacenter with a spread target of 0 % is offered again when the others have their share (found in the review of the fixes) | fixed: 4c491a2de |
| SR9-040 | low | In a node group without nodes a system job with a `bridge` network counts as unable to run there, so 4 nodes are bought instead of one on trial (since c72f76e01) | fixed: 32584ecff |
| SR9-041 | medium | A node group whose look runs out of time keeps the groups behind it from going down for ever (since a031ea326) (found in the review of the fixes) | fixed: 72794d707 |
| SR9-042 | low | In a deletion a node may go while work waits, when an allocation lost before the drain was collected (norca-platform) (found in the review of the fixes) | fixed: norca-platform 9bd94b6 |
| SR9-043 | low | The same when the count is raised after the drain began (norca-platform) (found in the review of the fixes) | fixed: norca-platform 9bd94b6 |
| SR9-044 | low | An old rolling update or a collected allocation holds a node in a deletion without need (norca-platform) (found in the review of the fixes) | fixed: norca-platform 9bd94b6 |
| SR9-045 | medium | A job that waits can buy a node every 21 minutes when the system job that keeps it out uses `cores`, is pending, or is the 101st (since b4f30ec01) (found in the review of the fixes) | fixed: 2e0a11d7a |
| SR9-046 | low | With `utilization_below = 0` a group without work goes to 0 (since 3e531deec) (found in the review of the fixes) | fixed: 2b67726e7 |
| SR9-047 | low | The operator can delete an instance before its system jobs have stopped (norca-platform, older, by reading) (found in the review of the fixes) | fixed: norca-platform 9b92d4e |
| SR9-048 | low | When the write of the status after the start of a drain is lost, the instance can go though its work has no place (norca-platform; the version before this round never looked) (found in the final review) | fixed: norca-platform 25add11 |
| SR9-049 | low | A replacement for age waits for ever on an allocation that never says that it stopped (norca-platform, since 9b92d4e) (found in the final review) | fixed: norca-platform 51f2e60 |
| SR9-050 | low | The answer of a drain is lost in the first look of a scale down: the operator forgets the node, drains it again and can delete it with work that has no place (older; SR9, section 19) | fixed: norca-platform 6bff60b |
| SR9-051 | high | The newest node alone says what a node of the group is: one without its driver, or of another sort, and the group buys nothing (new form of the node scaling, never on main) | only on feat/node-scaling-model, which stays out of the package; closed there in 2065b0d5c but for SR9-056 |
| SR9-052 | medium | The status of a node group shows the meta and the host volume paths of its nodes to tokens that may not read nodes (new form) | only on feat/node-scaling-model, which stays out of the package; closed there in 2065b0d5c |
| SR9-053 | medium | Without `scale_down` a useless trial node is bought each day (new form) | only on feat/node-scaling-model, which stays out of the package; closed there in 2065b0d5c |
| SR9-054 | low | Each node that joins writes the status of its group (new form) | only on feat/node-scaling-model, which stays out of the package; closed there in 2065b0d5c |
| SR9-055 | low | A look of the node scaler does not end with its context; sums of environment values are in the status (new form) | only on feat/node-scaling-model, which stays out of the package; closed there in 2065b0d5c |
| SR9-056 | high | A group at 0 whose first machine never detects its driver buys nothing more (new form) | only on feat/node-scaling-model, open there |
| SR9-057 | medium | Two jobs of one form with `distinct_property` or a `colocate` to themselves share one answer, the second waits for ever (new form) | only on feat/node-scaling-model, open there, a line for it was tried |
| SR9-058 | medium | Work that only a sixth kind of node takes waits for ever (new form) | only on feat/node-scaling-model, open there |
| SR9-059 | medium | A kind of node that the group no longer makes still counts as a yes: 24 nodes in vain for 6 jobs, 4 before (new form) | only on feat/node-scaling-model, open there |
| SRF-001 | high | New machines of a group are broken, a task that crashes is placed again on an older node: the need is bought again each time, 3 allocations buy 30 nodes in 37 minutes (from this round) | fixed: f7f373dc0, reviewed again |
| SRF-002 | high | The same in the new form, also with sound machines of another sort | only on feat/node-scaling-model, open there |
| SRF-003 | medium | After a new leader, work that every machine takes waits 24 hours for the trial of other work, group at 0 (new form) | only on feat/node-scaling-model, open there |
| SRF-004 | low | The new form reads the live state beside its snapshot; one trial in each group of a pool at once | only on feat/node-scaling-model, open there |
| SRF-006 | low | The node of an allocation that waits for its reschedule delay looks empty and can be removed (older) | fixed: 81371ac12, and norca-platform (an empty node is asked for its waiting work too) |
| SRF-010 | high | Work is stopped before the nodes bought for it join and started again 20 to 50 minutes later, the group is at 0: it gets no node until 24 hours after the first purchase (declared form) | only on feat/node-scaling-declared, which stays out of the package |
| SRF-011 | medium | A group that declares nothing buys one node a day for work that its standing node of the same template refuses (declared form) | only on feat/node-scaling-declared, which stays out of the package |
| SRF-012 | medium | A node that is gone showed no room beside a system job; the system job is made smaller or removed: the nodes come a day later (declared form) | only on feat/node-scaling-declared, which stays out of the package |
| SRF-013 | low | The old fields raisedFor and noPlaceFor stay in the status of existing groups (declared form) | only on feat/node-scaling-declared, which stays out of the package |
| SRF-014 | low | A yes from 0 nodes also needs the keys of the constraints that the server adds; the text for the docs does not say it (declared form) | only on feat/node-scaling-declared, which stays out of the package |
| SRF-015 | medium | A node group stored with `min = 0` can no longer be written: scale, status, any field (minimum form, never on main) | fixed: 889be3ce1 |
| SRF-016 | medium | All nodes of the only group for the work are down: it waits for ever, nothing is bought beside them (minimum form) | fixed: norca-platform 9c5f84b, one node is replaced at a time |
| SRF-017 | low | A group with a headroom goes up again more than once after it went down, never more often than nodes left the other groups (minimum form) | documented limit |
| SRF-018 | low | `replicas = 0` below `min` is accepted, and with `enforce = false` nobody raises it (minimum form) | no change: `enforce = false` is a dry run, as documented |
| SRF-019 | low | The operator reads a missing `replicas` as `min` and makes a node beside a static standby node | fixed: norca-platform 3dbf9a1 |
| SRF-020 | medium | Repeated outages of all nodes: a group grows by its need each time, up to its maximum (from the fix of SRF-016) | fixed: the fix of SRF-016 is taken out, norca-platform 9c5f84b instead |
| SRF-021 | medium | The one node beside down nodes fails later: no other one comes (from the fix of SRF-016) | fixed: norca-platform 9c5f84b |
| SRF-022 | medium | Static standby node, broken image, `scale_down`: one machine for each new job, 144 a day (minimum form) | fixed: 7026de2ff |
| SRF-023 | low | A group with `enforce = true` stays empty while the autoscaler writes no `replicas` | documented limit |
| SRF-024 | medium | A static node stands by and one other driver of the working own node is not healthy: the group gets no node for any work (from the fix of SRF-022) | fixed: 387341e5e to 7fcffea7e |
| SRF-025 | medium | One replacement that never joins keeps a group whose nodes are all dead down for ever (from the fix of SRF-020) | fixed: norca-platform 44f1ce3, further tries every `repair.retry_after`, 10 minutes to a day |
| SRF-026 | medium | New machines need longer than `join.slow_after` to join: the same work buys again and again, up to the maximum of the group (4 to 16 for work that needs 8; older) | fixed: 387341e5e to 7fcffea7e |
| SRINT-001 | low | With `max_parallel` = 1 and no room on 5 nodes, `job plan` of a system job says 5 updates, a service job says 1 | fixed: 6fd1194d0, no more updates are named than one round makes |
| SRINT-002 | low | A batch allocation that is done while its node is taken for disconnected gets no evaluation and runs twice (older, very rare) | fixed: 4094c2dd8 |
| SRINT-003 | low | `job plan` of a system job searches each update in a list (95 ms at 5000 nodes; from this round) | fixed: a1c2454bc |
| - | none | A system or sysbatch job that waits on a full node counts as demand for new nodes | not a defect: BlockedEvals.Evals leaves both types out before the demand is collected; the test that showed it went past that filter. Two tests guard it now |
| REV2-3 | low | The node scaling uses the datacenter spread of the group or else of the job, the scheduler counts both (found in the review of the fixes of SR2) | fixed: 53b5d1106 |
| SR10-001 | high | A deployment that starts while allocations move takes a full step | fixed: 03fa0b787 |
| SR10-002 | medium | No reserve between the registration and the deployment | fixed: 03fa0b787, 5fa8f585a |
| SR10-003 | medium | Moving what a deployment is starting frees a place of its step | fixed: 03fa0b787 |
| SR10-004 | high | The drainer and the budget take the version that waits for approval | fixed: a314d9e67, b3ffe357f |
| SR10-005 | medium | Disconnected allocations count as healthy for a drain | fixed: 271b7d830 |
| SR10-006 | high | Canaries let all allocations of the running version go at once | fixed: 0c88b056b, bb3856884 |
| SR10-007 | medium | The reserve is lost when a deployment's allocations are moved | fixed: 20b9f4e34 |
| SR10-008 | medium | A drain mark is written without a check of the budget | fixed: 06efc2b9d, 4b24fde33 |
| SR10-009 | medium | A drain does not notice that a sysbatch allocation ended | fixed: f46eb0ae7 |
| SR10-010 | medium | A marked allocation without an evaluation holds a drain for ever | fixed: dbdf54c6a, eb6a0a9e4 |
| SR10-011 | low | An in-place update takes back an eviction | fixed: 13bc547dc |
| SR10-012 | low | With `min_improvement = 0` the rebalancer moves work for ever | fixed: 48604a065 |
| SR10-013 | medium | A drain hangs when an allocation that the servers had stopped ends on its client later (found during the fixes) | fixed: eb35d161b |
| SR10-014 | medium | A scale down during a deployment leaves it running until its progress deadline (found during the fixes) | fixed: 86d876da9 |
| SR10-015 | low | A scale up, the loss of an old allocation and a scale down leave a deployment running until its progress deadline: 5 of 1800 random runs (found during the fixes) | fixed: f9cdac851 |

### Third round (2026-12-25): open list, join retry, batch jobs

The branches of this round: `fix/open-list`, `feat/join-retry-ui`, `feat/batch-jobs`. How batch jobs work now is in [batch-jobs.md](../batch-jobs.md).

| Finding | Severity | Title | State |
| --- | --- | --- | --- |
| OL-001 | low to medium | With `scale_down.selector = "empty"` a node goes although a failed allocation on it waits for its delay and has no other place | fixed: norca-platform, see SRF-006 |
| OL-002 | low | N-A14 reproduced: only in a canary phase, 8 versions later, when the running version was never marked stable | fixed: 28950a532, the versions that run are kept |
| OL-003 | low | A node is held for a waiting allocation that it could not take any more itself; ends with the delay | fixed: aa03b95d4 |
| OL-004 | info | N-A28: after 1 or 2 failures and a long run the series is `5s 10s 15s 25s` instead of `5s 5s 10s 15s` | fixed: 0d8877e68 |
| OL-005 | info | 4094c2dd8 changes what an old log entry with this race becomes; counts only once there are releases | no change |
| - | low | The end of a drain was told twice | fixed: 129867557 |
| - | low | `job validate` and `job plan` did not refuse the `scaling` block of a system job | fixed: 66988f7d7 |
| - | low | Fields without effect in system and sysbatch jobs, and a `count` of 0 in a system job, gave no warning | fixed: 25d32e606, aa5c9aa48 |
| - | low | 14 modified files had no Norca copyright line | fixed: 6565c3e97 |
| JR-001 | high | A stopped node group with a headroom climbs to its maximum, and buys all of it at the first join | fixed: dd73d031b |
| JR-002 | medium | A stopped group takes an equal share of new work from a healthy one | fixed: dd73d031b |
| JR-003 | medium | The work is gone, and the stopped group goes on buying | fixed: dd73d031b |
| JR-004 to 006 | low | A lost status write, a try that was never listed, a clock that was ahead | fixed in norca-platform |
| JR-007 | question | A rolling replacement that stopped does not go on by itself | decided: stays so |
| JR-008 | low | Machines of the old template stop the new one (older) | fixed: norca-platform 99e1dbc, d2302b5: each machine says its template |
| JR-009 | low | Documentation | fixed |
| JR-010 | high | Of two stopped groups one is never tried again (from the fix of JR-001) | fixed: c5fb6cfc6, stopped groups take turns |
| JR-011 | medium | `max_nodes` of a pool was counted in two ways | fixed: a37fa6d96 |
| JR-012 | low | One decision without a stopped group differs, in a pool with `max_nodes` | intended, in the changelog |
| JR-013 | high | A stopped group whose dead nodes are being replaced keeps the turn for good | fixed: fb56d6a01 |
| JR-014 | low | The turn stays with a group whose operator is gone | fixed: ccaa40243, a turn ends after `join.deadline` + 5 minutes |
| JR-015 | medium | A group over its quota breaks off the try of a stopped group when machines take more than about 10 minutes to join; no worse than before the round | fixed: b84af92e7 |
| JR-016 | low | A group that never stopped holds work with nodes that its status calls joining, when its operator is gone (older) | fixed: da79eabda, 0f2c260de |
| JR-017 | low | The oscillation protection also counts nodes that were asked for and never made. When work comes and goes three times within 10 minutes, a stopped group keeps its raised scale for up to 10 minutes longer. No machine is made for it: the next try is `join.retry_after` (at least 10 minutes) away (seen in the lab, about half a minute) | fixed: e30c45953 |
| BJ-001 | high | With `interrupted = "fail"` work that failed by itself is held as interrupted | fixed: 6912d1776 |
| BJ-002 | medium | With "fail" a change of only the count stops running work and starts it again | fixed: 3dbb1fd36, a99a77ec9 |
| BJ-003 | high | With `kill_exit_done` a killed task whose exit is not known counts as done | fixed: 54a75deb1 |
| BJ-004 | medium | With "fail" work that never started is held when the group has a poststop task | fixed: 841f3c79b |
| BJ-005, BC-002 | low | A replacement that was not needed holds the work | fixed: 25af2a69e, 08e8d5ae7 |
| BJ-006 | decision | With "fail" a new version runs work again that failed for good | decided: it does not; f503e6a2b |
| BJ-007 | low | An allocation that its client lost track of; the text of `alloc move` | fixed: 8bca0fb30 |
| BJ-008 | low | With "fail" work kept the older version when the new one came beside a stop | fixed: a99a77ec9 |
| BJ-009 | medium | With "fail" running work was started a second time when a version came while its client was away | fixed: c3bf67b24, a99a77ec9 |
| BC-001 | high | With "fail" stopped work starts a second time when its poststop task fails (from the fix of BJ-001) | fixed: 009317eb4, fdaa313b4 |
| BC-003 | high | Finished work whose poststop task fails counts as stopped and runs again without a delay or a limit, also by default (from the fix of BC-001) | fixed: fdaa313b4, only `interrupted = "fail"` asks how the work ended, and by the order of the events |
| BC-004 | low | The checker of the simulation could miss a replacement made too early beside a poststop task | fixed: b0d8dc5c6 |
| BD-001 | medium | With "fail" work that its client stopped just before a restart counts as running: it is neither held nor done again, and the job stays "running" | fixed: 4cb420526, every state with every event is tested; 6be4cddb6 (simulation) |
| - | medium | With "fail" the reason of a kill was forgotten when the task ran again before the signal: failed work was held as interrupted | fixed: 4cb420526 (found by that table) |
| BD-002 | low | With "fail" the reason of a kill drops out of the 10 events that the client keeps, after 3 restarts within the `shutdown_delay` of the group: failed work is held | fixed: 2e801eecf, the first reason is kept |
| BE-001 | low | With "fail" work that ended well in the `shutdown_delay` of its task is held when a poststop task fails then | fixed: 2e801eecf |
| BS-001 | high | Garbage collection forgets the finished work of a stopped job | fixed: f90404f79 |
| BS-002 | high | "Run again" on a launch of a periodic job takes its parent away | fixed: 4e7774e7c, 8dffab2b1 |
| BS-003 to 010 | medium to low | What API, CLI and UI say of the work, and its cost | fixed: a0ed9f828, 2eaed0fc6, 8dffab2b1, 36b832348, 10293dda6; BS-007 documented |
| BS-011 to 014 | low | Texts | fixed: 1c37681af and the documentation |

### The rest of the open list (2026-12-26)

The branches: `fix/rest-scheduler`, `fix/left-server-name`, `fix/rest-scaling`, `fix/failover-heartbeat`, `fix/stop-after-disconnect` (norca), `fix/rest-scaling`, `fix/operator-clocks` (norca-platform). RS, RV, PV: review of the scheduler fixes; RC, RZ: of the node scaling; RH, RA: of the heartbeats and of `stop_after_client_disconnect`; RL: of the renamed server.

| Finding | Severity | Title | State |
| --- | --- | --- | --- |
| Seed 322171111569 | low | The plan applier refuses a node, and with it the stop of a failed allocation there; its desired status stayed `run` for good. No work was lost | fixed: 16bcd1891 |
| - | medium | While canaries wait, a lost allocation was replaced with a version that was rejected at its gate | fixed: 28950a532 |
| - | medium | A connection between two servers that had a streaming request (logs, exec, monitor, events, snapshot) counted as in use for good, and one with a broken session made streaming requests fail | fixed: b2c62ca80 |
| - | low | A version without an `update` block was placed as part of the deployment of the version before, when that still ran | fixed: aff5edc00 |
| - | low | A canary in a group that is scaled to 0 had the score minus infinity | fixed: ffb307652 |
| RS-001 | medium | The version of the replaced allocation was looked up by its number, and the servers had deleted it | fixed: 776f4af22 |
| RS-002 | medium | All deployments were walked for each group of each deployment | fixed: 3557377e2 |
| RS-003 | medium, test tool | The check of the replacements in the simulation did not know the window of 1 s of the scheduler | fixed: 0ff0ae97a |
| RS-004 | low | A canary that failed beside a refused stop was still counted as a canary | fixed: fb8e6ea39 |
| RS-005 | low | That the place of an allocation is gone was read from its description | fixed: 9343f3d24, field `PlaceGone` |
| RS-006 | medium | Which version a place gets was decided in several places, not always the same way | fixed: 6dd713a90, one rule `placeVersions.of` |
| RV-001 | decision | A version without a canary whose rollout failed is given to lost and added places. Older than the round | fixed with `fix/failed-version-places`, merged 2026-12-26 (60cd039af, 74bc0d3ae) |
| RV-002 | medium | A place without room did not get the version that serves when the canaries failed | fixed: 9ea29c54a |
| RV-003 | low | An update in place joined the deployment of an older version | fixed: 41f398037 |
| RV-004 | low | The version that serves was compared anew for each group | fixed: 93c8fc1f7 |
| PV-1 | info | A promoted canary and the older allocation beside it have one index as long as the group is short of nodes; the count is right. Older than the round | open, harmless |
| RL | high | A server that comes back with its data and a new name was taken out of Raft by its old name | fixed: cc2e1e917 |
| RL-001 | medium | A renamed server that failed was taken out past `cleanup_dead_servers = false` and `min_quorum` (from the fix) | fixed: 3dc8cf3bc |
| JR-018 | medium | A new leader does not know that a node group was refused, and breaks off the try of another group | fixed: e2ca1e98b, `status.refusal` |
| JR-019 | medium | Each new leader begins the waits of the node groups and of `settle_timeout` again; with leaders that change more often than a wait lasts nothing is lowered | fixed: b258dc769, `status.waits` |
| JR-020 | low | The time to join is counted between the clock of the operator and that of the provider: 12 minutes ahead and no slow machine ever joins | fixed: norca-platform dc27b79, 64dbd59 |
| - | low | The heartbeat of a provider and the age of a foreign node were judged between two clocks | fixed: norca-platform 1ce1c31, 19b238d |
| RC-001 | medium | 100 or more nodes that stand by push the other waits of a group out | fixed: 95c7fcb60 |
| RC-002, RC-003 | low | The time without a leader counted as time in which somebody could act | fixed: 0aef730df |
| RC-004 | medium | A new leader lowers a group and counts on nodes that were lost together with the old one | fixed: 0aef730df, 08bf8bf1b |
| RC-005 | low | A group with a wait that lasts writes its status 12 times an hour | fixed: 0aef730df |
| RC-006 | low | A forced garbage collection ends the hold of `settle_timeout` after instances were lost | fixed: 6942b9cbc |
| RC-007 | low | Machines of the new template do not count as failures when they were made for a request from before the change | fixed: norca-platform d2302b5 |
| RC-008, RC-009 | low to medium | A node not heard of was still counted for the pool; `status.nodes[].seen` was also written for nodes that had joined | fixed: 4223ea3c5, 7babff91b, norca-platform ce881bb, ab12646 |
| RZ-001 | medium | A node that the leader has not heard of made another group look too large, so a node in use went | fixed: d1ab9047b |
| RZ-002 | low | A node stays ineligible when the provider names no request | fixed: norca-platform 237faa5; a copied first bootstrap of a request made again stays open |
| - | high | With about 7500 clients or more a new leader could take sound nodes for lost: it waited 5 minutes, and clients were told to wait longer | fixed: d0e1e399c, it waits for twice the interval and the grace |
| - | low | A write of a node that fails was answered as done | fixed: 7846a68c2 |
| RH-001, RH-002 | low to medium | That wait does not count nodes that were removed, or settings that were changed, just before the change of the leader | documented |
| RH-004 | high | `stop_after_client_disconnect` counted from the last heartbeat: when it is shorter than the time to the next one, the client stops sound allocations. Older than the round | fixed: 489a4271f |
| RA-001 | high | The answer to a heartbeat is lost, and the servers find the node lost before the client counts to its end | fixed: 0323683af, a heartbeat never brings the end forward |
| RA-002 | high | The stop on the client waited for servers that cannot be reached (services, leases) | fixed: 0323683af |
| RA-003 | medium | A client that comes back for a moment after the loss counted anew | fixed: 0323683af, it asks for its allocations first |
| - | high | The first setup of the secret store was four Raft entries. When the leader was lost in between, the store counted as initialized and no server could ever unseal it | fixed: 141fa1038, one entry |
| RZ-003 | medium | A setup of the secret store that was held up, while its server lost the leadership and won it again, replaced the store that another call had set up | fixed: 4df55a094, the entry only creates |
| RZ-004 | low | A setup beside a rekey of the shares seal was wrapped by the old shares only | fixed: 4df55a094, the entry names the seal configuration |
| RZ-005 | medium | A rewrap to shares is stored, but its answer is lost with the leader: nobody has the shares. A new region refuses every further rewrap as "in progress". A region with a keyring completes it, and cannot be unsealed after a restart; a second rewrap before that heals it. Older than the round | fixed with `fix/rewrap-shares-answer` and `fix/rewrap-shares-confirm`, merged 2026-12-26 (6d8a4e695, 41ff6de12): a rewrap to shares begins when whoever asked for it confirms that the shares arrived, so an answer lost anywhere changes nothing |
| RZ-006 | low | A setup of the secret store that is refused because the seals changed meanwhile answers with a 503 whose text speaks of a check index; the next call works. One more try in `initSecretCore` would hide it | open |
| - | low | `putSecretStoreBlob` writes without a condition: beside a restore it can leave a value of the store of before, and the store does not open, or a new one is refused. Found by reading | open |
| - | low | A restore writes back the seal configuration that it read at its start. When a rewrap completes during the restore, the old seals come back while the keystores have only the new ones. Found by reading while RZ-005 was fixed; was so before | open |
| - | low | The test `TestEncrypter_SignClaims_WaitsForKey` can end while its own goroutine still writes the key file ("TempDir RemoveAll: directory not empty"). A flake of the test only | fixed (ac9f74f38, merged 2026-12-26) |
| RA-006, RA-007 | low | The count was stored after the last allocation, and a slow disk held it up | fixed: 0323683af |

### The first blocks of the code review (2026-12-26 to 2026-12-27)

The fixes of the findings of B01 to B07 are in the files of the blocks ([index](INDEX.md)). They were merged with norca #71 and #72. The rows here were found beside them.

| Finding | Severity | Title | State |
| --- | --- | --- | --- |
| RA-015 | low | Of two quick updates in place the watcher of the heartbeats on the client could leave out the second | fixed: 420c640705 |
| RA-016 | high | Release builds wrote internal fields of an allocation into the JSON of the API | fixed: e9138b4c95 |
| RA-017 | low | A heartbeat that came while the leader wrote the node down gave the client a new time | fixed: 033c5c26a3 |
| - | high | Task names that are no directory of the task's own were accepted | fixed: d8e6c47495 |
| - | high | The files of a template were read and written by path | fixed: 0d77a34a6f |
| - | medium | A copied command file did not work when `alloc_dir` is reached through a link | fixed: 986659f6b9 |
| - | medium | A rotation of the audit file that failed refused every access to a secret | fixed: 7b6f3561b8; half a record after a failed write: fa38789c87; counter of the failures: d7744bccc7 |
| - | low | `norca var put` crashed on a repeated key and on a JSON number | fixed: 137cabbd8c |
| - | medium | A server did not start when its metrics store could not be opened | fixed: bf0cbb067b |
| - | medium | After a reload that distrusts a CA a connection of the bus could stay that was being made at that moment | fixed: 4d295984bf |

### The medium findings of the first blocks, and B10, B12, B13 (2026-12-27)

The fixes of the findings are in the files of the blocks ([index](INDEX.md)). The rows here were found beside them, most by the tests that took the place of the old end-to-end tests (`norca/e2e`, removed: 9586ef47f2).

| Finding | Severity | Title | State |
| --- | --- | --- | --- |
| - | medium | A drain stopped a CSI plugin before the volumes of the node were released | fixed: 9932bd7159 |
| - | high | A client that was killed while it started a task ran the task a second time beside the first | fixed: 171df3d1b1, e8f7d62589, df67e3e79f |
| - | medium | A client went on with the cached rights of a token that a server had refused | fixed: 62c2d33c66 |
| - | medium | A refused credential was answered with 500 at some endpoints | fixed: 8863bc0568 |
| - | low | An update of a job could take over the stored source of an older version | fixed: 587b13e80b |
| - | low | `alloc logs -f` and `operator debug` did not end with their streams | fixed: e507791b66 |
| - | low | Two checks of one name in a service of a group were accepted | fixed: 2b5fefc504 |
| - | low | `job plan` did not show another order of the templates | fixed: aeecb596eb |
| - | low | A network policy whose name ends in `/status` was answered with the status of another one | fixed: 0bc30c3ee8 |
| - | low | The port that the DNS server chose for itself could be in use over TCP | fixed: 9453cefc56 |
| - | medium | A reload of the TLS settings left the HTTP connections open whose client certificate is not accepted any more | fixed: 702abe2aa0 |
| - | medium | `drain_on_shutdown` with `ignore_system_jobs` did not wait for the CSI plugins that run as system jobs | fixed: 2dbdfcedf4 |
| - | low | The `~/.netrc` of the user of the client was read for artifacts | fixed: 91b9b90a0e |
| - | high | A `raw_exec` task with certain names ran in a cgroup of another name, or did not start (cgroups v2) | fixed: bbdd03a2f5 |
| - | medium | A git artifact without a branch did not work with the default destination, and a failed download left files that spoiled the next one | fixed: 21ca8797bb |
| - | medium | Every git artifact failed when the user of the client had a `~/.gitconfig` | fixed: 9b4d87e635 |
| - | medium | Tasks of `exec` and `java` could use swap without a limit on cgroups v2 | fixed: db211c05d4 |

### The blocks B11 and B14 to B25 (2026-12-27)

The fixes of the findings are in the files of the blocks ([index](INDEX.md)). The rows here were found beside them, or follow from a decision.

| Finding | Severity | Title | State |
| --- | --- | --- | --- |
| - | medium | A failed allocation of a `system` job was tried again only at the next evaluation of its job | fixed: a3c7918023 |
| - | medium | Regular expressions, filters and patterns of a request had no limit for the work that they need | fixed: 355f8f48fe, 13c29be635, 6327ed0988, b0ac4fe8ab |
| - | low | A job that the servers refuse was answered with 500 | fixed: 54b6872e3e, 2b25dc1890 |
| - | low | `job revert` did not print the warnings of the servers | fixed: b34702f6b1 |
| - | medium | `job status -verbose` ended with a panic when a group of an older version is gone | fixed: fa78aa212e |
| - | medium | A node could be kept away from its own allocations by a network policy | fixed: 73855ee8d6 |
| - | medium | The network policies of a client and the firewall of the deployer used a table of the same name | fixed: 5cb08eebe9 |
| - | low | The tests of the exec and raw_exec drivers did not run on a pull request | fixed: e413f1d061 |
| - | low | An autoscaler plugin that starts too slowly gave a wrong error | fixed: d6ce431fc3 |
| - | low | The operator could not limit a metric source of the autoscaler to some namespaces | fixed: 73d2616029 |
| - | low | The rebalancer accepted an interval of any length | fixed: 2a0f612ac5 |
| - | low | Deleted evaluations, allocations and deployments gave no event | fixed: b38b6d87c0 |
| - | medium | exec, java: root had a capability that few tasks need | fixed: 3b159f8e61 |
| - | medium | exec, java: the directory of the configuration of the agent was visible in the chroot | fixed: 0041e9d3dd |
| - | medium | Two tasks could get the same dynamic user after a restart of the client | fixed: 641e378cf8, 0cba067945 |
| - | medium | A file in the directory of a task belonged to its dynamic user only after the start | fixed: 0e33d05c86 |
| - | medium | The stop of a task could wait for ever for its executor | fixed: d37d940541 |
| - | medium | docker: GPUs of the node could be used without the scheduler | fixed: d1430ff3cf, b91763d75e, 684faad2da |
| - | medium | docker: the operator could not limit the domain accounts of Windows tasks | fixed: 38a68119e5 |
| - | low | B08-019, open in the first round: the events of an ACL auth method had a secret of its identity provider | fixed: 0f474896f5 |
| - | medium | A task could have the group of root although nobody named or allowed it | fixed: 539e1c95d7 |
| - | medium | exec, java: root had more capabilities that few tasks need | fixed: 333bb408bf, 7c7d6d6bc8 |
| - | low | The agent did not warn for every secret in a directory that it shares with others | fixed: 8c4e22e050 |
| - | medium | The data of an allocation could move to its successor while its tasks still ran | fixed: 33fa56d46d |
| - | medium | A migration of data that was interrupted was not made again | fixed: 31487e007f |
| - | medium | exec2: a task without a `user` could not use the files that it had kept from the allocation before ([design](../dynamic-users-and-kept-data.md)) | fixed: 92b7f22db8 |
| - | low | Nothing told that the clock of a client or a server is off; the leader warns now | fixed: b433edb807, 8b335efda3 |
| - | low | A caller that was not the node could write its events | fixed: d5209f44a9 |
| - | low | The client read the ID of an allocation for its network policies without the lock that an update holds | fixed: 1bd37556e8 |
| - | low | Seven tests failed now and then by timing or by chance | fixed: 7b09580825, 2d6dd83b60, 1e70f894b5, 206ff9e118, a175809f0e |

### The low findings of the blocks (2026-12-28)

The fixes of the low findings are in the files of the blocks ([index](INDEX.md)). Open are those of B03 and B05 and B13-012. The rows here were found beside them.

| Finding | Severity | Title | State |
| --- | --- | --- | --- |
| - | medium | A long rekey of the variables kept more in the state than its next step needs | fixed: 70049d562d |
| - | low | The kind of an error of a driver plugin was lost on its way when the error was wrapped | fixed: 42d443b016 |
| - | low | Servers on Windows did not warn about a numeric user without a group | fixed: 45899b3147 |
| - | low | One test failed now and then by timing | fixed: d96b05c3f4 |
| - | low | `Variables.Create` of the Go API replaced a variable that exists | fixed: 907b9f3124 |
| - | low | A negative number of reschedule attempts was accepted | fixed: d03d55c907 |
| - | low | Rigger refused a gate on a service that another group of the job brings up, though the servers accept it | fixed: c637ab7cb9 |
| - | low | docker: an exec session whose input was still open at the end lost the exit code of its command now and then | fixed: 7c9a990102 |
| - | medium | The task of a stopped allocation stayed `running` when the agent started again before the allocation had ended | fixed: 458c75ea0d |
| - | medium | csi: the volume of a lost node was free only after minutes | fixed: e65fe804bb |
| - | low | autopilot: a standby took the place of a voter before `standby_failover_after` | fixed: 7001131482 |
| - | medium | autoscaler: a node whose machine is deleted was chosen to go, and no node of the group could go then | fixed: 6e12c787ef |
| - | low | `norca job stop` ended with 1 while a deployment ran | fixed: 6fa3149dd6 |
| - | low | raw_exec: the memory of a task had that of the executor | fixed: 572688811e |
| - | medium | The processes that collect the output of a task ended with their client | fixed: 1ccf9d29e1 |
| - | medium | The start of a client outside every cloud took so long that the node could count as down | fixed: 2552cddabd |
| - | medium | norca-platform: a node that still starts was counted neither as ready nor as joining, so one machine too many was ordered | fixed: norca-platform 9b504e7 |
| - | medium | qemu: a VM with `accelerator = "kvm"` did not start on cgroups v2 with a client that runs as root | fixed: bd111e3381 |
| - | low | keyring: after two rotations of the root key in a short time the key of the mTLS CA stayed with an old root key for up to a minute | fixed: 01515aef72 |
| - | high | raft store: entries of a failed write could stay in the store | fixed: 579921971b |
| - | high | servers: a leader whose disk hangs stayed the leader, and the region took no changes | fixed: b565a4729e |
| - | medium | servers: a server that was leader again at once could answer reads before its state had caught up | fixed: 7ffd3d255e |
| - | high | raft library: a follower that refused one request got no more entries; an old leader could confirm itself for a read | fixed: 08786470a0, raft v1.8.0-norca.2 |

## Decisions

| Question | Decision |
| --- | --- |
| SR0-007 room of a stopped allocation | It is free when the client reports the end. A quota is freed at the stop. |
| SR1-007 `reserved.cores` | The MHz of these cores are taken off, and the cores leave the shared pool. |
| SR4-010 `task_max.memory_max` | Without `memory_max` the `memory` of the task counts. |
| SR5-008 scale down | The index decides for migrating and lost allocations; a failed one goes first. |
| SR5-032 delays after a long run | After a run longer than `max_delay` the delays start again at the first value. |
| SR5-035 scores after a reconnect | No change. |
| SR8-015 policy on a `sysbatch` job | No built-in policy with checks on such a job. |
| SR8-023 age of a point | A new option, 5 minutes by default. |
| SR3-006 `migrate.max_parallel` at a preemption | It counts over all nodes of an evaluation. The old behaviour and its defect are described under "Measurements", SR3. |
| Few nodes report | A scale down needs reports of half of the allocations; the hold is recorded from time to time. |
| Allocations that gave up, after a purge | They do not count for the new job. |
| Finished batch work and a new version | It stays done when the tasks are the same, also over `job stop` and `job run`; `job run -rerun` does all again. |
| Failed batch work under `interrupted = "fail"` | A new version does not start it. Changed tasks, `-rerun` or `job eval -force-reschedule` do. |
| `count = 0` of a system job | A warning, no refusal. |
| `max_failures` of a node group reached | One node is tried again every `join.retry_after`, 10 minutes to a day, 1 hour by default. |
| A failed new version without a canary, for lost and added places (RV-001) | Stays in this round; changed later on a branch of its own. |
| `stop_after_client_disconnect` beside a drain, a preemption or an update while the client is cut off (RA-009, RA-012) | Stays in this round, documented; changed later on a branch of its own. |
| A rolling replacement that stopped, nodes that join but cannot run the work | No timed retry; the second is decided separately later. |
| Parsing of job files for a request (B06-017, B06-018) | In a process of its own; its limits are settings of the server. |
| Values that are not UTF-8 (B03-002) | Refused for secrets and for variables. |
| Docker mounts that a link leads out of the directory of the task | Refused, also with `volumes.enabled = true`. |
| Metrics store that cannot be opened | The server starts without it, with an error in the log. |
| Free space on the disk of the state | Below 256 MiB an agent does not start, below 1 GiB it warns. |
| Raft store on Windows servers | They stay supported; Badger syncs its files there too. |
| A panic of one RPC request | It ends that request only. A panic while the Raft log is applied still stops the server. |
| Integers above 2^53 in jobs, objects and claims (B06-007) | They keep all their digits. |
| Version of a pre-release (B05-009) | The full name, everywhere. |
| Generated protobuf files (B05-001) | The versions of the generators are pinned, and a workflow compares the output. |
| CSI plugins in a drain | They stay until the claims of the node are released, at most until the deadline of the drain. |
| `namespace=*` in event streams and lists (B12-002) | What lies in the namespaces that the token may read. |
| Bus without ACLs, with TLS for RPC (B12-011) | A client needs a certificate of the CA. |
| Runs of periodic and dispatched jobs in the metrics store (B12-009) | They count as their parent job. |
| A bus that starts slowly or stops (B12-007, B12-008) | The server starts without it; the state of the bus shows it. |
| Full disk under the log files of a task (B13) | The task runs on, its output is dropped. |
| Calls to CSI plugins (B13) | Three tries at most, only when the plugin is not there or gives no answer; a mount ends after 5 minutes, and a stop ends it at once. |
| Logs of docker after a break | Rather a line twice than one that is missing. |
| JWT methods without `BoundAudiences` (B10-020) | A token that names an audience is refused. |
| Unknown keys in the configuration of an agent (B10-010) | They stop the start in every block. |
| A reload of the `tls` block (B10-007) | All settings are applied, or none. |
| Licences of npm packages | MIT-0 is allowed. `glob` 7.2.0 is an exception: CC-BY-SA-4.0 covers its logo only. |
| Open HTTP connections at a TLS reload | Each is checked again as a new handshake would be, and closed when it is refused. |
| A failed allocation of a `system` job | It is tried again on its node after a wait that grows from 30 seconds to an hour (a3c7918023). |
| Defaults of `metrics_store` | They stay. The documentation says how much disk a week of node metrics takes. |
| Deletion of a namespace with secrets, secret engines or external services (B15-012, B16-001) | Refused. `norca namespace delete -purge-secrets` deletes them with it, after a question. |
| Record of a restore (B15, B16) | It stays in the state after the restore. |
| One-time tokens in a snapshot (B15-017) | They are in it. |
| Deleted evaluations, allocations and deployments | Each gives an event with its ID. |
| Kept counts (`PreserveCounts`, B11-006) | Policies and quotas decide on the kept count. What the stored job already breaks is let through with a warning when the job asks for no more; asking for more is refused. A scale down is always allowed. `job revert` has no switch for the counts. |
| The two checks of a quota | They stay two: one at the submission, one in the scheduler. |
| Names in DNS (B17-019) | Upper and lower case are the same. |
| Network policies after a reboot of a node | The client keeps the last rules and applies them until the servers answer. |
| HTTP checks (B20-008) | The path names no host, and a redirect is followed only within the service. |
| `env` and `meta` of a task (B20-010) | They do not refer to each other. `job run` warns. |
| `meta` and `address` of a Consul service (B20-003) | The servers check them when the job is submitted, the client checks what comes from a variable. |
| Signatures of backups (B19-010) | An option of the servers, off by default. |
| A backup that lacks a key (B19-018) | It is `partial` with the IDs of the keys, and sends `BackupFailed`. |
| A full restore (B19-010) | The approval holds for the manifest that was shown, by its checksum. |
| Metric sources of the autoscaler | An `apm` block can list the namespaces that may use it. |
| Checks of a scaling policy (B21-002) | At most 20. |
| Tasks of `exec` and `java` that are not root (B22-001) | They have only the capabilities that `cap_add` names. The chroot consists of read-only mounts of the directories of the node, no copies. |
| Root in `exec` and `java` | It has the capabilities for mounts, devices and boot only when `cap_add` names them and the operator allows them. |
| Dynamic users and kept data | The user of a task goes along with its files. The ways that were compared, and the rules, are in [dynamic-users-and-kept-data.md](../dynamic-users-and-kept-data.md). |
| `user = "root"` with `exec2` (B22-004) | Refused by default. With the consent of the operator root has no capabilities. |
| PID and IPC namespaces of the host (B22-013) | Only with an option of the operator. |
| Variables that say where a task lies and who it is (B22-003, B22-019) | Only the client sets them. |
| Script checks of `exec` | They run as the user of the task. |
| `user` of a raw_exec task on Windows (B22-028) | It stays without an effect, and is documented. |
| Namespaces, devices and security options of a Docker task (B23-003, B23-004, B23-005) | Namespaces of containers of the same allocation only. Devices, seccomp profiles and options that loosen the isolation need `allow_privileged` or a list of the operator. |
| `memory_hard_limit` (B23-019) | At most `memory_max`, or `memory` without it. |
| GPUs in Docker | The driver says which GPUs a container sees: those that the scheduler gave it. |
| A client that lost the state of an allocation (B24-001, B24-006) | It stops what is left of it and starts it again on the same node. When the driver cannot tell what is left, the allocation fails with an event. |
| Results of checks after a restart of their task (B24-002) | They start again. |
| `min_healthy_time = 0` (B24-008) | Healthy as soon as all tasks run and each check has passed once. |
| A panic in a loop of the leader (B25-004) | It ends that pass only: log, status and a counter, and the next pass tries again. |
| Interval of the rebalancer | At least 30 seconds. |
| Clocks of a cluster (B25-002) | They have to be synchronized; that is the duty of the administrator. No part of Norca works around it. The leader warns when one differs by more than a second; this limit is no setting. |
| Size of patterns and filters | Fixed limits, no settings. |
| Status of a refused job | 400, 403, 404 or 409 by the reason; 500 only for a failure of the servers. |

## Open

Found during the fixes and the reviews of the fixes. None is a loss against the code before the fixes, except where it says so.

| ID | What |
| --- | --- |
| N-A12 | After a scale down a disconnected allocation keeps the place of one that is lost, until its time is over. **Fixed:** a512e3eed, 11132766e. |
| N-A14 | Two allocations of one name after more than 6 versions during a canary phase or a gate: the servers keep 6 versions. **Fixed:** 28950a532. |
| N-A15, N-A21 | At a gate one more than the count can run after several changes of the count while a client is away. **Fixed:** 976de9282, bc17e1f2d. |
| N-A16 | After a scaling to a lower count and back, a lost allocation of the older version starts again at a gate. **Fixed:** 7fd280391; not for a count of 0 and back by versions before an evaluation. |
| N-A17 | A missing index above the lowest free one is filled first; the count is right. **Fixed:** 43a8d6c3e; not with `per_alloc` volumes. |
| N-A19 | After a change of the `reschedule` block the delays go on from those of the block before. **Fixed:** e21c2fca4. |
| N-A20 | A deployment stays `running` after the count was raised while it ran, until the next evaluation. **Fixed:** d8d9bac67. |
| N-A24, N-A25 | At a gate: a failed allocation of a group that was removed or set to 0 and back before an evaluation starts again; a lost one of a job that was stopped and started before an evaluation is not placed until the approval. **Fixed:** N-A24: 6608d9668; N-A25: 7fd280391, as N-A16. |
| N-A26 | Batch: with a lower count a complete allocation counts, and one that works is stopped. **Fixed:** 37138060b. |
| N-A27 | More than 50 `per_alloc` volumes that exist but cannot be used: one that fits may wait for the next evaluation. Before the fixes every one was tried, at a cost of seconds for each evaluation. **Fixed:** f13046b20; f68c8cefe: the limit stays for more than 50 volumes with different topologies, each reachable from more than 100 nodes. |
| N-A28 | Fibonacci: after a long run while the delay is still the first value, the next one is one step too long, once. **Fixed:** 0d8877e68. |
| N-A29 | A replacement that is stopped on a node that is down shows as running until the next evaluation of the job. **Fixed:** 944acff3e. |
| N-M5 | A `per_alloc` CSI volume in use: its release does not wake the job when another volume of the group failed first. **Fixed:** a5c934cff; f68c8cefe. |
| N-M7 | The autoscaler does not count a batch allocation that finished while its client was away, for the quota ceiling. **Fixed:** 1366e185d. |
| N-B10 | `norca job restart -reschedule` of a system job stops an allocation before it finds that the token may not evaluate. **Fixed:** 3ace3e87b. |
| N-C6 | Around a change of the leader the wake-ups for `colocate`, preemption and `memory_max` can be lost. **Fixed:** 62f17ce08, 6755aa8bb. |
| SR1-012 | A score of NaN when all CPU or memory of a node is reserved; not reachable. **Fixed:** f98d9725f. |
| N-A4 | The recorder of the simulation can shrink a finding to another cause. Test tool only. **Fixed:** 12a527c87. |
| Seed 821917 | A failed deployment: the replacement shows the last good version, which differs only in the count, until the next evaluation. About 1 of 3000 seeds. **Fixed:** 28950a532. |
| Seed 322171111569 | A finding of the simulation shape `batch`, the same on 701d19ca3; not looked into. **Fixed:** 16bcd1891. |
| RV-001 | A new version without a canary whose rollout failed is given to allocations that are lost or added afterwards. **Fixed** with `fix/failed-version-places`, merged 2026-12-26 (60cd039af, 74bc0d3ae): the places get the newest version that served, and the failed deployment of the current version is not collected. The counts of a drain and of a disruption budget follow that version too (`fix/drain-counts-failed-version`, merged 2026-12-26, 3426821d0): with the count of the failed version the budget allowed nothing for good. The places that are filled beyond it count as well, otherwise a drain with `max_parallel = 1` took 3 of 3 working allocations at once. |
| RA-004, RA-005 | `stop_after_client_disconnect`: a suspended machine, or a clock set back while the client is down, lengthens the count on the client. RA-005 is **closed** 2026-12-26: the clocks of a cluster are synchronized (chrony or the like), that is a requirement, and it is documented. RA-004 is no matter of the clock sync: the count runs on the monotonic clock, which stands still while a machine is suspended. A pause shorter than `heartbeat_grace` is covered by it. |
| RA-008 | The node comes back, asks for its allocations and is cut off again before a plan from its down time is applied: two can run. Milliseconds, seconds for thousands of allocations. The place is the plan applier. **Fixed**, merged 2026-12-27 (14dabeb4d7): the applier drops such a stop, and the scheduler looks at the job again. |
| RA-009, RA-012 | While the client is cut off and not yet found lost, a purge, `down` by hand, a drain, a preemption or a destructive update replaces the allocation without the wait: two can run. Older than the round, documented. **RA-012 fixed** (drain, move, preemption, update) with `fix/replace-while-cut-off`, merged 2026-12-26 (0049f5ccb): the place waits for the end that the client reports, and an update stops the old one only when the new version has a node. RA-009 (purge, `down` by hand) stays: the client counts from its next failed heartbeat, the servers from the change. Documented: stop the machine first. |
| RA-011 | `stop_after_client_disconnect` is shortened while the client is cut off: the servers count the new time, the client the old one. Older than the round. **Fixed**, merged 2026-12-27 (420c640705): the servers wait for the longest time that the client may still have. |
| RA-013 | `failoverTTL` does not count nodes that were purged just before a change of the leader. Matters from about 7500 nodes. |
| RA-014 | After a restart of the client an allocation with one failed task is not counted any more while others still run. **Fixed** with `fix/stop-after-partial-failure`, merged 2026-12-26 (6b6bdd45b): it has ended when no task runs or is still to start. |
| RZ-002 | A request that is made again after all its machines were lost has the same number and names, so a node with a copy of the first bootstrap is made eligible. |
| Clocks | `-zone-ttl` (acme, dnsrecord) and `-class-ttl` (loadbalancer) compare the clocks of two machines: no issue with synchronized clocks, which are a requirement. A node without `norca.request` is judged by the times of the provider. |
| Drain simulation | The simulated drain of one allocation of a job with 50 groups and 2000 allocations takes 1.24 ms, 0.66 ms before the version rule (RS-006). |
| Orphans | They stay when the leader of the operator changes more often than every 15 to 20 minutes. |
| Heartbeat write | When the write that marks a node as down fails, the node looks ready for good. Seen by reading. **Fixed** with `fix/node-down-write`, merged 2026-12-26 (bf03f279b). |
| Renamed server | With `cleanup_dead_servers = false`: a server that leaves on purpose under its new name while its old one is still failed (up to three days) stays a voter, until `server force-leave` of the old name or `operator raft remove-peer`. |
| CDC reader | In the first second after the bus of a region starts a reader gets `no responders` and has to ask again. |
| Quorum | `server force-leave` of several failed servers takes each out at once; only autopilot keeps `min_quorum`. |
| Very large regions | With 10000 clients and a new leader every 6 minutes a lost node is never found, and with one every 5 minutes no group is lowered. Calculated. |
| Tests | Under heavy load (TestSecretStore_LeadershipLoss, 50 of 60 runs, TestOperator_RaftRemovePeerByAddress_ACL and TestRPC_ConsistentRead are mended: `78c00b91c`, `265aff774`): TestWatcher_AutoPromoteDeployment, TestAutopilot_StandbyFailover. |

Fixed after the merge: N-A23, a disconnected allocation that stayed `unknown` after its time was over (merged 2026-12-23, norca 87600dd9f).
Merged 2026-12-23 too: N-A31, no evaluation waited for the end of `max_client_disconnect` of a system job (norca c5dcc8650); N-A30, the replacement of a disconnected allocation got an index above the count (norca f7535eb47); N-A32, a disconnected allocation was not replaced while a version with a lower count waited for its approval (norca dfc9ceb3d). A count of 0 while all clients are away waits for the approval only when a client is back; nothing is stopped before it.

## Measurements

What the fixes changed, in numbers. Each entry names the state before and after, and how it was measured, so that it can be repeated. The commits named here are those that were measured, on the branches of the single areas; the joined branch `fix/scheduler-round2` holds the same changes under other names, which stand in the tables of the findings.

### Spread: nodes used (SR2-001, 002, 004, 005, 006, 008, 011)

Before: 8fe8933bf (main dfc9ceb3d with the tests of the review). After: 0481d17f7. 60 nodes with 90 other allocations, mean of 30 random clusters. "Most" is the largest number of instances on one node, "gap" the difference between the fullest and the emptiest datacenter. Where one value stands, nothing changed.

To repeat it: `NORCA_SCHED_NODES_USED=1 go test ./scheduler/ -run TestSpread_NodesUsedTable -v` (e40c44040; for the old code copy `scheduler/spread_nodes_test.go` into a checkout of it). `TestSpread_NodesUsed` keeps the result from getting worse in every test run.

| Job | Instances | Nodes used | Most | Gap |
| --- | --- | --- | --- | --- |
| no spread, 1 datacenter | 5 / 10 / 30 | 5.0 / 10.0 / 28.7 | 1.0 / 1.0 / 1.8 | |
| even spread, 1 datacenter | 5 | 4.9 -> 5.0 | 1.1 -> 1.0 | |
| | 10 | 5.2 -> 10.0 | 2.8 -> 1.0 | |
| | 30 | 4.2 -> 21.0 | 9.1 -> 5.3 | |
| even spread, 3 datacenters | 5 | 5.0 | 1.0 | 1.0 |
| | 10 | 8.0 -> 10.0 | 2.3 -> 1.0 | 1.0 |
| | 30 | 20.4 -> 23.9 | 5.3 -> 3.7 | 0.9 -> 0.0 |
| the same, one datacenter busier | 5 | 5.0 | 1.0 | 1.0 |
| | 10 | 9.2 -> 10.0 | 1.8 -> 1.0 | 1.0 |
| | 30 | 22.0 -> 24.2 | 4.6 -> 4.1 | 2.0 |
| targets 34 / 33 / 33 | 5 / 10 / 30 | 5.0 / 10.0 / 23.9 | 1.0 / 1.0 / 3.9 | 1.0 / 1.0 / 1.1 |
| affinity to one datacenter | 5 / 10 / 30 | 5.0 / 10.0 / 17.5 | 1.0 / 1.0 / 7.3 | 5.0 / 10.0 / 30.0 |
| even spread and that affinity | 5 | 5.0 | 1.0 | 1.0 -> 1.2 |
| | 10 | 10.0 | 1.0 | 1.0 -> 1.3 |
| | 30 | 26.3 -> 25.7 | 3.2 -> 3.5 | 3.5 -> 4.9 |

Instances in the three datacenters after the evaluation, 40 nodes each, 3 seeds. "First version" is 5aafa1bf9, whose formula was corrected after the independent review (c1489df1c):

| Load of the datacenters; instances there; new ones | Before | First version | After |
| --- | --- | --- | --- |
| 50/50/0 %; 20, 1, 0; 9 | 20/10/0 | 20/10/0 | 20/6/4 |
| 70/70/0 %; 20, 5, 0; 15 | 20/19/1 | 20/18/2 | 20/12/8 |
| 50/50/0 %; 100, 20, 0; 60 | 100/59/21 | 100/40/40 | 100/44/36 |
| 30/60 %, the third with 20 goes down; 20, 20; 20 | 20/40 | 23/37 | 28/32 |
| 50/70 %, the third with 20 goes down; 20, 20; 20 | 20/40 | 26/34 | 29/31 |
| 30/60 %, the third is full and has 3; 20, 20; 20 | 30/30 | 20/40 | 28/32 |

What is not better, or worse:

- In 42 of 2203 random clusters the instances are clearly less even than before, see the next table.
- With an even spread 30 instances still use fewer nodes than without one (21.0 and 28.7 in one datacenter), since the penalty for a second instance on a node is one part more of a mean.
- Beside an affinity to one datacenter the spread is less even than before (gap 4.9 and 3.5): its score has a limit now, so that the affinity counts too.
- A little less large work fits after instances that are kept apart, mean of 12 seeds on 50 nodes: 42.1 -> 39.8 large instances after an even spread at 60 % load, 15.0 -> 12.8 after `separate` over the rack at 80 %. In 195 comparisons of old and new code up to 95 % load the same number of instances was placed.
- A new simulation that is asked about a single target node takes 0.35 and not 0.08 ms (1000 nodes); no difference with 1000 targets.

Third version of the formula (89c29ec42). With the second one several full datacenters with different small counts still pressed the others together: 20/20 instances at 30/60 % load, three full datacenters with 1, 3 and 5, 20 more gave 0/20, where the old code gave 10/10. Now 8/12, the same as without the full ones.

3000 random clusters (seeds 0 to 2999): 2 to 6 datacenters of 12 nodes, at least 2 usable, the others full, down, not eligible or filtered by a constraint; 1 to 40 new instances. "Misplaced" is the part of the new instances that is not where the most even result has them. The ideal is the same cluster without the unusable datacenters. "Clearly" is more than a quarter and at least 3 of the new instances.

| What | Before (8fe8933bf) | Second version (0481d17f7) | Now (89c29ec42) | Ideal |
| --- | --- | --- | --- | --- |
| misplaced, 1217 clusters with unusable datacenters, no affinity | 31.7 % | 16.6 % | 7.9 % | 6.6 % |
| the same, up to 12 datacenters (730 clusters) | 41.1 % | 24.1 % | 10.5 % | |
| mean over the 986 clusters in which all are usable | 0.122 | 0.084 | 0.085 | |
| clearly worse than before, of 2203 | | 170 | 42 | |
| clearly better than before, of 2203 | | 360 | 397 | |
| instances on the preferred datacenter, 797 clusters with an affinity | 64.5 % | 80.1 % | 74.9 % | |

None of the forms with a limit that were tried is nowhere worse than the old code; the best have 39 to 42 of 2203. In 20 of the 42 the unusable datacenters play no part: the score has a limit now, so bin packing counts against it. In the other 22 full or filtered datacenters take a part of the range. The worst one: 70/0 % load, 16/0 instances, three full datacenters with 2, 3 and 1, 27 new: 6/21 before, 24/3 now, 9/18 ideal. The limit is named in the change log.

The independent review measured it with a generator of its own, whose 2400 clusters are harder: 28.2 % misplaced before, 24.3 % with the second version, 12.3 % now; clearly worse than before in 143, clearly better in 646. Clearly worse are 2.5 % of the clusters with one spread, 5 % with weights of 70 and 30, 10 % with 13 to 24 values and 11 % with two equal spreads. In 40 simulated regions at 85 to 97 % load 2 of 3667 evaluations met the bad case, two or more full racks with different counts.

A variant that was not taken: the steps add up to 4 and not to 2. Misplaced falls to 7.5 % and clearly worse to 48 of 2400, but the part of the instances on the datacenter of an affinity falls from 74 to 65 %, and one move of the rebalancer can lose up to 4 points (`max_score_loss`).

### Spread: time of the placement (SR2-015)

`BenchmarkServiceSched_Spread`, 4 CPUs, placements only, one run of each: differences below about 20 % say nothing. Before: the commit before ebe623b41, with the other fixes of SR2.

| Nodes, instances | Spread over the datacenter, before | After | Spread over the node ID, before | After |
| --- | --- | --- | --- | --- |
| 1000, 100 | 93 ms | 90 ms | 149 ms | 87 ms |
| 1000, 200 | 359 ms | 314 ms | 795 ms | 351 ms |
| 1000, 400 | 1.42 s | 1.37 s | 4.98 s | 1.40 s |
| 1000, 800 | 5.8 s | 5.5 s | 35.4 s | 5.6 s |
| 5000, 100 | 120 ms | 96 ms | 150 ms | 87 ms |

A job without a spread, 8fe8933bf against 70b830df6, median of 6 values of 30 rounds each: 13.8 and 12.1 ms (1000 nodes, 100 instances), 26.1 and 22.7 (200), 52.3 and 44.2 (400), 106.7 and 98.0 (800), 19.4 and 18.6 (5000 nodes, 100). The ranges overlap: no loss, and no proof of a gain.

### Change of the leader (N-C6 and the node, allocation and quota changes after it)

Jobs that still wait after something that they need changed while the tracker of blocked evaluations was off, `TestBlockedEvals_ChangedBeforeRestore`: 20 of 20 cases before, 0 of 20 after (42251a6ea, adb4b6dc1).

The price, `BenchmarkBlockedEvals_Restore`: state only, 10000 nodes in 5 pools of 4 classes, 200000 allocations, 5000 blocked evaluations, 4 CPUs, 5 rounds, after adb4b6dc1.

| Since the evaluations were written | Time of the restore | Evaluations tried again |
| --- | --- | --- |
| nothing changed | 0.16 s | 0 |
| one node changed | 0.21 s | 1000 (its pool) |
| one allocation ended | 0.23 s | 1000 |
| all nodes of one pool changed | 0.22 s | 1000 |
| all changed | 0.16 s | 5000 |
| each node a class of its own: nothing / one node / all changed | 1.9 / 1.7 / 0.19 s | 0 / 1000 / 5000 |

One try without room took 0.16 s with 2000 full nodes and 0.83 s with 10000. An estimate, not measured: 5000 tries on 24 schedulers take about 35 s with pools of 2000 nodes, about 3 minutes in one pool of 10000.

### Reconciler (N points, SR5-101 to 115)

Before: dfc9ceb3d. After: 47870d2c2. The same test files on both sides. The shares are of random cases that are made to be nasty, with many changes in a short time, not of real clusters.

| What | Inputs | Before | After |
| --- | --- | --- | --- |
| Batch work done twice | model of the reconciler, batch, seeds 1000-1699 | 119 of 700 | 0 |
| Batch work that nobody goes on with | the same | 5 of 700 | 0 |
| A group stays short, no evaluation comes | model, deployment, seeds 1000-1699 | 50 of 700 | 0 |
| Replaced too late | the same | 6 of 700 | 0 |
| A deployment hangs | the same | 1 of 700 | 0 |
| Service jobs, any fault | model, service, seeds 1000-1699 | 0 of 700 | 0 |
| The cluster ends with allocations missing and nobody waiting | simulation, seeds 700000-700999, mixed / interrupted | 16 / 16 of 1000 | 0 / 0 |
| Any fault of the simulation | the same | 36 / 22 of 1000 | 0 / 0 |
| Batch work lost after a stop by the servers without room for the replacement | 96 cases of the test of 59fe1b94b | 62 | 0 |

In between it was worse: c0a6268d3 and bef703cdf brought three regressions, 7b5a280d6 one. All are corrected on the branch, none was merged. The last two are rare (about one in 8000 seeds), so a rarer one can still be there.

The review of these fixes extended the model with preemption and with work that ends while it is being stopped, which the numbers above do not cover. The rule for batch work is in one place since then (`structs.SettleBatch`: the work of a name is done when any allocation of the name, in the current version, ended by itself with success; no other index is touched for it). Before: f10f368cb. After: 3ee170956.

| What | Inputs | Before | After |
| --- | --- | --- | --- |
| Batch work lost for a double | model with the new events, batch, seeds 1000-1699 | 22 of 700 | 0 |
| Batch work placed again after it was done | the same | 51 of 700 | 0 |
| No evaluation comes | the same | 19 of 700 | 0 |
| Any fault, batch | the same | 91 of 700 | 0 |
| Any fault, service and deployment | the same, 700 seeds each | 0 | 0 |
| Any fault of the simulation, shape "batch" | seeds 800000-800799 | 20 of 800 (51 of 800 on dfc9ceb3d) | 0 |

The cost: one evaluation more for each allocation whose work ends while it is stopped, preempted or lost.

The third review found states that this model does not have (SR5-116 to 124), so the zeros hold for these inputs only. Since then a batch group is decided by index in a function of its own: each index below the count is done, lives, or is asked for once. Before: 3ee170956. After: 836825190.

| What | Input | Before | After |
| --- | --- | --- | --- |
| Any fault, batch | model with several events at once, stop and start, 500 seeds | 22 | 0 |
| Any fault of the simulation, shape "batch" | 1400 seeds | 30 | 0 |
| Any fault of the simulation, shape "interrupted" | 800 seeds | 8 | 0 |
| Enumerated groups with a wrong decision | 82757 groups, count 1 to 3 (with 3 a selection) | not measured | 0 |
| One pass of the reconciler over 10000 batch allocations | benchmark | 46 to 58 ms | 26 to 28 ms |

The final review checked the sentence "each index below the count is done, lives, or is asked for exactly once" on 520000 random groups without a break. Of 120000 of them (states picked evenly, not as in a real cluster) 72297 broke it on c9ef5864d, 42705 on 3ee170956, none on 836825190.

What stays: about 1 of 3000 model seeds of the kind deployment ends with the right number of allocations, but with an old version number or index until the next evaluation.

What got worse, not measured:

- Batch work that was killed runs again, so a drain or a preemption costs its running time once more. Before it was lost without a word when there was no room.
- An allocation that was healthy and crashes during a deployment starts replacements within its reschedule limits; with `unlimited` only the delay slows a crash loop.
- A deployment can fail, and revert, where it succeeded before with a broken allocation.

### Evaluation queues (SR7-001 to 010)

Before: b9d546d30 (the code of adb4b6dc1). After: 652fc1750. The same tests and inputs, 3 CPUs.

A backlog of 5000 evaluations (`TestEvalBroker_Backlog`): service, batch and system 3:2:1, priorities 20, 50 and 80 as 1:3:1, each job ID in 3 namespaces, one worker for all types.

| Seed | Went before one with a higher priority, before | After | Place of the last one with priority 80, before | After |
| --- | --- | --- | --- | --- |
| 0 | 3460 | 0 | 3674 | 985 |
| 1 | 3599 | 0 | 3965 | 1002 |
| 2 | 3011 | 0 | 3980 | 973 |
| 3 | 3569 | 0 | 4126 | 1053 |
| 4 | 2971 | 0 | 3692 | 1014 |

Tries of 5000 waiting evaluations while other quotas change (`TestBlockedEvals_TriesWithOtherQuotas`), 24 schedulers, a model without the time of the schedulers:

| Another quota changes every | Before | After |
| --- | --- | --- |
| 1000 tries | 5120 | 5000 |
| 100 | 6560 | 5000 |
| 50 | 9571 | 5000 |
| 20 | over 50000, stopped there | 5000 |

What got worse:

- The priority is strict, without aging, now between the types of jobs too. Of a stream of 1000 evaluations with priority 80, 6 of a lower priority slipped through before and none after (`TestEvalBroker_Stream`).
- After a restore the allocations that ended meanwhile wake who waits, which takes time in the state machine: 20000 ended ones with 5000 waiting evaluations 0.80 s before 5dd60dac1, 5.38 s with it, 1.16 s with one wake-up for each class, quota and node (aeb97a5d9); 5000 ended ones 1.82 and 0.27 s, 1000 ended ones 0.25 and 0.04 s (first and corrected version, 3 CPUs, 3 rounds).
- The restore on a new leader with preemption on and 5000 jobs that were updated in place takes 228 and not 127 ms (`BenchmarkBlockedEvals_Restore`). The other cases did not change beyond the spread of the runs.

### System and sysbatch jobs (SR6-002 to 010, 014, 015)

Before is 7cc394ac9, after is the branch. Linux container, 3 vCPU, other workers on the same machine, so times vary by about a third.

| What | Input | Before | After |
|---|---|---|---|
| Allocations replaced in the first second of an update, `max_parallel` 1, `stagger` 30 s, 4 evaluations | TestSystemSched_StaggerBetweenEvaluations | 4 | 1 |
| Evaluations that wait for the next round then | same | 4 | 1 |
| Seeds where an allocation is stopped for a version that has no place (002) | extended random test, 1000 seeds | 98 | 0 |
| Seeds with more than `max_parallel` in a stagger (003, 014) | same | 93 | 0 |
| Seeds with more than one waiting round | same | 46 | 0 |
| Seeds where the job is missing on a node and not queued | same | 310 | 0 |
| Seeds with a wrong number in `job plan` (`place`) | same | 6 | 0 |
| Seeds with SR6-005 / SR6-006 | random test of the review, 1000 seeds | 7 / 23 | 0 / 0 (extended test) |
| Seeds with SR6-001 / 012, of the other branch | extended random test, 1000 seeds | 151 / 220 | 210 / 269 |
| Seeds where a sysbatch job is started on a settled cluster | simulation, shape mixed | 2 of 735 | 0 of 7127 |

A run stops at its first fault, so before the fixes the runs were shorter. That is why 001 and 012 are met more often after.

Time of one evaluation in ms (BenchmarkSystemSched_Evaluate, 4 runs of 5, all values):

| | 1000 nodes, before | after | 5000 nodes, before | after |
|---|---|---|---|---|
| new job | 39 41 43 54 | 40 41 43 46 | 272 275 373 383 | 318 331 359 456 |
| nothing to do | 3.9 4.1 5.2 5.5 | 3.4 3.4 4.0 4.3 | 24 27 29 31 | 26 27 27 40 |
| all updated at once | 135 163 178 187 | 131 135 178 182 | 814 836 939 978 | 866 978 1074 1414 |
| rolling, 10 at a time | 12 13 14 14 | 10 11 14 14 | 41 44 46 50 | **53 54 55 64** |

With 1000 nodes there is no difference that can be told from the noise. With 5000 a round of a rolling update takes about 10 ms (a fifth) longer; for the update at once the values overlap, but lean the same way.

Evaluations of one node that joins (BenchmarkNode_NodeEvals), time to make them:

| Sysbatch jobs | finished | not finished |
|---|---|---|
| 100 | 0.004 ms | 0.12 ms |
| 1000 | 0.03 ms | 1.3 ms |
| 10000 | 0.6 ms | 18 ms |

Before, it was next to nothing, as these jobs were not looked at. The larger cost comes after that: one evaluation in the Raft log and one run of the scheduler for each unfinished job that fits the pool and the datacenter. By the table above ("nothing to do") a run takes 4 ms on 1000 nodes and 27 ms on 5000. 100 unfinished jobs on 5000 nodes are about 3 s of one scheduler worker for each node that joins (calculated, not measured). Finished jobs cost nothing more than the look at their status.

What got worse:
- A job with several groups and one `update` block of the job now updates `max_parallel` of **each** group per round, before of all groups together. That is what update.md says, but it is faster than before.
- A system job whose update does not fit keeps two versions running for as long as there is no room. Visible: queued count, placement failure, blocked evaluation, exit code 2 of `job run`.
- An update that conflicts with its own older allocations on **other** nodes (a `separate` rule on the job itself with a wider scope) stays in the old version. Before, all were stopped first.
- When a node of a rolling update comes back it takes a place, so the next round is up to one stagger later.
- A sysbatch job that fits no node stays `pending`. A Rigger hook of that type now waits until its timeout instead of failing at once, as a batch hook does.
- More evaluations when a node joins, see Measurements. An unfinished sysbatch job keeps its ended allocations in the state longer than `eval_gc_threshold`.

### Updates in place and `job plan` (SR6-001, 011, 012, 013, 016)

Head of the branch: 8d29eac26.

Before is 7cc394ac9, after is the head of the branch. Linux container, 3 vCPU.

| What | Input | Before | After |
|---|---|---|---|
| Runs with a number below zero | TestSystemSched_Random, seeds 0-699 | 125 | 0 |
| Runs with wrong stops | same | 203 | 0 |
| Runs with wrong creates | same | 34 | 0 |
| Runs where a group with changes has no numbers | same | 32 | 0 |
| Runs with wrong updates in place | same | 43 | 0 |
| Broken rules (job plan and run agree, counts add up, nodes not overfull) for service and batch jobs | TestGenericSched_RandomCounts, seeds 0-1199 | 0 | 0 |
| Fields with a wrong mark in job plan | TestAnnotate_AgreesWithTasksUpdated | 34 | 0 |
| Fields updated in place without an effect | TestTasksUpdated_EveryField | 16, and 2 more (see above) | 0 |
| Needless restarts | sticky, migrate, affinity of a device | 3 | 0 |
| tasksUpdated, equal, 1 task with every block | 4000 runs, twice | 44 and 49 us | 28 and 40 us |
| tasksUpdated, equal, 10 such tasks | same | 164 and 173 us | 115 and 146 us |
| tasksUpdated, equal, 50 such tasks | same | 895 and 761 us | 607 and 804 us |
| Allocations of these | same | 83, 337, 1461 | the same |
| tasksUpdated, 50 tasks whose device affinities differ | same | 47 and 40 us | 657 and 900 us |

The random test of the "before" column is the one of this branch, which also checks rolling updates and updates in place. Other workers used the machine, so the times are only good for the order of size: the time for equal jobs did not change.

What got worse:

- An update that changes only a device affinity is compared to the end now, not up to the first device (last row). It then saves the restart.
- `lifecycle`, `leader` and Connect `native` changes restart tasks that ran on before.
- job plan prints more: the `restart` block of each task (each task has a copy of that of its group), also for new jobs.
- The client asks the log process once more for each update that changes a log size.

Second round (SR6-017 to 022 and points beside them). Before: 8d29eac26. After: da5f0c372.

| What | Input | Before | After |
| --- | --- | --- | --- |
| Two plans of one state that differ | TestJobEndpoint_Plan_Random, 2500 seeds, 5000 plans | 9 | 0 |
| Run with other placements than the plan | the same | 5 | 0 |
| Mark "in-place" at an allocation that is stopped | the same | 180 | 0 |
| Allocation at which the client hangs | TestHeartbeatStop_AddWhileDue, 100 allocations, interval 3 ms, 3 runs | 5th, 8th, 8th | none |
| Size of a full log file of 1 MiB | lines of 100 bytes | 992000 | 1048500 |
| Queued after `norca system reconcile summaries`, right is 0 | two disconnected cases; an update in place of 2 | 1, 1; 2 | 0, 0; 0 |
| Failed runs of TestClient_ReconnectAllocs | 120 runs with the race detector | 13 | 0 |
| Regions in which two servers store another result of one `reconcile summaries` entry | random regions, before 200 in two kinds of run, after 1000 | 2 and 4 of 200 | 0 of 1000 |
| Time that this command holds up other writes | 1000 jobs, 200 nodes | 16.5 s | 11 ms |

What got worse: a new name or port of an upstream restarts all tasks of its group, also those that do not use it; the first round of an update of a system job always begins with the same nodes.

### Plan applier and periodic jobs (SR7-101 to 117)

Before: 62b4e8f42 (main c9ef5864d with the tests of the review). After: fcc0448b4. `TestPlanApply_Load`: server, state and applier, a round of Raft slowed to 5 ms, 2 CPUs, 5 runs each on a machine that others used too. The first three cases have 10 allocations in a plan, the last two have 1, 8 other writers, nodes of 1000 MHz and allocations of 600 MHz.

| Plans per second (nodes, schedulers, plans in a run) | Before | After |
| --- | --- | --- |
| plans only (300, 8, 400) | 136 to 140 | 132 to 140 |
| with 8 other writers | 76 to 78 | 76 to 77 |
| the same, schedulers without a pause | 76 to 79 | 77 to 79 |
| nodes that fill up (400, 6, 500) | 91 to 95 | 92 to 93 |
| few nodes (6, 6, 1000) | 102 to 106 | 107 to 111 |

| Few nodes, 5000 plans | Before | After |
| --- | --- | --- |
| plans that overbooked a node | 1 (4 in an earlier series) | 0 |
| nodes refused | 2496 | 2632 |
| of them without a reason in the state that the scheduler gets | 62 | 0 |

What got worse:

- About 5 % more refusals with few nodes, and a scheduler whose plan was refused waits up to one round of Raft longer.
- The applier checks CSI volumes now, which it did not before (`BenchmarkCheckCSIVolumes`, 2 CPUs, a plan with 100 allocations on 100 nodes that read one volume): 1.1 ms without other users of the volume, 4.4 to 5.7 ms with 100, 46 to 80 ms with 1000. Since 516311369 the users are counted once for a plan, and not at all for access modes without a limit: 1.1 to 1.5 ms with 1000 others.
- One entry of Raft for each launch that is skipped.

### Feasibility and preemption (SR3)

Before: 4fd0e80c9 (main dfc9ceb3d with the tests of the review). After: 71e0206bb. The same inputs on both, from fixed seeds.

| What | Inputs | Before | After |
| --- | --- | --- | --- |
| jobs without a place (SR3-001) | 40 jobs of 1 allocation, each on a fresh cluster of 10 nodes of one class, one with an unhealthy driver | 5 of 40 | 0 of 40 |
| the same | 40 jobs of 5 allocations | 5 of 40 | 0 of 40 |
| the same with 2 nodes, one with an unhealthy driver | 40 jobs of 1 allocation, throwaway test | 19 of 40 | not measured |
| allocations on the node whose driver is not healthy | the clusters of 10 nodes, 200 allocations asked for | 15 | 0 |
| preemptions with a victim that could stay (SR3-003) | 500 random nodes, CPU, memory and disk; those with 2 victims or more | 77 of 221 | 0 of 219 |
| victims in all | the same 500 nodes | 781 | 687 |
| preemptions with a victim that could stay (SR3-003, 004, 016) | 300 random nodes, also ports, bandwidth and 4 GPUs | 24 of 127 | 0 of 127 |
| victims in all | the same 300 nodes | 364 | 336 |

To repeat it: `TestFeasibility_OneUnhealthyDriver` and `TestPreemption_MinimalRandom`. The number of victims and the 300 nodes were counted with a scratch test; `TestPreemption_Properties` holds the rule.

What got worse, 4 CPUs:

- A placement that looks at every node takes about 3 % longer, since the class no longer answers for the driver and the networks of a node. Medians of 6 runs: 7.45 and 7.61 s (`BenchmarkSchedulerExample`, 5000 nodes), 5.88 and 6.02 s (1000 nodes, 600 allocations with a spread). The difference is within the spread of the runs.
- The worst case of a preemption, 50 GPUs from 50 victims on a node with 100 allocations: 0.74 and 3.9 ms for each node. The other cases are up to 13 % slower (`BenchmarkBinPackIterator_Preemption`, median of 3 runs).

The independent review of these fixes, one run each:

- 5937 random full nodes against an exhaustive search: refused although a preemption was possible 671 before and 0 after; a victim could stay 658 before and 3 after (requests with `mixed_models`, fixed in fc6413d81: 0 of 38198 preemptions on 60000 nodes). No node that took the work before refuses it now.
- A loss that the table does not show: in a system job the check of the victims counted the preemptions of the whole plan again for each victim, so the time of one evaluation grew with the square of the nodes. An evaluation has 60 s before it is given to another scheduler. Corrected in b466573bf, the plan keeps the count; the time grows with the nodes now.

One evaluation of a system job on full nodes, 2 CPUs, one run each, in seconds:

| Nodes | Victims for each node | Before | First version (bdd0968f2) | After (b466573bf) |
| --- | --- | --- | --- | --- |
| 300 | 8 | 0.16 | 0.37 | 0.18 |
| 1000 | 8 | 0.86 | 3.2 | 0.78 |
| 3000 | 8 | 5.9 | 34 | 2.9 |
| 300 | 50 | 1.6 | 11 | 3.1 |
| 1000 | 50 | 7.2 | 158 | 9.4 |
| 3000 | 50 | 59 | not run | 31 |

Still slower than before: 50 victims for each node on 300 and 1000 nodes. 10000 such nodes would take about 100 s (extrapolated).

#### `migrate.max_parallel` at a preemption: the old behaviour and its defect

**Meant by the code, old and new.** Among allocations of the same priority a preemption prefers those that fit the needed room best. When as many allocations of a group as the `max_parallel` of its `migrate` block (default 1) are stopped already, the others of the group get a penalty (`maxParallelPenalty`, 50 for each one above it), so that those of other groups go first. It is a preference and no limit: where there is no other choice, more of the group are stopped. The default of 1 holds for service jobs; a group without a `migrate` block (batch, system) gets no penalty. The choice for static ports and for devices does not look at the count.

**What happened before.** The penalty never came from other nodes, so on each node the choice was made as if nothing had been stopped elsewhere. A job that needs room on many nodes could stop all allocations of one small group while other groups of the same priority lost none.

**The defect.** `Preemptor.SetPreemptions` counted the preemptions of the plan by job and task group. `Plan.AppendPreemptedAlloc` keeps a shortened copy of a preempted allocation, with its ID, job and namespace but without its `TaskGroup`. So all were counted under an empty group name, and `getNumPreemptions` found 0 for every real group. Nothing failed, and no test looked at more than one node. The defect is older than the history of this repository. Found while the time of a system job was corrected (b466573bf).

**Now.** The plan keeps the count itself when a preemption is added, with the group of the allocation. Those of the same node and those of the other nodes of the evaluation count.

| Case, equal priorities, `max_parallel = 1` | Before | Now |
| --- | --- | --- |
| 6 nodes with two equal groups, one victim needed on each (`TestPreemption_MaxParallelInOnePlan`) | 6 and 0 stopped | 3 and 3 |
| 10 nodes with a small (100 MHz) and a large group (3000 MHz), 100 MHz needed on each | 10 small ones, 1000 MHz; the small group is gone | 5 small and 5 large ones, 15500 MHz; half of each goes on |
| 600 random evaluations with several placements | 5980 allocations placed | 5980 placed; one evaluation placed one more, one placed one fewer |

The cost: more work can be stopped in all, as the second row shows. In the 600 evaluations the highest priority of a victim rose in 2 and fell in 1, by later placements of the same plan. Decided by the user on 2026-12-23, and confirmed after the measurement with node scaling below: the new behaviour stays.

**Together with node scaling.** Three variants on random clusters of the fleet harness with a simulated operator (90 s until a node joins), 30 minutes after a new job came that needs a preemption. Old: only the same node counts. New: all nodes of the evaluation count. Middle: as new, but only among candidates of similar size (within a factor of 2); it was only built for the measurement.

| The example with 10 nodes, small and large group | Old | New | Middle |
| --- | --- | --- | --- |
| stopped | 10 small, 1000 MHz | 5 small and 5 large, 15500 MHz | as old |
| nodes bought: no headroom / 1 / 5 nodes of headroom | 1 / 1 / 1 | 5 / 4 / 1 | as old |
| largest share of a group stopped at once | 10 of 10 | 5 of 10 | as old |
| without node scaling, never placed again | 10 small, 1 GHz | 5 large, 15 GHz | as old |

| Sums over the runs with a preemption | Old | New | Middle |
| --- | --- | --- | --- |
| 3600 random clusters: GHz stopped | 27271 | 27749 | 27447 |
| nodes bought | 6619 | 6585 | 6556 |
| mean wait for a place, minutes | 1.15 | 1.10 | 1.13 |
| groups of 2 and more that lose all at once | 360 | 344 | 353 |
| 600 clusters built like the example: GHz stopped | 3370 | 4339 | 3436 |
| nodes bought | 1244 | 1441 | 1233 |
| mean wait for a place, minutes | 1.49 | 1.20 | 1.42 |
| groups of 2 and more that lose all at once | 172 | 82 | 126 |

With node scaling nothing that was preempted stayed without a place in the random clusters. In ordinary clusters the variants differ within the noise. In clusters like the example the new one buys 16 % more nodes and halves the groups that lose all at once. The new and the middle one stop groups of a single allocation about 16 % more often, since the count is of allocations and not of the share of a group. A headroom as large as what is stopped takes the cost away. Not shown: a real operator, several new jobs at once, the time that the work needs to start.

### Drain, disruption budget and deployments (SR10)

Base: 874baa168 (main dfc9ceb3d with tests only). bde1f5f82: the first version of the fixes. Now: 0eb7bf7d1, with the corrections after the independent review. The harness of `TestBudgetMix`, which goes on after a break and notes the lowest number of healthy instances; 2 CPUs, one run each. The measuring variant is a scratch test, `TestBudgetMix` holds the rule in every test run.

**A deployment with moves.** 7 nodes, 6 instances, `min_healthy = 4`, `update.max_parallel = 2`, `migrate.max_parallel = 6`; 100 seeds (0 to 99) for each row, 120 random steps each. **4 healthy instances are required.** Preemption is off.

| Moved by | When | Lowest healthy: base | bde1f5f82 | now | Runs below 4 of 100: base | bde1f5f82 | now | Steps for a deployment: base | bde1f5f82 | now |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| nothing | never together | 4 | 4 | 4 | 0 | 0 | 0 | 45.5 | 43.6 | 44.5 |
| drain | never together | 4 | 4 | 4 | 0 | 0 | 0 | 47.4 | 46.1 | 46.2 |
| drain | version registered while allocations move (001) | 2 | 4 | 4 | 43 | 0 | 0 | 42.9 | 43.0 | 44.2 |
| drain | between registration and first evaluation (002) | 2 | 4 | 4 | 30 | 0 | 0 | 45.4 | 42.0 | 44.4 |
| drain | in the running deployment (003) | 3 | 4 | 4 | 11 | 0 | 0 | 52.5 | 51.4 | 52.0 |
| drain | at any time | 2 | 4 | 4 | 57 | 0 | 0 | 50.0 | 50.9 | 51.4 |
| drain | at any time, also between snapshot and plan (review) | 2 | 2 | 4 | 67 | 41 | 0 | 50.5 | 51.3 | 52.5 |
| eviction or move | never together | 4 | 4 | 4 | 0 | 0 | 0 | 59.7 | 56.2 | 57.3 |
| eviction or move | version registered while allocations move (001) | 2 | 4 | 4 | 55 | 0 | 0 | 54.8 | 56.0 | 53.3 |
| eviction or move | between registration and first evaluation (002) | 2 | 4 | 4 | 44 | 0 | 0 | 51.8 | 56.9 | 56.5 |
| eviction or move | in the running deployment (003) | 3 | 4 | 4 | 16 | 0 | 0 | 65.9 | 67.0 | 63.9 |
| eviction or move | at any time | 2 | 4 | 4 | 88 | 0 | 0 | 56.9 | 61.7 | 59.9 |
| eviction or move | at any time, also between snapshot and plan (review) | 2 | 2 | 4 | 80 | 29 | 0 | 54.2 | 61.5 | 57.2 |
| drain by the rebalancer | never together | 4 | 4 | 4 | 0 | 0 | 0 | 50.1 | 49.5 | 50.0 |
| drain by the rebalancer | version registered while allocations move (001) | 3 | 4 | 4 | 16 | 0 | 0 | 51.0 | 49.5 | 50.5 |
| drain by the rebalancer | between registration and first evaluation (002) | 3 | 4 | 4 | 19 | 0 | 0 | 51.1 | 48.6 | 52.0 |
| drain by the rebalancer | in the running deployment (003) | 4 | 4 | 4 | 0 | 0 | 0 | 51.1 | 50.7 | 49.5 |
| drain by the rebalancer | at any time | 3 | 4 | 4 | 32 | 0 | 0 | 50.9 | 52.8 | 51.2 |
| drain by the rebalancer | at any time, also between snapshot and plan (review) | 2 | 2 | 4 | 61 | 34 | 0 | 49.8 | 50.2 | 50.3 |
| all three | never together | 4 | 4 | 4 | 0 | 0 | 0 | 60.2 | 62.7 | 63.4 |
| all three | version registered while allocations move (001) | 2 | 4 | 4 | 67 | 0 | 0 | 55.5 | 59.6 | 59.8 |
| all three | between registration and first evaluation (002) | 2 | 4 | 4 | 44 | 0 | 0 | 62.8 | 62.4 | 64.2 |
| all three | in the running deployment (003) | 2 | 4 | 4 | 27 | 0 | 0 | 76.3 | 86.3 | 82.5 |
| all three | at any time | 2 | 4 | 4 | 92 | 0 | 0 | 69.9 | 79.9 | 78.3 |
| all three | at any time, also between snapshot and plan (review) | 2 | 2 | 4 | 96 | 28 | 0 | 63.7 | 65.5 | 72.1 |

`norca alloc move` writes the same request as an eviction, so the two are one row. The rebalancer had `min_improvement` 0.001 on both sides, so that finding 012 changes nothing here.

The last row of each kind is new: marks are written after the scheduler took its snapshot and before its plan. TestBudgetMix had not looked there. The review measured it in another way, with marks forced into that moment: 143 of 577 first evaluations below 4 at bde1f5f82, 0 of 591 now.

What got worse since the base: a deployment with many moves takes longer. With all three at any time it needs 78.3 steps in place of 69.9, and 122 deployments ended in place of 137. The correction after the review costs some more: with all three and marks between snapshot and plan 72.1 steps in place of 65.5 at bde1f5f82 (with evictions only 57.2 for 61.5), and in the four rows with marks between snapshot and plan 1574 allocations were moved, 1849 at bde1f5f82 and 1871 at the base. The IDs are random, so two runs of the same code differ too: the row without any move went from 45.5 to 43.6 and 44.5. Differences of a few steps mean nothing.

**A drain or evictions at a gate, with canaries, and with a disconnected client.** One run each, nothing random in the counts. All nodes of the version that runs are drained at once.

| Case | Required | Lowest healthy, before | after | Rounds until the nodes are empty, before | after |
| --- | --- | --- | --- | --- | --- |
| Gate, 6 instances, the waiting version has count 2 | 5 | 1 | 5 | 2 | 6 |
| The same, `max_unavailable = 1`, `migrate.max_parallel = 6` | 5 | 2 | 5 | 2 | 6 |
| The same, 6 evictions in a row, no drain | 5 | 2 | 5 | - | - |
| Gate, the waiting version has count 10 | 5 | 6 | 5 | never (60 looked at) | 6 |
| Gate, the waiting version has not got the group | 5 | 6 | 5 | never (60 looked at) | 6 |
| 3 instances, 3 canaries wait, no budget | 2 | 0 | 2 | 1 | 3 |
| The same, `max_unavailable = 1` | 2 | 0 | 2 | 1 | 3 |
| Count 3 to 10, 1 canary waits, with and without `max_unavailable = 1` | 2 | 3 | 2 | never (60 looked at), also at bde1f5f82 | 3 |
| Count 3 to 10, 10 canaries wait, with and without `max_unavailable = 1` | 2 | 0 | 2 | 1; at bde1f5f82 never (lowest 3) | 3 |
| 3 instances, the client of one disconnected, first pass of the drainer | 2 | 1 | 2 | - | - |

Required is `count - max_parallel` (1) of the version that runs, or its budget. A drain at a gate or beside canaries takes more rounds now, since it goes one by one, as it should.

**Two at the same moment** (008, `TestDrain_EvictionBeforeTheMark`): 3 instances, `max_unavailable = 1`, an eviction between the decision of the drainer and its write: 1 healthy before, 2 after, 2 required.

The check of the budget in the transaction that writes the marks (SR10-008), 200 marks, at bde1f5f82: 6.5 to 7.2 ms (1 job of 200), 9.2 to 10.7 ms (200 jobs of 10), 8.3 to 16.9 ms (20 jobs of 1000). With 1000 evaluations for each job that belong to other jobs whose ID begins the same: 69.9 ms at 0eb7bf7d1, 15.6 ms with a60bd6dd1 (200 jobs, middle of three runs).

### Node scaling (SR9)

Before = 482e542aa with the test files of this branch; after = `61510c80a`, the end of both rounds. Same seeds, 1 CPU, 1 run each (the fleets are deterministic for a seed). At most 3 node groups. Test: `TestFleet_Measure` (`NORCA_SCHED_FLEET_TABLE=1`, `NORCA_SCHED_FLEET=<seeds>`).

| Fleets | Seeds | Measure | Before | After |
| --- | --- | --- | --- | --- |
| one kind of work | 0-599 | runs with work given up that a new node would take | 0 | 0 |
| | | nodes bought / empty at the end | 544 / 609 | 544 / 609 |
| mixed CPU, memory, cores, disk | 0-599 | runs with work given up | **32** | **0** |
| | | nodes bought / empty | 2502 / 316 | 2498 / 257 |
| with constraints and devices | 0-599 | runs with work given up | **48** | **0** |
| | | runs where only unverifiable work waits (as documented) | 22 | 27 |
| | | nodes bought / empty | 2405 / 605 | 2379 / 443 |
| 4 hours, scale down, headroom, balance | 0-199 | runs with work given up | **4** | **0** |
| | | runs where only unverifiable work waits | 6 | 5 |
| | | nodes bought / empty | 325 / 330 | 259 / 318 |
| | | scale lowered by | 1399 | 1009 |
| | | of that raised again | **380 in 61 runs** | **1 in 1 run** |

- The second round changed one number only, 319 to 318 empty nodes: these fleets hold no work that is bound to one node, and no dry runs.
- Runs with work that no node would take: 3 / 14 / 365 / 126 before, 3 / 14 / 366 / 126 after.
- "Empty" includes the empty nodes that a fleet starts with.
- The review counted 70 of 600 for the third row; 22 of these are unverifiable work, which the new column shows by itself.

**5 nodes at 5 percent, one allocation that cannot move**, 4 hours, `TestFleet_OneImmovableAllocation`:

| Version | Nodes at the end | The bound allocation |
| --- | --- | --- |
| before the first round (482e542aa) | 1 | loses its place |
| after the first round (`b5c67e12e`) | 5 | runs |
| now | **2** | runs |
| now, with an operator that does not know the list | 5 | runs |
| now, each of the 5 nodes with a bound allocation | 5, `ScaleDownHeld` | run |

2 is the least here: the rest of the work may not run on the node of the bound allocation.

| Case of the second round | Before | After |
| --- | --- | --- |
| 013: reserve of dc2 beside a dry run of the same weight | 2 nodes | 4 |
| 013: seeds in which a dry run changes the scale of the others | 4 of 25 | 0 of 120 |
| 014: image repaired after the scale down | 3 allocations still wait after 2 hours | all run |
| 017: checks in 48 looks, dry run of the balance / held by the executor | 38 / 38 | 1 / at most 4 |
| headroom of one group, room for 2 nodes, work of another needs 2 | the headroom gets both | the work does |

Single cases, by the tests of the review (all red on 482e542aa, run again; green now):

| Case | Before | After |
| --- | --- | --- |
| 005: dry run beside an enforced group, scale of the enforced one | 2, work waits | 3 |
| 006: pool of the smaller group is full, scale of the other | 2, work waits | 3 |
| 007: 4 jobs of 3 with `distinct_hosts` | 9 nodes, 5 empty | 3 |
| 008: cores and shares | 6 nodes, 1 empty | 5 |
| 009: limit 3 in a datacenter, two groups | 4 nodes added | 2 |
| 012: disk not reported | 1 node, work waits | 2 |
| 002: provider makes nothing | scale climbs to 20 | asked for once |
| 004: balance and headroom | 5 raises | 0 |

Cost of the placement check (003, 015), `BenchmarkImmovable`, state with 10000 nodes that are 90 % full, 2 CPUs, 3 rounds each: one node 0.58 s with a place, 1.45 s at worst. A try with the list 0.69 s, and 3.6 s when five nodes stay. It runs at most once in `unneeded_for` (10 minutes by default) for a group, on the leader.

What got worse:

- A try of the scale down can take 3.6 s instead of 1.5 s in a region of 10000 nodes, once in `unneeded_for`, when five nodes stay.
- Third row: one run of 600 more has work that no node would take, and five more have only unverifiable work left. The review traced them: in all of them the same work was unverifiable before, beside work that was given up then and has a place now.
- 001 alone bought 2-3 % more nodes in the mixed fleets, for work that waited before; 007-009 take that back.
- A look costs more: up to two passes when there are dry runs, and the placement check above.

**The question before a drain** (`GET /v1/node/:node_id/drain/plan`, read-only; norca cedd3c184, norca-platform fbfc21b). Simulation with the real operator, a node whose work has no other place: at a replacement and at replicas lowered by hand the work was down for 90 s, now 0. The question takes 0.4 to 0.55 s in a region of 10000 nodes. 300 different jobs without a place would take 99 s; an answer ends after 10 s and says what it did not look at.

Several nodes drained together, 1500 random fleets that are small and rather full, runs with work stopped without a place: 2 nodes 11.6 % before, 1.2 % after; 3 nodes 22.6 % before, 1.8 % after. On 1500 new seeds the review found 2.1 % and 4.0 % after (2.1 % and 1.3 % when the nodes go one after the other). Of 1029 random drains 46 held a node without a reason before, 12 after (4 with the rule before SR9-034, which let nodes go while work waited: wrong in 568 of 2020 enumerated cases, now in none). Since 9bd94b6 the operator writes down at the start of the drain what it judges by later: 24706 enumerated cases without a wrong one, and 6 of 1028 random drains hold a node without need. With 100 nodes that drain at once in a region of 10000 the question takes 0.84 s; with 500 it needs 13 s and is cut, so the operator goes on as drains finish. Two node groups that ask within the same second can still be promised one place; the look after the drain finds it.

Found on the joined branch, before and after:

| What | Input | Before | After |
| --- | --- | --- | --- |
| Groups with balance and reserve that go down and up | fleet, 4 x 1000 seeds | 1 | 0 |
| Allocations in another datacenter than with enough room, spread with only a target of 0 % | 1930 allocations | 845 | 101 |
| The same, beside an even spread | 1930 allocations | 842 | 191 |
| The same, beside other targets | 1930 allocations | 687 | 265 |
| Nodes bought for six versions of a job that no node can run (e6067df62) | one job | 21 | 9 |

A group without nodes gets one node on trial for work that fits only when a system job does not run there; when it does run there, this node is wasted. It goes again since the fixes of SR9-037 and 038, and what it showed is kept, so it is not bought again:

| Nodes bought / left after 8 simulated hours, one waiting job that does not fit beside the system job | e6067df62 | ba6e7ca42 (with SR9-037) | 1afbfc32a |
| --- | --- | --- | --- |
| 1 group | 0 / 0 | 1 / 1 | 1 / 0 |
| 20 groups | 0 / 0 | 20 / 20 | 20 / 0 |

16 such jobs in the 8 hours, or a new version every half hour, give the same numbers. With only the fix of SR9-038 the 16 jobs bought 16 nodes in 1 group and 320 in 20 groups.

A node group whose driver is broken on each new node, with SR3-001 (the health of a driver counts for each node): beside a healthy full group it grows once, 3 nodes for 3 allocations, is given up and stays at rest for 4 hours.

### System jobs with a quota (SR6-030)

One evaluation, seconds; one run each, other tests ran beside a part of the first two rows of each block.

| Case | Code | 1000 nodes | 5000 | 10000 |
| --- | --- | --- | --- | --- |
| update, the same size | 7cc394ac9 | 0.59 | 41 | 249 |
| | 70176d760 | 0.67 | 38 | 193 |
| | a558b5814 and 8bf98951a | 0.15 | 0.89 | 2.2 |
| new job | 7cc394ac9 | 0.25 | 15 | 107 |
| | 70176d760 | 0.30 | 18 | 112 |
| | a558b5814 and 8bf98951a | 0.08 | 0.27 | 0.63 |
| larger version, full quota | 7cc394ac9 | 0.51 | 37 | 203 |
| | 70176d760 | 0.90 | 62 | 297 |
| | a558b5814 and 8bf98951a | 0.02 | 0.07 | 0.31 |

The usage of the quota was counted again from the whole plan for each node (83 % of the time). The plan keeps the sum now. The last row is short also because the update waits now; with a558b5814 alone it was 1.6 s at 5000 nodes.

### Update of a system job with two groups (SR6-023, SR6-028)

Ten nodes, the new allocation of a fits only beside the new one of b. The fewest live allocations of a during the update:

| Case | 08b9d0e86 | 1ecc9cee6 to 70176d760 | 8bf98951a |
| --- | --- | --- | --- |
| one update block, max_parallel 1 | 10 | 10 | 10 |
| the same, a on five nodes only | 5 | 2 to 3 | 5 |
| a max_parallel 2, b 1 | 10 | 5 | 10 |
| a max_parallel 5, b 1 | 10 | 2 | 10 |
| a without a limit, b 1 | 10 | 1 | 10 |

864 updates with two groups: 3397 faults before, 0 after. The price: an update that has room only after other old allocations are gone waits, and the old version goes on.

### Random tests after the fixes

| Branch | Simulation of the cluster, new seeds | Random jobs against the reconciler |
| --- | --- | --- |
| ranking (70b830df6; 0481d17f7) | mixed 3738, single-group 4104, interrupted 5038, large 3083; 12413 in all with the corrected formula | - |
| ranking (89c29ec42) | 13330 in all shapes with one finding, that the code before has too (interrupted, seed 649180070840, rescheduled after 10 s with a delay of 30 s; it passes on the branch of the reconciler) | - |
| feasibility (71e0206bb) | mixed 5839, interrupted 7327, large 3131, single-group 6592 with one finding, that the code before has too (seed 588082950369, a batch group keeps an index above its count; allowed, see below) | - |
| feasibility (16e9b6dd3) | single-group 5338, large 98, interrupted 5551, mixed 3005 with the same finding (seed 1074985192214) | - |
| drain and budget (bde1f5f82) | mixed 5194, single-group 7391, interrupted 14395, large 3735 with 2 findings that the code before has too (an evaluation that changes something again; fixed on the branch of the reconciler, bef703cdf) | - |
| drain and budget (0eb7bf7d1) | about 16400 in all shapes, 174 of them large | - |
| plan applier (fcc0448b4) | 6332 in all shapes with one finding, that the code before has too (seed 47505255465, an index above the count, see below) | - |
| reconciler (bef703cdf) | mixed 2174, single-group 3194, interrupted 4679, large 62 | plain 2614, gate 3556, tight 3101 |
| reconciler (47870d2c2) | 5581 in all shapes | model and random seeds without a finding |
| reconciler (3ee170956) | about 29000 in all shapes, with the new shape "batch" | 12700 seeds of the model without a finding |

The index above the count: fewer allocations run than wanted and no node has room, so to stop the one with the higher index would throw away work that runs. The check of the simulation was corrected (06993745b); an independent review looks at it.

### Broken new machines beside an older node (SRF-001)

Three allocations wait, an older node runs the fourth, and the task crashes again and again. Nodes made in 4 hours on the fleet simulation; the maximum of the group is 30. The numbers of c9ef5864d are read from its code, not run.

| Case | Before, without / with `scale_down` | After |
| --- | --- | --- |
| broken machines, constant reschedule delay | 30 / 30 | 4 / 4 |
| broken machines, default delay | 22 / 21 | 6 / 9 |
| machines of another sort, constant delay | 8 / 8 | 8 / 8 |
| machines of another sort, default delay | 6 / 6 | 6 / 6 |
| nodes usable 4 minutes after they are ready, second need of 6: nodes in the first hour | 1 | 6 |

### A node group always has a node, repair one after the other (SRF-016 to 026)

Fleet simulation with the real operator; group of 3 or 4 nodes.

| Case | Before | After |
| --- | --- | --- |
| 8 hours, the work stops and comes again, no headroom, 4 x 60 seeds: runs with work that waits | 13 with `min` 0, 0 with `min` 1 | 0 |
| new machines cut off for 3 hours, half of 4 nodes down, 6 allocations: scale | 4, 8, 12, 16 (8db0a33a3) | 4, 8 |
| the same with 4 allocations | 4 to 12 | 4, 6 |
| all 3 nodes down 10 minutes each 2 hours, two days | not run with the operator | scale 3, nothing made |
| all 3 nodes dead for good | the repair is held (read) | 3 new ones, one at a time, scale 3 |
| static standby node, broken image, a job each half hour | not there | 1 node a day (43 to 48 in a first form) |

### Lab, the final branches (2026-12-24)

norca 8fd1c943c and norca-platform 44f1ce3; scheduler, csi and drain-shutdown on 50d8dd26b and 9c5f84b. Real VMs, all nine cases green.

| What | Measured |
| --- | --- |
| fewest healthy allocations of 6 while a disruption budget holds | 4 (2 before, from the simulation) |
| a blocked large job runs after a pass of the rebalancer | 56 s after it was seen blocked |
| a replacement that never joins, `retry_after` 10m | the next one 10 min 5 s after the failure, the scale stays 2, at most 2 machines |
| loss of a datacenter with a reserve | the work runs in the poll that saw the nodes down, no node bought |

### Third round: open list, join retry, batch jobs (2026-12-25)

| What | Before (701d19ca3) | After |
| --- | --- | --- |
| Updates named by `job plan` of a system job, 5 nodes without room, `max_parallel` 1 / 2 | 5 / 5 | 1 / 2 |
| Work that ends beside the loss of its node, 64 cases | done twice in the red tests | done once in all |
| 30 fleets, selector `empty`, the only allocation of a node waits for its delay: node gone, work not back | 30 | 0 |
| `Job.Summary` after a report of a client, 10000 allocations | not computed (first form of this round 25 ms) | 0.86 ms |
| 100 versions of a batch job with 100 instances, only the priority changes: placed / left | 10000 / 100 | 100 / 100 |
| Work done twice in 5000 random batch histories, with `kill_exit_done` | 487 | 109 |
| Work done twice in 5000 random batch histories, new versions | 621 | 284 |

A node group whose nodes do not join for 2 days, on the fleet simulation with the real operator:

| `join.retry_after` | Machines in vain | Time until the group grows after the repair |
| --- | --- | --- |
| none (before) | 3 | never |
| 10m | 115 to 118 | 3 min at most |
| 1h (default) | 41 | 40 min at most |
| 24h | 4 to 5 | 23 h 52 min at most |

The price of the turns: work that two stopped groups could take waits for one failed try (`join.deadline`, 15 minutes) of each group before the mended one: 17 min 30 s instead of 2 min in the worst case that was measured.

### The rest of the open list (2026-12-26)

Scheduler, before: norca fbd44b75a.

| What | Before | After |
| --- | --- | --- |
| Failed allocation that is never stopped, random seeds, shape `interrupted` | 3 in 911 | 0 in 7670 (two shapes) |
| The same, shape `batch-rules` | 2 in 1291 | 0 in 3568 |
| Fibonacci 5 s, 1 or 2 failures, then a long run | `5s 10s 15s 25s` | `5s 5s 10s 15s` |
| Placement, 1000 allocations, 1000 nodes, CSI volumes missing | 3.4 ms | 4.6 ms |
| The same, host volumes missing | 3.8 ms | 3.0 ms |
| The same, no node with the plugin | 6.6 ms | 7.3 ms |
| The same, a full rack / a full zone for each volume | 7.7 / 7.9 ms | 10.1 / 10.9 ms |
| Version of each place, 50 groups, 2000 allocations, 200 deployments | 2.9 ms (21.6 ms in between) | 2.5 ms |
| Register a version with canaries, 20 groups, 500 deployments | 0.14 ms (165 ms in between) | 0.27 ms |
| Register a job, 50 groups, 2000 allocations, 200 deployments | 0.31 ms (in between) | 0.50 ms |
| Write a deployment, 20 groups | 0.02 ms (in between) | 0.06 ms |
| Sessions between servers left open after the forwarding tests | 8 | 0 |

"In between" is a state of the branch before its review.

Servers and clients:

| What | Before | After |
| --- | --- | --- |
| Server back under a new name: its peer in Raft | gone 32 ms after the join | stays |
| TestSealHardening_RewrapServerDown, 200 runs | 14 failed | 0 failed |
| Sound nodes marked as down in 4 changes of the leader, 10000 made-up clients | 2352 | 0 |
| A lost node is found after a change of the leader, 10000 clients | 5m | 6m50s |
| The same, up to 7250 clients | 5m | 5m |
| Two of an allocation with `stop_after_client_disconnect` run: answer lost / a service, servers cut off / back for a moment | 13.7 s / 9.8 s / 31.7 s | 0; the tasks end 12 to 23 s before the next one starts |
| Secret store that never opens after a change of the leader during its first use, 16 tests at once on 6 CPUs | 6 of 128 runs | 0 of 256 |
| 200 random cases of lost answers, short returns and restarts, without the rule of RA-001 / of RA-003 | 32 / 53 with two running | 0 |

Node scaling, virtual time, looks each 30 seconds, before: norca fbd44b75a, norca-platform 3a53ee6:

| What | Input | Before | After |
| --- | --- | --- | --- |
| Time to the place, b has stopped, a is over its quota | machines of b join after 4 / 7 minutes | 12m30s / 18m30s | the same |
| | 12 / 14 minutes | never in 36 h, 45 machines | 28m30s / 32m30s, 13 machines |
| | 45 minutes, `join.deadline` 1h | never in 36 h, 43 machines | 1h32m, 11 machines |
| | 14 minutes, a new leader each 5 minutes | never in 36 h, 45 machines | 32m30s, 13 machines |
| The quota of a ends 3 / 10 / 14 minutes after b began to try a node that never joins | time to the place from then on | 10m30s / 3m30s / 1m | 16m30s / 9m30s / 5m30s |
| The operator of a is gone for 3 hours while its nodes are to join | time to the place | 3h1m30s to 3h5m30s | 23m30s |
| A group of 5 whose work is gone is lowered to 1 | one leader / one each 5 minutes | 55m30s / never in 5 h | 55m30s / 55m30s |
| The own node goes when another one stands by | one leader / one each 5 minutes | 1h10m / not in 5 h | 1h10m / 1h10m |
| The clock of the operator is 12 minutes ahead, machines join after 4 to 12 minutes | time to the place | never in 36 h, 29 machines in vain | 0.5 to 0.7 h |
| The clock is 3 hours behind | time to the place | 0.2 to 0.4 h | 1.2 to 1.5 h: late machines are deleted now, so the group stops as any other |
| Machines in vain in 2 days, one stopped group | `join.retry_after` 1h / 10m | 41 / 115 to 118 | the same |

45 random fleets with the real operator:

| New leader | Looks with waiting work | Longest wait, sum | Machines |
| --- | --- | --- | --- |
| never | 2825 -> 2786 | 878 -> 862 | 898 -> 893 |
| each 5 minutes | 2967 -> 2855 | 1008 -> 900 | 866 -> 891 |
| each 90 seconds | 18963 -> 18963 | 15944 -> 15944 | 783 -> 783 |

With a leader every 90 seconds nothing with a wait happens, as before.

### Lab, the branches of the third round (2026-12-25)

norca fbd44b75a, norca-platform 3a53ee6; scheduler, placement and drain-shutdown on norca ae2d7ccc4 (before BD-001). Real VMs. All six cases are green in their last run. The first run of batch, nodescaler and nodescaler-work had 6, 1 and 2 red checks: each was a fault of its case; the look at the one of nodescaler also gave JR-017.

| Case | Checks | Time |
| --- | --- | --- |
| batch (new) | 218 | 8 min |
| nodescaler, with the join retry | 326 | 121 min |
| nodescaler-work | 108 | 53 min |
| scheduler | 109 | 9 min |
| placement | 105 | 11 min |
| drain-shutdown | 17 | 3 min |

The simulation of the fleet with the real operator is green too (28 min, norca ae2d7ccc4).

### Lab, the rest of the open list (2026-12-26)

norca 5d62ac752, norca-platform 237faa5. Real VMs; real-operator and workbook-chaos are Go tests with the real operator. All eleven cases are green in their first run: 1017 checks, 0 failed. The fix of the secret store came after it, so batch, operator and servers ran again on the last commit, norca 265aff774: 284 checks, 0 failed.

| Case | Checks | Time |
| --- | --- | --- |
| real-operator | Go test | 32 min |
| batch | 218 | 9 min |
| scheduler | 109 | 9 min |
| placement | 105 | 11 min |
| drain-shutdown | 17 | 3 min |
| operator | 43 | 4 min |
| loadbalancer | 68 | 3 min |
| servers | 23 | 2 min |
| workbook-chaos | Go test | 4 min |
| nodescaler-work | 108 | 53 min |
| nodescaler, the full case | 326 | 123 min |

### Default times, and nodes that just joined (2026-12-26)

Simulations with the servers' own autoscaler, a look each 30 seconds. Before: 691809a91. After: 78a961faa.

The default times (`cooldown_on_scale_up` 2 minutes for applications, `settle_timeout` 20 minutes, `unneeded_for` waited for once, `progress_deadline` waits for a node that is on its way):

| Case | Before | After |
| --- | --- | --- |
| load from 2 to 20 instances in 10 minutes: time short of capacity | 14.2 min | 2.0 min |
| load from 2 to 12 instances at once: time short of capacity | 10.5 min | 4.5 min |
| node group from 10 to 2 nodes | 2 h 13 min | 54 min |
| load of 20 minutes on, 25 minutes off, for 12 hours: work that waits | 48 allocation minutes | 122 allocation minutes |

The last one is worse: the nodes go sooner between the waves, and come back for the next.

Nodes that just joined were bought again when the cooldown (10 looks) was over just then, as the means of the last 2 minutes did not have them yet:

| Case | Before | After |
| --- | --- | --- |
| `reserve_datacenter_loss`, 4 nodes needed; nodes join in 0.5 to 3 minutes | 4 | 4 |
| the same, in 3.5 / 4 / 4.5 to 10 minutes | 5 / 6 / 7 | 4 / 4 / 4 |
| `headroom_percent` 50, 8 nodes needed; nodes join in 3.5 to 10 minutes | 9 | 8 |
| check on `cluster.cpu_allocated`, 6 nodes needed, 2 of them just joined; 0 / 1 / 2 / 3 of 4 samples have them | 9 / 9 / 8 / 7 | 6 |

To repeat the second table: `go test ./norca -run TestFleet_ReserveIsBoughtOnce -v` and `go test ./norca/autoscaler -run TestNodeGroupCheck_NodesJustJoined -v`. The VM lab was not run with these changes.

### The last four fixes: RA-012, RV-001, RZ-005 and the mark of a lost node (2026-12-26)

"Before" is norca 78a961faa.

| What | Before | After |
| --- | --- | --- |
| RA-012: two allocations at the same time, real client, network cut, then a drain; `stop_after_client_disconnect = "30s"` | 30 to 34 s | none, the replacement comes 15 s after the end of the old one |
| RA-012: random seeds until the rule breaks, shapes `batch-rules` and `interrupted` | 11 and 31 | none in 15311 seeds of all shapes |
| RV-001: random seeds of the shape `canary` that break the rule | 3 of 237 | none of 3180 |
| RV-001: `BenchmarkPlaceVersions`, 50 groups, 2000 allocations, 200 versions with failed canaries | 2.7 to 3.0 ms | 2.7 to 2.9 ms |
| RV-001: `BenchmarkPlacementSim_Drained`, the same job | 1.4 to 1.5 ms | 0.70 to 0.75 ms |
| RV-001: registering a version of a job with 50 groups and 2000 allocations, `canary = 0` | 0.29 to 0.30 ms | 0.49 to 0.54 ms |

- **Found by the simulation in the first form of the RA-012 fix:** what an update found room for was in the plan while the other
  placements were looked for. A `colocate` rule took it for a neighbour, and the applier refused the plan in each try. Now these updates
  come after all placements. The case is kept as `room-is-no-neighbour.json`.
- **The mark of a lost node** (`fix/node-down-write`): when the write failed, the node stayed ready until the next change of the leader. It is
  tried again after 10 to 20 s, until it is written or a heartbeat comes.
- Two tests failed once each in a full run, for a reason of their own: they keep the first leader, and it lost the election right after
  (`TestTracing_LeaderChangeRootEval`, `TestMetricsStoreSample_ScalingSeriesLeaderOnly`). Not changed.

### The first blocks of the code review (2026-12-26 to 2026-12-27)

"Before" is norca 8dd414962 for the first five rows and a6a552f52 for the others.

| What | Before | After |
| --- | --- | --- |
| B06-001: listings of a watch in 5 s after 410 Gone, without a change | 1572 | 2 |
| RA-017: heartbeats with a new time in the moment of the loss, of 480 | 138 to 158 | 0 |
| RA-011: two allocations at the same time, real client, network cut, then a shorter time in place | 16 to 33 s | none |
| RA-008: plan with 10,000 lost allocations, the check of the applier | 87.5 ms | 85.3 ms |
| RA-008, RA-011: random seeds of the shape `cut-off` until the rule breaks | 126 | none in 5,751 |
| Raft store: disk space, 14 s of entries of 20 KB, peak / end | 1168 / 1243 MB | 588 / 355 to 500 MB |
| Raft store: disk space, entries of mixed sizes, peak | 537 MB | 279 MB |
| Raft store: time of an append, p99 / longest | 6.2 / 11 ms | 7.4 to 8.0 / 31 to 41 ms; the medians are the same |
| Raft store on Windows: time of an append, median / p99 | 0 / 0.55 ms, not synced | 1.0 / 2.0 ms |
| Metrics store: heap for a point | 103.5 bytes | 17.8 bytes |
| Metrics store: insert for 50,000 series | 41.7 ms | 7.5 ms |
| Metrics store: query over 14 days | 176 ms | 1.5 ms |
| Metrics store: start after a crash, 5,000 series | 4.16 s | 0.07 s (50,000 series: 1.16 s) |
| Metrics store: start after a stop / the stop | 0.02 / 1.49 s | 0.07 / 0.04 s |
| Metrics store: first read of the autoscaler | 7.0 s | 0.006 s |
| Metrics store: disk space after a stop | 59 MB | 71 MB |
| Bus: runs of the reload that distrusts a CA in which a connection stayed | 2 of 120 | 0 of 48, and 0 of 24 with the race detector |

### The medium findings of the first blocks, and B10, B12, B13 (2026-12-27)

"Before" is norca f1a185bb02. The simulations of the metrics store have only nodes.

| What | Before | After |
| --- | --- | --- |
| Drain: a look at the claims, 1 / 1,000 / 10,000 nodes | - | 33 / 34 / 27 µs, 16 KB |
| Start of a task: one more synced write | - | 1.1 ms with Badger, 1.4 ms with BoltDB |
| Metrics store: nodes whose history is stored, of 10,000 | about 3,400 (`max_series` full) | 10,000 |
| Metrics store: heap after 12 h, 10,000 nodes | 1.2 GiB | 3.5 GiB |
| Metrics store: an interval, 10,000 nodes | 80 ms | 218 ms |
| Metrics store: disk after 12 h, 10,000 nodes | 0.7 GiB | 2.1 GiB, more than the default of `host_max_disk_size` |
| Metrics store: heap, 1,000 nodes | - | 360 MiB |
| Metrics store: heap after 3 h, 10,000 nodes, `partition_duration = "1h"` | - | 785 MiB |
| Metrics store: disk for 7 days, 500 nodes, partitions of 6 h / 1 h | - | 713 / 774 MiB |
| Metrics store: heap after 7 days, 500 nodes, partitions of 6 h / 1 h | - | 162 / 47 MiB |

### The blocks B11 and B14 to B25 (2026-12-27)

"Before" is the code without the fix. The numbers are from the tests of the branches; "-" stands where only the new code was measured.

| What | Before | After |
| --- | --- | --- |
| Rebalancer, all nodes in one unit, every candidate refused, 1,000 nodes | 4.3 s, 1.93 GB | 3.4 s, 1.26 GB |
| The same, 5,000 nodes | 13.8 s, 6.41 GB | 4.4 s, 1.44 GB |
| The same, 10,000 nodes | 64.6 s, 19.7 GB | 5.1 s, 1.50 GB |
| Rebalancer, refused by CPU and memory, 1,000 / 5,000 / 10,000 nodes | 0.49 / 13.9 / 55.5 s | 0.12 / 2.0 / 3.3 s |
| Rebalancer, a plan is found, 1,000 / 5,000 / 10,000 nodes | 0.50 / 3.0 / 7.8 s | 0.40 / 2.3 / 5.2 s |
| Autoscaler: evaluations of a policy with a fast source in 12 s, beside 60 policies with a query of 1 s | 2 | 12 |
| The same, beside 10 policies with 30 queries of 1 s | 1 | 12 |
| Autoscaler: time between two evaluations at an interval of 10 s, median / largest, 2,800 policies beside 200 slow ones | 19.1 / 20.1 s | 10.0 / 10.0 s |
| The same, 2,980 beside 20 with 20 queries each | 21.4 / 40.2 s | 10.0 / 10.0 s |
| Validation of a job without an expression | 0.08 ms, 51 KB | 0.06 ms, 48 KB |
| Validation of a job with 100 host names | 0.74 ms, 328 KB | 0.44 ms, 203 KB |
| Validation of a job with an expression of the largest size | 1.7 ms, 2.1 MB | 0.71 ms, 0.33 MB |
| Validation of a job with 200 patterns for host names | 2.2 ms | 1.4 ms |
| Reading a filter with 1,000 IDs joined by `or`, with the fork of go-bexpr | 24 ms | 19 ms |
| Heartbeat of a client over the network, with the check of the clocks, median of 5 runs | 124.2 µs, 3,029 B, 69 allocations | 122.8 µs, 3,237 B, 74 allocations; the same within the noise |
| Look of the leader at the clocks of 10,000 clients, every 10 s | - | 1.5 ms |
| Check of a request before it goes to the Raft log, 1,000 allocations | - | 0.66 ms (encoding 10.6 ms, decoding 21.3 ms) |
| Limit of the objects of a kind in the apply, 100 / 100,000 objects | 29.6 µs / 11.9 ms | 28 / 24 µs |
| Apply of 7,280 deletions with their events | 145 to 177 ms without events | 198 ms, 3.3 MB in the event buffer |
| DNS server of a client: queries for unknown names, 20,000 names | 20,000 entries, 83 MB | 1,024 entries, 176 KB |
| DNS server of a client: blocking queries of an ordinary node per hour | 427 to 432 | 365 to 545 |
| Network policy with 16,384 prefixes on a node | - | 0.5 to 1 s |
| Lookup of a service without case, 100,000 registrations | - | about 4 µs |
| Write of a service registration | 12.5 µs | 15.3 µs, 0.5 to 0.7 KB more |
| Kept network rules of 100 allocations, 12 KB / 230 KB each, Badger | - | 0.21 / 0.32 s |
| The same, BoltDB | - | 0.02 / 0.10 s |
| Release binary for Linux | 207,348,008 bytes | 205,854,496 bytes |

### The low findings and the lab (2026-12-28)

| What | Before | After |
| --- | --- | --- |
| Start of a client outside every cloud: from the cgroups to the drivers, on a machine of the lab | 11.8 and 13.9 s (up to 21 s on others) | 3.0 s |

## Checks

- Scheduler, state, deployments, autoscaler, rebalancer, command, agent, client, api, Rigger and UI tests on the merged tree, and `./norca` and `./client` with the race detector too.
- Random seeds of the simulation in five shapes, and random jobs against the reconciler in three modes.
- The lab: a new case `scheduler` with 9 steps on 6 machines, and the cases `rebalance`, `appscaling` and `gate`.
- Third round: the lab cases in "Lab, the branches of the third round".
- The rest of the open list: the tests of all packages of the joined norca (race detector for the servers, clients, scheduler and state) and of norca-platform, and the lab cases in "Lab, the rest of the open list". After the fix of the secret store the whole `./norca` again (2359 tests), with `structs`, `state` and `secretstore`. Seven tests that failed now and then under load are mended; each was a fault of the test, but TestSeal_SecretCoreLeaderChange also showed the fault of the secret store.
- The first blocks of the code review: the tests of all packages of the joined branch, `./norca` with 2404 and `command/agent` with 633 tests. Two tests of `raw_exec` need a container with an init process and pass there. The lab has not run on these fixes yet.
- All blocks on the joined branch: `go vet` for Linux and Windows, the check of the log calls, the linter on the changed lines, the notices, the test groups and the release builds for Linux and Windows. The linter has two notes, both that a call cannot be inlined.
- All packages of all modules passed. `./norca` has 2534 tests, `./client` 289, `./command/agent` 664 and `./scheduler` 957. The docker driver ran with a daemon (20.10, cgroups v1). The other drivers and the allocation runner ran on a machine with cgroups v2 (kernel 6.1) too.
- With the race detector: `./norca`, `./client`, `./helper`, and of the servers the state store, the event stream, the drainer, the deployment watcher, the autoscaler, the backups, the rebalancer and the structs, with all below them. It found one race in the client and one in a test, and one more test that depended on the order of two connections. All three are fixed, and these tests passed again. One test of a memory limit fails with the race detector only, because a program built with it ends in another way at the limit.
- The UI: 1793 of 1795 tests passed, 2 are skipped.
- The configurations, policies and jobs that the deployer writes were read by the joined agent, and the ones that have to be refused were refused.
- Not run: the lab, a Windows node, Docker with cgroups v2 or the containerd store, a real GPU, a real QEMU guest, a real reboot, a store for backups that hangs, clocks that are really wrong.
- The old end-to-end tests (`norca/e2e`) are removed (9586ef47f2); new tests took their place, by the list in [e2e-scenarios.md](../e2e-scenarios.md).
- Not run: the tests on Windows, a real Consul or Vault. The compliance audit ran on 2026-12-26: no candidate for BUSL code, and nothing new from this round (`clean-room-result`).
- The low findings (2026-12-28): the full Go suites on the state before the last eleven commits, then the tests of the packages that they change and the whole `./client`, the linter, the notices and the release build. 15 cases of the lab passed: csi, kernel, packs, rebalance, scheduler, placement, alpine, standby, traefik, consul, observability, gate, clients, batch and nodescaler-work. The last three passed after the fixes above, and of batch and nodescaler-work only the step that had failed ran again.
- The Raft fixes (2026-12-28): the whole suite of the library with the race detector, on 64 and 32 bit and with the integration tests; all tests of `./norca` twice and `./command/agent` once with it. The test `raft-compat` of the library fails, with and without the fixes. The CI of the library does not run on GitHub. Not run: a real disk that hangs in the lab.
