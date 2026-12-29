<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Norca Technical Architecture & Design Reference

Norca is an independent, clean-room, MPL-2.0 licensed distributed orchestrator forked from HashiCorp Nomad `v1.6.5` (the final MPL-2.0 release); its HTTP API grew out of the `1.6.5` API but is Norca's own, extended and changed, and it introduces a comprehensive cloud-native control plane in a single zero-external-dependency binary (`norca`).

This directory contains the technical architecture and implementation design documents for each functional domain introduced in Norca. A document describes the design as it was when it was written, and not every one follows the code afterwards. The column State of the table in section 2 says what is built, what was replaced and what was withdrawn (as of 2026-12-28). The documents map architectural concepts directly to the implementation in `norca/`, including Raft FSM message types, `MemDB` schemas, cryptographic envelopes, mathematical models, HCL specifications, and CLI/HTTP interfaces.

---

## 1. System Architecture Overview

```
+---------------------------------------------------------------------------------------------------+
|                                      NORCA UNIFIED BINARY (norca)                                 |
|                                                                                                   |
|  +-----------------------------+  +-----------------------------+  +---------------------------+  |
|  |   CLI & Rigger              |  |    Embedded Web UI          |  |  Controller/Operator SDK  |  |
|  | (modules, stacks, OCI,      |  |  (/ui/, Ember + Tabler,     |  | (norca/controller Informer|  |
|  |  signatures, releases)      |  |   its own region only)      |  |  WorkQueue, Leader Lease) |  |
|  +--------------+--------------+  +--------------+--------------+  +-------------+-------------+  |
+-----------------|--------------------------------|-------------------------------|----------------+
                  |                                |                               |
                  +--------------------------------+-------------------------------+
                                                   | HTTP/TLS (:4646) & Multiplexed RPC/mTLS (:4647)
                                                   v
+---------------------------------------------------------------------------------------------------+
|                                   NORCA SERVER CONTROL PLANE                                      |
|                                                                                                   |
|  +---------------------------------------------------------------------------------------------+  |
|  | 1. Synchronous Admission & Governance Pipeline (norca/norca/admission/)                     |  |
|  |    Built-in Mutators -> Mutating Webhooks (RFC 6902) -> JSON Schema (Draft 2020-12) ->      |  |
|  |    Google CEL Policy Engine -> Validating Webhooks (fail-closed) -> Cosign Verification     |  |
|  +----------------------------------------------+----------------------------------------------+  |
|                                                 |                                                 |
|  +--------------------------+  +----------------v---------------+  +---------------------------+  |
|  | 2. Security & Identity   |  | 3. Scheduling & Capacity       |  | 4. Extensibility & State  |  |
|  | - Server Seal (Shamir /  |  | - Cross-Job Affinity/Anti-Aff. |  | - ObjectKind (CRDs) &     |  |
|  |   AEAD) & Keyring Wrap   |  | - Topology: Region > Datacenter|  |   CEL Schema Migrations   |  |
|  | - Embedded uBixVault KV2 |  | - Resource & Variable Quotas + |  | - CustomObjects, Status,  |  |
|  | - Native mTLS CA (P-256) |  |   LimitRanges (task_defaults)  |  |   Finalizers & OwnerRefs  |  |
|  |   & SPIFFE IDs           |  | - Leader Workload Autoscaler   |  | - Cascading 3-Mode GC     |  |
|  | - Service Intentions     |  | - Disruption Budgets & Drainer |  | - Server-Side Releases    |  |
|  | - Admin & NS NetPolicies |  | - Native Service Catalog &     |  |   (8-Stage Atomic Apply & |  |
|  |                          |  |   5s Health Flapping Damper    |  |   SHA-256 Drift Detector) |  |
|  +-------------+------------+  +----------------+---------------+  +-------------+-------------+  |
|                |                                |                                |                |
|  +-------------v--------------------------------v--------------------------------v-------------+  |
|  | 5. Intra-Region Raft v3 Consensus, MemDB FSM & Automated Backup Subsystem                   |  |
|  | - Strict intra-region Raft (`validateRaftTLS`); multi-DC (1 DC = 1 AZ) fault tolerance      |  |
|  | - Serf gossip (:4648) and Yamux-pooled RPC (:4647) of one region: each is its own cluster   |  |
|  | - Scheduled multi-destination backups (S3 + Directory), `age` encryption, 2-Person Restore  |  |
|  +----------------------------------------------+----------------------------------------------+  |
+-------------------------------------------------|-------------------------------------------------+
                                                  |
          +---------------------------------------+---------------------------------------+
          | Client RPC & Task Hooks                                                       | Events, telemetry, KV
          v                                                                               v
+---------------------------------------------------+           +-----------------------------------+
|                NORCA CLIENT NODE                  |           |   SYSTEM BUS (in the servers)     |
| - Atomic symlink-safe secret delivery (OpenRoot)  |           | - Embedded NATS with JetStream    |
| - Local Vault-compat (:8250) & Consul-compat HTTP |           | - Event stream, usage reports     |
| - Ephemeral P-256 mTLS keys & file-based Envoy xDS|           | - Consul KV of the compat API     |
| - Kernel nftables L3/L4 policy enforcement        |           | - CDC to outside NATS (leaf nodes)|
+---------------------------------------------------+           +-----------------------------------+
```

