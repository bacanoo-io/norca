<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Template Gate Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A `service_address()` / `service_addresses()` call in the data of a task template may carry lookup
options: the Rigger job decoder adds a `service_lookup` block to the task as a gate (no reference to it), and
the template keeps its dynamic `nomadService`, filtered as the gate is.

**Architecture:** Rigger only. `internal/eval` records whether a part came from a `service_ref` and the new
`wait` option; `runref` decides whether a template part has a gate and writes the datacenter and tag filters
into the `nomadService` range; the job decoder (`cli/norcaapi`) adds the gate block to the task. No Norca
change: an unreferenced `service_lookup` is valid and its hook waits before `template` renders.

**Tech Stack:** Go 1.27, cty/HCL (Rigger eval), consul-template functions in the rendered template
(`regexMatch`, `contains`).

**Spec:** `norca/design/service-lookups.md`, section 15 (the addendum, approved by the maintainer
2026-12-06), on top of sections 6 and 7.

## Global Constraints

- Branch `feat/service-lookups` in `E:/orchestrate/wt/norca-svclookup`; Rigger modules: `rigger/` and
  `rigger/cli/` (separate `go.mod`s). Run with `go.exe` in Git Bash.
- Gate rule: a part from a `service_ref` gates unless the call gives `wait = false`; a part from a service
  name gates only when the call gives `min`, `timeout`, `datacenters` or `tag`.
- `wait` is a bool option of both functions. `wait = false` together with a `min` or `timeout` given in the
  same call is an error. `wait = false` in a job attribute (env, args, config) is an error: a job attribute
  always waits.
- A namespace other than the job's stays refused in a template (today's errors and wording unchanged).
- The gate block carries service, namespace, datacenters, tag, min, timeout and exclude_self of the part;
  never scheme, port or separator (they shape addresses the gate does not give).
- Template filters: datacenters as `regexMatch "^(?:p1|p2)$" .Datacenter` where each pattern is
  `regexp.QuoteMeta` with `\*` turned into `.*` (the `go-glob` semantics of the lookup: `*` only); tag as
  `.Tags | contains "<tag>"`. Both inside the existing `range nomadService`, in the template's delimiters.
- Commits: `git commit -s` is added by the hook; messages end with
  `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`; stage files by name, never `git add -A`.
- Use the Go skills (cc-skills-golang, golang-how-to first).

## Review Focus

- A `service_ref` with `min > 1` (the nats reference) in a template renders, with a gate of that min:
  today it fails.
