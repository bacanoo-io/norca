// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/x509"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/shoenig/test/must"
)

// newMTLSCATestServer starts a server whose CA loop runs only until the CA of
// the region exists (and on keyring changes), so the tests drive reconcile
// themselves. activationDelay, if not nil, is the ca_activation_delay.
func newMTLSCATestServer(t *testing.T, activationDelay *time.Duration) (*Server, *structs.MTLSRoot) {
	t.Helper()
	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.mtlsCAInterval = time.Hour
		if activationDelay != nil {
			c.MTLSConfig = &config.MTLSConfig{CAActivationDelay: activationDelay}
		}
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, srv.RPC)
	return srv, waitForMTLSRoot(t, srv)
}

// mtlsRegionRoots returns the active and the prepared root of the server's
// region and the number of its roots.
func mtlsRegionRoots(t *testing.T, srv *Server) (active, prepared *structs.MTLSRoot, count int) {
	t.Helper()
	roots, err := srv.State().MTLSRoots(nil)
	must.NoError(t, err)
	active, prepared, local, _ := mtlsSplitRoots(srv.Region(), roots)
	count = len(local)
	if active != nil {
		count++
	}
	if prepared != nil {
		count++
	}
	return active, prepared, count
}

// mtlsSignTest signs a workload certificate for a new allocation and returns
// the reply and the certificate.
func mtlsSignTest(t *testing.T, srv *Server) (*structs.MTLSSignResponse, *x509.Certificate) {
	t.Helper()
	alloc, token := mtlsTestAlloc(t, srv, nil)
	var reply structs.MTLSSignResponse
	must.NoError(t, srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
		AllocID: alloc.ID, TaskName: "web", IdentityToken: token, CSR: newTestCSR(t),
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &reply))
	return &reply, parsePEMCert(t, reply.CertPEM)
}

// mustChainTo checks that cert is signed by the CA of root and not by the
// CA of other.
func mustChainTo(t *testing.T, cert *x509.Certificate, root, other *structs.MTLSRoot) {
	t.Helper()
	must.NoError(t, cert.CheckSignatureFrom(parsePEMCert(t, root.RootCert)))
	must.Error(t, cert.CheckSignatureFrom(parsePEMCert(t, other.RootCert)))
}

// mtlsUpsertRoots writes roots through Raft, as the leader does.
func mtlsUpsertRoots(t *testing.T, srv *Server, roots ...*structs.MTLSRoot) {
	t.Helper()
	_, _, err := srv.raftApply(structs.MTLSRootsUpsertRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.MTLSRootsUpsertRequest{Roots: roots})
	must.NoError(t, err)
}

// mtlsAgeRoot makes the active root look old enough to be rotated: two thirds
// of its life are behind it, and until is left of it.
func mtlsAgeRoot(t *testing.T, srv *Server, root *structs.MTLSRoot, until time.Duration) {
	t.Helper()
	aged := root.Copy()
	aged.NotBefore = time.Now().UTC().Add(-4 * 365 * 24 * time.Hour)
	aged.NotAfter = time.Now().UTC().Add(until)
	mtlsUpsertRoots(t, srv, aged)
}

func TestMTLSCA_PrepareKeepsActiveSigning(t *testing.T) {
	ci.Parallel(t)
	srv, first := newMTLSCATestServer(t, nil)

	var prep structs.MTLSRotateResponse
	must.NoError(t, srv.RPC("MTLS.PrepareCA", &structs.MTLSPrepareRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &prep))
	must.NotEq(t, first.ID, prep.RootID)

	active, prepared, count := mtlsRegionRoots(t, srv)
	must.Eq(t, 2, count)
	must.Eq(t, first.ID, active.ID)
	must.NotNil(t, prepared)
	must.Eq(t, prep.RootID, prepared.ID)
	must.False(t, prepared.Active)
	must.False(t, prepared.PreparedAt.IsZero())
	must.True(t, prepared.RotatedOutAt.IsZero())
	must.SliceNotEmpty(t, prepared.SigningKey)
	must.Eq(t, first.TrustDomain, prepared.TrustDomain)

	// The old CA still signs.
	reply, cert := mtlsSignTest(t, srv)
	must.Eq(t, first.ID, reply.RootID)
	mustChainTo(t, cert, first, prepared)

	// The trust bundle holds both, without keys; the active one is the old.
	roots := mtlsRoots(t, srv)
	must.Eq(t, first.ID, roots.ActiveRootID)
	must.Len(t, 2, roots.Roots)
	ids := map[string]*structs.MTLSRoot{}
	for _, root := range roots.Roots {
		must.Nil(t, root.SigningKey)
		ids[root.ID] = root
	}
	must.True(t, ids[prepared.ID].IsPrepared())
	must.Eq(t, prepared.RootCert, ids[prepared.ID].RootCert)
	bundle := mtlsBundle(t, roots)
	_, err := bundle.Verify([]*x509.Certificate{cert})
	must.NoError(t, err)

	// Preparing again returns the prepared CA.
	var again structs.MTLSRotateResponse
	must.NoError(t, srv.RPC("MTLS.PrepareCA", &structs.MTLSPrepareRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &again))
	must.Eq(t, prep.RootID, again.RootID)
	_, _, count = mtlsRegionRoots(t, srv)
	must.Eq(t, 2, count)
}

