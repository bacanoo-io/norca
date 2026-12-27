// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/module"
	"github.com/bacanoo-io/norca/rigger/oplog"
	"github.com/bacanoo-io/norca/rigger/resource"
	"github.com/bacanoo-io/norca/rigger/source"
)

// Stack is a loaded stack (design 6.4).
type Stack struct {
	s *lang.Stack
	// origin is set for a stack fetched from a source.
	origin *StackOrigin
	// commit is the commit a stack loaded from files was fetched at
	// (SetCommit).
	commit string
	// pkg is the manifest of the package the stack was loaded from
	// (LoadStackFiles).
	pkg *PackageManifest
	// checked are its sources as the load of the package checked them
	// (checkPackage).
	checked []CheckedSource
}

// SetCommit says at which git commit the files of the stack were fetched:
// a client that reads a stack from a repository knows it, and the engine
// can't. The releases of the stack's own modules record it
// (host.ModuleRef.Commit). A published stack has the commit of its origin.
func (s *Stack) SetCommit(commit string) { s.commit = commit }

// sourceCommit is the commit of the files of the stack: of its origin, or
// the one SetCommit named; empty when nobody knows it.
func (s *Stack) sourceCommit() string {
	if s.origin != nil && s.origin.Commit != "" {
		return s.origin.Commit
	}

	return s.commit
}

// Name is the name of the stack, the owner of its releases.
func (s *Stack) Name() string { return s.s.Rigger.Name }

// Region is the region of the stack: the one its rigger block names, else
// the region of the engine that loaded it (WithRegion), else global.
func (s *Stack) Region() string { return eval.StackRegion(s.s) }

// NamedRegion is the region the rigger block of the stack names; empty when
// it names none.
func (s *Stack) NamedRegion() string { return s.s.Rigger.Region }

// Dir is the directory of the stack in the files it was loaded from: "."
// for a stack at their root, whose digest covers every file loaded.
func (s *Stack) Dir() string { return s.s.Dir }

// ValueFiles are the paths of the value files the stack is validated with,
// by rigger stack validate, stack publish and a registry alike:
// values/*.vars.hcl of a stack of one's own and examples/*.vars.hcl of a
// published one (design 7.5). A stack without one is validated without
// values.
func (s *Stack) ValueFiles() []string { return slices.Clone(s.s.ValueFiles) }

// ReadValueFile reads a value file of the stack, such as values/dev.vars.hcl.
func (s *Stack) ReadValueFile(p string) ([]byte, error) { return fs.ReadFile(s.s.FS, p) }

// RegionFiles are the paths of the files of regions/ of the stack
// directory, sorted: regions/<region>.vars.hcl holds the values of the stack
// in one region (RegionValues). The loader refuses any other entry of
// regions/ but a name that starts with a dot, which the digest leaves out;
// a stack without regions/ has none.
func (s *Stack) RegionFiles() []string {
	out := make([]string, 0, len(s.s.Regions))
	for _, region := range s.s.Regions {
		out = append(out, lang.RegionFile(region))
	}

	slices.Sort(out)

	return out
}

// RegionValues are the values of the stack in a region: those of its file
// regions/<region>.vars.hcl, named exactly as the region; nil when the stack
// has none. A plan of the stack in the region takes them over the defaults
// of its variables and under the values of the run (PlanStack).
func (s *Stack) RegionValues(region string) (Values, hcl.Diagnostics) {
	_, values, diags := s.regionValues(region)

	return values, diags
}

// regionValues are the path of the file of a region of the stack and its
// values; an empty path and no values when the stack has none.
func (s *Stack) regionValues(region string) (string, Values, hcl.Diagnostics) {
	file, inputs, diags := eval.RegionValues(s.s.FS, s.s.Regions, region, "")
	if file == "" || diags.HasErrors() {
		return "", nil, diags
	}

	values := make(Values, len(inputs))
	for name, in := range inputs {
		values[name] = Value{Value: in.Value, Range: in.Range}
	}

	return file, values, diags
}

// withRegionValues are values over the values of the file of a region of
// the stack, and the path of that file; values and an empty path when the
// stack has none.
func (s *Stack) withRegionValues(region string, values Values) (string, Values, hcl.Diagnostics) {
	file, regional, diags := s.regionValues(region)
	if file == "" || diags.HasErrors() {
		return "", values, diags
	}

	maps.Copy(regional, values)

	return file, regional, diags
}

// Metadata is the stack block of a published stack (design 7.5); nil for a
// stack without metadata.hcl.
func (s *Stack) Metadata() *module.Metadata {
	if s.s.Metadata == nil {
		return nil
	}

	md := *s.s.Metadata

	return &md
}

// Readme is the README.md of the stack directory.
func (s *Stack) Readme() ([]byte, error) {
	return fs.ReadFile(s.s.FS, "README.md") // FS is the stack directory
}

// Digest is the tree digest of the stack directory (design 7.5): its own
// modules, values and lock file included.
func (s *Stack) Digest() (string, error) { return lang.StackDigest(s.s) }

// Variables returns the variables of the stack in the order of its
// variables.hcl, as Module.Variables describes those of a module.
func (s *Stack) Variables() []module.Variable { return variablesOf(s.s.Vars) }

