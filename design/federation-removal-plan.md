<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Federation removal and per-region values Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or
> superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for
> tracking.

**Goal:** remove from every repo:
- the final-regional federation: F1–F3 are on main, and the F4 branches are abandoned;
- the authoritative mode (its replication of ACLs, namespaces, node pools, quotas and secrets), as the
  maintainer decided on 2026-12-09.

Each region is then fully on its own. Rigger gains per-region values files at stack and module level, and the
GitOps binding gains a `${region}` placeholder and optional values files. With them, one repo configures
every region.

**Architecture:** the removal is one branch per repo, `chore/remove-federation`, cut from the mains of
2026-12-13. The inventory [federation-removal-inventory.md](federation-removal-inventory.md) lists every
symbol. The region values build on what F2 left in Rigger: the `regions/` directory, `Stack.RegionFiles`,
`HostRegion` and `WithRegion`. With them, one stack without a region serves every region, and each region's
servers take it as their own.

**Tech Stack:** Go 1.27.5, Rigger (HCL2, go-cty forks), NATS JetStream, codecgen v1.1.5, Hugo docs.

**Spec:** this plan, decided by the maintainer on 2026-12-13:
- "a federation-t eltávolítjuk, dokumentációk, tesztek, norca és deployer stb.";
- "a riggert csak az 1. ponttal, vagyis a regionális fájlokkal bővítjük";
- "rigger stack és modul szinten, kell a riggerben és a gitops-ban is";
- vendoring: "Megtartjuk";
- the authoritative mode: "amit nem fogunk használni eltávolíthatjuk és kivezethetjük" (2026-12-09), confirmed
  on 2026-12-13: "ott tartottunk, hogy kivettük a multi region dolgokat korábban".

The withdrawn spec, `final-regional-deployment.md`, is not an authority for anything here.

## Global Constraints

- **Branches and worktrees:** `chore/remove-federation` in each repo, worktrees under
  `E:/orchestrate/wt/fedrm/<repo>`. Bases: norca `93f180e81`, norca-deployer `d95ff7c`, norca-registry
  `89c6057`, norca-lab `ee33a76`, norca-doc `71c5307`. Nothing is pushed or merged by a worker.
- **Delete, don't disable:** no feature flag, no dead type, no comment that says the federation once existed.
- **Keep what the inventory keeps:** sections 1(c) and 2(b) "Keep", plus rulings R2–R7 below.
- **Commits:**
  - `git commit -s`, English; the body says what and why;
  - stage files by name, never `git add -A`;
  - end with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- **Wording:**
  - never write "clean room";
  - public docs never mention moving from Nomad or Nomad API compatibility;
  - code and public docs never reference `norca/design/*.md`.
- **Codec:** after any `structs` change, regenerate with codecgen v1.1.5 (`go install
  github.com/hashicorp/go-msgpack/codec/codecgen@v1.1.5` in the container), then run the touched structs and
  agent tests with and without `-tags codegen_generated`.
- **Checks before a task reports DONE (norca):** `go build ./...`, logcheck vet linux and windows,
  `TestMetricFamilies`, `clean-room-audit/compliance-audit.sh` from the norca root, THIRD_PARTY_NOTICES when a
  go.mod changes.
- **Checks before a task reports DONE (rigger and deployer):** golangci-lint v2.15.0 with 0 new issues.
- **Tests:**
  - linux tests run in the `norca-gotest` container (`$TEMP/dt.sh`);
  - at most 8 CPUs per container, 24 vCPU in total;
  - one test run at most 5 minutes, except the named package runs of a task;
  - native `-race` does not run on Windows.
- **Leftover check:** every task ends with `git grep -n -i -E 'federation|fedpackage|prune.?guarded|FEDLINK'`
  over the paths it touched. Each remaining hit must be Nomad-style multi-region (see the inventory's
  out-of-scope list) or a ruled keep, and the report lists them.
- **Skills:** every worker and reviewer loads the full cc-skills-golang set (golang-how-to first); `nats` for
  the bus task; golang-cli for CLI tasks.
- **Licences:** norca and Rigger are MPL-2.0; the deployer is Apache-2.0.

## Rulings

