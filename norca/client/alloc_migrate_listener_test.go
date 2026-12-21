// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"archive/tar"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	nconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

const (
	amTestdata   = "../helper/tlsutil/testdata/"
	amCAFile     = amTestdata + "norca-agent-ca.pem"
	amCAKeyFile  = amTestdata + "norca-agent-ca-key.pem"
	amClientCert = amTestdata + "global-client-norca.pem"
	amClientKey  = amTestdata + "global-client-norca-key.pem"
	amServerCert = amTestdata + "global-server-norca.pem"
	amServerKey  = amTestdata + "global-server-norca-key.pem"
)

func allocMigrateTestTLS() *nconfig.TLSConfig {
	return &nconfig.TLSConfig{
		EnableHTTP:           true,
		EnableRPC:            true,
		VerifyServerHostname: true,
		CAFile:               amCAFile,
		CertFile:             amClientCert,
		KeyFile:              amClientKey,
	}
}

// testAllocMigrateClient starts a client of the region global in dc1 with
// TLS, whose listener of the direct path takes a free port.
func testAllocMigrateClient(t *testing.T, cb func(c *config.Config)) *Client {
	t.Helper()
	c, cleanup := TestClient(t, func(c *config.Config) {
		c.TLSConfig = allocMigrateTestTLS()
		c.Node.HTTPAddr = "127.0.0.1:4646"
		c.AllocMigrate = &config.AllocMigrateConfig{Mode: config.AllocMigrateAuto, Port: 0}
		if cb != nil {
			cb(c)
		}
	})
	t.Cleanup(func() { _ = cleanup() })
	return c
}

// dirAllocRunner is an allocation runner with a real alloc dir.
type dirAllocRunner struct {
	*emptyAllocRunner
	dir *allocdir.AllocDir
}

func (ar *dirAllocRunner) GetAllocDir() *allocdir.AllocDir { return ar.dir }

// addDirAlloc puts a runner with a built alloc dir into the client and
// returns the ID of its allocation and the path of its alloc/data dir.
func addDirAlloc(t *testing.T, c *Client) (string, string) {
	t.Helper()
	alloc := mock.Alloc()
	dir := allocdir.NewAllocDir(testlog.HCLogger(t), t.TempDir(), alloc.ID)
	must.NoError(t, dir.Build())
	c.allocLock.Lock()
	c.allocs[alloc.ID] = &dirAllocRunner{
		emptyAllocRunner: &emptyAllocRunner{alloc: alloc, allocState: &state.State{}},
		dir:              dir,
	}
	c.allocLock.Unlock()
	return alloc.ID, filepath.Join(dir.SharedDir, allocdir.SharedDataDir)
}

// directRequest makes the request that the servers authorize for the
// previous allocation allocID of the client c, in datacenter dc.
func directRequest(t *testing.T, c *Client, allocID, dc string) *cstructs.AllocDirectSnapshotRequest {
	t.Helper()
	secret := c.Node().SecretID
	mt, err := structs.GenerateMigrateToken(allocID, secret)
	must.NoError(t, err)
	dt, err := structs.GenerateDirectMigrateToken(allocID, dc, secret)
	must.NoError(t, err)
	return &cstructs.AllocDirectSnapshotRequest{AllocID: allocID, MigrateToken: mt, DirectToken: dt}
}

func loadTestCert(t *testing.T, certFile, keyFile string) tls.Certificate {
	t.Helper()
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	must.NoError(t, err)
	return cert
}

