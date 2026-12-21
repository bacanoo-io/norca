<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Drain-based rebalancer, phase 1: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** the opt-in `migrate { rebalance, rebalance_scope }`, the placement hint of R13, and a leader-only rebalancer (default off, with a dry run) that drains one lightly used node per pool x datacenter through the normal node endpoints, under its own system identity, and gives the node back to the pool.

**Architecture:** a new server package `norca/norca/rebalancer` holds three parts. `snapshot.go` turns a state snapshot into a model of the pool x datacenter units (CPU MHz, memory MB, pins, opt-in). `planner.go` is a pure function over one unit; its fit test is an interface that phase 3 replaces with the scheduler's feasibility checks. `rebalancer.go` is the controller: `Reconcile(ctx, StateReader)` supervises, restores and starts drains, and keeps a `Status` for the phase 2 status API. The server glue (`norca/norca/rebalancer_server.go`) gives it a system identity like the built-in autoscaler, an applier on `Node.UpdateDrain` and `Node.UpdateEligibility`, and the leader-published topic `Rebalance`. The scheduler gets one change: the replacement of an allocation whose `DesiredTransition` carries `MigrateDatacenter` or `MigrateNode` is placed only on matching nodes. The node drainer sets `MigrateDatacenter` itself, in the update that sets `Migrate = true`, when the drain is the rebalancer's and its scope (or the group's) is `datacenter`. No allocation endpoint changes.

**Tech Stack:** Go 1.27, go-msgpack codec (codecgen v1.1.5 through `norca/scripts/codecgen.sh`), `github.com/hashicorp/go-metrics`, go-memdb state snapshots. Deployer: Go and the plan YAML/HCL. Docs: Hugo. Lab: labctl and `run-tests.ps1`.

**Spec:** `E:\orchestrate\norca\design\rebalancer.md`: sections 2, 4 (R1-R13), 5 and "Phase 1: opt-in and the rebalancer core (default off)" in section 8. The spec already carries the decisions listed in "Decisions" at the end of this plan. Tasks cite them as "Decision n".

**Grounding:** every path and line below is of norca `c603a1ef1` (origin/main), norca-deployer `b758bdb`, norca-doc `36f56e7` and norca-lab `ddd6f5d` (origin/main of each). Local checkouts of `main` may be behind; read through the worktrees.

## Global Constraints

- **House rules.** Read `E:\orchestrate\wt\rebal1\norca\.superpowers\sdd\rebalancer-phase1-plan\house-rules.md` first. It prevails over this plan where they differ.
- **Worktrees and branch.** Work only in `E:\orchestrate\wt\rebal1\norca`, `E:\orchestrate\wt\rebal1\norca-doc`, `E:\orchestrate\wt\rebal1\norca-deployer` and `E:\orchestrate\wt\rebal1\norca-lab`, on branch `feat/rebalancer-phase1`, based on origin/main. Never push and never merge: the controller pushes after review, and only on the user's word.
- **Commits.** `git commit -s` with the trailer `Source-Rule: independent-development` (new feature) or `Source-Rule: independent-fix` (fixes), then `Co-Authored-By: <your own model> <noreply@anthropic.com>`. Fix commits name the failing check, the cause, why the fix works, and carry a "Manually reviewed:" line. Stage files by name, never `git add -A`. Never skip hooks.
- **Source.** Norca's own tree, Go docs and third-party library docs only. No Nomad code or docs newer than v1.6.5, no web research on Nomad, no audit outputs.
- **Tests.** Run in the Linux test container through `$TEMP/dt.sh`, from Git Bash: `dt.sh <worktree> <command...>`. It mounts the worktree (the repo root) at `/src`, works in `/src/norca` (the module root), and runs the command as given. All `go test` paths in this plan are relative to that module root.
  - The usual form: `DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/rebal1/norca go test -race ./norca/rebalancer/`.
  - `DT_BUILD=0` skips the agent build that `dt.sh` otherwise runs first (`go build -o /tmp/bin/norca .`). Leave it out only for tests that need the binary.
  - Defaults: `DT_CPUS=12`, `DT_CI=1` (the `CI` environment variable), `DT_IMAGE=norca-gotest:1.27-bookworm`.
  - The separate modules: `go test -C api ...`, `go test -C jobspec2 ...`, `go test -C ../rigger/cli ...`.
  - A run takes at most 5 minutes. Go TLS tests run only in the container, because the workstation intercepts TLS.
- **CPU budget.** At most 24 vCPU for lab VMs plus test containers together (`DT_CPUS=8` while a lab runs). The lab has 11 VMs of 2 vCPU; never start all of them. The case `rebalance` uses 6.
- **Codecs.** A task that adds fields or types to `norca/norca/structs` regenerates `structs.generated.go` with `generate.sh` (codecgen v1.1.5 from PATH, through `scripts/codecgen.sh`), in the container:
  `DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/rebal1/norca bash -c 'export PATH=$PATH:$(go env GOPATH)/bin; command -v codecgen >/dev/null || go install github.com/hashicorp/go-msgpack/codec/codecgen@v1.1.5; cd norca/structs && bash generate.sh'`.
  It then runs the guard `go test ./norca/structs/ -run TestGeneratedCodec_CoversStructTypes`, with and without `-tags codegen_generated`. The workflow `generated.yml` fails on a stale file. `client/structs` is not touched in phase 1.
- **Metrics.** Use `github.com/hashicorp/go-metrics` (R1). Keys start with `rebalancer` and are `[]string` literals, because `TestMetricFamilies` (`helper/telemetry/names_test.go`) reads them from the source and fails on a family missing from its table. The family row goes into the commit that first emits it (Task 8).
- **Events.** Every state change publishes an event, tested with a subscription. The drain itself publishes the `Node` events of the FSM. The decisions go on the topic `Rebalance`.
- **Exact values (spec 2.3, 2.4, R2, R12).** Copy these verbatim.
  - Settings with their defaults: `enabled = false`, `dry_run = false`, `interval = "5m"`, `max_concurrent_drains = 1`, `drain_timeout = "1h"`, `fragmentation_threshold = 0.5`, `min_improvement = 0.1`, `max_candidate_utilization = 0.4`, `max_target_utilization = 0.85`, `node_cooldown = "6h"`, `node_pools = []`, `min_pool_nodes = 3`, `cancel_on_blocked_evals = true`, `after_drain = "eligible"` (`"eligible"`/`"ineligible"`), `scope = "datacenter"` (`"datacenter"`/`"region"`).
  - The identity: `AccessorID: "rebalancer"`, with the policy `node { policy = "write" }`.
  - Node meta: `norca.rebalance.protect = "true"`.
  - Drain meta: `norca.rebalance` = `"true"`, `norca.rebalance.reason`, `norca.rebalance.fragmentation` (for example `"0.652->0.565"`), `norca.rebalance.scope`, `norca.rebalance.cancel_reason`.
  - Metrics: `norca.rebalancer.fragmentation` (gauge, labels `node_pool`, `datacenter`), `norca.rebalancer.drains_started`, `drains_canceled`, `drains_restored` (counters), and `norca.rebalancer.reconcile`.
  - The drain: `Deadline = 0` and `IgnoreSystemJobs = true`.
- **Text rules.** Code, commits and docs are in English. Docs never mention moving from Nomad, never claim Nomad API compatibility, never link `norca/design`, and never contain the words "clean room".
- **Go work** loads cc-skills-golang (golang-how-to first) in every worker.
- **CHANGELOG.** Entries under `## Unreleased` -> `FEATURES:` in `norca/CHANGELOG.md`.
- **Not in phase 1.** The UI parts of spec 5.2 (placement panel row, client page drain origin, `lastDrain` model fragment, UiProd, `ui-design-review.md`) belong to phase 2. So do the status RPC/API/CLI, `norca node status` with `LastDrain`, and the manual node move. Phase 3 brings the feasibility fit, `trigger = "blocked"` and `norca alloc move`. The node scaler is not touched.

## Review Focus

1. **An operator changes the eligibility of a rebalanced node while or after it drains.** Expected: the rebalancer does not restore it. This also holds when the node's events (at most `MaxRetainedNodeEvents` = 10) no longer hold the drain-complete event. Test: Task 8, `TestReconcile_RestoreRespectsOperator`, with three cases: marked ineligible during the drain, marked eligible and then ineligible after it, and the completion event pushed out by 10 later events.
2. **Leadership flaps during a pass.** Expected: `SetLeader(false)` returns only after the pass has ended, the pass makes no write after its context is cancelled, and two passes never run at once. Test: Task 8, `TestRebalancer_SetLeaderFalseWaitsForPass`, with an applier that blocks on its first call.
3. **A job turns `rebalance` off in a new version while its allocations still run the old one.** Expected: the node is no candidate at once. The reverse (old version off, new on) is no candidate either. Test: Task 7, `TestBuildView_OptInBothVersions`.
4. **A drain that is not the rebalancer's carries the rebalancer's meta** (anyone with `node:write` can set `norca.rebalance = "true"`). Expected: the drain is never supervised, cancelled or restored, and it counts against `max_concurrent_drains`. Test: Task 8, `TestReconcile_IgnoresForeignDrains`.
5. **A drain that is not the rebalancer's must never hold allocations in a datacenter.** That includes an operator drain that sets `norca.rebalance.scope = "datacenter"` in its meta, a drain of a group with `rebalance_scope = "datacenter"`, and a drain with ACLs off (`AccessorID` empty). Expected: the drainer sets only `Migrate = true`, exactly as before. Test: Task 4, the operator rows of `TestMigrateTransition`, and `TestDrainer_RebalanceHint/operator`.

---

### Task 1: The opt-in and the hint fields: API, structs, codec, parsers, conversion

**Files:**
- Modify: `norca/api/tasks.go:343-402`. `MigrateStrategy` gains:
  - `Rebalance *bool`, tagged `mapstructure:"rebalance" hcl:"rebalance,optional"`;
  - `RebalanceScope *string`, tagged `mapstructure:"rebalance_scope" hcl:"rebalance_scope,optional"`.
  `Canonicalize` sets `Rebalance` to `false` when nil and leaves `RebalanceScope` nil. `Merge` copies both when non-nil. `Copy` stays a value copy.
- Modify: `norca/api/allocations.go:550-558`. `DesiredTransition` gains `MigrateDatacenter *string` and `MigrateNode *string`.
- Modify: `norca/norca/structs/structs.go`:
  - `MigrateStrategy` (6822) gains `Rebalance bool` and `RebalanceScope string`;
  - `MigrateStrategy.Validate` (6842) checks the scope;
  - `DefaultMigrateStrategy` (6833) keeps `Rebalance` false;
  - `DesiredTransition` (10813) gains `MigrateDatacenter *string` and `MigrateNode *string`, and `Merge` (10838) merges them field by field.
- Create: `norca/norca/structs/rebalance.go`, with the constants and helpers listed under Interfaces.
- Modify: `norca/jobspec/parse.go:472-477`. Add `"rebalance"` and `"rebalance_scope"` to the valid keys of `parseMigrate`.
- Modify: `norca/command/agent/job_endpoint.go:1064-1071`. Copy both fields, nil-safe (an uncanonicalized `Rebalance` nil is false).
- Regenerate: `norca/norca/structs/structs.generated.go`.
- Test: `norca/api/tasks_test.go`, `norca/norca/structs/structs_test.go`, `norca/jobspec/parse_test.go` and a new fixture `norca/jobspec/test-fixtures/migrate-rebalance.hcl`, `norca/jobspec2/parse_test.go`, `norca/command/agent/job_endpoint_test.go`, `rigger/cli/norcaapi/jobdecoder_test.go`.

**Interfaces:**
- Produces, in `norca/norca/structs/rebalance.go`:
  - `const RebalanceScopeDatacenter = "datacenter"`, `RebalanceScopeRegion = "region"`;
  - `const RebalancerAccessorID = "rebalancer"`;
  - `const NodeMetaRebalanceProtect = "norca.rebalance.protect"`;
  - `const DrainMetaRebalance = "norca.rebalance"`, `DrainMetaRebalanceReason = "norca.rebalance.reason"`, `DrainMetaRebalanceFragmentation = "norca.rebalance.fragmentation"`, `DrainMetaRebalanceScope = "norca.rebalance.scope"`, `DrainMetaRebalanceCancelReason = "norca.rebalance.cancel_reason"`.
- Produces, helpers:
  - `func (tg *TaskGroup) AllowsRebalance() bool`: true only for `tg.Migrate != nil && tg.Migrate.Rebalance`; nil-safe.
  - `func (tg *TaskGroup) RebalanceNarrowed() bool`: `tg.Migrate.RebalanceScope == "datacenter"`.
  - `func (j *Job) AllowsRebalance(group string) bool`: `j` is a service job and its group `group` allows rebalancing; false for a nil job or a missing group.
  - `func (j *Job) RebalanceNarrowed(group string) bool`: the group `group` of `j` narrows the scope; false for a nil job or a missing group.
  - `func (a *Allocation) AllowsRebalance() bool`: `a.Job.AllowsRebalance(a.TaskGroup)`, the version the allocation runs.
  - `func (a *Allocation) RebalanceNarrowed(current *Job) bool`: `a.Job.RebalanceNarrowed(a.TaskGroup) || current.RebalanceNarrowed(a.TaskGroup)`. Either version narrows; `current` may be nil.
  - `func RebalanceHintApplies(scope string, narrowed bool) bool`: `scope == RebalanceScopeDatacenter || narrowed`. The one definition of the hint rule (R13): the drainer (Task 4), the planner (Task 6) and the snapshot (Task 7) call it and these helpers, and never restate the rule.
  - `func (d *DesiredTransition) MigrateHint() (datacenter, node string)`: the values, `""` for a nil pointer. Nothing in phase 1 writes a pointer to `""`; nothing clears a hint (Decision 5).

- [ ] **Step 1: Write the failing tests.**
  - `TestMigrateStrategy_CanonicalizeRebalance` (api): an empty strategy gives `Rebalance` `false` and `RebalanceScope` nil. Merging `{Rebalance: true}` with `{RebalanceScope: "datacenter"}` gives both.
  - `TestTaskGroup_Canonicalize_MigrateRebalanceInherited` (api): job `migrate { rebalance = true }`, a group without migrate, a group with `rebalance_scope = "datacenter"` and a group with `rebalance = false`. Canonicalized, they give `true/nil`, `true/"datacenter"` and `false/nil`.
  - `TestMigrateStrategy_ValidateRebalanceScope` (structs): `""`, `"datacenter"` and `"region"` pass. `"zone"` fails with `RebalanceScope must be "datacenter" or "region", not "zone"`.
  - `TestDesiredTransition_MergeKeepsMigrateHint` (structs): `{MigrateDatacenter: "dc1"}` merged with the drainer's `{Migrate: true}` keeps `"dc1"` and sets Migrate. A single transition `{Migrate: true, MigrateDatacenter: "dc1"}` (the drainer's, Task 4) merged into an empty one carries both.
  - `TestAllocation_AllowsRebalance` (structs): a service alloc with an opted-in group gives true. A batch job gives false, a group without migrate false, and a nil `Job` false.
  - `TestJob_RebalanceHelpers` (structs): `AllowsRebalance` and `RebalanceNarrowed` on a nil job and on a missing group give false. `Allocation.RebalanceNarrowed(current)` is true when only the alloc's version narrows, when only `current` does, and false when neither does or `current` is nil and the alloc's version does not.
  - `TestRebalanceHintApplies` (structs): `("datacenter", false)` true, `("region", true)` true, `("region", false)` false.
  - `TestParse` (jobspec): a new row for `migrate-rebalance.hcl` (a service job with job-level `rebalance = true`, group `api` with `rebalance_scope = "datacenter"`, group `cache` with `rebalance = false`). It expects those pointers in the api job.
  - `TestParse_MigrateRebalance` (jobspec2): the same HCL decodes to the same values.
  - `TestJobs_ApiTgToStructsTG_MigrateRebalance` (command/agent): `Rebalance: true` and `RebalanceScope: "datacenter"` survive the conversion. A nil `RebalanceScope` gives `""`.
  - `TestJobDecoder_MigrateRebalance` (rigger/cli/norcaapi): a job block with `migrate { rebalance = true }` decodes to `Migrate.Rebalance == true`.
