// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/go-multierror"
)

// Native mTLS (Consul independence plan, phase 5): every region runs its own
// certificate authority managed by the leader. Workloads whose task group has
// a service with an mtls block receive short-lived X.509 certificates with a
// SPIFFE ID derived from their workload identity, and ServiceIntention
// objects decide which services may connect to which.

const (
	// MTLSModeApp means the application uses the certificate itself.
	MTLSModeApp = "app"

	// MTLSModeSidecar means an injected Envoy sidecar task terminates mTLS
	// in front of the service port, enforces the service intentions, and
	// originates mTLS to the upstreams of the service.
	MTLSModeSidecar = "sidecar"

	// MTLSChangeMode* say what happens to the running tasks that use the
	// certificate of an app mode service when the client writes a renewed
	// certificate or a trust bundle with a new CA: nothing (the default, the
	// application reloads the files itself), a signal, or a restart.
	MTLSChangeModeNoop    = "noop"
	MTLSChangeModeSignal  = "signal"
	MTLSChangeModeRestart = "restart"

	// MTLSChangeOn* select the changes that trigger the change mode: any
	// (the default), a new workload certificate only, or a new CA in the
	// trust bundle only.
	MTLSChangeOnAny         = "any"
	MTLSChangeOnCertificate = "certificate"
	MTLSChangeOnBundle      = "bundle"

	// DefaultMTLSDNSDomain is the DNS domain of the service names written into
	// workload certificates; it matches the default domain of the built-in
	// DNS server.
	DefaultMTLSDNSDomain = "norca"

	// MTLSProxyPrefix is the TaskKind name (and the task name prefix) of
	// the injected Envoy tasks of sidecar mode services.
	MTLSProxyPrefix = "mtls-proxy"

	// MTLSServiceMetaKey is the meta key the client sets on the registrations
	// of mtls services to their mode; sidecars only connect to registrations
	// with mode app or sidecar.
	MTLSServiceMetaKey = "norca-mtls"

	// MTLSEnvoyImageMeta is the node meta key naming the Envoy image of the
	// injected tasks. When it is not set, the client builds the image from
	// the registry, repository, tag and digest meta keys below, each with a
	// default (docker.io/envoyproxy/envoy at a pinned release). The client
	// interpolates ${meta.norca.mtls.envoy_image} to the same value in every
	// task, not only in the injected ones (see client/taskenv).
	MTLSEnvoyImageMeta      = "norca.mtls.envoy_image"
	MTLSEnvoyRegistryMeta   = "norca.mtls.envoy_registry"
	MTLSEnvoyRepositoryMeta = "norca.mtls.envoy_repository"
	MTLSEnvoyTagMeta        = "norca.mtls.envoy_tag"
	MTLSEnvoyDigestMeta     = "norca.mtls.envoy_digest"

	// MTLSEnvoyLogLevelMeta is the node meta key of the Envoy log level
	// (default "info", also in the interpolation of every task).
	MTLSEnvoyLogLevelMeta = "norca.mtls.envoy_log_level"

	// MTLSLinkNodeAttr is the node attribute of the clients that write link
	// certificates (ServiceMTLS.Link) and support the rest of region links
	// 0.2.0 (in-place sidecar upstreams, a new certificate when the DNS names
	// change, envoy_rbac); the region link module constrains on it.
	MTLSLinkNodeAttr = "norca.mtls.link"
)

// ServiceMTLS is the mtls block of a service using the Nomad provider.
type ServiceMTLS struct {
	// Mode is "app" (default): the application uses the certificate itself;
	// "sidecar": an injected Envoy task terminates and originates mTLS for
	// the application.
	Mode string

	// Upstreams are the services the sidecar proxy exposes locally. They are
	// only meaningful in sidecar mode.
	Upstreams []*ServiceMTLSUpstream

	// ChangeMode is what happens to the running tasks using the certificate
	// of an app mode service when it is renewed or the trust bundle gains a
	// CA: MTLSChangeModeNoop (empty means noop), MTLSChangeModeSignal or
	// MTLSChangeModeRestart. A group service applies it to every task of
	// the group except injected proxy tasks, a task service to its task.
	// Sidecar mode doesn't use it: Envoy reloads the files.
	ChangeMode string

	// ChangeSignal is the signal sent with MTLSChangeModeSignal.
	ChangeSignal string

	// ChangeOn is MTLSChangeOnAny (empty means any), MTLSChangeOnCertificate
	// or MTLSChangeOnBundle.
	ChangeOn string

	// EnvoyRBAC (app mode only) has the client write the intentions of the
	// service into the Envoy RBAC file of the tasks of the group
	// (secrets/mtls/rbac.json), for an Envoy the job runs itself.
	EnvoyRBAC bool

	// Link (app mode only) gives the tasks of the group a link certificate
	// next to the workload certificate: the group's identity under the link
	// trust domain of the region, signed by the link CA of the region, for
	// the region links between regions (secrets/mtls/link-*.pem).
	Link bool
}

// mtlsModeGateway is a mode the mtls block refuses with ErrMTLSModeGateway.
const mtlsModeGateway = "gateway"

// ErrMTLSModeGateway refuses an mtls block in mode "gateway": a gateway would
// connect the services of other regions, and workload mTLS is region-local.
var ErrMTLSModeGateway = errors.New(`mtls mode "gateway" is not supported: workload mTLS is region-local`)

// ServiceMTLSUpstream is an upstream block of a service mtls block: a
// service of the region of the job. Workload mTLS is region-local.
type ServiceMTLSUpstream struct {
	// Name is the label of the block.
	Name string

	// Service is the name of the destination service.
	Service string

	// Namespace is the namespace of the destination service; empty means
	// the namespace of the job.
	Namespace string

	// LocalPort is the port the sidecar listens on for the upstream, on
	// 127.0.0.1 of the network namespace of the group.
	LocalPort int
}

