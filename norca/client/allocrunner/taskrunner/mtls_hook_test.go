// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/mtlsproxy"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// fakeMTLSServer implements the MTLS RPCs with an in-memory CA.
type fakeMTLSServer struct {
	t        *testing.T
	lifetime time.Duration
	signErr  error

	mu      sync.Mutex
	changed chan struct{}
	index   uint64
	active  string
	cas     map[string]*fakeCA
	signed  int
	lastCSR *x509.CertificateRequest

	// prepared are the CAs added by prepare, with their preparation time.
	prepared map[string]time.Time

	// allocs are the allocations of the state, by ID: a certificate for
	// one of them gets the DNS names of its group, like the servers sign.
	allocs map[string]*structs.Allocation

	// intentions are the service intentions of the state, with their
	// index; intentionsGate, when set, holds the intention reads until it
	// is closed, and intentionReads counts the reads.
	intentions        []*structs.ServiceIntention
	intentionsIndex   uint64
	intentionsChanged chan struct{}
	intentionsGate    chan struct{}
	intentionReads    int

	// link is the link CA of the region, nil until installLink; linkSigned
	// counts the link certificates. linkBundle, when set, is the link
	// bundle MTLS.Roots answers instead of the root of link.
	link       *fakeLinkCA
	linkSigned int
	linkBundle []byte
}

// fakeLinkCA is a link root and the link intermediate of the region "global"
// it signed, with the key of the intermediate.
type fakeLinkCA struct {
	rootPEM, intermediatePEM []byte
	intermediate             *x509.Certificate
	key                      *ecdsa.PrivateKey
}

// newFakeLinkCA creates a link root and the intermediate of region global.
func newFakeLinkCA(t *testing.T) *fakeLinkCA {
	t.Helper()
	now := time.Now()
	rootPEM, rootKeyPEM, err := linkca.CreateRoot(now)
	must.NoError(t, err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	must.NoError(t, err)
	intermediatePEM, err := linkca.SignIntermediate(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}),
		rootPEM, rootKeyPEM, "global", now)
	must.NoError(t, err)
	block, _ := pem.Decode(intermediatePEM)
	intermediate, err := x509.ParseCertificate(block.Bytes)
	must.NoError(t, err)
	return &fakeLinkCA{rootPEM: rootPEM, intermediatePEM: intermediatePEM, intermediate: intermediate, key: key}
}

// installLink installs a link CA, a new one each time (a new root too). Like
// the servers, it changes the index of MTLS.Roots, which carries the link
// bundle.
func (f *fakeMTLSServer) installLink() *fakeLinkCA {
	link := newFakeLinkCA(f.t)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.link = link
	f.notifyLocked()
	return link
}

// setLinkBundle has MTLS.Roots answer bundle as the link bundle, without a
// new link CA: the link certificates still come from the installed one.
func (f *fakeMTLSServer) setLinkBundle(bundle []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.linkBundle = bundle
	f.notifyLocked()
}

// notifyLocked ends the blocking queries of MTLS.Roots with a new index.
// The caller holds f.mu.
func (f *fakeMTLSServer) notifyLocked() {
	f.index++
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *fakeMTLSServer) linkSignCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.linkSigned
}

// signLink signs a link certificate like the servers: the SPIFFE ID of the
// group under global.link, no DNS names, the chain and the link root. The
// caller holds f.mu.
func (f *fakeMTLSServer) signLink(req *structs.MTLSSignRequest, csr *x509.CertificateRequest, resp *structs.MTLSSignResponse) error {
	if alloc := f.allocs[req.AllocID]; alloc != nil && !alloc.Job.LookupTaskGroup(alloc.TaskGroup).MTLSLink() {
		return structs.NewErrRPCCodedf(http.StatusConflict, "task group %q has no app mode mtls service with link = true", alloc.TaskGroup)
	}
	if f.link == nil {
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the link CA of the region is not installed")
	}
	id := "spiffe://global.link/ns/default/job/example/group/web"
	u, _ := url.Parse(id)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()), URIs: []*url.URL{u},
		NotBefore: now, NotAfter: now.Add(f.lifetime),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.link.intermediate, csr.PublicKey, f.link.key)
	if err != nil {
		return err
	}
	f.linkSigned++
	resp.CertPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	resp.ChainPEM = resp.CertPEM + string(f.link.intermediatePEM)
	resp.LinkBundlePEM = string(f.link.rootPEM)
	resp.SPIFFEID = id
	resp.NotBefore, resp.NotAfter = tmpl.NotBefore, tmpl.NotAfter
	return nil
}

// setIntentions replaces the service intentions of the state.
func (f *fakeMTLSServer) setIntentions(intentions ...*structs.ServiceIntention) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.intentions = intentions
	f.intentionsIndex++
	if f.intentionsChanged != nil {
		close(f.intentionsChanged)
	}
	f.intentionsChanged = make(chan struct{})
}

func (f *fakeMTLSServer) intentionReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.intentionReads
}

