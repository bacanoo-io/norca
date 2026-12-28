// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	multierror "github.com/hashicorp/go-multierror"

	"github.com/bacanoo-io/norca/norca/helper/flatmap"
)

// ServiceLookup is a service_lookup block of a task: the task waits at its
// start until the named service of the built-in catalog has Min healthy
// instances, and reads the addresses through ${service.<label>.*}.
type ServiceLookup struct {
	// Label is the label of the block; the references use it.
	Label string

	// Service is the name of the service in the catalog.
	Service string

	// Namespace of the service; empty is the namespace of the job.
	Namespace string

	// Datacenters limits the instances to these datacenters; empty is all
	// datacenters of the region.
	Datacenters []string

	// Tag limits the instances to those carrying the tag.
	Tag string

	// Min is the number of healthy instances to wait for.
	Min int

	// Timeout is how long the task waits for Min instances.
	Timeout time.Duration

	// ExcludeSelf leaves out the instances of the task's own allocation.
	ExcludeSelf bool

	// Scheme is put in front of every address ("redis://host:port").
	Scheme string

	// Port tells whether the addresses carry the port.
	Port bool

	// Separator joins the addresses of ${service.<label>.addresses}.
	Separator string
}

// Copy returns a deep copy of the lookup.
func (l *ServiceLookup) Copy() *ServiceLookup {
	if l == nil {
		return nil
	}
	nl := *l
	nl.Datacenters = slices.Clone(l.Datacenters)
	return &nl
}

// Equal reports whether both lookups are the same.
func (l *ServiceLookup) Equal(o *ServiceLookup) bool {
	if l == nil || o == nil {
		return l == o
	}
	return l.Label == o.Label &&
		l.Service == o.Service &&
		l.Namespace == o.Namespace &&
		slices.Equal(l.Datacenters, o.Datacenters) &&
		l.Tag == o.Tag &&
		l.Min == o.Min &&
		l.Timeout == o.Timeout &&
		l.ExcludeSelf == o.ExcludeSelf &&
		l.Scheme == o.Scheme &&
		l.Port == o.Port &&
		l.Separator == o.Separator
}

func copyServiceLookups(in []*ServiceLookup) []*ServiceLookup {
	if in == nil {
		return nil
	}
	out := make([]*ServiceLookup, len(in))
	for i, l := range in {
		out[i] = l.Copy()
	}
	return out
}

// serviceLookupDiffs diffs the service_lookup blocks of a task, matched by
// label. If contextual diff is enabled, unchanged fields are returned too.
func serviceLookupDiffs(old, new []*ServiceLookup, contextual bool) []*ObjectDiff {
	oldByLabel := make(map[string]*ServiceLookup, len(old))
	for _, l := range old {
		oldByLabel[l.Label] = l
	}
	newByLabel := make(map[string]*ServiceLookup, len(new))
	for _, l := range new {
		newByLabel[l.Label] = l
	}

	var diffs []*ObjectDiff
	for label, o := range oldByLabel {
		if d := serviceLookupDiff(o, newByLabel[label], contextual); d != nil {
			diffs = append(diffs, d)
		}
	}
	for label, n := range newByLabel {
		if _, ok := oldByLabel[label]; !ok {
			if d := serviceLookupDiff(nil, n, contextual); d != nil {
				diffs = append(diffs, d)
			}
		}
	}
	sort.Sort(ObjectDiffs(diffs))
	return diffs
}

// serviceLookupDiff diffs two lookups of the same label.
func serviceLookupDiff(old, new *ServiceLookup, contextual bool) *ObjectDiff {
	diff := &ObjectDiff{Type: DiffTypeNone, Name: "ServiceLookup"}
	var oldPrimitiveFlat, newPrimitiveFlat map[string]string

	switch {
	case reflect.DeepEqual(old, new):
		return nil
	case old == nil:
		diff.Type = DiffTypeAdded
		newPrimitiveFlat = flatmap.Flatten(new, nil, true)
	case new == nil:
		diff.Type = DiffTypeDeleted
		oldPrimitiveFlat = flatmap.Flatten(old, nil, true)
	default:
		diff.Type = DiffTypeEdited
		oldPrimitiveFlat = flatmap.Flatten(old, nil, true)
		newPrimitiveFlat = flatmap.Flatten(new, nil, true)
	}

	diff.Fields = fieldDiffs(oldPrimitiveFlat, newPrimitiveFlat, contextual)
	if old == nil {
		old = &ServiceLookup{}
	}
	if new == nil {
		new = &ServiceLookup{}
	}
	if dDiff := listDiff(old.Datacenters, new.Datacenters, "Datacenters", contextual); dDiff != nil {
		diff.Objects = append(diff.Objects, dDiff)
	}
	return diff
}

