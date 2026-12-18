// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// newLinkCATestServer starts a server whose CA loop has created the
// workload CA (so the keyring is ready) and then sleeps for an hour, so the
// tests drive the link CA maintenance themselves.
func newLinkCATestServer(t *testing.T, cb func(*Config)) *Server {
	t.Helper()
	srv, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.mtlsCAInterval = time.Hour
		if cb != nil {
			cb(c)
		}
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, srv.RPC)
	waitForMTLSRoot(t, srv)
	return srv
}

// linkCATestRoot is a link root and its key.
type linkCATestRoot struct {
	cert, key []byte
}

// newLinkCATestRoot creates a link root valid from now.
func newLinkCATestRoot(t *testing.T, now time.Time) *linkCATestRoot {
	t.Helper()
	cert, key, err := linkca.CreateRoot(now)
	must.NoError(t, err)
	return &linkCATestRoot{cert: cert, key: key}
}

// sign signs the intermediate of region for csr, valid from now.
func (r *linkCATestRoot) sign(t *testing.T, csr, region string, now time.Time) []byte {
	t.Helper()
	cert, err := linkca.SignIntermediate([]byte(csr), r.cert, r.key, region, now)
	must.NoError(t, err)
	return cert
}

func linkCARequest(srv *Server, token string) (*structs.MTLSLinkCACSRResponse, error) {
	return linkCARequestForce(srv, token, false)
}

func linkCARequestForce(srv *Server, token string, force bool) (*structs.MTLSLinkCACSRResponse, error) {
	var reply structs.MTLSLinkCACSRResponse
	err := srv.RPC("MTLS.LinkCARequest", &structs.MTLSLinkCACSRRequest{
		Force:        force,
		WriteRequest: structs.WriteRequest{Region: srv.Region(), AuthToken: token}}, &reply)
	return &reply, err
}

func linkCAInstall(srv *Server, token string, cert, root []byte) (*structs.GenericResponse, error) {
	return linkCAInstallOpts(srv, token, cert, root, false)
}

func linkCAInstallOpts(srv *Server, token string, cert, root []byte, replaceRoot bool) (*structs.GenericResponse, error) {
	var reply structs.GenericResponse
	err := srv.RPC("MTLS.LinkCAInstall", &structs.MTLSLinkCAInstallRequest{
		CertPEM: string(cert), RootPEM: string(root), ReplaceRoot: replaceRoot,
		WriteRequest: structs.WriteRequest{Region: srv.Region(), AuthToken: token}}, &reply)
	return &reply, err
}

func linkCATrust(srv *Server, token string, args structs.MTLSLinkCATrustRequest) (*structs.GenericResponse, error) {
	var reply structs.GenericResponse
	args.WriteRequest = structs.WriteRequest{Region: srv.Region(), AuthToken: token}
	err := srv.RPC("MTLS.LinkCATrust", &args, &reply)
	return &reply, err
}

func linkCAStatus(srv *Server, token string) (*structs.MTLSLinkCAStatusResponse, error) {
	var reply structs.MTLSLinkCAStatusResponse
	err := srv.RPC("MTLS.LinkCAStatus", &structs.MTLSLinkCAStatusRequest{
		QueryOptions: structs.QueryOptions{Region: srv.Region(), AuthToken: token}}, &reply)
	return &reply, err
}

// linkCARow returns the link CA row of the server's state.
func linkCARow(t *testing.T, srv *Server) *structs.MTLSLinkCA {
	t.Helper()
	row, err := srv.State().MTLSLinkCA(nil)
	must.NoError(t, err)
	must.NotNil(t, row)
	return row
}

func parseLinkCSR(t *testing.T, csrPEM string) *x509.CertificateRequest {
	t.Helper()
	block, _ := pem.Decode([]byte(csrPEM))
	must.NotNil(t, block)
	must.Eq(t, "CERTIFICATE REQUEST", block.Type)
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	must.NoError(t, err)
	must.NoError(t, csr.CheckSignature())
	return csr
}

// decryptLinkKey decrypts a key of the link CA row with the keyring and
// returns its public key.
func decryptLinkKey(t *testing.T, srv *Server, ciphertext []byte, keyID string) crypto.PublicKey {
	t.Helper()
	keyDER, err := srv.encrypter.Decrypt(ciphertext, keyID)
	must.NoError(t, err)
	key, err := x509.ParsePKCS8PrivateKey(keyDER)
	must.NoError(t, err)
	signer, ok := key.(crypto.Signer)
	must.True(t, ok)
	// The key is stored encrypted, never in the clear.
	must.False(t, bytes.Contains(ciphertext, keyDER))
	return signer.Public()
}

func samePublicKey(t *testing.T, a, b crypto.PublicKey) bool {
	t.Helper()
	eq, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	must.True(t, ok)
	return eq.Equal(b)
}

// rpcCode returns the HTTP code and the message of a coded RPC error.
func rpcCode(t *testing.T, err error) (int, string) {
	t.Helper()
	must.Error(t, err)
	code, msg, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprint(err))
	return code, msg
}

