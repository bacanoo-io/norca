// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/jobspec2"
	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// JobDecoder decodes job blocks with the job decoder of Norca. The job it
// returns is the JSON of Norca's API job, which the release API takes.
//
// The zero value is ready to use.
type JobDecoder struct{}

var _ host.JobDecoder = JobDecoder{}

// DecodeJob decodes the job block of spec. Errors are diagnostics with the
// position of the block or attribute they concern; a cancelled context is
// one too.
func (JobDecoder) DecodeJob(ctx context.Context, spec host.JobSpec) (host.Job, hcl.Diagnostics) {
	if spec.Block == nil {
		return host.Job{}, hcl.Diagnostics{{
			Severity: hcl.DiagError,
			Summary:  "No job block",
			Detail:   "The job decoder was given no block.",
		}}
	}

	if err := ctx.Err(); err != nil {
		return host.Job{}, hcl.Diagnostics{{
			Severity: hcl.DiagError,
			Summary:  "Job not decoded",
			Detail:   "The decoding was cancelled: " + err.Error() + ".",
			Subject:  spec.Block.DefRange.Ptr(),
		}}
	}

	job, diags := jobspec2.DecodeJob(spec.Block, spec.EvalContext)
	if diags.HasErrors() {
		return host.Job{}, diags
	}

	if spec.Hook != nil {
		writeHook(job, spec.Hook)
	}

	data, err := encodeJob(job, jobNamespace(job, spec.EvalContext), jobRegion(job, spec.EvalContext))
	if err != nil {
		return host.Job{}, append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Job not encoded",
			Detail:   "The decoded job could not be encoded: " + err.Error() + ".",
			Subject:  spec.Block.DefRange.Ptr(),
		})
	}

	decoded := host.Job{Spec: data}
	if job.ID != nil {
		decoded.ID = *job.ID
	}

	if job.Namespace != nil {
		decoded.Namespace = *job.Namespace
	}

	return decoded, diags
}

// encodeJob resolves the runtime references of a job (package runref) and
// encodes it as JSON. In the data of a task template a reference is written
// for the template ({{ env "X" }}, a lookup of a secret), and a service
// with a gate adds its lookup to the task as well (placeTemplates); a
// service in the env or the config of a task becomes a service lookup of
// the task and the reference ${service.<label>.addresses} (design
// service-lookups 6);
// everywhere else a reference is written as ${X}, which the client
// interpolates, and one only a template or a task can resolve is an error.
// namespace is that of the job: a template looks up the services of it,
// and a lookup of it names none (runref InNamespace). region is that of the
// job: a lookup reads only the services of it.
func encodeJob(job *api.Job, namespace, region string) ([]byte, error) {
	var gates []templateGate

	for _, tg := range job.TaskGroups {
		for _, task := range tg.Tasks {
			placed, err := placeTemplates(tg, task, namespace, region)
			if err != nil {
				return nil, err
			}

			gates = append(gates, placed...)

			if err := (taskLookups{task: task, region: region}).place(); err != nil {
				return nil, err
			}
		}
	}

	// When all are known: a gate can be met by a group that comes later.
	for _, g := range gates {
		if err := g.checkOwnGroup(job, namespace); err != nil {
			return nil, err
		}
	}

	data, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}

	// What is left is outside the templates, and a service outside the
	// env and the config of a task. A part has no character JSON escapes,
	// so it is replaced in the encoded text, by the JSON of what it
	// resolves to.
	text, err := runref.Replace(string(data), func(p runref.Part) (string, error) {
		if isService(p) {
			return "", fmt.Errorf("%s(): %w", p.Function(), errTaskOnly)
		}

		s, err := p.Resolve(runref.PlaceJob)
		if err != nil {
			return "", err
		}

		quoted, err := json.Marshal(s)
		if err != nil {
			return "", err
		}

		return string(quoted[1 : len(quoted)-1]), nil
	})
	if err != nil {
		return nil, err
	}

	return []byte(text), nil
}