- [ ] **Step 2: Run them and see them fail** (unknown fields; jobspec v1 says `invalid key: rebalance`).
- [ ] **Step 3: Implement the fields, helpers, keys and conversion** as listed under Files.
- [ ] **Step 4: Regenerate the codec** and run the guard, with and without `-tags codegen_generated`.
- [ ] **Step 5: Run the tests.** `go test -C api -run "Migrate|TaskGroup_Canonicalize" .`, `go test ./norca/structs/ -run "MigrateStrategy|DesiredTransition|AllowsRebalance|RebalanceHelpers|RebalanceHintApplies|GeneratedCodec"`, `go test ./jobspec/ -run TestParse`, `go test -C jobspec2 -run TestParse_MigrateRebalance .`, `go test ./command/agent/ -run TestJobs_ApiTgToStructsTG`, `go test -C ../rigger/cli ./norcaapi/ -run TestJobDecoder`, plus golangci-lint v2.15.0 on `rigger/cli`. All pass.
- [ ] **Step 6: Commit:** "jobs: the migrate opt-in rebalance and rebalance_scope, and the placement hint fields of DesiredTransition".

### Task 2: Registration warnings, the diff, and `job status -verbose`

**Files:**
- Create: `norca/norca/job_endpoint_hook_rebalance.go`, with `type jobRebalanceHook struct{}` implementing `jobValidator` (`Name() == "rebalance"`, `Validate(*structs.Job) ([]error, error)`): warnings only, never an error.
- Modify: `norca/norca/job_endpoint.go:106-123`. Register `jobRebalanceHook{}` after `jobDisruptionHook`.
- Modify: `norca/norca/structs/rebalance.go`, adding `func (tg *TaskGroup) RebalancePins() []string`. The hook here and the snapshot of Task 7 share it.
- Modify: `norca/command/job_status.go:404`. Add `c.outputRebalance(job)` after `outputDisruptionBudgets`, only with `-verbose`, in a new `norca/command/job_status_rebalance.go`. The CLI works on `*api.Job`: it reads `Migrate.Rebalance` and `Migrate.RebalanceScope` of each canonicalized api group itself, and `command` imports no `structs` helper.
- Test: `norca/norca/job_endpoint_hook_rebalance_test.go`, `norca/norca/structs/rebalance_test.go`, `norca/norca/structs/diff_test.go`, `norca/command/job_status_test.go`.

`diff.go` needs no change: `Migrate` is diffed already (`diff.go:336-340`; Decision 4). The new fields appear as primitive fields of the `Migrate` object diff.

**Interfaces:**
- Consumes: Task 1's `TaskGroup.AllowsRebalance` (in the hook only; the CLI reads the api fields).
- Produces: `func (tg *TaskGroup) RebalancePins() []string`. It returns, in this order, the ones that apply: `"static ports"` (group or task network `ReservedPorts`), `"devices"`, `"host volumes"`, and `"a sticky ephemeral disk that does not migrate"`. `ephemeral_disk { migrate = true }` is no pin (phases 4 and 5).

- [ ] **Step 1: Write the failing tests.**
  - `TestJobRebalanceHook_Warnings`, a table of groups with `rebalance = true`. Each row gives exactly one warning, which starts with `group "<name>": migrate.rebalance`:
    - `count = 1` and no `disruption` block: `with count = 1 and no disruption budget: a rebalance stops the only allocation before its replacement runs`;
    - `ephemeral_disk { sticky = true }` without `migrate`: `with a sticky ephemeral disk that does not migrate: the rebalancer never moves this group` (Decision 10);
    - a static port (group network `ReservedPorts`, or a task network's): `with static ports: the rebalancer never moves this group`;
    - a device request: `with devices: the rebalancer never moves this group`;
    - a host volume: `with host volumes: the rebalancer never moves this group`.
    A group with `rebalance = false` and `count = 1` gives none. A group with `rebalance = true`, `count = 3` and no pins gives none.
  - `TestTaskGroupDiff` in `diff_test.go`, a new row: `Migrate.Rebalance` false -> true and `RebalanceScope` "" -> "datacenter" give an edited `Migrate` object with the fields `Rebalance` (`"false"` -> `"true"`) and `RebalanceScope` (`""` -> `"datacenter"`). Update the contextual rows that print a full `Migrate` object to carry the two new fields.
  - `TestJobStatusCommand_RebalanceVerbose`: with `-verbose`, a job with group `api` opted in (scope `datacenter`) and group `cache` not opted in prints `Rebalancing` and the line `api    allowed (scope: datacenter)`, and nothing for `cache`. Without `-verbose` there is no `Rebalancing` header.
  - `TestTaskGroup_RebalancePins`: one row per pin, a group with two pins lists both in the order above, and a group with `ephemeral_disk { migrate = true }` has none.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** `RebalancePins`, the hook (one warning per pin, from `RebalancePins`), its registration and the CLI section.
- [ ] **Step 4: Run** `go test ./norca/ -run "JobRebalanceHook|JobEndpoint_Register"`, `go test ./norca/structs/ -run "TestTaskGroupDiff|RebalancePins"`, `go test ./command/ -run TestJobStatusCommand`. They pass.
- [ ] **Step 5: Commit:** "jobs: warnings for rebalance opt-ins that move badly or never, and the opt-in in job status -verbose".

### Task 3: The placement hint in the scheduler (R13)

**Files:**
- Modify: `norca/scheduler/stack.go:38-43`. `SelectOptions` gains `NodeFilter func(*structs.Node) bool` and `NodeFilterName string`.
- Modify: `norca/scheduler/stack.go:135`. `GenericStack.Select` handles `NodeFilter` before `PreferredNodes`. It filters `s.source.nodes` and `options.PreferredNodes`, and selects on the subset with a copy of the options that has `NodeFilter` nil. It restores the source nodes. When nothing is found, it records every excluded node with `s.ctx.Metrics().FilterNode(node, options.NodeFilterName)` after the nested select (that select resets the metrics).
- Create: `norca/scheduler/migrate_hint.go`, with `func migrateHintFilter(prev *structs.Allocation) (func(*structs.Node) bool, string)`.
- Modify: `norca/scheduler/generic_sched.go:676`. After `getSelectOptions`, set `selectOptions.NodeFilter, selectOptions.NodeFilterName = migrateHintFilter(prevAllocation)`.
- Test: `norca/scheduler/generic_sched_migrate_hint_test.go`, `norca/scheduler/stack_test.go`.

The filter applies inside the job's own nodes (`setNodes`: ready nodes of the job's `datacenters` and pool), so the hint is a hard filter beside `datacenters`. The `SystemStack` ignores `NodeFilter`, because system allocations are never moved. The hint is read from the previous allocation only. The new allocation is built fresh (`generic_sched.go:735-757`), so the hint is not carried over.

**Interfaces:**
- Consumes: Task 1's `DesiredTransition.MigrateHint()`.
- Produces: `migrateHintFilter(nil)` and a previous allocation without a hint return `(nil, "")`. The `MigrateNode` filter is `node.ID == hint`, named `migrate hint: node <id>`. The `MigrateDatacenter` filter is `node.Datacenter == hint`, named `migrate hint: datacenter <dc>`. With both set, both must hold.

