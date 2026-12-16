# State of Rigger

2026-12-03: keys of the built-in Consul KV of Norca (`<name>.kv.hcl`, a
`kv_entry "<key>"` block labelled with the key: `value` or `value_base64`,
`namespace`, `path`, `backend` auto|bus|variables, `flags`, `create_only`;
a `key` attribute for the copies of `for_each` or `count`) are the kind
`kv-entry` (design 5), right after the Variables in the order of the
servers. The evaluation gives the value as `value_base64` and refuses a
sensitive value (the value is stored in the key and in the revisions); the
servers check the key, the backend and its limits.

2026-12-03: CSI volumes (`<name>.volume.hcl`, a `volume` block in the format
of `norca volume register`, registered and never created, their `secrets`
write-only and always secrets of the release), the scheduler configuration
(`<name>.scheduler.hcl`, a `scheduler_config` block without a label) and the
autopilot configuration (`<name>.autopilot.hcl`, `autopilot_config`) are
kinds (design 5). The two configurations come first in the order of the
servers and are owned in part: the fields their blocks set. A volume comes
after the Variables and before the jobs. Norca decodes the volume file with
its own parser in `helper/resourcespec` (`ParseCSIVolume`), whose parity
with `norca volume register` a test of Norca's command package checks.

2026-12-03: network policies (`<name>.network.hcl`, a `network_policy` block in
the format of `norca network-policy apply`), admin network policies
(`<name>.admin-network.hcl`, `admin_network_policy`, as `-admin` reads them)
and service intentions (`<name>.intention.hcl`, `intention`, named by their
key) are kinds, applied after the ACL kinds and before the Variables (design
5). The parsers of the network policy files moved from Norca's command
package to `helper/resourcespec`, which Rigger imports.

2026-12-03: node pools are a kind (`<name>.pool.hcl`, a `node_pool` block in
the format of `norca node pool apply`), applied after the quotas and before
the namespaces (design 5); the built-in pools `all` and `default` are
refused, and a pool with nodes or jobs is not deleted (the servers refuse
it).

2026-12-03: three new kinds, ACL roles (`<name>.role.hcl`, `role` block),
ACL auth methods (`<name>.auth.hcl`, `auth_method`) and ACL binding rules
(`<name>.binding.hcl`, `binding_rule`), applied by the servers after the
ACL policies (design 5). The `oidc_client_secret` of an auth method is always
a secret of the release, never stored by it; a binding rule is named by its
content. The secrets of an apply request are by kind and name
(`host.SecretsKey`).

2026-12-01, a review of the fixes found more (engine, hosts, servers); what
changed holds over what is below. The generated values of a part that
names its own namespace are kept in
`rigger/stacks/<stack namespace>/<stack>/generated` there (one kept in
the namespace of the stack before is read there and carried over by the
next apply), and a secret
belongs to the stack that created it (in Norca the label `rigger.stack`):
a plan refuses a secret of another stack, and adopt does not take one
over. The servers do not report a batch or sysbatch job of a release that
ran (dead, stopped or collected) as drift, so a plan does not run it again.
A plan with a token that may only read shows a change it may not write as
`not checked: the token may not write <kind>` and exits with 2, not 1.
`Engine.ApplyStack` refuses a plan the servers would refuse a change of
before it writes anything, so does an apply of a stack on the servers
(409), and the operation of the servers keeps their warnings. `--adopt`
takes over a release only where the plan takes it over, and the resources
of other releases only where the plan lists them.

2026-12-01: the limits of the review of 2026-11-28 are fixed (R3, R5, R6,
R8, R48 to R53); what changed holds over what is below. An evaluation
counts its steps (`Limits.Steps`, 1,000,000; on the servers
`rigger.evaluation_max_steps`): each call of a function, each value an
argument or an operand of `==` and `!=` holds, each item a function
returns or a splat iterates over, each item a for expression
iterates over as many steps as its body has nodes, and for
`setproduct`, `format`, `formatlist` and `indent` what they would make,
before they make it; its time is looked at with each step, inside one
expression too, and with each item of a for expression. A for expression where a constant is read is refused. A
number of more than 1000 digits is an error where it is computed. A load
parses at most one token for each 16 bytes of the module bound, and a
symbolic link in a directory on disk is refused. What the steps do not
bound (the work inside one step over a large value, the length of
strings, the memory and the stack of the process) is listed in design
12.4; the servers of Norca bound the memory and the stack by evaluating
the plans of each operation in a process of their own (4.6d-2, 2026-12-01:
`norca rigger-evaluate`, `rigger.evaluation_max_memory` and
`rigger.evaluation_max_time`), and report it at `GET /v1/rigger/info`
(4.6d-3, 2026-12-02). A
required module's version and `when`, two outputs or checks of one name,
two lock entries of one source are errors of the load; `var["a"]` is a
use of `a`. A module takes any file under `examples/` and `tests/`; a
stack refuses a file that is neither its own, nor documentation, nor in
its directories.