// listIntentions answers ServiceIntention.List with a blocking query.
func (f *fakeMTLSServer) listIntentions(req *structs.ServiceIntentionListRequest, resp *structs.ServiceIntentionListResponse) error {
	f.mu.Lock()
	f.intentionReads++
	gate := f.intentionsGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if req.AuthToken != "node-secret" {
		return errors.New("bad credentials")
	}

	f.mu.Lock()
	if f.intentionsChanged == nil {
		f.intentionsChanged = make(chan struct{})
	}
	if req.MinQueryIndex >= f.intentionsIndex {
		ch := f.intentionsChanged
		f.mu.Unlock()
		select {
		case <-ch:
		case <-time.After(200 * time.Millisecond):
		}
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	resp.Intentions = nil
	for _, i := range f.intentions {
		if i.Namespace == req.Namespace {
			resp.Intentions = append(resp.Intentions, i)
		}
	}
	resp.Index = f.intentionsIndex
	return nil
}

// setAlloc puts an allocation into the state of the fake servers.
func (f *fakeMTLSServer) setAlloc(alloc *structs.Allocation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.allocs == nil {
		f.allocs = map[string]*structs.Allocation{}
	}
	f.allocs[alloc.ID] = alloc
}

type fakeCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newFakeMTLSServer(t *testing.T, lifetime time.Duration) *fakeMTLSServer {
	f := &fakeMTLSServer{t: t, lifetime: lifetime, cas: map[string]*fakeCA{}, changed: make(chan struct{})}
	f.rotate("root-1")
	return f
}

func (f *fakeMTLSServer) rotate(id string) {
	f.addCA(id, true)
}

// addCA adds a CA to the trust bundle, the new active one with activate (a
// rotation), or else a CA that signs no certificate of the task, which only
// changes the bundle.
func (f *fakeMTLSServer) addCA(id string, activate bool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(f.t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), URIs: []*url.URL{{Scheme: "spiffe", Host: "global.norca"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	must.NoError(f.t, err)
	cert, _ := x509.ParseCertificate(der)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.cas[id] = &fakeCA{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	if activate {
		f.active = id
	}
	f.notifyLocked()
}

// prepare adds a prepared CA: in the trust bundle, not active.
func (f *fakeMTLSServer) prepare(id string) {
	f.mu.Lock()
	if f.prepared == nil {
		f.prepared = map[string]time.Time{}
	}
	f.prepared[id] = time.Now()
	f.mu.Unlock()
	f.addCA(id, false)
}

func (f *fakeMTLSServer) signCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.signed
}

func (f *fakeMTLSServer) RPC(method string, args, reply any) error {
	switch method {
	case "MTLS.Roots":
		req := args.(*structs.MTLSRootsRequest)
		f.mu.Lock()
		if req.MinQueryIndex >= f.index {
			ch := f.changed
			f.mu.Unlock()
			select {
			case <-ch:
			case <-time.After(200 * time.Millisecond):
			}
			f.mu.Lock()
		}
		defer f.mu.Unlock()
		resp := reply.(*structs.MTLSRootsResponse)
		resp.ActiveRootID = f.active
		resp.TrustDomain = "global.norca"
		resp.Index = f.index
		resp.Roots = nil
		for id, ca := range f.cas {
			resp.Roots = append(resp.Roots, &structs.MTLSRoot{ID: id, Region: "global", RootCert: ca.pem, Active: id == f.active,
				PreparedAt: f.prepared[id]})
		}
		resp.LinkBundlePEM = ""
		switch {
		case f.linkBundle != nil:
			resp.LinkBundlePEM = string(f.linkBundle)
		case f.link != nil:
			resp.LinkBundlePEM = string(f.link.rootPEM)
		}
		return nil

	case "MTLS.SignCertificate":
		req := args.(*structs.MTLSSignRequest)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.signErr != nil {
			return f.signErr
		}
		if req.IdentityToken == "" || req.AuthToken != "node-secret" {
			return errors.New("bad credentials")
		}
		block, _ := pem.Decode([]byte(req.CSR))
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			return err
		}
		f.lastCSR = csr
		if req.Link {
			return f.signLink(req, csr, reply.(*structs.MTLSSignResponse))
		}
		ca := f.cas[f.active]
		id := "spiffe://global.norca/ns/default/job/example/group/web"
		u, _ := url.Parse(id)
		dnsNames := []string{"api.service.norca"}
		if alloc := f.allocs[req.AllocID]; alloc != nil {
			dnsNames = mtlsAllocDNSNames(alloc, "global")
		}
		now := time.Now()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(now.UnixNano()), URIs: []*url.URL{u}, DNSNames: dnsNames,
			NotBefore: now, NotAfter: now.Add(f.lifetime),
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, csr.PublicKey, ca.key)
		if err != nil {
			return err
		}
		f.signed++
		resp := reply.(*structs.MTLSSignResponse)
		resp.CertPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		resp.SPIFFEID = id
		resp.RootID = f.active
		resp.NotBefore, resp.NotAfter = tmpl.NotBefore, tmpl.NotAfter
		return nil

	case "ServiceIntention.List":
		return f.listIntentions(args.(*structs.ServiceIntentionListRequest), reply.(*structs.ServiceIntentionListResponse))
	}
	return errors.New("unknown method " + method)
}

func newTestMTLSHook(t *testing.T, rpc *fakeMTLSServer) (*mtlsHook, *interfaces.TaskPrestartRequest) {
	return newTestMTLSHookWith(t, rpc, nil, nil)
}

// newTestMTLSHookWith creates a hook for the web task of a mock allocation
// whose group service "web" has the mtls block m (app mode if nil).
func newTestMTLSHookWith(t *testing.T, rpc *fakeMTLSServer, m *structs.ServiceMTLS, lifecycle *testMTLSLifecycle) (*mtlsHook, *interfaces.TaskPrestartRequest) {
	alloc := mock.Alloc()
	alloc.SignedIdentities = map[string]string{"web": "jwt"}
	if m == nil {
		m = &structs.ServiceMTLS{Mode: structs.MTLSModeApp}
	}
	tg := alloc.Job.TaskGroups[0]
	tg.Services = []*structs.Service{{Name: "web", Provider: structs.ServiceProviderNomad, MTLS: m}}
	rpc.setAlloc(alloc)
	cfg := &mtlsHookConfig{
		alloc:   alloc,
		task:    tg.Tasks[0],
		rpc:     rpc,
		region:  "global",
		nodeKey: "node-secret",
		events:  &mockEmitter{},
		logger:  testlog.HCLogger(t),
	}
	if lifecycle != nil {
		cfg.lifecycle = lifecycle
	}
	h := newMTLSHook(cfg)
	h.changeCoalesce = 50 * time.Millisecond
	h.changeSplay = 50 * time.Millisecond
	secrets := t.TempDir()
	req := &interfaces.TaskPrestartRequest{
		TaskDir: &allocdir.TaskDir{SecretsDir: secrets},
		TaskEnv: &taskenv.TaskEnv{EnvMap: map[string]string{taskenv.SecretsDir: "/secrets"}},
	}
	return h, req
}

func TestMTLSHook_IssueRenewRotate(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, 3*time.Second)
	h, req := newTestMTLSHook(t, rpc)
	resp := &interfaces.TaskPrestartResponse{}
	must.NoError(t, h.Prestart(context.Background(), req, resp))
	defer h.Stop(context.Background(), nil, nil)

	dir := filepath.Join(req.TaskDir.SecretsDir, "mtls")
	must.Eq(t, filepath.Join("/secrets", "mtls", "cert.pem"), resp.Env["NORCA_MTLS_CERT_FILE"])
	must.Eq(t, filepath.Join("/secrets", "mtls", "key.pem"), resp.Env["NORCA_MTLS_KEY_FILE"])
	must.Eq(t, filepath.Join("/secrets", "mtls", "bundle.pem"), resp.Env["NORCA_MTLS_CA_FILE"])
	must.Eq(t, "spiffe://global.norca/ns/default/job/example/group/web", resp.Env["NORCA_MTLS_SPIFFE_ID"])

	// The key was generated locally: it matches the certificate, and the
	// CSR carried only its public key.
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	must.NoError(t, err)
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	must.NoError(t, err)
	bundle, err := os.ReadFile(filepath.Join(dir, "bundle.pem"))
	must.NoError(t, err)
	pool := x509.NewCertPool()
	must.True(t, pool.AppendCertsFromPEM(bundle))
	_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	must.NoError(t, err)
	must.Eq(t, 1, rpc.signCount())

	// Renewed after two thirds of the lifetime. The files follow a moment after the signing.
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			renewed, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
			if err != nil {
				return err
			}
			if bytes.Equal(pair.Certificate[0], renewed.Certificate[0]) {
				return errors.New("the certificate is not renewed")
			}
			return nil
		}),
		wait.Timeout(10*time.Second), wait.Gap(100*time.Millisecond)))
	must.GreaterEq(t, 2, rpc.signCount())

	// A CA rotation rewrites the bundle and re-issues the certificate.
	rpc.mu.Lock()
	rpc.lifetime = time.Hour
	rpc.mu.Unlock()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return rpc.signCount() >= 3 }),
		wait.Timeout(10*time.Second), wait.Gap(100*time.Millisecond)))
	before := rpc.signCount()
	rpc.rotate("root-2")
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			data, err := os.ReadFile(filepath.Join(dir, "bundle.pem"))
			return err == nil && strings.Count(string(data), "BEGIN CERTIFICATE") == 2 && rpc.signCount() > before
		}),
		wait.Timeout(15*time.Second), wait.Gap(100*time.Millisecond)))
	h.lock.Lock()
	must.Eq(t, "root-2", h.cert.rootID)
	h.lock.Unlock()

	// A restart keeps the valid certificate.
	count := rpc.signCount()
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	must.Eq(t, count, rpc.signCount())

	// Stopped: no more renewals.
	must.NoError(t, h.Stop(context.Background(), nil, nil))
	h.lock.Lock()
	must.Nil(t, h.cancel)
	h.lock.Unlock()
}

// TestMTLSHook_PreparedRootInBundle checks that a prepared CA, which signs
// nothing yet, enters the bundle.pem of a task without a change of the
// task's certificate: no new certificate is signed and cert.pem stays.
func TestMTLSHook_PreparedRootInBundle(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, req := newTestMTLSHook(t, rpc)
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer h.Stop(context.Background(), nil, nil)

	dir := filepath.Join(req.TaskDir.SecretsDir, "mtls")
	certBefore, err := os.ReadFile(filepath.Join(dir, "cert.pem"))
	must.NoError(t, err)
	must.Eq(t, 1, rpc.signCount())

	rpc.prepare("root-2")
	rpc.mu.Lock()
	preparedPEM := rpc.cas["root-2"].pem
	rpc.mu.Unlock()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			data, err := os.ReadFile(filepath.Join(dir, "bundle.pem"))
			return err == nil && strings.Contains(string(data), strings.TrimSpace(preparedPEM)) &&
				strings.Count(string(data), "BEGIN CERTIFICATE") == 2
		}),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))

	// Give a wrong re-issue the time to happen, then check there was none.
	time.Sleep(300 * time.Millisecond)
	must.Eq(t, 1, rpc.signCount())
	certAfter, err := os.ReadFile(filepath.Join(dir, "cert.pem"))
	must.NoError(t, err)
	must.Eq(t, string(certBefore), string(certAfter))
	h.lock.Lock()
	must.Eq(t, "root-1", h.cert.rootID)
	h.lock.Unlock()
}

