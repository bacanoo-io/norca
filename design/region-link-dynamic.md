<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Region links 0.2.0: a shared link CA and link changes without interruption (design)

Status: approved by the maintainer on 2026-12-17 (approach C, the shared link CA, and the answers to
both builder checks; see Decisions). **Built 2026-12-17 and 18** (norca `1fd6ec913d`, `9e9e022a15`, `7d78129935`,
and `a3a4cb9dea` for the rotation of the link root), module `region-link` 0.2.0.
It builds on `region-link-gateway.md` (phase a, module `region-link` 0.1.0, merged and pushed
2026-12-17).

## Intent

0.1.0 works, but it asks too much of the operator, and it interrupts too much.

- **Certificates by hand.** Every region exports its CA roots (`norca mtls roots -pem`) into git, every
  peer reads them, and every CA rotation of every region repeats it. The maintainer: the user should not
  have to generate or move certificates; such tasks are automated wherever possible.
- **Every link change replaces allocations.** The link table is a part of the job, so a new peer, export
  or import cuts every connection of the group once per allocation, including links nobody touched.

0.2.0 fixes both in one release, so the module's interface changes once:
- one **link CA** shared by all regions, set up and renewed by the deployer, with a CLI fallback;
- the link table out of the job, applied in the running Envoys, the way the injected sidecars already
  take intention and instance changes and the way Consul applies `sidecar_service.proxy` changes in
  place (`scheduler/util.go`, `connectSidecarServiceUpdated`).

## Goals

- **No certificate work for the user.** With the deployer, linking a new region is: a plan, `apply`,
  and the lines of its links. No PEM files, no `ca_bundle`, nothing to do when a region's workload CA
  rotates.
- **No secret moves between regions.** The link CA's root key stays where the deployer keeps its other
  CA keys. A region sends a CSR and gets back a signed intermediate.
- **A region cannot speak for another.** Each region's link intermediate can only sign link identities
  of its own region (X.509 name constraints).
- **Link changes cut no established connection** that the change does not itself remove:

| # | Change | Where 0.1.0's replacement cuts |
|---|---|---|
| 1 | a peer added to an export | every inbound link |
| 2 | a peer removed from an export | every inbound link |
| 3 | a peer identity field changed (namespace, job, group) | every link of the group |
| 4 | a gateway address of an import changed | every outbound link |
| 5 | an export added | every inbound link |
| 6 | an export removed | every inbound link |
| 7 | an import added | every outbound link |
| 8 | an import removed | every outbound link |

Connections of other links stay. Connections of the changed link itself may close only where the change
makes them invalid (a removed export or peer, a changed peer identity). For case 4, that one import's
connections may close if Envoy cannot keep them across a cluster update (see Open points).

## Non-goals

These still replace allocations, and the README says so. More than one instance per group
(`inbound_count`, `outbound_count`) keeps the direction up while that happens:
- ports, `local_port_base`, metrics on or off;
- the Envoy image, driver, binary or resources;
- node drain and node failure;
- an upgrade of the module that changes the job (the upgrade from 0.1.0 to 0.2.0 replaces once).

Also out of scope:
- automatic rotation of the link CA's root in 0.2.0 (it gives it a 10-year lifetime and a warning;
  built later, see "Link root rotation" at the end);
- a built-in link object in the servers (phase b of `region-link-gateway.md`).

## Anti-goals

- Trusting another region's workload CA. The link CA signs link gateway certificates only; no mesh
  workload trusts it.
- A link CA intermediate that can sign for another region.
- Losing the local intentions on imports: "a local caller refused without an intention" stays.
- A new long-running component (an authorization service, a CA exchange daemon) next to Envoy.
- A control channel between regions. The deployer talks to each region's servers on its own, as it
  does today; the regions never talk to each other except through the links' workload traffic.
- A Norca core change only the module can use. Every core change below is a general feature.

## Approaches considered

**Link table (decided: C).**
- A. Module only: the link table moves into a Variable, Envoy loads listeners and clusters from files.
  Covers 1-4.
