<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Norca Technical Architecture & Design Reference

Norca (`v0.1.0`) is an independent, clean-room, MPL-2.0 licensed distributed orchestrator forked from HashiCorp Nomad `v1.6.5` (the final MPL-2.0 release), retaining wire and API compatibility (`1.6.5`) while introducing a comprehensive cloud-native control plane in a single zero-external-dependency binary (`norca`).

This directory contains the authoritative technical architecture and implementation design documents for each functional domain introduced in Norca. Every document maps architectural concepts directly to the implementation in `norca/`, including Raft FSM message types, `MemDB` schemas, cryptographic envelopes, mathematical models, HCL specifications, and CLI/HTTP interfaces.

---

## 1. System Architecture Overview

```
+---------------------------------------------------------------------------------------------------+
|                                      NORCA UNIFIED BINARY (norca)                                 |
|                                                                                                   |
|  +-----------------------------+  +-----------------------------+  +---------------------------+  |
|  |   CLI & Integrated Pack     |  |    Dual Embedded Web UI     |  |  Controller/Operator SDK  |  |
|  | (norca pack, OCI, Cosign,   |  |  (/ui/ Modern Ember+Tabler  |  | (norca/controller Informer|  |
|  |  offline bundles, releases) |  |   /ui/legacy/ Transition)   |  |  WorkQueue, Leader Lease) |  |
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
|  | - Embedded uBixVault KV2 |  | - Multi-Region & Var Quotas +   |  | - CustomObjects, Status,  |  |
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
|  | - Serf WAN gossip mesh (:4648) & Yamux-pooled cross-region RPC forwarding (:4647)           |  |
|  | - Scheduled multi-destination backups (S3 + Directory), `age` encryption, 2-Person Restore  |  |
|  +----------------------------------------------+----------------------------------------------+  |
+-------------------------------------------------|-------------------------------------------------+
                                                  |
          +---------------------------------------+---------------------------------------+
          | Client RPC & Task Hooks                                                       | SSE (/v1/event/stream)
          v                                                                               v
+---------------------------------------------------+           +-----------------------------------+
|                NORCA CLIENT NODE                  |           |         norca-natsbridge          |
| - Atomic symlink-safe secret delivery (OpenRoot)  |           | - Exact-index SSE consumer        |
| - Local Vault-compat (:8250) & Consul-compat HTTP |           | - CAS VariableCheckpointer        |
| - Ephemeral P-256 mTLS keys & file-based Envoy xDS|           | - NATS Core / JetStream publisher |
| - Kernel nftables L3/L4 policy enforcement        |           |   with Nats-Msg-Id deduplication  |
+---------------------------------------------------+           +-----------------------------------+
```

---

## 2. Design Documents by Functional Domain

