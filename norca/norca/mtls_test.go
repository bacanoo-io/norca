// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func init() {
	// Test servers create their CA right after the keyring.
	mtlsCAInterval = 200 * time.Millisecond
	mtlsCARetryInterval = 100 * time.Millisecond
}

// waitForMTLSRoot waits for the active CA of the server's region.
func waitForMTLSRoot(t *testing.T, srv *Server) *structs.MTLSRoot {
	t.Helper()
	var active *structs.MTLSRoot
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			roots, err := srv.State().MTLSRoots(nil)
			must.NoError(t, err)
			active = mtlsActiveRoot(srv.Region(), roots)
			return active != nil
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	return active
}

// mtlsTestAlloc stores a job with an mtls service and a running allocation
// of it, and returns the allocation and the identity token of its task.
func mtlsTestAlloc(t *testing.T, srv *Server, mutate func(*structs.Job)) (*structs.Allocation, string) {
	t.Helper()
	store := srv.fsm.State()
	node := mock.Node()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, index+1, node))

	alloc := mock.Alloc()
	job := alloc.Job
	job.TaskGroups[0].Services = []*structs.Service{{
		Name:     "api",
		Provider: structs.ServiceProviderNomad,
		MTLS:     &structs.ServiceMTLS{Mode: structs.MTLSModeApp},
	}}
	if mutate != nil {
		mutate(job)
	}
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index+2, nil, job))
	alloc.NodeID = node.ID
	alloc.ClientStatus = structs.AllocClientStatusRunning
	token, _, err := srv.encrypter.SignClaims(alloc.ToTaskIdentityClaims(job, "web"))
	must.NoError(t, err)
	alloc.SignedIdentities = map[string]string{"web": token}
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index+3, []*structs.Allocation{alloc}))
	return alloc, token
}

func newTestCSR(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	must.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func mtlsRoots(t *testing.T, srv *Server) *structs.MTLSRootsResponse {
	t.Helper()
	var reply structs.MTLSRootsResponse
	must.NoError(t, srv.RPC("MTLS.Roots", &structs.MTLSRootsRequest{
		QueryOptions: structs.QueryOptions{Region: srv.Region()}}, &reply))
	return &reply
}

func mtlsBundle(t *testing.T, roots *structs.MTLSRootsResponse) *mtls.Bundle {
	t.Helper()
	var data []byte
	for _, root := range roots.Roots {
		data = append(data, root.RootCert...)
	}
	bundle, err := mtls.ParseBundle(data)
	must.NoError(t, err)
	return bundle
}

func parsePEMCert(t *testing.T, data string) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode([]byte(data))
	must.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	must.NoError(t, err)
	return cert
}

