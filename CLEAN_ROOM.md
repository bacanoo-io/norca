# Similarity audit

Measures how similar the code Norca wrote independently is to the HashiCorp
code it must not be derived from, with [Dolos](https://github.com/dodona-edu/dolos) (MIT,
Ghent University), and records only file pairs and scores.

## Terms

"Clean room" was used in this project for four different things. None of them
is the two-team procedure the words usually mean, in which the people who
write the code have never seen the protected work. Each has its own name now:

| Name | What it is | Earlier name |
| --- | --- | --- |
| Independent reimplementation from interfaces | The 45 files of Nomad v1.6.5 with a BUSL-1.1 header were left out of the import and written again from the MPL code that uses them, without the originals | clean room replacements |
| Independent development under source rules | Features whose Nomad counterpart was Enterprise only, built from Norca's own design; the rules say which sources may be used | clean room development |
| Independent fix from the public issue | A defect that HashiCorp fixed in a BSL release is fixed from the public issue and the changelog, without the BSL code or diff | clean room rule |
| Isolated-environment fixes | The fixes of the code review of October 2026, made on an empty drive with only the Norca repositories on it. There is no protected original behind them: the name is about the environment | clean room fixes |

The audit finds the code by labels. A commit made under one of the rules
above ends with a `Source-Rule:` trailer that names it:
`reimplementation`, `independent-development`, `independent-fix` or
`isolated-environment`. Commits before 2026-11-14 say "clean room" in their
message instead, and the fixes of October 2026 carry `// clean room bugfix:`
comments in the code. These older labels stay as they are; they mark where
the rules applied and do not say that a protected original existed.

One person, the maintainer, filled the roles of analyst, developer and
auditor, with AI coding agents (Claude) writing the code. The roles were
separated by sessions and working environments, not by people. What shows
that the code is independent is the similarity audit below, which measures
the result.

## Who runs it

The **auditor** role only: the maintainer, outside the environment in which
Norca code is written, and never a Claude session that works on Norca code.
The source rule of Norca (the
[license page](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/introduction/license.md) of the
documentation) keeps HashiCorp code published under
BSL 1.1 out of the development environment; this audit needs that code as the
other side of the comparison, so it runs in a throwaway container. The scripts
and a step-by-step description of the comparison and its parameters are in
`clean-room-audit/` of the Norca repository (`clean-room-audit/README.md`).
This document is also kept, with the same content, as `cleanroom\README.md` of
the private lab repository:

- `audit.ps1` starts `node:24-bookworm` with three mounts only: the
  `clean-room-audit/` directory (read-only), the Norca checkout it belongs to
  (read-only) and the output directory.
- Inside, `run.sh` clones Norca from that checkout (or from a URL given with
  `-NorcaUrl`) and fetches the two compared Nomad tags from GitHub (with
  retries), extracts the compared files to `/work`, runs Dolos and hands the
  results to `report.mjs`.
- `report.mjs` writes `pairs.csv` and `summary.md`: file names and scores, no
  source code. Dolos' own `files.csv` and `kgrams.csv` (which contain code) and
  its web view stay in the container, which `--rm` removes.

Developers and Claude sessions may read `summary.md` and `pairs.csv`; they do
not run the script, open the container or look up the HashiCorp files a pair
names. A pair that needs a closer look goes to the auditor, who compares the
code outside the development environment and records only the conclusion.

## Sets

| Set | Norca side | HashiCorp side |
| --- | --- | --- |
| `busl` | Every file at `-NorcaRef` with the same extension in the directories of the 45 left-out files (the independent reimplementations live there) | The 45 files of Nomad v1.6.5 with a BUSL-1.1 header, as listed in the Norca import commit |
| `full` | Every file of the Nomad code that Norca wrote (new since the import); for a file Norca changed, only the lines it added to its v1.6.5 file | For a new file: every file of the same language of `-FullTag` (default: the newest release of any major version), whatever its path, with the MPL baseline; for the added lines: the lines HashiCorp added to the same file between v1.6.5 and `-FullTag` |
| `bugfix` | The lines each commit made under the rules added to a file (`commits.txt`, plus every commit with a `Source-Rule:` trailer or whose message mentions "clean room" or the former "white room") | The lines HashiCorp added to the same file between v1.6.5 and `-BslTag` (default: the newest v1.x.y tag) |

Go, JavaScript and TypeScript files of the `busl` set are compared by syntax
tree, everything else (Handlebars, SCSS, and all `bugfix` fragments, which do
not parse on their own) character by character. Only pairs across the two
sides are reported.

The report calls the other file of a pair the **HashiCorp file**. It comes from
a release that is under BSL 1.1 as a whole, but the file itself is not always
under it: some directories of the later releases kept MPL 2.0 headers (the
licence review of 2026-11-13 names `api/` and `plugins/` among them). The
report gives the name of the file, not its license; the header of the file
says which it is.

## Running

From the root of a Norca checkout:

```powershell
.\clean-room-audit\audit.ps1                                   # both sets, newest BSL tag
.\clean-room-audit\audit.ps1 -Sets bugfix -BslTag v1.10.5 -Threshold 0.3
.\clean-room-audit\audit.ps1 -Sets full -OutDir clean-room-result-full     # newest release, every path
```

The `full` set is run on its own into `clean-room-result-full/`: the published
`busl` and `bugfix` runs keep comparing with the newest v1 release, the `full`
run compares with the newest release of any major version. A new file is a
candidate there only if it resembles a HashiCorp file more than HashiCorp's own
v1.6.5 code does; a changed file is judged by the lines Norca added to it,
against the lines HashiCorp added (whole files would measure their common MPL
ancestor). The review of the candidates, with the auditor's verdict for each,
is kept next to the result as `review.md`.

Needs Docker and internet access (for the HashiCorp side). The result replaces
`clean-room-result/` of the checkout, to be committed: `pairs.csv` has every
pair at or above the threshold, `summary.md` the commit, tags, counts and
candidates of the run.
`norca/scripts/compliance-audit.sh` checks that it is in the repository. A mechanics test without any BSL code
writes elsewhere: `-Sets bugfix -BslTag v1.6.4 -OutDir <dir>` (an MPL release).

## Reading the result

Similarity is the share of the two files covered by common fragments (0 to
1). Dolos compares the syntax tree, so names and literals do not count: two
table-driven Go tests or two Ember page objects with different content but the
same shape score high. Two measures separate this from copying:

- **MPL baseline.** For every BUSL file the report gives the highest similarity
  of HashiCorp's own MPL files (the files Norca imported from v1.6.5) to it.
  Short Ember files (mirage models, abilities, page objects) reach 0.8 to 1.0
  against each other, because HashiCorp writes them all from the same pattern.
  A file Norca added is a **candidate** only if it is at or above the
  threshold (default 0.4) and above that baseline.
- **Character level.** Every same-path pair (an independent reimplementation and the
  BUSL file it replaces) is compared once more character by character, which
  also counts names, literals and comments. A high syntax score with a low
  character score is shared structure; both high is a reason to look closely.
- **Restored MPL files.** v1.6.5 replaced some MPL files with BUSL files. A
  Norca file at such a path that matches the MPL file of the anchor (the
  import's second parent, the last release/1.6.x commit before the license
  change) in all but at most 10% of its lines, module path and Norca header
  lines aside, is HashiCorp's MPL code brought back. The BUSL file grew out
  of it, so they resemble each other; the report lists such files on their
  own and never as candidates.

In the `bugfix` set, generated code (`structs.generated.go`) matches
legitimately; same-path pairs (Norca and HashiCorp changing the same file)
matter most.

The auditor records a verdict for every candidate (independent,
interface-bound, or to be rewritten). The record for the pages of the documentation is:
date, Dolos version, Norca commit, BSL tag, threshold, the candidates and their
verdicts.

## Multiregion deployments

Nomad v1.6.5 (MPL 2.0) contains the public side of multiregion jobs: the
`multiregion` block of the jobspec (`jobspec/parse_multiregion.go`), the
structures `Multiregion`, `MultiregionStrategy` and `MultiregionRegion` with
their copy, canonicalization and plan diff code, the HTTP API, the CLI
commands (`deployment run`, `deployment unblock` and the multiregion output of
`job run`, `job plan` and `job status`) and the region forwarding of the RPC
layer. The behaviour itself was Enterprise only, and HashiCorp never published
it. The MPL tree has stubs in its place, built with the `!ent` tag, that do
nothing or return an error:

- `job_endpoint_oss.go`: `multiregionRegister`, `multiregionStart`,
  `multiregionDrop`, `multiregionStop`, `multiregionCreateDeployment`,
  `interpolateMultiregionFields`, `multiregionSpecChanged`;
- `structs/structs_oss.go`: `Multiregion.Validate`;
- `deploymentwatcher/multiregion_oss.go`: `nextRegion`, `RunDeployment`,
  `UnblockDeployment`, `CancelDeployment`.

Norca replaced these stubs with its own implementation in the import commit
`18349e4ef` (paths relative to `norca/`, the `nomad/` directory before
2026-11-02):

| File | Content |
| --- | --- |
| `norca/job_endpoint_multiregion.go` | Registration in every listed region: per-region interpolation, peer registrations, deployments that wait in the pending state, stop and drop |
| `norca/structs/multiregion.go` | Validation of the `multiregion` block |
| `norca/deploymentwatcher/multiregion.go` | The rollout across regions: pending, running, blocked and unblocked deployments, `max_parallel`, `on_failure`, retries after a partition, `Deployment.Run`, `Unblock` and `Fail` by hand |
| `ui/app/components/jobs/multiregion-timeline.*` | The region timeline of the UI |

The tests are next to each file (`*_multiregion_test.go`,
`multiregion_test.go`). `norca/deploymentwatcher/multiregion.go` keeps the
HashiCorp copyright line of the MPL stub it replaced, because it keeps that
stub's function signatures and doc comments; the other files are new and
carry only the Norca header.

What the audit covers: the UI timeline is in the `busl` set (the directory of
the ACL UI files). In the 2026-11-08 run its highest pair is 0.108, and it is
not a candidate. The Go files are in neither set. Their directories hold none
of the 45 BUSL files, and HashiCorp's implementation is not public, so there
is no file to compare them with. The import commit is not in the `bugfix`
set.

**Removed on 2026-12-04.** Norca no longer has multi-region jobs: a job runs in
one region. The files of the table above, their tests, and the multi-region
parts of the CLI, the API, Rigger, the autoscaler and the UI were deleted
(norca commits `dc54064a0` to `8083662e4`). This section stays as the record
of what was written and audited.

## Server roles and standby servers

Nomad v1.6.5 (MPL 2.0) contains only the public side of non-voting servers:
the `non_voting_server` agent option, the `nonvoter` Serf tag, the bootstrap
that counts voters only, and the `!ent` stubs of `nomad/autopilot_oss.go`
(`autopilotPromoter`, `autopilotServerExt`, `autopilotConfigExt`), which return
autopilot's default promoter and nothing. Nomad Enterprise had non-voting
servers, redundancy zones and an enterprise autopilot; HashiCorp never
published that code.

