// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"errors"
	"net/url"
	"time"
)

const (
	// MTLSModeApp means the application uses the workload certificate
	// itself.
	MTLSModeApp = "app"

	// MTLSModeSidecar means an injected Envoy sidecar terminates mTLS in
	// front of the service port, enforces the service intentions and
	// exposes the upstreams on local ports.
	MTLSModeSidecar = "sidecar"

	// MTLSChangeMode* are the change modes of an app mode mtls block: what
	// happens to the running tasks after a certificate renewal or a new CA
	// in the trust bundle.
	MTLSChangeModeNoop    = "noop"
	MTLSChangeModeSignal  = "signal"
	MTLSChangeModeRestart = "restart"

	// MTLSChangeOn* select the changes that trigger the change mode.
	MTLSChangeOnAny         = "any"
	MTLSChangeOnCertificate = "certificate"
	MTLSChangeOnBundle      = "bundle"

	// TopicServiceIntention is the event stream topic of service intention
	// changes.
	TopicServiceIntention Topic = "ServiceIntention"

	// TopicMTLSRoot is the event stream topic of the changes of the CAs of
	// the trust bundle of the region; the payload is an MTLSRootEvent.
	TopicMTLSRoot Topic = "MTLSRoot"

	// TopicMTLSLinkCA is the event stream topic of the changes of the link
	// CA of the region; the payload is an MTLSLinkCAEvent. The event types
	// are MTLSLinkCARequested, MTLSLinkCAInstalled, MTLSLinkCAUpdated (the
	// keys encrypted with another keyring root key) and
	// MTLSLinkCATrustUpdated (the next or the previous link root set or
	// removed).
	TopicMTLSLinkCA Topic = "MTLSLinkCA"

	// ServiceIntentionActionAllow and ServiceIntentionActionDeny are the
	// actions of a service intention.
	ServiceIntentionActionAllow = "allow"
	ServiceIntentionActionDeny  = "deny"

	// ServiceIntentionWildcard matches any service or namespace.
	ServiceIntentionWildcard = "*"
)

// ServiceMTLS is the mtls block of a service using the Nomad provider.
type ServiceMTLS struct {
	// Mode is "app" (default): the application uses the certificate
	// written into its secrets directory; "sidecar": an injected Envoy
	// task terminates and originates mTLS.
	Mode string `mapstructure:"mode" hcl:"mode,optional"`

	// Upstreams are the services a sidecar proxy exposes locally (sidecar
	// mode only).
	Upstreams []*ServiceMTLSUpstream `mapstructure:"upstream" hcl:"upstream,block"`

	// ChangeMode is what happens to the running tasks using the certificate
	// of an app mode service when the client writes a renewed certificate or
	// a trust bundle with a new CA: "noop" (default), "signal" or
	// "restart". A group service applies it to every task of the group, a
	// task service to its task.
	ChangeMode string `mapstructure:"change_mode" hcl:"change_mode,optional"`

	// ChangeSignal is the signal sent with change mode "signal".
	ChangeSignal string `mapstructure:"change_signal" hcl:"change_signal,optional"`

	// ChangeOn selects the changes that trigger the change mode: "any"
	// (default), "certificate" or "bundle".
	ChangeOn string `mapstructure:"change_on" hcl:"change_on,optional"`

	// EnvoyRBAC (app mode only) has the client write the intentions of the
	// service as an Envoy RBAC filter into secrets/mtls/rbac.json of the
	// tasks of the group, for an Envoy the job runs itself.
	EnvoyRBAC bool `mapstructure:"envoy_rbac" hcl:"envoy_rbac,optional"`

	// Link (app mode only) gives the tasks of the group a link certificate
	// for region links, signed by the link CA of the region, in
	// secrets/mtls/link-cert.pem, link-key.pem and link-bundle.pem.
	Link bool `mapstructure:"link" hcl:"link,optional"`
}

// ErrMTLSUpstreamRegion and ErrMTLSUpstreamGateway refuse an mtls upstream
// that names a region or a gateway: workload mTLS connects the services of
// one region, and an upstream is a service of the region of the job.
var (
	ErrMTLSUpstreamRegion  = errors.New("mtls upstream region is not supported: workload mTLS is region-local")
	ErrMTLSUpstreamGateway = errors.New("mtls upstream gateway is not supported: workload mTLS is region-local")
)

// ServiceMTLSUpstream is an upstream block of a service mtls block: a
// service of the region of the job.
type ServiceMTLSUpstream struct {
	Name    string `hcl:"name,label"`
	Service string `mapstructure:"service" hcl:"service,optional"`

	// Namespace of the service; empty for the namespace of the job.
	Namespace string `mapstructure:"namespace" hcl:"namespace,optional"`

	LocalPort int `mapstructure:"local_port" hcl:"local_port,optional"`
}