func TestMTLS_CertificateAuthorityAndSigning(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	root := waitForMTLSRoot(t, srv)

	// The CA: public certificate, key encrypted with the active root key.
	keyMeta, err := srv.State().GetActiveRootKeyMeta(nil)
	must.NoError(t, err)
	must.Eq(t, keyMeta.KeyID, root.SigningKeyID)
	must.SliceNotEmpty(t, root.SigningKey)
	must.Eq(t, "global.norca", root.TrustDomain)
	caCert := parsePEMCert(t, root.RootCert)
	must.True(t, caCert.IsCA)
	must.Eq(t, "spiffe://global.norca", caCert.URIs[0].String())
	inUse, err := srv.State().IsRootKeyMetaInUse(keyMeta.KeyID)
	must.NoError(t, err)
	must.True(t, inUse)

	// The trust bundle never carries key material.
	roots := mtlsRoots(t, srv)
	must.Eq(t, root.ID, roots.ActiveRootID)
	must.Eq(t, "global.norca", roots.TrustDomain)
	must.Len(t, 1, roots.Roots)
	must.Nil(t, roots.Roots[0].SigningKey)
	must.Eq(t, "", roots.Roots[0].SigningKeyID)

	alloc, token := mtlsTestAlloc(t, srv, nil)
	sign := func(mutate func(*structs.MTLSSignRequest)) (*structs.MTLSSignResponse, error) {
		args := &structs.MTLSSignRequest{
			AllocID:       alloc.ID,
			TaskName:      "web",
			IdentityToken: token,
			CSR:           newTestCSR(t),
			WriteRequest:  structs.WriteRequest{Region: "global"},
		}
		if mutate != nil {
			mutate(args)
		}
		var reply structs.MTLSSignResponse
		err := srv.RPC("MTLS.SignCertificate", args, &reply)
		return &reply, err
	}

	reply, err := sign(nil)
	must.NoError(t, err)
	wantID := "spiffe://global.norca/ns/default/job/" + alloc.JobID + "/group/web"
	must.Eq(t, wantID, reply.SPIFFEID)
	must.Eq(t, root.ID, reply.RootID)
	cert := parsePEMCert(t, reply.CertPEM)
	must.Eq(t, wantID, cert.URIs[0].String())
	must.SliceContains(t, cert.DNSNames, "api.service.default.norca")
	must.SliceContains(t, cert.DNSNames, "api.service.norca")
	must.False(t, cert.IsCA)
	lifetime := cert.NotAfter.Sub(time.Now())
	must.Greater(t, 23*time.Hour, lifetime)
	must.Less(t, 25*time.Hour, lifetime)
	peer, err := mtlsBundle(t, roots).Verify([]*x509.Certificate{cert})
	must.NoError(t, err)
	must.Eq(t, []string{"api"}, peer.Services)
	must.Eq(t, alloc.JobID, peer.ID.Job)

	// The identity must match the allocation and task.
	_, err = sign(func(r *structs.MTLSSignRequest) { r.TaskName = "other" })
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
	_, err = sign(func(r *structs.MTLSSignRequest) { r.IdentityToken = "not-a-jwt" })
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
	_, err = sign(func(r *structs.MTLSSignRequest) { r.CSR = "" })
	must.ErrorContains(t, err, "CSR are required")
	_, err = sign(func(r *structs.MTLSSignRequest) {
		r.CSR = "-----BEGIN CERTIFICATE REQUEST-----\nAAAA\n-----END CERTIFICATE REQUEST-----\n"
	})
	must.ErrorContains(t, err, "CSR")

	// A group without mtls service gets no certificate.
	plain, plainToken := mtlsTestAlloc(t, srv, func(j *structs.Job) { j.TaskGroups[0].Services = nil })
	var plainReply structs.MTLSSignResponse
	err = srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
		AllocID: plain.ID, TaskName: "web", IdentityToken: plainToken, CSR: newTestCSR(t),
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &plainReply)
	must.ErrorContains(t, err, "no service with an mtls block")

	// A stopped allocation gets no certificate.
	stopped := alloc.Copy()
	stopped.DesiredStatus = structs.AllocDesiredStatusStop
	index, _ := srv.State().LatestIndex()
	must.NoError(t, srv.State().UpsertAllocs(structs.MsgTypeTestSetup, index+1, []*structs.Allocation{stopped}))
	_, err = sign(nil)
	must.ErrorContains(t, err, "terminal")
}

