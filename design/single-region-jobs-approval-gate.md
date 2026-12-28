<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Jobs are single-region; an approval gate holds a deployment

**Status:** direction decided by the maintainer on 2026-12-04: multi-region jobs are removed as a concept, and
the approval gate is kept. **Built and merged on 2026-12-05:** phase 1 (removal; norca a4196d4ce) and phase 2 (the approval gate; norca 342f4b444, norca-deployer 277f448, norca-doc de42e26, lab case `gate` 7e7a624). The questions in [Decisions](#decisions) were decided by the
maintainer on 2026-12-04 as proposed after the review of the same day. This plan
replaces the proposal "Multi-region jobs: regions pull the job, a chain of gates orders the rollout" of
2026-11-26 (`multiregion-chained-rollout.md`), which is withdrawn. It also changes
`global-state-across-regions.md`: that plan's line "Multi-region jobs are
unchanged" becomes "There are no multi-region jobs", and nothing here needs its replicated global kinds (A1).
Both plans were removed on 2026-12-09. Since 2026-12-13 every region is on its own, with no
authoritative mode ([federation-removal-inventory.md](federation-removal-inventory.md)).

## 1. In one paragraph

A job belongs to exactly one region. The `multiregion` block is refused, and everything that carried a job or
a rollout across regions is removed: the fan-out at submission, the watcher that follows peer regions, the
`blocked` hold, and the multi-region parts of the CLI, Rigger and the UI. One small, region-local feature
stays: a job can ask for an **approval gate**. Its deployments start in `pending`, place nothing, and wait
until an operator opens the gate with `norca deployment run <id>` or rejects the deployment. The gate knows
nothing about other regions or other jobs. Federation itself (regions, ACL replication, addressing a request
to one region with `-region`) is unchanged by this design; it was removed on 2026-12-14 and 15
([raft-topology-and-cross-region.md](raft-topology-and-cross-region.md)).

## 2. What is built today

- **Submission:** the region that receives the job (the submitting region) interpolates the region fields
  (`count`, `datacenters`, `node_pool`, `meta`) for every region in the `multiregion` block and registers
  the result in each of them with `Job.Register`, marked as a peer registration (`job_endpoint_multiregion.go`).
- **Rollout:** every region stores a deployment for the same job version. The deployment waits in
  `pending` until the watcher starts it. The watchers poll the deployments of every peer region with a
  backoff (`deploymentwatcher/multiregion.go`) and then act:
  - start the next region (`max_parallel`);
  - hold the finished regions in `blocked`;
  - unblock all of them when every region is done;
  - fail other regions by `on_failure`.
- **Identity:** the cross-region calls carry the token that submitted the job, so that token must be
  global.
- **Known gaps:**
  - A Rigger uninstall deregisters without `Global`, so the copies in the other regions keep running.
  - The rollout has only been tested in-process, never on lab VMs.

All of this is removed (section 7).

## 3. Goals and limits

- **One job, one region.** No job, deployment, CLI command, API call, Rigger release or UI view names or
  combines more than one region.
- **No tool or document of ours orders a rollout across regions.** Neither the CLI, Rigger, the deployer
  nor the UI submits a job to several regions in an order or combines their states. The documentation and
  the examples do not show how gates and a script give a region-by-region rollout either: such a recipe
  would bring back what this plan removes.
- **No region acts for a rollout in another region.** While handling a job, a server never registers,
  starts, fails, stops or reads a job or deployment in another region. Forwarding a request that the caller
  addressed to one other region (`-region`, `?region=`) is federation and stays.
- **The gate is local and generic.** It is a hold on one deployment in one region. It has no notion of
  predecessors, peers or other jobs. Only an operator's decision opens it.
- **Nothing of a gated version is placed before approval.** Decision 3 covers lost allocations.
- **Every decision is recorded:** who opened or rejected the gate (token accessor) and when.
- **Leader changes lose nothing.** The gate is part of the deployment in the region's Raft state. No
  in-memory state decides anything.
- **Ungated jobs behave exactly as single-region jobs do today.**

## 4. The job file

```hcl
job "web" {
  region = "eu-1"

  gate {
    approval = true
  }

  group "web" {
    count = 3
    ...
  }
}
```

- **`gate { approval = true }`** (new, job level): every deployment created for a submitted version of this
  job starts in `pending` and waits for approval. `approval` is the block's only setting.
- **Where it is allowed:** only on jobs that create deployments. Validation refuses the block on a job that
  creates none (for example a batch job) and says why.
- **Turning the gate off is gated too** (decision 13): a submitted version is gated when the submitted
  job **or** the job's current version has `gate { approval = true }`. A version that removes the block
  waits for approval like any other; the versions after it are ungated.
- **Requiring a gate:** no new setting. An admission policy (CEL) can refuse a job without a gate, for
  example in a `prod` namespace: `job.Gate != null && job.Gate.Approval`. The documentation of the gate
  shows such a policy.
- **Removed: the `multiregion` block.** The parser no longer knows it, so a job file that carries it
  fails with the generic error of an unsupported block (decision 8). There is no released version that
  had the block, so no transition message is kept.
- **Removed with the block:** the per-region fields (`count`, `datacenters`, `node_pool`, `meta`) and
  `strategy { max_parallel, on_failure }`. Differences between regions are ordinary job-file variables
  (`-var`, `-var-file`).
- **Unchanged:** `region`. A job names one region, or runs in the region of the agent that receives it.

## 5. Data model

| Item | Change |
| --- | --- |
| `structs.Job` | `Gate *JobGate` (`Approval bool`) added; `Multiregion` removed |
| `structs.Multiregion`, `MultiregionStrategy`, `MultiregionRegion`, the registration modes (`MultiregionRegistrationLocal` and the peer mode) | removed |
| `structs.Deployment` | `Gate *DeploymentGate`, set when the deployment is created for a gated job version; its multi-region flag removed |
| `DeploymentGate` | `Decision` (empty, `approved` or `rejected`), `DecidedBy` (token accessor), `DecidedAt` |
| Job version | `Gated bool` (or an equivalent mark), set by `Job.Register` when the submitted job or the current version has `Gate.Approval` (section 4), unless the spec equals a stable version; a version written by `Job.Revert`, `Job.Scale` or an `auto_revert` does not carry it, although its spec may still have the `gate` block (section 6.5) |
| Deployment statuses | `pending` stays and now means "waiting for approval"; `blocked` and `unblocking` are removed |
| `JobDeregisterRequest.Global` | removed |

## 6. Workflows

### 6.1 Submit or update

1. `norca job run web.hcl` sends the job to its region. The server validates it (section 4) and registers
   it in its own Raft, as for any job.
2. When the scheduler creates the deployment for the new version, it creates it in `pending` with `Gate`
   set and the description `Deployment is waiting for approval`. Nothing is placed, stopped or updated for
   this version.
3. `norca job run` prints the deployment ID and the command that opens the gate, and returns (decision 7).
4. A newer version submitted while the gate is closed replaces the waiting one as usual: the pending
   deployment is cancelled, and the new version gets its own pending deployment.
5. **A version that creates no deployment** (a change that touches no allocation) has nothing to hold: it
   becomes the current version at once, as today. The documentation of the gate says so.

### 6.2 Approve

- **`norca deployment run <id>`** (CLI, API, and a button in the UI) opens the gate. It is one write in the
  region: the deployment moves from `pending` to `running`, the decision is recorded in `Gate`, and an
  evaluation is created.
- **From then on** the deployment is an ordinary one: canaries, `auto_promote`, `auto_revert`, health checks
  and `progress_deadline` work as today.
- **Repeated or misplaced calls:**
  - on a deployment that is already `running`: no-op;
  - on a finished deployment: an error;
  - on a deployment without a gate: an error.
- **The command follows the deployment** unless `-detach` is given.
- **Who may run it:** `submit-job` in the job's namespace (decision 1). So the one who submitted a
  version may also approve it: the gate is an operator's hold, not a separation of duties (decision 14).
  The documentation says so.

### 6.3 Reject

- **`norca deployment fail <id>`** on a pending gated deployment rejects it: status `failed`, description
  `Deployment rejected`, the decision recorded in `Gate`.
- **The job returns to the version that was running before** (decision 2), so the rejected version is no
  longer the job's current version.
- **A first version has nothing to return to:** nothing has been placed, and the job is left without
  allocations.

### 6.4 While the gate is closed

- **The previous version keeps running** untouched.
- **`deployment pause`, `resume` and `promote` are refused** on a `pending` deployment. In particular,
  `resume` must not open the gate.
- **`progress_deadline` does not run** while the deployment is `pending`.
- **A lost or failed allocation:** decision 3.
- **Scaling:** refused, as during any active deployment (decision 4): `pending` is active
  (`Deployment.Active`). `scaleBlockedByDeployment` makes an exception for the autoscaler's own scaling
  (`job_endpoint.go`); that exception must not let the autoscaler scale a group under a closed gate.
- **The autoscaler waits:** today it holds a target whose multiregion deployment is `pending`
  (`autoscaler/target.go`, `deploymentWaits`; `evaluator.go`, `HoldMultiregion`). The hold becomes the
  gate's: it applies to a `pending` gated deployment, and its status says that the deployment waits for
  approval.
- **A new leader** finds the deployment `pending` with its gate in the state and does nothing until an
  operator decides.
- **Visibility:** `job status`, `deployment status`, the deployment events and the UI show that the
  deployment waits for approval, and since when.

### 6.5 Rollbacks

- **`auto_revert`:** the deployment that brings back the last stable version is not gated. A failing job
  must not wait for an operator.
- **`norca job revert`:** not gated (decision 6).
- **Restores through `Job.Register` are not gated either** (decision 9): `rigger release rollback`
  (`Release.Rollback`), the restore of a failed atomic release operation, and the heal of the deployer's
  GitOps controller (a rollback to the deployed revision). Each brings back a version that already ran.
- **How the scheduler tells them apart:** by the mark on the job version (section 5), not by the spec.
  The version that a revert or an `auto_revert` brings back still has `gate { approval = true }` in its
  spec, so the spec alone cannot decide. The scheduler creates a gated `pending` deployment only for a
  marked version.
  - `Job.Revert` and the job copy that the deployment watcher writes for an `auto_revert` never set the
    mark.
  - `Job.Register` sets the mark for a version when the submitted job or the current version is gated
    (section 4), **unless the submitted spec equals a
    version of the job that is stable** (`Job.Stable`: its deployment succeeded). This covers the
    release rollback, the atomic restore and the deployer heal without a flag in the request: a flag that
    any API caller could set would bypass the gate. A version that never succeeded (for example one that
    was rejected) is gated again when it is submitted again.
- **Scaling is not gated:** the version that `norca job scale` or the autoscaler writes (`Job.Scale`)
  never carries the mark (decision 12). While a gate is closed, scaling is refused (section 6.4).

### 6.6 The same job in several regions

- **Each region gets its own job:** its own submission, with its own variables. Norca keeps no link between
  them: no shared identity, no ordering, no combined status.
- **Each of them may carry a gate or not,** like any job.
- **`norca job stop`** stops the job in the one region it is addressed to. `-global` is removed.
- **The documentation** describes a job in several regions only as separate jobs, each submitted on its
  own (section 3). It gives no ordering recipe and no script that waits for one region before the next.

### 6.7 Rigger

- **A release targets one region.** An application in several regions is several releases.
- **Install, upgrade, uninstall, prune and drift** act on that region only. The uninstall gap of section 2
  closes, because no copy in another region belongs to the release.
- **A release operation ends at the gate** (decision 10, variant a). The server-side wait of a release
  (`waitJob`, `release_hooks.go`) is done when the deployment of the job's current version is a gated
  `pending` one, as it is done today when the deployment succeeds. The release is recorded as `Deployed`,
  with the `Ready` condition `Unknown` and the reason `AwaitingApproval`; the RPC returns. No operation
  stays running, so a leader change has nothing to continue.
- **`rigger install --wait`** on a gated job stops when the deployment is `pending` and reports that it
  waits for approval (decision 7). `rigger status` shows the gate state.
- **Post hooks and a gated job do not mix:** a pack that has a gated job and a post-install or
  post-upgrade hook is refused when it is validated, with a message that names both. Pre hooks are
  allowed: they run before the gate.
- **After an approval** nothing in the release changes; the `Ready` condition follows the deployment when
  the release is read or checked for drift, as it does for a release that did not wait.
- **After a rejection** the job is back on its previous version (decision 2), so the drift check reports
  the release as `Drifted`. Nothing is restored automatically, also not for an atomic release, because the
  operation has ended. The operator decides: `rigger release rollback` (not gated, section 6.5), or a new
  submission.
- **A failure after the approval** is handled by the deployment (`auto_revert`), as for any job; the
  release shows it as drift.
- **Rigger does not open gates.**
- **The deferred multi-region install of Rigger is withdrawn:** the "multi-region install" left for later
  in `rigger/design/rigger-design.md` (the list of later phases after phase 2, and "multi-region" in the
  table of server features), and the `Release.ApplyRendered` path for "the other regions" of a
  multi-region install in `design/admission-control-and-quotas.md`. Neither is built.

### 6.8 The deployer's GitOps controller

- **A new binding phase `AwaitingApproval`** (decision 11), next to `InSync`, `OutOfSync`, `Applying`,
  `Failed`, `Degraded` and `Paused` (`internal/gitops/status.go`). A binding whose apply ended at a gate is
  in it. It is neither `OutOfSync` nor a failure, and it is not retried.
- **The controller keeps polling:** when the deployment succeeds, the binding becomes `InSync` and the
  revision becomes its last good one.
- **After a rejection** the binding becomes `OutOfSync` and is not retried automatically: a retry would
  submit the same version for approval again. A new commit, or an operator's `sync`, submits it again.
- **The heal** (rollback to the deployed revision) is not gated (section 6.5).
- **The tree watch of the deployer** treats a gated `pending` deployment the same way.
- **Status output:** `norca-gitops status` and `norca-deployer` show the phase and the deployment ID that
  waits.

### 6.9 Events

Opening and rejecting a gate are state changes, so they emit event-stream events like every other Norca
state change: the deployment events carry the decision, who made it and when. A test subscribes and checks
them.

### 6.10 No upgrade path

Norca has no released version, so nothing is migrated: no clean-up of `blocked`, `unblocking` or ungated
`pending` deployments at leader start-up, no refusal of peer calls from older servers, no upgrade notes.
A development cluster that runs a multi-region job is cleaned by hand (stop the job, submit it again per
region).

## 7. Code changes

| Where | Change |
| --- | --- |
| `jobspec/parse_multiregion.go`, `jobspec2`, `api/jobs.go` | `multiregion` removed from the parser and the API types; the `gate` block added |
| `norca/structs/multiregion.go`, `structs.go` | the multi-region types, validation and helpers removed; `JobGate`, `DeploymentGate` and the validation of `gate` added |
| `norca/job_endpoint_multiregion.go` | removed: the region rendering, the peer fan-out (`multiregionRegister`, `multiregionDrop`, `multiregionStop`) and the registration modes. the job file parser no longer knows `multiregion` (decision 8), and the JSON API drops the field like any unknown one; `Job.Deregister` loses `Global`; `JobRegisterRequest.Deployment` goes too (nothing may pass a deployment into `Job.Register`; phase 1 review) |
| `norca/deploymentwatcher/multiregion.go` | removed: `multiregionStep`, `nextRegion`, unblock-all, `peerRun` / `peerUnblock` / `peerFail`. The watcher leaves a `pending` deployment alone |
| `norca/deployment_endpoint.go` | `Run` opens the gate locally and records the decision; `Fail` on a pending gated deployment rejects it; `Pause` and `Promote` refuse `pending`; `Unblock` and the calls that only a peer region used are removed |
| `scheduler/reconcile.go` | a deployment is created `pending` when the job version is gated, no longer when the job is multi-region; the `blocked` hold removed; decision 3 |
| `command/` | `job run`: the message for a gated job; `job status`: the multi-region table removed, the gate state shown; `job stop`: `-global` removed; `deployment run` is the approval; `deployment unblock` removed |
| HTTP API and `api/` | route and client method for `run`; `unblock` removed |
| Rigger (`release_apply.go`, `release_resources.go`) | multi-region handling removed (the `multiregion-deployments` feature name, the region check that lets a multiregion job through); one region per release; `--wait` and `status` know `pending` |
| `norca/autoscaler/` (`target.go`, `evaluator.go`, `status.go`) | the multiregion hold becomes the gate hold (section 6.4) |
| `norca/job_endpoint.go` (`scaleBlockedByDeployment`) | the autoscaler's exception does not apply to a `pending` gated deployment |
| `norca/release_hooks.go` (`waitJob`) | done at a gated `pending` deployment |
| `norca/release_apply.go` | the `Ready` condition `Unknown` / `AwaitingApproval`; the validation that refuses a gated job together with a post hook |
| norca-deployer `internal/gitops` | the phase `AwaitingApproval`, polling until the deployment succeeds, no retry after a rejection; the tree watch likewise; the docs of the controller |
| `norca/job_endpoint_edge.go` | the multiregion exclusion removed |
| `norca/job_endpoint_bound_policies.go` | the multiregion interpolation before the plan removed (`interpolateMultiregionFields` goes with `job_endpoint_multiregion.go`) |
| Job registration, `Job.Revert`, `Job.Scale`, the auto-revert of the deployment watcher | the version mark (section 6.5): set by `Job.Register` unless the spec equals a stable version; never by the others |
| The event stream | the gate decisions in the deployment events (section 6.9) |
| UI | `jobs/multiregion-timeline` removed; the deployment panel shows "waiting for approval" with approve and reject |
| Docs (norca-doc) | `content/docs/job-specification/multiregion.md` and `content/docs/features/multiregion.md` removed, `job-specification/gate` added; every other page that names multi-region jobs (found by search) changed; the CLI pages. No recipe for a region-by-region rollout (section 3) |
| `CLEAN_ROOM.md` (norca) and `cleanroom/README.md` (norca-lab, same content) | the "Multiregion deployments" section stays as the record of what was written, and gets a note that the feature was removed (date and commit; there is no version) |
| Plans | `multiregion-chained-rollout.md` marked withdrawn; the line in `global-state-across-regions.md` changed; the multi-region install withdrawn in `rigger/design/rigger-design.md` and `design/admission-control-and-quotas.md` (section 6.7) |
| Everything else | every remaining reference to multi-region in `structs`, `api`, `jobspec`, `command`, the job diff and the UI, found by search, removed |

## 8. Tests and lab

- **Unit tests:**
  - a job file with a `multiregion` block fails to parse (decision 8); the JSON API ignores a `Multiregion`
    field like any unknown field, and the job is registered in the request's region (phase 1 finding);
  - `gate` is refused on a job that creates no deployment;
  - a gated job gets a `pending` deployment and nothing is placed; an ungated job behaves as before;
  - `Run`: `pending` to `running`, the evaluation, the recorded decision; a second call is a no-op; errors
    on a finished or ungated deployment; the ACL check;
  - `Fail` on `pending`: rejected, and the job is back on the previous version (decision 2);
  - `pause`, `resume` and `promote` are refused on `pending`, and `resume` does not open the gate;
  - a newer version replaces the pending deployment;
  - the deployment of an `auto_revert` is not gated, and neither is that of `norca job revert`, although
    the version they bring back has the `gate` block (the version mark);
  - the autoscaler holds a group whose deployment waits for approval, and its own scaling is refused
    under a closed gate;
  - a `Job.Register` whose spec equals a stable version is not gated; one that equals only a rejected
    version is; a version written by `Job.Scale` is not gated;
  - a version that removes the `gate` block from a gated job is gated; the next one is not;
  - a version that creates no deployment becomes current without a gate;
  - a release: the wait ends at the gate, `Ready` is `Unknown` / `AwaitingApproval`, the RPC returns;
    `Release.Rollback` and an atomic restore are not gated; a pack with a gated job and a post hook is
    refused; after a rejection the drift check reports `Drifted`;
  - the gate events: a subscription sees the approval and the rejection with who and when;
  - a lost allocation while the gate is closed (decision 3);
  - scaling while the gate is closed (decision 4);
  - a leader change while `pending`;
  - `progress_deadline` does not run while `pending`;
  - a job file with a `multiregion` block fails to parse.
- **In-process two-region cluster:**
  - a job registered in r1 leaves r2 untouched: no job, no deployment, no call from r1 to r2;
  - `job stop` in r1 leaves a job of the same name in r2 running.
- **norca-deployer:** the binding phase `AwaitingApproval`, then `InSync` after the approval; `OutOfSync`
  without a retry after a rejection; a heal is not gated.
- **Lab, case `gate` (one region):**
  - a gated update on VMs, then approval;
  - a Rigger install of a gated job: the release waits for approval, then is ready;
  - a GitOps binding of a gated job: `AwaitingApproval`, then `InSync`;
  - a failing canary after the approval reverts;
  - a rejection;
  - the leader killed while the deployment is `pending`.
- **Unchanged:** the existing lab case `multiregion`, which checked federation only (regions, token and
  secret replication, API forwarding) and never submitted a multi-region job. It was rewritten on
  2026-12-13 for independent regions.
- **Dropped:** the lab case for multi-region jobs (r1, r2, r3) of the withdrawn proposal.

## 9. Phases

| Phase | Content |
| --- | --- |
| 1 | Removal: the `multiregion` block; the fan-out, the peer watcher, the peer calls, `blocked` / `unblocking` and `-global` removed; the multi-region parts of the CLI, Rigger, the autoscaler and the UI removed; docs, `CLEAN_ROOM.md` and the withdrawn plans. It can ship alone, and it is the phase that matters for the reason of this plan |
| 2 | Approval gate: the `gate` block, the gated `pending`, the version mark, `deployment run`, rejection, the display in the CLI, Rigger and the UI; the release wait and the post-hook rule; the events; the deployer's `AwaitingApproval` phase; tests; the lab case |

**Order and merge (decisions 15 and 16):**
- **Phase 1 now, phase 2 right after it,** each on its own branches and merged on its own. Phase 1 matters
  alone for the reason of this plan.
- **Phase 1 needs no separate audit by the maintainer:** it removes code and adds none. Its gate to merge
  is the review, CI, the existing lab case `multiregion` (federation) and the maintainer's merge OK.
  Phase 2 adds code and follows the usual process.

**Notes from phase 1 for phase 2** (review of 2026-12-04):
- Nothing creates `initializing` or `pending` any more; `Deployment.Active` and `computeDeploymentPaused`
  still list them. Phase 2 decides whether `initializing` stays.
- `deployment status -monitor` has no end state for `pending`: the gate's `pending` needs one.
- The UI lost its deployment-action helpers with the rollout component; the approve and reject buttons
  need one again. `needsPromotion` in `ui/app/utils/deployments.js` is unused since phase 1.
- `Deployment.Cancel` was removed (unused).

## Decisions

Decided by the maintainer on 2026-12-04, as proposed after the review of the same day (1-8), and after
the review of the releases and the deployer (9-12), and of the remaining questions (13-16).

1. **Who may open or reject a gate:** `submit-job` in the job's namespace, as for promote and fail. A
   separate capability (`approve-deployment`) can come later if the one who submits must not be the one
   who approves.
2. **After a rejection:** the job returns to the previous version. (Rejected alternative: only the
   deployment fails and `auto_revert` decides, which leaves the rejected version current.)
3. **A lost or failed allocation while the gate is closed:** replaced with the previous version, as a
   paused deployment handles it today (scheduler fix `8e0801364`, 2026-11-21: a paused deployment
   replaces its lost allocation, and the failed one once). To be checked against that code when built.
4. **Scaling while the gate is closed:** refused, as during any active deployment; including the
   autoscaler, which holds the group (section 6.4).
5. **Gate timeout:** none.
6. **`norca job revert`:** not gated, because the command is itself the operator's decision; the version
   mark makes this work (section 6.5).
7. **`norca job run` and `rigger install --wait` on a gated job:** return once the deployment is
   `pending`, and say that it waits for approval.
8. **The `multiregion` block in the parser:** removed now. There is no released version, so no transition
   message is kept (section 6.10).
9. **Restores are not gated:** `rigger release rollback`, the atomic restore of a failed release
   operation and the deployer's heal, like `job revert`. They are recognised by the spec equalling a stable
   version, not by a request flag (section 6.5).
10. **A release with a gated job (variant a):** the release operation ends at the gate (`Deployed`,
    `Ready` `Unknown` / `AwaitingApproval`); a gated job and a post hook in one pack are refused; a
    rejection shows as drift and the operator decides. (Rejected variant b: the release manager continues
    the operation in the background after the approval, runs the post hooks and restores an atomic release
    after a rejection. It needs a stored identity for the later hook runs, a new release phase carried
    across leader changes, and rules for an upgrade that arrives while a release waits. It can come later
    and lift the post-hook rule.)
11. **The deployer's GitOps controller:** a new binding phase `AwaitingApproval`; `InSync` after the
    deployment succeeds; `OutOfSync` without a retry after a rejection.
12. **Scaling is not gated:** only a submitted version is; the versions of `Job.Scale` never are. Gate
    decisions emit events (section 6.9).
13. **Turning the gate off is gated:** a version is gated when the submitted job or the current version
    has the gate (section 4).
14. **An operator's hold, not four eyes:** `submit-job` stays (decision 1), so the submitter may approve;
    the documentation says so. (Rejected for now: a capability `approve-deployment` and a check that the
    approver is not the submitter.)
15. **Order:** phase 1 now, phase 2 right after it, merged separately (section 9).
16. **Phase 1 merge:** review, CI, the lab case `multiregion` and the maintainer's merge OK; no separate
    audit, since phase 1 only removes code (section 9).

Calls of the plan's author, not objected to: a version that creates no deployment becomes current without
a gate (section 6.1); a required gate is an admission policy, shown in the documentation (section 4).
