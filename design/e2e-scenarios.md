<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# The old e2e suites: what is worth taking over

`norca/e2e` held the end-to-end suites of the original version. It is removed since 9586ef47f2 (2026-12-27), and new tests took the place of the scenarios chosen below. This document compared their scenarios with the tests that existed at that time, and lists the ones that were worth writing again.
Base: norca 8f2d656baa, 2026-12-27. The comparison was made by reading; section 8 says what that leaves open.

## 1. Short answer

- **The code is not worth reviving.** It still compiles (`go vet ./e2e/...` in Linux), but no suite is part of a regular run and hardly any would work: the helpers call a program and a service named `nomad`, the clusters come from Terraform on AWS, and many jobs need a hosted Consul or public images. `acl`, `auth` and `workload_id` come closest, because they use only the API.
- **The ideas are.** Of 155 scenarios, about half are covered today. 16 are missing and 55 are covered only in part.

| | Covered | Partly | Missing | Obsolete | All |
| --- | --- | --- | --- | --- | --- |
| Scenarios | 73 | 55 | 16 | 11 | 155 |

- **Today's Go tests, those of the code review included, are stronger where a decision is made:** what the scheduler, the reconciler, the deployment watcher or an endpoint answers. They cover more cases, and more exactly, than the old suites did.
- **They are weaker where something real has to happen:** a process, a cgroup, a mount, a killed agent, a volume that moves between two machines. Most of these tests use the mock driver. The VM lab covers a good part of that, and most of the gaps below are what neither of the two does.

So the two do not replace each other. The review tests need no counterpart of the old suites; what is missing is a short list of checks with real drivers and real machines (section 4).

## 2. The three kinds of tests

| | Old e2e suites | Go tests | VM lab (`norca-lab`) |
| --- | --- | --- | --- |
| Runs | never | in CI: scheduler, state, structs, helpers and some more, without root, Docker, Consul or Vault. Client, drivers, command and most server tests: by hand | by hand, a full run takes hours |
| Real drivers | yes | some driver tests, as root | yes: docker, exec, raw_exec, java |
| Several machines | yes | several servers in one process | yes |
| Failure of a machine | hardly | simulated | yes: power, network, killed agents and servers |
| Strong at | the way from the job file to the running task | rules, limits, orders of events, races | failover, networking, upgrades of the configuration, long runs |
| Weak at | assertions: many only wait for "running" | whatever the mock driver hides | many small variants |

Two facts limit what "covered by a Go test" means:

- **cgroups.** The container in which we run the Linux tests has cgroups v1. The lab machines, like current distributions, have v2. `TestExecutor_IsolationAndConstraints`, the only test that looks at the namespaces, the root directory and the memory limit of a started exec task, is skipped on v2. The tests written for v2 are skipped in our container. So the v2 code runs in the lab, but no test looks at its details.
- **Consul and Vault.** Tests that need a real one skip silently when the program is not on the PATH. Our container has neither.

## 3. Where today's tests are clearly better

| Area | Today |
| --- | --- |
| Ends of tasks (`taskevents`) | `client/allocrunner/alloc_runner_work_test.go` plays about 100 ways to end and compares events, flags and status with `norca/structs/testdata/task_ends.json`. The servers' tests read the same file, which holds both sides together. A pattern to use elsewhere |
| Affinities, spreads, limits of updates | tables with exact scores and numbers, and simulations; the old tests passed when a score was missing |
| Reschedule delays and deadlines | the time itself is checked, not a fixed sleep |
| Drains and disconnected clients | lab cases with power loss and cut networks; the old suite for disconnected clients was switched off |
| Event stream | exact start index, promotion events |
| Networking, load balancers, native mTLS | real traffic in the lab; the old suites asked only whether the allocations run |
| Built-in secrets, renewal of credentials | Go and lab |
| CSI volumes: capacity, snapshots, requests, claims | lab plugin, a real driver in the lab, and Go tests of the claims (written in the round after this base) |

## 4. What to take over

Value is high when a failure would lose work, data or a boundary **without anybody noticing**. Size: S up to a day, M a few days, L more, as work for a person. No code is taken over; each is written new against today's helpers.

### 4.1 First: high value