func TestMTLSCA_ActivateRetiresOld(t *testing.T) {
	ci.Parallel(t)
	srv, first := newMTLSCATestServer(t, nil)

	prepared, _, err := srv.mtls.prepare()
	must.NoError(t, err)
	var act structs.MTLSRotateResponse
	must.NoError(t, srv.RPC("MTLS.ActivateCA", &structs.MTLSActivateRequest{
		RootID: prepared.ID, WriteRequest: structs.WriteRequest{Region: "global"}}, &act))
	must.Eq(t, prepared.ID, act.RootID)

	active, stillPrepared, count := mtlsRegionRoots(t, srv)
	must.Eq(t, 2, count)
	must.Nil(t, stillPrepared)
	must.Eq(t, prepared.ID, active.ID)
	must.True(t, active.Active)
	must.True(t, prepared.PreparedAt.Equal(active.PreparedAt))
	old, err := srv.State().MTLSRootByID(nil, first.ID)
	must.NoError(t, err)
	must.False(t, old.Active)
	must.False(t, old.RotatedOutAt.IsZero())
	must.Nil(t, old.SigningKey)
	must.Eq(t, "", old.SigningKeyID)

	reply, cert := mtlsSignTest(t, srv)
	must.Eq(t, prepared.ID, reply.RootID)
	mustChainTo(t, cert, active, first)
	must.Eq(t, prepared.ID, mtlsRoots(t, srv).ActiveRootID)
}

