<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Horizontal Autoscaling on Application Metrics

**Status:** decided design, 2026-11-12, completed 2026-12-11. Steps 1–6 (the fixes of the built scalers) are merged into main; steps 7–9 (the application metrics) are decided and planned in [dynamic-application-autoscaling-app-metrics-plan.md](dynamic-application-autoscaling-app-metrics-plan.md); no question is open. It merges what is built
(the built-in autoscaler, the usage pipeline, the metrics store, custom object scaling) with what is
to build: first the fixes of the built scalers (sections 7.5 and 8), then the application metrics,
the operator-reported metrics and the backlog strategy. Section 12 is the build order, section 13
the decisions. The code findings behind the fixes are in
[application-scaling-review-report.md](application-scaling-review-report.md). A second review of
node scaling by datacenter and region (2026-11-12, section 8.6) added the problems P15–P22; their
fixes are decided too (D19–D26).

Scope: horizontal scaling of task groups and custom objects on the leader's built-in autoscaler.
Node scaling (`NodeGroup`) uses the same engine and is described in the cluster scaling plan; it
appears here only where it shares a part.

---

## 1. Summary

A task group (or a custom object) scales on **what the application is doing**, not only on its CPU
and memory: requests in flight, a queue's backlog, a consumer's lag, or a state that only the
application's operator knows. No external metrics system is needed: the values travel on the
usage report the clients already send, and the decision is made by the autoscaler that already runs
on the leader, with all of its safeguards.

Two ways bring an application's state into a scaling decision:

| Way | Who measures | What it is for | Status |
| --- | --- | --- | --- |
| **Task metrics** | the client, from each allocation (a loopback endpoint, later a file) | per-instance load: in-flight requests, sessions, local queue | to build |
| **Operator-reported metrics** | an operator (controller) through the API | state outside the allocations or across them: a shared queue, replication lag, a database's own view; also works at zero allocations | to build |

Whatever the source, a check names a metric, a strategy turns its value into a count, and the
existing pipeline applies min/max, cooldowns, the oscillation guard, the deployment gate, the quota
ceiling and the rate limit before it writes the count. **The decision is always the policy's**: an
operator reports, it does not decide the count (decided 2026-11-12, section 5).

Before these are built, the decision path of the built scaler is corrected (section 7.5): it has
defects that show whenever a group is not fully running (allocations starting, waiting for
capacity, migrating), and scaling on application metrics, from zero in particular, would meet them
on every step.

---

## 2. Where Each Part Comes From

| Area | Comes from (finished feature / design) | Code | Status |
| --- | --- | --- | --- |
| Policy engine on the leader: policy watch, workers, evaluation interval | Built-in autoscaler (`scheduling-autoscaling-and-disruption.md` §4) | `norca/norca/autoscaler/{autoscaler,policies,processor,evaluator}.go` | built |
| Policy syntax in the jobspec (`scaling { policy { check {...} } }`, `metric =` shorthand, `query_window`, `on_check_error`, `schedule`) | Built-in autoscaler | `autoscaler/parser.go`, `admission.go`, `schedule.go` | built |
| Strategies `target-value`, `threshold`, `fixed-value`, `pass-through` | Built-in autoscaler | `autoscaler/plugins/strategy/*` | built |
| Multi-check winner (up beats none beats down) | Built-in autoscaler | `evaluator.go` (`sdk.PreemptScalingAction`) | built |
| Cooldowns from the scaling events (survive a leader change; any count change counts, also one made by hand or by an operator) | Built-in autoscaler | `autoscaler/target.go` (`cooldownUntil`) | built |
| Oscillation guard (only the autoscaler's own direction changes count) | Built-in autoscaler | `target.go` (`recentDirections`), `executor.go` | built |
| Deployment gate `scale_during_deployment = "never" \| "up_only"` | Built-in autoscaler | `structs/scaling_check.go`, `evaluator.go` | built |
| Quota ceiling, event `ScalingQuotaCapped` | Built-in autoscaler + quotas (`admission-control-and-quotas.md`) | `autoscaler/coordination.go` (`capAtQuota`) | built |
| Rate limit of scaling actions, dry run | Built-in autoscaler | `executor.go`, `config.go` | built |
| Client usage collection per task group (1s samples, 10s windows) | Built-in autoscaler | `client/taskgroup_usage.go`, `client/allocrunner/taskgroup_usage.go` | built |
| Transport of the usage report: system bus `norca.telemetry.<region>.<node_id>` only; without a bus the clients collect and send nothing | Embedded system bus (`embedded-nats-system-bus.md`) + metrics store (`internal-metrics-storage-tstorage.md` §1.1) | `norca/norca/bus_telemetry.go`, `autoscaler_usage.go` | built |
| Report sender is the node that hosts the allocations (node identity checked) | Built-in autoscaler, system bus | `autoscaler_usage.go`, bus permissions | built |
| Leader ring buffer (30 buckets over `metrics_window`) | Built-in autoscaler | `autoscaler/metrics.go` | built |
| Long windows (`query_window` beyond `metrics_window`) and warmup after a leader change | Metrics store phases 4c–4f | `usage_apm.go` (`fromHistory`), `bus_telemetry.go` (`seedAutoscalerUsage`) | built |
| Stored history of every series on every server, retention 1h–30d | Metrics store (`internal-metrics-storage-tstorage.md`, `metric-storage-update.md`) | `norca/norca/metricsstore` | built |
| Source of task group usage (`norca.cpu`, `norca.memory`, ..., `taskgroup_<op>_<metric>`, `/<group>/<job>@<namespace>` suffix for another group) | Built-in autoscaler | `autoscaler/usage_apm.go` | built |
| Source `norca` of the cluster gauges (`cluster.cpu_allocated?dc=..&pool=..&op=max`) | Node scaling phase 0 | `autoscaler/cluster_apm.go` | built |
| Plugin-based scaling: `engine = "external"` policies for an external autoscaler process, external APM/strategy plugin binaries in `plugin_dir`, the Prometheus APM plugin | Built-in autoscaler | `autoscaler/policies.go` (`isBuiltinPolicy`), `plugins.go`, `plugins/external`, `plugins/apm/prometheus` | built; **kept and must keep working** (decided 2026-11-12); never used by a Norca feature itself |
| Custom object target: a policy writes the object's scale subresource; the controller derives the group count | Operator framework (`custom-objects-and-operator-framework.md` §2.4, §4.5) | `autoscaler/target_object.go`, `executor_object.go`, `CustomObject.Scale` | built |
| Operators keep the autoscaler's counts when they re-register child jobs | Operator framework | `controller/lifecycle.go` (`PreserveScaledCounts`) | built |
| `NodeGroup` target, `status.decision` | Cluster scaling plan | `autoscaler/nodegroup_policy.go`, `demand*.go` | built |
| Precedent for extending the usage report (node host part, CSI volume usage) | Metrics store phase 2, CSI completion | `structs/autoscaler_usage.go` (`Host`, `Volumes`) | built |
| Reading a file of the allocation without following links (`os.OpenRoot`) | Secret delivery | `client/allocrunner/taskrunner/secret_hook.go` | built (pattern to reuse) |
| Envoy sidecar of mTLS services | mTLS design | `client/mtlsproxy`, `taskrunner/mtls_envoy_hook.go` | built, **without an admin/stats endpoint** |
| Task metrics: `metrics` block, client scrape, `App` values in the report, ring buffer and store series of scaled groups | this document §4.3, §6 | — | **to build** (step 7) |
| Scaling series of scaled targets (`norca.scaling.*`) and the combined chart | this document §6.3, §10 | — | **to build** (step 7) |
| Operator-reported metrics | this document §5.1 | — | **to build** (step 8) |
| `backlog` strategy, reports on custom objects, the region share helper | this document §7.2, §5.2, §8.4 | — | **to build** (step 9) |
| Decision model (`desired` / `running` / `observed`, settle rule), no-change scaling, counts kept on register, evaluation status | this document §7.5, §8.4, §10; `application-scaling-review-report.md` | `autoscaler/check.go`, `status.go`, `job_endpoint.go` | built |
| Node scaling fixes: health filter, spread first, balance-aware scale-down, capacity link | this document §8.4 | `autoscaler/demand*.go`, `scaledown.go` | built |
| Sidecar (Envoy) and network metrics per allocation | this document §4.5 | — | out of the plan until asked; prerequisites missing |

---

## 3. Data Path

```
 ALLOCATION                    CLIENT NODE                         EVERY SERVER                LEADER
 ----------                    -----------                         ------------                ------
 cgroup stats ─────────────┐
 loopback /metrics (new) ──┼─► TaskGroupUsageAggregator ─► usage report ─► JetStream ─► metrics store
 metrics.json (new, later)─┘   (avg/max per group,          (system bus      stream      (norca.group.*)
                               App values: new)              only)              │
                                                                                └────────► ring buffer ─┐
 OPERATOR (new)                                                                            (window)     │
 Metrics.Report ─► any server ─► published on the telemetry stream (same path as above) ───────────────┤
                                                                                                        ▼
                                          sources: group usage │ app values │ reported values │ cluster gauges
                                                                                                        │
                                          check ─► strategy ─► winner ─► deployment gate ─► min/max ─► quota cap
                                          ─► cooldown / oscillation ─► rate limit ─► Job.Scale | CustomObject.Scale
```

The new parts reuse the path: task metrics ride in the same report, operator-reported values are
published on the same stream by the server that receives them, so every server stores them and the
leader's ring buffer gets them like any other usage. Nothing about metrics is written to Raft; the
only Raft writes are the scaling actions and their events, as today.

---

## 4. Metric Sources

### 4.1 Task group resource usage (built)

| Check metric today | Store series | Value |
| --- | --- | --- |
| `norca.cpu` | `norca.group.cpu` | CPU used, % of the allocated CPU |
| `norca.memory` | `norca.group.memory` | memory used, % of the allocated memory |
| `norca.cpu_mhz` | `norca.group.cpu_mhz` | CPU used, MHz |
| `norca.memory_mb` | `norca.group.memory_mb` | memory used, MiB |

Also accepted: `taskgroup_<avg|max|sum>_<cpu-allocated|memory-allocated|memory>`; `sum` is the
average times the running allocations. A query can name another group with the suffix
`/<group>/<job>@<namespace>`.

All of these stay as they are (the plugin-based scaling uses them, section 13).

**New names, added next to them** (decided): a check can name every group series of the store
without the `norca.` prefix: `group.cpu`, `group.memory`, `group.cpu_mhz`, `group.memory_mb`, and
those no check could read so far, `group.cpu_throttled`, `group.memory_cache_mb`,
`group.oom_kills`, `group.allocs_running`, `group.allocs_queued`; the application values are
`group.app.<name>` and `group.reported.<name>`. For the policy's own group the short forms
`app.<name>` and `reported.<name>` are enough. The `/<group>/<job>@<namespace>` suffix works for
all of them.

### 4.2 Cluster gauges (built)

Source `norca`, query `cluster.<gauge>?dc=&pool=&class=&op=max`. Used by node scaling; a task
group policy can read them too (e.g. hold a scale-up when the pool is full).

### 4.3 Task metrics from a loopback endpoint (to build)

The group declares which values it exposes; the client reads only those.

```hcl
group "api" {
  network {
    mode = "bridge"
    port "http" { to = 8080 }
  }

  metrics {
    port     = "http"          # a port label of the group
    path     = "/metrics"      # default
    format   = "prometheus"    # or "json"
    interval = "10s"           # default: the report interval
    include  = ["http_requests_in_flight", "checkout_queue"]
  }
}
```

Rules:

- **Allowlist only.** At most 16 names per group; a name is `[a-z0-9_]{1,64}`. Lines of other
  names are skipped without being parsed further.
- **Types.** Gauges are taken as they are; a counter becomes its increase per second between two
  reads (a decrease is a restart: no value for that read). Histograms and summaries are ignored;
  without a `# TYPE` line their parts (`_bucket`, `_sum`, `_count`, `_created`) are told by a series
  of the base name with an `le` or `quantile` label in the same body.
  Several series of one name (different labels) are summed.
  - **A name with a sample that cannot be read has no value for that read.** A value that is NaN or
    infinite, a line that does not parse, a line over 8 KiB or a sum that overflows makes the whole
    name unreadable for the read: a part of the series is never summed, because a partial sum reads
    as a counter restart and the next full read as a burst. The counter keeps its earlier reading,
    so the next good read gives the rate over the longer interval. The same holds for a JSON member
    that is null or not a finite number. The client logs it and counts
    `client.app_metrics.unreadable`.
  - **An earlier counter reading older than 3 read intervals (at least 10 s) gives no rate:** the
    counter starts over with that read, so a long gap is not reported as one average.
  - OpenMetrics exemplars and timestamps with a fraction are read; a blank between the name and the
    label set is accepted.
- **Where the client connects.** The allocation's own address and the port's `to` value in bridge
  mode, the host address and the port in host mode; never another allocation's address.
- **Limits.** Timeout 2s, body at most 64 KiB, response headers at most 16 KiB, one read per
  allocation per interval, no redirects. A failed read gives no value for that allocation (not zero).
  At most 8 reads run at once on a client; a free slot goes to the waiting read whose job runs the
  fewest reads, then to the one waiting longest, so the hanging endpoints of one job delay another
  job by one read timeout at most. A read that gets no slot within its interval is skipped and
  counted (`client.app_metrics.read_skipped`).
- **Aggregation.** Like the resource usage: average and maximum over the allocation samples of the
  window, weighted by samples. Each name has its own sample count, because an application may
  report fewer samples than the cgroup (it starts later, a read fails).
- **Check metric name:** `app.<name>` (4.1). Store series: `norca.group.app.<name>`
  (`.avg`/`.max`), labels `ns`, `job`, `group`; it counts toward `max_series` (2 per name). The
  values are kept for scaled groups only (6.3) and only for the names the current job version
  includes; the client reads and sends them for every group with a `metrics` block.

JSON format: a flat object of numbers, `{"checkout_queue": 180, "http_requests_in_flight": 42}`.
Both formats are in the first step (decided).

### 4.4 Task metrics from a file (later)

For tasks without an HTTP server (batch workers, queue consumers): the task writes
`$NORCA_ALLOC_DIR/tmp/metrics.json` (flat JSON object of numbers, at most 4 KiB) and replaces it
atomically. The client reads it with `os.OpenRoot` on the allocation directory (no link is
followed), skips it when it has not changed for two intervals (stale), and applies the same
allowlist (`metrics { file = true  include = [...] }`). Same names, same series as 4.3.

### 4.5 Sidecar and network metrics (out of the plan until asked)

Decided 2026-11-12: not built until a user asks. What it would take, for the record:

- **Envoy sidecar** (`mode = "sidecar"`): requests per second, active requests and the p99 time are
  in Envoy's statistics, but the generated bootstrap has no admin endpoint today. Building it means:
  an admin listener on a Unix socket in the allocation directory (never TCP), the client reads the
  few counters it needs, the names `proxy.rps`, `proxy.inflight`, `proxy.p99_ms`.
- **Network per allocation:** bytes and connections are only measurable for bridge mode (the
  allocation's network namespace); host mode has no per-allocation counters. Noted as "not
  available at the source" in `metric-storage-update.md`.

**Dropped:** the health check header (`X-Norca-Load`) of the earlier draft. Only checks run by the
Norca client could carry it, not checks run by Consul, and the scrape covers the same need.

### 4.6 External sources (built, optional)

The Prometheus APM plugin, the external plugin binaries and the external engine stay and keep
working when they are configured (decided 2026-11-12, section 13). No Norca feature reads them; the
built-in sources always work without them. A built-in check may use an external strategy plugin
with any of the new metrics, since the source and the strategy are independent.

---

## 5. Operator-Driven Scaling on the Application's Internal State

An operator (a controller built with the controller SDK, running as a job with its workload
identity) often knows what the allocations cannot report alone: the length of a shared queue, the
lag of a consumer group, a database's replication delay, the number of tenants on a shard.

**Norca supports one way for an operator to bring this state into scaling: the operator reports it
as metrics, and a scaling policy decides (5.1)** (decided 2026-11-12). Every safeguard applies
(min/max, quota ceiling, deployment gate, cooldowns, oscillation guard, rate limit), it works at zero
allocations, and the decision is visible in one place (check values, store series, `ScalingDecision`
events).

Not supported as patterns (decided 2026-11-12):

- **The operator decides the count and scales directly** with `Job.Scale` or the object's scale
  subresource. Such a change skips the quota ceiling, the deployment gate, the oscillation guard and
  the rate limit, and splits the decision between the operator and the policies.
- **The operator reports the count it wants** and a `pass-through` check hands it on: the same split,
  in disguise.

An operator that has to do steps around a count change (a database replica that joins, a shard that
rebalances) gets the count from a policy on its custom object (5.2) and does the steps itself; the
count is still the policy's decision.

### 5.1 Reported metrics (built, steps 8 and 9)

**API.** `Metrics.Report` (RPC), `PUT /v1/metrics/report`, `api.Metrics().Report(...)`, and in the
controller SDK `ReportMetrics(ctx, target, values)`.

```json
{
  "Namespace": "prod",
  "Target": { "Job": "orders", "Group": "worker" },
  "Values": { "queue_depth": 1240, "consumer_lag_seconds": 14.2 }
}
```

A target is a task group (`Job` + `Group`) or a custom object (`Object`: `"<group>/<Kind>/<name>"`;
decided, built with the `backlog` step).

**Path.** The receiving server checks the token, the target and the limits, then publishes the
values on the telemetry stream, on its own subject `norca.telemetry.<region>.reported.<server id>`
(a second subject of the stream; only servers may publish there, a node's grant is its one-token
subject). Every server thus keeps its own share of the stream's per-subject history. From there
the values take the same way as the client reports: every server stores them, the leader puts them
in the ring buffer. No forwarding to the leader is needed and a leader change loses nothing. The
path needs the system bus: without one, `Metrics.Report` answers `503`. A report for a group that
no enabled policy scales is accepted and not stored (6.3). A value that is JSON `null` is refused
with `400` (a failed measurement must not read as 0).

A server also answers `503` while it does not read the telemetry stream itself (the stream or its
consumer is gone): a report published then would be accepted and dropped. A gap in the consumer's
heartbeats alone does not close this gate. The connection that publishes reports keeps no reconnect
buffer, so a report refused during a reconnect is not delivered later; when the publish went out
and only its confirmation failed, the answer is `503` saying the values may have been published,
and the target keeps its one-per-second slot. A caller retries a `503`.

**Known limit.** The telemetry stream does not acknowledge a publish. A report accepted while the
stream is without a leader between two heartbeats of the consumer, or refused by the stream for
its limits, is lost without a trace; the next report of the operator replaces it.

**Meaning of a value.** A gauge: the state at the time of the report. In a bucket the values of the
same name are averaged (avg) and their maximum kept (max), like the other values. A value is valid
for its `ttl` (default 3 × the policy's evaluation interval; every `ttl` is capped at the smaller of
`reported_ttl_max` and `metrics_window`, and a report with a `ttl` above `reported_ttl_max` is
refused with `400`; `reported_ttl_max` follows a reload of the configuration); a check whose
metric has no valid value fails like any check without data, and `on_check_error` decides
(`fail`: no scaling; `ignore`: the other checks decide).

A check reads the value until its `ttl` ends, also when its `query_window` is shorter than the
time since the newest report: the range then reaches back to the bucket of the newest report, and
no further. `query_window = "instant"` reads the bucket of the newest report. A report is taken at
the later of its own time and the time the stream stored it, and never later than the time the
receiving server got it, so a server whose clock is behind does not expire a value and one whose
clock is ahead does not extend it. A value that is already expired when it reaches the leader is
counted (`autoscaler.usage.dropped_expired_reported`, `autoscaler.usage.reported_expired_on_arrival`)
and the check's error says so.

**Names.** `reported.<name>` in checks (4.1), store series
`norca.group.reported.<name>` (or `norca.object.reported.<name>` for an object target), each with
`.avg` and `.max`. Same name
rule and the same limit of 16 names per target as task metrics; separate from the `app.` names, so
the origin of a value is never in doubt.

**Access.** A new namespace capability `submit-metrics` (decided: a reporter must not be able to
scale, so `scale-job` is not reused), part of the `write` policy.
For an object target the token also needs `read` on the object's kind.

**Limits.** `Metrics.Report` limits every caller, whatever path it comes by (HTTP, the task API
socket, RPC): 50 reports per second with a burst of 100 per identity, the identity being the
token's accessor or, for a workload identity, the job (`<namespace>/<job>`, shared by all its
allocations). The limit is fixed and applies per server. In addition at most one report per target
per second is accepted. Above either limit the answer is `429` with `Retry-After: 1`; refusals are
counted per reason (`acl`, `invalid`, `target`, `rate`, `bus`).

**Checks.** No new check syntax:

```hcl
group "worker" {
  count = 0

  scaling {
    min = 0
    max = 50

    policy {
      cooldown             = "5m"
      cooldown_on_scale_up = "15s"

      check "backlog" {
        metric = "reported.queue_depth"
        strategy "backlog" {
          target = 100            # items one worker can carry
        }
      }
    }
  }
  ...
}
```

The operator reports `queue_depth` for `orders/worker` every 10s from the queue's own API; the
group scales from 0 to `ceil(1240 / 100) = 13`, and back to 0 when the queue is empty.

### 5.2 Policy on a custom object (built)

A policy of a task group can scale a custom object instead of the group:

```hcl
scaling {
  min = 1
  max = 7
  policy {
    target "custom-object" {
      kind = "db.example.com/PostgresCluster"
      name = "billing"
    }
    check "lag" {
      metric = "reported.replication_lag_seconds"
      strategy "target-value" { target = 5 }
    }
  }
}
```

The decision goes to the object's scale subresource; the operator derives the group count (and does
any join or rebalance steps) from it. Cooldown and oscillation come from the object's event log. The
checks of such a policy read the metrics of the policy's task group, and with 5.1 also the values
reported for the object itself: in an object policy `reported.<name>` is the object's value and
`group.reported.<name>` the task group's; neither falls back to the other, so a stopped operator
shows as "no data".