2026-12-01: Rigger has no built-in modules (the maintainer's decision): the
package `builtin` with its redis, the source `builtin/<name>`, `rigger search
--registry builtin` and the built-in modules of the servers are removed. A
module comes from a registry, git, OCI, a bundle or a directory;
`builtin/<name>` is refused with an error that names the registry form
(redis is `norca/redis` of the global registry).

2026-11-28: every step of norca's `design/rig-integration.md` is done
(4.0 to 4.10): Rigger is embedded in the Norca servers (hosts, the release
API, registries on the server, evaluation on the server, `norca rigger`,
the catalog and the install form of the web UI), the deployer and
norca-registry use it, the lab runs stacks (`cases/*/stack` of
norca-lab), and the pack manager is removed. The modules of
norca-registry are signed and listed in the global registry. What changed
holds over what is below; the paragraphs below are the state of their
day. The mirror of a git repository is bounded too (`MirrorBytes`: what
one clone or fetch writes, 4 GiB in the program, 1 GiB on a server), and
the error of a limit names the setting of the host that raises it.

2026-11-21: Rig is renamed Rigger and moved into `rigger/` of the norca
repository with its history (step 4.0 of norca's `design/rig-integration.md`,
phase 7). Nothing else changed; the state below is that of 2026-11-18.

2026-11-22: the findings of the review of 2026-11-22 are fixed; what
changed holds over what is below. A credential of the rigger program goes
to its host only: `rigger login`, or `RIGGER_OCI_*` and `RIGGER_GIT_*`
with their `_HOST`. The owner of a release is a field (the namespace and
name of a stack), and `-adopt` takes one over. The servers fetch only from
registered sources and bundles, with credentials that go with the right to
read their Variable. Hidden paths are no content of a module. A plan
checks `required_version` and `requires { module }`. Archives, syntax,
values, loads and evaluations are bounded; what those bounds can't hold (a
stack overflow, the memory of the process) is held by the process of
its own the servers of Norca evaluate in (4.6d).

2026-11-24: the findings of the bug report of 2026-11-23 are fixed, all
55. The last three were decided by the maintainer on 2026-11-24: an upper
bound of a constraint keeps out the pre-releases of its version; a release
that was installed and is disabled since stays installed, and the plan
warns when the stack has another version of its module; the program reads
`RIGGER_VAR_<name>`, and a name that is no variable is a warning. The
servers of Norca set their own limits of a fetched commit (1 GiB a tree,
128 MiB a file, 100,000 files; the `rigger` block of the server). The
stacks of `examples/` are stacks of today with lock files a real sync
wrote, and tests keep them so (`make examples` writes the lock files and
the signatures again after a change of an example module). What changed
holds over what is below.
- Sources: an address carries no credentials; the cache serves a locked
  version only when the source can't be reached (not after a refusal); the
  global registry fails closed when its index is reached and can't be
  read; a tree extracted of a commit, the tags of an OCI repository, the
  tokens a client keeps and the parameters of a key file are bounded; an
  OCI registry elsewhere can't lead the client to this machine.
- Language: a version is strict semver; an advisory holds for its version
  however it is written; a second `validation`, `ui`, `secret`, `item`,
  `attribute` or `registry` block is an error; `local["a"]` is a reference,
  and a bare `local` / `module` reads every other value; blocks with the
  same labels are an error; a runtime value that is a whole encoded string
  is quoted everywhere; the encoders write no exponent, escape by format
  and refuse an infinite number; `templatefile` returns a string.
- Engine: `ValidateStack` keeps the time limit; a sync fills every release
  and part of a shared source, records where it fetched, and counts the
  modules; an archive leaves out every name that starts with a dot;
  `-adopt` takes over only what the plan showed.
