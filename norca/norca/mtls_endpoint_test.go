// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// TestMTLSEndpoint_ActivateErrors checks the refusals of MTLS.ActivateCA:
// nothing prepared (400), a root_id that is not the prepared CA (409), and a
// token without management (permission denied, 403), which also may not
// prepare.
func TestMTLSEndpoint_ActivateErrors(t *testing.T) {
	ci.Parallel(t)

	srv, root, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.mtlsCAInterval = time.Hour
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	first := waitForMTLSRoot(t, srv)
	operator := mock.CreatePolicyAndToken(t, srv.State(), 1001, "operator-write", `operator { policy = "write" }`)

	activate := func(token, rootID string) (*structs.MTLSRotateResponse, error) {
		var reply structs.MTLSRotateResponse
		err := srv.RPC("MTLS.ActivateCA", &structs.MTLSActivateRequest{
			RootID: rootID, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: token}}, &reply)
		return &reply, err
	}
	prepare := func(token string) (*structs.MTLSRotateResponse, error) {
		var reply structs.MTLSRotateResponse
		err := srv.RPC("MTLS.PrepareCA", &structs.MTLSPrepareRequest{
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: token}}, &reply)
		return &reply, err
	}

	_, err := activate(root.SecretID, "")
	code, msg, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprint(err))
	must.Eq(t, http.StatusBadRequest, code)
	must.Eq(t, "no prepared certificate authority", msg)

	_, err = prepare(operator.SecretID)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
	prepared, err := prepare(root.SecretID)
	must.NoError(t, err)

	_, err = activate(root.SecretID, first.ID)
	code, msg, ok = structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprint(err))
	must.Eq(t, http.StatusConflict, code)
	must.Eq(t, "the prepared certificate authority is "+prepared.RootID+", not "+first.ID, msg)

	_, err = activate(operator.SecretID, prepared.RootID)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())

	// Nothing changed by the refusals.
	roots := mtlsRoots(t, srv)
	must.Eq(t, first.ID, roots.ActiveRootID)
	must.Len(t, 2, roots.Roots)

	reply, err := activate(root.SecretID, prepared.RootID)
	must.NoError(t, err)
	must.Eq(t, prepared.RootID, reply.RootID)
	must.Eq(t, prepared.RootID, mtlsRoots(t, srv).ActiveRootID)
}

// withLinkService gives the group of a job an app mode mtls service with
// link next to its other services.
func withLinkService(j *structs.Job) {
	j.TaskGroups[0].Services = append(j.TaskGroups[0].Services, &structs.Service{
		Name: "link", Provider: structs.ServiceProviderNomad,
		MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeApp, Link: true},
	})
}

// installLinkCA requests and installs the link CA of the server's region,
// signed by root as of signedAt, and returns the intermediate.
func installLinkCA(t *testing.T, srv *Server, root *linkCATestRoot, signedAt time.Time) []byte {
	t.Helper()
	return installLinkCAOpts(t, srv, root, signedAt, false)
}

// installLinkCAOpts is installLinkCA; replaceRoot makes root the only link
// root of the region whatever it had.
func installLinkCAOpts(t *testing.T, srv *Server, root *linkCATestRoot, signedAt time.Time, replaceRoot bool) []byte {
	t.Helper()
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	intermediate := root.sign(t, req.CSR, srv.Region(), signedAt)
	_, err = linkCAInstallOpts(srv, "", intermediate, root.cert, replaceRoot)
	must.NoError(t, err)
	return intermediate
}

// signLink asks for the link certificate of the web task of alloc.
func signLink(t *testing.T, srv *Server, alloc *structs.Allocation, token string) (*structs.MTLSSignResponse, error) {
	t.Helper()
	var reply structs.MTLSSignResponse
	err := srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
		AllocID: alloc.ID, TaskName: "web", IdentityToken: token, CSR: newTestCSR(t), Link: true,
		WriteRequest: structs.WriteRequest{Region: srv.Region()},
	}, &reply)
	return &reply, err
}

// parsePEMChain decodes every certificate of a PEM file.
func parsePEMChain(t *testing.T, data string) []*x509.Certificate {
	t.Helper()
	var chain []*x509.Certificate
	for rest := []byte(data); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		must.NoError(t, err)
		chain = append(chain, cert)
	}
	return chain
}

