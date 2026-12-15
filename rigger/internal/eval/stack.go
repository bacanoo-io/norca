// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// generatePrefix is the value form of a generated value (design 6.4, 11):
// "!generate:<name>" stands for a random value the stack makes once and
// keeps in the secret store of the cluster.
const generatePrefix = "!generate:"

// Generated gives the generated values of a stack by the namespace they live
// in (StackNamespaces) and their name; ok is false for a value that is not
// generated yet.
type Generated func(namespace, name string) (value string, ok bool)

// StackResult is an evaluated stack.
type StackResult struct {
	// Releases are in the order of their dependencies: a release comes
	// after the releases it reads or depends on.
	Releases []*ReleaseResult
	// Secrets are the secrets the stack creates once.
	Secrets []StackSecret
	// Generated are the names of the generated values the stack uses;
	// Missing those not generated yet. Namespaces are the namespaces they
	// live in by name: the stack's, or that of the part a value is of.
	Generated  []string
	Missing    []string
	Namespaces map[string]string
	Outputs    []Output
}

// ReleaseResult is an evaluated release of a stack.
type ReleaseResult struct {
	Release *lang.StackRelease
	// Name is the name of the release: that of the module block, after
	// <part>- for a release of a part (design 7.5).
	Name string
	// Enabled is false for a release written with enabled = false: it is
	// not installed (design 6.4).
	Enabled   bool
	Namespace string
	// NamespaceUnknown is set for a release of a disabled part whose block
	// names its namespace by the values of the part, which are not
	// evaluated: Namespace is the part's then, a stand-in, and a plan keeps
	// every release of the stack of its name, in any namespace: a disabled
	// part changes nothing.
	NamespaceUnknown bool
	// Values are the values the stack gives the module, converted to the
	// types of its variables (TypedValues), sensitive ones marked; Vars the
	// variables of the module with them and the defaults.
	Values cty.Value
	Vars   cty.Value
	Result *Result
	// DependsOn are the releases it reads or names in depends_on.
	DependsOn []string
	// Pending is set when a value is generated only at apply: the release
	// is evaluated again then.
	Pending bool
	// Part is the part the release is of; nil for a release of the stack's
	// own.
	Part *lang.StackPart
}

// StackSecret is a secret of secrets.hcl: created once, its items replaced
// only with overwrite. Namespace is the namespace of the stack whose
// secrets.hcl it is, or of the part.
type StackSecret struct {
	Namespace string
	Path      string
	Items     map[string]string
	Overwrite bool
	Pending   bool
}

// stackRun evaluates a stack.
type stackRun struct {
	// budget is that of the whole evaluation: of the stack, its parts and
	// its releases.
	budget    *budget
	stack     *lang.Stack
	cfg       Config
	generated Generated
	base      *hcl.EvalContext
	res       *StackResult
	// used are the generated values the stack and its parts use, by name.
	used map[string]generatedUse
	// twice are the errors of a name used by the stack and a part, or by
	// two parts: they would share one value.
	twice hcl.Diagnostics
	// prefix goes before the names of the releases: <part>- for a part.
	prefix string
	// plain is the name of the release of the plain files of the stack
	// (StackPlainRelease); empty for a stack without plain files.
	plain string
	// partReleases are the names of the releases of each part evaluated.
	partReleases map[string][]string
	// all are the locals, releases and parts of the stack by key.
	all map[string]*node
}

// generatedUse is a generated value a stack uses: of the part whose value
// it is (<part>-<name>), empty for the stack's own, and the namespace it
// lives in.
type generatedUse struct {
	part, namespace string
}

// EvaluateStack evaluates a stack with the values of its variables (from
// Variables over Stack.Vars): its locals and releases in the order of their
// references, each release a module evaluated with the values the stack
// gives it, then its checks, secrets and outputs. It stops when ctx ends or
// past cfg.Steps steps, those of its releases counted.
func EvaluateStack(ctx context.Context, s *lang.Stack, vars cty.Value, generated Generated, cfg Config) (*StackResult, hcl.Diagnostics) {
	b := newBudget(ctx, cfg.Steps)

	res, _, diags := newStackRun(b, s, vars, generated, cfg, "", stackPlainName(s)).run()

	return res, append(diags, b.within(diags)...)
}

// StackReleaseOrder returns the names of the releases of a stack in the
// order an apply installs them, each after those it reads or names in
// depends_on, the releases of a part (<part>-<name>) where the part is. The
// release of the plain files of a stack or a part comes first in it. It
// evaluates nothing: the order comes from the references of the blocks, as
// EvaluateStack takes it. A part whose stack was not fetched contributes
// nothing.
func StackReleaseOrder(s *lang.Stack) ([]string, hcl.Diagnostics) {
	return stackReleaseOrder(s, "", stackPlainName(s))
}

