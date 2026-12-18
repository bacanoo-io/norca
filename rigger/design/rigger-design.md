# Rigger: the Package Manager of Norca (design draft)

**Since 2026-11-21:** Rig is called Rigger, and it lives in `rigger/` of the
norca repository (step 4.0 of `design/rig-integration.md` of norca, which
plans phase 7). The repository `norca-rig` this draft names is where it was
written; the rule below that norca, norca-deployer and norca-registry are
not changed until Rigger is ready is lifted (decision 8 there).

Status: draft for discussion, 2026-11-15; phase 0 done 2026-11-18 (section 15:
the library's ports and constructor, the CLI host, the spikes of the job
decoder and of the release API, redis and nats converted on paper); phase 1
under way: modules load, validate and evaluate (`rigger module validate`,
`rigger module render`). `examples/` shows a module, a registry with three larger
modules and a stack in this language; every module of it renders, and a
Norca server accepts the rendered jobs (`/v1/validate/job`). It starts from the
maintainer's first sketch (`rig.md`, not in this repository) and from an inventory of
what exists today: the pack manager in norca (about 32k lines, plus about
13k on the server for registries and releases), the 14 packs of norca-registry,
and the pack handling of norca-deployer.

Rules of this work, set by the maintainer:

- norca, norca-deployer and norca-registry are **not changed** until Rigger is
  ready. Rigger is built in its own repositories and works against the Norca API
  as it is today.
- **Rigger is a new development, written from the start.** No code is lifted
  from the pack manager. Its sound ideas (logic, the signing scheme, some
  structures) are built again, which leaves us free to shape them; its faulty
  foundations are thought again.
- **Nothing is taken over from code that is not open source** (2026-11-18):
  no implementation is copied or closely rewritten from code under the
  Business Source License (Terraform, and Nomad, Vault and Consul in their
  later versions) or any other license that is not open source. Names and
  behaviour may be like those of other tools; the implementation is Rigger's,
  or an open-source dependency's. `make check-licenses` checks the
  dependencies and the files of the repository.
- **The library has an interface that Norca can take in** (section 12):
  the server embeds Rigger later through it, without Rigger knowing the server.
- Go templates go. The result is a complete package manager, not a renderer.
- Rigger respects the working principles of norca-deployer.
- Everything can be extended.
- The design stays in this repository.

## 1. Goals and non-goals

Goals:

1. **Typed HCL2 instead of text templates.** A package is HCL that is parsed
   once, checked against schemas and evaluated with typed values. An error
   names a file, a line and a block.
2. **A complete package manager**: packages with versions, dependencies,
   registries, a lock file, signatures and trust, install, upgrade, rollback,
   uninstall, drift, an air-gapped path.
3. **One library, two ways to run it.** The engine is a Go library with a
   public interface (section 12). It runs as an external application (the
   `rigger` program, with local data of its own) and embedded in the Norca
   server (server-side evaluation, the install form of the UI). Both are
   built; which stay is decided at the end.
4. **Declarative and idempotent**, as the deployer is: a description of the
   wanted state, validation before any change, an `apply` that changes only
   what differs, a `plan` that shows what would change.

Non-goals (for now):

- A general infrastructure tool. Rigger manages what a Norca cluster holds
  (section 5), not machines, clouds or DNS.
- Compatibility with packs. Nothing is released; packs are converted by hand,
  with a helper for the mechanical part (section 14).
- A state file. The cluster is the state (section 9).

## 2. What we keep as ideas, what we think again

### 2.1 Ideas kept, built again

These proved themselves in the pack manager, the registry and the deployer.
Rigger implements them anew; the column says what Rigger does differently.

| Idea kept | Known from | In Rigger |
| --- | --- | --- |
| Variable schema: `type`, `default`, `description`, `validation { pattern, min, max, min_items, unique, ... }`, `ui { tab, group, widget, show_if, ... }`, `secret { path, item }`, cross-variable `rule` blocks | the pack manager | validation of list items by key added (section 6.2), so no check is left outside the schema |
| The install form: a JSON Schema synthesized from the variables | the pack manager and the UI | hints are explicit; no guessing of tabs, widgets and categories from names |
| Releases on the server: revisions, history, rollback, hooks, drift check, ownership, the fixed order of resource kinds | the Norca server | used as they are through the API; Rigger adds release dependencies on its side |
| Resource kinds a package may hold: namespace, quota, ACL policy (bound to a job), variable, object kind, admission policy, external service, object, job | the pack manager, the operator packs of the registry | typed blocks instead of file suffixes |
| Signing: ECDSA P-256 keys in the cosign format, key ID = SHA-256 of the public key, trust policy `require_signature` + `public_keys`, re-verification of cached content | the pack manager | what is signed changes (section 8.1); existing keys stay usable |
| Tree digest: SHA-256 over the sorted `<file hash>  <path>` lines | the pack manager | becomes *the* identity of a package version |
| Lock file with digests | the pack manager | one format for modules and stacks; `stack sync` writes it, every load verifies it (8.3) |
| Air-gapped bundle: one reproducible archive of packages | the pack manager | same idea, new content |
| Registry rules: per-package semver, tags never moved, third-party software referenced and never shipped, license named, examples rendered in CI, LF line ends | norca-registry | per-package versions become addressable (section 7) |
| Server-side registry object with sync, staged swap, push notice | the Norca server | unchanged for now; a Rigger registry kind is added when the server embeds Rigger |
| Value forms: `!generate`, `!nkey-seed`, `!enc:`, `@file` | norca-deployer | Rigger understands them in stack values (section 6.4) |

Because nothing is copied, the formats are free to change where it helps
(file names, the lock format, the bundle layout, the statement that is
signed); only the server's release API and the key format are given.

### 2.2 Thought again

| Faulty foundation today | What goes wrong | In Rigger |
| --- | --- | --- |
| Go `text/template` with `[[ ]]` over HCL text | output is checked only after rendering; `<no value>` stripped by string replace; `indent N` passed as an argument; `toStringList` to print a list; `fmt` can't parse most templates; errors found by parsing error text | no templates: HCL expressions, `dynamic` blocks, typed functions (section 4) |
| Two template languages in one file (`[[ ]]` at install time, `{{ }}` at run time) with hand-written escaping | the nats pack escapes `\` and `"` by `replaceAll` inside a runtime template | install-time values are HCL; runtime templates stay the task's own business and get values through typed functions (`jsonencode`, `quote`) |
| Checks written as template `fail` calls | 9 in consul, more in nats, forgejo, mtls-gateway; found only at render | every check is a `validation`, a `rule` or a `check` block, run before anything is evaluated |
| Variables travel as strings (form JSON → `--var` strings → parsed again) | types lost and guessed back | cty values from the form to the engine |
| Job meta injected by parsing the rendered text again, silently skipped on a parse failure | `pack.*` meta lost without an error | Rigger owns the job value and sets the meta on it |
| A signature covers the OCI manifest | git and dir packages have nothing a signature binds to; a client-rendered release claims a digest the server can't check | the signature covers the tree digest of the package, whatever carried it; the release records that digest |
| The registry is versioned as a whole (`v0.2.0` of everything); the default ref is a moving `latest` | a package version can't be asked for; changing the ref redeploys nothing in the deployer | every module version has its own tag and an index entry; a stack locks digests |
| Dependencies are sub-packs rendered into the same release | forgejo needs rustfs, otel needs openobserve: only in READMEs; no order between releases | `requires { module ... }` and stack-level dependencies with order and wait (section 6.5) |
| Built-in packs as Go string maps (1356 lines) | not testable as packages | ordinary module directories, published in a registry (Rigger has no built-in modules: 7.1) |
| "Unchanged" decided by marker files next to the deployer | no drift check, removing an entry uninstalls nothing, markers hold resolved secrets | the release on the server records what was applied; Rigger compares digests with it (section 9) |
| Secret redaction by name patterns (`password`, `token`) | a secret under another name leaks into history | `sensitive = true` and `secret {}` are part of the type; sensitive values never enter a revision |
| Left-overs: parser v1, `nomad/packs` cache path, `integration {}`, upstream TODOs | dead weight | not carried over |

## 3. Concepts

