<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Service addresses resolved at task start, and service references between modules

**Status: built 2026-12-06** (norca `9c753571fd`, Rigger `ca64868569`), with the gate of section 15 (`7b720fa991`).
The text below is the design as it was written before that. Direction decided by the maintainer on 2026-12-06 (sections 2
and 3), including the two questions of the builder check (decisions 6 and 7). Section 13 lists the calls
made in writing this document; nothing is open (section 14).

Paths are relative to the repository root (`norca/client/...`, `rigger/...`); line numbers are of main at
153c551a3.

## 1. In one paragraph

A task can declare a **service lookup**: a service of the native catalog, optionally filtered by datacenter,
and the number of healthy instances it needs. Before the task starts, the client waits until the catalog
has at least that many healthy instances (or fails the start after a timeout) and exposes their addresses
for interpolation, `${service.<label>.addresses}`, in the task's `env`, `args` and driver `config`. The value
is taken **once per start** and does not follow later changes: it is meant for software that needs a few
addresses to bootstrap and then discovers its peers by itself (Redis Sentinel, NATS, Kafka, Cassandra,
etcd). In Rigger, `service_addresses()` and `service_address()` become usable in any of those attributes and
write the lookup block for the module; a module hands a service to another module as a typed **service
reference**, `service_ref()`, which carries its namespace and its default minimum, and the plan checks that
the service really exists and that two releases do not register the same name.

## 2. Why

Workloads find services today through task templates (`nomadService`), the Task API, the built-in DNS (off
by default, not reachable from `bridge` tasks) and sidecar upstreams. For the common case of "give the
application the addresses of the three sentinels in its connection settings" each has a cost:

- a template needs a `template` block with `env = true` for one environment variable, renders an **empty**
  list when the service has no instance yet (the first answer of the blocking query counts as data,
  consul-template `template/nomad_funcs.go:73-79`) and restarts the task on every change by default, which a
  client with its own discovery does not need;
- the DNS gives addresses without ports unless the client reads SRV records, and needs static ports and
  per-instance names to give a list;
- Rigger's `service_address()` / `service_addresses()` are refused outside the data of a task template
  (`rigger/runref/runref.go:271-278`, `ErrTemplateOnly`).

Between modules of a stack, a service is passed as its name in a string (`postgres` output `service`,
`forgejo` variable `storage_service`): the namespace is lost, nothing checks that the name exists, and the
minimum a consumer should wait for is not passed at all.

The maintainer's example (2026-12-06): Redis with 3 instances and a Sentinel sidecar in each allocation; an
application of the same stack needs the addresses and ports of the 3 sentinels in its connection. The
sentinels may move later; the client library of the application finds the current sentinels and master by
itself.

## 3. Decisions of the maintainer (2026-12-06)

1. **Resolved at task start, frozen afterwards** (variant A of the conversation). Following changes while
   the task runs stays the job of templates, the DNS and sidecar upstreams.
2. **A configurable minimum of healthy instances** to wait for.
3. Rigger's functions work in **any job attribute** (env, args, config), not only in templates.
4. **Stack wiring with a typed reference in a module output** (`service_ref()`, option 1 of three: the
   others were a separate `service` export block with a `service` variable type, and plain strings with a
   plan check). The consumer passes it to `service_addresses()` and may override its minimum.
5. **Datacenters:**
   - Two independent installations (for example one Redis in `dc-1` and an unrelated one in `dc-2`) are
     **separated by name**. The catalog of a region is shared by its datacenters, so the same name would mix
     the two clusters' instances; with the same master name, a client could reach the other cluster's
     master. The plan refuses two releases that register the same service name in one namespace (scope in
     decision 7).
   - One logical service across datacenters keeps **one name**; a lookup can filter by `datacenters`, and
     without a filter it takes the healthy instances of the whole region in the order of the service's
     topology preference (`discovery { prefer = "datacenter" }`).
   - The plan warns when the consumer job's datacenters and the producer job's datacenters do not overlap.
6. **A lookup of the task's own job is supported** (peer bootstrap: etcd, a NATS cluster). `min` counts the
   instances left after `exclude_self`. Validation refuses a lookup that can never be met: one of a service
   of the task's own group that is a task service or has checks, because such a service becomes healthy only
   after the task starts, and every instance would wait for the others until the timeout, forever under the
   restart policy. The supported pattern is a group service without checks (as `nats-demo` uses for its
   cluster routes) and is documented.