- B. A plus in-place sidecar upstreams. Covers 1-6.
- C. B plus imports in `app` mode: the outbound link Envoy terminates the local mesh mTLS itself, every
  import is an `app`-mode service on one port, routed by SNI. Covers 1-8. **Chosen.**
- Rejected: a shared proxy task for all sidecar services of a group (changes every mesh service); an
  `ext_authz` service for the intentions (a new component, a network call per connection,
  `go-control-plane` as a direct dependency); imports without intentions (an anti-goal).

**Peer trust (decided: shared link root).**
- Per-peer CA bundles in git (0.1.0): a file per region, updated at every CA rotation. Too much manual
  work.
- Automatic root exchange over the links: a control channel between regions and a component writing
  Variables. Rejected (anti-goals).
- **A shared link root, intermediates per region, automated by the deployer. Chosen.** One trust anchor
  for every gateway; a region's workload CA rotation does not touch the links; no per-peer CA anywhere.

## Facts checked before the design

- **ECDS from a file works for a network RBAC filter** on `envoyproxy/envoy:v1.40.1` (checked
  2026-12-17 in a container): `config_discovery` with `path_config_source` and `watched_directory`.
  Three reloads, no failure. A connection opened under "allow" kept working after the file switched to
  "deny"; a new connection was closed; switching back allowed new connections again. Envoy docs: the
  file must exist when the listener loads; a new filter configuration applies to new connections only.
- **The sidecar's upstream lookup accepts `app`-mode registrations** (`client/mtlsproxy/runner.go`,
  `upstreamModes`). A consumer's sidecar sends the SNI `ServiceName(service, namespace, region)` and
  verifies that DNS SAN on the server certificate (`envoy.go`, `upstreamTLS`, `upstreamTrustSecret`).
- **The workload certificate names every mTLS service of the group** as a DNS SAN
  (`norca/mtls_endpoint.go`, `mtlsDNSNames`, built from the allocation's job). The SPIFFE ID is per
  group.
- **`MTLSProxiesChanged`** (`norca/structs/mtls.go`) only looks at sidecar-mode services. Adding an
  `app`-mode service to a group that already uses mTLS is not a sidecar change. `mtlsEnvoyHook` has no
  `Update` method yet.
- **A workload identity reads `nomad/jobs/<job>`, `nomad/jobs/<job>/<group>` and
  `nomad/jobs/<job>/<group>/<task>`** (`acl/acl.go`).
- **A Variable holds at most 64 KiB** (`structs/variables.go`, `maxVariableSize`). Measured on the
  0.1.0 render: one inbound filter chain (export × peer) is about 1.1 KB, one import cluster about
  1.6 KB.
- **The deployer already generates and keeps key material per plan** (`AUTO_GENERATE` for the gossip
  key, the agents' TLS CA in `certs/`), and it talks to each region's API on `apply`.
- **Rigger writes a release's Variables before its job** (`structs.SortReleaseResources`).

## Design

### Core change K1: in-place sidecar upstreams (Norca)

- `MTLSProxiesChanged` returns "destructive" only for what the injected Envoy task cannot take while
  running: a sidecar service added or removed, its port label, mode, or any `ServiceMTLS` field other
  than `Upstreams`. A change of `Upstreams` alone is an in-place update.
- `mtlsEnvoyHook` gets an `Update` method. It passes the new upstream list of its service to the running
  `mtlsproxy.Runner`, which renders the listener and cluster files again (as it does for intentions and
  instances). The listener of a removed upstream goes away; listeners of other upstreams stay.
- mTLS upstreams set no task environment variables (`NORCA_UPSTREAM_*` comes from Consul upstreams only),
  so the application task is not restarted either.
- `serviceMTLSDiff` (the job plan diff) shows the upstream change as an in-place edit.

### Core change K2: a new certificate when the DNS names change (Norca)

- `mtlsHook.Update` compares the mTLS DNS names of the old and the new allocation's group. When they
  differ, it requests a new certificate at once instead of at the next renewal, and applies it with the
  services' change mode (the module's tasks use `noop`; Envoy re-reads through SDS).
- Without K2, consumers refuse a new import until the next renewal, because the certificate lacks the
  import's name.

### Core change K3: intentions as an Envoy RBAC file for `app`-mode services (Norca)

- A new optional field of the `mtls` block in mode `app`: `envoy_rbac = true`. Without it, nothing
  changes for existing `app`-mode services.
- For a task whose group has such services, the client writes `secrets/mtls/rbac.json`:
  - an ECDS file (`DiscoveryResponse` with one `TypedExtensionConfig`, the fixed resource name
    `norca-intentions`) holding one network RBAC filter (`action: ALLOW`);
  - per service, policies that AND the service's SNI (`requested_server_name`, the `ServiceName(...)`
    the consumers send) with the principals the intentions allow, computed with the evaluation the
    sidecars use (`mtlsproxy.RBACPolicies`, `rbac.go`); deny-wins and precedence stay as they are;
  - an SNI that no service matches finds no policy and is refused.