### 5.3 Other writers of a count (built)

The scale APIs stay as they are, for people and for the plugin-based scaling (section 13):

- `Job.Scale` (`PUT /v1/job/<id>/scale`, capability `scale-job`): `norca job scale` by hand, and the
  external engine's autoscaler process. The count must be inside the group's scaling `min`/`max`.
  The change is a scaling event; the built-in autoscaler treats it as the last scaling (its cooldown
  starts), but not as its own direction change (no oscillation count).
- `CustomObject.Scale` (`PUT /v1/object/<group>/<kind>/<name>/scale`, object write): `norca object
  scale` by hand and the built-in autoscaler; it writes the kind's `scale.specPath`, adds a `Scaled`
  event, and bypasses `managed_by`.
- An operator that registers child jobs keeps the counts with `PreserveScaledCounts`, whoever set
  them.

A hand-made change on a target of an enabled built-in policy is undone by the next evaluation once
the cooldown ends. It is **allowed, not refused** (decided): refusing would break emergency use and
need a list of exceptions. The reply carries a warning and the policy's status shows it (section
10). The external engine is not concerned: it acts only on its own policies.

One change to `Job.Scale` itself (8.4): a call with an unchanged count succeeds without registering
the job again.

---

## 6. Data Structures

### 6.1 Usage report

```go
type TaskGroupUsage struct {
	// ... existing fields (Allocs, Samples, CPU*, Memory*, CPUThrottledPercent, OOMKills)

	// App holds the task metrics of the group (section 4.3, 4.4): at most
	// MaxAppMetricsPerGroup names, each with its own sample count.
	App map[string]AppUsageValue `json:",omitempty"`
}

type AppUsageValue struct {
	Avg     float64
	Max     float64
	Samples int
}

const (
	MaxAppMetricsPerGroup = 16
	MaxAppMetricNameLen   = 64
)
```

Reported values (5.1) travel in a separate message type (`ReportedMetrics`) on the server-only
subject, with the namespace, the target, the values, the report time, the `ttl` and the receiving
server.

### 6.2 Ring buffer

Each tracked group keeps its four resource values in the existing `[30]usageBucket`; app and
reported values get a ring of their own per name (`[30]valueBucket{start, weight, sum, max}`),
created on the first value and dropped with the group. Bound: 16 app + 16 reported names per group,
on top of the existing `maxUsageGroups = 100_000`. Memory per name: 30 × 32 bytes.

### 6.3 Store

Every series the store keeps stays as it is, for every node, job and group: the `norca.node.*`
series in the hosts store; the cluster, scheduler, server, bus, node group, load balancer, jobs and
nodes series; the full set of every task group (14 metrics, each `.avg` and `.max`).

**Scaled groups get more.** A group is *scaled* when an enabled policy targets it (built-in or
`engine = "external"`; a custom-object policy of the group counts) or an enabled policy's check
names it with the `/<group>/<job>@<namespace>` suffix. Every server derives the set from the scaling
policies of its state. Only scaled groups (and the objects of their policies) get these series:

| Series | Labels | From |
| --- | --- | --- |
| `norca.group.app.<name>.avg` / `.max` | `ns`, `job`, `group` | task metrics |
| `norca.group.reported.<name>.avg` / `.max` | `ns`, `job`, `group` | operator reports |
| `norca.object.reported.<name>.avg` / `.max` | `ns`, `kind`, `name` | operator reports on an object |
| `norca.scaling.desired`, `norca.scaling.running`, `norca.scaling.observed` | `ns`, `job`, `group`, `policy` (and `kind`, `name` for an object target) | the three counts of the decision model (7.5), per policy target |
| `norca.scaling.held` | the same and `reason` | 1 in an interval the target was held for that reason, 0 once after the hold ends |

The `norca.scaling.*` series are sampled by the leader at the store's sample interval into its own
store, like the autopilot gauges; each is one series (no `.avg`/`.max`).

All count toward `max_series`; a group or object that is gone is forgotten after the retention like
the other series. The long-window queries and the warmup seeding work for the app and reported values
as for the resource values.

**The cap.** When `max_series` is reached, new series are refused and counted. 5 % of `max_series`
is reserved for the series of scaled groups: the series of other groups and the other gauges are
refused at `max_series` less the reserve, the series of scaled groups (their full set and the
series above) may use the whole cap. Refused series of scaled groups are counted on their own.

**Sizing.** A large cluster (many jobs) sizes `metrics_store { max_series }` for 28 series per
group, plus 2 per app or reported name, plus 4 per scaled target (3 counts and 1 hold reason; one
more per further hold reason seen within the retention).

---

## 7. Scaling Math

### 7.1 Per-instance values: `target-value` (built)

For a value that adding instances spreads (in-flight requests, sessions, CPU):
`new = ceil(count × value / target)`, no change inside the `threshold` band (default 0.01),
`max_scale_up` / `max_scale_down` cap the step. At count 0 the new count is `ceil(value / target)`.

Example: 4 instances at 75 in-flight requests on average, target 50: `ceil(4 × 75 / 50) = 6`; with 6
instances the average falls to 50 and the count stays.

### 7.2 Shared backlog: `backlog` strategy (built, step 9)

For a value that every instance sees whole (a shared queue's length, a consumer group's lag),
`target-value` overshoots: at count 2 and a queue of 1000 with target 100 it asks for 20, then at
count 20 and a queue of 900 for 180. The `backlog` strategy divides the backlog itself:

```
new = ceil(value / target)            (for any count, including 0)
direction: up   if new > desired
           down if new < desired and value / (desired × target) < 1 − threshold
```

`desired` is the group's `count` (7.5). Its own strategy, not an option of `target-value` (decided:
the formula and the direction rule differ). Options: `target` (required, > 0), `threshold`
(default 0.1), `max_scale_up`, `max_scale_down`.
With `min = 0` the group empties when the backlog is 0 and wakes up on the first item.

Where the value comes from: a reported value (5.1, the usual case: the operator asks the queue), or a
task metric that every worker reports the same way (then the average is the backlog), or another
group's metric through the `/<group>/<job>@<namespace>` suffix (a producer group that is always
running).

### 7.3 Several checks (built)

Every check votes; **up beats none, none beats down**, and among the same direction the larger
count wins. A scale-down therefore happens only when every check wants it. An app check and a CPU
safety check side by side are the normal pattern.

### 7.4 Order of the safeguards (built; changes of 7.5 marked)

1. Schedule (if the policy has `schedule`): outside its window the policy is not evaluated.
2. Target ready; deployment gate: during a deployment `never` skips the evaluation, `up_only`
   lets only scale-ups through, and nothing while a canary waits for promotion. (*Change:* the
   default becomes `up_only` for built-in engine policies, 8.4.)
3. Cooldown (from the last scaling event of the target, whoever made it) and oscillation suspension
   (3 direction changes in 10m suspend for 15m by default): the evaluation is skipped.
4. Checks and strategies; a check without data follows `on_check_error`.
5. Winner (7.3), clamped to `min`/`max`. (*Change:* compared with `desired`; the settle rule holds
   scale-downs, 7.5.)
6. Quota ceiling: a scale-up is cut to what the namespace quota still allows (`ScalingQuotaCapped`).
7. Rate limit (10 actions/s, burst 50, cluster-wide).
8. `Job.Scale` or `CustomObject.Scale` with the autoscaler's identity; `ScalingDecision` event.

Every step that stops an evaluation is recorded in the policy's evaluation status (section 10).

### 7.5 Decision model (built)

Today the evaluator has one number for a target, the running allocations, and uses it as the
population the measured value belongs to, as what was already asked for, and as the base of the
direction. These are equal only when the group is at rest; the problems P2, P3, P11–P13 of section
8.3 are what happens when they are not. The target status gets three numbers:

| Number | Meaning | From |
| --- | --- | --- |
| `desired` | what was asked for | the group's `count`; for an object target the scale subresource's spec value |
| `running` | what runs now | the running, non-canary allocations (as today) |
| `observed` | the population the value was measured on | the average number of running allocations over the check's query window, from the task states of the group's allocations in the state store (when each started and finished; windows up to 15m); `running` for sources outside the usage pipeline, for instant queries and for longer windows |

Rules:

1. **The value is restated for the desired count, and the strategy runs with `desired`.** A value
   per instance that was measured on `observed` instances is what `desired` instances would show
   for the same load: `value × observed / desired`. With it `target-value` gives
   `ceil(observed × value / target)`, the average total load divided by the target, whatever
   happened to the population inside the window, and every strategy compares with what was asked
   for. The strategy interface is unchanged: built-in strategies and external strategy plugins get
   the same exact values.

   Values that are not per instance of the target are used as they are: a `sum` query, the usage
   of another task group, the cluster gauges read by a task group policy, a `pass-through` value,
   `fixed-value`. A value per instance with no running instance to lay it on votes for no change.
2. **A change is needed when the result differs from `desired`,** and the direction is the sign of
   that difference. Nothing is called when nothing changes.
3. **Settle rule: no scale-down while the group is not settled.** Not settled means
   `running < desired`, or allocations of the group are migrating or being replaced (a drain, a
   lost node). The hold lasts at most `settle_timeout` (default 10m); after it, the capacity link
   of 8.4 applies.
4. **Scale-up while not settled is allowed** when the result is above `desired`: the formula already
   counts on the allocations that are on their way, so a larger result means the load needs more
   than what was asked.

Why a rule biased against scaling down: a late scale-down costs some capacity for minutes; a wrong
one during a recovery costs an outage. Why no hold on scale-ups: with `observed` the formula is
right while allocations are on their way, and waiting for nodes to join would turn a capacity
problem into a latency problem.

Example (a drain during steady load): 6 instances at 50 in-flight requests each, target 50. One
node is drained, 2 allocations stop, the other 4 carry 75 each. 30s later a check with a 1m window
sees a sample-weighted average value of 60 on an average of 5 running: `ceil(5 × 60 / 50) = 6`,
equal to `desired`: nothing to do, and the two replacements start in peace. Today the same check
multiplies the 60 with the 4 that run at that instant, gets 5, calls it "up" (5 > 4), and
`Job.Scale(5)` lowers the group's count from 6 to 5 in the middle of the drain.

### 7.6 The decision flow of a policy (diagrams)

One evaluation of a built-in policy, as it will be after the fixes of 7.5 and 8.4, in two parts.
Dashed boxes are new; the others are built. Every end of the flow, a hold, "nothing to do" or a
scaling action, is written into the policy's evaluation status (section 10), and a hold that lasts
longer than `hold_warn` writes a `ScalingHeld` event.

**Part 1: gates and measuring.** The three gates (schedule, deployment, cooldown) stop an
evaluation before anything is measured; then the checks turn the measured values into one result.

```mermaid
flowchart TD
  START(["Policy is due (evaluation_interval)"]) --> SCH{"Inside the schedule<br/>of the policy?"}
  SCH -->|"no"| H_SCH["Hold: schedule"]
  SCH -->|"yes"| DEP{"Deployment of the job?"}
  DEP -->|"never, canary not promoted,<br/>or waits at the approval gate"| H_DEP["Hold: deployment,<br/>canary, gate"]
  DEP -->|"running, up_only"| UPONLY["Scale-ups only"]
  DEP -->|"none"| CD{"Cooldown or<br/>oscillation suspension?"}
  UPONLY --> CD
  CD -->|"yes"| H_CD["Hold: cooldown, suspended"]
  CD -->|"no"| TARGET["Read the target:<br/>desired, running, observed"]
  TARGET --> CHECKS["Every check: value over its query window,<br/>strategy with observed gives a vote"]
  CHECKS -->|"a check has no data and<br/>on_check_error = fail"| H_ND["Hold: no data"]
  CHECKS --> WIN["Winner: up beats none beats down,<br/>larger count wins; clamp to min and max"]
  WIN --> RESULT(["Result: one count<br/>(second diagram)"])

  classDef new stroke-width:3px,stroke-dasharray:6 4
  class TARGET new
```

**Part 2: decision and action.** The two directions are treated differently on purpose: a lower
result waits until the group is settled, a higher result is only limited by what can be had
(quota, capacity).

```mermaid
flowchart TD
  RESULT(["Result of the checks: one count<br/>(first diagram)"]) --> CMP{"Result compared<br/>with desired"}
  CMP -->|"equal"| NOOP(["Nothing to do, nothing is called"])
  CMP -->|"lower"| UO{"Scale-ups only?<br/>(deployment, up_only)"}
  UO -->|"yes"| H_DEP["Hold: deployment"]
  UO -->|"no"| SETTLED{"Group settled?<br/>running = desired, nothing<br/>migrating or being replaced"}
  SETTLED -->|"no, within settle_timeout"| H_SET["Hold: settling"]
  SETTLED -->|"yes, or settle_timeout is over"| GUARD
  CMP -->|"higher"| QUOTA{"Room in the<br/>namespace quota?"}
  QUOTA -->|"none"| H_Q["Hold: quota"]
  QUOTA -->|"some: cut to what fits"| CAPACITY{"Missing allocations blocked<br/>and node scaling cannot help?"}
  QUOTA -->|"enough"| CAPACITY
  CAPACITY -->|"yes, after settle_timeout"| H_CAP["Hold: capacity"]
  CAPACITY -->|"no"| GUARD{"Oscillation guard<br/>and rate limit"}
  GUARD -->|"too many direction changes"| H_OSC["Suspend the target"]
  GUARD -->|"over the rate limit"| H_RL["Hold: rate limit"]
  GUARD -->|"pass"| ACT(["Job.Scale or CustomObject.Scale<br/>ScalingDecision event, cooldown starts"])

  classDef new stroke-width:3px,stroke-dasharray:6 4
  class CMP,NOOP,SETTLED,H_SET,CAPACITY,H_CAP new
```

---

## 8. Datacenters, Regions and Node Scaling

This section describes the datacenter and region side of scaling as it is built, how the task group
scaler (called the *app scaler* below) and the node scaler depend on each other, the problems found
in the code on 2026-11-12 (8.3) and the fixes decided for them (8.4).

### 8.1 How it works today (built)

**Region.** Every region has its own leader and its own autoscaler. Policies, scaling events, the
usage window, the metrics store, namespace quotas and the `NodeGroup` / `NodeProvider` objects are
all per region; nothing is replicated across regions. A check cannot read a value of another region.

**One region per job.** A job belongs to one region. An application in several regions is one job
per region; each region's autoscaler scales its own job on its own load, with the job's own
`scaling { min max }`; there is no common count or common maximum.

**Datacenter.** A task group has **one count for all of its `datacenters`**. Where an allocation goes
is the scheduler's choice: `datacenters` and the node pool are hard limits, `spread` on
`${node.datacenter}` and affinities are scores, `distinct_property` on the datacenter is a hard cap.
The usage of a group is aggregated over every node that runs it; the datacenter of the reporting
node is not kept (store labels `ns`, `job`, `group` only).

**What the app scaler counts.** The current count of a target is the number of **running,
non-canary** allocations of the group (`readTarget`, same rule as `Job.ScaleStatus`), not the
group's `count`. Allocations that are placed but not running yet, blocked by missing capacity, or
being migrated are not counted.

**Node scaling** (cluster scaling plan, built in phases 0–4):

- A `NodeGroup` is pool × datacenter [× class]; its `spec.replicas` is written by the same
  autoscaler, the `norca-nodescaler` operator creates and removes the machines.
