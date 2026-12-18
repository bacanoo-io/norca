// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"
)

// MTLS endpoint serves the native mTLS trust bundle and signs workload
// certificates.
type MTLS struct {
	srv *Server
	ctx *RPCContext
}

func NewMTLSEndpoint(srv *Server, ctx *RPCContext) *MTLS {
	return &MTLS{srv: srv, ctx: ctx}
}

// Roots returns the trust bundle of the region: the public certificates of
// its own CAs. Workload mTLS is region-local, so the bundle never holds the
// CAs of another region. The certificates are public, so the endpoint needs
// no ACL capability; any caller that can authenticate (including the
// anonymous token) may read them.
func (m *MTLS) Roots(args *structs.MTLSRootsRequest, reply *structs.MTLSRootsResponse) error {
	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward("MTLS.Roots", args, args, reply); done {
		return err
	}
	m.srv.MeasureRPCRate("mtls", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "roots"}, time.Now())

	region := m.srv.Region()
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			roots, err := store.MTLSRoots(ws)
			if err != nil {
				return err
			}
			reply.Roots = make([]*structs.MTLSRoot, 0, len(roots))
			reply.TrustDomain, reply.ActiveRootID = "", ""
			for _, root := range roots {
				if root.Region != region {
					continue
				}
				if root.Active {
					reply.TrustDomain = root.TrustDomain
					reply.ActiveRootID = root.ID
				}
				reply.Roots = append(reply.Roots, root.Public())
			}
			slices.SortStableFunc(reply.Roots, func(a, b *structs.MTLSRoot) int {
				return a.NotBefore.Compare(b.NotBefore)
			})

			// Norca: the link bundle, followed by the same query.
			linkCA, err := store.MTLSLinkCA(ws)
			if err != nil {
				return err
			}
			reply.LinkBundlePEM = mtlsLinkBundle(linkCA, region)

			index, err := store.Index(state.TableMTLSRoots)
			if err != nil {
				return err
			}
			linkIndex, err := store.Index(state.TableMTLSLinkCA)
			if err != nil {
				return err
			}
			reply.Index = max(1, index, linkIndex)
			m.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return m.srv.blockingRPC(&opts)
}