func TestMTLSCA_ReconcileKeepsPrepared(t *testing.T) {
	ci.Parallel(t)
	srv, first := newMTLSCATestServer(t, nil)

	prepared, _, err := srv.mtls.prepare()
	must.NoError(t, err)
	for range 2 {
		must.NoError(t, srv.mtls.reconcile())
	}
	active, got, count := mtlsRegionRoots(t, srv)
	must.Eq(t, 2, count)
	must.Eq(t, first.ID, active.ID)
	must.NotNil(t, got)
	must.Eq(t, prepared.ID, got.ID)
	must.True(t, got.IsPrepared())
	must.SliceNotEmpty(t, got.SigningKey)

	// A second prepared root (prepared later) never signed anything and is
	// removed; the first one stays.
	extra, err := srv.generatePreparedMTLSRoot(first.TrustDomain, time.Hour*24*365, time.Now().UTC())
	must.NoError(t, err)
	mtlsUpsertRoots(t, srv, extra)
	must.NoError(t, srv.mtls.reconcile())
	_, got, count = mtlsRegionRoots(t, srv)
	must.Eq(t, 2, count)
	must.Eq(t, prepared.ID, got.ID)
	gone, err := srv.State().MTLSRootByID(nil, extra.ID)
	must.NoError(t, err)
	must.Nil(t, gone)

	// A root key rotation re-encrypts the key of the prepared CA too, so
	// the old root key is free.
	oldKey := got.SigningKeyID
	var keyResp structs.KeyringRotateRootKeyResponse
	must.NoError(t, srv.RPC("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &keyResp))
	must.NoError(t, srv.mtls.reconcile())
	active, got, _ = mtlsRegionRoots(t, srv)
	must.Eq(t, keyResp.Key.KeyID, active.SigningKeyID)
	must.Eq(t, keyResp.Key.KeyID, got.SigningKeyID)
	inUse, err := srv.State().IsRootKeyMetaInUse(oldKey)
	must.NoError(t, err)
	must.False(t, inUse)
}

func TestMTLSCA_AutoRotationPreparesThenActivates(t *testing.T) {
	ci.Parallel(t)

	t.Run("delay", func(t *testing.T) {
		ci.Parallel(t)
		srv, first := newMTLSCATestServer(t, pointer.Of(time.Hour))

		// Before two thirds of its life nothing happens.
		must.NoError(t, srv.mtls.reconcile())
		_, prepared, count := mtlsRegionRoots(t, srv)
		must.Nil(t, prepared)
		must.Eq(t, 1, count)

		// At two thirds the next CA is prepared; the old one still signs.
		mtlsAgeRoot(t, srv, first, 365*24*time.Hour)
		must.NoError(t, srv.mtls.reconcile())
		active, prepared, count := mtlsRegionRoots(t, srv)
		must.Eq(t, 2, count)
		must.Eq(t, first.ID, active.ID)
		must.NotNil(t, prepared)
		must.False(t, prepared.PreparedAt.IsZero())

		// Within the delay it is not activated.
		must.NoError(t, srv.mtls.reconcile())
		active, again, _ := mtlsRegionRoots(t, srv)
		must.Eq(t, first.ID, active.ID)
		must.Eq(t, prepared.ID, again.ID)

		// Once the delay has passed it is.
		earlier := prepared.Copy()
		earlier.PreparedAt = time.Now().UTC().Add(-time.Hour - time.Minute)
		mtlsUpsertRoots(t, srv, earlier)
		must.NoError(t, srv.mtls.reconcile())
		active, none, count := mtlsRegionRoots(t, srv)
		must.Nil(t, none)
		must.Eq(t, 2, count)
		must.Eq(t, prepared.ID, active.ID)
		old, err := srv.State().MTLSRootByID(nil, first.ID)
		must.NoError(t, err)
		must.False(t, old.RotatedOutAt.IsZero())
		must.Nil(t, old.SigningKey)
	})

	t.Run("deadline", func(t *testing.T) {
		ci.Parallel(t)
		srv, first := newMTLSCATestServer(t, pointer.Of(720*time.Hour))

		// Less than a workload certificate lifetime is left of the active
		// CA: the prepared one is activated before the delay has passed.
		mtlsAgeRoot(t, srv, first, 365*24*time.Hour)
		must.NoError(t, srv.mtls.reconcile())
		_, prepared, _ := mtlsRegionRoots(t, srv)
		must.NotNil(t, prepared)
		active, _, _ := mtlsRegionRoots(t, srv)
		mtlsAgeRoot(t, srv, active, time.Hour)
		// The activation comes before the delay: reconcile warns.
		must.True(t, mtlsActivationEarly(prepared, 720*time.Hour, time.Now().UTC()))
		must.NoError(t, srv.mtls.reconcile())
		active, none, _ := mtlsRegionRoots(t, srv)
		must.Nil(t, none)
		must.Eq(t, prepared.ID, active.ID)
	})

	// Nothing is prepared and less than a workload certificate lifetime is
	// left of the active CA, or it has expired: one pass creates and
	// activates the next one, as with a delay of zero.
	for name, until := range map[string]time.Duration{
		"past deadline": time.Hour,
		"expired":       -time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			srv, first := newMTLSCATestServer(t, pointer.Of(720*time.Hour))

			mtlsAgeRoot(t, srv, first, until)
			must.NoError(t, srv.mtls.reconcile())
			active, prepared, count := mtlsRegionRoots(t, srv)
			must.Nil(t, prepared)
			must.Eq(t, 2, count)
			must.NotEq(t, first.ID, active.ID)
			must.True(t, active.Active)
			old, err := srv.State().MTLSRootByID(nil, first.ID)
			must.NoError(t, err)
			must.False(t, old.RotatedOutAt.IsZero())
			must.Nil(t, old.SigningKey)

			reply, cert := mtlsSignTest(t, srv)
			must.Eq(t, active.ID, reply.RootID)
			mustChainTo(t, cert, active, first)
		})
	}

	t.Run("zero", func(t *testing.T) {
		ci.Parallel(t)
		srv, first := newMTLSCATestServer(t, pointer.Of(time.Duration(0)))

		// One pass prepares and activates: today's one-step rotation.
		mtlsAgeRoot(t, srv, first, 365*24*time.Hour)
		must.NoError(t, srv.mtls.reconcile())
		active, prepared, count := mtlsRegionRoots(t, srv)
		must.Nil(t, prepared)
		must.Eq(t, 2, count)
		must.NotEq(t, first.ID, active.ID)
		old, err := srv.State().MTLSRootByID(nil, first.ID)
		must.NoError(t, err)
		must.False(t, old.RotatedOutAt.IsZero())

		reply, cert := mtlsSignTest(t, srv)
		must.Eq(t, active.ID, reply.RootID)
		mustChainTo(t, cert, active, first)
	})
}