// signTestCert makes a certificate with the given name, signed by the CA of
// the testdata.
func signTestCert(t *testing.T, name string) tls.Certificate {
	t.Helper()
	caPEM, err := os.ReadFile(amCAFile)
	must.NoError(t, err)
	caKeyPEM, err := os.ReadFile(amCAKeyFile)
	must.NoError(t, err)
	caBlock, _ := pem.Decode(caPEM)
	must.NotNil(t, caBlock)
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	must.NoError(t, err)
	keyBlock, _ := pem.Decode(caKeyPEM)
	must.NotNil(t, keyBlock)
	caKey, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	must.NoError(t, err)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	must.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// dialAllocMigrate connects to the listener of the direct path as the client
// of a replacement does: it checks the listener's certificate against the CA.
func dialAllocMigrate(t *testing.T, addr string, certs []tls.Certificate, protos []string) (*tls.Conn, error) {
	t.Helper()
	return dialAllocMigrateFrom(t, nil, addr, certs, protos)
}

// dialAllocMigrateFrom is dialAllocMigrate from the local IP ip, or from any
// for nil.
func dialAllocMigrateFrom(t *testing.T, ip net.IP, addr string, certs []tls.Certificate, protos []string) (*tls.Conn, error) {
	t.Helper()
	caPEM, err := os.ReadFile(amCAFile)
	must.NoError(t, err)
	pool := x509.NewCertPool()
	must.True(t, pool.AppendCertsFromPEM(caPEM))
	conf := &tls.Config{
		RootCAs:      pool,
		Certificates: certs,
		NextProtos:   protos,
		ServerName:   "client.global.norca",
		MinVersion:   tls.VersionTLS12,
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	if ip != nil {
		dialer.LocalAddr = &net.TCPAddr{IP: ip}
	}
	conn, err := tls.DialWithDialer(dialer, "tcp", addr, conf)
	if err != nil {
		return nil, err
	}
	must.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	return conn, nil
}

type directResult struct {
	data     []byte
	complete bool
	rpcErr   *cstructs.RpcError
	err      error
}

// readDirectSnapshot sends req on conn and reads the answer.
func readDirectSnapshot(conn net.Conn, req *cstructs.AllocDirectSnapshotRequest) directResult {
	var res directResult
	if err := codec.NewEncoder(conn, structs.MsgpackHandle).Encode(req); err != nil {
		res.err = err
		return res
	}
	var buf bytes.Buffer
	dec := codec.NewDecoder(conn, structs.MsgpackHandle)
	for {
		var frame cstructs.AllocSnapshotFrame
		if err := dec.Decode(&frame); err != nil {
			res.data, res.err = buf.Bytes(), err
			return res
		}
		if frame.Error != nil {
			res.data, res.rpcErr = buf.Bytes(), frame.Error
			return res
		}
		buf.Write(frame.Payload)
		if frame.End {
			res.data, res.complete = buf.Bytes(), true
			return res
		}
	}
}

// requestDirectSnapshot connects with the client certificate of the region
// and the protocol of the direct path, and sends req.
func requestDirectSnapshot(t *testing.T, addr string, req *cstructs.AllocDirectSnapshotRequest) directResult {
	t.Helper()
	conn, err := dialAllocMigrate(t, addr, []tls.Certificate{loadTestCert(t, amClientCert, amClientKey)},
		[]string{cstructs.AllocDirectSnapshotALPN})
	if err != nil {
		return directResult{err: err}
	}
	defer conn.Close()
	return readDirectSnapshot(conn, req)
}

func tarFiles(t *testing.T, data []byte) map[string]string {
	t.Helper()
	files := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files
		}
		must.NoError(t, err)
		body, err := io.ReadAll(tr)
		must.NoError(t, err)
		files[hdr.Name] = string(body)
	}
}

func mustCode(t *testing.T, res directResult, code int64) {
	t.Helper()
	must.NotNil(t, res.rpcErr, must.Sprintf("no error frame; err=%v complete=%v", res.err, res.complete))
	must.NotNil(t, res.rpcErr.Code)
	must.Eq(t, code, *res.rpcErr.Code, must.Sprint(res.rpcErr.Message))
	must.SliceEmpty(t, res.data)
}

func TestAllocMigrateListener_SendsSnapshot(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)

	addr := c.allocMigrateAddress()
	must.NotEq(t, "", addr)
	host, _, err := net.SplitHostPort(addr)
	must.NoError(t, err)
	must.Eq(t, "127.0.0.1", host)
	must.Eq(t, addr, c.Node().Attributes[structs.NodeAttrAllocMigrateAddress])

	allocID, dataDir := addDirAlloc(t, c)
	must.NoError(t, os.WriteFile(filepath.Join(dataDir, "state.db"), []byte("the state"), 0o644))

	res := requestDirectSnapshot(t, addr, directRequest(t, c, allocID, "dc1"))
	must.NoError(t, res.err)
	must.Nil(t, res.rpcErr)
	must.True(t, res.complete)
	must.Eq(t, "the state", tarFiles(t, res.data)["alloc/data/state.db"])
}

// The address reaches the servers with the node.
func TestAllocMigrateListener_PublishesAddress(t *testing.T) {
	ci.Parallel(t)

	s, cleanupS := norca.TestServer(t, func(c *norca.Config) {
		c.TLSConfig = &nconfig.TLSConfig{
			EnableHTTP:           true,
			EnableRPC:            true,
			VerifyServerHostname: true,
			CAFile:               amCAFile,
			CertFile:             amServerCert,
			KeyFile:              amServerKey,
		}
	})
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)

	c := testAllocMigrateClient(t, func(c *config.Config) {
		c.Servers = []string{s.GetConfig().RPCAddr.String()}
	})
	addr := c.allocMigrateAddress()
	must.NotEq(t, "", addr)

	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			node, err := s.State().NodeByID(nil, c.NodeID())
			if err != nil {
				return err
			}
			if node == nil {
				return errors.New("node not registered")
			}
			if got := node.Attributes[structs.NodeAttrAllocMigrateAddress]; got != addr {
				return errors.New("address not published: " + got)
			}
			return nil
		}),
		wait.Timeout(30*time.Second),
		wait.Gap(100*time.Millisecond),
	))
}