// Outputs returns the outputs of the stack in the order of its outputs.hcl;
// nothing is evaluated.
func (s *Stack) Outputs() []module.Output { return outputsOf(s.s.Outputs) }

// StackModule is a module block of a stack: the release it makes, its
// source and version constraint as written, and the version the lock file
// pins (empty for a module of the stack's own and for one the lock does not
// pin).
type StackModule struct {
	Release    string `json:"release"`
	Source     string `json:"source"`
	Constraint string `json:"constraint,omitempty"`
	Version    string `json:"version,omitempty"`
}

// Modules returns the module blocks of the stack in the order of its
// releases.
func (s *Stack) Modules() []StackModule {
	out := make([]StackModule, 0, len(s.s.Releases))

	for _, r := range s.s.Releases {
		m := StackModule{Release: r.Name, Source: r.Source, Constraint: r.Version}
		if r.Locked != nil {
			m.Version = r.Locked.Version
		}

		out = append(out, m)
	}

	return out
}

// LockedModule is a module of a source other than the stack's own, as the
// lock file pins it.
type LockedModule struct {
	Source  string      `json:"source"`
	Kind    source.Kind `json:"kind"`
	Version string      `json:"version"`
	Digest  string      `json:"digest"`
}

// LockedModules are the modules of the stack from sources, as its lock
// file pins them, each once, in the order of the releases.
func (s *Stack) LockedModules() []LockedModule {
	var out []LockedModule

	for _, r := range s.s.Releases {
		if r.Address == nil || r.Locked == nil || slices.ContainsFunc(out, func(m LockedModule) bool { return m.Source == r.Source }) {
			continue
		}

		out = append(out, LockedModule{Source: r.Source, Kind: r.Address.Kind, Version: r.Locked.Version, Digest: r.Locked.Digest})
	}

	return out
}

// LoadStack loads the stack in the directory dir of root, and the modules
// of its local sources, inside root (design 6.4). With errors in the
// diagnostics the stack is what could be read of it, and nil when dir is no
// directory of root.
func (e *Engine) LoadStack(ctx context.Context, root fs.FS, dir string) (_ *Stack, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.load", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelDebug, "stack.load", "dir", dir)

	s, diags := lang.LoadStack(ctx, root, dir, e.langLimits())
	if !diags.HasErrors() {
		diags = append(diags, e.resolveLocked(ctx, s)...)
	}

	span.End(ctx, diagsErr(diags))

	return e.loadedStack(s), diags
}

// ReadStack loads the stack in the directory dir of root without fetching
// the modules of its sources: for its metadata and its digest. With errors
// it returns what LoadStack does.
func (e *Engine) ReadStack(ctx context.Context, root fs.FS, dir string) (_ *Stack, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.read", &retDiags)

	s, diags := lang.LoadStack(ctx, root, dir, e.langLimits())

	return e.loadedStack(s), diags
}

// loadedStack is the stack of what was loaded, of the region of the engine
// when it names none; nil when nothing was (dir is no directory of the
// root), because no method of a stack without it works.
func (e *Engine) loadedStack(s *lang.Stack) *Stack {
	if s == nil {
		return nil
	}

	s.HostRegion = e.region

	return &Stack{s: s}
}

// langLimits are the limits of the engine for loading.
func (e *Engine) langLimits() lang.Limits {
	return lang.Limits{
		ModuleBytes: e.limits.ModuleBytes, FileBytes: e.limits.FileBytes, Depth: e.limits.Depth, Modules: e.limits.Modules,
	}
}

// ReleaseAction is what a plan does to a release (design 9.2).
type ReleaseAction string

// The actions of a plan.
const (
	ActionUnchanged ReleaseAction = "unchanged"
	ActionInstall   ReleaseAction = "install"
	ActionUpgrade   ReleaseAction = "upgrade"
	// ActionRemove is a release the stack owns and no longer has; it is
	// uninstalled only with prune (design 9.3).
	ActionRemove ReleaseAction = "remove"
	// ActionDisabled is a release written with enabled = false: the stack
	// does not install it. One that the stack installed before stays as it
	// is (its plan has the revision that stays), until it is enabled again
	// or its block is removed and the release pruned.
	ActionDisabled ReleaseAction = "disabled"
)

// ReleasePlan is the plan of one release.
type ReleasePlan struct {
	Release host.ReleaseRef `json:"release"`
	Action  ReleaseAction   `json:"action"`
	Module  host.ModuleRef  `json:"module"`
	// Digest is the digest of the release (design 9.2), recorded in the
	// revision; Revision the number of the current one, 0 for none.
	Digest   string `json:"digest,omitempty"`
	Revision uint64 `json:"revision,omitempty"`
	// TakesOver says whose the release is when an apply of the plan takes
	// it over, which needs ApplyOptions.Adopt; empty for none.
	TakesOver string `json:"takes_over,omitempty"`
	// Drift are the resources of the current revision that differ in the
	// cluster, as the server's drift check says: a release whose digest is
	// unchanged and that drifted is planned as an upgrade, which applies it
	// again (design 9.3).
	Drift []host.DriftEntry `json:"drift,omitempty"`
	// Changes are the server's changes per resource of an install, an
	// upgrade or a remove, from its dry run.
	Changes []host.Change `json:"changes,omitempty"`
	// Warnings are what the server's dry run said of the release.
	Warnings  []string `json:"warnings,omitempty"`
	DependsOn []string `json:"depends_on,omitempty"`

	request host.ApplyRequest
	// nextSteps is the text of the output next_steps of an install.
	nextSteps string
}