// TestMTLSLinkCA_RequestInstall checks the life of the link CA of a region:
// a request returns a CSR for <region>.link, a second request replaces the
// pending key, the intermediate of the pending key installs, the same install
// again changes nothing, and a renewal keeps the installed intermediate until
// the new one is installed.
func TestMTLSLinkCA_RequestInstall(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	fingerprint, err := linkca.RootFingerprint(root.cert)
	must.NoError(t, err)

	status, err := linkCAStatus(srv, "")
	must.NoError(t, err)
	must.Eq(t, "global.link", status.TrustDomain)
	must.False(t, status.Installed)
	must.False(t, status.Pending)

	// A request: a CSR for global.link; the key stays in the state,
	// encrypted with the active root key of the keyring.
	first, err := linkCARequest(srv, "")
	must.NoError(t, err)
	must.Positive(t, first.Index)
	firstCSR := parseLinkCSR(t, first.CSR)
	must.Eq(t, "global.link", firstCSR.Subject.CommonName)
	must.Len(t, 1, firstCSR.URIs)
	must.Eq(t, "spiffe://global.link", firstCSR.URIs[0].String())
	row := linkCARow(t, srv)
	keyMeta, err := srv.State().GetActiveRootKeyMeta(nil)
	must.NoError(t, err)
	must.Eq(t, keyMeta.KeyID, row.KeyID)
	must.Eq(t, first.CSR, row.PendingCSR)
	must.True(t, samePublicKey(t, firstCSR.PublicKey, decryptLinkKey(t, srv, row.PendingKey, row.KeyID)))
	status, err = linkCAStatus(srv, "")
	must.NoError(t, err)
	must.True(t, status.Pending)
	must.False(t, status.Installed)

	// A second request replaces the pending key: the intermediate of the
	// first one no longer installs.
	second, err := linkCARequest(srv, "")
	must.NoError(t, err)
	secondCSR := parseLinkCSR(t, second.CSR)
	must.False(t, samePublicKey(t, firstCSR.PublicKey, secondCSR.PublicKey))
	must.Eq(t, second.CSR, linkCARow(t, srv).PendingCSR)
	_, err = linkCAInstall(srv, "", root.sign(t, first.CSR, "global", now), root.cert)
	code, msg := rpcCode(t, err)
	must.Eq(t, http.StatusBadRequest, code)
	must.StrContains(t, msg, "the public key of the intermediate is not the key of the request")

	// The intermediate of the pending key installs.
	intermediate := root.sign(t, second.CSR, "global", now)
	installed, err := linkCAInstall(srv, "", intermediate, root.cert)
	must.NoError(t, err)
	must.Positive(t, installed.Index)
	cert := parsePEMCert(t, string(intermediate))
	status, err = linkCAStatus(srv, "")
	must.NoError(t, err)
	must.True(t, status.Installed)
	must.False(t, status.Pending)
	must.Eq(t, "global.link", status.TrustDomain)
	must.Eq(t, fingerprint, status.RootFingerprint)
	must.True(t, cert.NotAfter.Equal(status.NotAfter), must.Sprintf("%s != %s", cert.NotAfter, status.NotAfter))
	must.True(t, cert.NotBefore.Equal(status.NotBefore), must.Sprintf("%s != %s", cert.NotBefore, status.NotBefore))
	row = linkCARow(t, srv)
	must.Eq(t, "", row.PendingCSR)
	must.Nil(t, row.PendingKey)
	must.Eq(t, fingerprint, row.RootFingerprint)
	must.True(t, samePublicKey(t, cert.PublicKey, decryptLinkKey(t, srv, row.SigningKey, row.KeyID)))

	// The same install again (the deployer runs it on every pass) changes
	// nothing.
	again, err := linkCAInstall(srv, "", intermediate, root.cert)
	must.NoError(t, err)
	must.Eq(t, row.ModifyIndex, again.Index)
	must.Eq(t, row.ModifyIndex, linkCARow(t, srv).ModifyIndex)

	// A renewal: the new request keeps the installed intermediate, which
	// serves until the new one is installed.
	renewal, err := linkCARequest(srv, "")
	must.NoError(t, err)
	status, err = linkCAStatus(srv, "")
	must.NoError(t, err)
	must.True(t, status.Installed)
	must.True(t, status.Pending)
	row = linkCARow(t, srv)
	must.Eq(t, string(intermediate), row.CertPEM)
	must.True(t, samePublicKey(t, cert.PublicKey, decryptLinkKey(t, srv, row.SigningKey, row.KeyID)))

	renewed := root.sign(t, renewal.CSR, "global", time.Now())
	_, err = linkCAInstall(srv, "", renewed, root.cert)
	must.NoError(t, err)
	row = linkCARow(t, srv)
	must.Eq(t, string(renewed), row.CertPEM)
	must.Eq(t, "", row.PendingCSR)
	must.True(t, samePublicKey(t, parseLinkCSR(t, renewal.CSR).PublicKey, decryptLinkKey(t, srv, row.SigningKey, row.KeyID)))
	status, err = linkCAStatus(srv, "")
	must.NoError(t, err)
	must.True(t, parsePEMCert(t, string(renewed)).NotAfter.Equal(status.NotAfter))
	must.True(t, parsePEMCert(t, string(renewed)).NotBefore.Equal(status.NotBefore))
}

// TestMTLSLinkCA_InstallRefused checks that an install is refused, with a
// message naming the check, when no request is pending, the intermediate
// carries another key, chains to another root, or carries the constraint of
// another region; the pending request stays.
func TestMTLSLinkCA_InstallRefused(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	other := newLinkCATestRoot(t, now)

	refused := func(cert, rootPEM []byte, want string) {
		t.Helper()
		_, err := linkCAInstall(srv, "", cert, rootPEM)
		code, msg := rpcCode(t, err)
		must.Eq(t, http.StatusBadRequest, code, must.Sprint(msg))
		must.StrContains(t, msg, want)
	}

	// No request is pending.
	refused(root.sign(t, newTestCSR(t), "global", now), root.cert, "no link CA request is pending")

	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	refused(root.sign(t, newTestCSR(t), "global", now), root.cert,
		"the public key of the intermediate is not the key of the request")
	refused(other.sign(t, req.CSR, "global", now), root.cert,
		"the intermediate does not chain to the link root")
	refused(root.sign(t, req.CSR, "other", now), root.cert,
		`name constraint: the intermediate must permit exactly the URI domain "global.link"`)
	refused([]byte("not a certificate"), root.cert, "intermediate must be one PEM encoded CERTIFICATE")

	status, err := linkCAStatus(srv, "")
	must.NoError(t, err)
	must.False(t, status.Installed)
	must.True(t, status.Pending)
	must.Eq(t, req.CSR, linkCARow(t, srv).PendingCSR)
}

// TestMTLSLinkCA_RegionNameRefused checks that a region whose name is not one
// DNS label of letters, digits and "-" can't request a link CA.
func TestMTLSLinkCA_RegionNameRefused(t *testing.T) {
	ci.Parallel(t)

	for _, region := range []string{"eu.west", "us_east"} {
		t.Run(region, func(t *testing.T) {
			ci.Parallel(t)
			srv := newLinkCATestServer(t, func(c *Config) { c.Region = region })

			_, err := linkCARequest(srv, "")
			code, msg := rpcCode(t, err)
			must.Eq(t, http.StatusBadRequest, code)
			must.StrContains(t, msg, `the region name must be one DNS label of letters, digits and "-" to use region links`)
			must.StrContains(t, msg, region)

			row, err := srv.State().MTLSLinkCA(nil)
			must.NoError(t, err)
			must.Nil(t, row)
			status, err := linkCAStatus(srv, "")
			must.NoError(t, err)
			must.Eq(t, "", status.TrustDomain)
			must.False(t, status.Installed)
		})
	}
}

// TestMTLSLinkCA_ACL checks that a request and an install need operator
// write, and the status operator read.
func TestMTLSLinkCA_ACL(t *testing.T) {
	ci.Parallel(t)

	srv, mgmt, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.mtlsCAInterval = time.Hour
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	waitForMTLSRoot(t, srv)
	opRead := mock.CreatePolicyAndToken(t, srv.State(), 1001, "operator-read", `operator { policy = "read" }`)
	opWrite := mock.CreatePolicyAndToken(t, srv.State(), 1002, "operator-write", `operator { policy = "write" }`)
	nsWrite := mock.CreatePolicyAndToken(t, srv.State(), 1003, "ns-write", mock.NamespacePolicy("*", "write", nil))
	now := time.Now()
	root := newLinkCATestRoot(t, now)

	denied := func(err error) {
		t.Helper()
		must.EqError(t, err, structs.ErrPermissionDenied.Error())
	}

	for _, token := range []string{"", nsWrite.SecretID, opRead.SecretID} {
		_, err := linkCARequest(srv, token)
		denied(err)
		_, err = linkCAInstall(srv, token, root.cert, root.cert)
		denied(err)
	}
	for _, token := range []string{"", nsWrite.SecretID} {
		_, err := linkCAStatus(srv, token)
		denied(err)
	}

	req, err := linkCARequest(srv, opWrite.SecretID)
	must.NoError(t, err)
	_, err = linkCAInstall(srv, opWrite.SecretID, root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	for _, token := range []string{opRead.SecretID, opWrite.SecretID, mgmt.SecretID} {
		status, err := linkCAStatus(srv, token)
		must.NoError(t, err)
		must.True(t, status.Installed)
	}
	_, err = linkCARequest(srv, mgmt.SecretID)
	must.NoError(t, err)
}

// nextLinkCAEvent returns the next event of the MTLSLinkCA topic.
func nextLinkCAEvent(t *testing.T, sub *stream.Subscription) structs.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		must.NoError(t, err)
		for _, e := range events.Events {
			if e.Topic == structs.TopicMTLSLinkCA {
				return e
			}
		}
	}
}