- [ ] **Step 1: Write the failing tests** (harness of `generic_sched_test.go`, `mock.Node`, `mock.Job`, the drain set-up of `TestServiceSched_NodeDrain`).
  - `TestGenericStack_Select_NodeFilter`: with 3 nodes and a filter that admits only `n2`, `n2` is selected. With a filter that admits none, the result is nil and the metrics hold `ConstraintFiltered["migrate hint: datacenter dc9"] == 3`.
  - `TestServiceSched_MigrateHint_Datacenter`: a job with `datacenters = ["dc1", "dc2"]` and nodes in both. The draining node is in `dc1`, and its alloc has `{Migrate: true, MigrateDatacenter: "dc1"}`. The replacement is on a `dc1` node, also when a `spread` on `${node.datacenter}` prefers `dc2`.
  - `TestServiceSched_MigrateHint_Node`: `MigrateNode` = the ID of the third node. The replacement is on it.
  - `TestServiceSched_MigrateHint_Infeasible`: `MigrateDatacenter: "dc2"` with no ready `dc2` node. No placement happens, the stop is backed out (the alloc keeps running), a blocked evaluation is created, and the failed group metric names `migrate hint: datacenter dc2`. The back-out is existing scheduler behaviour; this test is the one that proves it holds for a hinted migration.
  - `TestServiceSched_MigrateHint_NotCarriedOver`: the replacement's `DesiredTransition.MigrateHint()` returns `("", "")`. This is a regression guard: it cannot fail on the code as written, because the replacement is built fresh (`generic_sched.go:735-757`). Its comment says so. It needs no other work.
  - `TestServiceSched_MigrateHint_PreferredNodeFiltered`: with `ephemeral_disk { migrate = true }`, a preferred previous node outside the hint is not chosen.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the code listed under Files.
- [ ] **Step 4: Run** `go test -race ./scheduler/ -run "MigrateHint|GenericStack_Select|ServiceSched_NodeDrain"`. It passes.
- [ ] **Step 5: Commit:** "scheduler: place the replacement of an allocation only where its migrate hint allows".

### Task 4: The drainer sets the hint of a rebalance drain (R13, Decision 1)

**Files:**
- Modify: `norca/norca/structs/rebalance.go`, adding `func (n *Node) RebalanceDrainScope() string`. No field changes, so no codec run.
- Create: `norca/norca/drainer/migrate_hint.go`, with `func migrateTransition(node *structs.Node, alloc *structs.Allocation, current *structs.Job) *structs.DesiredTransition`.
- Modify: `norca/norca/drainer/drainer.go:399-408` (`drainAllocs`):
  - copy `n.state` under `n.l.RLock()` (the store `flush` sets, 211-224) and release the lock before any lookup. Confirm in `SetEnabled`/`flush` (193-224) that `n.l` is never held while a batch is awaited, so the timer goroutine cannot deadlock with a disable;
  - per allocation, look up its node (`NodeByID`, once per node ID) and its current job (`JobByID`, once per job), and use `migrateTransition(node, alloc, current)` instead of the bare `&structs.DesiredTransition{Migrate: pointer.Of(true)}`;
  - when the store is nil, a lookup fails, or the node is gone, use the bare transition and log at debug. The hint never blocks or delays a drain.
  The deadline path (`handleDeadlinedNodes`, 249-270) goes through the same `batchDrainAllocs`/`drainAllocs`, so it follows the same rule. A rebalance drain has no deadline anyway.
- Test: `norca/norca/drainer/migrate_hint_test.go`, `norca/norca/structs/rebalance_test.go`, `norca/norca/drainer_int_test.go`.

`Alloc.UpdateDesiredTransition` is not changed: no rebalancer secret there, no new audit (Decision 1). The hint is written only together with `Migrate = true`, so an allocation that a cancelled drain did not reach never carries one, and no cancel has to clear it (Decision 5).

**Interfaces:**
- Consumes: Task 1's `RebalancerAccessorID`, `DrainMetaRebalanceScope`, `Allocation.RebalanceNarrowed(current)`, `RebalanceHintApplies` and the `DesiredTransition` fields; Task 3's scheduler filter reads the result. The hint rule is not restated here: it is Task 1's `RebalanceHintApplies`.
- Produces:
  - `func (n *Node) RebalanceDrainScope() string`: `n.LastDrain.Meta["norca.rebalance.scope"]` when `n.DrainStrategy != nil`, `n.LastDrain != nil` and `n.LastDrain.AccessorID == "rebalancer"`; `""` otherwise (no drain, an operator drain, a drain with ACLs off and no rebalancer secret). Nil-safe.
  - `migrateTransition`: always `Migrate = true`. With `scope := node.RebalanceDrainScope()`, it adds `MigrateDatacenter = node.Datacenter` exactly when `scope != ""` and `structs.RebalanceHintApplies(scope, alloc.RebalanceNarrowed(current))`. It never sets `MigrateNode` (phase 3).

- [ ] **Step 1: Write the failing tests.**
  - `TestNode_RebalanceDrainScope` (structs): a draining node with `LastDrain{AccessorID: "rebalancer", Meta: {norca.rebalance.scope: "region"}}` gives `"region"`. The same `LastDrain` with `DrainStrategy` nil gives `""`, `AccessorID "ops"` gives `""`, and a nil node gives `""`.
  - `TestMigrateTransition` (drainer), a table on a node in `dc1`. Every row has `Migrate == true`.
    - rebalance drain, scope `datacenter`, group not narrowed: `MigrateDatacenter == "dc1"`;
    - rebalance drain, scope `region`, group not narrowed: no hint;
    - rebalance drain, scope `region`, group narrowed in the alloc's version: `"dc1"`;
    - rebalance drain, scope `region`, group narrowed only in `current`: `"dc1"`;
    - operator drain (`AccessorID "ops"`) with meta `norca.rebalance.scope = "datacenter"` and a narrowed group: no hint (Review Focus 5);
    - drain with `AccessorID ""` (ACLs off, not the rebalancer) and a narrowed group: no hint;
    - rebalance drain, scope `datacenter`, `current` nil (job purged): `"dc1"`, read from `alloc.Job` only.
  - `TestDrainer_RebalanceHint` (package norca, the `TestServer` harness and `allocClientStateSimulator` of `TestDrainer_Simple_ServiceOnly`). A service job with `datacenters = ["dc1", "dc2"]`, count 2, and groups `free` and `narrow` (`rebalance_scope = "datacenter"`), both opted in. Nodes: `n1` and `n2` in `dc1`, `n3` in `dc2`; the allocations start on `n1`. The drain of `n1` is written straight to `srv.State()` with `UpdateNodeDrain(..., drainMeta, accessor)`, because Task 9's identity does not exist yet. Sub-tests, each waiting until every alloc of `n1` has `DesiredTransition.Migrate`:
    - `datacenter`: accessor `"rebalancer"`, scope `datacenter`. Every alloc of `n1` has `MigrateDatacenter == "dc1"`, and every replacement runs on `n2`.
    - `region`: accessor `"rebalancer"`, scope `region`. The `narrow` allocs have `"dc1"`, the `free` allocs none.
    - `operator`: accessor `"ops"`, the same meta as `datacenter`. No alloc has a hint (Review Focus 5).
  - Subscribe to `structs.TopicAllocation` before the drain. The `AllocationUpdateDesiredStatus` events of the drained allocs carry the hint (the existing drainer event, now with the new fields).
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the code listed under Files.
- [ ] **Step 4: Run** `go test -race ./norca/drainer/ -run "MigrateTransition|Drainer"`, `go test ./norca/structs/ -run RebalanceDrainScope` and `go test -race ./norca/ -run "TestDrainer_"`. They pass. The existing `TestDrainer_*` tests are unchanged and pass.
- [ ] **Step 5: Commit:** "drainer: hold the replacements of a rebalance drain in their datacenter".

### Task 5: The settings: the agent block, its validation and the server config

**Files:**
- Create: `norca/norca/rebalancer/config.go`, with `Config`, `DefaultConfig`, `Copy` and `Validate`.
- Create: `norca/command/agent/config_rebalancer.go`. `RebalancerConfig` is the HCL block: `Enabled *bool`, `DryRun *bool`, `Interval string`, `MaxConcurrentDrains *int`, `DrainTimeout string`, `FragmentationThreshold *float64`, `MinImprovement *float64`, `MaxCandidateUtilization *float64`, `MaxTargetUtilization *float64`, `NodeCooldown string`, `NodePools []string`, `MinPoolNodes *int`, `CancelOnBlockedEvals *bool`, `AfterDrain string`, `Scope string`, and `ExtraKeysHCL []string \`hcl:",unusedKeys" json:"-"\``. Each field's hcl key is the key of spec 2.4. The file also has `Copy`, `Merge` (later file wins field by field) and `toServerConfig() (*rebalancer.Config, error)`.
- Modify: `norca/command/agent/config.go`:
  - `ServerConfig` gets `Rebalancer *RebalancerConfig \`hcl:"rebalancer"\`` after `MetricsStore` (754);
  - `Copy` (809);
  - `Merge` (2233).
- Modify: `norca/command/agent/config_norca_blocks.go`:
  - `norcaServerBlocks` (25-57) gets `rebalancer *rebalancer.Config`;
  - `convertNorcaServerBlocks` (106-117) calls `s.Rebalancer.toServerConfig()` and wraps its error as `invalid server rebalancer configuration: %w`.
- Modify: `norca/command/agent/agent.go:634`, `conf.Rebalancer = norcaBlocks.rebalancer`.
- Modify: `norca/norca/config.go`. `Config` gets `Rebalancer *rebalancer.Config` beside `Autoscaler` (510-511), and `DefaultConfig` sets `rebalancer.DefaultConfig()` (733).
- Modify: `norca/command/agent/testdata/basic.hcl` and `basic.json` (a full `rebalancer` block), and `config_parse_test.go` (`basicConfig`, line 24).
- Test: `norca/norca/rebalancer/config_test.go`, `norca/command/agent/config_rebalancer_test.go`.

Durations stay strings in the agent block and are parsed in `toServerConfig`, as in `AutoscalerConfig.toServerConfig`. So `durationConversionMap` needs no entries. Unknown keys are reported through `ExtraKeysHCL` (`helper.UnusedKeys` recurses into the block). The reload needs no new agent code: `command.go:1117` converts the new file with `convertServerConfig`, and Task 9 hands `newConfig.Rebalancer` to the rebalancer.

**Interfaces:**
- Produces: `rebalancer.Config{Enabled, DryRun bool; Interval time.Duration; MaxConcurrentDrains int; DrainTimeout time.Duration; FragmentationThreshold, MinImprovement, MaxCandidateUtilization, MaxTargetUtilization float64; NodeCooldown time.Duration; NodePools []string; MinPoolNodes int; CancelOnBlockedEvals bool; AfterDrain, Scope string}`.
- Produces: `const AfterDrainEligible = "eligible"`, `AfterDrainIneligible = "ineligible"`.
- Produces: `func DefaultConfig() *Config`, with the defaults of the Global Constraints.
- Produces: `func (c *Config) Validate() error`, which returns `errors.Join` of every error, in the order of the table of spec 2.4. One message template per rule, verbatim (Task 11 copies these texts; durations print with `time.Duration.String`, floats with `%g`):
  1. `rebalancer.interval must be greater than 0, not <d>`;
  2. `rebalancer.max_concurrent_drains must be at least 1, not <n>`;
  3. `rebalancer.drain_timeout must be greater than 0, not <d>`;
  4. `rebalancer.<key> must be between 0 and 1, not <v>`, for `fragmentation_threshold`, `min_improvement`, `max_candidate_utilization` and `max_target_utilization`, in that order;
  5. `rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not <c> >= <t>`;
  6. `rebalancer.node_cooldown must not be negative, not <d>`;
  7. `rebalancer.min_pool_nodes must be at least 2, not <n>`;
  8. `rebalancer.after_drain must be "eligible" or "ineligible", not "<v>"`;
  9. `rebalancer.scope must be "datacenter" or "region", not "<v>"`.
  A duration that does not parse fails in `toServerConfig` with `rebalancer.<key> can't parse time duration <s>`.