// UnmarshalJSON decodes an upstream and refuses one that names a region
// (ErrMTLSUpstreamRegion) or a gateway (ErrMTLSUpstreamGateway) instead of
// dropping them.
func (u *ServiceMTLSUpstream) UnmarshalJSON(data []byte) error {
	err := refuseJSONFields(data, map[string]error{
		"region":  ErrMTLSUpstreamRegion,
		"gateway": ErrMTLSUpstreamGateway,
	})
	if err != nil {
		return err
	}
	type plain ServiceMTLSUpstream
	return json.Unmarshal(data, (*plain)(u))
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
}

// MTLSRoot is a certificate authority of the native mTLS trust bundle. The
// active CA signs; a prepared one (PreparedAt set, not active, RotatedOutAt
// zero) is in the bundle and signs nothing until it is activated; a retired
// one (RotatedOutAt set) stays until the certificates it signed have expired.
type MTLSRoot struct {
	ID           string
	Region       string
	TrustDomain  string
	RootCert     string
	Active       bool
	NotBefore    time.Time
	NotAfter     time.Time
	RotatedOutAt time.Time
	PreparedAt   time.Time
	CreateIndex  uint64
	ModifyIndex  uint64
}

// IsPrepared reports whether r is a prepared CA: in the trust bundle, not
// yet active and never retired.
func (r *MTLSRoot) IsPrepared() bool {
	return r != nil && !r.Active && !r.PreparedAt.IsZero() && r.RotatedOutAt.IsZero()
}

// MTLSRootEvent is the payload of MTLSRoot events.
type MTLSRootEvent struct {
	Root *MTLSRoot
}

// MTLSRoots is the trust bundle of a region: its own CAs, the active one,
// the prepared one and the retired ones whose certificates may still be
// valid.
type MTLSRoots struct {
	TrustDomain  string
	ActiveRootID string
	Roots        []*MTLSRoot

	// LinkBundlePEM is the link bundle of the region (Norca): its link root, and
	// during a rotation of it the next and the previous one.
	LinkBundlePEM string
}

// MTLSRotateResponse is the result of a change of the CA: the ID of the new
// active CA after a rotation or an activation, of the prepared CA after a
// preparation.
type MTLSRotateResponse struct {
	RootID string
	WriteMeta
}

// MTLS is used to access the native mTLS endpoints.
type MTLS struct {
	client *Client
}

// MTLS returns a handle on the native mTLS endpoints.
func (c *Client) MTLS() *MTLS {
	return &MTLS{client: c}
}