- The file is written before the task starts (the listener needs it at load time), and again when the
  intentions or the group's services change. The intention watch is the one the sidecar runner uses.

### Core change K4: the link CA (Norca)

**Trust model.**
- One **link root** for all regions, kept outside the clusters (by the deployer, or by the operator
  with the CLI). Lifetime 10 years.
- One **link intermediate** per region, stored in the region's state like the workload CA (key encrypted
  the same way). Lifetime 2 years. It carries a name constraint: it may only sign URI SANs under the
  region's link trust domain.
- **Link trust domain** of a region: `<lowered region>.link`, for example `us-east.link`. The lowered
  name must be one DNS label of letters, digits and `-`: Envoy (BoringSSL) refuses a `_` in a name
  under a name constraint (spike 2026-12-17). A region whose name contains a dot cannot have a link CA (`request` refuses it, the module's region check
  too): Go treats a URI name constraint `west.link` as "this host or any subdomain", so region `west`
  could otherwise sign for region `eu.west`. Without dots, no region's domain is under another's.
- A **link certificate** is issued to a task whose group has a service with `mtls { mode = "app",
  link = true }`. Its SPIFFE ID is the group's identity under the link trust domain:
  `spiffe://<region>.link/ns/<ns>/job/<job>/group/<group>`. Its lifetime and renewal follow the
  workload leaf (`leaf_cert_ttl`, renewed by the mtls hook). The chain served is leaf + intermediate.
- Peers verify a link certificate against the link root only, then match the exact SPIFFE ID of the
  expected peer group. The name constraint is what stops a compromised region from issuing another
  region's identity.

**Files of the task** (next to the workload files in `secrets/mtls`): `link-cert.pem` (leaf and
intermediate), `link-key.pem`, `link-bundle.pem` (the link root, or roots during a later root
rotation). Written by the mtls hook with the services' change mode.

**API and CLI** (names are proposals):
- `norca mtls link-ca request`: the servers generate the intermediate's key pair (the key never leaves
  the region) and return a CSR for `<region>.link`. A pending request replaces an earlier one.
- `norca mtls link-ca sign -root-cert root.pem -root-key root.key -region <r> csr.pem`: an offline
  command, no cluster needed. It signs the intermediate with the name constraint of `<r>`, taken from
  the flag, not from the CSR.
- `norca mtls link-ca install intermediate.pem root.pem`: the servers check that the intermediate
  matches the pending key, chains to the root and carries the region's constraint, then store it.
- `norca mtls link-ca status`: the installed intermediate, its expiry, the root's fingerprint.
- `norca mtls link-ca create-root -out <dir>`: an offline command for clusters without the deployer;
  it writes the root's certificate and key.
- Every change of the link CA state emits an event (as the `MTLSRoot` topic does for the workload CA).
- A metric of the intermediate's remaining lifetime, and a server warning when less than a third is
  left.

**Renewal.** A new intermediate chains to the same root, so the peers notice nothing: new leaves come
from the new intermediate, old leaves stay valid until they expire.

**Who may get a link certificate.** Any job may set `link = true`; peers admit only the exact SPIFFE
IDs they are configured with, so a link certificate of another job is useless to them. *My call; see
the calls list.*