| # | Document | Domain | Core Subsystems & Source Packages Covered |
| :--- | :--- | :--- | :--- |
| **01** | [**Raft Consensus, Serf Gossip & Cross-Region Architecture**](raft-topology-and-cross-region.md) | Consensus & Topology | Port `4647` byte multiplexer (`RpcNomad`, `RpcRaft`, `RpcTLS`, `RpcStreaming`, `RpcMultiplexV2`), cryptographic regional Raft isolation (`validateRaftTLS`), `region > datacenter` (1 DC = 1 AZ) quorum sizing, Serf WAN mesh (`:4648`), cross-region RPC forwarding, and multiregion deployment watchers. |
| **01b** | [**Global State Across Regions: a Movable Authority, then a Global Raft**](global-state-across-regions.md) | Consensus & Topology | Plan (2026-11-16), not built: what the authoritative region holds today and what a loss of it means; A: global custom object kinds replicated as read-only copies, a replicated authority record with epochs, `operator authority promote` with the demotion, report and backup of the old authority, the tenants' network isolation in every region, the mTLS trust domain pinned; B: a Raft group of its own for the global data with voters spread over regions and a witness region, fed into each region's copies by a local member; phases and open decisions. |
| **01c** | [**Cross-Region Communication Today (internal, Hungarian)**](cross-region-communication-today.md) | Consensus & Topology | Internal note (2026-11-26, in Hungarian), not a plan: the two channels between regions (Serf WAN 4648, RPC 4647), what is replicated (ACL data and namespaces/node pools/quotas only with ACLs, `replicate = true` secrets, workload mTLS roots), what is forwarded on request, what never crosses; the agent certificate model, the port matrix and network layouts, several datacenters in one region; the findings of the multiregion review and a proposed order, postponed until the global state plan is reworked. |
| **01d** | [**Multi-Region Jobs: Regions Pull the Job, a Chain of Gates Orders the Rollout**](multiregion-chained-rollout.md) | Consensus & Topology | **Withdrawn 2026-12-04** (replaced by 01e: jobs are single-region). Was: proposal (2026-11-26), not built: replaces the server-driven multi-region rollout; each region renders and registers its own copy (phase 1: client fan-out from the CLI and Rigger; phase 2: a replicated global `MultiregionJob` kind with a per-region controller), a per-region `after` gate that reads only its predecessors through a read-only `Deployment.GateStatus` RPC, a rollout identity across per-region job versions, failure cancelling down the graph with no cross-region writes, `strategy { max_parallel, on_failure }` and the `blocked` hold dropped, region-local operator overrides, stop/purge and Rigger uninstall in every region, tests, lab case and phases; 6 open decisions. |
| **01e** | [**Jobs Are Single-Region; an Approval Gate Holds a Deployment**](single-region-jobs-approval-gate.md) | Consensus & Topology | **Built 2026-12-05** (phase 1 removal norca a4196d4ce, phase 2 approval gate norca 342f4b444; deployer, docs and lab case `gate` merged). Plan (2026-12-04), decisions taken: multi-region jobs removed as a concept (the `multiregion` block, the submission fan-out, the peer deployment watcher, `blocked`/`unblocking`, `job stop -global`, the multi-region parts of the CLI, Rigger, the autoscaler and the UI; the deferred Rigger multi-region install withdrawn); no tool or document orders a rollout across regions; a region-local approval gate (`gate { approval = true }`): deployments of submitted versions start `pending` and wait for `deployment run` (approve) or `deployment fail` (reject, back to the previous version); reverts, release rollbacks, atomic restores and the deployer heal are not gated (a mark on the job version, not set when the spec equals a stable version); a release ends at the gate (post hooks with a gated job refused); the deployer's GitOps phase `AwaitingApproval`; gate events; no upgrade path (no released version); phase 1 removal, phase 2 gate. |
| **02** | [**Built-in Secret Store & Cryptographic Seal Architecture**](secret-store-and-seal-architecture.md) | Secrets & Cryptography | Server seal (`seal.Shares` Shamir over $\text{GF}(2^8)$ & `seal.AEAD`), sibling root key wrapping (`encrypter_seal.go`), embedded `uBixVault` KV v2 over Raft (`norca/secretstore`), fail-closed two-phase audit logging, conservative glob delegation (`AllowSecretGrant`), local Vault-compat shim (`:8250`), and symlink-safe `os.OpenRoot` task delivery. |
| **03** | [**Native mTLS PKI, SPIFFE Identity & Network Security**](native-mtls-and-network-security.md) | Zero-Trust Networking | Built-in ECDSA P-256 Root CA (`mtls_ca.go`), keyring-encrypted CA signing keys, cross-region trust bundle federation, client-side ephemeral CSR flow, SPIFFE ID issuance, file-based Envoy xDS (`sidecar`/`gateway`), 3-bit specificity Service Intentions, and two-tier kernel `nftables` microsegmentation (`AdminNetworkPolicy` & `NetworkPolicy`). |
| **04** | [**Admission Control (CEL & Webhooks) & Resource Quotas**](admission-control-and-quotas.md) | Governance & Policy | 5-phase admission pipeline (`norca/norca/admission/`), built-in mutators, external RFC 6902 Mutating & Validating HTTP Webhooks (fail-closed default), sandboxed Google CEL (`cel-go`) with cost/timeout limits, `crd-schema` JSON Schema validation, Cosign signature verification, multi-region Resource Quotas, LimitRanges (`task_defaults`/`task_max`), and Variables byte quotas. |
| **05** | [**Advanced Scheduling, Built-in Autoscaler & Disruption Budgets**](scheduling-autoscaling-and-disruption.md) | Scheduling & Scaling | Cross-job affinity & anti-affinity (`colocate`/`separate` in `norca/scheduler/alloc_affinity.go`), incremental `planNodeFingerprint` evaluation, `${node.datacenter}` spread, leader-embedded Horizontal Autoscaler (`norca/norca/autoscaler/`, 30-bucket ring buffer, `target-value`/`threshold`/`fixed-value` strategies, quota capping), and transactional Disruption Budgets (`Alloc.Evict` & `NodeDrainer`). |
| **05b** | [**Horizontal Autoscaling on Application Metrics**](dynamic-application-autoscaling.md) | App-Level Scaling | Decided design (2026-11-12), not built: which part comes from which built feature (built-in autoscaler, usage report on the system bus, metrics store, custom object scaling), task metrics from a loopback endpoint (`metrics` block) and later a `metrics.json` file, operator-reported metrics on the application's internal state (the policy decides), the datacenter / region / node scaling interplay and its problems, the `backlog` strategy with scale from zero, the decision model fixes (desired / running / observed, settle rule), build order and decisions. Code findings: [application-scaling-review-report.md](application-scaling-review-report.md). |
| **05c** | [**Embedded 30-Day Metrics Storage (`tstorage` Integration)**](internal-metrics-storage-tstorage.md) | Internal TSDB | Zero-Raft-impact 30-day historical metrics engine based on `nakabonne/tstorage` (Apache-2.0): Gorilla (delta-of-delta + XOR) compressed 6h disk partitions, cross-platform Unix/Windows `mmap` abstraction, non-blocking 30s batch ingestion, `max_series` / `max_disk_size` guards, autoscaler ring-buffer warmup seeding, and Web UI historical range queries. |
| **05d** | [**Embedded NATS System Bus**](embedded-nats-system-bus.md) | Messaging & Telemetry | nats-server with JetStream embedded in the servers (`ports.bus` 4649, routes from Serf, gateways between regions), Norca-state authentication (node secret, ACL `bus` block), in-agent event publishing and pack registry syncs replacing `norca-natsbridge`, the Consul KV bucket of the compat API, the telemetry stream of the metrics store, limits and phasing out the bridge. |
| **06** | [**Custom Objects (CRDs) & Go Operator Framework**](custom-objects-and-operator-framework.md) | Extensibility & Operators | `ObjectKind` definitions, Draft 2020-12 JSON Schema validation (`norca/norca/objectschema/`), CEL validation & transition rules (`self`, `oldSelf`), in-place CEL schema migrations (`merge`/`omit`), `spec`/`status` subresource separation, finalizers, 3-mode cascading Garbage Collection (`norca/norca/objectgc/`), and the `norca/controller` Go Operator SDK. |
| **07** | [**Integrated Package Manager & Server-Side Releases**](package-manager-and-releases.md) | Packaging & Lifecycle (replaced by Rigger, 2026-11-25) | Unified `norca pack` CLI (`norca/pack/`), first-class `packs.norca.io/Release` Raft state, 8-stage topological resource planner (Namespaces -> Quotas -> ACLs -> Variables -> ObjectKinds -> Admission -> CustomObjects -> Jobs), lifecycle hooks, atomic rollbacks, SHA-256 drift detection, OCI registries, `pack.lock`, and air-gapped bundles. |
| **07b** | [**Server-Side Pack Registry, App Catalog & Schema-Driven UI**](pack-registry-and-ui-catalog.md) | UI Package Management (replaced by Rigger, 2026-11-25) | Gap analysis and design for cluster-wide `packs.norca.io/Registry` management, `/v1/packs` application catalog, server-side template rendering & plan preview (`/deploy-pack`), and the multi-tab `UIFormSchema` (`x-ui-tabs`, `x-ui-widget`, `x-ui-show-if`, live cluster pickers, and secret field isolation). |
| **07c** | [**Pack Types: HCL Packs and Debian Host Packages**](deb-packs-and-host-packages.md) | Packaging & Nodes (parked draft; continues, if at all, as a resource kind of Rigger) | `type = "hcl"|"deb"` in `metadata.hcl`; `deb` packs declare per-platform `.deb` closures (OCI/HTTPS, sha256, cosign) rendered to a `host-package` resource; built-in kinds `HostPackageSet`, `HostPackageRollout`, `NodeHostPackages`; client pull model (`client/hostpkg`, bolt ledger, simulate-then-install, `apt-mark hold`), `dpkg`/`pkg.deb.*` fingerprints, `debversion` constraint operator; wave rollouts with health gate and revert; dependent allocations replaced via the eviction API (exec chroot keeps old inodes); UI, backup (restored sets start paused) and risk analysis. |
| **07d** | [**Rig in Norca: Integration and Implementation Plan**](rig-integration.md) | Packaging & Lifecycle (plan) | Plan (2026-11-18), not built: the Rig library (`norca-rig`) embedded in the server; decisions (`DecodeJob` exported from `jobspec2`, both the standalone and the embedded way, stacks evaluated on the server, `norca rig` commands and the `rig` program from one command package, Rig's fetcher); the layering of the Go modules; steps: decoders, hosts in the server, release API fields, `rig.norca.io/Registry`, the `Rig` RPC with stack operations, UI, deployer and registry merges, the lab, then the removal of the pack manager; both package managers side by side until then. |
| **08** | [**Native Service Discovery, Consul Compat & NATS Event Bridge**](service-discovery-and-event-bridge.md) | Discovery & Eventing | Native service catalog (`TableServiceRegistrations`), `startup`/`readiness`/`liveness` probes, 5s leader `serviceHealthDamper`, External Services (`address`/`alias`, active probing, TTLs), `SelectByTopology` (`prefer = none\|datacenter\|region`, `min_local`, `overflow_fraction`) & cross-region `failover`, client Consul HTTP/DNS compat (`norca/client/consulcompat/`), and `norca-natsbridge` (`norca/natsbridge/`). |
| **09** | [**Automated, Encrypted Backup & Disaster Recovery**](backup-architecture.md) | Disaster Recovery | Leader-scheduled backups (`norca/norca/backup/`), asymmetric client-side `filippo.io/age` encryption, concurrent S3 multipart and shared-directory destinations, GFS retention & pinning, selective item restore, 2-Person Rule live region rollback (`RequestedBy != ApprovedBy`), and bare-metal `restore-bootstrap`. |
| **10** | [**Web UI Architecture & Dual-UI Embedding Pipeline**](web-ui-architecture.md) | User Interface | Clean-room Ember 6.12 Octane + Tabler SPA (`norca/ui/`), dual `/ui/` and `/ui/legacy/` HTTP mounting (`norca/command/agent/http.go`), strict zero-CDN Content-Security-Policy, adaptive blocking-query polling & SSE event streaming, full operational coverage of all Norca subsystems, and the Linux/Windows (`windows.bat`) `bindata_assetfs.go` build pipeline. |
| **11** | [**HashiCorp Patents and Norca: a Technical Claim Mapping (internal, Hungarian)**](patent-review-2026-11-26.md) | Legal & Licensing | Internal note (2026-11-26, in Hungarian), not a legal opinion: HashiCorp's patents (now IBM's) compared claim element by element with Norca, Rigger, norca-deployer and norca-platform; high: multiregion jobs vs US11847498B2/US12340250B2 (own code, no MPL cover; Nomad 0.12 beta as a validity angle) and Rigger stack ordering vs the pending Terraform Stacks application; medium: Rigger registry, the pending lifecycle continuations; guardrails for future features, side findings (deployer LICENSE) and proposed next steps. |
| **12** | [**Clients That Survive a Restore-Bootstrap Resync Themselves**](restore-bootstrap-surviving-clients.md) | Disaster Recovery | Design (2026-12-05), not built, direction (variant a) and all 12 questions decided 2026-12-05 (no automatic resync without TLS unless enabled; a task that does not stop holds the node `initializing`); operator view and failure modes in section 15: a cluster history `Lineage` in the cluster metadata (new on a restore-bootstrap, kept by a restore of the same cluster); clients report lineage and highest seen index in `Node.Register` / `Node.UpdateStatus`; only a settled leader (consistent reads ready, no restore pending) decides and commits a node resync mark (`NodeResyncRequestType` 120: node `initializing`, allocations lost, node evaluations) before answering; the client confirms, stops its work through the alloc runners (tasks, mounts, CNI, CSI, plugin allocations last), removes its allocation state but keeps node ID, secret, dynamic metadata and plugin state, and registers again; crash and leader-change resume, why the reverted restore generation (C1) is not repeated, security, events, observability, `client.auto_resync`, tests and a `gate` lab step; 12 open questions with proposals. |

