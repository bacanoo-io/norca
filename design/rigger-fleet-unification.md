<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Rigger and the workbook: fleet layers, plain files in stacks, server-only execution (design)

Status: design approved by the maintainer on 2026-12-15 (implementation with Opus 5.5, high effort), including the calls of the builder check. **Built 2026-12-15 to 17** (among others `0f569d7f63`, `c0a73a0414`, `1189f11c39`; the workbook in norca-deployer `ab084ff`). The text below is the design as it was written before that; "today" in it means the state before. Decisions are the maintainer's unless marked "call".

## Intent

Every region is now its own cluster ([what holds since when](raft-topology-and-cross-region.md)). The maintainer's
observations:
- Configuration has two levels: what applies to every region, and settings, stacks and modules of one
  region. Today only variable values differ per region (`regions/<region>.vars.hcl`), and the workbook has
  no per-region variant at all.
- A plain job cannot be deployed with Rigger: everything goes through a stack and a module. Even one ACL
  policy needs a local module.
- The server cannot resolve local files of a stack.
- Rigger works in two different ways: locally, and on the server (`--server`, the UI, GitOps, the
  deployer). The two can resolve sources differently and give different results.

## Goals

- **Fleet layer.** Write once what applies to every region (the *fleet*). Next to it, each region may have
  its own stacks, modules, objects and values. The same layering works for Rigger stacks and for the
  deployer workbook.
- **Plain files in stacks.** A stack (and a part) may hold job files and resource files directly, without a
  module.
- **Execution on the server only.** Every command that changes or reads the cluster runs on the servers.
  The local side only validates, tests and renders.
- **Two tools, one purpose each.**
  - `rigger` is the authoring tool.
  - `norca rigger` is the operations client.

## Non-goals

- Replicating anything between regions. Each region applies its own stack from git ("one write, one
  region", `patent-review-2026-11-26.md` section 13).
- Merging two files of the same object. A layer replaces a file whole.
- Removing the workbook. It stays; it gains layers.

## Anti-goals

- A plan that differs depending on where it was started.
- A server that fetches from git or OCI with credentials it should not have. The client resolves sources
  with its own credentials.
- A silent takeover of an object nobody owns.

## Decisions

### 1. Names: `fleet`, `regions/<region>`, `shared`

- `fleet` is the layer that applies to every region, in the workbook and in stacks. The maintainer chose
  `fleet` over `common` and `federation`:
  - `federation` was just removed, and it suggests coupling;
  - `global` is the default region name and a registry name.
- `regions/<region>/` holds what is specific to one region.
- The workbook's inner `global/` directory (cluster-wide objects of one region) is renamed `shared/` (first `cluster/`; the maintainer chose
  `shared/` on 2026-12-16), and its generated stack `workbook-global` becomes `workbook-shared`. There are no released versions, so
  there is no migration.

Layout of one GitOps repository for every region:

```
platform/
├── workbook/
│   ├── fleet/                          every region
│   │   ├── shared/acl/policies/developer.acl.hcl
│   │   ├── shared/namespaces/apps.namespace.hcl
│   │   └── namespaces/apps/jobs/api.norca.hcl
│   └── regions/
│       ├── eu/
│       │   ├── workbook.hcl            layers = ["../../fleet", "."]
│       │   └── shared/quotas/apps.quota.hcl
│       └── us/workbook.hcl             layers = ["../../fleet", "."]
└── stacks/
    ├── fleet/                          a part: every region
    │   ├── stack.hcl
    │   ├── reader.acl.hcl              plain resource file
    │   ├── worker.norca.hcl            plain job file
    │   └── modules/...
    └── regions/
        ├── eu/stack.hcl                part "fleet" { source = "../../fleet" }
        │                               module "eu-cache" { ... }
        └── us/stack.hcl
```

### 2. Workbook layers

- The manifest's `layers` (designed in `norca-deployer/design/platform-management-design.md` 6.2, refused
  today) is built: `layers = ["../../fleet", "."]`.