Norca designed server roles, standby failover and observers from its own
requirements (design document `raft-observers-and-hot-standby.md`). The sources
were the Norca tree, `hashicorp/raft` (the `bacanoo-io/raft` fork) and
`hashicorp/raft-autopilot` v0.1.6 (MPL 2.0: the `Promoter` interface and the
`StablePromoter`). No Enterprise code, binary or documentation, and no
HashiCorp source or documentation of a BSL release was used. The commits say
"clean room":

| Commit | Content |
| --- | --- |
| `8087e57bc` (phase 1) | `server { role = "voter" \| "standby" \| "observer" }` instead of `non_voting_server`, the Serf tag `raft_role`, the role promoter (voters promoted when stable, observers and standbys never), `bootstrap_expect` counting voter-role servers, the role in the API and in `operator raft list-peers` |
| `8dd43588b` (phase 2) | autopilot `target_voters`, `standby_failover_after` and `standby_cooldown`; standby promotion when a voter fails and demotion when it returns; `operator raft promote-standby`; the `Server` event topic and the standby metrics |
| `2914fa12f` (phase 3) | `backup { prefer_observer = true }`: the leader asks a healthy observer to take the scheduled and manual backups (RPC `Backup.TakeForLeader`, server certificate, current leader only, the same backup configuration by fingerprint) and records them; `TakenBy` instead of `LeaderID` in the record and the manifest |
| phase 4 | the server that receives a job registration checks it before forwarding it to the leader (the mutators without webhooks, then the job validation) and runs a dry run of the placements on its own state on request (`dry_run_capacity`, also for plans); `limits { token_read_* , token_write_* }`: request limits per ACL token on the HTTP API of the servers |
| `a99a443c4` (2026-11-12) | five rules of the standby failover put right after a review: a manual failover without `-replace` does not wait for `standby_failover_after`; a voter is demoted for its role only while the voters that are left keep a healthy majority; the cooldown counts from the change as it shows in the autopilot state; `promote-standby -replace` removes nothing unless a promotion can follow; with a target a failed voter is not removed before the failover time |
| `9469d0d5f` (2026-11-12) | the autopilot configuration is part of the Raft snapshot, so a server that restored its state from one keeps what `operator autopilot set-config` set |

The files (paths relative to `norca/`): `norca/server_role.go`,
`norca/autopilot_promoter.go`, `norca/server_standby.go`,
`norca/structs/server_role.go`, `norca/stream/topics_server.go`,
`norca/backup_observer.go`, `norca/backup/delegate_test.go`,
`norca/autopilot_promoter_rules_test.go`, `norca/fsm_autopilot.go`,
`norca/state/autopilot_restore.go`,
`norca/job_endpoint_edge.go`, `command/agent/http_ratelimit.go`,
`api/server_role.go` and `command/operator_raft_promote_standby.go` are new and
carry only the Norca header. `norca/autopilot_oss.go` keeps the HashiCorp
copyright line of the MPL stubs it fills, because it keeps their signatures and
doc comments.

What the audit covers: the new files are in neither set. Their directories
(`nomad/`, `nomad/structs/`, `nomad/stream/`, `nomad/backup/`, `nomad/state/`,
`api/`,
`command/`, `command/agent/`) hold none of the 45 BUSL files, and HashiCorp's
implementation is not public, so there is no file to compare them with. The
lines these commits added to files that come from v1.6.5 (for example
`nomad/autopilot.go`, `nomad/leader.go`, `nomad/server.go`,
`nomad/operator_endpoint.go`, `nomad/job_endpoint.go` and the generated
`structs.generated.go`) are in the `bugfix` set: the commits say "clean room",
so `run.sh` compares them with the lines HashiCorp added to the same files up
to the BSL tag.

## CPU usage of raw_exec tasks

In Nomad v1.6.5 (MPL 2.0) the executor without isolation, of the `raw_exec` driver
(`drivers/shared/executor/executor.go`, `pid_collector.go`) measures the CPU
of a task as the sum over the processes it finds in a scan every five seconds.
A task that keeps starting processes shorter than the scan reads as nearly
idle, which Norca saw in its own lab (2026-11-12, the load generator of the
step `appscaling-load`) when the autoscaler scaled on that number.

Norca reads the CPU time of the task from the `cpu.stat` file of its v2 cgroup
instead (2026-11-13, the commit says "clean room"). The sources were the Norca
tree: the cgroup the executor already makes for the task
(`executor_universal_linux.go`, `client/lib/resources/containment_linux.go`)
and the `exec` driver of v1.6.5, which reads the CPU of its cgroup the same
way (`executor_linux.go`). The format of `cpu.stat` is from the Linux kernel
documentation (`Documentation/admin-guide/cgroup-v2.rst`). Later Nomad
releases changed how the executor collects statistics; no HashiCorp source or
documentation of a BSL release was opened or used.

The change is in lines added to files that come from v1.6.5
(`client/lib/resources/containment.go`, `containment_linux.go`,
`drivers/shared/executor/executor.go`), which are in the `bugfix` set of the
audit, and in the new test file
`client/lib/resources/containment_linux_test.go`, which carries only the Norca
header.

What the lab showed (2026-11-13, a `raw_exec` task on a node with cores of
4983 MHz: a shell that keeps starting children that count for a moment, its
cgroup at one full core). The use of the cgroup as the node measures it, and
the CPU column of `norca alloc status -stats`, three readings ten seconds
apart, before and after the change:

```text
before  round 1: cgroup used 100% of a core over 10s     0/100 MHz
        round 2: cgroup used 100% of a core over 10s    48/100 MHz
        round 3: cgroup used 100% of a core over 10s     0/100 MHz
after   round 1: cgroup used 100% of a core over 10s  5000/100 MHz
        round 2: cgroup used 100% of a core over 10s  4982/100 MHz
        round 3: cgroup used 100% of a core over 10s  4986/100 MHz
```

## Task cgroups removed by another agent

In Nomad v1.6.5 (MPL 2.0) the cpuset manager of cgroups v2
(`client/lib/cgutil/cpuset_manager_v2.go`) makes the cgroup of a task when its
allocation is added, and the task runner waits until that cgroup exists. The
cleanup of the manager removes every scope of the cgroup parent that it does
not track and that holds no process. Agents that share one cgroup parent (in
Norca's lab the node agents in containers with the cgroup namespace of their
host) remove each other's cgroups between the two, and the task waits for
ever (lab step `nodescaler-dc`, 2026-11-12 and 2026-11-13).

Norca makes the cgroup of a tracked task again when the wait finds it missing
(2026-11-13, the commit says "clean room"). It was found from the goroutines
of a client in the lab and written from the Norca tree alone. Later Nomad
releases replaced this manager; no HashiCorp source or documentation of a BSL
release was opened or used. The change is in lines added to a file that comes
from v1.6.5, which is in the `bugfix` set of the audit.

What the lab showed (step `nodescaler-dc`, 2026-11-13, three runs of three
before the change): the check that failed, the events of the task that did
not start, and the goroutine of its task runner on the client.

```text
[FAIL] the work of the drained node moves back to r1-dc1: one allocation there, two in r1-dc3 on two nodes

2026-11-13T08:07:41+01:00  Task Setup  Building Task Directory
2026-11-13T08:07:41+01:00  Received    Task received by client

goroutine 751 [select, 8 minutes]:
github.com/bacanoo-io/norca/norca/client/lib/cgutil.(*cpusetManagerV2).CgroupPathFor.func1({0x85de7c8, 0x342131e92820})
	github.com/bacanoo-io/norca/norca/client/lib/cgutil/cpuset_manager_v2.go:211 +0x231
github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner.(*TaskRunner).runDriver(0x34212fc8b188)
	github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/task_runner.go:883 +0x163
```

With the change the step passed. The docker node provider of the lab has
since given the agent of every container a cgroup parent of its own, and the
step checks that no agent had to make a cgroup again (2026-11-13):

```text
[PASS] each of the three nodes keeps the cgroup of its task under a cgroup parent of its own on the host
[PASS] the work of the drained node moves back to r1-dc1: one allocation there, two in r1-dc3 on two nodes
[PASS] no agent of the containers found the cgroup of a task removed
```

## The cgroups v1 parent of an agent in a container

In Nomad v1.6.5 (MPL 2.0) the path of a cgroups v1 cgroup
(`GetCgroupPathHelperV1` in `client/lib/cgutil/cpuset_manager_v1.go`) is made
relative to the root of the mount of its hierarchy. In a container that root
is the cgroup of the container on the host, and the parent cgroup of the
agent (`/nomad`), which is not under it, resolved to a path outside the mount
(`/sys/fs/nomad`): the agent then ran without cpuset management and said so
only in a warning (test `TestCpusetManager_V1_Init` in a container,
2026-11-13).

Norca takes a cgroup that is not under the root of the mount as one of the
mount (2026-11-13, the commit says "clean room"). It was found from the
failing test and the mount table of the container and written from the Norca
tree alone. Later Nomad releases replaced this manager; no HashiCorp source or
documentation of a BSL release was opened or used. The change is in lines
added to a file that comes from v1.6.5, which is in the `bugfix` set of the
audit.

What the test showed (2026-11-13, the tests of `client/lib/cgutil` as root
in a container on a host with cgroups v1), before and after the change:

```text
before  mkdir /sys/fs/gotest-<id>/shared: no such file or directory
        panic: interface conversion: cgutil.CpusetManager is *cgutil.NoopCpusetManager, not *cgutil.cpusetManagerV1
after   initialized cpuset cgroup manager: parent=/gotest-752e1d51 cpuset=0-31
        --- PASS: TestCpusetManager_V1_Init (0.00s)
```

## The order of the key warnings of var put

In Nomad v1.6.5 (MPL 2.0) `var put` (`command/var_put.go`) walks the map of
its `key=value` arguments, so the warnings of two keys with characters that
are not valid in an identifier come in a different order from run to run.
The test of the command (`TestVarPutCommand_KeyWarning/one_good_two_bad`)
expects the order of the arguments, which the map does not keep, and failed
now and then.

Norca takes the items in the order of their keys, and the test expects that
order (2026-11-14, `Source-Rule: independent-development`). It was found from
the failing test and written from the Norca tree alone. Whether a later Nomad
release changed this was not looked up; no HashiCorp source or documentation
of a BSL release was opened or used. The change is in lines added to a file
that comes from v1.6.5, which is in the `bugfix` set of the audit.

What the test showed (2026-11-14, a full run of the `command` package), and
after the change:

```text
before  --- FAIL: TestVarPutCommand_KeyWarning/one_good_two_bad
        var_put_test.go:269: expected equality via cmp.Equal function
        -  `"-"`,
        +  `"."`,
after   ok   command  (the test run 20 times)
```