// Refused reports whether the servers would refuse a change of the release
// (host.Change.Error): an apply of the plan would fail there.
func (rp *ReleasePlan) Refused() bool {
	return slices.ContainsFunc(rp.Changes, func(c host.Change) bool { return c.Error != "" })
}

// NextStepsOutput is the name of the output a module shows its user after
// an install: what to do next, as text (a string; a heredoc template reads
// best). A sensitive one is not shown.
const NextStepsOutput = "next_steps"

// NextSteps returns the text of the output next_steps of the module of a
// plan of an install (PlanInstall), to be shown after its apply; empty when
// the module has no such output, when it is not a string, or when it is
// sensitive. A plan of a stack has none.
func (rp *ReleasePlan) NextSteps() string { return rp.nextSteps }

// nextSteps is the text of the output next_steps among outputs.
func nextSteps(outputs []eval.Output) string {
	for _, o := range outputs {
		if o.Name != NextStepsOutput || o.Sensitive || o.Value == nil {
			continue
		}

		var text string
		if err := json.Unmarshal(o.Value, &text); err != nil {
			return ""
		}

		return text
	}

	return ""
}

// SecretPlan is the plan of a secret of the stack.
type SecretPlan struct {
	// Namespace is the namespace of the secret: of the stack, or of the part
	// whose secret it is when the part names its own.
	Namespace string `json:"namespace"`
	Path      string `json:"path"`
	// Action is create, keep or overwrite.
	Action string `json:"action"`
}

// StackPlan is the plan of a stack: what an apply would do.
type StackPlan struct {
	Stack  string `json:"stack"`
	Region string `json:"region"`
	// RegionFile is the file of the values of the stack in its region,
	// regions/<region>.vars.hcl, the plan took; empty when it has none.
	RegionFile string        `json:"region_file,omitempty"`
	Releases   []ReleasePlan `json:"releases"`
	Secrets    []SecretPlan  `json:"secrets,omitempty"`
	// Generate are the names of the values an apply generates.
	Generate []string `json:"generate,omitempty"`
	Outputs  []Output `json:"outputs"`

	namespace string
	// generated are the values of Generate and carry by name; generatedIn
	// the namespace each lives in (the stack's, or a part's).
	generated, generatedIn map[string]string
	// carry are the values of parts read in the namespace of the stack,
	// where they were kept before: the apply writes them into the
	// namespace of their part.
	carry []string
	// commit is the commit of the files of the stack (Stack.sourceCommit).
	commit  string
	secrets []eval.StackSecret
}

// HasChanges reports whether an apply would change something. A release to
// remove is a change only with prune, as only an apply with prune removes
// it (ApplyOptions.Prune).
func (p *StackPlan) HasChanges(prune bool) bool {
	if len(p.Generate) > 0 {
		return true
	}

	for _, s := range p.Secrets {
		if s.Action != secretKeep {
			return true
		}
	}

	for _, r := range p.Releases {
		switch r.Action {
		case ActionInstall, ActionUpgrade:
			return true
		case ActionRemove:
			if prune {
				return true
			}
		case ActionUnchanged, ActionDisabled:
		}
	}

	return false
}

// Refused reports whether the servers would refuse a change of a release of
// the plan (ReleasePlan.Refused): an apply of it would stop there.
func (p *StackPlan) Refused() bool {
	for i := range p.Releases {
		if p.Releases[i].Refused() {
			return true
		}
	}

	return false
}

// owner is the stack of the plan as the owner of its releases and secrets.
func (p *StackPlan) owner() string { return host.StackOwner(p.namespace, p.Stack) }

// generatedPath is the secret that holds the generated values of the stack
// of a namespace and a name in a namespace that has some
// (eval.StackNamespaces): rigger/stacks/<stack>/generated in the stack's
// own; in that of a part that names its own namespace, where the part's
// live as its secrets do, rigger/stacks/<stack namespace>/<stack>/generated,
// since two stacks of one name in two namespaces may each have a part there.
func generatedPath(stackNamespace, stack, namespace string) string {
	if namespace == stackNamespace {
		return "rigger/stacks/" + stack + "/generated"
	}

	return "rigger/stacks/" + stackNamespace + "/" + stack + "/generated"
}

// SecretRef names a secret of the secret store of the cluster.
type SecretRef struct {
	Namespace string `json:"namespace"`
	Path      string `json:"path"`
}

// GeneratedSecrets are the secrets that hold the generated values the stack
// uses: one in each namespace a value lives in (the stack's, or that of a
// part that names its own), sorted. An apply writes into them only the
// values missing; a value gone from them is generated again.
func (p *StackPlan) GeneratedSecrets() []SecretRef {
	namespaces := map[string]bool{}
	for _, ns := range p.generatedIn {
		namespaces[cmp.Or(ns, p.namespace)] = true
	}

	out := make([]SecretRef, 0, len(namespaces))
	for _, ns := range slices.Sorted(maps.Keys(namespaces)) {
		out = append(out, SecretRef{Namespace: ns, Path: generatedPath(p.namespace, p.Stack, ns)})
	}

	return out
}