- A plain name with `exclude_self` and no options (the nats module's own routes) gets no gate: a gate would
  stop every member of a new cluster.
- A gate and a job-attribute lookup of the same service and options in one task share one block
  (`AddServiceLookup` label), and two renders give the same label.
- `service_address()` (KindService, the first instance) with a datacenter or tag filter gives the first
  matching instance, not the first instance.
- Custom template delimiters (`left_delimiter`/`right_delimiter`) apply to the new filter actions.

---

### Task 1: `wait` option and the reference mark (eval + runref fields)

**Files:**
- Modify: `rigger/runref/runref.go` (Part fields)
- Modify: `rigger/internal/eval/funcs_module.go` (serviceFunc, fromServiceRef, option text)
- Test: `rigger/internal/eval/funcs_service_test.go`

**Interfaces:**
- Produces: `runref.Part.FromRef bool` (json `"fr,omitempty"`): the part names the service of a
  `service_ref`. `runref.Part.NoWait bool` (json `"nw,omitempty"`): the call gave `wait = false`.

- [ ] **Step 1: Write the failing tests** in `funcs_service_test.go`, `TestServiceFunctions_Wait`, table cases
  (decode the returned placeholder with the existing helper the file uses):
  - `service_addresses("db", { wait = false })` → part with `NoWait: true`, `FromRef: false`.
  - `service_addresses(ref)` where `ref = service_ref("db")` → `FromRef: true`.
  - `service_address(ref, { wait = false })` → `FromRef: true, NoWait: true`.
  - `service_addresses("db", { wait = false, min = 2 })` → error containing
    `wait = false leaves the wait out; min and timeout are for the wait`.
  - same with `timeout = "1m"` → same error.
  - `service_addresses(ref_with_min_3, { wait = false })` → no error (the reference's min is not the call's).
  - `service_addresses("db", { wait = "no" })` → the unknown/invalid option error that lists
    `wait (a bool)` among the options.
- [ ] **Step 2: Run** `cd rigger && go.exe test ./internal/eval/ -run 'TestServiceFunctions_Wait' -count=1`
  Expected: FAIL (unknown option `wait`, fields missing).
- [ ] **Step 3: Implement.** Add the two fields to `Part` with doc comments. In `serviceFunc`: accept
  `wait` (cty.Bool) for both functions (`p.NoWait = v.False()`), note whether `min` or `timeout` were given
  in this call, and after the options return the error above when `NoWait` and one of them was given. Add
  `wait (a bool)` to the known-options text. `fromServiceRef` sets `p.FromRef = true`.
- [ ] **Step 4: Run** the eval tests: `go.exe test ./internal/eval/ -count=1` → PASS.
- [ ] **Step 5: Commit** `rigger: service_address(es) take wait = false and mark a service_ref part`.

### Task 2: the gate in runref and the job decoder

**Files:**
- Modify: `rigger/runref/runref.go` (templateLookup, ResolveIn KindService, services, new Gate, filters)
- Modify: `rigger/cli/norcaapi/jobdecoder.go` (placeTemplates, taskLookups.lookup)
- Test: `rigger/runref/runref_test.go`, `rigger/cli/norcaapi/jobdecoder_test.go`

**Interfaces:**
- Consumes: `Part.FromRef`, `Part.NoWait` (Task 1).
- Produces: `func (p Part) Gate() (LookupSpec, bool)`: for KindService/KindServices, true when
  `!p.NoWait && (p.FromRef || p.Min != 0 || p.Timeout != "" || len(p.Datacenters) > 0 || p.Tag != "")`;
  the spec is `LookupSpec()` with Scheme, Separator and NoPort cleared.

- [ ] **Step 1: Write the failing runref tests.**
  - Replace the four option cases of `TestPart_ResolveIn_LookupOptionsInTemplate` (min, datacenters, tag,
    timeout) with no-error cases; keep the namespace cases and their errors as they are.
  - `TestPart_Gate`: table over Gate(): plain name no options → false; plain name `ExcludeSelf` → false;
    `Min: 3` → true with `Min 3`; `FromRef` → true, Min 0; `FromRef, NoWait` → false; `Scheme`/`Sep`/`NoPort`
    set with `Min: 2` → spec has them empty; a KindEnv part → false.
  - `TestPart_ResolveIn_TemplateFilters`: KindServices with `Datacenters: {"dc-1","eu-*"}` renders
    `regexMatch "^(?:dc\-1|eu\-.*)$" .Datacenter` inside the range (exact QuoteMeta output: write the
    expected string from `regexp.QuoteMeta`); with `Tag: "v2"` renders `.Tags | contains "v2"`; with both,
    both conditions; with custom delimiters `[[ ]]` the actions use them; KindService with a tag renders the
    first matching instance only (a `$first`-style guard, no `index . 0`).
- [ ] **Step 2: Run** `cd rigger && go.exe test ./runref/ -count=1` → FAIL.
- [ ] **Step 3: Implement runref.** `templateLookup` keeps only the namespace refusals. Add `Gate()`.
  Write the filters as conditions inside the range for both kinds; KindService uses a range with a guard so
  the first matching instance is written. Without filters the output for today's inputs is byte-identical
  (existing golden tests must still pass unchanged).
- [ ] **Step 4: Write the failing decoder tests** in `jobdecoder_test.go`:
  - `TestEncodeJob_TemplateGate`: a template with `service_addresses` part `{Name: "api", FromRef: true,
    Min: 2}` → the task has one `ServiceLookups` entry (service `api`, min 2, no scheme/port/separator) and
    the template data has no `${service.`; a part with `NoWait` → no lookup; a plain-name part with
    `ExcludeSelf` → no lookup.
  - `TestEncodeJob_TemplateGateShared`: the same service and options in a template and in `env` (without
    scheme) → one lookup block, its label stable across two encodes.
  - `TestEncodeJob_ServiceLookupErrors` gains: a job-attribute part with `NoWait` → error containing
    `wait = false is for a task template; a job attribute always waits`.
  - The region of a reference in a template is checked as today (existing test stays green).
- [ ] **Step 5: Implement the decoder.** Factor the `LookupSpec` → `api.ServiceLookup` conversion out of
  `taskLookups.lookup` into one helper used by both; in `placeTemplates`, after `checkRegion`, when
  `p.Gate()` is true add the block with `task.AddServiceLookup` (label ignored). `taskLookups.lookup`
  refuses `p.NoWait`.
- [ ] **Step 6: Run** `cd rigger && go.exe test ./... -count=1` and `cd rigger/cli && go.exe test ./... -count=1`
  → PASS; `go.exe vet` on both.
- [ ] **Step 7: Check by render:** build `rigger/cli/cmd/rigger`, render a module whose template uses
  `templatefile(..., { api = service_addresses(var.api) })` with a `service_ref` of `min = 2` → the job has
  the gate block and the template the dynamic range; note the output in the report.
- [ ] **Step 8: Commit** `rigger: a lookup option in a task template adds a gate to the task`.

### Task 3: design and documentation

**Files:**
- Modify: `rigger/design/rigger-design.md` (the "Service lookups" paragraph: template bullet; the function
  table row: `wait`)
- Modify: `rigger/STATUS.md` if it lists the service-lookup features
- Modify (doc repo `E:/orchestrate/wt/doc-svclookup`, branch `docs/service-lookups`):
  `content/docs/features/service-discovery/lookups.md` (a "In a Rigger module" subsection under "Lookup or
  template?"), the Rigger pages that list the options of `service_address(es)`
  (`expressions-and-functions.md`, `writing-a-stack.md`, `troubleshooting.md` where they say the options
  are refused in a template)

- [ ] **Step 1:** Rigger design: in a task template the options add a gate (rule of the spec), filters,
  `wait = false`; the error for `wait = false` in a job attribute.
- [ ] **Step 2:** Doc "In a Rigger module": the three modes with HCL examples taken from the spec section 15
  and the maintainer's example (a worker with `args` + `join`; Prometheus with `locals` + `yamlencode`
  and `wait = false`; nginx with `templatefile` + a `service_ref` gate); "use `join`, not `%{ for }`, over
  addresses in a template file" with the two outputs; health difference between the gate and the list.
- [ ] **Step 3:** Fix every doc sentence that says min/datacenters/tag/timeout are refused in a template
  (`grep -rn "refused" content/docs/rigger content/docs/features/service-discovery`).
- [ ] **Step 4: Verify:** hugo v0.167.0 in Docker with `--minify --panicOnWarning`, then
  `python scripts/check-links.py public /norca-doc/` → 0 broken internal links.
- [ ] **Step 5: Commit** both repos (`rigger: design of the template gate`, `docs: service lookups in a
  Rigger module: a gate for a template`).