| # | Scenario | How we would write it | Where | Size |
| --- | --- | --- | --- | --- |
| 1 | **The client agent is killed and comes back.** Old: kill the agent ten times, the task keeps its process. Today every restart is an orderly one, and the client's state store has only been reopened after a clean close | raw_exec, exec and docker tasks append "process ID, time" to a file at each start, plus one task that restarts all the time. Kill the agent with SIGKILL and start it, 10 to 20 times at random moments. One start for each steady task, never two living copies, no new allocation, the restart count never goes down | lab `scheduler` | M |
| 2 | **A volume moves with its job.** Old: a drain of the writer's node, but the result was never checked | A job counts in a file on a single-writer volume. Drain its node: it goes on counting on another one, never two writers, and the plugin lives until the last unmount. Then the same with the node powered off | lab, three nodes with a CSI plugin | M |
| 3 | **The next allocation finds the data** of the one before on a CSI volume. The lab writes a file and never reads it from a second job | One more job in the existing case that reads the file | lab `csi-seaweedfs` | S |
| 4 | **An exec or java task sees only itself.** Old: the task is process 1, and `alloc exec` sees no process of the host | One table for exec and java: process number, visible processes, the same through `alloc exec`, and `pid_mode = "host"`. Extend `TestExecutor_IsolationAndConstraints` to v2 | Go as root on v2 (4.4) | S |
| 5 | **A failing release does not take the service down.** Old: rolling update to a version that fails, with and without `auto_revert`. In the lab only a canary was ever reverted | Three instances, a rolling update to a failing version: (a) without `auto_revert`, (b) with it, (c) a canary that fails. At every look at least `count - max_parallel` old healthy ones run; (b) ends with one revert and no loop | lab `placement` | M |
| 6 | **The same job ID in two namespaces.** Old: `job stop` without the right namespace stops nothing. Today only `job restart` is tested with two namespaces | A table over the commands that change something: stop, revert, scale, dispatch, periodic force. The other namespace stays as it was: count, events, status | Go in process, `command` | S |
| 7 | **The task API socket refuses.** Old: no token 401, bad token 403, workload identity 200. Today the lab uses good tokens only, and no test reaches the check itself | No token, unknown, malformed, expired, identity of an ended allocation, valid token, valid identity; ACL on and off. The status code is part of the check | Go in process, `command/agent` | S |
| 8 | **A right ends when its policy or role is deleted** while the token lives | A token with a policy and a role. Delete one, then the other; the right is gone on the server, and on a client after its cache time | Go in process | S |
| 9 | **Refusals through a client agent.** Old: every request once to a server and once to a client. Today the refusals are tested on servers | Four tokens, five requests, one server and one client-only agent, status codes checked | Go in process | S to M |
| 10 | **Artifacts:** archives, git, checksum, the size and file limits, and that the download can only write where it may. Today one plain file is loaded, as root and from the internet | A table against a local HTTP server and git repository: file, zip, tar.gz, git into `local/`, `../alloc/` and the shared directory; wrong checksum; an archive over each limit; a write outside. The test must fail, not pass, when the kernel lacks the isolation | Go; the isolation part as root on a real kernel (4.4) | M |
| 11 | **`nomadService` in a template.** Old: a service of another namespace is not visible. Our Consul and NATS modules rest on this function, and no test looks at what it returns | The same service name in two namespaces, with ACLs; the file lists only its own, and follows one more and one less instance | Go in process | S to M |
| 12 | **`read_only` of a volume** on its way from the job to the mount. The hook combines three settings, and no test has one of them set | Table in `volume_hook_test.go` for host and CSI volumes, plus one refused write with docker | Go, one lab step | S |
| 13 | **A service returns once after a check restart** | A raw_exec service whose check reads a file: failing, restart, healthy, exactly one entry in the catalog | lab `further-fixes` | S |
| 14 | **Lifecycle hooks with a real driver,** above all `poststop`. The dump module of PostgreSQL saves its data there | A batch and a service job; each task writes "start" and "end" to one file, and the order is checked. Also with a stop, and with an agent restart during prestart and poststop | lab `scheduler` | M |

### 4.2 Second: medium value, small