// TestMTLSLinkCA_Events checks that a request and an install each publish an
// event on the MTLSLinkCA topic, and that no payload carries a key.
func TestMTLSLinkCA_Events(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)

	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicMTLSLinkCA: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	noKey := func(e structs.Event) *structs.MTLSLinkCA {
		t.Helper()
		payload, ok := e.Payload.(*structs.MTLSLinkCAEvent)
		must.True(t, ok, must.Sprintf("%T", e.Payload))
		must.Nil(t, payload.LinkCA.PendingKey)
		must.Nil(t, payload.LinkCA.SigningKey)
		must.Eq(t, "", payload.LinkCA.KeyID)
		buf, err := json.Marshal(e)
		must.NoError(t, err)
		must.StrNotContains(t, string(buf), "PRIVATE KEY")
		row := linkCARow(t, srv)
		for _, key := range [][]byte{row.PendingKey, row.SigningKey} {
			if len(key) > 0 {
				encoded, err := json.Marshal(key)
				must.NoError(t, err)
				must.StrNotContains(t, string(buf), strings.Trim(string(encoded), `"`))
			}
		}
		return payload.LinkCA
	}

	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	e := nextLinkCAEvent(t, sub)
	must.Eq(t, structs.TypeMTLSLinkCARequested, e.Type)
	must.Eq(t, "global.link", e.Key)
	must.Eq(t, req.Index, e.Index)
	must.Eq(t, req.CSR, noKey(e).PendingCSR)

	installed, err := linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	e = nextLinkCAEvent(t, sub)
	must.Eq(t, structs.TypeMTLSLinkCAInstalled, e.Type)
	must.Eq(t, installed.Index, e.Index)
	got := noKey(e)
	must.NotEq(t, "", got.CertPEM)
	must.Eq(t, "", got.PendingCSR)
}

// mtlsRootsAfter reads MTLS.Roots with a blocking query after minIndex.
func mtlsRootsAfter(srv *Server, minIndex uint64) (*structs.MTLSRootsResponse, error) {
	var reply structs.MTLSRootsResponse
	err := srv.RPC("MTLS.Roots", &structs.MTLSRootsRequest{QueryOptions: structs.QueryOptions{
		Region: srv.Region(), MinQueryIndex: minIndex, MaxQueryTime: 5 * time.Second,
	}}, &reply)
	return &reply, err
}

// TestMTLSLinkCA_RootsCarryLinkBundle checks that MTLS.Roots carries the link
// bundle of the region, the link root, and that its blocking query returns
// when the link CA changes, so the clients rewrite link-bundle.pem of
// running tasks. A row of another trust domain gives no link bundle.
func TestMTLSLinkCA_RootsCarryLinkBundle(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)

	before := mtlsRoots(t, srv)
	must.Eq(t, "", before.LinkBundlePEM)

	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	// A request changes the index; the bundle stays empty.
	pending, err := mtlsRootsAfter(srv, before.Index)
	must.NoError(t, err)
	must.Greater(t, before.Index, pending.Index)
	must.Eq(t, "", pending.LinkBundlePEM)

	type result struct {
		reply *structs.MTLSRootsResponse
		err   error
	}
	done := make(chan result, 1)
	go func() {
		reply, err := mtlsRootsAfter(srv, pending.Index)
		done <- result{reply, err}
	}()
	installed, err := linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	select {
	case res := <-done:
		must.NoError(t, res.err)
		got := res.reply
		must.Eq(t, normalizeLinkPEM(string(root.cert)), got.LinkBundlePEM)
		must.Eq(t, installed.Index, got.Index)
		must.SliceNotEmpty(t, got.Roots)
	case <-time.After(10 * time.Second):
		t.Fatal("the blocking query did not return after the install")
	}

	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) { row.TrustDomain = "other.link" })
	must.Eq(t, "", mtlsRoots(t, srv).LinkBundlePEM)
}

// TestMTLSLinkCA_Snapshot checks that a snapshot keeps the link CA row, with
// its keys still encrypted.
func TestMTLSLinkCA_Snapshot(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)

	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	_, err = linkCARequest(srv, "")
	must.NoError(t, err)
	want := linkCARow(t, srv)
	must.SliceNotEmpty(t, want.PendingKey)
	must.SliceNotEmpty(t, want.SigningKey)

	restored, err := testSnapshotRestore(t, srv.fsm).State().MTLSLinkCA(nil)
	must.NoError(t, err)
	must.Eq(t, want, restored)
	// The keys are restored encrypted, and decrypt with the keyring.
	must.True(t, samePublicKey(t, parseLinkCSR(t, restored.PendingCSR).PublicKey,
		decryptLinkKey(t, srv, restored.PendingKey, restored.KeyID)))
	must.True(t, samePublicKey(t, parsePEMCert(t, restored.CertPEM).PublicKey,
		decryptLinkKey(t, srv, restored.SigningKey, restored.KeyID)))
}

