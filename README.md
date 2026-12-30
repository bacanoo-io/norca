# Norca

## About Norca

An independent, open source workload scheduler and orchestrator built on the HashiCorp Nomad v1.6.5 source code (MPL 2.0), with its own extensions: a built-in autoscaler, namespace quotas, admission policies, backup and restore, service discovery and native mTLS without Consul, links between regions, package management, a deployer and a new web UI.

> [!IMPORTANT]
> **Norca is not a drop-in replacement for Nomad.** It started from the Nomad v1.6.5 source. Its HTTP API grew out of the Nomad 1.6.5 API and many endpoints keep that shape, but it is Norca's own API, extended and changed; clients and tools written for the Nomad API are not tested with Norca. The rest is Norca's own too: the binary and CLI are `norca`, the environment variables are `NORCA_*` (also the ones injected into workloads), job files use the `.norca.hcl` suffix, the built-in DNS and the TLS and mTLS names use the `.norca` domain, and the many additions change behaviour and configuration. An existing Nomad cluster, its job files, certificates and configuration cannot be switched to Norca without changes, and Norca makes no promise of compatibility with future Nomad releases.

**This project is not a product of HashiCorp or IBM and is not affiliated with, endorsed by or sponsored by them.** "Nomad", "Consul", "Vault" and "HashiCorp" are trademarks of their respective owners; they appear here only to describe the origin of the code and the software Norca works with. All other product names mentioned here (for example Kubernetes, Envoy, NATS, Traefik and Prometheus) are trademarks of their respective owners.

**Note on internal identifiers:** because the code grew out of Nomad 1.6.5, and to allow gradual refactoring, technical identifiers in the code and its interfaces may still contain `nomad`: type and function names, CLI flags, HCL and JSON configuration parameters, HTTP API endpoints and metric names. They are technical names inherited from that code base and do not imply any association with HashiCorp, Inc. or IBM.


## Project status