func TestMTLS_SignACL(t *testing.T) {
	ci.Parallel(t)

	srv, root, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	waitForMTLSRoot(t, srv)

	alloc, token := mtlsTestAlloc(t, srv, nil)
	node, err := srv.State().NodeByID(nil, alloc.NodeID)
	must.NoError(t, err)
	other := mock.Node()
	index, _ := srv.State().LatestIndex()
	must.NoError(t, srv.State().UpsertNode(structs.MsgTypeTestSetup, index+1, other))

	sign := func(authToken string) error {
		var reply structs.MTLSSignResponse
		return srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
			AllocID: alloc.ID, TaskName: "web", IdentityToken: token, CSR: newTestCSR(t),
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: authToken},
		}, &reply)
	}
	// The node running the allocation, and the task itself, may ask.
	must.NoError(t, sign(node.SecretID))
	must.NoError(t, sign(token))
	// Another node or an ACL token may not, even a management token.
	must.EqError(t, sign(other.SecretID), structs.ErrPermissionDenied.Error())
	must.EqError(t, sign(root.SecretID), structs.ErrPermissionDenied.Error())

	// The trust bundle is public.
	var reply structs.MTLSRootsResponse
	must.NoError(t, srv.RPC("MTLS.Roots", &structs.MTLSRootsRequest{
		QueryOptions: structs.QueryOptions{Region: "global"}}, &reply))
	must.Len(t, 1, reply.Roots)

	// Rotation needs a management token.
	var rotate structs.MTLSRotateResponse
	err = srv.RPC("MTLS.RotateCA", &structs.MTLSRotateRequest{
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID}}, &rotate)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
	must.NoError(t, srv.RPC("MTLS.RotateCA", &structs.MTLSRotateRequest{
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: root.SecretID}}, &rotate))
	must.NotEq(t, "", rotate.RootID)
}

