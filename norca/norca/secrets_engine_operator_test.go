// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/secretengine"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// mockOperatorPassword is the password of the credentials of mockOperator.
const mockOperatorPassword = "c4n4ry-0f-th3-m0ck-0p3r4t0r"

// mockOperator is an operator: an HTTPS server with a workload certificate of
// the region that keeps what it was called with.
type mockOperator struct {
	srv   *httptest.Server
	alloc *structs.Allocation
	reg   *structs.ServiceRegistration
	lock  sync.Mutex

	issued  []*secretengine.OperatorIssueRequest
	renewed []*secretengine.OperatorRenewRequest
	revoked map[string]time.Time
	clients []string

	status    atomic.Int32
	expires   time.Time
	refPrefix string
	renewable *bool
	newItems  structs.SecretItems
	delay     time.Duration
	inFlight  atomic.Int32
	most      atomic.Int32
}

// mockOperatorJob is the job of the operator that operatorEngine names.
const mockOperatorJob = "pg-operator"

// startMockOperator starts an operator of the job mockOperatorJob registered
// as the service "pg". Its certificate names the job of the service, or
// certJob if it is set.
func startMockOperator(t *testing.T, et *engineTest, certJob string) *mockOperator {
	t.Helper()
	return startMockOperatorOfJob(t, et, mockOperatorJob, certJob)
}

// startMockOperatorOfJob starts an operator of the job registered as the
// service "pg", with the registration ID "pg-<job>". Its certificate names
// the job, or certJob if it is set.
func startMockOperatorOfJob(t *testing.T, et *engineTest, job, certJob string) *mockOperator {
	t.Helper()
	root := waitForMTLSRoot(t, et.s)
	signer, err := et.s.mtls.signer(root)
	must.NoError(t, err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	must.NoError(t, err)
	csr, err := x509.ParseCertificateRequest(der)
	must.NoError(t, err)
	alloc := mock.Alloc()
	alloc.ClientStatus = structs.AllocClientStatusRunning
	alloc.JobID, alloc.Job.ID = job, job
	if certJob == "" {
		certJob = alloc.JobID
	}
	certPEM, _, err := signWorkloadCert(signer, csr,
		structs.MTLSWorkloadSPIFFEID(root.TrustDomain, alloc.Namespace, certJob, alloc.TaskGroup), nil, time.Hour)
	must.NoError(t, err)
	block, _ := pem.Decode([]byte(certPEM))
	must.NotNil(t, block)

	op := &mockOperator{revoked: map[string]time.Time{}}
	op.status.Store(http.StatusOK)
	op.srv = httptest.NewUnstartedServer(http.HandlerFunc(op.handle))
	pool := x509.NewCertPool()
	rootCert, err := parseMTLSRootCert(root)
	must.NoError(t, err)
	pool.AddCert(rootCert)
	op.srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{block.Bytes}, PrivateKey: key}},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}
	op.srv.StartTLS()
	t.Cleanup(op.srv.Close)

	host, port, err := net.SplitHostPort(op.srv.Listener.Addr().String())
	must.NoError(t, err)
	portNum, err := strconv.Atoi(port)
	must.NoError(t, err)
	op.alloc = alloc
	op.reg = &structs.ServiceRegistration{
		ID: "pg-" + job, ServiceName: "pg", Namespace: alloc.Namespace, NodeID: alloc.NodeID, Datacenter: "dc1",
		JobID: alloc.JobID, AllocID: alloc.ID, Address: host, Port: portNum,
	}
	op.register(t, et.s)
	return op
}

// register puts the service of the operator into the state of a server.
func (op *mockOperator) register(t *testing.T, s *Server) {
	t.Helper()
	store := s.fsm.State()
	// The node of mock.Alloc. A new leader evaluates the jobs of allocations
	// whose node is gone, and that would stop them.
	node := mock.Node()
	node.ID = op.alloc.NodeID
	index, _ := store.LatestIndex()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, index+1, node))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index+2, []*structs.Allocation{op.alloc.Copy()}))
	must.NoError(t, store.UpsertServiceRegistrations(structs.MsgTypeTestSetup, index+3, []*structs.ServiceRegistration{op.reg.Copy()}))
}

// isRevoked reports whether the operator got the revocation of a reference.
func (op *mockOperator) isRevoked(ref string) bool {
	op.lock.Lock()
	defer op.lock.Unlock()
	_, ok := op.revoked[ref]
	return ok
}