// IsSidecar returns whether the mtls block uses the Envoy sidecar.
func (m *ServiceMTLS) IsSidecar() bool {
	return m != nil && m.Mode == MTLSModeSidecar
}

// MTLSProxyPortLabel returns the label of the dynamic port injected for the
// inbound listener of the sidecar of a service.
func MTLSProxyPortLabel(service string) string {
	return MTLSProxyPrefix + "-" + service
}

// IsMTLSProxy returns whether the TaskKind is a native mTLS sidecar proxy.
func (k TaskKind) IsMTLSProxy() bool {
	return k.hasPrefix(MTLSProxyPrefix)
}

// Copy returns a deep copy of m.
func (m *ServiceMTLS) Copy() *ServiceMTLS {
	if m == nil {
		return nil
	}
	nm := *m
	if m.Upstreams != nil {
		nm.Upstreams = make([]*ServiceMTLSUpstream, len(m.Upstreams))
		for i, u := range m.Upstreams {
			if u != nil {
				nu := *u
				nm.Upstreams[i] = &nu
			}
		}
	}
	return &nm
}

// Equal returns whether m and o are equal.
func (m *ServiceMTLS) Equal(o *ServiceMTLS) bool {
	if m == nil || o == nil {
		return m == o
	}
	if m.Mode != o.Mode || m.ChangeMode != o.ChangeMode || m.ChangeSignal != o.ChangeSignal || m.ChangeOn != o.ChangeOn ||
		m.EnvoyRBAC != o.EnvoyRBAC || m.Link != o.Link {
		return false
	}
	return slices.EqualFunc(m.Upstreams, o.Upstreams, func(a, b *ServiceMTLSUpstream) bool {
		if a == nil || b == nil {
			return a == b
		}
		return *a == *b
	})
}

// Canonicalize sets the defaults of the mtls block.
func (m *ServiceMTLS) Canonicalize() {
	if m == nil {
		return
	}
	if m.Mode == "" {
		m.Mode = MTLSModeApp
	}
	if len(m.Upstreams) == 0 {
		m.Upstreams = nil
	}
	m.ChangeSignal = strings.ToUpper(m.ChangeSignal)
}

// Validate checks the mtls block.
func (m *ServiceMTLS) Validate() error {
	if m == nil {
		return nil
	}
	var mErr multierror.Error
	seen := make(map[string]struct{}, len(m.Upstreams))
	ports := make(map[int]string, len(m.Upstreams))
	for _, u := range m.Upstreams {
		if u == nil {
			continue
		}
		if u.Name == "" {
			mErr.Errors = append(mErr.Errors, errors.New("mtls upstream requires a name"))
		} else if _, ok := seen[u.Name]; ok {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls upstream %q is defined more than once", u.Name))
		} else if !validUpstreamName.MatchString(u.Name) {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls upstream name %q may only contain letters, digits, '.', '-' and '_'", u.Name))
		}
		seen[u.Name] = struct{}{}
		if u.Service == "" {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls upstream %q requires a service", u.Name))
		} else if !validIntentionService.MatchString(u.Service) {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls upstream %q service %q is not a valid service name", u.Name, u.Service))
		}
		if u.Namespace != "" && !validNamespaceName.MatchString(u.Namespace) {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls upstream %q namespace %q is invalid", u.Name, u.Namespace))
		}
		if u.LocalPort < 1 || u.LocalPort > 65535 {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls upstream %q local_port must be between 1 and 65535", u.Name))
		} else if other, ok := ports[u.LocalPort]; ok {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls upstreams %q and %q use the same local_port %d", other, u.Name, u.LocalPort))
		} else {
			ports[u.LocalPort] = u.Name
		}
	}

	switch m.Mode {
	case "", MTLSModeApp:
		if len(m.Upstreams) > 0 {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls upstream blocks are only used in mode %q", MTLSModeSidecar))
		}
	case MTLSModeSidecar:
		// The sidecar enforces the intentions itself.
		if m.EnvoyRBAC {
			mErr.Errors = append(mErr.Errors, errors.New("mtls envoy_rbac needs mode app"))
		}
		// The link certificate is for an Envoy the job runs itself.
		if m.Link {
			mErr.Errors = append(mErr.Errors, errors.New("mtls link needs mode app"))
		}
	case mtlsModeGateway:
		mErr.Errors = append(mErr.Errors, ErrMTLSModeGateway)
	default:
		mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls mode must be %q or %q, not %q",
			MTLSModeApp, MTLSModeSidecar, m.Mode))
	}

	switch m.ChangeMode {
	case "", MTLSChangeModeNoop:
	case MTLSChangeModeSignal, MTLSChangeModeRestart:
		if m.IsSidecar() {
			mErr.Errors = append(mErr.Errors, fmt.Errorf(
				"mtls change_mode is only used in mode %q: in mode %q Envoy reloads the certificate itself", MTLSModeApp, m.Mode))
		}
	default:
		mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls change_mode must be %q, %q or %q, not %q",
			MTLSChangeModeNoop, MTLSChangeModeSignal, MTLSChangeModeRestart, m.ChangeMode))
	}
	if m.ChangeMode == MTLSChangeModeSignal && m.ChangeSignal == "" {
		mErr.Errors = append(mErr.Errors, errors.New("mtls change_mode signal requires a change_signal"))
	}
	if m.ChangeSignal != "" && m.ChangeMode != MTLSChangeModeSignal {
		mErr.Errors = append(mErr.Errors, errors.New("mtls change_signal requires change_mode signal"))
	}
	switch m.ChangeOn {
	case "":
	case MTLSChangeOnAny, MTLSChangeOnCertificate, MTLSChangeOnBundle:
		if m.ChangeMode != MTLSChangeModeSignal && m.ChangeMode != MTLSChangeModeRestart {
			mErr.Errors = append(mErr.Errors, errors.New("mtls change_on requires change_mode signal or restart"))
		}
	default:
		mErr.Errors = append(mErr.Errors, fmt.Errorf("mtls change_on must be %q, %q or %q, not %q",
			MTLSChangeOnAny, MTLSChangeOnCertificate, MTLSChangeOnBundle, m.ChangeOn))
	}
	return mErr.ErrorOrNil()
}

