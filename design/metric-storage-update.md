<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Metric storage update

**Status:** Built · updated 2026-12-28. Phase 1 (retention, families 5 and 9) and phase 2
(families 6 and 7, forgotten series, 5 GiB default) are merged (norca bee80b671, dfc028861);
phase 3 (family 8, narrowed: Raft size, Raft state, bus) is merged too (norca 44f3f7ca4), and so are
phase 4 with the UI (norca 4d189fe55, d0dc47cc5) and phase 5, retention by family (norca 2ca7edbdf).
Family 2, the application metrics (8.1), came with steps 7–9 of
[dynamic-application-autoscaling.md](dynamic-application-autoscaling.md), merged on 2026-12-11 (norca 87af11b7bc). Section 7 lists what was
built differently from this draft and what is left. The sections below keep the draft as written,
with the decisions marked.
Related: [internal-metrics-storage-tstorage.md](internal-metrics-storage-tstorage.md) (the store as built),
[ui-design-review.md](ui-design-review.md) (section 2, the metrics the UI shows and lacks).

The internal metrics store (an embedded `tstorage`, `norca/internal/tstorage`, fed by
`norca/norca/metricsstore`) keeps the history of the task groups, the capacity of the cluster, the
autopilot health and the quotas. This draft collects what else could go into it, and makes the
retention a setting of 1 to 30 days that can be changed without a restart.

## 1. What was stored before the update

Every server keeps its own store in `<data_dir>/tsdb`, fed from the system bus and from its own
sampling; nothing is replicated between servers, and `/v1/metrics/history` can be sent to a given
server.

| Family | Series | Labels | Source |
| --- | --- | --- | --- |
| 1. Task groups | `norca.group.cpu`, `cpu_mhz`, `cpu_throttled`, `memory`, `memory_mb`, `memory_cache_mb` (`.avg`/`.max`), `oom_kills`, `allocs_running`, `allocs_queued` | ns, job, group | the clients' `TaskGroupUsageReport` over the bus; the job summaries |
| 2. Application metrics | `norca.group.app.<name>`, `norca.group.reported.<name>`, `norca.object.reported.<name>` (`.avg`/`.max`); `norca.scaling.{desired,running,observed,held}` | ns, job, group (object: ns, kind, name; scaling: + policy, reason) | scaled groups only; steps 7–9 of [dynamic-application-autoscaling.md](dynamic-application-autoscaling.md) (§6.3) |
| 3. Cluster capacity | `norca.cluster.{cpu,memory}_{allocated,used}`, `disk_allocated`, `nodes_ready`, `blocked_*`, `autopilot_healthy`, `autopilot_failure_tolerance` | dc, pool, class | server sampling of the state; autopilot on the leader |
| 4. Quotas | `norca.quota.{cpu_mhz,memory_mb}_{allocated,used}` | quota | server sampling |

Limits: `retention` (default and maximum 30 days), `partition_duration` (6h), `sample_interval`
(30s), `max_disk_size` (2 GiB, the oldest partitions go first), `max_series` (50 000).

## 2. Retention: configurable from 1 to 30 days, changeable at run time

### 2.1 Today

- `server { metrics_store { retention = "720h" } }` exists (the `metrics_store` page of the
  configuration docs). `Config.Validate` accepts 1 second to 30 days (`MaxRetention`), and
  `partition_duration` must not be longer than `retention`.
- The retention is read **once, when the store opens**: `tstorage.WithRetention(cfg.Retention)`.
  Each disk partition takes the retention of the storage when it is opened or created, and a
  partition is removed as a whole once it is older than that. A `SIGHUP` reload does not touch the
  metrics store (it reloads TLS and the autoscaler); a new value needs a restart.
- The deployer plan has no `metrics_store` item.
- Each server has its own value: servers with different retentions answer the same query with
  different ranges.

### 2.2 Proposal