func (op *mockOperator) handle(w http.ResponseWriter, r *http.Request) {
	running := op.inFlight.Add(1)
	defer op.inFlight.Add(-1)
	for {
		most := op.most.Load()
		if running <= most || op.most.CompareAndSwap(most, running) {
			break
		}
	}
	time.Sleep(op.delay)

	op.lock.Lock()
	defer op.lock.Unlock()
	if len(r.TLS.PeerCertificates) > 0 && len(r.TLS.PeerCertificates[0].URIs) > 0 {
		op.clients = append(op.clients, r.TLS.PeerCertificates[0].URIs[0].String())
	}
	if status := int(op.status.Load()); status != http.StatusOK {
		w.WriteHeader(status)
		return
	}
	switch r.URL.Path {
	case secretengine.OperatorPathIssue:
		var req secretengine.OperatorIssueRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		op.issued = append(op.issued, &req)
		_ = json.NewEncoder(w).Encode(&secretengine.OperatorIssueResponse{
			Items: structs.SecretItems{"username": "v-" + req.Task, "password": mockOperatorPassword},
			Ref:   op.refPrefix + "ref-" + req.LeaseID, Expires: op.expires, Renewable: op.renewable,
		})
	case secretengine.OperatorPathRenew:
		var req secretengine.OperatorRenewRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		op.renewed = append(op.renewed, &req)
		_ = json.NewEncoder(w).Encode(&secretengine.OperatorRenewResponse{Expires: op.expires, Items: op.newItems})
	case secretengine.OperatorPathRevoke:
		var req secretengine.OperatorRevokeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		for ref, at := range req.Revoked {
			op.revoked[ref] = at
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func operatorEngine() *structs.SecretEngine {
	return &structs.SecretEngine{
		Namespace: structs.DefaultNamespace,
		Name:      "pg",
		Type:      structs.SecretEngineTypeOperator,
		Operator:  &structs.SecretEngineOperator{Service: "pg", JobID: mockOperatorJob},
		Roles: []*structs.SecretEngineRole{{
			Name: "worker", TTL: time.Minute, MaxTTL: time.Hour,
			Config: map[string]string{"database": "app"},
		}},
	}
}

func TestSecretEngine_OperatorValidate(t *testing.T) {
	ci.Parallel(t)

	engine := operatorEngine()
	engine.Canonicalize()
	must.NoError(t, engine.Validate())

	noService := operatorEngine()
	noService.Operator = nil
	must.ErrorContains(t, noService.Validate(), "operator block")
}

func TestSecretEngine_OperatorLease(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)

	// The engine can be created before its operator runs.
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)

	stored := startMockOperator(t, et, "")
	_, token := et.alloc(true)

	resp, err := et.create(token)
	must.NoError(t, err)
	must.Eq(t, mockOperatorPassword, resp.Items["password"])
	lease := et.lease(resp.Lease.ID)
	must.Eq(t, "ref-"+lease.ID, lease.BackendRef)
	must.Eq(t, structs.SecretEngineTypeOperator, lease.EngineType)

	stored.lock.Lock()
	must.Len(t, 1, stored.issued)
	must.Eq(t, lease.ID, stored.issued[0].LeaseID)
	must.Eq(t, lease.TTL, stored.issued[0].TTL)
	must.Positive(t, stored.issued[0].TTL)
	must.Eq(t, "app", stored.issued[0].Config["database"])
	must.StrContains(t, stored.clients[0], serverSPIFFEPath)
	stored.lock.Unlock()

	// The revocations reach the operator in one call, by the watcher.
	revoked := secretLeaseRevoked(lease.Copy(), structs.SecretLeaseRevokeOperator, time.Now())
	_, err = et.s.secretLeaseApply([]*structs.SecretLease{revoked})
	must.NoError(t, err)
	w := testLeaseWatcher(et.s, time.Now)
	w.evaluate(context.Background(), memdb.NewWatchSet())
	stored.lock.Lock()
	defer stored.lock.Unlock()
	_, ok := stored.revoked["ref-"+lease.ID]
	must.True(t, ok)
}

// An operator that fails leaves a revoked lease, whose reference is the lease
// ID: it may have created the credential.
func TestSecretEngine_OperatorIssueFails(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")
	op.status.Store(http.StatusInternalServerError)
	_, token := et.alloc(true)

	_, err = et.create(token)
	must.ErrorContains(t, err, "the operator answered 500")

	iter, err := et.s.fsm.State().SecretLeases(nil)
	must.NoError(t, err)
	lease := iter.Next().(*structs.SecretLease)
	must.True(t, lease.Revoked)
	must.Eq(t, secretLeaseIssueFailed, lease.RevokeReason)
	must.Eq(t, lease.ID, lease.BackendRef)
}

// An operator can say "no end" with a far date, which does not fit into the time
// of a lease: max_ttl decides then.
func TestSecretEngine_OperatorFarEnd(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")

	for _, end := range []time.Time{
		time.Date(2262, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC),
	} {
		op.lock.Lock()
		op.expires, op.newItems = end, nil
		op.lock.Unlock()
		_, token := et.alloc(true)
		resp, err := et.create(token)
		must.NoError(t, err)
		lease := et.lease(resp.Lease.ID)
		must.Eq(t, lease.IssueTime+lease.MaxTTL.Nanoseconds(), lease.MaxExpireTime)

		renewed, _, _, err := et.s.secretLeaseRenew(lease)
		must.NoError(t, err)
		must.Eq(t, lease.MaxExpireTime, renewed.MaxExpireTime)

		// A credential that the renewal replaced has its own end.
		op.lock.Lock()
		op.newItems = structs.SecretItems{"password": "x"}
		op.lock.Unlock()
		renewed, _, _, err = et.s.secretLeaseRenew(renewed)
		must.NoError(t, err)
		if end.Year() == 2262 {
			must.Eq(t, end.UnixNano(), renewed.MaxExpireTime)
		} else {
			must.Eq(t, renewed.RenewTime+lease.MaxTTL.Nanoseconds(), renewed.MaxExpireTime)
		}

		// The operator hears of the end.
		later := time.Unix(0, renewed.ExpireTime).Add(time.Second)
		w := testLeaseWatcher(et.s, func() time.Time { return later })
		w.evaluate(context.Background(), memdb.NewWatchSet())
		must.True(t, op.isRevoked("ref-"+lease.ID))
	}
}

// A credential that has ended is of no use to the task, and an answer without
// limits must not fill the state. The operator is told that it is not used.
func TestSecretEngine_OperatorBadAnswer(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")

	for _, tc := range []struct {
		name, want string
		set        func()
	}{
		{"end in the past", "has ended already", func() { op.expires = time.Now().Add(-time.Hour) }},
		{"long reference", "the reference of the operator is longer", func() {
			op.expires, op.refPrefix = time.Time{}, strings.Repeat("r", 100<<10)
		}},
	} {
		op.lock.Lock()
		tc.set()
		op.lock.Unlock()
		_, token := et.alloc(true)
		_, err = et.create(token)
		must.ErrorContains(t, err, tc.want, must.Sprint(tc.name))

		testLeaseWatcher(et.s, time.Now).evaluate(context.Background(), memdb.NewWatchSet())
		op.lock.Lock()
		leaseID := op.issued[len(op.issued)-1].LeaseID
		op.lock.Unlock()
		must.True(t, op.isRevoked(leaseID), must.Sprint(tc.name))
		must.True(t, et.lease(leaseID).Revoked)
	}
}

// The first of two instances creates a credential, but its answer is lost. The
// task gets that of the second. The revocation reaches both: it has the reference
// and the lease ID.
func TestSecretEngine_OperatorRevokesByLeaseID(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")
	_, token := et.alloc(true)
	resp, err := et.create(token)
	must.NoError(t, err)

	lease := et.lease(resp.Lease.ID)
	_, err = et.s.secretLeaseApply([]*structs.SecretLease{secretLeaseRevoked(lease, structs.SecretLeaseRevokeOperator, time.Now())})
	must.NoError(t, err)
	testLeaseWatcher(et.s, time.Now).evaluate(context.Background(), memdb.NewWatchSet())
	must.True(t, op.isRevoked("ref-"+lease.ID))
	must.True(t, op.isRevoked(lease.ID))
}

// A certificate that does not belong to the service is refused.
func TestSecretEngine_OperatorWrongIdentity(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "someone-else")
	_, token := et.alloc(true)

	_, err = et.create(token)
	must.Error(t, err)
	must.StrContains(t, err.Error(), "the operator is not")
	op.lock.Lock()
	defer op.lock.Unlock()
	must.Len(t, 0, op.issued)
}

