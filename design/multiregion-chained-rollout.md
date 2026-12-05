<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Multi-region jobs: regions pull the job, a chain of gates orders the rollout

**Status:** WITHDRAWN 2026-12-04, never built. Replaced by
[single-region-jobs-approval-gate.md](single-region-jobs-approval-gate.md): jobs are single-region, and an
approval gate holds a deployment in its own region. The text below is kept as the record of the proposal
(2026-11-26); its decisions are not taken.

The proposal would have replaced the server-driven rollout of multi-region jobs that is built today. It sits next to
[global-state-across-regions.md](global-state-across-regions.md): phase 2 below needs that plan's
replicated global kinds (A1), and it changes that plan's line "Multi-region jobs are unchanged".

## 1. In one paragraph

A multi-region job is no longer sent from one region to the others, and no server follows the deployments of
all regions. Each region takes the job itself and renders its own copy for itself: in phase 1 from a
client that submits it to every listed region, in phase 2 from a replicated global object. Every region
decides alone when its own deployment may start. It does that through a **gate**: the list of regions it
waits for (`after`). A region reads the deployment status of **only these predecessors**, and starts when
all of them have succeeded. A failure stops the chain below the failed region. No region writes to another
region's job or deployment.

## 2. What is built today

- **Submission:** the region that receives the job (the submitting region) interpolates the region fields
  (`count`, `datacenters`, `node_pool`, `meta`) for every region in the `multiregion` block and registers
  the result in each of them with `Job.Register`, marked as a peer registration (`job_endpoint_multiregion.go`).
- **Rollout:** every region stores a deployment for the same job version. The deployment waits in
  `pending` until the watcher starts it. The watchers poll the deployments of **every** peer region with a
  backoff (`deploymentwatcher/multiregion.go`) and then act:
  - start the next region (`max_parallel`);
  - hold the finished regions in `blocked`;
  - unblock all of them when every region is done;
  - fail other regions by `on_failure`: `fail_all`, the later ones, or `fail_local`.
- **Identity:** the cross-region calls carry the token that submitted the job, so that token must be
  global.
- **Known gaps:**
  - A Rigger uninstall deregisters without `Global`, so the copies in the other regions keep running.
  - The rollout has only been tested in-process, never on lab VMs.

## 3. Goals and limits

- **A region acts only on itself.** It registers, starts, fails and stops its own job and deployment.
  Another region's state can only be read, and only a predecessor's.
- **No component follows every region.** Neither a server nor a client gathers the status of all regions
  to decide the next step. Only the UI or `job status` puts the regions next to each other, for display.
- **One job file for the user.** The `multiregion` block stays the place where the regions are listed.
- **Partitions stop the chain, they don't break it.** A region that can't reach a predecessor waits.
  After the partition, it continues where it stopped.
- **Leader changes lose nothing.** Every decision is derived from the region's own Raft state and one
  read of the predecessors, so a new leader repeats it with the same result.
- **Regional identities stay regional** (section 2 of the global state plan): a cross-region read is
  authorized by a token, never by the certificate of the forwarding server.

## 4. The job file

```hcl
job "web" {
  multiregion {
    region "eu-1" {
      count       = 3
      datacenters = ["eu-1a", "eu-1b"]
    }
    region "eu-2" {
      count = 2
      after = ["eu-1"]
    }
    region "us-1" {
      after = ["eu-1"]
    }
    region "us-2" {
      after = ["us-1", "eu-2"]
    }
  }
  ...
}
```

- **`after`** (new, per region): the regions whose deployment must succeed before this region's
  deployment starts. A region without `after` starts at once.
- **The graph must be acyclic,** and `after` may name only regions listed in the same block. Validation
  refuses a cycle or an unknown name and points to the offending region.
- **Dropped:** `strategy { max_parallel, on_failure }`. Parallelism comes from the shape of the graph:
  several regions can wait for the same predecessor. Failure behaviour is fixed (section 6.3).
- **Unchanged:** the region fields `count`, `datacenters`, `node_pool` and `meta` keep today's
  interpolation.
- **Same file in phases 1 and 2.**

## 5. Data model

| Item | Change |
| --- | --- |
| `structs.MultiregionRegion` | `After []string` added |
| `structs.MultiregionStrategy` | removed |
| `structs.Job` | `MultiregionRollout string`: the rollout identity (section 5.1); set when the region renders its copy and kept in every job version of that rollout |
| `structs.Deployment` | `Gate *DeploymentGate`, filled for the deployment of a multi-region job |
| `DeploymentGate` | `After []string` (copied from the job), `Waiting []string` (predecessors not yet successful), `LastCheck time`, `LastError string` (unreachable predecessor and so on) |
| Deployment statuses | `blocked` and `unblocking` are no longer used by multi-region jobs; `pending` stays and is the waiting state of the gate |
| Global kind `MultiregionJob` (phase 2) | spec: the job as submitted (not interpolated), the submitting token's accessor; generation raised by every change of the spec |

### 5.1 Rollout identity