// stackReleaseOrder is StackReleaseOrder of the stack s, or of the stack of
// a part: prefix goes before the names of its releases, and plain is the
// name of the release of its plain files, empty without one.
func stackReleaseOrder(s *lang.Stack, prefix, plain string) ([]string, hcl.Diagnostics) {
	r := &stackRun{stack: s, prefix: prefix, plain: plain}

	nodes, diags := r.nodes()
	if diags.HasErrors() {
		return nil, diags
	}

	order, moreDiags := orderNodes(nodes)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return nil, diags
	}

	var out []string

	if r.plain != "" {
		out = append(out, r.plain)
	}

	for _, key := range order {
		n := nodes[key]

		switch {
		case n.release != nil:
			out = append(out, prefix+n.release.Name)
		case n.part != nil && n.part.Stack != nil:
			inner, moreDiags := stackReleaseOrder(n.part.Stack, prefix+n.part.Name+"-", partPlainName(n.part))
			if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
				return nil, diags
			}

			out = append(out, inner...)
		}
	}

	return out, diags
}

// StackPlainRelease is the name of the release of the plain files
// (lang.Stack.Files) of a stack applied as itself: the name of the stack.
// The release of the plain files of a part is named by PartPlainRelease,
// since parts of one source share their stack.
func StackPlainRelease(s *lang.Stack) string {
	return s.Rigger.Name
}

// PartPlainRelease is the name of the release of the plain files of a part
// (the Files of its stack): the label of the part.
func PartPlainRelease(p *lang.StackPart) string {
	return p.Name
}

// stackPlainName is the name of the release of the plain files of a stack
// applied as itself; empty for a stack without plain files.
func stackPlainName(s *lang.Stack) string {
	if s.Plain == nil {
		return ""
	}

	return StackPlainRelease(s)
}

// partPlainName is the name of the release of the plain files of a part;
// empty for a part without plain files, or whose stack is not loaded.
func partPlainName(p *lang.StackPart) string {
	if p.Stack == nil || p.Stack.Plain == nil {
		return ""
	}

	return PartPlainRelease(p)
}

// newStackRun is the run of the stack s, or of the stack of a part: prefix
// goes before the names of its releases, and plain is the name of the
// release of its plain files, empty without one.
func newStackRun(b *budget, s *lang.Stack, vars cty.Value, generated Generated, cfg Config, prefix, plain string) *stackRun {
	return &stackRun{
		budget: b, stack: s, cfg: cfg, generated: generated, res: &StackResult{Namespaces: map[string]string{}}, used: map[string]generatedUse{},
		prefix: prefix, plain: plain, partReleases: map[string][]string{},
		base: &hcl.EvalContext{
			Variables: map[string]cty.Value{
				varRoot:    vars,
				riggerRoot: stackFacts(s),
				moduleRoot: cty.EmptyObjectVal,
				localsRoot: cty.EmptyObjectVal,
				stackRoot:  cty.EmptyObjectVal,
			},
			Functions: withServiceRef(moduleFunctions(s.FS, cfg.FileBytes, b), b, StackNamespace(s), StackRegion(s)),
		},
	}
}

// run evaluates the stack; it returns its outputs as an object too.
func (r *stackRun) run() (*StackResult, cty.Value, hcl.Diagnostics) {
	s := r.stack

	diags := r.values()
	if diags.HasErrors() {
		return nil, cty.NilVal, diags
	}

	if diags = append(diags, evalChecks(s.Checks, r.base)...); diags.HasErrors() {
		return nil, cty.NilVal, diags
	}

	diags = append(diags, r.secrets()...)

	outputs, outputValues, moreDiags := evalOutputs(s.Outputs, r.base)
	diags = append(diags, moreDiags...)
	diags = append(diags, r.twice...)

	if diags.HasErrors() {
		return nil, cty.NilVal, diags
	}

	r.res.Outputs = outputs

	for name, u := range r.used {
		r.res.Generated = append(r.res.Generated, name)
		r.res.Namespaces[name] = u.namespace

		if _, ok := r.generated(u.namespace, name); !ok {
			r.res.Missing = append(r.res.Missing, name)
		}
	}

	slices.Sort(r.res.Generated)
	slices.Sort(r.res.Missing)

	return r.res, outputValues, diags
}

// attrOverwrite is the attribute of a secret that replaces its items.
const attrOverwrite = "overwrite"

// maxReleaseName is the longest name of a release.
const maxReleaseName = 63

// stackFacts is the object rigger.* of a stack.
func stackFacts(s *lang.Stack) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"stack":     cty.StringVal(s.Rigger.Name),
		"region":    cty.StringVal(StackRegion(s)),
		"namespace": cty.StringVal(StackNamespace(s)),
	})
}