func TestAllocMigrateListener_RequiresRegionClientCert(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	must.NotEq(t, "", addr)
	allocID, dataDir := addDirAlloc(t, c)
	must.NoError(t, os.WriteFile(filepath.Join(dataDir, "state.db"), []byte("the state"), 0o644))
	req := directRequest(t, c, allocID, "dc1")

	cases := []struct {
		name  string
		certs []tls.Certificate
	}{
		{name: "server certificate", certs: []tls.Certificate{loadTestCert(t, amServerCert, amServerKey)}},
		{name: "client certificate of another region", certs: []tls.Certificate{signTestCert(t, "client.other.norca")}},
		{name: "certificate of another name", certs: []tls.Certificate{signTestCert(t, "localhost")}},
		{name: "no certificate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := dialAllocMigrate(t, addr, tc.certs, []string{cstructs.AllocDirectSnapshotALPN})
			if err != nil {
				// The handshake failed on the side of the dialer.
				must.False(t, errors.Is(err, syscall.ECONNREFUSED), must.Sprint(err))
				return
			}
			defer conn.Close()
			// In TLS 1.3 the dialer learns of the refusal of its
			// certificate on its first read.
			res := readDirectSnapshot(conn, req)
			must.Error(t, res.err)
			must.Nil(t, res.rpcErr)
			must.False(t, res.complete)
			must.SliceEmpty(t, res.data)
		})
	}

	t.Run("client certificate of the region", func(t *testing.T) {
		res := requestDirectSnapshot(t, addr, req)
		must.NoError(t, res.err)
		must.True(t, res.complete)
	})
}

func TestAllocMigrateListener_RefusesOtherDatacenterToken(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	allocID, dataDir := addDirAlloc(t, c)
	must.NoError(t, os.WriteFile(filepath.Join(dataDir, "state.db"), []byte("the state"), 0o644))

	good := directRequest(t, c, allocID, "dc1")
	otherDC := directRequest(t, c, allocID, "dc2")
	otherAlloc := directRequest(t, c, uuid.Generate(), "dc1")
	foreignMigrate, err := structs.GenerateMigrateToken(allocID, uuid.Generate())
	must.NoError(t, err)

	cases := []struct {
		name string
		req  *cstructs.AllocDirectSnapshotRequest
	}{
		{name: "direct token of another datacenter", req: &cstructs.AllocDirectSnapshotRequest{
			AllocID: allocID, MigrateToken: good.MigrateToken, DirectToken: otherDC.DirectToken}},
		{name: "bad migrate token", req: &cstructs.AllocDirectSnapshotRequest{
			AllocID: allocID, MigrateToken: foreignMigrate, DirectToken: good.DirectToken}},
		{name: "no migrate token", req: &cstructs.AllocDirectSnapshotRequest{
			AllocID: allocID, DirectToken: good.DirectToken}},
		{name: "no direct token", req: &cstructs.AllocDirectSnapshotRequest{
			AllocID: allocID, MigrateToken: good.MigrateToken}},
		{name: "tokens of another allocation", req: &cstructs.AllocDirectSnapshotRequest{
			AllocID: allocID, MigrateToken: otherAlloc.MigrateToken, DirectToken: otherAlloc.DirectToken}},
		{name: "direct token of another allocation", req: &cstructs.AllocDirectSnapshotRequest{
			AllocID: allocID, MigrateToken: good.MigrateToken, DirectToken: otherAlloc.DirectToken}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mustCode(t, requestDirectSnapshot(t, addr, tc.req), 403)
		})
	}

	t.Run("no allocation ID", func(t *testing.T) {
		mustCode(t, requestDirectSnapshot(t, addr, &cstructs.AllocDirectSnapshotRequest{
			MigrateToken: good.MigrateToken, DirectToken: good.DirectToken}), 400)
	})

	t.Run("unknown allocation", func(t *testing.T) {
		mustCode(t, requestDirectSnapshot(t, addr, otherAlloc), 404)
	})
}

