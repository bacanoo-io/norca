# Rigger

Facts for agents working on Rigger, in `rigger/` of the norca repository
(github.com/bacanoo-io/norca-rig before 2026-11-21). Procedures live in skills; the
design lives in `design/rigger-design.md` of this directory (with
`design/rig-integration.md` of the repository root, the embedding into Norca) and is the source
of truth, so this file points to it instead of repeating it.

## The project

- Rigger is the package manager of Norca: a Go library (the core) and the `rigger`
  program, its first host; the Norca servers embed the library as their
  second (`norca/norca/rigger_*.go`, `norca rigger`). The examples of the
  language are in `examples/`: every module there loads, validates, renders
  with each of its example value files and passes its own tests, and the
  stacks validate with each of their value files, with the decoders and the
  kinds of Norca (`cli/norcaapi/examples_test.go`). A change of an example
  module or stack writes its signatures and lock files again with
  `make examples` (`examples/README.md`). The generated examples of
  `rigger generate examples` are files of `cli/internal/examplesgen`.
- Rules of the work: Rigger is written from scratch and no code is copied
  from the pack manager (which is removed); the library has an interface a
  host takes in (section 12 of the design).
- Layout and wiring: section 12.1 of the design. Hexagonal architecture
  (ports in `host/` and `source/`), manual constructor injection, no DI
  library. Two Go modules: the core at the root, which imports nothing of
  Norca, and the standalone program in `cli/`, joined by `go.work`.
- Rules the core keeps because a server embeds it: section 12.4 (no global
  state, no environment or working directory, nothing outside the module
  reachable from a module, limits set by the host).
- **No code from source that is not open** (set by the maintainer,
  2026-11-18): nothing is taken over directly from code under the Business
  Source License (Terraform since 1.6, Nomad since 1.7, Vault, Consul) or any
  other license that is not open source, neither copied nor closely
  rewritten. Names of functions and their behaviour may be like those of
  other tools (`coalesce`, `length`); their implementation is Rigger's own, or
  comes from an open-source dependency (go-cty: MIT, hcl: MPL-2.0). Code
  from Norca and from Nomad before its license change is MPL-2.0 and keeps
  its headers. `make check-licenses` fails on a dependency or a file under
  the Business Source License; a new dependency is checked by hand too.
- Go path and license: `github.com/bacanoo-io/norca/rigger`, MPL-2.0.
- hcl/v2 and go-cty come from the forks of the organization
  (`github.com/bacanoo-io/hcl/v2`, `github.com/bacanoo-io/go-cty`), named by a
  `replace` in every module that builds a decoder, Norca's included, at the
  same versions: Rigger's evaluation needs `hcl.EvalContext.UndefinedVariable`,
  which upstream hcl does not have (the fork carries it on v2.25.0, branch
  `norca`), and another hcl in Rigger would break Norca's decoder when the
  server embeds Rigger (design 12.2).
- Build in Claude's Linux VM: `source ../.tools/go-env.sh` first (Go 1.27.3
  built from source, modules from the Windows module cache, `GOSUMDB=off`),
  then the targets of the Makefile. golangci-lint v2.15.0 is installed into
  `~/go/bin` from the module cache with `go install`.
- `make integration` runs the tests tagged `integration` against a running
  agent (`NORCA_ADDR`, default 127.0.0.1:4646). In the VM: build norca from
  `../norca` with `CGO_ENABLED=1 go build -o ~/bin/norca .` (the
  build cache carries it over a few calls), then start
  `~/bin/norca agent -dev -bind 127.0.0.1` in the background and run the
  tests in the same call: a process does not outlive the call. The same
  agent checks rendered jobs: `PUT /v1/validate/job` with `{"Job": <spec>}`
  from `rigger module render`; the decoder accepts jobs the server refuses.
- Runtime values (`runtime_env`, `secret_ref`, `service_address`, a runtime
  reference in a job) are placeholders of package `runref`; the job decoder
  of the host resolves them where they land (design 4.2). Template functions
  of Norca: `norcaSecret` (`nomadSecret` is an alias), `nomadVar`,
  `nomadService`, environment `NORCA_*`.
- Jobs, object kinds and objects are decoded by norca's own modules
  `norca/jobspec2` (`DecodeJob`) and `norca/helper/resourcespec`; the CLI
  module imports them, `norca/api` and `norca/helper/externalspec` through
  `replace` lines to their paths in this repository (`../../norca/...`),
  never the norca program module.
- Logging (design 9.5): a `*slog.Logger`, always the `Context` variants;
  each operation is an `oplog` span (`oplog.Start` / `Span.End`), so the
  log is a tree. An error is returned, not logged on the way up.
- New Go files start with the SPDX header of Norca
  (`SPDX-FileCopyrightText: 2026 Norca contributors`,
  `SPDX-License-Identifier: MPL-2.0`).

## Go development

Before any Go coding, review, debugging, troubleshooting, or setup task, load the `samber/cc-skills-golang@golang-how-to` skill first — it routes to whichever other Go skills the task needs.

## Required Go skills

The following Go skills from `samber/cc-skills-golang` MUST always be applied when working on this project. Load them at the start of every Go-related task, regardless of whether the user explicitly mentions them.

- `samber/cc-skills-golang@golang-code-style`
- `samber/cc-skills-golang@golang-data-structures`
- `samber/cc-skills-golang@golang-design-patterns`
- `samber/cc-skills-golang@golang-documentation`
- `samber/cc-skills-golang@golang-error-handling`
- `samber/cc-skills-golang@golang-modernize`
- `samber/cc-skills-golang@golang-naming`
- `samber/cc-skills-golang@golang-safety`
- `samber/cc-skills-golang@golang-security`
- `samber/cc-skills-golang@golang-testing`
- `samber/cc-skills-golang@golang-troubleshooting`
- `samber/cc-skills-golang@golang-context`
- `samber/cc-skills-golang@golang-concurrency`
- `samber/cc-skills-golang@golang-structs-interfaces`
- `samber/cc-skills-golang@golang-lint`