// StackRegion is the region of a stack: the one it names, else the region of
// the engine that loaded it, else global.
func StackRegion(s *lang.Stack) string {
	return or(s.Rigger.Region, or(s.HostRegion, "global"))
}

// StackNamespace is the namespace of a release that names none, and of the
// secrets and generated values of the stack.
func StackNamespace(s *lang.Stack) string {
	return or(s.Rigger.Namespace, "default")
}

// partNamespace is the namespace of a part of the stack s: its own, else
// that of s.
func partNamespace(s *lang.Stack, p *lang.StackPart) string {
	return or(p.Stack.Rigger.Namespace, StackNamespace(s))
}

// StackNamespaces are the namespaces the secrets and generated values of a
// stack live in: its own and those of its parts that name another (design
// 7.5), each once, its own first.
func StackNamespaces(s *lang.Stack) []string {
	out := []string{StackNamespace(s)}

	for _, p := range s.Parts {
		if p.Stack == nil {
			continue
		}

		if ns := partNamespace(s, p); !slices.Contains(out, ns) {
			out = append(out, ns)
		}
	}

	return out
}

// nodes gathers the locals, releases and parts of the stack.
func (r *stackRun) nodes() (map[string]*node, hcl.Diagnostics) {
	nodes, diags := localNodes(r.stack.Locals)

	for _, rel := range r.stack.Releases {
		key := moduleRoot + "." + rel.Name
		if _, dup := nodes[key]; dup {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Duplicate release",
				Detail: fmt.Sprintf("The release %q is in the stack twice.", rel.Name), Subject: rel.Block.DefRange.Ptr(),
			})

			continue
		}

		nodes[key] = &node{key: key, release: rel, rng: rel.Block.LabelRanges[0]}
	}

	for _, p := range r.stack.Parts {
		key := stackRoot + "." + p.Name
		if _, dup := nodes[key]; dup {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Duplicate part",
				Detail: fmt.Sprintf("The part %q is in the stack twice.", p.Name), Subject: p.Block.DefRange.Ptr(),
			})

			continue
		}

		nodes[key] = &node{key: key, part: p, rng: p.Block.LabelRanges[0]}
	}

	for _, rel := range r.stack.Releases {
		diags = append(diags, unknownDependencies(nodes, rel.DependsOn, rel.DependsOnParts, rel.Block.DefRange, r.plain)...)
	}

	for _, p := range r.stack.Parts {
		diags = append(diags, unknownDependencies(nodes, p.DependsOn, p.DependsOnParts, p.Block.DefRange, r.plain)...)
	}

	return nodes, append(diags, r.plainTaken()...)
}

// plainTaken are the errors of a module or a part named like the release of
// the plain files of the stack, and of a module named like that of a part:
// a module or a part may not share the name of a release of plain files.
func (r *stackRun) plainTaken() hcl.Diagnostics {
	var diags hcl.Diagnostics

	taken := func(what, name, whose, release string, rng hcl.Range) {
		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError, Summary: "Release name taken",
			Detail:  fmt.Sprintf("%s %q: the plain files of the %s form the release %q; rename the %s", what, name, whose, release, what),
			Subject: rng.Ptr(),
		})
	}

	for _, rel := range r.stack.Releases {
		if r.plain != "" && r.prefix+rel.Name == r.plain {
			taken(moduleRoot, rel.Name, "stack", r.plain, rel.Block.LabelRanges[0])
		}

		for _, p := range r.stack.Parts {
			if plain := partPlainName(p); plain != "" && r.prefix+rel.Name == plain {
				taken(moduleRoot, rel.Name, "part", plain, rel.Block.LabelRanges[0])
			}
		}
	}

	for _, p := range r.stack.Parts {
		if r.plain != "" && p.Name == r.plain {
			taken("part", p.Name, "stack", r.plain, p.Block.LabelRanges[0])
		}
	}

	return diags
}

// dependsOn are the names of the releases a release or a part names in
// depends_on.
func (n *node) dependsOn() []string {
	switch {
	case n.release != nil:
		return n.release.DependsOn
	case n.part != nil:
		return n.part.DependsOn
	}

	return nil
}

// unknownDependencies are the errors of the names in a depends_on that the
// stack does not have. plain is the name of the release of the plain files
// of the stack, which depends_on may name as a module.
func unknownDependencies(nodes map[string]*node, releases, parts []string, rng hcl.Range, plain string) hcl.Diagnostics {
	var diags hcl.Diagnostics

	unknown := func(root, summary string, names []string) {
		for _, name := range names {
			if _, ok := nodes[root+"."+name]; ok || (root == moduleRoot && plain != "" && name == plain) {
				continue
			}

			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: summary,
				Detail: fmt.Sprintf("depends_on names %s.%s, which the stack does not have.", root, name), Subject: rng.Ptr(),
			})
		}
	}

	unknown(moduleRoot, "Unknown release", releases)
	unknown(stackRoot, "Unknown part", parts)

	return diags
}