// serviceLookupRefRe matches ${service.<label>.<attribute>}.
var serviceLookupRefRe = regexp.MustCompile(`\$\{service\.([^.}]+)\.([^}]*)\}`)

// serviceLookupAttrs are the attributes a reference can read.
var serviceLookupAttrs = []string{"addresses", "address", "count"}

// ServiceLookupRef is one ${service.<label>.<attr>} reference in a string.
type ServiceLookupRef struct {
	Label string
	Attr  string
}

// ServiceLookupRefs returns the references to service lookups in s.
func ServiceLookupRefs(s string) []ServiceLookupRef {
	var refs []ServiceLookupRef
	for _, m := range serviceLookupRefRe.FindAllStringSubmatch(s, -1) {
		refs = append(refs, ServiceLookupRef{Label: m[1], Attr: m[2]})
	}
	return refs
}

// malformedServiceLookupRefs returns the text after every "${service." in s
// that is not a complete ${service.<label>.<attr>} reference, such as
// "${service.a}" or "${service.a", for the error messages.
func malformedServiceLookupRefs(s string) []string {
	const prefix = "${service."
	var bad []string
	for off := 0; ; {
		i := strings.Index(s[off:], prefix)
		if i < 0 {
			return bad
		}
		start := off + i
		if loc := serviceLookupRefRe.FindStringIndex(s[start:]); loc == nil || loc[0] != 0 {
			bad = append(bad, s[start:])
		}
		off = start + len(prefix)
	}
}

// Validate checks one lookup. The defaults are filled in before this runs, so
// an empty separator or a zero min or timeout is an error here.
func (l *ServiceLookup) Validate() error {
	var mErr multierror.Error
	if err := (&Service{}).ValidateName(l.Label); err != nil {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup label %q is invalid: %w", l.Label, err))
	}
	switch {
	case l.Service == "":
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q is missing the service", l.Label))
	case strings.Contains(l.Service, "${"):
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: service %q is not interpolated: a lookup takes the literal name of a service", l.Label, l.Service))
	default:
		if err := (&Service{}).ValidateName(l.Service); err != nil {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: service %q is invalid: %w", l.Label, l.Service, err))
		}
	}
	switch {
	case l.Namespace == "":
	case l.Namespace == AllNamespacesSentinel || strings.Contains(l.Namespace, "*"):
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: namespace %q is a wildcard: a lookup reads one namespace", l.Label, l.Namespace))
	case strings.Contains(l.Namespace, "${"):
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: namespace %q is not interpolated: a lookup takes the literal name of a namespace", l.Label, l.Namespace))
	case !validNamespaceName.MatchString(l.Namespace):
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: namespace %q is invalid, must match regex %s", l.Label, l.Namespace, validNamespaceName))
	}
	for i, dc := range l.Datacenters {
		switch {
		case dc == "":
			mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: datacenter %d must be a non-empty string", l.Label, i+1))
		case strings.Contains(dc, "${"):
			mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: datacenter %q is not interpolated: a lookup takes literal datacenter names or patterns", l.Label, dc))
		}
	}
	if strings.Contains(l.Tag, "${") {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: tag %q is not interpolated: a lookup takes a literal tag", l.Label, l.Tag))
	}
	if l.Min < 1 {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: min must be at least 1, got %d", l.Label, l.Min))
	}
	if l.Timeout <= 0 {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: timeout must be positive, got %s", l.Label, l.Timeout))
	}
	if l.Separator == "" {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %q: separator must not be empty", l.Label))
	}
	return mErr.ErrorOrNil()
}