func TestMTLSHook_PermanentError(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	rpc.signErr = structs.NewErrRPCCodedf(http.StatusBadRequest, "task group %q has no service with an mtls block", "web")
	h, req := newTestMTLSHook(t, rpc)
	err := h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{})
	must.ErrorContains(t, err, "no service with an mtls block")
	must.False(t, structs.IsRecoverable(err))

	// Temporary errors are retried until the context ends.
	rpc.signErr = errors.New("no servers")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err = h.Prestart(ctx, req, &interfaces.TaskPrestartResponse{})
	must.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestMTLSHook_Update_NewDNSNamesReissue checks that an in-place update that
// adds an app mode service to the group, and so a DNS name to its
// certificate, gets a new certificate at once and applies the change mode.
func TestMTLSHook_Update_NewDNSNamesReissue(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, lc := startMTLSHook(t, rpc, &structs.ServiceMTLS{Mode: structs.MTLSModeApp, ChangeMode: structs.MTLSChangeModeRestart})
	must.Eq(t, 1, rpc.signCount())
	certPath := filepath.Join(h.dir, mtlsCertFile)
	before, err := os.ReadFile(certPath)
	must.NoError(t, err)

	alloc := h.alloc.Copy()
	tg := alloc.Job.TaskGroups[0]
	tg.Services = append(tg.Services, &structs.Service{
		Name: "region-link", Provider: structs.ServiceProviderNomad,
		MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeApp},
	})
	rpc.setAlloc(alloc)
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil))

	waitFor(t, 10*time.Second, func() bool {
		restarts, _ := lc.actions()
		return rpc.signCount() == 2 && len(restarts) == 1
	})
	restarts, _ := lc.actions()
	must.Eq(t, []string{"mTLS certificate renewed"}, restarts)
	after, err := os.ReadFile(certPath)
	must.NoError(t, err)
	must.NotEq(t, string(before), string(after))
	block, _ := pem.Decode(after)
	must.NotNil(t, block)
	leaf, err := x509.ParseCertificate(block.Bytes)
	must.NoError(t, err)
	must.SliceContains(t, leaf.DNSNames, "region-link.service.default.global.norca")

	// One new certificate, and the same update again requests none.
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc.Copy()}, nil))
	time.Sleep(500 * time.Millisecond)
	must.Eq(t, 2, rpc.signCount())
	restarts, _ = lc.actions()
	must.Len(t, 1, restarts)
}

// TestMTLSHook_Update_BeforeRestoredPrestart checks that an update with new
// DNS names that reaches the hook of a restored task before its prestart
// replaces the certificate of the restored allocation in the prestart.
func TestMTLSHook_Update_BeforeRestoredPrestart(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, req := newTestMTLSHook(t, rpc)
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	h.Shutdown()
	must.Eq(t, 1, rpc.signCount())

	// A new hook, as after a client restart, with the same files.
	newHook := func() *mtlsHook {
		return newMTLSHook(&mtlsHookConfig{
			alloc: h.alloc, task: h.alloc.Job.TaskGroups[0].Tasks[0], rpc: rpc, region: "global",
			nodeKey: "node-secret", events: &mockEmitter{}, logger: h.logger,
		})
	}
	restored := newHook()
	must.NoError(t, restored.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	restored.Shutdown()
	must.Eq(t, 1, rpc.signCount())

	alloc := h.alloc.Copy()
	alloc.Job.TaskGroups[0].Services[0].Name = "web-v2"
	rpc.setAlloc(alloc)
	again := newHook()
	must.NoError(t, again.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil))
	must.NoError(t, again.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer again.Stop(context.Background(), nil, nil)
	must.Eq(t, 2, rpc.signCount())
	again.lock.Lock()
	must.SliceContains(t, again.cert.dnsNames, "web-v2.service.default.global.norca")
	again.lock.Unlock()
}

// TestMTLSHook_RestoredCertificateOldNames checks that a restored task whose
// allocation was updated before the client restarted, with a new DNS name the
// certificate on disk lacks (the client saves the updated allocation before
// its update hooks run, and the re-issue had not finished), gets a new
// certificate in its prestart: the names of a restored certificate are those
// it holds, not those of the restored allocation.
func TestMTLSHook_RestoredCertificateOldNames(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, req := newTestMTLSHook(t, rpc)
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	h.Shutdown()
	must.Eq(t, 1, rpc.signCount())

	// The client restarts with the updated allocation; no Update follows.
	alloc := h.alloc.Copy()
	alloc.Job.TaskGroups[0].Services[0].Name = "web-v2"
	rpc.setAlloc(alloc)
	restored := newMTLSHook(&mtlsHookConfig{
		alloc: alloc, task: alloc.Job.TaskGroups[0].Tasks[0], rpc: rpc, region: "global",
		nodeKey: "node-secret", events: &mockEmitter{}, logger: h.logger,
	})
	must.NoError(t, restored.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer restored.Stop(context.Background(), nil, nil)
	must.Eq(t, 2, rpc.signCount())

	pair, err := tls.LoadX509KeyPair(filepath.Join(restored.dir, mtlsCertFile), filepath.Join(restored.dir, mtlsKeyFile))
	must.NoError(t, err)
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	must.NoError(t, err)
	must.SliceContains(t, leaf.DNSNames, "web-v2.service.default.global.norca")

	// The same restart without a change keeps the certificate.
	restored.Shutdown()
	again := newMTLSHook(&mtlsHookConfig{
		alloc: alloc, task: alloc.Job.TaskGroups[0].Tasks[0], rpc: rpc, region: "global",
		nodeKey: "node-secret", events: &mockEmitter{}, logger: h.logger,
	})
	must.NoError(t, again.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer again.Stop(context.Background(), nil, nil)
	must.Eq(t, 2, rpc.signCount())
}

// TestMTLSHook_Update_DoesNotWaitForRequests checks that Update returns
// while a prestart or a renewal holds the lock of the hook during its
// requests (a prestart waits there until the CA of the region exists): the
// update hooks of a task run one after the other, and the later ones must not
// wait for the servers. The renewal loop picks up the new names.
func TestMTLSHook_Update_DoesNotWaitForRequests(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, _ := startMTLSHook(t, rpc, nil)
	alloc := h.alloc.Copy()
	alloc.Job.TaskGroups[0].Services[0].Name = "web-v2"
	rpc.setAlloc(alloc)

	h.lock.Lock()
	done := make(chan error, 1)
	go func() {
		done <- h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil)
	}()
	select {
	case err := <-done:
		h.lock.Unlock()
		must.NoError(t, err)
	case <-time.After(5 * time.Second):
		h.lock.Unlock()
		t.Fatal("Update waited for the lock of the hook")
	}

	waitFor(t, 10*time.Second, func() bool { return rpc.signCount() == 2 })
}

// TestMTLSHook_Update_SameNamesNoReissue checks that an in-place update that
// keeps the DNS names of the group requests no certificate: other fields of
// the job, a service without an mtls block and an mtls service whose name is
// interpolated at runtime (left out of certificates) change no name.
func TestMTLSHook_Update_SameNamesNoReissue(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, lc := startMTLSHook(t, rpc, &structs.ServiceMTLS{Mode: structs.MTLSModeApp, ChangeMode: structs.MTLSChangeModeRestart})
	must.Eq(t, 1, rpc.signCount())

	alloc := h.alloc.Copy()
	alloc.Job.Meta = map[string]string{"version": "2"}
	tg := alloc.Job.TaskGroups[0]
	tg.Meta = map[string]string{"release": "b"}
	tg.Services[0].Tags = []string{"v2"}
	tg.Services[0].MTLS = &structs.ServiceMTLS{
		Mode: structs.MTLSModeApp, ChangeMode: structs.MTLSChangeModeRestart,
		Upstreams: []*structs.ServiceMTLSUpstream{{Name: "db", Service: "db", LocalPort: 21001}},
	}
	tg.Services = append(tg.Services,
		&structs.Service{Name: "metrics", Provider: structs.ServiceProviderNomad},
		&structs.Service{Name: "${NORCA_JOB_NAME}-api", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeApp}},
	)
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil))

	time.Sleep(500 * time.Millisecond)
	must.Eq(t, 1, rpc.signCount())
	restarts, signals := lc.actions()
	must.SliceEmpty(t, restarts)
	must.SliceEmpty(t, signals)
}

