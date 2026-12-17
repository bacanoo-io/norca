// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	f.index++
	close(f.changed)
	f.changed = make(chan struct{})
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

	// Renewed after two thirds of the lifetime.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return rpc.signCount() >= 2 }),
		wait.Timeout(10*time.Second), wait.Gap(100*time.Millisecond)))
	renewed, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	must.NoError(t, err)
	must.NotEq(t, string(pair.Certificate[0]), string(renewed.Certificate[0]))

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