// MTLSChangeAction is what the client does to a running task after writing
// new mTLS files: restart it, or send it signals. The zero value does
// nothing.
type MTLSChangeAction struct {
	Restart bool

	// Signals are sorted and unique; they are not sent with Restart.
	Signals []string
}

// IsNoop returns whether the action does nothing.
func (a MTLSChangeAction) IsNoop() bool {
	return !a.Restart && len(a.Signals) == 0
}

// Merge combines two actions: a restart wins over signals, signals add up.
func (a MTLSChangeAction) Merge(b MTLSChangeAction) MTLSChangeAction {
	if a.Restart || b.Restart {
		return MTLSChangeAction{Restart: true}
	}
	if len(a.Signals)+len(b.Signals) == 0 {
		return MTLSChangeAction{}
	}
	signals := slices.Concat(a.Signals, b.Signals)
	slices.Sort(signals)
	return MTLSChangeAction{Signals: slices.Compact(signals)}
}

// changeActions returns the actions of an app mode mtls block for a renewed
// certificate and for a trust bundle with a new CA.
func (m *ServiceMTLS) changeActions() (cert, bundle MTLSChangeAction) {
	if m == nil || m.IsSidecar() {
		return
	}
	var action MTLSChangeAction
	switch m.ChangeMode {
	case MTLSChangeModeRestart:
		action.Restart = true
	case MTLSChangeModeSignal:
		if m.ChangeSignal == "" {
			return
		}
		action.Signals = []string{m.ChangeSignal}
	default:
		return
	}
	switch m.ChangeOn {
	case MTLSChangeOnCertificate:
		return action, MTLSChangeAction{}
	case MTLSChangeOnBundle:
		return MTLSChangeAction{}, action
	}
	return action, action
}

// MTLSChangeActions returns what the client does to the running task after
// writing a renewed workload certificate (cert) and a trust bundle with a new
// CA (bundle): the combined change modes of the app mode mtls services of the
// group and of the task. Injected Envoy tasks and Connect proxy and gateway
// tasks are never restarted or signaled.
func (tg *TaskGroup) MTLSChangeActions(task *Task) (cert, bundle MTLSChangeAction) {
	if tg == nil || task == nil || task.Kind.IsMTLSProxy() ||
		task.Kind.IsConnectProxy() || task.Kind.IsAnyConnectGateway() {
		return
	}
	for _, s := range slices.Concat(tg.Services, task.Services) {
		if s == nil {
			continue
		}
		c, b := s.MTLS.changeActions()
		cert, bundle = cert.Merge(c), bundle.Merge(b)
	}
	return
}

// validUpstreamName matches upstream labels; they name Envoy clusters and
// configuration files.
var validUpstreamName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidateMTLSProxies checks the sidecar mode services of the task group,
// which get an injected Envoy task: they must be group services of a group
// with exactly one network, in bridge mode; the upstream listeners of all
// sidecars of the group share the loopback address of the group, so their
// ports must differ.
func (tg *TaskGroup) ValidateMTLSProxies() error {
	var mErr multierror.Error
	for _, t := range tg.Tasks {
		for _, s := range t.Services {
			if s != nil && s.MTLS.IsSidecar() {
				mErr.Errors = append(mErr.Errors, fmt.Errorf(
					"service %q of task %q: mtls mode %q is only supported on group services", s.Name, t.Name, s.MTLS.Mode))
			}
		}
	}

	ports := make(map[int]string)
	for _, s := range tg.Services {
		if s == nil || !s.MTLS.IsSidecar() {
			continue
		}
		if !IsValidMTLSServiceName(s.Name) {
			mErr.Errors = append(mErr.Errors, fmt.Errorf(
				"service %q: mtls mode %q requires a service name that is not interpolated at runtime", s.Name, s.MTLS.Mode))
		}
		if len(tg.Networks) != 1 {
			mErr.Errors = append(mErr.Errors, fmt.Errorf(
				"service %q: mtls mode %q requires exactly 1 network in group %q, found %d", s.Name, s.MTLS.Mode, tg.Name, len(tg.Networks)))
			continue
		}
		if network := tg.Networks[0]; network.Mode != "bridge" {
			mErr.Errors = append(mErr.Errors, fmt.Errorf(
				"service %q: mtls mode %q requires bridge networking, found %q in group %q", s.Name, s.MTLS.Mode, network.Mode, tg.Name))
		}
		if s.PortLabel == "" {
			mErr.Errors = append(mErr.Errors, fmt.Errorf(
				"service %q: mtls mode %q requires the port of the application", s.Name, s.MTLS.Mode))
		}
		for _, u := range s.MTLS.Upstreams {
			if u == nil {
				continue
			}
			if other, ok := ports[u.LocalPort]; ok && other != s.Name {
				mErr.Errors = append(mErr.Errors, fmt.Errorf(
					"services %q and %q use the same upstream local_port %d", other, s.Name, u.LocalPort))
			}
			ports[u.LocalPort] = s.Name
		}
	}
	return mErr.ErrorOrNil()
}