// values evaluates the locals and the releases in the order of their
// references.
func (r *stackRun) values() hcl.Diagnostics {
	nodes, diags := r.nodes()
	if diags.HasErrors() {
		return diags
	}

	order, moreDiags := orderNodes(nodes)
	diags = append(diags, moreDiags...)

	if moreDiags.HasErrors() {
		return diags
	}

	r.all = nodes

	// The plain files read nothing of the stack: their release comes first.
	diags = append(diags, r.plainRelease()...)

	locals, modules, parts := newLocalScope(), map[string]cty.Value{}, map[string]cty.Value{}

	// What is evaluated after the values reads every local.
	defer func() { r.base.Variables[localsRoot] = locals.all() }()

	for _, key := range order {
		n := nodes[key]
		name := key[strings.IndexByte(key, '.')+1:]

		if over, stop := r.budget.stopped(diags, n.rng.Ptr()); stop {
			return append(diags, over...)
		}

		r.base.Variables[localsRoot] = locals.of(n)

		if n.local != nil {
			v, moreDiags := n.local.Expr.Value(r.base)
			diags = append(diags, moreDiags...)

			locals.add(name, v)

			continue
		}

		if n.part != nil {
			v, moreDiags := r.part(n)
			diags = append(diags, moreDiags...)
			parts[name] = v
			r.base.Variables[stackRoot] = cty.ObjectVal(parts)

			continue
		}

		rr, moreDiags := r.release(n)
		diags = append(diags, moreDiags...)

		switch {
		case moreDiags.HasErrors():
			modules[name] = cty.DynamicVal
		case !rr.Enabled:
			modules[name] = cty.NullVal(cty.DynamicPseudoType)
		default:
			modules[name] = rr.Result.OutputValues
		}

		r.base.Variables[moduleRoot] = cty.ObjectVal(modules)
	}

	return append(diags, r.uniqueNames()...)
}

// uniqueNames reports two releases of one name: a release of the stack and
// one of a part, <part>-<release>.
func (r *stackRun) uniqueNames() hcl.Diagnostics {
	var diags hcl.Diagnostics

	seen := map[string]bool{}

	for _, rr := range r.res.Releases {
		if seen[rr.Name] {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Duplicate release",
				Detail:  fmt.Sprintf("Two releases of the stack are named %q: one of a part is named <part>-<release>.", rr.Name),
				Subject: rr.Release.Block.DefRange.Ptr(),
			})
		}

		seen[rr.Name] = true
	}

	return diags
}

// dependencies are the releases a node reads or names in depends_on: the
// releases of the stack, and every release of a part. What a local reads
// is read by the node that reads the local: a local is no release, and
// stands for the releases behind it. The nodes have no cycle here
// (orderNodes), so the walk ends.
func (r *stackRun) dependencies(n *node) []string {
	var deps []string

	seen := map[string]bool{}

	var walk func(key string)

	walk = func(key string) {
		for _, ref := range reads(r.all, key) {
			if seen[ref] {
				continue
			}

			seen[ref] = true

			if dep, ok := strings.CutPrefix(ref, moduleRoot+"."); ok {
				deps = append(deps, r.prefix+dep)
			} else if part, ok := strings.CutPrefix(ref, stackRoot+"."); ok {
				deps = append(deps, r.partReleases[part]...)
			} else {
				walk(ref)
			}
		}
	}

	walk(n.key)

	// The release of the plain files is no node: a depends_on names it.
	if _, isNode := r.all[moduleRoot+"."+r.plain]; r.plain != "" && !isNode && slices.Contains(n.dependsOn(), r.plain) {
		deps = append(deps, r.plain)
	}

	slices.Sort(deps)

	return slices.Compact(deps)
}