// A request that declares a string far larger than any request gets 400,
// before the listener allocates the string.
func TestAllocMigrateListener_RefusesOversizedRequest(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)

	conn, err := dialAllocMigrate(t, c.allocMigrateAddress(),
		[]tls.Certificate{loadTestCert(t, amClientCert, amClientKey)}, []string{cstructs.AllocDirectSnapshotALPN})
	must.NoError(t, err)
	defer conn.Close()

	// A map of one entry: the key "AllocID" and a str32 of almost 4 GiB.
	_, err = conn.Write([]byte{0x81, 0xa7, 'A', 'l', 'l', 'o', 'c', 'I', 'D', 0xdb, 0xff, 0xff, 0xff, 0xf0})
	must.NoError(t, err)

	var frame cstructs.AllocSnapshotFrame
	must.NoError(t, codec.NewDecoder(conn, structs.MsgpackHandle).Decode(&frame))
	must.NotNil(t, frame.Error)
	must.Eq(t, int64(400), *frame.Error.Code)
}

func TestAllocMigrateListener_NoListenerWithoutTLS(t *testing.T) {
	ci.Parallel(t)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	must.NoError(t, l.Close())

	c := testAllocMigrateClient(t, func(c *config.Config) {
		c.TLSConfig = &nconfig.TLSConfig{}
		c.AllocMigrate.Port = port
	})

	must.Eq(t, "", c.allocMigrateAddress())
	_, ok := c.Node().Attributes[structs.NodeAttrAllocMigrateAddress]
	must.False(t, ok)

	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err == nil {
		conn.Close()
	}
	must.Error(t, err)
}

// dialRegionClient connects to the listener at addr with the client
// certificate of the region and the protocol of the direct path, and finishes
// the handshake. The connection is closed when the test ends.
func dialRegionClient(t *testing.T, addr string) *tls.Conn {
	t.Helper()
	return dialRegionClientFrom(t, nil, addr)
}

// dialRegionClientFrom is dialRegionClient from the local IP ip, or from any
// for nil.
func dialRegionClientFrom(t *testing.T, ip net.IP, addr string) *tls.Conn {
	t.Helper()
	conn, err := dialAllocMigrateFrom(t, ip, addr, []tls.Certificate{loadTestCert(t, amClientCert, amClientKey)},
		[]string{cstructs.AllocDirectSnapshotALPN})
	must.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	// Past the deadline of dialAllocMigrate: the default wait for a
	// transfer is a minute.
	must.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Minute)))
	return conn
}

// addBigDirAlloc puts an allocation whose data is a large sparse file into
// the client. A transfer of it that the test does not read holds its place:
// its sender blocks once the buffers are full.
func addBigDirAlloc(t *testing.T, c *Client) string {
	t.Helper()
	allocID, dataDir := addDirAlloc(t, c)
	f, err := os.Create(filepath.Join(dataDir, "big"))
	must.NoError(t, err)
	must.NoError(t, f.Truncate(1<<30))
	must.NoError(t, f.Close())
	return allocID
}

// addSmallDirAlloc puts an allocation with one small file into the client and
// returns the request for it.
func addSmallDirAlloc(t *testing.T, c *Client) *cstructs.AllocDirectSnapshotRequest {
	t.Helper()
	allocID, dataDir := addDirAlloc(t, c)
	must.NoError(t, os.WriteFile(filepath.Join(dataDir, "state.db"), []byte("the state"), 0o644))
	return directRequest(t, c, allocID, "dc1")
}

// startHeldTransfer sends req on a new connection and returns it once the
// first frame shows that its transfer runs.
func startHeldTransfer(t *testing.T, addr string, req *cstructs.AllocDirectSnapshotRequest) *tls.Conn {
	t.Helper()
	conn := dialRegionClient(t, addr)
	must.NoError(t, codec.NewEncoder(conn, structs.MsgpackHandle).Encode(req))
	mustFirstFrame(t, conn)
	return conn
}

// mustFirstFrame reads the first frame of a transfer on conn and checks that
// it carries data.
func mustFirstFrame(t *testing.T, conn net.Conn) {
	t.Helper()
	var frame cstructs.AllocSnapshotFrame
	must.NoError(t, codec.NewDecoder(conn, structs.MsgpackHandle).Decode(&frame))
	must.Nil(t, frame.Error)
	must.SliceNotEmpty(t, frame.Payload)
}

// holdTransfers takes every transfer of the listener at addr with a transfer
// of the big allocation bigID that the test does not read.
func holdTransfers(t *testing.T, c *Client, addr, bigID string) []*tls.Conn {
	t.Helper()
	held := make([]*tls.Conn, allocMigrateMaxTransfers)
	for i := range held {
		held[i] = startHeldTransfer(t, addr, directRequest(t, c, bigID, "dc1"))
	}
	return held
}