// serviceLookupRefErrors returns the errors of the references in s, the value
// of the field where: a malformed one, one of a label that is not in labels,
// and one of an unknown attribute. The text lacks says who has no lookup of
// the label ("the task has no").
func serviceLookupRefErrors(where, s, lacks string, labels map[string]struct{}) []error {
	var errs []error
	for _, bad := range malformedServiceLookupRefs(s) {
		errs = append(errs, fmt.Errorf("%s has the malformed reference %q: use ${service.<label>.<attribute>} with one of %s", where, bad, strings.Join(serviceLookupAttrs, ", ")))
	}
	for _, ref := range ServiceLookupRefs(s) {
		if _, ok := labels[ref.Label]; !ok {
			errs = append(errs, fmt.Errorf("%s references ${service.%s.%s}, but %s service_lookup %q", where, ref.Label, ref.Attr, lacks, ref.Label))
		} else if !slices.Contains(serviceLookupAttrs, ref.Attr) {
			errs = append(errs, fmt.Errorf("%s references ${service.%s.%s}: unknown attribute %q, use one of %s", where, ref.Label, ref.Attr, ref.Attr, strings.Join(serviceLookupAttrs, ", ")))
		}
	}
	return errs
}

// misplacedServiceLookupRef returns an error when s, the value of the field
// where, has a ${service.} reference. It is for the fields the client
// interpolates without the lookups: the text would stay as it is.
func misplacedServiceLookupRef(where, s string) error {
	if !strings.Contains(s, "${service.") {
		return nil
	}
	return fmt.Errorf("%s uses a ${service.} reference: only the env and config of the task with the service_lookup can", where)
}

// validateServiceLookups checks the lookups of the task and that every
// ${service.*} reference of the task names one of them.
func (t *Task) validateServiceLookups() error {
	var mErr multierror.Error

	labels := make(map[string]struct{}, len(t.ServiceLookups))
	for i, l := range t.ServiceLookups {
		if l == nil {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup %d is empty", i+1))
			continue
		}
		if err := l.Validate(); err != nil {
			mErr.Errors = append(mErr.Errors, err)
		}
		if _, dup := labels[l.Label]; dup {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("service_lookup label %q is duplicate", l.Label))
		}
		labels[l.Label] = struct{}{}
	}

	check := func(where, s string) {
		mErr.Errors = append(mErr.Errors, serviceLookupRefErrors(where, s, "the task has no", labels)...)
	}
	refuse := func(where, s string) {
		if err := misplacedServiceLookupRef(where, s); err != nil {
			mErr.Errors = append(mErr.Errors, err)
		}
	}

	for k, v := range t.Env {
		check(fmt.Sprintf("env %q", k), v)
	}
	walkStrings(reflect.ValueOf(t.Config), func(s string) { check("config", s) })

	// A reference needs the task's own lookup; a template cannot read it.
	// Its paths are interpolated after the lookups are resolved.
	for i, tmpl := range t.Templates {
		if tmpl == nil {
			continue
		}
		if strings.Contains(tmpl.EmbeddedTmpl, "${service.") {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("template %d (%s) uses a ${service.} reference: only env and config can", i+1, tmpl.DestPath))
		}
		check(fmt.Sprintf("template %d source", i+1), tmpl.SourcePath)
		check(fmt.Sprintf("template %d destination", i+1), tmpl.DestPath)
	}

	// The client mounts the volumes and fetches the artifacts before it
	// resolves the lookups. The names of the options and headers are not
	// interpolated.
	for i, a := range t.Artifacts {
		if a == nil {
			continue
		}
		where := fmt.Sprintf("artifact %d", i+1)
		refuse(where+" source", a.GetterSource)
		refuse(where+" destination", a.RelativeDest)
		for k, v := range a.GetterOptions {
			refuse(fmt.Sprintf("%s option %q", where, k), v)
		}
		for k, v := range a.GetterHeaders {
			refuse(fmt.Sprintf("%s header %q", where, k), v)
		}
	}
	for i, m := range t.VolumeMounts {
		if m != nil {
			refuse(fmt.Sprintf("volume_mount %d destination", i+1), m.Destination)
		}
	}
	return mErr.ErrorOrNil()
}

// walkStrings calls fn for every string inside v, descending into maps,
// slices, arrays, pointers and interfaces.
func walkStrings(v reflect.Value, fn func(string)) {
	switch v.Kind() {
	case reflect.String:
		fn(v.String())
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			walkStrings(v.Elem(), fn)
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			walkStrings(v.MapIndex(k), fn)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			walkStrings(v.Index(i), fn)
		}
	}
}

