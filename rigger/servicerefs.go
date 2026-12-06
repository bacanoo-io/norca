// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// The checks of a plan for the services its releases expose and look up
// (design service-lookups 7.3). They need the services of the rendered
// jobs, which only the host reads (host.ServiceInspector); an engine
// without an inspector skips them.
//
//  1. A service_ref() in an output of a module names a native service of
//     one of the module's jobs, in the reference's namespace.
//  2. Unless the reference is shared, no other release registers that name
//     natively in that namespace: neither another release of the plan, by
//     its rendered jobs, nor one in the cluster, by the catalog. A job of no
//     release, and a release the plan removes (only with prune, after the
//     installs), are warnings.
//  3. A job that looks up a service the plan registers runs in a datacenter
//     where the service runs; with a datacenters filter, the filter names a
//     datacenter where the service runs.
//
// A module that gives in an output a reference it was given (a value of its
// inputs) passes it on: checks 1 and 2 are those of the module it came from.

// nativeProvider is the provider of the services of Norca's own catalog.
const nativeProvider = "nomad"

// Which check a finding is of: the diagnostics are sorted by it first.
const (
	checkExists = iota + 1
	checkCollision
	checkDatacenters
)

// serviceRelease is a release of a plan as the service checks see it.
type serviceRelease struct {
	ref host.ReleaseRef
	// module holds the output blocks, for the range of an error; nil when
	// not known.
	module *lang.Module
	// rng is the module block of a release of a stack; nil for an install.
	rng    *hcl.Range
	result *eval.Result
	// inputs are the values the release was given: a reference among them
	// that an output passes on is not checked again.
	inputs cty.Value
	jobs   []serviceJob
}

// serviceJob is a rendered job of a release, its namespace resolved.
type serviceJob struct {
	id, namespace string
	datacenters   []string
	// native are the names of the native services of the job.
	native  map[string]bool
	lookups []host.LookupDecl
}

// registers reports whether the job registers name natively in namespace.
func (j serviceJob) registers(namespace, name string) bool {
	return j.namespace == namespace && j.native[name]
}

// registers reports whether a job of the release registers name natively
// in namespace.
func (r *serviceRelease) registers(namespace, name string) bool {
	return slices.ContainsFunc(r.jobs, func(j serviceJob) bool { return j.registers(namespace, name) })
}

// serviceRef is a service_ref() found in an output.
type serviceRef struct {
	output          string
	rng             *hcl.Range
	name, namespace string
	shared          bool
	value           cty.Value
}

// finding is a diagnostic of a check and what it is sorted by.
type finding struct {
	check int
	key   string
	diag  *hcl.Diagnostic
}

// serviceCheck is one run of the checks over the releases of a plan.
type serviceCheck struct {
	e       *Engine
	planned []*serviceRelease
	// inPlan are the releases of planned: the catalog's registrations of
	// them say nothing of what follows the apply. gone are those the plan
	// removes, which stay installed unless the apply prunes.
	inPlan, gone map[host.ReleaseRef]bool
	// taken are the collisions reported, by name, namespace and the other
	// owner: one diagnostic each.
	taken    map[string]bool
	findings []finding
}

// checkServiceRefs runs the service checks over the enabled releases of a
// stack; removed are the releases the plan uninstalls.
func (e *Engine) checkServiceRefs(ctx context.Context, res *eval.StackResult, removed []host.ReleaseRef) hcl.Diagnostics {
	if e.inspector == nil {
		return nil
	}

	var planned []*serviceRelease

	for _, rr := range res.Releases {
		if !rr.Enabled || rr.Result == nil {
			continue
		}

		r := &serviceRelease{ref: host.ReleaseRef{Namespace: rr.Namespace, Name: rr.Name}, result: rr.Result, inputs: rr.Vars}
		if rr.Release != nil {
			r.module = rr.Release.Module

			if rr.Release.Block != nil {
				r.rng = rr.Release.Block.DefRange.Ptr()
			}
		}

		planned = append(planned, r)
	}

	return e.checkServices(ctx, planned, removed)
}