Job versions are counted per region, so `version 4` in eu-1 and `version 4` in eu-2 can be different jobs.
The gate therefore compares a separate value, the rollout identity:

- **Phase 1:** a hash of the job as submitted (before interpolation, with the region fields removed). The
  client sends the same file to every region, so all regions compute the same hash.
- **Phase 2:** `<MultiregionJob name>/<generation>`.

A predecessor counts as done for a rollout when its **latest** job carries the same `MultiregionRollout`
and its deployment for that job version is `successful`.

## 6. Workflows

### 6.1 Submit or update

**Phase 1, the client submits to each region:**

1. `norca job run web.hcl` (and Rigger) reads the `multiregion` block and sends the **unchanged** job to
   every listed region (`?region=<name>`). A region that is not listed is not contacted.
2. Each region:
   - validates the block;
   - renders its own copy (the local registration mode that already exists, `MultiregionRegistrationLocal`,
     with the region's fields);
   - sets `MultiregionRollout`;
   - registers the job in its own Raft;
   - creates the deployment in `pending` with its gate.
3. The client prints one line per region (registered, or the error) and returns. It does not wait for
   any rollout. With `-detach=false` it follows only the region it was run against, as for a
   single-region job.
4. If some regions refused the job, the client says which ones. The registered regions keep the job, and
   their gates wait for the missing predecessors. The user fixes the cause and runs the same file again:
   an unchanged job in a region is a no-op.

**Phase 2, the job lives in a global object:**

1. `norca job run web.hcl` writes a `MultiregionJob` object. Like every global kind it is forwarded to the
   authoritative region and replicated to all regions by `replicateGlobalObjects`.
2. In **every** region the built-in multi-region controller watches the replicas. Unlike other built-in
   operators of global kinds, it runs in every region, and it acts only on its own region:
   - a new generation that lists the region: render the region's copy, register it locally, create the
     gated deployment;
   - a generation that no longer lists the region: deregister the region's job;
   - a deleted object: deregister the region's job (purge as the object says).
3. The controller registers with the submitting token's accessor: before it registers, it checks that the
   token (global, so replicated) still has `submit-job` in the job's namespace in this region. If not, the
   job is not registered, and the reason is shown in the region's events.
4. The object's status is written only by the authority's controller, and only for the object itself
   (accepted, validation errors). Region progress is never written back into it.

### 6.2 Rollout in one region

The deployment watcher of the region handles a gated deployment in `pending`:

```text
pending --(all predecessors successful for this rollout)--> running --> successful
   |                                                         |
   +--(a predecessor failed or cancelled)--> cancelled       +--> failed (auto_revert of this region)
```

1. **No `after`:** the deployment goes to `running` at once, and the scheduler places the allocations as
   for any deployment.
2. **With `after`:** the watcher reads the deployment of each predecessor:
   - **What it calls:** `Deployment.GateStatus(job, rollout)`, a new read-only RPC forwarded to that region
     with `forwardRegion`. It answers `successful`, `running`, `pending`, `failed`, `cancelled` or `absent`.
   - **Polling:** with a backoff (1 s to 30 s), only while the deployment is `pending`.
   - **Recording:** the answers go into `Gate.Waiting` / `LastError` through the region's own Raft, so the
     UI and a new leader can see them.
3. **Opening:** when every predecessor answers `successful`, the watcher moves the deployment to
   `running`. This is a write in its own region only.
4. **From then on** the deployment is an ordinary regional deployment: canaries, `auto_promote`,
   `auto_revert` and health checks work as today. When it is done it becomes `successful`. There is no
   hold state waiting for other regions.

### 6.3 Failure

- **A running region fails:** it does what its update block says (`auto_revert` or a failed deployment),
  in that region only.
- **A gated region sees a failed or cancelled predecessor:** it moves its own `pending` deployment to
  `cancelled` with the reason `predecessor eu-1 failed`. It has placed nothing, so there is nothing to
  roll back. Regions further down the chain see `cancelled` and do the same, so the stop spreads down the
  graph one region at a time.
- **Regions outside the failed branch are unaffected.** In the example, eu-1 succeeds and eu-2 fails:
  us-1 continues, and us-2 is cancelled because it waits for eu-2.
- **No region fails, reverts or unblocks another region.** A region that has already succeeded stays on
  the new version. To go back everywhere, the user submits the previous file again: a new rollout with a
  new identity, which goes through the same graph.

### 6.4 The operator steps in

All of these are region-local:

- **`norca deployment run <id>`** in a region opens that region's gate by hand, for example when a
  predecessor is unreachable for a long time. It is recorded in the deployment (`Gate.Override` with the
  token accessor and the time).
- **`norca deployment fail <id>`** and **`norca deployment pause <id>`** work as today, on that region
  only.
- **`norca job status web`** with `-all-regions` asks each listed region for its own job and deployment,
  and shows them side by side with the gate state. It is a display; nothing acts on it.

### 6.5 Stop and purge

- **Phase 1:** `norca job stop web` sends the stop to every region listed in the job's latest version in
  the region it is run against, each region stopping its own job. Rigger's uninstall and prune do the
  same.
- **Phase 2:** deleting the `MultiregionJob` object stops the job in every region through the controllers
  (6.1). Rigger owns the object, not the regional jobs, so an uninstall can't leave copies behind.

### 6.6 Revert and dropped regions

- **`norca job revert` in a region** reverts that region's job only (local registration, as today). It
  does not change the rollout identity, so later regions don't treat it as a new rollout.
- **A region removed from the block:**
  - phase 1: the client sends a stop to it;
  - phase 2: its controller stops its job.
- **A predecessor removed from another region's `after`** only changes the gate of the next rollout.

### 6.7 Partitions and leader changes

- **A predecessor can't be reached:** the gate stays closed and `Gate.LastError` names the predecessor
  and since when. Nothing times out by default (decision 3).
- **A new leader** rebuilds the watcher from the stored deployment and gate, then reads the predecessors
  again. Opening the gate twice is harmless, because the second time the deployment is already `running`.
- **Phase 2 during a partition:** a region that can't reach the authority keeps its last replica and
  works from it. A new generation reaches it when the replication does.

### 6.8 Rigger

- **A release of a multi-region job:**
  - phase 1: submits to every listed region (6.1);
  - phase 2: writes one `MultiregionJob` object.
- **`rigger install --wait`** waits for the region it runs against only. `rigger status` shows every
  region's deployment (6.4), for display.
- **Drift and uninstall** cover every listed region (phase 1) or the object (phase 2).

## 7. Code changes

| Where | Change |
| --- | --- |
| `jobspec/parse_multiregion.go`, `jobspec2`, `api/jobs.go` | `after`; `strategy` removed |
| `norca/structs/multiregion.go`, `structs.go` | `After`, the graph validation (acyclic, known names), `MultiregionRollout`, `DeploymentGate`; `MultiregionStrategy` and `MaxParallel` / `OnFailure` removed |
| `norca/job_endpoint_multiregion.go` | the peer fan-out (`multiregionRegister` sending to other regions, `multiregionDrop`, `multiregionStop` across regions) removed; only rendering the region's own copy and the rollout identity are kept |
| `norca/deploymentwatcher/multiregion.go` | `multiregionStep`, `nextRegion`, unblock-all, `peerRun` / `peerUnblock` / `peerFail` replaced by `gateCheck`: read the predecessors, record, open or cancel |
| `norca/deployment_endpoint.go` | `Deployment.GateStatus` (read-only, cross-region); `Run` opens the gate locally with an override record |
| `scheduler/reconcile.go` | `pending` kept for gated deployments; the `blocked` hold for multi-region jobs removed |
| `command/job_run.go`, `job_stop.go`, `job_status.go` | the fan-out of phase 1 and `-all-regions` |
| Rigger (`release_apply.go`, `release_resources.go`) | phase 1 fan-out and stop in every region; phase 2 writes the object |
| Global kind `MultiregionJob` and its controller (phase 2) | new, on top of A1 of the global state plan |
| UI `jobs/multiregion-timeline` | built from the per-region answers, drawn as the `after` graph |
| Docs | `job-specification/multiregion`, the features page, the CLI pages |

## 8. Tests and lab

- **Unit tests:**
  - graph validation;
  - the rollout identity: the same for the same file, different when a non-region field changes;
  - `gateCheck` against every predecessor answer;
  - cancel spreading down the graph;
  - a leader change between reading a predecessor and opening the gate.
- **In-process three-region cluster:**
  - eu-1 → (eu-2, us-1) → us-2;
  - a failure in eu-2 (us-1 goes on, us-2 is cancelled);
  - a partition of eu-1 (the gates wait, then continue);
  - `deployment run` override;
  - stop in all regions.
- **Lab, case `multiregion` (r1, r2, r3):**
  - a real rollout r1 → r2 → r3 on VMs;
  - r1's servers cut off during the rollout;
  - a failing canary in r2;
  - stop and Rigger uninstall in all regions.

## 9. Phases

| Phase | Content |
| --- | --- |
| 1 | `after` and the gate in every region; server fan-out and the all-regions watcher removed; client fan-out in the CLI and Rigger; `GateStatus`; tests; lab case |
| 2 | Global kind `MultiregionJob` and its per-region controller (after A1 of the global state plan); Rigger writes the object |
| 3 | UI graph, `job status -all-regions`, docs |

## Decisions

1. **When a predecessor counts as done:** `successful` (proposed). The alternative is "healthy for a
   duration" (`after_delay`), which adds a soak time between regions.
2. **A failed predecessor:** cancel the waiting region (proposed), or keep it `pending` until the operator
   decides.
3. **Gate timeout:** none (proposed), or an optional `gate_timeout` per region that cancels after it.
4. **Phase 2 at all:** is the client fan-out of phase 1 enough until the global state plan is built, or
   should the work wait for A1?
5. **Name of the global kind:** `MultiregionJob`, or a more general `JobSet`.
6. **`-detach=false` and `rigger install --wait`:** only the local region (proposed), or each region one
   after another as the client sees it (which would make the client follow every region).