### Deployer change D1: the link CA, automated

```yaml
# cluster.yaml of every region (the same block)
security:
  region_links:
    ca: AUTO_GENERATE        # or the paths of an existing root's certificate and key
    ca_dir: ../link-ca       # shared by the plans of every region
```

The link CA step runs on `apply`, after the servers are up and the ACLs bootstrapped, and on every
pass of `gitops daemon` (the same idempotent step; the daemon runs outside the cluster and already reads
the plan's state and master key). `gitops run` runs it too.

1. **The root.** If `ca_dir` holds no root and the region has no intermediate, `apply` creates the root
   (10 years, ECDSA P-256). The root key is written **encrypted with the deployer's master key** when
   one exists, as the generated values are (`.norca-deployer/generated`), so `ca_dir` can be committed
   to the plan repository and used from any machine or CI runner that has the master key. Without a
   master key the key is written in the clear with the permissions of the deployer's other keys, and
   the docs say that sharing `ca_dir` between machines then needs a master key. `gitops daemon` never
   creates a root.
2. **Never a silent new root.** If the region already has an intermediate and `ca_dir` is missing, or
   holds a root whose fingerprint differs from the one `link-ca status` reports, the step stops with an
   error that says which root the region uses and where it looked (as the cluster-CA check in
   `internal/engine/pki.go` does). Moving a region to another root is a root rotation (see "Link root rotation" at the end).
3. **The intermediate.** If the region has none, or one with less than a third of its lifetime left:
   request a CSR, sign it with the region of the plan (not of the CSR), install it. Otherwise nothing.

`ca_dir` outside the region's directory is what lets the plans of all regions share one root while each
keeps its own `certs/`. The deployer's docs (`multi-region.md`, `security.md`, `configuration.md`,
`gitops.md`) say where the root key lives, that it is the one secret to keep safe, and how the daemon
renews.

### Module `region-link` 0.2.0

**What the user writes.** No `ca_bundle`, no CA files. `peers` becomes optional: it only overrides a
peer's identity (namespace, job, groups) when the peer's release is not the default one. The peer
regions follow from `exports` and `imports`.

```hcl
# regions/eu.vars.hcl
link_imports = [
  { peer = "us", service = "db", addresses = ["gw1.us.example.net:8443"] },
]
```

A rule refuses the old `ca_bundle` key with a message that says links now trust the link CA.

**Job versus Variable.** What stays in the job is fixed by the module's settings, not by the link
table: the groups, the ports, the services that exist whatever the links are, the Envoy bootstrap (node,
admin, the certificates through SDS, `dynamic_resources` pointing at file-based LDS and CDS with a
`watched_directory`), and a fixed set of templates. The link table goes into one Variable per direction,
rendered by Rigger at install time: `nomad/jobs/<job>/inbound` and `nomad/jobs/<job>/outbound`, each
with a `listeners` and a `clusters` item. The templates read them with `nomadVar` and
`change_mode = "noop"`. A link change rewrites the Variables, the templates write new files, and Envoy
updates its listeners and clusters in place. 0.1.0's peer CA Variable and per-peer files go away.

**Certificates in the link Envoy.**
- Towards peers (inbound listener, outbound clusters): the link certificate, verified against
  `link-bundle.pem`, each chain or cluster matching the peer's exact link SPIFFE ID.
- Towards the local mesh (outbound import listener): the workload certificate, client certificates
  verified against the own region's workload bundle.

**Inbound.** One listener on the link port, one filter chain per export × peer, keyed by SNI and peer.
Adding a peer adds chains and modifies none; Envoy drains only removed or modified chains. The mesh
sidecar service keeps one upstream per export; with K1, adding or removing an export is an in-place
update.

**Stable export ports.** An export's local port must not move when another export is added or
removed, or K1 would replace that export's listener. Each export gets an optional `local_port`. The
default stays `local_port_base + 1 + index`, and the README says: add exports at the end; before
removing one that is not the last, pin `local_port` on the ones after it.