// validateServiceLookupsOutsideTasks refuses ${service.} references in the
// places a lookup cannot reach: job and group meta, services and the group
// network.
func (j *Job) validateServiceLookupsOutsideTasks() error {
	var mErr multierror.Error

	check := func(where, s string) {
		if err := misplacedServiceLookupRef(where, s); err != nil {
			mErr.Errors = append(mErr.Errors, err)
		}
	}
	checkMap := func(where string, m map[string]string) {
		for k, v := range m {
			check(fmt.Sprintf("%s %q", where, k), v)
		}
	}
	checkService := func(where string, s *Service) {
		if s == nil {
			return
		}
		where = fmt.Sprintf("%s service %q", where, s.Name)
		for _, v := range []string{s.Name, s.Address, s.PortLabel, s.AddressMode, s.TaskName, s.Namespace} {
			check(where, v)
		}
		for _, v := range s.Tags {
			check(where+" tag", v)
		}
		for _, v := range s.CanaryTags {
			check(where+" canary tag", v)
		}
		checkMap(where+" meta", s.Meta)
		checkMap(where+" canary meta", s.CanaryMeta)
		checkMap(where+" tagged address", s.TaggedAddresses)
		for _, c := range s.Checks {
			if c == nil {
				continue
			}
			cw := fmt.Sprintf("%s check %q", where, c.Name)
			for _, v := range []string{c.Name, c.Type, c.Command, c.Path, c.Protocol, c.PortLabel, c.AddressMode,
				c.TLSServerName, c.Method, c.GRPCService, c.TaskName, c.Body} {
				check(cw, v)
			}
			for _, a := range c.Args {
				check(cw+" arg", a)
			}
			for k, vs := range c.Header {
				check(cw+" header name", k)
				for _, v := range vs {
					check(cw+" header", v)
				}
			}
		}
	}

	// The client interpolates the names of a service's meta and tagged
	// addresses too. For a service of a group it does so without the lookups.
	checkNames := func(where string, m map[string]string) {
		for k := range m {
			check(where+" name", k)
		}
	}
	// The client interpolates the names and the strings at the top level of
	// an opaque config, not the values nested in it.
	checkConfig := func(where string, m map[string]any) {
		for k, v := range m {
			check(where+" name", k)
			if s, ok := v.(string); ok {
				check(fmt.Sprintf("%s %q", where, k), s)
			}
		}
	}
	checkConnect := func(where string, c *ConsulConnect) {
		if c == nil {
			return
		}
		// The sidecar_task is part of the injected task, which is validated
		// as every other one.
		if sc := c.SidecarService; sc != nil {
			check(where+" sidecar_service port", sc.Port)
			for _, v := range sc.Tags {
				check(where+" sidecar_service tag", v)
			}
			if p := sc.Proxy; p != nil {
				check(where+" proxy local_service_address", p.LocalServiceAddress)
				checkConfig(where+" proxy config", p.Config)
				if p.Expose != nil {
					for _, e := range p.Expose.Paths {
						for _, v := range []string{e.Path, e.Protocol, e.ListenerPort} {
							check(where+" proxy expose path", v)
						}
					}
				}
				for _, u := range p.Upstreams {
					for _, v := range []string{u.DestinationName, u.Datacenter, u.LocalBindAddress} {
						check(where+" upstream", v)
					}
					checkConfig(where+" upstream config", u.Config)
				}
			}
		}
		if c.Gateway == nil {
			return
		}
		if p := c.Gateway.Proxy; p != nil {
			for k, a := range p.EnvoyGatewayBindAddresses {
				check(where+" gateway bind address name", k)
				if a != nil {
					check(fmt.Sprintf("%s gateway bind address %q", where, k), a.Address)
				}
			}
			checkConfig(where+" gateway proxy config", p.Config)
		}
		if c.Gateway.Ingress != nil {
			for _, l := range c.Gateway.Ingress.Listeners {
				if l == nil {
					continue
				}
				for _, s := range l.Services {
					if s == nil {
						continue
					}
					for _, v := range append([]string{s.Name}, s.Hosts...) {
						check(where+" gateway ingress service", v)
					}
				}
			}
		}
	}
	// checkNetwork checks a network of the group. The hostname is set before
	// the tasks start. Every task gets the DNS configuration interpolated
	// with its own lookups, so one task with the lookup is enough.
	checkNetwork := func(tg *TaskGroup, n *NetworkResource) {
		if n == nil {
			return
		}
		where := fmt.Sprintf("group %q network", tg.Name)
		check(where+" hostname", n.Hostname)
		if n.DNS == nil {
			return
		}
		labels := make(map[string]struct{})
		for _, t := range tg.Tasks {
			if t == nil {
				continue
			}
			for _, l := range t.ServiceLookups {
				if l != nil {
					labels[l.Label] = struct{}{}
				}
			}
		}
		for _, f := range []struct {
			name   string
			values []string
		}{{"server", n.DNS.Servers}, {"search", n.DNS.Searches}, {"option", n.DNS.Options}} {
			for _, v := range f.values {
				mErr.Errors = append(mErr.Errors, serviceLookupRefErrors(where+" dns "+f.name, v, "no task of the group has a", labels)...)
			}
		}
	}

	checkMap("job meta", j.Meta)
	for _, tg := range j.TaskGroups {
		if tg == nil {
			continue
		}
		checkMap(fmt.Sprintf("group %q meta", tg.Name), tg.Meta)
		for _, n := range tg.Networks {
			checkNetwork(tg, n)
		}
		for _, s := range tg.Services {
			if s == nil {
				continue
			}
			checkService(fmt.Sprintf("group %q", tg.Name), s)
			where := fmt.Sprintf("group %q service %q", tg.Name, s.Name)
			checkNames(where+" meta", s.Meta)
			checkNames(where+" canary meta", s.CanaryMeta)
			checkNames(where+" tagged address", s.TaggedAddresses)
			checkConnect(where+" connect", s.Connect)
		}
		for _, t := range tg.Tasks {
			if t == nil {
				continue
			}
			checkMap(fmt.Sprintf("task %q meta", t.Name), t.Meta)
			for _, s := range t.Services {
				checkService(fmt.Sprintf("task %q", t.Name), s)
			}
		}
	}
	return mErr.ErrorOrNil()
}