// A request that finds every transfer taken waits for one instead of getting
// 503 at once: when a transfer ends within the wait, it is served. A client in
// direct mode got 503 here, and after its few attempts lost the data when the
// transfers took longer than its retries.
func TestAllocMigrateListener_WaitsForFreeTransfer(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	held := holdTransfers(t, c, addr, addBigDirAlloc(t, c))
	small := addSmallDirAlloc(t, c)

	conn := dialRegionClient(t, addr)
	resCh := make(chan directResult, 1)
	go func() { resCh <- readDirectSnapshot(conn, small) }()

	select {
	case res := <-resCh:
		t.Fatalf("answered while every transfer was taken: rpcErr=%v err=%v complete=%v",
			res.rpcErr, res.err, res.complete)
	case <-time.After(time.Second):
	}

	must.NoError(t, held[0].Close())
	select {
	case res := <-resCh:
		must.NoError(t, res.err)
		must.Nil(t, res.rpcErr)
		must.True(t, res.complete)
		must.Eq(t, "the state", tarFiles(t, res.data)["alloc/data/state.db"])
	case <-time.After(20 * time.Second):
		t.Fatal("the waiting request was not served after a transfer ended")
	}
}

// A request that waits for a free transfer longer than the wait gets 503 and
// holds nothing after it.
func TestAllocMigrateListener_BoundsConcurrentTransfers(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	setAllocMigrateSlotWait(t, c, 300*time.Millisecond)
	held := holdTransfers(t, c, addr, addBigDirAlloc(t, c))
	small := addSmallDirAlloc(t, c)

	// The wait for a free transfer ends without one: 503, after the wait.
	start := time.Now()
	mustCode(t, requestDirectSnapshot(t, addr, small), 503)
	must.GreaterEq(t, 300*time.Millisecond, time.Since(start))
	must.Eq(t, 0, allocMigrateSlots(t, c).waiting())

	// After one ends, a new transfer gets its place.
	must.NoError(t, held[0].Close())
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			res := requestDirectSnapshot(t, addr, small)
			if !res.complete {
				return errors.New("transfer not complete")
			}
			if got := tarFiles(t, res.data)["alloc/data/state.db"]; got != "the state" {
				return errors.New("unexpected data: " + got)
			}
			return nil
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(100*time.Millisecond),
	))
}

// allocMigrateSlots returns the transfers of the open listener of c.
func allocMigrateSlots(t *testing.T, c *Client) *transferSlots {
	t.Helper()
	c.allocMigrateLock.Lock()
	defer c.allocMigrateLock.Unlock()
	must.NotNil(t, c.allocMigrateListener)
	return c.allocMigrateListener.transfers
}

// setAllocMigrateSlotWait sets the wait for a free transfer of the open
// listener of c.
func setAllocMigrateSlotWait(t *testing.T, c *Client, d time.Duration) {
	t.Helper()
	s := allocMigrateSlots(t, c)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wait = d
}

// waiting returns the count of the requests that wait for a transfer.
func (s *transferSlots) waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.waiters)
}

// mustWaiting waits until n requests wait for a transfer of the listener of c.
func mustWaiting(t *testing.T, c *Client, n int) {
	t.Helper()
	s := allocMigrateSlots(t, c)
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			if got := s.waiting(); got != n {
				return fmt.Errorf("%d requests wait for a transfer, want %d", got, n)
			}
			return nil
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))
}

// The requests that wait get the freed transfers in the order they came.
func TestAllocMigrateListener_WaitersServedInArrivalOrder(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	bigID := addBigDirAlloc(t, c)
	held := holdTransfers(t, c, addr, bigID)

	// Both ask for the big allocation, so that the first one served keeps
	// its transfer.
	first := dialRegionClient(t, addr)
	must.NoError(t, codec.NewEncoder(first, structs.MsgpackHandle).Encode(directRequest(t, c, bigID, "dc1")))
	mustWaiting(t, c, 1)
	second := dialRegionClient(t, addr)
	must.NoError(t, codec.NewEncoder(second, structs.MsgpackHandle).Encode(directRequest(t, c, bigID, "dc1")))
	mustWaiting(t, c, 2)

	must.NoError(t, held[0].Close())
	must.NoError(t, first.SetReadDeadline(time.Now().Add(20*time.Second)))
	mustFirstFrame(t, first)
	must.Eq(t, 1, allocMigrateSlots(t, c).waiting())

	must.NoError(t, held[1].Close())
	must.NoError(t, second.SetReadDeadline(time.Now().Add(20*time.Second)))
	mustFirstFrame(t, second)
	must.Eq(t, 0, allocMigrateSlots(t, c).waiting())
}