// MTLSProxiesChanged returns whether two versions of a task group differ in
// what the injected Envoy tasks cannot take while they run: a sidecar mode
// service added or removed, its port label, or a field of its mtls block
// other than the upstreams. Such a change requires a destructive update. A
// change of only the upstreams is an in-place update: the client renders the
// configuration files of the running Envoy task again.
func MTLSProxiesChanged(a, b *TaskGroup) bool {
	proxies := func(tg *TaskGroup) map[string]ServiceMTLS {
		out := make(map[string]ServiceMTLS)
		for _, s := range tg.Services {
			if s != nil && s.MTLS.IsSidecar() {
				m := *s.MTLS
				m.Upstreams = nil
				out[s.Name+"\x00"+s.PortLabel] = m
			}
		}
		return out
	}
	pa, pb := proxies(a), proxies(b)
	if len(pa) != len(pb) {
		return true
	}
	for k, ma := range pa {
		mb, ok := pb[k]
		if !ok || !ma.Equal(&mb) {
			return true
		}
	}
	return false
}

// serviceMTLSDiff returns the diff of two mtls blocks. A change of the
// upstreams of a sidecar is an edit of the block, with the upstreams as
// objects; the scheduler updates it in place (see MTLSProxiesChanged).
func serviceMTLSDiff(old, new *ServiceMTLS, contextual bool) *ObjectDiff {
	if old.Equal(new) {
		return nil
	}
	o, n := old, new
	if o == nil {
		o = &ServiceMTLS{}
	}
	if n == nil {
		n = &ServiceMTLS{}
	}
	diff := primitiveObjectDiff(o, n, []string{"Upstreams"}, "MTLS", contextual)
	if diff == nil {
		diff = &ObjectDiff{Type: DiffTypeNone, Name: "MTLS"}
	}
	oldUp := make(map[string]*ServiceMTLSUpstream, len(o.Upstreams))
	for _, u := range o.Upstreams {
		oldUp[u.Name] = u
	}
	newUp := make(map[string]*ServiceMTLSUpstream, len(n.Upstreams))
	for _, u := range n.Upstreams {
		newUp[u.Name] = u
	}
	for name, ou := range oldUp {
		var ud *ObjectDiff
		if nu, ok := newUp[name]; ok {
			ud = primitiveObjectDiff(ou, nu, nil, "Upstream", contextual)
		} else {
			ud = primitiveObjectDiff(ou, nil, nil, "Upstream", contextual)
		}
		if ud != nil {
			diff.Objects = append(diff.Objects, ud)
		}
	}
	for name, nu := range newUp {
		if _, ok := oldUp[name]; !ok {
			if ud := primitiveObjectDiff(nil, nu, nil, "Upstream", contextual); ud != nil {
				diff.Objects = append(diff.Objects, ud)
			}
		}
	}
	sort.Sort(ObjectDiffs(diff.Objects))
	if diff.Type == DiffTypeNone && (len(diff.Fields) > 0 || len(diff.Objects) > 0) {
		diff.Type = DiffTypeEdited
	}
	switch {
	case old == nil:
		diff.Type = DiffTypeAdded
	case new == nil:
		diff.Type = DiffTypeDeleted
	}
	return diff
}

// MTLSServices returns the services of the task group, group and task level,
// that have an mtls block.
func (tg *TaskGroup) MTLSServices() []*Service {
	if tg == nil {
		return nil
	}
	var out []*Service
	for _, s := range tg.Services {
		if s != nil && s.MTLS != nil {
			out = append(out, s)
		}
	}
	for _, t := range tg.Tasks {
		if t == nil {
			continue
		}
		for _, s := range t.Services {
			if s != nil && s.MTLS != nil {
				out = append(out, s)
			}
		}
	}
	return out
}

// MTLSLink returns whether the tasks of the task group get a link
// certificate: a service of the group, group or task level, has an app mode
// mtls block with link.
func (tg *TaskGroup) MTLSLink() bool {
	for _, s := range tg.MTLSServices() {
		if s.MTLS.Link && !s.MTLS.IsSidecar() {
			return true
		}
	}
	return false
}

// UsesMTLS returns whether a service of the task group has an mtls block.
func (tg *TaskGroup) UsesMTLS() bool {
	return len(tg.MTLSServices()) > 0
}

// UsesMTLS returns whether a task group of the job uses native mTLS.
func (j *Job) UsesMTLS() bool {
	if j == nil {
		return false
	}
	for _, tg := range j.TaskGroups {
		if tg.UsesMTLS() {
			return true
		}
	}
	return false
}

// spiffeSegment matches the characters SPIFFE allows in a path segment.
var spiffeSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// spiffeTrustDomain matches the characters SPIFFE allows in a trust domain.
var spiffeTrustDomain = regexp.MustCompile(`^[a-z0-9._-]+$`)

// ValidateSPIFFESegment checks that a value can be used as a path segment of a
// SPIFFE ID.
func ValidateSPIFFESegment(kind, value string) error {
	if value == "." || value == ".." || !spiffeSegment.MatchString(value) {
		return fmt.Errorf("%s %q can't be used in a SPIFFE ID: only letters, digits, '.', '-' and '_' are allowed", kind, value)
	}
	return nil
}

// ValidateSPIFFETrustDomain checks a SPIFFE trust domain name.
func ValidateSPIFFETrustDomain(td string) error {
	if len(td) == 0 || len(td) > 255 || !spiffeTrustDomain.MatchString(td) {
		return fmt.Errorf("invalid trust domain %q: only lowercase letters, digits, '.', '-' and '_' are allowed", td)
	}
	return nil
}