| Item | Proposal |
| --- | --- |
| Range | `retention` between **24h and 720h** (1–30 days). Below a day the history is not worth the store; the validation message names the range. |
| Unit | Accept `"7d"` as well as `"168h"` (the node scaling kinds already parse a `d` suffix). |
| Reload | A `SIGHUP` applies a new `retention` (and `max_disk_size`) without a restart: `Store.SetRetention` sets the retention of the storage and of every open partition. **Shorter:** the partitions now past it are removed at the next expiry sweep (or at once). **Longer:** applies to what is still on disk; what was already removed does not come back. `partition_duration` and `sample_interval` stay restart-only (they shape the files). |
| Visibility | `norca operator metrics-store status` and `/v1/operator/metrics-store` show the effective retention next to `Oldest`, `DiskBytes`, `MaxDiskSize`; the UI shows it on the metrics page, and the range selectors offer only the ranges the store holds (no 30d button with a 7d retention). |
| Same on every server | The deployer plan gets `metrics_store { retention, max_disk_size }` and writes the same value to every server; a status that differs between servers is shown in the UI. |
| Disk cap first | `max_disk_size` still wins: with a long retention and many series the oldest partitions go before their time, and the status says so (`Oldest` younger than the retention). |
| Changes in tstorage | A setter for the retention of the storage and its partitions, under the lock the expiry sweep takes (the copy in `internal/tstorage` is ours to change; keep the Apache-2.0 headers and note the change in THIRD_PARTY_NOTICES). |

### 2.3 Later: retention by family

One store has one retention. If the families need different ones (task groups 30 days, per-node host
series 7 days), the options are a second store with its own retention, or longer-lived downsampled
series (e.g. 5-minute points kept 90 days beside the 30-second ones). Not proposed now; the open
question is in section 6.

## 3. Candidate metrics

The cost is the work to get a series in: **S** the value is computed already and only needs to be
sampled, **M** the source needs a change (a client report, a library call).

### Family 5: Scheduler and control plane, region-wide (S)

Values the servers compute already as go-metrics gauges; the leader samples them every interval.

| Series | Source | Labels | For |
| --- | --- | --- | --- |
| `norca.sched.broker_{ready,unacked,pending,waiting}`, `eval_waiting` | `broker.*` (leader) | – | scheduler congestion |
| `norca.sched.plan_queue_depth` | `plan.queue_depth` | – | plan queue congestion |
| `norca.sched.blocked_{total,escaped,quota_limit}` | `blocked_evals.*` | – | blocked work, quota limits |
| `norca.sched.heartbeats_active` | `heartbeat.active` | – | nodes sending heartbeats |
| `norca.jobs.{pending,running,dead}` | `job_status.*` | namespace | job states over time |
| `norca.secrets.leases_{active,expiring,expired}`, `rotation_due` | `secrets.*` | – | secret store health |
| `norca.backup.last_success_age_seconds`, `size_bytes`, `duration_seconds` | `backup.*` | – | backup health |
| `norca.security.certificates_issued`, `admission_denied`, `webhook_{calls,errors}` | counters | (webhook) | security events |
| `norca.autoscaler.queue`, `policies`, `oscillation` | `autoscaler.*` | – | autoscaler activity |
| `norca.store.{disk_bytes,series,dropped_reports}` | `MetricsStoreStatus` | server | the store itself |

### Family 6: Workload state, extending family 1 (S)

| Series | Source | Labels | For |
| --- | --- | --- | --- |
| `norca.group.allocs_{failed,lost,starting}` | job summaries | ns, job, group | failures over time beside `allocs_running` |
| `norca.group.restarts` | task states (restarts), a counter | ns, job, group | crash loops |
| `norca.group.memory_swap_mb`, `memory_peak_mb` | client report (`Swap`, `MaxUsage`) | ns, job, group | memory sizing (**M**: report change) |
| `norca.nodes.{down,disconnected,draining,ineligible}` | state snapshot | dc, pool | beside `nodes_ready` |

### Family 7: Node host statistics (M)

The clients measure these already (`HostStats`) and the client page polls them live from
`/v1/client/stats`; they are not in the report, so there is no history.

| Series | Source | Labels |
| --- | --- | --- |
| `norca.node.cpu_used` (user + system, %) | `HostStats.CPU` | node, dc, pool, class |
| `norca.node.memory_{used,total}_mb` | `HostStats.Memory` | same |
| `norca.node.disk_{used,total}_mb` (the allocation directory) | `AllocDirStats` | same |
| `norca.node.inodes_used_percent` | `DiskStats` | same |
| `norca.node.device_utilization` (GPU and other devices) | `DeviceStats` | node, device group (optional) |

The report gets a node part (one per report, not per group). Cardinality: a few series per node,
well within `max_series` at a thousand nodes. No per-allocation series (store design 3.3).

### Family 8: Server internals, per server (M)