// TestMTLSCA_ActivationDelayCut checks when the deadline cuts the delay
// short: the activation of a root prepared within ca_activation_delay is
// early, and a delay longer than ca_cert_ttl/3 - leaf_cert_ttl is reported
// at the start of the CA loop.
func TestMTLSCA_ActivationDelayCut(t *testing.T) {
	ci.Parallel(t)

	now := time.Now().UTC()
	prepared := &structs.MTLSRoot{PreparedAt: now.Add(-time.Hour)}
	must.True(t, mtlsActivationEarly(prepared, 2*time.Hour, now))
	must.False(t, mtlsActivationEarly(prepared, time.Hour, now))
	must.False(t, mtlsActivationEarly(prepared, 0, now))

	conf := config.DefaultMTLSConfig()
	limit, cut := mtlsActivationDelayCut(conf)
	must.False(t, cut)
	must.Eq(t, config.DefaultMTLSCACertTTL/3-config.DefaultMTLSLeafCertTTL, limit)

	small := &config.MTLSConfig{CACertTTLHCL: "240h"}
	must.NoError(t, small.Finalize())
	limit, cut = mtlsActivationDelayCut(small)
	must.True(t, cut)
	must.Eq(t, 56*time.Hour, limit)
	small.CAActivationDelay = pointer.Of(56 * time.Hour)
	_, cut = mtlsActivationDelayCut(small)
	must.False(t, cut)
}

// TestMTLSCA_ActivateRefusesOtherTrustDomain checks that activate does not
// make a prepared root of another trust domain active: it drops it and
// answers 409, and the active root stays.
func TestMTLSCA_ActivateRefusesOtherTrustDomain(t *testing.T) {
	ci.Parallel(t)
	srv, first := newMTLSCATestServer(t, nil)

	prepared, _, err := srv.mtls.prepare()
	must.NoError(t, err)
	other := prepared.Copy()
	other.TrustDomain = "before.norca"
	mtlsUpsertRoots(t, srv, other)

	var reply structs.MTLSRotateResponse
	err = srv.RPC("MTLS.ActivateCA", &structs.MTLSActivateRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &reply)
	code, msg, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprint(err))
	must.Eq(t, http.StatusConflict, code)
	must.Eq(t, "the prepared certificate authority belongs to trust domain before.norca, not global.norca; it was dropped, prepare again", msg)

	active, none, count := mtlsRegionRoots(t, srv)
	must.Nil(t, none)
	must.Eq(t, 1, count)
	must.Eq(t, first.ID, active.ID)
	dropped, err := srv.State().MTLSRootByID(nil, prepared.ID)
	must.NoError(t, err)
	must.Nil(t, dropped)

	// Nothing is prepared any more.
	err = srv.RPC("MTLS.ActivateCA", &structs.MTLSActivateRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &reply)
	code, _, _ = structs.CodeFromRPCCodedErr(err)
	must.Eq(t, http.StatusBadRequest, code)
}