- **R1:** the held deletions, PruneGuarded, the unowned take-over and the lineage signatures all go. Only the
  region files are carried over.
- **R2:** vendoring stays (`rigger/vendor.go`, `Engine.VendorStack`, the `vendor/` dir), and gets a command:
  `rigger stack vendor [dir]`.
- **R3:** local parts stay; they are general.
- **R4:** `regions/`, `Stack.RegionFiles`, `HostRegion` and `WithRegion` stay. The servers build every stack
  engine `WithRegion(<their region>)`:
  - a stack that names no region is of the servers' region (before F1 it was of global and refused
    elsewhere);
  - a stack that names another region is still refused, with the pre-F1 message.
  - Cost if wrong: a stack once sent without a region to a non-global region was refused and is now applied
    there. Nothing is released, so nothing breaks.
- **R5:** the JetStream domain `fed-<region>` goes; the bus runs without a domain, as before F1.
- **R6:** the deployer drops its Rigger requires, the replace block and the hcl/go-cty fork replace, if
  `go mod tidy` shows nothing else needs them.
- **R7:** `internal/tree/importer_storage.go` keeps never writing the two scheduler emergency switches. It is
  a general safety rule.
- **R8:** norca-gitops becomes 0.3.0 without the federation. The user tags, signs and indexes it.
- **R9:** the design docs `final-regional-deployment.md` and its F1d–F4 plans are deleted by the user. The
  controller rewords the other design docs (inventory 1(d)), and the user commits them.
- **R10:** the F4 branches and worktrees (`E:/orchestrate/wt/fed-f4/*`) are abandoned; the user deletes them.
- **R11:** the authoritative mode is removed now (tasks N4, D3), as section "The authoritative mode" lists.
  Multi-region jobs went on 2026-12-05. After this, nothing replicates between regions, and every token is
  regional.
- **R12:** the lab case `multiregion` is rewritten (task L1).
  - It runs two regions with no authority.
  - It checks that RPC forwarding by `-region` still works.
  - One GitOps repo is bound in both regions, and its `regions/<r>.vars.hcl` give each region different
    values.
  - The case `federation` goes.

## Per-region values (the new behaviour)

