<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Application Metrics for the Built-in Autoscaler (Steps 7–9) Implementation Plan

**Status:** Approved for execution, 2026-12-11.

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking. Every Go task also loads `cc-skills-golang:golang-how-to` first.

**Goal:** A task group (or a custom object) scales on what the application reports: values the client reads from each allocation (step 7), values an operator reports through the API (step 8), and a `backlog` strategy for shared queues, reports on custom objects, and the region pattern that replaces the multiregion items (step 9).

**Architecture:** Every value travels on the path that exists: the client adds `App` values to the usage report it already publishes on the system bus; an operator's report is published by the receiving server on the same telemetry stream. Every server stores both in its metrics store (`norca.group.app.*`, `norca.group.reported.*`, `norca.object.reported.*`); the leader keeps a ring per name next to the existing usage ring and serves them as check metrics (`app.<name>`, `reported.<name>`, `group.*`). The decision stays the policy's: the existing pipeline (decision model, settle rule, gates, quota, rate limit) is not changed. Nothing is written to Raft.

**Tech Stack:** Go 1.27 (module `github.com/bacanoo-io/norca/norca`, separate modules `api` and `controller`), NATS JetStream (embedded bus), the vendored tstorage (`norca/internal/tstorage`), HCL2 jobspec (`jobspec2`), Ember UI (`norca/ui`), shoenig/test `must` in the autoscaler tests, Hugo docs (norca-doc), labctl (norca-lab).

**Spec:** `E:/orchestrate/norca/design/dynamic-application-autoscaling.md` (sections 4.1, 4.3, 5.1, 5.2, 6, 7.2, 9, 10, 11, 12 steps 7–9, 13 D1–D26). Also `design/metric-storage-update.md` §8.1 (family 2; its `norca.group.custom.<name>` is superseded by `norca.group.app.<name>`) and `design/internal-metrics-storage-tstorage.md` (store catalog). Federation boundaries: `design/final-regional-deployment.md` §2 and §7.6.

**Repositories and branches:** norca worktree `E:/orchestrate/wt/app-metrics` (from `main` 6fd004573 or later), branches stacked per part: `feat/app-metrics-7`, `feat/app-metrics-8` (on 7), `feat/app-metrics-9` (on 8). norca-doc worktree `E:/orchestrate/wt/doc-app-metrics`, branches `docs/app-metrics-7|8|9`. norca-lab branch `case-appscaling-app` (one branch, a commit per part). Do not touch `E:/orchestrate/wt/norca-fed-f1d` (another worker). Push and merge only on the user's word.

## Global Constraints

- Every commit: `git commit -s` (DCO; the commit-msg hook adds the sign-off where `-s` is missing). In a new worktree check `git config user.name` is `Joszef Oszlanczi` before the first commit.
- Stage files by name (`git add <path> ...`); never `git add -A` or `git add .`. The norca-lab checkout holds the user's own uncommitted files (icons, `labctl/labctl.exe`, `tmp*.ps1`): never stage them.
- Commit message: subject `<area>: <what it does>`, a body that says why, then these lines at the end, in this order:
  - `Manually reviewed: <who and how, only when true; else "not yet">`
  - `Source-Rule: independent-development` — only when the commit changes a file whose header is `Copyright (c) HashiCorp, Inc.` or `Copyright IBM Corp.`
  - `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`
  Write the message to a file with the Write tool and commit with `git commit -s -F <file>` (no heredocs: they break on backslashes and apostrophes).
- No released versions: no compatibility, migration or version gating, **except D2**: the plugin path (`engine = "external"`, `plugin_dir` APM/strategy plugins, the `nomad-apm` source with `taskgroup_<op>_<metric>` queries and the `/<group>/<job>@<namespace>` suffix, the Prometheus APM plugin, `norca.cpu|memory|cpu_mhz|memory_mb`) keeps every key, name, query form, API field and behaviour. Run `go test ./norca/autoscaler/... -run 'TestUsageAPM_Query|TestExternal|TestNomadAPM|TestPrometheus|TestStrategyAlias'` before every commit that touches `norca/autoscaler`.
- Every state change publishes an event, tested with a subscription. This plan adds no Raft state (metrics are never written to Raft); the job's new `metrics` block rides the existing Job events. The one new event is `ScalingCheckNoData` (Task B6), tested with a subscription to the `Scaling` topic.
- Code comments, tests, commit messages and public docs never mention patents, legal reasons or "clean room", and never point to `design/*.md`. Public docs may link the public `/docs/design/*` pages of norca-doc.
- Public docs never mention moving from Nomad to Norca. Doc formatting by hand: bold key conclusions, lists for parallel items, `> [!NOTE]` boxes, no new summary tables; never run the markdown typography script on norca-doc.
- TLS and `-race` tests run only in the Linux test container: `bash "$TEMP/dt.sh" E:/orchestrate/wt/app-metrics go test -race <pkgs>` (cwd in the container is `/src/norca`; `go -C controller test ./...` for the controller module; `DT_CPUS` defaults to 12). Plain unit tests may run on Windows from `E:/orchestrate/wt/app-metrics/norca`.
- Test runs about 5 minutes each; no multi-hour runs. Run a package or a `-run` pattern, not `./...` of the whole tree on Windows (leader-wait timeouts under load).
- At most 24 vCPU for lab VMs and test containers together: no `dt.sh` run while the lab case runs (the appscaling case uses the three r1 VMs).
- Struct changes in `norca/structs` need the msgpack codegen: docker `golang:1.27-bookworm`, worktree mounted rw at `/src`, `GOBIN=/usr/local/bin go install github.com/hashicorp/go-msgpack/codec/codecgen@v1.1.5`, then `bash generate.sh` in `norca/structs` (about 2 min). Commit `structs.generated.go` with the change; the "Generated code" CI job checks that a regeneration gives no diff.
- UI changes: tests in the container (`E:/orchestrate/norca-lab/build.ps1 UiTest`, then the `norca-uitest:chromium` run of the memory note); after the UI task `.\build.ps1 UiProd` regenerates the tracked `norca/command/agent/bindata_assetfs.go`, committed on its own.
- Lab: rebuild the binary from the worktree first (`.\build.ps1 Binary -NorcaDir E:/orchestrate/wt/app-metrics` in `E:/orchestrate/norca-lab`), then `.\run-tests.ps1 -Cases appscaling -NorcaDir E:/orchestrate/wt/app-metrics`; name the commit the binary was built from in the report.
- The design folder is git-ignored: this plan, the spec's as-built notes and `design/ui-design-review.md` are edited, never committed (the user commits them).
- Each part ends with: norca-doc pages, the lab step, the source record (a section in `CLEAN_ROOM.md` for the commits that carry `Source-Rule`, with the identical text in norca-lab `cleanroom/README.md`, compared with CR stripped), and the as-built notes in the spec's section 14.

## Review Focus