func TestMTLSRenewTime(t *testing.T) {
	ci.Parallel(t)

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	for _, seed := range []string{"a", "b", "some-alloc-web"} {
		at := mtlsRenewTime(start, end, seed)
		must.False(t, at.After(start.Add(16*time.Hour)))
		must.True(t, at.After(start.Add(16*time.Hour-72*time.Minute)))
		must.Eq(t, at, mtlsRenewTime(start, end, seed))
	}
}

// TestMTLSHook_AppTaskInSidecarGroup checks a task that is not an injected
// proxy, in a group with an app mode and a sidecar mode service (the inbound
// group of the region-link registry module): it gets the workload
// certificate, its key, the trust bundle and the NORCA_MTLS_* variables, and
// no Envoy configuration of the client. The DNS names of the certificate are
// chosen by the servers (TestMTLS_SignAppTaskInSidecarGroup).
func TestMTLSHook_AppTaskInSidecarGroup(t *testing.T) {
	ci.Parallel(t)

	alloc := mock.BatchAlloc()
	tg := alloc.Job.TaskGroups[0]
	tg.Networks = structs.Networks{{Mode: "bridge", ReservedPorts: []structs.Port{{Label: "link", Value: 8443}}}}
	tg.Services = []*structs.Service{
		{
			Name: "region-link", PortLabel: "link", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeApp},
		},
		{
			Name: "region-link-in", PortLabel: "21000", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeSidecar, Upstreams: []*structs.ServiceMTLSUpstream{
				{Name: "export-db", Service: "db", LocalPort: 21001},
			}},
		},
	}
	task := tg.Tasks[0]
	task.Kind = structs.NewTaskKind("region-link", "inbound")
	task.Services = nil
	task.Config = map[string]any{"run_for": "30s"}
	proxy := &structs.Task{
		Name: "mtls-proxy-region-link-in", Driver: "mock_driver",
		Kind:      structs.NewTaskKind(structs.MTLSProxyPrefix, "region-link-in"),
		Lifecycle: &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart, Sidecar: true},
	}
	tg.Tasks = append(tg.Tasks, proxy)
	alloc.SignedIdentities = map[string]string{task.Name: "jwt", proxy.Name: "jwt"}

	rpc := newFakeMTLSServer(t, time.Hour)
	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	defer cleanup()
	conf.RPCClient = rpc
	conf.ClientConfig.Node.SecretID = "node-secret"

	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	defer tr.Kill(context.Background(), structs.NewTaskEvent("cleanup"))

	var certHooks, envoyHooks int
	for _, h := range tr.runnerHooks {
		switch h.(type) {
		case *mtlsHook:
			certHooks++
		case *mtlsEnvoyHook:
			envoyHooks++
		}
	}
	must.Eq(t, 1, certHooks)
	must.Eq(t, 0, envoyHooks)

	go tr.Run()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return tr.TaskState().State == structs.TaskStateRunning }),
		wait.Timeout(15*time.Second), wait.Gap(100*time.Millisecond)))

	dir := filepath.Join(conf.TaskDir.SecretsDir, mtlsDir)
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, mtlsCertFile), filepath.Join(dir, mtlsKeyFile))
	must.NoError(t, err)
	bundle, err := os.ReadFile(filepath.Join(dir, mtlsCAFile))
	must.NoError(t, err)
	pool := x509.NewCertPool()
	must.True(t, pool.AppendCertsFromPEM(bundle))
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	must.NoError(t, err)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	must.NoError(t, err)

	env := tr.envBuilder.Build().Map()
	inTask := filepath.Join(env[taskenv.SecretsDir], mtlsDir)
	must.Eq(t, filepath.Join(inTask, mtlsCertFile), env[envMTLSCertFile])
	must.Eq(t, filepath.Join(inTask, mtlsKeyFile), env[envMTLSKeyFile])
	must.Eq(t, filepath.Join(inTask, mtlsCAFile), env[envMTLSCAFile])
	must.Eq(t, "spiffe://global.norca/ns/default/job/example/group/web", env[envMTLSSPIFFEID])
}

// rbacFilePath returns the path of the Envoy RBAC file of a task.
func rbacFilePath(req *interfaces.TaskPrestartRequest) string {
	return filepath.Join(req.TaskDir.SecretsDir, mtlsDir, mtlsproxy.RBACFileName)
}

// waitForRBACFile waits until the RBAC file of a task contains substr.
func waitForRBACFile(t *testing.T, req *interfaces.TaskPrestartRequest, substr string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			b, err := os.ReadFile(rbacFilePath(req))
			return err == nil && strings.Contains(string(b), substr)
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(20*time.Millisecond),
	), must.Sprintf("the RBAC file does not contain %q", substr))
}

// withEnvoyRBACService returns a copy of an allocation whose group has one
// more app mode service with envoy_rbac.
func withEnvoyRBACService(alloc *structs.Allocation, name string) *structs.Allocation {
	alloc = alloc.Copy()
	tg := alloc.Job.TaskGroups[0]
	tg.Services = append(tg.Services, &structs.Service{
		Name: name, Provider: structs.ServiceProviderNomad,
		MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeApp, EnvoyRBAC: true},
	})
	return alloc
}

// TestMTLSHook_EnvoyRBAC_WritesBeforeStart checks that a task whose group has
// an envoy_rbac service finds the RBAC file of the intentions when its
// prestart returns, and that intention changes and in-place updates of the
// services rewrite it.
func TestMTLSHook_EnvoyRBAC_WritesBeforeStart(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	rpc.setIntentions(
		&structs.ServiceIntention{Namespace: "default", SourceNamespace: "default", Source: "batch", Destination: "web", Action: "allow"},
		&structs.ServiceIntention{Namespace: "other", SourceNamespace: "other", Source: "spy", Destination: "web", Action: "allow"},
	)
	h, req := newTestMTLSHookWith(t, rpc, &structs.ServiceMTLS{Mode: structs.MTLSModeApp, EnvoyRBAC: true}, nil)
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer h.Stop(context.Background(), nil, nil)

	b, err := os.ReadFile(rbacFilePath(req))
	must.NoError(t, err)
	rbac := string(b)
	must.StrContains(t, rbac, `"name": "norca-intentions"`)
	must.StrContains(t, rbac, mtlsproxy.ServiceName("web", "default", "global"))
	must.StrContains(t, rbac, "batch.service.default.norca")
	must.StrNotContains(t, rbac, "spy")

	// an intention change is written
	rpc.setIntentions(
		&structs.ServiceIntention{Namespace: "default", SourceNamespace: "default", Source: "batch", Destination: "web", Action: "allow"},
		&structs.ServiceIntention{Namespace: "default", SourceNamespace: "default", Source: "admin", Destination: "*", Action: "allow"},
	)
	waitForRBACFile(t, req, "admin.service.default.norca")

	// an in-place update adding an envoy_rbac service is written
	alloc := withEnvoyRBACService(h.alloc, "us-db")
	rpc.setAlloc(alloc)
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil))
	waitForRBACFile(t, req, mtlsproxy.ServiceName("us-db", "default", "global"))

	// the restart of the task keeps the writer, and the file
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	waitForRBACFile(t, req, mtlsproxy.ServiceName("us-db", "default", "global"))

	// the new name also gets a new certificate (K2) before the test ends
	waitFor(t, 10*time.Second, func() bool { return rpc.signCount() == 2 })
}