- Program: `module publish` and `stack publish` sign the commit of HEAD;
  `-var` reads its value by the type of the variable; the registry
  commands end with their context; `index check` compares the description,
  category, keywords and license too; lock files, formatted files, index
  entries and the credentials file are written by a rename.

2026-11-18. Phases 1 to 4 and 6 of the design (`design/rigger-design.md`,
section 15) are done, and phase 5 but for its lab case: modules load,
validate, evaluate and are tested; stacks are planned and applied as
releases on a Norca cluster through today's release API; modules come from
git registries, OCI registries, directories, the global registry or the
program itself, in versions a lock file pins; modules are signed, a stack
trusts keys, and bundles carry a stack's modules to a machine without a
network. Every pack of norca-registry is a module of norca-rigger-registry
that renders what the pack renders, and norca-rigger-deployer applies a stack.
The global registry lists signed modules and stacks by namespace, Rigger
installs from it, and rigger itself keeps it (`rigger index`); stacks are
published and taken as parts of other stacks. Next: the lab run of phase 5,
then phase 7, which changes norca.

## What works

| Area | State |
| --- | --- |
| Library interface (design 12) | `rigger.New` with functional options; the ports in `host/` (cluster, job decoder, releases as three small interfaces, secrets, store, clock) and `source/`; a `*slog.Logger` wrapped so that the log is a tree of operations (`oplog`) |
| Loading (design 4.5, 7.4) | files classified by name; one resource per file, labelled like the file; limits on module size, file size, parsed tokens, nesting (design 12.4); a symbolic link refused; no for expression in a constant; child modules from local sources inside the root they were loaded from |
| Values (design 6.1, 6.2) | types with optional attributes and defaults; validation (`pattern`, lengths, ranges, `integer`, items, `unique`/`unique_by`, `one_of`, `key_pattern`, `attribute`/`item` blocks); `rule` blocks; sensitive values shown as `(sensitive)`; hints for misspelled names |
| Evaluation (design 4.2) | `rigger.*` facts; locals and child modules in the order of their references; `check`; resources with `enabled`, `for_each`, `count`; outputs; `Engine.Evaluate` returns plain data |
| Jobs | decoded by Norca's own decoder (`DecodeJob` of the module `norca/jobspec2`); meta-arguments and the `hook` block taken off first |
| Runtime values (design 4.2) | `runtime`, `runtime_env`, `secret_ref`, `variable_ref`, `service_address`, `service_addresses` (a name or a `service_ref`; in a job attribute a `service_lookup` block of the task, in a template the `nomadService` range, with a `service_lookup` gate on the task for a `service_ref` or an explicit `wait = true`, `min` or `timeout` (`datacenters` and `tag` of a plain name only filter), left out by `wait = false`), `service_ref` with the variable type `service_ref`, the plan checks of the references (existing service, name taken, datacenters apart; skipped offline) and the runtime references of a job are placeholders (package `runref`); the host writes them as `${...}` in a job's attributes and as `{{ env }}` / `norcaSecret` / `nomadVar` / `nomadService` in task templates, with the delimiters of the template; an encoder escapes them for its format, again inside an outer encoder; the language does not read them: `==`/`!=` whose answer depends on one, and a function parameter that reads its value, refuse one (`internal/runtimeval`, `runtimeParams`); a value from outside, a file and `jsondecode` refuse the characters of a placeholder |
| Secrets (design 6.3) | a sensitive value goes only into an item of a Variable, where it becomes a secret item; anywhere else it is an error |
| Functions | the HCL standard set under the usual names (`coalesce` skips empty strings, `length` counts objects), `issensitive`, `file`, `templatefile` (inside the module only), `image_ref`; the encoders `jsonencode`, `yamlencode`, `tomlencode`, `natsconf` written for Rigger, runtime values quoted where they sit |
| Hooks (design 5) | `hook { on, weight, timeout, delete }`, written by the Norca host as the `pack.hook*` meta keys of today's release API |
| Tests (design 7.4) | `test` blocks of `tests/*.riggertest.hcl`: values in, assertions over `resource.<block>.<name>` (the block as written) and `output.<name>`, or an expected error |
| Stacks (design 6.4, 9) | `stack.hcl` with releases of local modules, values, `depends_on`, `enabled`; plan by digest (unchanged, install, upgrade, remove), apply in dependency order with waiting, prune, status with drift, destroy; generated values (`!generate:`) and secrets created once in the cluster's secret store |
| Sources (design 7, 8.3) | `<registry>/<name>`, `<namespace>/<name>` of the global registry, git addresses, `oci://`, `dir://` (no built-in modules since 2026-12-01: `builtin/<name>` is refused, redis is `norca/redis` of the global registry); versions by tags and constraints (`~> 1.2`); `rigger stack sync [-upgrade]` writes `rigger.lock.hcl`; moved tags and other content refused; a cache of mirrors and trees; git through go-git (no git program; credentials from the host, the rigger program: ssh agent or `RIGGER_GIT_USERNAME`/`RIGGER_GIT_PASSWORD`) |
| Global registry (design 7.3) | package `index` (entries, namespaces, keys, advisories); `<namespace>/<name>` resolved through `github.com/bacanoo-io/norca-global-registry` or `RIGGER_GLOBAL_REGISTRY`: the listed commit, digest and a signature of a key of the namespace required, blocked versions refused, warnings shown by sync and plan; `rigger index update` lists the new tags of the repositories of the namespaces, `rigger index check` checks the files, append-only against a base, and versions against their sources |
| Stacks in a registry (design 7.5) | `metadata.hcl` with a `stack` block; the tree digest of the stack directory; `rigger key sign|verify` of a stack; `rigger stack publish`; the stack commands on a published stack by its source with `-version`; parts (`part "<part>" { source, version, values, depends_on, enabled }`, releases `<part>-<release>`, outputs `stack.<part>.<output>`, a `stack` entry in the lock file) |
| Supply chain (design 8) | `rigger key generate|sign|verify` (cosign-format keys, the statement Norca's admission verifies); signatures in `.rigger-signatures/` of a module; `trust` per registry; signers in the lock; `rigger bundle create|inspect|import`; `oci://` sources and `rigger module publish` |
| Norca host (`cli/norcaapi`) | release API (pack fields, digest in `InputDigest`, owner as a field), secret store, cluster facts (version and region; `requires { norca, features }` of a module is checked by the servers in the dry run of every plan and in the apply, decided 2026-12-01); object kinds, objects, quotas and external services decoded by Norca's parsers (the module `norca/helper/resourcespec`, imported) from the block written as HCL in module order, in the format of `norca object-kind apply`, `norca quota apply` and `norca service apply` (a quota's HCL 1 parser takes no `${` or `%{` in a text), node pools as `norca node pool apply` decodes them, network policies and admin network policies as `norca network-policy apply` does and CSI volumes as `norca volume register` does, with a parser of their own (`ParseCSIVolume`), their secrets taken out before (since 2026-12-03); namespaces, ACL policies, ACL roles, auth methods and binding rules, service intentions (since 2026-12-03), the scheduler and the autopilot configuration (the fields their blocks set, since 2026-12-03), the keys of the Consul KV (their key and their value from `value_base64`, since 2026-12-03), Variables and admission policies mapped onto Norca's API type of the kind by its hcl tags and field names, which read the format of Norca's files of those kinds (a dynamic block of one item where the kind has one block) |
| Conversion (design 14) | done: every pack is a module; `rigger convert pack` removed 2026-11-25 |
| CLI | two programs: `rigger` writes, checks, renders, signs and publishes and changes no cluster (each command of a cluster prints the `norca rigger` command to run and exits with 1); `norca rigger` talks to a cluster, a stack in a directory packed with every source it uses and evaluated and applied by the servers only. `rigger stack sync|validate|vendor|render|publish`, `norca rigger stack plan|apply|status|destroy`, `rigger index update|check`, `rigger module publish [-key | -to oci://]`, `norca rigger install [dir]`, `norca rigger install <name> [-version c] [-registry name]` (a module of a directory sent as files, or the newest version of a module that meets the constraint from a registry the servers synced), `norca rigger release list|status|history|rollback|test|uninstall`; `norca rigger operation status|follow|cancel` (an apply or destroy of a stack); `norca rigger registry list|status|sync|search|select|unselect` (the registries of the servers); `rigger login|logout <host>`; `rigger key generate|sign|verify`; `rigger bundle create|inspect`, `norca rigger bundle import`, `rigger cache import` (a bundle into the cache); `rigger version`; `rigger generate examples` and `rigger operator init` (the generators, in the rigger program only); `rigger search [text] [-registry global|<repository>] [-kind] [-category] [-keyword] [-offset] [-limit] [-json]` and `rigger show <source> [-version c] [-kind] [-readme] [-json]` without a cluster (the registry fetched into the cache; a version fetched and verified as an install does; versions, signers, variables, outputs, the modules of a stack); `rigger fmt [-check]`; `rigger cache clean [-all]` (the trees and layers, or with -all everything; the program removes the index trees it no longer uses and what a killed run left on its own); `rigger module validate [dir]` (files, icon, tests parsed, example values rendered, a warning for a variable that changes nothing); `rigger module render [dir] -f -var -release -namespace -region` (JSON; secret items named, never shown); `rigger module test [dir]`; log as a tree or JSON |