// TestMTLS_SignCertificate_Link checks the link certificate of a task whose
// group has an mtls service with link: the group's SPIFFE ID under the link
// trust domain of the region and no other name, the chain of the leaf and
// the intermediate, the link root as its bundle, a lifetime of at most
// leaf_cert_ttl and never past the intermediate. The workload certificate of
// the same task stays as it is.
func TestMTLS_SignCertificate_Link(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	intermediate := parsePEMCert(t, string(installLinkCA(t, srv, root, now)))
	alloc, token := mtlsTestAlloc(t, srv, withLinkService)

	reply, err := signLink(t, srv, alloc, token)
	must.NoError(t, err)
	wantID := "spiffe://global.link/ns/default/job/" + alloc.JobID + "/group/web"
	must.Eq(t, wantID, reply.SPIFFEID)
	must.Eq(t, "", reply.RootID)

	leaf := parsePEMCert(t, reply.CertPEM)
	must.Len(t, 1, leaf.URIs)
	must.Eq(t, wantID, leaf.URIs[0].String())
	must.SliceEmpty(t, leaf.DNSNames)
	must.SliceEmpty(t, leaf.IPAddresses)
	must.SliceEmpty(t, leaf.EmailAddresses)
	must.False(t, leaf.IsCA)
	must.True(t, leaf.NotAfter.Equal(reply.NotAfter))
	must.True(t, leaf.NotBefore.Equal(reply.NotBefore))
	ttl := srv.mtlsConfig().LeafCertTTL
	must.False(t, leaf.NotAfter.After(time.Now().Add(ttl)))
	must.Greater(t, ttl-time.Hour, time.Until(leaf.NotAfter))
	must.False(t, leaf.NotAfter.After(intermediate.NotAfter))

	// The chain is the leaf and the intermediate, the bundle the link root.
	chain := parsePEMChain(t, reply.ChainPEM)
	must.Len(t, 2, chain)
	must.Eq(t, leaf.Raw, chain[0].Raw)
	must.Eq(t, intermediate.Raw, chain[1].Raw)
	bundle := parsePEMChain(t, reply.LinkBundlePEM)
	must.Len(t, 1, bundle)
	must.Eq(t, parsePEMCert(t, string(root.cert)).Raw, bundle[0].Raw)
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(bundle[0])
	intermediates.AddCert(chain[1])
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}})
	must.NoError(t, err)

	// The workload certificate of the same task is unchanged: the workload
	// CA, the workload trust domain, the DNS names, no chain.
	var workload structs.MTLSSignResponse
	must.NoError(t, srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
		AllocID: alloc.ID, TaskName: "web", IdentityToken: token, CSR: newTestCSR(t),
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &workload))
	must.Eq(t, "spiffe://global.norca/ns/default/job/"+alloc.JobID+"/group/web", workload.SPIFFEID)
	must.SliceContains(t, parsePEMCert(t, workload.CertPEM).DNSNames, "link.service.default.norca")
	must.Eq(t, "", workload.ChainPEM)
	must.Eq(t, "", workload.LinkBundlePEM)
	must.NotEq(t, "", workload.RootID)

	// An intermediate that expires before leaf_cert_ttl has passed ends the
	// lifetime of the leaf: a root that expires in two hours signs one.
	shortRoot := newLinkCATestRoot(t, now.AddDate(-10, 0, 0).Add(2*time.Hour))
	short := parsePEMCert(t, string(installLinkCAOpts(t, srv, shortRoot, now, true)))
	must.Less(t, 3*time.Hour, time.Until(short.NotAfter))
	reply, err = signLink(t, srv, alloc, token)
	must.NoError(t, err)
	leaf = parsePEMCert(t, reply.CertPEM)
	must.True(t, leaf.NotAfter.Equal(short.NotAfter), must.Sprintf("%s != %s", leaf.NotAfter, short.NotAfter))
	must.Eq(t, short.Raw, parsePEMChain(t, reply.ChainPEM)[1].Raw)
	must.Eq(t, parsePEMCert(t, string(shortRoot.cert)).Raw, parsePEMChain(t, reply.LinkBundlePEM)[0].Raw)
}