The inputs most likely to bite a user that no task test below exercises by itself (five from the spec, the sixth from the user's store decision of 2026-12-11); each line names the test added to the owning task.

1. **A slow, hanging or huge metrics endpoint, or many allocations on one node.** Expected: the 1 s usage sampling of CPU and memory goes on undisturbed, at most one read per allocation is in flight, and the window closes with the values it has. Test `TestAppScrapes_SlowEndpointDoesNotDelayUsage` (Task A5).
2. **An allocation that starts late, restarts, or whose read fails in a window.** Expected: the group's app value is the average of the reads that happened (per-name samples), never pulled toward 0 by allocations without a read; a counter gives no value on its first read and after a decrease. Tests `TestTaskGroupUsageAggregator_AppSamplesPerName` (A2), `TestRates_CounterRestart` (A3).
3. **A new job version changes `metrics.include` while old allocations still report the old names, or a client sends names the job never declared.** Expected: only the current version's names are stored and seen by the autoscaler; `max_series` is not filled by stray names. Test `TestBusTelemetry_AppNamesDeclaredOnly` (A6).
4. **A leader change.** Expected: app values are seeded from the store like CPU, reported values are valid by their ttl right away, and no burst of `ScalingCheckNoData` events comes from the warm-up. Tests `TestUsageCollector_SeedApp` (A8), `TestStatusBook_InsufficientDataIsNotNoData` (B6).
5. **The operator stops reporting while the group is at 0 or at its maximum.** Expected: after the ttl the check has no data; with `on_check_error = "fail"` the count stays where it is (no scale to 0, no scale up), one `ScalingCheckNoData` event per check, the policy status says `no data`. Test `TestAutoscaler_ReportedExpiryHoldsCount` (B5).
6. **The cap is reached in a large cluster** (many jobs fill `max_series`). Expected: the series of scaled groups (their full set, app, reported and `norca.scaling.*` series) are not the ones refused: they are admitted first; other new series are refused and counted as today. Test `TestStore_ScaledSeriesAdmittedFirst` (A10, Q7).

---

## Decisions of the user (2026-12-11)

- **Q1 — Per-region scaling bounds:** dropped. A job belongs to one region; each region's job has its own `scaling { min max }`. Docs only (Task C4).
- **Q2 — SDK shares of a shared backlog:** a local helper, `controller.BacklogShare` and `Controller.ReportMetricsShare`. The operator in each region reports only to its own region its weighted share; the weights are the operator's own configuration. No cross-region call (Task C3).
- **Q3 — Transport of the usage report:** the system bus only, as built. `Metrics.Report` answers 503 "reported metrics need the system bus" without one (Task B3).
- **Q4 — Subject of reported values:** `norca.telemetry.<region>.reported.<server id token>`, a second subject of the telemetry stream that only servers publish on; every server gets its own `MaxMsgsPerSubject` (Tasks B2–B4).
- **Q5 — `reported.<name>` in a custom-object policy:** the object's value; `group.reported.<name>` is the policy's task group's value; no fallback between them (Task C2).
- **Q6 — Rate limit:** a per-identity limit inside `Metrics.Report`, which every path reaches (HTTP, task API socket, RPC). Key: the token's accessor ID, or for a workload identity the job identity `<namespace>/<job>`. Fixed default 50 reports/s, burst 100; above it a coded 429 with `Retry-After: 1`, counted as reason `rate`. The limit applies per server, and the docs say so. It comes on top of "one report per target per second" (Task B3).
- **Q7 — `max_series` reached:** a reserve of 5 % of `max_series` for the series of scaled groups. Series of unscaled groups and other gauges are refused at `max_series − reserve`; the series of scaled groups (full set, app, reported, `norca.scaling.*`) may use the whole cap. Refusals stay counted (`DroppedGroups`; refused scaled-group series in `DroppedScaledSeries`) (Task A10).

## Decisions this plan takes (the spec was silent; approved with the plan)

- **P1** A reported value is stored as `.avg` and `.max` (2 series per name, like the app values); spec §6.3 lists `norca.group.reported.<name>` without a suffix.
- **P2** `ttl`: `0` means 3 × the evaluation interval of the policy that reads the value; every ttl is capped at `min(reported_ttl_max, metrics_window)` when read; a request with `TTL > reported_ttl_max` is refused with 400.
- **P3** 16 names per target: checked per request; the leader ring and the store keep the first 16 names of a target and drop further names, counted in a new store status field `DroppedNames`.
- **P4** The server drops `App` names that the current job version of the group does not `include` (protects `max_series`; spec §11 only bounds the client).
- **P5** Admission refuses a check metric `app.<name>` (or `group.app.<name>` without suffix) whose name the policy's own group does not `include`.
- **P6** `group.oom_kills` is the number of kills in the query window (a sum); `group.allocs_running` / `group.allocs_queued` are the store's average over the window, and the current value from the state when the store has no point.
- **P7** Reported values are not subject to `ErrInsufficientData` (a value valid by its ttl is enough). `ErrInsufficientData` (the leader warm-up) is not "no data" for `ScalingCheckNoData`; the no-data state of checks is in the leader's memory and starts again after a leader change.
- **P8** Prometheus text is read with an own line scanner, not `prometheus/common/expfmt`: only lines of included names are parsed (§4.3 "skipped without being parsed further"). A counter is a name with `# TYPE <name> counter` (or `# TYPE <name without _total> counter`); everything else is a gauge; a malformed line of an included name gives no value for that name. As built after the review of 2026-12-13: the same holds for a NaN or infinite value, a line over 8 KiB and a sum that overflows (the name is unreadable for that read and its counter keeps the earlier reading, for at most 3 read intervals); exemplars and timestamps with a fraction are read; the types are applied at the end of the body, where the untyped parts of a histogram or summary are told by an `le` or `quantile` series of the base name. Step 3's "skip NaN and ±Inf" is replaced by this.
- **P9** The client's HTTP reader ignores proxy variables, follows no redirect (a 3xx is a failed read), keeps one read in flight per allocation and at most 8 per client. As built after the review of 2026-12-13: the 8 slots are shared by order (the job with the fewest running reads first, then the longest wait), a read without a slot within its interval is skipped and counted, and the response headers are limited to 16 KiB.
- **P10** `Metrics.Report` publishes with core NATS and a flush, like the clients: the telemetry stream is `NoAck`, so a JetStream publish would wait for an acknowledgement that never comes. Success means "published", not "stored". As built after the review of 2026-12-13: a server answers `503` while it does not read the telemetry stream itself (the stream or its consumer is gone; a heartbeat gap alone does not count), the report connection keeps no reconnect buffer, and a flush that fails after the publish keeps the target slot.
- **P11** A check with the `backlog` strategy uses its value as it is (no restating for the desired count), like `pass-through`.

**Store decisions of the user (2026-12-11):**

- **P12** Every series the store keeps today stays, unchanged, for every node, job and group: `norca.node.*` in the hosts store; cluster, scheduler, server, bus, nodegroup, lb, jobs and nodes series; the full group set (14 metrics × `.avg`/`.max`). There is no narrowing of unscaled groups. When the cap is reached, new series are refused and counted as today (with the reserve of Q7).
- **P13** Only **scaled groups** get the extras: `norca.group.app.<name>` and `norca.group.reported.<name>` (`.avg`/`.max`), `norca.scaling.desired|running|observed`, `norca.scaling.held` with `reason`, and the combined chart. A **scaled group** is a group that an enabled policy targets (built-in or `engine = "external"`; a custom-object policy of the group counts), or that an enabled policy's check names through the `/<group>/<job>@<namespace>` suffix. Every server derives the set from the scaling policies in its state (Task A6).
- **P14** The idea to store group series only for groups with a policy is **dropped**, replaced by P12/P13: all groups keep their set, only the extras are limited to scaled groups.
- **P15** App values of an unscaled group are dropped by the server (counted in `norca.server.bus.telemetry.unscaled_values`); the client keeps reading and sending as it does. A report for an unscaled group is accepted by `Metrics.Report` (a policy may be enabled a moment later; the operator does not need to know), not stored, and counted the same way.
- **P16** `norca.scaling.*` are leader-only gauges like the autopilot ones (`metrics_store_sample.go`): the leader samples them at the store's sample interval into its own store; after a leader change the earlier points are in the former leader's store (the History endpoint can be pointed at a server). They are single-value series: written under the plain name (no `.avg`/`.max`) and counted as 1 series each toward `max_series`. `norca.scaling.held{reason}` is 1 in an interval the target was held for that reason, and 0 once in the first interval after the hold ends; a new reason makes a new series. So a scaled target counts **4 series** (3 counts + 1 held reason), plus 1 for each further hold reason seen within the retention.
- **P17** Labels of the `norca.scaling.*` series: `ns`, `job`, `group`, `policy`; for a custom-object target also `kind` and `name` (labels absent for a group target are empty strings, one registry entry per metric).

## Spec facts found out of date (corrected in the spec, 2026-12-11)

1. §2, §3, §13: the RPC piggyback fallback of the usage report no longer exists (Q3).
2. §8.1 "Multiregion jobs", §8.4 "Regions" bullets 2–4, §9.3 `scaling { min max }` in a `multiregion` region block, D11, §7.6 diagram "region waits for its turn", §10 hold reason `multiregion`: removed on 2026-12-05. The hold reasons as built (`autoscaler/status.go`) are `schedule`, `not ready`, `deployment`, `canary`, `gate`, `cooldown`, `suspended`, `settling`, `no data`, `capacity`, `quota`, `rate limit`, `scale_down`, `policy`.
3. §5.1 per-token rate limit of the receiving server: it is an HTTP limiter, off by default, that the task API socket does not pass (replaced by Q6).
4. The built-in names are already `norca.cpu`, `norca.memory`, `norca.cpu_mhz`, `norca.memory_mb` (`autoscaler/metrics.go`), and spec §4.1 already says so; the source name stays `nomad-apm` (`plugins.InternalAPMNomad`), a `metric =` check is turned into a `nomad-apm` query (`admission.go` `applyTypedPolicy`), and `processor.canonicalizeAPMQuery` rewrites a short query `x_y` into `taskgroup_x_y/<group>/<job>@<ns>` (so new names with an underscore arrive with that prefix and suffix).
5. `internal-metrics-storage-tstorage.md` §3.1/§3.2 (`Custom` field, `norca.group.custom.*`) and `metric-storage-update.md` §8.1: superseded by `App` and `norca.group.app.*`.
6. §2 table rows "to build, first" (decision model, node scaling fixes) and §14 build state (branches in `wt/app-scaling`): all built and merged.
7. The store refuses non-usage metrics in `Summarize` (`metricsstore/query.go`), so `group.allocs_*` and `group.oom_kills` cannot be read for long windows today (Task A9 changes it).

---

## File Structure

| Path (under `norca/` of the worktree unless noted) | Responsibility | Part |
| --- | --- | --- |
| `api/tasks.go` (mod), `api/task_group_metrics.go` (new) | jobspec/API type of the group `metrics` block, defaults | A |
| `norca/structs/app_metrics.go` (new) | `TaskGroupMetrics`, name rule, limits, `AppUsageValue` | A |
| `norca/structs/structs.go`, `diff.go`, `autoscaler_usage.go` (mod) | `TaskGroup.Metrics`, copy/validate/diff; `TaskGroupUsage.App` | A |
| `command/agent/job_endpoint.go` (mod) | API → structs conversion | A |
| `jobspec2/hcl_metrics_test.go` (new) | HCL decoding of the block | A |
| `client/appmetrics/{parse,rates,scrape}.go` (new package) | Prometheus/JSON parsing, counter rates, HTTP read and address | A |
| `client/allocrunner/taskgroup_usage.go` (mod) | `ObserveApp`, `App` in `Flush` | A |
| `client/taskgroup_usage_app.go` (new), `client/client.go`, `client/config/config.go`, `command/agent/config_bus.go`, `command/agent/agent.go` (mod) | scheduling of reads, client config `app_metrics`, `app_scrape_timeout` | A |
| `norca/autoscaler/scaled_groups.go` (new), `norca/scaled_groups.go` (new) | the scaled-group set from the policies; kept current on every server | A |
| `norca/bus_telemetry.go` (mod) | declared-names and scaled-group filter; reported branch (B) | A, B |
| `norca/metricsstore/scaling.go` (new), `metricsstore/gauges.go` (mod), `norca/metrics_store_sample.go` (mod) | `norca.scaling.*` single-value gauges, leader sampling, the reserve of Q7 | A |
| `norca/metricsstore/{metrics,store,query}.go` (mod), `metricsstore/app.go` (new) | app and reported series, index, count, forget, query, seed | A, B, C |
| `norca/autoscaler/metric_names.go` (new), `metrics.go`, `usage_apm.go`, `admission.go`, `evaluator.go`, `status.go`, `config.go` (mod) | names, rings per name, ttl, scope, admission, no-data events | A, B, C |
| `norca/metrics_store_endpoint.go`, `norca/structs/metrics_store.go`, `api/metrics_store.go` (mod) | series list with names, history of the new series | A |
| `acl/policy.go` (mod) | `submit-metrics` | B |
| `norca/structs/metrics_report.go` (new), `norca/metrics_report_endpoint.go` (new), `norca/server.go` (mod) | report request/message, `Metrics.Report` | B |
| `command/agent/metrics_report_endpoint.go` (new), `command/agent/http.go` (mod), `api/metrics_report.go` (new) | `PUT /v1/metrics/report`, `api.Metrics().Report` | B |
| `controller/backend.go`, `controller/metrics.go` (mod), `controller/fake/fake.go` (mod) | SDK `ReportMetrics`, share helper (C) | B, C |
| `norca/autoscaler/plugins/strategy/backlog/{plugin,validate}.go` (new) | `backlog` strategy | C |
| `ui/app/components/metrics/{task-group-history,scaling-history}.js` (mod), `ui/app/components/metrics/scaling-overview.{js,hbs}` (new), `ui/app/utils/check-series.js` (new) | charts of app and reported series; the combined chart of a scaled group | A, B |
| norca-lab `labctl/appscaling_app.go` (new), `labctl/main.go`, `run-tests.ps1` (mod) | lab steps `appscaling-app`, `appscaling-report`, `appscaling-backlog` | A, B, C |
| norca-doc `content/docs/...` | pages listed per part | A, B, C |

---

# Part A — Step 7: task metrics

Working, testable result: a group declares `metrics { ... }`, the client reads the endpoint of every running allocation, the values are in the usage report, stored for scaled groups as `norca.group.app.<name>.avg|max`, drawn on the task group page, and a check `metric = "app.<name>"` scales the group. Also the `group.*` names of the built-in values, and for every scaled target the series `norca.scaling.desired|running|observed|held` with a combined chart. Every other series stays as it is (P12).

### Task A1: The group `metrics` block

**Files:**
- Create: `norca/structs/app_metrics.go`, `norca/structs/app_metrics_test.go`, `api/task_group_metrics.go`, `jobspec2/hcl_metrics_test.go`
- Modify: `api/tasks.go:442-468` (field `Metrics *TaskGroupMetrics \`hcl:"metrics,block"\``; `TaskGroup.Canonicalize` calls `g.Metrics.Canonicalize()`), `norca/structs/structs.go:6829` (`TaskGroup.Metrics *TaskGroupMetrics`; `Copy`, `Validate` at 7069), `norca/structs/diff.go:222` (diff of `Metrics`, `Include` as a string set), `command/agent/job_endpoint.go:1021` (`ApiTgToStructsTG`), `norca/structs/structs.generated.go` (codegen)
- Test: the files above, `norca/structs/diff_test.go`, `command/agent/job_endpoint_test.go`

**Interfaces:**
- Produces (structs):
  ```go
  const (
      MaxAppMetricsPerGroup = 16
      MaxAppMetricNameLen   = 64
      AppMetricsFormatPrometheus = "prometheus"
      AppMetricsFormatJSON       = "json"
      AppMetricsDefaultPath      = "/metrics"
      AppMetricsMaxBody          = 64 << 10
      AppMetricsMinInterval      = time.Second
  )
  func ValidAppMetricName(name string) bool            // ^[a-z0-9_]{1,64}$
  type TaskGroupMetrics struct {
      Port     string        // a port label of the group's network
      Path     string        // default "/metrics"
      Format   string        // "prometheus" (default) or "json"
      Interval time.Duration // 0: the client's report interval
      Include  []string
  }
  func (m *TaskGroupMetrics) Copy() *TaskGroupMetrics
  func (m *TaskGroupMetrics) Canonicalize()
  func (m *TaskGroupMetrics) Validate(tg *TaskGroup) error
  func (m *TaskGroupMetrics) Includes(name string) bool
  type AppUsageValue struct { Avg, Max float64; Samples int }
  ```
- Produces (api): `type TaskGroupMetrics struct { Port string; Path *string; Format *string; Interval *time.Duration; Include []string }` with hcl tags `port,optional`, `path,optional`, `format,optional`, `interval,optional`, `include,optional`; `func (m *TaskGroupMetrics) Canonicalize()`.

- [ ] **Step 1: Write the failing tests**

```go
// jobspec2/hcl_metrics_test.go — the HCL of spec §4.3
func TestParse_GroupMetrics(t *testing.T) {
    job := parse(t, `job "a" { group "api" {
      network { mode = "bridge"  port "http" { to = 8080 } }
      metrics { port = "http"  path = "/metrics"  format = "prometheus"  interval = "10s"
                include = ["http_requests_in_flight", "checkout_queue"] }
      task "t" { driver = "raw_exec" } } }`)
    m := job.TaskGroups[0].Metrics
    must.Eq(t, "http", m.Port)
    must.Eq(t, "/metrics", *m.Path)
    must.Eq(t, 10*time.Second, *m.Interval)
    must.Eq(t, []string{"http_requests_in_flight", "checkout_queue"}, m.Include)
}

// norca/structs/app_metrics_test.go
func TestTaskGroupMetrics_Validate(t *testing.T) // table, each case one error substring:
//   17 names                         -> "at most 16 names"
//   "Http"                           -> "invalid name"
//   strings.Repeat("a", 65)          -> "invalid name"; 64 a's pass
//   duplicate "q","q"                -> "duplicate name"
//   empty Include                    -> "include must name at least one value"
//   Port "web" (group has "http")    -> "port \"web\" is not a port label of the group"
//   Format "xml"                     -> "format must be \"prometheus\" or \"json\""
//   Path "metrics"                   -> "path must start with /"
//   Interval 500ms                   -> "interval must be at least 1s"; Interval 0 passes
func TestTaskGroup_Copy_Metrics(t *testing.T)      // copy's Include is a new slice
func TestTaskGroupDiff_Metrics(t *testing.T)       // Include ["a"] -> ["a","b"] gives an ObjectDiff "Metrics" with an added "Include" entry
func TestTaskGroupMetrics_Canonicalize(t *testing.T) // api: nil Path/Format -> "/metrics", "prometheus"
func TestJobs_ApiTgToStructsTG_Metrics(t *testing.T)  // command/agent: every field converted, Interval nil -> 0
```

- [ ] **Step 2: Run to see them fail**

Run: `go test ./jobspec2 ./norca/structs ./command/agent ./api -run 'Metrics' -count=1` (the `api` module: `go -C api test -run Metrics .`)
Expected: compile errors `unknown field Metrics`.

- [ ] **Step 3: Implement** the types, `TaskGroup.Validate` calling `tg.Metrics.Validate(tg)` when set, `Copy`, the diff, the conversion. Port labels come from `tg.Networks[*].DynamicPorts` and `ReservedPorts`.

- [ ] **Step 4: Regenerate the codec** (Global Constraints), then run Step 2 again. Expected: PASS.

- [ ] **Step 5: Commit** `api/tasks.go api/task_group_metrics.go api/tasks_test.go jobspec2/hcl_metrics_test.go norca/structs/app_metrics.go norca/structs/app_metrics_test.go norca/structs/structs.go norca/structs/diff.go norca/structs/diff_test.go norca/structs/structs.generated.go command/agent/job_endpoint.go command/agent/job_endpoint_test.go` — subject `structs, api, jobspec2: a task group declares the application values the client reads`, with `Source-Rule: independent-development`.

### Task A2: `App` values in the usage report

**Files:**
- Modify: `norca/structs/autoscaler_usage.go` (field `App map[string]AppUsageValue \`json:",omitempty"\`` on `TaskGroupUsage`), `client/allocrunner/taskgroup_usage.go`, `norca/structs/structs.generated.go`
- Test: `client/allocrunner/taskgroup_usage_test.go`, `client/taskgroup_usage_test.go`

**Interfaces:**
- Consumes: `structs.AppUsageValue`, `structs.MaxAppMetricsPerGroup` (A1).
- Produces: `func (a *TaskGroupUsageAggregator) ObserveApp(alloc *structs.Allocation, values map[string]float64)` — one sample per name; `Flush` fills `TaskGroupUsage.App` (each name with its own `Samples`, at most 16 names, the first 16 in name order); a group with only app samples is still emitted.

- [ ] **Step 1: Write the failing tests**

```go
func TestTaskGroupUsageAggregator_AppSamplesPerName(t *testing.T) {
    // alloc a: {inflight: 42} twice; alloc b: {inflight: 30, queue: 7} once; 5 cgroup samples in all
    g := flushOne(t, agg)
    must.Eq(t, structs.AppUsageValue{Avg: 38, Max: 42, Samples: 3}, g.App["inflight"])
    must.Eq(t, structs.AppUsageValue{Avg: 7, Max: 7, Samples: 1}, g.App["queue"])
    must.Eq(t, 5, g.Samples) // the cgroup samples are untouched
}
func TestTaskGroupUsageAggregator_AppNameCap(t *testing.T) // 20 names observed -> len(g.App) == 16
func TestTaskGroupUsageAggregator_AppOnly(t *testing.T)    // no cgroup sample, one app sample -> group emitted, Samples 0
func TestSplitTaskGroupUsage_App(t *testing.T)             // groups with 16 app names each: every message <= limit, all groups kept
```

- [ ] **Step 2: Run** `go test ./client/allocrunner ./client -run 'App' -count=1`. Expected: FAIL (no `ObserveApp`, no `App`).

- [ ] **Step 3: Implement** `taskGroupUsageAcc.app map[string]*appAcc{sum, max float64; samples int}` and the two functions. Note: `Flush` today skips a group with `samples == 0 && oomKills == 0`; add `&& len(acc.app) == 0`. The server's store and ring skip groups with `Samples <= 0` today: Tasks A7/A8 accept a group with app values and no cgroup sample.

- [ ] **Step 4: Codegen**, run Step 2 again. Expected: PASS.

- [ ] **Step 5: Commit** `norca/structs/autoscaler_usage.go norca/structs/structs.generated.go client/allocrunner/taskgroup_usage.go client/allocrunner/taskgroup_usage_test.go client/taskgroup_usage_test.go` — `client: the usage report carries the application values of a group`.

### Task A3: Parsing and counter rates

**Files:**
- Create: `client/appmetrics/parse.go`, `client/appmetrics/rates.go`, `client/appmetrics/parse_test.go`, `client/appmetrics/rates_test.go`

**Interfaces:**
- Produces:
  ```go
  type Reading struct { Value float64; Counter bool }
  func ParsePrometheus(r io.Reader, include map[string]struct{}) (map[string]Reading, error)
  func ParseJSON(r io.Reader, include map[string]struct{}) (map[string]Reading, error)
  type Rates struct{ /* previous counter value and time per name */ }
  func (r *Rates) Values(at time.Time, readings map[string]Reading) map[string]float64
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestParsePrometheus(t *testing.T) {
    body := "# TYPE http_requests_in_flight gauge\n" +
        "http_requests_in_flight{path=\"/a\"} 30\n" +
        "http_requests_in_flight{path=\"/b\"} 12 1700000000000\n" +
        "# TYPE http_requests counter\nhttp_requests_total 1000\n" +
        "# TYPE latency histogram\nlatency_bucket{le=\"1\"} 3\nlatency_sum 2\nlatency_count 3\n" +
        "other_metric 5\ncheckout_queue 180\nbroken_name{ 4\nnan_value NaN\n"
    got, err := ParsePrometheus(strings.NewReader(body),
        set("http_requests_in_flight", "http_requests_total", "latency", "checkout_queue", "nan_value"))
    must.NoError(t, err)
    must.Eq(t, map[string]Reading{
        "http_requests_in_flight": {Value: 42},               // label series summed
        "http_requests_total":     {Value: 1000, Counter: true},
        "checkout_queue":          {Value: 180},              // untyped = gauge
    }, got)                                                  // histogram, NaN and other names absent
}
func TestParsePrometheus_MalformedIncludedLine(t *testing.T) // "checkout_queue{x=\"1\" 5" -> no value for it, no error
func TestParseJSON(t *testing.T) // {"checkout_queue":180,"http_requests_in_flight":42,"s":"x","n":{}} include both + "s" -> 180, 42; "s" absent
func TestParseJSON_NotAnObject(t *testing.T) // "[1,2]" -> error
func TestRates_CounterRestart(t *testing.T) {
    var r Rates
    must.MapEmpty(t, r.Values(t0, c(1000)))                          // first read: no value
    must.Eq(t, 10.0, r.Values(t0.Add(10*time.Second), c(1100))["n"]) // increase per second
    must.MapEmpty(t, r.Values(t0.Add(20*time.Second), c(50)))        // decrease = restart
    must.Eq(t, 10.0, r.Values(t0.Add(30*time.Second), c(150))["n"])
}
func TestRates_GaugePassesThrough(t *testing.T)
```

- [ ] **Step 2: Run** `go test ./client/appmetrics -count=1`. Expected: FAIL (package missing).

- [ ] **Step 3: Implement** (P8). The scanner reads lines; a line whose metric name (up to `{` or space) is not included, or not `<included>` for a counter family, is skipped before any further parsing. Parse the value with `strconv.ParseFloat`; skip NaN and ±Inf.

- [ ] **Step 4: Run** Step 2. Expected: PASS.

- [ ] **Step 5: Commit** `client/appmetrics/parse.go client/appmetrics/rates.go client/appmetrics/parse_test.go client/appmetrics/rates_test.go` — `client: read the declared values of an application in Prometheus text and flat JSON`.

### Task A4: The HTTP read and its address

**Files:**
- Create: `client/appmetrics/scrape.go`, `client/appmetrics/scrape_test.go`

**Interfaces:**
- Consumes: `serviceregistration.GetAddress` (`client/serviceregistration/address.go:19`), `structs.AppMetrics*` (A1), A3 parsers.
- Produces:
  ```go
  type Target struct { URL, Format string; Include map[string]struct{} }
  func TargetFor(alloc *structs.Allocation, status *structs.AllocNetworkStatus, m *structs.TaskGroupMetrics) (Target, error)
  type Scraper struct{ /* *http.Client */ }
  func NewScraper(timeout time.Duration) *Scraper
  func (s *Scraper) Read(ctx context.Context, t Target) (map[string]Reading, error)
  ```
  `TargetFor`: address mode `alloc` when the group's network mode is `bridge` or `cni/*` (the allocation's address and the port's `to`), `host` otherwise; never another allocation's address.

- [ ] **Step 1: Write the failing tests**

```go
func TestTargetFor(t *testing.T) // table:
//   bridge, NetworkStatus.Address "172.26.64.5", port http to=8080 value=25000 -> "http://172.26.64.5:8080/metrics"
//   host, HostIP "10.0.0.4", port http value=25000                          -> "http://10.0.0.4:25000/metrics"
//   unknown label                                                            -> error
//   bridge without NetworkStatus.Address                                     -> error
func TestScraper_Read(t *testing.T) // httptest server; table of handler -> outcome:
//   200 + text                     -> values
//   body of AppMetricsMaxBody+1    -> error "larger than 65536 bytes"
//   302 to "/other"                -> error (no redirect followed)
//   500                            -> error
//   sleeps 3s, timeout 2s          -> error within 2.5s
func TestScraper_IgnoresProxy(t *testing.T) // t.Setenv("HTTP_PROXY","http://127.0.0.1:1") -> read still succeeds
```

- [ ] **Step 2: Run** `go test ./client/appmetrics -run 'Target|Scraper' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement** with `http.Transport{Proxy: nil}`, `CheckRedirect` returning `http.ErrUseLastResponse` and a non-2xx check, `io.LimitReader(body, AppMetricsMaxBody+1)`.

- [ ] **Step 4: Run** Step 2. Expected: PASS.

- [ ] **Step 5: Commit** `client/appmetrics/scrape.go client/appmetrics/scrape_test.go` — `client: read an allocation's metrics endpoint on its own address, bounded in time and size`.

### Task A5: Client wiring and configuration

**Files:**
- Create: `client/taskgroup_usage_app.go`, `client/taskgroup_usage_app_test.go`
- Modify: `client/taskgroup_usage.go:197-251` (`collectTaskGroupUsage` calls `observe` for each running alloc with `tg.Metrics`, and `forget` for those gone), `client/client.go:458` (construct), `client/config/config.go` (`AppMetricsDisabled bool`, `AppScrapeTimeout time.Duration`), `command/agent/config_bus.go:424` (`ClientUsageConfig.AppMetrics *bool \`hcl:"app_metrics"\``, `AppScrapeTimeout string \`hcl:"app_scrape_timeout"\``, Copy/Merge), `command/agent/agent.go:1018`
- Test: `client/taskgroup_usage_app_test.go`, `command/agent/config_bus_test.go`

**Interfaces:**
- Consumes: A2 `ObserveApp`, A3 `Rates`, A4 `TargetFor`/`Scraper`.
- Produces:
  ```go
  const appScrapeConcurrency = 8
  type appScrapes struct{ /* per alloc: last read, in flight, Rates; semaphore */ }
  func newAppScrapes(read func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error),
      agg *allocrunner.TaskGroupUsageAggregator, now func() time.Time) *appScrapes
  func (a *appScrapes) observe(ctx context.Context, alloc *structs.Allocation, st *state.State, reportInterval time.Duration)
  func (a *appScrapes) forget(running map[string]struct{})
  ```
  A read is due when `now - last >= interval` (the block's `Interval`, else `reportInterval`); it runs in its own goroutine under the semaphore; on success `agg.ObserveApp(alloc, rates.Values(now, readings))`; on failure no value and `metrics.IncrCounter([]string{"client", "app_metrics", "read_failed"}, 1)`.
- Agent config: `client { usage { app_metrics = true  app_scrape_timeout = "2s" } }`, defaults true and 2s.

- [ ] **Step 1: Write the failing tests**

```go
func TestAppScrapes_OneReadPerInterval(t *testing.T)            // fake clock, observe every 1s for 30s, interval 10s -> 3 reads
func TestAppScrapes_SlowEndpointDoesNotDelayUsage(t *testing.T) // Review Focus 1: read blocks on a channel;
    // observe returns within 50ms; 5 more observes while blocked start no second read for that alloc;
    // 20 allocs blocked -> at most appScrapeConcurrency reads running
func TestAppScrapes_FailedReadGivesNoValue(t *testing.T)        // read error -> aggregator has no App for the group
func TestAppScrapes_ForgetStoppedAlloc(t *testing.T)            // forget drops its Rates: a restarted alloc's first counter read gives no value
func TestConfig_ClientUsageAppMetrics(t *testing.T)             // HCL usage { app_metrics = false  app_scrape_timeout = "1s" }; merge keeps b's values
```

- [ ] **Step 2: Run** `go test ./client -run 'AppScrapes' -count=1` and `go test ./command/agent -run 'ClientUsageAppMetrics' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.** `app_metrics = false` or `usage { enabled = false }` → no reads at all.

- [ ] **Step 4: Run** Step 2, then `bash "$TEMP/dt.sh" E:/orchestrate/wt/app-metrics go test -race ./client -run 'AppScrapes|TaskGroupUsage' -count=1`. Expected: PASS.

- [ ] **Step 5: Commit** `client/taskgroup_usage_app.go client/taskgroup_usage_app_test.go client/taskgroup_usage.go client/client.go client/config/config.go command/agent/config_bus.go command/agent/config_bus_test.go command/agent/agent.go` — `client: read the metrics endpoints of the running allocations once per interval`, with `Source-Rule: independent-development` (client.go, config.go, agent.go).

### Task A6: Scaled groups, and the server keeps the declared names of scaled groups only

**Files:**
- Create: `norca/autoscaler/scaled_groups.go`, `norca/autoscaler/scaled_groups_test.go`, `norca/scaled_groups.go`, `norca/scaled_groups_test.go`
- Modify: `norca/bus_telemetry.go:275-316` (after `keepOwnTaskGroups`, `keepScaledAppMetrics`), `norca/server.go` (start `scaledGroupsLoop` on every server next to `metricsStoreSampleLoop`), `norca/metricsstore/store.go` (`SetScaledGroups`, `Scaled`)
- Test: `norca/autoscaler_usage_test.go`

**Interfaces:**
- Produces:
  ```go
  // autoscaler: the groups a policy scales (P13): its target group, and every
  // group its enabled checks name through the /<group>/<job>@<namespace> suffix
  // (nomad-apm queries and metric = names). Nil for a disabled policy or a
  // policy without a group (cluster policies).
  func ScaledGroupKeys(p *structs.ScalingPolicy) []metricsstore.GroupKey
  // server
  func (s *Server) scaledGroupsLoop(ctx context.Context) // blocks on a memdb watch of the scaling policies table, rebuilds the set on change
  func (s *Server) isScaledGroup(k metricsstore.GroupKey) bool // atomic.Pointer[map[GroupKey]struct{}]
  func (s *Server) keepScaledAppMetrics(report *structs.TaskGroupUsageReport)
  // store
  func (s *Store) SetScaledGroups(set map[GroupKey]struct{})
  func (s *Store) Scaled(key GroupKey) bool
  ```
  `keepScaledAppMetrics`: per group, the `App` map is dropped when the group is not scaled (P15, counted in `norca.server.bus.telemetry.unscaled_values`); for a scaled group, the job's current version from the state (`JobByID`), names not in `tg.Metrics.Include` and invalid names dropped, counted in `norca.server.bus.telemetry.undeclared_app_metrics` (P4). The usage values of every group pass unchanged (P12).

- [ ] **Step 1: Write the failing tests**

```go
func TestScaledGroupKeys(t *testing.T) // table:
//   enabled horizontal policy, target default/web/api                     -> [default/web/api]
//   same, disabled                                                        -> nil
//   engine "external" (Policy["engine"]), target default/web/api          -> [default/web/api]
//   custom-object policy of group default/db/ctl                          -> [default/db/ctl]
//   check query "taskgroup_avg_cpu/other/web@default" on target web/api   -> [default/web/api, default/web/other]
//   check metric "app.x/g2/j@prod"                                        -> includes prod/j/g2
//   cluster policy (no Group)                                             -> nil
func TestServer_ScaledGroupsFollowPolicies(t *testing.T) {
    // register a job with a scaling policy: isScaledGroup(key) within 5s; store.Scaled(key) too
    // disable the policy (Job.Register with enabled = false): not scaled within 5s
}
func TestBusTelemetry_AppNamesDeclaredOnly(t *testing.T) // Review Focus 3, job with a policy:
//   group includes ["inflight"]; report App{"inflight","rogue"} -> store.AppNames(key) == ["inflight"]
//   new version with include ["queue"]; App{"inflight","queue"} -> "queue" stored, that report's "inflight" dropped
func TestBusTelemetry_AppUnscaledGroupNotStored(t *testing.T) {
    // job with a metrics block and no policy; report App{"inflight"} and CPU values
    must.SliceEmpty(t, store.AppNames(key))
    must.Eq(t, 40.0, history(t, s, "norca.group.cpu").Avg) // the full usage set is stored as before
}
```

- [ ] **Step 2: Run** `go test ./norca/autoscaler -run TestScaledGroupKeys -count=1` and `go test ./norca -run 'ScaledGroupsFollowPolicies|AppNamesDeclaredOnly|AppUnscaledGroupNotStored' -count=1` (needs A7's `AppNames`; write A7's store part first if run alone). Expected: FAIL.

- [ ] **Step 3: Implement.** Reuse the suffix parsing of `usage_apm.parseQuery` (move the suffix split into a function both use); no second parser.

- [ ] **Step 4: Run** Step 2 and `TestBusTelemetry_TaskGroupUsage`. Expected: PASS.

- [ ] **Step 5: Commit** `norca/autoscaler/scaled_groups.go norca/autoscaler/scaled_groups_test.go norca/autoscaler/usage_apm.go norca/scaled_groups.go norca/scaled_groups_test.go norca/bus_telemetry.go norca/server.go norca/metricsstore/store.go norca/autoscaler_usage_test.go` — `norca: application values are kept for scaled groups and the names their job declares`, with `Source-Rule: independent-development` (server.go).

### Task A7: App series in the metrics store

**Files:**
- Create: `norca/metricsstore/app.go`, `norca/metricsstore/app_test.go`
- Modify: `norca/metricsstore/metrics.go` (window gets `app map[string]*appWindow`), `store.go` (index `series map[GroupKey]*groupSeries` with app names and their newest window; `seriesCountLocked` adds 2 per name; `ingestLocked` accepts a group with `App` and `Samples == 0`; `flush` writes `norca.group.app.<name>.avg|.max`; `forget` per name; `savedSeries.App map[string]map[string]int64` keyed by `groupLastID`; `UsageSince` fills `Usage.App`; `Status.DroppedNames`), `query.go` (`Query` and `Summarize` accept app metric names)

**Interfaces:**
- Produces:
  ```go
  const AppMetricPrefix = "norca.group.app."
  func AppMetric(name string) string                 // AppMetricPrefix + name
  func appName(metric string) (string, bool)
  func (s *Store) AppNames(key GroupKey) []string    // sorted
  type GroupSeries struct { Key GroupKey; App, Reported []string }
  func (s *Store) GroupSeries() []GroupSeries        // sorted like Groups()
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestStore_AppSeries(t *testing.T) {
    // two reports in one sample interval: App inflight {Avg 40, Max 50, Samples 4} and {Avg 20, Max 30, Samples 4}
    pts, _, err := s.Query(key, AppMetric("inflight"), from, to, 0)
    must.NoError(t, err)
    must.Eq(t, 30.0, pts[0].Avg); must.Eq(t, 50.0, pts[0].Max)
}
func TestStore_AppSeriesCountTowardMaxSeries(t *testing.T) // MaxSeries = seriesPerGroup+2: "a" stored, "b" dropped, Status().DroppedNames == 1, Series == seriesPerGroup+2
func TestStore_AppNameCap(t *testing.T)                    // 20 names of one group over time -> 16 kept (P3)
func TestStore_AppNamesSurviveReopen(t *testing.T)         // close, Open same dir -> AppNames == ["inflight"]
func TestStore_ForgetAppName(t *testing.T)                 // a name without a point within the retention leaves the index, the group stays
func TestStore_UsageSinceApp(t *testing.T)                 // window's Usage.App["inflight"] == {Avg 30, Max 50}
func TestStore_SummarizeApp(t *testing.T)                  // Summarize(key, AppMetric("inflight"), ...) Samples > 0
```

- [ ] **Step 2: Run** `go test ./norca/metricsstore -count=1`. Expected: FAIL (`AppMetric` undefined).

- [ ] **Step 3: Implement.** `savedSeries` of a file without `App` loads with no names (no compatibility needed, but no crash).

- [ ] **Step 4: Run** Step 2, then `-race` in the container for `./norca/metricsstore`. Expected: PASS.

- [ ] **Step 5: Commit** the five files — `metricsstore: store the application values of a group, two series per name`.

### Task A8: Check names, the app ring and admission

**Files:**
- Create: `norca/autoscaler/metric_names.go`, `norca/autoscaler/metric_names_test.go`
- Modify: `norca/autoscaler/metrics.go` (`groupUsage.app map[string]*valueRing`; `record` and `seed` take `App` with per-name weights; groups with `Samples == 0` and app values are taken), `usage_apm.go` (`parseQuery` resolves the new forms **before** the legacy `op_metric` split; `aggregate`/`fromHistory` per kind; `scopeOf`), `admission.go` (`validateTypedCheck` uses `IsCheckMetric`; new `ValidateAppMetricNames`), `norca/job_endpoint_hook_scaling.go:45` (calls it)
- Test: `norca/autoscaler/metrics_test.go`, `usage_apm_test.go`, `admission` tests in `typed_test.go`, `norca/job_endpoint_hook_scaling_test.go`

**Interfaces:**
- Produces:
  ```go
  type metricKind int // metricResource, metricApp, metricReported (B5), metricOOMKills, metricAllocsRunning, metricAllocsQueued (A9)
  type metricRef struct { kind metricKind; usage usageMetric; name string }
  // parseMetricName parses a check metric without the target suffix:
  //   norca.cpu|norca.memory|norca.cpu_mhz|norca.memory_mb       (unchanged, D2)
  //   group.cpu|group.memory|group.cpu_mhz|group.memory_mb       (same values)
  //   app.<name>, group.app.<name>
  func parseMetricName(expr string) (metricRef, bool)
  func IsCheckMetric(name string) bool           // IsBuiltinMetric keeps its meaning
  func ValidateAppMetricNames(tg *structs.TaskGroup) error // P5
  type valueBucket struct { start int64; weight, sum, max float64 }
  type valueRing struct { buckets [usageBuckets]valueBucket }
  func (c *usageCollector) queryApp(now time.Time, key targetKey, name string, from, to time.Time) (usageAggregate, error)
  ```
  `scopeOf`: an app value of the policy's own group with op avg is `valueScopeWindow`; of another group `valueScopeUnknown`.

- [ ] **Step 1: Write the failing tests**

```go
func TestParseMetricName(t *testing.T) // table (input -> kind, name / ok):
//   "norca.cpu" -> resource cpu;  "group.cpu" -> resource cpu;  "group.memory_mb" -> resource memory_mb
//   "app.inflight" -> app "inflight";  "group.app.avg_latency" -> app "avg_latency"
//   "app.Bad", "app.", "group.app." , "app." + 65 x "a" -> !ok
func TestUsageAPM_AppQuery(t *testing.T) {
    // full window of reports for (default, j, g) with App inflight avg 75 and for g2 avg 10
    must.Eq(t, 75.0, query(t, u, "app.inflight"))
    must.Eq(t, 10.0, query(t, u, "group.app.inflight/g2/j@default"))
    must.Eq(t, 75.0, query(t, u, "taskgroup_app.avg_latency/g/j@default")) // canonicalized short form (name "avg_latency")
    must.Eq(t, 75.0, query(t, u, "taskgroup_avg_cpu-allocated"))           // legacy form unchanged (D2)
}
func TestUsageCollector_AppWeightedBySamplesPerName(t *testing.T) // g.Samples 10 but App x {Avg 10, Samples 1} + {Avg 40, Samples 3} -> 32.5
func TestUsageCollector_SeedApp(t *testing.T)                     // Review Focus 4: seeds with Usage.App fill the ring; full window -> no ErrInsufficientData
func TestUsageAPM_AppHistory(t *testing.T)                        // query_window beyond metrics_window reads history metric "norca.group.app.inflight"
func TestUsageAPM_ScopeOfApp(t *testing.T)                        // own group -> valueScopeWindow; "group.app.x/g2/j@default" -> valueScopeUnknown
func TestValidateAppMetricNames(t *testing.T)
//   include ["inflight"], check metric "app.queue"            -> error `check "c": the metrics block of group "g" does not include "queue"`
//   "group.app.queue/other/j@default"                          -> no error
//   metric "app.inflight", group without metrics block         -> error
func TestAutoscaler_AppMetricScaleUp(t *testing.T) // spec §7.1: count 4, app inflight avg 75 for a full window, target-value 50 -> Job.Scale to 6
```

- [ ] **Step 2: Run** `go test ./norca/autoscaler ./norca -run 'ParseMetricName|AppQuery|AppWeighted|SeedApp|AppHistory|ScopeOfApp|ValidateAppMetricNames|AppMetricScaleUp' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.** Keep `historyMetrics` for the four resources; an app name maps to `metricsstore.AppMetric(name)`. The error text of a bad `metric` lists the accepted forms.

- [ ] **Step 4: Run** Step 2 and the D2 set of the Global Constraints, then `-race` of `./norca/autoscaler` in the container. Expected: PASS.

- [ ] **Step 5: Commit** the files — `autoscaler: a check reads the application values as app.<name> and group.* names`, with `Source-Rule: independent-development` (evaluator/processor-family files of IBM origin if touched; `usage_apm.go`, `metrics.go`, `admission.go` are Norca files).

### Task A9: The other `group.*` names

**Files:**
- Modify: `norca/autoscaler/metrics.go` (`usageCPUThrottled`, `usageMemoryCacheMB` in the ring; `usageBucket.oomKills float64` summed), `metric_names.go` (`group.cpu_throttled`, `group.memory_cache_mb`, `group.oom_kills`, `group.allocs_running`, `group.allocs_queued`), `usage_apm.go`, `norca/metricsstore/query.go` (`Summarize` accepts `kindState` and `kindCounter`; for a counter `Avg` is the mean per interval and `Samples` the intervals)
- Test: `norca/autoscaler/usage_apm_test.go`, `norca/metricsstore/store_test.go`

**Interfaces:**
- Consumes: `Deps.UsageHistory` (unchanged signature), `usageAPM.runningAllocs`, the job summary (`state.JobSummaryByID`) for queued.
- Produces: P6 semantics; scope of all five is `valueScopeUnknown` except `group.cpu_throttled` and `group.memory_cache_mb` (per instance, window).

- [ ] **Step 1: Write the failing tests**

```go
func TestStore_SummarizeStateAndCounter(t *testing.T) // fails on main: "unknown metric"
//   allocs_running 2,4 in two intervals -> Avg 3; oom_kills 1,2 -> Avg 1.5, Samples 2
func TestUsageAPM_GroupExtraNames(t *testing.T) // table:
//   group.cpu_throttled -> CPUThrottledPercent avg;  group.memory_cache_mb -> MemoryCacheMB avg
//   group.oom_kills over a window with reports of 1 and 2 kills -> 3
//   group.allocs_running: history Avg 3 -> 3; history empty, 2 running in state -> 2
//   group.allocs_queued: history empty, summary Queued 5 -> 5
```

- [ ] **Step 2: Run** `go test ./norca/metricsstore ./norca/autoscaler -run 'SummarizeStateAndCounter|GroupExtraNames' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.** **Step 4: Run** Step 2 + D2 set. Expected: PASS.

- [ ] **Step 5: Commit** — `autoscaler: a check can read throttling, page cache, OOM kills and the allocation counts of a group`.

### Task A10: Scaling series of scaled targets, and the reserve for scaled groups

**Files:**
- Create: `norca/metricsstore/scaling.go`, `norca/metricsstore/scaling_test.go`, `norca/autoscaler/samples.go`, `norca/autoscaler/samples_test.go`
- Modify: `norca/metricsstore/gauges.go` (registry entries; single-value gauges: `flush` writes the plain name, `seriesCountLocked` counts 1; `Query`/`Summarize` read the plain series with `Avg == Max`), `norca/metricsstore/store.go` (the reserve of Q7 in `ingestLocked`, `RecordAllocs`, `gaugeSeriesLocked` and the app/reported admission; `Status.DroppedScaledSeries`), `norca/autoscaler/status.go` (`Evaluation.Observed *float64` from `population.average` over the metrics window), `norca/metrics_store_sample.go:112` (inside `if s.IsLeader()`, append `scalingGauges`)
- Test: the files above, `norca/metrics_store_sample_test.go`

**Interfaces:**
- Consumes: A6 `Store.Scaled`/`SetScaledGroups`; the status book (`statusBook.get`).
- Produces:
  ```go
  // metricsstore
  const (
      MetricScalingDesired  = "norca.scaling.desired"
      MetricScalingRunning  = "norca.scaling.running"
      MetricScalingObserved = "norca.scaling.observed"
      MetricScalingHeld     = "norca.scaling.held" // 0/1, label reason (P16)
  )
  // gaugeLabels: the three counts {ns, job, group, policy, kind, name}; held also {reason} (P17)
  func SingleValueGauge(metric string) bool // true for the four above
  const scaledReservePercent = 5           // Q7
  // autoscaler
  type ScalingSample struct {
      PolicyID, Namespace, Job, Group string
      Kind, Name                      string // custom-object target; "" for a group
      Desired, Running                int64
      Observed                        *float64
      HoldReason                      string  // "" when not held
  }
  func (a *Autoscaler) ScalingSamples() []ScalingSample // from the status book, policies with an evaluation only
  // server
  func scalingGauges(samples []autoscaler.ScalingSample, prevHeld map[string]string) ([]metricsstore.Gauge, map[string]string)
  ```
  `scalingGauges` writes `held{reason=R} = 1` while held for R and `held{reason=R} = 0` once in the next sample after the hold for R ended (`prevHeld` is keyed by policy ID); `observed` only when known.

- [ ] **Step 1: Write the failing tests**

```go
func TestScalingGauges(t *testing.T) {
    // sample 1: desired 4, running 3, observed 3.5, held "cooldown"
    //   -> desired 4, running 3, observed 3.5, held{reason=cooldown} 1; labels ns/job/group/policy, kind "" name ""
    // sample 2: not held -> held{reason=cooldown} 0
    // sample 3: not held -> no held gauge
    // object target {Kind "db.example.com/PostgresCluster", Name "billing"} -> labels kind and name set
}
func TestStore_ScalingSeriesSingleValue(t *testing.T) // RecordGauges desired 4: tstorage has "norca.scaling.desired" (no .avg/.max); Status().Series grows by 1; History returns Avg 4 Max 4
func TestStore_ScaledSeriesAdmittedFirst(t *testing.T) {
    // Review Focus 6. MaxSeries = 20 * seriesPerGroup; reserve 5 %
    // fill with unscaled groups until refused: refused at count + seriesPerGroup > 95 % of MaxSeries, DroppedGroups 1
    // SetScaledGroups({s}); report for s with App {x}: its full set and app.x stored; scaling gauges for s stored
    // more scaled groups until the whole MaxSeries is used: the next is refused, DroppedScaledSeries 1
}
func TestAutoscaler_ScalingSamples(t *testing.T) // one policy evaluated (desired 4, running 4) and one held by "gate" -> two samples, the second HoldReason "gate"; a policy never evaluated -> none
func TestMetricsStoreSample_ScalingSeriesLeaderOnly(t *testing.T) // 3-server test cluster: after a sample interval the leader's store has norca.scaling.desired for the policy, a follower's store has none
```

- [ ] **Step 2: Run** `go test ./norca/metricsstore ./norca/autoscaler -run 'ScalingGauges|ScalingSeriesSingleValue|ScaledSeriesAdmittedFirst|ScalingSamples' -count=1` and `go test ./norca -run TestMetricsStoreSample_ScalingSeriesLeaderOnly -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.** The reserve check is one helper, `func (s *Store) admitLocked(n int, scaled bool) bool`, used by every place that adds series; `scaled` is true for the series of a group in the scaled set, app and reported names, and `norca.scaling.*`.

- [ ] **Step 4: Run** Step 2, the existing `TestStore_MaxSeries` (its refusal point moves to 95 % of `MaxSeries` for unscaled groups: update its expected count with the reserve), and `-race` for `./norca/metricsstore ./norca/autoscaler` in the container. Expected: PASS.

- [ ] **Step 5: Commit** the files — `metrics store: the desired, running and observed counts and the holds of scaled targets, admitted before unscaled groups`.

### Task A11: Series list and history API

**Files:**
- Modify: `norca/structs/metrics_store.go:111` (`MetricsGroup.App []string \`json:",omitempty"\``, `MetricsGroup.Scaled bool`), `norca/metrics_store_endpoint.go:190` (`Series` uses `store.GroupSeries()` and `store.Scaled`; `History` already passes the name through to `Query`; a `norca.scaling.*` gauge needs read-job on its `ns` label, like a group), `api/metrics_store.go:219` (`App []string`, `Scaled bool`), `norca/structs/structs.generated.go`
- Test: `norca/metrics_store_endpoint_test.go`

- [ ] **Step 1: Write the failing tests** `TestMetricsStore_SeriesListsAppNames` (reply group has `App == ["inflight"]` and `Scaled == true`; an unscaled group has `Scaled == false`; a token without read-job in the namespace sees no group), `TestMetricsStore_HistoryAppMetric` (`Metric: "norca.group.app.inflight"` returns points; `"norca.group.app.Bad"` → 400 "unknown metric") and `TestMetricsStore_HistoryScalingSeriesACL` (`norca.scaling.desired` with labels ns `prod`: a token with read-job in `prod` gets points, one without gets 403).
- [ ] **Step 2: Run** `go test ./norca -run 'TestMetricsStore_(SeriesListsAppNames|HistoryAppMetric|HistoryScalingSeriesACL)' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**, codegen. **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit** — `metrics store: the series list names the application values of a group`.

### Task A12: UI series and the combined chart of a scaled group

**Files:**
- Create: `ui/app/utils/check-series.js`, `ui/tests/unit/utils/check-series-test.js`, `ui/app/components/metrics/scaling-overview.{js,hbs}`, `ui/tests/integration/components/scaling-overview-test.js`
- Modify: `ui/app/components/metrics/task-group-history.{js,hbs}` (one chart per `App` name of the series list: avg and max lines, `data-test-app-metric="<name>"`), `ui/app/components/metrics/scaling-history.{js,hbs}` (optional `@checkMetrics`: one more line set per store metric), `ui/app/components/scaling/policy.{js,hbs}` (passes `checkSeries`), `ui/app/templates/jobs/job/task-group.hbs:67` (`<Metrics::ScalingOverview>` above the history when the series list says `Scaled`), `ui/mirage/config.js` (series with `App` and `Scaled`; `norca.scaling.*` histories)
- Test: `ui/tests/integration/components/metrics-history-test.js`, the tests above

**Interfaces:**
- Produces: `export function checkSeries(metric /* "app.x", "group.app.x", "group.cpu", ... */) /* -> "norca.group.app.x" | "norca.group.cpu" | null */` (a suffix `/<group>/<job>@<ns>` → null: another group's series is not drawn on this page).
- Produces: `<Metrics::ScalingOverview @namespace @job @group @policy @range />` — one chart: the load (the first check's series via `checkSeries`, else `norca.group.cpu`) on the right axis; `norca.scaling.desired` and `norca.scaling.running` as steps on the left axis; a shaded band for every run of `norca.scaling.held{reason=R} == 1`, its tooltip "held: R". `export function heldBands(points /* [{Time, Avg}] per reason */) /* -> [{from, to, reason}] */` in the component file.

- [ ] **Step 1: Write the failing tests**: unit table of `checkSeries`; unit `heldBands` (points 1,1,0 for `cooldown` → one band from the first to the third time; two reasons → two bands); integration: series `App: ["inflight"]` → `[data-test-app-metric="inflight"]` exists and the history request had `metric=norca.group.app.inflight`; policy with check metric `app.inflight` → `ScalingHistory` requests that series; `ScalingOverview` with mirage histories → `[data-test-scaling-overview]` has the series "Desired", "Running" and the load series, and `[data-test-held-band="cooldown"]`; a group with `Scaled: false` → no `[data-test-scaling-overview]` on the task group page.
- [ ] **Step 2: Run** in the container (`build.ps1 UiTest`, then `npx ember test --path dist-test-linux --filter "metrics|check-series|policy|scaling-overview"`). Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run** again plus `npx eslint` and `npx ember-template-lint` on the changed files. Expected: PASS.
- [ ] **Step 5: Commit** the UI files — `ui: the task group and policy pages draw the application values and the scaling of a scaled group`; then `.\build.ps1 UiProd` and commit `command/agent/bindata_assetfs.go` alone — `ui: regenerate the embedded UI for the application values`.

### Task A13: Docs, lab, source record (end of Part A)

**Files:**
- norca-doc: create `content/docs/job-specification/metrics.md`; modify `job-specification/group.md` (block list), `features/autoscaler/_index.md` (section "Application values": the block, the names `app.<name>`, `group.*` table, an example with a CPU safety check next to an app check, the bridge/host address rule, "a failed read gives no value"), `configuration/client.md` (`usage` keys `app_metrics`, `app_scrape_timeout`), `api/metrics-store.md` (`App` in the series list, `norca.group.app.<name>`), `configuration/metrics_store.md` (two series per name toward `max_series`; which groups are scaled and get the extras; the reserve of the scaled groups (Q7); the sizing line: **a large cluster (many jobs) sizes `metrics_store { max_series }` for 28 series per group, plus 2 per app or reported name, plus 4 per scaled target** — the store counts 14 group metrics × `.avg`/`.max` = 28 for every group (`seriesPerGroup`), not 22; the scaled-target figure is 3 counts + 1 hold reason, one more per further reason seen within the retention (P16)), `api/metrics-store.md` (`norca.scaling.*` series and their labels), `features/autoscaler/_index.md` (the combined chart), `features/system-bus.md#task-group-usage` (the report carries the values), `features/autoscaler/reference/plugins/apm/nomad.md` (the names the `nomad-apm` source accepts), `design/application-autoscaling-plan.md` (status: task metrics built)
- norca-lab: create `labctl/appscaling_app.go`; modify `labctl/main.go` (case `appscaling-app`), `run-tests.ps1` (after `appscaling-load`), `README.md`
- norca: `CLEAN_ROOM.md` section "Application values in the usage report"; norca-lab `cleanroom/README.md` the same text
- design (not committed): spec §14 build state and as-built notes; `design/ui-design-review.md` (task group and policy pages)

- [ ] **Step 1: Lab step `appscaling-app`, written to fail on main** (the jobspec has a `metrics` block, which main refuses):
  - job `api`, group `g` host mode, dynamic port `http`, raw_exec task: `python3 -m http.server $NORCA_PORT_http --directory <task dir>/www` serving `www/metrics`, a link to `/tmp/norca-lab-inflight` on its node; `metrics { port = "http"  include = ["http_requests_in_flight"] }`; scaling min 1 max 4, `evaluation_interval = "10s"`, `cooldown = "30s"`, check `metric = "app.http_requests_in_flight"`, target-value 50;
  - group `j` in bridge mode, `format = "json"`, serving `{"checkout_queue": 7}`, scaling min 1 max 1 with a check `metric = "app.checkout_queue"` (scaled, so its values are stored, P13);
  - group `k` in host mode with the same `metrics` block as `g` and no policy (not scaled);
  - checks: `/v1/metrics/series` lists `App ["http_requests_in_flight"]` for `api/g`, `["checkout_queue"]` for `api/j`, no `App` and `Scaled false` for `api/k` (while `norca.group.cpu` of `api/k` has points); with the file at `http_requests_in_flight 150` on every r1 node, `api/g` reaches 4 within 3 minutes (every instance reads 150: the maximum); `scaling policy info` shows the check value 150; the leader's store has `norca.scaling.desired` 4 and `norca.scaling.held{reason="cooldown"}` 1 for the policy of `api/g`; with `http_requests_in_flight 10`, it returns to 1 (`ceil(4 × 10 / 50) = 1`); history of `norca.group.app.checkout_queue` has points with avg 7.
- [ ] **Step 2: Run the lab** (Global Constraints: rebuild binary, then `.\run-tests.ps1 -Cases appscaling -NorcaDir E:/orchestrate/wt/app-metrics`). Expected: `appscaling`, `appscaling-load`, `appscaling-app` PASS.
- [ ] **Step 3: Docs** in the norca-doc worktree; `hugo` build with 0 broken links.
- [ ] **Step 4: Source record** in both copies (`cmp` with CR stripped).
- [ ] **Step 5: Commit** each repository's files by name: norca-lab `labctl/appscaling_app.go labctl/main.go run-tests.ps1 README.md cleanroom/README.md runs/<stamp>.md`; norca-doc the pages; norca `CLEAN_ROOM.md`. Report to the user: Part A is complete and usable on its own.

---

# Part B — Step 8: operator-reported metrics

Working, testable result: an operator with the `submit-metrics` capability reports values for a task group (`PUT /v1/metrics/report`, `api.Metrics().Report`, `controller` SDK); every server stores them as `norca.group.reported.<name>`; a check `metric = "reported.<name>"` scales the group, from zero too; a value expires after its `ttl`, and a check without data publishes `ScalingCheckNoData` once.

### Task B1: The `submit-metrics` capability

**Files:**
- Modify: `acl/policy.go:57` (constant `NamespaceCapabilitySubmitMetrics = "submit-metrics"`), `:241` (valid), `:294` (`write` expansion; not `read`, not `scale`)
- Test: `acl/policy_test.go`, `acl/acl_test.go`

- [ ] **Step 1: Write the failing tests** `TestParse_SubmitMetricsCapability` (namespace policy `capabilities = ["submit-metrics"]` parses), `TestExpandNamespacePolicy_SubmitMetrics` (`write` has it; `read` and `scale` do not), `TestACL_AllowNsOp_SubmitMetrics` (a scale policy alone does not allow it).
- [ ] **Step 2: Run** `go test ./acl -run SubmitMetrics -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit** `acl/policy.go acl/policy_test.go acl/acl_test.go` — `acl: submit-metrics lets a token report values for scaling, not scale`, with `Source-Rule: independent-development`.

### Task B2: Report types, the subject and the stream

**Files:**
- Create: `norca/structs/metrics_report.go`, `norca/structs/metrics_report_test.go`
- Modify: `norca/structs/bus.go` (subject func), `norca/bus_telemetry.go:75-95` (second stream subject), `norca/bus/events.go:466-492` (collision check covers it), `norca/structs/structs.generated.go`
- Test: `norca/bus_internal_subjects_test.go`, `norca/bus/events_test.go`

**Interfaces:**
- Produces:
  ```go
  const (
      MetricsReportRPCMethod         = "Metrics.Report"
      MetricsReportMinInterval       = time.Second
      MetricsReportRetryAfterSeconds = 1
  )
  type MetricsTarget struct { Job, Group, Object string } // Object "<group>/<Kind>/<name>" (Part C)
  type MetricsReportRequest struct {
      Target MetricsTarget
      Values map[string]float64
      TTL    time.Duration // 0: the default of the reading policy (P2)
      WriteRequest         // Namespace, Region, AuthToken
  }
  type MetricsReportResponse struct { WriteMeta }
  func (r *MetricsReportRequest) Validate() error
  // ReportedMetrics is the message on the bus.
  type ReportedMetrics struct {
      Namespace string; Target MetricsTarget; Values map[string]float64
      TTL time.Duration; At time.Time; Server string
  }
  func BusReportedSubject(region, serverID string) string // "norca.telemetry.<region>.reported.<server token>" (Q4)
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestMetricsReportRequest_Validate(t *testing.T) // table -> error substring:
//   Job "orders" Group "worker", Values {queue_depth: 1240, consumer_lag_seconds: 14.2} -> nil (spec §5.1)
//   Job without Group -> "group";  Job+Group and Object -> "either a task group or an object"
//   no values -> "at least one value";  17 values -> "at most 16"
//   name "Queue" -> "invalid name";  NaN or +Inf -> "not a finite number";  TTL -1s -> "ttl"
func TestBusReportedSubject(t *testing.T) // ("eu", "srv.1") -> "norca.telemetry.eu.reported.srv_1"
func TestTelemetryStream_ReportedSubject(t *testing.T) // stream config Subjects == [norca.telemetry.eu.*, norca.telemetry.eu.reported.*]
func TestBusGrant_NodeCannotPublishReported(t *testing.T) // a node's grant (node ID "reported") cannot publish norca.telemetry.<r>.reported.<x>
```

- [ ] **Step 2: Run** `go test ./norca/structs ./norca ./norca/bus -run 'MetricsReport|ReportedSubject|NodeCannotPublishReported' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**, codegen. **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit** — `structs, bus: the message of reported values and its server-only subject`.

### Task B3: `Metrics.Report`

**Files:**
- Create: `norca/metrics_report_endpoint.go`, `norca/metrics_report_endpoint_test.go`
- Modify: `norca/server.go:1573` (register `NewMetricsEndpoint`), `norca/autoscaler/config.go` (`ReportedTTLMax time.Duration`, default `5 * time.Minute`, validated `> 0`), `command/agent/config_autoscaler.go` (`reported_ttl_max`)

**Interfaces:**
- Consumes: B1, B2; `s.bus.Connect()` (`norca/bus/server.go:510`).
- Produces:
  ```go
  type Metrics struct { srv *Server; ctx *RPCContext; limiter *reportLimiter; identities *identityLimiter }
  func NewMetricsEndpoint(srv *Server, ctx *RPCContext) *Metrics
  func (m *Metrics) Report(args *structs.MetricsReportRequest, reply *structs.MetricsReportResponse) error
  type reportLimiter struct{ /* last report per target key, swept after a minute */ }
  func (r *reportLimiter) allow(key string, now time.Time) bool
  const (
      reportIdentityRate  = 50  // reports per second per identity, per server (Q6)
      reportIdentityBurst = 100
  )
  type identityLimiter struct{ /* rate.Limiter per key (golang.org/x/time/rate), swept after 10 idle minutes */ }
  func (l *identityLimiter) allow(key string, now time.Time) bool
  // reportIdentityKey: "token:<accessor>" for an ACL token, "job:<namespace>/<job>" for a
  // workload identity (all allocations of a job share one budget), "ip:<remote ip>" otherwise (ACLs off).
  func reportIdentityKey(id *structs.AuthenticatedIdentity) string
  func (s *Server) publishReported(msg *structs.ReportedMetrics) error // one lazily opened conn, nc.Publish + FlushTimeout(5s) (P10)
  ```
  Order: forward to another region only (`args.Region`), never to the leader; ACL `submit-metrics` on the namespace (403); identity limit (429, Q6; before any state read, so a flood costs little); `Validate` (400); `TTL > ReportedTTLMax` (400); target exists: job in the namespace, group in its current version (404; a group that no enabled policy scales is accepted and not stored, P15); rate limit per target (`structs.NewErrRPCCoded(429, ...)`); no bus (503 "reported metrics need the system bus", Q3); publish. Refusals counted: `metrics.IncrCounterWithLabels([]string{"metrics", "report", "refused"}, 1, reason)` with reason `acl|invalid|target|rate|bus`.

- [ ] **Step 1: Write the failing tests**

```go
func TestMetricsReport_ACL(t *testing.T)        // scale-job only -> 403; namespace "read" -> 403; capabilities ["submit-metrics"] -> ok; "write" -> ok
func TestMetricsReport_UnknownTarget(t *testing.T) // job missing -> 404; group "nope" -> 404
func TestMetricsReport_RateLimit(t *testing.T)  // same target twice within 1s -> second is coded 429; another target -> ok
func TestMetricsReport_IdentityRateLimit(t *testing.T) // fake clock; one token, 101 reports to 101 targets within 1s -> the 101st is coded 429; a second token is not limited; 1s later 50 more pass
func TestMetricsReport_WorkloadIdentitySharesJobBudget(t *testing.T) // two allocations of one job (two workload identities) share one budget: 100 + 1 -> the last is 429
func TestReportIdentityKey(t *testing.T) // token -> "token:<accessor>"; claims ns prod job q -> "job:prod/q"; neither -> "ip:10.0.0.1"
func TestMetricsReport_RefusalReasons(t *testing.T) // the refused counter has reason "rate" for both limits (go-metrics InmemSink)
func TestMetricsReport_TTLAboveMax(t *testing.T) // TTL 10m, reported_ttl_max 5m -> 400
func TestMetricsReport_PublishesOnBus(t *testing.T) {
    // subscribe with the server's own conn to "norca.telemetry.<region>.reported.>"
    // report {queue_depth: 1240} for prod/orders/worker
    msg := receive(t, sub)
    must.Eq(t, 1240.0, msg.Values["queue_depth"])
    must.Eq(t, structs.MetricsTarget{Job: "orders", Group: "worker"}, msg.Target)
    must.Eq(t, "prod", msg.Namespace); must.False(t, msg.At.IsZero())
}
func TestMetricsReport_NoBus(t *testing.T)      // bus disabled -> coded 503
func TestAutoscalerConfig_ReportedTTLMax(t *testing.T) // default 5m; "reported_ttl_max = \"2m\"" parses; 0 -> validation error
```

- [ ] **Step 2: Run** `go test ./norca -run 'TestMetricsReport|ReportedTTLMax|ReportIdentityKey' -count=1` (TLS-free; `-race` in the container afterwards). Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run** Step 2, then the container `-race` run of the same pattern. Expected: PASS.
- [ ] **Step 5: Commit** — `norca: Metrics.Report publishes the values an operator reports for a task group, limited per target and per identity`, with `Source-Rule: independent-development` (server.go).

### Task B4: Reported values reach the store and the leader

**Files:**
- Modify: `norca/bus_telemetry.go:322-359` (`handleTelemetry` branches on the subject before parsing: `.reported.<server>` → `handleReported`), `norca/metricsstore/app.go` (`IngestReported`), `norca/metricsstore/store.go` (group index holds reported names; `norca.group.reported.<name>.avg|.max`; `GroupSeries().Reported`; `UsageSince` gets `Reported`), `norca/autoscaler/metrics.go` (`RecordReported` stub that stores into the ring of B5)
- Test: `norca/autoscaler_usage_test.go`, `norca/metricsstore/app_test.go`

**Interfaces:**
- Produces:
  ```go
  const ReportedMetricPrefix = "norca.group.reported."
  func ReportedMetric(name string) string
  func (s *Store) IngestReported(msg *structs.ReportedMetrics, at time.Time, seq uint64) bool // shares streamAt/streamSeq with IngestStream: one stream, one order
  func (a *Autoscaler) RecordReported(msg *structs.ReportedMetrics)
  // UsageWindow gets: Reported map[string]structs.TaskGroupUsageValue
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestStore_ReportedSeries(t *testing.T)          // two reports 1000 and 1240 in one interval -> Avg 1120, Max 1240; 2 series per name; reported names in GroupSeries
func TestStore_ReportedRedeliveryCountsOnce(t *testing.T) // same (at, seq) twice -> one point; a node report and a reported message interleaved keep their order
func TestBusTelemetry_Reported(t *testing.T) {
    // job default/j with a policy on group g (scaled); Metrics.Report {queue_depth: 1240}; wait for flush
    must.Eq(t, 1240.0, history(t, s, "norca.group.reported.queue_depth").Avg)
    must.True(t, s.autoscaler.HasReported(key, "queue_depth")) // test helper
}
func TestBusTelemetry_ReportedUnscaledNotStored(t *testing.T) // P15: group without a policy -> Report succeeds, no reported series, HasReported false, unscaled_values counter 1
```

- [ ] **Step 2: Run** `go test ./norca/metricsstore ./norca -run 'Reported' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit** — `norca: every server stores the reported values, the leader keeps them for the autoscaler`.

### Task B5: Reported values as check metrics, with `ttl`

**Files:**
- Modify: `norca/autoscaler/metrics.go` (`groupUsage.reported map[string]*reportedRing`: a `valueRing` plus `lastAt`, `lastTTL`; 16 names per target; `seed` takes `Reported`), `metric_names.go` (`reported.<name>`, `group.reported.<name>`), `usage_apm.go` (query range clipped to `[max(from, now-ttl), to]`; no `ErrInsufficientData`; `errNoReportedValue` when expired; scope unknown), `check.go` / `evaluator.go` (the policy's evaluation interval reaches the looker for the default ttl), `config.go`
- Test: `norca/autoscaler/metrics_test.go`, `usage_apm_test.go`, `autoscaler_test.go`

**Interfaces:**
- Consumes: B4 `RecordReported`, `Config.ReportedTTLMax`, `Config.MetricsWindow`.
- Produces: `func effectiveTTL(sent, evalInterval, ttlMax, window time.Duration) time.Duration` — `sent` or `3 × evalInterval` when 0, capped at `min(ttlMax, window)` (P2); `var errNoReportedValue = errors.New("no valid reported value")`.

- [ ] **Step 1: Write the failing tests**

```go
func TestEffectiveTTL(t *testing.T) // (0, 10s, 5m, 5m) -> 30s; (2m, 10s, 5m, 5m) -> 2m; (0, 3m, 5m, 5m) -> 5m; (4m, 10s, 5m, 2m) -> 2m
func TestUsageCollector_ReportedTTL(t *testing.T) // report at t0 (ttl 0), policy interval 10s: at t0+20s -> 1240; at t0+31s -> errNoReportedValue
func TestUsageAPM_ReportedNoInsufficientData(t *testing.T) // collector started 1s ago, value reported -> served (P7)
func TestUsageAPM_ScopeOfReported(t *testing.T)   // valueScopeUnknown
func TestUsageCollector_ReportedNameCap(t *testing.T) // 17th name of a target dropped
func TestAutoscaler_ReportedScaleFromZero(t *testing.T) {
    // count 0, min 0, max 50, target-value target 100, reported.queue_depth 1240 -> Job.Scale to 13
    // (target-value takes ceil(factor) from 0; the same arithmetic as the backlog example of spec §5.1)
}
func TestAutoscaler_ReportedExpiryHoldsCount(t *testing.T) {
    // Review Focus 5: count 13, reports stop; after the ttl with on_check_error "fail":
    // no Job.Scale call, status HoldReason == HoldNoData (or Outcome error with the check "no data"), count stays 13
}
```

- [ ] **Step 2: Run** `go test ./norca/autoscaler -run 'EffectiveTTL|Reported' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run** Step 2, D2 set, container `-race` of `./norca/autoscaler`. Expected: PASS.
- [ ] **Step 5: Commit** — `autoscaler: a check reads reported values, valid for their ttl`, with `Source-Rule: independent-development` if `check.go`/`evaluator.go` changed.

### Task B6: `ScalingCheckNoData` and holds by reason

**Files:**
- Modify: `norca/structs/scaling_decision.go` (`TypeScalingCheckNoData = "ScalingCheckNoData"`), `norca/autoscaler/status.go` (`statusBook` keeps per policy the checks that are in "no data"; one event on the transition into it; `autoscaler.evaluate.held` counter labelled `reason`), `norca/autoscaler/evaluator.go:543-553` (the fail path records `CheckEvaluation{Direction: checkNoData}` before returning when the error is a no-data error)
- Test: `norca/autoscaler/status_test.go`, `norca/autoscaler_server_test.go`

**Interfaces:**
- Produces: `func isNoData(err error) bool` — true for `errNoUsage`, `errNoMetrics`, `errNoReportedValue`; false for `ErrInsufficientData` (P7). The event payload is `ScalingDecisionEvent{Namespace, JobID, Group, PolicyID, Check: <check name>, Reason: "<metric>: no valid value", Time}`.

- [ ] **Step 1: Write the failing tests**

```go
func TestStatusBook_CheckNoDataTransition(t *testing.T) // evals: value, no data, no data, value, no data -> exactly 2 ScalingCheckNoData events, for check "backlog"
func TestStatusBook_InsufficientDataIsNotNoData(t *testing.T) // Review Focus 4: warm-up errors publish nothing
func TestEvaluator_NoDataOnFailRecorded(t *testing.T)   // on_check_error "fail", expired value -> eval.Checks has {Name "backlog", Direction "no data"}
func TestAutoscaler_ScalingCheckNoDataEvent(t *testing.T) {
    // server test: subscribe to the Scaling topic through the event broker (filter "*"),
    // a policy on reported.queue_depth, one report, then let it expire
    ev := nextEvent(t, sub, structs.TypeScalingCheckNoData)
    must.Eq(t, "backlog", ev.Check); must.StrContains(t, ev.Reason, "reported.queue_depth")
    mustNoEvent(t, sub, structs.TypeScalingCheckNoData, 3*interval) // not repeated while it stays without data
}
```

- [ ] **Step 2: Run** `go test ./norca/autoscaler ./norca -run 'CheckNoData|InsufficientDataIsNotNoData|NoDataOnFailRecorded' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit** — `autoscaler: a check that loses its data is told once with ScalingCheckNoData`, with `Source-Rule: independent-development` (evaluator.go).

### Task B7: HTTP, API client and controller SDK

**Files:**
- Create: `command/agent/metrics_report_endpoint.go`, `command/agent/metrics_report_endpoint_test.go`, `api/metrics_report.go`, `api/metrics_report_test.go`, `controller/metrics_report.go`, `controller/metrics_report_test.go`
- Modify: `command/agent/http.go:600` (route `/v1/metrics/report`), `controller/backend.go:135` (`Backend` embeds `MetricsAPI`), `controller/fake/fake.go` (records reports), `controller/envtest` test

**Interfaces:**
- Produces:
  ```go
  // agent: PUT|POST /v1/metrics/report; a coded 429 sets "Retry-After: 1"
  func (s *HTTPServer) MetricsReportRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error)
  // api
  type MetricsTarget struct { Job, Group, Object string `json:",omitempty"` }
  type MetricsReport struct { Namespace string; Target MetricsTarget; Values map[string]float64; TTL time.Duration `json:",omitempty"` }
  func (c *Client) Metrics() *Metrics
  func (m *Metrics) Report(r *MetricsReport, q *WriteOptions) (*WriteMeta, error)
  // controller
  type MetricsAPI interface { ReportMetrics(ctx context.Context, r *api.MetricsReport) error }
  type MetricsTarget struct { Namespace, Job, Group string; Object *ObjectRef } // ObjectRef used in Part C
  func (c *Controller) ReportMetrics(ctx context.Context, target MetricsTarget, values map[string]float64, opts ...ReportOption) error
  func WithTTL(ttl time.Duration) ReportOption
  ```
  A 429 from the servers is `ErrThrottled` in the SDK (as for object writes).

- [ ] **Step 1: Write the failing tests**: `TestHTTP_MetricsReport` (the JSON of spec §5.1 → 200; GET → 405; a second report within 1s → 429 with header `Retry-After: 1`); `TestMetrics_Report` (api, against a test agent; container); `TestController_ReportMetrics_Fake` (fake backend records namespace, target, values, ttl); `TestEnvtest_ReportMetrics` (envtest dev agent with ACLs: a token with only `submit-metrics` reports, a token without gets 403; container).
- [ ] **Step 2: Run** `go test ./command/agent -run MetricsReport -count=1`, then in the container `go -C api test -run TestMetrics_Report .` and `go -C controller test ./... -run ReportMetrics`. Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run** Step 2. Expected: PASS.
- [ ] **Step 5: Commit** — `agent, api, controller: report values for scaling over HTTP and from an operator`, with `Source-Rule: independent-development` (http.go).

### Task B8: UI series of reported values

**Files:** modify `ui/app/components/metrics/task-group-history.{js,hbs}` (charts for `Reported` names, `data-test-reported-metric`), `ui/app/utils/check-series.js` (`reported.x` → `norca.group.reported.x`), `norca/structs/metrics_store.go` and `api/metrics_store.go` (`MetricsGroup.Reported []string`), `norca/metrics_store_endpoint.go`, mirage; tests as in A12.

- [ ] **Step 1–4:** failing UI and `TestMetricsStore_SeriesListsReportedNames` tests, implement, run (container for UI). Expected: PASS.
- [ ] **Step 5: Commit** — `ui: the task group page draws the reported values`; then `UiProd` and the bindata commit.

### Task B9: Docs, lab, source record (end of Part B)

**Files:**
- norca-doc: create `content/docs/api/reported-metrics.md` (endpoint, JSON, codes 400/403/404/429/503, `Retry-After`; the limits: one report per target per second, and 50 reports/s with a burst of 100 per identity (token, or the job of a workload identity), **applied per server**); modify `other-specifications/acl-policy.md` (`submit-metrics`, the `write` row), `api/events.md` (`ScalingCheckNoData` in the Scaling row), `configuration/autoscaler.md` (`reported_ttl_max`), `features/autoscaler/_index.md` (section "Values reported by an operator": one way only (D1), ttl, no data, from zero), `features/operator-framework/controllers.md` (`ReportMetrics`), `features/system-bus.md` (the server-only subject), `design/application-autoscaling-plan.md` (status)
- norca-lab: `labctl/appscaling_app.go` (step `appscaling-report`), `labctl/main.go`, `run-tests.ps1`, `README.md`
- norca `CLEAN_ROOM.md` + norca-lab `cleanroom/README.md`; design notes (not committed)

- [ ] **Step 1: Lab step `appscaling-report`** (fails on main: no endpoint):
  - ACL policy `reporter`: `namespace "default" { capabilities = ["submit-metrics"] }`, bound to job `reporter`;
  - job `reporter` (raw_exec): every 10 s reads `/tmp/norca-lab-queue` (a number) and runs `curl --unix-socket $NORCA_SECRETS_DIR/api.sock -H "X-Norca-Token: $NORCA_TOKEN" -X PUT -d '{"Target":{"Job":"worker","Group":"w"},"Values":{"queue_depth":N}}' http://localhost/v1/metrics/report`;
  - job `worker`, `count = 0`, scaling min 0 max 5, check `metric = "reported.queue_depth"`, target-value 100, `on_check_error = "fail"`;
  - checks: queue 240 → `worker/w` leaves 0 and reaches 5 (target-value multiplies a shared backlog, the reason for `backlog` in Part C); history `norca.group.reported.queue_depth` has avg 240; queue 0 → back to 0; reporter stopped → one `ScalingCheckNoData` event for the policy, `scaling policy info` shows the check `no data`, count unchanged for 2 minutes; a token with only `scale-job` gets 403 from `PUT /v1/metrics/report`.
- [ ] **Step 2: Run the lab** (rebuild binary first). Expected: all appscaling steps PASS.
- [ ] **Step 3–5:** docs (hugo 0 broken links), source record, commits by name as in A13. Report: Part B is complete.

---

# Part C — Step 9: `backlog`, reports on objects, regions

Working, testable result: a queue worker scales 0 → N → 0 on an operator's reports with `backlog`; an operator reports values for its custom object and the object's policy scales it; the region pattern is documented and the share helper exists (Q1, Q2).

### Task C1: The `backlog` strategy

**Files:**
- Create: `norca/autoscaler/plugins/strategy/backlog/plugin.go`, `validate.go`, `plugin_test.go`
- Modify: `norca/autoscaler/plugins/plugins.go:21` (`InternalStrategyBacklog = "backlog"`), `config.go:336` (`builtinStrategies`), `plugins.go:66` (constructor), `admission.go:66` (`strategyValidators`), `evaluator.go:696` (driver backlog → `valueScopeUnknown`, P11)
- Test: the plugin test, `norca/autoscaler/evaluator_test.go`, `autoscaler_test.go`

**Interfaces:**
- Produces: `func NewBacklogPlugin(log hclog.Logger) plugins.Strategy`, `func ValidateConfig(cfg map[string]string) error` — keys `target` (required, > 0), `threshold` (default `0.1`, in `[0, 1)`), `max_scale_up`, `max_scale_down` (> 0). `Run(eval, count)`: `new = ceil(value / target)`; up if `new > count`; down if `new < count` and `value / (count × target) < 1 − threshold` (with `count == 0` never down); caps applied; `count` is the desired count the evaluator passes (decision model).

- [ ] **Step 1: Write the failing tests**

```go
func TestBacklog_Run(t *testing.T) // table (value, target, count, config) -> (direction, count):
//   1240, 100, 0            -> up 13          (spec §5.1)
//   1240, 100, 13           -> none
//   1000, 100, 2            -> up 10          (target-value would ask 20, spec §7.2)
//   900,  100, 10           -> none           (0.9 is not < 1 - 0.1)
//   890,  100, 10           -> down 9
//   0,    100, 5            -> down 0
//   1240, 100, 0, max_scale_up 5   -> up 5
//   0,    100, 5, max_scale_down 2 -> down 3
func TestBacklog_ValidateConfig(t *testing.T) // no target, target 0, target -1, threshold 1, threshold -0.1 -> error
func TestLoadCheckRunners_BacklogValueNotRestated(t *testing.T) // app value 1000 on own group, desired 4, observed 2 -> strategy sees 1000
func TestAutoscaler_BacklogZeroToNToZero(t *testing.T) // reported 1240 -> Job.Scale 13; reported 0 -> Job.Scale 0
```

- [ ] **Step 2: Run** `go test ./norca/autoscaler/... -run 'Backlog' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run** Step 2 and the D2 set. Expected: PASS.
- [ ] **Step 5: Commit** — `autoscaler: the backlog strategy divides a shared backlog by what one instance carries`, with `Source-Rule: independent-development` (evaluator.go, plugins.go of IBM origin if changed).

### Task C2: Reports on custom objects

**Files:**
- Modify: `norca/structs/metrics_report.go` (`Validate` accepts `Object`; `func ParseObjectTarget(s string) (kindRef, name string, err error)`), `norca/metrics_report_endpoint.go` (object exists via `CustomObjectByName`; ACL `submit-metrics` **and** `AllowObjectOperation(ns, kindRef, read)`), `norca/metricsstore/app.go` + `gauges.go` (`norca.object.reported.<name>` with labels `ns`, `kind`, `name`; `GaugeLabels` knows the prefix), `norca/metrics_store_endpoint.go:84` (`allowGauge`: object read on the kind), `norca/autoscaler/metrics.go` (object key `targetKey{kind: targetKindObject, namespace, job: kindRef, group: name}`), `metric_names.go` + `usage_apm.go` (Q5: in an object policy `reported.<name>` is the object's value, `group.reported.<name>` the group's), `controller/metrics_report.go` (`ObjectRef`)
- Test: `norca/structs/metrics_report_test.go`, `norca/metrics_report_endpoint_test.go`, `norca/metricsstore/app_test.go`, `norca/autoscaler/target_object_test.go`

- [ ] **Step 1: Write the failing tests**

```go
func TestParseObjectTarget(t *testing.T) // "db.example.com/PostgresCluster/billing" -> ("db.example.com/PostgresCluster", "billing"); "PostgresCluster/billing" -> error
func TestMetricsReport_ObjectACL(t *testing.T) // submit-metrics without object read on the kind -> 403; with -> ok; object missing -> 404
func TestStore_ObjectReportedSeries(t *testing.T) // gauge series norca.object.reported.replication_lag_seconds{ns, kind, name}
func TestMetricsStore_HistoryObjectReportedACL(t *testing.T) // history needs read on the kind
func TestUsageAPM_ObjectPolicyReported(t *testing.T) // object policy: reported.x -> object's value; group.reported.x -> group's
func TestAutoscaler_ObjectReportedScales(t *testing.T) // spec §5.2: min 1 max 7, reported.replication_lag_seconds 15, target-value 5, scale 2 -> CustomObject.Scale to 6
```

- [ ] **Step 2: Run** `go test ./norca/structs ./norca/metricsstore ./norca/autoscaler ./norca -run 'ObjectTarget|ObjectReported|ObjectPolicyReported|ObjectACL' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run**, container `-race` for `./norca/autoscaler ./norca/metricsstore`. Expected: PASS.
- [ ] **Step 5: Commit** — `norca: an operator reports values for its custom object, and the object's policy reads them`.

### Task C3: Regions: the share helper and the per-region pattern (Q1, Q2)

**Files:**
- Modify: `controller/metrics_report.go` (helper), `controller/metrics_report_test.go`
- Docs only for Q1 (Task C4).

**Interfaces:**
- Produces:
  ```go
  // BacklogShare returns region's part of total by weight; an error for an unknown region or no positive weight.
  func BacklogShare(total float64, weights map[string]float64, region string) (float64, error)
  // ReportMetricsShare reports, to the operator's own region only, each value times its region's share.
  func (c *Controller) ReportMetricsShare(ctx context.Context, target MetricsTarget, values map[string]float64,
      weights map[string]float64, region string, opts ...ReportOption) error
  ```

- [ ] **Step 1: Write the failing tests** `TestBacklogShare` (1000, {eu: 3, us: 1}, "eu" → 750; "ap" → error; {eu: 0} → error) and `TestController_ReportMetricsShare_Fake` (fake records 750 for `queue_depth`, the request has no `Region` of another region).
- [ ] **Step 2: Run** `go -C controller test . -run 'BacklogShare|ReportMetricsShare' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit** — `controller: report a region's share of a shared backlog to its own region`.

### Task C4: Docs, lab, source record (end of Part C)

**Files:**
- norca-doc: create `features/autoscaler/reference/plugins/strategy/backlog.md`; modify `features/autoscaler/_index.md` (backlog vs target-value with the 2 → 20 example of §7.2; objects; "Regions": one job per region with its own bounds, the share helper, no takeover of a silent region), `api/reported-metrics.md` (`Object` target and its ACL), `features/operator-framework/controllers.md` (`ObjectRef`, `BacklogShare`), `design/application-autoscaling-plan.md` (status: built; regions section rewritten without multiregion jobs)
- norca-lab: step `appscaling-backlog`; norca `CLEAN_ROOM.md` + lab copy; design notes (not committed): spec §8.4 "Regions", D11 and §14 as built

- [ ] **Step 1: Lab step `appscaling-backlog`** (fails on main: unknown strategy): job `queue-worker`, `count = 0`, min 0 max 20, check `reported.queue_depth` with `strategy "backlog" { target = 100 }`, cooldown `5m`, `cooldown_on_scale_up = "15s"`; the reporter of B9 targets it. Checks: queue 1240 → count exactly 13; queue 0 → 0 after the cooldown; the `ScalingDecision` events show 0 → 13 → 0.
- [ ] **Step 2: Run the lab** (rebuild binary first). Expected: all appscaling steps PASS.
- [ ] **Step 3–5:** docs (hugo 0 broken links), source record, commits by name. Report: steps 7–9 complete; ask for the merge order (norca part branches in order, then norca-lab, then norca-doc).

---

## Spec coverage map

| Spec item | Task |
| --- | --- |
| §4.3 block, allowlist, limits, types, address, aggregation, JSON and Prometheus | A1, A3, A4, A5, A2 |
| §4.1 `group.*`, `app.<name>`, `reported.<name>`, suffix | A8, A9, B5 |
| §6.1 `App` values; §6.2 ring per name; §6.3 store series | A2, A8/B5, A7/B4/C2 |
| §5.1 API, SDK, subject, ttl, `submit-metrics`, one per second, 429 | B1–B5, B7 |
| §10 `ScalingCheckNoData`, series on the pages, agent metrics | B6, A12/B8, A5/B3/B6 |
| §9.1 `reported_ttl_max`; §9.2 `app_metrics`, `app_scrape_timeout` | B3, A5 |
| §7.2 `backlog` | C1 |
| §5.2 reports on objects | C2 |
| §8.4 per-region bounds, SDK shares (D11) | C3, C4 (Q1, Q2) |
| §11 security | A4 (address, no redirects, limits), A6, B2 (subject), B3/C2 (ACL) |
| User decisions 2026-12-11 (P12–P17): scaled groups, extras, scaling series, combined chart, reserve (Q7) | A6, A10, A11, A12, A13 |
| §12 proofs: lab API on in-flight requests; small operator; queue 0 → N → 0 | A13, B9, C4 |
| D2 plugin path | Global Constraints, A8, A9, B5, C1 |