| Series | Source | Labels | For |
| --- | --- | --- | --- |
| `norca.server.raft_db_bytes` (LSM and value log), tables per level | Badger `Size()` (`nomad.badger.raft.*` today); with `raft_store = "boltdb"` the size of `raft.db` (decided 2026-11-07: one series, same meaning for both stores) | server | the size of the Raft database |
| `norca.server.raft_last_contact`, `commit_lag` (commit − applied index), `fsm_pending`, `term` | `raft.Stats()` | server | replication delay, a stuck FSM |
| `norca.server.raft_commit_time`, `raft_append_entries` per peer | the raft library's go-metrics | server, peer | Raft communication |
| `norca.server.rpc_{requests,errors}` | go-metrics counters | server | load and errors |
| `norca.bus.jetstream_{bytes,messages}`, `routes` | `BusStatus` | server, stream | the system bus |

Each server samples its own values into its own store; the UI reads them per server (the history
query can already be sent to a given server). The autopilot health of all servers
(`/v1/operator/autopilot/health`) is available on the leader today and is not used by the UI.

### Family 9: Objects and operators (S)

Sampled from the objects in the state, by the leader.

| Series | Source | Labels | For |
| --- | --- | --- | --- |
| `norca.nodegroup.{replicas,ready,joining,failed}` | NodeGroup spec and status | group | the scaling history of a group |
| `norca.nodegroup.rollout_{replacing,outdated}` | `status.rollout` | group | replacements over time |
| `norca.nodegroup.condition` (0/1) | `RollBlocked`, `RollBehind`, `JoinFailing`, `ScaleDownBlocked`, `ProviderAvailable`… | group, type | when and how long a group was in trouble |
| `norca.nodegroup.cert_expires_min_hours` | node meta `norca.cert_expires` | group | the nearest hard limit |
| `norca.lb.targets`, `norca.lb.ready` | LoadBalancer status | ns, name | load balancer health |
| `norca.objects.{count,degraded}` | custom objects | kind | operator health |

### Not available at the source

- Network traffic per allocation: the client does not measure it.
- Service health per service (passing / warning / critical): to be derived from the native service
  discovery; where the check states are kept is to be looked up.
- Application metrics (family 2): not available when this was written; built on 2026-12-11 (8.1).

## 4. Size estimate

At 30-second points a series has 2 880 points a day, 86 400 in 30 days; at about 1.4 bytes a point
(Gorilla compression) that is about 120 KB per series per 30 days. The node family (7) with 6
series per node and 1 000 nodes is 6 000 series, about 0.7 GB for 30 days: within the default
`max_disk_size` (2 GiB) together with the other families, but the largest part. A longer
`sample_interval` for the node family (60s) or a shorter retention halves it.

## 5. Order

Built as three phases with a review between them: phase 1 = items 1 and 2 (done), phase 2 =
items 3 and 5 (done), phase 3 = item 4, narrowed (done).

1. Retention (section 2): the range, the reload, the status, the deployer item. **Done.**
2. Families 5 and 9: computed already; they fill the dashboard, the scheduler view and the node
   group page of the UI review. **Done.**
3. Family 7: node disk and host history (the client page, the region map). **Done.**
4. Family 8: Raft size and communication (the servers page). **Phase 3:** Raft size, Raft state
   and bus first; per-peer communication and RPC later.
5. Family 6: the report changes for swap and peak memory together with family 7. **Done** (swap
   only).

Each step updates `internal-metrics-storage-tstorage.md` (the catalog), the public
`metrics_store` page, and `ui-design-review.md` section 2.

## 6. Open questions (answered 2026-11-07)

1. Minimum retention: 24h, or allow less for small test clusters? **1h** (range `1h`–`720h`,
   `7d` accepted).
2. Reload only, or also an operator API to change the retention at run time? (A reload keeps the
   configuration file the source of truth.) **SIGHUP reload only**, no API.
3. Retention by family (section 2.3): needed, and which way? **Later**, still open.
4. Family 7 sample interval: the same 30 seconds, or 60 seconds to halve the disk use? **One
   30-second interval** for all families; the disk cap went to 5 GiB instead.
5. Family 8: sample on every server (per-server history) or only on the leader? **Every server**
   samples its own values into its own store.

## 7. As built, and what is left

### 7.1 Differences from the draft