// TestMTLSHook_EnvoyRBAC_NotUsed checks that a group without envoy_rbac
// services gets no RBAC file and reads no intentions.
func TestMTLSHook_EnvoyRBAC_NotUsed(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, req := newTestMTLSHook(t, rpc)
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer h.Stop(context.Background(), nil, nil)

	alloc := h.alloc.Copy()
	alloc.Job.Meta = map[string]string{"version": "2"}
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil))

	time.Sleep(300 * time.Millisecond)
	_, err := os.Stat(rbacFilePath(req))
	must.True(t, os.IsNotExist(err))
	must.Eq(t, 0, rpc.intentionReadCount())
}

// TestMTLSHook_EnvoyRBAC_UpdateAddsFirst checks that an in-place update that
// gives the group its first envoy_rbac service writes the RBAC file before
// Update returns (the templates of the task, updated after this hook, may
// refer to it), and the intentions once they are read.
func TestMTLSHook_EnvoyRBAC_UpdateAddsFirst(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	rpc.setIntentions(
		&structs.ServiceIntention{Namespace: "default", SourceNamespace: "default", Source: "batch", Destination: "us-db", Action: "allow"},
	)
	h, req := newTestMTLSHook(t, rpc)
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer h.Stop(context.Background(), nil, nil)

	alloc := withEnvoyRBACService(h.alloc, "us-db")
	rpc.setAlloc(alloc)
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil))
	_, err := os.Stat(rbacFilePath(req))
	must.NoError(t, err)
	waitForRBACFile(t, req, "batch.service.default.norca")
	waitFor(t, 10*time.Second, func() bool { return rpc.signCount() == 2 })
}

// TestMTLSHook_EnvoyRBAC_UpdateDoesNotWait checks that Update returns while
// the prestart waits for the first intentions, and that the services of the
// update are in the file the prestart writes.
func TestMTLSHook_EnvoyRBAC_UpdateDoesNotWait(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	rpc.setIntentions(
		&structs.ServiceIntention{Namespace: "default", SourceNamespace: "default", Source: "batch", Destination: "*", Action: "allow"},
	)
	gate := make(chan struct{})
	rpc.mu.Lock()
	rpc.intentionsGate = gate
	rpc.mu.Unlock()

	h, req := newTestMTLSHookWith(t, rpc, &structs.ServiceMTLS{Mode: structs.MTLSModeApp, EnvoyRBAC: true}, nil)
	prestart := make(chan error, 1)
	go func() {
		prestart <- h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{})
	}()
	defer h.Stop(context.Background(), nil, nil)
	waitFor(t, 10*time.Second, func() bool { return rpc.intentionReadCount() > 0 })

	alloc := withEnvoyRBACService(h.alloc, "us-db")
	rpc.setAlloc(alloc)
	done := make(chan error, 1)
	go func() {
		done <- h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil)
	}()
	select {
	case err := <-done:
		must.NoError(t, err)
	case <-time.After(5 * time.Second):
		close(gate)
		t.Fatal("Update waited for the intentions of the prestart")
	}

	close(gate)
	must.NoError(t, <-prestart)
	waitForRBACFile(t, req, mtlsproxy.ServiceName("us-db", "default", "global"))
	waitForRBACFile(t, req, "batch.service.default.norca")
	waitFor(t, 10*time.Second, func() bool { return rpc.signCount() == 2 })
}

// syncEmitter records task events; the renewal loop emits from its own
// goroutine.
type syncEmitter struct {
	mu     sync.Mutex
	events []*structs.TaskEvent
}

func (e *syncEmitter) EmitEvent(ev *structs.TaskEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, ev)
}

// has returns whether an event's message or display message contains substr.
func (e *syncEmitter) has(substr string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.events {
		if strings.Contains(ev.Message, substr) || strings.Contains(ev.DisplayMessage, substr) {
			return true
		}
	}
	return false
}

// linkMTLS is the mtls block of an app mode service with link.
func linkMTLS() *structs.ServiceMTLS {
	return &structs.ServiceMTLS{Mode: structs.MTLSModeApp, Link: true}
}

// linkFileNames are the files of the link certificate.
var linkFileNames = []string{mtlsLinkCertFile, mtlsLinkKeyFile, mtlsLinkCAFile}

// checkLinkFiles checks the link files of the mtls directory dir: the key
// matches the certificate, the chain is the leaf and the intermediate of the
// link CA, and the leaf verifies against the link bundle with the SPIFFE ID
// of the group under global.link and no DNS name. It returns the leaf.
func checkLinkFiles(t *testing.T, dir string, link *fakeLinkCA) *x509.Certificate {
	t.Helper()
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, mtlsLinkCertFile), filepath.Join(dir, mtlsLinkKeyFile))
	must.NoError(t, err)
	must.Len(t, 2, pair.Certificate)
	must.Eq(t, link.intermediate.Raw, pair.Certificate[1])
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	must.NoError(t, err)
	must.Len(t, 1, leaf.URIs)
	must.Eq(t, "spiffe://global.link/ns/default/job/example/group/web", leaf.URIs[0].String())
	must.SliceEmpty(t, leaf.DNSNames)

	bundle, err := os.ReadFile(filepath.Join(dir, mtlsLinkCAFile))
	must.NoError(t, err)
	must.Eq(t, string(link.rootPEM), string(bundle))
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	must.True(t, roots.AppendCertsFromPEM(bundle))
	intermediates.AddCert(link.intermediate)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	must.NoError(t, err)
	return leaf
}

// noLinkFiles checks that the mtls directory dir has no link file, and no
// link or version directory of the link certificate's set.
func noLinkFiles(t *testing.T, dir string) {
	t.Helper()
	for _, name := range linkFileNames {
		_, err := os.Lstat(filepath.Join(dir, name))
		must.True(t, os.IsNotExist(err), must.Sprintf("%s: %v", name, err))
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	must.NoError(t, err)
	for _, e := range entries {
		must.False(t, strings.HasPrefix(e.Name(), ".."+mtlsLinkSet), must.Sprintf("%s is left", e.Name()))
	}
}

// checkPairLinks checks, where file sets use symlinks, that the files of
// the set in the mtls directory dir are relative links into the set's
// version directory, which holds them as files.
func checkPairLinks(t *testing.T, dir, set string, names ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		for _, name := range names {
			info, err := os.Lstat(filepath.Join(dir, name))
			must.NoError(t, err)
			must.True(t, info.Mode().IsRegular(), must.Sprint(name))
		}
		return
	}
	version, err := os.Readlink(filepath.Join(dir, ".."+set))
	must.NoError(t, err)
	must.StrHasPrefix(t, ".."+set+"-", version)
	for _, name := range names {
		target, err := os.Readlink(filepath.Join(dir, name))
		must.NoError(t, err)
		must.Eq(t, filepath.Join(".."+set, name), target)
		info, err := os.Lstat(filepath.Join(dir, version, name))
		must.NoError(t, err)
		must.True(t, info.Mode().IsRegular(), must.Sprint(name))
	}
}

