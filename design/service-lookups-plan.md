<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Service Lookups Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A task waits at start for N healthy instances of a native-catalog service and gets their addresses in `env`, `args` and driver `config` (`service_lookup` block, `${service.<label>.addresses}`), written by hand, by a job-file function, or by Rigger; Rigger modules hand services to each other as typed `service_ref()` values that the plan checks.

**Architecture:** Part A (norca): new `ServiceLookup` type on `api.Task` and `structs.Task`, validation (references and lookups that can never be met), a `service_lookup` prestart hook before `template` that reads through `client/discovery` with the task's workload token and puts the formatted values into an interpolation-only map of `taskenv.Builder`, and `jobspec2` functions that write the block. Part B (rigger): `runref` service parts get the lookup options and resolve in job attributes by writing the block (job decoder walks tasks), `service_ref()` plus a `service_ref` variable type, a host port for the services of jobs and the owners of catalog names, and the plan checks. Part C: registry outputs, docs, a lab case.

**Tech Stack:** Go (modules `github.com/bacanoo-io/norca/norca`, `.../norca/api`, `.../norca/jobspec2`, `.../norca/rigger`, `.../norca/rigger/cli`), hcl/v2 + go-cty (Norca's versions), consul-template untouched, the Hyper-V lab (`norca-lab`).

**Spec:** `design/service-lookups.md` (2026-12-06, approved by the maintainer). Read it before every task; § below refers to its sections, D1-D7 to the decisions of §3, C1-C10 to the calls of §13.

## Global Constraints

- **Go skills:** load `cc-skills-golang:golang-how-to` first, then the skills it names (testing, error handling, safety, concurrency for the hook; code style for every task).
- **Commits:** `git commit -s` (the commit-msg hook adds the sign-off). The message says what changed and why; a fix names the failing check and its cause. It ends with a `Manually reviewed: <what you checked>` line and `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`. Write the message to a file and use `-F`.
- **Staging:** stage by path, never `git add -A` or `git add .`.
- **Wording:** never mention patents, legal reasons, other products' plans or "clean room" in code, docs, commits or tests. Never link `design/*.md` from public docs. Docs never speak of moving from Nomad to Norca.
- **Branches:** Parts A and B on branch `feat/service-lookups` of the norca repo in the worktree `E:/orchestrate/wt/norca-svclookup` (create it with `superpowers:using-git-worktrees`). Part C: `feat/service-ref-outputs` in a registry worktree, `docs/service-lookups` in a norca-doc worktree, `case/service-lookups` in a norca-lab worktree. Push feature branches only; never push or merge `main` (the maintainer merges after the audit).
- **Tests in containers:** Go tests that need Linux run in the local image `norca-gotest` (`$TEMP/dt.sh`); every `docker run` gets `--cpus 8`; client agent tests need `--cap-add SYS_ADMIN`. Avast intercepts TLS on this machine: TLS tests only in a container.
- **No `make`** in Git Bash: run the commands directly (`go test -count=1 ./...`, `go vet ./...`, `gofmt -l .`, `golangci-lint run ./...`).
- **Python edits:** open files with `newline=''`; check `git diff --stat` for line-ending noise.
- **Exact values from the spec:**
  - block `service_lookup "<label>"` in a `task`; attributes `service` (required), `namespace`, `datacenters`, `tag`, `min`, `timeout`, `exclude_self`, `scheme`, `port`, `separator`;
  - defaults: `min = 1` (at least 1), `timeout = "5m"`, `port = true`, `separator = ","`, namespace = the job's, datacenters = all of the region;
  - references: `${service.<label>.addresses}`, `${service.<label>.address}`, `${service.<label>.count}`;
  - IPv6 with a port in brackets: `[fd00::1]:6379`;
  - task event type `Service`, at most one waiting event per 30 seconds, text `waiting for <service>: <n> of <min> healthy` (plus ` (<dc>, <dc>)` with a datacenter filter);
  - timeout error text `<service>: <n> of <min> healthy within <timeout>`;
  - generated label `svc-` + the first 6 hex characters of the SHA-256 of the canonical JSON of the lookup (§8 shows `svc-3f2a91`);
  - Rigger: `service_ref(name, { min, datacenters, shared })` gives `{ service, namespace, region, min, datacenters, shared }`.
- **Unchanged:** templates (`nomadService`), the Task API, the DNS, the HTTP service endpoint (§5.5).

## Review Focus

1. **Mixed text around a reference** in `env` and `args` (`redis://${service.x.address}/0`, two references in one string) must interpolate both, in env and in driver config. Test: `TestBuilder_ServiceLookupValuesInText` (Task A4).
2. **A lookup without `namespace` in a job of a non-default namespace** must read the job's namespace, not `default`. Test: `TestServiceLookupHook_DefaultsToJobNamespace` (Task A5).
3. **A client restart while the task runs** must keep the saved values and not block; a **task restart** must resolve again and may give new addresses. Tests: `TestServiceLookupHook_RestoredRunningTaskDoesNotBlock`, `TestServiceLookupHook_RestartResolvesAgain` (Task A5).
4. **Re-rendering an unchanged Rigger module** must give the same generated labels and therefore no job diff; two calls with the same options in one task share one block. Tests: `TestAddServiceLookup_StableLabel` (Task A6), `TestEncodeJob_ServiceLookupStableAcrossRenders` (Task B2).
5. **IPv6 instances and `port = false`:** brackets only when a port follows; `scheme` before each address. Test: `TestFormatAddresses` (Task A5).

---

## File Structure

| File | Responsibility |
| --- | --- |
| `norca/api/service_lookups.go` (new) | `api.ServiceLookup`, its `Canonicalize`, `(*Task).AddServiceLookup` (label derivation, dedupe) |
| `norca/api/tasks.go` | `ServiceLookups` field on `api.Task`, canonicalize call |
| `norca/norca/structs/service_lookups.go` (new) | `structs.ServiceLookup`, `Copy`, `Equal`, `Validate`, reference scanning `ServiceLookupRefs`, the never-met check |
| `norca/norca/structs/structs.go` | `Task.ServiceLookups`, `Task.Copy`, `Task.Validate` and `Job.Validate` calls |
| `norca/norca/structs/diff.go` | diff of lookups |
| `norca/command/agent/job_endpoint.go` | api → structs conversion |
| `norca/client/discovery/resolver.go` | `Query.Datacenters` (patterns), `Query.ExcludeAllocID` |
| `norca/client/taskenv/env.go` | `Builder.SetServiceLookups`, interpolation-only map |
| `norca/client/allocrunner/taskrunner/service_lookup_hook.go` (new) | the prestart hook, formatting, events, hook state |
| `norca/client/allocrunner/taskrunner/task_runner_hooks.go` | registration after `secret`, before `template` |
| `norca/jobspec2/service_lookups.go` (new) | `service_addresses` / `service_address` functions, placeholder, post-decode transformation |
| `norca/jobspec2/functions.go`, `norca/jobspec2/parse.go` (decode entry) | function registration, call of the transformation |
| `rigger/runref/runref.go` | lookup options on `Part`, `Part.Lookup()` |
| `rigger/internal/eval/funcs_module.go`, `internal/eval/funcs_join.go` (new) | options, string-or-ref first parameter, `join` wrapper |
| `rigger/internal/eval/service_ref.go` (new) | `service_ref()` and the `service_ref` type |
| `rigger/internal/lang/variable.go` | the `service_ref` type keyword |
| `rigger/cli/norcaapi/jobdecoder.go` | per-task walk writing lookups |
| `rigger/host/services.go` (new), `rigger/cli/norcaapi/services.go` (new) | host port and its Norca implementation |
| `rigger/servicerefs.go` (new) | the plan checks of §7.3 |
| `rigger/design/rigger-design.md`, `rigger/STATUS.md`, `norca/CHANGELOG.md` | text |

---

## Part A: Norca

### Task A1: The `ServiceLookup` type through API, jobspec, conversion and diff

**Files:**
- Create: `norca/api/service_lookups.go`, `norca/norca/structs/service_lookups.go`
- Modify: `norca/api/tasks.go:712-745` (field and `Canonicalize`), `norca/norca/structs/structs.go:7712` (`Task` field), `:7843` (`Task.Copy`), `norca/command/agent/job_endpoint.go:1173` (`ApiTaskToStructsTask`), `norca/norca/structs/diff.go:478-620` (`Task.Diff`)
- Test: `norca/jobspec2/decode_job_test.go`, `norca/command/agent/job_endpoint_test.go`, `norca/norca/structs/diff_test.go`, `norca/api/tasks_test.go`

**Interfaces:**
- Produces:
  - `api.ServiceLookup{ Label string \`hcl:"label,label"\`; Service string; Namespace string; Datacenters []string; Tag string; Min *int; Timeout *time.Duration; ExcludeSelf bool; Scheme string; Port *bool; Separator *string }` with hcl tags `service`, `namespace,optional`, `datacenters,optional`, `tag,optional`, `min,optional`, `timeout,optional`, `exclude_self,optional`, `scheme,optional`, `port,optional`, `separator,optional`; `func (l *ServiceLookup) Canonicalize()` sets Min 1, Timeout 5m, Port true, Separator ",".
  - `api.Task.ServiceLookups []*ServiceLookup \`hcl:"service_lookup,block" json:",omitempty"\``.
  - `structs.ServiceLookup` with the same fields, non-pointer (`Min int`, `Timeout time.Duration`, `Port bool`, `Separator string`), `Copy()`, `Equal()`.
  - `structs.Task.ServiceLookups []*ServiceLookup`.

- [ ] **Step 1: Write the failing tests**
  - `TestDecodeJob_ServiceLookup` (jobspec2): the HCL of §5.1 decodes to one lookup with label `sentinels`, `Service == "cache-sentinel"`, `Datacenters == ["dc-1"]`, `*Min == 3`, `*Timeout == 5*time.Minute`; a second block with only `service` gets `*Min == 1`, `*Port == true`, `*Separator == ","` after `Canonicalize`.
  - `TestApiTaskToStructsTask_ServiceLookups`: every field survives the conversion.
  - `TestTaskDiff_ServiceLookups`: adding a lookup gives an `Added` object diff named `ServiceLookup` with the label; changing `Min` 1→3 gives an `Edited` field diff `Min`.
- [ ] **Step 2: Run them, expect FAIL** (`go test ./jobspec2/ ./command/agent/ ./norca/structs/ -run 'ServiceLookup' -count=1`; unknown block / field).
- [ ] **Step 3: Implement the types, `Canonicalize` (called from `Task.Canonicalize`), `Copy`, `Equal`, the conversion and the diff** (follow `templateDiffs`, `diff.go:1872`, matching by label).
- [ ] **Step 4: Run the tests, expect PASS;** then `go test ./norca/structs/ ./jobspec2/ ./api/ -count=1` (the structs `Copy` tests that walk every field must pass).
- [ ] **Step 5: Commit** `api, structs, jobspec2: a task's service_lookup block`.

### Task A2: Validation

**Files:**
- Modify: `norca/norca/structs/service_lookups.go`, `norca/norca/structs/structs.go:7951` (`Task.Validate`), `:4842` (`Job.Validate`)
- Test: `norca/norca/structs/service_lookups_test.go`

**Interfaces:**
- Consumes: A1 types.
- Produces:
  - `type ServiceLookupRef struct{ Label, Attr string }`; `func ServiceLookupRefs(s string) []ServiceLookupRef` (regexp `\$\{service\.([^.}]+)\.([^}]*)\}`).
  - `func (l *ServiceLookup) Validate() error`.
  - `func (t *Task) validateServiceLookups() error` (labels unique and service-name shaped; every reference in `Env`, `Config` (walked recursively, `args` included) names a lookup of this task and one of `addresses`, `address`, `count`).
  - `func (j *Job) validateServiceLookupsMet() error` (D6, §5.2).
  - References outside a task (group/job attributes, services, checks, templates) are errors: scan `Service` names/tags/meta, `Check` fields and `Template.EmbeddedTmpl` for `${service.`.

- [ ] **Step 1: Write the failing tests** (table-driven, `TestServiceLookup_Validate`, `TestTask_ServiceLookupRefs`, `TestJob_ServiceLookupNeverMet`):
  - `min = 0` → error containing `min`; `timeout = 0` → `timeout`; `separator = ""` → `separator`; empty `service` → `service`; label `Bad_Label!` → `label`; two lookups `a` → `duplicate`.
  - `${service.b.addresses}` in env with only lookup `a` → error naming `b`; `${service.a.hosts}` → error naming `hosts`; `${service.a.addresses}` in a template's data → error naming the template; in a group service tag → error.
  - Never met: lookup of `web` in group `g`, task service `web` in group `g` → error containing `web` and `group service without checks`; group service `web` with a check → same error; group service `web` without checks → ok; service `web` of another group → ok; lookup with `namespace = "other"` → ok.
- [ ] **Step 2: Run, expect FAIL.**
- [ ] **Step 3: Implement** (call `validateServiceLookups` from `Task.Validate`, `validateServiceLookupsMet` from `Job.Validate`; errors join into the existing `multierror`).
- [ ] **Step 4: Run, expect PASS;** `go test ./norca/structs/ -count=1`.
- [ ] **Step 5: Commit** `structs: validate service lookups and refuse one that can never be met`.

### Task A3: Datacenter patterns and the own allocation in the discovery resolver

**Files:**
- Modify: `norca/client/discovery/resolver.go:14-113`
- Test: `norca/client/discovery/resolver_test.go`

**Interfaces:**
- Produces: `Query.Datacenters []string` (glob patterns, `go-glob` as `structs.go:2554`; empty = all) and `Query.ExcludeAllocID string`; `func Eligible(regs []*structs.ServiceRegistration, q Query) []*structs.ServiceRegistration`. `Query.Datacenter` (single, used by the DNS) stays and is ANDed with `Datacenters`.

- [ ] **Step 1: Write the failing tests** `TestEligible_DatacenterPatterns` (`["eu-*"]` keeps `eu-a`, `eu-b`, drops `us-a`) and `TestEligible_ExcludeAlloc` (drops the registration with that `AllocID`); the existing DNS resolver tests must keep passing unchanged.
- [ ] **Step 2: Run, expect FAIL.**
- [ ] **Step 3: Implement;** update the DNS caller to the new `Eligible` signature.
- [ ] **Step 4: Run** `go test ./client/discovery/ ./client/dns/... -count=1`, expect PASS.
- [ ] **Step 5: Commit** `client/discovery: datacenter patterns and excluding an allocation`.

### Task A4: Interpolation-only values in the task environment builder

**Files:**
- Modify: `norca/client/taskenv/env.go:389` (field), `:489-661` (`buildEnv`, `Build`)
- Test: `norca/client/taskenv/env_test.go`

**Interfaces:**
- Produces: `func (b *Builder) SetServiceLookups(values map[string]string) *Builder` with keys `service.<label>.addresses|address|count`; the values join the `nodeAttrs` map passed to `buildEnv` (so `task.Env`, hook envs and `AllValues` see them; `AllValues` nests them as `service.<label>.<attr>`), and they are **not** in `TaskEnv.Map()` (§5.3, C5).

- [ ] **Step 1: Write the failing tests:**
  - `TestBuilder_ServiceLookupValues`: env `A = "${service.s.addresses}"` → `Map()["A"] == "10.0.0.1:1,10.0.0.2:2"`; `Map()` has no key starting with `service.`; `AllValues()` resolves `service.s.addresses` in an HCL expression.
  - `TestBuilder_ServiceLookupValuesInText` (Review Focus 1): `"redis://${service.s.address}/0 ${service.s.count}"` → `"redis://10.0.0.1:1/0 2"` in env and through `ParseHclInterface` in a config `args` list.
- [ ] **Step 2: Run, expect FAIL.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./client/taskenv/ -count=1`, expect PASS.
- [ ] **Step 5: Commit** `client/taskenv: values of service lookups for interpolation only`.

### Task A5: The `service_lookup` prestart hook

**Files:**
- Create: `norca/client/allocrunner/taskrunner/service_lookup_hook.go`, `service_lookup_hook_test.go`
- Modify: `norca/client/allocrunner/taskrunner/task_runner_hooks.go:110-160` (register after `secret`, before `template`, only when `len(task.ServiceLookups) > 0`), `norca/norca/structs/structs.go` (event type constant `TaskServiceLookup = "Service"` beside `TaskHookFailed`, `:9039`)

**Interfaces:**
- Consumes: A1 types, A3 `discovery.Query`/`Resolver`, A4 `SetServiceLookups`.
- Produces:
  - `type lookupResolver interface{ Resolve(ctx context.Context, q discovery.Query) (*discovery.Result, error) }` (fake in tests).
  - `type serviceLookupHookConfig struct{ alloc *structs.Allocation; task *structs.Task; resolver lookupResolver; events ti.EventEmitter; envBuilder *taskenv.Builder; logger hclog.Logger; poll time.Duration; eventInterval time.Duration }` (`poll` default 2s, `eventInterval` 30s).
  - `func newServiceLookupHook(cfg *serviceLookupHookConfig) *serviceLookupHook`; `Name() == "service_lookup"`; `Prestart` never sets `resp.Done`; saved values in `resp.State` (`map[string]string` under key `values`).
  - `func formatAddresses(regs []*structs.ServiceRegistration, l *structs.ServiceLookup) (addresses, first string)`.
  - The task runner builds the resolver with `discovery.NewResolver(discovery.NewCache(logger, tr.rpcClient.RPC, tr.getNomadToken), func() structs.Topology { return structs.Topology{Region: tr.clientConfig.Region, Datacenter: tr.clientConfig.Node.Datacenter} })` and stops the cache in the hook's `Stop`/`Exited` (C4: the task's workload token).

- [ ] **Step 1: Write the failing tests:**
  - `TestFormatAddresses` (Review Focus 5): IPv4 `10.0.0.1:6379`; IPv6 `[fd00::1]:6379`; IPv6 with `Port=false` → `fd00::1`; `Scheme="redis"` → `redis://10.0.0.1:6379`; `Separator=" "`; order kept.
  - `TestServiceLookupHook_WaitsForMin`: fake resolver gives 1, then 2, then 3 instances; `Min=3`; Prestart returns after the third; env values `addresses` hold all 3, `count == "3"`; at least one event of type `Service` with `waiting for cache-sentinel: 1 of 3 healthy`.
  - `TestServiceLookupHook_ReturnsAll`: `Min=1`, 3 available → `count == "3"` (C3).
  - `TestServiceLookupHook_Timeout`: `Timeout=50ms`, 1 of 3 → error `cache-sentinel: 1 of 3 healthy within 50ms`; the task runner wraps hook errors recoverable (assert `structs.IsRecoverable(err)` through the runner path, or that the hook error is not marked unrecoverable).
  - `TestServiceLookupHook_ACLErrorFailsAtOnce`: resolver returns a permission-denied error → Prestart returns it before `Timeout`.
  - `TestServiceLookupHook_DefaultsToJobNamespace` (Review Focus 2): job namespace `shop`, lookup without namespace → the query's `Namespace == "shop"`.
  - `TestServiceLookupHook_ExcludeSelfAndDatacenters`: query has `ExcludeAllocID == alloc.ID` and `Datacenters == ["dc-1"]`.
  - `TestServiceLookupHook_RestoredRunningTaskDoesNotBlock` and `TestServiceLookupHook_RestartResolvesAgain` (Review Focus 3): with `req.PreviousState` holding values and the task running (`req.Restored`-style flag the secret hook uses, `secret_hook.go:295-298`), Prestart returns at once with the saved values; on a second normal Prestart it queries again and the new values win.
  - `TestTaskRunner_ServiceLookupBeforeTemplate`: a task with a lookup and a template `{{ env "A" }}` where `A = "${service.s.addresses}"` renders the resolved addresses (mock driver, fake resolver injected through the hook config).
- [ ] **Step 2: Run** `go test ./client/allocrunner/taskrunner/ -run 'ServiceLookup|FormatAddresses' -count=1` in `norca-gotest` (`--cpus 8 --cap-add SYS_ADMIN`), expect FAIL.
- [ ] **Step 3: Implement the hook.** Loop: resolve each lookup, count after filters; when every lookup has `>= Min`, format, `SetServiceLookups`, save state, return; else wait `poll` (ctx-aware), emit the waiting event at most every `eventInterval`; per lookup deadline from `Timeout`. The value of `Known == false` is the same as zero instances.
- [ ] **Step 4: Run, expect PASS;** then the whole package.
- [ ] **Step 5: Commit** `client: wait for the instances of a service lookup before the task starts`.

### Task A6: Job-file functions and the label helper

**Files:**
- Modify: `norca/api/service_lookups.go`
- Create: `norca/jobspec2/service_lookups.go`, `norca/jobspec2/service_lookups_test.go`
- Modify: `norca/jobspec2/functions.go:28` (register), the decode entry in `norca/jobspec2` that returns the `*api.Job` (call the transformation after decoding)
- Test: `norca/api/service_lookups_test.go`

**Interfaces:**
- Produces:
  - `func (t *Task) AddServiceLookup(l *ServiceLookup) (label string)` in `api`: canonicalizes a copy, sets `Label = "svc-" + hex(sha256(canonical JSON without Label))[:6]`, appends unless an equal lookup exists, returns the label. Used by A6 and B2.
  - jobspec2 functions `service_addresses(name, options?)` → `cty.String` placeholder, `service_address(name, options?)` → `cty.String` placeholder. Placeholder delimiters **U+E002 / U+E003** (Rigger's `runref` uses U+E000 / U+E001 and its placeholders pass through `jobspec2.DecodeJob`; they must not be read as jobspec2's). Options: `namespace`, `datacenters`, `tag`, `min`, `timeout` (string duration), `exclude_self`, `scheme`, `port`, `separator`.
  - `func resolveServiceLookups(job *api.Job) error`: for each task, replace placeholders in `Env` and `Config` (recursive) with `${service.<label>.addresses|address}` via `AddServiceLookup`; a placeholder anywhere else → error `service_addresses() can be used only in a task's env, args and config: found in <place>`.

- [ ] **Step 1: Write the failing tests:**
  - `TestAddServiceLookup_StableLabel` (Review Focus 4): same options twice → same label, one block; different `min` → a second block; label matches `^svc-[0-9a-f]{6}$`.
  - `TestDecodeJob_ServiceAddressesFunction`: `env { A = service_addresses("cache-sentinel", { min = 3, datacenters = ["dc-1"] }) }` → one lookup with those values and `A == "${service.svc-XXXXXX.addresses}"`; `service_address("db")` → `.address`.
  - `TestDecodeJob_ServiceAddressesOutsideTask`: in a group `service` tag → error naming the place.
  - `TestDecodeJob_RunrefPlaceholderUntouched`: a string with U+E000…U+E001 passes through unchanged.
- [ ] **Step 2: Run, expect FAIL.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./jobspec2/ ./api/ -count=1`, expect PASS.
- [ ] **Step 5: Commit** `jobspec2: service_addresses() and service_address() write a service lookup`.

### Task A7: End to end in a dev agent, CHANGELOG, UI review note

**Files:**
- Create: `norca/command/agent/service_lookup_test.go` (agent-level test with a dev agent, `--cap-add SYS_ADMIN` container)
- Modify: `norca/CHANGELOG.md` (Unreleased, IMPROVEMENTS), `design/ui-design-review.md` (task page: lookups and their `Service` events; §5.4)

- [ ] **Step 1: Write the failing test** `TestAgent_ServiceLookupWaitsForProducer`: job `producer` (mock driver, 3 allocs, group service `p` without checks) and job `consumer` with `service_lookup "p" { service = "p", min = 3 }` and env `ADDRS = "${service.p.addresses}"`; consumer registered first; assert its task stays pending with a `Service` event, then runs once 3 producers run, and its env holds 3 comma-separated addresses. A second consumer with `min = 4, timeout = "2s"` fails with `TaskHookFailed` and the timeout text.
- [ ] **Step 2: Run, expect FAIL** (before wiring), then **PASS** after any wiring fix.
- [ ] **Step 3: CHANGELOG entry and the ui-design-review note** (the UI itself is not changed here; the note records what the task page should show).
- [ ] **Step 4: Run** the norca suites touched: `go test ./norca/structs/ ./jobspec2/ ./api/ ./client/discovery/ ./client/taskenv/ ./client/allocrunner/taskrunner/ ./command/agent/ -count=1` in the container; `go vet`, `gofmt -l`, `golangci-lint run` on the changed packages.
- [ ] **Step 5: Commit** `service lookups: end-to-end test and changelog`.

---

## Part B: Rigger

### Task B1: Lookup options on the service parts, a string or a reference, `join`

**Files:**
- Modify: `rigger/runref/runref.go:79-109` (`Part`), `:271-311` (`ResolveIn`), `rigger/internal/eval/funcs_module.go:259-339`, `rigger/internal/eval/guard.go` (`runtimeParams` for `join`)
- Create: `rigger/internal/eval/funcs_join.go`
- Test: `rigger/internal/eval/funcs_module_test.go`, `rigger/runref/runref_test.go`

**Interfaces:**
- Produces:
  - `Part` fields `Min int \`json:"m,omitempty"\``, `Datacenters []string \`json:"d,omitempty"\``, `Namespace string \`json:"ns,omitempty"\``, `Tag string \`json:"g,omitempty"\``, `Timeout string \`json:"to,omitempty"\``.
  - `func (p Part) Lookup() api.ServiceLookup`-shaped data without importing `api` in `runref`: `func (p Part) LookupSpec() LookupSpec` with `type LookupSpec struct{ Service, Namespace, Tag, Timeout, Scheme, Separator string; Datacenters []string; Min int; ExcludeSelf, NoPort bool }` (the decoder maps it to `api.ServiceLookup`).
  - `service_address(name_or_ref, options?)` and `service_addresses(name_or_ref, options?)`: first parameter `cty.DynamicPseudoType`; a string is the name; an object of the `service_ref` type (B3) gives `service`, `namespace`, `datacenters`, `min`; options win.
  - `ResolveIn(PlaceTemplate, …)` refuses a part with `Min`, `Datacenters`, `Timeout` or `Tag` set: error `service_addresses(): min, datacenters, tag and timeout are for a job attribute (env, args, config), not a task template` (C7).
  - `join(sep, list)`: when the list is exactly one `KindServices` placeholder, returns that placeholder with `Sep = sep`; otherwise the standard `join` (C10).

- [ ] **Step 1: Write the failing tests:** options parse into the part (`min = 3`, `datacenters = ["dc-1"]`, `timeout = "1m"`); a non-string `datacenters` item → error naming the option; template place with `min` → the C7 error; `join(" ", service_addresses("x"))` → placeholder with `Sep == " "`; `join(",", ["a", "b"])` → `"a,b"`; a `service_ref` object as first argument fills `Namespace` and `Min`.
- [ ] **Step 2: Run** `go test ./runref/ ./internal/eval/ -count=1`, expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS.**
- [ ] **Step 5: Commit** `rigger: lookup options for service_address() and service_addresses(), join keeps the separator`.

### Task B2: The job decoder writes service lookups

**Files:**
- Modify: `rigger/cli/norcaapi/jobdecoder.go:87-144`
- Test: `rigger/cli/norcaapi/jobdecoder_test.go`

**Interfaces:**
- Consumes: B1 `Part.LookupSpec`, A6 `(*api.Task).AddServiceLookup`.
- Produces: `encodeJob` resolves, per task, the `KindService`/`KindServices` parts in `Env` and `Config` (recursive, `args` included) into a lookup and `${service.<label>.address|addresses}`; `KindEnv` parts keep `${NAME}`; the whole-JSON pass afterwards still resolves `KindEnv` elsewhere and keeps the `ErrTemplateOnly`-style error for a service part outside a task (`service_addresses(): can be used only in a task's env, args and config, or a task template`).

- [ ] **Step 1: Write the failing tests:**
  - `TestEncodeJob_ServiceLookupInEnv`: env `A = join(",", service_addresses("cache-sentinel", { min = 3 }))` (built through a module test fixture) → task has one lookup `Service == "cache-sentinel"`, `Min == 3`, `Separator == ","`, env `A == "${service.svc-XXXXXX.addresses}"`.
  - `TestEncodeJob_ServiceLookupInArgs`: `args = ["--peers", service_addresses("p", { exclude_self = true })]` → lookup with `ExcludeSelf`.
  - `TestEncodeJob_ServiceLookupStableAcrossRenders` (Review Focus 4): decoding the same module twice gives byte-equal job JSON.
  - `TestEncodeJob_ServicePartInGroupService`: placeholder in a group service tag → the error above.
  - Existing `jobdecoder_*` and `runref_quote_test.go` tests stay green.
- [ ] **Step 2: Run** `go test ./cli/norcaapi/ -count=1` (from `rigger/cli`), expect FAIL.
- [ ] **Step 3: Implement** (walk tasks before the JSON pass).
- [ ] **Step 4: Run, expect PASS.**
- [ ] **Step 5: Commit** `rigger: service addresses in a job attribute become a service lookup of the task`.

### Task B3: `service_ref()` and the `service_ref` variable type

**Files:**
- Create: `rigger/internal/eval/service_ref.go`
- Modify: `rigger/internal/eval/funcs_module.go` (register), `rigger/internal/lang/variable.go:206-214`
- Test: `rigger/internal/eval/service_ref_test.go`, `rigger/internal/lang/variable_test.go`

**Interfaces:**
- Produces:
  - `var ServiceRefType = cty.Object(map[string]cty.Type{"service": cty.String, "namespace": cty.String, "region": cty.String, "min": cty.Number, "datacenters": cty.List(cty.String), "shared": cty.Bool})` in package `lang` (both `eval` and `lang` read it).
  - `service_ref(name, options?)` with options `min` (default 1), `datacenters` (default `[]`), `shared` (default false); `namespace` and `region` from the facts `rigger.namespace`, `rigger.region`.
  - `func IsServiceRef(v cty.Value) bool` (type equals `ServiceRefType`).
  - `type = service_ref` in a `variable` block sets `v.Type = ServiceRefType` and `TypeText = "service_ref"`.

- [ ] **Step 1: Write the failing tests:** `service_ref("x", { min = 2 })` in a module with namespace `shop`, region `eu` → the object of §7.1 with `shared = false`; `type = service_ref` accepts that object and refuses a string with an error naming `service_ref`; a stack test where `module.cache.sentinel` (a `service_ref` output) feeds `values = { redis = module.cache.sentinel }` and the consumer's `service_addresses(var.redis)` gives a part with `Namespace == "shop"`, `Min == 2`; the revision records the reference (no placeholder inside, `RecordedValues`).
- [ ] **Step 2: Run** `go test ./internal/eval/ ./internal/lang/ -count=1`, expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS;** child evaluation path included (`childeval` tests).
- [ ] **Step 5: Commit** `rigger: service_ref() and the service_ref variable type`.

### Task B4: Host port for the services of jobs and the owners of catalog names

**Files:**
- Create: `rigger/host/services.go`, `rigger/cli/norcaapi/services.go`, `rigger/cli/norcaapi/services_test.go`

**Interfaces:**
- Produces:
  - `type JobServices struct{ Namespace string; Datacenters []string; Groups []GroupServices }`, `type GroupServices struct{ Name string; Services []ServiceDecl }`, `type ServiceDecl struct{ Name, Provider string; TaskLevel, HasChecks bool }`.
  - `type ServiceOwner struct{ JobID string; Release *ReleaseRef }` (nil Release: a job of no release).
  - `type ServiceInspector interface { JobServices(ctx context.Context, job Job) (JobServices, error); ServiceOwners(ctx context.Context, namespace, name string) ([]ServiceOwner, error) }`.
  - Norca implementation: `JobServices` from `decodeSpec` (`resources.go:267-270`); `ServiceOwners` from `GET /v1/service/<name>?namespace=` (job IDs), mapped to releases through `ReleaseReader.List(namespace)` and each current revision's resources (job names), cached per plan.

- [ ] **Step 1: Write the failing tests** with the norcaapi test server pattern (`release_integration_test.go` / existing fakes): a job with a task service `a`, a group service `b` with a check → `ServiceDecl` flags right, datacenters copied; catalog `b` registered by job `j1` of release `shop/cache` and job `j2` of no release → two owners with the right `Release`.
- [ ] **Step 2: Run, expect FAIL.**
- [ ] **Step 3: Implement;** wire the inspector into the engine's host set (as `ResourceChecker` is wired).
- [ ] **Step 4: Run** `go test ./cli/norcaapi/ ./host/ -count=1`, expect PASS.
- [ ] **Step 5: Commit** `rigger: a host port for the services of jobs and the owners of service names`.

### Task B5: The plan checks

**Files:**
- Create: `rigger/servicerefs.go`, `rigger/servicerefs_test.go`
- Modify: `rigger/stack.go:396-449` (`planStack`: call after evaluation, before `checkRequires`), and the single-module plan path for checks 1 and 3

**Interfaces:**
- Consumes: B3 `IsServiceRef`, B4 `ServiceInspector`.
- Produces: `func (e *Engine) checkServiceRefs(ctx context.Context, res *eval.StackResult) hcl.Diagnostics` implementing §7.3:
  1. each `service_ref` in a module's outputs (walk output values for `IsServiceRef`) names a `provider = "nomad"` service of one of that module's jobs in its namespace → else error at the output: `output "<o>": service_ref("<name>") names no native service of this module's jobs`;
  2. unless `shared`, no other release of the stack and no other release in the cluster registers that name in that namespace → error `service "<name>" in namespace "<ns>" is also registered by release <ref>`; a job of no release → warning `... also registered by job <id>, which no release owns`;
  3. a consumer job whose datacenters do not overlap the producer's (or the reference's filter) → warning `job <id> runs in <dcs>; service "<name>" runs in <dcs>`.