---

## 2. Design Documents by Functional Domain

Every region is its own cluster since 2026-12-15: nothing is federated, replicated or forwarded between regions. Where a document still describes that, the column State says so.

| # | Document | Domain | State | Core Subsystems & Source Packages Covered |
| :--- | :--- | :--- | :--- | :--- |
| **01** | [**Raft Consensus, Serf Gossip & Cross-Region Architecture**](raft-topology-and-cross-region.md) | Consensus & Topology | In use inside a region. **Withdrawn 2026-12-15** for several regions; the table at its top says what holds since when | Port `4647` byte multiplexer (`RpcNomad`, `RpcRaft`, `RpcTLS`, `RpcStreaming`, `RpcMultiplexV2`), cryptographic regional Raft isolation (`validateRaftTLS`), `region > datacenter` (1 DC = 1 AZ) quorum sizing, Serf gossip (`:4648`), leader forwarding and stale reads. |
| **01b** | [**Final-Regional Deployment**](final-regional-deployment.md) | Consensus & Topology | **Withdrawn 2026-12-13.** Phases F1 to F3 were built from 2026-12-10 on and removed again, F4 was given up | Configuration packages that `norca-federation` distributes to every region over linked system buses, with an origin region, pins and advice on placement. |
| **01b2** | [**Federation Removal: Inventory**](federation-removal-inventory.md) | Consensus & Topology | Done. What it lists as staying (Serf WAN, `authoritative_region`, the mTLS root federation) was removed too, on 2026-12-14 and 15 | What was removed from norca, the deployer, the registry, the docs and the lab, file by file. In its place, one GitOps repository configures every region with `regions/<region>.vars.hcl` at stack and module level and `${region}` in the `values_files` of a binding. Rigger vendoring (`rigger stack vendor`) stayed. |
| **01c** | [**Region Links**](region-link-gateway.md) | Consensus & Topology | Built 2026-12-17 | Service connections between independent regions: a region exports a service by name to named peers, a peer imports it as a local service; any TCP protocol, no shared control plane. |
| **01c2** | [**Region Links 0.2.0: Shared Link CA**](region-link-dynamic.md) | Consensus & Topology | Built 2026-12-17 and 18 | One link CA for all regions, set up and renewed by the deployer, and link changes in the running Envoys without new allocations (`mtls_link_ca.go`). |
| **01d** | [**Raft Observers and Hot Standby Servers**](raft-observers-and-hot-standby.md) | Consensus & Topology | Phases 1 to 4 built, phases 5 and 6 postponed | `server { role = "voter" \| "standby" \| "observer" }`, suffrage by autopilot only, promotion of a standby when a voter failed, stale reads and backups on observers. |
| **01e** | [**Jobs Are Single-Region; an Approval Gate Holds a Deployment**](single-region-jobs-approval-gate.md) | Consensus & Topology | Built 2026-12-05 | **Built 2026-12-05** (phase 1 removal norca a4196d4ce, phase 2 approval gate norca 342f4b444; deployer, docs and lab case `gate` merged). Plan (2026-12-04), decisions taken: multi-region jobs removed as a concept (the `multiregion` block, the submission fan-out, the peer deployment watcher, `blocked`/`unblocking`, `job stop -global`, the multi-region parts of the CLI, Rigger, the autoscaler and the UI; the deferred Rigger multi-region install withdrawn); no tool or document orders a rollout across regions; a region-local approval gate (`gate { approval = true }`): deployments of submitted versions start `pending` and wait for `deployment run` (approve) or `deployment fail` (reject, back to the previous version); reverts, release rollbacks, atomic restores and the deployer heal are not gated (a mark on the job version, not set when the spec equals a stable version); a release ends at the gate (post hooks with a gated job refused); the deployer's GitOps phase `AwaitingApproval`; gate events; no upgrade path (no released version); phase 1 removal, phase 2 gate. |
| **02** | [**Built-in Secret Store & Cryptographic Seal Architecture**](secret-store-and-seal-architecture.md) | Secrets & Cryptography | In use | Server seal (`seal.Shares` Shamir over $\text{GF}(2^8)$ & `seal.AEAD`), sibling root key wrapping (`encrypter_seal.go`), embedded `uBixVault` KV v2 over Raft (`norca/secretstore`), fail-closed two-phase audit logging, conservative glob delegation (`AllowSecretGrant`), local Vault-compat shim (`:8250`), and symlink-safe `os.OpenRoot` task delivery. |
| **02b** | [**Operator Secret Engines**](operator-secret-engines.md) | Secrets & Cryptography | Built | Dynamic secrets from one generic backend, `type = "operator"`: an operator creates the credentials on request; leases, renewal, revocation and audit stay in Norca (`norca/norca/secretengine/`). |
| **03** | [**Native mTLS PKI, SPIFFE Identity & Network Security**](native-mtls-and-network-security.md) | Zero-Trust Networking | In use. **Withdrawn 2026-12-14:** the federation of trust bundles (3.3) and the mode `gateway`; the mTLS of a region is its own, see its top. Traffic between regions: 01c | Built-in ECDSA P-256 Root CA (`mtls_ca.go`), keyring-encrypted CA signing keys, client-side ephemeral CSR flow, SPIFFE ID issuance, file-based Envoy xDS (`sidecar`/`gateway`), 3-bit specificity Service Intentions, and two-tier kernel `nftables` microsegmentation (`AdminNetworkPolicy` & `NetworkPolicy`). |
| **04** | [**Admission Control (CEL & Webhooks) & Resource Quotas**](admission-control-and-quotas.md) | Governance & Policy | In use. **Withdrawn 2026-12-14:** the replication of quotas from an authoritative region (5.1) | 5-phase admission pipeline (`norca/norca/admission/`), built-in mutators, external RFC 6902 Mutating & Validating HTTP Webhooks (fail-closed default), sandboxed Google CEL (`cel-go`) with cost/timeout limits, `crd-schema` JSON Schema validation, Cosign signature verification, Resource Quotas (a region applies the limits of its own name), LimitRanges (`task_defaults`/`task_max`), and Variables byte quotas. |
| **05** | [**Advanced Scheduling, Built-in Autoscaler & Disruption Budgets**](scheduling-autoscaling-and-disruption.md) | Scheduling & Scaling | In use. The scaler has more strategies and also scales nodes since then (05b) | Cross-job affinity & anti-affinity (`colocate`/`separate` in `norca/scheduler/alloc_affinity.go`), incremental `planNodeFingerprint` evaluation, `${node.datacenter}` spread, leader-embedded Horizontal Autoscaler (`norca/norca/autoscaler/`, 30-bucket ring buffer, `target-value`/`threshold`/`fixed-value` strategies, quota capping), and transactional Disruption Budgets (`Alloc.Evict` & `NodeDrainer`). |
| **05b** | [**Horizontal Autoscaling on Application Metrics**](dynamic-application-autoscaling.md) | App-Level Scaling | Built: steps 1 to 6 first, 7 to 9 (metrics of applications, reports of operators, `backlog`) on 2026-12-11 | Which part comes from which built feature (built-in autoscaler, usage report on the system bus, metrics store, custom object scaling), task metrics from a loopback endpoint (`metrics` block) and later a `metrics.json` file, operator-reported metrics on the application's internal state (the policy decides), the datacenter / region / node scaling interplay and its problems, the `backlog` strategy with scale from zero, the decision model fixes (desired / running / observed, settle rule), build order and decisions. Code findings: [application-scaling-review-report.md](application-scaling-review-report.md). |
| **05c** | [**Embedded 30-Day Metrics Storage (`tstorage` Integration)**](internal-metrics-storage-tstorage.md) | Internal TSDB | In use | Zero-Raft-impact 30-day historical metrics engine based on `nakabonne/tstorage` (Apache-2.0): Gorilla (delta-of-delta + XOR) compressed 6h disk partitions, cross-platform Unix/Windows `mmap` abstraction, non-blocking 30s batch ingestion, `max_series` / `max_disk_size` guards, autoscaler ring-buffer warmup seeding, and Web UI historical range queries. |
| **05c2** | [**Metric Storage Update**](metric-storage-update.md) | Internal TSDB | Built; the metrics of applications came with 05b | More families of metrics in the store (hosts, Raft, bus, applications) and a retention of 1 to 30 days by family. |
| **05d** | [**Embedded NATS System Bus**](embedded-nats-system-bus.md) | Messaging & Telemetry | In use; the bridge was removed on 2026-10-30. The bus of a region is not linked to another region | nats-server with JetStream embedded in the servers (`ports.bus` 4649, routes from Serf), Norca-state authentication (node secret, ACL `bus` block), event publishing in the agent in place of `norca-natsbridge`, the Consul KV bucket of the compat API, the telemetry stream of the metrics store, limits. |
| **05e** | [**Change Data Capture (CDC)**](change-data-capture.md) | Messaging & Telemetry | Built 2026-11-15 | The one-way change feed of a region to NATS servers outside Norca, over leaf nodes of the system bus. |
| **05f** | [**Drain-Based Rebalancer**](rebalancer.md) | Scheduling & Scaling | Built 2026-12-20 to 22; phase 3c dropped | Drains nodes to pack the allocations of a node pool again (`norca/norca/rebalancer/`), with the checks and scores of the scheduler, `norca alloc move`, and the move of allocation data. Plans: [phase 1](rebalancer-phase1-plan.md), [phase 2](rebalancer-phase2-plan.md), [direct data migration](alloc-migrate-direct-plan.md). |
| **05g** | [**Batch Jobs: What Becomes of Work**](batch-jobs.md) | Scheduling & Scaling | Built | Each index of a batch group is a piece of work of its own; `structs.SettleBatch` decides if it is done, interrupted, failed for good or open. |
| **05h** | [**Dynamic Users and Kept Data**](dynamic-users-and-kept-data.md) | Task Isolation | Built 2026-12-27 | Who owns the files of an `exec2` task without a `user`, and how the next allocation gets the data together with the ID. |
| **06** | [**Custom Objects (CRDs) & Go Operator Framework**](custom-objects-and-operator-framework.md) | Extensibility & Operators | In use. Releases are `rigger.norca.io` objects since 2026-11-25 (5.2), and `operator init` is a command of the `rigger` program (5.3) | `ObjectKind` definitions, Draft 2020-12 JSON Schema validation (`norca/norca/objectschema/`), CEL validation & transition rules (`self`, `oldSelf`), in-place CEL schema migrations (`merge`/`omit`), `spec`/`status` subresource separation, finalizers, 3-mode cascading Garbage Collection (`norca/norca/objectgc/`), and the `norca/controller` Go Operator SDK. |
| **07** | [**Integrated Package Manager & Server-Side Releases**](package-manager-and-releases.md) | Packaging & Lifecycle | **Replaced by Rigger 2026-11-25.** The release engine on the servers stayed | Unified `norca pack` CLI (`norca/pack/`), first-class `packs.norca.io/Release` Raft state, 8-stage topological resource planner (Namespaces -> Quotas -> ACLs -> Variables -> ObjectKinds -> Admission -> CustomObjects -> Jobs), lifecycle hooks, atomic rollbacks, SHA-256 drift detection, OCI registries, `pack.lock`, and air-gapped bundles. |
| **07b** | [**Server-Side Pack Registry, App Catalog & Schema-Driven UI**](pack-registry-and-ui-catalog.md) | UI Package Management | **Replaced by Rigger 2026-11-25.** The form engine stayed | Gap analysis and design for cluster-wide `packs.norca.io/Registry` management, `/v1/packs` application catalog, server-side template rendering & plan preview (`/deploy-pack`), and the multi-tab `UIFormSchema` (`x-ui-tabs`, `x-ui-widget`, `x-ui-show-if`, live cluster pickers, and secret field isolation). |
| **07c** | [**Pack Types: HCL Packs and Debian Host Packages**](deb-packs-and-host-packages.md) | Packaging & Nodes | **Parked draft;** continues, if at all, as a resource kind of Rigger | `type = "hcl"\|"deb"` in `metadata.hcl`; `deb` packs declare per-platform `.deb` closures (OCI/HTTPS, sha256, cosign) rendered to a `host-package` resource; built-in kinds `HostPackageSet`, `HostPackageRollout`, `NodeHostPackages`; client pull model (`client/hostpkg`, bolt ledger, simulate-then-install, `apt-mark hold`), `dpkg`/`pkg.deb.*` fingerprints, `debversion` constraint operator; wave rollouts with health gate and revert; dependent allocations replaced via the eviction API (exec chroot keeps old inodes); UI, backup (restored sets start paused) and risk analysis. |
| **07d** | [**Rigger in Norca: Integration and Implementation Plan**](rig-integration.md) | Packaging & Lifecycle | Built; the pack manager was removed on 2026-11-25 | The Rigger library (`rigger/`) in the servers and the CLI (`norca rigger`, the program `rigger`): the layering of the Go modules, hosts, registries (`rigger.norca.io/Registry`), stack operations, UI, and the steps to the removal of the pack manager. |
| **07e** | [**Rigger and the Workbook: Fleet Layers**](rigger-fleet-unification.md) | Packaging & Lifecycle | Built 2026-12-15 to 17 | Settings for all regions and for one, plain files in stacks without a module, evaluation on the servers only. |
| **08** | [**Native Service Discovery, Consul Compat & NATS Event Bridge**](service-discovery-and-event-bridge.md) | Discovery & Eventing | In use. **Withdrawn 2026-12-14:** failover to another region (3.3). **Replaced 2026-10-30:** `norca-natsbridge` (5.2, 6.3), by the system bus (05d) | Native service catalog (`TableServiceRegistrations`), `startup`/`readiness`/`liveness` probes, 5s leader `serviceHealthDamper`, External Services (`address`/`alias`, active probing, TTLs), `SelectByTopology` (`prefer = none\|datacenter\|region`, `min_local`, `overflow_fraction`), and client Consul HTTP/DNS compat (`norca/client/consulcompat/`). |
| **08b** | [**Service Lookups**](service-lookups.md) | Discovery & Eventing | Built 2026-12-06 | A task waits at its start for the healthy instances of a service and gets their addresses (`service_lookup`, `${service.<label>.addresses}`), also between the modules of a stack. |
| **09** | [**Automated, Encrypted Backup & Disaster Recovery**](backup-architecture.md) | Disaster Recovery | In use | Leader-scheduled backups (`norca/norca/backup/`), asymmetric client-side `filippo.io/age` encryption, concurrent S3 multipart and shared-directory destinations, GFS retention & pinning, selective item restore, 2-Person Rule live region rollback (`RequestedBy != ApprovedBy`), and bare-metal `restore-bootstrap`. |
| **09b** | [**Virtual Machines**](vm-runtime.md) | Workloads | Final, approved on 2026-12-29, nothing built, the start waits for a decision | VMs with libvirt, QEMU and KVM inside the allocation: `VirtualMachine` objects, API and CLI, one writer for each disk, snapshots, cold and live moves, the loss of a host, named sources of images, backups in S3, the storage of the hosts, and the order of the phases with their tests |
| **10** | [**Web UI Architecture**](web-ui-architecture.md) | User Interface | In use. **No longer there:** the second UI at `/ui/legacy/` and `windows.bat` (section 6). The UI manages its own region only since 2026-12-18 | Clean-room Ember 6.12 Octane + Tabler SPA (`norca/ui/`), HTTP mounting at `/ui/` (`norca/command/agent/http.go`), strict zero-CDN Content-Security-Policy, adaptive blocking-query polling & SSE event streaming, full operational coverage of all Norca subsystems, and the assets embedded with `bindata_assetfs.go`. |
| **10b** | [**Web UI: Design and Review**](ui-design-review.md) | User Interface | Working document | What the UI shows against the objects, relations and metrics of the API, and proposals for the menu, the dashboard and the detail pages. |
| **12** | [**Clients That Survive a Restore-Bootstrap Resync Themselves**](restore-bootstrap-surviving-clients.md) | Disaster Recovery | Built 2026-12-09 and 10 | No automatic resync without TLS unless enabled; a task that does not stop holds the node `initializing`; operator view and failure modes in section 15: a cluster history `Lineage` in the cluster metadata (new on a restore-bootstrap, kept by a restore of the same cluster); clients report lineage and highest seen index in `Node.Register` / `Node.UpdateStatus`; only a settled leader (consistent reads ready, no restore pending) decides and commits a node resync mark (`NodeResyncRequestType` 120: node `initializing`, allocations lost, node evaluations) before answering; the client confirms, stops its work through the alloc runners (tasks, mounts, CNI, CSI, plugin allocations last), removes its allocation state but keeps node ID, secret, dynamic metadata and plugin state, and registers again; crash and leader-change resume, why the reverted restore generation (C1) is not repeated, security, events, observability, `client.auto_resync` and tests. |
| **13** | [**Code Review Plan**](code-review-plan.md) | Quality | In progress; stages 1 to 6 (B01 to B25) are reviewed | The review of the Go code block by block. Results: [index](code-review/INDEX.md), [fixes and measurements](code-review/FIXES.md). |
| **13b** | [**Scheduler Review Plan**](scheduler-review-plan.md) | Quality | Reviewed 2026-12-22 to 24; open findings are in the index | Placement, reconciliation and the scaling numbers, followed through the packages (SR0 to SR11). |
| **13c** | [**The Old End-to-End Suites**](e2e-scenarios.md) | Quality | Done; `norca/e2e` was removed on 2026-12-27 | Which scenarios of the removed `norca/e2e` were worth writing again. |