// TestMTLSHook_PairLayout checks that the workload certificate and the link
// certificate are written with their keys as sets of files, each replaced by
// one move, while the bundles stay single files and the paths of the task
// are the same.
func TestMTLSHook_PairLayout(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, 3*time.Second)
	link := rpc.installLink()
	h, req := newTestMTLSHookWith(t, rpc, linkMTLS(), nil)
	resp := &interfaces.TaskPrestartResponse{}
	must.NoError(t, h.Prestart(context.Background(), req, resp))
	defer h.Stop(context.Background(), nil, nil)

	dir := filepath.Join(req.TaskDir.SecretsDir, "mtls")
	must.Eq(t, filepath.Join("/secrets", "mtls", mtlsCertFile), resp.Env[envMTLSCertFile])
	must.Eq(t, filepath.Join("/secrets", "mtls", mtlsKeyFile), resp.Env[envMTLSKeyFile])
	checkPairLinks(t, dir, mtlsCertSet, mtlsCertFile, mtlsKeyFile)
	checkPairLinks(t, dir, mtlsLinkSet, mtlsLinkCertFile, mtlsLinkKeyFile)
	for _, name := range []string{mtlsCAFile, mtlsLinkCAFile} {
		info, err := os.Lstat(filepath.Join(dir, name))
		must.NoError(t, err)
		must.True(t, info.Mode().IsRegular(), must.Sprint(name))
	}
	first := checkLinkFiles(t, dir, link)

	// After renewals, the files are still the links, to new versions.
	waitFor(t, 10*time.Second, func() bool { return rpc.linkSignCount() >= 2 && rpc.signCount() >= 2 })
	waitFor(t, 5*time.Second, func() bool {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, mtlsLinkCertFile), filepath.Join(dir, mtlsLinkKeyFile))
		return err == nil && string(pair.Certificate[0]) != string(first.Raw)
	})
	h.lock.Lock()
	checkPairLinks(t, dir, mtlsCertSet, mtlsCertFile, mtlsKeyFile)
	checkPairLinks(t, dir, mtlsLinkSet, mtlsLinkCertFile, mtlsLinkKeyFile)
	checkLinkFiles(t, dir, link)
	_, err := tls.LoadX509KeyPair(filepath.Join(dir, mtlsCertFile), filepath.Join(dir, mtlsKeyFile))
	must.NoError(t, err)
	h.lock.Unlock()
}

// TestMTLSHook_PairUpgrade checks that the certificates a client wrote as
// regular files, before the sets, are used by a restored task and replaced
// by the sets at their renewal.
func TestMTLSHook_PairUpgrade(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, 3*time.Second)
	link := rpc.installLink()
	h, req := newTestMTLSHookWith(t, rpc, linkMTLS(), nil)
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	h.Shutdown()
	dir := filepath.Join(req.TaskDir.SecretsDir, "mtls")

	// the layout of an older client: the files themselves
	for _, name := range []string{mtlsCertFile, mtlsKeyFile, mtlsLinkCertFile, mtlsLinkKeyFile} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		must.NoError(t, err)
		must.NoError(t, os.Remove(filepath.Join(dir, name)))
		must.NoError(t, os.WriteFile(filepath.Join(dir, name), b, 0o600))
	}
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "..") {
			must.NoError(t, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}

	restored := newMTLSHook(&mtlsHookConfig{
		alloc: h.alloc, task: h.alloc.Job.TaskGroups[0].Tasks[0], rpc: rpc, region: "global",
		nodeKey: "node-secret", events: &mockEmitter{}, logger: h.logger,
		lifecycle: &testMTLSLifecycle{running: true},
	})
	must.NoError(t, restored.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer restored.Stop(context.Background(), nil, nil)
	// the valid certificates are kept
	must.Eq(t, 1, rpc.signCount())
	must.Eq(t, 1, rpc.linkSignCount())

	waitFor(t, 10*time.Second, func() bool { return rpc.linkSignCount() >= 2 && rpc.signCount() >= 2 })
	restored.lock.Lock()
	defer restored.lock.Unlock()
	checkPairLinks(t, dir, mtlsCertSet, mtlsCertFile, mtlsKeyFile)
	checkPairLinks(t, dir, mtlsLinkSet, mtlsLinkCertFile, mtlsLinkKeyFile)
	checkLinkFiles(t, dir, link)
	_, err = tls.LoadX509KeyPair(filepath.Join(dir, mtlsCertFile), filepath.Join(dir, mtlsKeyFile))
	must.NoError(t, err)
}

// TestMTLSHook_LinkFiles checks that a task whose group has an mtls service
// with link gets the link certificate, its key and the link bundle when its
// prestart returns, renews them after two thirds of their lifetime, and keeps
// a valid one when it restarts; a task without such a service gets none.
func TestMTLSHook_LinkFiles(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, 3*time.Second)
	link := rpc.installLink()
	h, req := newTestMTLSHookWith(t, rpc, linkMTLS(), nil)
	resp := &interfaces.TaskPrestartResponse{}
	must.NoError(t, h.Prestart(context.Background(), req, resp))
	defer h.Stop(context.Background(), nil, nil)

	dir := filepath.Join(req.TaskDir.SecretsDir, "mtls")
	first := checkLinkFiles(t, dir, link)
	must.Eq(t, 1, rpc.linkSignCount())
	// The workload certificate is there too, and its variables are the
	// same as without link.
	must.Eq(t, 1, rpc.signCount())
	must.Eq(t, "spiffe://global.norca/ns/default/job/example/group/web", resp.Env[envMTLSSPIFFEID])
	h.lock.Lock()
	must.Eq(t, "spiffe://global.link/ns/default/job/example/group/web", h.link.spiffeID)
	h.lock.Unlock()

	// Renewed after two thirds of the lifetime, with a new key.
	keyBefore, err := os.ReadFile(filepath.Join(dir, mtlsLinkKeyFile))
	must.NoError(t, err)
	waitFor(t, 10*time.Second, func() bool { return rpc.linkSignCount() >= 2 })
	waitFor(t, 5*time.Second, func() bool {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, mtlsLinkCertFile), filepath.Join(dir, mtlsLinkKeyFile))
		return err == nil && string(pair.Certificate[0]) != string(first.Raw)
	})
	renewed := checkLinkFiles(t, dir, link)
	must.True(t, renewed.NotAfter.After(first.NotAfter))
	keyAfter, err := os.ReadFile(filepath.Join(dir, mtlsLinkKeyFile))
	must.NoError(t, err)
	must.NotEq(t, string(keyBefore), string(keyAfter))

	// A restart keeps the valid certificates.
	rpc.mu.Lock()
	rpc.lifetime = time.Hour
	rpc.mu.Unlock()
	waitFor(t, 10*time.Second, func() bool {
		h.lock.Lock()
		defer h.lock.Unlock()
		return h.link.notAfter.Sub(h.link.notBefore) > time.Minute && h.cert.notAfter.Sub(h.cert.notBefore) > time.Minute
	})
	count, linkCount := rpc.signCount(), rpc.linkSignCount()
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	must.Eq(t, count, rpc.signCount())
	must.Eq(t, linkCount, rpc.linkSignCount())

	// A task without a link service gets no link file, even with a link CA.
	plainRPC := newFakeMTLSServer(t, time.Hour)
	plainRPC.installLink()
	plain, plainReq := newTestMTLSHook(t, plainRPC)
	must.NoError(t, plain.Prestart(context.Background(), plainReq, &interfaces.TaskPrestartResponse{}))
	defer plain.Stop(context.Background(), nil, nil)
	noLinkFiles(t, filepath.Join(plainReq.TaskDir.SecretsDir, "mtls"))
	must.Eq(t, 0, plainRPC.linkSignCount())
	must.Eq(t, 1, plainRPC.signCount())
}