- [ ] **Step 1: Write the failing tests.**
  - `TestConfig_Defaults`: `DefaultConfig()` equals the Global Constraints values (`Interval` 5m, `DrainTimeout` 1h, `NodeCooldown` 6h, ...).
  - `TestConfig_Validate`: each of these fails with its exact template text from Interfaces:
    - `interval = 0`;
    - `max_concurrent_drains = 0`;
    - each ratio at `-0.1` and `1.1`;
    - `max_candidate_utilization = 0.85` with `max_target_utilization = 0.85`;
    - `min_pool_nodes = 1`;
    - `node_cooldown = -1s`;
    - `drain_timeout = 0` (Decision 12);
    - `after_drain = "delete"`;
    - `scope = "zone"`.
    A config with three faults lists them in table order on every run.
  - `TestConfig_ParseRebalancer`: `server { rebalancer { enabled = true dry_run = true interval = "30s" fragmentation_threshold = 0.6 node_pools = ["web"] scope = "region" } }` parses. `toServerConfig` gives those values and the defaults elsewhere.
  - `TestConfig_ParseRebalancer_UnknownKey`: `rebalancer { intervall = "1m" }` fails with an error naming `intervall`.
  - `TestConfig_ParseRebalancer_NoBlock`: a `server` block without `rebalancer` converts to `DefaultConfig()` (`Enabled false`): `toServerConfig` on a nil `*RebalancerConfig` returns the defaults.
  - `TestConfig_MergeRebalancer`: a second file with `dry_run = false` and `min_improvement = 0` overrides the first file's `true` and `0.2` (pointers, so 0 and false are real values).
  - `TestConfig_ParseRebalancer_BadDuration`: `interval = "5x"` fails with `rebalancer.interval can't parse time duration 5x`.
  - `TestConfig_Parse` and `TestConfig_ParseMerge` with the updated `basic.hcl`/`basic.json`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the files listed under Files.
- [ ] **Step 4: Run** `go test ./norca/rebalancer/ -run Config` and `go test ./command/agent/ -run "Rebalancer|TestConfig_Parse|TestConfig_Merge"`. They pass.
- [ ] **Step 5: Commit:** "command/agent: the server block rebalancer".

### Task 6: The planner, a pure package

**Files:**
- Create: `norca/norca/rebalancer/model.go`, with the model types under Interfaces.
- Create: `norca/norca/rebalancer/planner.go`.
- Test: `norca/norca/rebalancer/planner_test.go`.

**Interfaces:**
- Produces, the model:
  - `type Resources struct{ CPU, MemoryMB int64 }`.
  - `type Node struct { ID, Name, Datacenter, Pool string; Capacity, Used Resources; Allocs []*Alloc; NotCandidate string; Raw *structs.Node }`. `Capacity` is the total minus the reserved resources. `NotCandidate` is the snapshot's reason, and such a node may still receive allocations.
  - `type Alloc struct { ID, Namespace, JobID, Group string; Resources Resources; Stays bool; Narrow bool; Datacenters []string; Raw *structs.Allocation }`. `Stays` covers system and CSI-plugin allocations. `Datacenters` holds the job's `datacenters`.
  - `type Unit struct { Pool, Datacenter string; Scope string; Nodes []*Node }`. `Datacenter` is `"*"` with the region scope.
- Produces, the planner:
  - `type Frag struct{ CPU, Memory float64 }`, with `func (f Frag) Max() float64`.
  - `func Fragmentation(nodes []*Node) Frag`: per dimension `1 - max_i free / sum_i free`, and 0 when the sum is 0. Free is `Capacity - Used`, floored at 0.
  - `type Fitter interface { Fits(a *Alloc, target *Node) bool }`. Phase 3 replaces it with the scheduler's feasibility. The planner owns target selection and updates `target.Used` on its working copy.
  - `type ResourceFit struct{ MaxTargetUtilization float64 }`: fits when, in both dimensions, `Used + a <= MaxTargetUtilization * Capacity`.
  - `type Move struct{ AllocID, TargetNodeID string }`.
  - `type Plan struct { NodeID, NodeName, NodePool, Datacenter, Scope string; Before, After Frag; Improvement, Utilization float64; Moves []Move; Hints map[string]string }`. `Hints` maps an alloc ID to the datacenter it is held in: the planner's expectation of what the drainer sets (Task 4), for the status and the simulation. The controller writes no hint.
  - `type Skip struct{ NodePool, Datacenter, NodeID, Reason string }`.
  - `type Planner struct{ Config *Config; Fit Fitter }`. A nil `Fit` means `ResourceFit{Config.MaxTargetUtilization}`.
  - `func (p *Planner) Plan(u *Unit) (*Plan, []Skip)`.
  - `func (p *Planner) Evaluate(u *Unit, candidate *Node) (*Plan, string)`: one candidate, which phase 2's manual move reuses. A non-empty string is the refusal.
  - `func Improvement(before, after Frag) float64`.

The algorithm is spec 2.2 steps 2-6, with these decisions:
- **Threshold:** skip the unit with `fragmentation %.3f below threshold %.3f` when `Fragmentation(u.Nodes).Max() < FragmentationThreshold`.
- **Utilization:** of a node, `max(Used.CPU/Capacity.CPU, Used.MemoryMB/Capacity.MemoryMB)`.
- **Candidates:** a node is no candidate when its `NotCandidate` is set, when its utilization is above `MaxCandidateUtilization`, or when it has no allocation that does not stay. Candidates are taken by utilization ascending, then node ID.
- **Simulation:** move the allocations that do not stay. Order them by memory desc, CPU desc, then ID. For each, the targets are the other nodes of the unit that `Fit.Fits`. With the region scope, a target must be in the alloc's `Datacenters` (`structs.Node.IsInAnyDC` semantics on `Raw`), and, when `Narrow`, in the candidate's datacenter. Best fit: the least memory left after the move, then the least CPU left, then node ID.
- **Expected state:** with `after_drain = "eligible"` the candidate stays in the unit with only its staying allocations. With `"ineligible"` it is removed.
- **Acceptance (Decision 3):**
  - `"eligible"` needs `Improvement(before, after) >= MinImprovement`, where `Improvement = max(before.CPU-after.CPU, before.Memory-after.Memory)`, and no dimension may grow (`after.CPU <= before.CPU && after.Memory <= before.Memory`), as the spec's step 5 says. A growing dimension is the skip `fragmentation would grow`, checked first.
  - `"ineligible"` needs `after.CPU <= before.CPU && after.Memory <= before.Memory`.
- **Hints:** a move gets the hint of the candidate's datacenter when `structs.RebalanceHintApplies(u.Scope, a.Narrow)` (Task 1's one definition, which the drainer also uses). So with the datacenter scope every move gets it, and with the region scope only the moves of `Narrow` allocations.
- **Skip reasons** (stable wording, used in events):
  - `not a candidate: <NotCandidate>`;
  - `utilization %.2f above max_candidate_utilization %.2f`;
  - `no allocation to move`;
  - `allocation <id> fits no other node`;
  - `expected improvement %.3f below min_improvement %.3f`;
  - `fragmentation would grow`.

- [ ] **Step 1: Write the failing tests** (nodes built by a helper `node(id, dc, capCPU, capMem, allocs...)`).
  - `TestFragmentation`:
    - all free on one node gives `{0, 0}`;
    - 4 nodes with 1000/1000 free each give `{0.75, 0.75}`;
    - no free capacity gives `{0, 0}`;
    - CPU spread evenly over 4 nodes and memory free on one node only give `{0.75, 0}`, with `Max() == 0.75`.
  - `TestPlan_BelowThreshold`: F 0.4 with a threshold of 0.5 gives no plan and the skip `fragmentation 0.400 below threshold 0.500`.
  - `TestPlan_CandidateOrder`: two candidates with utilization 0.30 and 0.20 give a plan for the 0.20 node. At equal utilization, the lower ID wins.
  - `TestPlan_ImprovementPerDimension`, the case of Decision 3:
    - 4 nodes of capacity 2000 MHz / 2000 MB. `n1..n3` each hold one staying (system) allocation of 200/700, so they have no allocation to move and `n4` is the only candidate. `n4` holds two movable allocations of 100/350 (utilization 0.35);
    - `before = {0.75, 0.75}` and `after = {0.722, 0.615}` (±0.001);
    - both moves go to `n1` (equal fit, then node ID; the second move fits `n1` best);
    - with `MinImprovement 0.1` the plan is accepted (improvement 0.135, from memory). F alone drops only 0.028, which shows why acceptance is per dimension.
  - `TestPlan_ImprovementGrows`, the "none grows" half of Decision 3, `after_drain = "eligible"`, capacity 2000/2000 everywhere:
    - `n1` holds a staying 100/900, `n2` and `n3` each a staying 1000/1300, and `n4` a staying 700/0 plus one movable 100/800 (utilization 0.40, the only candidate; `n2` and `n3` cannot take 800 MB);
    - `before = {0.627, 0.676}`, `after = {0.647, 0.459}` (±0.001): memory drops 0.216, CPU grows 0.020;
    - the move goes to `n1`, and the plan is refused with `fragmentation would grow`.
    - With `after_drain = "ineligible"` the same unit gives `after = {0.526, 0.588}` and is accepted.
  - `TestPlan_RespectsMaxTargetUtilization`: a move that would fill the only target to 0.9 is refused with `allocation <id> fits no other node`.
  - `TestPlan_IneligibleMode`: the candidate leaves the unit. A plan whose `after` grows in one dimension is refused with `fragmentation would grow`.
  - `TestPlan_StayingAllocs`: a system allocation stays. It counts in the candidate's `Used` after the plan and is not in `Moves`. A node with only system allocations gives `no allocation to move`.
  - `TestPlan_RegionScopeTargets`: unit scope `region` with nodes in `dc1` and `dc2`:
    - an alloc whose job allows only `dc1` never goes to `dc2`;
    - a `Narrow` alloc on a `dc1` candidate stays in `dc1`, and only it gets a hint (`"dc1"`);
    - an unnarrowed alloc may go to `dc2` and gets no hint.
  - `TestPlan_DatacenterScopeHints`: every move has the hint of the candidate's datacenter.
  - `TestPlan_FitterIsReplaceable`: a `Fitter` that refuses node `n2` gives moves that avoid `n2`.
  - `TestPlan_NotCandidateStillTarget`: a protected node (`NotCandidate: "protected"`) receives a move and is never planned. Its skip reason is `not a candidate: protected`.
  - `TestPlan_Deterministic`: the same unit with its nodes shuffled gives the same plan 20 times.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** `model.go` and `planner.go`. Neither file imports anything from the server or state packages: only `structs`.
- [ ] **Step 4: Run** `go test -race ./norca/rebalancer/ -run "Fragmentation|Plan"`. It passes.
- [ ] **Step 5: Commit:** "norca/rebalancer: the planner of a drain per pool and datacenter".

### Task 7: The snapshot: units, scope rules, pins and opt-in from the state

**Files:**
- Create: `norca/norca/rebalancer/snapshot.go`.
- Test: `norca/norca/rebalancer/snapshot_test.go`, with a real `state.TestStateStore(t)` and `mock.Node`/`mock.Job`/`mock.Alloc`.