func TestMTLS_RotationRewrapAndPrune(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	first := waitForMTLSRoot(t, srv)
	alloc, token := mtlsTestAlloc(t, srv, nil)

	// Rotate the CA: the old one stays trusted, without its key.
	var rotate structs.MTLSRotateResponse
	must.NoError(t, srv.RPC("MTLS.RotateCA", &structs.MTLSRotateRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &rotate))
	must.NotEq(t, first.ID, rotate.RootID)
	roots := mtlsRoots(t, srv)
	must.Eq(t, rotate.RootID, roots.ActiveRootID)
	must.Len(t, 2, roots.Roots)
	old, err := srv.State().MTLSRootByID(nil, first.ID)
	must.NoError(t, err)
	must.False(t, old.Active)
	must.Nil(t, old.SigningKey)
	must.False(t, old.RotatedOutAt.IsZero())

	var reply structs.MTLSSignResponse
	must.NoError(t, srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
		AllocID: alloc.ID, TaskName: "web", IdentityToken: token, CSR: newTestCSR(t),
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &reply))
	must.Eq(t, rotate.RootID, reply.RootID)

	// A root key rotation re-encrypts the CA key with the new root key, so
	// the old root key can be garbage collected.
	oldKey, err := srv.State().GetActiveRootKeyMeta(nil)
	must.NoError(t, err)
	var keyResp structs.KeyringRotateRootKeyResponse
	must.NoError(t, srv.RPC("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &keyResp))
	newKey, err := srv.State().GetActiveRootKeyMeta(nil)
	must.NoError(t, err)
	must.NotEq(t, oldKey.KeyID, newKey.KeyID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			root, err := srv.State().MTLSRootByID(nil, rotate.RootID)
			must.NoError(t, err)
			return root.SigningKeyID == newKey.KeyID
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	inUse, err := srv.State().IsRootKeyMetaInUse(oldKey.KeyID)
	must.NoError(t, err)
	must.False(t, inUse)
	must.NoError(t, srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
		AllocID: alloc.ID, TaskName: "web", IdentityToken: token, CSR: newTestCSR(t),
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &reply))

	// A retired root is removed once its certificates have expired, and a
	// root of another region at once.
	old.RotatedOutAt = time.Now().Add(-48 * time.Hour)
	foreign := &structs.MTLSRoot{ID: "foreign", Region: "other", TrustDomain: "other.norca",
		RootCert: old.RootCert, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	_, _, err = srv.raftApply(structs.MTLSRootsUpsertRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.MTLSRootsUpsertRequest{Roots: []*structs.MTLSRoot{old, foreign}})
	must.NoError(t, err)
	must.NoError(t, srv.mtls.reconcile())
	all, err := srv.State().MTLSRoots(nil)
	must.NoError(t, err)
	must.Len(t, 1, all)
	must.Eq(t, rotate.RootID, all[0].ID)
}

// TestMTLS_RewrapOnRootKeyRotation checks that a rotation of the root key
// wakes the CA loop at once: the key of the CA is encrypted with the new
// root key without waiting for the interval, so the old root key can be
// removed right away. Before, it waited for the next round of the loop (a
// minute): Keyring.Delete of the old key answered 409 until then. The CA
// loop of this server runs every hour.
func TestMTLS_RewrapOnRootKeyRotation(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.mtlsCAInterval = time.Hour
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	waitForActiveRootKey(t, srv)
	first := waitForMTLSRoot(t, srv)

	write := structs.WriteRequest{Region: "global"}
	var keyResp structs.KeyringRotateRootKeyResponse
	must.NoError(t, srv.RPC("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{WriteRequest: write}, &keyResp))
	newKey := keyResp.Key.KeyID
	must.NotEq(t, first.SigningKeyID, newKey)

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			root, err := srv.State().MTLSRootByID(nil, first.ID)
			must.NoError(t, err)
			return root.SigningKeyID == newKey
		}),
		wait.Timeout(5*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	must.NoError(t, srv.RPC("Keyring.Delete", &structs.KeyringDeleteRootKeyRequest{
		KeyID: first.SigningKeyID, WriteRequest: write,
	}, &structs.KeyringDeleteRootKeyResponse{}))
}

// TestMTLS_RootsAreRegional checks that each region trusts its own CA only:
// MTLS.Roots of a region
// lists its own roots only, a root of another region found in the state
// (for example from a restored backup of another region) is not served and
// the leader removes it, and a certificate of one region does not verify
// with the bundle of the other.
func TestMTLS_RootsAreRegional(t *testing.T) {
	ci.Parallel(t)

	sa, cleanupA := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.Region = "a"
	})
	defer cleanupA()
	sb, cleanupB := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.Region = "b"
	})
	defer cleanupB()
	testutil.WaitForLeader(t, sa.RPC)
	testutil.WaitForLeader(t, sb.RPC)

	ra := waitForMTLSRoot(t, sa)
	rb := waitForMTLSRoot(t, sb)
	// The trust domain of a region comes from its own name.
	must.Eq(t, "a.norca", ra.TrustDomain)
	must.Eq(t, "b.norca", rb.TrustDomain)

	onlyOwn := func(srv *Server, roots []*structs.MTLSRoot) {
		t.Helper()
		must.SliceNotEmpty(t, roots)
		for _, root := range roots {
			must.Eq(t, srv.Region(), root.Region, must.Sprintf("root %s", root.ID))
		}
	}

	for _, srv := range []*Server{sa, sb} {
		stored, err := srv.State().MTLSRoots(nil)
		must.NoError(t, err)
		onlyOwn(srv, stored)
		roots := mtlsRoots(t, srv)
		onlyOwn(srv, roots.Roots)
	}
	roots := mtlsRoots(t, sb)
	must.Eq(t, rb.ID, roots.ActiveRootID)
	must.Eq(t, "b.norca", roots.TrustDomain)

	// A root of region a in the state of b is not served, and b's leader
	// removes it.
	foreign := ra.Public()
	_, _, err := sb.raftApply(structs.MTLSRootsUpsertRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.MTLSRootsUpsertRequest{Roots: []*structs.MTLSRoot{foreign}})
	must.NoError(t, err)
	onlyOwn(sb, mtlsRoots(t, sb).Roots)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			got, err := sb.State().MTLSRootByID(nil, foreign.ID)
			must.NoError(t, err)
			return got == nil
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(50*time.Millisecond),
	))

	// A certificate signed in a does not verify with the bundle of b.
	alloc, token := mtlsTestAlloc(t, sa, nil)
	var reply structs.MTLSSignResponse
	must.NoError(t, sa.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
		AllocID: alloc.ID, TaskName: "web", IdentityToken: token, CSR: newTestCSR(t),
		WriteRequest: structs.WriteRequest{Region: "a"},
	}, &reply))
	_, err = mtlsBundle(t, mtlsRoots(t, sb)).Verify([]*x509.Certificate{parsePEMCert(t, reply.CertPEM)})
	must.Error(t, err)
	_, err = mtlsBundle(t, mtlsRoots(t, sa)).Verify([]*x509.Certificate{parsePEMCert(t, reply.CertPEM)})
	must.NoError(t, err)
}