## What is checked

The list is of 2026-11-18: norca-rigger-registry and norca-rigger-deployer
were the branches that became the modules of norca-registry and the Rigger
section of the deployer in step 4.9; the packs they were compared with are
removed.

- The global registry end to end (Go test of the rigger program): a module
  published with a key, listed by `rigger index update`, checked, installed by
  a stack from `<namespace>/<name>`; a warning shown, a block refusing, a
  changed entry refused by the client and by `rigger index check`; a stack
  published over it, listed with the modules its lock pins, and validated
  from the registry by its source. A part of a stack planned with its
  releases, dependencies, generated values and outputs. On a copy of
  norca-rigger-registry with a key of its own: nats 2.0.0 signed, listed, and
  installed through the registry; every other tag validates.
- Every module of `examples/` (web, redis, nats, postgres, the placement
  library) loads, validates and renders with each of its example value
  files, and its own tests pass (`rigger module test`); the Go tests keep it
  so.
- The rendered jobs of those modules pass a Norca server's
  `/v1/validate/job` (dev agent, 2026-11-18).
- norca-rigger-registry: every module of the 16 packs renders the jobs, ACL
  policies, kinds and admission policies of its pack for the defaults and
  every example (85 cases, `scripts/compare-packs.sh`), and all 104
  rendered jobs pass `/v1/validate/job` (`scripts/check-modules-server.sh`).
  The kind of norca-dns applies to a dev agent with its columns in order.