// part evaluates a part of the stack (design 7.5): its published stack
// with the values the stack gives it over those of the file of the region
// of the stack in regions/ of the part, in the region of the stack and its
// namespace unless the part names one. Its releases are named
// <part>-<release> and depend on what the part reads; its generated values
// are <part>-<name>. It returns the outputs of the part; null for a part
// with enabled = false, which is not evaluated (disabledPart).
func (r *stackRun) part(n *node) (cty.Value, hcl.Diagnostics) {
	p := n.part
	if p.Stack == nil {
		return cty.DynamicVal, hcl.Diagnostics{{
			Severity: hcl.DiagError, Summary: "Part not loaded",
			Detail: fmt.Sprintf("The published stack of the part %q is not loaded; run rigger stack sync.", p.Name), Subject: p.Block.DefRange.Ptr(),
		}}
	}

	view := *p.Stack
	view.Rigger.Name, view.Rigger.Region = r.stack.Rigger.Name, StackRegion(r.stack)
	view.Rigger.Namespace = partNamespace(r.stack, p)

	enabled, diags := r.partEnabled(p)
	if diags.HasErrors() {
		return cty.DynamicVal, diags
	}

	if !enabled {
		if diags := r.disabledPart(n, &view); diags.HasErrors() {
			return cty.DynamicVal, diags
		}

		return cty.NullVal(cty.DynamicPseudoType), nil
	}

	inputs, diags := r.partInputs(p)
	if diags.HasErrors() {
		return cty.DynamicVal, diags
	}

	vars, moreDiags := variables(r.budget, p.Stack.Vars, inputs)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return cty.DynamicVal, diags
	}

	sub := newStackRun(r.budget, &view, vars, func(namespace, name string) (string, bool) {
		return r.generated(namespace, p.Name+"-"+name)
	}, r.cfg, r.prefix+p.Name+"-", partPlainName(p))

	res, outputs, moreDiags := sub.run()
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return cty.DynamicVal, diags
	}

	deps := r.dependencies(n)

	for _, rr := range res.Releases {
		rr.DependsOn = slices.Compact(slices.Sorted(slices.Values(append(rr.DependsOn, deps...))))
		rr.Part = p
		r.partReleases[p.Name] = append(r.partReleases[p.Name], rr.Name)
	}

	r.res.Releases = append(r.res.Releases, res.Releases...)
	r.res.Secrets = append(r.res.Secrets, res.Secrets...)

	for name, u := range sub.used {
		r.use(p.Name+"-"+name, generatedUse{part: p.Name, namespace: u.namespace})
	}

	return outputs, diags
}

// partEnabled evaluates enabled of a part: true when it is not written.
func (r *stackRun) partEnabled(p *lang.StackPart) (bool, hcl.Diagnostics) {
	if p.Enabled == nil {
		return true, nil
	}

	return r.enabled(p.Enabled, "a part")
}

// partInputs are the inputs of the variables of a part: the values the
// stack gives it over those of the file of the region of the stack in
// regions/ of the part, over the defaults of its variables.
func (r *stackRun) partInputs(p *lang.StackPart) (map[string]Input, hcl.Diagnostics) {
	inputs := map[string]Input{}

	if p.Values != nil {
		v, diags := p.Values.Value(r.base)
		if diags.HasErrors() {
			return nil, diags
		}

		rng := p.Values.Range()
		if v.IsNull() || !v.IsWhollyKnown() || !isObject(v) {
			return nil, hcl.Diagnostics{{
				Severity: hcl.DiagError, Summary: "Invalid values",
				Detail: "The values of a part are an object: one attribute per variable of its stack.", Subject: rng.Ptr(),
			}}
		}

		for name, value := range attributeValues(v) {
			inputs[name] = Input{Value: value, Range: &rng, Derived: true}
		}
	}

	return withRegionValues(p.Stack.FS, p.Stack.Regions, StackRegion(r.stack), p.Source, inputs)
}

// disabledPart puts the releases of the part of n, switched off with
// enabled = false, into the result: disabled, as a module block's enabled =
// false disables its release, and not evaluated, so that the values of the
// part may read what is switched off with it. The release of its plain
// files comes first, then those of its modules in the order written; each
// depends on what the part reads, and is in the namespace of the part
// unless its block names another (disabledNamespace), which may be unknown. view is the stack of
// the part as the stack evaluates it.
//
// The values of a disabled part are not checked, as those of a disabled
// module are not: neither its values nor the variables of its stack are
// evaluated, and a value wrong for them shows only when the part is
// enabled. The names of its releases are checked as those of an enabled
// part.
func (r *stackRun) disabledPart(n *node, view *lang.Stack) hcl.Diagnostics {
	p := n.part
	sub := newStackRun(r.budget, view, cty.EmptyObjectVal, r.generated, r.cfg, r.prefix+p.Name+"-", partPlainName(p))
	deps := r.dependencies(n)

	var diags hcl.Diagnostics

	add := func(rel *lang.StackRelease, name, namespace string, unknown bool) {
		rr := &ReleaseResult{Release: rel, Name: name, Namespace: namespace, NamespaceUnknown: unknown, DependsOn: slices.Clone(deps), Part: p}
		r.res.Releases = append(r.res.Releases, rr)
		r.partReleases[p.Name] = append(r.partReleases[p.Name], name)

		diags = append(diags, nameLength(rr)...)
	}

	if view.Plain != nil {
		add(view.Plain, sub.plain, StackNamespace(view), false)
	}

	for _, rel := range view.Releases {
		ns, unknown, moreDiags := sub.disabledNamespace(rel)
		diags = append(diags, moreDiags...)

		add(rel, sub.prefix+rel.Name, ns, unknown)
	}

	return diags
}