// allocMigrateConns returns the count of the connections of the open listener
// of c that passed the handshake and hold a place under allocMigrateMaxConns.
func allocMigrateConns(t *testing.T, c *Client) int {
	t.Helper()
	c.allocMigrateLock.Lock()
	defer c.allocMigrateLock.Unlock()
	must.NotNil(t, c.allocMigrateListener)
	return len(c.allocMigrateListener.conns)
}

// A request whose peer closes the connection while it waits for a transfer
// leaves the queue at once, and frees its connection (with its places under
// allocMigrateMaxConns and allocMigrateMaxConnsPerIP, which the handler of the
// connection frees together): it does not hold them until the wait ends, nor
// come before the live request behind it.
func TestAllocMigrateListener_WaiterLeavesWhenPeerGoes(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	held := holdTransfers(t, c, addr, addBigDirAlloc(t, c))
	small := addSmallDirAlloc(t, c)

	gone := dialRegionClient(t, addr)
	must.NoError(t, codec.NewEncoder(gone, structs.MsgpackHandle).Encode(small))
	mustWaiting(t, c, 1)
	live := dialRegionClient(t, addr)
	resCh := make(chan directResult, 1)
	go func() { resCh <- readDirectSnapshot(live, small) }()
	mustWaiting(t, c, 2)
	must.Eq(t, allocMigrateMaxTransfers+2, allocMigrateConns(t, c))

	// The default wait is a minute; mustWaiting gives up after 20 seconds.
	must.NoError(t, gone.Close())
	mustWaiting(t, c, 1)
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			if got := allocMigrateConns(t, c); got != allocMigrateMaxTransfers+1 {
				return fmt.Errorf("%d connections hold a place, want %d", got, allocMigrateMaxTransfers+1)
			}
			return nil
		}),
		wait.Timeout(5*time.Second),
		wait.Gap(20*time.Millisecond),
	))

	// The freed transfer goes to the live request.
	must.NoError(t, held[0].Close())
	select {
	case res := <-resCh:
		must.NoError(t, res.err)
		must.Nil(t, res.rpcErr)
		must.True(t, res.complete)
		must.Eq(t, "the state", tarFiles(t, res.data)["alloc/data/state.db"])
	case <-time.After(20 * time.Second):
		t.Fatal("the live request was not served after a transfer ended")
	}
	must.Eq(t, 0, allocMigrateSlots(t, c).waiting())
}

// Closing the listener, at shutdown or for a TLS reload, ends the wait of the
// requests that wait for a transfer at once: it does not last the wait, and
// they get no answer, only the closed connection.
func TestAllocMigrateListener_CloseReleasesWaiters(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name  string
		close func(t *testing.T, c *Client)
	}{
		{name: "shutdown", close: func(_ *testing.T, c *Client) { c.shutdownAllocMigrateListener() }},
		{name: "tls reload", close: func(t *testing.T, c *Client) {
			must.NoError(t, c.reloadTLSConnections(allocMigrateTestTLS()))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := testAllocMigrateClient(t, nil)
			addr := c.allocMigrateAddress()
			// The transfers are taken outside of any connection: closing
			// the connections of transfers would free them, and hand them to
			// the waiters. Here only the close of the listener can end the
			// wait.
			slots := allocMigrateSlots(t, c)
			for range allocMigrateMaxTransfers {
				must.True(t, slots.tryAcquire())
			}
			small := addSmallDirAlloc(t, c)

			const waiters = 2
			results := make(chan directResult, waiters)
			for range waiters {
				conn := dialRegionClient(t, addr)
				go func() { results <- readDirectSnapshot(conn, small) }()
			}
			mustWaiting(t, c, waiters)

			start := time.Now()
			tc.close(t, c)
			for range waiters {
				select {
				case res := <-results:
					must.Error(t, res.err)
					must.False(t, errors.Is(res.err, os.ErrDeadlineExceeded), must.Sprint(res.err))
					must.Nil(t, res.rpcErr)
					must.False(t, res.complete)
				case <-time.After(20 * time.Second):
					t.Fatal("a waiting request was not released")
				}
			}
			must.Less(t, allocMigrateSlotWait/2, time.Since(start))
		})
	}
}