// SignCertificate signs a workload certificate for a task. The request
// carries the workload identity token of the task, which proves the identity
// independently of ACLs; when ACLs are enabled, the caller must also be the
// client node running the allocation, or the task itself. The SPIFFE ID and
// the DNS names come from the allocation; only the public key is taken from
// the CSR, so private keys never travel over RPC.
func (m *MTLS) SignCertificate(args *structs.MTLSSignRequest, reply *structs.MTLSSignResponse) error {
	authErr := m.srv.Authenticate(m.ctx, args)
	if err := m.srv.checkNodeRPCRegion(m.ctx, args); err != nil {
		return err
	}
	if done, err := m.srv.forward("MTLS.SignCertificate", args, args, reply); done {
		return err
	}
	m.srv.MeasureRPCRate("mtls", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "sign_certificate"}, time.Now())

	if !ServersMeetMinimumNorcaVersion(m.srv.serf.Members(), m.srv.Region(), false) {
		return fmt.Errorf("all servers must be running Norca %v or later to issue mTLS certificates", minNorcaFeaturesVersion)
	}
	if !m.srv.mtlsConfig().IsEnabled() {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "native mTLS is disabled in the server configuration")
	}
	if args.IdentityToken == "" || args.CSR == "" {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "a workload identity token and a CSR are required")
	}

	claims, err := m.srv.VerifyClaim(args.IdentityToken)
	if err != nil || claims.AllocationID == "" {
		return structs.ErrPermissionDenied
	}
	if claims.AllocationID != args.AllocID || claims.TaskName != args.TaskName {
		return structs.ErrPermissionDenied
	}

	alloc, err := m.srv.State().AllocByID(nil, claims.AllocationID)
	if err != nil {
		return err
	}
	if alloc == nil || alloc.Job == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "allocation %s not found", claims.AllocationID)
	}
	// The identity of a dispatched or periodic child names its parent job
	// (Allocation.ToIdentityClaims), as the SPIFFE ID below does
	// (mtlsWorkloadJobID); comparing with alloc.JobID refused every child
	// (review finding MUK-28).
	if alloc.Namespace != claims.Namespace || mtlsWorkloadJobID(alloc.Job) != claims.JobID {
		return structs.ErrPermissionDenied
	}
	if alloc.TerminalStatus() {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "allocation %s is terminal", alloc.ID)
	}

	if m.srv.config.ACLEnabled {
		identity := args.GetIdentity()
		switch {
		case identity == nil:
			return structs.ErrPermissionDenied
		case identity.ClientID != "" && identity.ClientID == alloc.NodeID:
		case identity.Claims != nil && identity.Claims.AllocationID == alloc.ID:
		default:
			return structs.ErrPermissionDenied
		}
	}

	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil || tg.LookupTask(args.TaskName) == nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "task %q is not part of the allocation", args.TaskName)
	}
	services := tg.MTLSServices()
	if len(services) == 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "task group %q has no service with an mtls block", tg.Name)
	}

	csr, err := parseWorkloadCSR(args.CSR)
	if err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}

	jobID := mtlsWorkloadJobID(alloc.Job)
	for _, check := range []struct{ kind, value string }{
		{"namespace", alloc.Namespace}, {"job", jobID}, {"group", tg.Name},
	} {
		if err := structs.ValidateSPIFFESegment(check.kind, check.value); err != nil {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
		}
	}

	snap, err := m.srv.State().Snapshot()
	if err != nil {
		return err
	}
	if args.Link {
		return m.signLinkCertificate(snap, alloc.Namespace, jobID, tg, csr, reply)
	}
	roots, err := snap.MTLSRoots(nil)
	if err != nil {
		return err
	}
	active := mtlsActiveRoot(m.srv.Region(), roots)
	if active == nil {
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the certificate authority of the region is not initialized yet")
	}
	spiffeID := structs.MTLSWorkloadSPIFFEID(active.TrustDomain, alloc.Namespace, jobID, tg.Name)
	dnsNames := structs.MTLSGroupDNSNames(services, alloc.Namespace, m.srv.Region())

	signer, err := m.srv.mtls.signer(active)
	if err != nil {
		m.srv.mtls.logger.Error("failed to load the key of the certificate authority", "root_id", active.ID, "error", err)
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the certificate authority is not available: %v", err)
	}
	certPEM, cert, err := signWorkloadCert(signer, csr, spiffeID, dnsNames, m.srv.mtlsConfig().LeafCertTTL)
	if err != nil {
		return err
	}
	m.srv.metricsCounters.certificatesIssued.Add(1)
	metrics.IncrCounter([]string{"server", "mtls", "certificates_issued"}, 1)

	reply.CertPEM = certPEM
	reply.SPIFFEID = spiffeID
	reply.RootID = active.ID
	reply.NotBefore = cert.NotBefore
	reply.NotAfter = cert.NotAfter
	reply.Index = active.ModifyIndex
	return nil
}