- [ ] **Step 1: Write the failing tests** (stack fixtures with fake host): each of the three, the `shared = true` case passing check 2, a clean stack giving no diagnostics.
- [ ] **Step 2: Run** `go test ./ -run ServiceRef -count=1` (rigger root), expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS;** then `go test ./... -count=1` in `rigger` and `rigger/cli`, `go vet`, `gofmt -l`, `golangci-lint run`.
- [ ] **Step 5: Commit** `rigger: plan checks for service references`.

### Task B6: Rigger design text, STATUS, examples

**Files:**
- Modify: `rigger/design/rigger-design.md:179-199` (functions table and placement rules), `:799-897` (stack wiring with `service_ref`), `rigger/STATUS.md:182`, `rigger/examples/stack/platform/modules/shop-api/api.norca.hcl` (one env through `service_addresses(var.bus)` with `min`, the template kept for secrets), `rigger/examples/stack/platform/stack.hcl` only if an output type changes.

- [ ] **Step 1: Update the text and the example;** run the examples test (`go test ./cli/norcaapi/ -run Examples -count=1`) and the examplesgen tests.
- [ ] **Step 2: Commit** `rigger: design and status for service lookups and service_ref`.

---

## Part C: Registry, docs, lab

### Task C1: `service_ref()` outputs in the registry modules