// A peer without a client certificate of the region, or without valid tokens,
// never waits for a transfer: it is refused at once while every transfer is
// taken.
func TestAllocMigrateListener_UnauthenticatedNeverWaits(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	bigID := addBigDirAlloc(t, c)
	holdTransfers(t, c, addr, bigID)
	good := directRequest(t, c, bigID, "dc1")
	otherDC := directRequest(t, c, bigID, "dc2")

	certCases := []struct {
		name  string
		certs []tls.Certificate
	}{
		{name: "no certificate"},
		{name: "client certificate of another region", certs: []tls.Certificate{signTestCert(t, "client.other.norca")}},
	}
	for _, tc := range certCases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			conn, err := dialAllocMigrate(t, addr, tc.certs, []string{cstructs.AllocDirectSnapshotALPN})
			if err == nil {
				defer conn.Close()
				res := readDirectSnapshot(conn, good)
				must.Error(t, res.err)
				must.Nil(t, res.rpcErr)
			}
			must.Less(t, 10*time.Second, time.Since(start))
			must.Eq(t, 0, allocMigrateSlots(t, c).waiting())
		})
	}

	tokenCases := []struct {
		name string
		req  *cstructs.AllocDirectSnapshotRequest
		code int64
	}{
		{name: "direct token of another datacenter", code: 403, req: &cstructs.AllocDirectSnapshotRequest{
			AllocID: bigID, MigrateToken: good.MigrateToken, DirectToken: otherDC.DirectToken}},
		{name: "no tokens", code: 403, req: &cstructs.AllocDirectSnapshotRequest{AllocID: bigID}},
		{name: "no allocation ID", code: 400, req: &cstructs.AllocDirectSnapshotRequest{
			MigrateToken: good.MigrateToken, DirectToken: good.DirectToken}},
	}
	for _, tc := range tokenCases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			mustCode(t, requestDirectSnapshot(t, addr, tc.req), tc.code)
			must.Less(t, 10*time.Second, time.Since(start))
			must.Eq(t, 0, allocMigrateSlots(t, c).waiting())
		})
	}
}

// A request that waits for a transfer holds its connection, which counts
// against allocMigrateMaxConns: with every transfer taken and the rest of the
// connections waiting, one more gets 503 at once. The connections come from
// several loopback addresses, under the per-IP limit.
func TestAllocMigrateListener_WaitersCountAgainstConnCap(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	bigID := addBigDirAlloc(t, c)
	holdTransfers(t, c, addr, bigID) // from 127.0.0.1
	small := addSmallDirAlloc(t, c)

	waiters := allocMigrateMaxConns - allocMigrateMaxTransfers
	for i := range waiters {
		// 127.0.0.1 has allocMigrateMaxTransfers held already.
		n := i + allocMigrateMaxTransfers
		ip := net.IPv4(127, 0, 0, byte(1+n/allocMigrateMaxConnsPerIP))
		conn := dialRegionClientFrom(t, ip, addr)
		must.NoError(t, codec.NewEncoder(conn, structs.MsgpackHandle).Encode(small))
	}
	mustWaiting(t, c, waiters)

	extra := dialRegionClientFrom(t, net.IPv4(127, 0, 0, byte(1+allocMigrateMaxConns/allocMigrateMaxConnsPerIP)), addr)
	start := time.Now()
	mustCode(t, readDirectSnapshot(extra, small), 503)
	must.Less(t, 10*time.Second, time.Since(start))
	must.Eq(t, waiters, allocMigrateSlots(t, c).waiting())
}

func TestAllocMigrateListener_RefusesOtherALPN(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	must.NotEq(t, "", addr)
	allocID, _ := addDirAlloc(t, c)
	req := directRequest(t, c, allocID, "dc1")
	cert := loadTestCert(t, amClientCert, amClientKey)

	for name, protos := range map[string][]string{
		"h2":          {"h2"},
		"no protocol": nil,
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := dialAllocMigrate(t, addr, []tls.Certificate{cert}, protos)
			if err != nil {
				must.False(t, errors.Is(err, syscall.ECONNREFUSED), must.Sprint(err))
				return
			}
			defer conn.Close()
			res := readDirectSnapshot(conn, req)
			must.Error(t, res.err)
			must.Nil(t, res.rpcErr)
			must.False(t, res.complete)
		})
	}
}