// TestMTLS_SignCertificate_LinkLifetimeBound checks that a link certificate
// lasts at most linkca.MaxLeafLifetime even when leaf_cert_ttl is longer,
// while the workload certificate of the same task follows leaf_cert_ttl: a
// link root rotation counts on that bound.
func TestMTLS_SignCertificate_LinkLifetimeBound(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, func(c *Config) {
		c.MTLSConfig = &config.MTLSConfig{LeafCertTTL: 72 * time.Hour}
	})
	now := time.Now()
	installLinkCA(t, srv, newLinkCATestRoot(t, now), now)
	alloc, token := mtlsTestAlloc(t, srv, withLinkService)

	reply, err := signLink(t, srv, alloc, token)
	must.NoError(t, err)
	link := parsePEMCert(t, reply.CertPEM)
	must.False(t, link.NotAfter.After(time.Now().Add(linkca.MaxLeafLifetime)))
	must.Greater(t, linkca.MaxLeafLifetime-time.Hour, time.Until(link.NotAfter))

	var workload structs.MTLSSignResponse
	must.NoError(t, srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
		AllocID: alloc.ID, TaskName: "web", IdentityToken: token, CSR: newTestCSR(t),
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &workload))
	must.Greater(t, 71*time.Hour, time.Until(parsePEMCert(t, workload.CertPEM).NotAfter))
}

// TestMTLS_SignCertificate_LinkRefused checks the refusals of link
// certificates: a group without an mtls service with link (409), a region
// without an installed link CA (503, which the client retries), an installed
// intermediate of another trust domain, an expired one or one not valid yet
// (503).
func TestMTLS_SignCertificate_LinkRefused(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	linked, linkedToken := mtlsTestAlloc(t, srv, withLinkService)

	// No link CA, and only a pending request: 503.
	_, err := signLink(t, srv, linked, linkedToken)
	code, msg := rpcCode(t, err)
	must.Eq(t, http.StatusServiceUnavailable, code)
	must.Eq(t, "the link CA of the region is not installed", msg)
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = signLink(t, srv, linked, linkedToken)
	code, msg = rpcCode(t, err)
	must.Eq(t, http.StatusServiceUnavailable, code)
	must.Eq(t, "the link CA of the region is not installed", msg)

	root := newLinkCATestRoot(t, now)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	_, err = signLink(t, srv, linked, linkedToken)
	must.NoError(t, err)

	// A group without a link service: 409, whatever the link CA; the
	// client's allocation, which asked for one, is behind an update and the
	// client retries. An mtls service with link in sidecar mode doesn't
	// count (validation refuses it).
	plain, plainToken := mtlsTestAlloc(t, srv, nil)
	_, err = signLink(t, srv, plain, plainToken)
	code, msg = rpcCode(t, err)
	must.Eq(t, http.StatusConflict, code)
	must.Eq(t, `task group "web" has no app mode mtls service with link = true`, msg)

	// An expired intermediate: 503.
	expired := root.sign(t, req.CSR, "global", now.AddDate(-3, 0, 0))
	must.True(t, parsePEMCert(t, string(expired)).NotAfter.Before(now))
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) { row.CertPEM = string(expired) })
	_, err = signLink(t, srv, linked, linkedToken)
	code, msg = rpcCode(t, err)
	must.Eq(t, http.StatusServiceUnavailable, code)
	must.StrContains(t, msg, "the link CA intermediate of the region expired")

	// The row says the intermediate expired: 503 before the certificate is
	// even parsed (a broken one here).
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) {
		row.CertPEM, row.NotAfter = "not a certificate", now.Add(-time.Minute)
	})
	_, err = signLink(t, srv, linked, linkedToken)
	code, msg = rpcCode(t, err)
	must.Eq(t, http.StatusServiceUnavailable, code)
	must.StrContains(t, msg, "the link CA intermediate of the region expired")

	// An intermediate not valid yet: 503 that says so.
	future := root.sign(t, req.CSR, "global", now.Add(48*time.Hour))
	must.True(t, parsePEMCert(t, string(future)).NotBefore.After(now))
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) {
		row.CertPEM, row.NotAfter = string(future), parsePEMCert(t, string(future)).NotAfter
	})
	_, err = signLink(t, srv, linked, linkedToken)
	code, msg = rpcCode(t, err)
	must.Eq(t, http.StatusServiceUnavailable, code)
	must.StrContains(t, msg, "the link CA intermediate of the region is not valid before")

	// An intermediate of another trust domain (a snapshot of another region
	// was restored): 503 with the reason.
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) { row.TrustDomain = "us-east.link" })
	_, err = signLink(t, srv, linked, linkedToken)
	code, msg = rpcCode(t, err)
	must.Eq(t, http.StatusServiceUnavailable, code)
	must.StrContains(t, msg, "the link CA of the region is not installed: ")
	must.StrContains(t, msg, `the installed link CA intermediate is of the trust domain "us-east.link"`)
}
