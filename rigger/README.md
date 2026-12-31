# Rigger

Rigger is the package manager of Norca. It installs modules (packages written
in typed HCL) and stacks (the modules of a region with their values) into a
Norca cluster, with versions, registries, a lock file, signatures and trust.

**Status:** phases 1 to 7 of the design: modules and stacks are written,
tested, versioned, signed, published to the global registry and installed
into a cluster, and the Norca servers embed the library (norca's
`design/rig-integration.md`, steps 4.0 to 4.10). What works and what is
checked: [STATUS.md](STATUS.md). The design is in
[design/rigger-design.md](design/rigger-design.md); [examples/](examples/) shows
the language.

## Use

Two programs run the commands, each with one purpose. `rigger` is the tool
of an author: it writes, checks, tests, renders, signs and publishes modules
and stacks, and changes no cluster. `norca rigger`, built into norca, talks
to a cluster: plan, apply, status and destroy of a stack, install, releases,
operations, the registries of the cluster and bundle import. It packs a
stack in a directory with every source it uses and sends it to the servers,
which evaluate and apply it; nothing is applied from the machine of the
user. A command of a cluster typed to `rigger` asks the cluster nothing:
it prints the `norca rigger` command to run instead and exits with 1.

```shell
rigger module validate examples/registry/modules/redis
rigger module render examples/registry/modules/redis \
    -f examples/registry/modules/redis/examples/auth.vars.hcl \
    --var memory=512 --release cache --namespace apps --region eu
```

`render` prints the evaluated resources and outputs as JSON; a job is
decoded by Norca's own job decoder. Secret items are named, never shown.

A flag is written `--name` (`-f` is `--values`, `-o` is `--output`); the
one-dash form `-name` is read the same, and flags may come before or after
the arguments. Each command has its help, with examples; the environment
the commands read is a help topic; the shell completes commands and flag
values:

```shell
rigger help stack validate              # or: rigger stack validate --help
rigger help environment                 # RIGGER_VAR_<name>, RIGGER_CACHE_DIR, ...
rigger version                          # version, commit, date, Go, platform (--json)
source <(rigger completion bash)        # also zsh, fish, powershell
```