- **Blocked work trigger** (`demand.go`): the blocked evaluations of the leader are packed into
  virtual nodes of the groups that could take the work (the job's datacenters and pool, the class
  constraint, `distinct_hosts`, static ports, `distinct_property` on dc/pool, `spill`); which group
  of a pool grows is the pool's **expander**: `spread` (default: fewest projected nodes), `fill`,
  `priority`, `weighted`. Nodes on their way are counted, so the same work is not asked for twice.
  Pool limits `max_nodes`, `max_step`. Not held by the group's cooldown.
- **Ahead-of-time checks** (allocated share, headroom) on the cluster gauges, held by the cooldown.
- **Scale down** (`scaledown.go`): only by the group's `scale_down` block, one node per pool at a
  time, the largest group first (keeps the datacenters even), when no blocked work could use the
  group, its allocated share without one node is below `utilization_below`, the headroom is still
  covered, `delay_after_add` has passed, and the operator does not veto (`ScaleDownBlocked`).
  The operator drains the node it picks.
- Schedule windows on a group's `min`/`max`; rolling replacement and node age also drain nodes.

### 8.2 How the two scalers depend on each other

```
 load rises
   │
   ▼
 app check (every evaluation_interval, 10s) ── count from RUNNING allocs ──► Job.Scale(count ↑)
   │
   ▼
 scheduler: places what fits ──► the rest is a blocked evaluation (per dc/pool)
   │
   ▼
 node demand loop (node_scaling interval) ──► expander ──► NodeGroup spec.replicas ↑
   │
   ▼
 operator creates machines ──► join (cloud: minutes; slow_after 5m, deadline 15m)
   │
   ▼
 blocked allocations placed ──► running ↑ ──► per-instance load ↓ ──► app check settles

 load falls
   │
   ▼
 app check ──► Job.Scale(count ↓) ──► allocations stop ──► allocated share ↓
   │
   ▼
 after unneeded_for: scale_down lowers one group by one ──► operator DRAINS a node
   │
   ▼
 the node's allocations migrate (stop, then start elsewhere) ──► running dips meanwhile
```

The app scaler reacts in seconds, the node scaler in minutes. Every problem below comes from one
side acting on a state the other side has not finished changing.

### 8.3 Problems

Found by reading the code on 2026-11-12; the code detail of each is in
[application-scaling-review-report.md](application-scaling-review-report.md) (findings F1–F14). None
is reproduced by a test yet: the first step of every fix is a test that fails on `main`.

| # | Problem | Cause in the code | Effect | Fix (decided, 8.4) | Weight |
| --- | --- | --- | --- | --- | --- |
| P1 | **A new job version resets the scaled count.** | `Job.Register` keeps the counts only with `PreserveCounts`; `norca job run -preserve-counts` is off by default; other API callers do not set it. | Every deploy sets the group back to the jobspec count; the deployment then holds the autoscaler. Every engine is affected. | Counts kept on register | high |
| P2 | **The app scaler does not see allocations that are on their way.** | The count is the running allocations; starting and blocked ones are invisible. A computed count below the group's `count` is written as it is, even for an "up" decision. | Work that node scaling is already buying machines for is cancelled; repeated requests while nodes join. | Decision model | high |
| P3 | **Migrations and lost nodes give wrong-direction decisions.** | The value is an average over the query window (1m by default), the count is the running allocations at its end. | When the running count drops inside the window, the product is too small: a scale-down during a drain or a datacenter loss. | Decision model | high |
| P4 | **One count and one average for all datacenters.** | No datacenter in the usage; the count is per group. | A hot datacenter is averaged away. | Pattern documented now; `dc` label later | medium |
| P5 | **The node scaler ignores the job's spread and affinities.** | The demand items carry datacenters, pool, class and `distinct_*` only. | New nodes can all go to one datacenter of a job that asked for an even spread. | Spread first | medium |
| P6 | **The limits of the two scalers do not know each other.** | The app scaler knows the namespace quota only. | A count that can never run. | Capacity link | medium |
| P7 | **A datacenter loss and its return are handled wrongly.** | App side: P3. Node side: no health filter on the blocked-work candidates (the `spread` expander can pick the dead datacenter's group); the scale-down lowers the group whose own share is low, which is the returned, empty datacenter. | Replacement capacity asked in the wrong place; the cluster stays unbalanced after the return. | Decision model; health filter; balance | high |
| P8 | **Regions are independent.** | Region-local design: a job belongs to one region. A backlog shared by regions is scaled in full in each. A deployment that waits at the approval gate is `pending`, and the reconciler places nothing new. | Over-provisioning on shared backlogs; holds nobody sees. | Visible hold; one job per region with its own bounds; SDK shares | medium |
| P9 | **Schedules are not linked.** | A policy `schedule` and a `NodeGroup` window are independent. | A scheduled scale-up waits for machines. | Pre-warm, later | low |
| P10 | **Deployments and canaries hold the app scaler, unseen.** | `never` is the default of `scale_during_deployment`; holds are debug log lines. | Long, invisible holds. | `up_only` default for the built-in engine; visible hold | medium |
| P11 | **The evaluator compares the result with the running allocations, not with the group's `count`.** | `scalingNeeded(action, currentCount)` with `currentCount` = running. | "A change is needed" although the count already is what the check wants, whenever the group is not fully running. | Decision model | high |
| P12 | **`Job.Scale` with an unchanged count does everything.** | No shortcut: job registration (Raft), an evaluation and a scaling event. | With P11: writes for nothing on every cooldown. | No-change scaling | high |
| P13 | **A no-change event starts the long cooldown.** | `cooldownUntil` takes the newest event; one that does not raise the count gets `cooldown`, not `cooldown_on_scale_up`. | With P11 and P12: after a scale-up that is still starting, the group is locked for the long cooldown (5m by default) while the load rises. | No-change scaling | high |
| P14 | **Why a policy does nothing cannot be seen.** | Skipped evaluations are debug log lines and counters. | Every "the autoscaler does nothing" needs a log session. | Evaluation status | medium |
| P15 | **A job with wildcard datacenters cannot grow an empty datacenter.** | The datacenters of blocked work are those that had a ready node when the evaluation ran, plus the job's explicit names; a pattern (`*`, the default of `datacenters`, or `dc-*`) adds nothing (`blockedDatacenters`). | A node group of a datacenter without nodes (min 0, or all its nodes gone) is never a candidate for such jobs: no scale from zero per datacenter. | 8.6 | high |
| P16 | **A node group has no capacity numbers of its own.** | The gauges are by datacenter, pool and class (`sampleCapacity`); nothing forbids two groups with the same three, and class "" is every node of the datacenter and pool. Nodes the operator did not create count too. | Allocated share, headroom and scale-down of a group are computed on foreign nodes: double headroom for two groups of one datacenter, a class-less group that sees the GPU group's nodes, static nodes that hide a group's low use. | 8.6 | medium |
| P17 | **The pool maximum counts the dead datacenter's nodes.** | `max_nodes` is checked against the sum of `spec.replicas`, whatever runs (`apply`). | After a datacenter loss the other datacenters can grow only by what was left under the maximum, not into the lost capacity. | 8.6 | medium |
| P18 | **No reserve for a datacenter loss.** | The headroom is per group, against its own datacenter. | Replacement capacity is bought after the loss: the lost work waits for machines (minutes). | 8.6 (opt-in) | medium |
| P19 | **Windows are in UTC only.** | `NodeGroup` schedule windows and policy schedules are cron expressions in UTC. | In a region with daylight saving the business hours move by an hour twice a year. | 8.6 | low |
| P20 | **Node scaling itself can sit in the lost datacenter.** | The operator pack asks for `distinct_hosts`, not for different datacenters; where a provider runs is free. | Both operator instances, or the provider every group depends on, can be lost with the datacenter: no node is created until they are placed again, exactly when nodes are needed. | 8.6 | medium |
| P21 | **Rolling replacement is per group.** | `rolling.max_unavailable` holds within a group; nothing coordinates the groups of a pool. | A template change replaces nodes in every datacenter at the same time: migrations everywhere at once (the surge keeps the capacity, disruption budgets protect the jobs). | 8.6 (later) | low |
| P22 | **A node that is down while its instance runs is never repaired.** | The operator counts it neither as ready nor as joining and does nothing; the autoscaler does not lower a group whose `spec.replicas` differs from its ready nodes. | The node holds a place under the group's maximum for good, and the group is never scaled down. | 8.6 | medium |

**The common cause of P2, P3, P11, P12 and P13:** the app scaler has one number, the running
allocations, and uses it as the population the value belongs to, as what was already asked for, and
as the base of the direction. These are equal only when the group is at rest.

### 8.4 Fixes (decided 2026-11-12)

**Decision model** (P2, P3, P7 app side, P11): section 7.5. One rule replaces the earlier proposals
of a capacity wait, an "up never lowers" guard and a recovery gate.

**No-change scaling** (P12, P13):

- `Job.Scale` with `count == previous` succeeds without registering the job or creating an
  evaluation. A scaling event is still written when the caller sent a message or an error (events
  are used as a log by the external engine), marked as unchanged.
- `cooldownUntil` and `lastScaleUp` skip events whose count did not change (also for events already
  stored).

**Counts kept on register** (P1): `Job.Register` keeps the current count of every group that has
an **enabled** scaling policy, of any engine, unless the request sets `ResetCounts`
(`norca job run -reset-counts`). `-preserve-counts` keeps its meaning for groups without a policy.
A group whose policy is disabled or removed takes the jobspec count.

**Evaluation status and visible holds** (P14, P10, P8): section 10. Deployments that wait at the
approval gate and unpromoted canaries keep their hold (the reconciler places nothing there), and the
hold is shown.

**`scale_during_deployment` is `up_only` by default for the built-in engine** (D7, decided as
Q30 option B and built in two steps):

1. *Scaling is not a new version of the job.* Found while building: `Job.Scale` registered the job
   again, so a scale-up during a running deployment got a new version (`upsertJobImpl`), and the
   reconciler cancelled the running deployment as that of an older job
   (`cancelUnneededDeployments`) and started another. Outside a deployment every scaling started a
   deployment of its own; one whose allocations could not be placed ran until its progress
   deadline and held the policy with the reason `deployment`. Now `Job.Scale` sends its register
   request with `ScaleGroup`, and the FSM applies it with `state.ScaleJob`: the count of the one
   group is set on the stored job (whatever version is stored when the request is applied), and
   the version and `JobModifyIndex` are kept. The scheduler starts no deployment for allocations
   added to a version that already runs and does not cancel a deployment of the same version. Side effects, all wanted: the scaled version stays
   the stable one and keeps its submission (job file), and scaling no longer pushes the real
   versions out of the tracked ones. `norca job history` shows no version for a scaling; the
   scaling events are its record. Registering a job with another count is still a new version.
2. *The default.* `autoscaler.ScaleDuringDeployment` is the one place: what the policy sets
   applies to every caller; a policy that sets nothing is `up_only` for the built-in autoscaler's
   own scaling of a policy of its engine and `never` for the external engine and a scale by hand.
   The evaluation and the deployment check of `Job.Scale` both use it.

3. *What scaling adds is not the work of the group's deployment* (the user allowed the change of
   the deployment handling, 2026-11-12). Keeping the version makes the deployment of that version
   stay the deployment of the group, and two things were wrong with the allocations a scale-up
   then adds. First, as part of the deployment, one that could never be placed kept it running
   until its progress deadline failed it (and `auto_revert` took back a good rollout). Second,
   found by reading `computeReplacements`: for a group whose deployment **failed**, the scheduler
   makes no placements except replacements, so such a group could not be scaled up at all until a
   new version was registered (before step 1 a scaling made a new version and a new deployment,
   which hid this and resumed the failed rollout). Now `state.ScaleJob` records what scaling added
   on the deployment (`DeploymentState.ScaleAdded`, while the deployment is running, paused,
   pending or failed; a scale-down takes away what was added first), and the reconciler marks
   that many placements of new allocations, those with the highest indexes of the group, as
   outside the deployment (`scheduler/reconcile_scale.go`): placed without the deployment ID, not
   waited for by the deployment (it is complete when its own allocations are), and not held by a
   failed deployment. A paused deployment and one waiting at the approval gate hold them like
   every placement. Replacements keep the place of what they replace. Without a
   scaling nothing changes. A first form of the rule (indexes at or above the desired total) broke
   an existing reconciler test whose deployment has a desired total below the count without any
   scaling; hence the explicit record.

With step 3 the capacity hold needs no special case for deployments (a rule of step 2 that did not
wait for `settle_timeout` during a deployment was taken out again).