| Scenario | Where |
| --- | --- |
| `memory_max` down to the cgroup, exec and docker; above it the task ends as out of memory; with the setting off the plain limit holds | lab `single`; Go as root on v2 |
| Known load, right numbers: tasks that hold 64 MB and burn half a core; `alloc status -stats`, Prometheus format and history agree. The autoscaler and the rebalancer decide by these | lab `observability` (M) |
| Devices of a task still work after a neighbour was stopped or the agent restarted | Go as root on v2, or lab `single` |
| Dispatch: every child reads its own payload and metadata | lab `batch` |
| A new version of a running `sysbatch` job: the old task ends first, each node does the new one once | lab `placement` |
| `alloc exec` over a server to another node: 1 MB through stdin, exit code, window size | lab `clients` |
| Power loss of a client with `max_client_disconnect`: it returns within the limit without its tasks | lab `batch` |
| `auto_promote` with two groups; canary tags are replaced in the catalog after the promotion | lab `scheduler` |
| A template waits for a key, starts when it comes, restarts once on a change; exec and docker read files from the shared directory | lab `consul` or `noconsul` |
| The native mTLS sidecar while the agent restarts: no lost request | lab `multidc-mtls` |
| A blocked job runs when the metadata of a living node changes | Go in process |
| The source of a job after `job revert` and after an automatic revert is that of the old version; it is refused to a token of another namespace | Go in process |
| Only `env`, only `file`, or none in the `identity` block: the token is nowhere else | Go in process |
| A restart of a whole allocation that has ended is refused and starts nothing | Go in process |
| A group check restarts all tasks, a task check only its own | Go in process |
| A service changes its provider in place and leaves the old catalog | lab `consul` |
| Data in a host volume after a stop and a new run | lab `rebalance` |
| Tokens of Consul services are revoked when the allocation ends | Go in process |

### 4.3 Later, or only on a decision

- **Rolling upgrade with two binaries** (`upgrades`): servers first, then clients, while jobs, volumes and a deployment are under way. Large, and pointless before there is a release to upgrade from. From then on it belongs to the most important cases.
- **Consul Connect, script checks, an external Vault:** tests are worth their price only if these stay promised features. The cheapest step is one pinned Consul and one OpenBao program in the test container, so that existing Go tests stop skipping.
- **The UI against a real cluster:** its tests all use a mock server. A first step is small (the lab asks for `/ui/` and one script), five pages in a browser are more.
- **Windows clients:** the lab has none. Only if they become a supported target.
- Low value: scores of two spreads on different attributes, `alloc logs -f` with both streams, evaluation priority kept over a deployment, `-keep-ineligible`, remote tasks.

### 4.4 Go tests on a real kernel

Rows 4 and 10 and two of the second table need cgroups v2 or the kernel's filesystem isolation, which our container lacks. The way with the least effort: build the test program with `go test -c`, copy it to a lab machine, run the chosen tests there as root, and collect the output as a lab step. This also runs the existing v2 tests, which nobody runs today. A skipped test must count as a failure in that step.

## 5. A sensible order

1. **Go in process:** rows 6 to 9, 11 and 12. They need no lab and run on every machine.
2. **The step of 4.4,** first with the tests that exist, then rows 4 and 10.
3. **Lab steps** 1, 2, 3, 5, 13 and 14, written before the next full lab run, so that one run covers them.
4. The second table, next to work in the same area. The review of a block is a good moment for its rows.

## 6. All suites