## Removing a root key that is still in use

In Nomad v1.6.5 (MPL 2.0) the garbage collection of the keyring keeps a root
key that is in use (`IsRootKeyMetaInUse` in `nomad/state/state_store.go`: it
signed the workload identity of an allocation that has not ended, or it
encrypts a Variable). `Keyring.Delete` (`nomad/keyring_endpoint.go`), the RPC
behind `operator root keyring remove`, refuses only the active key: a key
that was rotated away and still encrypts Variables is removed by hand, and
those Variables can never be read again.

Norca refuses such a key in `Keyring.Delete` and says what it is in use for
(2026-11-14, `Source-Rule: independent-development`): Variables, allocations
whose workload identity it signed, and two uses that are Norca's own, the
private key of a certificate authority of the native mTLS and the values of
the Consul KV kept on the system bus. It was found in a review of Norca's own
change that made the garbage collection keep the keys of the bus KV, and
written from the Norca tree alone. Whether a later Nomad release changed
`Keyring.Delete` was not looked up; no HashiCorp source or documentation of a
BSL release was opened or used. The change is in lines added to a file that
comes from v1.6.5, which is in the `bugfix` set of the audit, and in a new
file of the state store.

What the tests show (2026-11-14, `TestKeyringEndpoint_DeleteKeyInUse` and
`TestConsulKVSeal_KeyInUse`): the refusals, and that the key goes once
nothing needs it.

```text
root key <id> encrypts 1 Variable(s) - rotate the keyring with -full first, or write or delete those Variables
root key <id> signed the workload identity of 1 allocation(s) that have not ended - their tokens would no longer be accepted; remove the key when they have stopped
root key <id> encrypts 1 value(s) of the Consul KV of the system bus - rotate the keyring with -full first, or write or delete those keys
--- PASS: TestKeyringEndpoint_DeleteKeyInUse
--- PASS: TestConsulKVSeal_KeyInUse
```

The refusals, the one of the active key included, were plain errors, which
the HTTP API answered with `500` and the agent logged as server errors.
Since 2026-11-14 (later that day) they are `409 Conflict`, and `503` when the
Consul KV of the bus cannot be read at the moment; found on a dev agent,
where the CLI printed `Unexpected response code: 500 (...)`:

```text
before  error: Unexpected response code: 500 (root key <id> encrypts 1 value(s) of the Consul KV of the system bus - ...)
after   error: Unexpected response code: 409 (root key <id> encrypts 1 value(s) of the Consul KV of the system bus - ...)
        error: Unexpected response code: 409 (active root key cannot be deleted - call rotate first)
```

## The secrets of a snapshot deletion

In Nomad v1.6.5 (MPL 2.0) `volume snapshot delete -secret ...` sends
the secrets to the servers (`api.CSIVolumes.DeleteSnapshot`), and
`CSIVolume.DeleteSnapshot` (`nomad/csi_endpoint.go`) builds the request to
the controller plugin with the snapshot ID only, so the plugin never gets
them. A plugin that needs its secrets to delete a snapshot refuses every
deletion.

Norca passes them on (2026-11-16, `Source-Rule: independent-development`).
It was found while the operator of snapshot schedules was written, which
calls the same code to delete the snapshots its retention lets go, and was
written from the Norca tree alone (the CLI, the API client, the client
request struct, which has a `Secrets` field, and the endpoint). Whether a
later Nomad release changed it was not looked up; no HashiCorp source or
documentation of a BSL release was opened or used. The change is in lines
added to a file that comes from v1.6.5, which is in the `bugfix` set of the
audit.

What the test shows (2026-11-16, `TestCSIVolumeEndpoint_DeleteSnapshot`,
which now records the requests the fake plugin gets): the secrets of the
request reach the plugin. Without the change the check fails with an empty
`Secrets`.

## The fixes of the code review of November 2026 in files from v1.6.5

A review of Norca's own code (2026-11-16) found defects, and a second review
of the fixes (2026-11-17, for concurrency and security) found more; the
findings left over from both, and those found while fixing them, were fixed
on 2026-11-18. Some of the fixes (2026-11-17 and 18,
`Source-Rule: independent-development`) change lines of
files that come from Nomad v1.6.5 (MPL 2.0), or of the pack code that comes
from nomad-pack (MPL 2.0). Each was found by reading or testing the Norca
tree, and written from the Norca tree and public standards alone. Whether a
later Nomad or nomad-pack release changed the same places was not looked
up; no HashiCorp source, diff, changelog or documentation of a BSL release
was opened or used. The changes are in lines added to files that come from
v1.6.5, which are in the `bugfix` set of the audit. The commit message of
each names the failing test and its output before the change.