// TestMTLSLinkCA_RewrapOnRootKeyRotation checks that a rotation of the root
// key of the keyring has the CA loop encrypt the keys of the link CA with the
// new root key, so the old one can be removed.
func TestMTLSLinkCA_RewrapOnRootKeyRotation(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)

	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	_, err = linkCARequest(srv, "")
	must.NoError(t, err)
	before := linkCARow(t, srv)

	write := structs.WriteRequest{Region: "global"}
	var keyResp structs.KeyringRotateRootKeyResponse
	must.NoError(t, srv.RPC("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{WriteRequest: write}, &keyResp))
	newKey := keyResp.Key.KeyID
	must.NotEq(t, before.KeyID, newKey)

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			inUse, err := srv.State().IsRootKeyMetaInUse(before.KeyID)
			must.NoError(t, err)
			return !inUse && linkCARow(t, srv).KeyID == newKey
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	after := linkCARow(t, srv)
	must.Eq(t, before.CertPEM, after.CertPEM)
	must.Eq(t, before.PendingCSR, after.PendingCSR)
	must.True(t, samePublicKey(t, decryptLinkKey(t, srv, before.SigningKey, before.KeyID),
		decryptLinkKey(t, srv, after.SigningKey, after.KeyID)))
	must.True(t, samePublicKey(t, decryptLinkKey(t, srv, before.PendingKey, before.KeyID),
		decryptLinkKey(t, srv, after.PendingKey, after.KeyID)))
	must.NoError(t, srv.RPC("Keyring.Delete", &structs.KeyringDeleteRootKeyRequest{
		KeyID: before.KeyID, WriteRequest: write,
	}, &structs.KeyringDeleteRootKeyResponse{}))
}

// linkWarnings counts the log lines that contain match, by default the
// expiry warning of the link CA.
type linkWarnings struct {
	match string

	l     sync.Mutex
	count int
}

func (w *linkWarnings) Write(p []byte) (int, error) {
	w.l.Lock()
	defer w.l.Unlock()
	match := w.match
	if match == "" {
		match = "less than a third of the lifetime of the link CA"
	}
	w.count += strings.Count(string(p), match)
	return len(p), nil
}

func (w *linkWarnings) n() int {
	w.l.Lock()
	defer w.l.Unlock()
	return w.count
}

// newLinkCAMaintainer returns a CA of srv of its own that logs to w, for
// the tests that drive the link CA maintenance with their own clock: the CA
// loop of srv (which may still run its first pass) neither counts in w nor
// shares its record of the last warning.
func newLinkCAMaintainer(srv *Server, w *linkWarnings) *mtlsCA {
	return newMTLSCA(srv, hclog.New(&hclog.LoggerOptions{Level: hclog.Warn, Output: w}))
}

// clearGauge removes a gauge from the sink, so the next check sees whether
// it was set again.
func clearGauge(g *gaugeSink, key string) {
	g.l.Lock()
	defer g.l.Unlock()
	delete(g.gauges, key)
}

// useLinkGaugeSink replaces the global metrics sink for the test.
func useLinkGaugeSink(t *testing.T) *gaugeSink {
	t.Helper()
	sink := &gaugeSink{}
	conf := metrics.DefaultConfig("")
	conf.EnableHostname = false
	conf.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(conf, sink)
	must.NoError(t, err)
	t.Cleanup(metrics.Shutdown)
	return sink
}

const linkExpiryGaugeKey = "server.mtls.link_ca.expiry_seconds"

// linkGaugeNear checks that the gauge of the link CA is within an hour of
// left.
func linkGaugeNear(t *testing.T, sink *gaugeSink, left time.Duration) {
	t.Helper()
	v, ok := sink.gauge(linkExpiryGaugeKey)
	must.True(t, ok)
	must.Less(t, float32(time.Hour.Seconds()), float32(left.Seconds())-v)
	must.Less(t, float32(time.Hour.Seconds()), v-float32(left.Seconds()))
}

// TestMTLSLinkCA_ExpiryWarning checks the maintenance of the link CA in the
// CA loop: it sets the gauge of the time left of the intermediate at every
// pass, and while less than a third of its lifetime is left it warns at most
// once an hour, and at the first pass after gaining the leadership. The
// clock is the time the test passes to the maintenance.
func TestMTLSLinkCA_ExpiryWarning(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := useLinkGaugeSink(t)
	warnings := &linkWarnings{}
	srv := newLinkCATestServer(t, nil)
	ca := newLinkCAMaintainer(srv, warnings)

	// Nothing installed: the gauge is 0, also over a value a former
	// intermediate left, and no warning.
	metrics.SetGauge(mtlsLinkCAExpiryGauge, 42)
	must.NoError(t, ca.maintainLinkCA(time.Now()))
	v, ok := sink.gauge(linkExpiryGaugeKey)
	must.True(t, ok)
	must.Zero(t, v)
	must.Zero(t, warnings.n())

	// An intermediate signed a year and a half ago, valid for two years:
	// a quarter of its lifetime is left.
	now := time.Now()
	root := newLinkCATestRoot(t, now.AddDate(-2, 0, 0))
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	old := root.sign(t, req.CSR, "global", now.AddDate(-1, -6, 0))
	_, err = linkCAInstall(srv, "", old, root.cert)
	must.NoError(t, err)
	notAfter := parsePEMCert(t, string(old)).NotAfter

	passes := []struct {
		name     string
		at       time.Duration
		newLead  bool
		warnings int
	}{
		{name: "first pass warns", at: 0, warnings: 1},
		{name: "a minute later", at: time.Minute, warnings: 1},
		{name: "a retry two seconds later", at: time.Minute + 2*time.Second, warnings: 1},
		{name: "just under an hour", at: 59 * time.Minute, warnings: 1},
		{name: "an hour later warns again", at: time.Hour, warnings: 2},
		{name: "a minute after that", at: time.Hour + time.Minute, warnings: 2},
		{name: "a new leader warns at once", at: time.Hour + 2*time.Minute, newLead: true, warnings: 3},
	}
	for _, pass := range passes {
		if pass.newLead {
			ca.resetLinkCAWarning()
		}
		at := now.Add(pass.at)
		clearGauge(sink, linkExpiryGaugeKey)
		must.NoError(t, ca.maintainLinkCA(at), must.Sprint(pass.name))
		linkGaugeNear(t, sink, notAfter.Sub(at))
		must.Eq(t, pass.warnings, warnings.n(), must.Sprint(pass.name))
	}

	// A renewed intermediate: the gauge shows two years, no new warning
	// even when one would be due.
	renewal, err := linkCARequest(srv, "")
	must.NoError(t, err)
	fresh := root.sign(t, renewal.CSR, "global", now)
	_, err = linkCAInstall(srv, "", fresh, root.cert)
	must.NoError(t, err)
	must.NoError(t, ca.maintainLinkCA(now.Add(3*time.Hour)))
	v, _ = sink.gauge(linkExpiryGaugeKey)
	must.Greater(t, float32((365 * 24 * time.Hour).Seconds()), v)
	must.Eq(t, 3, warnings.n())
}

// TestMTLSLinkCA_GaugeZeroWithoutUsableIntermediate checks that the gauge of
// the time left drops to 0 once the installed intermediate is of another
// trust domain (a snapshot of another region was restored), and again shows
// the time left once a new intermediate of the region is installed.
func TestMTLSLinkCA_GaugeZeroWithoutUsableIntermediate(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := useLinkGaugeSink(t)
	srv := newLinkCATestServer(t, nil)
	ca := newLinkCAMaintainer(srv, &linkWarnings{})
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	must.NoError(t, ca.maintainLinkCA(now))
	v, _ := sink.gauge(linkExpiryGaugeKey)
	must.Positive(t, v)

	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) { row.TrustDomain = "us-east.link" })
	must.NoError(t, ca.maintainLinkCA(now))
	v, ok := sink.gauge(linkExpiryGaugeKey)
	must.True(t, ok)
	must.Zero(t, v)

	renewal, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, renewal.CSR, "global", now), root.cert)
	must.NoError(t, err)
	must.NoError(t, ca.maintainLinkCA(now))
	v, _ = sink.gauge(linkExpiryGaugeKey)
	must.Positive(t, v)
}