// TestMTLSHook_LinkNotInstalled checks that the prestart of a task with a
// link service waits, like for the workload certificate, while the link CA of
// the region is not installed, with a task event that says so, and returns
// once it is installed; the task never starts without its link files.
func TestMTLSHook_LinkNotInstalled(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, req := newTestMTLSHookWith(t, rpc, linkMTLS(), nil)
	events := &syncEmitter{}
	h.events = events
	prestart := make(chan error, 1)
	go func() {
		prestart <- h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{})
	}()
	defer h.Stop(context.Background(), nil, nil)

	waitFor(t, 10*time.Second, func() bool {
		return events.has("Waiting for an mTLS link certificate: the link CA of the region is not installed")
	})
	select {
	case err := <-prestart:
		t.Fatalf("the prestart returned without the link certificate: %v", err)
	default:
	}
	dir := filepath.Join(req.TaskDir.SecretsDir, "mtls")
	noLinkFiles(t, dir)

	link := rpc.installLink()
	select {
	case err := <-prestart:
		must.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the prestart did not return after the link CA was installed")
	}
	checkLinkFiles(t, dir, link)

	// The prestart of a task whose context ends gives up.
	other, otherReq := newTestMTLSHookWith(t, newFakeMTLSServer(t, time.Hour), linkMTLS(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	must.ErrorIs(t, other.Prestart(ctx, otherReq, &interfaces.TaskPrestartResponse{}), context.DeadlineExceeded)
	other.Stop(context.Background(), nil, nil)
}

// TestMTLSHook_LinkRenewalFailure checks that a failing renewal of the link
// certificate (the link CA was removed) neither stops the renewals of the
// workload certificate nor goes unnoticed: it emits a task event, and the
// renewal is tried again until it succeeds.
func TestMTLSHook_LinkRenewalFailure(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, 3*time.Second)
	rpc.installLink()
	h, req := newTestMTLSHookWith(t, rpc, linkMTLS(), nil)
	events := &syncEmitter{}
	h.events = events
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer h.Stop(context.Background(), nil, nil)

	rpc.mu.Lock()
	rpc.link = nil
	rpc.mu.Unlock()
	start := rpc.signCount()
	waitFor(t, 15*time.Second, func() bool {
		return events.has("Failed to get the mTLS link certificate: the link CA of the region is not installed")
	})
	waitFor(t, 15*time.Second, func() bool { return rpc.signCount() >= start+2 })

	link := rpc.installLink()
	linked := rpc.linkSignCount()
	waitFor(t, 40*time.Second, func() bool { return rpc.linkSignCount() > linked })
	waitFor(t, 5*time.Second, func() bool {
		b, err := os.ReadFile(filepath.Join(req.TaskDir.SecretsDir, "mtls", mtlsLinkCAFile))
		return err == nil && string(b) == string(link.rootPEM)
	})
}

// TestMTLSHook_Update_Link checks an in-place update that adds the first link
// service to the group of a running task: Update returns without waiting for
// the servers, and the renewal loop writes the link files and applies the
// change mode. An update that removes the last link service leaves the files
// until the task restarts.
func TestMTLSHook_Update_Link(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	link := rpc.installLink()
	h, lc := startMTLSHook(t, rpc, &structs.ServiceMTLS{Mode: structs.MTLSModeApp, ChangeMode: structs.MTLSChangeModeRestart})
	noLinkFiles(t, h.dir)

	alloc := h.alloc.Copy()
	tg := alloc.Job.TaskGroups[0]
	tg.Services = append(tg.Services, &structs.Service{Name: "link", Provider: structs.ServiceProviderNomad, MTLS: linkMTLS()})
	rpc.setAlloc(alloc)

	h.lock.Lock()
	done := make(chan error, 1)
	go func() {
		done <- h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil)
	}()
	select {
	case err := <-done:
		h.lock.Unlock()
		must.NoError(t, err)
	case <-time.After(5 * time.Second):
		h.lock.Unlock()
		t.Fatal("Update waited for the lock of the hook")
	}

	waitFor(t, 10*time.Second, func() bool {
		restarts, _ := lc.actions()
		return rpc.linkSignCount() == 1 && len(restarts) >= 1
	})
	checkLinkFiles(t, h.dir, link)
	// The new service also changed the DNS names of the workload
	// certificate.
	must.Eq(t, 2, rpc.signCount())

	// The same update again requests nothing.
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc.Copy()}, nil))
	time.Sleep(300 * time.Millisecond)
	must.Eq(t, 1, rpc.linkSignCount())
	must.Eq(t, 2, rpc.signCount())

	// Removing the link service leaves the files to the running task, and
	// its next start removes them.
	without := alloc.Copy()
	without.Job.TaskGroups[0].Services = without.Job.TaskGroups[0].Services[:1]
	rpc.setAlloc(without)
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: without}, nil))
	time.Sleep(300 * time.Millisecond)
	checkLinkFiles(t, h.dir, link)
	lc.setRunning(false)
	must.NoError(t, h.Prestart(context.Background(), &interfaces.TaskPrestartRequest{
		TaskDir: &allocdir.TaskDir{SecretsDir: filepath.Dir(h.dir)},
		TaskEnv: &taskenv.TaskEnv{EnvMap: map[string]string{taskenv.SecretsDir: "/secrets"}},
	}, &interfaces.TaskPrestartResponse{}))
	noLinkFiles(t, h.dir)
	h.lock.Lock()
	must.Nil(t, h.link)
	h.lock.Unlock()
	must.Eq(t, 1, rpc.linkSignCount())
}

// TestMTLSHook_Update_LinkOnly checks an in-place update that sets link on an
// existing app mode service: the DNS names of the workload certificate stay
// the same, so the restart comes from the new link certificate alone.
func TestMTLSHook_Update_LinkOnly(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	link := rpc.installLink()
	h, lc := startMTLSHook(t, rpc, &structs.ServiceMTLS{Mode: structs.MTLSModeApp, ChangeMode: structs.MTLSChangeModeRestart})
	noLinkFiles(t, h.dir)
	names := h.groupNames()

	alloc := h.alloc.Copy()
	alloc.Job.TaskGroups[0].Services[0].MTLS.Link = true
	must.Eq(t, names, mtlsAllocDNSNames(alloc, "global"))
	rpc.setAlloc(alloc)
	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: alloc}, nil))

	waitFor(t, 10*time.Second, func() bool {
		restarts, _ := lc.actions()
		return rpc.linkSignCount() == 1 && len(restarts) >= 1
	})
	checkLinkFiles(t, h.dir, link)
	// One restart, for the link certificate and its first link bundle; no
	// new workload certificate.
	restarts, signals := lc.actions()
	must.Eq(t, []string{"mTLS certificate renewed and trust bundle rotated"}, restarts)
	must.SliceEmpty(t, signals)
	must.Eq(t, 1, rpc.signCount())
}

// TestMTLSHook_LinkBundleChange checks that a link certificate renewed under
// a new link root writes the new link bundle and applies the change mode of
// a rotated trust bundle; the workload roots don't change.
func TestMTLSHook_LinkBundleChange(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, 3*time.Second)
	rpc.installLink()
	h, lc := startMTLSHook(t, rpc, &structs.ServiceMTLS{
		Mode: structs.MTLSModeApp, Link: true, ChangeMode: structs.MTLSChangeModeRestart})

	link := rpc.installLink()
	waitFor(t, 15*time.Second, func() bool {
		restarts, _ := lc.actions()
		return slices.ContainsFunc(restarts, func(msg string) bool {
			return strings.Contains(msg, "trust bundle rotated")
		})
	})
	waitFor(t, 5*time.Second, func() bool {
		b, err := os.ReadFile(filepath.Join(h.dir, mtlsLinkCAFile))
		return err == nil && string(b) == string(link.rootPEM)
	})
}

// TestMTLSHook_LinkBundleWatched checks that the link bundle reaches a
// running task when it changes, without a new link certificate: the watch
// of the trust bundle writes link-bundle.pem and applies the change mode for
// a new root once, a bundle that only loses a root changes no mode, and an
// empty link bundle leaves the file as it is. A task without a link
// certificate gets no link bundle.
func TestMTLSHook_LinkBundleWatched(t *testing.T) {
	ci.Parallel(t)

	// Certificates that last an hour: no renewal during the test.
	rpc := newFakeMTLSServer(t, time.Hour)
	link := rpc.installLink()
	h, lc := startMTLSHook(t, rpc, &structs.ServiceMTLS{
		Mode: structs.MTLSModeApp, Link: true, ChangeMode: structs.MTLSChangeModeRestart})
	plain, _ := startMTLSHook(t, rpc, &structs.ServiceMTLS{Mode: structs.MTLSModeApp})
	linkSigned := rpc.linkSignCount()
	readLinkBundle := func() string {
		b, err := os.ReadFile(filepath.Join(h.dir, mtlsLinkCAFile))
		must.NoError(t, err)
		return string(b)
	}
	must.Eq(t, string(link.rootPEM), readLinkBundle())

	// A second root next to the first, as a root rotation prepares it.
	next := newFakeLinkCA(t)
	both := append(append([]byte{}, link.rootPEM...), next.rootPEM...)
	rpc.setLinkBundle(both)
	waitFor(t, 10*time.Second, func() bool { return readLinkBundle() == string(both) })
	waitFor(t, 15*time.Second, func() bool {
		restarts, _ := lc.actions()
		return len(restarts) == 1
	})
	restarts, _ := lc.actions()
	must.StrContains(t, restarts[0], "trust bundle rotated")

	// The first root leaves: the file follows, no change mode.
	rpc.setLinkBundle(next.rootPEM)
	waitFor(t, 10*time.Second, func() bool { return readLinkBundle() == string(next.rootPEM) })

	// No link bundle in the answer: the file stays.
	rpc.setLinkBundle([]byte{})
	h.lock.Lock()
	idx := h.rootIdx
	h.lock.Unlock()
	waitFor(t, 10*time.Second, func() bool {
		h.lock.Lock()
		defer h.lock.Unlock()
		return h.rootIdx > idx
	})
	must.Eq(t, string(next.rootPEM), readLinkBundle())

	// Give a wrongly applied change mode the time of the coalesce delay
	// and the splay.
	time.Sleep(mtlsChangeCoalesce + mtlsChangeSplay)
	restarts, _ = lc.actions()
	must.Len(t, 1, restarts)
	must.Eq(t, linkSigned, rpc.linkSignCount())
	noLinkFiles(t, plain.dir)
}