// placeTemplates writes the references in the data of the templates of
// task, a task of tg, for the template, in a job of namespace and region. A
// service with a gate (runref Part.Gate: a service_ref, wait = true or a
// lookup option) also adds its lookup to the task, which the template does
// not read: the task waits for the instances before its first render
// (design service-lookups 15). It returns these gates, for checkOwnGroup.
func placeTemplates(tg *api.TaskGroup, task *api.Task, namespace, region string) ([]templateGate, error) {
	var gates []templateGate

	for _, tmpl := range task.Templates {
		if tmpl.EmbeddedTmpl == nil {
			continue
		}

		// In the delimiters of the template: with {{ }} in one of [[ ]]
		// the task reads the reference as text.
		var delims runref.Delims
		if tmpl.LeftDelim != nil {
			delims.Left = *tmpl.LeftDelim
		}

		if tmpl.RightDelim != nil {
			delims.Right = *tmpl.RightDelim
		}

		data, err := runref.Replace(*tmpl.EmbeddedTmpl, func(p runref.Part) (string, error) {
			if err := checkRegion(p, region); err != nil {
				return "", err
			}

			text, err := p.InNamespace(namespace).ResolveIn(runref.PlaceTemplate, delims)
			if err != nil {
				return "", err
			}

			// The gate is written as a job attribute writes the lookup, so
			// that a lookup of both with the same options is one.
			if spec, ok := p.Gate(); ok {
				sl, err := serviceLookup(p, spec)
				if err != nil {
					return "", err
				}

				task.AddServiceLookup(sl)

				gates = append(gates, templateGate{part: p, spec: spec, group: tg, task: task})
			}

			return text, nil
		})
		if err != nil {
			return nil, fmt.Errorf("template of task %s: %w", task.Name, err)
		}

		tmpl.EmbeddedTmpl = &data
	}

	return gates, nil
}

// templateGate is the gate of a part in a template of task, a task of group.
type templateGate struct {
	part  runref.Part
	spec  runref.LookupSpec
	group *api.TaskGroup
	task  *api.Task
}

// checkOwnGroup refuses a gate that waits for a service of namespace, that of
// the job, that its own group registers in a task or in a group service with
// checks: the service registers only once the task runs, so the gate could
// never be met, unless another group of the job brings the service up. It
// mirrors Norca's rule (norca/structs Job.validateServiceLookupsMet) on the
// API job, so that the module author gets an error that names the call and the
// way out instead of Norca's, which names a generated label; keep the two in
// step.
func (g templateGate) checkOwnGroup(job *api.Job, namespace string) error {
	if g.spec.Namespace != "" && g.spec.Namespace != namespace {
		return nil
	}

	if !registersService(g.group, g.spec.Service) || bringsUpService(job, g.spec.Service, namespace) {
		return nil
	}

	var group string
	if g.group.Name != nil {
		group = *g.group.Name
	}

	return fmt.Errorf("template of task %s: %s(): service %q is registered by group %q "+
		"(in a task or in a group service with checks), so the task cannot wait for it before it starts; "+
		"give wait = false to read it without waiting", g.task.Name, g.part.Function(), g.spec.Service, group)
}

// registersService reports whether tg registers a service of that name in a
// task or in a group service with checks, as TaskGroup.registersService of
// norca/structs.
func registersService(tg *api.TaskGroup, name string) bool {
	return slices.ContainsFunc(tg.Services, func(s *api.Service) bool {
		return s != nil && s.Name == name && len(s.Checks) > 0
	}) || slices.ContainsFunc(tg.Tasks, func(t *api.Task) bool {
		return t != nil && slices.ContainsFunc(t.Services, func(s *api.Service) bool {
			return s != nil && s.Name == name
		})
	})
}

// bringsUpService reports whether a group of the job registers a service of
// that name without a wait for the same service, as Job.bringsUpService of
// norca/structs. The gates of the templates are lookups of their tasks by now.
func bringsUpService(job *api.Job, name, namespace string) bool {
	return slices.ContainsFunc(job.TaskGroups, func(tg *api.TaskGroup) bool {
		if tg == nil {
			return false
		}

		if slices.ContainsFunc(tg.Services, func(s *api.Service) bool {
			return s != nil && s.Name == name && len(s.Checks) == 0
		}) {
			return true
		}

		waits := slices.ContainsFunc(tg.Tasks, func(t *api.Task) bool {
			return t != nil && slices.ContainsFunc(t.ServiceLookups, func(l *api.ServiceLookup) bool {
				return l != nil && l.Service == name && (l.Namespace == "" || l.Namespace == namespace)
			})
		})

		return !waits && registersService(tg, name)
	})
}

// errTaskOnly is the error of a service found where neither a lookup of a
// task nor a task template reads it.
var errTaskOnly = errors.New("can be used only in a task's env, args and config, or a task template")