func TestMTLSCA_RotateIsPrepareAndActivate(t *testing.T) {
	ci.Parallel(t)
	srv, first := newMTLSCATestServer(t, nil)

	prepared, _, err := srv.mtls.prepare()
	must.NoError(t, err)
	var rotate structs.MTLSRotateResponse
	must.NoError(t, srv.RPC("MTLS.RotateCA", &structs.MTLSRotateRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &rotate))
	must.Eq(t, prepared.ID, rotate.RootID)

	active, none, count := mtlsRegionRoots(t, srv)
	must.Nil(t, none)
	must.Eq(t, 2, count)
	must.Eq(t, prepared.ID, active.ID)
	old, err := srv.State().MTLSRootByID(nil, first.ID)
	must.NoError(t, err)
	must.False(t, old.RotatedOutAt.IsZero())

	// Without a prepared CA, rotate creates and activates a new one.
	must.NoError(t, srv.RPC("MTLS.RotateCA", &structs.MTLSRotateRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &rotate))
	must.NotEq(t, prepared.ID, rotate.RootID)
	must.NotEq(t, first.ID, rotate.RootID)
	active, none, count = mtlsRegionRoots(t, srv)
	must.Nil(t, none)
	must.Eq(t, 3, count)
	must.Eq(t, rotate.RootID, active.ID)
}

func TestMTLSCA_TrustDomainChangeIsOneStep(t *testing.T) {
	ci.Parallel(t)
	srv, first := newMTLSCATestServer(t, nil)

	// The active and the prepared CA are of the trust domain before the
	// change; the configuration names another one (global.norca).
	prepared, _, err := srv.mtls.prepare()
	must.NoError(t, err)
	oldActive := first.Copy()
	oldActive.TrustDomain = "before.norca"
	oldPrepared := prepared.Copy()
	oldPrepared.TrustDomain = "before.norca"
	mtlsUpsertRoots(t, srv, oldActive, oldPrepared)

	must.NoError(t, srv.mtls.reconcile())
	active, none, count := mtlsRegionRoots(t, srv)
	must.Nil(t, none)
	must.Eq(t, 2, count)
	must.NotEq(t, first.ID, active.ID)
	must.NotEq(t, prepared.ID, active.ID)
	must.Eq(t, "global.norca", active.TrustDomain)
	old, err := srv.State().MTLSRootByID(nil, first.ID)
	must.NoError(t, err)
	must.False(t, old.RotatedOutAt.IsZero())
	dropped, err := srv.State().MTLSRootByID(nil, prepared.ID)
	must.NoError(t, err)
	must.Nil(t, dropped)

	reply, cert := mtlsSignTest(t, srv)
	must.Eq(t, active.ID, reply.RootID)
	must.StrHasPrefix(t, "spiffe://global.norca/", cert.URIs[0].String())
}

// gaugeSink keeps the last value of the gauges it is given.
type gaugeSink struct {
	metrics.BlackholeSink

	l      sync.Mutex
	gauges map[string]float32
}

func (g *gaugeSink) SetGauge(key []string, val float32) {
	g.SetGaugeWithLabels(key, val, nil)
}

func (g *gaugeSink) SetGaugeWithLabels(key []string, val float32, _ []metrics.Label) {
	g.l.Lock()
	defer g.l.Unlock()
	if g.gauges == nil {
		g.gauges = map[string]float32{}
	}
	g.gauges[strings.Join(key, ".")] = val
}

func (g *gaugeSink) gauge(key string) (float32, bool) {
	g.l.Lock()
	defer g.l.Unlock()
	v, ok := g.gauges[key]
	return v, ok
}

// TestMTLSCA_PreparedGaugeClearedOnStop checks that the CA loop of a server
// that loses the leadership sets server.mtls.ca.prepared to 0: only the
// leader shows a prepared CA.
func TestMTLSCA_PreparedGaugeClearedOnStop(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := &gaugeSink{}
	conf := metrics.DefaultConfig("")
	conf.EnableHostname = false
	conf.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(conf, sink)
	must.NoError(t, err)
	t.Cleanup(metrics.Shutdown)

	const key = "server.mtls.ca.prepared"
	srv, _ := newMTLSCATestServer(t, nil)
	_, _, err = srv.mtls.prepare()
	must.NoError(t, err)
	v, ok := sink.gauge(key)
	must.True(t, ok)
	must.Eq(t, 1, v)

	// A stopped loop (the leadership was revoked) clears the gauge.
	stopCh := make(chan struct{})
	close(stopCh)
	srv.runMTLSCA(stopCh)
	v, _ = sink.gauge(key)
	must.Eq(t, 0, v)
}