- Layers resolve by relative path, and a later layer wins per file. A file only in the region directory
  adds to the fleet.
- **Call:** a region removes a fleet file with an `_ignore.hcl` listing paths. The manifest names
  `_ignore.hcl` as "not supported yet", and this design builds it. Without it, a region could not drop a
  fleet object.
- A run (or a binding) of region `eu` targets `workbook/regions/eu`.
- The `values` of the `region` block keep applying to written stacks.

### 3. Rigger: plain files in stacks and parts

- **Plain files.** A stack directory, and a part, may hold job files and resource files directly, with the
  workbook's extensions and formats: `.norca.hcl` job, `.acl.hcl`, `.role.hcl`, `.namespace.hcl`,
  `.quota.hcl`, `.pool.hcl`, `.var.hcl`, `.intention.hcl`, `.object.hcl`, and so on.
  - They form the stack's own release (**call:** named after the stack), with owner, prune and drift like
    any release.
  - A plain job may name its namespace. The release is in the stack's namespace, as a module release is.
  - **Call:** the rules of the workbook apply to the file names (lower case, the file name is the object
    name, one object per file).
- **Parts, extended.** A part may hold modules and plain files. A region stack includes the fleet with
  `part "fleet" { source = "../../fleet" }`. It may override the part's variables (the part block's
  `values`, or `regions/<region>.vars.hcl`) and switch an element off (`enabled`).
  - **Call:** parts stay one level deep. A part cannot include a part.
  - **A local part locks its own sources (maintainer, 2026-12-16).** A local part may use registry and git
    modules. It keeps them in its own `rigger.lock.hcl`, next to its `stack.hcl`; `rigger stack sync` in
    the part's directory writes it. The including stack takes the part's locked versions; its own lock
    does not repeat them. The modules keep their source kind (`registry`, `git`) and their signatures, so
    a namespace that requires signed registry sources accepts a fleet part built from them. Without this,
    a registry module copied into the part would be `local` and refused there.
- **Region values.** The existing per-region values stay. They apply to the stack and its parts:
  default < region file < run values.
- **Bindings.** A GitOps binding of region `eu` points to `stacks/regions/${region}` (the `${region}`
  placeholder of task D2 also works in the path). That gives one plan, one lock and one operation per
  region.

### 4. Execution: server only, the client uploads

- **`norca rigger`** (operations): `plan`, `apply`, `destroy`, `status`, `install`, `registry`, `operation`.
  - It resolves the stack and every source it uses on the client, with the client's credentials (git, OCI,
    registry, local files). It packs the result, the same set `rigger stack vendor` writes, and uploads it.
  - The servers evaluate exactly that package, with the region of the servers.
  - There is no local apply. The `--server` flag and `RIGGER_SERVER` go away.
  - One per-stack lock and one operation log serve the CLI, the UI, GitOps and the workbook.
- **`rigger`** (authoring): `validate`, `test`, `render`, `fmt`, `vendor`, the generators, `publish`, `key`,
  `index`, `login`, `cache`. It never changes a cluster.
  - `render --region <r>` shows what a region would get, including the fleet part and the region values.
  - Generators stay in the `rigger` program only (an earlier decision).
- **Server-side file resolution** is resolution inside the uploaded package. A stack may refer to
  `../modules/x` or a local file anywhere in the package. There is no server directory of sources.
- **Sources a server may still fetch itself:** published stacks and registry modules from its synced
  registries, as today. That serves the UI and installs by name.