**Interfaces:**
- Consumes: Task 1's `Job.AllowsRebalance(group)`, `Allocation.AllowsRebalance()`, `Allocation.RebalanceNarrowed(current)` and the meta constants; Task 2's `RebalancePins`; Task 6's model types.
- Produces: `type StateReader interface`, met by `*state.StateStore` and `*state.StateSnapshot` (Decision 7):
  - `Nodes(memdb.WatchSet) (memdb.ResultIterator, error)`;
  - `AllocsByNode(memdb.WatchSet, string) ([]*structs.Allocation, error)`;
  - `EvalsByJob(memdb.WatchSet, string, string) ([]*structs.Evaluation, error)`;
  - `LatestDeploymentByJobID(memdb.WatchSet, string, string) (*structs.Deployment, error)`;
  - `JobByID(memdb.WatchSet, string, string) (*structs.Job, error)`;
  - `NodePoolByName(memdb.WatchSet, string) (*structs.NodePool, error)`;
  - `SchedulerConfig() (uint64, *structs.SchedulerConfiguration, error)`;
  - `CustomObjects(memdb.WatchSet, string, string, string, state.SortOption) (memdb.ResultIterator, error)`;
  - `CSIVolumeByID(memdb.WatchSet, string, string) (*structs.CSIVolume, error)`.
- Produces: `type View struct { Units []*Unit; Skips []Skip; Draining int; Measured map[[2]string]Frag; Nodes []*structs.Node }`. `Measured` is keyed by pool x datacenter, for the gauge, and is measured in every scope.
- Produces: `func BuildView(s StateReader, cfg *Config, now time.Time) (*View, error)`.

The rules of spec 2.2 step 1, step 3 and R4, read from the state:
- **Schedulable:** `node.Ready()`.
- **Draining:** a node with `DrainStrategy != nil`, counted region-wide in `Draining` (R7).
- **Unit skips** (skip reasons in quotes):
  - a pool not in `NodePools` (when that is set): `node pool not in node_pools`;
  - fewer schedulable nodes than `MinPoolNodes`: `%d schedulable nodes, fewer than min_pool_nodes %d`;
  - an effective scheduler algorithm of `spread` (`schedConfig.WithNodePool(pool).EffectiveSchedulerAlgorithm()`): `the pool uses the spread algorithm`;
  - a pool x datacenter covered by a `norca.io/NodeGroup` object that is not deleting and whose `spec.enabled` is not `false` (`spec.pool`, `spec.datacenter`, as `autoscaler/nodegroup_policy.go:104-123` reads them; with the region scope, any datacenter of the pool covered skips the pool): `covered by node group <name>`;
  - a node of the unit draining: `node <id> of the unit is draining`.
- **NotCandidate reasons**, in this fixed order; the first that applies is the node's reason. Each check runs over all the node's allocations, visited by alloc ID, before the next check starts:
  1. `protected` (meta `norca.rebalance.protect = "true"`);
  2. `in cooldown until <RFC3339>`: `LastDrain.AccessorID == "rebalancer"` and `LastDrain.Meta["norca.rebalance"] == "true"` and `now < LastDrain.StartedAt + NodeCooldown`;
  3. `job <ns>/<job> has an active deployment` (`LatestDeploymentByJobID(...).Active()`);
  4. `a sysbatch allocation runs` (Decision 9);
  5. `allocation <id> of <ns>/<job> group <g> is pinned: <pin>`, from `tg.RebalancePins()` plus these pins:
     - a CSI volume request with access mode `single-node-*`, or one whose volume has `Topologies` or `RequestedTopologies`;
     - `distinct_hosts` or `distinct_property` at job, group or task level;
     - a `Separate` or `Colocate` with `Required`;
     - client status `unknown`;
  6. `allocation <id> of <ns>/<job> group <g> does not allow rebalancing`: `alloc.AllowsRebalance()` or `current.AllowsRebalance(alloc.TaskGroup)` (`JobByID`) is false, or the job is gone (Review Focus 3). Staying (system, plugin) allocations are skipped before this check, so they never give it.
- **Allocations:** only non-terminal allocations count in `Used` and in `Allocs`. `Stays` is `Job.Type == system || Job.IsPlugin()`. `Narrow` is `alloc.RebalanceNarrowed(current)` (Task 1; either version narrows).

- [ ] **Step 1: Write the failing tests.**
  - `TestBuildView_UnitsPerPoolAndDatacenter`: nodes in `default/dc1` (3), `default/dc2` (3) and `web/dc1` (3) give 3 units. With `scope = "region"` they give 2 units (`default/*`, `web/*`). `Measured` has 3 keys in both cases.
  - `TestBuildView_UnitSkips`: one sub-test per unit skip reason above, each with its exact text. The NodeGroup case is a stored custom object `norca.io/NodeGroup` with `spec = {pool: "default", datacenter: "dc1", max: 3}`. A second object with `enabled: false` does not skip.
  - `TestBuildView_DrainingCountsEverywhere`: an operator drain in pool `web` counts in `Draining` and skips only `web/dc1`.
  - `TestBuildView_Pins`: one sub-test per pin of R4, each making the node `NotCandidate` with its reason. A pinned node still appears as a target.
  - `TestBuildView_OptInBothVersions` (Review Focus 3): the alloc runs version 0 (opted in) and the current version 1 is not. The node is `does not allow rebalancing`. The reverse is too. Both opted in makes the node a candidate.
  - `TestBuildView_Cooldown`: `LastDrain{AccessorID: "rebalancer", Meta: {norca.rebalance: "true"}, StartedAt: now-1h}` with `NodeCooldown 6h` gives `in cooldown until ...`. With `AccessorID: "operator"`, no cooldown applies.
  - `TestBuildView_ProtectedAndDeployment`: the protected meta and an active deployment each give their reason.
  - `TestBuildView_SysbatchAndSystem`: a running sysbatch alloc gives `a sysbatch allocation runs`. A system alloc is `Stays` and is no reason.
  - `TestBuildView_ReasonOrder`: a node that is protected, has an active deployment and a pinned alloc reports `protected`. Without the meta it reports the deployment. With two pinned allocs, the lower alloc ID is named. A node with a sysbatch alloc and a not-opted-in service alloc reports `a sysbatch allocation runs`.
  - `TestBuildView_Capacity`: `Capacity` is `NodeResources` minus `ReservedResources` (`ComparableResources` minus `ComparableReservedResources`). `Used` sums `ComparableResources()` of the non-terminal allocs.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** `snapshot.go`.
- [ ] **Step 4: Run** `go test -race ./norca/rebalancer/ -run BuildView`. It passes.
- [ ] **Step 5: Commit:** "norca/rebalancer: read the units, pins and opt-ins from a state snapshot".

### Task 8: The controller: Reconcile, the drain life cycle, events, metrics, status

**Files:**
- Create: `norca/norca/structs/rebalance_event.go`, with `TopicRebalance`, the event types and `RebalanceEvent` (under Interfaces).
- Create: `norca/norca/rebalancer/rebalancer.go`, with the controller, its loop, `Reconcile` and `Status`.
- Regenerate: `norca/norca/structs/structs.generated.go`.
- Modify: `norca/helper/telemetry/names.go:12-24`, adding the line `rebalancer  the rebalancer on the leader: norca.rebalancer.*`; in `names_test.go:29-39`, add `"rebalancer": {"norca/rebalancer/"}`. This commit is the first to emit the family, and `TestMetricFamilies` fails on a family missing from its table.
- Test: `norca/norca/rebalancer/rebalancer_test.go`. It uses a real state store, a fake `Applier` that records the calls and applies them to the store through `UpdateNodeDrain` (with accessor `"rebalancer"`) and `UpdateNodeEligibility`, and a fake `Publish`.

**Interfaces:**
- Produces, in structs:
  - `const TopicRebalance Topic = "Rebalance"`;
  - the event types `TypeRebalancePlanned = "RebalancePlanned"`, `TypeRebalanceSkipped = "RebalanceSkipped"`, `TypeRebalanceStarted = "RebalanceStarted"`, `TypeRebalanceCanceled = "RebalanceCanceled"` (Decision 13) and `TypeRebalanceRestored = "RebalanceRestored"`;
  - `type RebalanceEvent struct { Time time.Time; NodePool, Datacenter, NodeID, NodeName, Scope string; Fragmentation, ExpectedFragmentation, Utilization float64; Allocs []string; Reason string; DryRun bool }`.
- Produces, the controller's dependencies:
  - `type Applier interface { StartDrain(nodeID string, meta map[string]string) error; CancelDrain(nodeID string, meta map[string]string) error; MarkEligible(nodeID string) error }`. It writes no allocation: the drainer sets the hint (Task 4, Decision 1).
  - `type Deps struct { Snapshot func() (StateReader, error); Applier Applier; Publish func(eventType string, ev *structs.RebalanceEvent); Now func() time.Time }`.
- Produces, the controller:
  - `func New(logger hclog.Logger, cfg *Config, deps *Deps) (*Rebalancer, error)`: a nil `deps.Now` defaults to `time.Now`; a nil `deps.Snapshot` or `deps.Applier` is an error (`rebalancer: Deps.Snapshot is required`, `rebalancer: Deps.Applier is required`). A nil `Publish` publishes nothing;
  - `func (r *Rebalancer) SetLeader(leader bool)`;
  - `func (r *Rebalancer) SetConfig(cfg *Config)`;
  - `func (r *Rebalancer) Reconcile(ctx context.Context, s StateReader) (*Status, error)`;
  - `func (r *Rebalancer) Status() *Status`: a copy, nil before the first pass.
- Produces, the status data for phase 2's `Operator.RebalancerStatus`:
  - `type Status struct { Enabled, DryRun bool; Scope string; LastPass time.Time; LastPassDuration time.Duration; LastError string; Fragmentation []UnitFragmentation; Plans []*Plan; Skips []Skip; SkipsDropped int; Drains []DrainStatus; Cooldowns []Cooldown }`. `Skips` holds at most `maxStatusSkips = 1000` entries, in their stable order; `SkipsDropped` counts the rest;
  - `type UnitFragmentation struct { NodePool, Datacenter string; Frag }`;
  - `type DrainStatus struct { NodeID, NodeName string; StartedAt time.Time; Meta map[string]string }`;
  - `type Cooldown struct { NodeID string; Until time.Time }`.

A pass, in the order of spec 2.3:
1. **Supervise.** The own drains are the draining nodes with `LastDrain.AccessorID == "rebalancer"` and `LastDrain.Meta["norca.rebalance"] == "true"` (Review Focus 4). For each:
   - with `CancelOnBlockedEvals`, a job that has an allocation on the node (any status, not system or sysbatch) and a `blocked` evaluation created at or after `DrainStrategy.StartedAt` gives the reason `blocked evaluation of job <ns>/<job>`;
   - `now - DrainStrategy.StartedAt > DrainTimeout` gives the reason `drain_timeout <d> exceeded`.

   To cancel: `CancelDrain` runs with the full `LastDrain.Meta` plus `norca.rebalance.cancel_reason`, because the state store replaces the meta whole (`state_store.go:1294-1297`). The pass publishes `RebalanceCanceled` and increments `drains_canceled`. Allocations the drainer already marked keep `Migrate` and their hint, as after any cancelled drain; the others never got one (Decision 5).