// TestMTLSLinkCA_RequestDropsUndecryptableIntermediate checks a link CA whose
// installed key can't be decrypted, as after the restore of a snapshot
// without the root key that encrypted it: the CA loop fails and says what
// replaces the key, a new request drops the installed intermediate (and
// publishes it as a request), and the intermediate the same link root signs
// for the new key installs.
func TestMTLSLinkCA_RequestDropsUndecryptableIntermediate(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	ca := newLinkCAMaintainer(srv, &linkWarnings{})
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) { row.KeyID = "lost-root-key" })

	fingerprint := linkCARow(t, srv).RootFingerprint
	err = ca.maintainLinkCA(now)
	must.ErrorContains(t, err, `no such key "lost-root-key" in keyring`)
	must.ErrorContains(t, err, "request a new link CA intermediate (norca mtls link-ca request")

	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicMTLSLinkCA: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	renewal, err := linkCARequest(srv, "")
	must.NoError(t, err)
	must.True(t, renewal.DroppedIntermediate)
	// The subscription replays the buffered events of the setup first.
	e := nextLinkCAEvent(t, sub)
	for e.Index < renewal.Index {
		e = nextLinkCAEvent(t, sub)
	}
	must.Eq(t, structs.TypeMTLSLinkCARequested, e.Type)
	must.Eq(t, renewal.Index, e.Index)
	payload, ok := e.Payload.(*structs.MTLSLinkCAEvent)
	must.True(t, ok, must.Sprintf("%T", e.Payload))
	must.Eq(t, "", payload.LinkCA.CertPEM)
	must.Eq(t, renewal.CSR, payload.LinkCA.PendingCSR)

	// The link root of the region stays named, so the deployer never makes
	// a new one for the region.
	row := linkCARow(t, srv)
	must.False(t, row.IsInstalled())
	must.Nil(t, row.SigningKey)
	must.Eq(t, normalizeLinkPEM(string(root.cert)), row.RootPEM)
	must.Eq(t, fingerprint, row.RootFingerprint)
	must.True(t, row.IsPending())
	keyMeta, err := srv.State().GetActiveRootKeyMeta(nil)
	must.NoError(t, err)
	must.Eq(t, keyMeta.KeyID, row.KeyID)
	must.NoError(t, ca.maintainLinkCA(now))
	status, err := linkCAStatus(srv, "")
	must.NoError(t, err)
	must.False(t, status.Installed)
	must.True(t, status.Pending)
	must.Eq(t, fingerprint, status.RootFingerprint)

	// The same link root signs the intermediate of the new key.
	_, err = linkCAInstall(srv, "", root.sign(t, renewal.CSR, "global", now), root.cert)
	must.NoError(t, err)
	status, err = linkCAStatus(srv, "")
	must.NoError(t, err)
	must.True(t, status.Installed)
	row = linkCARow(t, srv)
	must.True(t, samePublicKey(t, parseLinkCSR(t, renewal.CSR).PublicKey,
		decryptLinkKey(t, srv, row.SigningKey, row.KeyID)))
	must.NoError(t, ca.maintainLinkCA(now))
}

// TestMTLSLinkCA_RequestWaitsForUnloadedRootKey checks a link CA whose keys
// are encrypted with a root key the state holds but the keyring of this
// server doesn't hold yet (not replicated yet to a new leader, or still
// wrapped by a seal): a request fails as not ready (503, the deployer tries
// again) and changes nothing, no event either. Once the state no longer holds
// the root key, the key is lost and a request drops the intermediate.
func TestMTLSLinkCA_RequestWaitsForUnloadedRootKey(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)

	meta := structs.NewRootKeyMeta()
	_, _, err = srv.raftApply(structs.RootKeyMetaUpsertRequestType, &structs.KeyringUpdateRootKeyMetaRequest{
		RootKeyMeta: meta, WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) { row.KeyID = meta.KeyID })
	before := linkCARow(t, srv)

	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicMTLSLinkCA: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	notLoaded := fmt.Sprintf("the root key %s of the link CA is not loaded on this server yet", meta.KeyID)
	requestWaits := func(name string) {
		t.Helper()
		_, err := linkCARequest(srv, "")
		code, msg := rpcCode(t, err)
		must.Eq(t, http.StatusServiceUnavailable, code, must.Sprint(name))
		must.StrContains(t, msg, notLoaded, must.Sprint(name))
		must.Eq(t, before, linkCARow(t, srv), must.Sprint(name))
	}

	// The key is still wrapped by a seal on this unsealed server.
	srv.encrypter.lock.Lock()
	srv.encrypter.sealedKeys[meta.KeyID] = &structs.KeyEncryptionKeyWrapper{Meta: meta}
	srv.encrypter.lock.Unlock()
	requestWaits("wrapped by a seal")

	// The key is not replicated yet.
	srv.encrypter.lock.Lock()
	delete(srv.encrypter.sealedKeys, meta.KeyID)
	srv.encrypter.lock.Unlock()
	requestWaits("not replicated yet")

	// The state no longer holds the root key: the key is lost.
	_, _, err = srv.raftApply(structs.RootKeyMetaDeleteRequestType, &structs.KeyringDeleteRootKeyRequest{
		KeyID: meta.KeyID, WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)
	renewal, err := linkCARequest(srv, "")
	must.NoError(t, err)
	row := linkCARow(t, srv)
	must.False(t, row.IsInstalled())
	must.True(t, row.IsPending())

	// The first event after the setup is the one of the request that
	// dropped the intermediate: the requests that waited published none.
	e := nextLinkCAEvent(t, sub)
	for e.Index <= before.ModifyIndex {
		e = nextLinkCAEvent(t, sub)
	}
	must.Eq(t, structs.TypeMTLSLinkCARequested, e.Type)
	must.Eq(t, renewal.Index, e.Index)
}

