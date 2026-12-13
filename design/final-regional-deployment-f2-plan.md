<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Final-Regional Deployment F2a-F2b Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An operator can publish a signed, vendored configuration package from one machine into the origin region, and every region can read it back:
- **Rigger** vendors a stack (local parts included), checks its kinds and fields for a federation, and binds a signature to an epoch and a version.
- **The servers** take a package through `Federation.Publish`, serve the pointer, the history and the archive, and emit `Federation` events.
- **`norca-federation`** (a new program of the deployer repository) runs `publish`, `status`, `history` and `origin check`.
- **The deployer** writes the agent `federation` block from an extended plan block, with its checks, the per-region ACL bootstrap, the token secret of the future binding, and a three-region example.

Nothing is applied in a region yet: the binding of kind `federation` and the stack run with `federation = true` are F3.

**Architecture:**
- **One check, three callers.** The check of a package is a Rigger core function over evaluated releases (`checkFederation`). It has two entry points: one over a stack evaluated without a cluster, used by `publish` and by `Federation.Publish`, and one over a `StackPlan`, used by F3 at both renders. What only Norca knows (the scheduler switches, the auth method secret, the classes of the object kinds) is behind a host port that `rigger/cli/norcaapi` implements.
- **The package object** is a small tar envelope: the stack archive of `Stack.Archive` (the stack at its root, every source local) and its signatures. The server keeps the envelope unchanged in `fed-packages`, under `<epoch>.<version>-<digest>`.
- **Publish runs on the leader of the origin**, under one mutex:
  1. it checks the envelope, the digest, the signatures and the kinds (once per region of the federation, with that region's values file);
  2. it checks that the pair is the next one;
  3. it writes the object, then `current` with the KV revision check, then the history key.
- **Reads are local.** Every server answers the reads from its own region's copy, through one federation connection per server.
- **The event topic.** The leader watches `current` and emits `FederationPointerChanged`. The promotion hook emits `FederationOriginPromoted`.

**Tech Stack:**
- Go 1.27.
- Rigger core `github.com/bacanoo-io/norca/rigger`, and `rigger/cli/norcaapi`.
- Norca module `github.com/bacanoo-io/norca/norca`, with the embedded nats-server v2.15.3 and nats.go v1.55.0 (`jetstream`).
- `github.com/bacanoo-io/norca-deployer`.
- Tests use `shoenig/test/must`.

**Spec:** `design/final-regional-deployment.md`: §2 (the boundaries), §3.2 (the old-origin gate, the "F2a decides" sentence), §3.3, §3.5, §4 (all), §7.2, and the F2a and F2b rows of §10. The rulings below amend it.

## Rulings

**Decided by the maintainer on 2026-12-12:**
- **D1:** `norca-federation` lives in the norca-deployer repository, as `cmd/norca-federation`, beside `norca-gitops`. The deployer module takes Rigger (core and `cli/norcaapi`) through `replace` lines. hcl and go-cty come from the organization's forks in every module, the deployer included (branch `deps/hcl-fork` of norca and of norca-deployer, 2026-12-12): `github.com/bacanoo-io/hcl/v2 v2.25.1-norca.1` (v2.25.0 with the Nomad patches, `EvalContext.UndefinedVariable` among them) and `github.com/bacanoo-io/go-cty v1.20.0`. F2 starts after those branches are merged.
- **D2:** A `part` may have a local source (`./…`). Vendoring rewrites the parts as well as the modules. A local part takes only local modules; a remote one in it is refused with "vendor it".
- **D3:** The capacity metadata carries a version as well as the epoch. The old origin discards its sources only when the new origin reports an epoch above its own **and** a version at least its own.

**Calls made while planning (open to correction):**
- **C1:** The version in D3 is the version of the new origin's *current* pointer, kept in step on every reconcile pass. It is not frozen at promotion. A move to a lagging mirror is then held, with an error log, until the new origin publishes up to the old origin's version, or the origin moves back. The log line says both ways out.
- **C2:** `Federation.Capacity` (§4.3) comes with the summaries in F4. Until F4 there is nothing to serve.
- **C3:** `status -region <r>` in F2a shows that region's pointer, and from F3 also its binding status. The binding does not exist before F3.
- **C4:** F2b creates the binding's ACL policy, its token and its token secret. The binding object and the installation of the `norca-gitops` operator come in F3, together with the binding kind `federation`. An operator that saw a binding of an unknown kind today would fail it.
- **C5:** §7.2 speaks of "the CIDR list of the federation" without naming it. It becomes the key `federation.cidrs`. It opens Serf WAN (4648 tcp+udp), RPC (4647) and the bus leaf port (`ports.bus_leafnode`, 4652) on servers only, and leaves `cluster_cidrs` unchanged.
- **C6:** History entries record the signers as the comma-joined, sorted key IDs (`sha256:<64 hex>` each). `validFederationHistoryEntry` then requires that form, closing the F1 note "until F2a verifies the signer of each history entry".
- **C7:** The pointer is written before the history key. A history key is read when the promotion epoch is computed, so it must never exist for a pair that lost the race. A failed history write after a written pointer is a warning in the answer; the publish still counts.
- **C8:** The publish signature uses `module = "federation"` and `version = "<epoch>.<version>"` (§4.2). The server records as signers only the keys the request names whose signature verifies. Which keys a region trusts is the binding's business (F3).
- **C9:** A built-in object kind that is neither on the configuration list nor on the record list of §4.1 is refused as "not classified". A norca test walks every built-in kind and fails until it is classified (Task S3).

## Global Constraints

- **Go skills:** every task loads `cc-skills-golang:golang-how-to` first, then the skills it names (testing, error handling, code style; concurrency for S4 and S6). Also load `nats` for S2, S4 and S6.
- **Repositories and branches.** Make one parent folder so that the deployer's `../norca` paths resolve to the F2 worktree:
  - `E:/orchestrate/wt/fed-f2/norca`: a worktree of norca on `feat/federation-f2a`, from `main`;
  - `E:/orchestrate/wt/fed-f2/norca-deployer`: a worktree of norca-deployer on `feat/federation-f2b`, from `main`.

  Push branches only; never push or merge `main`.
- **Commits:**
  - `git commit -s -F <file>`. The message says what changed and why; a fix names the failing check and its cause.
  - The message ends with `Manually reviewed: <what you checked>` and `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
  - Stage files by path, never `git add -A`. `design/` is the user's to commit.
- **Files:** write with Write/Edit, never with heredocs. New Go files start with the SPDX header (`SPDX-FileCopyrightText: 2026 Norca contributors`, `SPDX-License-Identifier: MPL-2.0`).
- **Wording:**
  - No mention of patents, legal reasons or "clean room".
  - Code comments state the rule itself and never point to design documents.
  - No text says that users move from Nomad.
- **Rigger core rules** (`rigger/CLAUDE.md`): the core imports nothing of Norca. It has no global state, and reads no environment or working directory. Errors are returned, not logged on the way up. Each operation is an `oplog` span.
- **Events:** every state change emits an event. Publish emits `FederationPointerChanged` through the leader's watch; a test subscribes to see it.
- **Codec:** S1 adds structs with codec tags, so regenerate `structs.generated.go` in the container, as the codec generator of the repository does.
- **Docs:** doc comments everywhere. The deployer's `doc/multi-region.md` and `doc/configuration.md` describe the new plan keys (D4). norca-doc waits for F5.
- **Tests:**
  - Rigger: `go test ./... -run '<re>' -count=1 -timeout 5m` from `rigger/` (and `rigger/cli/`).
  - Norca packages without TLS (`acl`, `structs`, `bus`): on Windows, `go test ./norca/<pkg>/ -run '<re>' -count=1 -timeout <t>` from `norca/`.
  - Package `norca` (TLS, federation) and every `-race` run go through the container: `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/fed-f2 go test [-race] ./norca/norca/ -run '<re>' -count=1 -timeout <t>`.
  - Only one test container at a time, across all worktrees. At most 24 vCPU.
  - Deployer: `go test ./... -count=1 -timeout 10m` from its root.
  - No `make` in Git Bash. Before a push: `go vet`, `gofmt -l`, and `golangci-lint run` (v2.15.0) in `rigger/`, `rigger/cli/`, `norca/` and the deployer.

### Exact values

| What | Value |
| --- | --- |
| Signed module name | `federation` |
| Signed version | `fmt.Sprintf("%d.%d", epoch, version)` |
| Package envelope max | `8 << 20` bytes (`fedpackage.MaxBytes`) |
| Envelope entries | `stack.tar.gz` (exactly one), `signatures/<n>.json` (n = 0, 1, …; at most `sign.MaxSignatures`) |
| Region values file | `regions/<region>.vars.hcl`, at the stack root |
| Vendored module dir | `vendor/modules/<slug>/<repository-relative dirs>`; `<slug>` = `<source>@<version>`, every rune outside `[A-Za-z0-9._-]` replaced by `_` |
| Vendored part dir | `parts/<part name>/<repository-relative dirs>` |
| Event topic | `Federation` (`structs.TopicFederation`) |
| Event types | `FederationPointerChanged`, `FederationOriginPromoted` |
| Capacity metadata key | `norca.federation.version` (`bus.MetaFederationVersion`) |
| ACL block | `federation { policy = "deny" | "read" | "publish" }`; a management token has `publish` |
| HTTP | `PUT /v1/federation/package`, `GET /v1/federation/current`, `GET /v1/federation/history`, `GET /v1/federation/package/<name>`, `POST /v1/federation/origin/check` |
| Key password env | `NORCA_FEDERATION_KEY_PASSWORD` (empty: no password) |

**Kinds** (core, by `resource.Kind`):
- **Allowed:** `namespace`, `node-pool`, `quota`, `acl-policy`, `acl-role`, `acl-auth-method`, `acl-binding-rule`, `admin-network-policy`, `network-policy`, `service-intention`, `admission-policy`, `object-kind`, `scheduler-config`, `object`.
- **Refused:** every other kind, registered kinds included.

**Object kinds** (norcaapi):
- **Configuration:** `Tenant`, `CertificateIssuer`, `Certificate`, `NodeProvider`, `NodeGroup`, `Registry`.
- **Records:** `Release`, `ReleaseRevision`, `Operation`, `CertificateOrder`.
- Any other kind is allowed only when it is in `allowed_kinds`. A built-in kind on neither list is refused (C9).

## Review Focus

1. **A package that passes `publish` but holds a remote source smuggled in through a part's own stack.hcl.** The server must refuse it (Tasks R1 and R3 test a part with a git module).
2. **Two publishers racing for the same pair.** Exactly one wins. The loser's archive never replaces the winner's object, and no history key exists for the loser (Task S4).
3. **A region file that makes a module render a job in only one region** (e.g. `enable_worker = true` in `regions/us.vars.hcl`). Publish must refuse it, naming that region (Tasks R3 and S4 check every region of the list).
4. **A pointer on `current` that doesn't validate** (a JetStream answer or a hand write). `Current` returns no pointer and a warning, `Publish` takes the next pair from the recorded epoch, and no event is emitted (Tasks S4 and S5).
5. **A signature over the right digest but another pair** (an old package replayed). `VerifyStatement` refuses it (Task R5), and so does `Publish` (Task S4).

---

## Part R: Rigger (norca repository, `rigger/`)

### Task R1: Local parts

**Files:**
- Modify: `rigger/internal/lang/stack.go` (`parsePart`, the loading of a part)
- Modify: `rigger/parts.go` (skip the lock and the fetch for a local part)
- Modify: `rigger/stackfiles.go` (`Stack.Archive` packs the directories of a local part and of its modules)
- Modify: `rigger/bundle.go` (`SourcedModules` and `Unbundled` keep working; a local part has no `Locked`)
- Test: `rigger/parts_local_test.go`

**Interfaces:**
- Produces: a `lang.StackPart` with a local source has `Address == nil`, `Stack` loaded from `path.Join(s.Dir, source)` of the same root, and `Locked == nil`. Anything that walks parts treats `Address == nil` as local.

- [ ] **Step 1: Write the failing tests** in `parts_local_test.go`, over an `fstest.MapFS` with a stack `.` that has `part "db" { source = "./parts/db" }`, and `parts/db/stack.hcl` with a local module:
  - `TestLocalPart_Loads`: `LoadStack` has no diagnostics, `ValidateStack` evaluates the part's release, and `Digest()` changes when a file under `parts/db/` changes.
  - `TestLocalPart_VersionRefused`: `version = "1.0"` on a local part gives the diagnostic "Version of a local source".
  - `TestLocalPart_OutsideRootRefused`: `source = "../x"` gives "Source outside the root".
  - `TestLocalPart_RemoteModuleRefused`: a module of the part with `source = "example/postgres"` gives an error whose detail contains "vendor".
  - `TestLocalPart_Archive`: `LoadStackFiles(s.Archive())` loads the same digest.
- [ ] **Step 2: Run them to see them fail.** Run `go test . -run 'TestLocalPart' -count=1 -timeout 5m`. Expected: FAIL (the source is not a published stack).
- [ ] **Step 3: Implement.** In `parsePart`, a source with prefix `./` or `../` goes through the checks `loadRelease` makes for a local module (no version, `CheckPath`, inside the root). It then loads the part's stack from the same root with the same limits.
  - **A remote module in a local part** is a diagnostic "Remote module in a local part": "a local part takes only local modules; vendor it with norca-federation publish or copy the module into the part".
  - **The engine** skips a local part in `resolveLockedParts` and `syncParts`. It counts its modules against `Limits.Modules`.
- [ ] **Step 4: Run the tests and see them pass**, together with the existing part tests: `-run 'Part|Bundle|Archive'`.
- [ ] **Step 5: Commit** ("rigger: a part may have a local source").

### Task R2: Vendoring

**Files:**
- Create: `rigger/vendor.go`
- Test: `rigger/vendor_test.go`

**Interfaces:**
- Consumes: R1 (local parts); `SourcedModule`, `moduleDirs`; the test engine `newSyncEngine` of `resolve_test.go`.
- Produces:

```go
// VendoredStack is a stack whose every module and part is local: the files of
// the stack directory at their paths relative to it, the vendored ones among
// them, and what was vendored.
type VendoredStack struct {
	Files    map[string][]byte
	Vendored []VendoredSource
}

// VendoredSource is one remote source written into the stack.
type VendoredSource struct {
	Release string // or the part name
	Part    bool
	Source  string
	Version string
	Dir     string // the new local source, "./vendor/modules/..." or "./parts/<name>/..."
}

func (e *Engine) VendorStack(ctx context.Context, root fs.FS, dir string) (VendoredStack, hcl.Diagnostics)
```

- [ ] **Step 1: Write the failing tests:**
  - `TestVendorStack_GitModule`: a stack with one git module (from the fixture of `newSyncEngine`) and one local module. After `VendorStack`:
    - `Files` has `vendor/modules/<slug>/…` with the module's files;
    - the `module` block's `source` is `./vendor/modules/<slug>/<path>`, and it has no `version`;
    - `rigger.lock.hcl` is not in `Files`;
    - an engine **without a fetcher** loads `fstest.MapFS(Files)` at `.` and `ValidateStack` passes.
  - `TestVendorStack_Part`: a published part with a git module becomes `parts/<name>/…`, and the part's module source points into `vendor/modules/`. The result loads offline.
  - `TestVendorStack_Idempotent`: vendoring the result again gives byte-equal `Files` and an empty `Vendored`.
  - `TestVendorStack_HiddenFilesLeftOut`: `.rigger/` and `.env` of the stack directory are not in `Files`.
  - `TestVendorStack_NotSynced`: a stack without a lock entry gives the diagnostic "Not in the lock file".
- [ ] **Step 2: Run them to see them fail.** Run `go test . -run 'TestVendorStack' -count=1 -timeout 5m`.
- [ ] **Step 3: Implement `VendorStack`:**
  1. Load the stack with `LoadStack`; the lock resolves and fetches it.
  2. For each release with `Address != nil`, copy `moduleDirs(r.Module)` from `r.Module.Root` under the module's directory (Exact values).
  3. For each part with `Address != nil`, copy its stack directory and the directories of its modules under `parts/<name>/`, and vendor the part's remote modules the same way.
  4. Rewrite the `source` attribute and remove `version` with `hclwrite`, in the top-level `*.hcl` files of the stack directory and of each vendored part directory. A block is found by its type and label.
  5. Drop `rigger.lock.hcl` and every hidden file.

  A source is vendored once even when several releases name it (`SourcedModule.isSame`).
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("rigger: vendor the remote modules and parts of a stack").

### Task R3: The federation check

**Files:**
- Create: `rigger/federation.go`
- Modify: `rigger/host/host.go` (the port)
- Test: `rigger/federation_test.go`

**Interfaces:**
- Consumes: R1 (local parts); `ReleasePlan.request`, `applyRequest`, `eval.EvaluateStack`.
- Produces:

```go
// in package host
type FederationFieldChecker interface {
	// CheckFederationFields returns why a resource may not be in a
	// configuration package, nil when it may.
	CheckFederationFields(r resource.Resource) error
}

// in package rigger
type FederationCheck struct {
	Fields host.FederationFieldChecker // nil: no field check
}

func (e *Engine) CheckFederationStack(ctx context.Context, s *Stack, values Values, c FederationCheck) hcl.Diagnostics
func (p *StackPlan) CheckFederation(c FederationCheck) hcl.Diagnostics
func FederationKinds() []resource.Kind // the allowed kinds, a copy
```

- [ ] **Step 1: Write the failing tests.** Each one asserts one error diagnostic whose summary is the one named, over a stack of one module, unless it says otherwise:
  - `TestCheckFederation_Job`: a module with a `job` → "Kind not allowed in a configuration package", and the detail names the release and `job`.
  - `TestCheckFederation_Hook`: a job with a `hook` block → "Hook in a configuration package" (as well as the kind error).
  - `TestCheckFederation_KindsTable`: one subtest per kind of `resource.Builtin()`; the allowed ones (Exact values) pass and the others fail.
  - `TestCheckFederation_SecretBlock`: a stack `secret` block → "Secret in a configuration package".
  - `TestCheckFederation_GenerateBlock`: a `generate` block → "Generated value in a configuration package".
  - `TestCheckFederation_ReleaseSecrets`: an auth method with a `client_secret` secret item → "Secret in a configuration package".
  - `TestCheckFederation_RemoteSource`: a git module not vendored → "Remote source in a configuration package". So does a remote part.
  - `TestCheckFederation_Fields`: a fake checker that refuses `object/x`; its error is the detail of "Field not allowed in a configuration package".
  - `TestCheckFederation_PlanSameAsStack`: `StackPlan.CheckFederation` over a plan of a fake cluster (the fakes of `rigger_test.go`) gives the same diagnostics as `CheckFederationStack` for the job case.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.**
  - **One internal function** `checkFederation(st *lang.Stack, generates, secrets bool, reqs []namedRequest, c FederationCheck) hcl.Diagnostics` makes every check above.
  - **`CheckFederationStack`** evaluates as `ValidateStack` does, and builds each release's request with `applyRequest`.
  - **`StackPlan.CheckFederation`** takes the requests of its `ReleasePlan`s and its `Secrets` and `Generate`.
  - **Every diagnostic** has the release's block range as its subject.
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("rigger: check a stack for a configuration package").

### Task R4: Norca's field check

**Files:**
- Create: `rigger/cli/norcaapi/federation.go`
- Test: `rigger/cli/norcaapi/federation_test.go`

**Interfaces:**
- Consumes: `host.FederationFieldChecker` (R3).
- Produces:

```go
type FederationFields struct{ AllowedKinds []string }

func (f FederationFields) CheckFederationFields(r resource.Resource) error

// FederationObjectKinds returns the built-in object kinds a package may
// carry and the record kinds it may not, as copies.
func FederationObjectKinds() (configuration, records []string)
```

- [ ] **Step 1: Write the failing tests** (table):
  - a `scheduler-config` that rejects job registration → error naming the field;
  - a `scheduler-config` that pauses the eval broker → error naming the field;
  - one with both switches off → nil;
  - an `acl-auth-method` whose OIDC client secret is set in the spec → error;
  - an `object` of each configuration kind → nil;
  - an `object` of each record kind → error;
  - an `object` of `DNSRecord` → error without `AllowedKinds`, nil with `AllowedKinds: ["DNSRecord"]`;
  - every other kind → nil.
- [ ] **Step 2: Run them to see them fail.** Run `go test ./norcaapi/ -run 'Federation' -count=1 -timeout 5m` from `rigger/cli/`.
- [ ] **Step 3: Implement.** Decode the spec through the `payloads` map into the API type. Read the fields of `api.ReleaseSchedulerConfig` that reject job registration and pause the eval broker; use their real names, which the error message also prints. Read `Config.OIDCClientSecret` of `api.ACLAuthMethod` and `Kind` of `api.CustomObject`.
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("norcaapi: the fields Norca refuses in a configuration package").

### Task R5: The signed pair and the package envelope

**Files:**
- Modify: `rigger/sign/sign.go`
- Create: `rigger/fedpackage/fedpackage.go`
- Test: `rigger/sign/sign_test.go`, `rigger/fedpackage/fedpackage_test.go`

**Interfaces:**
- Produces:

```go
// in package sign
// VerifyStatement is Verify that also requires the payload to name module and
// version (Statement): a signature over the digest for another version is
// not counted.
func VerifyStatement(digest, module, version string, sigs []Signature, keys []PublicKey) []string

// in package fedpackage
const MaxBytes = 8 << 20
func Write(stackArchive []byte, sigs []sign.Signature) ([]byte, error)
func Read(data []byte) (stackArchive []byte, sigs []sign.Signature, err error)
```

- [ ] **Step 1: Write the failing tests:**
  - `TestVerifyStatement`: a signature from `Sign(key, d, "federation", "3.7")` is counted for `(d, "federation", "3.7")`. It is not counted for `"3.8"`, `"4.7"`, for module `"web"`, or for another digest.
  - `TestFedPackage_RoundTrip`: two signatures come back equal and in order.
  - `TestFedPackage_Refusals`, each → error:
    - more than `MaxBytes`;
    - no `stack.tar.gz`;
    - two of them;
    - an unknown entry;
    - a signature entry that is not JSON;
    - more than `sign.MaxSignatures` signatures;
    - a non-regular entry.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.**
  - **`VerifyStatement`** shares the loop of `Verify` (one unexported helper with a payload filter).
  - **`fedpackage`** is an uncompressed tar, because the stack archive is gzip already. Entries are written in a fixed order: `stack.tar.gz` first, then the signatures by index.
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("rigger: bind a signature to its version; the package envelope of a federation").

## Part S: Norca servers (norca repository, `norca/`)

### Task S1: The ACL block `federation`

**Files:**
- Create: `norca/acl/federation.go`
- Modify: `norca/acl/policy.go` (`Policy.Federation`, `IsEmpty`, validity)
- Modify: `norca/acl/acl.go` (the `federation` field and its merge)
- Test: `norca/acl/federation_test.go`

**Interfaces:**
- Produces: `type FederationPolicy struct{ Policy string }` (`hcl:"federation"`), and the constant `PolicyPublish = "publish"` (or reuse it if it exists), with:
  - `func (a *ACL) AllowFederationRead() bool`;
  - `func (a *ACL) AllowFederationPublish() bool`.

  The merge: `deny` wins, then `publish`, then `read`. A nil ACL (ACLs off) and a management token allow both.
- [ ] **Step 1: Write the failing tests** (table over policies):
  - `read` gives read and not publish;
  - `publish` gives both;
  - `deny` gives neither;
  - `read` + `deny` gives neither;
  - `read` + `publish` gives both;
  - management gives both;
  - `policy = "write"` is invalid;
  - a policy of only a `federation` block is not `IsEmpty`.
- [ ] **Step 2: Run them to see them fail.** Run `go test ./acl/ -run 'Federation' -count=1 -timeout 5m`.
- [ ] **Step 3: Implement**, following `backup.go`. The merge needs its own function, because `maxPrivilege` knows no `publish`.
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("acl: the federation block").

### Task S2: The types, the topic and the history entry

**Files:**
- Modify: `norca/norca/structs/federation.go`
- Modify: `norca/norca/structs/event_topics.go`, `norca/api/event_stream.go` (the topic constant)
- Modify: `norca/norca/federation_prune.go` (it uses the exported entry)
- Modify: `norca/norca/structs/structs.generated.go` (regenerated)
- Test: `norca/norca/structs/federation_test.go`, `norca/norca/federation_prune_test.go`

**Interfaces:**
- Produces, in `structs`:
  - `FederationPair{Epoch, Version uint64}`.
  - `FederationHistoryEntry{Signer, Message string; Time time.Time}` (JSON names `signer`, `message`, `time`), with `Validate() error`. `Validate` requires a time, and a signer of comma-joined, sorted, distinct key IDs, each `sha256:` and 64 lowercase hex digits (C6).
  - `FederationHistoryItem{Pair FederationPair; FederationHistoryEntry}`.
  - Requests and responses with `WriteRequest`/`QueryOptions` and `WriteMeta`/`QueryMeta`:
    - `FederationPublishRequest{Package []byte; Epoch, Version uint64; Digest string; PublicKeys []string; Message string}` and `FederationPublishResponse{Pointer FederationPointer; Warnings []string}`;
    - `FederationCurrentRequest` and `FederationCurrentResponse{Region, Origin string; Regions []string; Pointer *FederationPointer; Next FederationPair; Mirror bool; Warnings []string}`;
    - `FederationHistoryRequest` and `FederationHistoryResponse{Items []FederationHistoryItem}`, newest first;
    - `FederationPackageRequest{Name string}` and `FederationPackageResponse{Package []byte}`;
    - `FederationOriginCheckRequest` and `FederationOriginCheckResponse{Region string; Pointer *FederationPointer; Mirror bool}`.
  - `TopicFederation Topic = "Federation"`, the types `FederationPointerChanged` and `FederationOriginPromoted`, and the payload `FederationEvent{Region string; Epoch uint64; Pointer *FederationPointer}`.
- [ ] **Step 1: Write the failing tests:**
  - `TestFederationHistoryEntry_Validate`:
    - a valid entry with one key passes; so does one with two sorted keys;
    - each of these fails: unsorted keys, a repeated key, `sha256:` with uppercase hex, an empty signer, a zero time.
  - In `federation_prune_test.go`: the existing tests pass with the exported type, and a history value whose signer is `"x"` is now skipped.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement**, and replace `federationHistoryEntry` and `validFederationHistoryEntry` by the exported ones. Regenerate the codec in the container.
- [ ] **Step 4: Run the tests and see them pass.** Run the `structs` tests on Windows, and the prune tests in the container.
- [ ] **Step 5: Commit** ("structs: the federation requests, history entries and event topic").

### Task S3: The kind classes match Norca

**Files:**
- Test: `norca/norca/federation_kinds_test.go`

**Interfaces:**
- Consumes: `norcaapi.FederationObjectKinds` (R4); Norca's list of built-in object kinds (`structs/objects.go`).

- [ ] **Step 1: Write the test** `TestFederationObjectKinds_Classified`. Every built-in object kind of Norca is in exactly one of the two lists, and every name on the lists is a built-in kind.
- [ ] **Step 2: Run it.** Expected: PASS, or FAIL naming a kind the design does not classify. On FAIL, stop and report the kind to the user before you add it to a list (C9).
- [ ] **Step 3: Commit** ("federation: every built-in object kind is classified").

### Task S4: The RPCs `Federation.*`

**Files:**
- Create: `norca/norca/federation_endpoint.go`
- Modify: `norca/norca/server.go` (register the endpoint; the field `federationConn`, closed on shutdown; the publish mutex)
- Test: `norca/norca/federation_endpoint_test.go`

**Interfaces:**
- Consumes:
  - S1: `AllowFederationRead`, `AllowFederationPublish`;
  - S2: the types and `FederationHistoryEntry`;
  - R3: `CheckFederationStack`;
  - R4: `FederationFields`;
  - R5: `fedpackage.Read`, `sign.VerifyStatement`;
  - the server's Rigger engine (`rigger_host.go`); `LoadStackFiles`; `structs.FederationObjectName`; `federationCurrent`, `federationHistory`.
- Produces: the endpoint `Federation` with `Publish`, `Current`, `History`, `Package` and `OriginCheck`; and `func (s *Server) federationJetStream() (jetstream.JetStream, error)`, one lazily made connection per server.

**Rules:**
- **No federation block:** every method answers "federation is not configured".
- **`Publish`:**
  - It is forwarded to the leader of its region, and refused when that region is not the origin ("region <r> is not the origin <o>"). It is a write request.
  - Under the publish mutex, in this order:
    1. **Size and envelope:** the package is at most `fedpackage.MaxBytes`, and `Read` accepts it.
    2. **Stack:** `LoadStackFiles` loads a stack whose directory is `.`, and its `Digest` equals the request's.
    3. **Signatures:** `VerifyStatement(digest, "federation", "<e>.<v>", sigs, keys)` returns at least one signer. The keys are the PEM in `PublicKeys`.
    4. **Each region of the federation:** the values come from `regions/<r>.vars.hcl` when it exists (none otherwise). `CheckFederationStack` with `FederationFields{AllowedKinds: cfg.AllowedKinds}` has no errors; its diagnostics are returned with the region named.
    5. **The pair:** it equals `Next`. `Next` is `(p.Epoch, p.Version+1)` of a valid current pointer `p`. Without one it is `(recorded epoch or 1, 1)`; the recorded epoch is `bus.MetaFederationEpoch` on `KV_fed-config`.
    6. **Writes:** put the object; update `current` with the revision read in step 5; write `history.<e>.<v>` (C7).
- **`Current`, `History`, `Package`:** read access, answered locally. `Current` reports `Mirror` when this region's `KV_fed-config` is a mirror. An invalid pointer is returned as `Pointer == nil` with a warning.
- **`OriginCheck`:** publish access, answered locally.

- [ ] **Step 1: Write the failing tests** (in-process single-region federation of the F1 helpers; the origin is its own region):
  - `TestFederationPublish_FirstAndNext`: publish pair (1,1) → `Current` shows it, `History` has one item with the key ID as signer, `Package` returns the envelope byte-equal; then (1,2) passes and (1,4) fails with a "next pair" error.
  - `TestFederationPublish_Race`: two goroutines publish (1,1) with different keys; exactly one succeeds; the object holds the winner's signatures; `History` has one item.
  - `TestFederationPublish_Refusals`, each → error and no write:
    - a job in the package;
    - a region file that turns on a job in `us` only (the error names `us`);
    - a remote source;
    - a signature of another pair;
    - no valid signature;
    - a digest mismatch;
    - 8 MiB + 1;
    - a request to a non-origin region;
    - a token with `federation { policy = "read" }`.
  - `TestFederationPublish_AfterPromotion`: with `MetaFederationEpoch = 3` recorded and no pointer, `Next` is (3,1).
  - `TestFederationCurrent_InvalidPointer`: a raw `current` value that doesn't validate → `Pointer == nil` and one warning, and `Next` comes from the recorded epoch.
  - `TestFederationEndpoint_ACL`: read without a token is refused; `read` passes for Current, History and Package; OriginCheck needs `publish`.
- [ ] **Step 2: Run them to see them fail** (in the container): `-run 'TestFederation(Publish|Current|Endpoint)' -timeout 15m`.
- [ ] **Step 3: Implement** to the rules above.
- [ ] **Step 4: Run the tests, and then `-race` on the race test.**
- [ ] **Step 5: Commit** ("federation: publish, read and check the configuration package").

### Task S5: The event topic `Federation`

**Files:**
- Create: `norca/norca/federation_events.go`
- Create: `norca/norca/stream/topics_federation.go`
- Modify: `norca/norca/consul_kv_events.go` (`leaderEventTopics` gets `TopicFederation`)
- Modify: `norca/norca/federation_streams.go` (`federationLeader` starts the watch loop with `busRetryLoopConn`); `norca/norca/server.go` (the default promotion hook publishes the event)
- Test: `norca/norca/federation_events_test.go`

**Interfaces:**
- Consumes: S2 (the types), S1 (the read check).
- Produces:
  - `func (s *Server) publishFederationEvent(typ string, ev structs.FederationEvent)`.
  - The topic policy: subscribe and per-event check with `AllowFederationRead`.
  - The event key is the object name, or the region for a promotion.

- [ ] **Step 1: Write the failing tests:**
  - `TestFederationEvents_PointerChanged`: a subscription to `Federation` with a `read` token sees `FederationPointerChanged` with pair (1,1) after a publish. It sees nothing for a raw invalid `current` value, and nothing twice for the same pair after a leader restart of the watch.
  - `TestFederationEvents_ACL`: a token without the federation rule is refused at subscribe.
  - `TestFederationEvents_Promoted`: an origin move in the three-region helper emits `FederationOriginPromoted` with the new epoch in the new origin's region.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.**
  - **The watch loop** watches `current` of the region's own bucket with `jetstream.KeyValue.Watch`. It emits on a valid value whose pair differs from the last one it emitted.
  - **Leadership:** the loop holds no state across leaderships, so a new leader emits the current pointer once. The F3 operator orders by pair and ignores a repeat.
  - **The promotion event** comes from the hook: `noFederationPromotionHook` stays the test default only where a test sets it.
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("federation: the Federation event topic").

### Task S6: The version in the capacity metadata (D3, C1)

**Files:**
- Modify: `norca/norca/bus/federation.go` (`MetaFederationVersion`)
- Modify: `norca/norca/federation_streams.go` (`syncFederationCapacityEpoch` → `syncFederationCapacityMeta`; `decideOldOrigin`)
- Test: `norca/norca/federation_origin_test.go`

**Interfaces:**
- Produces: `bus.MetaFederationVersion = "norca.federation.version"`.
  - **While `KV_fed-config` is a source,** the capacity source carries the version of the valid current pointer, or no key without one.
  - **When it is a mirror,** the key is removed.
  - **The gate:** epoch > own epoch **and** version ≥ own version. Own is the old origin's pointer, (0,0) when there is none.

- [ ] **Step 1: Write the failing tests:**
  - `TestFederationOrigin_GateWaitsForVersion`: the old origin is at (1,5) and the new origin promotes a mirror at (1,3) to (2,3). The old origin keeps its sources and logs one error naming 3 and 5. After two publishes on the new origin it is at (2,5), and the old origin discards its sources.
  - `TestFederationOrigin_GateEqualVersion`: promotion at the same version → discards within one pass after the epoch shows.
  - The existing origin tests still pass.
- [ ] **Step 2: Run them to see them fail** (container, `-timeout 20m`, not parallel).
- [ ] **Step 3: Implement.** The log line reads: "the new origin <o> is at version <v>, below this region's <own>: publish on <o> until it reaches <own>, or move the origin back".
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("federation: the old origin waits for the new origin's version").

### Task S7: HTTP and the API client

**Files:**
- Create: `norca/command/agent/federation_endpoint.go`, `norca/api/federation.go`
- Modify: `norca/command/agent/http.go`
- Test: `norca/command/agent/federation_endpoint_test.go`, `norca/api/federation_test.go`

**Interfaces:**
- Consumes: S4 (the RPCs), S2 (the types).
- Produces, in `api`:

```go
func (c *Client) Federation() *Federation
func (f *Federation) Publish(req *FederationPublishRequest, q *WriteOptions) (*FederationPublishResponse, *WriteMeta, error)
func (f *Federation) Current(q *QueryOptions) (*FederationCurrent, *QueryMeta, error)
func (f *Federation) History(q *QueryOptions) ([]*FederationHistoryItem, *QueryMeta, error)
func (f *Federation) Package(name string, q *QueryOptions) ([]byte, *QueryMeta, error)
func (f *Federation) OriginCheck(q *WriteOptions) (*FederationOriginCheck, *WriteMeta, error)
```

The `api` types mirror the `structs` ones field by field.
- **The package bytes** travel as base64 JSON in `Publish`, and as `application/octet-stream` in `GET /v1/federation/package/<name>`.
- **A name** that `ParseFederationObjectName` refuses is a 400.
- **The HTTP body limit** of `PUT /v1/federation/package` must admit 8 MiB of package as base64: set the route's limit to 12 MiB if the default is lower.

- [ ] **Step 1: Write the failing tests:** the HTTP tests cover each route with the agent test server in a one-region federation: method checks, 400 for a bad name, 403 without a token. Then an api round trip `Publish` → `Current` → `Package`.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests and see them pass.** Also run the compliance audit from the norca root: 0 FAIL.
- [ ] **Step 5: Commit** ("api: the federation endpoints").

## Part D: norca-deployer

### Task D1: The deployer takes Rigger

**Files:**
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Produces: the deployer module can import:
  - `github.com/bacanoo-io/norca/rigger` (and `/sign`, `/fedpackage`);
  - `github.com/bacanoo-io/norca/rigger/cli/norcaapi`.

- [ ] **Step 1: Make the change.**
  - Add `replace` lines for `rigger => ../norca/rigger`, `rigger/cli => ../norca/rigger/cli`, `norca/jobspec2`, `norca/helper/resourcespec` and `norca/helper/externalspec`, with the paths of `rigger/cli/go.mod`.
  - The `replace` lines of hcl and go-cty to the forks are already there (from `deps/hcl-fork`). Keep them.
  - Add a blank import of `norcaapi` in a temporary file, so that `go mod tidy` keeps it. D2 replaces that file with the real import.
- [ ] **Step 2: Build and test the whole deployer.** Run `go build ./... && go test ./... -count=1 -timeout 15m`. Expected: PASS. A failure is reported to the user with the failing test. Don't work around it.
- [ ] **Step 3: Commit** ("deps: take Rigger").

### Task D2: `norca-federation publish`

**Files:**
- Create: `cmd/norca-federation/main.go`, `internal/federation/publish.go`, `internal/federation/client.go`
- Modify: `Makefile` (`build` and `notices`), `THIRD_PARTY_NOTICES.md` (regenerated)
- Test: `internal/federation/publish_test.go`

**Interfaces:**
- Consumes: R2 (`VendorStack`), R3 (`CheckFederationStack`), R4 (`FederationFields`), R5 (`sign.Sign`, `fedpackage.Write`), S7 (`api.Federation`).
- Produces:

```go
type PublishOptions struct {
	Dir          string
	KeyPEM       []byte
	KeyPassword  []byte
	Message      string
	AllowedKinds []string
	// VendorOut, when set, also writes the vendored stack there for review.
	VendorOut string
}

type Publisher struct {
	Engine *rigger.Engine
	API    FederationAPI // Current and Publish; the api client in main
}

func (p *Publisher) Publish(ctx context.Context, o PublishOptions) (*api.FederationPublishResponse, error)
```

**The command line:** `norca-federation publish <dir> -key <file> [-message <text>] [-allowed-kind <k>]... [-vendor-out <dir>]`. The address and token come from `NORCA_ADDR` / `NORCA_TOKEN` and the TLS variables, as the norca CLI reads them. The key password comes from `NORCA_FEDERATION_KEY_PASSWORD`.

**The order:**
1. Vendor the stack (`VendorStack`).
2. For every `regions/*.vars.hcl`, and once without values, run `CheckFederationStack`, and stop at the first error with the region named.
3. Read `Current` for `Next`.
4. Digest the vendored stack, and sign `(digest, "federation", "<e>.<v>")`.
5. Pack the stack with `Stack.Archive` and the envelope with `fedpackage.Write`.
6. Send `Publish` with the public key and the message. Print the pointer and any warnings.

- [ ] **Step 1: Write the failing tests** (a fake `FederationAPI`; the stacks from a `MapFS` written to `t.TempDir()`):
  - `TestPublish_SendsNextPair`: the fake's `Next` is (2,7). The request has `Epoch=2, Version=7`, the digest equals `Stack.Digest` of the vendored stack, and `sign.VerifyStatement` accepts the signature for `"2.7"`.
  - `TestPublish_RegionFileRefused`: `regions/us.vars.hcl` turns on a job → error naming `us`, and no `Publish` call.
  - `TestPublish_DigestCoversRegionFiles`: changing `regions/eu.vars.hcl` changes the digest.
  - `TestPublish_TooLarge`: an envelope above 8 MiB → error, and no call.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.** `main.go` wires the engine with the host of the norca CLI (`norcaapi` decoders and kinds) and a local fetcher. The program's subcommands follow `cmd/norca-gitops/main.go`.
- [ ] **Step 4: Run the tests and see them pass.** Then `go build ./cmd/norca-federation`.
- [ ] **Step 5: Commit** ("norca-federation: publish a configuration package").

### Task D3: `status`, `history`, `origin check`

**Files:**
- Create: `internal/federation/status.go`, `internal/federation/origin.go`
- Modify: `cmd/norca-federation/main.go`
- Test: `internal/federation/status_test.go`, `internal/federation/origin_test.go`

**Interfaces:**
- Consumes: S7.
- Produces:

```go
func Status(ctx context.Context, a FederationAPI, w io.Writer) error
func History(ctx context.Context, a FederationAPI, w io.Writer) error
func OriginCheck(ctx context.Context, to string, apis map[string]FederationAPI, w io.Writer) (warn bool, err error)
```

**Flags:**
- `status [-region <r>]`: with `-region`, the request goes to that region (`?region=`) with the token in use.
- `origin check -to <r> -region-token <r>=<file>...`: `origin check` asks every region it has a token for.

**The output of `origin check`:**
- Each region with its pointer and `origin` or `mirror`.
- A warning line when `<to>` is not at the highest pair among the answers.
- A warning when `<to>` holds no pointer at all.
- The exit code is 1 on a warning.

- [ ] **Step 1: Write the failing tests:**
  - golden output for `Status` (with a pointer, without one, with a warning);
  - golden output for `History`, three items newest first;
  - `OriginCheck` with fakes for eu (1,5), us (1,3) and ap (1,5): `-to us` warns, `-to ap` doesn't, and an unreachable region is printed as such without failing.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("norca-federation: status, history and origin check").

### Task D4: The plan's `federation` block and its checks

**Files:**
- Modify: `pkg/plan/types.go` (`Federation`), `pkg/plan/validate.go`, `pkg/plan/loader.go` (record whether `security.verify_server_hostname` was written)
- Create: `pkg/plan/federation.go` (`CheckFederationDirectory`)
- Modify: `cmd/norca-deployer` (validate and apply call the directory check), `doc/multi-region.md`, `doc/configuration.md`
- Test: `pkg/plan/federation_test.go`

**Interfaces:**
- Produces:

```go
type Federation struct {
	AuthoritativeRegion  string            // kept until F6
	Join                 []string
	ReplicationTokenFile string            // kept until F6
	Origin               string            `yaml:"origin,omitempty"`
	Regions              []string          `yaml:"regions,omitempty"`
	Labels               map[string]string `yaml:"labels,omitempty"`
	Weight               int               `yaml:"weight,omitempty"`
	AllowedKinds         []string          `yaml:"allowed_kinds,omitempty"`
	CIDRs                []string          `yaml:"cidrs,omitempty"` // C5
}

func (p *DeploymentPlan) FederationMode() bool // Origin != ""
func CheckFederationDirectory(planPath string, self *DeploymentPlan) error
```

(JSON tags as the yaml ones.)

**`Validate` with `origin` set:**
- `authoritative_region` is empty or the own region;
- `regions` holds `origin` and the own region, without repeats;
- `tls_enabled` is on;
- `security.acl.enabled` is on;
- `security.pki.spiffe.trust_domain` is set (not derived);
- `weight` ≥ 0;
- a plan with `join` and no `pki.ca_cert_path` (it would generate a CA) is an error that names `ca_cert_path` and the directory of the plan;
- `verify_server_hostname` defaults to true; written false, it warns.

**`CheckFederationDirectory`:** loads every `*.yaml`, `*.yml` and `*.hcl` plan of the plan's directory that has `federation.origin`. Each must have the same `origin`, the same `regions` set and the same `trust_domain`. Each must name a CA certificate file with the same content. A region of the list may lack a plan there; that only warns.

- [ ] **Step 1: Write the failing tests** (table over plan texts in `t.TempDir()`): one error per rule above, matched by a substring of its message; a valid three-plan directory passes; the warning for `verify_server_hostname = false` is returned.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement**, and write the keys into the two doc pages, in the style of the page.
- [ ] **Step 4: Run the tests and see them pass**, and then the whole `pkg/plan`.
- [ ] **Step 5: Commit** ("plan: the federation block of the regional mode").

### Task D5: The agent block, the ports and the token secret

**Files:**
- Modify: `internal/engine/generator.go` (the server's `federation {}` block; no `authoritative_region` when the plan is in the federation mode)
- Modify: the firewall rule generation (C5)
- Modify: `internal/engine/postcluster.go` or `runner.go` (the binding's policy, token and secret)
- Test: `internal/engine/generator_test.go`, `internal/engine/federation_test.go`

**Interfaces:**
- Consumes: D4.
- Produces:
  - **The agent block:** inside `server {}`, `federation { origin, regions, labels, weight, allowed_kinds }`.
  - **Ports:** the federation CIDRs on servers only, for 4647, 4648 (tcp and udp) and `ports.bus_leafnode`.
  - **The policy** `federation-binding`, with:
    - `federation { policy = "read" }`;
    - `namespace "*" { policy = "write" }`;
    - `node_pool "*" { policy = "write" }`;
    - `operator { policy = "write" }`;
    - `quota { policy = "write" }`.
  - **The token:** a client token with that policy, named `federation-binding`. Step 3 first checks what the release API needs for the `acl-*` kinds. If it needs a management token, the binding's token is a management token instead, and the commit and the report say so. It is stored once in the secret `norca-system/federation-binding`, item `token` (`operator.TokenItem`), and is not created again while the secret holds a token the cluster accepts.

- [ ] **Step 1: Write the failing tests:**
  - the generator renders the block with each key, with `allowed_kinds` empty or set;
  - no `authoritative_region` line appears in the federation mode;
  - the firewall rules hold the three ports on servers for `federation.cidrs` and none on clients;
  - the token step creates the policy, the token and the secret on a fake cluster, and a second run creates nothing.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.** The token step runs after the per-region ACL bootstrap. That bootstrap needs no change: with `authoritative_region` empty `IsReplicaRegion` is false. A test pins that every region of the mode bootstraps its own ACLs and writes its own policies.
- [ ] **Step 4: Run the tests and see them pass.**
- [ ] **Step 5: Commit** ("engine: the agent federation block, its ports and the binding's token").

### Task D6: The three-region example

**Files:**
- Create: `examples/federation/eu.hcl`, `examples/federation/us.hcl`, `examples/federation/ap.hcl`, `examples/federation/README.md`, `examples/federation/package/` (a small package: one namespace, one ACL policy, `regions/us.vars.hcl`)
- Test: `examples/federation_test.go` (or the test file the existing examples use)

- [ ] **Step 1: Write the failing test** `TestFederationExample_Renders`:
  - each plan loads and validates;
  - `CheckFederationDirectory` passes for each;
  - the agent config of each server holds `federation {` with origin `eu`;
  - `CheckFederationStack` passes on `package/` for each region.
- [ ] **Step 2: Run it to see it fail.**
- [ ] **Step 3: Write the example.** Use placeholder addresses from the documentation ranges (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24). The README shows the order of a first setup: plans, apply per region, `norca-federation publish`.
- [ ] **Step 4: Run the test and see it pass.** Then run the whole deployer suite, `go vet`, `gofmt -l` and `golangci-lint run`.
- [ ] **Step 5: Commit** ("examples: a federation of three regions").

## After the tasks

- A final review of the whole of both branches, against the spec and these rulings.
- Report to the user the open points: the C-calls, any kind S3 found, and any test D1 found broken.
- Update the design text through the user: §3.2's "F2a decides" sentence, §4.3's Capacity row (C2), and §7.2's CIDR key (C5). Record D1 to D3 in its Decisions.