2. **Restore.** With `AfterDrain == "eligible"`, a node is restored when every one of these holds:
   - `DrainStrategy == nil`;
   - `LastDrain.Status == complete`, `AccessorID == "rebalancer"` and meta `norca.rebalance == "true"`;
   - the node is ineligible;
   - its events hold a `Drain` event with message `drainer.NodeDrainEventComplete` (import the constant, do not copy the text) at or after `LastDrain.StartedAt`;
   - no `Cluster` event with message `structs.NodeEligibilityEventEligible` or `structs.NodeEligibilityEventIneligible` comes after `LastDrain.StartedAt`. This is the rule of `client/drain.go` `selfDrainRestore`.

   Then the pass calls `MarkEligible`, publishes `RebalanceRestored` and increments `drains_restored`. Otherwise it publishes nothing and keeps the reason in the skips (Review Focus 1). `LastDrain.StartedAt` is truncated to the second, so an operator eligibility event in the same second blocks the restore: the safe direction. A node whose completion event was pushed out of its events (at most 10) stays ineligible and shows only as a skip, as R9 and Review Focus 1 want.
3. **Measure, plan, start.**
   - It sets the gauge per `View.Measured` key, runs `Planner.Plan` per unit and publishes `RebalancePlanned` for each plan. It publishes `RebalanceSkipped` only for a skip whose (key, reason) pair was not in the previous pass, so an unchanged skip is not repeated every interval (R10: events for state changes). The memory of the previous pass is reset whenever the loop starts (leadership, `SetConfig`), so the first pass publishes every skip.
   - It sorts the plans by `Improvement` desc, then pool, datacenter and node ID.
   - It starts plans while `View.Draining + started < MaxConcurrentDrains`; the rest get the skip `max_concurrent_drains reached`. Each start is one `StartDrain` with this meta (the drainer derives the hint from `norca.rebalance.scope`, Task 4):
     - `norca.rebalance`: `"true"`;
     - `norca.rebalance.reason`: `pool <p>, datacenter <dc>, fragmentation <before.Max %.3f> -> <after.Max %.3f>, utilization <%.2f>, <n> allocations`;
     - `norca.rebalance.fragmentation`: `fmt.Sprintf("%.3f->%.3f", before.Max(), after.Max())`;
     - `norca.rebalance.scope`: the unit's scope.

     After a successful `StartDrain` it publishes `RebalanceStarted` and increments `drains_started`.
- **Every write** is preceded by `if ctx.Err() != nil { return }` (R8).
- **Dry run:** nothing is written, every event carries `DryRun: true`, and no counter but the gauge and `reconcile` changes. A reload that turns `dry_run` on while a rebalance drain runs therefore also stops its cancel and its restore (spec 2.0: nothing is written). Say so in the doc comment of `Rebalancer` and of `Config.DryRun`.
- **Events:** `Key` is the node ID, or `<pool>/<datacenter>` for a skip without a node, and `FilterKeys` are `[pool, datacenter]`.
- **Metrics:**
  - `metrics.SetGaugeWithLabels([]string{"rebalancer", "fragmentation"}, ...)`, labels `node_pool`, `datacenter`;
  - `metrics.IncrCounter([]string{"rebalancer", "drains_started"}, 1)` (and `drains_canceled`, `drains_restored`);
  - `metrics.MeasureSince([]string{"rebalancer", "reconcile"}, start)`.
- **The loop:**
  - It runs only while leader and `Enabled` ("Off: no goroutine, no metric"): a `time.Ticker` of `Interval`, and on each tick `Deps.Snapshot()` and then `Reconcile`.
  - `SetLeader(false)` and `SetConfig` with `Enabled false` cancel the context and wait on the done channel *after* releasing the lock (R8).
  - `SetConfig` with another config restarts the loop.

- [ ] **Step 1: Write the failing tests.**
  - `TestReconcile_DryRunWritesNothing`: a fragmented unit with one candidate. The applier gets no call, `RebalancePlanned` has `DryRun: true`, the node is not draining, and `Status().Plans` holds the plan.
  - `TestReconcile_StartsDrain`: the applier gets exactly one call, `StartDrain(n, meta)`, with the four meta keys (`norca.rebalance.scope = "datacenter"`). `norca.rebalance.fragmentation` matches `^\d\.\d{3}->\d\.\d{3}$`. `RebalanceStarted` is published. Only the call's arguments are asserted: the fake writes the drain itself, so the `DrainStrategy` on the node is Task 9's assertion.
  - `TestReconcile_MaxConcurrentDrains`: an operator drain elsewhere and `MaxConcurrentDrains 1`: no start, and the skip `max_concurrent_drains reached`. With `2`, the best plan of two starts.
  - `TestReconcile_CancelOnBlockedEval`: after the start, a `blocked` eval of a moved job is stored. The next pass calls `CancelDrain` with meta `norca.rebalance.cancel_reason = "blocked evaluation of job default/<job>"` (and the start keys kept), and publishes `RebalanceCanceled`. With `CancelOnBlockedEvals false`, nothing happens. A blocked eval created before `StartedAt` is ignored.
  - `TestReconcile_CancelOnTimeout`: `Now` 61 minutes after the start, with `DrainTimeout 1h`: the reason is `drain_timeout 1h0m0s exceeded`. A pass right after starts nothing on that node (`in cooldown until ...`).
  - `TestReconcile_RestoreAfterCompletion`: completing the drain like the drainer (`BatchUpdateNodeDrain` with an event of message `drainer.NodeDrainEventComplete`) leads the next pass to `MarkEligible(n)` and `RebalanceRestored`. With `AfterDrain "ineligible"`, nothing happens. Tests that inject `Now` stamp every `NodeEvent.Timestamp` and `LastDrain.StartedAt` from it, never from the wall clock.
  - `TestReconcile_RestoreRespectsOperator` (Review Focus 1): the three cases of Review Focus 1 give no `MarkEligible`.
  - `TestReconcile_IgnoresForeignDrains` (Review Focus 4): a drain with `AccessorID "ops"` and meta `norca.rebalance = "true"` is never cancelled after `DrainTimeout`, never restored after completion, and counts as draining.
  - `TestReconcile_ContextCancelledBeforeWrite`: a context cancelled by the fake `Publish` of `RebalancePlanned` leaves the applier without calls.
  - `TestReconcile_Metrics` (not parallel; an `InmemSink` as the go-metrics global, restored after the test): after a pass the sink holds `norca.rebalancer.fragmentation` with labels `node_pool=default`, `datacenter=dc1`, `norca.rebalancer.reconcile`, and `norca.rebalancer.drains_started` = 1.
  - `TestRebalancer_SetLeaderFalseWaitsForPass` (Review Focus 2): `MaxConcurrentDrains = 2` and two units with one plan each, so the pass would make two `StartDrain` calls. The applier blocks on the first call until released. The test calls `SetLeader(false)` in a goroutine: it has not returned while the call blocks, and returns after the release. Exactly one `StartDrain` call is made in total (R8).
  - `TestReconcile_SkipEventsOnChange`: two passes over the same state publish each `RebalanceSkipped` once. Protecting one more node between them publishes only its new skip. After `SetLeader(false)` and `SetLeader(true)` the first pass publishes every skip again.
  - `TestReconcile_StatusSkipsCapped`: 1001 skips give 1000 in `Status().Skips` and `SkipsDropped == 1`.
  - `TestNew_Deps`: `New` with `Deps{Snapshot, Applier, Publish}` (no `Now`) runs a pass without a panic; `New` without `Snapshot` or without `Applier` returns the error texts above.
  - `TestRebalancer_OffRunsNothing`: `Enabled false` with `SetLeader(true)`: no `Snapshot` call within 3 intervals.
  - `TestRebalancer_StatusIsCopy`: changing the returned `Status` does not change the next `Status()`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** `rebalance_event.go` and `rebalancer.go`. Regenerate the codec and run the guard.
- [ ] **Step 4: Run** `go test -race -count=3 ./norca/rebalancer/`, `go test ./helper/telemetry/ -run TestMetricFamilies` and the codec guard with and without `-tags codegen_generated`. They pass.
- [ ] **Step 5: Commit:** "norca/rebalancer: the controller that starts, supervises and restores rebalance drains".

### Task 9: Server glue: the system identity, the applier, the topic, the leader

**Files:**
- Create: `norca/norca/rebalancer_server.go`, modelled on `autoscaler_server.go`:
  - `rebalancerACLPolicy = \`node { policy = "write" }\``;
  - `rebalancerACLToken = &structs.ACLToken{AccessorID: structs.RebalancerAccessorID, Name: "Built-in rebalancer", Type: structs.ACLClientToken}`, with `rebalancerACL` resolved once;
  - `setupRebalancer() error`, which calls `rebalancer.New` with `s.config.Rebalancer` (or `rebalancer.DefaultConfig()`) and `Deps{Snapshot: func() (rebalancer.StateReader, error) { return s.fsm.State().Snapshot() }, Applier: &rebalancerApplier{srv: s}, Publish: s.publishRebalanceEvent}`. `Now` is left out: `New` defaults it to `time.Now` (Task 8). `New`'s error fails the server setup;
  - `setRebalancerSecret`, `getRebalancerSecret`, `isRebalancerSecret` and `isRebalancerRequest`;
  - `type rebalancerApplier struct{ srv *Server }`, which implements `rebalancer.Applier` through `s.RPC` with `AuthToken` = the secret and `Region` = `s.Region()`, returning `not the leader` without a secret. Immediately before each RPC it also checks `s.IsLeader()` and returns `not the leader` otherwise, so a request is not forwarded to a new leader that does not know the old secret (with ACLs off it would become an anonymous drain: `LastDrain.AccessorID == ""`, never supervised or restored). The window between that check and the RPC remains and is accepted (R8 unchanged). `StartDrain` sends `Node.UpdateDrain` with `DrainStrategy{DrainSpec{Deadline: 0, IgnoreSystemJobs: true}}` and the meta. `CancelDrain` sends `Node.UpdateDrain` with `DrainStrategy: nil, MarkEligible: true` and the meta. `MarkEligible` sends `Node.UpdateEligibility` with `eligible`. It sends nothing else;
  - `publishRebalanceEvent(eventType string, ev *structs.RebalanceEvent)`, a copy of `publishScalingEvent` (`autoscaler_server.go:221-243`) with the topic `Rebalance`, `Key`/`FilterKeys` from Task 8 and `Namespace` empty.
- Modify: `norca/norca/acl.go`:
  - in `Authenticate`, after the autoscaler branch (71-74), `else if s.isRebalancerSecret(secretID) { aclToken = rebalancerACLToken; break }`;
  - in `ResolveACLForToken` (206-208), `if aclToken == rebalancerACLToken { return rebalancerACL, nil }`.
- Modify: `norca/norca/node_endpoint.go:950` (Decision 2). `args.UpdatedBy` is `structs.RebalancerAccessorID` when `n.srv.isRebalancerRequest(args)`, else `drainUpdatedBy(...)`. The secret check does not depend on ACLs. This is the only use of `isRebalancerRequest`.
- Modify: `norca/norca/server.go`:
  - fields `rebalancer *rebalancer.Rebalancer`, `rebalancerSecret string` and `rebalancerSecretLock sync.Mutex` beside the autoscaler's (443-446);
  - `s.setupRebalancer()` after `s.setupAutoscaler()` (668);
  - in `Shutdown` (927-929), `if s.rebalancer != nil { s.rebalancer.SetLeader(false) }`, guarded like the autoscaler (`server.go:927`);
  - in `Reload` (1110-1113), `if s.rebalancer != nil && newConfig.Rebalancer != nil { s.rebalancer.SetConfig(newConfig.Rebalancer) }`.
- Modify: `norca/norca/leader.go`:
  - after the autoscaler (470-474), `s.setRebalancerSecret(uuid.Generate()); s.rebalancer.SetLeader(true)`;
  - in `revokeLeadership` (1277-1279), `s.rebalancer.SetLeader(false); s.setRebalancerSecret("")`, in that order.