// TestMTLSLinkCA_ForcedRequestRecoversLostRootKey checks the recovery of a
// link CA whose keys are encrypted with a root key the state lists but no
// keyring holds (a restore kept the meta of the key and lost the key on
// every server). A forced request keeps an intermediate whose key decrypts.
// Once the key is lost, the CA loop fails and the keyring refuses to remove
// the root key, both naming the forced request; a plain request waits
// (503); a forced one drops the intermediate, keeps the link root of the
// region and publishes the request. The intermediate the same link root
// signs installs, and the root key can be removed.
func TestMTLSLinkCA_ForcedRequestRecoversLostRootKey(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	ca := newLinkCAMaintainer(srv, &linkWarnings{})
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	fingerprint := linkCARow(t, srv).RootFingerprint

	healthy, err := linkCARequestForce(srv, "", true)
	must.NoError(t, err)
	must.False(t, healthy.DroppedIntermediate)
	must.True(t, linkCARow(t, srv).IsInstalled())

	lost := addLostRootKey(t, srv)
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) { row.KeyID = lost.KeyID })

	err = ca.maintainLinkCA(now)
	must.ErrorIs(t, err, errKeyNotLoaded)
	must.ErrorContains(t, err, "-force")

	code, msg := rpcCode(t, deleteRootKey(srv, lost.KeyID))
	must.Eq(t, http.StatusConflict, code)
	must.StrContains(t, msg, "norca mtls link-ca request -force")

	_, err = linkCARequest(srv, "")
	code, msg = rpcCode(t, err)
	must.Eq(t, http.StatusServiceUnavailable, code)
	must.StrContains(t, msg, "norca mtls link-ca request -force")
	must.True(t, linkCARow(t, srv).IsInstalled())

	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicMTLSLinkCA: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	forced, err := linkCARequestForce(srv, "", true)
	must.NoError(t, err)
	must.True(t, forced.DroppedIntermediate)
	// The subscription replays the buffered events of the setup first.
	e := nextLinkCAEvent(t, sub)
	for e.Index < forced.Index {
		e = nextLinkCAEvent(t, sub)
	}
	must.Eq(t, structs.TypeMTLSLinkCARequested, e.Type)
	must.Eq(t, forced.Index, e.Index)
	payload, ok := e.Payload.(*structs.MTLSLinkCAEvent)
	must.True(t, ok, must.Sprintf("%T", e.Payload))
	must.Eq(t, "", payload.LinkCA.CertPEM)
	must.Eq(t, fingerprint, payload.LinkCA.RootFingerprint)
	must.Eq(t, forced.CSR, payload.LinkCA.PendingCSR)

	row := linkCARow(t, srv)
	must.False(t, row.IsInstalled())
	must.True(t, row.IsPending())
	must.Eq(t, fingerprint, row.RootFingerprint)
	keyMeta, err := srv.State().GetActiveRootKeyMeta(nil)
	must.NoError(t, err)
	must.Eq(t, keyMeta.KeyID, row.KeyID)
	must.NoError(t, ca.maintainLinkCA(now))
	status, err := linkCAStatus(srv, "")
	must.NoError(t, err)
	must.False(t, status.Installed)
	must.Eq(t, fingerprint, status.RootFingerprint)

	_, err = linkCAInstall(srv, "", root.sign(t, forced.CSR, "global", now), root.cert)
	must.NoError(t, err)
	status, err = linkCAStatus(srv, "")
	must.NoError(t, err)
	must.True(t, status.Installed)
	must.Eq(t, fingerprint, status.RootFingerprint)

	// Nothing uses the lost root key any more.
	must.NoError(t, deleteRootKey(srv, lost.KeyID))
}

// TestMTLSLinkCA_MaintenanceFailureWarningRateLimited checks that a failure
// of the link CA maintenance, which the CA loop retries every few seconds,
// warns at most once an hour and at the first failure after gaining the
// leadership, apart from the expiry warning; a CA that is not ready never
// warns, but a failure joined with a not ready error does.
func TestMTLSLinkCA_MaintenanceFailureWarningRateLimited(t *testing.T) {
	ci.Parallel(t)
	warnings := &linkWarnings{match: "link CA maintenance failed"}
	srv := newLinkCATestServer(t, nil)
	ca := newLinkCAMaintainer(srv, warnings)
	now := time.Now()
	failed := errors.New("failed to decrypt a key of the link CA")
	notReady := fmt.Errorf("%w: test", errMTLSNotReady)

	passes := []struct {
		name     string
		at       time.Duration
		err      error
		newLead  bool
		warnings int
	}{
		{name: "first failure warns", at: 0, err: failed, warnings: 1},
		{name: "a retry two seconds later", at: 2 * time.Second, err: failed, warnings: 1},
		{name: "just under an hour", at: 59 * time.Minute, err: failed, warnings: 1},
		{name: "an hour later warns again", at: time.Hour, err: failed, warnings: 2},
		{name: "not ready never warns", at: time.Hour + time.Second, err: notReady, warnings: 2},
		{name: "joined not ready never warns", at: time.Hour + time.Second, err: errors.Join(notReady, notReady), warnings: 2},
		{name: "a retry after that", at: time.Hour + 2*time.Second, err: failed, warnings: 2},
		{name: "a new leader warns at once", at: time.Hour + 4*time.Second, err: failed, newLead: true, warnings: 3},
		{name: "a failure joined with not ready warns", at: time.Hour + 4*time.Second, err: errors.Join(failed, notReady),
			newLead: true, warnings: 4},
		{name: "not ready joined with a failure warns", at: time.Hour + 4*time.Second, err: errors.Join(notReady, failed),
			newLead: true, warnings: 5},
	}
	for _, pass := range passes {
		if pass.newLead {
			ca.resetLinkCAWarning()
		}
		ca.logLinkMaintenanceError(pass.err, now.Add(pass.at))
		must.Eq(t, pass.warnings, warnings.n(), must.Sprint(pass.name))
	}

	// The failures leave the expiry warning due.
	ca.linkLock.Lock()
	defer ca.linkLock.Unlock()
	must.True(t, ca.linkWarnDue(&ca.linkWarnedAt, now.Add(time.Hour+5*time.Second)))
}

// TestMTLSLinkCA_GaugeClearedOnStop checks that the CA loop of a server that
// loses the leadership sets the time left of the link CA to 0: only the
// leader shows it.
func TestMTLSLinkCA_GaugeClearedOnStop(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := useLinkGaugeSink(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	must.NoError(t, srv.mtls.maintainLinkCA(now))
	v, _ := sink.gauge(linkExpiryGaugeKey)
	must.Positive(t, v)

	stopCh := make(chan struct{})
	close(stopCh)
	srv.runMTLSCA(stopCh)
	v, _ = sink.gauge(linkExpiryGaugeKey)
	must.Zero(t, v)
}

// writeLinkCARow replaces the link CA row through Raft, for states the RPCs
// never write (a broken certificate, another trust domain).
func writeLinkCARow(t *testing.T, srv *Server, edit func(*structs.MTLSLinkCA)) {
	t.Helper()
	row := linkCARow(t, srv)
	next := row.Copy()
	edit(next)
	_, _, err := srv.raftApply(structs.MTLSLinkCAInstallRequestType,
		&structs.MTLSLinkCAUpsertRequest{LinkCA: next, CheckIndex: row.ModifyIndex})
	must.NoError(t, err)
}

// TestMTLSLinkCA_RewrapDespiteBrokenIntermediate checks that the keys of the
// link CA are encrypted with the new root key after a rotation even if the
// installed intermediate can't be parsed, so the old root key can be
// removed.
func TestMTLSLinkCA_RewrapDespiteBrokenIntermediate(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	_, err = linkCAInstall(srv, "", root.sign(t, req.CSR, "global", now), root.cert)
	must.NoError(t, err)
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) {
		row.CertPEM = "-----BEGIN CERTIFICATE-----\nbm90IGEgY2VydGlmaWNhdGU=\n-----END CERTIFICATE-----\n"
	})
	before := linkCARow(t, srv)

	var keyResp structs.KeyringRotateRootKeyResponse
	must.NoError(t, srv.RPC("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &keyResp))
	newKey := keyResp.Key.KeyID

	err = srv.mtls.maintainLinkCA(time.Now())
	must.ErrorContains(t, err, "the installed link CA intermediate is invalid")
	// The CA loop, woken by the rotation, re-encrypts the key of the
	// workload CA and (also failing its check) the keys of the link CA.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			inUse, err := srv.State().IsRootKeyMetaInUse(before.KeyID)
			must.NoError(t, err)
			return !inUse && linkCARow(t, srv).KeyID == newKey
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(50*time.Millisecond),
	))
}

