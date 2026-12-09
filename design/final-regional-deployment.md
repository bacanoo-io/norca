<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Final-regional deployment: regions that share configuration over the bus

**Status:** design, written 2026-12-09. Nothing is built. It is the one plan for several regions: it
merges the earlier multi-region documents (the self-governed regions, the global state of the
authoritative region, the note on cross-region communication, the withdrawn chained rollout), which were
removed on 2026-12-09; what of them is still valid is written here. One external application,
`norca-federation`, distributes configuration and gives advice. The authoritative mode that Norca has
today is removed once this mode is built (phase F6). Jobs became single-region in
[single-region-jobs-approval-gate.md](single-region-jobs-approval-gate.md).

## 1. Intent

Norca runs several regions as independent clusters. Each region has its own Raft, schedules its own jobs
and keeps working when the others are gone. What an operator needs across regions is:

- **the same platform configuration everywhere**: ACL policies, roles, auth methods, binding rules,
  namespaces, node pools, quota specs, network policies, service intentions, admission policies, object
  kinds, tenants; changed once and in force in every region within seconds;
- **advice**: how much each region has and uses, and in which region a job fits.

Git-based distribution (a puller per region, polling every 60 s by default, a merge for every change) was
found too slow. The regional bus (the NATS server embedded in the servers, with JetStream) is the
transport instead: a change is published once and every region sees it at once.

Jobs stay single-region ([single-region-jobs-approval-gate.md](single-region-jobs-approval-gate.md), built
2026-12-05). An application that runs in several regions is several jobs, written and submitted per region
by its owner.