// MTLSWorkloadSPIFFEID returns the SPIFFE ID of the workloads of a task group:
// spiffe://<trust-domain>/ns/<namespace>/job/<job>/group/<group>.
func MTLSWorkloadSPIFFEID(trustDomain, namespace, job, group string) string {
	return fmt.Sprintf("spiffe://%s/ns/%s/job/%s/group/%s", trustDomain, namespace, job, group)
}

// MTLSServiceDNSNames returns the DNS names of a service written into the
// certificates of its workloads, following the names of the built-in DNS
// server: <service>.service.<namespace>.<domain>,
// <service>.service.<namespace>.<region>.<domain> and, in the default
// namespace, <service>.service.<domain>.
func MTLSServiceDNSNames(service, namespace, region string) []string {
	service = strings.ToLower(service)
	names := []string{
		fmt.Sprintf("%s.service.%s.%s", service, namespace, DefaultMTLSDNSDomain),
		fmt.Sprintf("%s.service.%s.%s.%s", service, namespace, region, DefaultMTLSDNSDomain),
	}
	if namespace == DefaultNamespace {
		names = append(names, fmt.Sprintf("%s.service.%s", service, DefaultMTLSDNSDomain))
	}
	return names
}

// MTLSGroupDNSNames returns the DNS names of the certificate of a task group,
// given its mtls services (TaskGroup.MTLSServices), sorted and without
// duplicates. Services whose name is interpolated at runtime are left
// out. The servers sign certificates with these names, and clients compare
// them to see when an in-place update needs a new certificate.
func MTLSGroupDNSNames(services []*Service, namespace, region string) []string {
	var names []string
	for _, service := range services {
		if service == nil || !IsValidMTLSServiceName(service.Name) {
			continue
		}
		names = append(names, MTLSServiceDNSNames(service.Name, namespace, region)...)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// MTLSRoot is a certificate authority in the trust bundle of a region: the
// CAs of the region, current and retired. A region trusts only its own CAs.
type MTLSRoot struct {
	// ID is the UUID of the root.
	ID string

	// Region is the region whose leader manages the CA.
	Region string

	// TrustDomain is the SPIFFE trust domain the CA issues certificates for.
	TrustDomain string

	// RootCert is the PEM encoded self-signed CA certificate.
	RootCert string

	// SigningKey is the PKCS #8 encoded private key of the CA, encrypted
	// with the root key SigningKeyID of the keyring. It never leaves the
	// servers.
	SigningKey []byte

	// SigningKeyID is the ID of the keyring root key that encrypts
	// SigningKey.
	SigningKeyID string

	// Active marks the CA that signs new certificates. Each region has at
	// most one active root.
	Active bool

	// NotBefore and NotAfter are the validity of the CA certificate.
	NotBefore time.Time
	NotAfter  time.Time

	// RotatedOutAt is the time the root stopped being active. A retired
	// root stays in the trust bundle until the certificates it signed have
	// expired.
	RotatedOutAt time.Time

	// PreparedAt is the time the root was prepared: created with its key
	// and put in the trust bundle before it signs anything, so peers that
	// trust the bundle of the region can take it before it is activated. It
	// is kept when the root is activated.
	PreparedAt time.Time

	CreateIndex uint64
	ModifyIndex uint64
}

// IsPrepared reports whether r is a prepared root: in the trust bundle, not
// yet active and never retired.
func (r *MTLSRoot) IsPrepared() bool {
	return r != nil && !r.Active && !r.PreparedAt.IsZero() && r.RotatedOutAt.IsZero()
}

// Copy returns a deep copy of r.
func (r *MTLSRoot) Copy() *MTLSRoot {
	if r == nil {
		return nil
	}
	nr := *r
	nr.SigningKey = slices.Clone(r.SigningKey)
	return &nr
}

// Public returns a copy of r without the encrypted private key.
func (r *MTLSRoot) Public() *MTLSRoot {
	if r == nil {
		return nil
	}
	nr := *r
	nr.SigningKey = nil
	nr.SigningKeyID = ""
	return &nr
}

// MTLSRootsUpsertRequest upserts and deletes trust bundle roots in one Raft
// entry, so a CA rotation (new active root, retired old one) is atomic.
type MTLSRootsUpsertRequest struct {
	Roots     []*MTLSRoot
	DeleteIDs []string
	WriteRequest
}

// MTLSRootsRequest requests the trust bundle of a region.
type MTLSRootsRequest struct {
	QueryOptions
}

// MTLSRootsResponse is the trust bundle of a region. The roots never contain
// key material.
type MTLSRootsResponse struct {
	// TrustDomain is the trust domain of the active CA of the region.
	TrustDomain string

	// ActiveRootID is the ID of the CA that signs new certificates.
	ActiveRootID string

	// Roots are the CAs to trust: those of the region, the active one and
	// the retired ones whose certificates may still be valid.
	Roots []*MTLSRoot

	// LinkBundlePEM (Norca) is the link bundle of the region, what a task
	// with a link certificate writes to link-bundle.pem: the link root of
	// the region in PEM, followed by its next and its previous link root
	// during a link root rotation, empty while the region has none. The blocking
	// query follows the link CA as well, so a client rewrites the file of a
	// running task when the bundle changes, not only when the task renews
	// its link certificate.
	LinkBundlePEM string

	QueryMeta
}

// MTLSSignRequest asks the servers to sign a workload certificate. The
// client sends the CSR of a key pair it generated itself, and the workload
// identity token of the task; the SPIFFE ID and the DNS names of the
// certificate are derived from the allocation, never from the CSR.
type MTLSSignRequest struct {
	AllocID  string
	TaskName string

	// IdentityToken is the workload identity (JWT) of the task.
	IdentityToken string

	// CSR is the PEM encoded certificate signing request.
	CSR string

	// Link asks for the link certificate of the task instead of its
	// workload certificate: the group's SPIFFE ID under the link trust
	// domain of the region, without DNS names, signed by the link CA of the
	// region. The group must have an app mode mtls service with link.
	Link bool

	WriteRequest
}

// MTLSSignResponse holds a signed workload or link certificate.
type MTLSSignResponse struct {
	// CertPEM is the PEM encoded certificate.
	CertPEM string

	// ChainPEM is the certificate followed by the link CA intermediate that
	// signed it, the chain a link certificate is served with; empty for a
	// workload certificate.
	ChainPEM string

	// LinkBundlePEM holds the link root the chain of a link certificate
	// leads to, with the next and the previous link root during a link root
	// rotation: the trust bundle of region links; empty for a workload
	// certificate.
	LinkBundlePEM string

	// SPIFFEID is the URI SAN of the certificate.
	SPIFFEID string

	// RootID is the ID of the CA that signed the certificate; empty for a
	// link certificate.
	RootID string

	NotBefore time.Time
	NotAfter  time.Time

	WriteMeta
}

// MTLSRotateRequest rotates the CA of a region: it activates the prepared
// CA, or a new one if none is prepared.
type MTLSRotateRequest struct {
	WriteRequest
}

// MTLSPrepareRequest prepares the next CA of a region: it enters the trust
// bundle and signs nothing until it is activated.
type MTLSPrepareRequest struct {
	WriteRequest
}

// MTLSActivateRequest activates the prepared CA of a region.
type MTLSActivateRequest struct {
	// RootID, if set, must be the ID of the prepared CA.
	RootID string

	WriteRequest
}

// MTLSRotateResponse is the result of a change of the CA of a region: a
// rotation, a preparation or an activation.
type MTLSRotateResponse struct {
	// RootID is the ID of the new active CA, or of the prepared one after a
	// preparation.
	RootID string

	WriteMeta
}

const (
	// TopicMTLSRoot is the event stream topic of the changes of the CAs of
	// the region's trust bundle.
	TopicMTLSRoot Topic = "MTLSRoot"

	TypeMTLSRootUpserted = "MTLSRootUpserted"
	TypeMTLSRootDeleted  = "MTLSRootDeleted"
)

// MTLSRootEvent is the payload of MTLSRoot events: the root without its
// encrypted key.
type MTLSRootEvent struct {
	Root *MTLSRoot
}

// MTLSLinkCA is the link CA of the region, the intermediate of region links:
// one row in the state. The leader generates its key pair and returns a CSR
// (a request); the operator or the deployer has the CSR signed by the link
// root, kept outside the clusters, and installs the intermediate. The
// installed intermediate stays until a new one is installed, so a renewal
// (a new request) never leaves the region without a link CA.
//
// The keys are PKCS #8 private keys encrypted with the keyring root key KeyID,
// like the keys of the workload CA. They never leave the servers: Public
// drops them, for the API and the events.
type MTLSLinkCA struct {
	// TrustDomain is the link trust domain of the region,
	// <lowered region>.link.
	TrustDomain string

	// PendingCSR is the PEM certificate signing request of the pending
	// request, empty when no request is pending.
	PendingCSR string

	// PendingKey is the encrypted key of the pending request.
	PendingKey []byte

	// CertPEM is the installed intermediate in PEM, empty until the first
	// install.
	CertPEM string

	// SigningKey is the encrypted key of the installed intermediate.
	SigningKey []byte

	// RootPEM is the link root the installed intermediate chains to, and
	// RootFingerprint the SHA-256 fingerprint of its DER encoding in lower
	// case hex. Norca: both stay when an intermediate whose key was lost is
	// dropped, so the region still names the link root it uses.
	RootPEM         string
	RootFingerprint string

	// NextRootPEM is a link root the region trusts before any intermediate
	// of it signs here, and NextRootFingerprint its fingerprint (Norca: the
	// first step of a link root rotation, norca mtls link-ca trust). An
	// install of an intermediate of the next root makes it the root, and the
	// root the previous root.
	NextRootPEM         string
	NextRootFingerprint string

	// PreviousRootPEM is the link root of the region before its last switch
	// to the next root, and PreviousRootFingerprint its fingerprint (Norca):
	// the region still trusts it, for the link certificates of the peers
	// that have not switched yet, until it is removed (norca mtls link-ca
	// trust -remove-previous) or the root is replaced.
	PreviousRootPEM         string
	PreviousRootFingerprint string

	// NotAfter is the end of the validity of the installed intermediate.
	NotAfter time.Time

	// KeyID is the ID of the keyring root key that encrypts PendingKey and
	// SigningKey.
	KeyID string

	CreateIndex uint64
	ModifyIndex uint64
}

// IsInstalled reports whether an intermediate is installed.
func (c *MTLSLinkCA) IsInstalled() bool {
	return c != nil && c.CertPEM != ""
}

// IsPending reports whether a request waits for its intermediate.
func (c *MTLSLinkCA) IsPending() bool {
	return c != nil && c.PendingCSR != ""
}

// Copy returns a deep copy of c.
func (c *MTLSLinkCA) Copy() *MTLSLinkCA {
	if c == nil {
		return nil
	}
	nc := *c
	nc.PendingKey = slices.Clone(c.PendingKey)
	nc.SigningKey = slices.Clone(c.SigningKey)
	return &nc
}

// Public returns a copy of c without the encrypted keys and the ID of the
// root key that encrypts them.
func (c *MTLSLinkCA) Public() *MTLSLinkCA {
	if c == nil {
		return nil
	}
	nc := *c
	nc.PendingKey = nil
	nc.SigningKey = nil
	nc.KeyID = ""
	return &nc
}

// ErrMTLSLinkCAChanged refuses a write of the link CA whose row changed after
// the leader read it: the write is based on an old state.
var ErrMTLSLinkCAChanged = errors.New("the link CA of the region changed while the request ran: try again")

// MTLSLinkCAUpsertRequest writes the link CA row as the leader computed it,
// with MTLSLinkCAUpsertRequestType (a request, or the keys encrypted with a
// new keyring root key) or MTLSLinkCAInstallRequestType (an install).
type MTLSLinkCAUpsertRequest struct {
	LinkCA *MTLSLinkCA

	// CheckIndex is the ModifyIndex of the row the leader read, 0 if there
	// was none; the write is refused with ErrMTLSLinkCAChanged if the row
	// has another one now.
	CheckIndex uint64

	WriteRequest
}

// MTLSLinkCACSRRequest asks the leader for a new request of the link CA: a
// key pair, kept in the state, and its CSR.
type MTLSLinkCACSRRequest struct {
	// Force (Norca) also drops an installed intermediate whose key the
	// leader can't decrypt while the state still holds the root key that
	// encrypted it: the recovery after a restore that lost that root key.
	// Without it such a request fails as not ready (503), since the key
	// may only not be loaded on the leader yet. An intermediate whose key
	// decrypts is kept either way.
	Force bool

	WriteRequest
}

// MTLSLinkCACSRResponse holds the CSR of a request of the link CA.
type MTLSLinkCACSRResponse struct {
	// CSR is the PEM certificate signing request for the link trust domain
	// of the region.
	CSR string

	// DroppedIntermediate (Norca) reports that the request dropped the
	// installed intermediate because it could never sign again (its key
	// can't be decrypted, or it is of another trust domain): the region
	// issues no link certificate until the intermediate of the new request
	// is installed.
	DroppedIntermediate bool

	WriteMeta
}

// MTLSLinkCAInstallRequest installs the intermediate of the pending request
// of the link CA.
type MTLSLinkCAInstallRequest struct {
	// CertPEM is the intermediate and RootPEM the link root that signed it,
	// both one PEM certificate. Norca: the root must be the root of the
	// region, or its next root (the switch of a link root rotation), unless
	// ReplaceRoot is set or the region has no root yet.
	CertPEM string
	RootPEM string

	// ReplaceRoot (Norca) installs an intermediate of any link root and makes
	// that root the only one the region trusts: the next and the previous
	// root are dropped from the link bundle at once. It is the one-step
	// rotation of a compromised link root: the links with the regions that
	// still use the old root fail until they are moved to the new one.
	ReplaceRoot bool

	WriteRequest
}

// MTLSLinkCATrustRequest (Norca) changes the link roots the region trusts
// besides its root: it sets the next root (NextRootPEM), or removes the next
// or the previous root. Exactly one of the three is given.
type MTLSLinkCATrustRequest struct {
	// NextRootPEM is a link root, one self-signed PEM CA certificate, that
	// the region trusts from now on as its next root; it replaces an earlier
	// next root.
	NextRootPEM string

	// RemoveNext removes the next root, RemovePrevious the previous root,
	// from the link bundle of the region.
	RemoveNext     bool
	RemovePrevious bool

	WriteRequest
}

// MTLSLinkCAStatusRequest asks for the status of the link CA of a region.
type MTLSLinkCAStatusRequest struct {
	QueryOptions
}

// MTLSLinkCAStatusResponse is the status of the link CA of a region; it
// never carries a key.
type MTLSLinkCAStatusResponse struct {
	// TrustDomain is the link trust domain of the region, empty if the
	// region name can't have one.
	TrustDomain string

	// Installed reports whether an intermediate is installed; NotAfter and
	// NotBefore are the end and the start of its validity and
	// RootFingerprint the fingerprint of the link root it chains to. Norca:
	// after an intermediate whose key was lost is dropped, RootFingerprint
	// still names the link root of the region while Installed is false.
	Installed       bool
	NotAfter        time.Time
	NotBefore       time.Time
	RootFingerprint string

	// NextRootFingerprint and PreviousRootFingerprint (Norca) name the next
	// and the previous link root the region trusts besides its root, empty
	// when it has none.
	NextRootFingerprint     string
	PreviousRootFingerprint string

	// Pending reports whether a request waits for its intermediate.
	Pending bool

	QueryMeta
}

const (
	// TopicMTLSLinkCA is the event stream topic of the changes of the link
	// CA of the region.
	TopicMTLSLinkCA Topic = "MTLSLinkCA"

	// TypeMTLSLinkCARequested: a request replaced the pending key.
	TypeMTLSLinkCARequested = "MTLSLinkCARequested"

	// TypeMTLSLinkCAInstalled: an intermediate was installed.
	TypeMTLSLinkCAInstalled = "MTLSLinkCAInstalled"

	// TypeMTLSLinkCAUpdated: the keys were encrypted with another keyring
	// root key.
	TypeMTLSLinkCAUpdated = "MTLSLinkCAUpdated"

	// TypeMTLSLinkCATrustUpdated (Norca): the next or the previous link
	// root the region trusts was set or removed.
	TypeMTLSLinkCATrustUpdated = "MTLSLinkCATrustUpdated"
)

// MTLSLinkCAEvent is the payload of MTLSLinkCA events: the link CA without
// its keys.
type MTLSLinkCAEvent struct {
	LinkCA *MTLSLinkCA
}

// ServiceIntentionActionAllow and ServiceIntentionActionDeny are the actions
// of a service intention.
const (
	ServiceIntentionActionAllow = "allow"
	ServiceIntentionActionDeny  = "deny"

	// ServiceIntentionWildcard matches any service or namespace.
	ServiceIntentionWildcard = "*"

	// TopicServiceIntention is the event stream topic of service intention
	// changes.
	TopicServiceIntention Topic = "ServiceIntention"

	TypeServiceIntentionUpserted = "ServiceIntentionUpserted"
	TypeServiceIntentionDeleted  = "ServiceIntentionDeleted"
)

// ServiceIntention allows or denies connections from a source service to a
// destination service. It belongs to the namespace of the destination, which
// enforces it. The pair (source namespace, source, destination) is unique
// within the namespace.
type ServiceIntention struct {
	// Namespace is the namespace of the destination service.
	Namespace string

	// Destination is the destination service name, or "*" for every service
	// of the namespace.
	Destination string

	// SourceNamespace is the namespace of the source service; it defaults
	// to Namespace. "*" matches every namespace.
	SourceNamespace string

	// Source is the source service name, or "*" for every service.
	Source string

	// Action is "allow" or "deny".
	Action string

	// Description is a free-form description.
	Description string

	CreateIndex uint64
	ModifyIndex uint64
}

// Copy returns a copy of i.
func (i *ServiceIntention) Copy() *ServiceIntention {
	if i == nil {
		return nil
	}
	ni := *i
	return &ni
}

// Canonicalize sets the defaults of the intention.
func (i *ServiceIntention) Canonicalize() {
	if i.Namespace == "" {
		i.Namespace = DefaultNamespace
	}
	if i.SourceNamespace == "" {
		i.SourceNamespace = i.Namespace
	}
	i.Action = strings.ToLower(i.Action)
}

// Key returns a readable form of the unique key of the intention.
func (i *ServiceIntention) Key() string {
	return fmt.Sprintf("%s/%s -> %s/%s", i.SourceNamespace, i.Source, i.Namespace, i.Destination)
}

// SameKey returns whether i and o have the same unique key.
func (i *ServiceIntention) SameKey(o *ServiceIntention) bool {
	return i.Namespace == o.Namespace && i.Destination == o.Destination &&
		i.SourceNamespace == o.SourceNamespace && i.Source == o.Source
}

// Validate checks a canonicalized intention.
func (i *ServiceIntention) Validate() error {
	var mErr multierror.Error
	if i.Namespace == ServiceIntentionWildcard {
		mErr.Errors = append(mErr.Errors, errors.New("the namespace of an intention can't be a wildcard"))
	} else if !validNamespaceName.MatchString(i.Namespace) {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("invalid namespace %q", i.Namespace))
	}
	if i.SourceNamespace != ServiceIntentionWildcard && !validNamespaceName.MatchString(i.SourceNamespace) {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("invalid source namespace %q", i.SourceNamespace))
	}
	for _, f := range []struct{ name, value string }{{"source", i.Source}, {"destination", i.Destination}} {
		if f.value == "" {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("missing %s service", f.name))
		} else if f.value != ServiceIntentionWildcard && !validIntentionService.MatchString(f.value) {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("invalid %s service %q: must be a service name or %q", f.name, f.value, ServiceIntentionWildcard))
		}
	}
	switch i.Action {
	case ServiceIntentionActionAllow, ServiceIntentionActionDeny:
	default:
		mErr.Errors = append(mErr.Errors, fmt.Errorf("action must be %q or %q, not %q",
			ServiceIntentionActionAllow, ServiceIntentionActionDeny, i.Action))
	}
	if len(i.Description) > maxIntentionDescription {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("description is longer than %d bytes", maxIntentionDescription))
	}
	return mErr.ErrorOrNil()
}