- norca-rigger-deployer: the `rigger:` section applies a stack through the CLI of
  a server against a dev agent (install, unchanged, destroy).
- Against a dev agent (`make integration`): a stack planned, applied,
  unchanged, upgraded, pruned and destroyed; a generated token in the
  secret store and the Variable but never in a revision; runtime references
  in the job as written; one release installed, listed and uninstalled;
  and phase 0's spike of the release API.
- `make vet race lint check-licenses` is clean (2026-12-01), and CI keeps
  it so (`.github/workflows/test.yml`: the tests with `-race`, the tests on
  Windows too, golangci-lint v2.15.0 with `.golangci.yml`, the
  configuration of the Go skills, over both modules). No dependency is under the
  Business Source License: Rigger takes over no code that is not open source.

## What is not there yet

- Phase 1: a schema per resource kind for the kinds the host maps
  (namespaces, ACL policies, admission policies and Variables are the value
  of their block, mapped onto the API type by its hcl tags and field
  names): an attribute of the wrong type is found by the mapping, with no
  position in the module.
- Later: a configuration of registries of the user of the rigger
  program (`rigger registry` works on the registries of the servers),
  credentials read from docker's configuration and from git's credential
  helpers, keyless signing.
- A stack has no `for_each`: a `module` block is one release and a
  `secret` block one secret (decided 2026-11-28).
- A plan does not bind its apply (review 2026-11-28 R33, decided
  2026-12-01): an apply carries no revision the plan saw, and an uninstall
  no owner or revision, so a release another run changed since the plan is
  written over. For now a prune or a destroy takes a release that is gone
  already as done. The check and set on the servers (an expected revision
  on apply, an expected owner and revision on delete, a conflict on a
  mismatch) comes with the global state work.

## Trying it

```shell
make build
bin/rigger module render examples/registry/modules/nats \
    -f examples/registry/modules/nats/examples/cluster-with-users.vars.hcl \
    -release bus
```

The CLI module (`cli/`) builds against the Norca modules of this
repository (`../../norca`, the `replace` directives of `cli/go.mod`), the
core and the CLI joined by `go.work`; see `README.md` and `CLAUDE.md` for
the build.