---

## 3. Raft State Machine (`MemDB`) & MessageType Extensions

Norca preserves upstream Nomad v1.6.5 Raft wire compatibility while utilizing dedicated Raft `MessageType` IDs and `MemDB` tables gated by `ServersMeetMinimumNorcaVersion` (`0.1.0` in `norca/norca/norca_features.go`).

### 3.1 Key Norca Raft MessageTypes (`norca/norca/structs/structs.go`)

| MessageType Constant | ID | Subsystem | Purpose |
| :--- | :--- | :--- | :--- |
| `NamespaceUpsertRequestType` / `Delete` | `64` / `65` | Multi-Tenancy | Create, update, or delete cluster namespaces (`namespaces`). |
| `QuotaSpecUpsertRequestType` / `Delete` | `66` / `67` | Resource Quotas | Persist or remove `QuotaSpec` definitions (`quota_specs`). |
| `AdmissionPolicyUpsertRequestType` / `Delete` | `70` / `71` | Admission Control | Persist or remove CEL and Webhook `AdmissionPolicy` specifications (`admission_policies`). |
| `AllocEvictRequestType` | `74` | Disruption Budgets | Atomic FSM check-and-evict enforcing task group `DisruptionBudget`. |
| `BackupUpsertRequestType` / `Delete` | `78` / `79` | Backups | Record backup manifests, destination statuses, and pin flags (`backup_status`). |
| `BackupRestoreUpsertRequestType` | `80` | Backups | Track pending two-person full region restore requests and approvals (`backup_restores`). |
| `ObjectKindUpsertRequestType` / `Delete` | `82` / `83` | Custom Objects | Register or delete `ObjectKind` (CRD) schemas, CEL rules, and webhook SHA-256 digests (`object_kinds`). |
| `CustomObjectUpsertRequestType` / `Delete` | `84` / `85` | Custom Objects | Create/update `CustomObject` spec, status, finalizers, or delete (`custom_objects`). |
| `CustomObjectEventsRequestType` | `86` | Custom Objects | Emit batch lifecycle and controller events for custom objects. |
| `ObjectGCRequestType` | `87` | Custom Objects | Execute cascading garbage collection batch deletes and owner-reference patches. |
| `MTLSRootsUpsertRequestType` | `97` | Native mTLS | Commit rotated/active ECDSA P-256 CA roots (`mtls_roots`). |
| `ServiceIntentionUpsertRequestType` / `Delete` | `98` / `99` | Native mTLS | Persist L4/L7 SPIFFE `ServiceIntention` authorization rules (`service_intentions`). |
| `NetworkPolicyUpsertRequestType` / `Delete` | `101` / `102` | Network Security | Persist namespace-scoped `NetworkPolicy` specifications (`network_policies`). |
| `AdminNetworkPolicyUpsertRequestType` / `Delete` | `103` / `104` | Network Security | Persist cluster-wide `AdminNetworkPolicy` guardrails (`admin_network_policies`). |
| `SecretStoreBlobsUpsertRequestType` / `Delete` | `105` / `106` | Secret Store | Persist or delete raw `uBixVault` storage entries (`secret_store_blobs`). |
| `SealConfigUpsertRequestType` / `RewrapDone` | `107` / `108` | Server Seal | Persist `SealConfig` (`shares` or `aead`) and complete root key rewrapping (`seal_config`). |
| `SecretApplyRequestType` / `Purge` | `109` / `110` | Secret Store | Atomic batch commit of secret metadata (`secrets`) and `uBixVault` blobs (`secret_store_blobs`). |
| `SecretEngineApplyRequestType` / `Purge` | `112` / `113` | Dynamic Secrets | Create, update or remove the secret engines of a namespace (`secret_engines`). |
| `SecretLeaseApplyRequestType` / `Purge` | `114` / `115` | Dynamic Secrets | Write or remove the leases of credentials, never the credentials (`secret_leases`). |
| `CertificateAuthoritiesUpsertRequestType` | `117` | Certificates | Write the issuing CAs of the built-in certificate issuer (`certificate_authorities`). |
| `RestorePendingRequestType` / `RestoreReconcile` | `118` / `119` | Backups | Mark a restore that is about to replace the state, and reconcile the clients with the restored state. |
| `NodeResyncRequestType` | `120` | Backups | Mark that a client resyncs with this cluster after a restore-bootstrap. |
| `RiggerOperationWriteRequestType` | `121` | Rigger | Write an operation of a stack together with the record of the stack (`rigger_stack_records`). |
| `MTLSLinkCAUpsertRequestType` / `Install` | `122` / `123` | Region Links | Write the link CA of the region after a request, a re-encryption of its keys or an install (`mtls_link_ca`). |
| `PeriodicLaunchSkipRequestType` | `124` | Periodic Jobs | Record a launch that was skipped because an instance of the job ran. |