// Roots returns the trust bundle of the region. It supports blocking
// queries, so callers can follow CA rotations.
func (m *MTLS) Roots(q *QueryOptions) (*MTLSRoots, *QueryMeta, error) {
	var resp MTLSRoots
	qm, err := m.client.query("/v1/mtls/roots", &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return &resp, qm, nil
}

// RotateCA replaces the active CA of the region: it activates the prepared
// CA, or a new one if none is prepared. It requires a management token.
func (m *MTLS) RotateCA(w *WriteOptions) (*MTLSRotateResponse, error) {
	return m.changeCA("/v1/mtls/ca/rotate", w)
}

// PrepareCA prepares the next CA of the region: it enters the trust bundle
// and signs nothing until it is activated. An already prepared CA is
// returned. It requires a management token.
func (m *MTLS) PrepareCA(w *WriteOptions) (*MTLSRotateResponse, error) {
	return m.changeCA("/v1/mtls/ca/prepare", w)
}

// ActivateCA makes the prepared CA of the region the active one; the active
// one retires. A rootID that is not empty must be the ID of the prepared CA.
// It requires a management token.
func (m *MTLS) ActivateCA(rootID string, w *WriteOptions) (*MTLSRotateResponse, error) {
	path := "/v1/mtls/ca/activate"
	if rootID != "" {
		path += "?" + url.Values{"root_id": []string{rootID}}.Encode()
	}
	return m.changeCA(path, w)
}

func (m *MTLS) changeCA(path string, w *WriteOptions) (*MTLSRotateResponse, error) {
	var resp MTLSRotateResponse
	wm, err := m.client.put(path, nil, &resp, w)
	if err != nil {
		return nil, err
	}
	resp.WriteMeta = *wm
	return &resp, nil
}

// MTLSLinkCAStatus is the status of the link CA of a region, the
// intermediate of region links. It never carries a key.
type MTLSLinkCAStatus struct {
	// TrustDomain is the link trust domain of the region,
	// <lowered region>.link; empty if the region name can't have one.
	TrustDomain string

	// Installed reports whether an intermediate is installed; NotAfter and
	// NotBefore are the end and the start of its validity (a third of the
	// lifetime left is the time to renew it) and RootFingerprint the SHA-256
	// fingerprint of the link root it chains to.
	Installed       bool
	NotAfter        time.Time
	NotBefore       time.Time
	RootFingerprint string

	// NextRootFingerprint is the link root the region trusts as its next
	// root (a link root rotation: trusted, it signs nothing here yet), and
	// PreviousRootFingerprint the root it used before its last switch,
	// still trusted for the peers that have not switched; each empty when
	// there is none.
	NextRootFingerprint     string
	PreviousRootFingerprint string

	// Pending reports whether a request waits for its intermediate.
	Pending bool
}

// MTLSLinkCA is the link CA of a region as its events show it: the pending
// request and the installed intermediate, without keys.
type MTLSLinkCA struct {
	TrustDomain     string
	PendingCSR      string
	CertPEM         string
	RootPEM         string
	RootFingerprint string

	NextRootPEM             string
	NextRootFingerprint     string
	PreviousRootPEM         string
	PreviousRootFingerprint string

	NotAfter    time.Time
	CreateIndex uint64
	ModifyIndex uint64
}

// MTLSLinkCAEvent is the payload of MTLSLinkCA events.
type MTLSLinkCAEvent struct {
	LinkCA *MTLSLinkCA
}

// mtlsLinkCAInstall is the body of an install of the link CA.
type mtlsLinkCAInstall struct {
	CertPEM     string
	RootPEM     string
	ReplaceRoot bool `json:",omitempty"`
}

// LinkCARequest has the leader of the region generate a new key pair for the
// link CA and returns its CSR in PEM, for the link root to sign. The key
// never leaves the region. A pending request is replaced; an installed
// intermediate keeps signing until the new one is installed. It requires
// operator write.
func (m *MTLS) LinkCARequest(q *WriteOptions) (csrPEM string, err error) {
	resp, err := m.LinkCARequestOpts(nil, q)
	if err != nil {
		return "", err
	}
	return resp.CSR, nil
}

// LinkCARequestOptions are the options of a link CA request.
type LinkCARequestOptions struct {
	// Force also drops an installed intermediate whose key the leader
	// can't decrypt while the keyring still lists the root key that
	// encrypted it: the recovery after a restore that lost that root key on
	// every server. Without it such a request fails with 503, as the key may
	// only not be loaded on the leader yet. An intermediate whose key
	// decrypts is kept either way.
	Force bool
}

// LinkCARequestResponse is the answer to a link CA request.
type LinkCARequestResponse struct {
	// CSR is the request in PEM, for the link root to sign.
	CSR string

	// DroppedIntermediate reports that the installed intermediate was
	// dropped because it could never sign again: the region issues no link
	// certificate until the intermediate of CSR is installed.
	DroppedIntermediate bool
}

// LinkCARequestOpts is LinkCARequest with options; opts may be nil.
func (m *MTLS) LinkCARequestOpts(opts *LinkCARequestOptions, q *WriteOptions) (*LinkCARequestResponse, error) {
	path := "/v1/mtls/link-ca/request"
	if opts != nil && opts.Force {
		path += "?force=true"
	}
	var resp LinkCARequestResponse
	if _, err := m.client.put(path, nil, &resp, q); err != nil {
		return nil, err
	}
	return &resp, nil
}

// LinkCAInstall installs the link CA intermediate of the pending request,
// signed by the link root rootPEM, both in PEM. The servers check that it
// carries the pending key, chains to the root and carries the name
// constraint of the region. Installing the installed intermediate again
// changes nothing. It requires operator write.
//
// The root must be the root of the region, or its next root: an
// intermediate of the next root switches the region to it, and the root
// stays trusted as the previous root.
func (m *MTLS) LinkCAInstall(certPEM, rootPEM string, q *WriteOptions) error {
	return m.LinkCAInstallOpts(certPEM, rootPEM, nil, q)
}

// LinkCAInstallOptions are the options of a link CA install.
type LinkCAInstallOptions struct {
	// ReplaceRoot installs an intermediate of any link root and makes that
	// root the only one the region trusts, dropping the next and the
	// previous root: the one-step rotation of a compromised link root. The
	// links with the regions that still use the old root fail until they
	// are moved to the new one.
	ReplaceRoot bool
}

// LinkCAInstallOpts is LinkCAInstall with options; opts may be nil.
func (m *MTLS) LinkCAInstallOpts(certPEM, rootPEM string, opts *LinkCAInstallOptions, q *WriteOptions) error {
	body := &mtlsLinkCAInstall{CertPEM: certPEM, RootPEM: rootPEM}
	if opts != nil {
		body.ReplaceRoot = opts.ReplaceRoot
	}
	_, err := m.client.put("/v1/mtls/link-ca", body, nil, q)
	return err
}

// LinkCATrustRequest changes the link roots a region trusts besides its
// root; exactly one field is set.
type LinkCATrustRequest struct {
	// NextRootPEM is a link root (one self-signed PEM CA certificate) that
	// the region trusts from now on as its next root, the first step of a
	// link root rotation: it enters the link bundle of the region and signs
	// nothing yet. It replaces an earlier next root.
	NextRootPEM string `json:",omitempty"`

	// RemoveNext removes the next root, RemovePrevious the previous root,
	// from the link bundle.
	RemoveNext     bool `json:",omitempty"`
	RemovePrevious bool `json:",omitempty"`
}

// LinkCATrust changes the link roots the region trusts besides its root. It
// requires operator write.
func (m *MTLS) LinkCATrust(req *LinkCATrustRequest, q *WriteOptions) error {
	_, err := m.client.put("/v1/mtls/link-ca/trust", req, nil, q)
	return err
}

// LinkCAStatus returns the status of the link CA of the region. It requires
// operator read.
func (m *MTLS) LinkCAStatus(q *QueryOptions) (*MTLSLinkCAStatus, error) {
	var resp MTLSLinkCAStatus
	if _, err := m.client.query("/v1/mtls/link-ca/status", &resp, q); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ServiceIntention allows or denies connections from a source service to a
// destination service of a namespace.
type ServiceIntention struct {
	// Namespace is the namespace of the destination service.
	Namespace string

	// Destination is the destination service, or "*".
	Destination string

	// SourceNamespace is the namespace of the source service (default:
	// Namespace), or "*".
	SourceNamespace string

	// Source is the source service, or "*".
	Source string

	// Action is "allow" or "deny".
	Action string

	Description string
	CreateIndex uint64
	ModifyIndex uint64
}

// ServiceIntentionEvent is the payload of ServiceIntention events.
type ServiceIntentionEvent struct {
	Intention *ServiceIntention
}

// ServiceIntentions is used to access the service intention endpoints.
type ServiceIntentions struct {
	client *Client
}

// ServiceIntentions returns a handle on the service intention endpoints.
func (c *Client) ServiceIntentions() *ServiceIntentions {
	return &ServiceIntentions{client: c}
}

// List returns the intentions of the namespace of the query options, or of
// every readable namespace with the "*" namespace. It supports blocking
// queries.
func (s *ServiceIntentions) List(q *QueryOptions) ([]*ServiceIntention, *QueryMeta, error) {
	var resp []*ServiceIntention
	qm, err := s.client.query("/v1/service-intentions", &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return resp, qm, nil
}

func intentionKeyQuery(sourceNamespace, source, destination string) string {
	v := url.Values{}
	v.Set("source", source)
	v.Set("destination", destination)
	if sourceNamespace != "" {
		v.Set("source_namespace", sourceNamespace)
	}
	return "/v1/service-intention?" + v.Encode()
}

// Info returns the intention from source (in sourceNamespace, which defaults
// to the destination namespace) to destination in the namespace of the query
// options.
func (s *ServiceIntentions) Info(sourceNamespace, source, destination string, q *QueryOptions) (*ServiceIntention, *QueryMeta, error) {
	if source == "" || destination == "" {
		return nil, nil, errors.New("source and destination are required")
	}
	var resp ServiceIntention
	qm, err := s.client.query(intentionKeyQuery(sourceNamespace, source, destination), &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return &resp, qm, nil
}

// Upsert creates or replaces an intention. An intention without a namespace
// belongs to the namespace of the write options.
func (s *ServiceIntentions) Upsert(intention *ServiceIntention, w *WriteOptions) (*WriteMeta, error) {
	if intention == nil {
		return nil, errors.New("missing service intention")
	}
	return s.client.put("/v1/service-intention", intention, nil, w)
}

// Delete deletes an intention of the namespace of the write options.
func (s *ServiceIntentions) Delete(sourceNamespace, source, destination string, w *WriteOptions) (*WriteMeta, error) {
	if source == "" || destination == "" {
		return nil, errors.New("source and destination are required")
	}
	return s.client.delete(intentionKeyQuery(sourceNamespace, source, destination), nil, nil, w)
}