**Outbound.** The import sidecar services and their injected Envoy tasks go away.
- The outbound group publishes one new port, `imports`. The link Envoy listens on it with mesh mTLS.
- Each import is an `app`-mode service with `envoy_rbac = true` on the port `imports`, named as before
  (`<peer>-<service>` or `local_name`). Adding one changes the job, but as an in-place update (no sidecar
  changes, the group already uses mTLS); K2 puts its name into the certificate.
- The listener has one filter chain per import, matched by the SNI the consumers send. Its first network
  filter is the RBAC of K3 (`config_discovery`, `norca-intentions`, the file in
  `${NORCA_SECRETS_DIR}/mtls`), then `tcp_proxy` to the import's peer cluster.
- Consumers are unchanged: an upstream `service = "us-db"` in their own sidecar, and an intention
  `<caller> -> us-db` in the own region.

**Requirements on the client.** The client advertises K1-K4 as a node attribute (for example
`attr.norca.mtls.link`); the module constrains on it.

**Size limit.** A rule refuses a direction whose Variable content would exceed 64 KiB, with a message
that says so: roughly 50 export × peer chains inbound or 20 imports outbound (an import, with its
RBAC chain and its peer cluster, measured about 3 KB in the 0.2.0 render).

**Upgrade from 0.1.0.** Links between a 0.1.0 and a 0.2.0 region do not work (different trust). The
README says: install the link CA in every linked region (the deployer's `apply`), then upgrade the
module in all of them. The upgrade replaces the allocations once.

## Decisions of the maintainer (2026-12-17)

- **Approach C** for the link table, and the **shared link root** for peer trust, in one 0.2.0 release.
- **The user generates no certificates; such tasks are automated wherever possible.** The deployer
  automates the link CA; the CLI is the fallback for clusters without the deployer.
- **An intention change applies to new connections only.** With K3 the RBAC comes through ECDS, and
  Envoy applies a new filter configuration to new connections only. A revoked caller's established
  connection through an import stays open until it closes by itself; new connections are refused at
  once. (0.1.0's inline sidecar RBAC drained the import's whole chain, cutting every caller.) The docs
  (native mTLS intentions, `app` mode, the module README) state it: to cut a live connection, restart
  the caller's allocation.
- **The link root can be applied from several machines or CI runners**: its key is encrypted with the
  deployer's master key in `ca_dir`, and the deployer never creates a second root for a region that
  already has an intermediate.
- **Renewal runs unattended in `gitops daemon`** as well as on `apply`.
- **A job held at a gate, or rejected, after the Variables were written is accepted and documented.**
  An added export or import takes traffic only once its job version runs. A removal takes the removed
  link down at once, and after a rejection the Variables are not rolled back: the removed link stays
  down until the next install. Other links are never affected. The README says so.

## Constraints

- Envoy 1.40.1, as in 0.1.0. File-based xDS only; no xDS server.
- Every core change has its own tests, does not change behaviour for jobs that don't use it, and emits
  an event for every state change it adds (K4).
- Keys: the link root key never enters a cluster; an intermediate key never leaves its region.
- DCO, the usual repo rules; the maintainer signs the module.

## Open points the builder settles (with a spike or the lab)

- **Name constraints on SPIFFE URIs.** Verify that Go's `crypto/x509` (signing, and the servers' install
  check) and Envoy 1.40.1 (BoringSSL, verifying) enforce a URI name constraint on
  `spiffe://<region>.link/...`, including region names with `_`. If Envoy does not enforce it, each
  chain must also check the trust domain part of the SAN (it does through the exact SPIFFE ID match),
  and the docs must state what the constraint protects.
- **Cluster updates and live TCP connections (case 4).** Verify whether Envoy keeps established
  `tcp_proxy` connections when a cluster's addresses change through CDS. If not, only that import's
  connections close; the README says so.
- **Filter-chain-only listener update.** Verify in the lab that adding and removing chains keeps the
  connections of other chains (no listener-level field may change with the link table).
- The link table in the Variables holds per-task paths (`NORCA_TASK_DIR`, `NORCA_SECRETS_DIR`, which
  differ by driver); the templates substitute them, as 0.1.0's templates do.