// ErrNoCluster is the error of an operation on a cluster by an engine
// without the ports it needs.
var ErrNoCluster = errors.New("the engine has no release API or secret store (rigger.WithReleases, rigger.WithSecrets)")

// PlanStack evaluates a stack with its values and compares every release
// with the cluster (design 9.2). The values of the stack in its region,
// regions/<region>.vars.hcl, go under values, over the defaults of its
// variables (StackPlan.RegionFile). A release is unchanged by the digest
// the current revision records when the server finds no drift, else install
// or upgrade with the server's plan, and remove for a release the stack owns
// and no longer has. It changes nothing.
func (e *Engine) PlanStack(ctx context.Context, s *Stack, values Values) (_ *StackPlan, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.plan", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.plan", "stack", s.Name(), "region", s.Region())

	plan, diags := e.planStack(ctx, s, values)
	span.End(ctx, diagsErr(diags))

	return plan, diags
}

func (e *Engine) planStack(ctx context.Context, s *Stack, values Values) (*StackPlan, hcl.Diagnostics) {
	if e.releases == nil || e.secrets == nil {
		return nil, errorDiags("No cluster", ErrNoCluster)
	}

	// The required version is checked before anything is evaluated: the
	// variables and the stack may be evaluated in a child process
	// (WithChildEvaluation).
	diags := e.checkRequiredVersion(ctx, s.s)
	if diags.HasErrors() {
		return nil, diags
	}

	plan := &StackPlan{
		Stack: s.Name(), Region: s.Region(), namespace: eval.StackNamespace(s.s), generated: map[string]string{},
		commit: s.sourceCommit(),
	}

	file, values, moreDiags := s.withRegionValues(plan.Region, values)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return nil, diags
	}

	plan.RegionFile = file

	existing, err := e.readAllGenerated(ctx, plan.namespace, plan.Stack, eval.StackNamespaces(s.s))
	if err != nil {
		return nil, errorDiags("Generated values not read", err)
	}

	res, moreDiags := e.evaluateStack(ctx, s, values, plan, existing)
	diags = append(diags, moreDiags...)

	if moreDiags.HasErrors() {
		return nil, diags
	}

	plan.Generate, plan.generatedIn = res.Missing, res.Namespaces
	plan.secrets = res.Secrets

	for _, o := range res.Outputs {
		plan.Outputs = append(plan.Outputs, Output(o))
	}

	moreDiags, err = e.planReleases(ctx, plan, res)
	if err != nil {
		return nil, append(diags, errorDiags("Releases not compared", err)...)
	}

	diags = append(diags, moreDiags...)

	moreDiags = e.checkServiceRefs(ctx, res, removedReleases(plan))
	diags = append(diags, moreDiags...)

	if moreDiags.HasErrors() {
		return nil, diags
	}

	if moreDiags := e.checkRequires(ctx, stackRequirers(res), replacedReleases(plan)); moreDiags.HasErrors() {
		return nil, append(diags, moreDiags...)
	}

	if moreDiags := e.planSecrets(ctx, plan); moreDiags.HasErrors() {
		return nil, append(diags, moreDiags...)
	}

	return plan, diags
}

// generatedFrom gives the evaluation of the plan the generated values of
// existing (readAllGenerated), and a fresh value, which the plan records,
// for one not generated yet.
func (p *StackPlan) generatedFrom(existing map[string]map[string]string) eval.Generated {
	return func(namespace, name string) (string, bool) {
		if v, ok := existing[namespace][name]; ok {
			return v, true
		}

		// A value of a part that names its own namespace was kept in the
		// namespace of the stack before (<part>-<name>): it is read there
		// and the apply carries it over (review of
		// fix/rigger-review-2026-12-01, item B2).
		if v, ok := existing[p.namespace][name]; ok && namespace != p.namespace {
			if _, ok := p.generated[name]; !ok {
				p.generated[name] = v
				p.carry = append(p.carry, name)
			}

			return v, true
		}

		if _, ok := p.generated[name]; !ok {
			p.generated[name] = generate()
		}

		return p.generated[name], false
	}
}

// readAllGenerated reads the generated values of the stack of a namespace
// and a name and of its parts, by namespace.
func (e *Engine) readAllGenerated(ctx context.Context, stackNamespace, stack string, namespaces []string) (map[string]map[string]string, error) {
	existing := make(map[string]map[string]string, len(namespaces))

	for _, ns := range namespaces {
		values, err := e.readGenerated(ctx, stackNamespace, stack, ns)
		if err != nil {
			return nil, fmt.Errorf("namespace %s: %w", ns, err)
		}

		existing[ns] = values
	}

	return existing, nil
}

// readGenerated reads the generated values of the stack of a namespace and
// a name in a namespace (generatedPath).
func (e *Engine) readGenerated(ctx context.Context, stackNamespace, stack, namespace string) (map[string]string, error) {
	secret, err := e.secrets.Read(ctx, namespace, generatedPath(stackNamespace, stack, namespace))
	if errors.Is(err, host.ErrNotFound) {
		return map[string]string{}, nil
	}

	if err != nil {
		return nil, err
	}

	out := make(map[string]string, len(secret.Items))
	for k, v := range secret.Items {
		out[k] = v.Reveal()
	}

	return out, nil
}