---

## 3. Raft State Machine (`MemDB`) & MessageType Extensions

Norca preserves upstream Nomad v1.6.5 Raft wire compatibility while utilizing dedicated Raft `MessageType` IDs and `MemDB` tables gated by `ServersMeetMinimumNorcaVersion` (`0.1.0` in `norca/norca/norca_features.go`).

### 3.1 Key Norca Raft MessageTypes (`norca/norca/structs/structs.go`)

| MessageType Constant | ID | Subsystem | Purpose |
| :--- | :--- | :--- | :--- |
| `NamespaceUpsertRequestType` / `Delete` | `64` / `65` | Multi-Tenancy | Create, update, or delete cluster namespaces (`namespaces`). |
| `QuotaSpecUpsertRequestType` / `Delete` | `66` / `67` | Resource Quotas | Persist or remove multi-region `QuotaSpec` definitions (`quotas`). |
| `AdmissionPolicyUpsertRequestType` / `Delete` | `70` / `71` | Admission Control | Persist or remove CEL and Webhook `AdmissionPolicy` specifications (`admission_policies`). |
| `AllocEvictRequestType` | `74` | Disruption Budgets | Atomic FSM check-and-evict enforcing task group `DisruptionBudget`. |
| `BackupUpsertRequestType` / `Delete` | `78` / `79` | Backups | Record backup manifests, destination statuses, and pin flags (`backups`). |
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