// disabledNamespace is the namespace of the release rel of a disabled part,
// whose stack r runs: that of the part when its block names none, else the
// one it names when that reads nothing of the part but rigger.*. A
// namespace that reads the values of the part (var.*, local.*, module.*)
// is not evaluated, since they are not: unknown is set, and the namespace
// of the part stands for it (ReleaseResult.NamespaceUnknown).
func (r *stackRun) disabledNamespace(rel *lang.StackRelease) (ns string, unknown bool, diags hcl.Diagnostics) {
	if rel.Namespace == nil {
		return StackNamespace(r.stack), false, nil
	}

	for _, t := range rel.Namespace.Variables() {
		if t.RootName() != riggerRoot {
			return StackNamespace(r.stack), true, nil
		}
	}

	ns, diags = r.namespace(rel.Namespace)

	return ns, false, diags
}

// use records that the stack (u.part empty) or one of its parts uses the
// generated value of a name. A name the stack and a part, or two parts,
// use is an error: the separator - may be in a name of the stack's own, so
// the stack's data-pw and the value pw of its part data would share one
// value (decided 2026-12-01: the separator stays).
func (r *stackRun) use(name string, u generatedUse) {
	was, ok := r.used[name]
	if !ok {
		r.used[name] = u
		return
	}

	part, other := u.part, was.part
	if other == part {
		return
	}

	if part == "" {
		part, other = other, part
	}

	whose := "the stack itself"
	if other != "" {
		whose = fmt.Sprintf("the part %q", other)
	}

	d := &hcl.Diagnostic{
		Severity: hcl.DiagError, Summary: "Generated value used twice",
		Detail: fmt.Sprintf("The generated value %q is the value %q of the part %q (<part>-<name>), and %s generates %q too: "+
			"they would share one value. Rename the generated value of the stack, or the part.",
			name, strings.TrimPrefix(name, part+"-"), part, whose, name),
	}

	if i := slices.IndexFunc(r.stack.Parts, func(p *lang.StackPart) bool { return p.Name == part }); i >= 0 {
		d.Subject = r.stack.Parts[i].Block.DefRange.Ptr()
	}

	r.twice = append(r.twice, d)
}

// plainRelease evaluates the release of the plain files of the stack
// (lang.Stack.Plain), named StackPlainRelease, or PartPlainRelease for a
// part: its module, without
// variables, in the namespace of the stack and its region.
func (r *stackRun) plainRelease() hcl.Diagnostics {
	rel := r.stack.Plain
	if rel == nil {
		return nil
	}

	if over, stop := r.budget.stopped(nil, rel.Block.DefRange.Ptr()); stop {
		return over
	}

	rr := &ReleaseResult{Release: rel, Name: r.plain, Enabled: true, Namespace: StackNamespace(r.stack), Values: cty.EmptyObjectVal}
	r.res.Releases = append(r.res.Releases, rr)

	vars, diags := variables(r.budget, rel.Module, map[string]Input{})
	rr.Vars = vars

	if diags.HasErrors() {
		return diags
	}

	facts := Facts{Release: rr.Name, Namespace: rr.Namespace, Region: StackRegion(r.stack), ModuleName: rel.Module.Metadata.Name}

	res, moreDiags := evaluate(r.budget, rel.Module, vars, facts, r.cfg)
	rr.Result = res

	return append(diags, moreDiags...)
}

// release evaluates a release of the stack, its module with the values the
// stack gives it over those of the file of the region of the stack in
// regions/ of the module. The release records the values given.
func (r *stackRun) release(n *node) (*ReleaseResult, hcl.Diagnostics) {
	rel := n.release
	rr := &ReleaseResult{Release: rel, Name: r.prefix + rel.Name, Enabled: true, Namespace: StackNamespace(r.stack), DependsOn: r.dependencies(n)}
	r.res.Releases = append(r.res.Releases, rr)

	if diags := nameLength(rr); diags.HasErrors() {
		return rr, diags
	}

	diags := r.settings(rr)
	if diags.HasErrors() || !rr.Enabled {
		return rr, diags
	}

	inputs, values, moreDiags := r.inputs(rr)
	diags = append(diags, moreDiags...)

	if diags.HasErrors() {
		return rr, diags
	}

	region := StackRegion(r.stack)

	inputs, moreDiags = WithRegionValues(rel.Module, region, inputs)
	diags = append(diags, moreDiags...)

	if moreDiags.HasErrors() {
		return rr, diags
	}

	vars, moreDiags := variables(r.budget, rel.Module, inputs)
	rr.Vars = vars

	diags = append(diags, moreDiags...)

	if moreDiags.HasErrors() {
		rr.Values = MarkSensitive(rel.Module, values)

		return rr, diags
	}

	rr.Values = MarkSensitive(rel.Module, TypedValues(values, vars))

	md := rel.Module.Metadata
	facts := Facts{
		Release: rr.Name, Namespace: rr.Namespace, Region: region,
		ModuleName: md.Name, ModuleVersion: md.Version,
	}

	res, moreDiags := evaluate(r.budget, rel.Module, vars, facts, r.cfg)
	diags = append(diags, moreDiags...)
	rr.Result = res

	return rr, diags
}