7. **The name collision check covers only names exposed with `service_ref()`, and only native (`provider =
   "nomad"`) services.** A deliberately shared name (several `mtls-gateway` releases of a region, one
   logical service installed per datacenter as separate releases) is not touched unless it is exposed with
   a reference, and then `service_ref(..., { shared = true })` turns the check off for it.

## 4. Goals, non-goals, anti-goals

**Goals**

- A task can wait for N healthy instances of a service and get their addresses in `env`, `args` and driver
  `config`, written by hand in a job file or generated by Rigger.
- A module can hand a service to another module so that the namespace and the default minimum travel with
  it, and a wrong or colliding name is a plan error, not a runtime surprise.
- The same health rule as everywhere else: an instance counts when it is `Discoverable()` (ready and not
  critical, or `include_not_ready`), `norca/structs/service_registration_health.go:66-81`.

**Non-goals**

- Updating a running task when the instances change (templates, DNS and sidecar upstreams do that).
- Getting the built-in DNS into `bridge` tasks, or a DNS forwarding of the `.norca` zone by the deployer: a
  separate item, noted in section 12.
- Converting the registry modules' hand-written `nomadService` templates. New outputs with `service_ref()`
  on the modules that expose a service are in scope (section 10); rewriting their internals is not.
- Cross-region lookups beyond what the catalog's regional failover already does.

**Anti-goals (a failure even if it works)**

- A lookup that silently starts the task with fewer addresses than asked for, or with none.
- Mixing the instances of two independent installations because they share a name.
- A placeholder or lookup syntax that only Rigger can write: a hand-written job must be able to use it.
- A task that blocks forever without a task event saying what it waits for.

## 5. The Norca side: the `service_lookup` block

### 5.1 Job specification

A new block in a `task` (the label names the lookup inside the task):

```hcl
task "app" {
  driver = "docker"

  service_lookup "sentinels" {
    service     = "cache-sentinel"   # required
    namespace   = "shop"             # default: the job's namespace
    datacenters = ["dc-1"]           # default: every datacenter of the region
    tag         = ""                 # default: no tag filter
    min         = 3                  # default 1; at least 1
    timeout     = "5m"               # default 5m; how long the start waits for min
    exclude_self = false             # leave out the instances of this allocation

    # How the value is written
    scheme      = ""                 # "redis" gives redis://host:port
    port        = true               # false: hosts only
    separator   = ","                # between the addresses
  }

  env {
    REDIS_SENTINELS = "${service.sentinels.addresses}"   # host:port,host:port,host:port
    REDIS_FIRST     = "${service.sentinels.address}"     # the first one
  }

  config {
    args = ["--sentinels", "${service.sentinels.addresses}"]
  }
}
```

The values the lookup gives:

| Reference | Value |
| --- | --- |
| `${service.<label>.addresses}` | every selected instance, formatted (scheme, port, separator), in topology order |
| `${service.<label>.address}` | the first of them |
| `${service.<label>.count}` | how many were selected |

An IPv6 address is written in brackets when a port follows (`[fd00::1]:6379`).

Why a block and not a function of the job file: the client interpolates `${...}` with the regular expression
`\${[a-zA-Z0-9_\-\.]+}` (`norca/helper/args/args.go:15-26`), so a reference cannot carry a list of
datacenters or a duration; the options need a place of their own, and a block is also what the server can
validate. The jobspec function of section 5.6 writes the block for the author.

### 5.2 Validation at registration

`Task.Validate` (`norca/norca/structs/structs.go:7951` ff) checks:

- labels are unique in the task and match the service-name rules;
- `service` is a valid service name; `min >= 1`; `timeout > 0`; `separator` not empty;
- `datacenters` entries are datacenter names or patterns, as in `job.datacenters`;
- every `${service.<label>....}` in the task's `env`, `config` and `args` names a lookup of **that task**
  and one of the three attributes; anything else is a validation error (today an unknown `${...}` passes
  registration and fails the task later with `TaskFailedValidation`, `norca/client/allocrunner/taskrunner/task_runner.go:933-937`).

A reference in a group's or job's attributes, a service block, a check or a template is an error: the
lookup is per task and resolved just before the driver starts.

**A lookup that can never be met** (decision 6) is an error in `Job.Validate`, which sees the whole job: a
lookup of the task's own namespace whose `service` is registered by the **same group** either as a task
service, or as a group service with at least one check. The message names the service and points to a group
service without checks. A lookup of a service of another group of the same job is allowed (that group may
start first); so is one of another job.