A stack names its modules by source; `norca/nats` is the module `nats` of
the namespace `norca` of the global registry
([norca-global-registry](https://github.com/bacanoo-io/norca-global-registry)):

```shell
rigger stack sync my-stack          # resolve, fetch, verify, write rigger.lock.hcl
norca rigger stack plan my-stack -f values/dev.vars.hcl
norca rigger stack apply my-stack -f values/dev.vars.hcl
norca rigger stack plan acme/data-platform --version "~> 1.2" -f my.vars.hcl
```

A published stack run by its address has no lock on the side of the user:
`--version` is the pin (an exact version runs that version each time), and
the newest version that meets it is taken. A version of the global registry
is taken only listed and signed by a key of its namespace; one of a git
repository that no key signed is taken with a warning, as a module is.

What a registry offers is listed and shown without a cluster: the program
fetches the registry into its cache, and a module or stack as an install
would fetch and verify it (`--json` for scripts):

```shell
rigger search                                   # the global registry
rigger search nats --kind module --limit 10
rigger search --registry github.com/acme/rigger-modules
rigger search --max-width 0                      # the descriptions whole (default: 60 characters)
rigger show norca/redis                         # versions, signers, variables, outputs
rigger show norca/nats --version "~> 1.2" --readme
rigger show github.com/acme/rigger-modules//modules/web
```

One release of a module, without a stack, comes from a directory or by its
source: the newest version that meets `--version`, verified as a stack's
modules are (a version of the global registry only listed and signed, its
advisories shown as warnings). Rigger has no built-in modules: a module
comes from a registry, git, OCI, a bundle or a directory, and
`builtin/<name>` is refused (redis is `norca/redis` of the global
registry). An argument is a directory when it is there or starts with
`./`, `../` or `/`; else one that reads as a source is a source:

```shell
norca rigger install ./modules/web --name shop -f values.vars.hcl
norca rigger install norca/nats --version "~> 1.2" --name nats --namespace apps
norca rigger install norca/redis --name cache --var memory=512
norca rigger install web --registry acme --name shop     # a registry of the cluster, by the module's name
```

The servers install it: a directory is sent as files, and a module by its
source they fetch only from what they have, a registry of the cluster they
synced (`norca rigger registry sync <name>`; the global one is `global`). A
git or `oci://` address is refused there; register its repository as a
registry, or use the module in a stack, which goes to the servers packed
with every source it uses.

What the program fetches is kept in its cache (`RIGGER_CACHE_DIR`, else
the cache directory of the user): mirrors of repositories, the trees of
the commits and layers used, the index of the global registry, imported
bundles. The program removes on its own the trees of the index it no
longer uses and what a killed run left; `rigger cache clean` removes the
trees and layers too (they are extracted again), `--all` everything:

```shell
rigger cache clean          # keeps the mirrors and the bundles
rigger cache clean --all    # every repository is cloned again
rigger cache import platform.riggerbundle   # the modules of a bundle, for a machine without a network
```

Git repositories are read with go-git, not with the git program, so the
credential helpers of git do not apply. An `ssh://` or `user@host:path`
repository authenticates with the keys of the ssh agent
(`SSH_AUTH_SOCK`) and the known hosts of the user (`SSH_KNOWN_HOSTS`,
else `~/.ssh/known_hosts`), and `~/.ssh/config` gives the host name and
the port of a host alias (`Hostname`, `Port`; nothing else of it applies);
an https repository with the credentials of its host, else anonymously.
A repository on the local file system (`file://` or an absolute path) is
read where it is. The Norca servers use none of the ssh configuration of
their process: they read a repository with the credentials of a registry.

**A credential goes to its host only, over https** (http on localhost),
for git and OCI sources alike: a stack, a lock file or an entry of an
index names hosts others chose. Two places hold them:

```shell
echo "$TOKEN" | rigger login git.example.com --username robot   # kept by host
rigger logout git.example.com
export RIGGER_GIT_HOST=git.example.com RIGGER_GIT_USERNAME=robot RIGGER_GIT_PASSWORD="$TOKEN"
export RIGGER_OCI_HOST=registry.example.com RIGGER_OCI_USERNAME=robot RIGGER_OCI_PASSWORD="$TOKEN"
```

`rigger login` keeps them in `rigger/credentials.json` of the
configuration directory of the user (`RIGGER_CREDENTIALS_FILE` names
another), readable by the user only, and they come first; a login or a
logout holds the lock of `credentials.json.lock` beside it, so two at once
keep both changes. A password in the environment without its `_HOST` is an
error.

`norca rigger stack apply --adopt`, `norca rigger install --adopt` and
`norca rigger release rollback --adopt` take over a release the pack manager
applied or another stack owns (a stack is its namespace and name); without
the flag it is refused. `stack apply` and `install` take over with it the
resources another release owns too, as the job of a release renamed in a
stack that keeps its ID: the plan shows each as "taken over from release
...", and without the flag nothing is applied.

A release that no longer has a namespace deletes it, and so does an
uninstall. When secrets or secret engines are in the namespace, nothing is
changed without `--purge-secrets` (of `norca rigger stack apply`, `stack
destroy`, `install` and `release uninstall`), which deletes them with it. The
plan shows how many go with each namespace. They can't be restored: a
rollback brings the namespace back without them, and never deletes any
itself.

A secret of `secrets.hcl` belongs to the stack that created it: the label
`rigger.stack` of the secret is the namespace and name of the stack. A
plan refuses a secret another stack owns and names that stack, also with
`--adopt`, which takes over releases only. To hand a secret to another
stack, set the label
(`norca secret put -namespace data admin -label rigger.stack=other/site`).
A secret without the label, as one made by hand before the stack, is used
as it is.

Publishing signs a module or stack and tags it in its repository; the
global registry lists the tag once it passes its checks. It commits and
tags with the `git` program, which must be on the PATH (fetching needs no
git program); `module publish --to oci://` needs none (inside a repository
it reads the commit of HEAD with it, without it the files on disk, with a
warning):

```shell
rigger key generate --out acme
rigger module publish modules/redis --key acme.key
git push origin redis/v1.0.0
```

## Generators

The `rigger` program writes projects to start from; `norca rigger` does not
carry these commands. They write files only and need no cluster:

```shell
rigger generate examples                        # rigger-examples/: a registry of your own, modules, stacks
rigger generate examples ~/start --owner acme   # the registry named acme in the stacks (acme/webapp)
rigger operator init db.example.com/Widget      # an operator for the Norca controller SDK
```

`generate examples` writes a registry repository with two modules (one
with every kind of file a module may have), a library module and a
published stack; a stack of one's own that installs from that registry by
its path on disk, with values per environment, trust and a module of its
own; an index of the shape of the global registry; and the Registry object
of a cluster. Every file is commented, and its README has the commands
from `git init` to `stack apply` in their order. Existing files are
overwritten only with `--force`.

## Layout

Two Go modules in one repository (design 12.1):

| Path | Module | Holds |
| --- | --- | --- |
| `/` | `github.com/bacanoo-io/norca/rigger` | the library: package `rigger` (the engine), `host` (the ports a host implements), `source` (the port of a fetcher), `module` (the metadata of a module as plain data), `resource` (evaluated resources and hooks), `runref` (runtime references a host resolves), `oplog` (the log as a tree of operations), `httplog` (what a server sent stays out of the standard log), `sign` (keys, signatures), `version` (semver and constraints), `index` (the format of the global registry), `fetch` (the fetcher of modules: git, OCI, directories, the global registry), `oci` (OCI registries), `bundle` (bundles for a cluster without a network); `internal/lang` loads modules, `internal/eval` evaluates them |
| `cli/` | `github.com/bacanoo-io/norca/rigger/cli` | the `rigger` program, the first host of the library; `command` (the commands, shared with `norca rigger`), `norcaapi` (the ports over Norca, with norca's decoders `norca/jobspec2` and `norca/helper/resourcespec`) |

The library imports nothing of Norca. A host builds the engine from its
adapters:

```go
eng, err := rigger.New(
	rigger.WithCluster(cluster),
	rigger.WithJobDecoder(decoder),
	rigger.WithReleases(releases),
	rigger.WithLogger(logger),
)
```

## Development

Go 1.27 (the version of Norca). From the root of the repository:

```shell
make vet test     # both modules
make race lint    # the race detector, golangci-lint v2
make build        # bin/rigger, with the version, commit and date rigger version prints
```

`go.work` joins the two modules for development. The CLI module builds
against norca's api and decoder modules in this repository (`../norca`).

## License

[MPL-2.0](LICENSE). Every file carries an SPDX header or falls under
[REUSE.toml](REUSE.toml).