// TestMTLSHook_LinkRemovedWhileWaiting checks that an in-place update that
// removes the last link service while the prestart waits for the link CA
// lets the task start without a link certificate instead of failing it: the
// servers, whose state has the update, refuse the link request with a 400.
func TestMTLSHook_LinkRemovedWhileWaiting(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	h, req := newTestMTLSHookWith(t, rpc, linkMTLS(), nil)
	events := &syncEmitter{}
	h.events = events
	prestart := make(chan error, 1)
	go func() {
		prestart <- h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{})
	}()
	defer h.Stop(context.Background(), nil, nil)
	waitFor(t, 10*time.Second, func() bool {
		return events.has("Waiting for an mTLS link certificate: the link CA of the region is not installed")
	})

	// The servers get the update first, then the client. The lock keeps
	// the waiting prestart from a request in between, which would see the
	// 400 before the update reached the hook.
	without := h.alloc.Copy()
	without.Job.TaskGroups[0].Services[0].MTLS.Link = false
	h.lock.Lock()
	rpc.setAlloc(without)
	err := h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: without}, nil)
	h.lock.Unlock()
	must.NoError(t, err)

	select {
	case err := <-prestart:
		must.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the prestart did not return after the link service was removed")
	}
	noLinkFiles(t, filepath.Join(req.TaskDir.SecretsDir, "mtls"))
	must.Eq(t, 0, rpc.linkSignCount())
	h.lock.Lock()
	must.Nil(t, h.link)
	h.lock.Unlock()
}

// TestMTLSHook_LinkRemovedServerFirst checks the order of a real update: the
// servers already refuse the link certificate of a group that has no link
// service any more (409) while the hook's allocation still has one. The
// prestart keeps waiting instead of failing the task, and once the update
// reaches the hook the task starts without a link certificate.
func TestMTLSHook_LinkRemovedServerFirst(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	rpc.installLink()
	h, req := newTestMTLSHookWith(t, rpc, linkMTLS(), nil)
	events := &syncEmitter{}
	h.events = events
	without := h.alloc.Copy()
	without.Job.TaskGroups[0].Services[0].MTLS.Link = false
	rpc.setAlloc(without)

	prestart := make(chan error, 1)
	go func() {
		prestart <- h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{})
	}()
	defer h.Stop(context.Background(), nil, nil)
	waitFor(t, 10*time.Second, func() bool {
		return events.has(`Waiting for an mTLS link certificate: task group "web" has no app mode mtls service with link = true`)
	})
	// Retried, not failed.
	time.Sleep(1500 * time.Millisecond)
	select {
	case err := <-prestart:
		t.Fatalf("the prestart returned before the update reached the hook: %v", err)
	default:
	}

	must.NoError(t, h.Update(context.Background(), &interfaces.TaskUpdateRequest{Alloc: without}, nil))
	select {
	case err := <-prestart:
		must.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the prestart did not return after the update")
	}
	noLinkFiles(t, filepath.Join(req.TaskDir.SecretsDir, "mtls"))
	must.Eq(t, 0, rpc.linkSignCount())
	must.Eq(t, 1, rpc.signCount())
}

// TestMTLSHook_RenewalFailureEvent checks that the event of a failed renewal
// of the workload certificate shows the servers' message without the code
// of the RPC error.
func TestMTLSHook_RenewalFailureEvent(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, 3*time.Second)
	h, req := newTestMTLSHook(t, rpc)
	events := &syncEmitter{}
	h.events = events
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer h.Stop(context.Background(), nil, nil)

	rpc.mu.Lock()
	rpc.signErr = structs.NewErrRPCCodedf(http.StatusForbidden, "the allocation is not running on this node")
	rpc.mu.Unlock()
	waitFor(t, 10*time.Second, func() bool {
		return events.has("Failed to renew the mTLS certificate: failed to get an mTLS certificate: the allocation is not running on this node")
	})
	must.False(t, events.has("RPC Error::"))
}

func TestMTLSErrorMessage(t *testing.T) {
	ci.Parallel(t)

	coded := structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the link CA of the region is not installed")
	tests := []struct {
		name     string
		err      error
		expected string
	}{
		{name: "plain", err: errors.New("no servers"), expected: "no servers"},
		{name: "coded", err: coded, expected: "the link CA of the region is not installed"},
		{name: "wrapped", err: fmt.Errorf("failed to get an mTLS certificate: %w", coded),
			expected: "failed to get an mTLS certificate: the link CA of the region is not installed"},
		{name: "recoverable", err: structs.NewRecoverableError(fmt.Errorf("failed to get an mTLS certificate: %w", coded), false),
			expected: "failed to get an mTLS certificate: the link CA of the region is not installed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.expected, mtlsErrorMessage(tt.err))
		})
	}
}

// TestMTLSHook_LinkRestored checks a task restored after a client restart: a
// valid link certificate on disk is kept, its identity read from the
// certificate itself, and a missing or broken one is requested again.
func TestMTLSHook_LinkRestored(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeMTLSServer(t, time.Hour)
	link := rpc.installLink()
	h, req := newTestMTLSHookWith(t, rpc, linkMTLS(), nil)
	must.NoError(t, h.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	h.Shutdown()
	dir := filepath.Join(req.TaskDir.SecretsDir, "mtls")
	leaf := checkLinkFiles(t, dir, link)

	newHook := func() *mtlsHook {
		return newMTLSHook(&mtlsHookConfig{
			alloc: h.alloc, task: h.alloc.Job.TaskGroups[0].Tasks[0], rpc: rpc, region: "global",
			nodeKey: "node-secret", events: &mockEmitter{}, logger: h.logger,
			lifecycle: &testMTLSLifecycle{running: true},
		})
	}
	restored := newHook()
	must.NoError(t, restored.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	restored.Shutdown()
	must.Eq(t, 1, rpc.linkSignCount())
	must.Eq(t, 1, rpc.signCount())
	restored.lock.Lock()
	must.NotNil(t, restored.link)
	must.Eq(t, leaf.URIs[0].String(), restored.link.spiffeID)
	must.True(t, leaf.NotAfter.Equal(restored.link.notAfter))
	restored.lock.Unlock()

	// A link key that doesn't match the certificate is replaced.
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	otherDER, err := x509.MarshalPKCS8PrivateKey(other)
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(filepath.Join(dir, mtlsLinkKeyFile),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: otherDER}), 0o600))
	again := newHook()
	must.NoError(t, again.Prestart(context.Background(), req, &interfaces.TaskPrestartResponse{}))
	defer again.Stop(context.Background(), nil, nil)
	must.Eq(t, 2, rpc.linkSignCount())
	must.Eq(t, 1, rpc.signCount())
	checkLinkFiles(t, dir, link)
}
