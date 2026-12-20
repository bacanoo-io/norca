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
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, conf)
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

func TestAllocMigrateListener_BoundsConcurrentTransfers(t *testing.T) {
	ci.Parallel(t)
	c := testAllocMigrateClient(t, nil)
	addr := c.allocMigrateAddress()

	// The held transfers send a large sparse file that the test does not
	// read, so that their sender blocks once the buffers are full.
	bigID, bigData := addDirAlloc(t, c)
	f, err := os.Create(filepath.Join(bigData, "big"))
	must.NoError(t, err)
	must.NoError(t, f.Truncate(1<<30))
	must.NoError(t, f.Close())

	smallID, smallData := addDirAlloc(t, c)
	must.NoError(t, os.WriteFile(filepath.Join(smallData, "state.db"), []byte("the state"), 0o644))
	small := directRequest(t, c, smallID, "dc1")

	cert := loadTestCert(t, amClientCert, amClientKey)
	held := make([]*tls.Conn, allocMigrateMaxTransfers)
	for i := range held {
		conn, err := dialAllocMigrate(t, addr, []tls.Certificate{cert}, []string{cstructs.AllocDirectSnapshotALPN})
		must.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		must.NoError(t, codec.NewEncoder(conn, structs.MsgpackHandle).Encode(directRequest(t, c, bigID, "dc1")))
		// The first frame shows that the transfer runs.
		var frame cstructs.AllocSnapshotFrame
		must.NoError(t, codec.NewDecoder(conn, structs.MsgpackHandle).Decode(&frame))
		must.Nil(t, frame.Error)
		must.SliceNotEmpty(t, frame.Payload)
		held[i] = conn
	}

	mustCode(t, requestDirectSnapshot(t, addr, small), 503)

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