**Stack:**
- `regions/<region>.vars.hcl` in a stack directory sets values of the stack's variables in that region.
- The region is `Stack.Region()`: the rigger block's region, else the engine's region (the servers'), else
  `global`.
- Precedence, lowest first:
  1. the variable's default;
  2. the region file;
  3. the values of the run: `-var-file` / `-var` of the CLI, the GitOps `values_files` and inline values, the
     deployer's values.
- A missing file means no region values.
- An entry of `regions/` that is not `<name>.vars.hcl`, with `<name>` a valid region name, is a load error. A
  name that starts with a dot is ignored, as the digest ignores it.
- A variable the stack does not declare, set in a region file, is an error that names the file and the
  variable. A file of another region is never read, but `rigger stack validate` and `rigger stack publish`
  validate every region file, each as its own value set, as they do `values/*.vars.hcl`.
- The digest covers `regions/`, as today.
- The stack plan records the file it used (`StackPlan.RegionFile`, empty if none), and `rigger stack plan`
  prints `Region values: regions/eu.vars.hcl`.

**Module:**
- `regions/<region>.vars.hcl` in a module directory sets values of the module's variables. Its region is the
  `Install.Region` of the release: the stack's region, or that of the release request.
- Precedence, lowest first: the variable's default, then the module's region file, then the values the
  release gets (the `values` of the module block, the install values).
- `regions/` joins the directories a module may have: `files/`, `examples/`, `tests/`, `regions/`. The module
  digest and signature cover it.
- The same rules as the stack apply: the naming, the undeclared variable, the validation of every file by
  `rigger module validate` and publish.
- A stack's local module or part gets the same treatment, as each is a module or a stack.

**GitOps binding (deployer daemon and operator Binding kind):**
- An entry of `values_files` may contain `${region}`. It is replaced by the binding's `region`, else by the
  region of the servers (read as `DestroyStacks` reads it today, `serversRegion`).
- An entry that ends in `?` is optional: a missing file is skipped. Without `?`, a missing file is an error,
  as today.
- Any other `${...}` is refused when the binding is validated.
- The stack's own `regions/` file needs nothing from the binding: the servers apply it (R4).

## The authoritative mode (what N4 and D3 remove)

| Where | What |
| --- | --- |
| Norca server | <ul><li>`server.authoritative_region` (`command/agent`, `norca/config.go`)</li><li>the forwarding of writes to the authority in the ACL, namespace, node pool and quota endpoints: writes are local</li><li>the eight replication loops and their list and get forwarding (`leader.go`, `leader_quota.go`)</li><li>the authority checks of `object_endpoint.go`, `node_endpoint.go`, `core_sched.go`: garbage collection runs in each region for its own data</li><li>the replica side of the secrets (`secrets_replication.go`, the `replicate` field of a secret and its check in `secrets_kv.go`)</li><li>the mTLS trust domain from the authority (`mtls_ca.go`): it comes from the own region</li><li>the delete checks of a namespace or node pool that ask every region for jobs (`namespace_endpoint.go`, `node_pool_endpoint.go`): they become local, as namespaces and node pools are no longer replicated</li></ul> |
| Auth methods | `token_locality = "global"` and the forwarding of OIDC and JWT logins to the authority (`structs/acl.go`, `acl_endpoint.go`) |
| Object kinds | `ObjectKind.Replicated` (`structs/objects.go`) |
| ACL tokens | the `Global` field of a token, the CLI `-global` flag, the UI switch, the token type in the API docs: every token is regional |
| Backup | the manifest field `authoritative_region` (`backup/manifest.go`, `backup/manager.go`, `backup_server.go`, `structs/backup.go`, `api/backup.go`) and the full-restore branch of a region that is not the authority (`backup_full_restore.go`) |
| norca-deployer | `authoritative_region` and `replication_token_file` (`pkg/plan`), the replication token (`internal/engine/postcluster.go`, `runner.go`), the ACL bootstrap in the authority only, their validation, tests, examples and docs |
| norca-doc | the replication and the authority in `configuration/server.md`, `configuration/acl.md`, `configuration/mtls.md`, `concepts/acl.md`, `features/secrets/secrets.md`, `api/backups.md`, the deployer's `multi-region.md`, `configuration.md` and `_index.md`; in their place, the independent regions and one GitOps repo with region files |

**Kept:**
- Serf WAN;
- RPC forwarding by region (`-region`, `forwardRegion`);
- (the federation of the mTLS roots was kept here at first; task N5 removes it, by the maintainer's decision of
  2026-12-14);
- the per-region work the authority branch did: expired tokens collected, the leader's periodic work.

**Refused:** an agent config with `server.authoritative_region` fails with the message "authoritative_region is
no longer supported: every region is on its own; configure the regions with one GitOps repository and
regions/<region>.vars.hcl". The deployer refuses `authoritative_region` and `replication_token_file` the same
way.

## Review Focus

1. **A stack without a region, applied by servers of region `eu`:** it must get `regions/eu.vars.hcl` and be
   of `eu` in its releases' digests, and a re-plan must show no change.
2. **Explicit run values over a region file:** a GitOps `values_files` entry or a `-var` must win over the
   region file, variable by variable; the rest of the region file still applies.
3. **`regions/global.vars.hcl`** applies to a stack run on the global servers or in the CLI without a region.
4. **Case and odd names:**
   - `regions/EU.vars.hcl` on a case-insensitive checkout must not match region `eu`: match the exact names
     ReadDir lists;
   - `regions/notes.md` is a load error that names the file.
5. **An agent config with `authoritative_region` equal to its own region:** before, this was the normal
   single-region config. It is refused too, so the deployer's generator and every example config must stop
   writing it. The default config must not carry it either (`config.go` sets
   `AuthoritativeRegion: DefaultRegion`).
6. **After the removal, an old agent config with a `server { federation { ... } }` block:** it is handled as
   any unknown key of `server` is, with the same warning or error. No special case and no silent ignore.

---

## Task N1: norca — remove the federation transport and server

**Files:** inventory 1(a) and 1(b), the parts for the agent, CLI, ACL, API (`api/federation.go`,
`event_stream.go`, `operator_bus.go`), server (`server.go`, `config.go`, `leader.go`, `bus_*.go`,
`consul_kv_events.go`, `audit.go`, `cdc_leaf.go`, `testing.go`, `namespace_endpoint.go`,
`node_pool_endpoint.go`), `stream/topics_federation.go`, `structs/federation.go`, `structs/config/federation.go`,
`structs/bus.go`, `structs/event_topics.go`, the bus package, `structs.generated.go`. Not the release/rigger
apply parts; those are N2.

**Interfaces:**
- Produces: a server with no FEDERATION/FEDLINK accounts, no `/v1/federation/*` routes, no `Federation` RPC
  endpoint or event topic, no JetStream domain (R5), no `bus_leaf` Serf tag.
- `api.BusStatus` loses `Domain` and `FederationLinks`.

- [ ] **Step 1:** inline `federationServerName` into the bus route verifier (`"server."+region+".norca"`). Run
  `go test ./norca/norca/bus/ -run Route` and `./norca/norca/ -run BusServer`: PASS.
- [ ] **Step 2:** delete the files of 1(a) that belong to this task, and cut the 1(b) parts listed above. Keep
  the bus reload recheck, `repeatedFailure`/`failureClass`, the node-pool fixes, `openStore`.
- [ ] **Step 3:** `TestAgentConfig_FederationBlockUnknown`: an agent config with `server { federation {} }`
  gets the same outcome as another unknown key of `server` (whatever `config_parse.go` does for one). Adjust `TestCDCLeaf_AttachWithDomain` to the bus without a
  domain.
- [ ] **Step 4:** regenerate the codec, then:
  - `go build ./...`;
  - `go test ./norca/norca/bus/... ./norca/norca/structs/... ./norca/acl/... ./norca/api/...` and
    `./norca/command/agent/ ./norca/command/`, with and without `-tags codegen_generated` for structs and
    agent;
  - `go test ./norca/norca/ -run 'Bus|CDC|ConsulKV|Namespace|NodePool|Audit|Event' -timeout 25m`.
- [ ] **Step 5:** run the global checks and the leftover check, then commit
  `norca: remove the federation transport and its endpoints`.

## Task N2: norca and Rigger — remove the federation runs and holds

**Files:** inventory 1(a) and 1(b), the parts for release apply and rigger: `release_apply.go`,
`release_drift.go`, `release_endpoint.go`, `release_resources.go`, `object_delete_dependents.go`,
`rigger_host.go`, `rigger_operation.go`, `rigger_operation_kinds.go`, `structs/release.go`; `api/releases.go`,
`api/rigger.go`, `api/rigger_stack.go`; `rigger/apply.go`, `stack.go`, `federation.go`, `fedpackage/`,
`host/`, `sign/sign.go`, `cli/norcaapi/`, `cli/command/stack.go`; the agent's `release_endpoint.go` and the
rigger endpoint tests; `structs.generated.go`.

**Interfaces:**
- Consumes: N1's tree.
- Produces:
  - `rigger.ApplyOptions` without `Federation`/`PruneGuarded`; `rigger.DestroyStack` (no `DestroyStackWith`);
  - no `ReleaseOutcome.Held`, no `ReleasePlan.Held/Holding`, no `Change.Unowned/Held`;
  - `RiggerStackRequest` without the federation fields.
  - The server builds every stack engine with `rigger.WithRegion(s.Region())` (R4).
  - Kept: `Stack.Region`, `NamedRegion`, `RegionFiles`, `WithRegion`, `HostRegion`, `VendorStack`, local
    parts.

- [ ] **Step 1:** write `TestRiggerStack_RegionOfServers`:
  - servers of region `eu` plan a stack that names no region, and the plan's releases are of `eu`;
  - a stack that names `us` is refused with "the stack <name> is of the region "us", these servers of "eu":
    send the request to that region".
- [ ] **Step 2:** cut the parts listed above, restore the region check of `riggerStack`, and build every stack
  engine `WithRegion`. Reword the comments of `RegionsDir`, `HostRegion` and `RegionFiles` without "configuration
  package".
- [ ] **Step 3:** regenerate the codec, then:
  - `go build ./...`;
  - `go test ./rigger/... ./norca/api/...`;
  - `./norca/command/agent/ -run 'Rigger|Release'` with and without the tag;
  - `./norca/norca/ -run 'Rigger|Release|Object' -timeout 25m`;
  - golangci-lint v2.15.0 on rigger and rigger/cli.
- [ ] **Step 4:** run the global checks and the leftover check, then commit
  `rigger: remove the federation runs, holds and lineage signatures`.

## Task N3: Rigger — per-region values files, and `rigger stack vendor`

**Files:**
- `rigger/stack.go`: the region file read, the merge into the run's values, and `StackPlan.RegionFile`.
- `rigger/internal/lang/load.go` (`regions/` for modules) and `stack.go` (entry check).
- `rigger/evaluate.go` / `module.go`: the module region file, by `Install.Region`.
- The validate and publish paths of the stack and module commands; `rigger/cli/command/stack.go` (the
  `Region values:` line, the `vendor` subcommand).
- `rigger/design/rigger-design.md`: inventory 1(d), plus the new section on region values.
- Tests next to each.

**Interfaces:**
- Consumes: N2 (`WithRegion` on the servers).
- Produces:
  - `func (s *Stack) RegionValues(region string) (Values, hcl.Diagnostics)`: nil when there is no file;
  - the same for a module, internal to the engine;
  - `StackPlan.RegionFile string`;
  - the CLI `rigger stack vendor [dir]`, which calls `Engine.VendorStack` and prints each source it
    rewrote.

- [ ] **Step 1:** write the tests:
  - `TestStack_RegionValuesApplied`: engine `WithRegion("eu")`; the stack names no region; with
    `regions/eu.vars.hcl` setting `replicas = 3`, the plan's release values have 3.
  - `TestStack_RegionValuesPrecedence`: default 1, region file 3, run value 5 → 5; another variable set only
    by the region file keeps the file's value.
  - `TestStack_RegionFileMissing`: no file → the defaults, and `RegionFile == ""`.
  - `TestStack_RegionFileUndeclared`: the error names `regions/eu.vars.hcl` and the variable.
  - `TestStack_RegionsDirBadEntry`: `regions/notes.md` → a load error naming it. `regions/.keep` is ignored.
  - `TestStack_RegionExactName`: `regions/EU.vars.hcl` does not serve region `eu`.
  - `TestStack_RegionGlobal`: no engine region, no named region → `regions/global.vars.hcl`.
  - `TestModule_RegionValues`: the module's `regions/eu.vars.hcl` sets `size = "m"`; the release in `eu`
    gets `m`; the module block's `values = { size = "l" }` gives `l`; in `us`, the default.
  - `TestValidateStack_RegionFiles` and `TestValidateModule_RegionFiles`: each region file is validated, and
    an error names its file.
  - `TestStackCommand_Vendor`: a stack with one registry module source is rewritten to a local
    `vendor/<name>`, and the digest is stable on a second run.
- [ ] **Step 2:** run them: FAIL.
- [ ] **Step 3:** implement. The region file is merged under the run's values in the one place
  `stackVariables` takes them; the module file under `Install.Values` in `evaluate`.
- [ ] **Step 4:**
  - `go test ./rigger/...`;
  - `./norca/command/agent/ -run Rigger`;
  - `./norca/norca/ -run 'RiggerStack' -timeout 15m`, which includes an end-to-end check: servers of `eu`
    apply a stack whose `regions/eu.vars.hcl` sets a namespace quota;
  - golangci-lint.
- [ ] **Step 5:** commit `rigger: a stack and a module take the values of their region from regions/`.

## Task N4: norca — remove the authoritative mode

**Files:** the norca rows of "The authoritative mode", with their tests, the UI token switch (then UiProd and
the tracked `bindata_assetfs.go`; the UI tests run in the `norca-uitest:chromium` container),
`api/acl.go`, `api/backup.go`, the CLI token commands, `structs.generated.go`.

**Interfaces:**
- Consumes: N3.
- Produces:
  - no `AuthoritativeRegion` in the server and agent configs;
  - no `ACLToken.Global`, no `ACLAuthMethod.TokenLocality` value `global`, no `ObjectKind.Replicated`, no
    `Secret.Replicate`, no backup manifest `AuthoritativeRegion`.

- [ ] **Step 1:** write the tests:
  - `TestAgentConfig_AuthoritativeRegionRefused`: the message above, for both a foreign region and the own
    one.
  - `TestACL_WritesAreLocal`: a policy written in region `b` of a two-region test cluster is in `b` and not
    in `a`.
  - `TestACLToken_NoGlobal`: a token create request with `Global: true` is refused by the API (unknown
    field), or the field is gone from the API type.
  - `TestBackup_ManifestWithoutAuthority`: a full restore works in either region.
- [ ] **Step 2:** remove; regenerate the codec; rebuild the UI.
- [ ] **Step 3:**
  - `go build ./...`;
  - the full `./norca/norca/` suite in the container, about 20 min (the one long run this plan allows);
  - `./norca/command/... ./norca/api/... ./norca/acl/...` with and without the tag;
  - the UI tests of the ACL token pages;
  - the global checks.
- [ ] **Step 4:** commit `norca: every region is on its own: remove the authoritative mode`.

## Task N5: norca — mTLS and service discovery are region-local

Decided by the maintainer on 2026-12-14: "az mtls és a discovery failover nem működik régiók között, csak
régión belül". Without global tokens, a client cannot read another region's catalog. So workload mTLS and
service discovery stop at the region, and what only served other regions goes:
- the regional failover of discovery (the failover list of regions, `client/discovery/resolver.go`,
  `cache.go`, and the jobspec/structs fields that set it);
- mTLS upstreams and gateways in another region (`client/mtlsproxy`, `mtls_envoy_hook.go`
  `mtlsCatalogToken`, the envoy config of a remote region);
- the trust bundle federation of the mTLS roots (`mtls_ca.go` `federate`, `MTLS.Roots` of other regions, the
  `mtls.federation` setting and its config, `watchRoots` of the federation in `client/mtlsproxy/runner.go`).
  Each region trusts its own root only.
- the example `example/04-multi-region`: rewrite it as two independent regions, each with its own mTLS and
  discovery, or remove the cross-region parts.

Serf WAN and `-region` forwarding of API requests stay.

**Files:** found by the implementer. Start from the symbols above and `git grep -n -i -E
'failover|federat|other region|remote region|trust bundle'` in `norca/client`, `norca/norca`,
`norca/structs`, `norca/jobspec*`, `norca/api`, `norca/command`, `example/`. List them in the report before
cutting.

- [ ] **Step 1:** write `TestMTLS_RootsAreRegional`: a server of region `b` serves only its own root;
  `MTLS.Roots` does not list region `a`'s.
- [ ] **Step 2:** write `TestJobspec_FailoverRegionsRefused`, if the failover is set in the jobspec: a service
  that names failover regions fails to parse with a message that names the field and says discovery is
  region-local. Same for an mTLS upstream that names another region.
- [ ] **Step 3:** remove; regenerate the codec.
- [ ] **Step 4:**
  - `go build ./...`;
  - `./norca/client/... -run 'Discovery|MTLS|Envoy'`;
  - `./norca/norca/ -run 'MTLS|Catalog|Service' -timeout 25m`;
  - `./norca/jobspec2/...`, `./norca/api/...`;
  - the global checks.
- [ ] **Step 5:** commit `norca: workload mTLS and service discovery stay in their region`.

## Task N6: norca — every region is its own cluster (no Serf between regions)

Decided by the maintainer on 2026-12-14 ("Kivesszük, most"). Tokens are regional, so `-region`
forwarding works only with a token that exists in both regions, which in practice means a shared management
token. That is a bad pattern. The region list and the UI region switcher are the only other uses. So the
servers of a region no longer gossip with other regions:
- a server refuses a Serf member of another region (the merge delegate), so `server join` / `retry_join`
  to another region fails with a message naming both regions;
- an RPC or HTTP request for another region fails with: "region <b> is not served here: every region is its
  own cluster; send the request to an address of region <b>" (the HTTP status 400; no forwarding);
- `/v1/regions` lists the own region only; `server members` shows the own region;
- the Rigger engine refuses a stack that names another region with the same message, before any plan;
- a quota spec limit for another region is refused at apply (a region applies only its own limits), and
  `quota status`/`inspect` ask only the own region;
- the UI region switcher becomes links: agent config `ui { region_urls = { <region> = "<url>" } }`,
  shown in the switcher; with none, there is no switcher. The UI sends no `?region=` for another region.
- Rigger region file names accept every region name norca accepts (a `.` in a region name, for example).

The `-region` flag and `NORCA_REGION` stay: naming the own region is fine, another region gets the error
above. Clients join their region only (unchanged). `example/04-multi-region` becomes two independent
clusters: each with its own gossip key and CA, the CLI pointed at each region's address.

**Files:** found by the implementer. Start from `forwardRegion`, `s.peers`, `Regions()`, `serf.go`,
`merge.go`, `rpc.go`, the status/region endpoints, `command/server_members.go`, the quota endpoints and
commands, the Rigger engine region check, `ui/app` (region switcher, `system` service,
`event-stream-connection.js`, adapters), `command/agent/config.go`. List them in the report before cutting.

- [ ] **Step 1:** write the tests first:
  - `TestServer_RefusesMemberOfOtherRegion`;
  - `TestRPC_OtherRegionRefused` (the message above, and nothing is forwarded);
  - `TestRegions_OwnOnly`;
  - `TestRigger_StackOfOtherRegionRefused`;
  - `TestQuota_LimitOfOtherRegionRefused`;
  - `TestConfig_UIRegionURLs` (parse and merge), and a UI test of the switcher links.
- [ ] **Step 2:** remove and change; regenerate the codec; UiProd + the tracked bindata.
- [ ] **Step 3:** `go build ./...`, the touched packages, `./norca/norca/ -run 'Serf|Region|Forward|Status|Quota|Rigger'`,
  the UI tests in the container, the global checks.
- [ ] **Step 4:** commit `norca: every region is its own cluster`.

## Task D1: deployer — remove the federation

**Files:** inventory 2(a), 2(b) and 2(d); `go.mod`/`go.sum` (R6); the notices; `Makefile`; `ci.yml`;
`README.md`; `CHANGELOG.md` (remove the Unreleased federation entries; the federation never shipped).

**Interfaces:**
- Produces:
  - `plan.GitOpsBinding` without `Federation`;
  - Binding sources `repository` and `published` only (`binding.kind.hcl`, `binding.schema.json`);
  - `BindingStatus` without the federation fields.
  - Kept: the pending sync-request mechanism, `gitops destroy --object`, `regionMarker`, the `firewallSpec`
    refactor, `validateMode`, R7.

- [ ] **Step 1:** move `SecretTokenItem` back to `internal/operator`. Check whether `OlderCommit`/`OlderAllowed`
  serve Git bindings; if so, keep them.
- [ ] **Step 2:** delete 2(a), cut 2(b), edit the docs of 2(d), then `go mod tidy` and the notices.
- [ ] **Step 3:**
  - `go build ./...`, `go vet ./...`;
  - `go test ./...`. internal/operator and internal/tree may fail with x509 under Avast: run them in the
    container with `SSL_CERT_FILE`;
  - golangci-lint v2.15.0.
- [ ] **Step 4:** run the leftover check, then commit `deployer: remove the federation and norca-federation`.

## Task D2: deployer — `${region}` and optional values files

**Files:** `pkg/plan/gitops.go` (validation), `internal/gitops/stack.go` (`valuesOf`), the operator's
`spec.go`, `kind/binding.schema.json` (pattern), `doc/gitops.md`, `doc/gitops-operator.md`, `CHANGELOG.md`.

**Interfaces:**
- Consumes: D1.
- Produces: `func valuesFileNames(b *config.GitOpsBinding, region string) ([]valuesFile, error)`, with
  `valuesFile{Name string; Optional bool}`. The region is resolved once per run: the binding's `region`, else
  `serversRegion`.

- [ ] **Step 1:** write the tests:
  - `TestValuesOf_RegionPlaceholder`: `regions/${region}.vars.hcl` with region `eu` reads
    `regions/eu.vars.hcl`.
  - `TestValuesOf_OptionalMissing`: `regions/${region}.vars.hcl?` with no file → no error, the inline values
    only.
  - `TestValuesOf_RequiredMissing`: no `?` → the error "the values file regions/eu.vars.hcl is not in the
    stack directory".
  - `TestValidate_ValuesFilesUnknownPlaceholder`: `${zone}` → refused, naming the binding and the entry.
  - `TestSpec_ValuesFilesPlaceholder`: the operator Binding accepts the same forms.
- [ ] **Step 2:** implement. A token without `agent:read`, when the binding names no region and an entry uses
  `${region}`, fails the run with "set region on the binding".
- [ ] **Step 3:** run the tests, golangci-lint, then commit
  `gitops: values files may name the region and be optional`.

## Task D3: deployer — remove the authoritative mode

**Files:** the norca-deployer row of "The authoritative mode"; `doc/multi-region.md` rewritten. The new text
covers independent regions, one GitOps repo bound in every region, and `regions/<region>.vars.hcl` with an
example.

- [ ] **Step 1:** `TestPlan_AuthoritativeRegionRefused`: a plan with `authoritative_region` or
  `replication_token_file` fails with the refusal message. The generator writes neither.
- [ ] **Step 2:** remove; the engine golden files change; `go test ./...`; golangci-lint.
- [ ] **Step 3:** commit `deployer: every region is on its own: remove the authoritative mode`.

## Task R1: norca-registry — norca-gitops 0.3.0

**Files:** `modules/norca-gitops/` (`binding.kind.hcl` copied from the deployer after D1 and D2,
`gitops.acl.hcl`, `README.md`, `tests/norca-gitops.riggertest.hcl`, `metadata.hcl` 0.3.0), the root
`README.md`. The index and signature stay for the user (R8).

- [ ] **Step 1:** copy the kind, cut the `dynamic "federation"` rule and the federation text, set 0.3.0.
- [ ] **Step 2:** `rigger module test modules/norca-gitops` (with `E:/orchestrate/rigger.exe` built from N3)
  passes. Commit `norca-gitops: 0.3.0 without the federation source`.

## Task L1: norca-lab — remove the federation case, rewrite multiregion

**Files:** inventory section 5, `cases/multiregion/`.

- [ ] **Step 1:** delete and edit as listed. Keep `-set`/`parseSets` if another case uses them; else cut
  them.
- [ ] **Step 2:** rewrite `multiregion` (R12): two regions with no `authoritative_region`, joined over Serf
  WAN.
  - `norca job status -region b` from region `a` works.
  - A policy written in `a` is not in `b`.
  - One GitOps repo, bound in both regions, carries `regions/a.vars.hcl` and `regions/b.vars.hcl` with
    different quota limits, and each region shows its own limit.
- [ ] **Step 3:** `go test ./labctl/...`; `run-tests.ps1 -?` lists no federation case. Commit
  `lab: independent regions with region values, no federation`.

## Task C1: norca-doc — remove the federation pages, document the region values

**Files:** inventory section 4, plus:
- the Rigger stack and module pages (`content/docs/rigger/...`): a "Values per region" section with the
  precedence list of this plan and one example;
- `gitops/` and the synced deployer pages (`${region}`, `?`);
- `commands/rigger/stack.md`: `vendor` and the `Region values:` line.

- [ ] **Step 1:** run `scripts/sync-deployer-docs.py` against the D2 worktree, then edit by hand, following
  the formatting of the existing pages.
- [ ] **Step 2:** `hugo --gc --minify` builds without warnings, and the leftover check over `content/` is
  clean. Commit `docs: remove the federation, document the values of a region`.

## Order and final review

- Order: N1 → N2 → N3 → N4 → N5 (norca, one branch) → D1 → D2 → D3 → R1 → L1 → C1a → N6 → D4 → L2 → C1b.
- D4 (deployer): the plan block `federation` is refused ("federation is no longer supported: every region is
  its own cluster; remove the federation block"); `doc/multi-region.md` describes independent clusters.
- L2 (lab): `multiregion` runs two independent clusters; `-region r2` against r1 is refused with the N6
  message; the GitOps region values stay.
- C1b (docs): the N5 and N6 pages, plus the C1a review's I1 and minors. The design rewording (R9) is the
  controller's, at any time.
- After C1:
  - one whole-branch review per repo, run in parallel;
  - one fix wave;
  - the lab: the `multiregion`, `rigger` and `gate` cases run from the worktrees with binaries rebuilt from
    them.
- The mains are merged by the maintainer.