// signLinkCertificate signs the link certificate of a task of group tg for
// the public key of csr: the group's SPIFFE ID under the link trust domain
// of the region and no other name (the link intermediate constrains URI
// names only), valid for leaf_cert_ttl and never past the intermediate. The
// reply carries the chain of the leaf and the intermediate, and the link root
// as the bundle. Without an installed link CA it answers 503, which the
// clients retry.
//
// A group without a link service gets a 409, not a 400: the client asks for
// a link certificate because its allocation has a link service, so the
// state can only disagree while an in-place update that removed it hasn't
// reached the client yet. The client retries, and stops asking once the
// update arrives. A region that can't have a link trust domain stays a 400.
func (m *MTLS) signLinkCertificate(snap *state.StateSnapshot, namespace, jobID string, tg *structs.TaskGroup,
	csr *x509.CertificateRequest, reply *structs.MTLSSignResponse) error {
	if !tg.MTLSLink() {
		return structs.NewErrRPCCodedf(http.StatusConflict, "task group %q has no app mode mtls service with link = true", tg.Name)
	}
	region := m.srv.Region()
	trustDomain, err := mtlsLinkTrustDomain(region)
	if err != nil {
		return err
	}
	linkCA, err := snap.MTLSLinkCA(nil)
	if err != nil {
		return err
	}
	if err := mtlsLinkCAInstalledFor(linkCA, region); err != nil {
		if errors.Is(err, errMTLSLinkCANotInstalled) {
			return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the link CA of the region is not installed")
		}
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the link CA of the region is not installed: %v", err)
	}
	// The validity is checked before the key is decrypted: the row first,
	// then the certificate it holds.
	now := time.Now()
	if !linkCA.NotAfter.IsZero() && !now.Before(linkCA.NotAfter) {
		return errLinkCAExpired(linkCA.NotAfter)
	}
	caCert, err := parseLinkCACert(linkCA.CertPEM)
	if err != nil {
		m.srv.mtls.logger.Error("failed to parse the link CA intermediate", "error", err)
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the link CA of the region is not available: %v", err)
	}
	if now.Before(caCert.NotBefore) {
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable,
			"the link CA intermediate of the region is not valid before %s: check the clocks or install another one",
			caCert.NotBefore.UTC().Format(time.RFC3339))
	}
	if !now.Before(caCert.NotAfter) {
		return errLinkCAExpired(caCert.NotAfter)
	}
	signer, err := m.srv.mtls.linkSigner(linkCA, caCert)
	if err != nil {
		m.srv.mtls.logger.Error("failed to load the key of the link CA", "error", err)
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the link CA of the region is not available: %v", err)
	}

	spiffeID := structs.MTLSWorkloadSPIFFEID(trustDomain, namespace, jobID, tg.Name)
	// Norca: a link certificate never lasts longer than
	// linkca.MaxLeafLifetime, whatever leaf_cert_ttl says, so that a link
	// root rotation knows when the leaves of the old root are gone.
	certPEM, cert, err := signLinkCert(signer, csr, spiffeID, min(m.srv.mtlsConfig().LeafCertTTL, linkca.MaxLeafLifetime))
	if err != nil {
		return err
	}
	metrics.IncrCounter([]string{"server", "mtls", "link_certificates_issued"}, 1)

	reply.CertPEM = certPEM
	reply.ChainPEM = certPEM + normalizeLinkPEM(linkCA.CertPEM)
	reply.LinkBundlePEM = mtlsLinkBundle(linkCA, region)
	reply.SPIFFEID = spiffeID
	reply.NotBefore = cert.NotBefore
	reply.NotAfter = cert.NotAfter
	reply.Index = linkCA.ModifyIndex
	return nil
}

// errLinkCAExpired is the 503 for a link CA intermediate that expired at
// notAfter: link certificates wait for a new one.
func errLinkCAExpired(notAfter time.Time) error {
	return structs.NewErrRPCCodedf(http.StatusServiceUnavailable,
		"the link CA intermediate of the region expired at %s: request and install a new one",
		notAfter.UTC().Format(time.RFC3339))
}

// mtlsWorkloadJobID returns the job ID of the SPIFFE ID of a job's
// workloads: dispatched and periodic child jobs share the identity of their
// parent job.
func mtlsWorkloadJobID(job *structs.Job) string {
	if job.ParentID != "" {
		return job.ParentID
	}
	return job.ID
}