// Peers without a certificate that open connections and send nothing hold
// at most allocMigrateMaxConnsPerIP of them per IP, each until the handshake
// timeout; however many IPs they use, they do not keep a peer of the region
// out. The other IPs are other loopback addresses.
func TestAllocMigrateListener_IdleUnauthenticatedConnsDoNotStarve(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()
	must.NotEq(t, "", addr)
	allocID, dataDir := addDirAlloc(t, c)
	must.NoError(t, os.WriteFile(filepath.Join(dataDir, "state.db"), []byte("the state"), 0o644))

	// More idle connections than allocMigrateMaxConns, from five IPs, each
	// over its per-IP limit.
	const ips, extra = 5, 2
	must.Greater(t, allocMigrateMaxConns, ips*allocMigrateMaxConnsPerIP)
	start := time.Now()
	var held []net.Conn
	for i := 0; i < ips; i++ {
		d := &net.Dialer{
			Timeout:   5 * time.Second,
			LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, byte(2+i))},
		}
		var conns []net.Conn
		for j := 0; j < allocMigrateMaxConnsPerIP+extra; j++ {
			conn, err := d.Dial("tcp", addr)
			must.NoError(t, err)
			t.Cleanup(func() { conn.Close() })
			conns = append(conns, conn)
		}
		// The connections over the limit are closed at once, before
		// the handshake; the others wait for it.
		var refused atomic.Int32
		var wg sync.WaitGroup
		for _, conn := range conns {
			wg.Go(func() {
				_ = conn.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
					refused.Add(1)
				}
			})
		}
		wg.Wait()
		must.Eq(t, extra, int(refused.Load()))
		held = append(held, conns...)
	}

	res := requestDirectSnapshot(t, addr, directRequest(t, c, allocID, "dc1"))
	must.NoError(t, res.err)
	must.True(t, res.complete)
	must.Eq(t, "the state", tarFiles(t, res.data)["alloc/data/state.db"])

	// The idle connections end with the handshake timeout.
	idle := held[0]
	must.NoError(t, idle.SetReadDeadline(start.Add(allocMigrateHandshakeTimeout+5*time.Second)))
	_, err := idle.Read(make([]byte, 1))
	must.Error(t, err)
	must.False(t, errors.Is(err, os.ErrDeadlineExceeded), must.Sprint(err))
	must.Greater(t, allocMigrateHandshakeTimeout/2, time.Since(start))
}

// A TLS reload closes the listener and its connections and opens it again
// with the new configuration; with tls.rpc off it stays closed and the
// address is withdrawn. Shutdown leaves no goroutine of the listener behind.
// Not parallel: the goroutine check would see the listeners of other tests.
func TestAllocMigrateListener_ReloadTLS(t *testing.T) {
	c, cleanup := TestClient(t, func(c *config.Config) {
		c.TLSConfig = allocMigrateTestTLS()
		c.Node.HTTPAddr = "127.0.0.1:4646"
		c.AllocMigrate = &config.AllocMigrateConfig{Mode: config.AllocMigrateAuto, Port: 0}
	})
	allocID, _ := addDirAlloc(t, c)
	req := directRequest(t, c, allocID, "dc1")
	cert := loadTestCert(t, amClientCert, amClientKey)

	oldAddr := c.allocMigrateAddress()
	must.NotEq(t, "", oldAddr)
	idle, err := dialAllocMigrate(t, oldAddr, []tls.Certificate{cert}, []string{cstructs.AllocDirectSnapshotALPN})
	must.NoError(t, err)
	defer idle.Close()
	must.NoError(t, idle.Handshake())

	must.NoError(t, c.reloadTLSConnections(allocMigrateTestTLS()))

	// The connection of the old listener is closed.
	_, err = idle.Read(make([]byte, 1))
	must.Error(t, err)
	must.False(t, errors.Is(err, os.ErrDeadlineExceeded))

	newAddr := c.allocMigrateAddress()
	must.NotEq(t, "", newAddr)
	must.Eq(t, newAddr, c.Node().Attributes[structs.NodeAttrAllocMigrateAddress])
	res := requestDirectSnapshot(t, newAddr, req)
	must.NoError(t, res.err)
	must.True(t, res.complete)

	must.NoError(t, c.reloadTLSConnections(&nconfig.TLSConfig{}))
	must.Eq(t, "", c.allocMigrateAddress())
	_, ok := c.Node().Attributes[structs.NodeAttrAllocMigrateAddress]
	must.False(t, ok)
	_, err = net.DialTimeout("tcp", newAddr, time.Second)
	must.Error(t, err)

	must.NoError(t, c.reloadTLSConnections(allocMigrateTestTLS()))
	lastAddr := c.allocMigrateAddress()
	must.NotEq(t, "", lastAddr)
	held, err := dialAllocMigrate(t, lastAddr, []tls.Certificate{cert}, []string{cstructs.AllocDirectSnapshotALPN})
	must.NoError(t, err)
	defer held.Close()
	must.NoError(t, held.Handshake())

	must.NoError(t, cleanup())
	buf := make([]byte, 1<<20)
	stacks := string(buf[:runtime.Stack(buf, true)])
	must.False(t, strings.Contains(stacks, "allocMigrateListener"), must.Sprint(stacks))
}