// TestMTLSLinkCA_OtherTrustDomain checks a row whose installed intermediate
// is of another trust domain than the region's, as after the restore of a
// snapshot of another region: the status reports it as not installed, the
// install of the same intermediate is not taken as done, the CA loop warns
// about it, and a new request drops it.
func TestMTLSLinkCA_OtherTrustDomain(t *testing.T) {
	ci.Parallel(t)
	warnings := &linkWarnings{match: "the installed link CA intermediate is not used"}
	srv := newLinkCATestServer(t, nil)
	ca := newLinkCAMaintainer(srv, warnings)
	now := time.Now()
	root := newLinkCATestRoot(t, now)
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	other := root.sign(t, req.CSR, "global", now)
	_, err = linkCAInstall(srv, "", other, root.cert)
	must.NoError(t, err)
	writeLinkCARow(t, srv, func(row *structs.MTLSLinkCA) { row.TrustDomain = "us-east.link" })

	status, err := linkCAStatus(srv, "")
	must.NoError(t, err)
	must.Eq(t, "global.link", status.TrustDomain)
	must.False(t, status.Installed)
	must.Eq(t, time.Time{}, status.NotAfter)
	must.Eq(t, time.Time{}, status.NotBefore)
	must.Eq(t, "", status.RootFingerprint)

	_, err = linkCAInstall(srv, "", other, root.cert)
	code, msg := rpcCode(t, err)
	must.Eq(t, http.StatusBadRequest, code)
	must.StrContains(t, msg, "no link CA request is pending")

	must.NoError(t, ca.maintainLinkCA(now))
	must.NoError(t, ca.maintainLinkCA(now.Add(time.Minute)))
	must.Eq(t, 1, warnings.n())

	_, err = linkCARequest(srv, "")
	must.NoError(t, err)
	row := linkCARow(t, srv)
	must.Eq(t, "global.link", row.TrustDomain)
	must.False(t, row.IsInstalled())
	must.Nil(t, row.SigningKey)
	must.True(t, row.IsPending())
}

func TestMTLSLinkCAInstalledFor(t *testing.T) {
	ci.Parallel(t)
	installed := &structs.MTLSLinkCA{TrustDomain: "us-east.link", CertPEM: "cert"}
	cases := []struct {
		name   string
		linkCA *structs.MTLSLinkCA
		region string
		err    string
	}{
		{name: "no row", region: "us-east", err: "no link CA intermediate is installed"},
		{name: "only pending", linkCA: &structs.MTLSLinkCA{TrustDomain: "us-east.link", PendingCSR: "csr"},
			region: "us-east", err: "no link CA intermediate is installed"},
		{name: "region of the intermediate", linkCA: installed, region: "us-east"},
		{name: "upper case region", linkCA: installed, region: "US-East"},
		{name: "other region", linkCA: installed, region: "eu-west",
			err: `the installed link CA intermediate is of the trust domain "us-east.link", the region's is "eu-west.link"`},
		{name: "region without a trust domain", linkCA: installed, region: "us.east",
			err: "the region has no link trust domain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := mtlsLinkCAInstalledFor(tc.linkCA, tc.region)
			if tc.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.err)
		})
	}
}

// TestMTLSLinkCA_ConflictNotLoggedAsError checks that a write of the link CA
// based on an older row, refused with a 409 on every server, is not logged
// as an error of the server.
func TestMTLSLinkCA_ConflictNotLoggedAsError(t *testing.T) {
	ci.Parallel(t)
	errorsLogged := &linkWarnings{match: "UpsertMTLSLinkCA"}
	srv := newLinkCATestServer(t, func(c *Config) {
		c.Logger.RegisterSink(hclog.NewSinkAdapter(&hclog.LoggerOptions{Level: hclog.Error, Output: errorsLogged}))
	})
	_, err := linkCARequest(srv, "")
	must.NoError(t, err)
	row := linkCARow(t, srv)

	_, _, err = srv.raftApply(structs.MTLSLinkCAUpsertRequestType,
		&structs.MTLSLinkCAUpsertRequest{LinkCA: row, CheckIndex: row.ModifyIndex - 1})
	must.ErrorIs(t, err, structs.ErrMTLSLinkCAChanged)
	must.Zero(t, errorsLogged.n())
}

// linkBundleRoots returns the certificates of the link bundle that
// MTLS.Roots gives the clients.
func linkBundleRoots(t *testing.T, srv *Server) [][]byte {
	t.Helper()
	bundle := mtlsRoots(t, srv).LinkBundlePEM
	var raws [][]byte
	for _, c := range parsePEMChainOrEmpty(t, bundle) {
		raws = append(raws, c.Raw)
	}
	return raws
}

// parsePEMChainOrEmpty is parsePEMChain that takes "" too.
func parsePEMChainOrEmpty(t *testing.T, chain string) []*x509.Certificate {
	t.Helper()
	if strings.TrimSpace(chain) == "" {
		return nil
	}
	return parsePEMChain(t, chain)
}

func rawCert(t *testing.T, certPEM []byte) []byte {
	t.Helper()
	return parsePEMCert(t, string(certPEM)).Raw
}

