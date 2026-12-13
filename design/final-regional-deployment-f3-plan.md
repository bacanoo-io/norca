<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Final-Regional Deployment F3 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every region applies the published configuration package on its own:
- **The servers** run a stack with `federation = true`:
  - in their own region;
  - with the federation check at both renders;
  - refusing a take-over without `adopt`;
  - holding the deletions that stop work until a person prunes them;
  - pinning the last applied package.

  They also decide namespace and node pool deletes from local state, and a move of the origin back raises the epoch.
- **`norca-gitops`** gets a third binding source, `federation`:
  - it follows the `Federation` events;
  - it fetches and verifies each new package;
  - it refuses a lower pair;
  - it plans first, and applies or stops at a plan as its policy says.
- **The deployer** moves the binding's token to the binding's own secret path and writes the Binding in every region. `norca-federation status` shows the binding.
- **The lab** gets a case `federation` with three regions.

**Architecture:**
- **One flag through three layers.** `RiggerStackRequest.Federation` turns on, in one place each:
  - the own-region rule and the check in `riggerStack` / `startRiggerOperation`;
  - `ApplyRequest.Federation` in Rigger's host port;
  - `ReleaseApplyRequest.Federation` in `release_apply.go`, which refuses unowned resources and holds guarded deletions.
- **Held is a mark on the release's own resource list** (`ReleaseResourceRef.Held`). It is not a new store. A release that a federation prune would remove while it holds resources is kept, holding only those (ruling C3).
- **The operator's federation source** is a head (the pointer of `Federation.Current`) and a run (`Federation.Package`, digest and signature check, then `StackRun` with `Files`, the region file as `Values` and `Federation`). Both sit beside `sourceHead`/`runSource`. A `controller.EventSource` on topic `Federation` triggers the poll at once.

**Tech Stack:**
- Go 1.27.5 (toolchain line).
- Norca module `github.com/bacanoo-io/norca/norca`; Rigger core `github.com/bacanoo-io/norca/rigger` and `rigger/cli/norcaapi`.
- `github.com/bacanoo-io/norca-deployer` (operator, deployer, `norca-federation`).
- The norca-lab repository for the case.
- Tests use `shoenig/test/must`.

**Spec:** `design/final-regional-deployment.md`:
- §5 (all);
- §3.2 (the old-origin gate);
- §4.3;
- §7.2 (the binding install);
- the F3 row of §10;
- open questions 2 and 3, both decided 2026-12-12.

The rulings below amend the spec.

## Rulings

**Decided by the maintainer on 2026-12-12:**
- **D1 (open question 2):** moving the origin back raises the epoch.
  - The new epoch is one above the highest epoch the region knows: its own recorded epoch, and the `norca.federation.epoch` of every listed region's own `FED_CAPACITY_<region>` source, read remotely (`federationStreamInfo`). A local mirror does not carry its source's metadata.
  - The version gate is unchanged.
- **D2 (open question 3):** the binding is `federation` in namespace `norca-system`. Its token secret is `norca-system/gitops/federation/token` (item `token`). `CheckSecretRef` stays as it is.

**Calls made while planning (open to correction).** The code differs from the spec's words in places; these calls map the spec onto the code:
- **C1:** The spec names states and commands that do not exist in the code. They map as follows:
  - **"stop at `Planned`"** is the run outcome `planned`, which leaves the phase `OutOfSync` with the plan in the status (`stack.go` `OutcomePlanned`, `status.go:331`).
  - **"`norca-gitops sync -object federation`"** is `norca-deployer gitops sync --object norca-system/federation`. It writes `spec.sync_request`, and the operator serves it as `TriggerManual`.
  - **"`-prune-guarded`"** becomes the flag `--prune-guarded` of that command. It writes `spec.prune_guarded_request` (a time, as `sync_request`), and the operator serves it as a manual run with `PruneGuarded`.
- **C2:** "The first run of a new binding is always a plan."
  - A federation binding with no `LastAppliedCommit` runs plan-only even under `policy.mode = "apply"`.
  - A manual sync applies it.
  - Later versions follow the policy.
- **C3:** "A release that is uninstalled while it holds such a resource …" Under `Federation`, a release that the stack would remove (`ActionRemove` with prune) while it holds a guarded resource is not uninstalled. It is kept with only its held resources and shows as held. `-prune-guarded` uninstalls it. No separate stack status store is added.
- **C4:** "Lowers the bounds of a `NodeGroup` below its current size" means a new `spec.max` below `status.replicas`, or a new `spec.min` above it. Such an update is not applied: the live object stays, and its resource ref gets `Held` with that reason.
- **C5:** The stack of a federation run must be named `federation`, run in namespace `norca-system`, and set no `rigger.region`. Otherwise the server answers 400. The server's own region takes the place of the region check.
- **C6:** The applied pair is recorded as the package object name (`<epoch>.<version>-<digest>`, `structs.FederationObjectName`).
  - It is kept in `RiggerStackRequest.FederationObject`, then copied to `RiggerOperationSpec.FederationObject`.
  - `PinnedFederationObjects` returns the object of the newest successful apply operation of stack `federation` in `norca-system`.
  - The operator keeps the pair as its revision: `e<epoch>.v<version>-<first 12 hex of the digest>`.