// planReleases compares the releases of the stack with the cluster. The
// diagnostics are warnings of the plan (keptDisabled).
//
// A release of the stack is in the stack whether it is enabled or not: what
// a plan removes is a release the stack owns whose entry is gone (design
// 9.3). A release that was installed and is disabled since stays installed,
// and nothing of the stack changes it until it is enabled again. A disabled
// release whose namespace is not known (eval.ReleaseResult.NamespaceUnknown)
// stands for every release of its name the stack owns, in any namespace:
// each is kept as disabled, and none is removed.
func (e *Engine) planReleases(ctx context.Context, plan *StackPlan, res *eval.StackResult) (hcl.Diagnostics, error) {
	owner := host.StackOwner(plan.namespace, plan.Stack)

	owned, err := e.releases.Owned(ctx, owner)
	if err != nil {
		return nil, err
	}

	installed := map[host.ReleaseRef]host.Revision{}
	byName := map[string][]host.Revision{}

	for _, rev := range owned {
		installed[rev.Release] = rev
		byName[rev.Release.Name] = append(byName[rev.Release.Name], rev)
	}

	inStack := map[host.ReleaseRef]bool{}

	var diags hcl.Diagnostics

	for _, rr := range res.Releases {
		for _, rev := range standsFor(rr, installed, byName) {
			rp := ReleasePlan{Release: rev.Release, Action: ActionDisabled}
			inStack[rev.Release] = true

			if rr.Enabled {
				if rp, err = e.planEnabled(ctx, plan, owner, rr, rev.Release); err != nil {
					return nil, err
				}
			} else if rev.Number > 0 {
				moreDiags, err := keptDisabled(&rp, rr, rev)
				if err != nil {
					return nil, err
				}

				diags = append(diags, moreDiags...)
			}

			rp.DependsOn = rr.DependsOn
			plan.Releases = append(plan.Releases, rp)
		}
	}

	for _, rev := range owned {
		if !inStack[rev.Release] {
			changes, err := e.planUninstall(ctx, rev.Release)
			if err != nil {
				return nil, fmt.Errorf("release %s: %w", rev.Release.Name, err)
			}

			plan.Releases = append(plan.Releases, ReleasePlan{
				Release: rev.Release, Action: ActionRemove, Module: rev.Module, Revision: rev.Number, Changes: changes,
			})
		}
	}

	return diags, nil
}

// standsFor are the revisions a release of the stack stands for in a plan,
// of those the stack owns: installed by reference, byName by name. An
// enabled release, or a disabled one the stack has not installed, stands
// for itself, a revision of number 0. A disabled one installed stands for
// its revision; one whose namespace is unknown for every revision of its
// name, sorted by namespace, or for itself when there is none.
func standsFor(rr *eval.ReleaseResult, installed map[host.ReleaseRef]host.Revision, byName map[string][]host.Revision) []host.Revision {
	ref := host.ReleaseRef{Namespace: rr.Namespace, Name: rr.Name}

	switch {
	case rr.Enabled:
	case rr.NamespaceUnknown && len(byName[rr.Name]) > 0:
		return slices.SortedFunc(slices.Values(byName[rr.Name]), func(a, b host.Revision) int {
			return strings.Compare(a.Release.Namespace, b.Release.Namespace)
		})
	default:
		if rev, ok := installed[ref]; ok {
			return []host.Revision{rev}
		}
	}

	return []host.Revision{{Release: ref}}
}

// planEnabled plans the enabled release rr of the stack as ref.
func (e *Engine) planEnabled(ctx context.Context, plan *StackPlan, owner string, rr *eval.ReleaseResult, ref host.ReleaseRef) (ReleasePlan, error) {
	m := origin(rr.Release)

	// A module of the stack's own directory came with the files of the
	// stack: it is of their commit; one of a part's own directory of the
	// commit the part was fetched at.
	if m.commit == "" && rr.Release.Address == nil {
		m.commit = plan.commit
		if rr.Part != nil {
			m.commit = partCommit(rr.Part)
		}
	}

	rp, err := e.planRelease(ctx, ref, owner, plan.Region, m, rr.Values, rr.Result, settings(rr.Release))
	if err != nil {
		return ReleasePlan{}, fmt.Errorf("release %s: %w", rr.Name, err)
	}

	return rp, nil
}

// keptDisabled puts into the plan entry rp of the disabled release rr what
// stays of the revision rev the stack has installed: the revision and its
// module. It warns of one whose module in the stack is not the one
// installed (another version, or another content of the same version): the
// stack does not update a release that is disabled. Its values are not
// compared, since a disabled release is not evaluated.
func keptDisabled(rp *ReleasePlan, rr *eval.ReleaseResult, rev host.Revision) (hcl.Diagnostics, error) {
	rp.Module, rp.Revision = rev.Module, rev.Number

	if rr.Release == nil || rr.Release.Module == nil {
		return nil, nil
	}

	digest, err := lang.Digest(rr.Release.Module)
	if err != nil {
		return nil, fmt.Errorf("release %s: %w", rr.Name, err)
	}

	md := rr.Release.Module.Metadata
	if md.Version == rev.Module.Version && digest == rev.Module.Digest {
		return nil, nil
	}

	has := fmt.Sprintf("the module %s %s", md.Name, md.Version)
	if md.Version == rev.Module.Version {
		has = fmt.Sprintf("another content of the module %s %s", md.Name, md.Version)
	}

	return hcl.Diagnostics{{
		Severity: hcl.DiagWarning, Summary: "Disabled release not updated",
		Detail: fmt.Sprintf("The release %s is disabled and stays installed at revision %d, of the module %s %s. "+
			"The stack has %s for it, which is applied when the release is enabled again. "+
			"To uninstall the release, remove its block and apply with prune.",
			rr.Name, rev.Number, rev.Module.Name, rev.Module.Version, has),
		Subject: rr.Release.Block.DefRange.Ptr(),
	}}, nil
}