**Every region is its own authority.** Until phase F6, `authoritative_region` is left unset (each
server's own region, as today without the setting), so no write is forwarded to another region and no
replication loop runs; the deployer refuses a plan that sets both a `federation` block and an
`authoritative_region` other than the region itself. Phase F6 removes the setting and everything that
only worked with an authority in another region (section 8).

## 2. Boundaries

Every part of this design keeps these five rules. A change that breaks one is out of scope, whatever it
adds.

1. **A configuration bundle carries data, never workload.** Allowed resource kinds are listed in section
   4.1. A job, a volume, a hook, an operator module that runs a job, a stack of an application, a
   secret value and a Variable are refused by the servers of the region that applies the bundle, not only
   by the tool that publishes it. The federation agents and the operators are installed in each region as
   today.
2. **No order between regions.** Every region applies a new bundle version when it sees it. Nothing
   holds a version back for one region until another has applied it, and nothing lists regions in a
   sequence or in waves. A region may choose for itself to only plan a bundle (section 5.3); that choice is
   regional and does not depend on any other region.
3. **The result of an apply stays in its region.** Whether a region applied version N is shown by that
   region (binding status, events, `norca-federation status -region r`). No component collects the apply
   results of several regions, and no decision is taken from them.
4. **Advice only.** `norca-federation place` ranks regions for a job and `norca-federation propose`
   writes a proposed bundle change. Neither submits a job, publishes a bundle or reads the state of jobs,
   deployments or allocations.
5. **Job state does not cross regions.** Only three things travel between the buses of the regions: the
   configuration bundles, the capacity summaries (section 6.1) and the registry change notices
   (section 7.3). The events of the topics `Job`, `Deployment`, `Allocation` and `Evaluation`, and the
   telemetry, stay in their region. This is enforced by the topology (section 3.2), not only documented.

## 3. Transport: a leaf node mesh of the account `FEDERATION`

### 3.1 Shape

```text
   region eu (origin)                       region us                          region ap
  +----------------------------+           +----------------------------+     +--------------------+
  | account NORCA              |           | account NORCA              |     | account NORCA      |
  |  events, telemetry, KV     |           |  events, telemetry, KV     |     |  (regional only)   |
  |  (never linked)            |           |  (never linked)            |     |                    |
  |----------------------------|   leaf    |----------------------------|     |--------------------|
  | account FEDERATION         |<--------->| account FEDERATION         |<--->| account FEDERATION |
  |  JetStream domain "eu"     |           |  JetStream domain "us"     |     |  domain "ap"       |
  |  FED_CONFIG (source)       |           |  FED_CONFIG (mirror)       |     |  (mirrors)         |
  |  FED_CAPACITY_eu (source)  |           |  FED_CAPACITY_us (source)  |     |                    |
  +----------------------------+           +----------------------------+     +--------------------+
        ^ publish (norca-federation)             | watch (norca-gitops, binding of kind federation)
```

- **Leaf node links, not gateways.** Gateways join clusters into a supercluster with one JetStream meta
  group, and they carry every account; that is the opposite of what is wanted. Leaf node links keep each
  region's JetStream separate (one domain per region, named after the region) and are bound to one
  account on both ends.
- **The mesh:** the leader of each region keeps one leaf remote to every other region whose Serf WAN
  member it sees, bound to the local account `FEDERATION` and to the remote's account `FEDERATION`. The
  bus already has a leaf listener (`ports.bus_leafnode`, 4652) and the leaf plumbing of the reader
  accounts. The link authenticates with the certificate of a server of the federation
  (`server.<region>.norca`, the CA shared by the federation, section 7.2); no ACL token is involved.
- **The planned gateways** (phase 5 of [embedded-nats-system-bus.md](embedded-nats-system-bus.md),
  `ports.bus_gateway` 4651) are not built; this mesh replaces them.
- **JetStream domains:** a stream of another region is reached through its domain's API prefix
  (`$JS.<region>.API`), which is how a mirror names its source.
- **A single-server region** runs a standalone JetStream; the account `FEDERATION` and its domain work the
  same there. When it becomes clustered, the move of its store (bus design, section 2) must carry the
  streams of `FEDERATION` over, not rebuild them (F1).

### 3.2 Enforcing boundary 5

- **By topology:** only the account `FEDERATION` is linked. The account `NORCA` (events, telemetry,
  Consul KV, Rigger logs, pack pushes) has no leaf remote to another region, so none of its subjects can
  reach another region whatever a token is granted. Stream and bucket names of `NORCA` that are not per
  region (`consul-kv`, `NORCA_PACK_PUSHES`) therefore never collide.
- **By content:** the account `FEDERATION` holds only the streams of section 3.3 with fixed subjects
  (`norca.federation.config.>`, `norca.federation.capacity.<region>`, `norca.federation.registry.<region>`);
  a publish outside them is refused.
- **By test:** section 10, F1.

### 3.3 Streams and buckets of the account `FEDERATION`

| Name | What | In the origin region | In the other regions |
| --- | --- | --- | --- |
| object store `fed-bundles` (stream `OBJ_fed-bundles`) | the bundle archives, one object per version (`v<version>`), chunked by JetStream | source, written by `publish` | mirror |
| KV bucket `fed-config` (stream `KV_fed-config`) | key `current`: the pointer `{epoch, version, digest}`; key `history.<version>`: signer, message, time | source | mirror |
| stream `FED_CAPACITY_<region>` | `norca.federation.capacity.<region>`, one message per subject kept | one per region, written by that region's leader | mirrored into every other region |
| stream `FED_REGISTRY_<region>` | `norca.federation.registry.<region>` | as capacity | mirrored |

A mirror is read-only: a region writes only its own capacity and registry streams, and only the origin
writes the bundle store and the config bucket. The object store keeps the bus `max_payload` (1 MiB)
unchanged: JetStream splits an object into chunks. A bundle is published as the object first and the
pointer second, so a mirror that has a pointer has its object (both are mirrored in order of their own
streams; a reader that finds a pointer without its object waits for it, at most one minute, then reports
it).

### 3.4 The origin region

The region that holds the sources of `fed-bundles` and `fed-config` is the **origin**, named in the
federation configuration (`federation { origin = "eu" }`, the same in every region, set by the deployer).

- **The servers reconcile the streams from the configuration:** the leader of each region makes its
  `fed-bundles` and `fed-config` a source when the region is the origin, and a mirror of the origin's
  domain otherwise. A changed `origin` deletes and recreates a mirror (NATS can't re-point one) and turns
  the new origin's mirrors into sources (NATS promotes a mirror by removing its mirror configuration).
- **The origin is lost:** no new bundle can be published. Every region keeps applying and healing the
  last version it has. Nothing moves by itself.
- **Moving the origin** is asked for, in two steps:
  1. `norca-federation origin move -to us` against the bus of `us`: it checks that `us` has the highest
     version among the mirrors it can reach, raises the epoch in the pointer and prints the deployer
     change;
  2. the operator changes `federation { origin }` in every region's plan and applies it; each region's
     leader reconciles its streams as above. The old origin, when it is back, becomes a mirror and
     discards its source; its pointer, with the lower epoch, is never applied by a binding.
- **The origin's store is lost** (a disk, or a region restored from a backup): the bundle store and the
  config bucket are items of the region's backup (`norca/backup`), restored with it. Without a backup the
  way out is `origin move` to a region whose mirror has the history.

## 4. The configuration bundle

### 4.1 Content

A bundle is a self-contained Rigger stack directory: every module it uses is vendored into it when it is
published, so a region fetches nothing from a registry, OCI or Git when it applies it, and the signed tree
digest covers everything that is applied.

Values that differ between regions are files of the bundle: `regions/<region>.vars.hcl` (a quota limit, a
node group bound). The servers of a region give the stack the variables of their own region's file and
the defaults otherwise. A bundle without a file for a region applies its defaults there.

Its resources must be of these kinds (Rigger resource kinds of `structs/release.go`):

| Allowed | Refused |
| --- | --- |
| `namespace`, `node-pool`, `quota`, `acl-policy`, `acl-role`, `acl-auth-method`, `acl-binding-rule`, `admin-network-policy`, `network-policy`, `service-intention`, `admission-policy`, `object-kind`, `scheduler-config`, `object` of a kind on the allow list of the federation configuration (default `Tenant`, `CertificateIssuer`, `NodeGroup`) | `job`, `volume`, hooks, `variable`, `kv-entry`, `external-service`, `autopilot-config`, `object` of any other kind |

**Where it is checked:** by the servers. A stack run of a binding of kind `federation` carries the flag
`federation = true`; with it, the servers' Rigger render refuses a resource or a hook of a refused kind
before the plan and again at the apply render, and the run fails with the resource named. `publish` runs
the same render locally (for each region file) and refuses early; that check is a convenience, the
servers' is the authority.

Adding a kind to the allow list is a decision of the operator of the federation. An `object` kind is
allowed only when its operator writes data (namespaces, quotas, policies, node group bounds), never jobs
that come from the object's content.

### 4.2 Format and signature

- The bundle is packed and digested like a Rigger module (the tree digest of `rigger/sign`, at
  `E:/orchestrate/norca/rigger/sign` in the repository), and signed with a Cosign-format ECDSA P-256 key
  (`sign.Sign`). Several signatures are allowed. The digest covers the region files.
- Published as the object `v<version>` of `fed-bundles` with the headers `Fed-Version`, `Fed-Epoch`,
  `Fed-Digest` and the signatures, then the key `current` of `fed-config` = `{epoch, version, digest}`.
- The pointer is written with the KV revision check (update only from the revision `publish` read), so two
  publishers can't both write version N; the loser re-reads and stops with a message.
- Size: at most 8 MiB (checked on publish).

### 4.3 Who may do what in `FEDERATION`

A connection lands in one account. It reaches `FEDERATION` when it asks for it (the user name
`federation` in its CONNECT) and its ACL token has a rule of a new policy block:

```hcl
federation {
  policy = "read"      # read: status, history, place, the watch of a binding
                       # publish: also publish and origin move
}
```

- The bus authenticator puts such a connection into the account `FEDERATION` with a grant built by the
  servers, as for the reader accounts: direct get on the streams and buckets of section 3.3, consumers
  created by the servers on request (an RPC `Federation.Watch` returns a consumer name the caller then
  pulls), and for `publish` the put on `fed-bundles` and the update of `fed-config`. No raw JetStream API.
- A management token gets the `publish` grant there and nothing more; the stream configuration of
  `FEDERATION` is done only by the servers (section 3.4).
- The `bus` block keeps meaning the account `NORCA` only.

### 4.4 The commands

```text
norca-federation publish <dir> -key <cosign key> [-message <text>]
norca-federation status [-region <r>]      # the pointer; with -region, that region's binding status
norca-federation history                   # versions with digest, signer, message
norca-federation origin move -to <region>
```

`status -region r` reads the binding status from region `r` with a token of that region, when asked; it
shows one region at a time and keeps nothing (boundary 3). Where the directory of `publish` comes from (a
Git checkout, a CI pipeline, an editor) is the operator's choice; Git is not on the path from the publish
to the regions.

## 5. Applying in a region

### 5.1 The binding of kind `federation`

The `norca-gitops` operator gets a third source kind beside a Git repository and a published stack:

```hcl
binding "federation" {
  federation {
    trusted_keys = ["sha256:..."]          # or PEM, as admission policies take them
  }
  policy {
    mode  = "apply"                         # or "plan"
    prune = true
    drift = "heal"
  }
}
```

- **Watch, not poll:** the leader of the operator holds a consumer on the key `current` of its region's
  mirror of `fed-config`. A new pointer starts a run at once; a timer of 5 minutes re-reads the pointer in
  case a message was missed. In the code this is a third case beside `sourceHead` and the Git head in
  `PollOnce`, and beside `runSource` in the runner.
- **A run:** read the object `v<version>` from the local mirror, verify the digest and a signature by a
  trusted key, then send the stack to the servers' Rigger release API as a published stack is sent today
  (`StackRun`), with `federation = true`. The revision of the binding is `v<version>-<digest prefix>`.
- **The region of the stack:** a stack has a region today (unset means `global`, and the servers refuse a
  stack of another region). A stack run with `federation = true` has no region in its files; the servers
  take their own region as the stack's region, and the release digest includes that region as it does
  today. This is a Norca server change of F3.
- **Refusals:** a bad signature, a lower epoch or version than the last applied, or a refused kind: the
  binding goes to `Failed` with the reason, applies nothing and keeps the last good version.
- **HA:** as the operator is today: several instances, a lease Variable with check-and-set
  (`controller-lease/norca-gitops`), `Leading()` as the fence before every side effect; the new leader
  re-runs a run that was `Applying`.
- **Ownership:** the releases of one stack named `federation` in the namespace `norca-system`.
  `otherReleaseOwner` keeps a resource owned by another release out of it; a resource a region wrote by
  hand under the same name is reported as owned elsewhere instead of taken.

### 5.2 Status and events

The binding status is the operator's status Variable, as for every binding, with the events of a binding
run in its region. Nothing about the result is published to the account `FEDERATION` (boundary 3).

### 5.3 A region that only plans

`policy.mode = "plan"` makes the binding plan each new version and stop at `Planned`. An operator of that
region applies it with `norca-gitops sync -object federation`. It does not wait for, or start, any other
region.

## 6. Advice

### 6.1 Capacity summaries

The leader of each region writes, every minute and on a change of more than 5 %, one message on
`norca.federation.capacity.<region>`:

- per node pool: nodes ready, CPU, memory and disk allocatable and allocated, drivers present;
- per quota spec: the limits and the use;
- the labels and weight of the region from its `federation` configuration block.

It is computed from the region's own state store (the data of `/v1/node/pools`, `/v1/nodes`,
`/v1/quota-usages`); it holds sums, no job, deployment or allocation. The other regions mirror it.

### 6.2 `norca-federation place`

```text
norca-federation place <job file or stack dir> [-not-region <r>] [-label <k=v>]
```

- Reads the capacity summaries from the bus of any region (the mirrors make every region answer for all),
  with a `read` token.
- Renders the job (HCL2 with variables, as `job run` would) and ranks the regions where it fits: the
  resources it asks for against the free capacity of the node pools it names, its drivers, the quota of
  its namespace; filtered by labels, ordered by weight.
- Prints the ranked list and the reason a region was left out. It submits nothing.

### 6.3 `norca-federation propose`

Compares the summaries with the targets of the federation configuration (each of N regions keeps room
for 1/(N-1) of the largest other one) and writes a changed bundle directory (the region files: quota
limits, `NodeGroup` bounds) next to the current one, with a summary of what changed and why. A person
reviews it and runs `publish`.

## 7. What else changes

### 7.1 A region is lost

Nothing is promoted or moved: the other regions have their own data and keep changing it.

**Workloads.** Nothing starts the workloads of a lost region elsewhere by itself: a region can't tell a
region that is down from a link that is cut, and a workload started on that guess may run twice. Volumes,
Variables and secrets are regional, so an application with state moves only when it replicates its own
data. The patterns, for the documentation:

| Pattern | How | Needs |
| --- | --- | --- |
| Standing presence (recommended) | the application is a job in each region it serves, always running; the region that is left scales on its own load | spare capacity or node scaling in each region (`propose`, 6.3) |
| Cold standby | the job is registered in the second region behind the approval gate; an operator opens it (`norca deployment run <id>`) | nothing new |
| A new region for the job | the owner asks `place` (6.2) and applies the stack there | F4 |

**Traffic between services (F8).** An upstream in another region is reached through that region's
gateway today (`client/mtlsproxy/runner.go`). New: an upstream may name several regions **in a written
order**; the sidecar uses the first whose gateway accepts connections and goes on to the next when it does
not. The sidecar connects to the gateway of the target region itself; no third region passes traffic on,
and the order is the one written, not a measured one.

**Traffic from outside (F7).** Each region keeps **its own record** of a shared name, and the health check
of the DNS provider takes a region out of the answers. The `DNSRecord` operator (`norca-dns`,
norca-platform) writes whole record sets today and assumes that one cluster writes a zone. New: a record
of one region in a weighted or multi-value set of the provider (a set identifier that is the region), with
the provider's health check on the region's address, through the records contract of `norca-provider`.
The switch takes the TTL and the check interval, a minute or two. Norca itself moves no traffic.

### 7.2 The deployer

A federation is **one plan per region**, kept in one directory so that the plans share the CA and the
gossip key (`doc/multi-region.md` of norca-deployer). With a `federation` block:

- `verify_server_hostname` is true unless the plan says false, which warns; without it the servers do not
  check the region in a peer's certificate. Norca itself warns when it is federated with the check off.
- A plan that would generate a CA while it joins other regions is an error that names `ca_cert_path` and
  the shared directory (today each plan silently gets its own CA and TLS between the regions fails).
- `federation.trust_domain` is required (section 7.5); the deployer checks its own plan, and the plans of
  one directory against each other in `validate`.
- `federation.cidrs` opens only Serf WAN, RPC and the leaf port of the bus to the other regions;
  `cluster_cidrs` stays as it is.
- The block also holds the origin, the labels and weight of the region and the allowed object kinds.
- Until F6, an `authoritative_region` of another region together with a `federation` block is refused;
  F6 removes the federation's authority and replication token from the deployer.
- Installs `norca-gitops` with the binding `federation` in every region (module of norca-registry).
- Applies no bundle and holds no bundle key.
- A worked two-region example in `examples/`.

### 7.3 Registry syncs across regions

[embedded-nats-system-bus.md](embedded-nats-system-bus.md) section 4.2 now has the leader of a region
publish a notice on `norca.federation.registry.<region>` (registry name and revision) when a registry
changes; the other regions sync from that notice instead of reading `CustomObject` events of other
regions.

### 7.4 What the regions give up

An ACL token is valid in one region (the same auth methods and policies everywhere, so a person logs in to
each region the same way); a secret is written in each region. A region changed by hand drifts from the
bundle and is healed or reported by its binding. A `Tenant` exists in every region through the bundle, and
its operator writes its namespaces, quotas and network policy in each region.

### 7.5 Workload mTLS between regions

Each region keeps its own workload CA, and the servers already copy the public roots of the other regions
into their trust bundle over region forwarding (`mtls_ca.go`, `federate`). The trust domain defaults to the
name of the authoritative region today, so it is the same in every region of an authoritative federation
and differs per region without one. In this mode the deployer sets one `mtls.trust_domain` for every region
(`federation.trust_domain`, section 7.2), and F6 derives the default from the region itself. A private CA
key never travels (boundary 1).

### 7.6 What still crosses regions besides the bus

Serf WAN (port 4648) and RPC forwarding (4647) stay: the CLI and the API reach another region with
`-region`, and the mTLS roots are federated over it. RPC forwarding carries a request of a person or a
root, never a replication of state. The network between regions is a full-mesh VPN (WireGuard, Headscale,
Nebula) or public addresses with TLS; a hub region is not supported by Norca (Serf wants every server to
see every other), and NATed private networks without a VPN do not work.

## 8. Removing the authoritative mode (F6)

Decided on 2026-12-09: what this mode does not use is removed from the code, the deployer, the
documentation and the lab. There is no released version, so nothing is migrated. F6 starts when F1 to F5
are built and the lab case of F3 passes; until then the authoritative mode keeps the existing case
`multiregion` working.

**Removed:**

| Where | What |
| --- | --- |
| Norca server | the setting `server.authoritative_region` (`command/agent`, `norca/config.go`); the forwarding of writes to the authority in the ACL, namespace, node pool and quota endpoints (writes are local); the eight replication loops and their list and get forwarding (`leader.go`, `leader_quota.go`); the authority checks of `object_endpoint.go`, `node_endpoint.go` and `core_sched.go` (the garbage collection runs in each region for its own data); the replica side of the secrets (`secrets_replication.go`, the `replicate` field of a secret and its check in `secrets_kv.go`); the field `authoritative_region` of the backup manifest and the branch of a full restore in a region that is not the authority (`backup/`, `backup_full_restore.go`, `api/backup.go`); the default mTLS trust domain from the authority (`mtls_ca.go`: from the own region) |
| ACL tokens | the `Global` field of a token, the `-global` flag of the CLI, the switch in the UI and the token type in the API docs: every token is regional |
| norca-deployer | the authority and the replication token of a federation (`pkg/plan`, `internal/engine/postcluster.go`, `runner.go`), their validation and tests, the examples |
| norca-doc | the replication and the authority in `configuration/server.md`, `configuration/acl.md`, `configuration/mtls.md`, `concepts/acl.md`, `features/secrets/secrets.md`, `api/backups.md`, the deployer's `multi-region.md`, `configuration.md` and `_index.md`, and the two design pages that mention it; the federation mode described in their place (F5) |
| norca-lab | the case `multiregion` set up as a federation of this mode (the authority removed from its three plans) |

**Kept:** Serf WAN, RPC forwarding by region (`-region`, `forwardRegion`), the federation of the mTLS
roots, and the per-region behaviour the authority branch had (expired tokens collected, the leader's
periodic work).

**Tests:** the tests of the removed code go with it; a test that the agent refuses
`server.authoritative_region` with a message that names this mode; the full test suites of the three
repositories and the lab cases `multiregion` and `gate`.

## 9. Approaches considered

| Approach | Why not chosen |
| --- | --- |
| Git per region, a puller in each region | Too slow: a poll of 60 s by default, a merge per change, a fetch and render per region. |
| Git with webhooks into the operator | Faster (about 10 s), but Git stays on the path and every region needs an inbound webhook route. |
| `norca-federation` applies the bundle into every region with a write token of each | One application holds a write token of every region and one operation changes several regions. |
| The authoritative region's built-in replication | Fast and built, but the authority is a region whose loss stops every global write; removed in F6. |
| Bus gateways between regions | A supercluster shares one JetStream meta group and carries every account, so the account `NORCA` would cross regions; found by the builder check of 2026-12-09. |
| Agents replicating over HTTPS, no bus link | The mirroring would be written by hand; JetStream mirrors over leaf links are proven. |
| **Leaf mesh of the account `FEDERATION`, mirrored object store and bucket, the `norca-gitops` binding of kind `federation`** | **Chosen** (2026-12-09; leaf instead of gateways after the builder check). |

## 10. Phases, tests and lab

| Phase | Content | Tests and lab |
| --- | --- | --- |
| F1 | The account `FEDERATION` with JetStream domains; the leaf mesh from the Serf WAN members with server certificates; the reconcile of sources and mirrors from `federation { origin }`; the store move of a single-server region keeps `FEDERATION`; the backup item; `operator bus status` shows the mesh. | Two and three in-process regions: a mirror follows its source; the account `NORCA` of one region receives nothing published in another (a subscription with a management token to `norca.<other>.>` gets nothing); a publish to an unlisted `FEDERATION` subject is refused; an origin change recreates the mirrors. Lab: case `multiregion` gains a mesh check. |
| F2 | The `federation` ACL block and the account grant; `Federation.Watch`; `norca-federation publish / status / history / origin move`; packing with vendored modules, region files, digest, signature, size; the local kind check; the revision-checked pointer. | Unit tests of packing, digest over region files, signature, the kind refusal (a stack with a job, a hook, a module rendering a job), the version race, the ACL grants. |
| F3 | Servers: a stack run with `federation = true` (own region as the stack's region, the kind check at both renders, the region file's variables). `norca-gitops`: the source kind `federation` (watch, fetch, verify, apply, refusals, epoch, plan mode). | Server tests of the flag, the region and the refusal at plan and apply. Operator tests over a fake bus; failover during a run; a bad signature; a lower epoch. Lab: three regions, one publish applied in all within 10 s; the origin stopped, the others heal a hand change from their last version; `origin move`. |
| F4 | Capacity summaries by each leader; `norca-federation place` and `propose`. | Unit tests over recorded summaries (fit, labels, weights, headroom); a test walks the summary type and finds no job, deployment or allocation field. |
| F5 | Registry notices (7.3); the deployer's `federation` block and checks; norca-doc (the mode, the bundle, the boundaries in operator words, troubleshooting). | Lab: a registry change in one region synced in another; the deployer refuses an authority with a federation; docs build. |

| F6 | Removing the authoritative mode (section 8). | As listed in section 8. |
| F7 | A record of a region in a shared DNS name, with the provider's health check (7.1). | The record contract with a fake provider; one provider in the lab. |
| F8 | Regions of an upstream in a written order in the sidecar (7.1). | A sidecar with two regions, the gateway of the first stopped. |

F1 comes first. F2 and F3 together make the feature; F4 and F5 follow and are independent of each other.
F6 comes after F3 has passed in the lab. F7 and F8 do not depend on the others.

## 11. Out of scope

- Jobs, volumes, hooks, application stacks and secrets in a bundle (boundary 1).
- An order, waves or a hold between regions (boundary 2).
- A view or a decision over the apply results or the job state of several regions (boundaries 3 and 5).
- Workloads of a lost region started elsewhere by the system.
- A token or a secret valid in every region.

## Decisions

Decided by the maintainer on 2026-12-09:

- One plan, named final-regional deployment; jobs stay single-region.
- `norca-federation` distributes configuration and gives advice only; it may build on any existing
  component.
- The transport is the regional bus, which mirrors the bundles into every region (variant 1).
- Boundaries 1 to 5 of section 2.
- What this mode does not use is removed from the code, the deployer, the documentation and the lab
  (F6, section 8); the earlier multi-region plans are removed, their valid parts are in this document.

Calls made while writing (open to correction):

- Leaf node links instead of gateways (section 3.1), after the builder check found that gateways share one
  JetStream and carry every account.
- Every region is its own authority; the deployer refuses an authority together with a federation.
- Bundles are self-contained, with region files for values that differ; `NodeGroup` on the default allow
  list.
- The kind check is done by the servers, with a flag on the stack run.
- Bundles in a JetStream object store, the pointer in a KV bucket; the bus `max_payload` unchanged.
- A new ACL block `federation { policy }`; no raw JetStream API for tokens.
- The origin store is an item of the region's backup; `origin move` in two steps.
- One `mtls.trust_domain` for every region, set by the deployer (7.5).
- F6 after the F3 lab case passes; the traffic steps F7 and F8 kept from the self-governed plan.

Open, for the maintainer:

1. **Where `norca-federation` lives:** a binary of the deployer repository beside `norca-gitops`
   (recommended: it shares the plan types and the operator), a command of norca-platform, or a
   repository of its own.
2. **The allow list of object kinds** in a bundle: `Tenant`, `CertificateIssuer` and `NodeGroup` by
   default (recommended), or none until asked for?