// validateServiceLookupsMet refuses a lookup that can never be met: one for a
// service of the job's own namespace that the same group registers either in
// a task or in a group service with checks. The task waits for the service
// before it starts, the service only registers once the allocation is
// running, and the checks of a group service need the tasks too. A group
// service without checks registers with the group network and can be met, and
// so can a service that another group of the job registers as well.
func (j *Job) validateServiceLookupsMet() error {
	var mErr multierror.Error

	if err := j.validateServiceLookupsOutsideTasks(); err != nil {
		mErr.Errors = append(mErr.Errors, err)
	}

	for _, tg := range j.TaskGroups {
		if tg == nil {
			continue
		}
		for _, t := range tg.Tasks {
			if t == nil {
				continue
			}
			for _, l := range t.ServiceLookups {
				if l == nil || (l.Namespace != "" && l.Namespace != j.Namespace) {
					continue
				}
				if tg.registersService(l.Service) && !j.bringsUpService(l.Service) {
					mErr.Errors = append(mErr.Errors, fmt.Errorf(
						"service_lookup %q of task %q waits for service %q, which group %q registers in a task or in a group service with checks, so it can never be met; only a group service without checks can be waited for by its own group",
						l.Label, t.Name, l.Service, tg.Name))
				}
			}
		}
	}
	if len(mErr.Errors) == 0 {
		return nil
	}
	return &mErr
}

// bringsUpService tells whether a group of the job registers a service of that
// name without a wait for the same service: in a group service without checks,
// or in any way when none of its tasks looks it up.
func (j *Job) bringsUpService(name string) bool {
	return slices.ContainsFunc(j.TaskGroups, func(tg *TaskGroup) bool {
		if tg == nil {
			return false
		}
		if slices.ContainsFunc(tg.Services, func(s *Service) bool {
			return s != nil && s.Name == name && len(s.Checks) == 0
		}) {
			return true
		}
		waits := slices.ContainsFunc(tg.Tasks, func(t *Task) bool {
			return t != nil && slices.ContainsFunc(t.ServiceLookups, func(l *ServiceLookup) bool {
				return l != nil && l.Service == name && (l.Namespace == "" || l.Namespace == j.Namespace)
			})
		})
		return !waits && tg.registersService(name)
	})
}

// registersService tells whether the group registers a service of that name
// in a task or in a group service that has checks.
func (tg *TaskGroup) registersService(name string) bool {
	for _, s := range tg.Services {
		if s != nil && s.Name == name && len(s.Checks) > 0 {
			return true
		}
	}
	for _, t := range tg.Tasks {
		if t == nil {
			continue
		}
		for _, s := range t.Services {
			if s != nil && s.Name == name {
				return true
			}
		}
	}
	return false
}