| Status | Description | Note |
| --- | --- | --- |
| Alpha | Early, fast iteration on the main modules | The design, the documentation and the implementation are not final and may change. |
| Alpha, first checkpoint | The state of `main` with the tag [`checkpoint-0.3.0-1`](https://github.com/bacanoo-io/norca/tree/checkpoint-0.3.0-1). It is a mark, not a release. | The full lab run on it passed on 2026-12-29: 40 of 40 cases, 3,872 checks, none failed. The areas are listed below. |

### The lab and how Norca is tested

The lab has 11 Hyper-V virtual machines, ten with Debian 12 and one with Alpine Linux, each with 2 vCPUs and 2 GB of memory. They stand for up to three regions with three datacenters each, and the cluster traffic has a private network of its own. A case installs its own cluster on one to nine of these machines with `norca-deployer`, from a plan as a user would write it. It then checks the result through the CLI, the HTTP API, the event stream and the state of the machines.

| Method | What it does |
| --- | --- |
| CI on every pull request | License checks, builds for Linux and Windows, `go vet`, the unit tests that need neither root nor Docker, Consul or Vault, and the tests of the `exec` and `raw_exec` drivers in a container. The other integration suites do not run in CI (see [CONTRIBUTING.md](CONTRIBUTING.md)). |
| Kernel tests | The tests that need root and a real kernel (cgroups, the `exec`, `java` and `raw_exec` drivers, the sandbox of artifact downloads) run in a lab machine. |
| Cluster cases | A cluster is installed, used and checked from the outside, with real jobs, drivers, certificates and tokens. |
| Second apply | Most cases apply the same plan again. The deployer must find nothing to change and must not restart an agent. |
| Failure tests | Machines are powered off hard, leaders are stopped, the network between nodes is cut, and agents restart while tasks run. The case checks what goes on, what moves and what comes back. |
| Refusals | Plans, jobs and requests that must be refused are sent too, and the case checks the reason in the answer. |
| Regression tests | A fixed defect gets a test that fails without the fix, where a test can show it. |

The run of the checkpoint covered these areas:

| Area | What was tested |
| --- | --- |
| Clusters | Installation, adding, replacing and removing servers and clients, server roles, several datacenters, separate regions and the links between them, drain on shutdown |
| Scheduling | The scheduler, placement, batch jobs, the rebalancer, the approval gate, application autoscaling, node groups and node scaling |
| Workloads | The `exec`, `raw_exec` and Docker drivers, logs, CSI volumes with their snapshots, migration of data between nodes, the libvirt setup of the deployer |
| Network and services | Service discovery with and without Consul, service lookups, native mTLS, DNS, load balancers, Traefik, ACME certificates |
| Operations | Backup, restore and failover, metrics, logs and traces, Rigger modules and stacks, GitOps, operators and dynamic secrets, ACL tokens and policies |
| Platforms | Debian 12 and Alpine Linux |

The lab does not cover Windows nodes, machines of a cloud provider, large clusters or load over several days.

## Documentation

The documentation lives in its own repository, [bacanoo-io/norca-doc](https://github.com/bacanoo-io/norca-doc) (a Hugo site): introduction and compatibility, getting started, the Norca features with examples, configuration and diagrams, the job specification, agent configuration, CLI and HTTP API reference, operations, security, and the design documents with their status.

The reference pages adapt the Nomad v1.6.5 documentation text (MPL 2.0, with attribution; see the NOTICE file of norca-doc). This repository kept that text as a reference in `norca/website/content/` until 2026-11-27; every relevant page is in norca-doc, and the text remains in the history of this repository.

## Origin

| Component | Based on | Commit | License |
| --- | --- | --- | --- |
| `norca/` | HashiCorp Nomad v1.6.5 | `a7cfff372cd52b02232a02bd3ffb5e5d35f88a0f` | MPL 2.0 |
| `norca/pack/` (removed; in the git history) | HashiCorp Nomad Pack v0.4.2 | `cd4d2a41c22adba1350b8d5da63252f2dde33262` | MPL 2.0 |
| `norca/norca/autoscaler/` | HashiCorp Nomad Autoscaler v0.6.0 | `a24707db8f2abd3ee74ce0cb5cc0d2b699d2cace` | MPL 2.0 |
| `norca/drivers/exec2/` | HashiCorp nomad-driver-exec2 v0.1.1 | `806e1aa12b9549addd9babbf17400e953acd3c3e` | MPL 2.0 |
| `norca/secretstore/ubix/` | uBixVault v1.5.0 | `817554750c2ccd2dd9a8ac072615630ade05b025` | BSD-3-Clause |
| `norca/internal/tstorage/` | tstorage v0.3.6, with parts of go-tsz | tag `v0.3.6` | Apache-2.0 AND BSD-2-Clause |

The Raft library is [bacanoo-io/raft](https://github.com/bacanoo-io/raft), a fork of hashicorp/raft v1.8.0 (MPL 2.0), used as a Go module. The database of the Raft log and the client state is [bacanoo-io/badger](https://github.com/bacanoo-io/badger), a fork of dgraph-io/badger v4.9.6 (Apache 2.0), also used as a module. The filters of the API are read by [bacanoo-io/go-bexpr](https://github.com/bacanoo-io/go-bexpr), a fork of hashicorp/go-bexpr v0.1.16 (MPL 2.0), used as a module too.

**Why v1.6.5 is MPL 2.0.** HashiCorp announced its license change on 2023-08-10, but the release/1.6.x branch stayed under MPL 2.0 until 2024-01-02 (upstream commit `7a2f26e`, merged after v1.6.5). v1.6.5 (2023-12-13) is the last release tagged with an MPL 2.0 `LICENSE`. As an extra precaution the imported git history stops at `8495495ba` (2023-08-09); the later 1.6.x changes up to v1.6.5 are in the import commit.

**The 45 left-out files.** 45 files of the v1.6.5 tag carried a `BUSL-1.1` header although the tag's `LICENSE` is MPL 2.0. They were left out of the import and reimplemented independently. The procedure and the similarity audit that checks the result are described in [CLEAN_ROOM.md](CLEAN_ROOM.md); the latest result is in [clean-room-result/](clean-room-result/).

Nomad Pack was imported with its full git history, later moved into `norca/pack/` and then removed; its original commits remain in the history. This project contains no code from HashiCorp releases published under BSL 1.1. Details: [licence and attribution](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/introduction/license.md).

## Usage

Norca is a single binary, `norca`, which runs both the agent and the CLI. Build it from the `norca/` directory (Go module `github.com/bacanoo-io/norca/norca`):

```shell
cd norca
make dev                  # writes bin/norca and copies it to $GOBIN
# or: go build -o norca .
```

```shell
norca agent -dev          # start a development agent
norca job init            # write an example job file
norca job run example.norca.hcl
norca version             # Norca v0.3.0
```

Step-by-step deployment examples (development agent, single node, three nodes, multi region): [example/](example/README.md).

### Packages

`norca rigger` is Rigger, the package manager of Norca; the standalone `rigger` program has the same commands. It installs modules (packages written in typed HCL) and stacks (several modules with their values) as releases, with versions, registries, a lock file and signatures. The operations modules (NATS, RustFS as the backup store, Consul, the LoadBalancer operator) live in the [Norca registry](https://github.com/bacanoo-io/norca-registry), and the [global registry](https://github.com/bacanoo-io/norca-global-registry) lists them as `norca/<name>`. A stack names a module by that source:

```hcl
# stack.hcl
rigger {
  name = "platform"
}

module "bus" {
  source  = "norca/nats"
  version = "~> 2.0"
}
```

```shell
norca rigger stack sync .                      # resolve the versions, fetch and verify the modules, write rigger.lock.hcl
norca rigger stack apply .                     # install the releases of the stack
norca rigger install ./my-module -name web     # one release of a module in a directory
```

See [rigger/README.md](rigger/README.md), the language by example in [rigger/examples/](rigger/examples/README.md), and the [deployment examples](example/README.md#the-module-registry).

The `consul` module installs the official Consul release, which this project does not distribute. Consul is licensed under BSL 1.1, which you accept at install. If you offer Norca with Consul to third parties as a service, check the BSL Additional Use Grant yourself.

### The `nomad` alias

A copy of the binary, or a symlink to it, named `nomad` (`nomad.exe` on Windows) behaves exactly like `norca`: the CLI does not look at the name it was started under. Norca's commands and flags are its own, so scripts written for the Nomad CLI may need changes. No such alias is shipped or installed; create it yourself if you need it, for example `ln -s "$(command -v norca)" /usr/local/bin/nomad`. Help and usage texts always say `norca`.

### Environment variables

The CLI and the API client read their settings from `NORCA_*` environment variables:

| Variable | Meaning |
| --- | --- |
| `NORCA_ADDR` | Address of the HTTP API, default `http://127.0.0.1:4646` |
| `NORCA_TOKEN` | ACL token secret ID |
| `NORCA_REGION` | Region the commands are for. It must be the region of the agent at `NORCA_ADDR`, because no request is forwarded to another region |
| `NORCA_NAMESPACE` | Target namespace |
| `NORCA_HTTP_AUTH` | HTTP basic auth, `user:password` |
| `NORCA_CACERT`, `NORCA_CAPATH` | CA certificate file or directory |
| `NORCA_CLIENT_CERT`, `NORCA_CLIENT_KEY` | Client certificate and key for mTLS |
| `NORCA_TLS_SERVER_NAME` | SNI server name |
| `NORCA_SKIP_VERIFY` | Skip TLS verification |
| `NORCA_CLI_NO_COLOR`, `NORCA_CLI_FORCE_COLOR` | Disable or force colored output |

Command-line flags take precedence. The variables injected into workloads (`NORCA_ALLOC_ID`, `NORCA_TASK_DIR`, ...) and the jobspec variable prefix `NORCA_VAR_` use the same prefix.

`norca rigger` talks to the cluster of `NORCA_ADDR` and `NORCA_TOKEN` and reads its own settings from `RIGGER_*` variables: `RIGGER_VAR_<name>` (the value of a variable) and `RIGGER_GIT_*` and `RIGGER_OCI_*` (the credentials of git and OCI sources). See `norca rigger help` and [rigger/README.md](rigger/README.md).

## Feature status

"Implemented" means the feature is in the code and can be used; the others are being built or are postponed. The whole project is alpha. The details, phases and design of each feature are in the linked documents.

State of 2026-12-30. Every region is its own cluster: jobs, service discovery and mTLS stay in their region, and region links connect services of regions that choose to. A review of the Norca-specific code in November 2026 found about 150 defects; the fixes of those that needed no design decision are on `main` since 2026-11-17, each with a regression test. The fixes of further defects found later are listed in [FURTHER_FIXES.md](FURTHER_FIXES.md).

| Feature | Status | Design |
| --- | --- | --- |
| Nomad v1.6.5 core features, without multi-region jobs and federation | Implemented (alpha) | – |
| Dependency updates (Go 1.27, gRPC 1.84, security fixes of dependencies) | Implemented (alpha) | [development plan][plan] |
| Storage: Raft log and client state on Badger, BoltDB kept as an option | Implemented (alpha) | [storage update][storage] |
| Built-in autoscaler (on by default) | Implemented (alpha) | [development plan][plan] |
| Autoscaling on application metrics | Implemented (alpha) | [application autoscaling plan][appscale] |
| Built-in metrics store (every server keeps the history of the CPU and memory of task groups and nodes, of the capacity of the cluster, of the scheduler, Raft and the system bus in an embedded time-series store; kept for 30 days, and for 7 days for nodes and servers, unless set otherwise; used by the autoscaler and the charts of the web UI, and readable over the HTTP API; needs no Prometheus; on by default) | Implemented (alpha) | [metrics store](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/configuration/metrics_store.md) |
| OpenTelemetry (every agent sends metrics, traces and logs over OTLP/gRPC, and the leader the events of the cluster; traces of API and RPC requests, of scheduling, of Raft and of the phases of an allocation; TLS and mTLS; off until the `otlp` block is set, logs and events have a switch of their own; Prometheus output stays as an option) | Implemented (alpha) | [OpenTelemetry](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/operations/opentelemetry.md) |
| Audit records (the server that handles an operator write call logs the operation, its parameters and the result, also when it was refused, and with ACLs who made it; covers for example Raft peers, the scheduler configuration, keys, backups and node drains; never a secret; always on, in the log of the server) | Implemented (alpha) | [audit records](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/operations/audit-log.md) |
| Rebalancer (drains an underused node of a fragmented node pool so that free capacity gathers on fewer nodes; targets checked and scored as the scheduler does, a limit on what an allocation may give up of its preferences, a report of replacements that changed datacenter, a trigger for blocked work, moves of one allocation; job opt-in, dry run, status, manual moves of a node; off by default) | Implemented (alpha) | [rebalancer](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/rebalancer.md) |
| Node scaling (node groups, the `norca-nodescaler` operator, node identity with `norca-join`; mock and docker providers for labs) | Implemented (alpha), phases 0–4 | [cluster scaling plan][nodes] |
| Node scaling: cloud providers (Hetzner Cloud, Scaleway, AWS, GCP) | Postponed | [cluster scaling plan][nodes] |
| Namespace quotas | Implemented (alpha) | [specification, item 1][spec] |
| Dynamic admission control (CEL policies, webhooks) | Implemented (alpha) | [specification, item 2][spec] |
| Event stream: Variables topic, resumable subscriptions | Implemented (alpha) | [specification, item 3][spec] |
| Cross-job affinity (`colocate`, `separate`) | Implemented (alpha) | [specification, item 4][spec] |
| Disruption budget | Implemented (alpha) | [specification, item 5][spec] |
| Health check roles (startup, readiness, liveness) | Implemented (alpha) | [specification, item 6][spec] |
| Network rules, levels A and B | Implemented (alpha) | [specification, item 7][spec] |
| Operator framework (custom objects, controller SDK, lifecycle, web UI) | Implemented (alpha), phases 1–4 | [specification, item 8][spec] |
| Certificates as objects (`Certificate`, `CertificateIssuer`; a built-in issuer and ACME through the `norca-acme` operator, HTTP-01 and DNS-01) | Implemented (alpha) | [certificates](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/certificates.md), [ACME](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/certificates-acme.md) |
| CSI snapshots on a schedule (`VolumeSnapshotSchedule`) | Implemented (alpha) | [volume snapshot schedules](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/volume-snapshot-schedules.md) |
| CSI volumes kept as declared (`CSIVolumeRequest`) | Implemented (alpha) | [CSI volume requests](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/csi-volume-requests.md) |
| Tenants (a namespace with its quota, roles, network isolation and allow lists as one object) | Implemented (alpha), in every region on its own | [tenants](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/tenants/_index.md) |
| DNS records that follow the cluster (`DNSRecord`, the `norca-dns` operator; `rfc2136` zones) | Implemented (alpha) | [DNS records](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/dns-records.md) |
| System bus: NATS with JetStream embedded in the servers | Implemented (alpha) | [system bus][bus] |
| Change data capture (consumers of the change streams over the system bus) | Implemented (alpha), phases 1–3 | [change data capture](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/change-data-capture.md) |
| Server roles: observers and hot standby servers | Implemented (alpha), phases 1–4 | [server roles plan][roles] |
| Backup and restore (scheduled, encrypted, selective and full restore, clients that resync after a restore, web UI) | Implemented (alpha), phases 1–4 | [backup plan][backup] |
| Service discovery without Consul (catalog, built-in DNS, Consul-compatible read layer, external services; region-local) | Implemented (alpha), phases 1–4 | [Consul independence plan][consul] |
| Consul KV without Consul (tools that know only Consul read and write keys over its `/v1/kv` API on a client: single keys, lists by prefix, `cas` writes and deletes, blocking queries; kept by the servers in a replicated bucket of the system bus or in Variables, or in an external NATS; the ACL rules of Variables apply to every key; the keys kept by the servers are part of the backup and can belong to a Rigger release; no sessions, locks or transactions; off until the `consul_compat` block is set) | Implemented (alpha) | [KV endpoints](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/api/consul-compatible.md#kv-endpoints), [settings](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/configuration/consul_compat.md#kv-parameters) |
| Change tracking of the Consul KV (each write and each deletion of a key on the system bus is an event with the key, never the value; live over the event stream, for one key or a whole key space, or from a durable stream that a reader which was away catches up with; only for tokens with the right to it) | Implemented (alpha) | [KV notices](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/system-bus.md#consul-kv-notices), [events](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/api/events.md#additional-event-types) |
| Full Consul as an option, through the `consul` module | Implemented (alpha), phase 6 | [Consul independence plan][consul] |
| Native mTLS (per-region CA, SPIFFE workload certificates, intentions, Envoy sidecar; region-local) | Implemented (alpha), phase 5 | [Consul independence plan][consul] |
| Region links (a region exports a service to named peer regions over mTLS through Envoy gateways; one shared link CA, rotated without an interruption; the `region-link` module) | Implemented (alpha) | [region links](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/networking/region-links.md) |
| Package management with Rigger (`norca rigger`: modules and stacks, git and OCI sources, registries, lock files, signing, server-side releases) | Implemented (alpha) | [Rigger](rigger/README.md), [status](rigger/STATUS.md) |
| Norca module registry (`nats`, `rustfs`, `consul`, `traefik`, `forgejo`, `postgres`, `redis`, `openobserve`, `otel-collector`, `seaweedfs`, `seaweedfs-csi`, `region-link`, and the operator modules `loadbalancer-operator`, `nodescaler-operator`, `norca-provider`, `norca-acme`, `norca-dns`, `norca-gitops`), listed in the global registry of Rigger | Implemented (alpha) | [registry](https://github.com/bacanoo-io/norca-registry#readme) |
| Deployer (`norca-deployer`: installs and maintains clusters on your own machines from a declarative plan, over SSH) and GitOps (Rigger stacks applied from Git repositories by the GitOps controller of the deployer; the platform workbook) | Implemented (alpha) | [deployer](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/deployer.md), [GitOps](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/gitops/_index.md) |
| Approval gate for job versions (`gate { approval = true }`) | Implemented (alpha) | [gate](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/job-specification/gate.md) |
| Service lookups (a task waits for the healthy instances of a catalog service and reads their addresses, `service_lookup`) | Implemented (alpha) | [service_lookup](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/job-specification/service_lookup.md) |
| Embedded secret storage (seal, delivery, Vault compatibility, dynamic secrets; region-local) | Implemented (alpha); further external providers and seals on demand | [secrets plan][secrets] |
| New web UI (Ember 6.12 LTS, Tabler, ECharts) | Implemented (alpha), phases 1–4 | [UI plan][ui] |

[plan]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/development-plan/index.md
[storage]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/technology-updates/storage-update.md
[spec]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/kubernetes-features-spec.md
[appscale]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/application-autoscaling-plan.md
[nodes]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/cluster-scaling-plan.md
[roles]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/server-roles-plan.md
[bus]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/system-bus.md
[backup]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/backup-restore-plan.md
[consul]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/consul-independence-plan.md
[secrets]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/secrets-plan.md
[ui]: https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/design/ui-plan.md

## Security

Norca starts from Nomad v1.6.5 (December 2023). Fixes that HashiCorp released only in later, BSL-licensed versions are not inherited. Where Norca fixes the same problem, the fix is written independently from the public issue and changelog description (see [CONTRIBUTING.md](CONTRIBUTING.md)). Do not assume that a vulnerability fixed in a later Nomad release is fixed in Norca unless the Norca release notes say so. The defects Norca fixed this way are listed in [FURTHER_FIXES.md](FURTHER_FIXES.md).

Report vulnerabilities privately through the repository (Security, "Report a vulnerability"); see [SECURITY.md](SECURITY.md).

## License

The code and documentation of this project are licensed under the **MPL 2.0** ([LICENSES/MPL-2.0.txt](LICENSES/MPL-2.0.txt)). Files taken from third parties keep their original license; these are marked by their file headers and by [REUSE.toml](REUSE.toml). The licenses and notices of the third-party components of the binaries and the web UI are listed in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md), generated by `make notices` in `norca/` and shipped with every release archive and container image.

Most Norca-specific code was generated with AI coding agents. The MPL 2.0 applies to that code to the extent that copyright subsists in it; no claim is made beyond that. How the code was produced is recorded in [PROVENANCE.md](PROVENANCE.md).

The independent reimplementation of the 45 left-out files and its similarity audit are described in [CLEAN_ROOM.md](CLEAN_ROOM.md).

## Maintainer and contact

Norca is maintained by Joszef Oszlanczi (see [AUTHORS](AUTHORS)). There is no company or foundation behind the project.

- Licensing and legal questions: open an issue in this repository, or, if it should not be public, a private report (Security, "Report a vulnerability"), which only the maintainer reads. If you believe this repository contains code it should not, please write there first.
- Security reports: the same private report; see [SECURITY.md](SECURITY.md).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Every commit requires a DCO sign-off (`git commit -s`).