- Create: `norca/norca/stream/topics_rebalance.go`, registering `topicPolicies[structs.TopicRebalance]` with `allowSubscribe: aclObj.AllowNodeRead()` (`AllowNodeRead` is true for a nil ACL).
- Modify: `norca/norca/bus_admin_events.go:23-44` (Decision 6). Add `{structs.TopicRebalance, (*acl.ACL).AllowNodeRead}`.
- Modify: `norca/norca/bus_redact.go:48`. `busEventUnique` returns `strconv.FormatInt(ev.Time.UnixNano(), 10)` for a `*structs.RebalanceEvent` payload.
- Modify: `norca/api/event_topics.go`, adding `TopicRebalance Topic = "Rebalance"`.
- Test: `norca/norca/rebalancer_server_test.go`, `norca/norca/bus_admin_events_test.go`, `norca/norca/bus_redact_test.go`, `norca/norca/stream/topics_rebalance_test.go`.

`norca/norca/alloc_endpoint.go` is not touched: `Alloc.UpdateDesiredTransition` keeps its management check and gets no audit (Decision 1).

**Interfaces:**
- Consumes: Tasks 5 and 8 (`rebalancer.New` returning `(*Rebalancer, error)`, `Deps`, `Applier`, `Config`), Task 1's constants. The `rebalancer` metric family is already registered by Task 8.

- [ ] **Step 1: Write the failing tests.**
  - `TestRebalancer_SystemIdentity` (`TestACLServer`, `withAuditSink`):
    - a fragmented pool of 3 nodes with an opted-in job and `Rebalancer{Enabled: true, Interval: 1h}`; call `s.rebalancer.Reconcile(ctx, snap)` directly;
    - the node then has `LastDrain.AccessorID == "rebalancer"`, `DrainStrategy.Deadline == 0`, `IgnoreSystemJobs` and the drain meta;
    - with `allocClientStateSimulator` (`drainer_int_test.go`) running, its allocations get `Migrate` and `MigrateDatacenter` = the node's datacenter from the drainer (Task 4);
    - the audit sink holds a `Node.UpdateDrain` record with `accessor_id=rebalancer`, and no `Alloc.UpdateDesiredTransition` record;
    - a subscription to `Rebalance` (`broker.Subscribe`) receives `RebalancePlanned` and `RebalanceStarted`, and one to `Node` receives `NodeDrain`.
  - `TestRebalancer_OwnershipWithoutACLs` (Decision 2): the same set-up with `TestServer` (ACLs off) also gives `LastDrain.AccessorID == "rebalancer"`.
  - `TestRebalancer_IdentityIsNodeWriteOnly`: the secret calls `Job.Register` and is refused, `Node.UpdateDrain` succeeds, and `Alloc.UpdateDesiredTransition` is refused (`Permission denied`), both with `Migrate: true` and with only `MigrateDatacenter` set.
  - `TestRebalancer_SecretOnlyOnLeader`: after `revokeLeadership`, `getRebalancerSecret() == ""` and a request with the old secret is refused.
  - `TestRebalancerApplier_NotLeader`: on a follower of a 3-server `TestServer` cluster, with a secret set by hand, each applier method returns `not the leader` and the leader's state shows no drain.
  - `TestServer_ShutdownWithoutRebalancer`: `Shutdown` with `s.rebalancer == nil` does not panic.
  - `TestRebalancer_ReloadEnables`: `Reload` with `Enabled true` starts the loop (a `RebalanceSkipped` event arrives within 2 intervals of 100ms). `Reload` with `Enabled false` stops it.
  - `TestBusAdminEvent`: a new row, `Rebalance` -> admin.
  - `TestBusEventUnique_Rebalance`: two events of the same index, type and key with different `Time` have different `EventMsgID`s.
  - `TestTopicRebalance_ACL`: a token with `node { policy = "read" }` may subscribe. One with only `namespace "*" { policy = "read" }` may not.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the code listed under Files.
- [ ] **Step 4: Run** `go test -race ./norca/ -run "Rebalancer|BusAdminEvent|BusEventUnique|TestAudit"`, `go test ./norca/stream/ -run Rebalance`, and `go test -race ./norca/rebalancer/`. They pass.
- [ ] **Step 5: Commit:** "norca: run the rebalancer on the leader with a system identity of its own".

### Task 10: Norca docs and CHANGELOG

**Files (norca-doc):**
- Create: `content/docs/features/rebalancer.md`. It covers what the rebalancer does, the modes table of spec 2.0, the opt-in, the guards (protection, cooldown, budgets, never forced, concurrency, node groups skipped), the life of one rebalance, the datacenter scope and the hint (set by the drainer for a rebalance drain only; an operator drain never gets one), the events and metrics, and that the status API, CLI and manual moves come later. Add a row to `content/docs/features/_index.md` (status *In progress*).
- Create: `content/docs/configuration/rebalancer.md`, modelled on `configuration/autoscaler.md`: every key of spec 2.4 with its default, the validation and the SIGHUP reload. State that `dry_run` writes nothing at all: a reload that turns it on while a rebalance drain runs also suspends that drain's cancel (after `drain_timeout` or a blocked evaluation) and its restore of eligibility, until `dry_run` is off again. In `configuration/server.md:45-58`, add a `rebalancer` bullet that links to it (Decision 11).
- Modify: `content/docs/job-specification/migrate.md`. Document `rebalance` (default false, job and group level, inheritance) and `rebalance_scope`, what makes a node a candidate, and the registration warnings.
- Modify: `content/docs/api/json-jobs.md`. `Migrate.Rebalance` and `Migrate.RebalanceScope` (near line 404).
- Modify: `content/docs/operations/metrics-reference.md`. A family row `norca.rebalancer.*` (beside line 97) and the five metrics.
- Modify: `content/docs/api/events.md`. A topic row (table at 463) with `node:read`, and an event type row (table at 505) with the five types and the `RebalanceEvent` fields. Note that the bus carries them on the admin subjects.
- Modify: `content/docs/features/event-stream.md:111`, a topic row.

**Files (norca):**
- Modify: `norca/CHANGELOG.md`. Two `FEATURES:` entries, one for the job opt-in with the placement hint and one for the rebalancer (off by default).

- [ ] **Step 1: Write the pages.** Use the formatting by hand of the existing pages and only the terms of the spec. No link into `norca/design`, no Nomad migration wording.
- [ ] **Step 2: Run the Hugo 0.167.0 build** (image `ghcr.io/gohugoio/hugo:v0.167.0`, `build --minify --panicOnWarning`) and then `python3 scripts/check-links.py public /norca-doc/`. No errors.
- [ ] **Step 3: Commit** the docs ("docs: the rebalancer and the migrate opt-in") and the CHANGELOG ("norca: changelog entries of the rebalancer").

### Task 11: The deployer plan block `rebalancer:`

**Files (norca-deployer):**
- Create: `pkg/plan/rebalancer.go`. It has `RebalancerConfig`, with the YAML/JSON keys of spec 2.4 and the types `Enabled *bool`, `DryRun *bool`, `Interval string`, `MaxConcurrentDrains int`, `DrainTimeout string`, `FragmentationThreshold *float64`, `MinImprovement *float64`, `MaxCandidateUtilization *float64`, `MaxTargetUtilization *float64`, `NodeCooldown string`, `NodePools []string`, `MinPoolNodes int`, `CancelOnBlockedEvals *bool`, `AfterDrain string`, `Scope string`. It also has `func (r *RebalancerConfig) Empty() bool` and `func (p *DeploymentPlan) validateRebalancer() error`, with Norca's message texts (below).
- The texts, copied verbatim from Norca's agent (`<d>` a duration as Go prints it, `<v>` a float with `%g`):
  - `rebalancer.interval must be greater than 0, not <d>`;
  - `rebalancer.max_concurrent_drains must be at least 1, not <n>`;
  - `rebalancer.drain_timeout must be greater than 0, not <d>`;
  - `rebalancer.<key> must be between 0 and 1, not <v>` for `fragmentation_threshold`, `min_improvement`, `max_candidate_utilization`, `max_target_utilization`;
  - `rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not <c> >= <t>`;
  - `rebalancer.node_cooldown must not be negative, not <d>`;
  - `rebalancer.min_pool_nodes must be at least 2, not <n>`;
  - `rebalancer.after_drain must be "eligible" or "ineligible", not "<v>"`;
  - `rebalancer.scope must be "datacenter" or "region", not "<v>"`;
  - a duration that does not parse: `rebalancer.<key> can't parse time duration <s>`.
- The two `int` keys are 0 when unset, so the deployer cannot tell `0` from absent: it refuses a negative `max_concurrent_drains` and a `min_pool_nodes` of 1 (or negative), and leaves `max_concurrent_drains: 0` to the agent's validation. Every pointer-typed and string key is checked fully. Say this in a comment on `validateRebalancer` and in `doc/configuration.md`.
- Modify: `pkg/plan/types.go:28-29`. Add `Rebalancer *RebalancerConfig \`yaml:"rebalancer,omitempty" json:"rebalancer,omitempty"\`` after `Bus`.
- Modify: `pkg/plan/loader.go:516-521`. Call `p.validateRebalancer()` after `validateBus`.
- Modify: `internal/engine/norcablocks.go:103-135`. `writeNorcaServerBlocks` writes `writeInnerBlock(sb, "rebalancer", a)` with the `attrs` helpers (`boolPtr`, `str`, `int`, `floatPtr`, `list`), only the keys that are set, nothing when `Empty()`.
- Modify: `doc/configuration.md`, a table row after line 61 and a `## rebalancer` section. Modify `doc/node-labels-and-pools.md`: `client_settings.meta: { norca.rebalance.protect: "true" }`, and `rebalancer` in the list of line 168.
- Test: `pkg/plan/rebalancer_test.go`, `internal/engine/norcablocks_test.go`.

**Interfaces:**
- Consumes: Norca's `server { rebalancer { ... } }` (Task 5).

- [ ] **Step 1: Write the failing tests.**
  - `TestValidateRebalancer`: these are refused, each with its exact text from Files:
    - `interval: 0s`;
    - `fragmentation_threshold: 1.5`;
    - `max_candidate_utilization: 0.9` with `max_target_utilization: 0.85`;
    - `min_pool_nodes: 1`;
    - `after_drain: delete`;
    - `scope: zone`;
    - `max_concurrent_drains: -1`.
    An empty block passes, and so does `max_concurrent_drains: 0` (unset).
  - `TestGenerateNorcaBlocksReadsBack`: add `rebalancer:` to `norcaBlocksPlan` (`enabled: true`, `dry_run: true`, `interval: 2m`, `min_improvement: 0.05`, `node_pools: [web]`, `scope: region`). Add `Rebalancer` to `readConfig`. The server reads back the same values with no unused keys.
  - `TestGenerateNorcaBlocksUnset`: no `rebalancer` block without the section.
  - The plan also loads from HCL (`rebalancer { ... }`) with the same values (`loadPlan` of an `.hcl` fixture).
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the files listed under Files.
- [ ] **Step 4: Run** `go test ./pkg/plan/ ./internal/engine/ -run "Rebalancer|NorcaBlocks"`, plus golangci-lint v2.15.0 as in the deployer CI. They pass.
- [ ] **Step 5: Commit:** "plan, engine: the rebalancer block of the servers". Do not push: the controller pushes after review, the deployer before the doc, and only on the user's word.
- [ ] **Step 6: Sync the Deployer docs into norca-doc.** Run `python3 scripts/sync-deployer-docs.py E:/orchestrate/wt/rebal1/norca-deployer` in the norca-doc worktree (it reads the local deployer worktree, so no push is needed), and never edit `content/docs/deployer` by hand. Commit "docs: sync the deployer section (rebalancer block)".