const maxIntentionDescription = 1024

// validIntentionService matches service names (RFC 1123 labels, as service
// names of the Nomad provider).
var validIntentionService = regexp.MustCompile(`^(?i:[a-z0-9]|[a-z0-9][a-z0-9\-]{0,61}[a-z0-9])$`)

// IsValidMTLSServiceName returns whether a service name can be written into
// a certificate and used in an intention: an interpolated service name
// ("${...}") is not.
func IsValidMTLSServiceName(name string) bool {
	return validIntentionService.MatchString(name)
}

// ServiceIntentionListRequest lists the intentions of a namespace, or of
// every namespace with the "*" namespace.
type ServiceIntentionListRequest struct {
	QueryOptions
}

// ServiceIntentionListResponse holds intentions.
type ServiceIntentionListResponse struct {
	Intentions []*ServiceIntention
	QueryMeta
}

// ServiceIntentionGetRequest looks up one intention of the request
// namespace by its key.
type ServiceIntentionGetRequest struct {
	SourceNamespace string
	Source          string
	Destination     string
	QueryOptions
}

// SingleServiceIntentionResponse holds one intention or nil.
type SingleServiceIntentionResponse struct {
	Intention *ServiceIntention
	QueryMeta
}

// ServiceIntentionUpsertRequest creates or replaces intentions.
type ServiceIntentionUpsertRequest struct {
	Intentions []*ServiceIntention
	WriteRequest
}

// ServiceIntentionDeleteRequest deletes intentions. Only the key fields of
// the intentions are used.
type ServiceIntentionDeleteRequest struct {
	Intentions []*ServiceIntention
	WriteRequest
}

// ServiceIntentionEvent is the payload of ServiceIntention events.
type ServiceIntentionEvent struct {
	Intention *ServiceIntention
}