// partCommit is the commit a part was fetched at, as its lock entry pins
// it; empty when nothing pins it.
func partCommit(p *lang.StackPart) string {
	if p.Locked == nil {
		return ""
	}

	return p.Locked.Commit
}

// settings are the settings of a release of a stack: a stack waits until a
// release is ready before it applies the next (design 6.5).
func settings(r *lang.StackRelease) host.Settings {
	return host.Settings{Atomic: r.Atomic, Wait: r.Wait == nil || *r.Wait, Timeout: r.Timeout, MaxHistory: r.MaxHistory}
}

// moduleOrigin is a module, where it came from and who signed it.
type moduleOrigin struct {
	module      *lang.Module
	source, ref string
	// commit is the git commit the module was fetched at.
	commit     string
	signers    []string
	signatures []host.Signature
}

// origin is the module of a release of a stack and where it came from: the
// address and the tag of a source, the path of a local module.
func origin(r *lang.StackRelease) moduleOrigin {
	o := moduleOrigin{module: r.Module, source: r.Source, signers: r.Signers}
	if r.Locked != nil {
		o.ref, o.commit = r.Locked.Ref, r.Locked.Commit
	}

	for _, s := range r.Signatures {
		o.signatures = append(o.signatures, host.Signature{Payload: s.Payload, Signature: s.Signature})
	}

	return o
}

// planRelease builds the request of a release and compares it with the
// current revision.
func (e *Engine) planRelease(ctx context.Context, ref host.ReleaseRef, owner, region string, m moduleOrigin,
	values cty.Value, res *eval.Result, set host.Settings,
) (ReleasePlan, error) {
	req, err := applyRequest(ref, owner, region, m, values, res, set)
	if err != nil {
		return ReleasePlan{}, err
	}

	rp := ReleasePlan{Release: ref, Module: req.Module, Digest: req.Digest, request: req}

	current, err := e.releases.Current(ctx, ref)

	switch {
	case errors.Is(err, host.ErrNotFound):
		return e.planNewRelease(ctx, rp)
	case err != nil:
		return ReleasePlan{}, err
	}

	rp.Revision = current.Number

	switch {
	case current.ForeignManager != "":
		rp.TakesOver = "the package manager " + current.ForeignManager
	case current.Owner != "" && current.Owner != owner:
		rp.TakesOver = "the stack " + current.Owner
	}

	// A release of the same content that no stack owns becomes the stack's;
	// one that did not succeed is applied again.
	if sameRelease(current, req, owner) && rp.TakesOver == "" {
		// The same content may differ in the cluster: a resource changed or
		// removed there is applied again (design 9.3).
		drift, err := e.releases.Drift(ctx, ref)
		if err != nil {
			return ReleasePlan{}, fmt.Errorf("drift: %w", err)
		}

		if len(drift.Entries) == 0 {
			rp.Action = ActionUnchanged

			return rp, nil
		}

		rp.Drift = drift.Entries
	}

	rp.Action = ActionUpgrade

	return e.serverPlan(ctx, rp)
}

// sameRelease reports whether the current revision of a release is the
// request of owner, deployed: the same digests of the release and of its
// module.
func sameRelease(current host.Revision, req host.ApplyRequest, owner string) bool {
	return current.Status == host.StatusDeployed &&
		current.Digest == req.Digest && current.Module.Digest == req.Module.Digest && current.Owner == owner
}

// planNewRelease plans a release of a stack that does not exist yet. The servers check
// a new release too (a dry run): its resources are planned as created, and
// a resource they would refuse is found before any release of the stack is
// applied.
func (e *Engine) planNewRelease(ctx context.Context, rp ReleasePlan) (ReleasePlan, error) {
	rp.Action = ActionInstall

	return e.serverPlan(ctx, rp)
}

// serverPlan adds the servers' plan of the request of rp to it. A plan
// writes nothing: it asks as a take-over would, of the release (Adopt) and
// of the resources other releases own (TakeOwnership), to show what that
// would change; the apply of it needs ApplyOptions.Adopt (CheckAdopt). So for
// the secrets that go with a namespace (CheckPurge).
func (e *Engine) serverPlan(ctx context.Context, rp ReleasePlan) (ReleasePlan, error) {
	preview := rp.request
	preview.Adopt, preview.TakeOwnership, preview.PurgeSecrets = true, true, true

	server, err := e.releases.Plan(ctx, preview)
	if err != nil {
		return ReleasePlan{}, err
	}

	rp.Changes, rp.Warnings = server.Changes, server.Warnings

	return rp, nil
}