### 5.3 The client: a `service_lookup` prestart hook

A new task runner hook, registered after `secret` and **before `template`** in
`norca/client/allocrunner/taskrunner/task_runner_hooks.go:66-241`, only for tasks with at least one lookup.
Before `template` so that a template reading `{{ env "REDIS_SENTINELS" }}` sees the resolved value, not the
literal `${service...}` text (a builder-check finding; the alternative, a silent literal, is the anti-goal of
section 4).

- **Query.** For each lookup it reads the service with a blocking query, filters with the rules of
  `norca/client/discovery/resolver.go` (`Eligible()`: discoverable, tag, datacenter), applies `exclude_self`,
  and orders with `SelectByTopology` and the service's effective `discovery` settings, as the DNS does
  (`Resolve()`, `resolver.go:59-94`), including the regional failover when the local region has none.
  The resolver's cache today exists only when the DNS is on (`norca/client/discovery_servers.go:33-52`) and
  reads with the DNS token or the node secret; the hook needs it always and **reads with the task's
  workload identity**, so that a lookup in another namespace has the same ACL rule as the Task API
  (`servicesReadable`, `norca/norca/service_registration_endpoint.go:414-419`).
- **Wait.** Until at least `min` instances are selected (after `exclude_self`). While waiting it emits task events of a new type
  `Service`, at most every 30 seconds (as `secret_hook.go:79` does): `waiting for cache-sentinel: 1 of 3
  healthy (dc-1)`. After `timeout` it returns an error; the task runner turns it into `TaskHookFailed`, a
  recoverable error, and the restart policy decides what follows.
- **Value.** All selected instances, not only `min` of them, in topology order. The formatted values go
  into a map of their own in the environment builder, beside the node attributes, so that they are seen by
  `ReplaceEnv` and by the driver config (`AllValues`, `norca/client/taskenv/env.go:253-308`) but are **not**
  exported into the process environment as `service.<label>....` variables.
- **Once per start.** The hook runs on every start of the task (a restart resolves again) and is not marked
  done. When a client restores a task that is **already running**, it keeps the saved values and does not
  block, as `secret_hook` does for a running task (`secret_hook.go:295-298`): the values go into the hook
  state.

**Interpolation order to verify:** `buildEnv` interpolates `task.Env` (`env.go:601`) before it adds the
hook environments (`env.go:605-618`). The lookup values must be in the map that `task.Env` is interpolated
with, not added after it; the builder's map of node attributes is the model.

### 5.4 API, events, UI

- `api.Task` and `structs.Task` get `ServiceLookups []*ServiceLookup`; HCL2 parsing in `jobspec2`, JSON in the
  API; `norca job inspect` and `plan` show them; the diff covers them (a change of a lookup is a change of
  the task, which replaces its allocations as any task change does).
- The task events of type `Service` reach the event stream as every task event does.
- The UI shows the lookups on the task page; the item goes into `design/ui-design-review.md` when built.

### 5.5 What is not changed

Templates (`nomadService`), the Task API, the DNS and the HTTP endpoint keep their behaviour.

### 5.6 A function in the job file

`jobspec2/functions.go` gets `service_addresses(name, { ...options... })` and `service_address(name, {
...options... })` with the options of the block. They return a placeholder (private-use delimiters, as
Rigger's `runref` uses); after decoding, `jobspec2` walks each task, turns each placeholder found in the
task's `env`, `args` and `config` into a generated `service_lookup` block (label derived from the options,
for example `svc-<hash>`) and the reference `${service.<label>.addresses}` (or `.address`). A placeholder
anywhere else is a decode error naming the function and the place. Two calls with the same options in one
task share one block.

## 6. The Rigger side: functions in any job attribute

`service_address()` and `service_addresses()` (`rigger/internal/eval/funcs_module.go:262-318`) get the
options `min`, `datacenters`, `namespace`, `tag` and `timeout` beside `scheme`, `port` and `exclude_self`,
and their first parameter takes either a service name (a string) or a service reference (section 7).

- **In a job attribute** (`runref.PlaceJob`): instead of `ErrTemplateOnly`
  (`rigger/runref/runref.go:271-278`), the host's job decoder (`rigger/cli/norcaapi/jobdecoder.go:87-144`)
  resolves the part inside the task it is found in: it writes a `service_lookup` block into that task and
  the reference in place of the placeholder, the same transformation as section 5.6. The decoder's second
  pass today replaces placeholders in the JSON text of the whole job; it has to walk the tasks instead, so
  that it knows the task of each part. A part outside a task's `env`, `args` and `config` stays an error,
  with the message naming the place.