**Node scaling** (P5, P7):

- *Health filter.* A group gets no blocked work while its operator reports `JoinFailing`,
  `ProviderAvailable=false` or `NoBootstrap`: no machine can be made for it. A group of whose
  expected nodes (its scale less those joining) fewer than half have been ready for 2 minutes gets
  work only when no healthy group can take it (as built: a node that died in the only group there
  is must still be replaced, so that case is not left without nodes). Both are told once with a
  `ScalingNodeBlocked` event.
- *Spread first.* The demand item carries the job's datacenter spread targets and datacenter
  affinities. Among the healthy candidates the datacenters below the job's target are taken first;
  the pool's expander decides among equals.
- *Balance in the scale-down.* When a group of a pool is unneeded (the rule that was there: its
  own nodes little used for `unneeded_for`), the node that goes is one of the group furthest above
  its share of the pool's ready nodes (`weight`), if that group may be lowered and is at least a
  node above its share; otherwise the unneeded group itself. On by default; `balance = false` per
  pool keeps the old rule. One node per pool per `unneeded_for`, disruption budgets apply as for
  every drain.

  As built, differing from the first text: the trigger is not "the pool as a whole is below
  `utilization_below`". After a loss the pool holds about twice what it needs and is still above
  that threshold (8 of 13 nodes used is 61%), so nothing would ever be removed. The trigger stayed
  what it was; only which group gives the node changed. If blocked work raises the lowered group
  again within 30 minutes, its work could not move (jobs bound to that datacenter): the balance of
  the pool is switched off for 6 hours and a `ScalingNodeBlocked` event says so.

**Capacity link** (P6): when `settle_timeout` ends and the group's missing allocations are blocked
work that node scaling reports as not helpable (no group, group or pool maximum, too large,
unverifiable), the app scaler stops raising the count (`ScalingHeld`, reason `capacity`) and may
lower it again. It never lowers the count to "what runs" by itself: that stays with the checks.

**Regions** (P8):

- Regions stay independent; no check reads another region.
- A job belongs to one region (there are no multiregion jobs; they were removed). The scaling bounds
  of a region are the `scaling { min max }` of that region's job: one job per region, each with its
  own bounds.
- A backlog shared by several regions: the operator runs in every region and reports to its own
  region only that region's share, `controller.BacklogShare(total, weights, region)` or
  `Controller.ReportMetricsShare(...)`; the weights are the operator's own configuration. The share
  goes through the client of the controller, so to the region that client talks to; the helper
  routes nowhere else. No cross-region call and no takeover of a silent region's share (it would
  need cross-region reads).
- A silent region behaves like any check without data: no valid value, `ScalingCheckNoData` once,
  and with `on_check_error = "fail"` (or no other check with a value) the count is held. The other
  regions do not change their share.

**Later, by need:**

| Item | State | Why |
| --- | --- | --- |
| Pre-warm (P9): scheduled `fixed-value` policies give their coming allocations to node scaling `prewarm` before the window (`node_scaling { prewarm }`, off by default); pre-warmed nodes are not lowered before the window starts | decided, built last | No defect; the node group windows cover it by hand. |
| `dc` label on the group usage, `?dc=` selector, an operation over datacenters (P4) | later | More series and a report change; "one group per datacenter, each with its own policy" works today and is documented. |
| File sink `metrics.json` (4.4) | later | The loopback endpoint covers most tasks. |
| Envoy and network values (4.5) | not until asked | No admin endpoint in the sidecar today. |
| A per-datacenter count inside one group; reading another region's metrics | no | Scheduler and jobspec change; against the region-local design. |

### 8.5 External engine and plugins

The plugin-based scaling stays as it is (section 13). The built-in autoscaler shares the cooldown
with any other writer: a real count change made by the external engine or by hand starts the
built-in policy's cooldown, but only the built-in engine's own changes count for the oscillation
guard. What each fix means for the plugin path:

| Fix | External engine, plugins, hand-made scaling |
| --- | --- |
| Decision model, capacity link, evaluation status | Not affected: built-in engine only. External strategy plugins used by built-in checks keep their interface; they run with the desired count and the restated value (7.5). |
| No-change scaling | `Job.Scale` with an unchanged count still succeeds; it no longer registers the job. An event is written as before when a message or error was sent. |
| Counts kept on register | Applies to enabled policies of the external engine too: its counts are not reset by a deploy either. |
| `up_only` default | Built-in engine only; the external engine and `norca job scale` keep `never`. |
| Node scaling fixes | Independent of the engine of the job's policy. |

Regression tests of the plugin path (an external-engine policy, an external APM and strategy
plugin, `nomad-apm` queries) are part of every step.

### 8.6 Node scaling by datacenter and region: second review (decided 2026-11-12)

The first review looked from the app scaler; this one from node scaling. The fixes below were
accepted as proposed (D19–D26).

**How node scaling sees a datacenter and a region (built):**

- A group belongs to one datacenter and one pool (immutable), optionally one class. Groups of a pool
  in several datacenters are tied together only by the pool's expander, `max_nodes` and `max_step`
  and by the scale-down's "one group of a pool at a time".
- What a group has and uses is read from the cluster gauges of its datacenter, pool and class
  (average of the last 2 minutes), or its ready nodes from the operator's `status.replicas`.
- Where blocked work may go is the list of datacenters that had ready nodes for the job plus the
  job's explicit `datacenters`.
- A region is the whole world of node scaling: its settings are in the servers' configuration of
  that region, its groups, providers and operator are the region's own. The state of the loop
  (how long a group has been unneeded, what was told) is in the leader's memory and starts again
  after a leader change, in the safe direction (a scale-down waits `unneeded_for` again).
- Allocations of a lost node that the job keeps as `unknown` (`disconnect` block) are not blocked
  work: node scaling does not react until the job gives them up. With the settle rule (7.5) the app
  scaler holds its scale-downs for that time.

**Fixes:**

- **P15, wildcard datacenters.** The demand item keeps the job's datacenter patterns; a group is a
  candidate when its datacenter matches a pattern, whether it has nodes or not. With the health
  filter (8.4) a dead datacenter is still left out.
- **P16, capacity per node group.** The servers sample the capacity gauges also by node group
  (label `node_group`, from the node meta `norca.node_group` the operator already sets); the
  allocated share, the headroom and the scale-down of a group use its own series. The series by
  datacenter, pool and class stay for the UI and for groups whose nodes carry no mark. Nodes the
  operator did not create no longer count into a group.
- **P17, pool maximum during a loss.** The nodes of an unhealthy group that are not ready do not
  count against `max_nodes` while the group is unhealthy. When they return and the pool is above
  its maximum, it is lowered a node at a time (the balance-aware scale-down picks the group).
  Cost: for the time of the overlap the pool can hold up to the lost group's size more than its
  maximum; a per-pool setting `max_nodes_counts = "spec"` keeps today's strict count.
- **P18, reserve for a datacenter loss (opt-in).** `pool "x" { reserve_datacenter_loss = true }`:
  the headroom of each group is raised so that the pool without its largest datacenter still holds
  the allocated work. For n even datacenters that is 1/(n−1) more capacity; off by default.

  As built (`reserve.go`): every group keeps free the share it would get of the work of the other
  datacenter that carries the most, split by the `weight` of the groups; with node sizes known the
  work is counted in CPU and memory, so groups of different nodes stand in for each other. The
  reserve and the headroom are one "free capacity ahead of the work" (the larger applies), in the
  raise and in `unneeded` of the scale-down, so the scale-down does not take the reserve. Added
  while building: **no reserve is kept while a group of the pool is not healthy** (the reserve is
  what the lost work is placed on; otherwise the two datacenters left would buy a second reserve,
  100% more), nor when a group's gauges can't be read or the pool is in one datacenter. The
  decision's check stays `headroom`; the reason names the reserve and the datacenter.
- **P19, time zones.** An optional `time_zone` (IANA name) on a `NodeGroup` schedule window and on
  a policy `schedule`; UTC when it is not set.