// applyRequest builds the request of a release: the module and its digest,
// the digest of the release, the values a revision records, the resources
// and their secret items.
func applyRequest(ref host.ReleaseRef, owner, region string, m moduleOrigin, values cty.Value, res *eval.Result,
	set host.Settings,
) (host.ApplyRequest, error) {
	moduleDigest, err := lang.Digest(m.module)
	if err != nil {
		return host.ApplyRequest{}, err
	}

	md := m.module.Metadata
	req := host.ApplyRequest{
		Release: ref, Owner: owner, Settings: set,
		Module: host.ModuleRef{
			Name: md.Name, Version: md.Version, Source: m.source, Ref: m.ref, Commit: m.commit, Digest: moduleDigest, Requires: &md.Requires,
			Signers: m.signers, Signatures: m.signatures,
		},
		Secrets: map[string]map[string]host.Sensitive{},
	}

	if req.Values, err = eval.RecordedValues(values); err != nil {
		return host.ApplyRequest{}, err
	}

	for _, r := range res.Resources {
		req.Resources = append(req.Resources, resource.Resource{Kind: r.Kind, Name: r.Name, Spec: r.Spec, Hook: r.Hook})
		if len(r.Secrets) > 0 {
			req.Secrets[host.SecretsKey(r.Kind, r.Name)] = r.Secrets
		}
	}

	if req.Digest, err = releaseDigest(req, region, values); err != nil {
		return host.ApplyRequest{}, err
	}

	return req, nil
}

// digestSettings are the settings in the digest of a release: those that
// change the release. Wait and Timeout say how one run waits for it, as
// Adopt says what one run may take over, and are left out (design 9.2).
type digestSettings struct {
	Atomic     *bool `json:"atomic,omitempty"`
	MaxHistory int   `json:"max_history,omitempty"`
}

// releaseDigest is the digest of a release (design 9.2): the module digest,
// the facts, the values (converted to the types of the variables) with
// sensitive ones as hashes, the settings that change the release, and the
// rendered resources, so that a host that renders a resource otherwise (a
// new rigger, another decoder) upgrades the release. The secret items of
// the resources are not in it: they come from the values.
func releaseDigest(req host.ApplyRequest, region string, values cty.Value) (string, error) {
	vals, err := eval.DigestValues(values)
	if err != nil {
		return "", err
	}

	resources, err := json.Marshal(req.Resources)
	if err != nil {
		return "", err
	}

	rendered := sha256.Sum256(resources)

	data, err := json.Marshal(struct {
		Module    string          `json:"module"`
		Release   host.ReleaseRef `json:"release"`
		Region    string          `json:"region"`
		Values    json.RawMessage `json:"values"`
		Settings  digestSettings  `json:"settings"`
		Resources string          `json:"resources"`
	}{
		req.Module.Digest, req.Release, region, vals,
		digestSettings{Atomic: req.Settings.Atomic, MaxHistory: req.Settings.MaxHistory},
		"sha256:" + hex.EncodeToString(rendered[:]),
	})
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(data)

	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// The actions of the plan of a secret (SecretPlan.Action).
const (
	secretCreate    = "create"
	secretKeep      = "keep"
	secretOverwrite = "overwrite"
)

// planSecrets reads the secrets of the stack: create the missing ones,
// keep the others, and overwrite those that say so and whose items differ
// from the store's. The plans are in the order of plan.secrets. A secret
// another stack owns is refused (review of fix/rigger-review-2026-12-01,
// item B1): two stacks would share it, and with overwrite each apply would
// write over the other's items. Adopt does not take a secret over, as it
// takes over only releases and their resources.
func (e *Engine) planSecrets(ctx context.Context, plan *StackPlan) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, s := range plan.secrets {
		now, err := e.secrets.Read(ctx, s.Namespace, s.Path)
		sp := SecretPlan{Namespace: s.Namespace, Path: s.Path, Action: secretKeep}

		switch {
		case errors.Is(err, host.ErrNotFound):
			sp.Action = secretCreate
		case err != nil:
			return append(diags, errorDiags("Secrets not read", fmt.Errorf("secret %s/%s: %w", s.Namespace, s.Path, err))...)
		case now.Owner != "" && now.Owner != plan.owner():
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Secret of another stack",
				Detail: fmt.Sprintf("The secret %s/%s is of the stack %s: a stack does not write or keep the secret of another, "+
					"and adopt does not take a secret over. Rename the secret, or run the stack or its part in another namespace; "+
					"to hand the secret over, set its owner in the secret store to %s.",
					s.Namespace, s.Path, now.Owner, plan.owner()),
			})
		case s.Overwrite && !sameItems(s.Items, now.Items):
			sp.Action = secretOverwrite
		}

		plan.Secrets = append(plan.Secrets, sp)
	}

	return diags
}

// sameItems reports whether the items of a secret of the stack are those
// the store holds.
func sameItems(items map[string]string, now map[string]host.Sensitive) bool {
	return maps.EqualFunc(items, now, func(a string, b host.Sensitive) bool { return a == b.Reveal() })
}