func TestMTLS_JobValidation(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanup()
	codec := rpcClient(t, srv)
	testutil.WaitForLeader(t, srv.RPC)

	register := func(job *structs.Job) (*structs.JobRegisterResponse, error) {
		var resp structs.JobRegisterResponse
		err := msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
			Job:          job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}, &resp)
		return &resp, err
	}
	withMTLS := func(mtls *structs.ServiceMTLS) *structs.Job {
		job := mock.Job()
		job.TaskGroups[0].Tasks[0].Services = []*structs.Service{{
			Name: "api", PortLabel: "http", Provider: structs.ServiceProviderNomad, MTLS: mtls,
		}}
		return job
	}

	_, err := register(withMTLS(&structs.ServiceMTLS{Mode: structs.MTLSModeApp}))
	must.NoError(t, err)

	_, err = register(withMTLS(&structs.ServiceMTLS{
		Mode:      structs.MTLSModeSidecar,
		Upstreams: []*structs.ServiceMTLSUpstream{{Name: "db", Service: "postgres", LocalPort: 5432}},
	}))
	must.ErrorContains(t, err, `mtls mode "sidecar" is only supported on group services`)

	job := withMTLS(&structs.ServiceMTLS{})
	job.ID = "web@v2"
	_, err = register(job)
	must.ErrorContains(t, err, "can't be used in a SPIFFE ID")

	job = withMTLS(&structs.ServiceMTLS{})
	job.TaskGroups[0].Tasks[0].Services[0].Name = "${NORCA_JOB_NAME}-api"
	resp, err := register(job)
	must.NoError(t, err)
	must.StrContains(t, resp.Warnings, "interpolated at runtime")
}

func TestMTLS_SnapshotRestore(t *testing.T) {
	ci.Parallel(t)

	fsm := testFSM(t)
	store := fsm.State()
	root := &structs.MTLSRoot{ID: "r1", Region: "global", TrustDomain: "global.norca", RootCert: "pem",
		SigningKey: []byte{1, 2, 3}, SigningKeyID: "key", Active: true,
		NotBefore: time.Now().UTC().Truncate(time.Second), NotAfter: time.Now().Add(time.Hour).UTC().Truncate(time.Second)}
	must.NoError(t, store.UpsertMTLSRoots(structs.MsgTypeTestSetup, 10, []*structs.MTLSRoot{root}, nil))
	intention := &structs.ServiceIntention{Namespace: "default", Destination: "api", SourceNamespace: "default", Source: "web", Action: "allow"}
	must.NoError(t, store.UpsertServiceIntentions(structs.MsgTypeTestSetup, 11, []*structs.ServiceIntention{intention}))

	fsm2 := testSnapshotRestore(t, fsm)
	store2 := fsm2.State()
	got, err := store2.MTLSRootByID(nil, "r1")
	must.NoError(t, err)
	must.NotNil(t, got)
	must.Eq(t, root.SigningKey, got.SigningKey)
	must.True(t, root.NotAfter.Equal(got.NotAfter))
	gotIntention, err := store2.ServiceIntentionByKey(nil, "default", "api", "default", "web")
	must.NoError(t, err)
	must.NotNil(t, gotIntention)
	must.Eq(t, "allow", gotIntention.Action)
}