// nameLength refuses the name of a release longer than a release name may
// be: <part>-<release> of a part may be, though each label is not.
func nameLength(rr *ReleaseResult) hcl.Diagnostics {
	if len(rr.Name) <= maxReleaseName {
		return nil
	}

	return hcl.Diagnostics{{
		Severity: hcl.DiagError, Summary: "Release name too long",
		Detail:  fmt.Sprintf("The release %q is longer than %d characters.", rr.Name, maxReleaseName),
		Subject: rr.Release.Block.DefRange.Ptr(),
	}}
}

// settings evaluates enabled and namespace of a release.
func (r *stackRun) settings(rr *ReleaseResult) hcl.Diagnostics {
	rel := rr.Release

	if rel.Enabled != nil {
		enabled, diags := r.enabled(rel.Enabled, "a release")
		if diags.HasErrors() {
			return diags
		}

		rr.Enabled = enabled
	}

	if rel.Namespace != nil {
		ns, diags := r.namespace(rel.Namespace)
		if diags.HasErrors() {
			return diags
		}

		rr.Namespace = ns
	}

	return nil
}

// enabled evaluates the enabled of a release or a part (whose, as "a
// part"): true or false.
func (r *stackRun) enabled(expr hcl.Expression, whose string) (bool, hcl.Diagnostics) {
	var enabled bool

	v, diags := expr.Value(r.base)
	if diags.HasErrors() {
		return false, diags
	}

	// As the meta-arguments of a resource: toGo would take the value out
	// of its mark.
	if v.ContainsMarked() {
		return false, hcl.Diagnostics{sensitiveDiag("enabled of "+whose, expr.Range())}
	}

	if err := toGo(v, &enabled); err != nil {
		return false, hcl.Diagnostics{{
			Severity: hcl.DiagError, Summary: "Invalid enabled",
			Detail: "enabled of " + whose + " is true or false.", Subject: expr.Range().Ptr(),
		}}
	}

	return enabled, nil
}

// namespace evaluates the namespace of a release: a name.
func (r *stackRun) namespace(expr hcl.Expression) (string, hcl.Diagnostics) {
	var ns string

	v, diags := expr.Value(r.base)
	if diags.HasErrors() {
		return "", diags
	}

	if v.ContainsMarked() {
		return "", hcl.Diagnostics{sensitiveDiag("the namespace of a release", expr.Range())}
	}

	if err := toGo(v, &ns); err != nil || ns == "" {
		return "", hcl.Diagnostics{{
			Severity: hcl.DiagError, Summary: "Invalid namespace",
			Detail: "namespace of a release is a name.", Subject: expr.Range().Ptr(),
		}}
	}

	return ns, nil
}

// inputs evaluates the values of a release, with the generated values in
// them, as the inputs of its module.
func (r *stackRun) inputs(rr *ReleaseResult) (map[string]Input, cty.Value, hcl.Diagnostics) {
	rel := rr.Release
	if rel.Values == nil {
		return nil, cty.EmptyObjectVal, nil
	}

	v, diags := rel.Values.Value(r.base)
	if diags.HasErrors() {
		return nil, cty.NilVal, diags
	}

	rng := rel.Values.Range()

	if v.IsNull() || !v.IsWhollyKnown() || (!isObject(v)) {
		return nil, cty.NilVal, hcl.Diagnostics{{
			Severity: hcl.DiagError, Summary: "Invalid values",
			Detail: "The values of a release are an object: one attribute per variable of its module.", Subject: rng.Ptr(),
		}}
	}

	v, pending, err := r.forms(v)
	if err != nil {
		return nil, cty.NilVal, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: summaryInvalidValue, Detail: err.Error() + ".", Subject: rng.Ptr()}}
	}

	rr.Pending = pending

	inputs := map[string]Input{}
	for name, value := range attributeValues(v) {
		inputs[name] = Input{Value: value, Range: &rng, Derived: true}
	}

	return inputs, v, nil
}