- **P20, placement of node scaling.** The operator pack spreads its instances over datacenters
  (a `spread` on `${node.datacenter}` next to `distinct_hosts`).

  The provider is different. Checked on 2026-11-12 (`norca-platform/provider/registrar`,
  `nodescaler/operator/providers.go`, the `norca-provider` pack): **two provider instances under
  one name are possible but are not a standby, and are not supported.** A `NodeProvider` object
  has one `spec.endpoint`; `Apply` has no lock, so the instance that registered last owns the
  endpoint, while every instance keeps the heartbeat fresh. If the instance behind the endpoint
  dies without a clean exit, the heartbeat still looks alive and the operator's calls fail
  (`ProviderAvailable` stays true): the failure is hidden. Only a clean exit hands over (it deletes
  the object, the other instance registers again within its heartbeat interval). The pack therefore
  runs one instance on purpose (`count = 1`; some platforms keep state in the process).

  What makes a provider survive a datacenter loss is being placed again: the provider job must be
  allowed in at least two datacenters (the pack's `datacenters`), outside the scaled pools. The
  new instance registers its own endpoint; until then the groups of the provider are left out by
  the health filter (nothing could be created anyway). The pack refuses a single datacenter unless
  `allow_single_datacenter = true`, and the provider documentation says why. A real standby (a
  lease in the object's status, taken over when it expires) is a later item, by need: the creates
  are already idempotent by `request_id`, so nothing else stands in its way.
- **P21, rolling by pool (later).** A pool-level limit so that the groups of a pool replace nodes
  one datacenter at a time; documented as a known behaviour until then.
- **P22, repair.** An instance whose node has been down for `repair.after` (default 15m) is
  deleted; the group is then one short of its scale and asks for a new one (as built: no surge is
  needed, the node carries nothing). Not while half or more of the group's nodes are down, at least
  two: that is a datacenter problem, not a node problem, and replacing would only fail; the
  condition `RepairHeld` says so. One node down is never too many, so the only node of a group is
  repaired. `spec.repair { enabled, after }`.

**How they meet the decided fixes:** P15 and P16 belong to step 4 of the build order (the health
filter and the balance need a group's own numbers and the full candidate list to be right); P17
makes the capacity link (8.4) tell the truth after a loss; P22 removes the case where a group can
never be lowered, which the balance-aware scale-down would otherwise stumble on.

### 8.7 The decision flow of node scaling (diagram)

One look of node scaling at a region, after the fixes of 8.4 and 8.6. Dashed boxes are new. The two
links to the app scaler are at the ends: work that cannot be helped becomes the app scaler's
`capacity` hold, and a node that is drained makes the groups on it unsettled, which holds their
scale-downs (7.5).

```mermaid
flowchart TD
  LOOK(["Every node_scaling interval (30s), per region"]) --> WORK["Blocked work: blocked evaluations<br/>waiting for capacity, largest first"]
  LOOK --> DOWN

  subgraph UP["Raising a node group"]
    WORK --> CAND["Candidate groups: datacenter matches the job's<br/>datacenters (names and patterns), pool or spill,<br/>class, node size, distinct constraints"]
    CAND --> HEALTH{"Group healthy?<br/>operator conditions,<br/>ready nodes"}
    HEALTH -->|"no"| LEFT["Left out"]
    HEALTH -->|"yes"| ONWAY{"Fits a node that is<br/>already on its way?"}
    ONWAY -->|"yes"| PLACED["Counted on that node,<br/>no new node"]
    ONWAY -->|"no"| SPREAD["Datacenters below the job's<br/>spread target first"]
    SPREAD --> EXP["Expander of the pool:<br/>spread, fill, priority, weighted"]
    EXP --> LIMITS
    AHEAD["Ahead of the work: headroom, window minimum,<br/>reserve for a datacenter loss, pre-warm"] --> LIMITS
    LIMITS{"Within the group maximum,<br/>pool max_nodes and max_step?"}
    LIMITS -->|"yes"| RAISE(["spec.replicas raised, status.decision written<br/>the operator creates the machines"])
    LIMITS -->|"no"| NOHELP["Cannot be helped"]
    LEFT --> NOHELP
    NOHELP --> TOLD["ScalingNodeBlocked event<br/>the app scaler holds: capacity"]
  end

  subgraph DOWNSG["Lowering a node group"]
    DOWN{"Pool below utilization_below without one node,<br/>headroom covered, no blocked work could use it,<br/>for unneeded_for?"}
    DOWN -->|"no"| KEEP(["Nothing"])
    DOWN -->|"yes"| PICK["Group most above its share<br/>of the pool (balance)"]
    PICK --> VETO{"Operator vetoes?<br/>ScaleDownBlocked"}
    VETO -->|"yes"| BACK["Scale set back,<br/>retry after the veto time"]
    VETO -->|"no"| LOWER(["spec.replicas lowered by one<br/>the operator picks and drains a node"])
    LOWER --> SETTLE["Allocations migrate:<br/>the app scaler holds its scale-downs (settling)"]
  end

  classDef new stroke-width:3px,stroke-dasharray:6 4
  class HEALTH,LEFT,SPREAD,TOLD,PICK,SETTLE new
```

---

## 9. Configuration

Keys marked *new* are built with steps 7–9; *later* ones are not planned yet.

### 9.1 Server

```hcl
server {
  autoscaler {
    enabled                 = true
    default_engine          = "builtin"
    client_metrics_interval = "10s"   # client report interval and window
    metrics_window          = "5m"    # leader ring buffer (30 buckets)
    oscillation_window      = "10m"
    oscillation_threshold   = 3
    oscillation_suspend     = "15m"

    settle_timeout   = "10m"          # longest hold of scale-downs while a group settles (7.5)
    hold_warn        = "10m"          # a hold longer than this writes ScalingHeld (10)
    reported_ttl_max = "5m"           # new: upper bound of a reported value's ttl (5.1)

    node_scaling {
      pool "workers" {
        balance                 = true      # balance-aware scale-down (8.4), default true
        max_nodes_counts        = "ready"   # "ready" (default) leaves the not-ready nodes of an
                                            #      unhealthy group out of max_nodes; "spec" is strict (8.6)
        reserve_datacenter_loss = false     # reserve for the loss of a datacenter (8.6)
      }
      prewarm = "0s"                  # later: pre-warm for scheduled fixed-value policies
    }
  }

  metrics_store {
    retention = "30d"                 # long windows and warmup read from here
  }
}
```

### 9.2 Client

```hcl
client {
  usage {
    enabled = true

    app_metrics        = true         # new: read the `metrics` blocks (4.3)
    app_scrape_timeout = "2s"         # new
  }
}
```

### 9.3 Jobspec and CLI

New: the group's `metrics` block (4.3), the `backlog` strategy (7.2), the check metric names
`group.*`, `app.<name>` and `reported.<name>` (4.1). Built: `norca job run -reset-counts` (8.4);
`scale_during_deployment` defaults to `up_only` for built-in engine policies. Everything else in the
examples is built.

### 9.4 Node groups and packs (8.6)

New: `spec.repair { after = "15m" }` of a `NodeGroup` (repair of a node that is down while its
instance runs; not while half or more of the group is down); `time_zone` on a `NodeGroup` schedule
window and on a policy `schedule` (later); the capacity gauges with the label `node_group`; a
datacenter `spread` in the `nodescaler-operator` pack; `allow_single_datacenter` in the
`norca-provider` pack.

---

## 10. Visibility

**Evaluation status (built).** The leader keeps the last evaluation of every built-in policy in
memory: its time, each check's value and vote, the three numbers of the target (7.5), the result,
and why nothing was done. It is served at `GET /v1/scaling/policy/<id>/status`
(`Scaling.GetPolicyStatus`, `api.Scaling().GetPolicyStatus`), always by the leader and with the
permissions of the policy, and shown by `norca scaling policy info` (the UI policy page is not done
yet). As built it is a sub-resource, not a part of the policy: the stored policy carries nothing
that lives only in memory. After a leader change it is empty until the first evaluation.

| Hold reason | Meaning |
| --- | --- |
| `schedule` | outside the policy's window |
| `deployment`, `canary`, `gate` | a deployment runs; canaries wait for promotion; the deployment waits at the approval gate (`norca deployment run`) |
| `cooldown`, `suspended` | cooldown after a count change; oscillation suspension |
| `settling` | scale-down held: allocations starting, blocked, migrating or being replaced |
| `no data` | a check has no valid value (`on_check_error` decides) |
| `quota`, `capacity` | capped by the namespace quota; node scaling cannot help the work |
| `rate limit` | dropped by the cluster-wide limit, retried at the next interval |

**Events.** `ScalingDecision` and `ScalingQuotaCapped` (built). New: `ScalingHeld` with the reason,
once when a hold has lasted `hold_warn`, and once when it ends; `ScalingCheckNoData` once per check
and transition into "no data" (a stopped operator is noticed).

**Series.** The app and reported values of scaled groups are stored like the other group series
and drawn on the task group page and the policy page; read with `GET /v1/metrics/history` and
`/v1/metrics/series` (which marks the scaled groups). The page of a scaled group has a combined
chart: the load (the check's metric, else CPU), `desired` and `running`, and a band for the time
the group was held, with the reason (`norca.scaling.*`, 6.3).

**Hand-made changes.** A `Job.Scale` or `CustomObject.Scale` by another caller on the target of an
enabled built-in policy is allowed; the reply carries a warning, and the status shows "changed by
hand, the policy resumes after the cooldown".

**Agent metrics.** Reads failed per client, reports refused per server and reason, holds by
reason, app and reported values dropped for unscaled groups.

---

## 11. Security

- The client connects only to the allocation's own address and declared port; no redirects; size
  and time limits; the allowlist bounds what is parsed.
- The file sink (later) is read through `os.OpenRoot` on the allocation directory: no link leaves
  it.
- A client report is accepted only from the node that runs the allocations (built check), so a node
  cannot feed values for groups it does not run.
- Reported values need the `submit-metrics` capability on the target's namespace (it does not allow
  scaling); the subjects they travel on are writable by servers only; every identity is limited to
  50 reports per second per server (5.1).
- Every scaling action is made with the autoscaler's own identity and recorded as a scaling event.

---

## 12. Build Order

The fixes of the built scalers come first: the application metrics multiply how often the scaler
acts (scale from zero, backlog steps), and would multiply the effect of the defects. Each step
starts with tests that fail on `main`, keeps the plugin path's regression tests green, and ends
with docs in norca-doc and the clean room record.

| Step | Content | Proof |
| --- | --- | --- |
| 1 | No-change scaling (P12, P13) | Unit: a scale-up followed by an evaluation while allocations start writes nothing and leaves `cooldown_on_scale_up` in force. |
| 2 | Decision model (7.5; P2, P3, P11) | A simulation test in the autoscaler package: fake clock, a load model, allocations that start late, drains, a lost node. Asserts: no scale-down while unsettled, convergence to `ceil(load / target)`, no call without a change. |
| 3 | Counts kept on register (P1); evaluation status, `ScalingHeld`, `up_only` default bound to the engine (P14, P10, P8) | Unit and API tests; an external-engine policy behaves as before. |
| now | Packs: datacenter spread of the operator, the provider allowed in two datacenters (P20) | Pack render tests; a registry change only. |
| 4 | Node scaling: datacenter patterns of the job (P15), capacity per node group (P16), health filter, spread first, balance (P5, P7), pool maximum during a loss (P17); operator: repair of down nodes (P22) | `demand` and `scaledown` test cases, operator tests; lab: the `nodescaler` case with a datacenter switched off and back on, a group of an empty datacenter grown by a job with `datacenters = ["*"]`, a node stopped under a running instance. |
| 4b | Reserve for a datacenter loss, opt-in (P18) | Unit; lab: with the reserve, the work of a switched-off datacenter is placed without new nodes. |
| 5 | Capacity link (P6) | Unit; lab: an app `max` above the pool's `max_nodes`. |
| 6 | Lab case for the whole: an app policy on node groups, a load step, a deploy under load, a node scale-down under load | A passed run. |
| 7 | Task metrics: `App` values in the report, ring per name, store series of scaled groups, the `metrics` block with Prometheus text and flat JSON, `group.*` and `app.*` names, the `norca.scaling.*` series, the reserve for scaled groups, UI series and the combined chart | Unit; lab: an API scaled on in-flight requests. |
| 8 | Operator-reported metrics: API, SDK, subject, `ttl`, `submit-metrics`, the limit per identity, `ScalingCheckNoData` | Unit; lab with a small operator. |
| 9 | `backlog` strategy; reports on custom objects; SDK shares | Lab: a queue worker scaled 0 → N → 0 by an operator's reports. |
| later | Pre-warm, `dc` label, file sink (8.4); `time_zone` (P19), rolling by pool (P21), a provider standby by lease (8.6) | — |

---

## 13. Decisions

**From other designs, applied here:**

- Norca never relies on an external metrics system; external outputs are additions only
  (OpenTelemetry plan, 2026-11-10).
- The usage report travels on the system bus only; every server stores everything (metrics store,
  2026-10-30).
- Application metrics in the store (family 2) are built from this design, not separately
  (metric storage update §8.1, 2026-11-07).
- No released versions: no compatibility work, except for the plugin-based scaling below.

**Decided 2026-11-12:**

| # | Decision | Was |
| --- | --- | --- |
| D1 | **Operator-driven scaling: one way.** The operator reports metrics and a policy decides (5.1). Not supported as patterns: the operator scaling directly, and the operator reporting a desired count for a `pass-through` check. The scale APIs and the `pass-through` strategy themselves stay (5.3). | — |
| D2 | **The plugin-based scaling stays and must keep working when it is configured:** policies with `engine = "external"` (an external autoscaler process reads them through the scaling policy API and scales with `Job.Scale`); the external APM and strategy plugin binaries of `plugin_dir`, configured with `apm` / `strategy` blocks; the `nomad-apm` source with its `taskgroup_<op>_<metric>` queries and the `/<group>/<job>@<namespace>` suffix; the Prometheus APM plugin. Every change is an addition next to them: no key, source name, query form, API field or engine behaviour they use is removed or changed, and their tests stay (8.5). | — |
| D3 | **The fixes of the built scalers come before the application metrics** (section 12). | Q17 |
| D4 | **Decision model:** a target has `desired`, `running` and `observed`; the strategy multiplies with `observed`, a change is measured against `desired`, and no scale-down happens while the group is not settled, for at most `settle_timeout` (7.5). | Q12, Q13 |
| D5 | **No-change scaling is free** and does not start a cooldown (8.4). | — |
| D6 | **A new job version keeps the scaled counts** of groups with an enabled policy; `-reset-counts` overrides (8.4). | Q11 |
| D7 | **Evaluation status and `ScalingHeld`;** `up_only` is the default of `scale_during_deployment` for built-in engine policies only; canary and approval-gate holds stay and are shown (10). Built after Q30 (option B, 2026-11-12): first scaling keeps the job version and the running deployment, then the default. | Q21, Q19a, Q30 |
| D8 | **Hand-made changes on a policy's target are allowed, not refused:** a warning in the reply and a mark in the status (10). | Q7 |
| D9 | **Node scaling:** health filter (operator conditions and the ready-node signal), the job's datacenter spread and affinities before the pool's expander, balance-aware scale-down on by default with a per-pool switch (8.4). | Q15, Q18 |
| D10 | **Capacity link:** the app scaler holds when node scaling cannot help the work (`ScalingHeld`, reason `capacity`) (8.4). | Q16 |
| D11 | **Regions:** independent; a job belongs to one region, and its `scaling { min max }` are that region's bounds; a shared backlog is split by the operator in each region, which reports only its own region's share, to its own region (SDK helper `BacklogShare` / `ReportMetricsShare`, built in step 9), no cross-region call, no takeover; a silent region has no data and holds its count (8.4). | Q19 |
| D12 | **Names:** `group.*` names are added for the built-in values next to the existing ones (nothing removed); `app.<name>` and `reported.<name>` are the short forms for the policy's own group (4.1). | Q1, Q2 |
| D13 | **Task metrics:** Prometheus text and flat JSON in the first step (4.3); the health check header is dropped; the file sink is later; Envoy and network values are out of the plan until asked (4.4, 4.5). | Q3, Q4, Q10 |
| D14 | **Reports:** a new capability `submit-metrics`; reports on custom objects are built with the `backlog` step (5.1, 5.2). | Q5, Q6 |
| D15 | **`backlog` is its own strategy** (7.2). | Q8 |
| D16 | **Limits:** 16 app and 16 reported names per target, a name is `[a-z0-9_]{1,64}`, one report per target per second, default `ttl` 3 × the evaluation interval (4.3, 5.1). | Q9 |
| D17 | **Datacenters:** the pattern "one group per datacenter, each with its own policy" is documented now; the `dc` label is later (8.4). | Q14 |
| D18 | **Pre-warm:** automatic for scheduled `fixed-value` policies, off by default, built last (8.4). | Q20 |
| D19 | **Datacenter patterns:** a job's `datacenters` patterns are matched against the datacenters of the node groups, so a datacenter without nodes can grow; in step 4 (8.6, P15). | Q22 |
| D20 | **Capacity per node group:** gauges with the label `node_group` (from the node meta `norca.node_group`), used for a group's share, headroom and scale-down; the series by datacenter, pool and class stay; in step 4 (P16). | Q23 |
| D21 | **Pool maximum during a loss:** the not-ready nodes of an unhealthy group do not count against `max_nodes`; `max_nodes_counts = "spec"` per pool keeps the strict count; a pool above its maximum after the return is lowered a node at a time (P17). | Q24 |
| D22 | **Reserve for a datacenter loss:** opt-in per pool (`reserve_datacenter_loss`), after step 4 (P18). | Q25 |
| D23 | **Time zones:** optional `time_zone` on node group windows and policy schedules, with the later items (P19). | Q26 |
| D24 | **Placement of node scaling:** datacenter spread in the operator pack now; the provider stays one instance, allowed in at least two datacenters so it is placed again; two instances under one name are not supported (checked: one endpoint, no lock, a shared heartbeat hides a dead endpoint); a standby by lease is a later item (P20). | Q27 |
| D25 | **Rolling by pool:** later; the per-group behaviour is documented now (P21). | Q28 |
| D26 | **Repair:** an instance whose node has been down for `repair_after` (15m) is replaced, not while half or more of the group is down; operator side, with step 4 (P22). | Q29 |

**Decided 2026-12-11:**

| # | Decision |
| --- | --- |
| D27 | **Transport:** the usage report and the reported values travel on the system bus only; `Metrics.Report` answers `503` without one (5.1). |
| D28 | **Subject of reported values:** `norca.telemetry.<region>.reported.<server id>`, a second subject of the telemetry stream, writable by servers only (5.1). |
| D29 | **`reported.<name>` in an object policy** is the object's value, `group.reported.<name>` the task group's; no fallback (5.2). |
| D30 | **Limit per identity:** 50 reports/s with a burst of 100 inside `Metrics.Report`, keyed by the token's accessor or the workload identity's job, per server, `429` above it (5.1). |
| D31 | **Store:** every existing series stays for every node, job and group; only scaled groups get the app, reported and `norca.scaling.*` series and the combined chart; a scaled group is one an enabled policy targets or names with the suffix (6.3, 10). |
| D32 | **Scaling series:** `norca.scaling.desired`, `running`, `observed` and `held` (with `reason`) per policy target, sampled by the leader, one series each (6.3). |
| D33 | **Cap:** 5 % of `max_series` is reserved for the series of scaled groups (6.3). |
| D34 | **Reported series** are stored with `.avg` and `.max`, like the app values (6.3). |

---

## 14. Open Points

No question is open.

- **Q30 – `up_only` as the default (D7): decided 2026-11-12, option B, built.** A scale-up during
  a running deployment gave the job a new version, and the reconciler cancelled the running
  deployment and started another. The options were: (A) make `up_only` the default anyway;
  (B) first make a count-only change keep the running deployment, then make it the default;
  (C) leave `never`. B: section 8.4, "Evaluation status and visible holds".

**Build state:** steps 1–6 (with 4b, "now" and Q30) are merged into main. Steps 7–9 have their
plan in [dynamic-application-autoscaling-app-metrics-plan.md](dynamic-application-autoscaling-app-metrics-plan.md).
Step 7 (Part A of the plan, tasks A1–A12) is built on the branch `feat/app-metrics-7` (from main
6fd004573, head 3ab58705b), reviewed task by task, not merged and not pushed. The lab case
`appscaling-app`, the source record and the norca-doc pages (branch `docs/app-metrics-7`) are task
A13. Step 8 (Part B, tasks B1–B8) is built on the branch `feat/app-metrics-8` (on top of
`feat/app-metrics-7`, head 5a4363145), reviewed task by task, not merged and not pushed; its lab
case, the source record and the norca-doc pages (branch `docs/app-metrics-8`) are task B9.
Step 9 (Part C, tasks C1–C4) is built on the branch `feat/app-metrics-9` (on top of
`feat/app-metrics-8`, head 4f291f589 before the lab record), reviewed task by task, not merged and
not pushed; its norca-doc pages are on `docs/app-metrics-9` (64e2390). **Step 9 is complete**
(steps 7–9 are built). The lab result line is added later.

**As built (step 7), differing from or adding to the text above.** The code is the truth for names,
defaults and limits; the rulings are in the ledger of the plan (`progress.md`, `preflight.md`):

- **Names (4.1, A8, F11).** The `group.*`, `app.<name>` and `group.app.<name>` names are read before
  the legacy `<op>_<metric>` split, and `IsCheckMetric` accepts the `/<group>/<job>@<namespace>`
  suffix on every one of them; the admission error keeps the prefix `metric must be one of` and now
  lists the new forms. `app.<name>` has the average only (no `max` or `sum` form). Admission checks
  the `metric =` forms only: a raw `query = "app.x"` of the plugin path is not checked against the
  `metrics` block. A disabled policy is validated like an enabled one. A check on `app.<name>` of
  the group's own block that the block does not include is refused at plan; a name read with the
  suffix belongs to another group's block and is not checked.
- **Scaled set (6.3, A6, F4).** `ScaledGroupKeys(policy, nomadAPMs)` also reads the checks of a
  source backed by the `nomad-apm` driver (the alias names of the autoscaler config); an alias added
  by a configuration reload is picked up at the next change of a scaling policy. The set is kept on
  every server by `scaledGroupsLoop`, with or without a metrics store (F4). Bounds-only policies,
  the external engine and a custom-object policy of the group count. `keepScaledAppMetrics` drops
  the values of an unscaled group and the names the current job version does not include (counters
  `norca.server.bus.telemetry.unscaled_values` and `.undeclared_app_metrics`); when the job is not in
  the state every name of the group is dropped.
- **Store (6.3, A7, A10, F5, F6, F25).** An app-only report (group `Samples == 0`) is accepted, and
  `window.addUsage` runs only for `Samples > 0`, so an app-only report adds no point to the existing
  series (P12). `UsageSince` returns app-only windows with group `Samples` 0 (ruling: a 1 would
  seed a false 0 % CPU sample into the autoscaler); a seeded `AppUsageValue` has `Samples` 1.
  `DroppedNames` counts every refused value of a name beyond the 16th (per report, not per distinct
  name); a series refused at `max_series` is counted in `DroppedScaledSeries` (scaled) or
  `DroppedGroups` (other), one counter per refusal. The reserve is `max_series * 5 / 100` in
  integer division. App names count as scaled whatever their group (the filter of A6 keeps the
  others out). **The status API and `norca operator metrics-store status` show only
  `DroppedGroups`;** the two new counters are not exposed yet.
- **Scaling series (6.3, A10, F8, F9).** The four series are one series each, read with
  `QueryGauge`; they cover task group and custom-object targets, not node groups (F9). `desired`,
  `running` and `observed` have no point until the policy has read its target (an evaluation held
  before that writes `held` only, never a 0 that reads as no instances). `observed` is the
  running count when no window average applies (ruling): an instant query, an object target, a
  window beyond 15 minutes (`maxRunningAverageWindow`); with several checks the longest non-instant
  window decides. **`held` may stop without a closing 0:** after a leadership change the new
  leader starts with no holds, and a forgotten policy leaves its last 1. Only the leader's store has
  the series.
- **Rings (6.2, A8, A3).** A ring whose newest bucket is older than the window is freed (by the
  sweep, and when the group is at 16 names before a new one is added), so an `include` change does not
  exhaust the cap. `Rates` has no `forget`: each allocation owns one, and the client drops it with
  the allocation, so a restart starts fresh.
- **Client (4.3, A5, A4).** `usage { enabled = false }` stops the reads as well as
  `app_metrics = false`; `app_scrape_timeout` (default 2s) is also the dial and the header time; at
  most 8 reads run at once on a client and one per allocation, shared by order (the job with the
  fewest running reads first, then the longest wait; a read without a slot within its interval is
  skipped); the time of a counter rate is the start of the read, taken when the read gets its slot.
  The client connects to the host address and port in host mode and to the allocation's address and
  the port's `to` value in bridge and CNI mode (not literally the loopback).
- **Names of the store (A9, F10).** `group.cpu_throttled`, `group.memory_cache_mb`,
  `group.oom_kills` (the total of the window), `group.allocs_running` and `group.allocs_queued` (the
  mean of the window, the current value from the state when the store has none) are readable by a
  check; `UsageSince` also seeds throttling, cache and OOM kills after a leader change.
  `Summarize` accepts the state and counter metrics, and the assertion of `gauges_test.go` that
  refused `MetricOOMKills` changed with it.
- **Web UI (10, A12, F27).** The task group page draws CPU as the load of its overview (the page does
  not know the policy's checks); the overview is also on the policy page, with the series of the
  first check (`checkSeries`, which maps the D2 names `norca.cpu|memory|cpu_mhz|memory_mb` too);
  `observed` is not drawn; a held band runs from its first held point to the first later point that
  is not held, or without a closing 0 to the last 1 plus one interval, capped at the end of the
  range. One chart per app name is drawn on the task group page.
- **Access (11, A11).** `norca.scaling.*` is read with `read-job` in the namespace of its label
  `ns`; a series with an empty `ns` is for a management token only. The series list gives each group
  `App` and `Scaled`.
- **The plugin path (D2, F1).** The regression pattern of the guard was widened to
  `TestUsageAPM_|TestAutoscaler_ExternalPlugins|NomadAPM|TestAPMPlugin_|TestLoader_|TestStrategyAlias`
  because the first one matched almost none of the plugin tests.
- **Left open by the reviews (minors, deferred):** no host-mode case in the `metrics` block tests (A1);
  a quoted-name label `{"le"="1"}` is not recognised as a distribution (A3); the margin of the
  trickling-body test (A4); no own test of `collectTaskGroupUsage`, and a bad `app_scrape_timeout` is
  rejected at the conversion, not at the parse (A5); no test that a forgotten name frees its 2 series
  (A7); a seeded interval that shares a bucket with a live report could count OOM kills twice (A9);
  the fallback test of `observed` covers only the window case (A10); the UI fetches the app series
  also when metrics are off (A12). Not caused by this work and owed as separate items: eight
  `go test -race ./client` failures (`Node.Register` against `Client.labels`; six reproduce on main),
  and one flaky UI test of the whole suite ("job detail (periodic child): clicking legend item…",
  12 of 12 in isolation), whose cause and main result are still to be found.

**As built (step 8), differing from or adding to 5.1.** The code is the truth for names, defaults
and limits; the rulings are in the ledger of the plan (`progress.md`):

- **Limiters live on the Server (B3).** The RPC endpoint is created per connection, so the
  per-target slot map, the per-identity token buckets (50/s, burst 100) and the publish connection
  belong to the `Server`. Both limits are per server, as 5.1 says; the doc says so too.
- **Object targets are refused until step 9 (B3 I1).** A non-empty `Target.Object` is answered with
  a coded `400` "object targets are not supported yet"; the bus handler also drops a message with an
  object and counts `dropped_reported_objects`. Step 9 (C2) removes the branch and adds the kind
  `read` check and the length bound.
- **The identity map fails closed only for `ip:` keys (B3 I2).** At `maxIdentityLimiters` (4096) a
  new `ip:` identity is refused after the idle sweep; `token:` and `job:` keys are inserted anyway,
  because they name an authenticated identity and a silent lockout would read as "no data".
- **A failed publish frees the target slot (B3).** A report that was not published (no bus, the
  server does not read the telemetry stream, or the publish failed) gives its one-per-second slot
  back (`release`, only if no later report took it), so the retry is not throttled by a report that
  never arrived. A flush that fails after the publish keeps the slot: the values may have gone out.
  Refusals are counted as `norca.metrics.report.refused` with the reasons `acl`, `invalid`,
  `target`, `rate`, `bus`.
- **`SourceAddr` is used only in-process (B7).** With ACLs off the identity is the caller's address.
  The HTTP layer sets `SourceAddr` from `req.RemoteAddr` (never from a header or the body); the
  endpoint reads it only when it has no connection (`m.ctx == nil`, the static RPC server the HTTP
  layer calls). On a connection the key is the connection's address (`ip:unknown` when it has none),
  so a remote RPC caller cannot choose its key. **The limit is therefore per agent and server, not per
  caller behind a proxy or a client agent** (a client agent forwards over one connection; a request
  forwarded from another region shares the forwarding server's budget; the HTTP call of a server gets
  its own address, not `ip:unknown`, because of `SourceAddr`).
- **A 1 MiB body cap (B7).** `http.MaxBytesReader` at 1 MiB answers `413`; an empty body stays `400`.
  The HTTP layer decodes into `api.MetricsReport`, so the body cannot set `AuthToken` or `SourceAddr`.
  `TTL` is nanoseconds on the wire (a `time.Duration`), like the other durations of the API package.
- **`effectiveTTL` with the cap (B4, B5).** `min(sent or 3 × evaluation interval, min(reported_ttl_max,
  metrics_window))`. A server refuses a `ttl` above `reported_ttl_max` with `400`; the leader caps again
  (`RecordReported` uses the maximum as the interval when no policy is known) so a message from a
  server with another configuration cannot live longer. `queryReported` limits the range to the time to
  live of the newest report, reaches back to the bucket of the newest report when the range would
  end before it, and returns "no valid value" when `to` is before `now - ttl`. The endpoint, the
  checks and `RecordReported` read `reported_ttl_max` from the configuration in effect; a reload of
  `settle_timeout` or `hold_warn` restarts the run.
- **A 5 s clock-skew normalisation (B4).** The time of a report is the later of `At` (the clock of the
  server that took it) and the time the stream stored it, never after the time the receiving server
  got the message. `reportTakenAt` counts a report taken within 5 s of the leader's clock, or ahead
  of it, as taken now; an older report keeps its time. A message already expired on arrival is not
  recorded; it is counted and logged at most once a minute.
- **The order of the store is the stream sequence (B4).** Within one incarnation of the telemetry
  stream (its creation time) a message at or below the saved sequence is a redelivery; the saved
  position is never past the last sequence of the stream when the stream is opened, so a stream that
  lost its tail does not hide new messages. A position saved without a stream is adopted by the
  first stream.
- **Sums are guarded (D16).** One value counts with at most 2^20 samples in the collector and in the
  store, and a value that is not finite, or that would make a sum not finite, is left out: of a
  bucket of the collector, of a window of the store, of the current usage of a node.
- **Seeding (B5).** A new leader seeds the reported rings from the metrics store
  (`UsageSeed.Reported`, `seedReported`); the store keeps no ttl, so a seeded value gets the default one
  counted from the end of its interval (never from the future). The store keeps the values of any age
  for the history; only the collector applies the ttl. The interval in progress is left out only for
  a name the collector took a report of live (a mark set by the live path alone); an earlier seed of
  the same pass does not count as one.
- **No warm-up, and no data (B5, B6).** A reported value is valid from its first report, without
  waiting for a full window. `reported.<name>` and `group.reported.<name>` (with the suffix too) are
  scoped "unknown": the value is used as it is, not laid on the count. An expired value gives
  `errNoReportedValue`, i.e. no data; with `on_check_error = "fail"` the evaluation ends with an error
  and the count is held, with `ignore` the other checks decide. **Consequence for 7.2:** `target-value`
  multiplies the ratio by the count, so a shared total (queue 240, target 100) goes 0 → 3 → 8 → max;
  this is the reason for `backlog` in step 9.
- **`ScalingCheckNoData` fires on the first evaluation without data (B6, ruling).** The status book
  publishes it once per check on the transition into no data (payload `ScalingDecisionEvent`: `Check`,
  `Reason` = `<query>: no valid value`, empty `Direction`, `Count` = asked-for count), including the
  first evaluation of a policy that never had a value, and once more after a leader change (the book
  is in the leader's memory). Deferred: a check that alternates between error and no data repeats the
  event.
- **The held latch (B6, ruling).** The sampler latches every hold reason seen since the previous
  sample (the status book keeps them per target; the sampler takes and clears them), so a hold that
  starts and ends between two samples still shows in `norca.scaling.held`. The lab cooldown goes back
  to 30 s.
- **Names and counters (B3–B8).** Series `norca.group.reported.<name>.avg|.max`, 2 towards `max_series`
  per name, at most 16 per group (a separate 16 from the app names); `MetricsGroup.Reported` (API and
  series list); counters `norca.server.bus.telemetry.unscaled_values` (per server, values of an unscaled
  group), `norca.server.bus.telemetry.dropped_reported_objects`, `norca.autoscaler.usage.dropped_reported_names`
  (the 17th name). The subject is `norca.telemetry.<region>.reported.<server>`, one token more than a
  node's, so a node cannot publish there (B2); the usage consumer branches on the subject.
- **Access (B1, B2).** `submit-metrics` is in `write`, not in `read` or `scale`. A workload identity
  has no implicit capabilities: the reporter job needs a policy bound to it (job-bound, checked at
  registration), and the registering token must hold the capability too.
- **Web UI (B8, ruling).** The task group page has a "Reported values" section (a chart per name, avg
  and max); the policy page draws the series of a `reported.*` check (`checkSeries` maps
  `reported.x` and `group.reported.x`). **Each history settles on its own** (`allSettled`): a series
  whose read fails is skipped while the usage charts and the other kind stay; a `MetricsForbidden` on the
  series list still surfaces. The fix was made after the first review found one failed read hiding the
  whole card (inherited from A12).
- **Left open by the reviews (minors, deferred):** a late or out-of-order message is averaged in (B5
  F2); the bucket granularity of a reported value (F4); the seed creates an empty group (F5);
  `ingestReportedLocked` copies a map per message (B4); the stream upgrade path has no test (B2). Owed
  as a separate item: `TestFederation_LeafListenerTLSReload` failed once under `-race` in
  `./norca/bus` (the cause is not found). Documentation notes: `api.MetricsReport` says names have
  1 to 63 characters; the code allows 64 (comment fixed in C2).

**As built (step 9), differing from or adding to 5.1, 5.2, 7.2 and 8.4.** The code is the truth for
names, defaults and limits; the rulings are in the ledger of the plan (`progress.md`):

- **`backlog` (C1, 7.2).** `ceil(value / target)` from any count; up when above the count; down
  only when below the count and `value / (count × target) < 1 − threshold`, so it never scales down
  from a count of 0 (the case `new < count` cannot hold). Keys: `target` (finite, > 0, required),
  `threshold` (default 0.1, in [0, 1)), `max_scale_up` and `max_scale_down` (integers > 0).
  A negative, NaN or infinite backlog is an error (the check fails and `on_check_error` decides, so
  the count is held with `fail`); the count is clamped only by the existing `CapCount` path. The
  driver is scoped "unknown" in `loadCheckRunners`, so the value is used as it is for every source
  (also Prometheus), like `pass-through`. **`backlog` is a reserved built-in name** (`builtinStrategies`)
  and shadows a `plugin_dir` plugin of that name; the admission validator is
  `backlog.ValidateConfig`. Example of 7.2: a shared backlog of 1000, target 100, count 2: backlog asks
  for 10, `target-value` for 20. Kept formula: an exact multiple can ceil one too high when the target
  is not exactly representable (1.1 / 0.1 → 12); the band stops flapping, the cost is at most one
  instance.
- **Object target (C2, 5.1).** `Target.Object` is `"<group>/<Kind>/<name>"` (the last `/` segment is
  the name); `Job` or `Group` together with `Object` is `400`; the string is bounded at 446 characters
  (253 group + 1 + 63 kind + 1 + 128 name, `MaxObjectTargetLen`). Order in the endpoint: `submit-metrics`
  in the request namespace (403), the identity limit, validation (400), then `checkObject`: release
  kinds (and their revisions) are refused with `400` first, then `read` on the kind (**403 before
  404**, so a caller without read learns nothing), then `404` for a missing kind or object (or one being
  deleted). A **cluster-scoped kind is checked in the namespace `*` and published with an empty
  namespace**. The target-rate key of an object is `object:<ns>/<object>`. The throttle error names the
  target (`metrics <ns>/<job>/<group>` or `metrics <ns>/<group>/<Kind>/<name>`).
- **The scaled set holds objects (C2, 6.3).** `scaledGroups` also holds the `metricsstore.ObjectKey`s
  of the enabled custom-object policies of task groups (`autoscaler.ScaledObjectKeys`; the kind is read
  with the watch set, so a kind change rebuilds the set). A report for another object lands in
  `unscaled_values`; a message naming no target, or both, stays `dropped_reported_objects`.
- **Series (C2, 5.1).** `norca.object.reported.<name>{ns,kind,name}`, a gauge with `.avg` and `.max`,
  at most 16 names per object (a counter map, not a scan), 2 towards `max_series` per name, from the
  reserve of the scaled series. The history needs `read` on the kind.
- **`allowGauge` for cluster-scoped object series (C2 ruling).** An empty `ns` is read with
  `AllowObjectOperation("*", kind, read)` as `norca.nodegroup` is, not by management only: a `*`
  reader may report and must be able to read its own history. A rule for the namespace `*` covers all
  namespaces, so such a reader also reads namespaced object series. Other empty-`ns` series stay
  management only.
- **Q5 semantics (5.2).** In a custom-object policy `reported.<name>` is the object's value and
  `group.reported.<name>` the task group's; neither falls back to the other, so a stopped operator
  shows as no data. The canonical query form carries the policy's own group as a suffix, so a suffix
  equal to the policy's own group still reads the object; another group's suffix reads that group.
  There is no way to read the own group's value there except `group.reported.<name>`.
- **Object values are seeded on a leader change (C2 fix round, §6.3).** `ObjectReportedSince`
  returns the pending and stored `norca.object.reported.*` windows; `seedAutoscalerUsage` hands them
  over as `UsageSeed.Objects` and the collector seeds them with the default time to live from the end
  of the interval, as for groups. Before the fix the first check after a leader change had no data
  and raised a `ScalingCheckNoData` event.
- **`BacklogShare` validates every weight (C3, 8.4).** The total must be finite and not negative;
  every weight must be finite and not negative (one bad weight anywhere is an error); the weight of
  the region must exist and be > 0, so `{eu: 0, us: 1}` with `eu` is an error and not a zero; an
  infinite sum is an error. Errors name the region. `ReportMetricsShare` checks the region and the
  weights once, also for an empty `values` (4f291f589), then calls `ReportMetrics` once through the
  client of the controller with every value times the share; a failed report is wrapped with `%w`.
  Deferred: no sentinel error, the order of errors over a map is not deterministic, and a few test
  gaps (an infinite sum, the wrap of a failed report).
- **SDK (C2, C3).** `controller.ObjectRef{Kind, Name}`, `MetricsTarget.Object *ObjectRef`
  (`"<group>/<Kind>/<name>"` on the wire, `Job` is `omitempty`), `BacklogShare(total, weights,
  region)`, `Controller.ReportMetricsShare(ctx, target, values, weights, region, opts...)`.
- **The usage gauge counts objects too (C2 M5).** `autoscaler.usage.groups` is documented to count
  object targets.
- **Left open by the reviews (minors, deferred):** a possible one-window gap if a seed read lands
  between the `gaugePending` delete and the row write (as for `UsageSince`); the ceil float hair above;
  a policy of a job may target an object in any namespace, with no ACL check at registration and the
  scale made with the autoscaler's identity (pre-existing, parked for the user).
- **Web UI (C4).** Part C changed no UI file. The object series are in the metrics history API only:
  no page draws them (the task group page lists `Reported` names of groups; `checkSeries` maps
  `reported.x` to the group series, so the policy page of a custom-object policy draws the group's
  series, not the object's).

Before and during the build:

- **Confirm by test.** P11–P13 and P3 were read from the code, not reproduced. If a test shows a
  smaller effect than read (for example because a deployment usually follows a scale-up and blocks
  the repeated call), the fix stays the same; the order of steps 1 and 2 may change.
- **`observed` for external sources.** The value of a check on the Prometheus plugin is laid on
  what runs now (its query decides what period it covers), so P3 stays for such checks, softened
  by the settle rule.
- **As built (step 2, norca de06422de), differing from the first text of 7.5:** the average
  population is taken from the allocations' task states, not from the allocation-seconds of the
  usage reports: a lost report would have lowered the population and with it the result. The
  population reaches the strategy through the restated value, not through a new strategy
  interface, so plugins lose no precision.
- **Counts kept on register change what `norca job run` does** for scaled groups: lab cases and
  packs that rely on the reset need `-reset-counts`.
- **The pool maximum can be exceeded for a while** after a lost datacenter returns (D21): up to the
  returned group's size, until the scale-down brings the pool back. Pools with a hard cost cap set
  `max_nodes_counts = "spec"`.
- **More series:** the capacity gauges once more per node group (D20); the series of scaled groups
  (D31, D32).
- **A provider is one instance:** node creation pauses while it is placed again after its node is
  lost (D24).
- **Steps 7–9 are built in the order of their plan.**