- Whether `rbac.json` goes to the secrets directory or the task directory, and what the file holds
  before the first intention fetch (the sidecar runner's start behaviour is the model).
- The deployer's apply step order and its idempotence checks.

## Tests

- Core: unit tests for K1 (scheduler: upstream-only change is in place, other `ServiceMTLS` changes are
  destructive; runner: new upstream list renders), K2 (names change → new certificate; unchanged →
  none), K3 (golden RBAC files: allow, deny, precedence, unknown SNI; rewritten on an intention change),
  K4 (request, sign with constraint, install checks: wrong key, wrong root, wrong region constraint;
  issuance; events; expiry warning). Envoy integration tests (skipped without an `envoy` binary): K3 like
  `TestEnvoy_SidecarToSidecar`; K4 two link certificates of different regions under one root, a
  certificate outside its constraint refused.
- Deployer: `AUTO_GENERATE` creates the root once, encrypted with the master key when one exists;
  apply installs, skips a valid intermediate, renews one past two thirds; a missing or different root
  for a region with an intermediate stops with the error; the daemon renews and never creates a root.
- Module: `rigger module test` for the new layout, the `ca_bundle` rule, the size rule, stable ports.
- Lab, case `region-link` extended, with the regions built by the deployer with `region_links`
  (no CA file anywhere). A long-lived stream through an import and one through an export must survive,
  without a reconnect:
  - adding a peer to an export, and removing another peer;
  - adding an export, and removing another export;
  - adding an import, and removing another import;
  - changing an import's gateway addresses (the probe on another import);
  - a workload CA rotation of one region (`norca mtls ca rotate`, one step): the links stay;
  - a link intermediate renewal (forced): the links stay;
  - an intention removed for the probe's own caller: its established stream continues, a new
    connection of that caller is refused.

## Calls made in this design (the maintainer may correct them)

- Regions whose lowered name is not one DNS label of letters, digits and `-` (a `.` or a `_`) cannot use links (name constraint semantics; ruling after the spike).
- Link trust domain `<region>.link`; root 10 years, intermediate 2 years, renewed past two thirds.
- The intermediate's key is generated by the region's servers (CSR flow); the signer takes the region
  from its own input, not from the CSR.
- Any job may get a link certificate with `link = true`; protection is the peers' exact identity match.
- `peers` becomes optional (identity overrides only); `ca_bundle` is refused by a rule.
- `envoy_rbac = true` and `link = true` as opt-in fields of `mtls` in mode `app`; one node attribute for
  the module's constraint.
- Optional `local_port` per export, with the index default and a README rule, for stable ports.
- Per-direction Variables (`nomad/jobs/<job>/<group>`) under the 64 KiB limit.
- The outbound group publishes one new port `imports`; the import sidecars go away.
- 0.1.0 and 0.2.0 regions don't link with each other; the upgrade is done in all linked regions.

## Link root rotation (2026-12-18)

Built on the branch `feat/link-root-rotation` (norca, norca-deployer, norca-doc, norca-lab). It follows
the two-step rotation of the workload CA (`ca_activation_delay`, default 30 days): the next root enters
the link bundles of every region and signs nothing; after the delay it signs the new intermediates; the
old root stays in the bundles until nothing it signed can be valid. No link is interrupted, because
each region trusts both roots for the whole time any of them signs.

**Decisions of the maintainer (2026-12-18).**
- Q1 Trigger: automatic. `apply` and `gitops daemon` (also a `gitops run` that is not plan-only)
  prepare the next root on their own when the root has less than `region_links.rotate_root_percent_left`
  of its lifetime left: default a third, the rule of the workload CA (rotation at two thirds of the
  lifetime). The operator commits `ca_dir`; the docs say so, and a run that changed it warns.
- Q2 Activation: time only, `region_links.activation_delay` (default `720h`). The docs say every region
  must be applied, or run its daemon, within the delay. No confirmation per region.
- Q3 End of the old root: after the switch it stays in the bundles for the longest life of a link leaf
  plus `region_links.previous_root_grace` (default `1h`); then the run removes it from `ca_dir` and the
  servers drop it from the bundle. `leaf_cert_ttl` has no upper bound, so link leaves got one:
  `linkca.MaxLeafLifetime` = 24h (the servers sign a link leaf for `min(leaf_cert_ttl, 24h)`).
- Q4 Compromise: a one-step rotation exists and is never automatic: `norca mtls link-ca install
  -replace-root` on the servers, `norca-deployer pki rotate-link-root --immediately` in the deployer.
  It drops the old roots from the bundles at once; cross-region links fail until every region moved.
- Q5 Names: `norca mtls link-ca trust` and `region_links.activation_delay` stay.

**Servers (K4 extended).**
- `MTLSLinkCA` gains `NextRootPEM`/`NextRootFingerprint` (trusted, signs nothing here yet) and
  `PreviousRootPEM`/`PreviousRootFingerprint` (the root before the last switch). The servers keep no
  end time for the previous root: whoever runs the rotation removes it.
- The link bundle (`link-bundle.pem`, the sign reply and `MTLS.Roots.LinkBundlePEM`) holds root, next
  root and previous root, in that order. The client follows bundle changes through the `MTLS.Roots`
  watch (item 2b), so a region trusts the next root within seconds of `trust`.
- `MTLS.LinkCATrust` (`PUT /v1/mtls/link-ca/trust`, `norca mtls link-ca trust [next-root.pem]`,
  `-remove-next`, `-remove-previous`): exactly one change per call. A next root must be one
  self-signed CA, valid now (`linkca.CheckRoot`), neither the root nor the previous root; a second one
  replaces the first. The region must have a root. Operator write, audited (which change, no PEM).
- `install` takes an intermediate of the root, or of the next root: the latter switches the region (the
  next root becomes the root, the root the previous root, the next root is cleared). Any other root is
  a `409` naming both roots and the way forward. `ReplaceRoot` (`install -replace-root`) takes any root
  and clears next and previous.
- Events: `MTLSLinkCATrustUpdated` when the next or the previous root changes; an install (switch or
  replace) stays `MTLSLinkCAInstalled`. `status` names the next and the previous root's fingerprints.
- `linkca.CheckIntermediate` stays one root per check: the server checks against the root the install
  names.

**Deployer (D1 extended).** Only an `AUTO_GENERATE` root is rotated; with `ca: "<cert>,<key>"` the
deployer switches a region whose servers trust the plan's root as next, and otherwise warns as before.
- `ca_dir` holds `link-root.pem`/`.key` and, during a rotation, `link-root-next.pem`/`.key` (key
  encrypted with the master key) and `link-rotation.json`: `next_fingerprint`, `prepared_at`,
  `activate_at` (preparation + `activation_delay`), `previous_fingerprint`, `switched_at`,
  `drop_previous_at` (switch + 24h + grace) and `replaced` (roots a one-step rotation replaced).
- Each non-plan-only run of a region, in order: in `ca_dir`, switch once `activate_at` passed (the old
  key is deleted), let the previous root go once `drop_previous_at` passed, prepare a next root when
  due and no previous root is pending; on the servers, a region on the old root (`previous_fingerprint`)
  trusts the new root if needed and switches, a region on a `replaced` root installs with
  `ReplaceRoot`, a next root of `ca_dir` the servers lack is trusted (also over a different one), and a
  previous root `ca_dir` no longer has is removed. A plan-only run reports the due steps only.
- `norca-deployer pki rotate-link-root` prepares the next root now; `--immediately` replaces the root
  at once and lists the old root, next and previous root as `replaced`.
- `drop_previous_at` counts from the switch of the `ca_dir` copy that a run uses. With several copies
  (one per machine), each daemon may prepare a next root of its own: the docs say to commit one before
  the activation; the other regions then trust that one over their own.

**Without the deployer.** `create-root` for the next root, `trust` in every region, then
`request`/`sign -root-cert <next root>`/`install` in every region, then `trust -remove-previous` a day
after the last switch. The docs give the order and say that skipping `trust` in a region cuts that
region's links with the regions that switched until it trusts the new root.