| Term | Meaning |
| --- | --- |
| **Rigger** | the tool and the library |
| **Module** | a package: one service or building block with variables, resources and outputs; has a version, a digest and an icon |
| **Release** | a module installed in a cluster under a name, with revisions (the server's release object of today) |
| **Stack** | a description of which modules run in a region with which values: the unit of `plan` and `apply` |
| **Registry** | a place that holds versions of **modules and stacks**: a git repository, an OCI registry, a directory, a bundle |
| **Global registry** | the one public registry, on the model of the OpenTofu registry: the modules and stacks of all users under namespaces (section 7.3) |

A module instance in a stack is one release. A stack is not a release of its
own: it is the plan of several releases, as the `packs.deploy` list of the
deployer is today. A stack lives in the repository of its user, or is
published in a registry like a module (section 7.5).

Decided by the maintainer (2026-11-15): the package is a **module**, the tool
is **rigger**. In this document *module* always means a package of Rigger; the Go
code that Norca takes in is called the *library* (section 12), never a
module.

## 4. The language

### 4.1 Principles

- A module is a directory of `.hcl` files, parsed with `hashicorp/hcl/v2`.
  The order of files and blocks has no meaning.
- **A file is named after what it holds** (section 4.5): a listing of the
  directory says what the module installs. Names and extensions that packs
  have today keep their meaning; nothing is renamed for its own sake.
- Every block has a schema. An unknown block or attribute is an error (the
  rule of the deployer plan, and of the ACL rules since 2026-11-15).
- Values are typed (`cty`): string, number, bool, list, map, object, with
  optional attributes and defaults.
- No text is generated and parsed again anywhere.
- `&&` and `||` evaluate both sides in the hcl of Norca (the version Rigger
  must keep, section 12.2): `x == null || x.a == ""` fails on a null `x`.
  A guard is the conditional operator, `x == null ? true : x.a == ""`
  (found while checking the example values, phase 1).

### 4.2 What is evaluated when

A job specification names things that only exist on a node at run time
(`${attr.kernel.name}`, `${node.class}`, `${NORCA_PORT_http}`, `${env "X"}` in
a task template). Rigger evaluates these namespaces at install time:

| Namespace | Content |
| --- | --- |
| `var.<name>` | the variables of the module |
| `local.<name>` | `locals` of the module |
| `module.<name>.<output>` | outputs of a child module, or of another module of the stack |
| `rigger.*` | facts of the install: `rigger.release`, `rigger.namespace`, `rigger.region`, `rigger.module.name`, `rigger.module.version` |
| `each.*`, `count.index` | inside `for_each` / `count` |

Any other reference inside a string of a `job` is a runtime reference and is
passed through untouched, as jobspec2 does today. Nothing is written `$${}`
because of Rigger. A runtime name that is misspelled as an install-time one
(`${vars.x}`, `local` for `locals`: one letter away) is an error with a hint,
and so is `each.*` or `count.*` outside a resource with `for_each` or
`count`.

Outside a `job` block (in `locals`, in a child module that only computes
values) nothing passes through by itself, so runtime values are named with
functions. They return the text the cluster resolves later, and Rigger knows
that the value is not known at install time:

| Function | Gives |
| --- | --- |
| `runtime("node.datacenter")` | a node attribute or other job interpolation |
| `runtime_env("NORCA_ALLOC_DIR")` | an environment variable of the task |
| `secret_ref(path, item, { quote, trim })` | inside a task template: the item of a secret, quoted for where it lands (`"conf"`, `"sql"`, `false`), failing the template when the item is missing |
| `variable_ref(path, item, { quote, trim })` | the same for an item of a Norca Variable (`nomadVar` of today's packs: the nats pack reads its TLS material and its token there; proposed by the conversion of section 14) |
| `service_address(service, { scheme, port, wait, min, datacenters, namespace, tag, timeout })`, `service_addresses(service, { scheme, exclude_self, wait, min, datacenters, namespace, tag, timeout })` | addresses from the native catalog, in a task template or in a job attribute (the rules follow the table); `service` is a name or a `service_ref`; `port = false` (`service_address` only) gives the host alone, `exclude_self` (`service_addresses` only) leaves the own allocation out; `wait` (default: waits for a `service_ref`; for a service name only when `wait = true`, a `min` or a `timeout` is given, as `datacenters` and `tag` alone only filter a template's list) adds the gate of a task template, `wait = false` (a task template only) leaves it out; an option in the call wins over the reference |
| `service_ref(name, { min, datacenters, shared })` | a reference to a service: the plain object `{ service, namespace = rigger.namespace, region = rigger.region, min (1), datacenters ([]), shared (false) }`; a module gives it in an output, another takes it in a variable of the type `service_ref` |

Where a runtime value lands decides how it is written, and only the host
knows a job's schema, so these functions (and a runtime reference written
in a job) give a placeholder (package `runref`) that the job decoder of the
host resolves: in an attribute of a job `${NORCA_ALLOC_DIR}`, which the
client interpolates; in the data of a task template `{{ env
"NORCA_ALLOC_DIR" }}` (the template sees the node attributes there too,
`{{ env "node.datacenter" }}`), the `norcaSecret` / `nomadVar` lookup, or the
`nomadService` range. A secret, a Variable item or a service address
outside the data of a task template is an error. Without `quote` the place
decides: none in a task template, the quoting of the configuration in an
encoder (a whole value quoted, a part of a string escaped). Outside a job
(another kind, an output) only `runtime()` and `runtime_env()` resolve, as
`${...}`.

**Service lookups.** `service_address()` and `service_addresses()` land in
one of two places, and the place decides what they may do:

- *In a task template* they keep writing `nomadService`, a dynamic range
  that follows the catalog while the task runs, filtered by `datacenters`
  (a glob with `*` becomes a `regexMatch` on `.Datacenter`) and by `tag`
  (`.Tags | contains`). The template cannot wait itself, so the job decoder
  adds a `service_lookup` block (the gate) to the task: the `min` and the
  `datacenters` of a reference unless the call overrides them (of the call
  for a service name), and the call's `timeout`, `tag` and `exclude_self`. The task does not start before
  the gate is met; the template then renders and follows the catalog. The
  rule: a call with a `service_ref` adds the gate unless it gives
  `wait = false`; a call with a plain service name adds it only when the
  call gives `wait = true`, `min` or `timeout`; its `datacenters` and `tag`
  alone only filter the template's list (decided by the maintainer
  2026-12-06). So a module's own cluster routes, `service_addresses(name,
  { exclude_self = true })`, have no gate and the peers do not wait for each
  other, and a filter such as `{ tag = "primary" }` lists without waiting.
  `wait = false` together with `min` or `timeout` in one call is an error.
  A gate on a service that the task's own group registers, in a task or in
  a group service with checks, can never be met (the service registers only
  once the task runs), so the job decoder refuses it before Norca does and
  names `wait = false` as the way to read the service without waiting.
  Equal options share one block with a job-attribute lookup in the same
  task. The gate and the template differ in two ways: the gate counts
  healthy instances, the template lists what `nomadService` gives (every
  instance unless the client sets `default_healthy_only`); and when the
  local region has no eligible instance, the gate can be met by a region of
  the service's `discovery` `failover` list, while `nomadService` lists the
  local region only. A namespace other than the job's is refused (a
  `service_ref` carries its namespace; one equal to the job's is fine), and
  so is a reference of another region.
- *In a job attribute* (a task's `env`, `args`, `config`) the job decoder
  writes a `service_lookup` block on that task and, in the attribute, the
  reference `${service.<label>.addresses}` (or `.address`). The client
  resolves it once, when the task starts, and waits for `min` healthy
  instances (5 minutes by default). The result is frozen afterwards: a
  service with discovery of its own handles later changes. Two calls with
  the same options in one task share one block. A reference of another
  region is refused here too: a lookup stays in its region. `wait = false` is
  an error here ("wait = false is for a task template; a job attribute always
  waits"); `wait = true` is accepted.

In a job attribute the addresses are one string, so a list must be joined
first:

- `join(sep, service_addresses(...))` sets the separator of the lookup
  (default `","`). `join("", ...)` is an error, and so is a separator that
  is a runtime value.
- An unjoined list that is one item among other list items, such as
  `concat(["--peers"], service_addresses(x))`, is refused with "join them
  first".
- `args = ["--peers", service_addresses(x)]` gives one argument that holds
  all the addresses. In a template `service_addresses(x)[0]` is the whole
  list, not its first address; in a job attribute it is refused as an unjoined
  list (except as the only item of `args`).
- `env { A = service_addresses(x) }` without `join` fails with the type
  error of `env` (a string is expected); use `join()` or `service_address()`.

`service_ref(name, { min, datacenters, shared })` names a service of the
native catalog in the namespace and region of the module that calls it. A
variable takes it with `type = service_ref` (the keyword alone;
`list(service_ref)` is not supported). The task that looks it up gets its
`min` and `datacenters`, and the consumer's options win. A plain object,
the reference crosses modules and the revision as data.

*Checks at plan.* With a cluster connection (offline they are skipped) a
plan checks the services of the rendered jobs:

1. A `service_ref()` in an output names a native service of one of the
   module's jobs, in the reference's namespace ("No such service").
2. Unless `shared = true`, no other release registers that name natively in
   that namespace: not another release of the plan, nor one in the cluster
   ("Service name taken", an error). A job that no release owns is a
   warning. So is a release the plan removes: renaming a service leaves the
   old release registering the old name until an apply with prune.
3. A job that looks up a service the plan registers runs in a datacenter
   where the service runs; with a `datacenters` filter, the filter names
   one ("Datacenters apart", a warning; patterns are not compared).

A module that gives in an output a reference it was given is not checked
again: checks 1 and 2 are those of the module the reference came from.

These replace the hand-written `{{ with nomadSecret ... }}` and
`{{ range nomadService ... }}` of today's packs with their escaping. A task
template may still be written by hand; the functions are for values that end
up inside generated configuration (see `examples/registry/modules/nats`).

Since 2026-11-24 (bug report of 2026-11-23, L2, L3, E7, E12): a runtime
value that is the whole value of a string of an encoder is quoted for
`service_address()` too, and outside a task template as well; there the
client writes the value in place of `${...}` and can't escape it, so a
value with a backslash or a quote of its own is not what the configuration
reads. A block the host decodes (an object of a kind, the `rules` of an ACL
policy) gets its runtime references resolved as an encoded block does.
`local["a"]` and `module["x"]` with a constant key are the references
`local.a` and `module.x`; a root read as a whole (`keys(local)`,
`local[var.name]`) reads every other value of that root.

Since 2026-12-01 (review of 2026-11-28, R24): that Rigger knows a runtime
value is not known at install time means the language does not read one.
It moves as it is into a string, a list, a map, a parameter of `concat`,
`merge`, `join`, `lookup` (the map and the default), `replace` (the
replacement), `templatefile` (the vars), the conversions and the encoders;
every other parameter of a function refuses one, naming the value and the
function (`coalesce`, `upper`, `length` of a string, `format`, `contains`,
...). `==` and `!=` refuse one when their answer depends on it:
`runtime_env("X") == "a"` is refused, an object that holds one compared
with `null` is false, and the same reference on both sides is equal. A
value from outside the module (a value given for a variable, a file,
`jsondecode`) may not hold the characters of a placeholder. The
assertions of a test (`tests/*.riggertest.hcl`) are not held to this
(review of fix/rigger-review-2026-12-01, A1): they read what the module
rendered, where a placeholder is a known string, and compare it or pass
it to any function; the module they test is.

### 4.3 What replaces what

| Template construct | In Rigger |
| --- | --- |
| `[[ if $v.tls_enabled ]] ... [[ end ]]` around a block | `dynamic "x" { for_each = var.tls_enabled ? [1] : [] ... }`, or `enabled = var.tls_enabled` on a resource |
| `[[ range $v.users ]] ... [[ end ]]` | `dynamic` blocks, `for` expressions |
| `[[ template "nats.port" (dict ...) ]]` helpers | `locals`, child modules that only compute outputs, built-in functions |
| a config file built by text with `indent 10` | a value built from data and encoded: `jsonencode`, `yamlencode`, `tomlencode`, `natsconf` ... (encoders are extensible, section 11) |
| a longer text with conditions | the template syntax of HCL itself (`${}`, `%{ if }`, `%{ for }`) in a heredoc or in a file of the module read with `templatefile("files/x.tftpl", { ... })`: typed, parsed with the module, errors with a position. Allowed by decision (question 2); a template file sees only the values it is given |
| `[[ fail "..." ]]` | `validation`, `rule`, `check` |
| `fileContents` relative to the working directory | `file("files/x")`, relative to the module, inside it only |
| `nomadNamespace`, `nomadRegions` (live API calls from a template) | `rigger.namespace`, `rigger.region`; lookups of the cluster are `data` blocks, which the first version does not have (decided, question 6) |

### 4.4 A module, in short

```hcl
# metadata.hcl
module {
  name        = "nats"
  version     = "1.0.0"
  description = "A NATS cluster per region for the applications."
  url         = "https://nats.io"
  license     = "Apache-2.0"        # of what it installs
  category    = "messaging"         # one of a fixed list (module.Categories)
  keywords    = ["nats", "jetstream"]

  requires {
    norca    = ">= 0.3.0"
    features = ["releases"]
  }
}
```

```hcl
# variables.hcl
variable "count" {
  type        = number
  default     = 3
  description = "Servers in the region (odd, at least 3 for JetStream)."

  validation {
    min     = 1
    integer = true
  }

  ui {
    tab    = "general"
    widget = "slider"
  }
}

variable "users" {
  type = list(object({
    name    = string
    account = optional(string, "APP")
  }))
  default = []
  validation { unique_by = "name" }      # was a template `fail`
}

rule "users_need_userpass" {
  condition     = length(var.users) == 0 || var.auth_mode == "userpass"
  error_message = "users needs auth_mode = \"userpass\"."
}
```

```hcl
# locals.hcl
locals {
  job       = coalesce(var.job_name, rigger.release)
  clustered = var.count > 1
}
```

```hcl
# nats.norca.hcl
job "nats" {
  id          = local.job
  name        = local.job
  datacenters = var.datacenters

  group "nats" {
    count = var.count

    network {
      port "client" { static = var.client_port }

      dynamic "port" {
        for_each = local.clustered ? ["cluster"] : []
        labels   = [port.value]
        content { static = var.cluster_port }
      }
    }

    task "nats" {
      driver = var.driver
      config { image = image_ref(var.image, var.image_digest) }

      template {
        destination = "secrets/nats.conf"
        # data, not text: the encoder writes the NATS configuration
        data = natsconf({
          server_name = "${NORCA_ALLOC_NAME}"    # a runtime reference, passed through (4.2)
          jetstream   = var.jetstream_enabled ? { max_file_store = var.jetstream_max_file } : null
        })
      }
    }
  }
}

```

```hcl
# nats.acl.hcl
policy "nats" {
  enabled = var.acl_policy_enabled

  # The rules as a block: Rigger writes it as the text of the rules.
  rules {
    dynamic "namespace" {
      for_each = [rigger.namespace]
      labels   = [namespace.value]

      content {
        capabilities = ["read-job"]
      }
    }
  }

  job_acl {
    job_id = local.job
  }
}
```

```hcl
# outputs.hcl
output "client_service" { value = local.job }
output "client_port"    { value = var.client_port }
```

The `job` block is the job specification of Norca with its own schema; Rigger
does not invent a second one. The core resolves the install-time values and
the host decodes the block with Norca's own job decoder (section 12.2); that
the decoder can take its values from outside is a spike of phase 0
(question 4).

### 4.5 File names

| File | Holds | Today |
| --- | --- | --- |
| `metadata.hcl` | the `module` block (name, version, license, `requires`), form tabs; in a published stack the `stack` block | `metadata.hcl` |
| `variables.hcl` | `variable`, `rule` | `variables.hcl` |
| `locals.hcl` | `locals`, `check` | template helpers |
| `modules.hcl` | calls of child modules | `dependency` blocks |
| `outputs.hcl` | `output` | `outputs.tpl` |
| `<name>.norca.hcl` | one job | `<name>.nomad.tpl` |
| `<name>.scheduler.hcl` | the scheduler configuration of the region, in part (`scheduler_config` block, no label) | new |
| `<name>.autopilot.hcl` | the autopilot configuration of the region, in part (`autopilot_config` block, no label) | new |
| `<name>.namespace.hcl` | one namespace | `.namespace.hcl.tpl` |
| `<name>.quota.hcl` | one quota | `.quota.hcl.tpl` |
| `<name>.pool.hcl` | one node pool (`node_pool` block, as `norca node pool apply` reads it) | new |
| `<name>.acl.hcl` | one ACL policy | `.acl.hcl.tpl` |
| `<name>.role.hcl` | one ACL role (`role` block) | new |
| `<name>.auth.hcl` | one ACL auth method (`auth_method` block) | new |
| `<name>.binding.hcl` | one ACL binding rule (`binding_rule` block) | new |
| `<name>.admin-network.hcl` | one admin network policy (`admin_network_policy` block, as `norca network-policy apply -admin` reads it) | new |
| `<name>.network.hcl` | one network policy (`network_policy` block, as `norca network-policy apply` reads it) | new |
| `<name>.intention.hcl` | one service intention (`intention` block) | new |
| `<name>.var.hcl` | one Norca Variable | `.var.hcl.tpl` |
| `<name>.kv.hcl` | one key of the built-in Consul KV (`kv_entry` block, labelled with the key) | new |
| `<name>.volume.hcl` | one CSI volume (`volume` block, as `norca volume register` reads it) | new |
| `<name>.kind.hcl` | one object kind | `.kind.hcl.tpl` |
| `<name>.admission.hcl` | one admission policy | `.admission.hcl.tpl` |
| `<name>.external.hcl` | one external service | `.external.hcl.tpl` |
| `<name>.object.hcl` | one object | `.object.hcl.tpl` |
| `<name>.audit.hcl` | one audit declaration: what is recorded, how long, who may read (section 12.8) | new |
| `files/*.tftpl` | a text in the template syntax of HCL, for `templatefile()`; a template can't call `templatefile()` itself | |
| `files/*` | plain files, for `file()` | |
| `*.vars.hcl` | values of variables (`examples/`, a stack's `values/`) | var files |
| `tests/*.riggertest.hcl` | tests | |
| `stack.hcl` | a stack: the `rigger` block and its modules | |
| `secrets.hcl` | the `secret` blocks of a stack | |
| `rigger.lock.hcl` | the lock of a stack | |

- **The extension decides the kind**, as it does for packs; the `.tpl` goes
  because the files are HCL now. A job is `<name>.norca.hcl`: the name in
  use is Norca (decided by the maintainer), as in the job files of the
  registry's operators.
- **One resource per resource file.** The label of its block is the name the
  module refers to it by; the file name before the extension is the same.
  The scheduler and the autopilot configuration exist once in a region: their
  blocks have no label, and the file name alone names them in the module. A
  key of the Consul KV is labelled with the key, which holds slashes and dots
  no file name has; the file name names it in the module.
- **The ID of a job is its `id` attribute**, the label when it has none (as
  Norca's decoder does). A module that can be installed twice in a namespace
  sets it from the release (`id = local.job`), or two releases would write
  one job (found by the conversion of section 14).
- **The content of a resource file is not thought again either.** Each kind
  keeps the format Norca reads for it today (`policy "<name>" { rules,
  job_acl }`, `kind "<name>" { ... }`, the job specification), with
  expressions in the values and the few attributes Rigger adds (`enabled`,
  `for_each`, `hook`). What exactly each of today's formats looks like is
  taken from Norca when the kind is implemented, not redefined here.
- **A document of the host is written in HCL, not as a string.** The rules
  of an ACL policy are an HCL document Norca stores as text; a module writes
  them as a `rules` block (the attribute stays possible), and Rigger writes the
  block as it evaluates as the text: in the order of the module, dynamic
  blocks expanded, nulls left out, comments staying in the module. Editors
  highlight it, `rigger fmt` formats it, and a namespace given by a variable is
  a `dynamic "namespace"` block (a label of HCL is a literal). The JSON
  Schema of an object kind is written as `schema = jsonencode({ ... })`.
  (Decided 2026-11-18, phase 5: the heredocs of the converted modules were
  strings to editors and lost the dynamic blocks of HCL.)
- A block in a file of the wrong name is an error (a `job` in `locals.hcl`,
  a `variable` in `outputs.hcl`); an unknown file in a module is an error
  outside `files/`, `examples/`, `tests/` and the documentation files.
  Any file under `examples/` and `tests/`, in directories of their own too
  (a readme, fixtures), is the module's own and in its digest; only
  `examples/*.vars.hcl` are value files and `tests/*.riggertest.hcl` tests
  (so built since 2026-12-01; before, other files there were refused).

## 5. Resources of a module

One file per resource (section 4.5), of the kinds the releases know, applied
in the server's fixed order: scheduler configuration, autopilot
configuration, quota, node pool, namespace, ACL policy, ACL role, ACL auth
method, ACL binding rule, admin network policy, network policy, service
intention, Variable, Consul KV entry, CSI volume, object kind, admission
policy, external service, object, job (a quota before the namespaces since
2026-11-24, as the servers apply them: a namespace is written with the quota
it names; the ACL roles, auth methods and binding rules, the node pools, the
network policies and the service intentions since 2026-12-03, before the
jobs they restrict; the operator configurations and the CSI volumes since
2026-12-03, the configurations first, the volumes before the jobs that claim
them; the keys of the Consul KV since 2026-12-03, right after the Variables,
so that a job finds the keys it reads). Deletion is the reverse order.

A key of the built-in Consul KV of Norca (built 2026-12-03, step T5): the
keys the Consul-compatible API of the clients serves, which the servers keep
in the bucket of the system bus (backend `bus`) or in Variables (backend
`variables`). An external NATS and a real Consul are not managed.

```hcl
# app-config.kv.hcl
kv_entry "app/config/db.json" {
  value = jsonencode({ host = "db.${rigger.release}" })  # or value_base64 = "..." (any bytes)
  # namespace   = "default"    # the key space: the namespace and the Variables
  # path        = "consul/kv"  # path of the kv block of the clients that read the key
  # backend     = "auto"       # auto (bus when the servers run a system bus) | bus | variables
  # flags       = 0            # kept by the variables backend only
  # create_only = false        # created when missing, then left to the application
}
```

- **The label is the key** (`[A-Za-z0-9._/-]`, no leading slash, no `..`
  segment); a copy of `for_each` or `count` writes it in a `key` attribute.
  The key space is the namespace of the release and `consul/kv` unless the
  block names others; it must be the one of the `kv` block of the clients
  that read the key. The release names the key `<path>/<key>` in its
  namespace; the backend is resolved by the servers (auto as the clients
  resolve it) and is not part of that identity. A key the release owns
  keeps the backend it was written to: an apply that would write it to the
  other store is refused.
- **The value** is a text (`value`) or any bytes in base64 (`value_base64`),
  one of the two. It is stored in the key and in the revisions of the
  release (shown only to a reader that may read every key of a revision),
  so **a kv_entry takes no sensitive value**: the evaluation refuses one,
  without the value in the diagnostic.
- **Writes and deletions are check-and-set** against what the release read,
  through the servers' own stores: on `bus` the `ConsulKV` endpoint (the
  value sealed with the keyring), on `variables` the Variable
  `<path>/<encoded key>` (items `value` or `value_base64`, and `flags`, as
  the clients write them). A key that changed since the plan stops the
  operation.
- **Limits** refused before anything is written: a value of at most 512 KiB
  on `bus` and a Variable of at most 64 KiB on `variables`; `flags` refused
  on `bus`; on `variables` a Variables path of at most 128 characters, and a
  key whose Variable is a `variable` resource of a release (or the other way
  round) is refused, so that two kinds never own one object.
- **`create_only`**: created when missing and never written again; its value
  and its absence are no drift. Leaving the release deletes it like any key.
- **Drift**: a keyed hash of the value and the flags; a changed or missing
  key is drift.
- Rights: the Variables rules of the key's path (`consulkv.ACLPath`,
  `<path>/<key>` with the characters the Variables path escapes as `~XX`) in
  its namespace: `write` and `read` to apply, `read` to plan, `destroy` to
  delete, as the Consul-compatible API checks them.
- Events: a write on `bus` publishes `KeySet` / `KeyDeleted` on the
  `ConsulKV` topic of the event stream (key, namespace, path and revision,
  never the value); on `variables` the Variables events.

A CSI volume (built 2026-12-03, step T5) is registered, never created:
`volume "<name>" { ... }` holds what `norca volume register` reads in its
file (`id`, `name`, `namespace`, `type`, `plugin_id`, `external_id`,
`capacity_min`, `capacity_max`, `capability`, `mount_options`,
`topology_request`, `parameters`, `context`, `secrets`), decoded by a parser
of Norca's own (`helper/resourcespec.ParseCSIVolume`; a test of Norca's
command package decodes the same files with the command and compares). The
`type` is `"csi"`; an attribute or a block the command does not read is
refused.

- It is named by its `id` (the label when it has none, which the copies of
  `for_each` or `count` need), in the namespace of the release unless it
  names one. `name` is the name it shows.
- **The release registers storage that exists**: a volume without
  `external_id` is an error of the plan. An update registers the volume
  again, which the servers merge (`CSIVolume.Merge`): what can't change
  (the plugin, the external ID, the parameters, a topology in use, the
  mount options of a volume in use) is refused with their message, and the
  plan compares only the fields a user sets, as the servers merge them.
- **The plugin must run first.** The servers register a volume only with a
  registered plugin; a plan of a volume whose plugin is not registered is an
  error that says so. The job of the plugin is in another release, applied
  before (a release applies its jobs after its volumes).
- **Leaving the release deregisters it, never forced**: a volume that
  allocations claim is refused by the servers, the operation fails with
  their message and the release keeps the volume. The data in the storage is
  never touched.
- **`secrets` are write-only**, as the client secret of an auth method: its
  attributes (a block or an object; `var.NAME` of a sensitive variable or a
  plain value) are always secrets of the release, taken out before the block
  is written as text for the decoder, sent next to the volume
  (`VolumeSecrets` of the request) and never stored in a revision, shown in a
  plan or in an error. An apply without them keeps the secrets the volume
  has; the status records a keyed hash of the volume with them, so a change
  of them is drift. A sensitive value elsewhere in a volume is refused.
- Rights: `csi-write-volume` in its namespace and plugin read to apply,
  `csi-read-volume` to plan, as its endpoints check.

The scheduler and the autopilot configuration (built 2026-12-03, step T5)
exist once in a region and always: `scheduler_config { ... }` in
`<name>.scheduler.hcl` and `autopilot_config { ... }` in
`<name>.autopilot.hcl`, without a label. Their attributes are those of the
operator API in snake case: `scheduler_algorithm`,
`memory_oversubscription_enabled`, `reject_job_registration`,
`pause_eval_broker`, `preemption_config { system_scheduler_enabled,
sysbatch_scheduler_enabled, batch_scheduler_enabled,
service_scheduler_enabled }`; `cleanup_dead_servers`,
`last_contact_threshold` and `server_stabilization_time` (durations as
`"200ms"`), `max_trailing_logs`, `min_quorum`, `target_voters`,
`standby_failover_after`, `standby_cooldown` (the options the autopilot of
Norca does not support are refused when set, as the endpoint refuses them).

- **A release owns the fields its block sets**, no others: an apply reads
  the live configuration, sets those fields and writes it with the
  check-and-set of the operator endpoint; the other fields keep their values
  and are no drift. A null attribute is not set. The revision and the status
  record the fields.
- The servers name each `"region"`: at most one release of a region owns it,
  a second one is the ownership conflict of any resource. A configuration
  nobody owns becomes the release's without `--adopt`, as anything that
  exists.
- **Leaving the release writes nothing**: the plan lists it as a deletion
  with a warning, and the values stay as they are, after an uninstall too.
- Rights: `operator` write to apply, read to plan. A plan checks the values
  as the endpoints do, over the live configuration (the scheduler algorithm,
  the standby rules of autopilot).

The operator configurations and the volumes are stored by the servers of the
region they are written to, as their endpoints do. Their endpoints publish no
events on the event stream; the release publishes its own.

The network kinds (built 2026-12-03, step T5) are stored by the servers of
the region they are written to, as their endpoints do.

- `network_policy "<name>" { ... }` holds what `norca network-policy apply`
  reads at the top of its file (`namespace`, `description`, `selector`,
  `ingress`, `egress`, `default_deny`, `enforcement`), decoded by the same
  parser (`helper/resourcespec`). It is named by the label unless it has a
  `name` (which the copies of `for_each` or `count` need), and is in the
  namespace of the release unless it names one. It needs the
  `write-network-policy` capability of its namespace (`read-network-policy`
  to plan it); its endpoint has a check-and-set, which the release uses where
  it asks for one.
- `admin_network_policy "<name>" { ... }` holds what `norca network-policy
  apply -admin` reads (`priority`, `namespaces`, `selector`, `ingress`,
  `egress` with actions, `enforcement`). It is cluster-scoped and needs
  `operator` write (read to plan it), as its endpoint does.
- `intention "<name>" { source, source_namespace, destination, action,
  description }`: a service intention of the mTLS of Norca, in the namespace
  of its destination (the namespace of the release unless it names one).
  `source_namespace` defaults to that namespace. An intention has no name,
  so **its key is its identity**: the release names it
  `<source namespace>/<source>/<destination>` in its namespace, and the label
  of the block only names it in the module. The action and the description
  change in place; another key is another intention, which the release
  creates before it deletes the old one (every apply deletes after it
  wrote). It needs the `write-intention` capability of its namespace
  (`read-job` to plan it).

A node pool (built 2026-12-03, step T5) is cluster-scoped and named by its
name; the servers of the region write it, as `norca node pool apply` does. Its file is the one of `norca node pool apply`: `node_pool
"<name>" { description, meta { ... }, scheduler_config { ... } }`, decoded the
same way; a `name` attribute names it otherwise than the label (needed by the
copies of `for_each` or `count`). It comes before the namespaces and the jobs,
which run in it, and it is deleted after them.

- Writing and planning it takes the node pool capabilities of the token
  (`write`, `read`; deleting `delete`), not a management token.
- The built-in pools `all` and `default` are the cluster's: a module that
  has one is refused, in a plan too, and a release never deletes them.
- The servers refuse to delete a pool that still has nodes or jobs that are
  not dead in the region, and the operation of the release fails with their
  message: a pool leaves a release only after its nodes and jobs left the
  pool. The release keeps listing it until then.
- `scheduler_config` is passed through; this build of the servers (the
  community edition of Nomad 1.6.5 it comes from) refuses it ("node pool
  scheduler_config is not supported"), and a plan shows that refusal. So does
  the `node_pool_config` of a namespace ("namespace node_pool_config is not
  supported"): a namespace can't name a pool here, only a job can run in one.

The ACL kinds (built 2026-12-03, step T5 of the deployer's tree plan) are
cluster-scoped like the ACL policies, and written to the region the way an
ACL policy is. Their attributes are the fields of Norca's API types
in snake case:

- `role "<name>" { description, policies = ["<policy>", ...] }`: the
  policies by their names. The release updates a role of its name in place,
  so the role keeps its ID and the tokens linked to it.
- `auth_method "<name>" { type, max_token_ttl, default,
  config { ... } }`: `max_token_ttl` is a duration and required; the config
  block has the fields of the configuration of an auth method
  (`oidc_discovery_url`, `oidc_client_id`, `oidc_client_secret`,
  `oidc_scopes`, `bound_audiences`, `bound_issuer`, `allowed_redirect_uris`,
  `discovery_ca_pem`, `signing_algs`, `jwt_validation_pub_keys`, `jwks_url`,
  `jwks_ca_cert`, `expiration_leeway`, `not_before_leeway`,
  `clock_skew_leeway`, `claim_mappings`, `list_claim_mappings`).
  **`oidc_client_secret` is always a secret**, whether its value is sensitive
  in the module or not: it is taken out of the resource and goes with the
  request (`AuthMethodSecrets`), the way a secret item of a Variable does
  (6.3). The servers apply it and never store it in a revision or a status;
  an apply without one keeps the secret the method has, and the status holds
  a keyed hash of the method with its secret, so that a changed secret is
  drift and the status tells nothing about it. A sensitive value anywhere
  else in an auth method is refused, as in the other kinds.
- `binding_rule "<name>" { description, auth_method, selector, bind_type,
  bind_name }`: a binding rule has no name in Norca, so **its content is its
  identity**: the release names it `<auth method>/<bind type>/<bind
  name>/<16 hex digits of the SHA-256 of the selector>`, and the label of the
  block only names it in the module. A change of any of these four is
  another rule: the release creates the new one before it deletes the old
  one (every apply deletes after it wrote), so a login always finds one.
  Only the description changes in place. An existing rule of the same
  content becomes the release's, as an existing policy does.
- The secrets of a release request (`host.ApplyRequest.Secrets`) are by the
  kind and name of their resource (`host.SecretsKey`), so that a Variable and
  an auth method of one name each get their own.
- Norca stores a change of an auth method only when its hash of the method
  changes. That hash left out several fields of the configuration (the JWT
  validation keys, the JWKS URL and CA, the OIDC scopes, the bound issuer,
  the leeways) and walked the claim mappings in a random order, so a change
  of only those was planned as an update and then not stored. Since
  2026-12-03 the hash covers every field, with the maps in key order
  (`ACLAuthMethod.SetHash`).

- The kind comes from the file extension, so the `variable` block of a
  `.var.hcl` file (a Norca Variable) and the `variable` block of
  `variables.hcl` (an input of the module) do not meet.
- Every resource takes `enabled` (bool), `for_each` or `count`. `for_each`
  takes a map or an object (`each.key`, `each.value`) or a collection of
  strings (both are the string); the copies are named `x["key"]` and `x[0]`.
  The meta-arguments are taken off the block before the job decoder sees it.
- An attribute that evaluates to null is left out, as if it were not
  written: `args = cond ? [...] : null` replaces `[[ if ]]` around one line.
- A resource that is not a job is, until its kind is implemented, the value
  of its block as JSON: attributes as they are, blocks by type, labelled
  blocks as an object by label, a block type written more than once (or a
  `dynamic` block) as a list.
- Hooks stay jobs with a `hook { on = "post-install", weight, timeout,
  delete }` block instead of meta keys. `on` is a phase or a list of them
  (`pre-install`, `post-install`, `pre-upgrade`, `post-upgrade`,
  `pre-delete`, `post-delete`, `test`), `timeout` a duration above zero, `delete` one
  of `on-success`, `always`, `never`. Rigger takes the block off the job, checks
  it and hands it to the host, which writes it the way its release API reads
  hooks: for Norca today the meta keys `pack.hook`, `pack.hook_weight`,
  `pack.hook_timeout`, `pack.hook_delete`.
- `check "<name>" { condition, error_message }` inside a module: a condition
  over evaluated values that stops the plan (for what a `rule` over variables
  can't say).
- The `error_message` of a `rule`, a `check` and a test `assert` is an
  expression evaluated with its condition, only when the condition is false,
  so it can name the value that is wrong (`"${p} is not a DNS label"`): a
  rule's reads `var.<name>` only. A message that reads a sensitive value is
  not shown, and one that can't be evaluated is replaced by a text that says
  so; a message that reads nothing is checked when the module is loaded.
- A kind Rigger does not know is refused. New kinds come by registration
  (section 11), so that a kind added to the server (volumes, network policy)
  needs no new language.

## 6. Variables, values, stacks

### 6.1 Sources of values

Order, last wins: defaults of the module, the stack's values, variable files
(`-f`), environment (`RIGGER_VAR_<name>`), `--var`. A value for an undeclared
variable is an error; a variable without a value and default is an error. All
values are checked (`validation`, `rule`) before evaluation, and a stack
checks every module before it changes anything.

Since 2026-11-24 (decided by the maintainer; bug report of 2026-11-23,
C10) the `rigger` program reads `RIGGER_VAR_<name>` from its environment
(the core reads no environment, 12.4): after the value files and before
`-var`, its value read as that of a `-var`. The environment is shared by
every module and stack run in it, so a `RIGGER_VAR_<name>` that names no
variable is **not an error**: it is not used, and a warning says so. For a
published stack that the servers fetch (named by its address) the
variables are not known to the program, and no variable of the environment
is used.

Since 2026-11-24 (bug report of 2026-11-23, C2) the value of `-var
name=value` is read by the type of the variable: for a string, a number or
a bool it is the text as written, which the engine converts (`tag=1.20`
stays `1.20` for a string); for a list or an object it is a constant
expression of HCL (`tags=["a", "b"]`). For a variable without a type, or
one of a published stack the servers fetch, the text is guessed as before,
but a number is taken only when it is written as it is printed (`1.20`,
`007` and `1e3` stay texts). A value larger than 1000 digits is refused
(12.4).

### 6.2 Validation added

`unique_by = "<attribute>"` for lists of objects, `one_of = [...]`,
`item_of = [...]` for the items of a list,
`key_pattern` for the keys of a map, and `attribute "<name>" { ... }` for the
attributes of an object type (also of the objects of a list). With these, every
`fail` of today's packs can be written as a check (to be confirmed while
converting, section 14).

As built in phase 1: the constraints of a `validation` block are `pattern`,
`min_length`, `max_length` (a string), `min`, `max`, `integer` (a number),
`min_items`, `max_items` (a list, a set or a map), `unique`, `unique_by`,
`item_of` (a list or a set), `key_pattern` (a map), `one_of` (any value),
and the blocks `attribute "<name>" { }` and `item { }`, which hold the same
constraints for an attribute or for every item. `item { }` replaces the
`item_pattern`, `item_min_length` and `item_options` of the packs. A
constraint that does not fit the type of its variable is an error when the
module loads. The hints of the form (`ui`) are `tab`, `group`, `order`,
`label`, `widget`, `unit`, `presets`, `option_labels`, `show_if`, `help` and
`placeholder`; the options of a choice are its `one_of` (section 14.1).

### 6.3 Secrets

- A module never takes a secret as a plain variable. `secret { path, item }`
  says where the built-in secret store holds it; the job reads it at run time.
- `sensitive = true` marks a value that may not appear in a plan output, a
  log or a revision. A sensitive variable is not a plain one: a module may
  take a secret that way when the install form asks for it (the password of
  the redis pack). The mark goes with the value, so an item of a Variable
  resource that takes it becomes a secret item of the release
  (`SecretKeys`, `Secrets` of the release API), never stored in a revision.
  The mark goes with what the value decides too (since 2026-12-01, review
  of fix/rigger-review-2026-12-01, A6): the result of a conditional or of
  the `if` of a template whose condition is sensitive, `can()` and `try()`
  of an expression that reads a sensitive value, and the items and keys a
  for expression or a splat takes from a sensitive collection.
  Anywhere else a sensitive value is an error: in a job (the decoder would
  write it into the job, which is stored), in another kind, in a
  meta-argument, and in an output that does not say `sensitive = true`.
  `rigger module render` names the secret items and never writes their values.
- The items of a Variable are strings in Norca. A number or a bool becomes
  its string, a plain item as a secret one, as HCL converts a value for a
  string; a list, a map or an object is an error of the evaluation that
  names the item (added 2026-11-22: the server refused it at apply before).
  An item set to null is left out, as any attribute set to null.
- A stack may *create* secrets once, as the deployer's `secrets.bootstrap`
  does (create-once unless `overwrite`).

### 6.4 A stack

```hcl
# stack.hcl
rigger {
  required_version = ">= 0.1.0"
  region           = "eu"

  registry "norca" {
    source = "github.com/bacanoo-io/norca-registry"
  }

  trust {
    require_signature = true
    public_keys       = [file("keys/norca-registry.pub")]
  }
}

module "rustfs" {
  source    = "norca/rustfs"
  version   = "~> 0.2"
  namespace = "platform"
  values    = { count = 1 }
}

module "forgejo" {
  source    = "norca/forgejo"
  version   = "0.2.0"
  namespace = "platform"

  values = {
    s3_endpoint = module.rustfs.endpoint     # an output of another release
    admin_token = "!generate:forgejo-admin"  # the deployer's value forms
  }

  # optional settings of the release
  atomic      = true
  timeout     = "10m"
  max_history = 10
}

module "worker" {
  source = "./modules/worker"                # a local module
}
```

- The label is the release name (`^[a-z0-9][a-z0-9-]{0,62}$`, the rule of the
  deployer).
- **A stack has modules of its own.** `source = "./modules/<name>"` is a
  module that lives in the directory of the stack. It needs no registry, tag,
  version (its `module` block may leave `version` out) or signature and is not in the lock file: it is part of the stack's
  repository and versioned with it. Registry modules and own modules are
  wired the same way (`examples/stack/platform`).
- A stack may declare `variable`s (filled from `-f` value files per
  environment), `locals`, `output`s, and `secret "<path>" { items }` blocks
  for the secrets it creates once.
- `enabled` on a module may depend on an output of another module.
- `values` is checked against the module's variables at `plan`.
- A service one release looks up in another is wired with a `service_ref`:
  the stack passes `service_ref(module.nats.service, { min = 2 })` (or an
  output of the producing module) to a variable of the type `service_ref`,
  and the consumer's job writes `join(",", service_addresses(var.nats_servers))`
  in a task's `env` (`examples/stack/platform`). The lookup waits at task
  start for the healthy servers. The plan checks (section 4.2) only a
  reference that the producing module gives in an output; a reference built
  in the stack, as here, is not checked, and a typo in it shows at task
  start as a lookup timeout.
- `enabled = false` keeps an entry without installing it; what happens to a
  release whose entry is removed is `prune` (section 9.3). A release that
  was installed and is disabled since **stays installed** (decided by the
  maintainer, 2026-11-24; bug report of 2026-11-23, K4): the plan shows it
  once, as disabled with the revision that stays, an apply does not change
  it and `--prune` does not remove it. The plan warns when the stack has
  another version or content of its module than the one installed (the
  values are not compared: a disabled release is not evaluated). It is
  uninstalled by removing its block and an apply with `--prune`.

**Fleet layers, parts and plain files** (fleet plan, decided 2026-12-15):

- **`part` blocks.** A part is taken with `part "<name>" { source, version,
  values, depends_on, enabled }`; a `stack` block in `stack.hcl` is a
  decode error that names `part`. References keep their form
  (`stack.<part>.<output>`), and the lock file keeps `stack` entries for
  parts. `enabled = false` leaves the whole part out: it is not evaluated,
  `stack.<part>` reads as null, and an installed release of it stays
  installed, as a disabled module's does.
- **Local sources anywhere in the checkout.** A `./` or `../` source of a
  stack (a module or a part) may lie anywhere below the root the CLI loads
  from: the nearest directory with `.git` above the stack, else the stack
  directory. A local part takes its local modules from its own `modules/`,
  and has no parts ("Part of a part"). This is how a region stack takes a
  fleet layer (`part "fleet" { source = "../../fleet" }`).
- **A local part locks its own sources** (2026-12-16). A local part may
  take modules of registries and git. Its own `rigger.lock.hcl`, next to
  its `stack.hcl`, pins them; `rigger stack sync` in the part's directory
  writes it, and a sync of the stack that takes the part does not repeat
  them in its own lock file. A load of the stack resolves them from the
  part's lock file: a missing or stale entry names the part and the
  command to run. They are verified by the trust of the part and by the
  trust of the stack that takes it. The package carries them in
  `.rigger-sources/modules/`, and the servers check them as they check
  the stack's own: digest, signatures, trust, and `release.sources`, where
  they keep their kind (`registry`, `git`) and their signatures. A local
  part without plain files is no source of its own in `release.sources`:
  its `stack.hcl` is a file of the stack, as the stack's own is.
- **Plain files (R-a).** Job and resource files at the top of a stack
  directory, with the extensions of a module, lower-case names, one object
  per file and the file named after the object (scheduler, autopilot and
  KV exempt), form one release named after the stack, and of a part the
  release `<part>`. It is installed first and destroyed last within its
  stack or part, reads no variable, may be named in `depends_on` as
  `module.<name>`, and reads `files/` with `file()` and `templatefile()`.
  There is no `enabled` per file: a part's `enabled` switches its plain
  files off with it.
- **The values of a part (R-b)**, from the weakest: the part's defaults,
  the part's `regions/<region>.vars.hcl`, the `values` of the part block.
  The including stack: its defaults, its own region file, the values of the
  run. The caller wins.

### 6.5 Dependencies

- **Between releases:** a reference `module.<a>.<output>` or
  `depends_on = [module.a]` orders the applies; Rigger waits until the release it
  depends on is ready (its deployments healthy) before it applies the next.
  Cycles are an error at `plan`.
- **Declared by a module:** `requires { module "rustfs" { version = ">= 0.2" } }`
  in `metadata.hcl`; with `source = "<address>"` the label is a name of the
  module's own for the requirement and the address says which module. A stack that installs the module without one that satisfies
  it gets an error naming the missing module (today this is a sentence in a
  README).
- A `requires { module }` entry may carry `when = "<variable path>"`, so a
  module needs another one only with a setting on (dumps need an S3 store).
- **Inside a module:** child modules (`module "x" { source = "../lib/placement" }`)
  are evaluated into the same release. A module with `library = true` has no
  resources and can only be called this way. They replace the helpers copied between
  packs (`<pack>.location` six times, `image@digest` four times).
  As built in phase 1: a local source (`./x`, `../x`) is relative to the
  module that calls it and is read from the same root as the module (the
  repository the CLI finds it in; the fetched content on a server), never
  outside it. The other attributes of the block are values for the child's
  variables; locals and module blocks read each other in the order of their
  references (a cycle is an error). Inside the child `rigger.module.*` is the
  child's; its resources join the release as `<block>.<name>`; a sensitive
  value goes only into a sensitive variable of the child, and a sensitive
  output of the child stays sensitive. Calls nest at most `Limits.Depth`
  deep. Open for phase 4: the digest of a module whose local child lies
  outside its directory must cover the child.
- Outputs are known at evaluation. An output can't read the running cluster
  (an address chosen at run time is found through the service catalog by the
  workload, as today).

## 7. Registries, addresses, versions

### 7.1 Sources

| Source | Example | Use |
| --- | --- | --- |
| global registry | `norca/nats` | the normal way: namespace/name in the global registry (7.3) |
| git | `github.com/acme/rigger-modules//nats` | a private or unlisted repository |
| OCI | `oci://registry.internal/rigger/nats` | internal registries, air-gapped |
| directory | `./modules/worker`, `dir:///opt/rigger/modules` | development, shipped with a product |
| bundle | `bundle://./platform.riggerbundle` | air-gapped transfer |

Registry backends are an interface (section 11).

Since 2026-12-01 (the maintainer's decision) **Rigger has no built-in
modules**: nothing is embedded in the program or the servers, and a module
always comes from one of the sources above. The address `builtin/<name>`
is refused (`source.ErrBuiltin`, before a registry could read it as a
namespace of its own), with an error that names the registry form: the
redis that was built in is `norca/redis` of the global registry. Until then
`builtin/redis` was embedded in both, a second copy of the module of the
global registry whose README and digest differed (review 2026-11-28
D6.12, D6.13).

Since 2026-11-24 (bug report of 2026-11-23, F1, F5): **an address carries
no credentials.** A user or a password in an http(s) address
(`https://user:token@host/repo`, `user@host/path`) or in an `oci://`
address, and a password in an ssh address, is refused
(`source.ErrCredentials`): an address is written into the lock file, the
record of a release, the cache and errors, and go-git would send such
credentials on after a redirect. The credentials of a host are given apart
(8.4). The user of an ssh address (`ssh://user@host/path`,
`user@host:path`) stays. On Windows `file:///C:/repos/x`, `C:\repos\x` and
`C:/repos/x//dir` are git sources.

### 7.2 Versions

- Every module has its own semver in `metadata.hcl`. Since 2026-11-24 (bug
  report of 2026-11-23, L7) a version is one of Semantic Versioning 2.0.0
  and nothing else, in `metadata.hcl`, tags, constraints, the index and the
  lock file: the identifiers of a pre-release and of build metadata are
  letters, digits and dashes, none is empty, a numeric one of a pre-release
  has no zero before it, and numeric identifiers of any size are ordered by
  value. A leading `v` is taken in tags and constraints, not in
  `metadata.hcl` and not in the index (7.3).
- In a git repository with several modules a version is the tag
  `<module>/v<version>` (the Go convention), so one module can be released
  without the others; a repository with one module uses `v<version>`.
- A tag is never moved. Rigger stores the commit and the tree digest in the lock
  file and refuses a tag that points elsewhere.
- Version constraints as in the maintainer's sketch (`~> 1.2`, `>= 1.0, < 2`).
- **Stacks are versioned the same way** (section 7.5): a stack of a registry
  has its own semver and its own tag, `<stack>/v<version>`. Names are unique
  in a registry across modules and stacks.
- **There are no versions of a whole registry** (decided, question 3): the
  registry tags of today (`v0.2.0` of everything) are not carried over. A
  set of module versions tested together is a published stack with its lock
  (section 7.5).

### 7.3 The global registry (the later official repository)

One large public registry on the model of `opentofu/registry`, as the
maintainer set out (2026-11-15): **the modules that users define move into
it, and users add stacks that build on it.** Its repository is
`github.com/bacanoo-io/norca-global-registry` (created, empty; checked out at
`E:\orchestrate\norca-global-registry`). It is the default registry of
Rigger: `source = "acme/nats"` means the module `nats` of the namespace `acme`
in the global registry.

Like the OpenTofu registry it holds **entries, not the sources**: a git
repository of small generated files, served as static files; no server to
run. The code of a module stays in the repository of its author.

```
modules/<first letter>/<namespace>/<name>.json     # versions of one module
stacks/<first letter>/<namespace>/<name>.json      # versions of one stack
namespaces/<namespace>.json                        # the owner and the source repositories
keys/<namespace>/*.pub                             # signing keys of the namespace
```

- **A namespace** belongs to a user or an organization (the owner of the
  source repositories). The official modules of Norca live in the namespace
  `norca`.
- **An entry** lists, per version: the source (repository, tag, commit), the
  tree digest, the signatures (key ID + signature), `requires`, the icon
  digest; for a stack also the modules its lock pins.
- **Getting in:** after the review of a request, a namespace, its keys and
  its source repositories are added; from then on a workflow generates the
  entries from the tags of those repositories. CI checks every entry: the tag exists, the digest
  matches, the signature verifies with a key of the namespace, the module or
  stack validates.
- **Stacks of the global registry build on the global registry.** Every
  registry module a listed stack uses must itself be listed there (any
  namespace), at the version its lock pins; its own modules in `modules/`
  travel with it. A stack that reaches for a module outside the global
  registry is not accepted. So everything a listed stack installs can be
  found, inspected and verified in one place.
- **Append-only, with versions** (the maintainer's rule, 2026-11-15):
  - a module or a stack **enters only after the checks** passed; nothing is
    listed unchecked;
  - a listed version is **never updated and never deleted**: its source,
    digest and signatures stay as they were accepted;
  - the only change is **a new version** of the module or stack, which goes
    through the same checks.
  - **The one exception is removal in four cases** (decided, question 15):
    malicious code or a supply chain compromise, exposed secrets, a
    compromised signing key, a legal requirement. It needs a request with
    evidence and a recorded decision; the version then goes onto the blocked
    list with its reason, so it is not listed again and a lock that names it
    fails with that reason. Never for a CI mistake, a small bug or a change
    of mind.

  So a lock file that names a version of the global registry stays valid for
  good, and what was reviewed is what is installed. A faulty version is
  answered by a newer one, not by changing or removing the old. CI of the
  registry repository refuses a pull request that changes or removes an
  existing version entry.
- **One list of advisories and blocked versions** next to the entries
  (decided, question 15): namespace, name, version, kind (warning or
  blocked), reason. A warning is shown by `rigger stack sync` and `plan` and
  changes nothing else; the entries themselves are not touched.
- **Getting listed** is asked for through an issue form and reviewed; a
  namespace, its keys and its repositories are added by the maintainers of
  the registry, not by direct pull requests (decided, question 15).

**What the OpenTofu registry does** (read 2026-11-15: its README, POLICY.md,
BLACKLIST_README.md and repository), as the reference; the maintainer accepted the right-hand column
(2026-11-15):

| Point | OpenTofu registry | Norca global registry |
| --- | --- | --- |
| What it holds | metadata only: one JSON per module with, per version, the version, the **commit** and when it was found; the source stays in the author's GitHub repository, the registry answers a download with a location | the same, plus the tree digest and the signature per version, so the content is verified even if a tag moves (decided, question 14) |
| How versions arrive | a job reads the tags of the listed repositories every 15 minutes | the same, after the checks of this section |
| Getting listed | an issue form, reviewed and approved or denied by the team; no direct pull requests | the same |
| Changing a version | never: "treats published versions as immutable"; fixes are new versions; not removed for CI mistakes, small bugs or a change of mind | the maintainer's rule above |
| Removing a version | exceptional only: malicious code or a supply chain compromise, exposed secrets, a compromised signing key, a legal requirement; a request with evidence, decided by a vote of the steering committee, carried out with two approvals | the same four cases, with a recorded decision (decided, question 15) |
| Keeping a bad version out | `versions_blacklist.json`: namespace, name, version, reason; the job skips it | one list of advisories and blocked versions with reasons, next to the entries (decided, question 15) |
| Warnings | a `warnings` list in the entry of a provider ("This provider is deprecated.") | warnings in the same list, shown by `rigger stack sync` and `plan` |

Rigger needs only "namespace/name → versions → source + digest + signature", so
the global registry is not the only way: every source of 7.1 works without
it (a private git repository, OCI, a directory), and an organization can run
a registry of the same shape for itself.

### 7.4 Layout of a module and of a registry repository

```
nats/
  metadata.hcl        the module (4.4)
  variables.hcl       variables and rules
  locals.hcl          locals and checks
  modules.hcl         child modules
  outputs.hcl         outputs
  nats.norca.hcl      one file per resource, named by kind (4.5)
  files/              files for file() and templatefile()
  examples/*.vars.hcl value files; rendered and validated in CI
  tests/*.riggertest.hcl assertions over the evaluated module, without a cluster
  icon.png            64x64 PNG, optional
  README.md
```

- **Icon:** `icon.png`, exactly 64x64 pixels, PNG, at most 32 KiB; checked by
  `rigger module validate`; part of the tree digest; shown in the global registry and in
  the UI. Without it the default icon of Rigger is used. PNG only (decided,
  question 8): an SVG can carry content that runs and would have to be
  cleaned before it is shown.
- Tests: `test "<name>" { release, values, assert { condition,
  error_message }, expect_error }`; assertions read `resource.<kind>.<name>`
  and `output.<name>`. As built (phase 1): `namespace` and `region` may be
  given too (default `default`, `global`; the release defaults to the
  module's name); a test expects an error or asserts, not both. The kind
  is the block type of the file (`resource.job`, `resource.policy`,
  `resource.variable`; `acl-policy` is no name). A resource reads as its
  block is written, not as the host encodes it, so that a test does not
  depend on the host: labelled blocks by label, a block written once as an
  object, more than once or `dynamic` as a list (an empty list when it
  makes none), null attributes kept, the `hook` block decoded, sensitive
  values marked (`issensitive()`), runtime values as their functions give
  them (`== runtime("node.datacenter")`). `count` makes a list,
  `for_each` an object by key; every kind is there, empty without
  resources. Lists, sets and maps read as tuples and objects, the types of
  the literals they are compared with. The module is evaluated with the
  host's job decoder, so its errors fail a test too. `rigger module test`
  prints a line per test and exits 1 on a failure; `rigger module validate`
  parses the tests.
- A registry repository: `modules/<name>/` and `stacks/<name>/`, `examples/`
  inside each of them, `LICENSES/`, `REUSE.toml`, `.gitattributes` with LF
  (the digest is over file contents), CI: `rigger fmt -check`, `rigger module
  validate`, `rigger stack validate`, the examples, the tests, REUSE and DCO.

### 7.5 Stacks in a registry

A registry holds stacks as well as modules: a tested composition (a database
with its backup store, a messaging platform, a whole product) that others
install as one thing, with their own values.

```
stacks/data-platform/
  metadata.hcl        the `stack` block: name, version, description, license, requires, icon
  stack.hcl           the `rigger` block, the modules and how they are wired
  variables.hcl       the inputs of the stack, with validation and form hints
  outputs.hcl         what the stack tells its user
  modules/            the stack's own modules (part of its digest)
  rigger.lock.hcl        the versions and digests of the registry modules it uses
  examples/*.vars.hcl value files; planned in CI
  icon.png, README.md
```

- **Metadata** is a `stack { ... }` block in `metadata.hcl`, with the same
  fields as a module (name, version, description, url, license, category,
  keywords, icon, `requires { norca, features }`).
  Since 2026-11-22 (4.8 of norca) the category is one of application,
  database, messaging, observability, platform, networking, security,
  storage, developer-tools, ai and other, so a catalog filters on it and
  shows an icon of each; the index of the global registry lists the
  description, category, keywords and license of each version.
  Since 2026-11-23 (4.8d of norca) `metadata.hcl` of a stack also takes
  the `ui` block with the tabs of its form, as a module's does: the web UI
  applies a published stack from a form of its `variables.hcl`
  (`Stack.FormSchema`).
- **Its modules** are registry modules (by address and version constraint,
  never by a path into the repository, also for modules of the same
  registry) and modules of its own in `modules/`. The registry modules may
  come from **another registry**: the stack names that registry and carries
  the public keys its modules are signed with, so the user of the stack
  trusts one key, the stack's (`examples/registry/stacks/observability`). The own modules travel with the
  stack and are covered by its digest; they are not published separately.
- **The lock file is published with the stack.** A version of a stack names
  exact module versions and digests, so everyone who installs
  `data-platform 1.2.0` gets the same modules. `rigger stack publish` refuses a
  stack whose lock is missing or does not match.
- **Identity and signature** are those of a module: the tree digest of the
  stack directory (own modules and lock included), signed the same way,
  trusted by the same policy. The modules it fetches are verified by their
  own digests from the lock.
- **Using it:**

  ```shell
  rigger stack plan  example/data-platform --version "~> 1.2" -f my.vars.hcl
  rigger stack apply example/data-platform --version "~> 1.2" -f my.vars.hcl
  ```

  The releases record the stack's name and version as their owner, so
  `status`, drift and `--prune` work as for a local stack. The local
  directory holds only the values and the `.rigger/` data.
- **Building on it:** a local stack may take a registry stack as a part,
  `part "data" { source = "example/data-platform", version = "~> 1.2",
  values = { ... } }` (the block was named `stack` until 2026-12-15, see
  the fleet note in section 6.4), and wire its own modules to the outputs
  (`stack.data.<output>`). The releases of the part are named
  `<part>-<release>` unless the part sets names. **One level only**
  (decided, question 13): a local stack over registry stacks; a part has
  no parts.
- **Global registry:** stacks are listed next to modules (section 7.3) with their
  versions, digest, signatures, icon and the modules each version locks.

## 8. Supply chain

### 8.1 What is signed

The **tree digest** of the module version, with the module name and version,
in one small signed statement. The same statement is valid whether the module
came from git, OCI, a directory or a bundle.

The statement is a cosign *simple signing* payload whose
`critical.image.docker-manifest-digest` is the tree digest
(`sha256:<hex>`) and whose `optional` part names the module and the version
(`rigger.module`, `rigger.version`). This is the payload the admission of Norca
verifies for `trusted_keys` today, so a release of a signed module passes it
without a change in norca (the spike of phase 0, section 12.2). Signatures are stored where the
version is published: in the entry of the global registry, as a `.sig` file next to a
directory or bundle, as a cosign signature in OCI, as a release asset or a
signed tag note in git.

- Keys: the cosign-format ECDSA P-256 keys of today (`rigger key generate`,
  `rigger sign`, `rigger verify`).
- Keyless signing (Sigstore: OIDC identity of a workflow, transparency log)
  is in the maintainer's sketch and is not in the pack manager today. It needs
  network access to Sigstore services at verify time or a bundled proof,
  which a closed network does not have. **Keys first** (decided, question 5);
  keyless comes later as a second signer type behind the same interface.

### 8.2 Trust

- `trust { require_signature, public_keys }` per registry and as a default in
  the stack and in the user configuration; checked at download, at every use
  of the cache, at `plan` and at `apply`.
- The release records the module's tree digest and the key IDs that signed
  it, so the server's admission policy for releases (`trusted_keys`) can check
  the same thing it checks today.
- While the client evaluates (section 9.1) the server can't prove that the
  applied resources came from that digest: the gap of today's client-rendered
  packs. It closes when the server embeds Rigger and evaluates itself
  (`ServerRendered`).

### 8.3 Lock file

`rigger.lock.hcl` next to a stack: per module the resolved version, the source,
the commit or manifest, the tree digest, the key IDs. A module with child
modules from other sources carries its own lock. There is no `--lock` flag
(planned as `verify`, `update`, `require`; not built): `rigger stack sync`
writes the lock (`-upgrade` takes newer versions), and every other command
that loads a stack requires and verifies it.

Since 2026-11-24 (bug report of 2026-11-23, L1, K2, K3, F6): the `version`
of an entry is left out for a module without one (6.4), and such a lock is
read again; a sync that keeps a version writes the repository and the path
it fetched the version from now, so a lock follows a registry that moved;
two releases (or two parts) of one source share one entry and each gets
the module; a commit of an entry is the full hash, 40 or 64 hex digits.
Since 2026-12-01 (review of 2026-11-28, R38): the releases of one source
are resolved once, by all their constraints (`~> 1.0` and `1.2.0` lock
1.2.0), and the entry records them joined; two parts of one source are
still resolved by the constraint of the first.

### 8.4 Access to private registries

As in the sketch: a token from the environment (`RIGGER_GITHUB_TOKEN`,
`GITHUB_TOKEN`), the `gh` session, SSH agent, OCI credentials (docker
config), `rigger login` with the key store of the system. No secret in a stack
file.

## 9. Engine and apply

### 9.1 Who evaluates

Rigger runs in two ways, and both are kept until the end of the work, when the
maintainer decides which stay (question 12):

- **Standalone (external application):** the `rigger` program evaluates on the
  machine it runs on and sends the resources to the server's release API as
  it exists (apply of rendered resources, plan, history, rollback, drift,
  uninstall). Releases made this way are ordinary releases: visible in the
  UI, guarded by admission, with revisions. This is the only way while norca
  is not changed, and it needs local data of its own (section 12.6).
- **Embedded:** the server takes the library in, evaluates a module it
  fetched and verified itself, and serves the install form. A client (the
  deployer, the UI, a thin `rigger`) then sends module, version and values, as
  the deployer does with packs today, and keeps nothing locally.

**Since 2026-12-15 (fleet plan) only the servers evaluate for a cluster.**
The standalone way no longer changes a cluster: the client (`norca rigger`,
the deployer, the GitOps operator) resolves a stack in a directory, fetches
every source with its own credentials and sends a package (a deterministic
gzip tar with `rigger.package.json`, the sources under `.rigger-sources/`,
at most 16 MiB compressed, 64 MiB of files and 4096 files). The servers
fetch nothing for it: they recompute the digests, check the signatures
against the keys they hold, check each source against their synced index
of the global registry or their mirror of a registry of the cluster (503
while the global index is not synced), evaluate it, and apply it as an
operation. Every release a Rigger endpoint makes is
`release.pack.serverRendered`, with `release.sources` (`{kind, source,
version, signed}`) for admission; a module of local files is a `local`
source and never signed for the servers. A published stack, or a module
by name, is still fetched by the servers themselves.

### 9.2 Steps of `plan` / `apply` (the deployer's principles)

1. **Load and validate everything first:** the stack, the lock, every module
   (schemas, values, rules, checks, `requires`, the dependency graph), and
   every evaluated resource as the host takes it into a release (its
   decoder and its mapping, `ResourceChecker` of section 12.2; what only
   the cluster can say is the server's plan of step 4). Any error stops
   before a change.
2. **Resolve and verify:** versions, downloads into the cache, digests,
   signatures.
3. **Evaluate** each module to resources.
4. **Compare** with the cluster: per release, the digest of (module digest +
   values + settings) against what the release's current revision records.
   The values are digested as the variables hold them, converted to their
   types (`--var size=1` and `size = 1` are one value); of the settings only
   those that change the release, `atomic` and `max_history`: `wait` and
   `timeout` say how one run waits, as `--adopt` says what it may take over,
   and are left out (decided 2026-12-01). The digest covers the rendered
   resources too, so a rigger or a decoder that renders a resource otherwise
   upgrades the release. A release of an equal digest is asked for its
   drift (the server's drift check): one that drifted is an upgrade, which
   applies it again (decided 2026-12-01). Then
   the server's plan (a dry run) for the releases that differ, a new
   one included (added 2026-11-28): the servers check what they would
   refuse before any release of the stack is applied. A new release whose
   namespace does not exist yet (an apply before it creates it) is planned
   as created, unchecked, with a warning.
5. **Show** (`plan`): per release `unchanged`, `install`, `upgrade` with the
   per-resource create/update/delete of the server's plan, `remove`; the
   warnings of the server's plan; each change with the namespace of its
   resource when that is not the release's, the release it is taken over
   from, the reason the servers would refuse it (`refused: ...`) or did
   not check it (`not checked: the token may not write <kind>`, a token
   that may only read plans as one that may write: 6.7) and, for a
   job, the lines of its diff (values of `Env` and `Template` are not
   shown). Exit codes for CI: 0 nothing to do, 2 changes, 1 error, also a
   plan in which the servers would refuse a change (decided 2026-12-01); a
   change not checked for the right of the token is no refusal.
6. **Apply** in dependency order, each release through its own lock on the
   server, waiting until it is ready; the warnings of the server are shown.
   A plan in which the servers would refuse a change is not applied:
   `Engine.ApplyStack` refuses it before it writes anything (`ErrRefused`),
   in every host, and the servers answer the apply of a stack on them with
   409. The warnings of the servers on the plan and the apply of a release
   are in the operation of the servers too (its plan and its outcomes).
   A plan that takes over a release of another package manager or stack,
   or a resource another release owns (the job of a release renamed in the
   stack), is applied only with `--adopt`, which takes over what the plan
   showed (decided 2026-12-01): the release (`host.ApplyRequest.Adopt`)
   where the plan takes it over, the resources (`TakeOwnership`) where it
   lists them. The first failure stops the rest; a second `apply`
   continues where it stopped, because step 4 skips what is done.

### 9.3 State

There is no state file. What is installed is the releases of the cluster:

- "unchanged (skipped)" comes from the digest recorded in the release, so it
  is right from any machine and after a restore;
- drift is the server's drift check, shown by `rigger stack status` and by
  `plan`, which upgrades a drifted release (exit 2), so that `apply` repairs
  it (decided 2026-12-01; one more call to the servers per unchanged release
  and plan);
- **prune:** a release that carries the stack's name as its owner and is no
  longer in the stack is shown as `remove`; it is uninstalled only with
  `apply --prune` (the deployer never uninstalls on a removed entry; silent
  removal would be a surprise).

### 9.4 Errors

HCL diagnostics with file, line and the expression, for every stage; the
server's errors are attached to the release and resource they belong to.

### 9.5 The log: a tree of operations

Decided by the maintainer (2026-11-17): the log shows which step belongs to
which operation, and which subtask to which task.

- **Every operation is a span** (package `oplog`). Its start line and its
  end line (`op`, `duration`, `outcome`) and every line logged inside it
  carry `trace_id` (of the root operation), `span_id`, `parent_span_id`
  and `depth`. The keys are those of the key convention of Norca's
  OpenTelemetry plan (`norca/design/opentelemetry-plan.md`, section 2).
- **The tree of a stack** (the names are a proposal, fixed when the
  operations are built):

  ```
  stack.apply                 stack, region            info
    stack.load                                         debug
    module.resolve            source, version          debug
      module.fetch, module.verify                      debug
    release.evaluate          release, module, version debug
    release.plan              release                  info
    release.apply             release, revision        info
      release.wait            release                  debug
    release.prune             release                  info
  ```

  `stack.plan`, `module.render` and `module.test` (a span per test) are
  roots the same way. Lines per resource are debug.
- **An error is not logged on the way up.** The end line of a failed span
  says `outcome=error` without the error; the error is returned as a
  diagnostic and reported once by the host (the rule of a single handling).
- **Every line is logged with a context** (the `Context` variants of
  slog); the linter enforces it (`sloglint`, `context: all`). A line
  without a context belongs to no span.
- **The rigger program** writes the tree for a person (`-log-format text`:
  indented by depth, the operation first, without the IDs) or flat JSON
  lines with the IDs, from which the tree is rebuilt (`-log-format json`).
- **Embedded** the server's handler gets the same IDs. When the
  OpenTelemetry plan of Norca is built, a host with a tracer gets
  OpenTelemetry spans with the same IDs (`oplog` uses their sizes); until
  then the core has no dependency on OpenTelemetry.

## 10. CLI

```
rigger fmt [--check]                format (all files are HCL, nothing is skipped)
rigger module validate [dir]        schemas, values of the examples, icon, tests
rigger search [text]                the modules and stacks of a registry, without a cluster
rigger show <source>                a module or stack: variables, outputs, requires, versions
rigger module test [dir]            tests/*.riggertest.hcl: values in, assertions over resources
rigger module render <source>       the evaluated resources and outputs as JSON, for review
                                 (-f values, --var name=value, --release, --namespace, --region)
rigger module publish               sign, commit the signature, tag (--to oci://: push)
rigger registry list|status|sync|search|select|unselect
                                 the registries of the servers of a cluster (norca rigger only)
rigger login|logout <host>          credentials of a host of git or OCI sources
rigger key generate / sign / verify
rigger bundle create|inspect|import  (import into a cluster: norca rigger only)
rigger cache clean [--all]          the trees and layers of the cache, or everything (12.6)
rigger cache import <bundle>        a bundle into the cache of this machine

rigger stack sync                   resolve versions, fill the cache, write the lock
norca rigger stack plan             what would change
norca rigger stack apply [--prune]  make it so
norca rigger stack status           releases of the stack, readiness, drift
norca rigger stack destroy          uninstall the releases of the stack
rigger stack validate [dir]         schemas, values of the examples, lock, icon
rigger stack render [dir] --region  the resources of a region, without a cluster
rigger stack vendor [dir]           every module and part local
rigger stack publish                sign, commit the signature, tag; needs a matching lock
rigger index update|check           list new versions in the global registry; check its files

Every `rigger stack` command takes a directory (default: the current one) or a
registry address with `--version`.

norca rigger release list|status|history|rollback|test|uninstall    one release, without a stack
norca rigger install <dir|name> --name x -f values.hcl          a stack of one, for quick use
norca rigger operation status|follow|cancel                     an apply or destroy on the servers
rigger version
rigger generate examples / rigger operator init           generators, in the rigger program only
```

**Two programs** (fleet plan, 2026-12-15). The `rigger` program is the
authoring tool: it validates, tests, renders, formats, vendors, signs and
publishes, has the generators and `completion`, and changes no cluster. A
command of a cluster given to it (`stack plan|apply|status|destroy`,
`install`, `release`, `operation`, `registry`, `bundle import`) prints
`rigger <cmd> talks to a cluster; run: norca rigger <cmd> <args>` and exits
with 1 (`Program.Cluster` is false). `norca rigger` has every command but
the generators and `completion`. `--server` and `RIGGER_SERVER` are gone:
only the servers evaluate for a cluster (section 9.1).

Not built (2026-12-01): `rigger init` (the generators `rigger generate
examples` and `rigger operator init` write projects instead) and a user
configuration of registries (`rigger registry add|list|remove`); `rigger
registry` works on the registries of the servers.

`rigger install` covers what `norca pack run` does today; everything else of a
single release goes to the server's release API unchanged.
`rigger release test` (added 2026-11-28) runs the hooks of the phase `test`
of the current revision (`PUT /v1/release/<name>/test`), prints each hook
job with its status and ends with exit code 1 when a test failed; the
servers keep the result as `status.lastTest` of the release.

**The command line** (as built 2026-11-25; the user found the standard
`flag` package not adequate and decided the four points below). The
commands are a tree of `spf13/cobra` commands with `spf13/pflag` flags
(`cli/command`); `norca rigger` runs the same tree under the display name
"norca rigger" (`Program.Name`, cobra's `CommandDisplayNameAnnotation`).

- **`--name`, and `-name` too.** `--name` is the documented form. Before
  cobra parses, `normalizeArgs` (`cli/command/args.go`) walks the arguments
  as cobra finds the command (a word that names a command of the current
  one, before any other word) and rewrites `-name` and `-name=value` into
  `--name[=value]` when `name` is a long flag of that command or one its
  parents pass down (`--log-format`, `--log-level`). It never rewrites the
  value of a flag that takes one (`-var x=-y`, `-version -1`), anything
  after `--`, a lone `-`, a negative number, or a word that names no flag
  (`-zzz` reaches pflag, which reports it). One letter after one dash is a
  shorthand: the only ones are `-f` (`--values`, a file of values: stack,
  install, module render), `-o` (`--output`, bundle create) and cobra's
  `-h`. Arguments in the single-dash form (`stack apply <dir> -f <file>
  -var n=v -prune`), as the lab and the documentation wrote them, keep
  working unchanged.
- **Completion.** `rigger completion bash|zsh|fish|powershell` (cobra's)
  completes the commands and the flags that take one of a fixed set:
  `--kind module|stack`, `--registry global` of search,
  `--category` (`module.Categories`), `--log-level`, `--log-format`, and
  `module|stack` of `registry select|unselect`. `norca rigger` has no
  completion command: norca completes its own command line.
- **Help per command.** `rigger help <command...>`, `<command> --help` and
  `-h` show the Use, Short, Long and Example of each command; `rigger help`
  (and `norca rigger help`) starts with the header `Norca Rigger
  <version>` and lists the commands by group with their Short. The
  variables of the environment are the help topic `rigger help
  environment`. Each command of a group (stack, registry, release, key,
  bundle, operation, index) still parses every flag the group took with the
  `flag` package, and hides in its help and completion those that do
  nothing for it. A group without a command, or with one it does not hold,
  fails as before ("stack needs a command: ..."). A flag that does not parse
  is pflag's error and where the flags are listed ("unknown flag: --zzz
  (see rigger help stack plan)").
- **Flags anywhere.** Flags may come before or after the arguments of every
  command (pflag's interspersed parsing); the commands no longer collect
  their words by hand.

Each command that runs is the root operation of the log
(`command.<path>`, e.g. `command.stack.apply`), errors are written once on
standard error as `rigger: <error>`, and the exit codes stay: 0, 1 for any
error, 2 for a plan with changes. `rigger version` (and `rigger --version`)
prints `rigger <version>` and the build: the commit and its date, the Go
version and the platform (`--json` too). The Makefile sets them with
`-ldflags -X .../cli/command.buildVersion|buildCommit|buildDate`; a build
without them reads what the go command recorded (`debug.ReadBuildInfo`:
module version, `vcs.revision`, `vcs.time`, `vcs.modified`). Built into
norca the version is "(built into Norca v<version>)" with norca's commit
and build date.

**Search and show without a cluster** (as built 2026-11-25; the user asked
to list and show the modules of a registry from the rigger program without
a cluster). `rigger registry search` asks the servers of a cluster about a
registry they synced; `rigger search` and `rigger show` (also `norca rigger
search|show`) need neither a cluster nor `NORCA_ADDR`. One `rigger show`
replaces the `module show` and `stack show` of the sketch above.

- `rigger search [text] [--registry global|<repository>] [--kind
  module|stack] [--category c] [--keyword k] [--offset n] [--limit n]
  [--max-width n] [--json]`
  reads the registry as the servers sync one (design/rig-integration.md
  4.5 of norca), into the cache of the program: the global registry
  (`RIGGER_GLOBAL_REGISTRY` or the default; a directory is read as it is,
  as an install reads it, a git address at the newest commit of its default
  branch: `Fetcher.Sync`, `Checkout`, `catalog.Global`), or a
  registry repository, a git address or a directory of one (`Sync`,
  `Checkout`, `TagsAt`, `catalog.Repository`). The query is
  `catalog.Search`, as the servers run it. The table shows kind, name
  (`<namespace>/<name>`, the name in a repository),
  the newest version and the description (cut to `--max-width`
  characters at a word, default 60, 0 whole, so a row fits a line of a
  terminal), and `first-last of total` when
  the matches fill more than one page; `--json` adds the address of each
  item, by which `rigger show` and `rigger install` take it
  (`<repository>//modules/<name>` in a repository). The commit read is
  logged.
- `rigger show <source> [--version c] [--kind module|stack] [--readme]
  [--max-width n] [--json]` fetches the newest version that meets the constraint and
  verifies it as an install does (`Engine.FetchNewestModule`,
  `Engine.FetchStack`), and lists the versions an install chooses among
  (`Engine.ModuleVersions`, `Engine.StackVersions`: the index of the global
  registry but its blocked versions, the tags of git and OCI). It shows the metadata (description, url,
  license, category, keywords, requires), the versions, repository, tag,
  commit, digest and the key IDs of the signers (or "not signed"), the
  variables (`Module.Variables`, with the default as JSON text, never of a
  sensitive one), the outputs (`Module.Outputs`, read from `outputs.hcl`
  without an evaluation), of a stack its module blocks with their sources,
  constraints and the versions its lock pins (`Stack.Modules`), and with
  `--readme` the README. Advisories and a version nothing signed are
  warnings on standard error. Without `--kind` the directory `stacks/<name>`
  of a git address is a stack, and a name of the global registry that lists
  no module of it is taken as a stack when it lists one.

**Generators** (as built 2026-11-25). Commands that write projects to start
from are commands of the `rigger` program only (`Program.Commands` in
`cli/cmd/rigger/main.go`), never of `norca rigger`: `rigger operator init`
(an operator for the controller SDK, `cli/internal/operatorinit`) and
`rigger generate examples [dir] [--owner o] [--force]`
(`cli/internal/examplesgen`; the user asked for local examples with the
whole configuration at hand, so that nobody has to search for how a
registry, a module or a stack is set up). The files are embedded, rendered
with the owner and the absolute path of the generated registry, and
written through an `os.Root` of the directory; existing files are
overwritten only with `--force`. The project is a registry repository
(`webapp` with every kind of module file, `cache`, the library
`lib/sizing`, the published stack `web-platform`), a stack of one's own
(`stack/shop`) that names the registry by that path and trusts its key, an
index of the shape of the global registry over it (`index/`), and the
`rigger.norca.io/Registry` object of a cluster (`cluster/registry.hcl`).
The generator runs no git, makes no key and syncs nothing; the README of
the project has those commands in their order. Unlike `examples/`, no test
keeps the generated project valid: a change of the language checks it by
hand, following that README.

## 11. Extension points

Everything is behind an interface with a registry in the library; the first
version registers the built-in ones at compile time.

| Point | Built in | Others add |
| --- | --- | --- |
| Functions | the HCL standard set, encoders (`jsonencode`, `yamlencode`, `tomlencode`, `natsconf`), `image_ref`, `file` | Go functions (`cty` function) |
| Resource kinds | the nine of section 5 | a schema + a mapping to a release resource |
| Registry backends | git, OCI, directory, bundle, the global registry | any fetcher (S3, an internal catalog) |
| Signers / verifiers | cosign-format keys | keyless, KMS, PGP |
| Value forms | `!generate`, `!nkey-*`, `!enc:`, `@file` | new prefixes |
| Form widgets | those of the UI today | by name; unknown ones fall back to a text field |
| Output of `plan` | text, JSON | formats |

**Extensions are registered at compile time only** (decided and confirmed,
question 7): there is no plugin protocol for extensions outside the binary.

- Who writes modules and stacks extends freely with modules, child modules
  and stacks; that needs no Go and no build.
- Who adds to the engine (a function, a resource kind, a registry backend, a
  signer, a value form) writes Go against the interface and builds `rigger`, or
  the Norca server with it. No program of a third party is fetched and run
  by Rigger, also not on the leader.
- The interfaces are drawn so that a plugin protocol can be added later
  without changing modules.

## 12. The library interface: what Norca takes in

Rigger is a Go module with a public interface that a host program embeds. The
`rigger` program is the first host (standalone); the Norca server is the next
(embedded). This interface is designed first and the CLI is written against it, so
that the server gets nothing less than the CLI has.

### 12.1 Direction of dependencies and the layout of the code

Decided with the maintainer (2026-11-15), following the Go layout rules we
use (the golang skills): **hexagonal architecture** and **manual constructor
injection**.

- **The core imports nothing of Norca.** Not the server, not its structs, not
  its API client. Norca imports Rigger, never the other way; there is no cycle
  and the server does not pull a second copy of itself.
- **Ports and adapters.** What the core needs from outside it asks through
  interfaces (ports) in `host/` and `source/`. The adapters are separate:
  the one over the Norca HTTP API and the local store for the standalone
  program, the server's own inside norca.
- **No DI library.** A host passes its adapters and extensions to
  `rigger.New` as functional options (`rigger.WithCluster(c)`,
  `rigger.WithReleases(r)`, ...; decided by the maintainer, 2026-11-17); an
  option with an invalid argument makes `New` fail. Everything else is
  built by constructors. A library that others embed brings as few
  dependencies as it can.
- **Two Go modules in one repository**, so that the core's `go.mod` names no
  Norca module: the core at the root, and the standalone program (CLI and
  its adapters, which need the Norca API client and job decoder) in `cli/`,
  joined by `go.work` for development.

```
rigger/                   (in the norca repository since 2026-11-21)
  go.mod                  module github.com/bacanoo-io/norca/rigger  (the core; no Norca dependency)
  go.work                 the root and ./cli, for development
  rigger.go ...           package rigger: Engine, New(...Option), loading, Evaluate, PlanStack, ApplyStack, sync, publish helpers
  example_test.go         runnable examples of the public API

  module/                 the metadata of a module, variables, outputs, form schema: plain data
  resource/               the evaluated resources and hooks: plain, serializable data
  host/                   ports a host implements: Cluster, JobDecoder, Releases, Secrets, Store, Clock
  source/                 port Fetcher and the addresses of sources
  fetch/                  the fetcher: git (go-git), OCI, directories, the global registry, the cache
  index/                  the format of the global registry
  catalog/                what a registry offers, for search and show
  oci/                    OCI registries
  bundle/                 bundles for a cluster without a network
  sign/                   keys, signatures, the statement a signature makes
  version/                semver and constraints
  runref/                 runtime references a host resolves
  oplog/                  the log as a tree of operations

  internal/               private to the core
    lang/                   loading HCL, schemas, file-name rules, lock files, digests
    eval/                   evaluation context, functions, dynamic blocks, values, tests
    syntax/                 parsing HCL of others within bounds
    runtimeval/             the language does not read a runtime value (4.2)
    indexmark/              an index keeps the marks of its key
    runreftest/             runtime references rendered as the client renders them, for tests
    readlimit/ targz/ sameorigin/ userinfo/   bounded reads, archives, credentials kept to their origin

  cli/                    module github.com/bacanoo-io/norca/rigger/cli  (the standalone program)
    go.mod                  requires the core, the Norca API client and norca's decoders (replace lines)
    cmd/rigger/main.go      only main: the signals, the generators, run
    command/                the commands, shared with "norca rigger" of the servers
    norcaapi/               adapter: the host ports over the Norca HTTP API, with norca/jobspec2 and
                            norca/helper/resourcespec (public: the servers and the deployer link it)
    internal/               atomicfile, credstore, indexer (rigger index), logging,
                            examplesgen (rigger generate examples), operatorinit (rigger operator init)

  design/                 this design
  examples/               modules, a registry and stacks in the language
  scripts/                check-licenses.sh
  Makefile  .golangci.yml  .gitattributes  LICENSE  README.md  STATUS.md  CLAUDE.md
```

The tree is the layout of 2026-12-01; the plan of 2026-11-15 had
`stack/`, `trust/`, `extension/`, `internal/planner/`, `cli/localstore/`
and `doc/`, which were not built as packages of their own (stacks, trust
and the plan live in package `rigger`; the documentation is the Rigger
section of norca-doc). README.md has the same layout as a table.

- Public packages are at the root of each module, named in lower case and
  the singular after what they hold; `internal/` holds what no importer may
  use; `cmd/rigger` has `main.go` only.
- Tests sit next to the code (`_test.go`), fixtures in `testdata/`; the
  modules of `examples/` are test input as well.
- The CLI is configured by flags and environment variables and logs to
  standard error; the core reads neither (section 12.4).

### 12.2 What the host provides

| Interface | The core asks | Standalone | Embedded in the server |
| --- | --- | --- | --- |
| `Cluster` | version, region, namespaces (for `required_version` and `rigger.*`; `requires { norca, features }` of a module is checked by the servers in the dry run of every plan and in the apply, so the port has no features: decided 2026-12-01) | HTTP API | its own state |
| `JobDecoder` | turn an evaluated `job` block into a job the cluster accepts | the jobspec decoder, linked into `cli/norcaapi` | its own decoder |
| `ResourceDecoder` (optional) | decode the kinds that have a file format of the host from their block written as HCL | Norca's parsers of object kinds, objects, quotas and external services (`norca/helper/resourcespec`), in `cli/norcaapi` | the same |
| `ResourceChecker` (optional) | check an evaluated resource as the host takes it into a release, without a cluster: every evaluation (validate, render, test, publish, plan) refuses what the mapping onto the release API would (added 2026-12-01) | the mapping of `cli/norcaapi` | the same |
| `Releases` | current revision and its digest, plan, apply, history, rollback, uninstall, drift; composed of small interfaces (`ReleaseReader`, `ReleasePlanner`, `ReleaseWriter`; decided by the maintainer, 2026-11-17) | release API | release endpoints, in process |
| `Secrets` | create-once secrets of a stack | secret API | secret store |
| `Fetcher` (optional) | bytes of a module version, when the host has its own cache | package `fetch` (git, OCI, directories, the global registry) | the leader's registry cache |
| `Store` | the cache of modules, the configuration, values that must outlive a run (section 12.6) | a directory of the user and of the stack | the leader's data directory and objects in Raft |
| `Clock` | time | the system clock | the system clock |
| logging | a `*slog.Logger` of the standard library, not a port of Rigger (decided by the maintainer, 2026-11-17; the controller SDK of norca takes one the same way); `slog.Default()` when the host gives none; the engine wraps its handler so that the log is a tree of operations (section 9.5) | a tree (text) or JSON on standard error | a handler that writes into the server's hclog |

The job decoder is the host's because the job specification belongs to
Norca: the core evaluates expressions and hands over a block with all
install-time values resolved; the same decoder then serves the CLI and the
server, and the core never follows the job schema by hand (this answers most
of question 4).

What the spike of phase 0 showed (2026-11-17; its test is now
`cli/internal/jobspec2/rigger_decode_test.go`):

- The core does not hand over a resolved block but the block as parsed and
  an evaluation context (`host.JobSpec`): `var.*`, `local.*`, `module.*`,
  `rigger.*`, the functions of Rigger, and an `UndefinedVariable` callback that
  gives a runtime reference back as its text. This is the mechanism of
  Norca's own decoder (`jobspec2`, `types.config.go`), so `dynamic` blocks
  and runtime references behave as in a job file today.
- `UndefinedVariable` is a field of the hcl fork Norca uses
  (`github.com/bacanoo-io/hcl/v2` `v2.25.1-norca.1`: v2.25.0 with the patches of
  the Nomad branch); upstream hcl (v2.25.0) has no such field. **The core must
  stay on the hcl version of Norca**: if it required an upstream hcl, the server
  that embeds it would get that version and its decoder would not compile.
- Norca's decoder passes every unknown root through, so a misspelled
  install-time reference (`rigger.relase`, `vars.x`) would end up in the job
  as text. The callback of Rigger must refuse the roots of Rigger's namespaces
  and names close to them, with a hint (section 4.2).

What the spike of the release API showed (2026-11-17, against a dev agent;
`cli/norcaapi/release_integration_test.go`, `make integration`). The release
API of today takes what Rigger evaluates, without a pack catalog and without a
change in norca:

| Rigger | In the request (`ReleaseApplyRequest`) | Kept in |
| --- | --- | --- |
| the module: name, version, source, tag, tree digest, signatures, `requires` | `Pack` (`Name`, `Version`, `Source`, `Ref`, `Digest`, `Signatures`, `Requires`) | the revision and the release; `Requires` is checked by the server |
| the digest of a release (module digest, values, settings; section 9.2) | `ValuesHash` | the revision (opaque to the server) |
| the values without the sensitive ones and those that hold a runtime reference (design 4.2) | `Values` | the revision |
| the stack that owns the release | `Description` (`rigger stack <name>`) | the revision and the release; `List` returns it, so prune needs no revision reads |
| the evaluated resources | `Resources`, typed by kind (`job`, `variable` ...: the names of `resource.Kind`) | the revision (`ContentDigest` is the server's digest of them) |

- The server's plan of an unchanged request says `unchanged` per resource,
  but an apply of it makes a new revision all the same: "unchanged
  (skipped)" is Rigger's, by comparing `Pack.Digest` and `ValuesHash` with the
  current revision before it applies (section 9.2, step 4).
- With an admission policy with `trusted_keys` on the namespace, an
  unsigned module is refused ("not signed"), and a module signed as in
  section 8.1 is admitted with `TrustedSigner` set to the key ID (the
  SHA-256 of the public key).
- Gaps for phase 7 (the first is closed since 2026-11-22: the owner is a
  field, the namespace and name of the stack): the owner has no field of
  its own (the deployer writes
  the provenance of GitOps into `Description` as well; once the deployer
  runs stacks through Rigger the marker of Rigger is the one written);
  `ValuesHash` carries more than the values; the server still can't check
  that the digest belongs to the resources (section 8.2).

### 12.3 What the core offers

```go
eng, err := rigger.New(rigger.WithCluster(c), rigger.WithJobDecoder(d),
    rigger.WithReleases(r), rigger.WithLogger(logger), rigger.WithLimits(limits))

mod, diags := eng.Load(ctx, rigger.Ref{Source: "norca/nats", Version: "~> 1.0"})
form := mod.FormSchema()                       // the install form of the UI
res, diags := eng.Evaluate(ctx, mod, rigger.Install{
    Release: "nats", Namespace: "platform", Region: "eu", Values: values})
// res.Resources, res.Outputs, res.Digest, res.Signers

plan, diags := eng.PlanStack(ctx, stack)       // what would change
diags = eng.ApplyStack(ctx, plan, rigger.ApplyOptions{Prune: false})

v, diags := eng.VendorStack(ctx, root, dir)    // v.Files: the stack with every module and part local
regional, diags := stack.RegionValues("eu")    // the values of regions/eu.vars.hcl; nil without one
```

- `Load` fetches, verifies and parses; `Evaluate` is a pure function of the
  module, the values and the install facts: same input, same resources and
  same digest, on a laptop and on the leader.
- Everything returned is plain data that serializes (JSON, msgpack), so the
  server can pass it through its RPC and store it in a revision.
- Errors are diagnostics with a source position, never a panic.
- `VendorStack` writes a synced stack out with its modules and parts of
  sources copied in (section 15, "Vendoring"; `rigger stack vendor`).
  `Stack.RegionFiles` lists the files of its `regions/` and
  `Stack.RegionValues` reads the values of one region from them (section
  15, "Values per region"); `PlanStack` takes them itself, and names the
  file it took in `StackPlan.RegionFile`.

### 12.4 Rules the core keeps, because a server runs it

The server evaluates modules that other people wrote, on the leader, with the
leader's rights. So the core:

- has **no global state** and is safe for concurrent use; every call takes a
  `context` and stops when it is cancelled;
- reads **only what it is given**: modules as `fs.FS`, values as data; no
  environment variables, no working directory, no home directory inside the
  core (the CLI reads those and passes them in); since 2026-12-01 (review
  R63): the cache directory (`RIGGER_CACHE_DIR`) is the program's, and a
  repository over ssh is read with the credentials the host gives (a key,
  or the agent the program gives), never with the agent of the process,
  which go-git would take. go-git keeps two settings of the process the
  core can't take apart per call: the known hosts of the user when the host
  gives none, and `~/.ssh/config` (host name and port of an alias), which
  the program uses and a Norca server switches off at its start
  (`fetch.IgnoreSSHConfig`). go-git's dial of ssh, which has no context,
  is given one through a proxy of its own (R11), the one registration the
  fetcher makes for the process;
- lets a module reach **nothing outside itself**: `file()` stays inside the
  module, there is no function that runs a program, opens a connection or
  reads the host's files; a host may add functions, a module can't. A
  module or a stack in a directory on disk is read as a fetched tree is:
  of regular files and directories; a symbolic link is refused by the
  load, the digest and `file()` (since 2026-12-01, review R8);
- has **limits** the host sets (`Limits`, `fetch.Limits`); as built on
  2026-12-01 (review of 2026-11-28, R3, R5, R6, R8, R53):
  - **Loading:** the size of a module (16 MiB) and of a file (1 MiB); a load
    parses at most four times the module bound in bytes and one token for
    each 16 bytes of it (1,048,576 tokens: the syntax of a list of numbers
    keeps 85 bytes a token); the nesting (256) and the operators (20,000)
    of one text, a minus before a number literal being its sign; the depth
    (8) and the number (1000) of modules, each counted as often as it is
    called, in a sync too. Where a constant is read (a default, a file of
    values, the metadata, a show_if) a for expression is refused, so a
    module is loaded within these bounds before its digest and signatures
    are checked.
  - **Steps** (`Limits.Steps`, 1,000,000 unless the host sets another; on
    the servers `rigger.evaluation_max_steps` of the `rigger` block, named
    in the error): a call of a function, each value an argument of a call
    or an operand of `==` and `!=` holds at any depth when it is a
    collection (counted before anything walks it: a value whose parts are
    shared is cheap to make and as large as its items to walk; since
    2026-12-01, review of fix/rigger-review-2026-12-01, A7), an item of the
    collection a function returns, an item a splat iterates over, and for
    an item a
    for expression iterates over one step and one for each node of its
    body as it is written (the key, the value and the condition, since
    2026-12-01, review of fix/rigger-review-2026-12-01, A4: a body of
    operators only takes no step of its own), counted before the
    iteration; `setproduct`, `format`, `formatlist` and
    `indent` are counted by the items and the characters of padding they
    would make, before they make them (`range` makes at most 1024).
  - **Time** (`Limits.Duration`, 30 s): looked at with each step, inside
    one expression too, with each item of a for expression, and between
    locals, resources and copies;
    `ValidateStack` holds it too. Steps and time are of one evaluation: a
    module with its child modules, a stack with its parts and releases, a
    test, the rules of the variables, the trust blocks of a stack.
  - **Numbers** of at most 1000 digits: a literal as it is read; a computed
    one where it is computed (an arithmetic operator, the minus before an
    operand, the result or an argument of a function, which a string may
    have become, a string `format` and `formatlist` write as a number,
    `jsondecode`, a variable given a string for a number, as a value or as
    its default); so none over the bound
    reaches a template, `tostring` or an encoder, which write a number in
    time by the square of its digits.
  - **Resources** of an evaluation (1000).
  - **Fetched content** (since 2026-11-24, bug report of 2026-11-23, F8,
    K1, K7, E15): what the fetcher extracts of one commit (4 GiB a tree,
    1 GiB a file and 1,000,000 files unless the host sets others with
    `Fetcher.SetLimits`), what one clone or fetch writes into a mirror
    (4 GiB), the signatures of fetched content (64 files of 64 KiB). The
    servers of Norca set their own, tighter (1 GiB a tree, 128 MiB a file,
    100,000 files, 1 GiB a mirror), and the `rigger` block of the server
    configuration changes them.
  - **Not bounded:** the work inside one step beyond what it counts (a
    function over a large value is counted by its size, not by what the
    function does with it, such as `sort` or a comparison that compares
    each level again), the length of strings (a string doubled by
    a template in each of many locals), operators and templates without a
    for or a call (the text bounds them: 20,000 operators), and the memory
    and the stack of the process. A host bounds those by evaluating in a
    process of its own (`WithChildEvaluation`, `ServeEvaluations`; the
    engine waits for an answer twice `Limits.Duration`, or the time the host
    lets its process take, `WithChildTimeLimit`, plus 15 s for the
    transfer): the servers of Norca plan each operation so, in
    `norca rigger-evaluate`,
    which lowers its maximum stack, on Linux bounds its memory
    (`rigger.evaluation_max_memory`, 1 GiB), and is killed after
    `rigger.evaluation_max_time` (60 s) (norca's
    design/rig-integration.md, 4.6d);
- touches the network only through `Source` / `Fetcher` and the cluster only
  through the host;
- keeps a **stable, versioned API** (semver of the Go module); a host built
  against 1.x keeps working with a later 1.y.

### 12.5 How Norca uses it later (phase 7)

- The server implements the host interfaces, embeds the core, and evaluates
  a module it fetched and verified itself: the release is server-rendered and
  the signature covers what was applied (section 8.2).
- The install form of the UI comes from `FormSchema`.
- `norca rigger ...` commands, if wanted, are the CLI package linked into the
  `norca` binary.
- The deployer needs no engine of its own then: it sends module, version and
  values to the server, the way it sends packs today (through the `norca`
  command on the first server). While the standalone way exists, the
  deployer may instead run a stack through it; which of the two it uses is
  part of the final decision (question 12).

### 12.6 Local data of the standalone program

State (decided 2026-12-01, review of 2026-11-28 D6.9, D6.14): of this
section the program keeps the module cache, the copies of the global
registry and the credentials. The `.rigger/` directory next to a stack, its
lock against a second run, the local copy of generated values, saved plans
and the journal are **reserved**: nothing writes `.rigger/` yet, and the
`Store` and `Clock` ports (`rigger.WithStore`, `rigger.WithClock`) are
taken but not used. The generated values live in the secret store of the
cluster only (section 15, phase 2). The rest of this section is the design
for when they are built.

Embedded, Rigger keeps everything in the server. As an external application it
has to keep data on the machine it runs on. The rule from section 9.3 stays:
**local data is never the record of what is installed** (that is the
releases of the cluster). What is kept locally, and what its loss costs:

| Data | Where | If lost |
| --- | --- | --- |
| Module cache: fetched versions by digest, with the proof of their origin (source, commit, signatures) so that a cached module is verified again before every use | user cache directory (`RIGGER_CACHE_DIR`) | fetched again |
| Copies of global registry entries | user cache directory | fetched again |
| Configuration: registries, default trust policy and public keys, cluster profiles (address, CA, which credential) | user configuration directory (`RIGGER_CONFIG`) | written again by the user |
| Credentials: registry tokens, cluster tokens | the key store of the system; an encrypted file where there is none | `rigger login` again |
| Signing keys (private) | where the user puts them, encrypted with a passphrase | **not recoverable**: a new key and a new trust entry |
| Lock file | next to the stack, in version control | `rigger stack sync` writes it again (versions may move within the constraints) |
| Generated values of a stack (`!generate`, `!nkey-seed`) | `.rigger/` next to the stack, encrypted with a master key as the deployer does | **a new value would be generated**: see below |
| A saved plan (`rigger stack plan -out`) | `.rigger/` next to the stack | planned again |
| Journal of the last apply (what was started, for a clear message after an interrupt) | `.rigger/` next to the stack | none: the next `plan` reads the cluster |

- **Generated values are the one piece of local data with weight.** If the
  local copy were the only one, losing the directory would change a password
  on the next apply. So a generated value is also written once into the
  secret store of the cluster (create-once, as `secrets.bootstrap` of the
  deployer), and Rigger reads it back from there when the local copy is
  missing. The local copy is then a convenience, not the source.
- Everything under `.rigger/` that holds a secret is encrypted (AES-256-GCM,
  the deployer's `!enc:` form and master key sources), and `.rigger/` is not for
  version control (a `.gitignore` is written with it).
- The cache is safe to share between stacks and users of one machine only
  as far as verification goes: content is addressed by digest and checked on
  use; credentials are never in it. "Checked on use" (since 2026-12-01,
  review R58): a tree of a commit or a layer records the digest of its files
  when it is extracted (`<tree>.json`), and the first use of each run
  compares it; a tree that changed is extracted again, or, without a
  network, not served. This catches corruption and a copy cut short, not a
  writer of the cache, who can write the record too: against that the
  digest a lock file records and the signatures protect. A tree of an
  earlier rigger, without a record, is taken as it is and gets one.
- A tree of a commit or a layer is written whole into the cache, but for a
  name the file system can't hold (on Windows a device name as `aux`, a
  character as `:` or `?`, a name that ends in a dot or a space): it is left
  out and recorded beside the tree (`<tree>.json`), and a directory that
  holds one can't be read. A module that has such a name fails and names
  it; the other modules of the repository are fetched (since 2026-12-01,
  review R55).
- What leaves the cache (since 2026-12-01, review R56): on its own, the
  trees of the index of the global registry but the one in use, once they
  were not used for an hour (a run that started with one may still read
  it; each read of the index by a run marks its tree used), and the temporary files and directories of a run that was killed,
  after a day; `rigger cache clean` removes the trees of commits and layers
  too, which are extracted again, and keeps the mirrors and the bundles;
  `--all` removes everything. A size bound with eviction for the servers is
  left until their caches are seen to grow.
- Two runs against one stack at a time: a lock file in `.rigger/` stops the
  second on the same machine; across machines the server's per-release lock
  is what protects a release.
- All of this is behind the `Store` interface (12.2), so the same engine
  uses a directory when standalone and the server's storage when embedded.

### 12.7 Option: evaluation on an observer, apply on the leader

An option for the embedded way, recorded on the maintainer's word
(2026-11-15); not planned for a phase yet.

**Today** (checked in norca): every server, an observer too, serves the HTTP
API and the web UI, validates a job statically, runs the capacity dry run
and serves stale reads and the event stream from its own state. Everything
of the pack registries is the leader's: all registry calls are forwarded to
it, the registry cache is in its data directory, it syncs, verifies
signatures, renders, and applies a release under a lock it holds in memory.
So the admin UI can run on an observer, but the registry work it starts
lands on the leader.

**With Rigger** the split can change, because evaluation is a pure function
(section 12.3): the same module, values and install facts give the same
resources and the same digest on any server.

| Step | Where | Why |
| --- | --- | --- |
| Fetch a module or stack, keep the cache | the observer that got the request | network and disk work; the cache is per server (`Store`) |
| Verify digests and signatures | the observer | CPU work on content it holds |
| Evaluate, build the install form, plan | the observer | pure function |
| Checks that read the state of the cluster (quotas, node pools, admission, ownership) | the leader | an observer's state may lag |
| Apply: the release lock, the writes, hooks, waiting for deployments | the leader | Raft writes and the lock are the leader's |

What has to hold for it:

1. **Trust.** "Server-rendered" means today that the leader fetched and
   verified the content itself. The leader must not take an observer's
   resources on its word: the observer sends the module digest, the values
   and the resources, and the leader either evaluates again from its own
   verified copy when it has one, or checks the signed digest and that the
   sender is a server of the region (the server certificate). Which of the
   two is the rule is to decide when this is built.
2. **A cache on every server that serves it**, kept by that server; a
   server without the content fetches it or forwards the request.
3. **The same library version** on the observer and the leader, or the
   digests of the evaluated resources differ; a server refuses to evaluate
   for a leader that reports another version, and forwards instead.
4. **The install facts come from the leader** (the namespace, the region,
   the version): the observer asks for them with the request it prepares,
   so a lagging state can't change the result.

What it gives: the fetching, verifying and evaluating of many modules, the
install forms of the UI and the plans of large stacks leave the leader; only
the apply stays. What it does not change: every write still goes through the
leader, and an observer never serves a consistent read.

The interfaces of 12.2 already allow it (the `Fetcher`, `Store` and
`Releases` of a host need not be on the same server); nothing in the core
has to know.

### 12.8 The audit module: a base in a registry, on the internal bus when embedded

The maintainer's direction (2026-11-15); the details below are a proposal
and nothing of it is built.

- **The base of audit is a module of the global registry** (`norca/audit`,
  a name not taken yet). Until 2026-12-01 it was to be embedded in the
  binary as `builtin/audit`; Rigger has no built-in modules since (7.1), so
  the base is published, signed and locked as any module. A stack imports it
  like any module, next to its other modules, and wires it with values and
  outputs.
- **Audit is declared, not wired** (the maintainer, 2026-11-15: the first
  sketch read like direct JetStream events, technical and not declarative).
  The author says **what** is audited, in the words of Norca, in a
  resource file of its own, **`<name>.audit.hcl`** (decided by the
  maintainer, 2026-11-15), one declaration per file like every other
  resource (section 4.5):

  ```hcl
  # shop.audit.hcl
  audit "shop" {
    namespaces = [rigger.namespace]
    record     = ["job", "secret", "variable", "acl"]   # kinds of resources
    actions    = ["create", "update", "delete"]
    keep       = "90d"
    readers    = ["shop-auditor"]                       # ACL roles that may read the trail
  }
  ```

  It is a resource of a module: it takes `enabled`, `for_each` and
  expressions as the others do, it is part of the release, planned, applied
  and pruned with it, and any module may carry one for what it installs.
  The module `norca/audit` is the base these declarations stand on; a stack
  imports it once.

  Subjects, streams, consumers, JetStream domains, accounts, tokens and
  inboxes appear nowhere in what an author writes: the module derives them,
  and they may change without a stack changing. The same holds for reading:
  a reader asks for the records of a resource, a person or a time span, not
  for a consumer of a stream.
- **A record, not an event.** What the trail holds is a record with fixed
  fields: when, who (the accessor of the token or the workload identity),
  which action, which resource (kind, namespace, name), the outcome, the
  Raft index. Today's events don't carry all of it (who made a change is
  only in the admin events and in the audit of the secret store), so the
  full record needs work in norca and belongs to the integration; until
  then the module can only give what the events hold.
- **"Base"** means the common part every audit trail needs: what is
  recorded, how long it is kept, who may read it. What a product adds (a
  store of its own, reports, forwarding) is another module that takes the
  outputs of the base.
- **Where the changes come from depends on how Rigger runs**, not on the module
  or its values:

| Way to run | How the module gets the changes |
| --- | --- |
| standalone program | from outside, through a leaf node: the listener, a `cdc` policy with `leaf = true`, a token, a NATS that attaches (the steps in `examples/stack/platform/AUDIT.md`) |
| embedded in the server (phase 7) | it **sits on the internal bus**: the server gives it the changes directly; no leaf listener, no token and no NATS in between |

- **The core still imports nothing of Norca** (12.1): the attachment to the
  bus is a port of the host. The server implements it over its system bus;
  the standalone host has no such port, and the module then takes the leaf
  node way. The module sees which way it has from the install facts
  (a fact the host adds when this is built: `ClusterInfo` has no features
  since 2026-12-01).
- **The rules of change data capture hold in both ways**: one way only, the
  reader can neither overload the bus nor write to it, job events stay
  redacted, and what a reader gets is bounded by its rights.

To decide when this gets a phase: the names of the attributes and of the
fields of a record (the ones above only show the form); what exactly the
base module holds once the declarations are resources; the place of the
kind in the order of applies (section 5); what the standalone program does
with an `audit` resource while the server does not know the kind (a kind
the releases don't know is refused today); where the trail is stored and
for how
long (the event streams keep 72 hours by default), who may read it, and how
it meets the two postponed plans in norca (the history stream of the server
roles plan, the operator audit records of the OpenTelemetry plan).

## 13. Repositories and how we develop

### 13.1 How the deployer takes packs today, and stacks later

Checked in norca-deployer (`doc/packs.md`, `doc/gitops.md`,
`doc/how-apply-works.md`). It installs packs in two ways, both on `apply`:

| Today | From | How |
| --- | --- | --- |
| `packs.deploy` | **local files:** the entries and their values are written in the plan file; the pack comes from a registry of the cluster (git, OCI, a directory on the servers, built-in) | the server renders; a marker file per release decides "unchanged" |
| `packs.gitops` bindings | **a repository:** a pack directory in a Git repository (Forgejo, Gitea, GitHub, GitLab; branch or ref, subpath) | fetched into memory, optionally only from a signed commit or tag, uploaded to the cluster, deployed; also on a push through the webhook daemon, and once with `gitops run` |

Rigger keeps both ways, with one stack schema:

| Later | From | Form in the plan |
| --- | --- | --- |
| a stack in the plan | local file | a `rigger` section with the content of a `stack.hcl` (registries, trust, modules, values) |
| a stack directory | local files | `rigger { stack = "./stacks/platform" }`: a directory next to the plan, with its own modules, values file and lock |
| a stack from a repository | a Git repository, or the global registry | a binding as today: provider, URL, branch or ref, subpath, `verify` keys, webhook; or `source = "acme/data-platform"` with a version |

- The same stack can be applied by the deployer and by `rigger` alone; the
  deployer adds nothing to the language.
- What the binding gives today stays: fetch into memory, signed commit or
  tag, deploy on push, the description of the source in the revision.
- These three forms are decided (question 10).
- "Unchanged" comes from the releases of the cluster (section 9.3), so the
  marker files of the deployer go, and a changed ref or a removed entry is
  seen (both are missed today).
- Until the server embeds Rigger, the development clone of the deployer runs
  the stack through the standalone `rigger`; afterwards it sends the stack to
  the server (question 12).

| Repository (local) | Content | Later |
| --- | --- | --- |
| `norca-rig` | the library, the `rigger` CLI, this design, the documentation site in `doc/` (Hugo, Hextra) | stays its own repository; norca and the deployer import the library |
| `norca-rigger-registry` | modules converted from the packs, examples, tests, CI scripts | merged into norca-registry |
| `norca-global-registry` | the global registry (section 7.3): namespaces, keys, generated entries, the checks; `github.com/bacanoo-io/norca-global-registry` | filled from phase 6 on |
| `norca-rigger-deployer` | the deployer with a `rigger:` section next to `packs:`; during development it runs the stack through the standalone `rigger` | merged into norca-deployer, in the form the final decision gives (question 12) |

- The two development repositories are **local clones** of norca-registry and
  norca-deployer under the other name, with the work on a branch (`rigger`).
  They share history with the originals, so the later merge is an ordinary
  branch merge (fetch from the local clone, review, merge), and upstream
  changes can be pulled in meanwhile. The originals are not touched.
- In the registry clone the modules live in `modules/` next to `packs/`, so
  both can be checked in one tree until the packs go.
- The global registry repository comes after the first modules are published
  (section 7.3).
- Rigger is tested against a Norca built from `main`: a dev agent for the unit
  of work, the lab for a stack (a new lab case when the first stack exists).
- Go path of the library and license (decided, question 9):
  `github.com/bacanoo-io/norca/rigger`, MPL-2.0. The code is written new: nothing is copied from the
  pack manager (parts of which descend from nomad-pack), so Rigger starts with
  its own history and notices only.

### 13.2 The documentation site

`doc/` in this repository is a Hugo site on the **Hextra** theme, set up as
norca-doc is (Hextra as a Hugo module, `hugo.yaml`, `content/docs/`), so the
two sites look and are built alike. It holds the user documentation of Rigger:
writing a module, the language, file names, stacks, registries and the
global registry, signing and trust, the CLI, the library interface. The
design stays in `design/` and is not published there, as with norca.

## 14. From packs to modules

- Converted by hand, one pack at a time, simplest first (redis, test-app,
  rustfs), the heavy ones last (nats, consul, traefik, loadbalancer-operator).
- `rigger convert pack <dir>` does the mechanical part: `metadata.hcl` and
  `variables.hcl` almost unchanged, every template file renamed without its
  `.tpl` with the template left as a comment. The template logic is rewritten
  by a person.
- A converted module is accepted when, for every example of the pack, the job
  it produces equals the job the pack renders (compared as parsed jobs, not as
  text). The registry's `check-packs.sh` already renders every example; the
  same list drives the comparison.
- What this conversion must prove is in question 2.
- Every pack is converted, and Norca has no pack manager left (step 4.10),
  so `rigger convert pack` was removed on 2026-11-25.

### 14.1 What the conversion on paper showed (phase 0, 2026-11-18)

**redis** (the built-in pack 0.2.1 of norca) is converted whole:
`examples/registry/modules/redis`. Its job file was decoded with Norca's
decoder through `DecodeJob` (with and without persistence): the job is the
one the pack renders. **nats** (norca-registry, pack 0.7.0: 63 variables, a
527-line job template, 154 lines of helpers) was gone through construct by
construct against `examples/registry/modules/nats`, which shows the hard
parts in a smaller module.

| In the packs | In Rigger | Section 4 as it is |
| --- | --- | --- |
| `[[ if ]]` around an attribute (`region` when set, `static` when the port is not 0, `host_network`, `args` with persistence) | `x = cond ? v : null`: a null attribute is left out (checked with the decoder for `config`) | covers |
| `[[ if ]]` around a block (`ephemeral_disk`, `volume`, `volume_mount`, `artifact`, `separate`, `disruption`, a service, the metrics task) | `dynamic "x" { for_each = cond ? [1] : [] }`; about 14 in nats | covers, verbosely |
| the driver switch: `image` and `ports` for docker, `command` for exec | conditional attributes of `config`, null where they do not apply | covers |
| helpers (`nats.location` six times over the packs, `nats.port`, `nats.list`, `nats.permissions`, `nats.userpass`) | locals, a library child module (`lib/placement`), `natsconf` (the escaping that `nats.list` worked around is the encoder's) | covers |
| `namespace` and `region` variables in every pack | the release's: `rigger.namespace`, `rigger.region` (section 6.4) | covers; the variables go |
| the checks of `nats.validate` (11 `fail`) | `one_of` (driver, storage, auth_mode), `unique_by` (users), `min` (count), six `rule` blocks | covers (section 6.2 confirmed) |
| the options of a choice in `ui` only (redis `mode`, `network_mode`) | `validation { one_of }`; the form takes the options from it, `ui` keeps their labels | new rule: a value outside the options was accepted before |
| `secret { path, item }` of a variable written into a Variable item (redis password) | a `sensitive` variable taken by the item | refined in section 6.3 |
| `nomadVar` items at run time (TLS material, `client_token`) | `variable_ref()` | missing: added to section 4.2 |
| `nomadSecret` items at run time, failing when missing, trimmed | `secret_ref(..., { trim, quote })` | covers |
| `nomadService` routes without the own allocation | `service_addresses(..., { exclude_self })` | covers; the encoder must take a list that mixes known items and the runtime list (the own route first) |
| `auth_mode = "nkey"`: a Variable item split and looped over at run time; `"config"`: an item inserted as raw configuration | a task template written by hand for that part, appended to the encoded one: `data = "${natsconf(local.config)}\n${local.auth}"`, where `local.auth` is a heredoc with `{{ }}` and install-time `${}` (NATS takes top-level blocks in any order) | covers (section 4.2: a task template may still be written by hand) |
| `extra_config` indented by 10 | appended after the encoded configuration, no indentation | covers |
| `meta "pack.name"` as the default job name; `printf "nomad/jobs/%s"` | `rigger.release`, `coalesce()` | covers |
| `outputs.tpl` with `if` and `range` | a heredoc output with `%{ if }`, `%{ for }` | covers |
| `job [[ var "job_name" ]]`: the ID from a variable | the label is the module's name; the ID is `id` | was wrong in the examples: section 4.5 now says it |

What the packs do wrong, which the conversion keeps (to render the same job)
and a module version of its own then fixes: redis `mode`, `service_tags` and
`extra_env` change nothing in the job, the password goes into the Variable
but Redis does not read it, and the path of the Variable ignores `job_name`.
Two of them are of a kind `rigger module validate` finds by itself: **a variable
that no expression of the module reads is a warning.**

Fixed in redis 0.4.0 (2026-11-25), in `examples/`, in the built-in module
(removed 2026-12-01, 7.1) and in norca-registry. The module is one server: `mode` and `count` are gone
(a count above one gave unrelated servers behind one name), the job
registers a service with `service_tags` and passes `extra_env`, Redis
requires the password (a configuration file of the task, read from the
Variable when the task starts), the Variable is at `nomad/jobs/<job_name>`,
and persistence writes to a host volume. Version 0.3.0, with the faults,
was never published. The rows of the table above that name `mode` and
`args` describe that version; the null attribute the tests look at is now
`to` of the port in host mode.

Result for phase 0: the language of section 4 holds for both packs. Added:
`variable_ref()`, the `id` of a job, a sensitive variable as the input of a
secret item, `one_of` as the source of a form's options, the warning on an
unused variable, and the encoder's lists with runtime parts. The examples
follow (`id` on every job; a Variable in Norca's format, `items { }`). Parsing
every file of `examples/` and every `hcl` block of this design found one more
fault of the drafts: a block written on one line takes one argument only
(`validation { min = 1, integer = true }` is not HCL); they are written out.

Rendering the examples through Norca's decoder and checking the jobs with
the server's `/v1/validate/job` (phase 1, 2026-11-18) corrected the drafts
once more: `disruption` is a block of a group with a string limit (`"1"`,
`"25%"`); the native service provider checks `tcp` and `http` only (a
`script` check needs Consul), so postgres checks `tcp` as its pack does;
`PGHOST` takes the host without the port; and `coalesce()` skips empty
strings as authors expect from other HCL tools (the HCL standard library's
skips nulls only). The secret lookup of a task template is `norcaSecret`
since 2026-11-14 (`nomadSecret` stays as an alias).

## 15. Phases

| Phase | Content | Result |
| --- | --- | --- |
| 0 | Spikes: decode a `job` block through a host-supplied decoder (question 4); apply evaluated resources through today's release API; convert redis and nats by hand on paper; the host interfaces of section 12 written down as Go | the language of section 4 and the library interface confirmed or corrected |
| 1 | Library core behind the library interface: load, schemas, variables with validation and rules, evaluation, `module validate/render/test`, `fmt`; local sources only; the CLI as its first host | modules can be written and tested |
| 2 | Releases: `install`, `stack plan/apply/status/destroy`, dependencies, digests, prune; against a dev agent | a stack runs on a cluster |
| 3 | Registries: git, directory, built-in, versions and tags, cache, lock; `norca-rigger-registry` with the first converted modules | versions and reproducible installs |
| 4 | Supply chain: digest, sign, verify, trust, bundle, OCI | air-gapped and signed |
| 5 | The rest of the modules converted; lab case; `norca-rigger-deployer` with the `rigger:` section | parity with the packs of today |
| 6 | The global registry repository: namespaces, keys, generated entries, the checks of entries and of stacks; publish workflow; icons in the UI | public catalog |
| 7 | Into the products: the server embeds the library (server-side evaluation of modules and stacks, install form), `DecodeJob` moves into norca's `jobspec2` and the copy in `cli/internal/jobspec2` is deleted (question 4), `norca rigger` commands, the deployer and registry branches merged, the pack manager removed once the lab is rewritten; the plan: `norca/design/rigger-integration.md` | one package manager |

Phase 0 is done (2026-11-18): the ports of section 12.2 as Go, `rigger.New`
with functional options, the log as a tree (section 9.5), the `rigger` program
as the first host, `DecodeJob` and the job decoder (question 4), the release
API spike (section 12.2), and redis and nats on paper (section 14.1).

Phase 1 so far: load and schemas, values with validation and rules,
`module validate` (which renders the example values); evaluation (facts,
locals and child modules in the order of their references, checks, the
module's functions, runtime references resolved where they land, resources
with `enabled`/`for_each`/`count`, hooks, sensitive values, outputs) through
`Engine.Evaluate`; `natsconf`; and `module render` with Norca's job decoder.
`module test`; `fmt`; the warning on an unused variable in `module validate`;
and the encoders `jsonencode`, `yamlencode`, `tomlencode`, `natsconf`, all
Rigger's own: an object's attributes by name, every string double-quoted and
escaped, a runtime value quoted for where it sits, the addresses of
`service_addresses()` as the last items of an inline list (so that an empty
catalog still gives a list). `yamlencode` writes block style, `tomlencode`
the values of a table before its subtables and a list of objects as an
array of tables; JSON and YAML keep null, NATS and TOML leave it out. Phase 1
is done but for a schema per resource kind (other kinds than jobs are the
value of their block as JSON until their kind is implemented).

Phase 2 as built (2026-11-18), checked against a dev agent
(`make integration`):

- **A stack** is `stack.hcl` (one `rigger` block with `name`, `region`,
  `namespace`; `module` blocks), `variables.hcl`, `locals.hcl`,
  `outputs.hcl`, `secrets.hcl`, `values/*.vars.hcl` and its own modules
  under `modules/`; other files are refused (since 2026-12-01 also those
  that are no `.hcl`: the documentation, `README.md`, other `*.md`,
  `CHANGELOG.md`, `LICENSE`, `NOTICE`, `icon.png`, and the directories
  `keys/`, `examples/`, `files/` are taken; before, any such file was
  taken, in the digest; since 2026-12-12 also `parts/`, the local parts,
  and `vendor/`, the modules of sources of a vendored stack; since
  2026-12-13 `regions/`, the values of each region, below). A release is
  the label of a `module` block; its settings are `atomic`, `wait`
  (default true: the next release waits until this one is ready; false for
  one that need not), `timeout`, `max_history`. Locals and releases are
  evaluated in the order of their references and `depends_on`. Phase 2
  takes local sources only.
- **The digest of a release** is the SHA-256 of the module's tree digest
  (over its files and those of its local children, so the open point of
  6.5 is closed), the release, the region, the values (a sensitive value as
  its hash) and the settings. It is recorded in `ValuesHash`; an equal
  digest is `unchanged` and is not applied again.
- **Generated values** (`!generate:<name>` in values and in the items of a
  secret): one secret per stack, `rigger/stacks/<stack>/generated` in the
  stack's namespace, created at the first apply that needs it and the only
  record of them; a generated value is sensitive. The encrypted local copy
  of 12.6 is left out: the cluster's secret store is the source.
- **The other kinds** are mapped by the host onto Norca's API type of the
  kind by its `hcl` tags, else its field names; a `name`, `path` or `id`
  left out is the resource's name, a namespace left out the release's.
- **Commands:** `rigger stack validate|plan|apply|status|destroy`, `rigger install
  <dir> -name`, `rigger release list|status|history|rollback|uninstall`; the
  cluster is that of `NORCA_ADDR` / `NORCA_TOKEN`. `plan` exits with 2 on
  changes; `apply -prune` uninstalls what the stack owns and no longer has;
  `destroy` uninstalls in the reverse order of the stack and keeps the
  secrets.
- Left for later phases: `requires` of modules checked by Rigger (the server
  checks `norca` and `features`), a saved plan (`-out`), the journal of
  12.6. A release targets one region.

Phase 3 as built (2026-11-18):

- **Addresses** (package `source`): `<registry>/<name>` is `modules/<name>`
  of a registry of the stack (`rigger { registry "<name>" { source } }`),
  tagged `<name>/v<version>`; a git address (`<host>/<path>[//<dir>]`,
  `https://`, `file://`, an absolute path) tagged `<dir>/v<version>` or
  `v<version>`; `builtin/<name>` (removed 2026-12-01, 7.1);
  `dir://<path>`. Any other `<a>/<b>` is the
  global registry, refused until phase 6, which resolves it. OCI and
  bundles come with phase 4.
- **Versions** (package `version`, Rigger's own): semver with pre-releases,
  constraints `=`, `!=`, `>`, `>=`, `<`, `<=`, `~>` joined with commas;
  `~> 1.2` is `< 2.0.0`, `~> 1.2.3` is `< 1.3.0`; a pre-release meets only a
  constraint that names one. Since 2026-11-24 (decided by the maintainer;
  bug report of 2026-11-23, L6): an upper bound that keeps a version out
  keeps out its pre-releases too (`>= 1.0.0-rc.1, < 2.0.0` takes
  `1.5.0-beta.1` and not `2.0.0-alpha`; `< 2.0.0-rc.1` is a bound as
  written), and a `!=` that names a pre-release asks for none.
- **The fetcher of the rigger program** keeps a bare mirror of each repository
  and the tree of each commit in the cache (`RIGGER_CACHE_DIR`, else the
  user's cache directory), through go-git (no `git` program; written
  "through the `git` program" until 2026-12-01, which was the plan of
  phase 3, not what was built); the tree of the whole
  repository is fetched, so that a child module of the same repository
  (`../lib/placement`) is found. The built-in modules were embedded in the
  program (`builtin/redis`) until 2026-12-01 (7.1).
- **The lock file** `rigger.lock.hcl`: per source the version, the constraint,
  the repository and path, the tag, its commit and the tree digest.
  `rigger stack sync` writes it, keeping a locked version that still meets the
  constraint unless `-upgrade`; every other command loads the modules of
  sources as it records them and refuses a source missing from it, a
  version that no longer meets the constraint, a moved tag and content of
  another digest. The revision records the address and the tag of the
  module (`Pack.Source`, `Pack.Ref`).
- `norca-rigger-registry` (next to this repository, a clone of norca-registry
  with the work on the branch `rigger`) held redis, nats, postgres and
  lib/placement, tagged, with `scripts/check-modules.sh` for its CI; phase 5
  converted every pack (below).

Phase 4 as built (2026-11-18), signatures and trust:

- **Keys and statements** (package `sign`): ECDSA P-256 keys in the format
  of cosign (the private key encrypted with scrypt and nacl/secretbox under
  `RIGGER_KEY_PASSWORD`), key IDs and the simple signing payload as Norca's
  admission computes and reads them. `rigger key generate|sign|verify`.
- **Where a signature lives:** in the module, under `.rigger-signatures/`, one
  file per key. A hidden directory is outside the tree digest, so the
  signature goes with the module from every source (git, a directory, a
  bundle) without changing what it signs; it is committed before the tag.
- **Trust:** `trust { registry, require_signature, public_keys }` in the
  `rigger` block of a stack, the rule of a registry or, without `registry`,
  the default. Checked at `sync` and at every load from the lock; the lock
  records the signers, which must still sign. The request of a release carries the
  signatures (`Pack.Signatures`), so the admission of the server checks
  them against its `trusted_keys` (checked against a dev agent).
- A tag whose version is not the version of the module's metadata is
  refused.
- **Bundles** (`rigger bundle create|inspect|import`): a reproducible archive
  (sorted entries, no times, owners or modes of the machine) of the modules
  of a stack from git sources as its lock pins them: a manifest with
  source, version, tag, commit, digest and signers, and the files of the
  directories of each module and its children, signatures included. An
  import checks each digest (of a module, or of the stack of a part) and
  writes a tree for each module into the cache, apart from the full trees;
  the fetcher takes the one of the locked repository, commit, directory and
  digest when the repository can't be reached. A bundle is therefore not an address of
  its own: the lock file says what to install, the bundle only brings it.
  Directories need no bundle.
- **OCI** (`oci://<host>/<repository>`): a module version is an OCI image
  manifest of the artifact type `application/vnd.norca.rigger.module.v1`,
  tagged with the version, with one layer: the tar.gz of the directories of
  the module and its children, signatures included (so a signature is not
  a cosign artifact of its own but goes with the module, as in git), and
  the module's name, version, path and tree digest as annotations. The lock
  records the manifest digest in place of a commit, so a tag pushed again
  is refused. `rigger module publish [dir] -to oci://...` pushes, as the git
  way publishes: it validates the module, inside a git repository it pushes
  the commit of HEAD (changes that are not committed are refused), outside
  one the files on disk (and without the git program, with a warning inside
  a repository), and it never moves a tag (the same content again
  changes nothing). The layer leaves out the names that start with a dot, as
  the tree digest does, but for `.rigger-signatures`. It signs nothing:
  `-key` with `-to` is refused (`rigger key sign` signs before). The client is
  Rigger's own over the distribution API: anonymous, or Basic and Bearer with
  the credentials its host gives by the host of the registry; http for
  localhost only. Since 2026-11-22 (review, RIG-44 and RIG-46) the library
  reads no credential of the environment: the rigger program gives those of
  `rigger login` (a file by host) or of `RIGGER_OCI_*` and `RIGGER_GIT_*`,
  each for the one host its `_HOST` names, over https only, for git and OCI
  alike. The credentials of docker's configuration are left for later
  (8.4).

Phases 1 to 4 touch only `norca-rig`. Nothing of norca, the deployer or the
registry changes before phase 5 (clones) and phase 7 (the real merge).

Phase 5 as built (2026-11-18):

- **`rigger convert pack <dir> -out <dir> [-examples <dir>]`** (removed on
  2026-11-25, section 14) did the
  mechanical part of section 14: the `module` block from `app` and `pack`;
  the variables without `namespace` and `region`, their checks as Rigger takes
  them (`item_min_length` and `item_pattern` in an `item` block, the
  `options` of the form as `one_of`, `item_options` as `one_of` of the
  attributes of the items); the examples as `examples/<name>.vars.hcl`;
  every template kept as the comment of the file it becomes.
- **Every pack of norca-registry is a module** of norca-rigger-registry
  (branch `rigger`, tagged `<module>/v<version>`): consul, forgejo,
  loadbalancer-operator, mtls-gateway, nats, nodescaler-operator,
  norca-acme, norca-dns, norca-provider, openobserve, otel-collector,
  postgres, rustfs, seaweedfs, seaweedfs-csi and traefik. The earlier
  smaller nats and postgres are kept as `nats-demo` and `postgres-demo`;
  the full ones are versions 2.0.0 and 0.4.0, after the tags of the
  demonstrations.
- **The acceptance of section 14 is a script**, `compare-packs.sh` of the
  registry: for the defaults and every example, the module renders the
  jobs, ACL policies, object kinds and admission policies of the pack,
  compared as parsed resources (the pack's resource files go through rigger in
  a module of their own, so both pass the same decoders). All 85 cases
  match. `check-modules-server.sh` sends every rendered job (104) to
  `/v1/validate/job` of a server; all pass.
- What the conversion showed about the language, and changed in it:
  - A null attribute is now left out of a job at every depth, not only in
    `config`: a typed field refused null, and a null duration made the
    decoder panic. The dynamic blocks of a job are expanded before, so an
    attribute of their content is evaluated with its iterator.
  - An object given where a block without labels is taken is that block:
    the `env` of a `secret` block, with names the module computes.
  - `rigger module validate` evaluates the defaults too when every variable
    has one; it evaluated the examples only.
  - `strlen` is among the functions (the rules of a pack used it).
  - **Object kinds and objects are decoded by Norca's parser.** The value
    of a block mapped by field names lost the order of labelled blocks
    (the columns of a kind) and did not map `rule` blocks onto `Rules`; a
    kind did not apply. A host may decode some kinds from the block written
    as HCL in the order of the module (`host.ResourceDecoder`); the rigger
    program decodes kinds and objects with a copy of norca's
    `resourcespec/object.go`, compared by `check-copy` like jobspec2, until
    phase 7.
  - The rules of an ACL policy are a `rules` block written as the text
    (4.5), the JSON Schema of a kind `jsonencode({ ... })`; the comparison
    with the packs takes rules as tokens and schemas as JSON. Configuration
    files of tasks (the HCL of Consul, NATS, the YAML of Traefik and the
    collector) are still text built line by line, to render the pack's text
    line for line: written with blocks and encoders they would differ in
    text, not in meaning, which is for a version of each module of its own.
  - Flush heredocs are indented for reading only where no line starts with
    a `%{~ }` directive: such configuration files are built from lists of
    lines (`join("\n", concat(...))`), which keeps them line for line.
  - A file named by its block's label (4.5) and a resource named by a
    `name` attribute where Norca names it otherwise (a kind's `Kind`, a
    policy's name).
- **`norca-rigger-deployer`** (a clone of norca-deployer, branch `rigger`) has
  the `rigger:` section of 13.1: a stack directory or `stack_hcl`, values
  files, variables, `prune`, the rigger program. `apply` runs `rigger stack
  apply` after the packs against the cluster's API served on a local port,
  each request sent to the first server through `norca operator api`;
  checked against a dev agent (install, unchanged, destroy).
- The lab case of a stack is not written yet: norca-lab runs on the
  Hyper-V host (`run-tests.ps1`, the elevated labrunner), and a case needs
  rigger built for Windows next to the deployer and the registry reached from
  there.
- Decided 2026-11-24: a variable that a rule reads is used (14.1). Its
  value decides whether the module evaluates, as a gate the installer must
  set does (`consul_license_accepted`, `allow_single_datacenter`); until
  then such a gate was reported as unused. The price: a variable that a
  rule validates and nothing else reads is no longer found.

Phase 6 as built (2026-11-18), the global registry:

- **The format is the package `index`** of the library: the entries of
  7.3 as JSON, one file per module or stack with its versions in ascending
  order (version, repository, path, tag, commit, tree digest, signatures as
  key ID and signature, `requires`, icon digest, for a stack the modules
  its lock pins, the day it was listed); `namespaces/<ns>.json` with the
  owner and the repositories, each of a layout (`registry`: modules in
  `modules/<name>`, stacks in `stacks/<name>`, tags `<name>/v<version>`;
  `module`: one module or stack at the root, tags `v<version>`). A
  repository of a namespace is read over https: a host and a path, as
  `github.com/acme/rigger-modules` (or with `https://`; `http://` only for a
  host of this machine, a test or a lab); no ssh address, local path, user
  or query (since 2026-12-01, review R60). A version of an entry names one
  of the repositories of its namespace; `rigger index check` refuses
  another. Readers of an index take what it names: an index the indexer
  did not check (a private one, a test) may name any repository;
  `keys/<ns>/*.pub`; `advisories.json` (kind, namespace, name, version,
  level `warning` or `blocked`, reason, and the decision of a block).
  The files may grow (since 2026-12-01, review R13): each says its format
  in a field `format`, absent for format 1, which is how format 1 is
  written. A reader (the program, the servers) ignores a field it does not
  know of the format it reads, and refuses a file of a newer format, file by
  file: a catalog leaves such an entry out and reports it, and only an
  install of that entry fails. The indexer (`rigger index update|check`),
  which writes the files, refuses unknown fields, so a field is added to the
  format by a rigger that knows it. A field nobody may misread is added
  within the format; a change a reader of the format would misread is a new
  format. Riggers before this rule refuse every unknown field: a new field
  is written only when no reader of the index is older. An entry keeps only the signature: the signed
  statement is that of 8.1 and is built again from the digest, the name and
  the version (`sign.Statement`).
- **`<namespace>/<name>` resolves through the global registry** when the
  stack names no registry of that name: by default
  `github.com/bacanoo-io/norca-global-registry`, mirrored into the cache
  like a git source and read at its default branch; `RIGGER_GLOBAL_REGISTRY`
  names another (a git address, or a directory read as it is). A blocked
  version is not offered and a lock file that names it fails with the
  reason; the module is fetched from its author's repository at the listed
  commit, and refused unless its name and tree digest are the listed ones
  and a key of its namespace signs it (whatever the trust of the stack
  says, which may add keys). The lock file records the author's repository
  and commit, so a bundle carries the module like a git source; without
  the registry (a machine without a network) such a module is taken by its
  lock entry, with the keys the trust of the stack names. Warnings are
  shown by `rigger stack sync` and `plan`.
- **The registry repository is kept by rigger itself.** `rigger index update`
  lists, per namespace, the tags of its repositories that are not listed
  yet: each one validated (a module with its examples rendered, a stack
  with its value files and the modules its lock pins), its metadata naming
  the name and version of the tag, signed by a key of the namespace, not
  blocked; a tag that fails stays out with its reason, a listed tag that
  moved is reported. `rigger index check` checks every file, and with
  `-base <revision>` that a change only adds (no listed version or advisory
  changed or removed) and every added version against its source; without
  it, every version. `-replace url=path` reads a repository from a clone.
  The workflows of `norca-global-registry` run them: `check.yml` on every
  pull request and push and weekly in full, `update.yml` every hour, which
  commits what passed; issue forms ask for a namespace and report a
  version.
- **Publishing:** `rigger module publish [dir] -key <key>` (without `-to`)
  validates the module, signs its tree digest, commits the signature and
  tags the version (`<name>/v<version>`, `v<version>` at the root of a
  repository); `rigger stack publish [dir] -key <key>` does the same for a
  stack, validated with its lock file. A tag is never made twice, and a
  module with changes not committed is refused. Nothing is pushed.
  Since 2026-11-24 (bug report of 2026-11-23, C1, C5): what is validated,
  signed and tagged is the module **as the commit of HEAD has it**, read as
  a registry reads the tree of the tag, not the files on disk (git may have
  them otherwise: `core.autocrlf`, a file it ignores). Changes not
  committed in a child module refuse the publish too; a module that is
  valid on disk and not in its commit is refused; the commit of the
  signature may differ from the signed commit only in `.rigger-signatures`;
  a signature that could not be committed is taken back. `rigger key sign`
  still signs the files on disk.
- **Stacks in a registry (7.5):** a stack with `metadata.hcl` (a `stack`
  block with the name of its `rigger` block and a version) is published; its
  own modules and their children lie in its `modules/`, and its tree digest
  covers its directory with the lock file. `rigger key sign|verify` take it
  like a module. The stack commands but `sync` and `publish` take the
  source of a published stack instead of a directory, with `-version`.
  A stack of the global registry uses only modules of the global registry
  and its own; `rigger index` resolves them from the checkout it
  works on, so a stack and the modules it pins are checked together.
- **Parts:** a local stack takes a published stack as a part, `stack
  "<part>" { source, version, values, depends_on }`, one level (a published
  stack has none). The lock file records the part as a `stack` block (its
  version, source, commit, digest and signers), the modules of the part come
  from the part's own lock file. The releases of a part are named
  `<part>-<release>`, its generated values `<part>-<name>` (a validation
  refuses a stack that generates such a name itself: the two would share one
  value; decided 2026-12-01); it runs in the
  region of the stack and in its namespace unless the part names one. Its
  secrets and generated values live in the namespace it runs in, as when it
  is applied on its own: a part that names its own namespace keeps them in
  `rigger/stacks/<stack namespace>/<stack>/generated` of that namespace,
  since two stacks of one name in two namespaces may each have a part there
  (decided 2026-12-01; `host.Secret` and `Secrets.Read` name the
  namespace). A value of such a part that is not there yet is read where it
  was kept before, as `<part>-<name>` of the stack's own namespace, and the
  next apply carries it over. A secret belongs to the stack that created it
  (`host.Secret.Owner`; in Norca the label `rigger.stack` of the secret): a
  plan refuses a secret another stack owns and names it, and adopt does not
  take a secret over (a person hands one over by changing the label); a
  secret without an owner, as one made by hand, is used as it is. A
  release of the stack reads its outputs as `stack.<part>.<output>` and
  waits for all its releases, and the releases of the part wait for what
  the part reads.
- **Local parts** (2026-12-12): a part may also have a local source,
  `part "<part>" { source = "./parts/<part>" }` (a `stack` block until
  2026-12-15), read with the stack from the same root and never fetched: it has no version (a version on a local
  source is refused), lies inside the root, has no lock entry and is
  listed in no bundle. It follows the rules of a published stack but for
  its source: its own modules and their children lie in its `modules/`,
  and it has no parts of any source. Until 2026-12-16 it took only local
  modules; since then its own lock file pins its modules of sources, which
  a bundle lists and vendoring copies into its `modules/vendor/`. Its modules count
  against the limits of the load of the stack. The archive of the stack
  carries the part and its modules, also a part outside the stack
  directory; the digest of the stack covers only the files of its
  directory, so a part outside it is not in the digest (vendoring refuses
  such a part).
- **Vendoring** (2026-12-12, `Engine.VendorStack`; the command `rigger
  stack vendor [dir]`, 2026-12-13): a synced stack becomes one whose every
  module and part is local, so that it loads and evaluates without a
  fetcher. The stack is loaded as `LoadStack` loads it, its lock file resolving
  and fetching the modules and parts of sources, and the files of its
  directory are written out with them: a module of a source of the stack
  in `vendor/modules/<slug>/`, a published part in `parts/<part>/`, and a
  module of a source of a part in `<part stack dir>/modules/vendor/<slug>/`
  (decided 2026-12-12: a vendored part is a local part, which carries its
  modules in its own `modules/`). `<slug>` is `<source>@<version>` with
  every rune outside `[A-Za-z0-9._-]` replaced by `_`; under it the files
  keep their paths in the repository they came from, so the paths between
  a module and its children hold. The `source` of each block is rewritten
  to the new directory and its `version` removed; a source two blocks name
  is copied once. The lock files and every file or directory whose name
  starts with a dot are left out. Refused: a local module or part outside
  the stack directory, a stack with a `metadata.hcl` (a published stack is
  not a configuration package, and its own modules must lie in its
  `modules/`), and a file vendoring would write over with another content
  (a stale `vendor/`, two sources of one slug, a published part over a
  local `parts/<part>/`). Vendoring a vendored stack changes nothing. The
  command writes the files over those of the stack directory, removes the
  lock file, which pins nothing any more, and prints a line for each
  source it vendored.
- **Values per region** (2026-12-13): one stack serves every region, and
  `regions/<region>.vars.hcl` holds what differs in a region: the values of
  variables, as a file of `values/` has them. A plan of a stack in a region
  (that of its `rigger` block, else the region of the engine: of the
  servers that run it, or of the cluster the program talks to) takes the
  file of that region, if there is one; its values go over the defaults of
  the variables and under the values of the run, variable by variable. A
  region without a file takes none; a variable the file names that the
  stack does not declare is an error naming the file and the variable. The
  file is found by the exact name of the region (`EU.vars.hcl` is the file
  of `EU`, never of `eu`, also on a file system that ignores case), and
  `regions/global.vars.hcl` is the file of `global`. `regions/` holds those
  files and nothing else: any other entry, a subdirectory, or a name that
  is no region is a load error that names it; files whose name starts with
  a dot are left out, as everywhere. A plan reads no file of another
  region, but `rigger stack validate` (and so `publish` and a registry)
  checks each file of `regions/` of the stack and of each part alone
  against its variables, so that the values of the run, or those the stack
  gives a part, do not hide a wrong value of a region, and
  then evaluates the stack in each region of `regions/` with its file. The
  digest of the stack covers `regions/`; the digest of a release covers
  the values it was rendered with, the revision records the values given
  to it. The plan names the file it took (`StackPlan.RegionFile`, the line
  `Region values:` of `rigger stack plan`). A module has the same:
  `regions/<region>.vars.hcl` of the module, the region of its install
  (`Install.Region`, in a stack the region of the stack), over the
  defaults of its variables and under the values of its release;
  `rigger module validate` and `publish` check each file in its region.
  A local module or part of a stack is a module or stack like any other
  here; the modules a module calls from its `modules.hcl` take only the
  values their parent gives them. The program, like the servers, plans a
  stack that names no region in the region it talks to (`--region`, else
  `NORCA_REGION`, else the region of the agent), so its plan and the
  digests of its releases are those of the servers of that region.
- **The namespace `norca`** lists `norca-rigger-registry`. Its signing key is
  for the maintainers to make (`rigger key generate -out norca`, the public
  half into `keys/norca/`); until then the update lists nothing of it:
  every tag of the registry validates and is reported as not signed.
  Checked on a copy with a key of its own: nats 2.0.0 signed, listed, and
  installed by a stack from `norca/nats` through the registry.
  Done 2026-11-24: the maintainers made the key, the modules of
  norca-registry are signed and tagged, and the global registry lists 18
  of them (all but redis, which waited for its version 0.4.0). A stack
  with `norca/nats` and `norca/traefik` syncs from it.
- Not in this phase: icons in the user interface (phase 7, in norca); the
  user configuration of registries (`rigger registry add`), `rigger login` and
  credentials of OCI registries; a registry stack used by name of a
  registry block (`<registry>/<name>`) works for parts only.

## 16. Open questions for the maintainer

1. **Names.** Decided by the maintainer (2026-11-15): the package is a
   *module*, the tool is *rigger*. The official repository is the global
   registry of section 7.3: users' modules, and stacks that build on it.
2. **How strict is "no templates"?** Decided by the maintainer (2026-11-15):
   **the template syntax of HCL itself is allowed** (`${}`, `%{ if }`,
   `%{ for }` in heredocs and in files read with `templatefile()`). What goes
   is Go templates. Encoders stay the preferred way for configuration that is
   data (section 4.3).
3. **Version units.** Decided by the maintainer (2026-11-15): **per-module
   (and per-stack) versions and tags only**; no versions of a whole registry.
   A tested set of module versions is a published stack with its lock.
4. **The `job` block.** This draft gives the decoding to the host (section
   12.2): the core has no Norca dependency, the CLI's host package links
   Norca's job decoder, the server uses its own. Open is only whether that
   decoder can take install-time values from outside as it is, or needs a
   small change in norca when the server embeds Rigger (phase 7). The
   alternative, a decoder of Rigger's own against the API structs, is a second
   job language to keep in step and is not recommended.
   **Answered by the spike (2026-11-17): not as it is; a small change is
   enough.** `jobspec2.ParseWithConfig` takes text and takes values only for
   `variable` blocks of the same file, and it turns an unknown namespace
   such as `rigger.release` silently into the text `"${rigger.release}"`. An
   exported entry point of about 25 lines that runs the decoding of
   `jobspec2` with a context from outside,
   `DecodeJob(block *hcl.Block, ctx *hcl.EvalContext) (*api.Job, hcl.Diagnostics)`,
   decodes a job file of a module correctly: values of `var`, `local` and
   `rigger`, a function of Rigger, a `dynamic` block, and the runtime references
   `${attr.kernel.name}`, `${node.class}` and `${NOMAD_ALLOC_DIR}` passed
   through. It changes nothing for the callers of today.
   **Decided by the maintainer (2026-11-17): the change goes into norca in
   phase 7; until then it is part of this repository.** `cli/internal/jobspec2`
   holds the non-test files of norca's `jobspec2`, unchanged, and Rigger's
   `DecodeJob` next to them (`SOURCE.md` names the norca commit);
   `cli/norcaapi` builds the `JobDecoder` on it. `make check-copy` fails when
   the copy differs from the norca checkout. In phase 7 `DecodeJob` moves
   into norca and the copy is deleted. The rigger program imports norca for
   this (the CLI module only, never the core): the main module of norca
   for `jobspec2`, its `api` module for the HTTP client, with norca's own
   replacements repeated in `cli/go.mod`.
   **Confirmed (2026-11-18):** `DecodeJob` is exported from norca's
   `jobspec2`, Norca uses it for its own package management, and Rigger imports
   it from there (`norca/design/rigger-integration.md`, step 4.1).
5. **Keyless signing.** Decided (2026-11-15): **keys first**; Sigstore later
   as a second signer type.
6. **Reading the cluster** during evaluation (`data` blocks). Decided
   (2026-11-15): **not in the first version**; evaluation stays a function
   of the module, the values and the install facts.
7. **Extensions outside the binary.** Decided (2026-11-15): **compile-time
   registration only**; no plugin protocol now.
8. **Icon format.** Decided (2026-11-15): **PNG 64x64 only.**
9. **Go path and license** of the library. Decided (2026-11-15):
   `github.com/bacanoo-io/norca/rigger`, MPL-2.0.
10. **Stack and deployer.** Decided (2026-11-15): the deployer works from
    local files and from repositories today (checked, section 13.1), and Rigger
    in the deployer keeps both, in the three forms of section 13.1 with one
    stack schema: a stack written in the plan, a stack directory next to the
    plan, a stack from a repository or the global registry.
11. **Where the first evaluation runs for the UI.** Until the server embeds
    Rigger, the UI install form can only install packs. Is that acceptable for
    the development period?
12. **Standalone, embedded, or both** (decided at the end, with both built):
    does the external `rigger` stay as a full program with its local data
    (section 12.6), become a thin client of the server, or go? And does the
    deployer send its `rigger:` section to the server, or run it through the
    standalone program?
    **Decided by the maintainer (2026-11-18): both stay.** The server
    evaluates stacks as well as modules; the norca binary gets `norca rigger`
    commands and norca-rig keeps the `rigger` program, both the same command
    package; Norca uses Rigger's fetcher; the pack manager runs beside Rigger until
    the tests of norca-lab are rewritten. The plan of phase 7 is
    `norca/design/rigger-integration.md`.
13. **Stacks inside stacks.** Decided by the maintainer (2026-11-15): **one
    level.** A local stack may take registry stacks as parts (section 7.5);
    a stack published in a registry uses modules only and includes no other
    stack. `rigger stack validate` and `publish` refuse a registry stack with a
    `stack` part, and a part of a local stack that itself has parts.
14. **What the global registry holds.** Decided (2026-11-15): **entries**
    that point to the authors' repositories, as the OpenTofu registry, plus
    the tree digest and the signature of every version. The code of the
    modules is not copied into it.
15. **Bad versions in the global registry.** Decided (2026-11-15), following
    the OpenTofu policy: (a) removal only in the four exceptional cases, with
    a recorded decision; (b) one list of advisories and blocked versions with
    reasons next to the entries; (c) getting listed through an issue form
    and a review.

Open after 2026-11-18: question 11 (a consequence of the development
order); question 12 is decided.
Without a phase yet: evaluation on an observer, apply on the leader (section
12.7); the audit base module, which sits on the internal bus once Rigger is
embedded (section 12.8).