// checkServices runs the service checks over the releases of a plan.
func (e *Engine) checkServices(ctx context.Context, planned []*serviceRelease, removed []host.ReleaseRef) hcl.Diagnostics {
	if e.inspector == nil || len(planned) == 0 {
		return nil
	}

	c := &serviceCheck{
		e: e, planned: planned,
		inPlan: map[host.ReleaseRef]bool{}, gone: map[host.ReleaseRef]bool{}, taken: map[string]bool{},
	}

	for _, ref := range removed {
		c.gone[ref] = true
	}

	for _, r := range planned {
		c.inPlan[r.ref] = true

		if err := e.readServiceJobs(ctx, r); err != nil {
			return hcl.Diagnostics{{
				Severity: hcl.DiagError, Summary: "Service references not checked",
				Detail:  fmt.Sprintf("The services of the jobs of the release %s were not read: %s", releaseName(r.ref), sentence(err)),
				Subject: r.rng,
			}}
		}
	}

	for _, r := range planned {
		passed := passedOn(r.inputs)

		for _, ref := range serviceRefs(r) {
			if slices.ContainsFunc(passed, ref.value.RawEquals) {
				continue
			}

			if !r.registers(ref.namespace, ref.name) {
				c.add(checkExists, r, ref.output, &hcl.Diagnostic{
					Severity: hcl.DiagError, Summary: "No such service",
					Detail: fmt.Sprintf("output %q: service_ref(%q) names no native service of this module's jobs in namespace %q",
						ref.output, ref.name, ref.namespace),
					Subject: ref.rng,
				})

				continue
			}

			if ref.shared {
				continue
			}

			if err := c.collisions(ctx, r, ref); err != nil {
				return hcl.Diagnostics{{
					Severity: hcl.DiagError, Summary: "Service references not checked",
					Detail: fmt.Sprintf("The owners of the service %q in the namespace %s were not read: %s",
						ref.name, ref.namespace, sentence(err)),
					Subject: ref.rng,
				}}
			}
		}
	}

	c.datacenters()

	return c.diagnostics()
}

// readServiceJobs asks the host for the services of the jobs of r.
func (e *Engine) readServiceJobs(ctx context.Context, r *serviceRelease) error {
	for _, res := range r.result.Resources {
		if res.Kind != resource.KindJob {
			continue
		}

		js, err := e.inspector.JobServices(ctx, host.Job{ID: res.JobID, Namespace: res.JobNamespace, Spec: res.Spec})
		if err != nil {
			return fmt.Errorf("job %s: %w", res.JobID, err)
		}

		j := serviceJob{
			id: res.JobID, namespace: cmp.Or(js.Namespace, res.JobNamespace, r.ref.Namespace),
			datacenters: js.Datacenters, native: map[string]bool{}, lookups: js.Lookups,
		}

		for _, g := range js.Groups {
			for _, s := range g.Services {
				if s.Provider == nativeProvider {
					j.native[s.Name] = true
				}
			}
		}

		r.jobs = append(r.jobs, j)
	}

	return nil
}

// serviceRefs are the service references in the outputs of r, at any depth.
// One whose name or namespace is not known yet is left out; one whose
// shared is not known counts as shared, so that it is not refused for a
// value the plan can't see.
func serviceRefs(r *serviceRelease) []serviceRef {
	if r.result.OutputValues == cty.NilVal {
		return nil
	}

	ov, _ := r.result.OutputValues.UnmarkDeep()
	if !ov.IsKnown() || ov.IsNull() || !ov.Type().IsObjectType() {
		return nil
	}

	var out []serviceRef

	for _, name := range sortedAttributes(ov.Type()) {
		_ = cty.Walk(ov.GetAttr(name), func(_ cty.Path, v cty.Value) (bool, error) {
			if !lang.IsServiceRef(v) {
				return true, nil
			}

			svc, ns, shared := v.GetAttr("service"), v.GetAttr("namespace"), v.GetAttr("shared")
			if !svc.IsKnown() || svc.IsNull() || !ns.IsKnown() || ns.IsNull() {
				return false, nil
			}

			out = append(out, serviceRef{
				output: name, rng: r.outputRange(name), name: svc.AsString(), namespace: ns.AsString(),
				shared: !shared.IsKnown() || shared.IsNull() || shared.True(), value: v,
			})

			return false, nil
		})
	}

	return out
}