- **`join(sep, service_addresses(...))`** must set the lookup's `separator`. It does not today:
  `service_addresses()` returns a list of one placeholder item (`funcs_module.go:289-318`), so the standard
  `join` returns the placeholder and the separator is lost. Rigger's `join` is wrapped to recognise a
  `service_addresses()` placeholder as its only list item and record the separator in the part (the
  template path does the same through `Sep`, `runref.go:496-526`). `scheme` and `port = false` set the
  block's options. A `service_addresses()` that is one item of a longer list (`concat(["a:1"],
  service_addresses(...))`) is refused in a job attribute: the client gives one string, not list items.
- **In a task template** the functions keep writing `nomadService`; the new options `min`, `datacenters`,
  `timeout` and `tag` are refused there with a message that points to the job attributes, because the
  template function has no datacenter filter and no minimum.
- **Elsewhere** (an output, another kind): an error, as today.

## 7. The Rigger side: service references between modules

### 7.1 `service_ref()`

A producing module returns a reference in an output:

```hcl
output "sentinel" {
  value       = service_ref("${local.job}-sentinel", { min = 2 })
  description = "The sentinels of the cluster."
}
```

`service_ref(name, { min, datacenters, shared })` gives a **plain object**:

```
{ service = "cache-sentinel", namespace = "<rigger.namespace>", region = "<rigger.region>",
  min = 2, datacenters = [], shared = false }
```

`shared = true` says the name is meant to be registered by more than one release (decision 7); it turns off
the collision check of 7.3.2 for this name and changes nothing else.

A plain object because values cross into child evaluation through msgpack, which refuses capsule types
(go-cty `cty/msgpack/marshal.go:193-194`), and because every mark is read as "sensitive" today
(`rigger/internal/eval/evaluate.go:580-585` and others). The object holds no placeholder, so it is recorded
in the revision like any other value (`RecordedValues`, `rigger/internal/eval/record.go:21-33`).

### 7.2 The consumer

The consumer module declares the variable with a new type keyword:

```hcl
variable "redis" {
  type        = service_ref
  description = "The sentinels to connect to."
}
```

`service_ref` as a type is the object type above; `rigger/internal/lang/variable.go:209-214` reads the
keyword before it hands other expressions to `typeexpr`. The module uses it:

```hcl
env = {
  REDIS_SENTINELS = join(",", service_addresses(var.redis))            # the reference's min
  REDIS_SENTINELS = join(",", service_addresses(var.redis, { min = 3 })) # or overridden
}
```

The lookup takes `service`, `namespace` and `datacenters` from the reference; an option given in the call
wins. A reference of another region is refused: lookups stay in the region (with the catalog's failover).

The stack wires them as any output:

```hcl
module "cache"    { source = "norca/redis",          values = { mode = "sentinel", replicas = 3 } }
module "frontend" { source = "./modules/frontend",   values = { redis = module.cache.sentinel } }
```

### 7.3 Checks of the plan

The first three need the services and datacenters of the rendered jobs, which only the host can read (the core
does not look into a job's spec, `rigger/host/job.go:41-43`). The host gets a new port that returns, for a
rendered resource, its services (name, provider, namespace) and datacenters, from `api.Job`
(`norcaapi.decodeSpec`, `rigger/cli/norcaapi/resources.go:267-270`).

1. **The referenced service exists.** A `service_ref()` in an output of a module must name a `provider =
   "nomad"` service of one of that module's jobs, in the reference's namespace; otherwise an error at the
   output.
2. **No two releases with the same exposed service name in one namespace** (decision 7). The names checked
   are those of `service_ref()` outputs without `shared = true`, native services only. Each is compared
   with the native services of the other releases' rendered jobs in the stack, and with the native catalog
   of the namespace (each registration carries its job ID) and the release that owns that job. A
   registration of another release is an error; one of a job outside any release is a warning (it may be
   meant). The precedent for a check against the cluster is `checkRequires` (`rigger/requires.go:151-190`).
4. **A lookup that can never be met** (decision 6) is refused by the server's validation (5.2), which the
   plan's server dry run reports; Rigger adds no check of its own.
3. **Datacenters.** A warning when the consumer job's datacenters do not overlap the datacenters of the
   producer's job (or the reference's `datacenters` filter).

Warnings use `hcl.DiagWarning` as `keptDisabled` does (`rigger/stack.go:586-629`).

## 8. The example of section 2, end to end

Producer (sketch of the Redis module in sentinel mode):

```hcl
group "redis" {
  count = var.replicas
  constraint { operator = "distinct_hosts", value = "true" }
  network {
    port "redis" {}
    port "sentinel" {}
  }
  service { name = "${local.job}-redis",    port = "redis",    tags = ["i${NOMAD_ALLOC_INDEX}"] }
  service { name = "${local.job}-sentinel", port = "sentinel" }
  task "redis"    { ... }
  task "sentinel" { lifecycle { hook = "poststart", sidecar = true } ... }
}