// The job of the operator is pinned on the engine when it is written (review
// finding SRV-3): another job of the namespace that registers a service of
// the same name, with its own workload certificate, is never called.
func TestSecretEngine_OperatorJobPinned(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	store := et.s.fsm.State()
	unpinned := func() *structs.SecretEngine {
		engine := operatorEngine()
		engine.Operator.JobID = ""
		return engine
	}
	pinned := func() string {
		t.Helper()
		engine, err := store.SecretEngineByName(nil, structs.DefaultNamespace, "pg")
		must.NoError(t, err)
		must.NotNil(t, engine)
		return engine.Operator.JobID
	}

	// Without a running operator the job can't be found: it must be named.
	_, err := et.upsert(et.root.SecretID, unpinned())
	must.ErrorContains(t, err, "name the job of the operator")

	// The job that serves the service is pinned.
	real := startMockOperator(t, et, "")
	_, err = et.upsert(et.root.SecretID, unpinned())
	must.NoError(t, err)
	must.Eq(t, mockOperatorJob, pinned())

	// Another job takes the service over; the operator's job is gone.
	impostor := startMockOperatorOfJob(t, et, "impostor", "")
	index, err := store.LatestIndex()
	must.NoError(t, err)
	must.NoError(t, store.DeleteServiceRegistrationByID(structs.MsgTypeTestSetup, index+1,
		real.reg.Namespace, real.reg.ID))
	_, token := et.alloc(true)
	_, err = et.create(token)
	must.ErrorContains(t, err, "has no instances")
	impostor.lock.Lock()
	must.Len(t, 0, impostor.issued)
	impostor.lock.Unlock()

	// The operator's job registers the service again: it is called.
	real.reg.ID = "pg-again"
	real.register(t, et.s)
	_, err = et.create(token)
	must.NoError(t, err)
	real.lock.Lock()
	must.Len(t, 1, real.issued)
	real.lock.Unlock()

	// A write that names no job keeps the pinned one, although two jobs
	// serve the service now.
	_, err = et.upsert(et.root.SecretID, unpinned())
	must.NoError(t, err)
	must.Eq(t, mockOperatorJob, pinned())

	// Two jobs serve the service: a new engine must name one.
	fresh := unpinned()
	fresh.Name = "pg2"
	_, err = et.upsert(et.root.SecretID, fresh)
	must.ErrorContains(t, err, "name the job of the operator")

	// Moving the engine to another job takes a write that names it.
	moved := unpinned()
	moved.Operator.JobID = "impostor"
	_, err = et.upsert(et.root.SecretID, moved)
	must.NoError(t, err)
	must.Eq(t, "impostor", pinned())
}