// errJoinFirst is the error of the addresses of a service found as the
// items of a list in a job attribute, where the client gives them as one
// string.
var errJoinFirst = errors.New(`in a job attribute the addresses are one string; join them first, ` +
	`e.g. join(",", service_addresses(...))`)

// errNoWait is the error of a lookup of a job attribute whose call gave
// wait = false: the client resolves a job attribute once, after the wait.
var errNoWait = errors.New("wait = false is for a task template; a job attribute always waits")

// errOtherRegion is the error of a service reference of a region other
// than the job's (design service-lookups 7.2).
var errOtherRegion = errors.New("a lookup reads only its own region")

// isService reports whether p is the address or the addresses of a
// service.
func isService(p runref.Part) bool {
	return p.Kind == runref.KindService || p.Kind == runref.KindServices
}

// checkRegion refuses a service of a service reference whose region is
// not region, that of the job.
func checkRegion(p runref.Part, region string) error {
	if !isService(p) || p.Region == "" || p.Region == region {
		return nil
	}

	return fmt.Errorf("%s(): the service_ref is of region %q, the job runs in %q; %w",
		p.Function(), p.Region, region, errOtherRegion)
}

// taskLookups writes the services in the env and the config (its args
// too) of a task as service lookups of the task, in a job of region. The
// other parts are left to encodeJob. Maps are walked in the order of their
// keys, so that the lookups are added in the same order each time.
type taskLookups struct {
	task   *api.Task
	region string
}

// place writes the services of the task.
func (l taskLookups) place() error {
	for _, k := range slices.Sorted(maps.Keys(l.task.Env)) {
		s, err := l.text(l.task.Env[k])
		if err != nil {
			return fmt.Errorf("env %s of task %s: %w", k, l.task.Name, err)
		}

		l.task.Env[k] = s
	}

	if err := l.object("config", l.task.Config); err != nil {
		return fmt.Errorf("task %s: %w", l.task.Name, err)
	}

	return nil
}

// value returns v, a value of the config at path, with its services
// written.
func (l taskLookups) value(path string, v any) (any, error) {
	switch v := v.(type) {
	case string:
		s, err := l.text(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}

		return s, nil
	case []any:
		return l.list(path, v)
	case map[string]any:
		return v, l.object(path, v)
	case []map[string]any:
		for i, m := range v {
			if err := l.object(fmt.Sprintf("%s[%d]", path, i), m); err != nil {
				return nil, err
			}
		}

		return v, nil
	default:
		return v, nil
	}
}

// object writes the services of m, an object of the config at path.
func (l taskLookups) object(path string, m map[string]any) error {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		v, err := l.value(path+"."+k, m[k])
		if err != nil {
			return err
		}

		m[k] = v
	}

	return nil
}

// list writes the services of items, a list of the config at path. The
// list service_addresses() gives, of its one placeholder, stands for all
// the addresses, which the client gives as one string: as an item of a
// list it is that string (args = ["--peers", service_addresses("p")]); as
// a value it is a list of that string.
func (l taskLookups) list(path string, items []any) ([]any, error) {
	if p, ok := addressesList(items); ok {
		ref, err := l.lookup(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}

		return []any{ref}, nil
	}

	for i, item := range items {
		at := fmt.Sprintf("%s[%d]", path, i)

		if inner, ok := item.([]any); ok {
			if p, ok := addressesList(inner); ok {
				ref, err := l.lookup(p)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", at, err)
				}

				items[i] = ref

				continue
			}
		}

		v, err := l.value(at, item)
		if err != nil {
			return nil, err
		}

		items[i] = v
	}

	return items, nil
}

// addressesList returns the part of items when they are the list that
// service_addresses() gives: one string that is all one part of
// KindServices, which neither join() nor an encoder wrote.
func addressesList(items []any) (runref.Part, bool) {
	if len(items) != 1 {
		return runref.Part{}, false
	}

	s, ok := items[0].(string)
	if !ok || !runref.Contains(s) {
		return runref.Part{}, false
	}

	segs, err := runref.Split(s)
	if err != nil || len(segs) != 1 || segs[0].Part == nil {
		return runref.Part{}, false
	}

	p := *segs[0].Part

	return p, p.Kind == runref.KindServices && !p.Joined && !p.Placed
}