// RotateCA replaces the active CA of the region: it activates the prepared
// CA, or a new one if none is prepared. It requires a management token.
func (m *MTLS) RotateCA(args *structs.MTLSRotateRequest, reply *structs.MTLSRotateResponse) (retErr error) {
	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward("MTLS.RotateCA", args, args, reply); done {
		return err
	}
	defer m.srv.auditCall("MTLS.RotateCA", args).done(&retErr)
	m.srv.MeasureRPCRate("mtls", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "rotate_ca"}, time.Now())

	if err := m.allowCAChange(args); err != nil {
		return err
	}
	root, index, err := m.srv.mtls.rotate()
	if err != nil {
		return err
	}
	reply.RootID = root.ID
	reply.Index = index
	return nil
}

// PrepareCA prepares the next CA of the region: it enters the trust bundle
// and signs nothing until ActivateCA (or RotateCA). An already prepared CA is
// returned. It requires a management token.
func (m *MTLS) PrepareCA(args *structs.MTLSPrepareRequest, reply *structs.MTLSRotateResponse) (retErr error) {
	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward("MTLS.PrepareCA", args, args, reply); done {
		return err
	}
	defer m.srv.auditCall("MTLS.PrepareCA", args).done(&retErr)
	m.srv.MeasureRPCRate("mtls", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "prepare_ca"}, time.Now())

	if err := m.allowCAChange(args); err != nil {
		return err
	}
	root, index, err := m.srv.mtls.prepare()
	if err != nil {
		return err
	}
	reply.RootID = root.ID
	reply.Index = index
	return nil
}

// ActivateCA makes the prepared CA of the region the active one; the active
// one retires. It requires a management token.
func (m *MTLS) ActivateCA(args *structs.MTLSActivateRequest, reply *structs.MTLSRotateResponse) (retErr error) {
	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward("MTLS.ActivateCA", args, args, reply); done {
		return err
	}
	defer m.srv.auditCall("MTLS.ActivateCA", args).done(&retErr)
	m.srv.MeasureRPCRate("mtls", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "activate_ca"}, time.Now())

	if err := m.allowCAChange(args); err != nil {
		return err
	}
	root, index, err := m.srv.mtls.activate(args.RootID)
	if err != nil {
		return err
	}
	reply.RootID = root.ID
	reply.Index = index
	return nil
}

// LinkCARequest generates a new key pair for the link CA of the region on
// the leader and returns its CSR for the link trust domain of the region. The
// key stays in the state, encrypted; it replaces a pending one, and an
// installed intermediate keeps signing until the new one is installed. It
// requires operator write.
func (m *MTLS) LinkCARequest(args *structs.MTLSLinkCACSRRequest, reply *structs.MTLSLinkCACSRResponse) (retErr error) {
	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward("MTLS.LinkCARequest", args, args, reply); done {
		return err
	}
	defer m.srv.auditCall("MTLS.LinkCARequest", args).done(&retErr)
	m.srv.MeasureRPCRate("mtls", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "link_ca_request"}, time.Now())

	if err := m.allowLinkCAChange(args); err != nil {
		return err
	}
	res, err := m.srv.mtls.linkRequest(args.Force)
	if err != nil {
		return linkCAError(err)
	}
	reply.CSR = res.CSR
	reply.DroppedIntermediate = res.DroppedIntermediate
	reply.Index = res.Index
	return nil
}

// LinkCAInstall installs the intermediate of the pending request of the
// link CA: it must carry the pending key, chain to the given link root and
// carry the name constraint of the region. The installed intermediate again
// changes nothing. It requires operator write.
func (m *MTLS) LinkCAInstall(args *structs.MTLSLinkCAInstallRequest, reply *structs.GenericResponse) (retErr error) {
	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward("MTLS.LinkCAInstall", args, args, reply); done {
		return err
	}
	defer m.srv.auditCall("MTLS.LinkCAInstall", args).done(&retErr)
	m.srv.MeasureRPCRate("mtls", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "link_ca_install"}, time.Now())

	if err := m.allowLinkCAChange(args); err != nil {
		return err
	}
	index, err := m.srv.mtls.linkInstall(args.CertPEM, args.RootPEM, args.ReplaceRoot)
	if err != nil {
		return linkCAError(err)
	}
	reply.Index = index
	return nil
}