**Files:** `E:/orchestrate/norca-registry/modules/*/outputs.hcl` of the modules that expose a native service (builder lists them; at least postgres, nats, redis, rustfs, seaweedfs, traefik, openobserve), their `metadata.hcl` versions, READMEs.

- [ ] **Step 1:** add an output `service_ref` (named for what it is: `service`, `sentinel`, `cluster`) beside the existing string outputs (keep those: no compatibility work needed, but existing stacks keep working); `shared = true` where the module's name is meant to be shared (`mtls-gateway` if it gets one).
- [ ] **Step 2:** `rigger test` / the module tests of each changed module pass with the local rigger build from the branch.
- [ ] **Step 3: Commit** per module group; signing and listing in the global registry happen after the norca branch is merged, with the maintainer's OK.

### Task C2: norca-doc

**Files:** `content/docs/features/service-discovery/` (new page `lookups.md` + `_index.md` table row), the job specification page of `task` (block reference), the Rigger function pages (`service_address`, `service_addresses`, `service_ref`, the `service_ref` type), the peer-bootstrap pattern (group service without checks).

- [ ] **Step 1:** write the pages in the approved structuring style (bold, lists, boxes by hand; front matter untouched).
- [ ] **Step 2:** the site builds (`hugo` in the doc's usual way) without broken links.
- [ ] **Step 3: Commit.**

### Task C3: norca-lab case `service-lookups`

**Files:** `E:/orchestrate/norca-lab/cases/service-lookups/` (case definition, jobs, checks).

- [ ] **Step 1:** checks: (1) consumer with `min = 3` stays pending with a `Service` event until the third producer is healthy, then runs with 3 addresses; (2) a consumer with `min = 4, timeout = "1m"` fails with the timeout text and restarts per policy; (3) peer lookup: a 3-instance job with a group service without checks, `exclude_self = true`, `min = 2`, all three start and each sees the other two; (4) the never-met job is refused at `norca job run` with the validation text.
- [ ] **Step 2:** rebuild `artifacts/norca_linux_amd64` from the worktree (run-tests.ps1 never rebuilds it), run the case, PASS; record the run.
- [ ] **Step 3: Commit.**