- **C7:** A federation run is signed (cosign over the digest and the pair), so the operator's isolation check (`isolationFor`) is not applied to it.
- **C8:** The deployer writes the Binding object, but installing the operator module `norca/norca-gitops` stays with the plan's `rigger` block. The deployer writes the object only when the plan gives trusted keys, so a plan without them changes nothing. The three-region example shows the release.
  - New plan keys: `federation.trusted_keys` (files with PEM public keys), `federation.apply_mode` (`apply` | `plan-only`, default `apply`) and `federation.adopt` (bool, default false).
- **C9:** `norca-federation status -region <r>` also reads the object `gitops.norca.io/Binding/federation` in `norca-system`. It prints the phase, the last applied revision, the last error and the held resources. A missing object prints `Binding: none`.
- **C10:** The namespace and node pool delete checks become local when the server has a `federation` block. The forced forward to the authoritative region is dropped too, because in the regional mode every region is its own authoritative region. The swapped return values of `nodePoolRegionsInUse` (:355/:373 against :382) are fixed with it.

## Global Constraints

- **Go skills:** every task loads `cc-skills-golang:golang-how-to` first, then the skills it names. Load `golang-concurrency` for O3 and S6, and `nats` for S6.
- **Repositories and branches:** one parent folder, so that the deployer's `../norca` replace paths resolve:
  - `E:/orchestrate/wt/fed-f3/norca`: norca on `feat/federation-f3a`, from `main`;
  - `E:/orchestrate/wt/fed-f3/norca-deployer`: norca-deployer on `feat/federation-f3b`, from `main`;
  - `E:/orchestrate/wt/fed-f3/norca-lab`: norca-lab on `feat/federation-case`, from `main`. Copy `labrunner.json` and the keys as the lab memory says.

  Push branches only; never push or merge `main`.
