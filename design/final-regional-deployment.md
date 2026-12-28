<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Final-regional deployment: regions that share configuration over the bus

> **Status (2026-12-28): withdrawn on 2026-12-13. Nothing of this document is in use, it is kept as history only.**
>
> | Part | What became of it |
> | :--- | :--- |
> | F1 to F3: the account `FEDERATION` and its links, the configuration packages, `norca-federation` | Built from 2026-12-10 on, removed on 2026-12-13 (`ed134e4229`, `f582099084`) |
> | F4: advice (`place`, `propose`) | Given up, never on main |
> | F6: the end of the authoritative mode | Done on 2026-12-14 without this design (`e89cad61d2`) |
>
> Since 2026-12-15 every region is its own cluster, and the servers of two regions have no connection at all
> (`2d4a604a12`, [raft-topology-and-cross-region.md](raft-topology-and-cross-region.md)). The regions get
> their configuration from git: one repository configures them all, and the values of a region are in
> `regions/<region>.vars.hcl`. Rigger vendoring (`rigger stack vendor`), which was made for this design,
> stayed. What was removed is listed in [federation-removal-inventory.md](federation-removal-inventory.md).
> The plans of the phases that this document links to were removed.

**Status before that:** design, written 2026-12-09, reworked 2026-12-10 after a design review (3 critical, 17 important
findings, all taken in). Nothing is built. It is the one plan for several regions: it merges the earlier
multi-region documents (the self-governed regions, the global state of the authoritative region, the note
on cross-region communication, the withdrawn chained rollout), which were removed on 2026-12-09; what of
them is still valid is written here. One external application, `norca-federation`, distributes
configuration and gives advice. The authoritative mode that Norca has today is removed once this mode is
built (phase F6). Jobs became single-region in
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

Jobs stay single-region. An application that runs in several regions is several jobs, written and
submitted per region by its owner.

**Every region is its own authority.** Until phase F6, `authoritative_region` is empty or the plan's own
region, so no write is forwarded to another region and no replication loop runs. Phase F6 removes the
setting and everything that only worked with an authority in another region (section 8).

## 2. Boundaries

Every part of this design keeps these five rules. A change that breaks one is out of scope, whatever it
adds.

1. **A configuration package carries data, never workload.** Allowed resource kinds are listed in section
   4.1. A job, a volume, a hook, an operator module that runs a job, a stack of an application, a secret
   value, a generated value and a Variable are refused by the servers of the region that applies the
   package, not only by the tool that publishes it. A change whose effect is to stop workloads (deleting
   a node pool, a `NodeGroup`, a `CertificateIssuer`) is never applied by itself: it waits for a person in
   the region (section 5.4).
2. **No order between regions.** Every region applies a new version when it sees it. Nothing holds a
   version back for one region until another has applied it, and nothing lists regions in a sequence or
   in waves. A region may choose for itself to only plan (section 5.3); that choice is regional.
3. **The result of an apply stays in its region.** Whether a region applied version N is shown by that
   region (binding status, events, `norca-federation status -region r`). No component collects the apply
   results of several regions, and no decision is taken from them.
4. **Advice only.** `norca-federation place` ranks regions for a job and can write the job's variant
   for one region (6.2); `norca-federation propose` writes a proposed change. Neither submits a job, publishes a package or reads the state of jobs,
   deployments or allocations.
5. **Job state does not cross regions.** Only three things travel between the buses of the regions: the
   configuration packages, the capacity summaries (section 6.1) and the registry change notices
   (section 7.3). The events, the telemetry and the KV of the account `NORCA` stay in their region. This is
   enforced by the topology and the link permissions (section 3.2), not only documented. The checks of
   a namespace or node pool delete that read the jobs of other regions become local (F3, section 5.4).

## 3. Transport: a leaf node tree of the account `FEDERATION`

### 3.1 Shape

```text
                          region eu (origin, the hub)
                         +-------------------------------+
                         | account NORCA (regional only) |
                         |-------------------------------|
                         | account FEDERATION            |
                         |  fed-packages   (source)      |
                         |  fed-config     (source)      |
                         |  FED_CAPACITY_eu (source)     |
                         |  FED_CAPACITY_us, _ap (mirror)|
                         +-------------------------------+
                            ^ leaf (us dials)     ^ leaf (ap dials)
             +-----------------------+   +-----------------------+
             | region us (spoke)     |   | region ap (spoke)     |
             | FEDERATION:           |   | FEDERATION:           |
             |  fed-* (mirrors of eu)|   |  fed-* (mirrors of eu)|
             |  FED_CAPACITY_us src  |   |  FED_CAPACITY_ap src  |
             |  _eu, _ap (mirrors)   |   |  _eu, _us (mirrors)   |
             +-----------------------+   +-----------------------+
```

- **A tree, with the origin as the hub.** Leaf node links allow only acyclic topologies: a loop of links
  in one account is closed by the loop detection of NATS. Every other region dials the origin; the
  origin dials nobody. A mirror of one spoke's stream in another spoke goes through the hub (the
  JetStream API of a domain is reachable over several hops). Moving the origin re-roots the tree
  (section 3.4).
- **Leaf links, not gateways.** Gateways join clusters into a supercluster with one JetStream meta group,
  and they carry every account. Leaf links keep each region's JetStream separate and are bound to one
  account on both ends. The gateways planned in [embedded-nats-system-bus.md](embedded-nats-system-bus.md)
  are not built.
- **Every server of a spoke** has a remote to the origin, not only the Raft leader: a mirror whose stream
  leader sits on any server of the region reaches the origin through that server's own link. Which region
  is the origin comes from the configuration (3.5); the addresses of the origin's servers come from their
  Serf WAN members, which carry the leaf port in a new tag `bus_leaf` (one remote with every URL of the
  origin, so a server added to the origin needs no plan change). A static `origin_servers` list in the
  configuration overrides Serf. The remote changes when the origin or its server set changes; that change
  is a bus reload, which costs one reconnect of the server's clients and readers (bus design, section 2).
- **Certificates both ways:** the accepting side takes a leaf only with a verified chain naming
  `server.<r>.norca`, `r` a region of the configured list other than its own; the dialing side checks
  that the hub's certificate names `server.<origin>.norca`, as the routes check their peers.
- **JetStream domains:** the domain is a server option, one per region, named `fed-<region>`. The name
  `norca-<region>` is taken: the CDC leaf readers use it as an emulated domain, and a real domain of the
  same name would make NATS rewrite their requests before their service imports see them. F1a has a CDC
  leaf reader test with the domain set.
- **Requirements:** a federation needs `tls { rpc = true }` (no certificate exists without it); the leaf
  listener (`ports.bus_leafnode`, 4652) is turned on by the `federation` block.

### 3.2 Enforcing boundary 5

- **By topology:** only the account `FEDERATION` is linked. The account `NORCA` has no remote to another
  region, so none of its subjects can reach another region whatever a token is granted.
- **By link permissions:** NATS by itself keeps only `$JS.API.>`, `$KV.>` and `$OBJ.>` from crossing a
  link between domains; the object store's `$O.>` subjects and plain subjects would cross. The federation
  leaf grant therefore has explicit allow lists, the same in both directions (a spoke mirrors the other
  regions' streams and is the source of its own capacity and registry streams; NATS reverses the leaf's
  permissions inside the hub), for the named `FEDERATION` streams only:
  - `$JS.<domain>.API.CONSUMER.CREATE.<stream>` (a mirror without a filter asks this exact subject) and
    `$JS.<domain>.API.CONSUMER.CREATE.<stream>.>`;
  - `$JS.<domain>.API.CONSUMER.DELETE.<stream>.>` (a mirror deletes its consumer on promotion or delete);
  - the replies `$JSC.R.>`, the deliveries `$JS.M.>` and the flow control `$JS.FC.>`;
  - `$JS.<domain>.API.STREAM.INFO.FED_CAPACITY_<r>` and `.FED_REGISTRY_<r>` (exact, read-only), so a
    mirroring leader can read the generation of another region's source (3.4);
  - the replies of those reads: the servers' federation connection uses the inbox prefix
    `_NORCA_FED_INBOX.<own region>`, and `_NORCA_FED_INBOX.>` is allowed on the link both ways. The
    regional inbox `_NORCA_INBOX` never crosses a link.

  The mirror plumbing is allowed towards the domain of every region of the configured list, not only the
  current origin, so an origin change does not change the grant.

  `$O.>`, `$KV.>` and `norca.federation.>` are denied on the link. No stream of another domain can be
  created, updated or deleted over it. Spoke-to-spoke mirroring crosses two links, the hub's both ways.