| Draft | Built |
| --- | --- |
| Retention 24h–720h | 1h–720h; `retention` and `max_disk_size` applied by a SIGHUP reload; the status shows the retention; deployer plan item `metrics_store { retention, max_disk_size }` |
| `max_disk_size` 2 GiB | **5 GiB** default: the node family is 7 metrics (14 series) per node, about 1.2 GB per 1 000 nodes for 30 days (section 4 assumed 6 series) |
| Series are never removed from the index | **Forgotten series:** a series without a point within the retention leaves the index (the newest window of each series is kept in `series.json`, checked once a minute) and no longer counts toward `max_series`; its points stay until their partition expires; status `ForgottenSeries`. Without it node churn would fill `max_series` (about 3 500 nodes ever) |
| Family 5 sampled by the leader | Families 9, `norca.jobs.*` and `norca.backup.*` sampled on every server; the rest of family 5 on the leader; the security counters and `norca.store.*` per server. Label `ns`, not `namespace` |
| `eval_waiting`, `oscillation` | `norca.sched.broker_delayed`; `norca.autoscaler.oscillation_suspended` (a gauge). Only admission webhooks are counted in `norca.security.webhook_*` |
| Family 6 `memory_swap_mb`, `memory_peak_mb` | `memory_swap_mb` only. The executor (exec, java) reported memory plus swap as swap (libcontainer `SwapUsage`); it now reports `SwapOnlyUsage`. docker on cgroups v2 does not measure swap: no points rather than zero. `memory_peak_mb` dropped (only exec/java on cgroups v2 with Linux 5.19+ reported it) |
| Family 7 | Added `norca.node.cpu_mhz`; dc, pool and class taken from the server's state, a report of an unknown node is not stored |
| Family 8 (all of it) | Phase 3 narrowed to the Raft database size, `raft.Stats()` values and the bus: 8 unlabelled series per server (`norca.server.raft_{db_bytes,last_contact_seconds,commit_lag,fsm_pending,term}`, `norca.bus.{jetstream_bytes,jetstream_messages,routes}`). `raft_db_bytes` works with both `raft_store` values and is measured from the files at the call (allocated blocks on Unix), not by Badger's `DB.Size()`. Bus values are totals, not per stream |

### 7.2 Left

- **Family 8, second step:** `raft_commit_time` and `raft_append_entries` per peer, `rpc_{requests,errors}`. They live in go-metrics samples, so reading them needs more work, and per-peer series add a `peer` label.
- `norca.node.device_utilization` (GPU and other devices) and `norca.nodegroup.cert_expires_min_hours`: left out of phases 1–2.
- **Family 2**, application metrics: needed its own design (how the values get from the task to the client report); built since, see 8.1.
- **Retention by family** (section 2.3).
- **UI** (section 2.2 "Visibility" and "Same on every server"): the retention on the metrics page, range selectors limited to the retention, servers with differing values, and charts for the series of families 5–9 (see `ui-design-review.md` section 2.3).
- Not available at the source: network traffic per allocation, service health per service.

Decided 2026-11-07: GPU / device utilization is **not needed** (dropped). Phase 4 (family 8 rest:
per-peer Raft, RPC counters; `norca.nodegroup.cert_expires_min_hours`) and the UI work are
**merged** (norca 4d189fe55, d0dc47cc5). Phase 5 (retention by family, 8.2) is **merged** too
(norca a20d3a3b2..2ca7edbdf, 2026-11-07). Application metrics (8.1) were
built on 2026-12-11.

## 8. Drafts for what is left

### 8.1 Application metrics (family 2)

**Built 2026-12-11** (norca 87af11b7bc; `norca/norca/metricsstore/app.go`, `norca/client/appmetrics`). The finding and
the proposal below are of the time before that.

**Finding:** the store has nowhere to take them from. The collection is specified in
[dynamic-application-autoscaling.md](dynamic-application-autoscaling.md) (three tiers: network and
built-in proxy metrics; a `metrics` block that scrapes a loopback Prometheus/JSON endpoint of the task
or piggybacks on health checks; a `metrics.json` file in the allocation directory), and none of it is
built: `TaskGroupUsage` has no custom values, the client scrapes nothing. Family 2 is therefore not a
store change but that feature, with the store as one consumer (the autoscaler is the other).

Proposed minimal first step (M–L):