// The lease ends with the credential, and a renewal reaches the operator.
func TestSecretEngine_OperatorRenew(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")
	op.expires = time.Now().Add(30 * time.Minute)
	_, token := et.alloc(true)

	resp, err := et.create(token)
	must.NoError(t, err)
	lease := et.lease(resp.Lease.ID)
	must.Eq(t, op.expires.UnixNano(), lease.MaxExpireTime)

	var renew structs.SecretLeaseWriteResponse
	must.NoError(t, et.s.RPC(structs.SecretLeaseRenewRPCMethod, &structs.SecretLeaseRenewRequest{
		LeaseID:      lease.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token},
	}, &renew))
	op.lock.Lock()
	must.Len(t, 1, op.renewed)
	must.Eq(t, "ref-"+lease.ID, op.renewed[0].Ref)
	op.lock.Unlock()

	op.status.Store(http.StatusBadGateway)
	err = et.s.RPC(structs.SecretLeaseRenewRPCMethod, &structs.SecretLeaseRenewRequest{
		LeaseID:      lease.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token},
	}, &renew)
	must.ErrorContains(t, err, "renewing the credential failed")
	must.False(t, et.lease(lease.ID).Revoked)
}

// The calls in flight stay within operator_max_concurrent, and they do run in
// parallel: the engine's lock is not held.
func TestSecretEngine_OperatorConcurrency(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, func(c *Config) { c.SecretsOperatorMaxConcurrent = 2 })
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")
	op.delay = 100 * time.Millisecond

	tokens := make([]string, 6)
	for i := range tokens {
		_, tokens[i] = et.alloc(true)
	}
	var wg sync.WaitGroup
	for _, token := range tokens {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := et.create(token)
			must.NoError(t, err)
		}()
	}
	wg.Wait()
	must.Eq(t, int32(2), op.most.Load())
}

// The params come from the job, and the role decides which keys it may send.
func TestSecretEngine_OperatorParams(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	engine := operatorEngine()
	engine.Roles[0].Params = []string{"common_name"}
	_, err := et.upsert(et.root.SecretID, engine)
	must.NoError(t, err)
	op := startMockOperator(t, et, "")

	alloc, token := et.alloc(true)
	alloc.Job.TaskGroups[0].Tasks[0].Secrets[0].Params = map[string]string{"common_name": "api.internal"}
	resp, err := et.create(token)
	must.NoError(t, err)
	op.lock.Lock()
	must.Eq(t, "api.internal", op.issued[0].Params["common_name"])
	op.lock.Unlock()
	must.NotNil(t, resp.Lease)

	alloc, token = et.alloc(true)
	alloc.Job.TaskGroups[0].Tasks[0].Secrets[0].Params = map[string]string{"ttl": "1000h"}
	_, err = et.create(token)
	must.ErrorContains(t, err, `does not allow the param "ttl"`)
}