// TestMTLS_FullRestore checks that a full restore from a backup brings the
// CA of the backup back, with a key the restored keyring decrypts.
func TestMTLS_FullRestore(t *testing.T) {
	ci.Parallel(t)

	ft, cleanup := newFullRestoreTest(t, 0)
	defer cleanup()
	srv := ft.srv
	original := waitForMTLSRoot(t, srv)
	oldKey, err := srv.fsm.State().GetActiveRootKeyMeta(nil)
	must.NoError(t, err)
	must.Eq(t, oldKey.KeyID, original.SigningKeyID)
	record := ft.save()

	// After the backup: a new root key, a new CA, and the old root key
	// lost, so only the keyring of the backup can decrypt the old CA key.
	var keyResp structs.KeyringRotateRootKeyResponse
	must.NoError(t, ft.call("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{WriteRequest: ft.write(ft.root)}, &keyResp))
	var rotate structs.MTLSRotateResponse
	must.NoError(t, ft.call("MTLS.RotateCA", &structs.MTLSRotateRequest{WriteRequest: ft.write(ft.root)}, &rotate))
	must.NoError(t, srv.encrypter.RemoveKey(oldKey.KeyID))

	requested, err := ft.request(record.ID, ft.root, "global", false)
	must.NoError(t, err)
	approved, err := ft.approve(requested.Restore.ID, ft.second, ft.identity.String())
	must.NoError(t, err)
	must.Eq(t, structs.BackupRestoreStatusComplete, approved.Restore.Status, must.Sprint(approved.Restore.StatusDescription))

	restored := waitForMTLSRoot(t, srv)
	must.Eq(t, original.ID, restored.ID)
	must.Eq(t, original.RootCert, restored.RootCert)
	// The key decrypts with the restored keyring (re-encrypted with the
	// active root key by the leader, or still with the old one).
	signer, err := srv.mtls.signer(restored)
	must.NoError(t, err)
	must.Eq(t, parsePEMCert(t, original.RootCert).SerialNumber.String(), signer.cert.SerialNumber.String())
	_, err = srv.State().MTLSRootByID(nil, rotate.RootID)
	must.NoError(t, err)
}

func TestMTLS_JobProxyInjection(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanup()
	codec := rpcClient(t, srv)
	testutil.WaitForLeader(t, srv.RPC)

	register := func(job *structs.Job) error {
		var resp structs.JobRegisterResponse
		return msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
			Job:          job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}, &resp)
	}

	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Tasks[0].Services = nil
	tg.Networks = structs.Networks{{Mode: "bridge"}}
	tg.Services = []*structs.Service{
		{
			Name: "api", PortLabel: "8080", Provider: structs.ServiceProviderNomad,
			MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeSidecar, Upstreams: []*structs.ServiceMTLSUpstream{
				{Name: "db", Service: "postgres", LocalPort: 5432},
				{Name: "cache", Service: "redis", Namespace: "cache", LocalPort: 6379},
			}},
		},
	}
	must.NoError(t, register(job))

	stored, err := srv.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	stg := stored.TaskGroups[0]
	must.Len(t, 2, stg.Tasks)

	proxy := stg.LookupTask("mtls-proxy-api")
	must.NotNil(t, proxy)
	must.True(t, proxy.Kind.IsMTLSProxy())
	must.Eq(t, "api", proxy.Kind.Value())
	must.NotNil(t, proxy.Lifecycle)
	must.True(t, proxy.Lifecycle.Sidecar)
	must.Eq(t, "${meta.norca.mtls.envoy_image}", proxy.Config["image"])

	var injected *structs.Port
	for i, p := range stg.Networks[0].DynamicPorts {
		if p.Label == "mtls-proxy-api" {
			injected = &stg.Networks[0].DynamicPorts[i]
		}
	}
	must.NotNil(t, injected)
	must.Eq(t, -1, injected.To)

	// registering the job again doesn't inject twice
	must.NoError(t, register(stored.Copy()))
	stored, err = srv.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Len(t, 2, stored.TaskGroups[0].Tasks)

	// workload mTLS is region-local: a gateway to other regions is refused
	gateway := job.Copy()
	gateway.ID = "gateway"
	gateway.TaskGroups[0].Services = append(gateway.TaskGroups[0].Services, &structs.Service{
		Name: "mtls-gateway", PortLabel: "8443", Provider: structs.ServiceProviderNomad,
		MTLS: &structs.ServiceMTLS{Mode: "gateway"},
	})
	must.ErrorContains(t, register(gateway), structs.ErrMTLSModeGateway.Error())

	// sidecars need bridge networking
	host := job.Copy()
	host.ID = "host"
	host.TaskGroups[0].Networks[0].Mode = "host"
	must.ErrorContains(t, register(host), "requires bridge networking")

	// a task with the kind of the proxy replaces the injected one
	custom := job.Copy()
	custom.ID = "custom"
	custom.TaskGroups[0].Tasks = append(custom.TaskGroups[0].Tasks, &structs.Task{
		Name: "my-envoy", Driver: "docker", Kind: structs.NewTaskKind(structs.MTLSProxyPrefix, "api"),
		Config:    map[string]interface{}{"image": "mirror.local/envoy:v1"},
		Resources: structs.DefaultResources(),
		LogConfig: structs.DefaultLogConfig(),
	})
	must.NoError(t, register(custom))
	stored, err = srv.State().JobByID(nil, custom.Namespace, custom.ID)
	must.NoError(t, err)
	must.Len(t, 2, stored.TaskGroups[0].Tasks)
	must.Nil(t, stored.TaskGroups[0].LookupTask("mtls-proxy-api"))
}