| Item | Proposal |
| --- | --- |
| Declaration | `group "web" { metrics { port = "http"  path = "/metrics"  format = "prometheus"  include = ["http_inflight", "queue_depth"] } }`: an explicit allowlist, at most 16 names per group, a name is `[a-z0-9_]{1,64}` |
| Collection | The client scrapes each running allocation's endpoint on the allocation's own address (not the host), every report interval, with a short timeout and a size cap on the body; gauges and counters only (a counter becomes its increase per interval); histograms and summaries are ignored |
| Transport | `TaskGroupUsage` gets `App map[string]AppUsageValue` (avg/max over the allocations, a sample count per name); the existing usage report over the bus |
| Store | `norca.group.app.<name>` (`.avg`/`.max`), labels `ns`, `job`, `group`; kept for scaled groups only; counts toward `max_series` like the other group series (2 per name) |
| Autoscaler | a check `metric = "app.<name>"` (or `group.app.<name>`) reads the same ring buffer and the store for long windows |
| Not in the first step | network/proxy tier, health check piggybacking, `metrics.json`, per-task endpoints |

Open: (a) build it now, and only the scrape tier first? (b) the 16 names per group and the name rule;
(c) should the autoscaler step come in the same phase?

**Decided:** family 2 is steps 7–9 of [dynamic-application-autoscaling.md](dynamic-application-autoscaling.md); the names and rules there apply (`App`, `norca.group.app.<name>`, operator-reported values `norca.group.reported.<name>`, the `norca.scaling.*` series, kept for scaled groups only, with a 5 % reserve of `max_series` for them; §4.3, §5.1, §6.3). The table above is updated to them.

### 8.2 Retention by family

**Finding:** a tstorage database has one retention, and its partitions are cut by time, not by
series, so two retentions need two databases. The node host series (family 7) are the largest part
of the store (14 series per node, about 1.2 GB per 1 000 nodes for 30 days) and the least needed far
back; the server internals (family 8) are few.

| Option | How | For / against |
| --- | --- | --- |
| A. Two stores (recommended) | `<data_dir>/tsdb` as today and `<data_dir>/tsdb-hosts` for `norca.node.*` (and `norca.server.*`, `norca.bus.*`); `metrics_store { retention = "30d"  host_retention = "7d" }`, both 1h–30d, both reloadable; `max_disk_size` shared (the hosts store gets a fixed share, e.g. half, or its own `host_max_disk_size`) | Simple, uses what exists; queries route by metric name; status per store. Two WALs and partition sets |
| B. Downsampled long series | 30-second points for the retention, plus 5-minute points kept longer in a second database | Longer history (90 days+) at little disk; more code (a rollup job, a query that joins the two) and the 30-day maximum would change |
| C. Per-series deletion | delete old points of some series inside one database | tstorage cannot delete points; would need a fork of the partition format. Not proposed |

Open: (a) option A, and which families go to the second store; (b) its own disk cap or a share;
(c) its default retention (7d?).

**Decided 2026-11-07: option A** — a second store `<data_dir>/tsdb-hosts` for `norca.node.*`,
`norca.server.*` and `norca.bus.*`, `host_retention` default `7d` (1h–30d, SIGHUP reload), its own
`host_max_disk_size`. Defaults (accepted by the user 2026-11-07) within the 5 GiB: `max_disk_size` 4 GiB,
`host_max_disk_size` 1 GiB (7 days of 14 series per node is about 0.3 GB per 1 000 nodes). Built as
phase 5, after phase 4 (same files).

**As built (phase 5, merged 2026-11-07, norca a20d3a3b2, 9001e6fd2, 2ca7edbdf):** one `Store` wraps two
tstorage databases; `metricsstore.HostMetric(name)` routes `norca.node.`, `norca.server.` and
`norca.bus.` to the hosts store (`norca.nodes.*` and `norca.nodegroup.*` stay in the main one).
`max_series` and `series.json` are shared; forgetting is per store (each with its own retention);
`norca.store.disk_bytes` is the total; `partition_duration` must not exceed either retention. The
status has a `Hosts` part (CLI "Hosts Store"), the series response `HostRetention`, a history
response the retention of the store of its metric; the UI limits the ranges of the host and
server charts to `host_retention`. Deployer: plan item `metrics_store { host_retention,
host_max_disk_size }` (deployer 368ccbb). The reload of both values is tested, and since
2026-11-14 that a shorter `host_retention` removes the partitions of the hosts store
(`TestStore_HostRetentionRemovesPartitions`, norca 128fd607d): at once on a reload, with their
files, and none of the main store. tstorage counts the age of a partition from the time it was
written to disk, so points can be older than the retention by the time their partition waited in
memory (up to about two partition durations). Found on the way: a close leaves an empty `p-0-0`
directory in each store, which tstorage neither loads nor removes (one directory, harmless).
