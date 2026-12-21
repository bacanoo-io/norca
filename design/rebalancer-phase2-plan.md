<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Drain-based rebalancer, phase 2 (the operator surface): implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** operators can see what the rebalancer does and why (a status RPC, HTTP endpoint, API, CLI, `node status -verbose`, three UI places), and can empty one node by hand with the rebalancer's checks and drain life cycle (`norca operator rebalancer move`), also with the automatic loop off; plus the phase 1 follow-ups: a live configuration in the status, protection that cancels a running rebalance drain, a cooldown that survives a takeover, skip events deduplicated on a stable key, and the known-limits text that covers every rebalancer write.

**Architecture:** the controller in `norca/norca/rebalancer` gains three things. A reason *kind* on every skip and refusal gives events a stable deduplication key. `Rebalancer.Move` reuses the view builder and the planner's simulation for one node, under the pass mutex, and starts the same kind of drain through the same applier. A *supervising* mode keeps the loop running while `enabled = false` only as long as drains of the rebalancer exist (from moves, or left by turning the loop off), and supervises and restores them without planning. `Rebalancer.Report` turns the last pass and the live configuration into a stable wire type in `structs`. The server adds `Operator.RebalancerStatus` and `Operator.RebalancerMove`, the agent the routes `/v1/operator/rebalancer` and `/v1/operator/rebalancer/move`, `api` and the CLI their wrappers. The UI reads the same endpoint and the node's `LastDrain`.

**Tech Stack:** Go 1.27, go-msgpack codec (codecgen v1.1.5 through `norca/scripts/codecgen.sh`), go-memdb snapshots; Ember Octane with ember-data-model-fragments, Mirage, QUnit; Hugo for the docs; labctl and `run-tests.ps1` for the lab.

**Spec:** `E:\orchestrate\norca\design\rebalancer.md`: sections 2.0 (manual moves), 2.2-2.4, 4 (R1-R13), 5.2 (UI rows), the line about `node status` in section 4 ("Node status"), and "Phase 2: operator surface" in section 8. The phase 1 plan `rebalancer-phase1-plan.md` is the model and the record of the phase 1 decisions; its Decisions 1-13 stay in force. Where this plan changes the spec, its Decisions say so, and Task 12 writes them into the spec.

**Grounding:** every path and line below is of norca `2cc276d95` (worktree `E:\orchestrate\wt\rebal2\norca`, branch `feat/rebalancer-phase2`), norca-doc `9ac5ad6`, norca-lab `a03e6f0` and norca-deployer `c4e44fc` (origin/main of each). The local `main` checkouts of norca-doc and norca-lab are behind origin/main; read through the worktrees.

## Global Constraints

- **Worktrees and branch.** Work in `E:\orchestrate\wt\rebal2\norca` (exists, branch `feat/rebalancer-phase2` at `2cc276d95`). Create `E:\orchestrate\wt\rebal2\norca-doc` and `E:\orchestrate\wt\rebal2\norca-lab` from origin/main on branches `feat/rebalancer-phase2`. The deployer doc edit of Task 10 is made in `E:\orchestrate\wt\rebal2\norca-deployer` (exists, branch `feat/rebalancer-phase2` from main `c4e44fc`). Never push and never merge: the controller pushes after review, and only on the user's word.
- **Design folder.** `E:\orchestrate\norca\design\*.md` (the spec, `ui-design-review.md`) is edited in the main checkout and never committed: the user commits it (Task 12).
- **Commits.** `git commit -s` with the trailer `Source-Rule: independent-development` (new feature) or `Source-Rule: independent-fix` (fixes), then `Co-Authored-By: <your own model> <noreply@anthropic.com>`. Fix commits name the failing check, the cause, why the fix works, and carry a "Manually reviewed:" line. Stage files by name, never `git add -A`. Never skip hooks.
- **Source.** Norca's own tree, Go docs and third-party library docs only. External libraries are never patched.
- **Tests.** Go tests run in the Linux test container through `$TEMP/dt.sh`, from Git Bash: `DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/rebal2/norca go test -race ./norca/rebalancer/`. Paths are relative to the module root `norca/`. `DT_BUILD=0` skips the agent build; leave it out only where a test needs the binary. A run stays within 5 minutes. TLS tests run only in the container.
- **CPU budget.** At most 24 vCPU for lab VMs plus test containers together. The case `rebalance` uses 6 VMs of 2 vCPU; beside it run containers with `DT_CPUS=8`.
- **Codecs.** A task that adds or changes types in `norca/norca/structs` regenerates `structs.generated.go` in the container:
  `DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/rebal2/norca bash -c 'export PATH=$PATH:$(go env GOPATH)/bin; command -v codecgen >/dev/null || go install github.com/hashicorp/go-msgpack/codec/codecgen@v1.1.5; cd norca/structs && bash generate.sh'`,
  then runs `go test ./norca/structs/ -run TestGeneratedCodec_CoversStructTypes` with and without `-tags codegen_generated`.