// generateAlphabet are the characters of a generated value.
const generateAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// generate returns a random value of 32 letters and digits (190 bits).
func generate() string {
	b := make([]byte, 32)
	n := big.NewInt(int64(len(generateAlphabet)))

	for i := range b {
		k, err := rand.Int(rand.Reader, n)
		if err != nil {
			panic(err) // crypto/rand does not fail on supported systems
		}

		b[i] = generateAlphabet[k.Int64()]
	}

	return string(b)
}

// errorDiags makes a diagnostic of an error of the cluster.
func errorDiags(summary string, err error) hcl.Diagnostics {
	return hcl.Diagnostics{{Severity: hcl.DiagError, Summary: summary, Detail: err.Error() + "."}}
}

// inputs maps values onto the inputs of an evaluation.
func inputs(values Values) map[string]eval.Input {
	out := make(map[string]eval.Input, len(values))
	for name, v := range values {
		out[name] = eval.Input{Value: v.Value, Range: v.Range}
	}

	return out
}

// evalConfig is the configuration of an evaluation by the engine.
func (e *Engine) evalConfig() eval.Config {
	return eval.Config{
		FileBytes: e.limits.FileBytes, Resources: e.limits.Resources, Steps: e.stepLimit(),
		Jobs: e.jobs, Decoder: e.decoder, Checker: e.checker, Kinds: e.kinds,
	}
}

// stackVariables gives the variables of s their values and checks them; the
// rules of the variables are an evaluation of their own, within the time of
// one (design 12.4).
func (e *Engine) stackVariables(ctx context.Context, s *Stack, values Values) (cty.Value, hcl.Diagnostics) {
	evalCtx, cancel := e.evaluationContext(ctx)
	defer cancel()

	return eval.Variables(evalCtx, s.s.Vars, inputs(values), e.stepLimit())
}

// Namespace is the namespace of a release of the stack that names none,
// and of the secrets of the stack.
func (s *Stack) Namespace() string { return eval.StackNamespace(s.s) }

// ValidateStack evaluates a stack with values without a cluster (rigger stack
// validate): its variables, rules, locals, the values and modules of its
// releases, its checks, secrets and outputs. Generated values stand as
// fresh random values. The stack is evaluated in its region with the values
// of its file of the region under values, as a plan takes them, and then
// with the file of each other region of regions/, each as its own value
// set under values, in that region; the first evaluation that fails ends
// the validation. Before that, the file of every region is checked on its
// own (checkRegionFiles), since values would hide what it holds.
func (e *Engine) ValidateStack(ctx context.Context, s *Stack, values Values) (retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.validate", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.validate", "stack", s.Name())

	diags := s.checkRegionFiles()
	if diags.HasErrors() {
		span.End(ctx, diagsErr(diags))

		return diags
	}

	// The evaluations read the files again, with their warnings.
	diags = nil

	regions := []string{s.Region()}
	for _, region := range slices.Sorted(slices.Values(s.s.Regions)) {
		if region != s.Region() {
			regions = append(regions, region)
		}
	}

	for _, region := range regions {
		diags = append(diags, e.validateStackIn(ctx, s, region, values)...)
		if diags.HasErrors() {
			break
		}
	}

	span.End(ctx, diagsErr(diags))

	return diags
}

// checkRegionFiles checks the file of each region of regions/ of the stack
// and of each of its parts alone: each variable it names is one the stack
// (or the part) declares, and each of its values is one the variable
// takes. The given values of a validation go over a file of the stack, and
// the values the stack gives a part over a file of the part, so an
// evaluation would not see a wrong value they replace, which a plan in that
// region without them would take. An error of a part names the part.
func (s *Stack) checkRegionFiles() hcl.Diagnostics {
	diags := checkRegionFiles(s.s, "")

	for _, p := range s.s.Parts {
		if p.Stack == nil {
			continue // not loaded: the evaluation says so
		}

		for _, d := range checkRegionFiles(p.Stack, p.Source) {
			named := *d
			named.Detail = fmt.Sprintf("In the part %q: %s", p.Name, d.Detail)
			diags = append(diags, &named)
		}
	}

	return diags
}

// checkRegionFiles checks each file of regions/ of the stack st alone
// against its variables; prefix is put before the path of a file in a
// diagnostic.
func checkRegionFiles(st *lang.Stack, prefix string) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, region := range slices.Sorted(slices.Values(st.Regions)) {
		_, inputs, moreDiags := eval.RegionValues(st.FS, st.Regions, region, prefix)
		if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
			continue
		}

		diags = append(diags, eval.CheckGiven(st.Vars, inputs)...)
	}

	return diags
}

// validateStackIn evaluates the stack s in a region with the values of its
// file of the region under values. A stack that names its region stays in
// it, with the values of the file of the other region.
func (e *Engine) validateStackIn(ctx context.Context, s *Stack, region string, values Values) hcl.Diagnostics {
	if region != s.Region() {
		view := *s.s
		view.HostRegion = region
		s = &Stack{s: &view}
	}

	_, values, diags := s.withRegionValues(region, values)
	if diags.HasErrors() {
		return diags
	}

	vars, moreDiags := e.stackVariables(ctx, s, values)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return diags
	}

	evalCtx, cancel := e.evaluationContext(ctx)
	defer cancel()

	_, moreDiags = eval.EvaluateStack(evalCtx, s.s, vars, func(string, string) (string, bool) { return generate(), false }, e.evalConfig())

	return append(diags, moreDiags...)
}