// A credential that can't be extended is replaced: the renewal returns its new
// values, and they are not stored.
func TestSecretEngine_OperatorRenewReplaces(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")
	_, token := et.alloc(true)
	resp, err := et.create(token)
	must.NoError(t, err)

	op.lock.Lock()
	op.newItems = structs.SecretItems{"cert": "CERT-2"}
	op.expires = time.Now().Add(2 * time.Hour)
	op.lock.Unlock()
	var renew structs.SecretLeaseWriteResponse
	must.NoError(t, et.s.RPC(structs.SecretLeaseRenewRPCMethod, &structs.SecretLeaseRenewRequest{
		LeaseID:      resp.Lease.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token},
	}, &renew))
	must.Eq(t, "CERT-2", renew.Items["cert"])
	must.Eq(t, op.expires.UnixNano(), renew.Lease.MaxExpireTime)
}

// A lease of a credential that can't be extended ends with it.
func TestSecretEngine_OperatorNotRenewable(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")
	no := false
	op.renewable = &no
	_, token := et.alloc(true)
	resp, err := et.create(token)
	must.NoError(t, err)
	lease := et.lease(resp.Lease.ID)
	must.Eq(t, lease.MaxExpireTime, lease.ExpireTime)
}

// A slow operator fails within operator_timeout.
func TestSecretEngine_OperatorTimeout(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, func(c *Config) { c.SecretsOperatorTimeout = 100 * time.Millisecond })
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")
	op.delay = time.Second
	_, token := et.alloc(true)

	start := time.Now()
	_, err = et.create(token)
	must.Error(t, err)
	must.Less(t, time.Second, time.Since(start))
}

// A request the operator refuses is no outage: the status is kept, so the
// client does not start the task on its fallback.
func TestSecretEngine_OperatorRefuses(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	op := startMockOperator(t, et, "")
	op.status.Store(http.StatusBadRequest)
	_, token := et.alloc(true)

	_, err = et.create(token)
	code, _, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprint(err))
	must.Eq(t, http.StatusBadRequest, code)
}

// An operator that takes the revocations and does not answer holds up neither the
// other engines nor the end of leases.
func TestSecretEngine_OperatorHangs(t *testing.T) {
	ci.Parallel(t)
	et := newEngineTest(t, nil)
	op := startMockOperator(t, et, "")
	_, err := et.upsert(et.root.SecretID, operatorEngine())
	must.NoError(t, err)
	hanging := operatorEngine()
	hanging.Name = "aa"
	_, err = et.upsert(et.root.SecretID, hanging)
	must.NoError(t, err)

	_, token := et.alloc(true)
	resp, err := et.create(token)
	must.NoError(t, err)
	lease := et.lease(resp.Lease.ID)
	stuck := lease.Copy()
	stuck.ID, stuck.Engine, stuck.BackendRef = uuid.Generate(), "aa", "stuck-credential"

	called := make(chan struct{})
	inner := op.srv.Config.Handler
	op.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == secretengine.OperatorPathRevoke {
			body, _ := io.ReadAll(r.Body)
			if bytes.Contains(body, []byte("stuck-credential")) {
				close(called)
				<-r.Context().Done()
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		inner.ServeHTTP(w, r)
	})

	_, err = et.s.secretLeaseApply([]*structs.SecretLease{secretLeaseRevoked(stuck, structs.SecretLeaseRevokeOperator, time.Now())})
	must.NoError(t, err)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		newSecretLeaseWatcher(et.s).run(stop)
	}()
	<-called

	// The lease of the other engine ends now: its allocation is gone.
	store := et.s.fsm.State()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	alloc, err := store.AllocByID(nil, lease.AllocID)
	must.NoError(t, err)
	alloc = alloc.Copy()
	alloc.ClientStatus = structs.AllocClientStatusComplete
	must.NoError(t, store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, index+1, []*structs.Allocation{alloc}))
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			if !et.lease(lease.ID).Revoked {
				return errors.New("the lease is not revoked")
			}
			if !op.isRevoked(lease.BackendRef) {
				return errors.New("the operator does not know of the revocation")
			}
			return nil
		}),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))

	// The end of the term ends the call too.
	close(stop)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the watcher still runs")
	}
}