output "sentinel" { value = service_ref("${local.job}-sentinel", { min = 2 }) }
```

Consumer:

```hcl
task "frontend" {
  env = {
    REDIS_SENTINELS = join(",", service_addresses(var.redis, { min = 3 }))
    REDIS_MASTER    = var.redis_master_name
  }
}
```

What the job of the consumer holds after Rigger (and what a hand-written job holds):

```hcl
task "frontend" {
  service_lookup "svc-3f2a91" {
    service   = "cache-sentinel"
    namespace = "shop"
    min       = 3
  }
  env {
    REDIS_SENTINELS = "${service.svc-3f2a91.addresses}"
  }
}
```

On the node, once 3 sentinels are healthy: `REDIS_SENTINELS=10.0.1.5:24811,10.0.1.6:21907,10.0.1.7:30122`.

How the Redis module bootstraps its own master and sentinels is that module's business and not part of this
design.

## 9. Failure cases

| Case | Result |
| --- | --- |
| Fewer than `min` healthy instances within `timeout` | `TaskHookFailed` with `cache-sentinel: 1 of 3 healthy within 5m`; the restart policy retries |
| The service never existed (typo in a hand-written job) | the same, after the timeout; Rigger catches it at plan (7.3.1) |
| The workload identity may not read the namespace | the lookup fails at once with the ACL error, no wait |
| An instance becomes unhealthy after the start | nothing happens to the task (frozen value) |
| The client restarts while the task runs | the task keeps running with its saved values |
| The task restarts | the lookup runs again and may give other addresses |
| The servers are unreachable during the wait | it keeps retrying until `timeout` |

## 10. Scope of the change

- **norca:** `structs` and `api` types, validation, `jobspec2` block and functions, the client hook and the
  environment builder, discovery resolver usable without the DNS and with a workload token, task events,
  tests (unit, client hook, an e2e of a job waiting for a service).
- **rigger:** `runref` options, the functions, the job decoder's per-task walk, `service_ref()` and the type
  keyword, the host port for services and datacenters, the plan checks of 7.3, the design text of 4.2 and
  6.4/6.5 (`rigger/design/rigger-design.md:153-232`, `:799-897`).
- **norca-registry:** a `service_ref()` output on the modules that expose a service (postgres, nats, redis,
  rustfs, seaweedfs, traefik, openobserve: the builder lists them), new versions signed and listed.
- **norca-doc:** the `service_lookup` block (job specification), a section in the service discovery pages
  including the peer-bootstrap pattern (a group service without checks), the Rigger functions and
  `service_ref` (with `shared`).
- **norca-lab:** a case: three instances of a service and a consumer with `min = 3` that starts only when
  the third is healthy, and fails after the timeout when one is stopped; plus a peer lookup of the own job
  (group service without checks, `exclude_self`, `min = 2` of 3).

## 11. What is left to the builder

- The exact field and type names in `structs`/`api`, and where the hook sits precisely between `template`
  and `service`.
- How the label of a generated block is derived (stable across renders, so that an unchanged job gives no
  diff).
- The shape of the host port of 7.3 and how the plan reads the catalog for the collision check.
- Whether the resolver cache is shared with the DNS when both are on.

## 12. Related, not in this design

- The deployer could enable the client DNS and forward the `.norca` zone on the hosts, as it does for the
  Consul domain (`consul.dns_forwarding`), and `bridge` tasks could get the DNS as their nameserver. Both
  were found during this design and are separate items.

## 13. Calls made in writing this document (to be checked by the maintainer)

1. A **block** in the job file, with the reference `${service.<label>.addresses}`, plus the job file
   functions of 5.6 that write it. The conversation spoke of a function; the client's interpolation cannot
   carry the options, so the function writes a block.
2. `min` defaults to 1, `timeout` to 5 minutes; after the timeout the start fails and the restart policy
   decides.
3. The value holds **all** selected instances, not only `min`.
4. The lookup reads with the task's workload identity (the Task API's ACL rule), not the node secret.
5. Values are for interpolation only, not exported into the process environment.
6. A colliding registration of a job outside any release is a warning, of another release an error.
7. In a task template, the new options are refused instead of being ignored.
8. The hook runs before `template` (5.3), so templates see resolved values.
9. A lookup of another group of the same job is allowed; only the own group's task services and checked
   group services are refused (5.2).
10. Rigger's `join` is wrapped to carry the separator of `service_addresses()` (section 6).

## 14. Open questions

None. The builder check (2026-12-06) raised three questions: a lookup of the task's own job (decision 6),
the scope of the collision check (decision 7), both decided by the maintainer, and whether templates see the
values (call 8). It also found that `join` does not carry the separator today (call 10).

## 15. Addendum (2026-12-06, built the same day): a lookup as the gate of a task template

**Why.** Two cases found after the build, in the maintainer's review of how the modes are used:

- A consumer must not start before its producer is up, but must follow it afterwards: nginx refuses an
  empty `upstream {}`, yet has to pick up every scaling of the API by a reload. Section 6 gives either the
  wait (a job attribute, frozen) or the following (a task template, no wait), not both. Today a module gets
  both only by a side effect: an unused `env` entry with `service_address(var.api)` adds the lookup.
- A `service_ref` that carries `min > 1` or `datacenters` cannot be used in a task template at all. The
  registry's nats reference carries a majority as `min`, so `service_addresses(var.nats)` in a template
  fails with "min, datacenters, tag and timeout are for a job attribute", though the author wrote none of
  them (checked with `rigger module render`, 2026-12-06).

**Approaches.**

- **A. Gate (proposed).** In a task template the lookup options are no longer an error. The job decoder
  adds a `service_lookup` block to the task (`api.Task.AddServiceLookup`, so equal options share one
  block) and no reference to it; the template keeps its dynamic `nomadService`. The task waits for the
  instances before its first render, and follows them afterwards.
- B. A frozen template: the template reads the addresses from an `env` entry the lookup fills. Rejected:
  it loses the following, which is the point of the nginx case.
- C. Keep the refusal and document the side-effect workaround. Rejected: a `service_ref` with `min > 1`
  stays unusable in templates.

**When a template gets a gate** (rule proposed, for the maintainer):

- **A `service_ref`: always**, with its `min` (default 1), `datacenters` and the call's `timeout`, unless
  the call gives `wait = false`. A reference comes from another module, so the producer is elsewhere and
  waiting for it at the first install is what a consumer wants. `wait = false` is for a consumer that
  works with an empty list and must not depend on its producer, such as a monitoring system scraping the
  service it monitors.
- **A service name (a string): only when the call gives `wait = true`, `min` or `timeout`** (decided 2026-12-06 after the final review; `datacenters` and `tag` alone only filter the template's list). A plain
  name is often the module's own cluster service, as the nats module's routes (`exclude_self`); a default
  gate there would stop every member until another member runs, so none would start. A lookup of the own
  group's checked service is refused by validation anyway (decision 6).

**What the gate and the template read.**

- The gate gets `min`, `datacenters`, `tag`, `timeout`, `exclude_self` and the namespace rule of today (one
  other than the job's stays refused in a template, as `nomadService` reads the job's namespace).
- The template's `range nomadService` also filters by `datacenters` (patterns with `*` only, the
  `go-glob` semantics of the lookup, written as a `regexMatch` on `.Datacenter`) and by `tag`
  (`.Tags | contains`), so the list and the gate select the same instances. Health is the one difference:
  the gate counts healthy instances, the template lists what `nomadService` gives (every instance unless
  the client sets `default_healthy_only`); the documentation says so.
- The plan checks of 7.3 see the gate through `JobServices.Lookups`, so "Datacenters apart" covers
  template dependencies too.

**Scope.** Rigger only: `runref` (the template path returns the gate instead of `ErrJobOnly`, and the
filters), the job decoder (`placeTemplates` adds the block), `eval` (the `wait` option), tests, the design
of Rigger, and the documentation (the three modes for a module author: a job attribute, a template, a
template with a gate; `join` against `%{ for }` in a template). No Norca change; no registry module changes
its output.