// forms replaces the value forms of v: a string "!generate:<name>" is the
// generated value of that name, sensitive. pending reports a value that is
// not generated yet: it stands as the value the Generated of the run gives
// for it (the engine gives a fresh value, which an apply stores).
func (r *stackRun) forms(v cty.Value) (cty.Value, bool, error) {
	pending := false

	out, err := cty.Transform(v, func(_ cty.Path, v cty.Value) (cty.Value, error) {
		inner, marks := v.Unmark()
		if inner.IsNull() || !inner.IsKnown() || inner.Type() != cty.String {
			return v, nil
		}

		name, ok := strings.CutPrefix(inner.AsString(), generatePrefix)
		if !ok {
			return v, nil
		}

		if !validGeneratedName(name) {
			shown := strconv.Quote(name)
			if len(marks) > 0 {
				shown = hidden
			}

			return cty.NilVal, fmt.Errorf("%s is not a name of a generated value: letters, digits, - and _", shown)
		}

		ns := StackNamespace(r.stack)
		r.use(name, generatedUse{namespace: ns})

		value, ok := r.generated(ns, name)
		if !ok {
			pending = true
		}

		return cty.StringVal(value).WithMarks(marks).Mark(Sensitive), nil
	})

	return out, pending, err
}

func validGeneratedName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}

	for _, c := range name {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}

	return true
}

// secrets evaluates the secret blocks: secret "<path>" { items, overwrite }.
func (r *stackRun) secrets() hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, b := range r.stack.Secrets {
		var s struct {
			Items     hcl.Expression `hcl:"items"`
			Overwrite *bool          `hcl:"overwrite,optional"`
		}

		if moreDiags := refuseSensitive(b.Body, r.base, "overwrite of a secret", attrOverwrite); moreDiags.HasErrors() {
			diags = append(diags, moreDiags...)

			continue
		}

		if moreDiags := decodeBody(b, r.base, &s); moreDiags.HasErrors() {
			diags = append(diags, moreDiags...)

			continue
		}

		items, moreDiags := r.secretItems(s.Items)
		diags = append(diags, moreDiags...)

		if moreDiags.HasErrors() {
			continue
		}

		secret := StackSecret{
			Namespace: StackNamespace(r.stack), Path: b.Labels[0], Items: map[string]string{}, Overwrite: s.Overwrite != nil && *s.Overwrite,
		}

		for name, v := range items {
			v, _ = v.UnmarkDeep()
			secret.Items[name] = v.AsString()
		}

		r.res.Secrets = append(r.res.Secrets, secret)
	}

	return diags
}

// secretItems evaluates the items of a secret: strings, value forms
// replaced.
func (r *stackRun) secretItems(expr hcl.Expression) (map[string]cty.Value, hcl.Diagnostics) {
	v, diags := expr.Value(r.base)
	if diags.HasErrors() {
		return nil, diags
	}

	rng := expr.Range()

	if v.IsNull() || !v.IsWhollyKnown() || !isObject(v) {
		return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Invalid items", Detail: "The items of a secret are an object of strings.", Subject: rng.Ptr()}}
	}

	v, _, err := r.forms(v)
	if err != nil {
		return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: summaryInvalidValue, Detail: err.Error() + ".", Subject: rng.Ptr()}}
	}

	items := map[string]cty.Value{}

	for name, item := range attributeValues(v) {
		s, err := convert.Convert(item, cty.String)
		if err != nil || s.IsNull() {
			return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Invalid items", Detail: fmt.Sprintf("The item %s of a secret is not a string.", name), Subject: rng.Ptr()}}
		}

		items[name] = s
	}

	return items, nil
}

// TrustRule is a trust block of a stack (design 8.2): the keys a module of
// a registry, or of any source without a rule of its own, must be signed
// with.
type TrustRule struct {
	// Registry is the registry the rule is for; empty for the default.
	Registry string
	// Require refuses a module that no key signed.
	Require bool
	// Keys are the PEM of the public keys.
	Keys []string
}

// StackTrust evaluates the trust blocks of a stack: registry,
// require_signature, public_keys (file() reads the files of the stack). It
// stops when ctx ends or past the steps of steps.
func StackTrust(ctx context.Context, s *lang.Stack, fileBytes int64, steps StepLimit) ([]TrustRule, hcl.Diagnostics) {
	budget := newBudget(ctx, steps)
	evalCtx := &hcl.EvalContext{Functions: moduleFunctions(s.FS, fileBytes, budget)}

	var (
		rules []TrustRule
		diags hcl.Diagnostics
	)

	for _, b := range s.Rigger.Trust {
		var t struct {
			Registry string   `hcl:"registry,optional"`
			Require  bool     `hcl:"require_signature,optional"`
			Keys     []string `hcl:"public_keys,optional"`
		}

		if moreDiags := decodeBody(b, evalCtx, &t); moreDiags.HasErrors() {
			diags = append(diags, moreDiags...)

			continue
		}

		if slices.ContainsFunc(rules, func(r TrustRule) bool { return r.Registry == t.Registry }) {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Duplicate trust",
				Detail: fmt.Sprintf("The stack has two trust blocks for the registry %q.", t.Registry), Subject: b.DefRange.Ptr(),
			})

			continue
		}

		rules = append(rules, TrustRule{Registry: t.Registry, Require: t.Require, Keys: t.Keys})
	}

	return rules, append(diags, budget.within(diags)...)
}