| Commit | File | What changed |
| --- | --- | --- |
| `6c2d53d30` | `acl/acl.go` | The checks of a nil ACL object allow instead of panicking |
| `75b73cc23` | `acl/acl.go` | `AllowVariableSearch` matches whole namespaces and glob namespaces |
| `210810443` | `acl/acl.go` | `findClosestMatchingGlob`: among equally close globs a deny wins |
| `5dc0f493a` | `api/event_stream.go` | `stream` no longer writes into the `Params` map of the caller |
| `491333cd4` | `norca/server.go` | `getTLSConf` checks the RPC name and region of a peer in `VerifyConnection`, so a resumed TLS session is checked too |
| `b11a5f30a` | `command/agent/*_endpoint.go` | The handlers return when `parse` answered the request with an error |
| `c949dfb68` | `command/agent/consul/service_client.go` | `UpdateWorkload` keeps the watch of a liveness check that was changed in place |
| `323df5c03` | `command/job_plan.go` | The suggested `job run` carries `-reset-counts` (a Norca flag) |
| `5cae088d4` | `pack/internal/cli/helpers.go` | `NORCA_SKIP_VERIFY` is parsed as a boolean |
| `3b73d2ac2` | `pack/internal/pkg/renderer`, `pack/internal/pkg/variable/parser` | A render by the servers has no environment functions and reads files only inside the pack |
| `73b09bec4` | `norca/node_endpoint.go` | `Node.UpdateStatus` registers a connection as the node's only for a caller that is the node |
| `6cf548ae0` | `norca/structs/structs.go`, `client/allocrunner/taskrunner/validate_hook.go`, `helper/users/lookup.go` | A task user in the dynamic form `norca:<id>` is refused |
| `8b7c382fe` | `norca/namespace_endpoint.go` | The leader asks the other regions for the jobs of a namespace with the replication token (removed later with the authoritative mode) |
| `d883afe18` | `norca/state/state_store.go`, `norca/fsm.go` | `UpsertCSIVolume` became a wrapper of a check-and-set variant; a register request may carry the modify index it expects |
| `0074d6c9c` | `norca/fsm.go`, `norca/leader.go`, `norca/namespace_endpoint.go` | A namespace deletion the state store refuses returns its error; the namespace replication goes on after a refused deletion; a missing namespace is a 404 (the replication part removed later with the authoritative mode) |
| `f30dd5e41` | `norca/node_endpoint.go` | `Node.Register` and `Node.GetClientAllocs` register a connection as the node's only for a caller that is the node |
| `16f362344` | `lib/auth/jwt/validator.go`, `lib/auth/oidc/provider.go` | The error of a failed call does not name the URL it called; also `norca/autoscaler/plugins/apm/prometheus/plugin.go`, which comes from Nomad Autoscaler v0.6.0 (MPL 2.0) |
| `3984e3207` | `command/agent/agent_endpoint_redact.go` (a Norca file) | Fields of the v1.6.5 agent configuration are redacted in `/v1/agent/self`: `Consul.Auth`, the join lists, addresses given as URLs, plugin and client options |
| `703d69c3e`, `eecfe38f4` | `pack/internal/cli/testhelper/testhelper.go` | The test agent's client node is ready before a test runs; the TLS fixtures are found under their Norca names |
| `b5329e063` | `acl/acl.go` | A deny of a Variables path in one policy wins over grants of the same path in other policies |
| `247fd2389` | `norca/acl.go` | The leader and autoscaler secrets are compared in constant time |
| `dd8d0cd52`, `0fff0c979` | `norca/node_endpoint.go` | Node secrets are compared in constant time; `GetClientAllocs`, `DeriveVaultToken` and `DeriveSIToken` answer an unknown node like a wrong secret |
| `da57ca586`, `a75bfca06`, `e7cc89d92` | `norca/service_registration_endpoint.go`, `norca/state/events.go` | Deleting an external service by ID needs its own capability; readers get external check definitions without credentials; a workload identity reads the services of its own namespace only |
| `276fde4d6`, `09fbb76a2`, `93d6d1f62` | `norca/service_registration_endpoint.go`, `norca/fsm.go`, `norca/structs/service_registration.go` | A deletion by ID made as non-external does not delete an external service; a client node registers only the services of its own allocations, and its registrations replace no other node's or external registration at apply time |
| `d2c4e438f` | `norca/job_endpoint.go` | `Job.Register` refuses a parent set by the caller; only the servers set it |
| `d28a6453d` | `norca/structs/csi.go` | `CSIMountOptions.Equal` treats a missing and an empty block as equal |
| `2f4c27a5a` | `norca/csi_endpoint.go` | A snapshot is created only by the plugin of its volume |
| `76e4748f4` | `norca/namespace_endpoint.go` | Without a replication token the leader does not send its own credentials to another region (removed later with the authoritative mode) |
| `7976d0d7e`, `7257dec81` | `norca/leader.go` | The namespace replication deletes one namespace at a time, and retries a refused deletion within the replication backoff (removed later with the authoritative mode) |
| `a39008730` | `norca/leader.go` | A reasserted leadership stops the loops of the term before |
| `d47b8edbe` | `norca/server.go` | A TLS reload reaches the system bus (a Norca component) |
| `88e92bab5` | `client/client.go` | A TLS reload of the client reopens its bus connection |
| `d25bb506c` | `norca/event_endpoint.go` | An exact event stream from an index the server has not reached answers 410 |
| `ae29b547b`, `24a953b7f`, `bbf481076` | `api/api.go`, `api/acl.go`, `api/agent.go`, `api/allocations.go`, `api/allocations_exec.go`, `api/csi.go`, `api/deployments.go`, `api/evaluations.go`, `api/fs.go`, `api/jobs.go`, `api/namespace.go`, `api/nodes.go`, `api/quota.go`, `api/scaling.go` | A request path with a `.` or `..` segment or an inner empty one is refused; identifiers and query values are escaped |
| `19db8e73c` | `norca/state/schema.go` | An index of jobs by their Norca owner (not a fix: one index entry for the owner lookup) |
| `2208fffc9`, `8120ebe8f` | `command/agent/agent.go`, `command/agent/config.go`, `norca/config.go` | The server options `object_tombstone_gc_threshold` and `replication_backoff` (not fixes: new Norca options; `replication_backoff` removed later with the authoritative mode) |
| `95462090d` | `norca/state/state_store.go` | `BlockingQuery` on an abandoned store waits for its context instead of running the query again in a busy loop (after a snapshot restore the leader's watchers spun until their restart and starved Raft on a slow server) |
| `44e1f9faa`, `487e7ac95` | `command/job_stop_test.go`, `norca/event_endpoint_test.go` | Tests only: `TestStopCommand_multi` waits for the client node; `TestEventStream_ACLTokenExpiry` publishes until the stream closes |
| `666939a30` | `norca/state/state_store.go` | `ACLPolicyByJob` looks the policies bound to a job up by its exact ID, not by prefix (the allocations of a job `ctr` got the policies bound to `ctrl`) |
| `bf1913261` | `norca/acl.go`, `norca/job_endpoint.go` | `Job.Register` (and so revert, release apply and restore) changes a job with ACL policies bound to it only with a token that holds them, or a management token; the job ID of the bound policies (the parent's for a child) comes from one helper shared with `resolvePoliciesForClaims` |
| `8b03060de` | `client/alloc_endpoint.go`, `norca/client_alloc_endpoint.go` | An exec into an allocation whose job has ACL policies bound to it needs a token that holds them, asked of the servers (refused when they can't answer) |
| `a20739414`, `bfda2b1a6` | `client/rpc.go`, `client/client.go` | A client RPC cut off by the shutdown returns an error instead of nil; an RPC waits for the node registration at most `RPCHoldTimeout`; the heartbeat, node event and alloc sync loops stop at the shutdown |
| `518bd87fe` | `norca/node_endpoint.go`, `norca/alloc_endpoint.go`, `norca/csi_endpoint.go`, `norca/service_registration_endpoint.go` | The RPCs of nodes stay in their region: a request that names another region is refused, and with `verify_server_hostname` a node RPC needs a certificate of the server's own region |
| `ee7784a54` | `norca/rpc_test.go` | Tests only: which certificates may register a new node over TLS |
| `9495965e7` | `client/allocdir/alloc_dir.go` | The file system API (`ReadAt`, `List`, `Stat`) refuses a path into the secrets or private directory of a task also through a symbolic link, and on Linux checks the file it opened by the name of its descriptor, so a link swapped after the checks leads neither into those directories nor out of the allocation directory |
| `af2e774d5` | `norca/deploymentwatcher/deployment_watcher.go` | An auto revert goes only to a stable version registered after the ACL policies bound to the job last changed; otherwise the deployment fails without a rollback (with `Job.Stable` and `Deployment.Fail` a token with `submit-job` could make the revert run a version from before the binding under the bound policies) |
| `b2ea77bd5` | `norca/job_endpoint.go` | A dispatch refuses an `IdPrefixTemplate` longer than 128 bytes or with whitespace, a control character or invalid UTF-8 (it becomes part of the ID of the child, which is registered without `Job.Validate`), and meta larger than 16 KiB in all |
| `682b25436` | `norca/deployment_endpoint.go`, `norca/job_endpoint.go`, `norca/deploymentwatcher/deployment_watcher.go`, `norca/deploymentwatcher/deployments_watcher.go`, `norca/config.go`, `norca/server.go`, `command/agent/agent.go`, `command/agent/config.go` | For a job with bound ACL policies, `Job.Stable`, `Deployment.Fail` and `Deployment.SetAllocHealth` need a token that holds them; the server option `auto_revert_bound_policies` (`any_stable` by default, as in v1.6.5, or `strict`, the rule of `af2e774d5`) |
| `ec37adf51` | `client/acl.go` | When the role lookup fails and only expired roles are needed, the client uses the expired cached roles, as the comment says and the token and policy caches do (it read the empty response, so tokens with rights through roles lost them while the servers were away) |
| `5b03b7aad` | `norca/acl.go` | `resolvePoliciesForClaims` looks the bound policies up along the chain of parents (up to three): the launches of a periodic job dispatched from a periodic parameterized job get the policies of the parameterized job instead of none |
| `1fbb69cf1` | `norca/fsm.go`, `norca/stream/event_broker.go` | After a restore, the first log that skips indexes above the restored state raises the base index of the event broker to the index before it, so a watcher from before a restore of an older snapshot is answered 410 and lists again, also once the state index is past its index |
| `0557e849e` | `norca/fsm.go`, `norca/job_endpoint.go` | The FSM checks the `EnforceIndex` of a job registration again against its own state; it was checked only on the snapshot of the endpoint, so two registrations expecting the same index could both be applied |
| `1bc968cf2`, `a9605a6be` | `norca/namespace_endpoint.go`, `norca/acl_endpoint.go`, `norca/fsm.go`, `norca/state/state_store.go`, `norca/structs/structs.go`, `command/agent/namespace_endpoint.go`, `command/agent/acl_endpoint.go` | Upserts of namespaces, quotas, ACL policies and network policies take an expected modify index per name (0: must not exist yet), checked in the transaction of the state store, with `?cas=` over HTTP; the tenant operator and the deployer use it (they overwrote a resource created or changed between their read and their write) |
| `97d0470ae`, `50dc2e27e`, `e8fadee43`, `9a74eb6db`, `452dc4e6b`, `d75ef4508` | `norca/config.go` | Unexported test hooks of the tenant and release code (Norca components) only |
| `9a74eb6db` | `norca/leader.go` | Establishing and revoking leadership starts and ends the term of the release operations (a Norca component), so an operation stops writing when its server loses leadership |
| `f837d8ba4` | `norca/config.go` | An unexported test hook of the tenant operator (a Norca component) only |
| `63687f8d8` | `command/agent/http.go`, `norca/rpc.go` | The HTTP and RPC connection limits (`http_max_conns_per_client`, `rpc_max_conns_per_client`, the RPC stream limit) count an IPv6 client by its /64 instead of its exact address, through a Norca helper (`helper/connprefix`) that wraps the connection only for the limiter (a host with a /64 could open the limit again from every address of it) |
| `0e47b8c61`, `1cf5b9033`, `67c45f2e2` | `norca/acl_endpoint.go`, `norca/fsm.go`, `norca/state/state_store_acl.go`, `norca/structs/acl.go`, `command/agent/acl_endpoint.go`, `norca/config.go` | Upserts of ACL roles take an expected modify index per name (0: must not exist yet), checked against the role of the request's ID in the transaction of the state store, with `?cas=` over HTTP; the tenant operator uses it (it overwrote a role changed between its read and its write). In `config.go` only the comment of an unexported test hook of the tenant operator |
| `0cfd8703b`, `cc261aa3b` | `command/agent/http.go`, `command/agent/alloc_endpoint.go` | A connection that a request took over (the WebSocket of `alloc exec`) keeps its slot of `http_max_conns_per_client` until it is closed, through a Norca helper (`helper/connprefix`) that wraps the listener; the limiter of the library freed the slot when the connection was hijacked, so such connections were not limited. The exec handler closes its WebSocket on every way out (it left it open after a bad handshake message) |
| `1a46fe1cc` | `norca/job_endpoint.go` | Three calls into a Norca file (`job_endpoint_hook_owner.go`): registering a job with a new or changed owner mark (`norca.owner`, a Norca meta key) takes the `write` or `manage-finalizers` capability on the owner object, a dispatch can't set the reserved Norca meta keys, and a parameterized job can't list them (anyone with `submit-job` could make a job the dependent of another namespace's object and block its deletion) |
| `14dc89a7e` | `norca/job_endpoint.go` | `Job.Register` takes the answer of the Norca check of the owner mark (`job_endpoint_hook_owner.go`): a registration that keeps the mark of the stored job without the right on the owner is applied with the check-and-set on the `JobModifyIndex` of the job that was read, and a lost race is a 409 (the mark of a stopped job is checked as a new one in the Norca file) |
| `57aee3000`, `79553730a`, `a11cf340a`, `b19962a52` | `command/agent/alloc_endpoint.go`, `command/agent/http_test.go` | The exec handler waits 5 seconds for the WebSocket handshake message and reads at most 16 KiB of it, through a Norca helper (a client that upgraded with `ws_handshake=true`, before any token is checked, held the connection for as long as it liked by sending nothing, or had the agent buffer a message of any size). It cuts the reason of a close frame to the 123 bytes a close frame holds, through a Norca helper (a longer error text sent no close frame at all). In the test, the goroutines of `assertNoLimit` no longer share a variable (a data race of the test itself under `-race`) |
| `719277618`, `e5e48e35d` | `command/agent/agent_endpoint_test.go`, `command/agent/event_endpoint_test.go`, `command/agent/fs_endpoint_test.go` | Tests only. The tests of the streaming handlers (agent monitor, event stream, file stream with follow) read the response through the locked recorder of `testutil` that the tree already had, and collect what they read (they read the body of an `httptest.ResponseRecorder` while the handler still wrote into it: a data race of the tests under `-race`). In `TestHTTP_Alloc_Port_Response` a mutex guards the events shared with the gathering goroutine, and the wait looks only at the update events of the allocation the test stored (it stopped at the first update event without task networks, which could be one of an allocation the scheduler placed for the same job, and then failed, depending on the order of the events) |
| `8a5005fa9` | `command/agent/agent_endpoint_test.go` | Tests only. The monitor subtest for a client without a server clears the server of its test agent in the goroutine of the test, before it starts the handler (it did it in the goroutine of the handler, with no order to the read of the field in the shutdown of the agent) |
| `083485ce8` | `command/agent/http.go` | A TLS connection over `http_max_conns_per_client` gets its `429` after the TLS handshake, written by a goroutine of a Norca helper (`command/agent/http_too_many_conns.go`) on the network connection that a Norca helper (`helper/connprefix`) takes away from the server, within `https_handshake_timeout` (5 seconds when that is 0), at most 100 such answers at a time, offering only HTTP/1.1. The limiter answered in the connection state hook, in the accept loop of the server, with 10ms for the handshake and the answer together, so a client that was not that fast was closed without an answer. A connection without TLS is answered as before |
| `10e202b4f` | `command/agent/alloc_endpoint.go`, `command/agent/http.go`, `norca/structs/config/limits.go`, `norca/structs/config/limits_test.go` | The input frames of an alloc exec session have a size limit, the new option `exec_max_frame_bytes` of the `limits` block (default 1 MiB, 0 no limit, a value under 4096 refused at start): the websocket gets it as its read limit after the handshake message, refuses a larger frame with the close status 1009, and the session is cancelled. The read limit was set back to none after the handshake, so a client without a valid token could have the agent take in a frame of any size while the exec RPC checked the token |
| `b1941a80d` | `command/agent/consul/unit_test.go` | Tests only. The two shutdown tests of the service client wait for the service and the check of the agent in the fake Consul and read the fake under its lock (they waited for the first contact with Consul, which the client marks before the sync that registers them, and then read the maps of the fake at once) |
| `1da400035` | `norca/autoscaler/evaluator.go` | Node scaling keeps which node group it raised for a blocked work (`raisedFor`), so work still blocked after its nodes joined does not raise the group again until the job changes; the file comes from Nomad Autoscaler v0.6.0 (MPL 2.0), like the other files under `norca/autoscaler` with an IBM copyright line below |
| `ea69fb362` | `norca/autoscaler/check.go`, `norca/autoscaler/sdk/strategy.go`, `norca/autoscaler/plugins/strategy/passthrough/plugin.go`, `norca/autoscaler/plugins/strategy/targetvalue/plugin.go`, `norca/autoscaler/plugins/strategy/threshold/plugin.go` | A metric that is not a finite number is a failed query, also after the restate of a check; the counts of the strategies stop at the ends of an int64 instead of wrapping around; a dry run is told by the meta of the action, not by a count of -1 |
| `ec2bba575` | `plugins/base/plugin.go`, `helper/pluginutils/loader/init.go`, `helper/pluginutils/loader/loader.go`, `helper/pluginutils/loader/plugin_test.go`, `norca/autoscaler/plugins/external/serve.go` | A plugin process gets the magic cookie also under the key of Nomad 1.6.5 and of the Nomad Autoscaler SDK, so a plugin built against them passes the handshake; the test plugin can serve with the old key |
| `9255745ad` | `scheduler/reconcile.go` | The replacement of an allocation that a scale up added outside the deployment (migration, lost node, rescheduling) stays outside the deployment, and `max_parallel` counts only the placements inside it |
| `f09ab9e05` | `scheduler/generic_sched.go` | The deployment of a placement is kept for that placement only, so a downgraded placement does not lend it to the next ones |
| `41a11d173` | `norca/blocked_evals.go`, `norca/fsm.go` | An evaluation blocked by a required `colocate` rule is woken when an applied plan places allocations that its rule targets |
| `65395169c` | `norca/plan_apply.go` | The plan applier checks the required `colocate` and `separate` rules again on the state it applies to and refuses the placements that break them; the scheduler plans again |
| `dea470ae5` | `norca/structs/csi.go`, `norca/structs/errors.go`, `scheduler/feasible.go` | The allocations of a job that use a single-node-multi-writer volume are pinned to one node also before a claim exists (the plan and the live allocations pin it); a claim from another node fails with an error that is not retried |
| `9809c3092` | `norca/autoscaler/evaluator.go` | The maximum of the checks of a node group is held to the room and the step of its node pool |
| `b8776768c` | `norca/state/state_store.go` | The rollback of a failed deployment keeps the count that an enabled scaling policy set, within the bounds of the policy of the version rolled back to |
| `b02935bee` | `helper/raftutil/state.go` | The store of a server that did not stop cleanly, and every store on Windows, is read from a temporary copy; a store in use is still refused |
| `3c6f89a45` | `norca/autoscaler/plugins/strategy/passthrough/plugin.go`, `norca/autoscaler/plugins/strategy/targetvalue/plugin.go`, `norca/autoscaler/plugins/strategy/threshold/plugin.go` | Settings that turn the scaling around (a negative or not finite target, bounds in the wrong order, a trigger under 1) are refused when the strategy runs, after the checks of the parsing that was there |
| `c57ea904d` | `norca/autoscaler/check.go`, `norca/autoscaler/evaluator.go`, `norca/autoscaler/processor.go` | A strategy named in the agent configuration with a built-in driver works as that built-in strategy: its driver decides, not its name |
| `8e0801364` | `scheduler/reconcile.go` | A paused deployment replaces its lost allocations, chosen by their mark, and a failed deployment does not count them among the allocations a scale up added |
| `7caddb5ce` | `norca/autoscaler/evaluator.go` | A node group is scaled by an executor that writes the scale only when it is still the one the decision was made on (check-and-set) |
| `3d90d642c` | `norca/fsm.go`, `norca/job_endpoint.go`, `norca/job_endpoint_test.go`, `norca/state/state_store.go`, `norca/structs/structs.go` | A scaling is one Raft message with its evaluation and its scaling event (the new field `ScalingEvent` of the registration request), written in one transaction; the FSM refuses it with 409 when the job, or the count of the group, changed after the endpoint checked it; three tests of `Job.Scale` expect one index for the job and its evaluation. The codec is regenerated by `0bd0bc183` |
| `a5875b344` | `norca/autoscaler/plugins/apm/prometheus/plugin.go` | Each series of an instant query is a stream of its own, so a query with several is refused; the step of a range query is widened for a window of more than 11000 points |
| `ab3cf6278` | `norca/autoscaler/plugins/strategy/passthrough/plugin.go`, `norca/autoscaler/plugins/strategy/passthrough/plugin_test.go` | The direction of the pass-through strategy is that of the truncated count, with test cases for it |
| `5630ae310` | `norca/autoscaler/plugins/apm/prometheus/plugin.go` | A CA file that adds no certificate is an error of the configuration |
| `98f418c82` | `plugins/drivers/client.go` | The exec stream is half-closed at the end of the caller's input only in a session without a TTY |
| `71707201f` | `plugins/drivers/server.go` | `Capabilities` sends the mount configuration support and the log collection switch of the driver |
| `6705f2e45` | `plugins/csi/client.go`, `plugins/csi/plugin.go` | `ControllerGetVolume` keeps the content source of the volume; `NodeGetVolumeStats` refuses a nil request and wraps the error of the plugin with `%w`; the comment of its response says that a unit the plugin did not report is nil |
| `44366ad32` | `norca/job_endpoint.go` | `Job.Register` takes the Norca check of the release marks of a job (`pack.release`, `pack.release_namespace`) with that of the owner mark (`checkJobMarks`, `job_endpoint_hook_owner.go`): a new or changed release mark takes the `write` capability on `packs.norca.io/Release` in the namespace it names, a dispatch can't set it (anyone with `submit-job` could pass a job of their own for a hook of a release; review finding JOG-23) |

One defect of the v1.6.5 code that the review met was left as it is:
`UpsertCSIVolume` writes a volume as given (`norca/state/state_store.go`;
the operator reads the volume again before it registers it; since
`d883afe18` its register is a check-and-set, the volume register API still
writes without one). `CSIMountOptions.Equal`, listed here before as left
alone, is fixed by `d28a6453d`. The Norca copyright line was added to the
api files changed above by `8b42df33c`.

## A read of an ACL policy

In Nomad v1.6.5 (MPL 2.0) `ACL.GetPolicy` (`nomad/acl_endpoint.go`) answers
with the policy object of the state store and then sets its `RulesJSON`, so
every read of a policy writes into the object that all readers of the store
share. In Norca the release drift hashes the live policy, and a release
reported its ACL policy as drifted ("modified") after anyone had read it.

Norca fills `RulesJSON` into a copy (`8cdf698fe`, 2026-11-28,
`Source-Rule: independent-development`), and the drift hash of an ACL policy,
in a Norca file, leaves `RulesJSON` out. It was found in the end-to-end test
of the platform tree of norca-deployer, and written from the Norca tree
alone. Whether a later Nomad release changed it was not looked up; no
HashiCorp source or documentation of a BSL release was opened or used. The
change is in lines added to a file that comes from v1.6.5, which is in the
`bugfix` set of the audit, and its test file.

What the tests show (2026-11-28): after `ACL.GetPolicy` the stored policy has
no `RulesJSON` (`TestACLEndpoint_GetPolicy_LeavesTheStateAlone`), and a
release whose policy was read reports no drift
(`TestRelease_DriftAfterAPolicyRead`). Both failed without the change.
`TestACLEndpoint_GetPolicy` compared the policy it had stored with the
answer, which matched only because the read had changed the stored policy;
it now expects the policy with its parsed rules.

## The deletion of a namespace and the operations of Rigger

In Nomad v1.6.5 (MPL 2.0) the deletion of a namespace
(`StateStore.DeleteNamespaces`, `nomad/state/state_store.go`) refuses a
namespace that still holds jobs that are not terminal, CSI volumes or
Variables. Norca added a check of its custom objects to the same function:
any object kept the namespace. The operations of Rigger are custom objects
(`rigger.norca.io/Operation`) in the namespace of their stack, and the
operator of operations keeps the last ten of a stack also after its
releases are uninstalled, so a namespace that ever had a stack could not be
deleted.

Norca deletes the operations of Rigger that have ended (`status.phase` not
`Running`) with the namespace, in the same transaction (`63b7b93d0`,
2026-11-29, `Source-Rule: independent-development`); a running operation
and any other custom object still keep it. The new code is in a Norca file
(`deleteNamespaceObjectsTxn`, `norca/state/state_store_objects.go`); in the
file of v1.6.5 only the Norca lines of the custom object check call it. It
was found in the end-to-end test of the platform tree of norca-deployer and
written from the Norca tree alone; no HashiCorp source or documentation of
a BSL release was opened or used. The changed lines are in a file of the
`bugfix` set of the audit.

What the test showed before (norca-deployer `TestLargeNamespace`, norca
`be4f353fa`, 2026-11-29):

```text
destroy tree-global: exit status 1
release default/tree-global: uninstalling release "tree-global" failed:
  * deleting namespace "bigvars": namespace "bigvars" contains at least one
    custom object. All custom objects in namespace must be deleted before
    it can be deleted
rigger.norca.io/Release in bigvars: 200 []
rigger.norca.io/ReleaseRevision in bigvars: 200 []
rigger.norca.io/Operation in bigvars: 200 [{... "Kind":"Operation" ...}]
```

What the tests show after: `TestStateStore_DeleteNamespaceWithRiggerOperations`
(a running operation keeps the namespace and nothing is deleted, a release
keeps it, ended operations go with it) and
`TestRiggerOperations_GoWithTheirNamespace` (the `Namespace.DeleteNamespaces`
RPC deletes the namespace and its ended operation, and the operator purges
the operation's log on the bus).

The deletion of a namespace ran in a transaction without a message type,
so none of its changes reached the event stream, and the operations deleted
with it were not published. Norca writes it with its message type
(`f4dd01fa8`, `NamespaceDeleteRequestType`, a line of the v1.6.5 file), and the event
table (`nomad/state/events.go` of v1.6.5, a Norca line) maps it to
`CustomObjectDeleted`: each operation deleted with the namespace is
published as a deleted custom object, as a deletion through the object API
is (`TestStateStore_DeleteNamespaceWithRiggerOperationsEvents`, which got no
event before). The namespace itself has no topic and publishes nothing, as
before.

## The process of the evaluations of Rigger

Norca's servers evaluate the modules and stacks of a Rigger operation in a
process of their own (`design/rig-integration.md` 4.6d, step 4.6d-2): the
norca binary run again as the hidden command `norca rigger-evaluate`, which
bounds its own memory and stack, and which the server kills after the time
limit, so that a stack overflow or an allocation past the memory fails the
operation instead of ending the server. The work is in Norca files
(`norca/rigger_child.go`, `norca/rigger_child_linux.go`,
`norca/rigger_child_other.go`, `command/rigger_evaluate.go`,
`command/agent/config_rigger.go` and the Rigger files of the operations).
It adds lines to four files that come from Nomad v1.6.5 (MPL 2.0); the
commits carry `Source-Rule: independent-development`:

| Commit | File | What changed |
| --- | --- | --- |
| `42568d658` | `command/commands.go` | The command `rigger-evaluate` is registered after the command `rigger` |
| `42568d658` | `main.go` | `rigger-evaluate` is in the list of hidden commands |
| `42568d658` | `norca/config.go` | The field `RiggerProcessLimits` (the memory and the time of the process) after `RiggerEvaluationSteps` |
| `e9ee64012` | `command/agent/agent.go` | The limits of the `rigger` block reach the configuration of the server, in a line after that of the steps |

Each line follows the Norca lines next to it (the command `rigger`, the
hidden commands, the Rigger fields of the configuration of the server and
their line in `convertServerConfig`) and was written from the Norca tree
alone. Whether a later Nomad release changed these places was not looked
up; no HashiCorp source or documentation of a BSL release was opened or
used. The changed lines are in files of the `bugfix` set of the audit.

What the tests showed before the change (2026-12-01):

```text
--- FAIL: TestRun_RiggerEvaluateHidden
    rigger-evaluate is not hidden: ["alloc-status" "check" ... "operator snapshot _state"]
    Run(rigger-evaluate) = 127, want 1
--- FAIL: TestRiggerEvaluateCommand
    rigger-evaluate is a command of norca: expected condition to be true; is false
--- FAIL: TestHTTP_RiggerChild_Plans
    expected non-nil error; got nil
```

What they show after: `TestRun_RiggerEvaluateHidden` and
`TestRiggerEvaluateCommand` (the command is registered, left out of the
help, and refuses a command line without its memory),
`TestAgent_ServerConfig_RiggerProcessLimits` (the limits of the block reach
the configuration of the server), and `TestHTTP_RiggerChild_Plans` (a plan
with `evaluation_max_time = "1ns"` fails with "the evaluation process
ended: it was killed after the time limit of 1ns (rigger.evaluation_max_time
of the server configuration)").

The servers tell a client how they evaluate (step 4.6d-3): `GET
/v1/rigger/info` answers the mode of the evaluations (`process`), the
limits of the `rigger` block as the server applies them and the version of
Norca of the leader. The endpoint is in Norca files (`norca/rigger_info.go`,
`command/agent/rigger_endpoint.go`, `api/rigger_info.go`); its route adds
one line to a fifth file of Nomad v1.6.5; the commit carries
`Source-Rule: independent-development`:

| Commit | File | What changed |
| --- | --- | --- |
| `b922791dc` | `command/agent/http.go` | The route `/v1/rigger/info` after the routes of the Rigger bundles |

The line follows the Rigger routes above it and was written from the Norca
tree alone, as the lines of the table above. Whether a later Nomad release
changed this place was not looked up; no HashiCorp source or documentation
of a BSL release was opened or used.

What the test showed without the line (2026-12-02):

```text
--- FAIL: TestHTTP_RiggerInfo (6.79s)
    rigger_endpoint_test.go:162: expected error to contain substring
        ↪ substring: 403
        ↪       err: Unexpected response code: 404
```

What it shows with it: `TestHTTP_RiggerInfo` (a request without a token is
refused with 403; with the management token the answer has the mode
`process` and the limits of the `rigger` block of the agent: 256 MiB,
90 s, 5000 steps), with `TestRigger_Info` and `TestRigger_InfoACL` of the
endpoint itself.

## The data dir of a test of the agent configuration on Windows

`TestIsValidConfig` (`command/agent/command_test.go`, from v1.6.5,
MPL 2.0) gives four of its cases the data dir `/tmp`. The agent refuses a
data dir that is not an absolute path, and on Windows `/tmp` is not one,
so these cases failed there for a reason that is not theirs (2026-12-02,
`Source-Rule: independent-development`):

```text
--- FAIL: TestIsValidConfig/Default
    command_test.go:528: Should be true
        data-dir must be given as an absolute path: got /tmp
--- FAIL: TestIsValidConfig/DynamicPortOk
--- FAIL: TestIsValidConfig/BadHostVolumeConfig
--- FAIL: TestIsValidConfig/ValidHostVolumeConfig
```

The test now takes its data dir from `t.TempDir()`, which is absolute on
every platform. Only the test changed. It was found by running the tests of
the Norca tree on Windows and written from the Norca tree alone; whether a
later Nomad release changed this test was not looked up, and no HashiCorp
source or documentation of a BSL release was opened or used. The change is
in lines added to a file that comes from v1.6.5, which is in the `bugfix`
set of the audit. `TestIsValidConfig` passes on Windows and on Linux.

## The hash of an ACL auth method

`ACLAuthMethod.SetHash` (`norca/structs/acl.go`, from v1.6.5, MPL 2.0)
left out several fields of the configuration: the JWT validation keys, the
JWKS URL and its CA certificate, the OIDC scopes, the bound issuer and the
three leeways. It also wrote the claim mappings in the order of a map walk,
which differs from call to call. The state store compares this hash and
skips an update whose hash equals the stored one, so a change of only those
fields was answered as a success and never stored, and the same method
could get two hashes (2026-12-03, `Source-Rule: independent-development`).
It was found while the releases of Rigger learned to apply auth methods: a
release that changed only the bound issuer planned an update that the
servers did not store.

```text
--- FAIL: TestACLAuthMethod_SetHash_Config
    acl_test.go:911: expected equality via cmp.Equal function
--- FAIL: TestRelease_ACLAuthMethodConfigChange
    release_acl_kinds_test.go:694: expected equality via cmp.Equal function
```

The hash now covers every field of the configuration. Each text is written
with its length and each list with its count, so that a text split
differently is another configuration, and the maps are written in the
order of their keys. It was written from the Norca tree alone; whether a
later Nomad release changed this function was not looked up, and no
HashiCorp source or documentation of a BSL release was opened or used. The
change is in lines of a file that comes from v1.6.5, which is in the
`bugfix` set of the audit, and in its test file. A stored method keeps its
old hash until it is written again; the next write stores the new one.

## Data races in the tests of the CSI endpoint

Five tests of `norca/csi_endpoint_test.go` (from v1.6.5, MPL 2.0) raced
with the server they test, which `go test -race` reports and fails
(2026-12-03, `Source-Rule: independent-development`). Four of them,
`TestCSIVolumeEndpoint_Get_ACL`, `TestCSIVolumeEndpoint_List`,
`TestCSIPluginEndpoint_RegisterViaFingerprint` and
`TestCSIPluginEndpoint_DeleteViaGC`, switched ACLs on by writing
`srv.config.ACLEnabled` after the server had started, while the server read
it. `TestCSIVolumeEndpoint_Unpublish` changed the state of a claim after it
had put the claim into the state store, while the volume watcher read it.

```text
WARNING: DATA RACE
--- FAIL: TestCSIPluginEndpoint_DeleteViaGC
      /src/norca/norca/csi_endpoint_test.go:2190
WARNING: DATA RACE
--- FAIL: TestCSIVolumeEndpoint_Unpublish
      /src/norca/norca/csi_endpoint_test.go:702
```

The four tests now switch ACLs on in the configuration of the test server,
before it starts; until then they only write to the state store, so
nothing else changes. The fifth sends a copy of the claim with the request
and leaves the stored claim alone. Only the tests changed. They were found
by running the release tests of Norca with `-race` and written from the
Norca tree alone; whether a later Nomad release changed these tests was
not looked up, and no HashiCorp source or documentation of a BSL release
was opened or used. The change is in lines of a file that comes from
v1.6.5, which is in the `bugfix` set of the audit. With `-race`, the four
tests pass 20 times and `TestCSIVolumeEndpoint_Unpublish` 10 times in a
row, and all tests named CSI pass twice.

## Events of the writes of the release kinds

Every change of the state of Norca has to publish its events on the event
stream, which feeds the export of events to OpenTelemetry, the controllers
and the user interfaces. Several writes that the releases of Rigger make
published nothing (2026-12-03, `Source-Rule: independent-development`): the
registration and deregistration of a CSI volume, the scheduler and the
autopilot configuration, and the upsert and deletion of a namespace. Their
message types were not in `MsgTypeEvents`, `eventFromChange` had no case for
their tables, and their state store functions (from v1.6.5, MPL 2.0) opened
their transactions without a message type, so nothing would have reached the
event builder anyway. The audit of the other kinds of a release found one
more write of the same kind: the deletion of nodes (node GC and
`Node.Deregister` use the batch message type, which was not mapped, and
`DeleteNode` dropped the message type it was given), so the
`NodeDeregistration` events that `eventFromChange` can build never came out.

```text
subscription to the CSIVolume, Namespace, SchedulerConfig and AutopilotConfig
topics: no event after CSIVolume.Register, CSIVolume.Deregister,
Namespace.UpsertNamespaces, Namespace.DeleteNamespaces,
Operator.SchedulerSetConfiguration and Operator.AutopilotSetConfiguration
```

The changes in the files that come from v1.6.5:

- `norca/state/events.go`: the two lines that ended `eventFromChange` with
  "no event" now ask `tableEventFromChange`, a map of event builders by
  table that Norca files fill in an `init` function; the existing cases are
  unchanged. A comment that said the namespace has no topic is corrected.
- `norca/state/state_store.go`: `DeleteNode` opens its transaction with the
  message type it is given; `UpsertCSIVolumeExpected`, `CSIVolumeDeregister`,
  `SchedulerSetConfig`, `SchedulerCASConfig` and `UpsertNamespacesExpected`
  open theirs with their own message type, as `DeleteNamespaces` and the
  ACL auth method and binding rule functions already did. The default
  namespace of a new state store is written as a system initialization,
  like the built-in node pools, so a new state store publishes no event.
- `norca/state/autopilot.go`: `AutopilotSetConfig` and `AutopilotCASConfig`
  open their transactions with their message type.
- `norca/structs/structs.generated.go` is generated again for the new
  payload types (additions only).

The rest is in Norca files: the event builders and the message types
(`norca/state/events_norca.go`), the topics, types and payloads
(`norca/structs/event_topics.go`, `norca/structs/csi_usage.go`), the topic
policies (`norca/stream/topics_namespace.go`,
`norca/stream/topics_operator_config.go`), the admin topics of the system
bus and the constants and decoders of the api module
(`api/event_topics.go`). The payload of a volume event is the list stub of
the volume, which never carries its secrets, mount options, parameters or
context. It was written from the Norca tree alone; whether a later Nomad
release changed these functions was not looked up, and no HashiCorp source
or documentation of a BSL release was opened or used. The changes are in
lines of files that come from v1.6.5, which are in the `bugfix` set of the
audit.

New state tests subscribe to the event broker and see each write
publish exactly its event, in the right namespace, and a failed
check-and-set or a claim of a volume publish nothing; a test proves that a
secret, a mount flag, a parameter and a context value of a volume do not
reach its events. With `-race` the packages `norca/state/...` and
`norca/stream/...` pass, and the tests of `norca/` named CSI, Operator,
Namespace or Event pass; the whole `norca/` package passes without
`-race`.

## The keys of the Consul KV as a release kind

The releases of Rigger own the keys of the built-in Consul KV of Norca
(the release kind `kv-entry`, 2026-12-03, `Source-Rule:
independent-development`): the keys the Consul-compatible API of the
clients serves, kept by the servers in the bucket of the system bus or in
Variables. The writes of the bucket are no Raft writes, so they published
no event on the event stream, and nothing read the keys of a key space with
their values for an import.

```text
subscription to the event stream: no event after ConsulKV.Put,
ConsulKV.Delete, Operator.ConsulKVRestore, Operator.ConsulKVMigrate or the
restore of a Consul KV key from a backup
```

The changes in the files that come from v1.6.5:

- `norca/event_endpoint.go`: the condition that sends a subscription to the
  leader asks `wantsLeaderEventTopic` (a Norca file) instead of looking for
  the topic of the audit records of the secret store alone: the leader
  publishes the events of the Consul KV of the bus too, which are not
  written to Raft. Two lines and a comment.
- `command/agent/http.go`: one route, `GET /v1/consul-kv`, whose handler is
  in a Norca file.
- `norca/structs/structs.generated.go` is generated again for the new types
  (the payload of the kind, its reference, the request and answer of
  `ConsulKV.List`, the payload of the events).

The rest is in Norca files: the kind (`norca/release_kv.go`,
`norca/structs/release_kv.go`, and the switches of the release engine in
`norca/release_apply.go`, `norca/release_resources.go`,
`norca/release_drift.go` and `norca/structs/release.go`), the events
(`norca/consul_kv_events.go`, the topic policy
`norca/stream/topics_consul_kv.go`, the writes of `consul_kv_endpoint.go`,
`bus_kv.go` and `backup_restore.go`, and the deduplication on the bus in
`bus_redact.go`), the read endpoint (`norca/consul_kv_list.go`,
`command/agent/consul_kv_endpoint.go`) and the api module
(`api/consul_kv.go`, `api/event_topics.go`, `api/releases.go`). The events
carry the key, never the value. It was written from the Norca tree alone;
whether a later Nomad release changed these functions was not looked up,
and no HashiCorp source or documentation of a BSL release was opened or
used. The changes are in lines of files that come from v1.6.5, which are in
the `bugfix` set of the audit.

Tests on both backends (a server with a system bus and one without) cover
the plan, the apply, an unchanged and an updated key, the check-and-set of
a write and of a deletion, a key created only, a key taken out of the
release and an uninstall, drift (changed and missing), the limits of the
backends, the rights (write and read to apply, read to plan, destroy to
delete), the redaction of a revision, the refusal of a key whose Variable
is a `variable` resource and of a change of the backend of an owned key,
the events of the writes of the release and of a restore (subscriptions to
the event broker; no value in them), `ConsulKV.List` with its rules, the
topic policy, and the HTTP endpoint. With `-race` they pass with the tests
of `norca/` named Release, ConsulKV, Event, Variable, Bus or Backup and the
packages `norca/stream/...` and `norca/state/...`.

## Application values in the usage report

A task group can declare the values its tasks report about the application
(the `metrics` block, 2026-12-11, `Source-Rule: independent-development`):
the client reads them from an endpoint of the group's tasks, the usage
report carries them to the servers, the servers keep them for the groups a
scaling policy scales, and a check reads them as `app.<name>`. The leaders
also sample the count that was asked for, the count that runs and the holds
of every scaled target. Before, a group could be scaled on the usage the
client measures (CPU, memory) or on a plugin-based query, but never on a
value the application itself reports, and the report had no place for one.

```text
a job with a metrics block in a task group: refused by the job parser;
no application value in the usage report or in the metrics store;
no count that was asked for, nor hold, of a scaled target in the store
```

The changes in the files that come from v1.6.5:

- `api/tasks.go`: the `metrics` field of the task group, two lines.
- `command/agent/job_endpoint.go`: the conversion of the block from the API
  type to the structs type (16 lines).
- `norca/structs/structs.go` and `norca/structs/diff.go`: the task group
  copies, canonicalizes, validates and diffs the block (the names of
  `Include` as a set); 13 and 37 lines.
- `norca/structs/structs.generated.go` is generated again for the new type
  (additions, and the shifted field count of the task group).
- `client/client.go`, `client/config/config.go` and `command/agent/agent.go`:
  the client starts the reader of the application values and takes
  `client { usage { app_metrics app_scrape_timeout } }` from the agent
  configuration; `app_metrics = false`, or a usage report turned off, builds
  no reader.
- `norca/server.go`: the server starts the loop that keeps the set of scaled
  groups current and passes the set to the metrics store; the sampler of the
  scaled targets is wired in the same place.
- `ui/app/templates/jobs/job/task-group.hbs`, `ui/mirage/config.js` and `ui/tests/acceptance/task-group-detail-test.js`: the
  charts of the application values and of the scaling of a group, and the
  fixtures of the test server that serve them.
- `norca/autoscaler/evaluator.go`: the evaluation records whether the target
  was read, and the observed count (the average count that ran over the
  window of the checks, the running count where no window applies). The file
  comes from Nomad Autoscaler v0.6.0 (MPL 2.0), like the other files under
  `norca/autoscaler` with an IBM copyright line below.

The rest is in Norca files: the block and its validation
(`norca/structs/app_metrics.go`, `api/task_group_metrics.go`), the reader
(`client/appmetrics/`, `client/taskgroup_usage_app.go`, with the changes of
`client/taskgroup_usage.go` and `command/agent/config_bus.go`), the
telemetry handler that drops the values of a group no policy scales
(`norca/bus_telemetry.go`), the set of scaled groups
(`norca/scaled_groups.go`, `norca/autoscaler/scaled_groups.go`, and the
suffix split of `norca/autoscaler/usage_apm.go`), the store of the values
and the series list (`norca/metricsstore/app.go`, `store.go`, `query.go`),
the scaling series (`norca/metricsstore/scaling.go`, `gauges.go`,
`norca/metrics_store_sample.go`, `norca/autoscaler/samples.go`,
and `status.go`) and the pages of the user interface
(`ui/app/components/metrics/`, `ui/app/components/scaling/`,
`ui/app/utils/check-series.js`). A value is read on the address of the
allocation for a group in a bridge or CNI network and on the host address
otherwise, with a time and a size limit, and a failed read gives no value.
The scaling series are single-value series, stored under their plain name
and counted once toward `max_series`; 5 percent of `max_series` is kept
for the series of scaled groups. It was written from the Norca tree alone;
whether a later Nomad release changed these functions was not looked up,
and no HashiCorp source or documentation of a BSL release was opened or
used. The changes are in lines of files that come from v1.6.5, which are in
the `bugfix` set of the audit.

Unit tests cover the validation and the diff of the block, the formats
(Prometheus text and flat JSON) with their limits, the schedule of the
reads (one in flight per allocation, the interval, the semaphore, a
forgotten allocation), the opt-out, the sets of scaled groups for every
policy form, the telemetry handler, the admission of series and the
reserve, the single-value series, the series list and the pages of the user
interface. The lab case `appscaling-app` runs the whole path on a cluster:
a host-mode and a bridge-mode group, a check on `app.<name>` that scales a
group to its maximum and back, the `norca.scaling.*` series of the leader,
and a group without a policy that keeps no application values.

## Values reported by an operator

An operator, a script or a workload can report the values it measured for a
task group (`PUT /v1/metrics/report`, 2026-12-11, `Source-Rule:
independent-development`): a token or a workload identity with the new
namespace capability `submit-metrics` sends the values with a time to live,
the servers publish them on the system bus, every server keeps them for the
groups a scaling policy scales, the leader gives them to the autoscaler, and
a check reads them as `reported.<name>`. A check that loses its value
publishes one event, `ScalingCheckNoData`. Before, a group could be scaled
on the usage the client measures, on the values its own tasks serve, or on a
plugin-based query, but a process outside the group had no way to hand the
cluster a number to scale on.

```text
PUT /v1/metrics/report: 404, no such endpoint;
the capability submit-metrics in a policy: refused by the policy parser;
a check on reported.<name>: no such source;
a check that loses its data: no event, only the check status says no data
```

The changes in the files that come from v1.6.5:

- `acl/policy.go`: the capability `submit-metrics` (a constant, its place in
  the valid set of a namespace rule and in the expansion of `write`; `read`
  and `scale` do not include it); 8 lines added, 1 changed.
- `acl/acl_test.go` and `acl/policy_test.go`: the tests of the capability in
  the parser and in the checks of a policy; 29 and 20 lines added.
- `command/agent/http.go`: one line, the route of the endpoint.
- `norca/server.go`: the server holds the limits of the endpoint and the
  connection it publishes on, registers the endpoint, and keeps the held
  reasons of a policy as a list, not one; 8 lines added, 2 changed.
- `norca/structs/structs.generated.go` is generated again for the new request
  fields (additions only).
- `ui/mirage/config.js`: 4 lines added, the fixtures of the test server that
  serve the reported series and a failing history.
- `norca/autoscaler/check.go` and `norca/autoscaler/evaluator.go` come from
  Nomad Autoscaler v0.6.0 (MPL 2.0), like the other files under
  `norca/autoscaler` with an IBM copyright line below: a check without a
  value is told apart from one that warms up and is recorded as no data
  (8 and 16 lines).

The rest is in Norca files: the endpoint with its order of checks and its
limits (`norca/metrics_report_endpoint.go`: the ACL, then one budget of 50
reports a second with a burst of 100 per token, per job of a workload
identity or per address, then the shape of the request and the job and
group, then one report a second per target, each limit kept on every server
on its own), its HTTP handler (`command/agent/metrics_report_endpoint.go`,
which reads the address of the connection and never a header, and caps the
body), the request and the bus message (`norca/structs/metrics_report.go`,
`norca/structs/bus.go`), the client of the API
(`api/metrics_report.go`) and the controller side
(`controller/metrics_report.go`, `controller/backend.go`,
`controller/fake/fake.go`), `autoscaler { reported_ttl_max }`
(`command/agent/config_autoscaler.go`, `norca/autoscaler/config.go`), the
subject on the bus and the handler of every server (`norca/bus/events.go`,
`norca/bus_reported.go`, `norca/bus_server.go`, `norca/bus_telemetry.go`,
`norca/cdc.go`), the values in the store as `norca.group.reported.<name>`
(`norca/metricsstore/app.go`, `store.go`, `query.go`, `metrics.go`), the
rings the leader reads (`norca/autoscaler/metrics.go`,
`norca/autoscaler/metrics_reported.go`), the event and the latch of the held
reasons (`norca/structs/scaling_decision.go`, `norca/autoscaler/status.go`,
`norca/autoscaler/samples.go`, `norca/metrics_store_sample.go`) and the
charts of the reported values (`ui/app/components/metrics/task-group-history.hbs`
and `.js`, `ui/app/utils/check-series.js`). A value that is older than its
time to live is not read; a report that is not published takes no slot of
its target; an object target is refused until objects are supported. It was
written from the Norca tree alone; whether a later Nomad release changed
these functions was not looked up, and no HashiCorp source or documentation
of a BSL release was opened or used. The changes are in lines of files that
come from v1.6.5, which are in the `bugfix` set of the audit.

Unit tests cover the capability in the parser and in the checks of a policy,
every refusal of the endpoint (403, 400, 404, 429, 503) and the order of the
checks, the limits with a fixed clock (the full map of buckets, the slot of a
report that was not published), the handler (405, `Retry-After`, the size of
the body, the address of the connection), the API client, the controller and
its fake, the handler of every server and the store, the time to live of the
rings, the event of a check that loses its data (once, again after a value,
not for a check that warms up), the latch of the held reasons, and the pages
of the user interface. The lab step `appscaling-report` runs the whole path
on a cluster: a job whose task reports a number over the task API socket
with its workload identity, a group at count 0 that scales to its maximum and
back on it, a token with only `scale-job` that gets 403, and a reporter that
stops, which leaves the check without data, the event published and the
count unchanged.

## The backlog strategy and the values of objects

Two changes of 2026-12-11 (`Source-Rule: independent-development`) add to
the values an operator reports. The strategy `backlog` reads one backlog for
a whole group and asks for as many instances as it needs to carry it: the
backlog divided by what one instance carries, rounded up, so a queue of 1240
with a target of 100 gives 13. It scales up when that is above the count,
and down when it is below the count and the load of the count that is there
is under one minus a threshold (default 0.1); from a count of 0 it never
scales down; `max_scale_up` and `max_scale_down` cap the step; a negative or
not finite backlog is an error and no scaling happens. A report may also
target a custom object (`<group>/<Kind>/<name>`, no job): the endpoint
needs `submit-metrics` and read on the kind, the servers keep the values of
the objects an enabled policy targets, the store keeps them as
`norca.object.reported.<name>`, and the policy of the object reads them as
`reported.<name>`. Before, a check on a shared backlog could only divide it
by the count (the strategy `target-value` multiplies a value per instance
by the count and overshoots), and only a task group could be reported for.

```text
strategy "backlog" in a check: no such strategy;
a report for "<group>/<Kind>/<name>": refused, objects are not supported;
a check of an object policy on reported.<name>: no value
```

The changes in the files that come from v1.6.5: none. Every file the two
commits touch was classified by the first four lines of the file.

The files that come from Nomad Autoscaler v0.6.0 (MPL 2.0, an IBM copyright
line above the Norca one), under `norca/autoscaler`:

- `evaluator.go`: the check runners take the object a policy scales, and a
  backlog is not laid on the count as a value per instance, as
  `pass-through` is not; 4 lines added, 2 changed in the first commit and 4
  added, 3 changed in the second.
- `plugins/plugins.go`: the constant of the name `backlog`; 6 lines added.
- `policies.go`: one line, the object handed to the check runners.

The rest is in Norca files: the strategy and the check of its options
(`norca/autoscaler/plugins/strategy/backlog/plugin.go`, `validate.go`), its
admission at job submit and its reserved name (`norca/autoscaler/admission.go`,
`config.go`, `plugins.go`), the object side of the report
(`api/metrics_report.go`, `controller/metrics_report.go`,
`norca/structs/metrics_report.go`, `norca/metrics_report_endpoint.go`,
`norca/bus_reported.go`), the objects the servers keep
(`norca/scaled_groups.go`, `norca/autoscaler/scaled_groups.go`, `target.go`,
`usage_apm.go`, `metrics_reported.go`), the series and their read check
(`norca/metricsstore/app.go`, `gauges.go`, `scaling.go`, `store.go`,
`norca/metrics_store_endpoint.go`), and their tests. It was written from the
Norca tree alone; whether a later Nomad release changed these functions was
not looked up, and no HashiCorp source or documentation of a BSL release was
opened or used. The three files from Nomad Autoscaler v0.6.0 carry the
changes above as lines of those files, which stay under MPL 2.0.

Unit tests cover the formula and the band of the strategy (the rows of scale
up, hold and scale down, the cap of the step, the count of 0, the bad values
and options), its admission, the reserved name against a plugin of the same
name and the plugins of the other strategies, which are unchanged, every
refusal of the object report (the ACL cases without read on the kind, a
cluster-scoped kind, another namespace, a missing kind or object), the set
of scaled objects, the series of an object and its read check, and the
policy of an object that reads its own value and, by suffix, the value of a
group. The lab step `appscaling-backlog` runs the strategy on a cluster: a
second reporter job with its own queue file and policy reports a queue of
1240 for a group at count 0 with a maximum of 20, the group reaches exactly
13 running instances, an empty queue takes it back to 0 after the cooldown,
and the `ScalingDecision` events of its policy are one scale up, 0 to 13,
and then scale downs that end at 0.

## The policy page of a custom object

One change of 2026-12-11 (`Source-Rule: independent-development`): the
policy page of a policy that scales a custom object draws the values
reported for the object. In such a policy a check on `reported.<name>` reads
`norca.object.reported.<name>` (labels `ns`, `kind` and `name`), and
`group.reported.<name>` reads that of the task group. Before, the page
mapped both to `norca.group.reported.<name>` and asked for the history with
the namespace, job and group of the group, so it drew a series the decision
does not read.

```text
the policy page of an object policy: a check on reported.<name> draws
norca.group.reported.<name>, asked for with a namespace, job and group
```

The changes in the files that come from v1.6.5: `ui/mirage/config.js`, one
line added, the fixture of the test server that answers points for
`norca.object.reported.*`. Every file the commit touches was classified by
the first four lines of the file: only `ui/mirage/config.js` has a HashiCorp
header; the other nine files are Norca files.

The rest is in Norca files: `ui/app/utils/check-series.js` and
`ui/app/utils/scaling.js` (the object a policy scales, the series of a
check and the parameters of a history request), the components
`ui/app/components/metrics/scaling-history.js`,
`ui/app/components/metrics/scaling-overview.js` and
`ui/app/components/scaling/policy.js` and `.hbs`, and their tests. It was
written from the Norca tree alone; whether a later Nomad release changed
these functions was not looked up, and no HashiCorp source or documentation
of a BSL release was opened or used.

Unit tests cover the series of a check on an object policy and the
parameters of a history request, and the custom object a policy document
names (a list of one map, or a map; the namespace of the policy when the
block names none). Two acceptance tests cover the page: a namespaced object,
whose series is read with its namespace, kind and name and never as
`norca.group.reported.<name>`, and an object of a kind that is not
namespaced, which is read without a namespace.

## The follow-up of the review of the application metrics

Seven changes of 2026-12-11 (`Source-Rule: independent-development`) follow
the review of the application values, the operator reports and the backlog
strategy.

- A dispatched or periodic child job writes no scaling policy. The copy of
  its parent carries the parent's scaling block, and a later write of the
  child (stopping it) put that block back on the parent's policy. A child,
  one run of the template, has none of its own; the parent's policy is
  unchanged.
- A `ScalingCheckNoData` event names the metric as the policy wrote it, not
  the long form the plugin query is rewritten to (`reported.queue_depth`,
  not `taskgroup_reported.queue_depth/<group>/<job>@<namespace>`). The
  written queries are kept by check, not by position in the list of checks.
- The scaling overview of a task group page reads the series of the current
  policy of the group, not the first one of any policy, and the policy page
  of a custom object reads the series with the kind and name of the object.
- The table of the metrics store status shows the dropped names and the
  dropped scaled series of each store.
- Two tests are changed: the Status facet test of a task group places its
  allocations in the group, and the periodic case of the derived child test
  has a launch ID of a periodic job.

```text
a stopped dispatched child: the parent's policy Max goes back from 20 to 10;
the reason of a check on reported.queue_depth:
  taskgroup_reported.queue_depth/web/worker@default: no value;
a task group page: the series of the first policy of the group;
the policy page of an object: no overview;
the store status table: no column for the dropped names
```

The changes in the files that come from v1.6.5, classified by the first four
lines of each file (a HashiCorp header above the Norca one):

- `norca/state/state_store.go`: 10 lines added, the early return of the
  upsert of the scaling policies for a job with a parent.
- `norca/state/state_store_test.go`: 53 lines added in the first commit (the
  test of a dispatched and a periodic child), 4 added and 1 changed in the
  second.
- `ui/mirage/config.js`: 2 lines added, the counters of dropped names and
  scaled series in the default store status.
- `ui/app/models/group-scaling.js`: 4 lines added, the ID of the scaling
  policy of the group.
- `ui/app/templates/jobs/job/task-group.hbs`: 1 line added, the current
  policy handed to the overview.
- `ui/tests/acceptance/task-group-detail-test.js`: 46 lines added for the
  overview and 8 added, 1 changed for the allocations of the Status facet.

The files that come from Nomad Autoscaler v0.6.0 (MPL 2.0, an IBM copyright
line above the Norca one), under `norca/autoscaler`:

- `check.go`: 15 lines added, 2 changed, the written query of a check runner.
- `evaluator.go`: 9 lines added, 2 changed in the first commit, and 4 added,
  7 changed in the second; the queries as written, kept by check.
- `policies.go`: 10 lines added, 1 changed in the first commit, and 6 added,
  4 changed in the second.

The rest is in Norca files: `ui/app/serializers/group-scaling.js` (new, 16
lines, the policy ID read from the ID of the scaling block),
`ui/app/components/metrics/scaling-overview.js`,
`ui/app/components/metrics/store-status.hbs` and `.js`, and the tests
`norca/autoscaler/backlog_test.go`, `evaluator_test.go`,
`status_nodata_test.go` (new test of the reason), `norca/autoscaler_checknodata_test.go`,
`ui/tests/acceptance/scaling-test.js`,
`ui/tests/integration/components/scaling-overview-test.js` and
`ui/tests/integration/components/metrics-store-status-test.js`.
`store-status.hbs` held one Windows-1252 byte (an en dash), now the UTF-8
dash. It was written from the Norca tree alone; whether a later Nomad
release changed these functions was not looked up, and no HashiCorp source or
documentation of a BSL release was opened or used. The three files from Nomad
Autoscaler v0.6.0 carry the changes above as lines of those files, which stay
under MPL 2.0.

Unit tests cover a dispatched and a periodic child that is written after a
newer version of the parent (the policy of the parent stays), the reason of
a check written as `reported.queue_depth` and as `reported.backlog`, the
series of the current policy of a group and of an object policy (and the
absence of an overview without them), and the dropped columns of the store
status and the row of a store without status. The server test of the event
asserts the whole reason.