| Suite | Covered | Partly | Missing | Obsolete | Main gap |
| --- | --- | --- | --- | --- | --- |
| acl | 6 | | 1 | | row 8 |
| affinities | 3 | | | | |
| alloc_logs | | 1 | | | follow both streams |
| artifact | | 2 | 3 | | row 10 |
| auth | 1 | 1 | | | row 9 |
| clientstate | | 4 | | | row 1 |
| connect | 1 | 5 | | 1 | traffic; sidecar over an agent restart |
| consul | 5 | 4 | | 1 | canary tags, group check, script checks |
| consultemplate | 2 | 3 | | | row 11 |
| csi | 4 | 1 | 2 | | rows 2 and 3 |
| deployment | | 1 | | | `auto_promote` |
| disconnectedclients | 3 | 1 | | | power loss within the limit |
| eval_priority | 1 | 1 | | | |
| events | 2 | 1 | | | reason of a blocked evaluation |
| example | | | | 3 | |
| isolation | 2 | 3 | 5 | 1 | row 4, devices |
| jobsubmissions | 4 | 1 | 1 | | source after a revert |
| lifecycle | | 2 | | | row 14 |
| metrics | | 1 | | 1 | right numbers |
| namespaces | | 1 | | | row 6 |
| networking | 3 | | | | |
| nodedrain | 5 | 1 | | | |
| nomadexec | | 1 | | | stdin and terminal over the whole way |
| operator_scheduler | 1 | | | | |
| oversubscription | | 1 | 1 | | `memory_max` |
| overlap | 1 | | | | |
| parameterized | | 1 | | | payload |
| periodic | 1 | | | | |
| podman | | | | 1 | another project |
| quotas | | | | 1 | was empty |
| remotetasks | | 1 | | 1 | another project |
| rescheduling | 7 | 5 | | | row 5 |
| scaling, scalingpolicies | 2 | 1 | | | row 6 |
| scheduler_sysbatch | 4 | 2 | | | new version while running |
| scheduler_system | 1 | | | | |
| servicediscovery | 3 | 2 | | | row 13 |
| spread | 1 | 1 | | | |
| taskevents | 4 | | | | |
| ui | | 1 | | | real cluster |
| upgrades, bin | 1 | | 1 | 1 | two binaries |
| vaultcompat, vaultsecrets | 2 | 1 | | | |
| volumes | 1 | 2 | | | row 12 |
| workload_id | 2 | 2 | 2 | | row 7; one missing row is Windows only |

`execagent`, `e2eutil`, `framework`, `v3` and `terraform` hold no scenarios of their own.

## 7. Technique

**Worth keeping**

- Each start of a task **appends** a line to a file. This is the best detector of a second copy.
- "It stays so for N seconds" as a check of its own, for what must not happen.
- On a failure, print the cause with it: the scores of a wrong placement, the evaluations of a job that found no place, the logs of the plugin when a volume test fails.
- One table of cases for all drivers (`ExecTaskStreamingBasicCases`), so that a new driver gets them for free.
- The same assertions against a server and a client agent.
- What is left behind is an assertion: tokens after the end, processes after the stop, entries in the catalog.

**Not to repeat**

- "The allocation runs" as the only assertion, and assertions that hold for an empty list.
- Errors that are stored and never looked at. Two old tests pass when the thing they test fails.
- A look right after a change, which may still see the old state. Wait for the new version or index.
- Fixed sleeps, and any error accepted as a refusal: check the status code and the text.
- Tests that are always skipped and still look like cover.

**Repairs in today's tests, found on the way**

- `norca/acl_test.go`: the cases "token expired" of the two tests that resolve tokens ask with a new random ID, never with the expired token. Expiry is tested elsewhere.
- `client/allocrunner/alloc_runner_test.go`, the test of a failing sibling: the search for the event uses `!=` where `==` is meant, so it cannot fail.

**To decide**

- What should happen when the client's state has an allocation but has lost the entry of its task? The old suite recorded that a second copy starts. Whether that is still so was not checked.
- A failed allocation of a `system` job without attempts left is placed again at the next evaluation of the job, whatever caused it. If this is wanted, a server test should state it.

## 8. Limits of this comparison

- Everything comes from reading. No old suite was run, and no new test was written to prove a gap.
- Not every Go test that counts as cover was opened; some were matched by their name and place. A "covered" may therefore be weaker than it looks.
- The most valuable gaps of section 4.1 were checked a second time in the code, by searching for tests that would close them. A test under an unexpected name could have been missed.
- The numbers count scenarios of the old suites. What neither the old suites nor today's tests think of is not in them.

## 9. What happens to `norca/e2e`

Decided on 2026-12-27: the scenarios of section 4.1 and the applicable ones of 4.2 are written again, then `norca/e2e` is removed, with its targets in the makefile and the dependencies that only it needs. `drivers/exec2/e2e` stays: it belongs to that driver.