func sortedAttributes(t cty.Type) []string {
	names := make([]string, 0, len(t.AttributeTypes()))
	for name := range t.AttributeTypes() {
		names = append(names, name)
	}

	slices.Sort(names)

	return names
}

// outputRange is the range of the output block name of the module of r;
// that of the module block when not known.
func (r *serviceRelease) outputRange(name string) *hcl.Range {
	if r.module != nil {
		for _, b := range r.module.Outputs {
			if len(b.Labels) > 0 && b.Labels[0] == name {
				return b.DefRange.Ptr()
			}
		}
	}

	return r.rng
}

// collisions is check 2 for the reference ref of r.
func (c *serviceCheck) collisions(ctx context.Context, r *serviceRelease, ref serviceRef) error {
	for _, other := range c.planned {
		if other.ref != r.ref && other.registers(ref.namespace, ref.name) {
			c.collide(r, ref, "release "+releaseName(other.ref), hcl.DiagError)
		}
	}

	owners, err := c.e.inspector.ServiceOwners(ctx, ref.namespace, ref.name)
	if err != nil {
		return err
	}

	for _, o := range owners {
		switch {
		case o.Release != nil && (*o.Release == r.ref || c.inPlan[*o.Release]):
			// The release itself, or one whose rendered jobs were compared
			// above.
		case o.Release != nil && c.gone[*o.Release]:
			c.collide(r, ref, "release "+releaseName(*o.Release)+", which only an apply with prune removes", hcl.DiagWarning)
		case o.Release != nil:
			c.collide(r, ref, "release "+releaseName(*o.Release), hcl.DiagError)
		case c.jobOfPlan(ref.namespace, o.JobID):
			// A job of the plan not owned yet: the apply takes it.
		default:
			c.collide(r, ref, "job "+o.JobID+", which no release owns", hcl.DiagWarning)
		}
	}

	return nil
}

// jobOfPlan reports whether a release of the plan renders the job id of
// namespace.
func (c *serviceCheck) jobOfPlan(namespace, id string) bool {
	for _, r := range c.planned {
		for _, j := range r.jobs {
			if j.namespace == namespace && j.id == id {
				return true
			}
		}
	}

	return false
}

// collide reports that owner registers the name of ref too, once for each
// name, namespace and owner.
func (c *serviceCheck) collide(r *serviceRelease, ref serviceRef, owner string, severity hcl.DiagnosticSeverity) {
	key := ref.namespace + "\x00" + ref.name + "\x00" + owner
	if c.taken[key] {
		return
	}

	c.taken[key] = true

	c.add(checkCollision, r, ref.output, &hcl.Diagnostic{
		Severity: severity, Summary: "Service name taken",
		Detail:  fmt.Sprintf("service %q in namespace %q is also registered by %s", ref.name, ref.namespace, owner),
		Subject: ref.rng,
	})
}

// datacenters is check 3: each lookup of a service the plan registers
// natively. Without a filter, the job of the lookup runs in a datacenter of
// the jobs that register the service; with one, the filter names one of
// those (else the lookup is never met; a job that looks across datacenters
// on purpose is not warned of). Datacenters are patterns: when a side
// holds one, or is empty (every datacenter), the plan can't tell without
// the nodes and says nothing.
func (c *serviceCheck) datacenters() {
	for _, r := range c.planned {
		for _, j := range r.jobs {
			for _, l := range j.lookups {
				producers, found := c.producerDatacenters(cmp.Or(l.Namespace, j.namespace), l.Service)
				if !found {
					continue
				}

				if detail := lookupApart(j, l, producers); detail != "" {
					c.add(checkDatacenters, r, j.id, &hcl.Diagnostic{
						Severity: hcl.DiagWarning, Summary: "Datacenters apart", Detail: detail, Subject: r.rng,
					})
				}
			}
		}
	}
}