// TestMTLS_SignAppTaskInSidecarGroup checks the certificate of a task that is
// not an injected proxy, in a group with an app mode and a sidecar mode
// service (the inbound group of the region-link registry module): it gets
// the identity of the group and the DNS names of every mtls service of the
// group, like the injected Envoy task of the same group.
func TestMTLS_SignAppTaskInSidecarGroup(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	waitForMTLSRoot(t, srv)

	const proxyTask = "mtls-proxy-region-link-in"
	alloc, token := mtlsTestAlloc(t, srv, func(job *structs.Job) {
		tg := job.TaskGroups[0]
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
		tg.Tasks[0].Kind = structs.NewTaskKind("region-link", "inbound")
		tg.Tasks[0].Services = nil
		tg.Tasks = append(tg.Tasks, &structs.Task{
			Name: proxyTask, Driver: "docker", Kind: structs.NewTaskKind(structs.MTLSProxyPrefix, "region-link-in"),
			Lifecycle: &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart, Sidecar: true},
		})
	})
	proxyToken, _, err := srv.encrypter.SignClaims(alloc.ToTaskIdentityClaims(alloc.Job, proxyTask))
	must.NoError(t, err)

	sign := func(task, token string) *x509.Certificate {
		t.Helper()
		var reply structs.MTLSSignResponse
		must.NoError(t, srv.RPC("MTLS.SignCertificate", &structs.MTLSSignRequest{
			AllocID: alloc.ID, TaskName: task, IdentityToken: token, CSR: newTestCSR(t),
			WriteRequest: structs.WriteRequest{Region: "global"},
		}, &reply))
		return parsePEMCert(t, reply.CertPEM)
	}
	link := sign("web", token)
	proxy := sign(proxyTask, proxyToken)

	wantNames := []string{
		"region-link.service.default.norca",
		"region-link.service.default.global.norca",
		"region-link.service.norca",
		"region-link-in.service.default.norca",
		"region-link-in.service.default.global.norca",
		"region-link-in.service.norca",
	}
	must.SliceContainsAll(t, wantNames, link.DNSNames)
	must.SliceContainsAll(t, wantNames, proxy.DNSNames)
	// The client computes the same list to see when an in-place update
	// changes the names of the certificate (mtlsHook.Update).
	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	must.Eq(t, structs.MTLSGroupDNSNames(tg.MTLSServices(), alloc.Namespace, "global"), link.DNSNames)
	must.Eq(t, link.DNSNames, proxy.DNSNames)
	wantID := "spiffe://global.norca/ns/default/job/" + alloc.JobID + "/group/web"
	must.Eq(t, wantID, link.URIs[0].String())
	must.Eq(t, wantID, proxy.URIs[0].String())

	peer, err := mtlsBundle(t, mtlsRoots(t, srv)).Verify([]*x509.Certificate{link})
	must.NoError(t, err)
	must.SliceContainsAll(t, []string{"region-link", "region-link-in"}, peer.Services)
}