// LinkCATrust (Norca) changes the link roots the region trusts besides its
// root: it sets the next root of a link root rotation, which enters the link
// bundle at once and signs nothing here, or removes the next or the previous
// root from the link bundle. It requires operator write.
func (m *MTLS) LinkCATrust(args *structs.MTLSLinkCATrustRequest, reply *structs.GenericResponse) (retErr error) {
	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward("MTLS.LinkCATrust", args, args, reply); done {
		return err
	}
	defer m.srv.auditCall("MTLS.LinkCATrust", args).done(&retErr)
	m.srv.MeasureRPCRate("mtls", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "link_ca_trust"}, time.Now())

	if err := m.allowLinkCAChange(args); err != nil {
		return err
	}
	index, err := m.srv.mtls.linkTrust(args)
	if err != nil {
		return linkCAError(err)
	}
	reply.Index = index
	return nil
}

// LinkCAStatus returns the status of the link CA of the region: the
// installed intermediate, its expiry, the fingerprint of its root and
// whether a request is pending; never a key. It supports blocking queries
// and requires operator read.
func (m *MTLS) LinkCAStatus(args *structs.MTLSLinkCAStatusRequest, reply *structs.MTLSLinkCAStatusResponse) error {
	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward("MTLS.LinkCAStatus", args, args, reply); done {
		return err
	}
	m.srv.MeasureRPCRate("mtls", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "mtls", "link_ca_status"}, time.Now())

	if aclObj, err := m.srv.ResolveACL(args); err != nil {
		return err
	} else if m.srv.config.ACLEnabled && (aclObj == nil || !aclObj.AllowOperatorRead()) {
		return structs.ErrPermissionDenied
	}

	region := m.srv.Region()
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			linkCA, err := store.MTLSLinkCA(ws)
			if err != nil {
				return err
			}
			fillMTLSLinkCAStatus(reply, region, linkCA, m.srv.mtls.logger)
			index, err := store.Index(state.TableMTLSLinkCA)
			if err != nil {
				return err
			}
			reply.Index = max(1, index)
			m.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return m.srv.blockingRPC(&opts)
}

// allowLinkCAChange checks that the caller may change the link CA of the
// region: operator write is required (a client node's secret resolves to no
// ACL object and is not enough), and native mTLS must be enabled.
func (m *MTLS) allowLinkCAChange(args structs.RequestWithIdentity) error {
	if aclObj, err := m.srv.ResolveACL(args); err != nil {
		return err
	} else if m.srv.config.ACLEnabled && (aclObj == nil || !aclObj.AllowOperatorWrite()) {
		return structs.ErrPermissionDenied
	}
	if !m.srv.mtlsConfig().IsEnabled() {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "native mTLS is disabled in the server configuration")
	}
	return nil
}

// linkCAError gives the errors of a change of the link CA the code the
// caller acts on: 503 while the keyring is not ready (try later), 409 when
// the link CA changed under the change (try again).
func linkCAError(err error) error {
	switch {
	case errors.Is(err, errMTLSNotReady):
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "%v", err)
	case errors.Is(err, structs.ErrMTLSLinkCAChanged):
		return structs.NewErrRPCCodedf(http.StatusConflict, "%v", err)
	}
	return err
}

// allowCAChange checks that the caller may change the CA of the region: a
// management token is required (a client node's secret resolves to no ACL
// object and is not enough), and native mTLS must be enabled.
func (m *MTLS) allowCAChange(args structs.RequestWithIdentity) error {
	if aclObj, err := m.srv.ResolveACL(args); err != nil {
		return err
	} else if m.srv.config.ACLEnabled && (aclObj == nil || !aclObj.IsManagement()) {
		return structs.ErrPermissionDenied
	}
	if !m.srv.mtlsConfig().IsEnabled() {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "native mTLS is disabled in the server configuration")
	}
	return nil
}