- **By the servers' API:** no token connects to the account `FEDERATION`; every read and write of it goes
  through a server endpoint (section 4.3).
- **By test:** F1b ("a chunk published in `us` does not reach `eu`"; "a delete of an `eu` stream from
  `us` is refused"; "a subscription in `NORCA` of `us` gets nothing published in `eu`"; "a mirror of
  `FED_CAPACITY_ap` in `us` starts and follows through the hub").
- **The old origin waits for the new one** (ruling of 2026-12-10, F1 review). Every region writes the
  epoch recorded on its `KV_fed-config` into the metadata of its own `FED_CAPACITY_<r>` while that
  `KV_fed-config` is a source, and removes it once it is a mirror. An old origin discards its `OBJ_fed-packages` and
  `KV_fed-config` sources only once the new origin's `FED_CAPACITY_<new>` reports an epoch above the
  old origin's own pointer. Until then it keeps them and logs an error, so a mistyped origin or a
  move to a region without a mirror never destroys the only copy. A new origin that holds no mirror
  at all still creates empty sources at epoch 1; `origin check` (later phase) warns before such a
  move. Since F2a the
  capacity metadata also carries the version of the new origin's current pointer
  (`norca.federation.version`), and the old origin waits until that version is at least its own as
  well. Until then it logs one error naming both versions: publish on the new origin until it reaches
  the old origin's version.
- **The gate as built** (F3 and the review of 2026-12-13; where an earlier sentence of this document
  disagrees, this list holds). A region reports in the metadata of its own `FED_CAPACITY_<r>`:

  | Key | Reported by | Value |
  | --- | --- | --- |
  | `norca.federation.lineage` | every region | the id of the federation's config (key `lineage` of `fed-config`), made once when a config is created fresh; a promoted copy keeps it |
  | `norca.federation.epoch` | a region whose `KV_fed-config` is a source | the higher of the epoch recorded on the stream and the epoch of its pair |
  | `norca.federation.version` | the same, and only while its own `OBJ_fed-packages` is a source that holds the object of that version whole | the version of its pointer; without a valid pointer the highest version that has a history key and a whole object |
  | `norca.federation.version_epoch` | with the version | the epoch in the name of that version's object, i.e. the epoch it was published in |
  | `norca.federation.copy_epoch`, `norca.federation.copy_version`, `norca.federation.copy_of` | a region whose config is a mirror that does not follow the origin it names | the pair of its copy and the domain the copy follows |

  - **Who waits.** An old origin keeps its sources, and a spoke keeps its mirrors of the old origin,
    until the new origin reports: the same lineage; an epoch above the region's own pair (its
    pointer, or without a valid pointer its highest history pair); a version at least its own; and
    a `version_epoch` that is not below the epoch its own version was published in. A missing or
    unreadable key keeps the gate closed. Versions never restart (4.3), so a number is comparable
    across epochs; the `version_epoch` check is a second guard.
  - **Why the object counts.** The pointer and the packages are two streams with their own lag. A
    new origin that has the pointer but not yet its object reports no version, so nobody discards
    the only copy of that object. An old origin removes its own version from its metadata before it
    discards.
  - **Another lineage never opens the gate.** A region that was moved or mistyped to an origin with
    a config made fresh keeps its copy and logs the remedy. A copy with no pointer and no history
    is replaced as before.
  - **A region ahead of the new origin** waits until the new origin's version reaches its own:
    publish on the new origin (the log names both versions). The versions the new origin never
    received are not applied anywhere new, and are kept where they are.
  - **The origin raises its epoch** above a same-lineage epoch at or above its own that a listed
    region reports: a source's `epoch`, or the `copy_epoch` of a spoke whose copy follows another
    domain than the origin's own (a copy that follows the origin itself, or one without `copy_of`,
    counts nothing, so an origin never raises above its own config). A promotion takes that epoch
    in one step. Only the configured origin raises, and strictly above what is reported, so there
    is no back and forth. This covers moving the origin back, two regions promoted from the same
    base, and an interim origin that was lost after a spoke mirrored it.
  - **A config made fresh is not raised.** It carries a mark until the region stops being the
    origin; a fresh origin never raises above the epochs of another lineage.