// producerDatacenters are the datacenters of the jobs of the plan that
// register name natively in namespace, sorted; found is false when none
// does.
func (c *serviceCheck) producerDatacenters(namespace, name string) (dcs []string, found bool) {
	for _, p := range c.planned {
		for _, pj := range p.jobs {
			if pj.registers(namespace, name) {
				found = true

				dcs = append(dcs, pj.datacenters...)
			}
		}
	}

	return sortedUnique(dcs), found
}

// lookupApart is the warning of check 3 for the lookup l of the job j, the
// service running in producers; empty for none.
func lookupApart(j serviceJob, l host.LookupDecl, producers []string) string {
	if !literalNames(producers) {
		return ""
	}

	if len(l.Datacenters) > 0 {
		filter := sortedUnique(l.Datacenters)
		if !literalNames(filter) || overlap(filter, producers) {
			return ""
		}

		return fmt.Sprintf("job %s: the datacenters filter %s of service %q matches none of its datacenters %s",
			j.id, strings.Join(filter, ", "), l.Service, strings.Join(producers, ", "))
	}

	if !literalNames(j.datacenters) || overlap(j.datacenters, producers) {
		return ""
	}

	return fmt.Sprintf("job %s runs in %s; service %q runs in %s",
		j.id, strings.Join(j.datacenters, ", "), l.Service, strings.Join(producers, ", "))
}

func sortedUnique(names []string) []string {
	out := slices.Clone(names)
	slices.Sort(out)

	return slices.Compact(out)
}

// literalNames reports whether names is not empty and holds no pattern.
func literalNames(names []string) bool {
	return len(names) > 0 && !slices.ContainsFunc(names, func(n string) bool { return strings.ContainsAny(n, "*?[") })
}

func overlap(a, b []string) bool {
	return slices.ContainsFunc(a, func(n string) bool { return slices.Contains(b, n) })
}

// add records a finding of r; the same diagnostic twice is one (two tasks
// of a job with one lookup, one reference twice in an output).
func (c *serviceCheck) add(check int, r *serviceRelease, key string, d *hcl.Diagnostic) {
	key = releaseName(r.ref) + "\x00" + key

	if slices.ContainsFunc(c.findings, func(f finding) bool {
		return f.check == check && f.key == key && f.diag.Detail == d.Detail
	}) {
		return
	}

	c.findings = append(c.findings, finding{check: check, key: key, diag: d})
}

// diagnostics are the findings by check, release, output or job, and text.
func (c *serviceCheck) diagnostics() hcl.Diagnostics {
	slices.SortStableFunc(c.findings, func(a, b finding) int {
		return cmp.Or(cmp.Compare(a.check, b.check), strings.Compare(a.key, b.key), strings.Compare(a.diag.Detail, b.diag.Detail))
	})

	diags := make(hcl.Diagnostics, 0, len(c.findings))
	for _, f := range c.findings {
		diags = append(diags, f.diag)
	}

	return diags
}

// sentence is the text of err as the end of a sentence: one period.
func sentence(err error) string {
	return strings.TrimRight(err.Error(), ".") + "."
}

// passedOn are the service references among the values a release was
// given, at any depth.
func passedOn(inputs cty.Value) []cty.Value {
	if inputs == cty.NilVal {
		return nil
	}

	var out []cty.Value

	v, _ := inputs.UnmarkDeep()
	_ = cty.Walk(v, func(_ cty.Path, v cty.Value) (bool, error) {
		if lang.IsServiceRef(v) {
			out = append(out, v)

			return false, nil
		}

		return true, nil
	})

	return out
}

// releaseName is a release as the messages name it: <namespace>/<name>.
func releaseName(ref host.ReleaseRef) string {
	return ref.Namespace + "/" + ref.Name
}

// removedReleases are the releases a plan uninstalls.
func removedReleases(plan *StackPlan) []host.ReleaseRef {
	var out []host.ReleaseRef

	for _, rp := range plan.Releases {
		if rp.Action == ActionRemove {
			out = append(out, rp.Release)
		}
	}

	return out
}