- **Commits:**
  - `git commit -s -F <file>`. The message says what changed and why.
  - It ends with `Manually reviewed: <what you checked>` and `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
  - Stage by path, never `git add -A`. `design/` is the user's.
- **Files:** Write/Edit only, never heredocs. New Go files carry the SPDX header (`SPDX-FileCopyrightText: 2026 Norca contributors`, `SPDX-License-Identifier: MPL-2.0`).
- **Wording:**
  - No patents, legal reasons or "clean room".
  - Comments state the rule and never point to design documents.
  - No text about moving from Nomad.
- **Rigger core rules** (`rigger/CLAUDE.md`): the core imports nothing of Norca, has no global state and returns errors. An operation is an `oplog` span.
- **Events:**
  - Every state change emits an event. A release that holds resources emits its release event as today (a test subscribes).
  - The move-back promotion emits `FederationOriginPromoted`.
  - The binding status is the Binding object's status, as for every binding; nothing goes to the account `FEDERATION`.
- **Codec:** S3 adds `ReleaseResourceRef.Held` / `HeldReason`. Regenerate `structs.generated.go` in the container, then run `go test -tags codegen_generated ./norca/structs`.
- **Logs:** constant messages with unambiguous keys. The logcheck vet must pass on Linux and Windows.
- **Tests only in the Linux container**, never on Windows; `go build`, `go vet` and `gofmt` on Windows are fine:
  - norca: `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/fed-f3/norca go test [-race] ./norca/<pkg>/ -run '<re>' -count=1 -timeout <t>`.
  - Rigger: `… bash -c 'cd ../rigger && go test ./... -run <re> -count=1'`.
  - deployer: mount `E:/orchestrate/wt/fed-f3` and `cd ../norca-deployer`.
  - One container at a time, at most 24 vCPU.
- **Before a push:** `go vet`, `gofmt -l`, `golangci-lint run` (v2.15.0) in every touched module.
  - norca adds the logcheck vet and the codec check.
  - The deployer keeps its guard: `go list -deps ./cmd/norca-deployer` must contain no `bacanoo-io/norca/norca/norca`.

### Exact values

| What | Value |
| --- | --- |
| Stack name / namespace of a federation run | `federation` / `norca-system` |
| Binding object | `gitops.norca.io/Binding`, name `federation`, namespace `norca-system` |
| Token secret | `norca-system/gitops/federation/token`, item `token` |
| Binding revision | `fmt.Sprintf("e%d.v%d-%s", epoch, version, hex[:12])`, hex = the digest without its `sha256:` prefix |
| Region values file | `regions/<region>.vars.hcl` at the stack root (absent: no values) |
| Signed module / version | `federation` / `fmt.Sprintf("%d.%d", epoch, version)` |
| Request fields | `RiggerStackRequest.Federation bool`, `.PruneGuarded bool`, `.FederationObject string`; the JSON names are the Go names, and the operator's own `stackRequest` (`internal/gitops/stack.go:287`) sends the same names |
| Held mark | `ReleaseResourceRef.Held bool`, `.HeldReason string` |
| Spec request field | `spec.prune_guarded_request` (RFC 3339 time, as `sync_request`) |
| CLI flag | `norca-deployer gitops sync --object norca-system/federation --prune-guarded` |
| Plan keys | `federation.trusted_keys []string` (PEM files), `federation.apply_mode` (`apply` / `plan-only`), `federation.adopt bool` |

## Review Focus

1. **An old package replayed after an origin move.** A pointer with a pair not greater than the last applied one: the binding goes `Failed` with "not greater than the applied pair", applies nothing and keeps `LastGoodCommit` (O2 test `TestFederationRun_RefusesLowerPair`).
2. **A region with a hand-made namespace named like one in the package.**
   - The first run plans and lists it under `TakesOver`.
   - An apply without `adopt` is refused with a conflict.
   - With `adopt = true` the release takes it.

   Tests: S2 `TestReleaseApply_FederationRefusesUnowned`, O4 `TestFederationBinding_FirstRunPlans`.
3. **A version that drops a namespace with running jobs.**
   - The namespace stays, marked held, and the plan shows it as held, not as drift.
   - `--prune-guarded` asks the local check, which refuses while jobs run, and deletes once they stop.

   Tests: S3 `TestReleaseApply_FederationHoldsGuarded`, S5 `TestNamespaceDelete_FederationLocal`.
4. **The operator's leader lost in the middle of a federation run.** The new leader re-runs the `Applying` run for the same revision and applies once; the release revision does not jump by two (O2 test `TestFederationRun_FailoverRerun`).
5. **The event stream down or the origin unreachable.**
   - The poll still finds a new pointer.
   - A failed `Federation.Package` read is a retryable failure that keeps the last good version.
   - No partial stack is sent.

   Test: O3 `TestFederationWatch_FallsBackToPoll`.

---

## Part S: Norca servers and Rigger (norca repository)

### Task S1: The federation run: own region, its stack, the check at both renders

**Files:**
- Modify: `norca/norca/rigger_operation.go` (`RiggerStackRequest` :73, `riggerStack` :433-490, `StackPlan` :198, `startRiggerOperation` :511-590)
- Modify: `norca/api/rigger_stack.go:21` (`api.RiggerStackRequest` mirror)
- Test: `norca/norca/rigger_operation_federation_test.go` (new)

**Interfaces:**
- Consumes: `(*rigger.StackPlan).CheckFederation(c rigger.FederationCheck) hcl.Diagnostics` (`rigger/federation.go:149`); `norcaapi.FederationFields{AllowedKinds}`; `s.federationConfig()`.
- Produces: `RiggerStackRequest.Federation bool`, `.PruneGuarded bool`, `.FederationObject string` (the api mirror has the same JSON names). `func (s *Server) checkFederationRun(args *RiggerStackRequest, st *rigger.Stack) error`.

- [ ] **Step 1: Write the failing tests** `TestRiggerStack_FederationRun`. It is table-driven over `StackPlan`, against one server with a `federation { origin = "eu", regions = ["eu","us"] }` block:
  - a stack `federation` in `norca-system` with no `rigger.region`, `Federation: true`: the plan succeeds, and `plan.Region == "eu"`;
  - the same with `rigger.region = "us"`: 400 "a federation stack names no region";
  - a stack named `other`: 400 naming `federation`;
  - namespace `default`: 400 naming `norca-system`;
  - a server without a federation block: 400 "this region is in no federation";
  - a stack whose module renders a job: plan refused with the `CheckFederation` diagnostic;
  - `FederationObject = "x"`: 400 (it must parse with `structs.ParseFederationObjectName`);
  - `Federation: false` with a region-less stack keeps today's behaviour, so the region is `global` and the region check applies.
- [ ] **Step 2: Run, verify it fails** in the container: `go test ./norca/norca/ -run TestRiggerStack_FederationRun -count=1`.
- [ ] **Step 3: Implement.**
  - In `riggerStack`, when `args.Federation`: `checkFederationRun` replaces the region comparison at :486-490.
  - The engine evaluates with the server's region. Find how `Stack.Region()` feeds the plan, and pass the server region through an engine option rather than editing the files.
  - `StackPlan` and `startRiggerOperation` call `plan.CheckFederation(rigger.FederationCheck{Fields: norcaapi.FederationFields{AllowedKinds: cfg.AllowedKinds}})` right after `PlanStack`. The second call, in `startRiggerOperation`, is the render at apply. An error diagnostic is a 400 with its text.
- [ ] **Step 4: Run the test, then** `-run 'Rigger|Federation'` over `./norca/norca/` and `./command/agent/`. Expect PASS.
- [ ] **Step 5: Commit** "rigger: a stack run with federation takes the own region, its stack and the federation check".

### Task S2: No take-over without `adopt`

**Files:**
- Modify: `rigger/host/release.go` (`ApplyRequest`, `Change` :163); `rigger/stack.go` (`planRelease` :717-743, `serverPlan` :791); `rigger/apply.go` (`ApplyOptions` :26, `CheckAdopt` :85)
- Modify: `rigger/cli/norcaapi/releases.go:381-410`; `norca/norca/structs/release.go` (`ReleaseApplyRequest` :1454, `ReleaseResourceChange`); `norca/norca/release_apply.go` (`runApply` :471, :620-655, plan :1471)
- Modify: `norca/norca/rigger_operation.go` (pass `Federation` into `ApplyOptions`)
- Test: `norca/norca/release_apply_federation_test.go` (new); `rigger/stack_test.go` (one case)

**Interfaces:**
- Consumes: S1's `RiggerStackRequest.Federation`.
- Produces:
  - `rigger.ApplyOptions.Federation bool`, `.PruneGuarded bool`;
  - `host.ApplyRequest.Federation bool`, `.PruneGuarded bool`;
  - `structs.ReleaseApplyRequest.Federation bool`, `.PruneGuarded bool`;
  - `host.Change.Unowned bool` and `structs.ReleaseResourceChange.Unowned bool`.

  `ReleasePlan.TakesOver` names the unowned resources: `"resources no release owns: <kind>/<ns>/<name>, …"`.

- [ ] **Step 1: Write the failing tests:**
  - **`TestReleaseApply_FederationRefusesUnowned`:**
    - A namespace `team` is made by hand.
    - A release with `Federation: true, TakeOwnership: false` that writes `team` fails with a `ReleaseConflictError` naming `namespace/team`, and nothing is written.
    - The same with `TakeOwnership: true` succeeds, and `team` is in `Status.Resources`.
    - `Federation: false` takes it as today.
  - **`TestStackPlan_TakesOverUnowned`** (rigger, with a fake host): a change with `Unowned` makes `TakesOver` non-empty. `CheckAdopt(false)` refuses it, and `CheckAdopt(true)` passes.
- [ ] **Step 2: Run both, verify they fail.**
- [ ] **Step 3: Implement.**
  - In `runApply`, with `in.federation`, a resource that exists live, has no release owner and no tenant owner is a conflict unless `in.takeOwnership`.
  - The dry-run plan sets `ReleaseResourceChange.Unowned` for it even though `serverPlan` previews with `TakeOwnership`.
  - `norcaapi` maps the fields both ways.
  - `planRelease` folds the `Unowned` changes into `TakesOver`.
- [ ] **Step 4: Run** the two tests, then rigger `go test ./...`, and norca `-run 'Release|Rigger'` over `./norca/norca/`. Expect PASS.
- [ ] **Step 5: Commit** "release: a federation run takes no resource that no release owns without adopt".

### Task S3: Held deletions and `PruneGuarded`

**Files:**
- Modify: `norca/norca/structs/release.go` (`ReleaseResourceRef` :517: `Held bool`, `HeldReason string`); regenerate `structs.generated.go`
- Modify: `norca/norca/release_apply.go` (:665-680 removed, `execute` :1683-1784, `deleteResources` :1880, plan delete rows :1658-1665); `norca/norca/object_delete_dependents.go:165` (reuse `objectDeletionDestroys`)
- Modify: `rigger/host/release.go` (`Change.Held bool`, `Change.HeldReason string`); `rigger/apply.go:264-280` (C3: no uninstall of a release that holds); `rigger/cli/norcaapi/releases.go`
- Test: `norca/norca/release_apply_federation_test.go`; `rigger/apply_test.go`

**Interfaces:**
- Consumes: S2's `Federation` / `PruneGuarded` fields.
- Produces: `func releaseRefGuarded(snap *state.StateSnapshot, ref *structs.ReleaseResourceRef, live *liveResource, desired map[string]any) (reason string)`. An empty reason means not guarded. The reasons are exactly:
  - `"node pool"`;
  - `"namespace"`;
  - `"deleting it stops work"` (from `objectDeletionDestroys`);
  - `"lowers the bounds of the NodeGroup below its size"`.

- [ ] **Step 1: Write the failing tests** `TestReleaseApply_FederationHoldsGuarded`, table-driven. A first revision writes:
  - a namespace;
  - a node pool;
  - a `NodeGroup` at `status.replicas = 3`;
  - an ACL policy.

  The second revision (`Federation: true`) drops all four and sets nothing else. Then:
  - the policy is deleted;
  - the namespace, the node pool and the NodeGroup stay live, with `Held: true` and the reasons above in `Status.Resources`;
  - a dry-run of the same revision shows them as `Change{Action: "delete", Held: true}`;
  - a third run with `PruneGuarded: true` deletes them (the namespace only when no job runs, S5);
  - a revision that sets the NodeGroup `spec.max = 2` is held with the NodeGroup reason, and the live max stays 3 or more;
  - a subscription sees the release update event.
- [ ] **Step 2: Rigger test `TestApplyStack_FederationKeepsHoldingRelease`** (C3). With `Federation` and `Prune`, a removed release whose current status holds a resource is not uninstalled. It is upgraded to hold only its held resources. With `PruneGuarded` it is uninstalled.
- [ ] **Step 3: Run, verify both fail.**
- [ ] **Step 4: Implement.** Regenerate the codec in the container, then run the codec test.
- [ ] **Step 5: Run** the tests, plus `-run 'Release|Rigger|Object'` over `./norca/norca/`, rigger, and `go test -tags codegen_generated ./norca/structs`. Expect PASS.
- [ ] **Step 6: Commit** "release: a federation run holds the deletions that stop work until pruned with prune-guarded".

### Task S4: The applied package is recorded and pinned

**Files:**
- Modify: `norca/norca/rigger_operation.go` (record `FederationObject`); `norca/norca/rigger_operation_kinds.go:120` (`RiggerOperationSpec.FederationObject string`)
- Create: `norca/norca/federation_pins.go` (`riggerFederationPins`, which implements `FederationPins`); wire it at `server.go:560` instead of `noFederationPins{}`
- Test: `norca/norca/federation_pins_test.go`

**Interfaces:**
- Consumes: `FederationPins` (`federation_prune.go:33`).
- Produces: `type riggerFederationPins struct{ srv *Server }`; `func (p riggerFederationPins) PinnedFederationObjects(ctx context.Context) ([]string, error)`. It returns at most one name: the newest successful apply operation of stack `federation` in `norca-system`.

- [ ] **Step 1: Write the failing test** `TestFederationPins_LastApplied`:
  - Two successful federation applies record `1.1-…` and then `1.2-…`. The pins return `["1.2-…"]`.
  - A failed apply of `1.3-…` does not change that.
  - `pruneFederation` with eleven newer versions keeps `1.2-…` and the current object.
- [ ] **Step 2: Run, verify it fails.**
- [ ] **Step 3: Implement.** If the operation's phase or the kind lookup needs a state query, use the snapshot as the other Rigger operation readers do.
- [ ] **Step 4: Run** `-run 'FederationPins|FederationPrune'`. Expect PASS.
- [ ] **Step 5: Commit** "federation: the pruning keeps the package a region last applied".

### Task S5: Namespace and node pool deletes decide locally

**Files:**
- Modify: `norca/norca/namespace_endpoint.go` (:85-89 forward, `nonTerminalNamespaces` :162-233); `norca/norca/node_pool_endpoint.go` (:233-235 forward, `nodePoolRegionsInUse` :311-382, the swapped returns :355/:373, the unchecked `JobsByPool` error :330)
- Test: `norca/norca/namespace_endpoint_federation_test.go`, `norca/norca/node_pool_endpoint_federation_test.go`

**Interfaces:**
- Consumes: `s.federationConfig()` (non-nil = regional mode).
- Produces: no new names; `nodePoolRegionsInUse` keeps its signature with consistent returns.

- [ ] **Step 1: Write the failing tests:**
  - **`TestNamespaceDelete_FederationLocal`:** two in-process regions with federation blocks, each with a namespace `team`.
    - The caller's token is valid only in `eu`. A delete in `eu` succeeds without asking `us`, and `us` keeps its `team`.
    - A running job in `eu`'s `team` refuses the delete, naming the namespace.
  - **`TestNodePoolDelete_FederationLocal`:** the same for a node pool with a node in `us` only. The delete in `eu` succeeds.
  - **`TestNodePoolRegionsInUse_ErrorReturns`:** a failed remote `ListNodes` returns the error, and the two lists are in the documented order.
- [ ] **Step 2: Run, verify they fail.**
- [ ] **Step 3: Implement** (C10). Without a federation block, today's cross-region behaviour stays.
- [ ] **Step 4: Run** `-run 'Namespace|NodePool'` over `./norca/norca/`. Expect PASS.
- [ ] **Step 5: Commit** "namespace, node pool: in the regional mode a delete is decided from the region's own jobs and nodes".

### Task S6: Moving the origin back raises the epoch

**Files:**
- Modify: `norca/norca/federation_streams.go` (`ensureFederationOriginStream` :1563-1566, `finishFederationPromotion` :1623, `syncFederationCapacityMeta` :1292)
- Test: `norca/norca/federation_origin_test.go` (next to `TestFederationOrigin_GateWaitsForVersion` :915; revisit `TestFederationOrigin_GateEqualVersion` :1128-1130)

**Interfaces:**
- Consumes:
  - `federationStreamInfo(ctx, js, region, stream)` :1053;
  - `federationMetaEpoch` :1512;
  - `bus.MetaFederationEpoch`;
  - `repairFederationEpoch` :1648;
  - `notifyFederationPromotion` :1686.
- Produces:
  - `func (s *Server) raiseFederationEpochIfBack(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig, configStream jetstream.Stream) (raised bool, err error)`;
  - `func federationKnownEpoch(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig, own uint64) (max uint64, unknown []string)`. `unknown` lists the regions whose capacity source did not answer.

- [ ] **Step 1: Write the failing test** `TestFederationOrigin_MoveBack`:
  - Three regions with origin `eu`. `eu` publishes 1.1 to 1.5 while `us`'s mirror is held at 1.3, as in :915.
  - Move to `us`: it promotes to epoch 2, and `eu` logs "behind".
  - Move back to `eu`. `eu` then:
    - records epoch 3;
    - rewrites `current` to 3.5;
    - writes `norca.federation.epoch = 3` on `FED_CAPACITY_eu`;
    - emits one `FederationOriginPromoted` with epoch 3 (event subscription).
  - `us` discards its sources once 3.5 ≥ its own 2.3, and `ap` mirrors `eu` again.
  - The next publish on `eu` is 3.6.
- [ ] **Step 2: Write `TestFederationOrigin_MoveBackRegionDown`.**
  - The same, but `ap` is stopped during the move back.
  - The epoch is raised from what answered.
  - `eu` logs one warning naming `ap` as unknown, with the constant message "the epoch of a listed region is unknown, raising above the epochs that answered".
  - Once `ap` is back, nothing is lost and the federation settles.
- [ ] **Step 3: Run, verify both fail** (today `eu` keeps epoch 1 and `us` waits forever).
- [ ] **Step 4: Implement.**
  - In `ensureFederationOriginStream`, when the config stream is already a source and this region is the origin, call `raiseFederationEpochIfBack`.
  - It raises only if some listed region reports an epoch at or above the own recorded one, which is the case of an old origin taking the role back.
  - It writes the epoch metadata with the same check-and-set update as a promotion, and clears `promotion_notified` below it, so that `finishFederationPromotion` repairs `current` and notifies as for any promotion.
- [ ] **Step 5: Run** with `-race -count=3` on the new tests, then `-run Federation` over `./norca/norca/`. Expect PASS.
- [ ] **Step 6: Commit** "federation: moving the origin back raises its epoch above every epoch it knows".

---

## Part O: the `norca-gitops` operator and the deployer (norca-deployer repository)

### Task O1: The token moves under the binding, the Binding takes a `federation` source

**Files:**
- Modify: `internal/engine/federation.go` (:59-180, `federationBindingSecretPath` :135), `pkg/plan/federation.go` (:24-31, :99-117), `internal/engine/federation_test.go` (`fedSecretPath` :100), `pkg/plan/federation_test.go`
- Modify: `internal/operator/kind/binding.schema.json` (spec.properties, `federation`), `internal/operator/kind/binding.kind.hcl:22-25` (exactly one of three), `internal/operator/spec.go` (`BindingSpec` :48, `Validate` :206-310, `secretRefs` :261, `GitOpsBinding` :389-436), `pkg/plan/types.go` (`GitOpsBinding` :729, `IsSource` :946), `pkg/plan/gitops.go` (`validateBinding` :287-414)
- Modify: `doc/security.md:125-128`, `doc/multi-region.md:112-115`, `CHANGELOG.md`
- Test: `internal/operator/spec_test.go`, `pkg/plan/gitops_test.go`

**Interfaces:**
- Consumes: the Exact values for the token secret.
- Produces:
  - `operator.FederationSpec{TrustedKeys []string \`json:"trusted_keys"\`; Adopt bool \`json:"adopt,omitempty"\`}` and `BindingSpec.Federation *FederationSpec`;
  - `config.GitOpsBinding.Federation *config.GitOpsFederation{TrustedKeys []string; Adopt bool}`;
  - `func (b *GitOpsBinding) IsFederation() bool`;
  - `func federationBindingSecretPath() string` returns `/v1/secret/gitops/federation/token?namespace=norca-system`.

- [ ] **Step 1: Write the failing tests:**
  - **The engine** writes and reads the token at the new path (update the four `TestFederationBindingToken*`).
  - **The plan** refuses a bootstrap secret at `gitops/federation/token` of `norca-system`.
  - **`TestBindingSpec_Federation`**, table-driven:
    - a spec with `federation{trusted_keys: [<PEM>]}` and `tokens.default = "gitops/federation/token"` in `norca-system`, named `federation`, is valid;
    - two sources: refused;
    - a name other than `federation`: refused;
    - a namespace other than `norca-system`: refused;
    - no trusted key, or a key that does not parse with `sign.ParsePublicKey`: refused;
    - a `tokens.scoped` entry: refused;
    - `values` or `region` set: refused (the region file and the own region are the package's).
- [ ] **Step 2: Run, verify they fail.**
- [ ] **Step 3: Implement.** Update the three docs: the new secret path, and that the binding applies the package.
- [ ] **Step 4: Run** the deployer suite in the container. Expect PASS.
- [ ] **Step 5: Commit** "federation: the binding's token lives under gitops/federation, the Binding takes a federation source".

### Task O2: The federation head and run

**Files:**
- Create: `internal/gitops/federation.go` (head, run, verification), `internal/gitops/federation_test.go`
- Modify: `internal/gitops/reconciler.go` (`PollOnce` :1035-1041, `ReconcileBinding` :510/:635), `internal/gitops/stack.go` (`StackRun` :237, `stackRequest` :287, `Run` :549-602, `isolationFor` :665), `internal/gitops/source.go:123` (`BindingSource`)
- Test fixtures: `internal/gitops/fake_test.go` (`fakeNorca` answers for `/v1/federation/current` and `/v1/federation/package/<name>`)

**Interfaces:**
- Consumes:
  - `api` types `FederationCurrent` and `FederationPointer`;
  - `fedpackage.Read`;
  - `rigger.Engine.LoadStackFiles`;
  - `(*rigger.Stack).Digest`;
  - `sign.VerifyStatement`, `sign.ParsePublicKey`;
  - O1's `GitOpsBinding.Federation`.
- Produces:
  - `func (r *Reconciler) federationHead(ctx context.Context, client APIClient, b *config.GitOpsBinding) (string, error)`, which returns the revision (Exact values);
  - `func ParseFederationRevision(rev string) (epoch, version uint64, ok bool)`;
  - `func (r *Runner) runFederation(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions) (*Result, error)`;
  - `StackRun.Federation bool`, `.PruneGuarded bool`, `.FederationObject string`, sent as the S1 request fields.

- [ ] **Step 1: Write the failing tests** against `fakeNorca`:
  - **`TestFederationRun_Applies`:** a pointer at 1.2 and a signed package (made in the test with `sign` and `fedpackage.Write`).
    - The request carries `Files`, the `regions/eu.vars.hcl` content as `Values`, `Federation: true`, `FederationObject: "1.2-<digest>"`, `Adopt` from the spec and the region from the client.
    - The revision is `e1.v2-<12 hex>`.
  - **`TestFederationRun_RefusesLowerPair`:** with `LastAppliedCommit = e2.v1-…`, a pointer at 1.9 fails with "not greater than the applied pair". Nothing is sent, and `LastGoodCommit` is unchanged.
  - **`TestFederationRun_BadSignature`:** a key not in `trusted_keys` fails, and so does a signature over another pair. Nothing is sent.
  - **`TestFederationRun_DigestMismatch`:** an archive edited after signing fails.
  - **`TestFederationRun_NoIsolationCheck`:** no `GET /v1/rigger/info` is asked (C7).
  - **`TestFederationRun_FailoverRerun`:** a run left `Applying` by a lost lease is re-run once by the next leader, with the same revision and one apply request.
- [ ] **Step 2: Run, verify they fail.**
- [ ] **Step 3: Implement.**
  - The head is cheap: `Current` only.
  - The run fetches the package, verifies the digest and the signature against the pointer, extracts the stack archive into `Files`, and reads `regions/<region>.vars.hcl` from it.
  - The pair order is checked against `ParseFederationRevision(st.LastAppliedCommit)` before any request.
- [ ] **Step 4: Run** `go test ./internal/gitops/ -count=1` in the container. Expect PASS.
- [ ] **Step 5: Commit** "norca-gitops: a binding of kind federation fetches, verifies and applies the package".

### Task O3: The run starts on the `Federation` event

**Files:**
- Modify: `internal/operator/controller.go` (`Sources` :199, a second source beside `loopSource`)
- Create: `internal/operator/federation_source.go`
- Test: `internal/operator/federation_source_test.go` (with `controller/fake`)

**Interfaces:**
- Consumes: `controller.EventSource{SourceName, Topics, Map}` (`controller/owner.go:139-166`); `api.TopicFederation`; `rec.ScheduleTrigger(name, triggerPoll, nil)`.
- Produces: `func federationEvents(c *Controller) controller.Source`. It maps every `FederationPointerChanged` and `FederationOriginPromoted` to a poll of the binding `federation`.

- [ ] **Step 1: Write the failing tests:**
  - **`TestFederationWatch_TriggersPoll`:** `fake.Backend.Publish` of a `FederationPointerChanged` makes the reconciler poll `federation` within 2 s.
  - **`TestFederationWatch_FallsBackToPoll`:** with the event stream failing, the regular poll interval still finds a new pointer. A `Package` read that fails is a retryable failure that keeps `LastGoodCommit`.
- [ ] **Step 2: Run, verify they fail.**
- [ ] **Step 3: Implement.** No binding `federation`: the event is ignored.
- [ ] **Step 4: Run** `go test ./internal/operator/ -count=1` with `-race`. Expect PASS.
- [ ] **Step 5: Commit** "norca-gitops: a federation pointer event starts the binding's run".

### Task O4: The first run plans, the region applies or prunes the held

**Files:**
- Modify: `internal/gitops/reconciler.go` (C2 in `ReconcileBinding`), `internal/gitops/status.go` (`BindingStatus` :42: `Held []string`, `TakesOver string`), `internal/operator/spec.go` (`PruneGuardedRequest`), `internal/operator/controller.go` (`keep` :324-355 serves it), `cmd/norca-deployer/gitops.go:999-1050` and `cmd/norca-deployer/gitops_object.go:260` (`--prune-guarded`)
- Modify: `doc/gitops-operator.md`, `doc/multi-region.md` (plan first, adopt, prune-guarded)
- Test: `internal/operator/controller_test.go` (with `testCluster`), `cmd/norca-deployer/gitops_object_test.go`

**Interfaces:**
- Consumes: O2's run and the S3 plan fields (`Change.Held`, `ReleasePlan.TakesOver`).
- Produces:
  - `BindingSpec.PruneGuardedRequest string` (`json:"prune_guarded_request,omitempty"`);
  - `Status.PruneGuardedRequestServed string`;
  - `BindingStatus.Held []string` (each `"<kind>/<ns>/<name>: <reason>"`) and `BindingStatus.TakesOver string`.

- [ ] **Step 1: Write the failing tests:**
  - **`TestFederationBinding_FirstRunPlans`:**
    - A new binding with `mode = "apply"` runs plan-only. The phase is `OutOfSync`, and `TakesOver` lists the unowned namespace.
    - A sync request applies; `adopt = true` comes from the spec.
    - The next pointer applies by itself.
  - **`TestFederationBinding_PlanOnlyMode`:** every version stops at the plan until a sync.
  - **`TestFederationBinding_PruneGuarded`:** an apply whose plan holds resources reports them in `Held`. `--prune-guarded` (the spec field) runs once with `PruneGuarded: true`, and `Held` empties.
  - **`TestGitOpsSync_PruneGuardedFlag`:** the flag writes `spec.prune_guarded_request` by check-and-set. It is refused for a binding that is not of kind federation.
- [ ] **Step 2: Run, verify they fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the operator, gitops and cmd tests in the container. Expect PASS.
- [ ] **Step 5: Commit** "norca-gitops: a federation binding plans first, and a region prunes held resources on request".

### Task O5: `status` shows the binding; the deployer writes it

**Files:**
- Modify: `internal/federation/status.go:21` and `internal/federation/client.go:20` (an object read), `cmd/norca-federation/main.go:321`
- Modify: `pkg/plan/types.go` (`Federation` :383-412: `TrustedKeys []string`, `ApplyMode string`, `Adopt bool`), `pkg/plan/federation.go` (validation), `internal/engine/federation.go` (`applyFederationBindingObject`), `internal/engine/runner.go:1124-1136` (the step after the token)
- Modify: `examples/federation/{eu,us,ap}.hcl` (trusted keys, the `rigger` release of `norca/norca-gitops`), `examples/federation/README.md`, `examples/federation_test.go`, `doc/configuration.md`, `doc/multi-region.md`
- Test: `internal/federation/status_test.go`, `pkg/plan/federation_test.go`, `internal/engine/federation_test.go`

**Interfaces:**
- Consumes: O1's spec shape.
- Produces:
  - `func (r *Runner) applyFederationBindingObject(cli *remoteCLI) error`. It does a check-and-set `PUT /v1/object/gitops.norca.io/Binding/federation?namespace=norca-system` with `federation.trusted_keys` (file contents), `adopt`, `policy.mode` from `apply_mode`, and `tokens.default = "gitops/federation/token"`. It is a no-op when there are no trusted keys.
  - `FederationAPI.Binding(ctx) (*BindingView, error)`.

- [ ] **Step 1: Write the failing tests:**
  - **`TestStatus_ShowsBinding`:** the output has lines `Binding: OutOfSync`, `Applied: e1.v2-…`, `Error: …` and `Held: namespace/team: namespace`.
  - **A missing object** prints `Binding: none`.
  - **The plan:**
    - a trusted key file that does not exist or does not parse is an error naming the file;
    - `apply_mode = "x"` is an error.
  - **The engine:**
    - the object is written once, with the expected body;
    - an unchanged second apply writes nothing;
    - with no trusted keys nothing is written.
  - **The example renders** with the keys.
- [ ] **Step 2: Run, verify they fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the deployer suite and the guard. Expect PASS.
- [ ] **Step 5: Commit** "federation: the deployer writes the binding, status shows it".

---

## Part L: the lab (norca-lab repository)

### Task L1: Case `federation`

**Files:**
- Create: `cases/federation/{eu,us,ap}.yaml.tmpl` (regional mode, `federation.origin`, `regions`, `cidrs`, shared CA, the `norca-gitops` release, `trusted_keys`), `cases/federation/package/` (the example package), `cases/federation/README.md`
- Create: `labctl/federation.go` (`verifyFederation…` steps)
- Modify: `labctl/main.go:972-1008` (dispatch), `run-tests.ps1` (`ValidateSet` :432, VMs :993, the case body after the `multiregion` body :1121-1164, the `norca-gitops` build :893-911, `norcaEnv` reading `management-token-<region>`)

**Interfaces:**
- Consumes: the deployer's regional mode, `norca-federation`, and the operator binary in `artifacts/gitops-operator`.
- Produces: `labctl verify -case federation-{publish,heal,move}`.

- [ ] **Step 1: Write the case.**
  - nt-r1 is `eu` (the origin), nt-r2 is `us` and nt-r3 is `ap`, one server each.
  - The token files are kept unencrypted for the lab (no master key), so `origin check` can read them.
- [ ] **Step 2: Write the checks.**
  - **`federation-publish`:** `norca-federation publish` with a lab key. The pointer is seen in every region within 10 s, and the binding of every region reaches `InSync` at that revision after its first-run plan and a sync.
  - **`federation-heal`:** stop `eu`'s server, change the namespace's description by hand in `us`, and the binding heals it from its last version. Start `eu` again.
  - **`federation-move`:** move the origin to `us` (re-render and apply the three plans). `origin check` passes, a publish on `us` applies everywhere, then move back to `eu` (D1), and a publish there applies everywhere.
- [ ] **Step 3: Run** `.\run-tests.ps1 -Cases federation`. It must pass. Rebuild `artifacts/norca_linux_amd64` from the worktree first (lab memory), and keep within 24 vCPU.
- [ ] **Step 4: Commit** "lab: case federation, three regions applying one package".

---

## After the tasks

- Final whole-branch review on the most capable model, per repository, then one fix wave.
- **norca-doc:**
  - turn the "planned" notes of `federation/applying.md`, `federation/_index.md` and `federation/deployer-and-rigger.md` into the built behaviour;
  - resync the deployer pages;
  - leave capacity, advice, registry notices and DNS weighting marked as planned.
- **Design:** mark the F3 row done, with the commits.
- **Memory:** the federation F2 plan memory gets an F3 block; the state memory gets the merge line.