- **Known limits, hardened in phase F1d** (recorded 2026-12-10; the F1 review reproduced them).
  - **Writes through a reply subject.** NATS checks the subject of a message that comes over a leaf
    link, never its reply subject. A region can send an allowed request, for example
    `…STREAM.INFO.FED_CAPACITY_eu`, with a reply subject such as `$KV.fed-config.current`,
    `$O.fed-packages.M.<name>` or `norca.federation.capacity.<r>`. The JetStream API of the receiving
    domain then answers into its own `FEDERATION` account, and the source stream stores the answer
    there, past the denies of the link.
    - The stored data is a JetStream API answer, not data the region chose freely.
    - Packages are signed (4.2), so a forged answer can't be applied as configuration.
    - What it damages is the pointer and the capacity and registry data: a denial of service that
      the mirrors carry to every region until the next publish.
    - Only a region with a valid `server.<r>.norca` certificate can do this.
  - **Consumers in another region.** The allowed `CONSUMER.CREATE` and `CONSUMER.DELETE` let a region
    create consumers on another region's `FEDERATION` streams, with any configuration (a push
    consumer delivers inside that region), and delete another region's mirror consumers. A push
    consumer on a mirror of the region's own capacity stream can deliver bytes the region chose to a
    subject such as `$KV.fed-config.history.<e>.<v>`, so a history entry with any epoch in its name
    can appear. Until F2a verifies the signer of each history entry, such a key can raise the
    promotion epoch, or block the promotion at the largest epoch.
  - **Deliveries and replies through the hub.** `$JS.M.>`, `$JSC.R.>` and `_NORCA_FED_INBOX.>` are
    allowed both ways, so a region can subscribe to, and publish into, the deliveries and replies
    that pass through the hub for other regions. Forged `STREAM.INFO` answers with alternating
    generations can make a capacity or registry mirror recreate itself on every pass (churn and a
    re-sync, never forged data). During an origin change, a forged answer that carries an epoch can
    also open the old origin's gate early, so its sources are discarded before the new origin has
    promoted.
  - **Until F1d:**
    - every reader of the pointer (F2a, F3) and of the capacity and registry messages (F4, F5) accepts
      only what decodes and validates (`FederationPointer.Validate`, the summary's own check), and
      otherwise ignores the message and keeps its last valid value;
    - a test of F1 pins the reply-subject behaviour, so the hardening can show it is gone.
  - **F1d (durable sourcing, decided 2026-12-10 after a spike):**
    - **The link account.** The leaf links bind, at both ends, a separate link account `FEDLINK` that
      holds no stream and has no JetStream. `FEDERATION` exports to it, as services, only the
      JetStream API subjects the mirrors need: stream info and the reset of the region's own durable.
      NATS answers a service import on an `_R_` subject of the importing account, never on a subject
      the caller chose, so a reply subject can no longer cause a write.
    - **Durable sourcing.** A source region keeps one durable push consumer per mirroring region,
      `FEDM_<src>_<dst>`, delivering to `_NORCA_FEDD.<src>.<dst>.<stream>` with flow control. A mirror
      names that durable (`StreamSource.Consumer`, nats-server 2.14 or later) and may only reset its
      own. A new or recreated mirror first resets its durable to sequence 1.
    - **Durable lifecycle.** The source creates the durables from its region list, and deletes one
      only when that region leaves the list. A Serf change, an outage or an error never deletes one.
    - **What no link carries:** a consumer create, delete or list. The deliveries and flow-control
      answers are per region pair, and the grant lists them literally. The grant and the imports
      come from one rendering, because a subject missing from the grant closes the whole link.
    - **This replaces** the earlier direction ("`CONSUMER.CREATE` exported as a service,
      `External.DeliverPrefix`"). NATS cannot filter a request by its payload, so that direction
      would still let a region create a consumer with any configuration.
    - **Known limits after F1d:**
      - **R1: service answers are readable.** Any spoke can read the `_R_` answers that pass the hub
        (stream and consumer info that it could request itself). It cannot forge one, because the
        random token is visible only after the real answer has passed. Accepted 2026-12-10.
      - **R3: the hub is a trusted transit.** The hub region carries the spoke-to-spoke traffic and
        could read or forge it. The tree makes this unavoidable. Packages are signed (4.2); capacity
        and registry messages are not, and stay unsigned (decided 2026-12-10): the origin already is
        the source of the configuration, and capacity is only advice.

### 3.3 Streams and buckets of the account `FEDERATION`

| Name | What | In the origin | Elsewhere |
| --- | --- | --- | --- |
| object store `fed-packages` (stream `OBJ_fed-packages`) | the archives, one object per version, named `<epoch>.<version>-<digest>` | source, written by `Federation.Publish` | mirror |
| KV bucket `fed-config` (stream `KV_fed-config`) | key `current`: the pointer `{epoch, version, digest, object}`; key `history.<epoch>.<version>`: signer, message, time; key `lineage`: the id of this federation's config, made when the config is created fresh | source | mirror |
| stream `FED_CAPACITY_<region>` | `norca.federation.capacity.<region>`, one message per subject kept | source in its region | mirrored into every other region |
| stream `FED_REGISTRY_<region>` | `norca.federation.registry.<region>` | as capacity | mirrored |

- **The account** is declared in `accountConfig` beside `NORCA` (an account made at runtime is dropped by
  every reload), with its own JetStream limits; the storage plan of the bus gets
  `bus.federation_max_bytes` (default 1 GiB) and `Config.Validate` checks it.
- **Retention:** NATS has no limit of "the last N objects" (the chunks of an object have their own
  subjects), and deletes are not carried to a mirror. So the leader of every region runs a pruning loop
  over its own copy (source or mirror): it keeps the 10 newest objects and history keys by pointer order
  (ties broken by name), always keeps the object the pointer `current` names, and keeps and logs a name it
  can't parse (F1a). From F3 the servers record the last applied pair when a `federation = true` operation succeeds,
  and the loop never prunes that object (the heal of drift needs it). The capacity and registry streams
  keep one message per subject.
  - **The pin is regional.** It protects the applied object in the region's own copy only; the origin
    prunes by its own pin and the 10 newest, and does not know the pins of the regions (boundary 3).
    A mirror that is made again (after an origin move, or for a region that returns without its
    store) holds what its source holds. A region more than 10 versions behind can so lose the object
    its drift heal needs, until it applies a newer version.
  - **A heal that would drop a kept object waits.** The loss heal rebuilds a damaged packages mirror
    whole (a mirror cannot fetch single subjects again). While the mirror holds a kept object (the
    pin or the current one) that the source no longer holds, and the object of `current` is whole,
    the rebuild is refused and logged with the remedy (publish a new version). When the damage is in
    the object of `current`, the rebuild goes ahead, the log names the objects it drops, and the
    next apply moves the pin.
- **The pointer type** `{epoch, version, digest, object}` and its order are defined in F1a; every later
  phase uses it.
- **The streams are created by the servers**, by the leader of each region, from the federation
  configuration (section 3.4); no client creates or changes them.
- **A mirror lags:** a pointer may arrive before its object (they are two streams). The binding treats a
  missing object as transient: it waits, shows the mirror lag in its status, and does not count the wait
  as a failure.

### 3.4 The origin region

The region that holds the sources of `fed-packages` and `fed-config` is the **origin**, named in the
federation configuration (`federation { origin = "eu" }`, the same in every region's plan, set by the
deployer), with the list of the federation's regions.

- **The servers reconcile the streams from the configuration:** the leader of the origin keeps the sources;
  the leader of every other region keeps mirrors of the origin's domain. Mirrors of another region's
  capacity and registry streams are made for every region of the configured list, and removed only when
  the list drops a region (not on a Serf flap).
- **The origin is lost:** no new version can be published. Every region keeps applying and healing the
  last version it has. The exchange between the spokes passes through the hub, so it stops too: after
  5 minutes `place` shows every other region as stale, and registry notices stop. Nothing moves by
  itself.
- **Moving the origin**, in this order:
  1. `norca-federation origin check -to us` prints the pointer of every mirror it can reach (with a token
     of each region it asks; tokens are regional) and warns when `us` is not the most advanced one;
  2. the operator changes `federation { origin }` in every region's plan and applies it; the leader of
     `us` promotes its mirrors (removes their mirror configuration and adds the subjects of a source:
     `$KV.fed-config.>`, `$O.fed-packages.C.>`, `$O.fed-packages.M.>`), every other spoke re-dials `us` and
     recreates its mirrors (NATS can't re-point a mirror) once `us` passes the gate of 3.2: its
     lineage, a higher epoch, at least the spoke's version;
  3. on promotion, the leader of `us` writes the pointer once more with a higher epoch:
     `{epoch+1, version, digest, object}`, or one above a same-lineage epoch at or above it that a
     listed region reports (3.2). The version is never changed by a promotion. The promotion records
     the target epoch in the stream metadata first; a leader that takes over after a crash compares
     the pointer's epoch with it and raises until they match, so the step runs once whatever fails in
     between. A mirror that never received a pointer is promoted without one; the epoch is still
     recorded, and the first publish there uses it with the version after the highest one of its
     history (4.3).
     `FederationOriginPromoted` is emitted on the `Federation` topic (4.3) once the step is done.

  Mirrors are created with `MirrorDirect` off (they have the names of their sources). The spokes also
  keep static deny lists for the link in their own leaf options (the hub's grant reaches them only in the
  INFO), which can't change in a reload, so they hold only the denies of 3.2.

  The old origin, when it is back, finds the new configuration, discards its sources once the gate of
  3.2 opens, and mirrors `us`. Its last pointer has the lower epoch and is never applied (section 5.1).
  The servers re-send the region list to the bus on every pass of the remote loop, so a reload whose
  bus update failed is repaired without a second reload.
- **The origin's store is lost** (a disk, a region rebuilt or restored from a backup): the sources are not
  in the backup. A source rebuilt with sequences that start at 1 would be ignored by every mirror (a mirror
  drops what is not above the last sequence it has) and would publish versions lower than the applied
  ones. The way back is always `origin move` to a region whose mirror is the most advanced; the restored
  region rejoins as a spoke and may become the origin again by another move.
- **A single-server region becomes clustered:** its bus moves its store aside and rebuilds the `NORCA`
  streams. For `FEDERATION` it carries the streams over with a JetStream snapshot and restore, which keeps
  the sequences (F1c); a stream the new leader created meanwhile is replaced when the restored one has a
  higher last sequence, and kept otherwise. For a spoke it may instead recreate its mirrors; its own capacity and registry
  sources carry a generation in their stream metadata, and a mirroring leader that sees a new generation
  recreates its mirror.

### 3.5 The agent configuration

```hcl
server {
  federation {
    origin         = "eu"                    # required
    regions        = ["eu", "us", "ap"]      # required, includes the own region
    origin_servers = []                      # optional: leaf URLs of the origin; empty = from Serf
    labels         = { tier = "gold" }       # this region's labels (advice)
    weight         = 100                     # this region's weight (advice)
    allowed_kinds  = []                      # operator kinds allowed in a package, beyond the built-in ones
  }
}
```

- Validation: `origin` and the own region are in `regions`; `tls.rpc` is on; ACLs are on (the endpoints of
  4.3 need tokens).
- On a reload (SIGHUP): `origin`, `regions`, `origin_servers`, `labels`, `weight` and `allowed_kinds` apply
  at once (an origin change runs 3.4 step 2 and 3). Adding or removing the whole block needs a restart
  (NATS can't start the leaf listener in a reload); a reload that does it only warns.
- The JetStream domain `fed-<region>` is set whenever the bus runs, with or without the block, so adding
  the block later does not change it.
- When the leaf listener runs only because of the block (`bus.leafnodes.enabled` off), CDC leaf readers
  are refused, so the CDC opt-in stays explicit.
- A change of the remote URLs (an origin server added or removed for good) is a bus reload and costs one
  reconnect of that server's clients; members that failed but have not left stay in the list, so a Serf
  flap causes no reload.
- The deployer writes the block from its plan (F2b).

## 4. The configuration package

The archive is called a **configuration package** to keep it apart from a Rigger bundle (the offline form of
Rigger modules).

### 4.1 Content

A package is a self-contained Rigger stack directory. `norca-federation publish` **vendors** it: every
module and part source that points at a registry, OCI or Git is fetched and rewritten to a local child
directory, so the stack digest (`rigger.Stack.Digest`) covers everything applied. A remote source left in a
package is refused by the servers. A region fetches nothing when it applies a package.

Values that differ between regions are files of the package: `regions/<region>.vars.hcl`. The binding
sends its own region's file as the `Values` of the stack run (a request already carries values; no
server change). A package without a file for a region applies its defaults there: the federation source
skips a missing region file, where a Git binding's `ValuesFiles` fails on one. A `Tenant`'s quota has a
`region "<r>"` block per region; a package writes the block of every region it serves, or takes the limit
from the region file.

Its resources must be of these kinds (Rigger resource kinds of `structs/release.go`):

| Allowed | Refused |
| --- | --- |
| `namespace`, `node-pool`, `quota`, `acl-policy`, `acl-role`, `acl-auth-method`, `acl-binding-rule`, `admin-network-policy`, `network-policy`, `service-intention`, `admission-policy`, `object-kind`, `scheduler-config` (without its emergency switches), `object` of every built-in kind that holds configuration: `Tenant`, `CertificateIssuer`, `Certificate`, `NodeProvider`, `NodeGroup`, `Registry`; `object` of an operator's own kind when the federation configuration lists it | `job`, `volume`, hooks, `variable`, `kv-entry`, `external-service`, `autopilot-config`, `object` of the built-in record kinds (`Release`, `ReleaseRevision`, `Operation`, `CertificateOrder`), `object` of an operator's kind that is not listed |

Also refused under `federation = true`:

- the stack's `secret` and `generate` blocks and the `Secrets` of a release;
- a non-empty secret field of an allowed kind, e.g. the OIDC client secret of an auth method. Each region
  sets those itself: an empty field keeps the live value.
- `scheduler-config` fields that stop work in a region: rejecting job registration, pausing the eval
  broker. A package may not name either switch at all, whatever the value: a release owns the fields
  it names, and a switch written as `false` would be written back over the setting an operator of
  the region made in an incident.
- two sources that vendor into one directory (their names differ only in characters the directory
  name replaces): `publish` refuses the second one, naming both.

Norca can't tell whether the operator of a kind it does not know starts jobs from an object's content, so
an operator's own kind is allowed only when the federation configuration lists it (`allowed_kinds`); a
listed kind must have an operator that writes data only. The built-in kinds are allowed by default
(decided by the maintainer on 2026-12-10: "everything that is allowed"); their changes that stop work are
held by section 5.4. `Registry` objects in the package give every region the same registries, which the
registry notices of 7.3 then keep in step.

**Where it is checked:** the check is a function of Rigger (`rigger` package, F2) over the rendered stack.
The servers call it at the plan render and again at the apply render of a stack run that carries
`federation = true` (F3); `publish` calls the same function for each region file and refuses early. The
servers' check is the authority.

### 4.2 Format and signature

- The package is digested with `rigger.Stack.Digest` and signed with a Cosign-format ECDSA P-256 key
  (`rigger/sign`), with `module = "federation"`, `version = "<epoch>.<version>"` and the lineage of
  the federation's config (`rigger.lineage`, 3.2) in the signed payload. Several signatures are
  allowed.
- **What the signed pair is.** The pair of the statement is the pair the package was published as,
  which is the pair in the name of its object. A promotion raises the epoch of the pointer and leaves
  the object, so the binding verifies the signature for the object's pair, and orders packages by it
  (5.1). The pointer is transport: whoever can write it can name any object, but can't make an old
  signed package count as a newer one.
- **What the lineage is for.** A config made fresh starts again at `1.1`. Without the lineage, a
  holder of `publish` could replay the signed packages of the config before, in order. The servers
  refuse a statement of another lineage than their config (`400`), and the binding keeps the lineage
  of the package it applied (5.1). `publish` reads the lineage from the origin and signs it. A
  statement without a lineage is refused.
- The object is named by its content (`<epoch>.<version>-<digest>`) and the pointer names it, so two
  publishers can't overwrite each other's archive.
- Size: at most 8 MiB. The object store splits it into chunks; the bus `max_payload` (1 MiB) is unchanged.

### 4.3 Server endpoints and ACL

No token connects to the account `FEDERATION`. The servers expose it:

| Endpoint | RPC | Who | What |
| --- | --- | --- | --- |
| `PUT /v1/federation/package` | `Federation.Publish` | `federation { policy = "publish" }`, origin only | checks the size, the names, the vendoring, the kinds and the lineage of the statement; requires the new `(epoch, version)` to be the current pair plus one version, and above the highest epoch and the highest version of every history key, each taken by itself (so a missing or invalid pointer cannot lower it, and a version number is never used twice, in any epoch); refuses a stack other than `federation` of `norca-system`; writes a history key only if it does not exist yet; writes the object, then the pointer with the KV revision check, in one server-side step serialized by the leader. A pointer write that got no answer is read back: when the pointer is this publish's, the history key is written and the publish succeeds, with a warning when the object's envelope was replaced meanwhile |
| `GET /v1/federation/current`, `/history` | `Federation.Current`, `.History` | `read` | the pointer, the lineage and the history from the region's own bucket |
| `GET /v1/federation/package/<name>` | `Federation.Package` | `read` | the archive from the region's own store |
| `GET /v1/federation/capacity` | `Federation.Capacity` | `read` | the summaries of every region from the region's own streams; comes with the summaries in F4, not served before |
| `POST /v1/federation/origin/check` | `Federation.OriginCheck` | `publish` | the pointer and the lineage of this region, for `origin check` |

- **A new policy block** `federation { policy = "read" | "publish" }`; a management token has `publish`.
- **A new event topic `Federation`**: the leader of each region holds one consumer on its `fed-config` and
  emits `FederationPointerChanged` with the pointer when `current` changes (and `FederationOriginPromoted`,
  3.4). It is a leader event, not an
  FSM event, so the topic joins `leaderEventTopics` (as `ConsulKV` does) and the ACL map of the event
  stream, readable with `federation { policy = "read" }`. The operator follows it through the existing
  event stream, with a re-read every 5 minutes as a floor. No client consumer exists, so nothing has to be
  cleaned up when a mirror is recreated.

### 4.4 The commands

```text
norca-federation publish <dir> -key <cosign key> [-message <text>]
norca-federation status [-region <r>]      # the pointer; with -region, that region's binding status
norca-federation history
norca-federation origin check -to <region>
norca-federation place <job file> [-not-region <r>] [-label <k=v>] [-write <region> -out <file>]
norca-federation propose -out <dir>
```

`origin check` takes the list of regions from the pointer answer of the regions it asks, and warns
(exit 1) for every region of the federation it was given no token for or that did not answer: a check
that compared one region with itself is not a pass.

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
    trusted_keys = ["-----BEGIN PUBLIC KEY-----..."]   # PEM, as admission policies take them
    adopt        = false
  }
  policy {
    mode  = "apply"                                    # or "plan"
    prune = true
    drift = "heal"
  }
}
```

- **Watch:** the operator follows the `Federation` event topic of its region; a new pointer starts a run
  at once. In the code this is a third case beside `sourceHead` and the Git head in `PollOnce`, and beside
  `runSource` in the runner.
- **Order:** pointers are ordered by `(epoch, version)` as a pair. A pointer that is not greater than the
  last applied pair is refused. After an origin move the new origin may be behind a version some regions
  applied under the old epoch; the raised epoch makes its next versions greater anyway.
  - **The signed pair decides what is applied by itself.** The status keeps the object of the applied
    package (`lastAppliedObject`). A package whose signed pair (the pair of its object) is not above
    the applied one is never applied automatically, whatever the pointer's epoch says: the run plans
    it, the status names both pairs (`older`), and only a sync that a person asked after the status
    showed it applies it. This covers a replay under a raised pointer and a promotion of a mirror
    that is behind.
  - **A promotion** is the applied object under a higher pointer epoch: it is recorded without a
    fetch and without an apply.
  - **Another lineage** than that of the applied package (`lastAppliedLineage`) is handled like an
    older package: planned, shown, applied only by a sync asked after the status showed it, which
    adopts the new lineage. A status without a lineage adopts that of the first verified package.
  - **A run that applies and finds nothing to change** makes its package the applied one, so the
    order baseline and `norca-federation status` follow a version that changes nothing in the region.
- **A run:** fetch the archive (`Federation.Package`), verify the digest and a signature by a trusted key
  for the pair of the object and the lineage the region's servers report, then send the stack as
  `Files` at the root of the archive (like a Git binding, not as a source and version) with the region
  file as `Values` and `federation = true`. The servers refuse a federation run that names a published
  source, a stack that is not at the root of its files, or an object whose digest is not the digest of
  the stack sent, so the pin of 3.3 always names what was applied. The
  revision of the binding is `e<epoch>.v<version>-<digest prefix>`. A cosign-verified run counts as signed
  for the operator's isolation check (which today looks for PGP keys).
- **A package that comes after its pointer is awaited:** a fetch that finds no object, or fails in
  transit, is retried with a backoff and never counts toward `max_failures`; the status shows how many
  runs waited and since when. Another fetch failure (a refusal, a malformed answer) is a failure.
- **The region of the stack:** a stack has a region today (unset means `global`, and the servers refuse a
  stack of another region). A run with `federation = true` has no region in its files; the servers take
  their own region (F3).
- **Refusals:** a bad signature, a pair not greater than the last applied, a remote source, or a refused
  kind or field: the binding goes to `Failed` with the reason, applies nothing and keeps the last good
  version.
- **HA:** as the operator is today: several instances, a lease Variable with check-and-set
  (`controller-lease/norca-gitops`), `Leading()` as the fence before every side effect; the new leader
  re-runs a run that was `Applying`.
- **The token:** the deployer creates the binding's token secret in each region (the binding kind names
  token secrets): `norca-system/gitops/federation/token`, below the binding's own path (open question 3).

### 5.2 Ownership and the first apply

A release that writes a resource another release owns fails with a conflict; a resource of a tenant always
fails; an existing resource that no release owns is updated and becomes the release's. For a federation
that joins regions which already have configuration, that last rule would take hand-made namespaces,
policies and quotas silently. So:

- with `federation = true` the servers refuse to take over a resource no release owns, unless the
  binding sets `adopt = true`;
- the first run of a new binding is always a plan; its result lists what would be taken over
  (`TakesOver`), and an operator of the region either applies it with `adopt` or removes the conflict.

The releases belong to one stack named `federation` in the namespace `norca-system`.

### 5.3 A region that only plans

`policy.mode = "plan"` makes the binding plan each new version and stop at `Planned`. An operator of that
region applies it with `norca-gitops sync -object federation`. It does not wait for, or start, any other
region.

**A request of a person counts for what that person saw** (review of 2026-12-13):

- A sync or prune-guarded request stays pending in the binding's status until a run ended it: a
  retry, a restart or a leader change carries it, and a failed run does not lose it.
- A sync is bound to the revision the status showed when it was asked (with none seen yet, to the
  pointer the first poll or run reads). A run of another revision goes on as the policy says and
  ends the request without acting on it; the status says the package changed and to ask again.
- A prune-guarded request counts only for the package whose plan the status shows
  (`plannedObject`, written with `held`), and is bound to that package's object, so a promotion of
  the same object keeps it. Asked before a run planned the pointer's package, or with a Binding that
  is created together with its request, it ends at once with "ask again after the plan". Guarded
  deletions are made only by a run of exactly the bound object.
- A request removed from the spec, or set back to the served value, while it is pending is dropped.
- A heal does not move what a request is bound to.

### 5.4 Deletions that stop work

A version that drops a node pool, a namespace, or an object whose deletion destroys (`objectDeletionDestroys`:
a `NodeGroup` drains its nodes, a `CertificateIssuer` stops issuing, a `NodeProvider` takes its groups), or
that shrinks a `NodeGroup` below its current size or switches it off (a lower `replicas`, a `max` below
or a `min` above the size in the spec or in a schedule window, `enabled = false`), is applied without
those changes;
the binding reports them as "needs a person" and they are done by `norca-gitops sync -object federation
-prune-guarded` in that region. The rest of the version is applied.

The mechanism (F3): under `federation = true` the release keeps a held resource in its status with the
mark `held` instead of deleting or disowning it, and the plan shows it as held, not as drift.
`-prune-guarded` is a flag of the stack run request that deletes the marked resources. A release that is
uninstalled while it holds such a resource is uninstalled except those resources, which stay marked in a
status the stack keeps until they are pruned.

As built after the review of 2026-12-13:

- **The servers decide at the deletion, not the plan.** A federation run removes a release by
  applying it without resources, so the hold is decided when the resources are deleted (a dependent
  job that appeared since the plan is seen; the token's read rights play no part). When nothing is
  held the record of the release is then forgotten. A release whose record lost its current
  revision (an interrupted removal) is removed the same way.
- **A destroy of the federation stack holds too:** it takes the same path, and deletes guarded
  resources only with `-prune-guarded`. For the binding this is `norca-deployer gitops destroy --object
  norca-system/federation [--prune-guarded]`: it checks that it may write the status, asks for
  confirmation with the list, pauses the Binding, waits until the operator shows the pause and no
  run is under way, destroys, and writes what was held into the status. It stops without destroying
  when the stacks changed since the confirmation.
- **A resource that changed while the run deleted it** stays in the release, marked held with that
  reason, so the release is not forgotten over it; the next run deletes it.
- **A held resource is not drift.** Its ref keeps the hash it had when the hold began; a later hand
  change of it neither shows as drift nor makes a new revision per run. A run that only holds writes
  no revision. The plan shows a hold the release already has to every token that may write the
  release.
- **The held list a run reports comes from its apply** when it applied, so a hold the servers decided
  only then is shown at once.

The checks of a namespace or node pool delete today ask every region for jobs and fail when one can't be
reached (`namespace_endpoint.go`, `node_pool_endpoint.go`). They become local (this region's jobs and
nodes) in F3; a region decides about its own namespaces from its own state.

### 5.5 Status and events

The binding status is the operator's status Variable, as for every binding, with the events of a binding
run in its region. Nothing about the result is published to the account `FEDERATION` (boundary 3).

## 6. Advice

### 6.1 Capacity summaries

The leader of each region writes, every minute and on a change of more than 5 %, one message on
`norca.federation.capacity.<region>`:

- `computed_at`;
- per node pool: nodes ready, CPU, memory and disk allocatable and allocated, drivers present, and the
  names of the datacenters its ready nodes are in (for `place -write`, 6.2);
- per quota spec: the limits and the use;
- the labels and weight of the region from its `federation` configuration.

It is computed from the region's own state store; it holds sums, no job, deployment or allocation. The
other regions mirror it.

### 6.2 `norca-federation place`

- Reads the summaries through `Federation.Capacity` of any region, with a `read` token.
- Skips a summary older than 5 minutes and shows that region as "stale" (a lost region keeps its last
  summary in the mirrors).
- Renders the job (HCL2 with variables, as `job run` would) and ranks the regions where it fits: the
  resources it asks for against the free capacity of the node pools it names, its drivers, the quota of
  its namespace; filtered by labels, ordered by weight.
- Prints the ranked list and the reason a region was left out. It submits nothing.
- **The variant for one region:** `-write <region> -out <file>` writes the rendered job, adapted to that
  region, as a JSON job file for a person to review and submit there (`norca job run -json <file>` with a
  token of that region).
  - **What it adapts:** `region`; `datacenters` and `node_pool` from the region's summary, choosing the
    node pool that ranked first, or the one the job names when that pool exists there. The capacity
    summary therefore also lists the datacenters of each node pool (6.1): these are names, not job data.
    The count, the resources and everything else are left as written.
  - **One region per call.** The flag takes exactly one region. A region the ranking left out is refused,
    with its reason.
  - **The limits of boundary 4 stay:**
    - it runs in `norca-federation` only, never in a server;
    - it writes a file and nothing else: no submit, no read of a job, deployment or allocation in any
      region;
    - it neither orders nor waits for regions.
  - **A job from a stack is out of scope:** its owner changes the stack's region file instead (the
    variables of `datacenters` and `node_pool`), and `-write` prints that hint.

### 6.3 `norca-federation propose`

Compares the summaries with the targets of the federation configuration (each of N regions keeps room for
1/(N-1) of the largest other one) and writes changed region files (quota limits; `NodeGroup` bounds only
when `NodeGroup` is on the allow list) next to the current package, with a summary of what changed and
why. A person reviews it and runs `publish`.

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
| A new region for the job | the owner asks `place` (6.2), writes the job's variant for the chosen region with `-write` (or changes the stack's region file), reviews it and submits it there | F4 |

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

### 7.2 The deployer (phase F2b)

A federation is **one plan per region**, kept in one directory so that the plans share the CA and the
gossip key. The existing `federation` block (`authoritative_region`, `join`, `replication_token_file`) is
extended:

- new keys: `origin`, `regions` (the list), `labels`, `weight`, `allowed_kinds`;
- with `origin` set, `authoritative_region` must be empty or the plan's own region; each region
  bootstraps its own ACLs and writes its own `security.acl.policies` (today only the authority does);
- `verify_server_hostname` is true unless the plan says false, which warns;
- a plan that would generate a CA while it joins other regions is an error that names `ca_cert_path` and
  the shared directory;
- the trust domain: the existing `security.pki.spiffe.trust_domain` must be set and equal in every plan
  of the directory (checked in `validate`); it also becomes the workload `mtls.trust_domain` (7.5). No new
  key.
- the CIDR list of the federation, the key `federation.cidrs`, opens only Serf WAN (4648 tcp and udp),
  RPC (4647) and the bus leaf port (`ports.bus_leafnode`) on the servers to the other regions;
  `cluster_cidrs` stays as it is;
- `tls.rpc` is required;
- installs `norca-gitops` with the binding `federation` and its token secret in every region;
- **a Binding without keys** (review of 2026-12-13): the stack of `norca-gitops` renders the Binding
  `federation` only when `gitops.bindings` holds one with trusted keys, so an apply of a plan that
  lost them would delete the Binding and stop the region's federation without a word. The key
  `federation.binding_without_keys = "warn" | "refuse"` (default `warn`) says what `apply` does when
  the region still has that Binding and the plan no longer renders it: warn and go on, or stop
  before the stack run. Under `refuse` a failed read of the Binding stops the apply too. The check
  is the deployer's (the first step after the ACL bootstrap); `validate` and `plan` keep their
  standing warning for a federation plan without keys;
- `import` never writes the scheduler switches a package may not name (4.1) into a federation
  package, and warns when one of them is on in the region;
- applies no package and holds no package key;
- a worked three-region example in `examples/`.

F6 removes `authoritative_region` and `replication_token_file` from the block.

### 7.3 Registry syncs across regions

The leader of a region publishes a notice on `norca.federation.registry.<region>` (registry name and
revision) when a registry changes; the other regions sync a registry of the same name from that notice.
Registries are configured per region by the deployer; a notice for a registry a region does not have is
ignored. A mirror can deliver a notice again (a durable reset, a redelivery), so a region syncs only on a
revision above the last one it synced for that registry and source region, and ignores a repeat.

### 7.4 What the regions give up

An ACL token is valid in one region (the same auth methods and policies everywhere, so a person logs in to
each region the same way); a secret is written in each region. A region changed by hand drifts from the
package and is healed or reported by its binding. A `Tenant` exists in every region through the package,
and its operator writes its namespaces, quotas and network policy in each region.

### 7.5 Workload mTLS between regions

Each region keeps its own workload CA, and the servers already copy the public roots of the other regions
into their trust bundle over region forwarding (`mtls_ca.go`, `federate`). The trust domain defaults to the
name of the authoritative region today, so it is the same in every region of an authoritative federation
and differs per region without one. In this mode the deployer sets one trust domain for every region
(7.2), and F6 derives the default from the region itself. A private CA key never travels (boundary 1).

### 7.6 What still crosses regions besides the bus

Serf WAN (port 4648) and RPC forwarding (4647) stay: the CLI and the API reach another region with
`-region`, and the mTLS roots are federated over it. RPC forwarding carries a request of a person or of a
root exchange, never a replication of state; the job checks of a namespace or node pool delete become
local (5.4). The network between regions is a full-mesh VPN (WireGuard, Headscale, Nebula) or public
addresses with TLS; a hub region is not supported by Norca (Serf wants every server to see every other),
and NATed private networks without a VPN do not work.

## 8. Removing the authoritative mode (F6)

Decided on 2026-12-09: what this mode does not use is removed from the code, the deployer, the
documentation and the lab. There is no released version, so nothing is migrated. F6 starts when F3's lab
case passes; until then the authoritative mode keeps the existing case `multiregion` working.

**Removed:**

| Where | What |
| --- | --- |
| Norca server | the setting `server.authoritative_region` (`command/agent`, `norca/config.go`); the forwarding of writes to the authority in the ACL, namespace, node pool and quota endpoints (writes are local); the eight replication loops and their list and get forwarding (`leader.go`, `leader_quota.go`); the authority checks of `object_endpoint.go`, `node_endpoint.go` and `core_sched.go` (garbage collection runs in each region for its own data); the replica side of the secrets (`secrets_replication.go`, the `replicate` field of a secret and its check in `secrets_kv.go`); the default mTLS trust domain from the authority (`mtls_ca.go`: from the own region) |
| Auth methods | `token_locality = "global"` and the forwarding of OIDC and JWT logins to the authority (`structs/acl.go`, `acl_endpoint.go`) |
| Object kinds | `ObjectKind.Replicated` ("replicated from the authoritative region", `structs/objects.go`) |
| ACL tokens | the `Global` field of a token, the `-global` flag of the CLI, the switch in the UI and the token type in the API docs: every token is regional |
| Backup | the field `authoritative_region` of the manifest (`backup/manifest.go`, `backup/manager.go`, `backup_server.go`, `structs/backup.go`, `api/backup.go`) and the branch of a full restore in a region that is not the authority (`backup_full_restore.go`) |
| norca-deployer | `authoritative_region` and `replication_token_file` of the `federation` block (`pkg/plan`), the replication token (`internal/engine/postcluster.go`, `runner.go`), the ACL bootstrap in the authority only, their validation and tests, the examples |
| norca-doc | the replication and the authority in `configuration/server.md`, `configuration/acl.md`, `configuration/mtls.md`, `concepts/acl.md`, `features/secrets/secrets.md`, `api/backups.md`, the deployer's `multi-region.md`, `configuration.md` and `_index.md`, and the two design pages that mention it; the federation mode described in their place (F5) |
| norca-lab | the case `multiregion` removed; the case `federation` (F3) covers several regions |

**Kept:** Serf WAN, RPC forwarding by region (`-region`, `forwardRegion`), the federation of the mTLS roots,
and the per-region behaviour the authority branch had (expired tokens collected, the leader's periodic
work).

**Tests:** the tests of the removed code go with it; a test that the agent refuses
`server.authoritative_region` with a message that names this mode; the full test suites of the three
repositories and the lab cases `federation` and `gate`.

## 9. Approaches considered

| Approach | Why not chosen |
| --- | --- |
| Git per region, a puller in each region | Too slow: a poll of 60 s by default, a merge per change, a fetch and render per region. |
| Git with webhooks into the operator | Faster (about 10 s), but Git stays on the path and every region needs an inbound webhook route. |
| `norca-federation` applies the package into every region with a write token of each | One application holds a write token of every region and one operation changes several regions. |
| The authoritative region's built-in replication | Fast and built, but the authority is a region whose loss stops every global write; removed in F6. |
| Bus gateways between regions | A supercluster shares one JetStream meta group and carries every account, so the account `NORCA` would cross regions. |
| A full mesh of leaf links | NATS closes a loop of leaf links in one account; the topology must be a tree. |
| Clients reading and writing `FEDERATION` with JetStream | The object store and KV clients need the raw JetStream API and consumers that must be cleaned up; server endpoints and one event topic are simpler and keep tokens off the account. |
| **A leaf tree of the account `FEDERATION` with the origin as hub, mirrored object store and bucket, server endpoints, the `norca-gitops` binding of kind `federation`** | **Chosen** (2026-12-09, reworked 2026-12-10). |

## 10. Phases, tests and lab

| Phase | Content | Tests and lab |
| --- | --- | --- |
| F1a | The agent `federation` block (3.5) with its validation and reload; the account `FEDERATION` in `accountConfig` with its limits and storage budget; the JetStream domain `fed-<region>`; the pointer type and its order; the streams and buckets of 3.3 in one region; the pruning loop. | In-process: the block validates and reloads; the account survives a reload; the budget is checked; the loop keeps the 10 newest versions; a CDC leaf reader still works with the domain set. |
| F1b | The leaf tree: `bus_leaf` Serf tag; remotes on every server of a spoke (origin servers from Serf or `origin_servers`); the federation leaf grant (`KindFederation`) with the certificate checks on both sides and the allow and deny lists of 3.2; the reconcile of sources and mirrors from the configuration (origin, region list); promotion with the recorded epoch on an origin change; `operator bus status` shows the links. | Three in-process regions: mirrors follow their sources through the hub; a spoke-to-spoke mirror starts; the boundary tests of 3.2; an origin change promotes and re-dials, and a crash between promotion and epoch is repaired; a leaf with a certificate of the own region, of a region not in the list or without one is refused, and a spoke refuses a hub whose certificate names another region. |
| F1c | The store move of a single-server region keeps `FEDERATION` (snapshot and restore); generations of the capacity and registry sources. | A single-server region becomes clustered and its mirrors in other regions keep following. |
| F1d | The link hardening of 3.2 ("Known limits"): the link account `FEDLINK` without streams, with stream info and the reset of the region's own durable imported as services; durable sourcing with one durable per region pair (`FEDM_<src>_<dst>`) and per-pair delivery and flow-control subjects. | The F1 test that pins the reply-subject write now shows the write refused; a consumer create or delete for another region's stream is refused; a region receives no delivery meant for another region; every F1b link test still passes. |
| F2a | Rigger: the kind and field check function (4.1), vendoring, the signed payload with epoch and version. `norca-federation publish / status / history / origin check`; the server endpoints and RPCs of 4.3; the `federation` ACL block; the event topic `Federation`. | Unit tests of vendoring (a remote source rewritten; one left is refused), the digest over region files, the signature binding, the kind and field refusals (a job, a hook, a module rendering a job, a secret block, an auth method secret, the scheduler emergency switches), the version race through `Federation.Publish`, the ACL grants. |
| F2b | The deployer: the extended `federation` block and its checks (7.2), per-region ACL bootstrap, the binding's token secret, the trust domain. | Plan validation tests; a three-region example renders. |
| F3 | Servers: a stack run with `federation = true` (own region, the check at both renders, refuse a take-over without `adopt`, guarded deletions held with the `held` mark, `-prune-guarded`, the last applied pair recorded and pinned by the pruning loop); the namespace and node pool delete checks made local; moving the origin back raises the epoch (open question 2). The deployer: the binding's token secret moves to `gitops/federation/token` (open question 3). `norca-gitops`: the source kind `federation` (event watch, fetch, verify, `Files` and `Values`, refusals, pair order, plan-first, `adopt`, guarded prune). **Built 2026-12-13**, with the lineage of a config (3.2, 3.3); reviewed and corrected the same day (the calls are listed under Decisions). | Server tests of the flag, the region, the refusals at plan and apply, the take-over and the guarded deletions; operator tests over a fake server; failover during a run; a bad signature; a replayed old package; a lower pair. Lab: new case `federation`, three regions: one publish, the pointer seen in every region within 10 s and applied after its Rigger operation; the origin stopped, the others heal a hand change from their last version; `origin move`. |
| F4 | Capacity summaries by each leader (with the datacenters of each node pool); `place` with `-write <region>`; `propose`. | Unit tests over recorded summaries (fit, labels, weights, headroom, stale); a test walks the summary type and finds no job, deployment or allocation field. `-write`: the variant sets `region`, `datacenters` and `node_pool` and changes nothing else (a golden file); a second region, a region left out and a job of a stack are refused or hinted; a fake HTTP server sees no request other than `Federation.Capacity`. |
| F5 | Registry notices (7.3); norca-doc (the mode, the package, the boundaries in operator words, troubleshooting). | Lab: a registry change in one region synced in another; docs build. |
| F6 | Removing the authoritative mode (section 8). | As listed in section 8. |
| F7 | A record of a region in a shared DNS name, with the provider's health check (7.1). | The record contract with a fake provider; one provider in the lab. |
| F8 | Regions of an upstream in a written order in the sidecar (7.1). | A sidecar with two regions, the gateway of the first stopped. |

Order: F1a, F1b, F1c; F2a and F2b (independent of each other, after F1a); F3 after F1b, F2a and F2b; F4 and
F5 after F3, independent of each other; F6 after F3's lab case passes; F7 and F8 independent of all.
Implementation plans: one for F1a-F1c, one for F2a-F2b, one for F3, then one per later phase.

## 11. Out of scope

- Jobs, volumes, hooks, application stacks, secrets and generated values in a package (boundary 1).
- An order, waves or a hold between regions (boundary 2).
- A view or a decision over the apply results or the job state of several regions (boundaries 3 and 5).
- Workloads of a lost region started elsewhere by the system.
- A token or a secret valid in every region.

## Decisions

Decided by the maintainer on 2026-12-09:

- One plan, named final-regional deployment; jobs stay single-region.
- `norca-federation` distributes configuration and gives advice only; it may build on any existing
  component.
- The transport is the regional bus, which mirrors the packages into every region (variant 1).
- Boundaries 1 to 5 of section 2.
- What this mode does not use is removed from the code, the deployer, the documentation and the lab
  (F6, section 8); the earlier multi-region plans are removed, their valid parts are in this document.

Decided by the maintainer on 2026-12-10:

- The design is approved for planning ("mehet a terv").
- The allow list: every built-in kind that is allowed (4.1); an operator's own kinds when listed.
- The writes through a reply subject, the consumers in another region and the deliveries through the
  hub are known limits of F1, recorded in 3.2. Readers validate and ignore what doesn't validate, and the
  link hardening is phase F1d.
- F1d (2026-12-10, after a spike): durable sourcing instead of an exported `CONSUMER.CREATE`. The
  readable `_R_` answers through the hub (R1) are a known limit.
- `place -write <region>` (6.2, F4): the variant of a job for one region, written to a file for a person
  to submit; one region per call, nothing submitted, read back or ordered.

Decided by the maintainer on 2026-12-12 (F2 planning,
`final-regional-deployment-f2-plan.md`, removed):

- `norca-federation` is a program of the norca-deployer repository (`cmd/norca-federation`). The
  deployer takes Rigger through `replace` lines; hcl and go-cty come from the organization's forks
  in every module (`bacanoo-io/hcl` v2.25.1-norca.1, `bacanoo-io/go-cty` v1.20.0).
- A Rigger `part` may have a local source; vendoring rewrites parts as well as modules, and a local
  part takes only local modules.
- The capacity metadata also carries the version of the origin's current pointer. The old origin
  discards its sources only when the new origin reports an epoch above its own and a version at least
  its own (3.2).

Calls made while writing and in the rework of 2026-12-10 (open to correction):

- A leaf tree with the origin as hub instead of gateways or a mesh; remotes on every server of a spoke.
- Every region is its own authority; the deployer's `federation` block is extended, not replaced.
- Packages are vendored and self-contained, sent as `Files`, with region files sent as `Values`.
- The kind and field check is a Rigger function, called by the servers and by `publish`.
- No token on the account `FEDERATION`: server endpoints and the event topic `Federation`.
- Objects named by content; pointers ordered by `(epoch, version)`; the signature binds both.
- The origin's sources are not in the backup; recovery is always `origin move`.
- The first apply is a plan; take-over only with `adopt`; deletions that stop work wait for a person.
- The namespace and node pool delete checks become local.
- The JetStream domain is `fed-<region>` (the CDC readers use `norca-<region>`); origin servers from Serf
  with a static override; a pruning loop for retention, pinning the applied version from F3; held
  deletions marked in the release status.
- One trust domain from the existing `security.pki.spiffe.trust_domain`.
- Phases split into F1a-F1c and F2a-F2b; a new lab case `federation`.

Calls made while building F2 (2026-12-12/13, open to correction):

- `VolumeSnapshotSchedule` and `CSIVolumeRequest` are refused in a package, as volumes of one region.
- An object kind is configuration only by group and name together; a built-in name in another group is
  an operator's kind and passes only when `allowed_kinds` lists it.
- `publish` also checks the stack once without values, so a variable without a default is refused even
  when every region has a region file (the program does not know the federation's region list).
- `publish` authenticates to a private repository only through the ssh agent; the HTTPS credentials of
  the `rigger` program are not reused yet.
- The binding's token is a management token: the release API writes namespaces and the `acl-*` kinds
  only with one. The policy `federation-binding` is still created, for a later narrowing. Read access
  to the secrets of `norca-system` is therefore management access.
- In this mode each region's management token has its own default file in the plan directory, and two
  plans may not share one.
- A publish re-reads the federation block before its writes and refuses with 409 when the origin, the
  regions or the allowed kinds changed during its checks.
- Until F3 makes the checks local, deleting a namespace or a node pool fails in this mode: the checks
  ask every region with the caller's token, which only its own region accepts.

Calls made in the review of 2026-12-13 (federation F1-F3 and the application metrics; open to
correction). The maintainer's ruling for the round: the behaviour that works is kept and this
document follows it.

- The gate of the old origin and of the spokes counts the lineage, the epoch, the version, the epoch
  the version was published in, and whether the object is whole (3.2); a spoke reports the pair and
  the domain of a copy it holds of another origin.
- Version numbers never restart, in any epoch (4.3).
- The signed pair is the pair of the object; an older package, or one of another lineage, is planned
  and waits for a person (4.2, 5.1). The statement carries the lineage.
- Requests of a person are pending in the status and bound to what the status showed (5.3). Decided
  by the maintainer: a prune-guarded request counts only for the package whose plan the status shows.
- A removal and a destroy under `federation = true` hold as an apply does (5.4).
- `federation.binding_without_keys`, default `warn` (7.2); decided by the maintainer, as is that the
  check stays in the deployer and that a failed read stops an apply under `refuse`.
- The pin is regional, and the loss heal may drop a pinned object only when the object of `current`
  is damaged (3.3). Known limit: a region more than 10 versions behind whose mirror is made again.
- Known limits of the publish after an unanswered pointer write: an object left by an earlier refused
  publish of the same pair refuses the write that was stored, so that pair stays without a history
  key; two publishes of the same digest can both answer success for one version.
- A server that does not report `norca.federation.version_epoch` keeps every gate that reads it
  closed until it is upgraded (nothing is released yet, so no mixed federation exists).

Open, for the maintainer:

1. ~~Where `norca-federation` lives~~: decided 2026-12-12, the deployer repository.
2. ~~Moving the origin back to an old origin whose sources are still held~~: decided 2026-12-12, raise
   its epoch (F3). A region that becomes the origin while its `KV_fed-config` is already a source (it
   was an old origin that still kept its sources) records the epoch one above the highest epoch it
   knows: its own, and the `norca.federation.epoch` of every listed region's own `FED_CAPACITY_<region>`
   source, read remotely as the old-origin gate reads it (`federationStreamInfo`; a mirror does not
   carry its source's metadata). It rewrites `current` with that epoch, writes it into its capacity metadata as a
   promotion does, and emits `FederationOriginPromoted`. The version gate of 3.2 is unchanged: the
   region that was the origin meanwhile keeps its sources until the version of the moved-back origin
   is at least its own. A region that was unreachable may report a stale epoch; the worst case is one
   more wait with its logged error, never a lost version. `origin check` still warns when the target
   is an old origin that keeps its sources, and says which versions are missing. Tests: a move to a
   lagging mirror and back, the old origin waiting and then releasing; a listed region down during
   the move back.
3. ~~Where the binding's token lives~~: decided 2026-12-12, below the binding's own secret path. A
   `norca-gitops` Binding names only secrets below `gitops/<binding>/` or `gitops/shared/` of its
   namespace (`internal/operator/secrets.go`, `CheckSecretRef`), and that isolation stays as it is.
   The binding is `federation` in the namespace `norca-system`, so the deployer writes the token into
   the secret `norca-system/gitops/federation/token` (item `token`) instead of
   `norca-system/federation-binding`; the ACL policy and the token keep the name `federation-binding`.
   `gitops/shared/` is not used: every binding of the namespace could read a management token there.
   This deployer change comes first in F3, with its tests, `doc/security.md`, `doc/multi-region.md` and
   the federation pages of norca-doc (`tokens.default = "gitops/federation/token"` is then exact).