// TestMTLSLinkCA_RootRotation runs a link root rotation in two steps on one
// region and checks the link bundle, the status and the events of each step:
// the next root is trusted at once and signs nothing; an intermediate of the
// next root switches the region to it and keeps the old root as the
// previous root; removing the previous root leaves the new root alone. An
// intermediate of a root the region neither uses nor trusts as next is
// refused, and replacing the root drops every other one.
func TestMTLSLinkCA_RootRotation(t *testing.T) {
	ci.Parallel(t)
	srv := newLinkCATestServer(t, nil)
	now := time.Now()
	oldRoot, newRoot, thirdRoot := newLinkCATestRoot(t, now), newLinkCATestRoot(t, now), newLinkCATestRoot(t, now)
	oldFP, err := linkca.RootFingerprint(oldRoot.cert)
	must.NoError(t, err)
	newFP, err := linkca.RootFingerprint(newRoot.cert)
	must.NoError(t, err)
	thirdFP, err := linkca.RootFingerprint(thirdRoot.cert)
	must.NoError(t, err)

	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicMTLSLinkCA: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()
	nextEvent := func(want string) *structs.MTLSLinkCA {
		t.Helper()
		e := nextLinkCAEvent(t, sub)
		must.Eq(t, want, e.Type)
		payload, ok := e.Payload.(*structs.MTLSLinkCAEvent)
		must.True(t, ok, must.Sprintf("%T", e.Payload))
		must.Nil(t, payload.LinkCA.SigningKey)
		return payload.LinkCA
	}
	status := func() *structs.MTLSLinkCAStatusResponse {
		t.Helper()
		st, err := linkCAStatus(srv, "")
		must.NoError(t, err)
		return st
	}
	trustRefused := func(args structs.MTLSLinkCATrustRequest, wantCode int, want string) {
		t.Helper()
		_, err := linkCATrust(srv, "", args)
		code, msg := rpcCode(t, err)
		must.Eq(t, wantCode, code, must.Sprint(msg))
		must.StrContains(t, msg, want)
	}

	// No root yet: nothing to rotate.
	trustRefused(structs.MTLSLinkCATrustRequest{NextRootPEM: string(newRoot.cert)}, http.StatusConflict, "the region has no link root yet")

	installLinkCA(t, srv, oldRoot, now)
	nextEvent(structs.TypeMTLSLinkCARequested)
	nextEvent(structs.TypeMTLSLinkCAInstalled)
	must.Eq(t, [][]byte{rawCert(t, oldRoot.cert)}, linkBundleRoots(t, srv))

	// Refusals: none or two changes, the root itself, no root.
	trustRefused(structs.MTLSLinkCATrustRequest{}, http.StatusBadRequest, "exactly one of them")
	trustRefused(structs.MTLSLinkCATrustRequest{NextRootPEM: string(newRoot.cert), RemoveNext: true}, http.StatusBadRequest, "exactly one of them")
	trustRefused(structs.MTLSLinkCATrustRequest{NextRootPEM: string(oldRoot.cert)}, http.StatusBadRequest, "it is the root of the region")
	trustRefused(structs.MTLSLinkCATrustRequest{NextRootPEM: "junk"}, http.StatusBadRequest, "the next link root was refused")

	// Step 1: the next root is trusted at once.
	trusted, err := linkCATrust(srv, "", structs.MTLSLinkCATrustRequest{NextRootPEM: string(newRoot.cert)})
	must.NoError(t, err)
	row := nextEvent(structs.TypeMTLSLinkCATrustUpdated)
	must.Eq(t, newFP, row.NextRootFingerprint)
	must.Eq(t, [][]byte{rawCert(t, oldRoot.cert), rawCert(t, newRoot.cert)}, linkBundleRoots(t, srv))
	st := status()
	must.Eq(t, oldFP, st.RootFingerprint)
	must.Eq(t, newFP, st.NextRootFingerprint)
	must.Eq(t, "", st.PreviousRootFingerprint)
	// The same next root again changes nothing.
	again, err := linkCATrust(srv, "", structs.MTLSLinkCATrustRequest{NextRootPEM: string(newRoot.cert)})
	must.NoError(t, err)
	must.Eq(t, trusted.Index, again.Index)

	// A root the region neither uses nor trusts as next is refused.
	req, err := linkCARequest(srv, "")
	must.NoError(t, err)
	nextEvent(structs.TypeMTLSLinkCARequested)
	_, err = linkCAInstall(srv, "", thirdRoot.sign(t, req.CSR, "global", now), thirdRoot.cert)
	code, msg := rpcCode(t, err)
	must.Eq(t, http.StatusConflict, code)
	must.StrContains(t, msg, "it chains to the link root with SHA-256 fingerprint "+thirdFP)
	must.StrContains(t, msg, "and trusts the next root "+newFP)

	// Step 2: an intermediate of the next root switches the region.
	_, err = linkCAInstall(srv, "", newRoot.sign(t, req.CSR, "global", now), newRoot.cert)
	must.NoError(t, err)
	row = nextEvent(structs.TypeMTLSLinkCAInstalled)
	must.Eq(t, newFP, row.RootFingerprint)
	must.Eq(t, oldFP, row.PreviousRootFingerprint)
	must.Eq(t, "", row.NextRootFingerprint)
	must.Eq(t, [][]byte{rawCert(t, newRoot.cert), rawCert(t, oldRoot.cert)}, linkBundleRoots(t, srv))
	st = status()
	must.True(t, st.Installed)
	must.Eq(t, newFP, st.RootFingerprint)
	must.Eq(t, oldFP, st.PreviousRootFingerprint)
	must.Eq(t, "", st.NextRootFingerprint)
	// The previous root can't become the next root again, nor sign.
	trustRefused(structs.MTLSLinkCATrustRequest{NextRootPEM: string(oldRoot.cert)}, http.StatusBadRequest, "it is the previous root")
	req, err = linkCARequest(srv, "")
	must.NoError(t, err)
	nextEvent(structs.TypeMTLSLinkCARequested)
	_, err = linkCAInstall(srv, "", oldRoot.sign(t, req.CSR, "global", now), oldRoot.cert)
	code, _ = rpcCode(t, err)
	must.Eq(t, http.StatusConflict, code)

	// Step 3: the previous root is removed.
	_, err = linkCATrust(srv, "", structs.MTLSLinkCATrustRequest{RemovePrevious: true})
	must.NoError(t, err)
	row = nextEvent(structs.TypeMTLSLinkCATrustUpdated)
	must.Eq(t, "", row.PreviousRootFingerprint)
	must.Eq(t, [][]byte{rawCert(t, newRoot.cert)}, linkBundleRoots(t, srv))

	// A next root given up before the switch is removed.
	_, err = linkCATrust(srv, "", structs.MTLSLinkCATrustRequest{NextRootPEM: string(thirdRoot.cert)})
	must.NoError(t, err)
	nextEvent(structs.TypeMTLSLinkCATrustUpdated)
	_, err = linkCATrust(srv, "", structs.MTLSLinkCATrustRequest{RemoveNext: true})
	must.NoError(t, err)
	must.Eq(t, "", nextEvent(structs.TypeMTLSLinkCATrustUpdated).NextRootFingerprint)
	must.Eq(t, [][]byte{rawCert(t, newRoot.cert)}, linkBundleRoots(t, srv))

	// The one-step rotation: an intermediate of any root with ReplaceRoot
	// leaves that root alone in the bundle, the next root dropped too.
	_, err = linkCATrust(srv, "", structs.MTLSLinkCATrustRequest{NextRootPEM: string(oldRoot.cert)})
	must.NoError(t, err)
	nextEvent(structs.TypeMTLSLinkCATrustUpdated)
	_, err = linkCAInstallOpts(srv, "", thirdRoot.sign(t, req.CSR, "global", now), thirdRoot.cert, true)
	must.NoError(t, err)
	row = nextEvent(structs.TypeMTLSLinkCAInstalled)
	must.Eq(t, thirdFP, row.RootFingerprint)
	must.Eq(t, "", row.NextRootFingerprint)
	must.Eq(t, "", row.PreviousRootFingerprint)
	must.Eq(t, [][]byte{rawCert(t, thirdRoot.cert)}, linkBundleRoots(t, srv))
}