### Task 12: Lab case `rebalance`

**Files (norca-lab):**
- Create: `cases/rebalance/_plan.tmpl`, which defines `rb` with the arguments `DryRun` and `Scope`, modelled on `cases/multidc/_plan.tmpl`:
  - region `rb`, ACLs on with `auto_bootstrap`, TLS on, the `exec` driver only;
  - `client_defaults.reserved` `cpu: 100`, `memory: 128`, and `client_settings.extra` `cpu_total_compute = 4000` and `memory_total_mb = 2048` on every client, so each client has 3900 MHz / 1920 MB;
  - the policy `events-reader` as in `cases/clients/_base.tmpl:83-89`;
  - `rebalancer: {enabled: true, dry_run: <DryRun>, interval: 20s, fragmentation_threshold: 0.3, min_improvement: 0.02, node_cooldown: 1m, drain_timeout: 10m, scope: <Scope>}`. The threshold 0.3 (a documented setting) keeps step (d) clear of the default 0.5: there F is about 0.507, so the default would start a drain or not by placement luck. Record this choice in the run record.
- Create: `cases/rebalance/plan.yaml.tmpl` (dry run, `datacenter`), `active.yaml.tmpl` (active, `datacenter`) and `region.yaml.tmpl` (active, `region`).
- Create: `labctl/rebalance.go`, with the verify cases `rebalance-dry`, `rebalance-active`, `rebalance-dc` and `rebalance-region`. Modify `labctl/main.go` (the verify switch near 1082-1123).
- Modify: `run-tests.ps1`:
  - the case list (497-498) and its help text (near 129);
  - the VMs it needs (near 1101-1112), `nt-r1-dc1`, `nt-r1-dc2`, `nt-r1-dc3`, `nt-r2-dc1`, `nt-r2-dc2`, `nt-r2-dc3`;
  - the busreader build and push (1030-1038, 1379-1381) for this case too;
  - an `Invoke-Case 'rebalance'` block: reset, render, apply `plan.yaml`, verify `rebalance-dry`, apply `active.yaml`, verify `rebalance-active`, then `rebalance-dc`, then apply `region.yaml` and verify `rebalance-region`.
- Modify: `runs/README.md`, and add the run record.

The layout is 6 VMs (12 vCPU):
- a server only, `nt-r1-dc1`;
- `rb-dc1` clients `nt-r1-dc2` (c1), `nt-r1-dc3` (c2), `nt-r2-dc1` (c3) and `nt-r2-dc2` (c4). c1 and c2 carry meta `lab_role = "b"`;
- a `rb-dc2` client, `nt-r2-dc3` (z).

With a test container beside it, keep `DT_CPUS=8` (12 + 8 <= 24).

The jobs (exec, `/bin/sleep 3600`, as `ds-sleep` of the case drain-shutdown):
- `rb-b`, not opted in: count 2, 1500 MHz / 700 MB, `${meta.lab_role} = "b"`, `distinct_hosts`.
- `rb-a`, opted in: count 6, 300 / 150, `spread` on `${node.unique.name}`, `migrate { rebalance = true max_parallel = 1 health_check = "task_states" min_healthy_time = "5s" }`, `disruption { max_unavailable = 1 }`, datacenter `rb-dc1`.
- `rb-large`: count 1, 3500 / 1800, datacenter `rb-dc1`.

The expected numbers:
- Before any drain, F is about 0.67-0.70 with any 6-alloc spread.
- Draining an A-only node improves F by at least 0.028, which is why the case sets `min_improvement: 0.02`.
- `rb-large` fits only an empty node (1920 MB free).

**Interfaces:**
- Consumes: everything above. Build the lab binary from the norca worktree (`build.ps1 Binary -NorcaDir`) and the deployer from its worktree. Pass every `-XxxDir`, and `-BinDir E:\orchestrate\norca-lab\bin`.

- [ ] **Step 1: Write `rebalance-dry`.** Register `rb-b` and `rb-a`, and record the alloc layout. Register `rb-large`: it stays blocked. Start the event stream `/v1/event/stream?topic=Rebalance` in the background, as `scaling_events.go:55-66` does. Wait 3 intervals. Checks:
  - `RebalancePlanned` with `DryRun: true` names an A-only node;
  - no node is draining, and no `LastDrain.AccessorID == "rebalancer"` exists;
  - `/v1/metrics` has `norca.rebalancer.fragmentation` with `node_pool=default,datacenter=rb-dc1` and `norca.rebalancer.reconcile`;
  - `RebalanceSkipped` names `rb-dc2` with `1 schedulable nodes, fewer than min_pool_nodes 3`.
- [ ] **Step 2: Write `rebalance-active`.**
  - (a) Real mode. Within 2 intervals, one A-only node X drains. Check that:
    - `LastDrain.AccessorID == "rebalancer"`, with the meta keys and `norca.rebalance.scope = "datacenter"`;
    - a `RebalanceStarted` event arrives;
    - the drained `rb-a` allocations of X (stopped, desired status `stop`) carry `DesiredTransition.Migrate` and `MigrateDatacenter == "rb-dc1"`, set by the drainer (Task 4);
    - no `rb-b` alloc changes;
    - polling every 2s during the drain, `rb-a` has at least 5 running allocs (the budget).
  - (b) Completion. X is eligible again (`RebalanceRestored`), `rb-large` is placed on X, and within a minute of the events `/v1/metrics` shows `drains_started` and `drains_restored`.
  - (c) Protection at run time. `norca node meta apply` sets `norca.rebalance.protect=true` on all clients. The next pass gives `not a candidate: protected` skips and no drain.
  - (d) Blocked evaluation.
    - Clear the protection of the other A-only node Y (keep `rb-large` running, so no empty node exists).
    - Register `rb-a2` (opted in, count 1, 100 / 50, `constraint { attribute = "${node.unique.name}" value = "<Y>" }`, no disruption block). The registration answer warns `count = 1 and no disruption budget`.
    - Y drains. The replacement of `rb-a2` cannot be placed, and its evaluation is blocked.
    - The next pass cancels the drain: Y is eligible, `LastDrain.Status == canceled`, and `norca.rebalance.cancel_reason == "blocked evaluation of job default/rb-a2"`. `RebalanceCanceled` arrives, `drains_canceled` shows in the metrics. The `rb-a2` alloc still runs on Y with `Migrate` and `MigrateDatacenter == "rb-dc1"`: the drainer reached it, and nothing clears the hint (Decision 5).
    - Afterwards, stop `rb-a2` and protect Y.
  - (e) On the bus (Decision 6). Skip events are published only when they change, so start both readers right before (c): its protection produces new `RebalanceSkipped` events within one interval. `busreader` in `-mode consume` without `-consumer` prints only the stream info (`stream <name> messages <n>`), not events, so use `-mode subscribe`. Start them in the background, with a management token file (its bus grant is `All`): `busreader -mode subscribe -subject 'norca.admin.rb._.Rebalance' -wait 60s -token-file <file> -tls-name server.rb.norca`. It prints `message norca.admin.rb._.Rebalance` and exits 0 (the subject is `AdminEventSubject`; a topic without a namespace has the token `_`). A second reader on `norca.rb._.Rebalance` (the region stream) gets no message within the same 60s.
- [ ] **Step 3: Write `rebalance-dc` (scope `datacenter`, second datacenter).**
  - Stop `rb-a`, `rb-large` and `rb-a2`, and keep `rb-b`. Register `rb-fill` (not opted in, 1000 / 500, datacenter `rb-dc2`) on z.
  - Register `rb-e` with datacenters `rb-dc1` and `rb-dc2`. It has two groups, each 300 / 150 with `spread { attribute = "${node.datacenter}" weight = 100 }`:
    - `free`: `rebalance = true`;
    - `narrow`: `rebalance = true`, `rebalance_scope = "datacenter"`.
  - Steer the placement with eligibility:
    - Only c3 eligible: register `rb-e` with count 1 per group, so both land on c3.
    - Only c4 eligible: `job scale` each group to 2, so the new ones land on c4.
    - Make every client eligible, and protect all but c3.
  - c3 drains. Check that the drained allocations of both groups carry `MigrateDatacenter == "rb-dc1"`, that every replacement is in `rb-dc1`, although the spread prefers `rb-dc2`, and that the drain is restored.
- [ ] **Step 4: Write `rebalance-region` (after applying `region.yaml`).**
  - Fill c3 with a not-opted-in `rb-fill2` (1000 / 500) pinned to c3 by node name, so no empty node exists. Clear the protection of c4 only.
  - c4 drains with `norca.rebalance.scope = "region"`. The replacement of `narrow` is in `rb-dc1` (the hint). The replacement of `free` is in `rb-dc2` (the spread, with no hint).
  - The drained allocations of `free` (stopped on c4) carry `Migrate` and no `MigrateDatacenter`. Those of `narrow` carry `rb-dc1`. Both are set by the drainer (Task 4).
- [ ] **Step 5: Confirm the expected numbers in the first run**, before the checks count. Record from the first `RebalancePlanned` and `/v1/metrics`: the gauge (F before, in 0.67-0.70), `Fragmentation` and `ExpectedFragmentation` of the event (the improvement of F, at least 0.028), the per-dimension figures computed by hand from the allocated resources of each client (`norca node status -verbose`; phase 1 exposes only F), and the free memory of the emptied node (1920 MB, where `rb-large` fits). If a figure differs, adjust the job sizes or `min_improvement` in the templates, write the measured values into this task's "expected numbers" and into the run record, and run again.
- [ ] **Step 6: Run the case** (`run-tests.ps1 -Cases rebalance` with the worktree dirs). Expected: PASS. Then make a contrast run with the norca binary of origin/main. `rebalance-dry` fails at its first check, because no `Rebalance` events exist.
- [ ] **Step 7: Commit** the lab changes and the run record ("cases: rebalance, the drain-based rebalancer of phase 1").

---


## Decisions

The spec (`design/rebalancer.md`) already carries these. "User" marks the user's decisions, "controller" the ones the controller took as proposed.

1. **The hint** (user): the drainer sets `MigrateDatacenter` with `Migrate = true` for a rebalance drain with scope `datacenter`, or for a group that narrows the scope. `Alloc.UpdateDesiredTransition` is unchanged: no rebalancer secret and no new audit there (Task 4).
2. **Ownership without ACLs** (controller): `Node.UpdateDrain` sets `UpdatedBy = "rebalancer"` for a request with the rebalancer's secret, whatever the ACL setting (Task 9).
3. **Acceptance** (controller): at least one dimension's F drops by `min_improvement` and none grows. F (the larger) stays the gauge and the threshold (Task 6).
4. **The diff** (controller): `Migrate` is diffed already (`diff.go:336-340`); only tests for the new fields (Task 2).
5. **A cancelled drain's hint** (controller): moot under Decision 1. No cancel clears a hint, and no `""` hint exists (Tasks 1, 3, 8).
6. **Events** (user): `node:read`. `Rebalance` is an admin topic on the bus with `AllowNodeRead`, like `Node`, and the event time is part of its unique key (Task 9, lab step (e)).
7. **`StateReader`** (controller): the wider interface of Task 7.
8. **Line numbers** (controller): the plan uses the lines of `c603a1ef1`.
9. **Sysbatch** (controller): a running sysbatch allocation makes the node no candidate (Task 7).
10. **The sticky-disk warning** (controller): it says the rebalancer never moves the group (Task 2).
11. **The configuration page** (controller): its own `configuration/rebalancer.md`, linked from `configuration/server.md` (Task 10).
12. **`drain_timeout`** (controller): must be > 0; `node_cooldown` may be 0 (Task 5).
13. **Spelling** (controller): the event type `RebalanceCanceled` (Task 8).