// text writes the services of s, a string of the env or the config. The
// addresses of a service are one string there only once join() made them
// one; as the items of a list (an item of a longer list, the list an
// encoder wrote) they are refused.
func (l taskLookups) text(s string) (string, error) {
	return runref.Replace(s, func(p runref.Part) (string, error) {
		switch {
		case !isService(p):
			return p.String(), nil
		case p.Kind == runref.KindServices && !p.Joined:
			return "", fmt.Errorf("%s(): %w", p.Function(), errJoinFirst)
		default:
			return l.lookup(p)
		}
	})
}

// lookup adds the lookup of p to the task and returns the reference to it.
// A min of zero is none, the default of the lookup: a call without min and
// one with min = 1 are one lookup. A call with wait = false is refused: the
// client resolves a job attribute once, after the wait.
func (l taskLookups) lookup(p runref.Part) (string, error) {
	if err := checkRegion(p, l.region); err != nil {
		return "", err
	}

	if p.NoWait {
		return "", fmt.Errorf("%s(): %w", p.Function(), errNoWait)
	}

	sl, err := serviceLookup(p, p.LookupSpec())
	if err != nil {
		return "", err
	}

	return p.LookupRef(l.task.AddServiceLookup(sl)), nil
}

// serviceLookup returns the service_lookup block of spec, the lookup of p.
// A min of zero is none, the default of the lookup.
func serviceLookup(p runref.Part, spec runref.LookupSpec) (*api.ServiceLookup, error) {
	sl := &api.ServiceLookup{
		Service:     spec.Service,
		Namespace:   spec.Namespace,
		Datacenters: spec.Datacenters,
		Tag:         spec.Tag,
		ExcludeSelf: spec.ExcludeSelf,
		Scheme:      spec.Scheme,
	}

	if spec.Min > 0 {
		sl.Min = new(spec.Min)
	}

	if spec.Timeout != "" {
		d, err := time.ParseDuration(spec.Timeout)
		if err != nil {
			return nil, fmt.Errorf("%s(): the timeout %q is not a duration: %w", p.Function(), spec.Timeout, err)
		}

		sl.Timeout = &d
	}

	if spec.NoPort {
		sl.Port = new(false)
	}

	if spec.Separator != "" {
		sl.Separator = new(spec.Separator)
	}

	return sl, nil
}

// jobNamespace returns the namespace of job: its own, or, without one, that
// of the release, rigger.namespace of ctx (host.Job). Empty when neither is
// known.
func jobNamespace(job *api.Job, ctx *hcl.EvalContext) string {
	if job.Namespace != nil && *job.Namespace != "" {
		return *job.Namespace
	}

	return riggerFact(ctx, "namespace")
}

// jobRegion returns the region of job: its own, or, without one, that of
// the release, rigger.region of ctx. Empty when neither is known.
func jobRegion(job *api.Job, ctx *hcl.EvalContext) string {
	if job.Region != nil && *job.Region != "" {
		return *job.Region
	}

	return riggerFact(ctx, "region")
}

// riggerFact returns the attribute name of rigger in ctx or a parent of
// it, a string. Empty when it is not known.
func riggerFact(ctx *hcl.EvalContext, name string) string {
	for ; ctx != nil; ctx = ctx.Parent() {
		rigger, ok := ctx.Variables["rigger"]
		if !ok {
			continue
		}

		rigger, _ = rigger.UnmarkDeep()
		if !rigger.IsKnown() || rigger.IsNull() || !rigger.Type().IsObjectType() || !rigger.Type().HasAttribute(name) {
			return ""
		}

		v := rigger.GetAttr(name)
		if !v.IsKnown() || v.IsNull() || v.Type() != cty.String {
			return ""
		}

		return v.AsString()
	}

	return ""
}

// writeHook writes a hook into the meta of a job, where the release API of
// Norca reads it.
func writeHook(job *api.Job, h *resource.Hook) {
	if job.Meta == nil {
		job.Meta = map[string]string{}
	}

	job.Meta[api.ReleaseMetaHook] = strings.Join(h.On, ",")
	job.Meta[api.ReleaseMetaHookWeight] = strconv.Itoa(h.Weight)

	if h.Timeout != "" {
		job.Meta[api.ReleaseMetaHookTimeout] = h.Timeout
	}

	if h.Delete != "" {
		job.Meta[api.ReleaseMetaHookDelete] = h.Delete
	}
}