- **Events.** Every state change publishes an event, tested with a subscription (`broker.Subscribe` on `structs.TopicRebalance`, and `TopicNode` for the drain itself).
- **Lint.** golangci-lint v2.15.0 on the touched modules before the controller pushes; the UI files through `npx eslint` and `npx ember-template-lint` in the `norca-uitest:chromium` container.
- **UI.** A UI commit carries the regenerated `norca/command/agent/bindata_assetfs.go` (tracked in the norca repo; the brief's "norca-test" copy is this file): `E:\orchestrate\norca-lab\build.ps1 UiProd -NorcaDir E:\orchestrate\wt\rebal2\norca`. UI tests: `build.ps1 UiTest -NorcaDir E:\orchestrate\wt\rebal2\norca`, then from Git Bash
  `MSYS_NO_PATHCONV=1 docker run --rm -e CI=1 -v norca-ui-src:/work -v "E:/orchestrate/wt/rebal2/norca/norca/ui/dist-test-linux:/work/dist-test-linux:ro" -v "E:/orchestrate/wt/rebal2/norca/norca/ui/testem.js:/work/testem.js:ro" -w /work norca-uitest:chromium bash -c 'npx ember test --path dist-test-linux --filter "<module>"'`.
  When the feature is done, `design/ui-design-review.md` is updated (Task 12).
- **The UI is region-local.** It reads the rebalancer of the region the agent serves, with no `region` parameter and no fan-out under the "All regions" scope, and adds no multi-region view.
- **Text rules.** Code, commits and docs in English. Docs never say "clean room", never mention Nomad or HashiCorp, contain no wording about moving from another orchestrator and no API-compatibility claim, and never link to `norca/design`.
- **Go work** loads cc-skills-golang (golang-how-to first) in every worker.
- **CHANGELOG.** Entries under `## Unreleased` -> `FEATURES:` (new commands and endpoints) and `IMPROVEMENTS:` (the follow-ups) in `norca/CHANGELOG.md`.
- **Exact values.** Copy verbatim:
  - drain meta key `norca.rebalance.requested_by`; its value for a request without an identity (ACLs off): `anonymous`;
  - status modes `off`, `supervising`, `dry_run`, `active`;
  - routes `GET /v1/operator/rebalancer`, `PUT /v1/operator/rebalancer/move` (POST accepted too);
  - RPCs `Operator.RebalancerStatus` (operator read, answered by the leader), `Operator.RebalancerMove` (node write, forwarded to the leader, audited);
  - commands `norca operator rebalancer status [-json] [-verbose]`, `norca operator rebalancer move -node <id> [-scope datacenter|region] [-dry-run] [-json]`;
  - the cancel reason of a protected node: `node protected: norca.rebalance.protect = "true"`;
  - the accessor of a node's own drain: `node:<node ID>`.
- **Deployer.** No code change; doc text only: the plan block `rebalancer:` already writes every key, and manual moves need no setting. Task 10 updates the `enabled` and `node_cooldown` rows of `doc/configuration.md` and syncs them into norca-doc with `scripts/sync-deployer-docs.py` (Decision 15).
- **Not in phase 2.** The feasibility fit, `trigger = "blocked"`, reports of replacements that changed datacenter and `norca alloc move` are phase 3. The UI gets no move button (Decision 13).

## Review Focus

1. **A manual move with the loop off, and the leader changes before the drain completes.** Expected: the new leader finds the drain, supervises it, restores the node after completion, and then runs no goroutine. Tests: Task 4 `TestRebalancer_SupervisingProbe`; Task 5 `TestOperator_RebalancerMove_LeaderChange`.
2. **A move and a pass compete for the last drain slot** (`max_concurrent_drains = 1`, loop on). Expected: exactly one drain starts; the other side reports `max_concurrent_drains reached`. Test: Task 4 `TestMove_SerializedWithPass`.
3. **Protection set while a drain runs, when the drain is not the rebalancer's any more** (an operator took it over), or protection removed again before the next pass. Expected: only a running drain of the rebalancer whose node is protected at the pass is canceled; a foreign drain is never touched. Test: Task 2 `TestReconcile_ProtectCancelsOwnDrainOnly`.
4. **A consumer reads an empty status:** before the first pass (`LastPass` null), after a pass that failed (`Error` set, no fragmentation), or a pass with no plans, skips or drains. Expected: the JSON lists are `[]`, the CLI prints `No pass yet` or empty sections without a panic, and the UI card renders. Tests: Task 3 `TestReport_ShapeBeforeFirstPass`; Task 6 `TestOperatorRebalancerStatusCommand`; Task 9 `renders a status without a pass`.
5. **Skip reasons whose numbers change at every pass** (utilization 0.45 -> 0.47, fragmentation 0.31 -> 0.33 below the threshold, a new cooldown end). Expected: no new `RebalanceSkipped` while the kind stays the same; the status holds the newest text. Test: Task 1 `TestReconcile_SkipEventsStableKey`.

---

### Task 1: Reason kinds and the stable skip key (M10)

**Files:**
- Create: `norca/norca/rebalancer/reasons.go`: `type SkipKind string` and every kind constant (Interfaces).
- Modify: `norca/norca/rebalancer/model.go`: `Node` gains `NotCandidateKind SkipKind`.
- Modify: `norca/norca/rebalancer/planner.go`:
  - `Skip` (108) becomes `struct{ NodePool, Datacenter, NodeID, NodeName string; Kind SkipKind; Reason string }`;
  - `candidacy` (163-174) returns `(SkipKind, string)`;
  - `Evaluate` (182-264) is split into `Simulate` (the fit, the hints, Before/After) and `Evaluate` (Simulate plus the acceptance).
- Modify: `norca/norca/rebalancer/snapshot.go`: `unitSkip` (306-333) and `notCandidate` (414-457) return a kind with the text; `build` (141-204) sets `Node.NotCandidateKind` and `Skip.Kind`.
- Modify: `norca/norca/rebalancer/rebalancer.go`:
  - the reason constants (28-37) gain their kinds;
  - `pass.skip` (859-866) also sets `NodeName` from the node;
  - `publishSkips` (388-403) keys on `skipKey`;
  - every `nodeSkip`/`Skip{...}` literal carries a kind;
  - `cancelReason` (568-583) returns `(SkipKind, string, error)`: `blocked_evaluation` or `drain_timeout` (Task 2 adds protection in front);
  - the cancel and skip events carry `ReasonKind`.
- Modify: `norca/norca/structs/rebalance_event.go`: `RebalanceEvent` gains `ReasonKind string` after `Reason`. Regenerate the codec.
- Test: `planner_test.go`, `snapshot_test.go`, `rebalancer_test.go` in `norca/norca/rebalancer`; `norca/norca/rebalancer_server_test.go` (`TestRebalancer_ReloadEnables`).

**Interfaces:**
- Produces, in `reasons.go`, `type SkipKind string` with these constants (the values are the wire values):
  - units: `KindNodePools = "node_pools"`, `KindMinPoolNodes = "min_pool_nodes"`, `KindSpread = "spread"`, `KindNodeGroup = "node_group"`, `KindUnitDraining = "unit_draining"`, `KindBelowThreshold = "below_threshold"`;
  - nodes: `KindProtected = "protected"`, `KindCooldown = "cooldown"`, `KindDeployment = "deployment"`, `KindSysbatch = "sysbatch"`, `KindPinned = "pinned"`, `KindNotOptedIn = "not_opted_in"`, `KindUtilization = "utilization"`, `KindNoAllocation = "no_allocation"`, `KindNoFit = "no_fit"`, `KindLowImprovement = "low_improvement"`, `KindWouldGrow = "would_grow"`, `KindNotInUnit = "not_in_unit"`;
  - the controller: `KindMaxConcurrentDrains = "max_concurrent_drains"`, `KindRestoreOperator = "restore_operator"`, `KindRestoreNoCompletion = "restore_no_completion"`, `KindRestoreChanged = "restore_changed"`, `KindDryRunRestore = "dry_run_restore"`, `KindDryRunCancel = "dry_run_cancel"`, `KindStartChanged = "start_changed"`, `KindCancelChanged = "cancel_changed"`;
  - cancels (on `RebalanceCanceled`): `KindBlockedEvaluation = "blocked_evaluation"`, `KindDrainTimeout = "drain_timeout"`, and `KindProtected` (Task 2);
  - moves (Task 4): `KindNodeNotReady = "node_not_ready"`, `KindNodeDraining = "node_draining"`, `KindNodeIneligible = "node_ineligible"`, `KindDryRunConfig = "dry_run_config"`.
- Produces: `type Refusal struct{ Kind SkipKind; Reason string }` with `func (r Refusal) Refused() bool` (`r.Kind != ""`).
- Produces: `func (p *Planner) Simulate(u *Unit, candidate *Node) (*Plan, Refusal)`. It does the unit check, the fit and the expected state. It refuses with `KindNotInUnit`, `KindNoAllocation` or `KindNoFit`; it never refuses on the acceptance.
- Produces: `func (p *Planner) Evaluate(u *Unit, candidate *Node) (*Plan, Refusal)`: `Simulate`, then the acceptance of phase 1 (`KindWouldGrow`, then `KindLowImprovement`), returning the plan with a refusal of the acceptance as today.
- Changes: the texts of every reason stay exactly as in phase 1. The kind is a new field beside them, never parsed from them.
- Changes: `publishSkips` keys on `type skipKey struct{ NodePool, Datacenter, NodeID string; Kind SkipKind }`. A skip is published when its key was not in the previous pass of the same epoch. The event carries the text of the current pass.

- [ ] **Step 1: Write the failing tests.**
  - `TestPlan_SkipKinds` (planner): each planner skip of phase 1's planner tests carries its kind:
    - `fragmentation 0.400 below threshold 0.500` -> `below_threshold`;
    - `not a candidate: protected` -> `protected`;
    - `utilization ... above` -> `utilization`;
    - `no allocation to move` -> `no_allocation`;
    - `allocation <id> fits no other node` -> `no_fit`;
    - `expected improvement ...` -> `low_improvement`;
    - `fragmentation would grow` -> `would_grow`.
  - `TestSimulate_NoAcceptance`: the unit of `TestPlan_ImprovementGrows` (refused by `Evaluate` with `would_grow`) gives a plan and no refusal from `Simulate`, with the same `Before`/`After`.
  - Update `TestEvaluate_RefusesANodeOutsideTheUnit` and the other `Evaluate` callers to the `Refusal` type. The outside-the-unit refusal has kind `not_in_unit`.
  - `TestBuildView_SkipKinds` (snapshot): each unit skip and NotCandidate reason of `TestBuildView_UnitSkips`, `TestBuildView_Pins`, `TestBuildView_Cooldown`, `TestBuildView_ProtectedAndDeployment` and `TestBuildView_SysbatchAndSystem` carries its kind (`node_pools`, `min_pool_nodes`, `spread`, `node_group`, `unit_draining`, `protected`, `cooldown`, `deployment`, `sysbatch`, `pinned`, `not_opted_in`).
  - `TestReconcile_SkipEventsStableKey` (Review Focus 5). Three passes over a unit with an injected `Now`:
    - pass 1: a node at utilization 0.45 gives one `RebalanceSkipped` with `ReasonKind == "utilization"`;
    - pass 2: its allocation grows to utilization 0.47 and the unit's F moves; no new event, and `Status().Skips` holds the 0.47 text;
    - pass 3: the node becomes protected, which gives exactly one new event, `ReasonKind == "protected"`.
    A below-threshold unit whose F goes 0.31 -> 0.33 publishes once.
  - `TestReconcile_SkipsCarryNodeName`: a node skip in `Status().Skips` and in its event has the node's name.
  - `TestReconcile_CancelKinds`: a blocked-evaluation cancel and a timeout cancel publish `RebalanceCanceled` with `ReasonKind` `blocked_evaluation` and `drain_timeout`.
  - Keep `TestReconcile_SkipEventsOnChange` and `TestRebalancer_SetConfigResetsSkips` green. Their meaning stays; the only allowed change is mechanical: add `Kind`/`NodeName` to the compared `Skip` values (or compare through a helper that sets them). The same holds for the other `Skip{...}` literal asserts of the package (about 20).
  - Update `TestRebalancer_ReloadEnables` (`rebalancer_server_test.go`): its second `RebalanceSkipped` ("2 schedulable nodes") has the kind of the first (`min_pool_nodes`) and is no longer published. Make the second skip a change of kind (for example the unit reaching `min_pool_nodes` and skipping on another kind) and assert its `ReasonKind`.
- [ ] **Step 2: Run them and see them fail** (no `Kind`, no `Simulate`, the old key republishes).
- [ ] **Step 3: Implement** the files listed under Files. Map the two restore reasons of `structs.Node.RebalanceRestoreBlock` to `restore_operator` and `restore_no_completion` by comparing with the structs constants.
- [ ] **Step 4: Regenerate the codec** and run the guard, both ways.
- [ ] **Step 5: Run** `go test -race -count=2 ./norca/rebalancer/`, `go test ./norca/structs/ -run "Rebalance|GeneratedCodec"` and `go test -race ./norca/ -run Rebalancer`. They pass.
- [ ] **Step 6: Commit:** "norca/rebalancer: give every skip a kind, and publish a skip again only when its kind changes".

### Task 2: Protection cancels a running rebalance drain; a cooldown after a drain of the rebalancer or an operator (M4)

How the client's shutdown drain looks today (`client/drain.go:61-77`):
- The client sends `Node.UpdateDrain` with `AuthToken` = its node secret and the meta `norca_self_drain = <record ID>`.
- With ACLs on, `Authenticate` resolves the secret to `ClientID` (`acl.go:86-95`), so `drainUpdatedBy` gives `UpdatedBy` = the node ID (`node_endpoint.go:1016-1029`).
- With ACLs off, `ResolveSecretToken` returns no token and no error, so the identity has no `ClientID`: `UpdatedBy` and `LastDrain.AccessorID` are `""`, the same as an anonymous operator drain.
- An operator can set the meta `norca_self_drain` too.

So no field tells the two apart in every cluster, and this task adds the marker (Decision 9).

**Files:**
- Modify: `norca/norca/structs/rebalance.go`:
  - `const SelfDrainAccessorPrefix = "node:"`;
  - `func SelfDrainAccessor(nodeID string) string`, which returns `"node:" + nodeID`;
  - `func (n *Node) LastDrainIsSelf() bool`, true when `n.LastDrain != nil && n.LastDrain.AccessorID == SelfDrainAccessor(n.ID)`.
  No field changes, so no codec run.
- Modify: `norca/norca/node_endpoint.go:954-962`. Before `args.AuthToken = ""`, the order is:
  1. the rebalancer's secret gives `rebalancer`, as today;
  2. else a request whose `AuthToken` equals the target node's `SecretID` (from the snapshot; `node.SecretID != ""`, `constantTimeEqual`) gives `UpdatedBy = structs.SelfDrainAccessor(node.ID)`, whatever the ACL setting;
  3. else `drainUpdatedBy(...)`.
  `drainUpdatedBy` never returns a value with the prefix `node:`: it maps such a value to `""`, as it does for `rebalancer`. A caller cannot set `UpdatedBy`; the endpoint overwrites it. Update the doc comments of `drainUpdatedBy` ("the ID of a client node draining itself") and of `structs.IsReservedAccessorID` (`structs/rebalance.go:137-140`, "a node that drains itself marks the drain with its ID"): the mark is `node:<ID>` now. The registration guard (`node_endpoint.go:139`) stays.
- Modify: `norca/norca/state/state_store.go:1319-1330` (the takeover block). The takeover rule covers a self drain too. An update that is neither a start nor a completion, by another updater than the existing built-in mark, replaces `LastDrain.AccessorID` with its own accessor, also `""`. The built-in marks are `rebalancer` and `node:<this node's ID>`. The `norca.rebalance.*` meta is stripped only when the old mark is `rebalancer`.
- Modify: `norca/norca/rebalancer/rebalancer.go`:
  - `cancelReason` (568-583; Task 1 gave it the kind) checks protection first;
  - `cooldownEnd` (423-428) uses the rule under Interfaces;
  - `cooldowns` (838-853) fills the new `Cooldown` fields;
  - `Cooldown` (131-134) gains fields (Interfaces).
- Modify: `norca/norca/rebalancer/snapshot.go:461-464` (`cooldownUntil`): the same rule, through `cooldownEnd`.
- Test: `rebalancer_test.go` and `snapshot_test.go` (in `norca/norca/rebalancer`), `norca/norca/node_endpoint_test.go`, `norca/norca/rebalancer_server_test.go` (`TestRebalancer_MarkCannotBeForged`), `norca/norca/state/state_store_test.go`, `norca/norca/structs/rebalance_test.go`. `norca/client/drain_test.go` asserts no accessor and is not changed.

**Interfaces:**
- Changes, supervision, in this order (Decision 10):
  1. the node's meta has `norca.rebalance.protect = "true"`: kind `protected`, reason `node protected: norca.rebalance.protect = "true"`;
  2. the blocked evaluation (`blocked_evaluation`);
  3. the timeout (`drain_timeout`).
  In dry run the skip is `not canceled in dry_run: <reason>` with kind `dry_run_cancel`, as for the others.
- Changes, the cooldown (Decision 9): `cooldownEnd(n, cooldown)` returns `n.LastDrain.StartedAt + cooldown` and true when `n.LastDrain != nil && !n.LastDrainIsSelf()`.
  - It counts a drain of the rebalancer, of an operator, of the node scaler or of a workload identity.
  - It counts a rebalance drain that an operator took over: the start time is kept, and the mark becomes the operator's.
  - It does not count the client's own shutdown drain.
  - The text stays `in cooldown until <RFC3339>`.
- Produces: `Cooldown struct{ NodeID, NodeName string; Until time.Time; DrainBy string; BackedOff bool; CancelReason string }`.
  - `Cooldowns` lists every node whose counted drain started less than `node_cooldown` ago, also while that drain still runs (an operator's drain included); a drain the pass started has `DrainBy "rebalancer"`.
  - `DrainBy` is `LastDrain.AccessorID`.
  - `BackedOff` is true when the last drain is the rebalancer's (`RebalanceOwnsLastDrain`), its status is `canceled`, and its meta has `norca.rebalance.cancel_reason`.
  - `CancelReason` is that meta value.

- [ ] **Step 1: Write the failing tests.**
  - `TestReconcile_ProtectCancelsOwnDrain`: a drain started by a pass, then `norca.rebalance.protect = "true"` written into the node meta in the store. The next pass:
    - calls `CancelDrain` with `norca.rebalance.cancel_reason = "node protected: norca.rebalance.protect = \"true\""` and the start keys kept;
    - publishes `RebalanceCanceled` with `ReasonKind == "protected"`;
    - counts `drains_canceled`.
  - `TestReconcile_ProtectCancelsOwnDrainOnly` (Review Focus 3):
    - a drain with `AccessorID "ops"` and rebalance meta on a protected node: no cancel;
    - an own drain whose protection is removed before the pass: no cancel;
    - with both a blocked evaluation and protection, the reason is the protection's.
  - `TestReconcile_ProtectDryRun`: in dry run the skip `not canceled in dry_run: node protected: ...` with kind `dry_run_cancel`, and no applier call.
  - `TestBuildView_Cooldown` (update; it asserted "operator: no cooldown"). These are `in cooldown until <start+6h>`, kind `cooldown`:
    - an operator drain, `LastDrain{AccessorID: "operator", StartedAt: now-1h}`;
    - a rebalance drain taken over by an operator (accessor `"ops"`, meta stripped, the rebalancer's `StartedAt`);
    - the same takeover with ACLs off (accessor `""`);
    - an operator drain with `AccessorID ""` (ACLs off);
    - a `LastDrain` with `AccessorID: "node:<another node's ID>"`, because it is not this node's mark.
    These have no cooldown:
    - the client's shutdown drain, `AccessorID: "node:<node ID>"`, started 1h ago;
    - a `LastDrain` that started 7h ago;
    - a node without `LastDrain`.
  - `TestNode_LastDrainIsSelf` (structs): true only for `"node:" + n.ID`; false for the bare node ID, `""`, `rebalancer`, another node's mark, and a nil `LastDrain`.
  - `TestClientEndpoint_UpdateDrain_SelfDrainMark` (node_endpoint), with ACLs on (`TestACLServer`) and off (`TestServer`):
    - a drain request with `AuthToken` = the node's secret, as `client/drain.go` sends it, gives `LastDrain.AccessorID == "node:<id>"`;
    - the same secret on a drain of **another** node does not give the mark: refused with ACLs on, and `""` with ACLs off;
    - an operator's request (a management token, or no token with ACLs off) with meta `norca_self_drain` gives the operator's accessor or `""`, never the mark.
    Update the existing assertions that expected the bare node ID for a node's own drain.
  - `TestStateStore_UpdateNodeDrain_SelfDrainTakeover` (state): a self drain updated by `"ops"`, and by `""`, carries that accessor afterwards. Its completion keeps `node:<id>`. Its meta is not stripped.
  - `TestReconcile_ShutdownDrainNoCooldown`: a node whose last drain is its own shutdown drain, started 10 minutes ago, eligible again, is planned and drained in the next pass.
  - `TestReconcile_CooldownsInStatus`:
    - after a timeout cancel, `Status().Cooldowns` has the node with `DrainBy "rebalancer"`, `BackedOff true` and `CancelReason "drain_timeout 1h0m0s exceeded"`;
    - after an operator drain, `DrainBy "ops"` and `BackedOff false`;
    - a node in cooldown carries its name.
  - Update `TestReconcile_IgnoresForeignDrains` (`rebalancer_test.go:819`): the running `ops` drain of n-1 is now in `Status().Cooldowns` with `DrainBy "ops"`, not an empty list. Update the two-field `Cooldown` literal of `TestReconcile_StartsDrain` (:437) to the new fields (`NodeName "n-1"`, `DrainBy "rebalancer"`).
  - Extend `TestRebalancer_MarkCannotBeForged` (`rebalancer_server_test.go`): `drainUpdatedBy` gives `""` for an ACL token whose accessor is `node:x`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the changes. Doc comments:
  - `cooldownEnd`: the rule;
  - `SelfDrainAccessor`: the endpoint sets it from the node's secret, ACLs or not, and no caller can set it.
- [ ] **Step 4: Run** these. They pass:
  - `go test -race -count=2 ./norca/rebalancer/`;
  - `go test ./norca/structs/ -run "LastDrainIsSelf|Rebalance"`;
  - `go test -race ./norca/ -run "UpdateDrain|Rebalancer"`;
  - `go test ./norca/state/ -run "NodeDrain"`;
  - `go test ./client/ -run "Drain"`.
- [ ] **Step 5: Commit:** "norca: mark a node's own drain, cancel the drain of a node protected while it drains, and keep a cooldown after a drain of the rebalancer or an operator".

### Task 3: The wire status and the report, with the live configuration

**Files:**
- Create: `norca/norca/structs/rebalancer_status.go`, with the types under Interfaces. Regenerate the codec.
- Create: `norca/norca/rebalancer/report.go`, with `Report` and the conversions to the wire types.
- Modify: `norca/norca/rebalancer/rebalancer.go`: `Status` (80-115) gains `Supervising bool` (set by Task 4; false until then).
- Test: `norca/norca/rebalancer/report_test.go`, `norca/norca/structs/rebalancer_status_test.go`.

**Interfaces:**
- Produces, in structs:
  - `const RebalancerModeOff = "off"`, `RebalancerModeSupervising = "supervising"`, `RebalancerModeDryRun = "dry_run"`, `RebalancerModeActive = "active"`.
  - `type RebalancerStatusRequest struct{ QueryOptions }`.
  - `type RebalancerStatusResponse struct{ Status *RebalancerStatus; QueryMeta }`.
  - `type RebalancerStatus struct { Server, Mode string; Running bool; Config RebalancerSettings; LastPass *RebalancerPass }`. `Server` is the name of the answering server (the leader). `Config` is the **live** configuration (the follow-up "status reflects the live config").
  - `type RebalancerSettings struct { Enabled, DryRun bool; Interval time.Duration; MaxConcurrentDrains int; DrainTimeout time.Duration; FragmentationThreshold, MinImprovement, MaxCandidateUtilization, MaxTargetUtilization float64; NodeCooldown time.Duration; NodePools []string; MinPoolNodes int; CancelOnBlockedEvals bool; AfterDrain, Scope string }`.
  - `type RebalancerPass struct { Time time.Time; Duration time.Duration; Error string; Supervising, DryRun bool; Scope string; Fragmentation []*RebalancerFragmentation; Plans []*RebalancerPlan; Skips []*RebalancerSkip; SkipsDropped int; Drains []*RebalancerDrain; Cooldowns []*RebalancerCooldown }`. `DryRun`, `Supervising` and `Scope` are those of that pass.
  - `type RebalancerFragmentation struct { NodePool, Datacenter string; CPU, Memory, Max float64 }`.
  - `type RebalancerFrag struct{ CPU, Memory, Max float64 }`.
  - `type RebalancerPlan struct { NodeID, NodeName, NodePool, Datacenter, Scope string; Before, After RebalancerFrag; Improvement, Utilization float64; Moves []*RebalancerPlannedMove }`.
  - `type RebalancerPlannedMove struct{ AllocID, TargetNodeID, HintDatacenter string }`.
  - `type RebalancerSkip struct{ NodePool, Datacenter, NodeID, NodeName, Kind, Reason string }`.
  - `type RebalancerDrain struct { NodeID, NodeName string; StartedAt time.Time; RequestedBy string; Meta map[string]string }`. `RequestedBy` is the meta `norca.rebalance.requested_by`, `""` for a drain of the loop.
  - `type RebalancerCooldown struct{ NodeID, NodeName string; Until time.Time; DrainBy string; BackedOff bool; CancelReason string }`.
  - `const DrainMetaRebalanceRequestedBy = "norca.rebalance.requested_by"` and `const RebalanceRequesterAnonymous = "anonymous"`, in `structs/rebalance.go` beside the other drain meta keys.
- Produces: `func (r *Rebalancer) Report(server string) *structs.RebalancerStatus`. It reads the live `r.cfg`, `r.status` (the last pass, nil before the first) and whether the loop runs, under `r.l`:
  - `Mode`: `off` when `!Enabled` and not running, `supervising` when `!Enabled` and running, `dry_run` when `Enabled && DryRun`, `active` otherwise;
  - a status that holds only a loop error (`setError` before any pass: zero `LastPass` time) gives a `LastPass` with `Error` set and a zero `Time`; the CLI and the UI show `No pass yet` for a zero `Time`, and the error;
  - every slice of `Config` and `LastPass` is non-nil (`[]` in JSON), and every map of a drain is non-nil;
  - plans, skips, drains and cooldowns keep the order of the pass;
  - `HintDatacenter` comes from `Plan.Hints`;
  - the result is a deep copy.

- [ ] **Step 1: Write the failing tests.**
  - `TestReport_LiveConfig` (the rebalancer never gets `SetLeader(true)`, so no loop runs): a pass with `Enabled true, DryRun true`, then `SetConfig(Enabled false)`. `Report` gives `Config.Enabled == false`, `Mode == "off"`, and `LastPass.DryRun == true` (of the pass).
  - `TestReport_Modes`: table over `(Enabled, DryRun, running)`, with the four modes.
  - `TestReport_ShapeBeforeFirstPass` (Review Focus 4): before any pass, `LastPass == nil` and `Config.NodePools` is non-nil. After a pass that failed at `BuildView` (a `StateReader` whose `Nodes` errors), `LastPass.Error` is set and its five slices are non-nil and empty. `json.Marshal` of the result contains `"Plans":[]` and no `null` but for `LastPass` before the first pass. A snapshot error of the loop before any pass (`TestRebalancer_SnapshotErrorInStatus`'s set-up) gives a `LastPass` with `Error` set, a zero `Time` and the five slices empty.
  - `TestReport_Conversion`: a pass with one plan (two moves, one hinted), skips, a drain with meta `norca.rebalance.requested_by = "acc-1"` and a cooldown round-trips into the wire types field by field (`RequestedBy == "acc-1"`, `HintDatacenter`, `Before.Max == plan.Before.Max()`).
  - `TestReport_IsCopy`: changing the returned report does not change the next one.
  - `TestRebalancerStatus_MsgpackRoundTrip` (structs): a filled `RebalancerStatusResponse` encodes and decodes with the codec handle of the RPC (`structs.MsgpackHandle`) to an equal value, empty slices included. Its times are UTC and carry no monotonic reading (`time.Unix(...).UTC()`).
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** `rebalancer_status.go` and `report.go`; regenerate the codec and run the guard.
- [ ] **Step 4: Run** `go test -race ./norca/rebalancer/ -run "Report|Reconcile"` and `go test ./norca/structs/ -run "RebalancerStatus|GeneratedCodec"`. They pass.
- [ ] **Step 5: Commit:** "norca/rebalancer: a status report with the live configuration, as a stable wire type".

### Task 4: The manual move and the supervising mode in the controller

**Files:**
- Create: `norca/norca/rebalancer/move.go`, with `MoveRequest`, `Move` and the refusal texts.
- Modify: `norca/norca/rebalancer/snapshot.go`:
  - `viewBuilder` gains `manual bool`, under which `notCandidate` skips the cooldown;
  - add `BuildNodeView` and `OwnWork`, sharing the grouping of `build` (141-204) by pool x datacenter (or pool with the region scope).
- Modify: `norca/norca/rebalancer/rebalancer.go`:
  - `Rebalancer` gains `pending bool` and `moves uint64` under `r.l`;
  - `reconcileLocked` (278-297) runs the loop when `leader && (cfg.Enabled || pending)`;
  - `SetLeader` (221-230): `true` sets `pending = true`, `false` clears it. After stopping the loop it locks and unlocks `r.pass`, a barrier that waits for a `Move` in flight;
  - `SetConfig` (235-249) sets `pending = true` when the new config is not enabled;
  - `run` (301-329) has the supervising branch below, and takes its snapshot only after it holds `r.pass`: `Reconcile` (352-384) is split into the lock and an unexported `reconcilePass(ctx, s)` that expects `r.pass` held, and the loop locks `r.pass`, calls `Deps.Snapshot()`, then `reconcilePass`. So a pass sees the drain of a move that ran just before it, and the reverse (R7);
  - `pass.run` (463-504) skips `planAndStart`, the unit skips of the view and the gauges when `!cfg.Enabled`, sets `Status.Supervising` and computes the remaining own work;
  - the doc of `Running` (259-265): with `enabled = false` the loop also runs while drains of the rebalancer exist, and for the probe after `SetLeader(true)` and a reload; it stops itself after the probe or a pass that leaves no own work.
- Modify: `norca/norca/structs/rebalancer_status.go` (the move types), `norca/norca/structs/rebalance_event.go` (`RebalanceEvent.RequestedBy`), and the regenerated `structs.generated.go`.
- Modify: `norca/norca/rebalancer/snapshot.go`: the texts `node <id> of the unit is draining` (`unitSkip`) and the `not a candidate: ` prefix (`candidacy` in `planner.go`) come from one helper or constant each, which `Move` reuses instead of copying them.
- Test: `norca/norca/rebalancer/move_test.go`, `rebalancer_test.go`, `snapshot_test.go`; `norca/norca/rebalancer_server_test.go` (`TestRebalancer_ReloadEnables`).

**Interfaces:**
- Consumes: Task 1's `Simulate`, `Refusal` and kinds; Task 3's wire types and `DrainMetaRebalanceRequestedBy`.
- Produces:
  - `type MoveRequest struct{ NodeID, Scope string; DryRun bool; RequestedBy string }`. `Scope` `""` means the configured scope; `RequestedBy` is filled by the server, `""` for a request without an identity. `Move` is the only place that maps `""` to `anonymous`: the meta, the result's `RequestedBy` and every event of the move carry the mapped value.
  - `func (r *Rebalancer) Move(ctx context.Context, req MoveRequest) (*structs.RebalancerMoveResult, error)`. It takes its state with `Deps.Snapshot()` after it holds `r.pass`, never from its caller (R7).
  - `var ErrNodeNotFound = errors.New("node not found")`, wrapped as `node <id> not found`.
  - The errors `not the leader` (when `!r.leader`) and `scope must be "datacenter" or "region", not "<v>"`.
  - `type NodeView struct{ Unit *Unit; Candidate *Node; Node *structs.Node; Draining int; UnitDraining string }`.
  - `func BuildNodeView(s StateReader, cfg *Config, now time.Time, nodeID string) (*NodeView, error)`. `Unit` and `Candidate` are nil when the node is not ready. `UnitDraining` is the ID of a draining node of the unit (the lowest ID), `""` for none. `NotCandidate` is computed for the candidate only, without the cooldown.
  - `func OwnWork(s StateReader, cfg *Config) (bool, error)`: reads only `Nodes`. True when a node drains under the rebalancer's drain, or, with `after_drain = "eligible"` and `dry_run = false`, when `RebalanceRestorePending()` holds and `RebalanceRestoreBlock() == ""`. Under `dry_run` a restore never happens, so a pending restore is no work, and the loop does not stay up for it.
- Produces, in structs (`rebalancer_status.go`, codec regenerated):
  - `type RebalancerMoveRequest struct{ NodeID, Scope string; DryRun bool; WriteRequest }`;
  - `type RebalancerMoveResponse struct{ Result *RebalancerMoveResult; WriteMeta }`;
  - `type RebalancerMoveResult struct{ NodeID, NodeName, Scope string; DryRun, Started bool; RequestedBy string; Plan *RebalancerPlan; RefusalKind, Refusal string }`.

`Move`, under `r.pass` (so it never overlaps a pass) and on the snapshot it takes there, in this order (Decision 2). The first refusal wins. A refusal returns a result with `RefusalKind`/`Refusal` and a nil error:
1. `!r.leader`: error `not the leader`. A bad `Scope`: the scope error. A missing node: the wrapped `ErrNodeNotFound`.
2. Not ready: `node_not_ready`, `node is <status>, not ready`. Draining: `node_draining`, `node is draining`. Ineligible: `node_ineligible`, `node is ineligible`.
3. `cfg.DryRun && !req.DryRun`: `dry_run_config`, `the rebalancer runs with dry_run = true, so it would neither supervise nor restore the drain: use -dry-run` (Decision 4).
4. `Candidate.NotCandidate`: its kind, and `not a candidate: <reason>` (protection, deployment, sysbatch, pins, opt-in; no cooldown).
5. `Draining >= MaxConcurrentDrains`: `max_concurrent_drains`, `max_concurrent_drains reached`. Then `UnitDraining != ""`: `unit_draining`, `node <id> of the unit is draining` (R7).
6. `Planner.Simulate`: its refusal. The threshold, `max_candidate_utilization` and `min_improvement` are not applied; the plan carries their numbers.
7. Dry run: the result with the plan, `Started false`.
8. Else `ctx.Err()` is checked, then `Applier.StartDrain(nodeID, meta)`. The meta is the pass's `startMeta(plan)` plus `norca.rebalance.requested_by` = the mapped `RequestedBy`. `ErrRebalanceDrainChanged` gives the refusal `start_changed`. Another error is returned. On success: `drains_started` + 1, `r.moves++` and `pending = true` under `r.l`, then `reconcileLocked(false)`, and the result with `Started true`.

**Events of a move** (Decision 6). Every event carries `RequestedBy` (a new `RebalanceEvent.RequestedBy string` field, codec regenerated; the mapped value) and `DryRun = req.DryRun`, and none is deduplicated. An error (`not the leader`, a bad scope, an unknown node) publishes no event: it is no decision, and the server's audit records it:
- a refusal publishes one `RebalanceSkipped` with `ReasonKind`;
- a dry run publishes one `RebalancePlanned`;
- a start publishes `RebalancePlanned` and then `RebalanceStarted`.

**The supervising loop** (Decision 3):
- The loop starts when `leader && (Enabled || pending)`. With `Enabled false` it first calls `Deps.Snapshot()` and `OwnWork` at once.
- After that probe, and after every pass with `Enabled false`, the loop stops itself when:
  - no own work is left, and
  - `r.moves` is unchanged since the pass began.
- To stop itself, under `r.l` and only when `r.doneCh` is still its own channel, it sets `pending = false`, cancels its context and clears `r.cancel`/`r.doneCh`; when the channel is another loop's, it changes none of the three and just returns. It does not wait on itself; its deferred `close(done)` runs.
- Each pass in this mode supervises and restores only: no plan, no start, no gauge, no unit skip. Its status has `Supervising: true`.

- [ ] **Step 1: Write the failing tests** (the harness of `rebalancer_test.go`: a real store, the recording applier, `Now` injected).
  - `newCtlHarness` sets `cfg.Enabled = true` (one line): the phase 1 tests call `Reconcile` directly with `DefaultConfig()`, and a pass with `Enabled false` now supervises only. A test of the loop off sets `Enabled false` itself.
  - `TestMove_Refusals`, a table with each refusal of the order above, each with its kind and exact text:
    - a not-ready node, a draining node and an ineligible node;
    - `dry_run_config`;
    - protected;
    - a pinned allocation;
    - a node with an allocation of a group without `rebalance = true`: `not_opted_in`, text naming the alloc, job and group;
    - `max_concurrent_drains reached` with an operator drain elsewhere;
    - `unit_draining`;
    - `no_fit` (a unit of two nodes, the target too full);
    - `no_allocation`.
    No row calls the applier. Each row publishes exactly one `RebalanceSkipped` with `RequestedBy "acc-1"`.
  - `TestMove_Errors`: an unknown node gives an error matching `node .* not found` (`errors.Is(err, ErrNodeNotFound)`), `Scope "zone"` the scope error, and a rebalancer that is not the leader `not the leader`.
  - `TestMove_IgnoresCooldownAndThreshold`. These start a drain:
    - a node whose `LastDrain` started 1h ago (cooldown 6h);
    - a unit with F below `fragmentation_threshold`;
    - a candidate at utilization 0.6 (`max_candidate_utilization 0.4`);
    - a candidate whose plan would not reach `min_improvement`.
  - `TestMove_DryRun`: no applier call; `Plan` has moves and hints; one `RebalancePlanned` with `DryRun true`.
  - `TestMove_Starts`, with `Enabled false`:
    - one `StartDrain` with the four pass keys plus `norca.rebalance.requested_by = "acc-1"`;
    - `RebalancePlanned` and `RebalanceStarted` with `RequestedBy "acc-1"`;
    - `Running()` true afterwards.
    With `RequestedBy ""` the meta value, the result's `RequestedBy` and the events' `RequestedBy` are `anonymous`.
  - `TestMove_ScopeRegion`: `Scope "region"` on a server with scope `datacenter` builds the pool-wide unit. A narrowed group's moves stay in the candidate's datacenter and carry `HintDatacenter`. The meta `norca.rebalance.scope` is `region`.
  - `TestMove_SerializedWithPass` (Review Focus 2):
    - `MaxConcurrentDrains 1`, loop on, an applier that blocks on its first call and writes the drain into the store;
    - a pass of the loop (not `c.pass()`, whose snapshot is taken before the lock) and a move of another node run at once, both orders;
    - exactly one `StartDrain`; the other side has `max_concurrent_drains reached`, as the pass skip or the move refusal, because it took its snapshot under `r.pass` after the first write.
  - `TestRebalancer_SupervisingRestoresAndStops`, with `Enabled false`:
    - a move starts; the drain is completed in the store like the drainer does;
    - within 2 intervals, `MarkEligible` and `RebalanceRestored`;
    - then `Running()` becomes false;
    - no `rebalancer.fragmentation` gauge was set (an `InmemSink`; not parallel);
    - `Status().Supervising` was true.
  - `TestRebalancer_SupervisingCancelsTimeout`: with `Enabled false`, a moved drain past `drain_timeout` is canceled with `drain_timeout ... exceeded`.
  - `TestRebalancer_SupervisingProbe` (Review Focus 1), with `Enabled false`:
    - `SetLeader(true)` on a state that already holds an own running drain (written in the store with accessor `rebalancer`) runs the loop, and later restores the node;
    - on a state without one, it takes exactly one snapshot and `Running()` becomes false;
    - a pending restore that `RebalanceRestoreBlock` refuses counts as no work.
  - `TestRebalancer_DisableKeepsSupervising`: `Enabled true` starts a drain; `SetConfig(Enabled false)` keeps the loop running in the supervising mode until the node is restored.
  - `TestRebalancer_MoveDuringSelfStop`: the probe finds no work while a move starts a drain in the same window (`r.moves` bumped). The loop does not stop.
  - `TestRebalancer_SetLeaderFalseWaitsForMove`: a move blocked in `StartDrain` keeps `SetLeader(false)` from returning until it ends.
  - `TestBuildNodeView`:
    - the unit of a node in `default/dc1` has the other ready nodes of `default/dc1` only, and with the region scope those of `default`;
    - `UnitDraining` names a draining node of the unit;
    - `Draining` counts the region;
    - a cooldown is not a `NotCandidate`.
  - `TestOwnWork`: the four cases of the definition, plus a pending restore under `dry_run = true`, which is no work.
  - `TestRebalancer_SupervisingDryRunStops`: `Enabled false, DryRun true` on a state with a completed own drain that waits for its restore: the probe finds no work and `Running()` becomes false.
  - Update `TestRebalancer_OffRunsNothing`: `Enabled false` without own drains makes one `Snapshot` call (the probe) in 3 intervals, and `Running()` becomes false. Every immediate `must.False(t, r.Running())` after `SetLeader(true)` or after `SetConfig` into `Enabled false` becomes a wait for the self-stop; the snapshot count after the stop allows the one probe. The asserts after `SetLeader(false)` stay immediate.
  - Update `TestRebalancer_ReloadEnables` (`rebalancer_server_test.go`, lines 928 and 977) the same way: wait for `Running()` false after leadership and after `reload(false)`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the files listed under Files; regenerate the codec for `RebalanceEvent.RequestedBy` and the move types; run the guard.
- [ ] **Step 4: Run** `go test -race -count=3 ./norca/rebalancer/` and `go test -race ./norca/ -run Rebalancer`. They pass.
- [ ] **Step 5: Commit:** "norca/rebalancer: move one node by hand, and supervise the rebalancer's drains with the loop off".

### Task 5: The server: `Operator.RebalancerStatus` and `Operator.RebalancerMove`

**Files:**
- Create: `norca/norca/operator_rebalancer_endpoint.go`, modelled on `Operator.ServerHealth` (`operator_endpoint.go:327-356`) and `Operator.AutopilotSetConfiguration` (278-324).
- Modify: `norca/norca/rebalancer_server.go`: `func rebalanceRequester(identity *structs.AuthenticatedIdentity) string`, which returns `drainIdentity(identity)` (`node_endpoint.go:1023`), `""` without an identity; `Move` maps `""` to `anonymous` (Task 4).
- Modify: `norca/norca/audit.go`: `auditOperations` gains `"Operator.RebalancerMove"` with the params `node_id`, `scope` and `dry_run` (`auditParams` of `*structs.RebalancerMoveRequest`), beside the node writes. `TestAuditOperations_endpoints` requires it.
- Test: `norca/norca/operator_rebalancer_endpoint_test.go`.

**Interfaces:**
- Consumes: Task 3's `Report` and status types; Task 4's `Move`, `MoveRequest`, `ErrNodeNotFound` and move types.
- Produces: `func (op *Operator) RebalancerStatus(args *structs.RebalancerStatusRequest, reply *structs.RebalancerStatusResponse) error`:
  - `args.AllowStale = false`, so `forward` sends it to the leader;
  - `Authenticate`, `forward`, `MeasureRPCRate("operator", read)`;
  - ACL `AllowOperatorRead`;
  - `reply.Status = op.srv.rebalancer.Report(op.srv.config.NodeName)`, and `setQueryMeta`. A nil rebalancer is the error `the rebalancer is not set up`.
- Produces: `func (op *Operator) RebalancerMove(args *structs.RebalancerMoveRequest, reply *structs.RebalancerMoveResponse) (retErr error)`:
  - `Authenticate`, `forward`, `defer op.srv.auditCall("Operator.RebalancerMove", args).done(&retErr)`, `MeasureRPCRate("operator", write)`;
  - ACL `AllowNodeWrite`;
  - an empty `NodeID` is a coded 400 `missing node ID`; a bad scope a coded 400 with the scope text;
  - it calls `op.srv.rebalancer.Move(ctx, MoveRequest{..., RequestedBy: rebalanceRequester(args.GetIdentity())})`, with `ctx` from `op.srv.shutdownCtx`; `Move` takes its own snapshot under the pass mutex (Task 4), so the endpoint takes none;
  - `ErrNodeNotFound` becomes a coded 404;
  - `reply.Index` is the latest index after a start.
- The drain itself is written by the rebalancer's applier, so the audit has two records: `Operator.RebalancerMove` (the requester) and `Node.UpdateDrain` (`rebalancer`).

- [ ] **Step 1: Write the failing tests** (the harness of `rebalancer_server_test.go`: `TestACLServer`, `withAuditSink`, `allocClientStateSimulator`, an opted-in job over 3 nodes).
  - `TestOperator_RebalancerStatus_ACL`. Refused (`Permission denied`): no token, a `node { policy = "read" }` token. Allowed: `operator { policy = "read" }`, and the management token.
  - `TestOperator_RebalancerStatus_Leader`: on a follower of a 3-server `TestServer` cluster the reply comes from the leader (`Status.Server` == the leader's name).
  - `TestOperator_RebalancerStatus_LiveConfig`:
    - a pass with `Enabled true` that starts no drain (a unit below the threshold), then `Reload` with `Enabled false`;
    - after waiting for `s.rebalancer.Running()` to become false (the probe of the reload), the reply has `Config.Enabled false`, `Mode "off"`, and `LastPass` of the earlier pass.
  - `TestOperator_RebalancerMove_ACL`: an `operator { policy = "write" }` token is refused; `node { policy = "write" }` passes.
  - `TestOperator_RebalancerMove_StartsOwnDrain`, with the loop off (`Enabled false`):
    - the node then has `LastDrain.AccessorID == "rebalancer"`, `Deadline == 0`, `IgnoreSystemJobs`, and meta `norca.rebalance.requested_by` = the token's accessor;
    - the audit sink holds `Operator.RebalancerMove` with the token's accessor and `node_id`, `scope`, `dry_run`, and `Node.UpdateDrain` with `rebalancer`;
    - a subscription to `Rebalance` receives `RebalancePlanned` and `RebalanceStarted` with that `RequestedBy`; one to `Node` receives `NodeDrain`;
    - the drained allocations get `MigrateDatacenter` from the drainer;
    - after completion (the simulator), the node is eligible within 2 intervals of 100ms (`RebalanceRestored`), and `s.rebalancer.Running()` becomes false.
  - `TestOperator_RebalancerMove_Refused`: a node with an allocation of a not-opted-in group gives `Result.RefusalKind == "not_opted_in"` and no drain. The subscription receives `RebalanceSkipped` with `RequestedBy`, and the audit holds the call.
  - `TestOperator_RebalancerMove_BadInput`: an empty `NodeID` gives 400, `Scope "zone"` 400, and an unknown node 404 (`structs.CodeFromRPCCodedErr`). None publishes a `Rebalance` event; the audit holds each call.
  - `TestOperator_RebalancerMove_ACLsOff` (`TestServer`): `LastDrain.AccessorID == "rebalancer"` and meta `norca.rebalance.requested_by = "anonymous"`.
  - `TestOperator_RebalancerMove_Forwarded`: sent to a follower, the drain is written on the leader with accessor `rebalancer`.
  - `TestOperator_RebalancerMove_LeaderChange` (Review Focus 1). A 3-server cluster with the loop off:
    - a move on the leader, the drain held open (one allocation with a `min_healthy_time` the simulator does not satisfy, as in `TestDrainer_*`);
    - shut down the leader;
    - the new leader's rebalancer runs (`Running()`). After the simulator completes the drain, the node is restored (`RebalanceRestored` on the new leader's broker).
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the endpoint file and `rebalanceRequester`.
- [ ] **Step 4: Run** `go test -race ./norca/ -run "Operator_Rebalancer|Rebalancer|TestAudit"`. It passes.
- [ ] **Step 5: Commit:** "norca: the RPCs of the rebalancer status and of a manual node move".

### Task 6: HTTP, API and the `operator rebalancer` commands

**Files:**
- Create: `norca/command/agent/operator_rebalancer_endpoint.go`, modelled on `operator_bus_endpoint.go`:
  - `OperatorRebalancerStatus` (`GET /v1/operator/rebalancer`, 405 otherwise, returns `reply.Status`);
  - `OperatorRebalancerMove` (`PUT`/`POST /v1/operator/rebalancer/move`, body `structs.RebalancerMoveRequest` decoded with `decodeBody`, `parseWriteRequest`, `setIndex`, returns `reply.Result`).
- Modify: `norca/command/agent/http.go:632`. Register both routes after `/v1/operator/bus`.
- Create: `norca/api/operator_rebalancer.go`:
  - the api mirrors of the wire types, with the same names and fields: `RebalancerStatus`, `RebalancerSettings`, `RebalancerPass`, `RebalancerFragmentation`, `RebalancerFrag`, `RebalancerPlan`, `RebalancerPlannedMove`, `RebalancerSkip`, `RebalancerDrain`, `RebalancerCooldown`, `RebalancerMoveRequest{NodeID, Scope string; DryRun bool}`, `RebalancerMoveResult`;
  - `func (op *Operator) RebalancerStatus(q *QueryOptions) (*RebalancerStatus, *QueryMeta, error)`;
  - `func (op *Operator) RebalancerMove(req *RebalancerMoveRequest, q *WriteOptions) (*RebalancerMoveResult, *WriteMeta, error)`.
- Create: `norca/command/operator_rebalancer.go` (the parent `operator rebalancer`, help only, like `operator_bus.go`), `operator_rebalancer_status.go`, `operator_rebalancer_move.go`.
- Modify: `norca/command/commands.go:870-879`. Register the three commands after `operator bus status`.
- Test: `norca/command/agent/operator_rebalancer_endpoint_test.go`, `norca/command/operator_rebalancer_status_test.go`, `norca/command/operator_rebalancer_move_test.go`.

**Interfaces:**
- `operator rebalancer status`:
  - flags `-json` and `-verbose`; help names the `operator:read` capability.
  - Text output, sections in this order, with `[bold]` headers rendered by `Colorize`:
    - `Rebalancer`: `Mode`, `Server`, `Scope`, `Interval`, `Max Concurrent Drains`, `Last Pass` (RFC3339 and the age, plus `took <d>`), `Last Error`. When `LastPass` is nil or its `Time` is zero (a loop error before any pass, Task 3), `Last Pass = No pass yet`, with `Last Error` when set;
    - `Fragmentation` (`Node Pool|Datacenter|CPU|Memory|F`, three decimals);
    - `Plans` (`Node|Pool|Datacenter|Fragmentation|Utilization|Allocations`, with `0.700 -> 0.565`);
    - `Rebalance Drains` (`Node|Started|Requested By|Reason`);
    - `Cooldowns` (`Node|Until|Last Drain By|Backed Off`);
    - `Skips` (`Pool|Datacenter|Node|Kind|Reason`).
  - Without `-verbose`, `Skips` shows the first 20 and the line `<n> more skips; -verbose shows all`. `SkipsDropped > 0` adds `<n> skips not kept by the server`.
  - An empty section prints `None`. Node columns print the name, or the ID when the name is empty.
- `operator rebalancer move`:
  - flags `-node` (required; prefix resolved with `lookupNodeID(client.Nodes(), id)`, `command/node.go:79`), `-scope` (`""`, `datacenter`, `region`, checked before the call), `-dry-run`, `-json`; help names `node:write` and the checks.
  - Exit codes (Decision 5): 0 for a start or a dry run, 2 for a refusal, 1 for an error.
  - Output on a start: `Started a rebalance drain of node <name> (<id>), scope <scope>: fragmentation <b> -> <a>, <n> allocations`, then a `Moves` table (`Allocation|Target Node|Held In`).
  - Output on a dry run: the same with `Dry run: would start` in place of `Started`.
  - Output on a refusal: `Refused to move node <name>: <reason>`, and the plan's numbers when a plan came back.
  - `-json` prints the result for all three and keeps the exit code.

- [ ] **Step 1: Write the failing tests.**
  - `TestHTTP_OperatorRebalancer` (`httpTest`):
    - `GET /v1/operator/rebalancer` returns a `*structs.RebalancerStatus` with `Mode "off"`;
    - `DELETE` gives 405;
    - `PUT /v1/operator/rebalancer/move` with `{"NodeID":"<unknown>"}` gives 404, and with `{}` 400;
    - `GET` on the move route gives 405.
  - `TestOperatorRebalancerStatusCommand` (`testServer` with `c.Server.Rebalancer` enabled, interval 50ms, and a client). Wait until `LastPass != nil` through the API. Then:
    - the text output has `Mode`, `active`, `Fragmentation`, `Skips`, and no `[bold]`;
    - `-json` decodes to `api.RebalancerStatus` with the same `Mode`;
    - with the rebalancer off and no pass, the output has `No pass yet` (Review Focus 4).
  - `TestOperatorRebalancerMoveCommand`:
    - the agent's own node without allocations: exit 2 and `Refused to move node`, `no allocation to move`;
    - `-json` decodes to `api.RebalancerMoveResult` with `RefusalKind "no_allocation"`, exit 2;
    - no `-node`: exit 1;
    - `-scope zone`: exit 1 with `scope must be "datacenter" or "region"`;
    - an unknown node prefix: exit 1.
  - `TestFormatRebalancerStatus`: a pure test of the formatter on a filled `api.RebalancerStatus`, with 25 skips (`5 more skips`), `SkipsDropped 3`, a drain with `RequestedBy`, and a backed-off cooldown (`Backed Off` `yes`).
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the files listed under Files.
- [ ] **Step 4: Run** `go test ./command/agent/ -run OperatorRebalancer` and `go test ./command/ -run "OperatorRebalancer|FormatRebalancer"` (the `command` tests need the agent; keep `DT_BUILD=0`, they run in process). They pass.
- [ ] **Step 5: Commit:** "command, api: norca operator rebalancer status and move".

### Task 7: `norca node status -verbose` shows the last drain

**Files:**
- Modify: `norca/command/node_status.go`. In `formatNode` (478-609), with `-verbose`, add a `Last Drain` section after the node events (`outputNodeStatusEvents`, 768). It comes from a new pure `func formatLastDrain(d *api.DrainMetadata) string`.
- Modify: the help text of `-verbose` (line 83).
- Test: `norca/command/node_status_test.go`.

**Interfaces:**
- `formatLastDrain` gives a `formatKV` block:
  - `Status|<status>`;
  - `Started|<RFC3339>`, `Updated|<RFC3339>`;
  - `Started By|<accessor>`, where `""` prints `-`;
  - when the meta has `norca.rebalance.requested_by`, also `Requested By|<value>`;
  - then each meta key in sorted order, `<key>|<value>`.
- A nil `LastDrain` prints `No drain yet`. Without `-verbose` nothing changes.

- [ ] **Step 1: Write the failing tests.**
  - `TestFormatLastDrain`:
    - a rebalancer drain with reason, fragmentation, scope and `requested_by` prints `Started By` = `rebalancer`, `Requested By` = `acc-1`, and the meta lines in key order;
    - an operator drain without meta prints `Started By` = its accessor;
    - `AccessorID ""` prints `-`.
  - `TestNodeStatusCommand_LastDrainVerbose` (`testServer` with a client):
    - drain the node through `client.Nodes().UpdateDrainOpts` with meta `{"note": "x"}`, then disable the drain;
    - `node status -verbose <id>` prints `Last Drain`, `canceled` and `note`;
    - without `-verbose` it prints no `Last Drain`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./command/ -run "NodeStatusCommand|FormatLastDrain"`. It passes.
- [ ] **Step 5: Commit:** "command: node status -verbose shows the last drain, who started it and its meta".

### Task 8: UI: the drain origin on the client page and the placement row

**Files:**
- Create: `norca/ui/app/models/drain-metadata.js`, a `Fragment` with:
  - `@attr('date') startedAt`, `@attr('date') updatedAt`, `@attr('string') status`, `@attr('string') accessorID` (the application serializer maps it to `AccessorID`, `serializers/application.js:68-70`), `@attr() meta`;
  - getters `isRebalance` (`accessorID === 'rebalancer' && meta['norca.rebalance'] === 'true'`), `reason`, `fragmentation`, `scope`, `cancelReason` and `requestedBy` (the `norca.rebalance.*` meta values, `null` when missing).
- Modify: `norca/ui/app/models/node.js:41`, adding `@fragment('drain-metadata') lastDrain;`.
- Create: `norca/ui/app/components/clients/drain-origin.{hbs,js}`, `<Clients::DrainOrigin @lastDrain=... @nodeId=...>` (`@nodeId` is the node's ID, `this.model.id` or `@client.id`):
  - for a rebalancer drain, the badge `rebalancer`, then the reason, the fragmentation, the scope, `requested by <who>` when set, and the cancel reason when set;
  - for the node's own shutdown drain (`accessorID === 'node:' + @nodeId`), `started by the node itself (shutdown drain)`;
  - for any other drain, `started by <accessor>`, or `started by an unknown caller` for `""`.
- Modify: `norca/ui/app/components/clients/drain-details.hbs`:
  - a `Started by` item with `<Clients::DrainOrigin>`;
  - for a rebalancer drain, the Force Drain confirmation message becomes `Forcing takes the drain over from the rebalancer and stops the remaining allocations regardless of their disruption budget. Force drain?`.
- Modify: `norca/ui/app/templates/clients/client/index.hbs:79-112`. Add a `Last drain` item to the client details when `lastDrain` is set and the node does not drain: status, age, and `<Clients::DrainOrigin>`.
- Modify: `norca/ui/app/components/jobs/placement.js:103-124` and `placement.hbs`. Each group gets `rebalance` (`tg.Migrate?.Rebalance === true`) and `rebalanceScope` (`tg.Migrate?.RebalanceScope || null`). The panel adds a `Rebalancing` item:
  - `allowed`, or `allowed (scope: datacenter)`, or `not allowed`;
  - with the help text `Whether the rebalancer may drain a node that runs this group (migrate.rebalance).`
- Modify: `norca/ui/mirage/factories/node.js`, adding `lastDrain: null` by default beside `drainStrategy: null` (118). The Mirage node serializer (`mirage/serializers/node.js`) capitalizes the key as it does for `drainStrategy`, so it needs no change.
- Test:
  - Create: `tests/unit/models/drain-metadata-test.js`;
  - Create: `tests/integration/components/clients/drain-origin-test.js`;
  - Create: `tests/integration/components/clients/drain-details-test.js` (the `clients` folder is new);
  - Create: `tests/integration/components/jobs/placement-test.js` (only `placement-failures-test.js` exists);
  - Modify: `tests/acceptance/client-detail-test.js` (new test).

- [ ] **Step 1: Write the failing tests.**
  - Unit `drain metadata`: `isRebalance` is true only with both the accessor and the meta mark, and the getters read the meta keys.
  - Integration `Clients::DrainOrigin`:
    - a rebalancer drain shows `[data-test-drain-origin-rebalancer]`, the reason text, `requested by acc-1`, and the cancel reason when set;
    - an operator drain shows `started by ops-acc`;
    - `node:<@nodeId>` shows `started by the node itself (shutdown drain)`, and `node:<another ID>` shows `started by node:<another ID>`;
    - `""` shows `started by an unknown caller`;
    - a11y audit.
  - Integration `Clients::DrainDetails`: a rebalancer drain renders the `Started by` item, and its Force Drain message names the rebalancer; an operator drain keeps the old message.
  - Integration `Jobs::Placement`: groups with `Migrate: {Rebalance: true, RebalanceScope: "datacenter"}`, `{Rebalance: true}`, `{Rebalance: false}` and no `Migrate` show, in `[data-test-rebalance]`: `allowed (scope: datacenter)`, `allowed`, `not allowed`, `not allowed`.
  - Acceptance `Client detail`: a node with a completed rebalance drain (`LastDrain.Status "complete"`, rebalance meta) shows `[data-test-last-drain]` with the reason. A draining node shows the origin in the drain card and no `[data-test-last-drain]`.
- [ ] **Step 2: Build the test bundle and run them; see them fail.**
- [ ] **Step 3: Implement** the files listed under Files.
- [ ] **Step 4: Run** the modules `drain metadata`, `Clients::DrainOrigin`, `Clients::DrainDetails`, `Jobs::Placement`, `Client detail`, then the whole suite once. All pass. Run eslint and ember-template-lint on the changed files: no errors.
- [ ] **Step 5: Run `build.ps1 UiProd -NorcaDir E:\orchestrate\wt\rebal2\norca`.**
- [ ] **Step 6: Commit** the UI files and `norca/command/agent/bindata_assetfs.go`: "ui: who started a drain and why on the client page, and the rebalancing opt-in in the placement panel".

### Task 9: UI: the rebalancer card on the servers page

**Files:**
- Create: `norca/ui/app/components/rebalancer/status-card.{js,hbs}`, `<Rebalancer::StatusCard>`.
  - It loads `GET /v1/operator/rebalancer` once on render and on its own Refresh action, through `fetchJSON(this.token, '/v1/operator/rebalancer')` (`utils/metrics-history.js:71`), with no `region` parameter.
  - A 403 (`MetricsForbidden`) hides the card, as `Metrics::StoreStatus` does. Another error shows an alert in the card.
- Modify: `norca/ui/app/templates/servers/index.hbs:56`, adding `<Rebalancer::StatusCard class="mt-3" />` after `<Metrics::StoreStatus>`.
- Modify: `norca/ui/mirage/config.js` (beside `/operator/metrics-store`, 661): `GET /operator/rebalancer` answers a default status with `Mode "off"` and `LastPass` null.
- Test: `tests/integration/components/rebalancer-status-card-test.js`, `tests/acceptance/servers-list-test.js` (one new test).

**Interfaces:**
- The card shows:
  - title `Rebalancer`, subtitle `From the leader of this region: what the last pass measured and decided`;
  - a mode badge: `Off`, `Supervising`, `Dry run`, `Active`;
  - a datagrid with `Server`, `Scope`, `Interval`, `Threshold`, `Max concurrent drains`, and `Last pass` (age, plus `took <duration>`; `No pass yet` when `LastPass` is null or its `Time` is zero, Task 3);
  - a danger alert with `LastPass.Error`;
  - tables:
    - `Fragmentation` (pool, datacenter, CPU, memory, F; F at or above the live threshold gets an orange badge);
    - `Plans`;
    - `Rebalance drains` (the node name links to `clients.client` by `NodeID`; started, requested by, reason);
    - `Cooldowns` (a `backed off` badge when `BackedOff`);
    - `Skips`, the first 10 with a `Show all <n>` toggle, plus `SkipsDropped` as a note.
  - An empty table is left out. Durations use `formatDuration` (`utils/metrics-format`), and null lists count as empty.

- [ ] **Step 1: Write the failing tests** (Mirage, as in `metrics-store-status-test.js`).
  - `renders an active status`: a fixture with `Mode "active"`, two fragmentation rows (one above the threshold), one plan, one drain with `RequestedBy`, one backed-off cooldown and 12 skips. It shows the badge `Active`, `[data-test-rebalancer-frag-row]` x2 with one `[data-test-rebalancer-frag-high]`, the drain linking to `/clients/<id>`, `backed off`, 10 skip rows and `Show all 12`.
  - `renders a status without a pass` (Review Focus 4): `LastPass: null` and the lists null show `No pass yet` and no table, and raise no error.
  - `shows a supervising mode`: `Mode "supervising"` gives the badge `Supervising`.
  - `hides on 403`: no `[data-test-rebalancer-card]`.
  - `shows an error`: a 500 gives the alert text.
  - `asks the region of the agent only`: the request has no `region` query parameter.
  - An a11y audit.
  - Acceptance `Servers list`: the card is on the page with the Mirage default (`Off`).
- [ ] **Step 2: Build the test bundle and run them; see them fail.**
- [ ] **Step 3: Implement** the component, the template change and the Mirage route.
- [ ] **Step 4: Run** the module and the `Servers list` acceptance module, then the whole suite. All pass. Lint the files.
- [ ] **Step 5: Run `build.ps1 UiProd -NorcaDir E:\orchestrate\wt\rebal2\norca`.**
- [ ] **Step 6: Commit** the UI files and `bindata_assetfs.go`: "ui: the rebalancer card on the servers page".

### Task 10: Docs and CHANGELOG

**Files (norca-doc, worktree `E:\orchestrate\wt\rebal2\norca-doc`):**
- Create: `content/docs/commands/operator/rebalancer/_index.md`, `status.md` and `move.md`, modelled on `commands/operator/bus/`.
  - Usage, flags, the ACL capability, example output, the exit codes 0/1/2 (move).
  - The checks of a move, and the ones it skips (Decision 2).
  - That a move works with `enabled = false`, and is refused under `dry_run = true` without `-dry-run`.
- Create: `content/docs/api/operator/rebalancer.md`, modelled on `api/operator/bus.md`: both routes, the ACLs, the request and response fields, `Mode`, sample JSON. (`api/operator/_index.md` has no list of pages: the navigation picks the page up.)
- Modify: `content/docs/operations/audit-log.md`, the table of recorded calls (94-130): a row `Operator.RebalancerMove` | `node_id`, `scope`, `dry_run` (Task 5), and a sentence that the drain of a move is recorded as `Node.UpdateDrain` by `rebalancer`.
- Modify: `content/docs/commands/operator/_index.md`. Two list entries after `operator bus status`, marked `(Norca)`.
- Modify: `content/docs/commands/node/status.md`. `-verbose` shows the `Last Drain` section; an example.
- Modify: `content/docs/features/rebalancer.md`:
  - the intro (28-31) and "Limits and status" (252-259): the status, the CLI and the manual node move exist; the allocation move comes later;
  - Protection (62-65): a protected node's running rebalance drain is canceled at the next pass, with the reason;
  - Cooldown (66-71): the rule of Decision 9 (drains of the rebalancer and of operators count, takeovers included; the node's own shutdown drain does not);
  - new sections "Status" (the modes, what the status holds, the live configuration) and "Moving a node by hand" (the life cycle, the supervising mode, `requested_by`, events with `RequestedBy`, the audit entries);
  - "Events": skip events repeat only when their kind changes; `ReasonKind`.
  - new section "What the rebalancer takes into account" (user request, 2026-12-21), with a `mermaid` flowchart of one pass. The page's other diagrams and `features/node-scaling/_index.md` show the house style. The flowchart runs: supervise the running rebalance drains (protection, blocked evaluation, `drain_timeout`) -> restore the completed ones (the restore check) -> unit (pool x datacenter, or pool) -> scope skips -> threshold -> candidate checks -> CPU/memory simulation -> acceptance -> plans best first, started while `max_concurrent_drains` allows -> drain -> drainer and scheduler. Each box names what it reads. The text has three lists, each item checked against the code:
    - **Checked by the rebalancer.** Node pools and `node_pools`; `min_pool_nodes`; pools on the `spread` algorithm skipped; pools under an enabled node scaler `NodeGroup` skipped; `max_concurrent_drains` counts every drain (operator, node scaler, `drain_on_shutdown`); no start where another drain of the unit runs; `fragmentation_threshold`; a candidate is schedulable (ready, eligible, not draining); protection; cooldown; utilization caps (`max_candidate_utilization` of the candidate, `max_target_utilization` of the targets); the pins (static ports, devices, host volumes, a sticky `ephemeral_disk` without `migrate`, CSI volumes with single-node access or topology, `distinct_hosts` and `distinct_property`, required `separate` and `colocate`, an allocation whose client status is unknown); the opt-in in both job versions; active or waiting deployments (the latest deployment pending, initializing, running or paused); sysbatch; the job's `datacenters` in region scope; the acceptance (`min_improvement`, no dimension grows); while a drain runs, protection, the blocked evaluation and `drain_timeout`; the restore check after it. Mark the checks a manual move skips (Decision 2): the cooldown, the threshold, `max_candidate_utilization`, the acceptance and the unit skips.
    - **Applied by the drain and the scheduler, not by the rebalancer.** The group's `migrate` block (`max_parallel`, the health checks); the disruption budget; the approval gate; quotas; the real placement with constraints, affinities, spread and their weights. The datacenter hint is the only placement constraint a rebalance drain adds; the drainer sets it from the drain's scope or the group's `rebalance_scope`.
    - **Not weighed.** Affinity and spread weights and the scheduler's scoring: the simulation fits CPU and memory only, so a replacement can land elsewhere than the simulation assumed, and a drain can undo a weighted affinity or spread. Also not weighed: priorities and preemption, and the job autoscaler. With `cancel_on_blocked_evals`, the drain is canceled when a job (not system or sysbatch) with an allocation on the node that the drain concerns gets a blocked evaluation created after the drain started, for example a scale-up of a moved job that no longer fits; a blocked evaluation of any other job does not cancel it. A later release plans to weigh the scoring; the page says "a later release", never "phase 3".
- Modify: `content/docs/commands/node/drain.md`. A node's own shutdown drain shows `node:<node ID>` as the accessor of its last drain.
- Modify: `content/docs/configuration/rebalancer.md`:
  - `enabled` (45-46): `false` stops planning; the drains the rebalancer already started, by a pass or a move, are still supervised and restored until none is left, then nothing runs;
  - `dry_run`: refuses a manual move that is not a dry run; with `enabled = false` too, it suspends the cancel and the restore, so a completed drain that waits for its restore keeps no loop running;
  - `node_cooldown` (79-80): counted from the start of the node's last drain by the rebalancer or an operator, takeovers included; the node's own shutdown drain does not count (Decision 9);
  - **Known limits** (104-112, the parked sentence): every write of the rebalancer, not only the start. With ACLs off, a write that reaches the next leader at a change of leadership arrives without the rebalancer's secret:
    - a start applies as an operator's drain, never supervised or restored, so the node stays ineligible after completion;
    - a cancel applies as an operator's cancel and takes the drain over;
    - a restore (`MarkEligible`) applies **without the restore check**, so it can make eligible a node that an operator marked ineligible since the drain started.
    This holds for the drains of manual moves too. Fix: `norca node eligibility`.
- Modify: `content/docs/api/events.md` (588-602):
  - the `RebalanceEvent` fields `ReasonKind` (with the kinds table of Task 1) and `RequestedBy`;
  - the sentence on `RebalanceSkipped` (597): published when a skip of a new kind appears for a pool, datacenter and node;
  - manual moves publish an event for each refusal, dry run or start; a request that fails with an error (400, 404, not the leader) publishes none and is only audited.
- Modify: `content/docs/features/web-ui/_index.md` "Pages" (31-68): the rebalancer card (operator read), the drain origin and last drain on the client page, the Rebalancing row of the placement panel.

**Files (norca-deployer, worktree `E:\orchestrate\wt\rebal2\norca-deployer`; doc text only, Decision 15):**
- Modify: `doc/configuration.md`, the `rebalancer` table: the `enabled` row (264) says that `false` stops planning while the drains the rebalancer started are still supervised and restored; the `node_cooldown` row (273) says it counts after a drain of the rebalancer or an operator, not after a node's own shutdown drain.
- Then in norca-doc: `python3 scripts/sync-deployer-docs.py E:/orchestrate/wt/rebal2/norca-deployer`, and `--check` reports the section in sync. The diff of `content/docs/deployer/configuration.md` is these two rows only.

**Files (norca):**
- Modify: `norca/CHANGELOG.md`:
  - `FEATURES:` `norca operator rebalancer status` and `GET /v1/operator/rebalancer`; `norca operator rebalancer move` and `PUT /v1/operator/rebalancer/move`; the UI rebalancer card;
  - `IMPROVEMENTS:` `node status -verbose` last drain; protection cancels a running rebalance drain; the cooldown after a drain of the rebalancer or an operator (not after a node's own shutdown drain), and the accessor `node:<node ID>` of a node's own drain; stable skip events; supervision with the loop off.

- [ ] **Step 1: Write the pages** with the terms of this plan and the formatting of the neighbouring pages. Follow every text rule of the Global Constraints.
- [ ] **Step 2: Run the Hugo 0.167.0 build** (`ghcr.io/gohugoio/hugo:v0.167.0`, `build --minify --panicOnWarning`), then `python3 scripts/check-links.py public /norca-doc/`. No errors.
- [ ] **Step 3: Commit** in norca-deployer first ("doc: the rebalancer's enabled and node_cooldown rows after phase 2"), then in norca-doc ("docs: the rebalancer status, manual node moves and the operator surface", with the synced deployer section; or a separate "docs: sync the deployer section (rebalancer phase 2 texts)" as the earlier syncs), and in norca ("norca: changelog entries of the rebalancer's operator surface").

### Task 11: Lab case `rebalance` reads the status and does a manual move

**Files (norca-lab, worktree `E:\orchestrate\wt\rebal2\norca-lab`):**
- Modify: `cases/rebalance/_plan.tmpl`. The `rb` template takes its arguments as a dict (`L`, `DryRun`, `Scope`); it gains a fourth key, `Enabled`, written as `rebalancer.enabled` in place of the fixed `enabled: true` (line 64). Update the three existing callers to pass `"Enabled" true`.
- Create: `cases/rebalance/manual.yaml.tmpl`, with `Enabled false`, `DryRun false` and `Scope datacenter`.
- Modify: `labctl/rebalance.go`:
  - helpers `rbStatus` (GET `/v1/operator/rebalancer`) and `rbCLI` (runs `norca` on the server VM with the management token);
  - status checks in `verifyRebalanceDry` (689) and `verifyRebalanceActive` (920);
  - a new `verifyRebalanceManual`.
- Modify: `labctl/main.go` (the verify switch), with the case `rebalance-manual`.
- Modify: `run-tests.ps1:1500-1518`. After `rebalance-region`: apply `manual.yaml`, then verify `rebalance-manual`. Also the help text near line 86.
- Modify: `runs/README.md`, and add the run record.

**Interfaces:**
- Consumes: Tasks 5-7 through the binary built from `E:\orchestrate\wt\rebal2\norca` (`build.ps1 Binary -NorcaDir ...`); run with every `-XxxDir` pointing at the worktrees and `-BinDir E:\orchestrate\norca-lab\bin`.

- [ ] **Step 1: Extend `rebalance-dry`.**
  - The status API has `Mode "dry_run"`, `Config.DryRun true`, and `LastPass.Plans` with the node of the first `RebalancePlanned`.
  - `norca operator rebalancer status` prints `dry_run` and `Plans` with that node's name.
  - `-json` decodes to the same `Mode`.
- [ ] **Step 2: Extend `rebalance-active` (a).** While X drains:
  - the status API `LastPass.Drains` holds X with an empty `RequestedBy`;
  - after its restore, `LastPass.Cooldowns` holds X with `DrainBy "rebalancer"`.
- [ ] **Step 3: Write `rebalance-manual`** (after `manual.yaml`, the loop off).
  - Polled for up to 3 intervals (the probe of the reload, and any drain `rebalance-region` left to supervise): the status has `Mode "off"`, `Config.Enabled false` and `Running false`.
  - Set-up:
    - stop every `rb-*` job but `rb-b`;
    - clear `norca.rebalance.protect` on every `rb-dc1` client, and make them eligible;
    - register `rb-a` (count 6, as in phase 1), and wait with `rbWaitDeployment("rb-a")`: while its deployment runs, every node holding `rb-a` is refused with the kind `deployment`, which the move checks before the opt-in;
    - X is an A-only client.
  - Start the `Rebalance` event reader.
  - (a) Refused: `move -node <c1>`, c1 holding `rb-b`:
    - exit 2, the output names `does not allow rebalancing` and `rb-b`;
    - `RebalanceSkipped` with `ReasonKind "not_opted_in"` and `RequestedBy` = the management token's accessor (`/v1/acl/token/self`);
    - c1 does not drain.
  - (b) Dry run: `move -node <X> -dry-run`: exit 0, `Dry run: would start`, `RebalancePlanned` with `DryRun true`, X does not drain.
  - (c) The move: `move -node <X>`, exit 0. Then:
    - X drains with `LastDrain.AccessorID "rebalancer"`, `norca.rebalance.requested_by` = the accessor, and `norca.rebalance.scope "datacenter"`;
    - `RebalanceStarted` carries `RequestedBy`;
    - polled until the first supervising pass ran, the status has `Mode "supervising"` and X in `Drains`;
    - polling every 2s, `rb-a` keeps at least 5 running allocations (the budget).
  - (d) Restore and stop:
    - `RebalanceRestored` within 3 intervals of the drain's completion, and X eligible;
    - then, within 2 intervals, the status `Mode "off"` and `Running false`;
    - `LastPass.Supervising true`.
  - (e) `norca node status -verbose <X>` prints `Last Drain`, `Started By` = `rebalancer`, `Requested By` = the accessor, and `norca.rebalance.reason`.
- [ ] **Step 4: Run the case** (`run-tests.ps1 -Cases rebalance` with the worktree dirs). Expected: PASS. Then make a contrast run of `rebalance-manual` with the binary of norca `2cc276d95`: it fails at its first check (`/v1/operator/rebalancer` is 404).
- [ ] **Step 5: Commit** the lab changes and the run record ("cases: rebalance reads the rebalancer status and makes a manual move").

### Task 12: The design folder (edit only; the user commits)

**Files (main checkout `E:\orchestrate\norca\design`, not committed):**
- Modify: `rebalancer.md`:
  - 2.0 (the Off row: no goroutine once no drain of the rebalancer is left; the manual move checks of Decision 2; refused under `dry_run`);
  - 2.3:
    - the cooldown rule of Decision 9: the rebalancer's and operators' drains count, takeovers included, and the shutdown drain does not;
    - the self-drain mark `node:<node ID>` set by `Node.UpdateDrain` from the node's secret;
    - protection cancels a running drain;
    - the meta row `norca.rebalance.requested_by`;
  - 2.4, the rows `enabled` (the loop off still supervises and restores the rebalancer's drains until none is left), `dry_run` (refuses a manual move that is not a dry run; with the loop off, nothing is supervised) and `node_cooldown` (Decision 9);
  - R2: the endpoint recognizes two secrets now, the rebalancer's and the node's own, both independent of ACLs;
  - R10 (`ReasonKind`, `RequestedBy`, deduplication by kind; a manual move publishes an event for each refusal, dry run or start, and a request that fails with an error only an audit entry);
  - section 4 "Node status": `norca node status -verbose` shows the last drain (built);
  - R12 (the new meta key);
  - section 8 Phase 2 (built; this plan's file name; the checks of a manual move of Decision 2, and "an event and an audit entry for each request" as in R10);
  - the status line at the top.
  Leave the user's uncommitted edits of section 6.5 as they are.
- Modify: `ui-design-review.md`:
  - 2.1 (the go-metrics `norca.rebalancer.*`: not in the store, the UI shows the status endpoint instead);
  - 6.1 (servers page: the rebalancer card; client page: drain origin and last drain);
  - 3.1 (the placement panel row);
  - the section 8 table (a "Rebalancer" row: the UI has the card, the origin and the row; it lacks a move action and the history of the fragmentation, which is not stored).

- [ ] **Step 1: Make the edits** (Python edit scripts write with `newline=''`).
- [ ] **Step 2: Tell the controller** which files changed; do not commit. The controller tells the user that norca-deployer's `doc/configuration.md` changed with Task 10 (Decision 15).

---

## Decisions

"Controller" marks the decisions this plan took; the user may overrule any of them before Task 1 starts. "User" marks the user's answers of 2026-12-21.

1. **The move reuses the pass machinery** (controller): `BuildNodeView` (the unit of the one node, from the view builder) and `Planner.Simulate` (the fit of `Evaluate` without the acceptance), under the pass mutex and through the same applier, `startMeta` and events. `Evaluate` keeps refusing a node outside its unit, and so does `Simulate` (Tasks 1, 4).
2. **The checks of a move** (controller): it applies the node checks of a pass (ready, eligible, not draining, protection, active deployment, sysbatch, pins, opt-in in both versions), the concurrency rules of R7 (`max_concurrent_drains`, no other drain in the unit) and the simulation. It does not apply the cooldown, the threshold, `max_candidate_utilization`, `min_improvement` or the unit skips (`node_pools`, `min_pool_nodes`, spread, node groups): the operator named the node. `-scope` overrides the server's scope, and `rebalance_scope` still narrows it (Task 4).
3. **Supervision with the loop off** (confirmed by the user, 2026-12-21): the loop runs while the server leads and either `enabled = true` or drains of the rebalancer exist. With `enabled = false` it only supervises and restores, and it stops itself when none is left. A new leader and a reload into `enabled = false` probe the nodes once. This also covers drains a pass started before the loop was turned off, which phase 1 left unsupervised. The spec's "Off: no goroutine" becomes "no goroutine once no drain of the rebalancer is left" (Tasks 4, 12). With `dry_run = true` too, a completed drain waiting for its restore is no work, since dry run never restores; so the loop does not stay up for it. The probe after leadership and after a reload runs the loop briefly, during which the status says `supervising` (controller, after the preflight).
4. **Dry run and moves** (controller): under `dry_run = true` a move is refused unless it is itself a dry run, because nothing would supervise or restore its drain (Task 4).
5. **The answer of a move** (exit codes confirmed by the user, 2026-12-21): a `RebalancerMoveResult` with the plan, or a refusal with its kind and text and the plan when one was simulated. A refusal is a decision, not an RPC error. Errors are a bad input (400), an unknown node (404), ACL refusals and `not the leader`. The CLI exits 0 for a start or a dry run, 2 for a refusal and 1 for an error (Tasks 4-6).
6. **Audit and events of a move** (controller):
   - The audit holds `Operator.RebalancerMove` with the requester, and `Node.UpdateDrain` with `rebalancer`.
   - The drain meta gains `norca.rebalance.requested_by` (the requester's accessor, `anonymous` without an identity). The state store's takeover strips it with the other `norca.rebalance.*` keys.
   - `RebalanceEvent` gains `RequestedBy`. Each request publishes a refusal as `RebalanceSkipped`, a dry run as `RebalancePlanned`, and a start as `RebalancePlanned` plus `RebalanceStarted`, never deduplicated. A request that fails with an error (bad input, unknown node, not the leader) is no decision: it gets the audit entry and no event.
   - `Move` alone maps a request without an identity to `anonymous`, for the meta, the result and the events.
   - A move counts in `drains_started`, and no new metric is added (Tasks 4, 5).
7. **Forwarding and ACLs** (controller):
   - The status needs `operator:read` and is always answered by the leader (`AllowStale = false`, as `ServerHealth`).
   - The move needs `node:write`, is forwarded with the operator's token, and is written on the leader by the rebalancer's identity, so the drain is marked as the rebalancer's.
   - The known-limits text covers every rebalancer write: start, cancel and restore (Tasks 5, 10).
8. **The status shape** (controller): wire types in `structs`, built by `Rebalancer.Report` and mirrored in `api`. `Config` is the live configuration and `Mode` comes from it; `LastPass` keeps what the pass saw (its own `DryRun`, `Supervising`, `Scope`). Lists are never null (Task 3).
9. **The cooldown** (user, 2026-12-21): `node_cooldown` counts from the start of the node's last drain when the rebalancer or an operator started it. "Operator" means any caller but the node itself: a token, the node scaler, a workload identity, or no identity with ACLs off. A rebalance drain that an operator took over keeps the rebalancer's start time and counts; a later operator drain starts a new cooldown. The client's own shutdown drain (`drain_on_shutdown`) does not count. The status lists a node in its cooldown also while the counted drain still runs, with `DrainBy` (controller, after the preflight).
   - **The marker.** Until now the shutdown drain carried the node ID as `LastDrain.AccessorID` with ACLs on, and `""` with ACLs off, the same as an anonymous operator drain. Its meta `norca_self_drain` can be set by anyone. So `Node.UpdateDrain` now marks a request that carries the target node's own secret with `UpdatedBy = "node:<node ID>"`, whatever the ACL setting, as it marks the rebalancer by its secret.
   - **Why it holds.** No caller can set the mark: the endpoint overwrites `UpdatedBy`, and `drainUpdatedBy` never yields a `node:` value. An operator cannot produce it without the node's secret. The client always sends its secret, so its drain always gets the mark.
   - **Takeover.** An update by anyone else replaces the mark, also with `""`, as the rebalancer's mark is replaced. So an operator drain never looks like a self drain.
   - **Cost.** The rule reads only `LastDrain.AccessorID` and the node ID, so it is deterministic. No new field and no codec change; the visible change is the accessor `node:<id>` in place of the bare node ID (Task 2).
10. **Protection during a drain** (controller): at the next pass a protected node's running rebalance drain is canceled with `node protected: norca.rebalance.protect = "true"`. Protection is checked before the blocked evaluation and the timeout. Only the state at the pass counts (Task 2).
11. **Skip kinds** (controller): every skip, refusal and cancel has a kind from a fixed list. The deduplication key is pool, datacenter, node and kind. The text keeps the live numbers, and the event and the status carry both (Task 1).
12. **`node status -verbose`** (controller): a `Last Drain` section with status, times, `Started By`, `Requested By` and the meta in key order (Task 7).
13. **The UI** (controller): it shows and does not act. It has the servers-page card (hidden without `operator:read`), the drain origin and last drain on the client page, and the placement row. It is region-local, with no move button in phase 2 (Tasks 8, 9).
14. **The bindata file** (controller): the tracked file is `norca/command/agent/bindata_assetfs.go` in the norca repo, regenerated by `norca-lab\build.ps1 UiProd -NorcaDir`; norca-test only installs the binary built from it.
15. **Deployer** (controller; doc text by the coordinator, 2026-12-21): no code change; doc text only. The `rebalancer:` plan block already carries `enabled`, and the manual move needs no setting; the lab's `manual.yaml` sets `enabled: false` through it. The rows `enabled` and `node_cooldown` of `doc/configuration.md` follow Decisions 3 and 9, and norca-doc's Deployer section is synced from them (Task 10).
16. **Lab** (controller): a new verify step `rebalance-manual` with its own plan `manual.yaml` (loop off). It has a refused move of a node that holds `rb-b`, a dry run, a real move with supervision and restore, and the `node status -verbose` check. The status API and the CLI are also read in `rebalance-dry` and `rebalance-active` (Task 11).