- **Call:** a package records the resolved version and digest of each source. The server checks the
  signatures it is configured to require (`trusted_keys`, the stack's `trust` block) against the package.
  Whether such a stack counts as `serverRendered` for admission is decided in the plan; today a stack sent
  as files does not.
- **The deployer.** `run_on: local` and `run_on: server` become one path: the deployer calls `norca rigger`
  or the API with the package. `mode: standalone` goes.

### 5. The other places that write the same objects

- **The deployer `plan.yaml`.** Only what raises the cluster stays: the bootstrap token and the first
  binding. Its `security.acl.policies`, `namespaces` and `node_pools` give a warning that names the
  workbook file to use instead.
  - **Call:** a warning, not a refusal, in this design. A refusal can follow.
- **The CLI apply commands** (`norca acl policy apply` and the like) stay for ad hoc work.
  - A release takes over an object nobody owns only with an explicit `--adopt` (the run option of the
    workbook, GitOps and `norca rigger`).
  - Today the takeover is silent. Changing that is a decision of this design.

### 6. Change handling: a stack that has not changed is not sent (added 2026-12-16)

A region can hold thousands of jobs in hundreds of stacks. Before this decision, every GitOps or workbook
run uploaded every stack, and the servers rendered each one only to find most of them unchanged. Now only
a changed stack travels. The maintainer chose this over two alternatives:
- a content-addressed blob store on the servers, which would need replication, garbage collection and quotas;
- servers that fetch from git, which contradicts decision 4.

- **The servers remember what they applied.** Per stack (namespace and stack name) they keep the record of
  the last apply that succeeded in full:
  - the package digest: the SHA-256 of `Package.Archive`, which is the same bytes for the same stack;
  - the values hash;
  - an evaluation digest of what the servers add themselves: the server's Rigger version, its region,
    and the settings the evaluation reads.

  The record is small, lives in the replicated state, and goes when the stack is destroyed.
- **One check per run.** Before uploading, the deployer and the GitOps operator send one batched check:
  - the request carries a list of {namespace, stack, package digest, values hash}, with at most 1000
    entries per request; a larger run sends several requests;
  - the servers answer each entry `unchanged` or `send`, and `send` comes with a reason: `new`, `package`,
    `values`, `servers`, `failed` (the last apply did not succeed in full) or `missing` (a release of
    the stack is gone).
- **Only `send` entries upload a package.** An `unchanged` stack is reported as unchanged in the run's
  outcome and plan. Nothing is rendered for it. This matches what an upload of the same content
  gives today: the servers do not apply a drifted release of unchanged content again.
- **Drift handling stays as it is.** It works from the stored revisions, not from uploads.
- **The first run, or a run after the servers lost the record, sends everything.** `--full` on the
  deployer's workbook and stack commands, and a binding option of the same name, send everything
  on purpose.
- **Permissions.** An entry needs the same permission as a plan of that stack. An entry in a namespace the
  token cannot plan is answered `send` with no reason, which tells nothing about the stack. The upload
  that follows fails with the usual permission error.
- **`norca rigger stack apply`** of one stack keeps sending its package. Skipping is for runs of many
  stacks.

## Calls made after the builder check (2026-12-15)

The maintainer may correct any of these.

1. **Layering happens before the loader.** The workbook loader sees one merged virtual tree: the files of the
   layers, a later layer winning per path. Only the root directory's `workbook.hcl` counts: `requires`,
   `stack_order`, the namespace of `workbook-shared`, and `layers` itself. A `workbook.hcl` inside a layer
   is a validate error. A layer only contributes files.
2. **Releases of plain files.**
   - The plain files of a stack form the release `<stack>`.
   - The plain files of a part form their own release `<part>`, for example `fleet` (plan ruling R-a: the
     existing `<part>-<module>` prefix rule, and each region is its own cluster). A region stack's own
     objects and the fleet's objects therefore stay separate releases. Two stacks of one namespace that
     include the same part would both claim that release; the second is refused as owned by another stack.
   - A module whose name collides with one of these names is a validate error.
   - A plain file that moves into a module is a delete in one release and a create in another. `--adopt`
     moves it in one run; without it, the plan refuses the create while the old release still owns the
     object.
3. **`serverRendered` and trust.**
   - An uploaded package is evaluated on the server, so its result counts as server-rendered.
     `serverRendered` keeps its meaning: rendered by the servers, not by a client.
   - Where the sources came from is a separate question. The package records, per source, its kind
     (`registry`, `published`, `git`, `oci`, `local`), its version and its digest.
   - The server verifies signatures wherever `trusted_keys` or the stack's `trust` block require them.
   - Local files cannot be signed. A stack with local sources is refused when a required signature is
     missing, as an unsigned module is today.
   - Admission may read the source kinds, a new input, for example to allow only signed registry
     sources in a namespace.
4. **Resolution.**
   - A stack given as a directory is resolved and uploaded by the client.
   - A published stack or a registry module given by name (UI, `norca rigger install`, a stack named by
     reference) is resolved by the servers from their synced registries.
   - Both use one resolver in the library. A test pins that both give the same package for the same
     inputs.
5. **`rigger` keeps no cluster command.** `rigger plan`, `apply`, `status`, `destroy` and any other
   command that reads or changes a cluster are removed from the `rigger` program. Each prints the
   `norca rigger` command to use instead and exits 1.
   - `rigger test` stays offline, with no cluster and no server.
   - `rigger render` uses the same engine and the same package as the server. It can still differ where
     the server knows facts the client does not (node attributes, existing releases); it says so in its
     output.
6. **Values precedence**, lowest first:
   - module or part defaults;
   - the part block's `values` in the including stack;
   - `regions/<region>.vars.hcl` of the part;
   - `regions/<region>.vars.hcl` of the stack;
   - run values (the binding's `values_files` and `values`, the workbook `region` block's `values`, `-var`).

   `${region}` in a binding path is the region the binding resolves, as in task D2: the binding's `region`,
   else the servers' region.
7. **`_ignore.hcl`** (workbook):
   - It lists paths relative to the layered tree. An entry is an exact file path, or a directory path
     ending in `/` that drops everything below it. There are no globs.
   - Only the root directory may hold it.
   - An ignored object that is already applied is handled like a removed file: deleted with `--prune`, and
     otherwise reported as left over.
   - Stacks do not use `_ignore.hcl`; they switch an element off with `enabled`. The split is intended,
     because a stack's elements are named blocks and the workbook's are files.
8. **The deployer without a server.** Every Rigger stack of the deployer runs after the cluster is up,
   including the first binding of `plan.yaml`, so the servers are always there. A run before the
   servers answer waits for them, with the deployer's existing readiness wait, and then fails with a clear
   message. `mode: standalone` goes; nothing needs it.
9. **`--adopt`.**
   - It is needed only for an object that exists and has no owner.
   - An object owned by another release stays refused unless the release takeover (`-adopt` of a release
     today) is given; that rule is unchanged.
   - A GitOps binding cannot carry adopt persistently. `gitops run --adopt` stays one run.
10. **Renames.** `global/` → `shared/` and `workbook-global` → `workbook-shared` cover code, tests, the
    deployer examples, the lab cases and the docs. The builder lists the places in the plan. There is no
    migration of existing clusters (no released versions).

## Approaches considered

- **Layers: a directory convention, where the binding applies `fleet/` then `regions/<r>/` as separate
  stacks.** Rejected for stacks: a region could not change a fleet stack except by values, and the order
  is hidden. Chosen instead: the region stack includes the fleet as a part.
- **One stack for everything, with the workbook merged into stacks.** Rejected by the maintainer: the
  workbook stays.
- **Keeping two execution modes, with a test of equal plans.** Rejected: the server is the only place that
  changes the cluster.
- **Removing the `rigger` program.** Rejected: `rigger` stays the authoring tool and keeps the generators.

## Left to the builder

- The package format and the upload API. Start from what GitOps sends today and what `stack vendor`
  writes. The size limits and the de-duplication of unchanged files are the builder's choice.
- How `norca rigger` shows the server's diagnostics with file and line, as rich as the local output today.
- The order of the work across norca, the deployer, the registry, the lab and the docs, and the renames
  (`global/` → `shared/`, `workbook-global` → `workbook-shared`).
- Tests:
  - the same stack gives the same plan from the CLI, GitOps and the UI;
  - a fleet part with a region override;
  - a plain job in a stack;
  - workbook layers with `_ignore.hcl`;
  - adoption refused without `--adopt`.
