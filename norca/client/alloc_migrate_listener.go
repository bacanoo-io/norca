// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/connprefix"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	nconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/hashicorp/go-connlimit"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-msgpack/codec"
)

const (
	// allocMigrateMaxTransfers bounds the snapshots that the listener of
	// the direct path sends at once. A request beyond it waits for a free
	// transfer, for about allocMigrateSlotWait; then it gets code 503: the client
	// of the replacement takes the relay in auto mode, and retries in direct
	// mode.
	allocMigrateMaxTransfers = 4

	// allocMigrateSlotWait bounds the wait of a request for a free
	// transfer, but for a transfer handed over just as the wait ends: that
	// one is kept, so the wait may run a little past the bound. The
	// requests wait in the order they came, hold no transfer while they
	// wait, and still count against allocMigrateMaxConns and
	// allocMigrateMaxConnsPerIP; a request whose peer goes away leaves the
	// queue at once. Only a request with a client certificate of the region
	// and valid tokens waits. The receiving side waits for the first frame
	// for its idle timeout (migrateIdleTimeout in client/allocwatcher, 2
	// minutes after it sent the request; a test there checks that it is at
	// least twice this wait), so the wait ends well before it: the minute
	// left covers the start of the snapshot.
	allocMigrateSlotWait = cstructs.AllocDirectSlotWait

	// allocMigrateMaxConns bounds the connections that passed the TLS
	// handshake, so only peers with a client certificate of the region
	// count against it; a request that waits for a transfer counts too. A
	// connection beyond it gets code 503 at once. Connections still in their
	// handshake are bounded per IP, not here, so that peers without a
	// certificate cannot fill it.
	allocMigrateMaxConns = 64

	// allocMigrateMaxConnsPerIP bounds the open connections from one IP (one
	// /64 for IPv6), in the handshake or after it. A node pulls only the data
	// of its own replacements, and of those at most allocMigrateMaxTransfers
	// at once; the others wait for a transfer (allocMigrateSlotWait). 16
	// leaves room for 12 such waiting requests beside 4 transfers. A
	// connection beyond it is closed before the handshake.
	allocMigrateMaxConnsPerIP = 16

	// allocMigrateHandshakeTimeout ends a connection whose TLS handshake
	// takes longer. It is short, because a peer without a certificate holds
	// its connection until then.
	allocMigrateHandshakeTimeout = 10 * time.Second

	// allocMigrateIdleTimeout ends a connection whose request takes longer
	// after the handshake, and a transfer whose peer reads nothing for that
	// long. It is the idle timeout of the receiving side (migrateIdleTimeout
	// in client/allocwatcher).
	allocMigrateIdleTimeout = 2 * time.Minute

	// allocMigrateMaxRequestSize bounds the encoded AllocDirectSnapshotRequest.
	// An allocation ID and two tokens take less than 300 bytes.
	allocMigrateMaxRequestSize = 4096

	// allocMigrateAcceptMaxWait is the longest wait after a failed Accept.
	allocMigrateAcceptMaxWait = time.Second
)

var (
	errAllocMigrateBusy = errors.New("the node sends the snapshots of other allocations; try again later")

	errAllocMigrateBadRequest = errors.New("malformed request")

	errAllocMigratePeerGone = errors.New("the peer went away")
)

// allocMigrateListener is the listener of the direct path inside a
// datacenter: a TLS listener on client.alloc_migrate.port that serves only
// the snapshot of the alloc dir of a local allocation, to the client of its
// replacement. It needs a client certificate of the region, a migrate token
// and a direct token for the datacenter of this node.
type allocMigrateListener struct {
	c      *Client
	snap   *Allocations
	logger hclog.Logger
	ln     net.Listener

	// addr is the published address: the host of the advertised HTTP
	// address of the node and the port of the listener.
	addr string

	transfers *transferSlots
	conns     chan struct{}
	perIP     *connlimit.Limiter

	stopCh chan struct{}
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	open   map[net.Conn]struct{}
}

// startAllocMigrateListener opens the listener of the direct path, or opens
// it again, and publishes its address in the node attribute
// NodeAttrAllocMigrateAddress. With tls.rpc off, or when it fails, the
// listener stays closed and the attribute is removed. The node is sent to
// the servers when the attribute changes.
func (c *Client) startAllocMigrateListener() error {
	c.allocMigrateLock.Lock()
	defer c.allocMigrateLock.Unlock()

	if c.allocMigrateListener != nil {
		c.allocMigrateListener.close()
		c.allocMigrateListener = nil
	}
	if c.allocMigrateStopped {
		return nil
	}

	l, err := c.newAllocMigrateListener()
	if err != nil || l == nil {
		c.setAllocMigrateAttribute("")
		return err
	}
	c.allocMigrateListener = l
	l.wg.Add(1)
	go l.serve()
	c.logger.Info("listening for the direct copy of allocation data", "address", l.addr)
	c.setAllocMigrateAttribute(l.addr)
	return nil
}

// shutdownAllocMigrateListener closes the listener of the direct path for
// good, and waits for its connections to end.
func (c *Client) shutdownAllocMigrateListener() {
	c.allocMigrateLock.Lock()
	defer c.allocMigrateLock.Unlock()
	c.allocMigrateStopped = true
	if c.allocMigrateListener != nil {
		c.allocMigrateListener.close()
		c.allocMigrateListener = nil
	}
}

// allocMigrateAddress returns the published address of the listener of the
// direct path, or "" when it is closed.
func (c *Client) allocMigrateAddress() string {
	c.allocMigrateLock.Lock()
	defer c.allocMigrateLock.Unlock()
	if c.allocMigrateListener == nil {
		return ""
	}
	return c.allocMigrateListener.addr
}

// setAllocMigrateAttribute sets the node attribute with the address of the
// listener of the direct path, or removes it for "", and has the node sent
// to the servers when it changed.
func (c *Client) setAllocMigrateAttribute(addr string) {
	changed := false
	c.UpdateNode(func(node *structs.Node) {
		old, ok := node.Attributes[structs.NodeAttrAllocMigrateAddress]
		switch {
		case addr == "" && ok:
			delete(node.Attributes, structs.NodeAttrAllocMigrateAddress)
			changed = true
		case addr != "" && old != addr:
			if node.Attributes == nil {
				node.Attributes = make(map[string]string)
			}
			node.Attributes[structs.NodeAttrAllocMigrateAddress] = addr
			changed = true
		}
	})
	if changed {
		c.updateNode()
	}
}

// newAllocMigrateListener opens the listener with the current configuration.
// It returns nil and no error when the listener is off.
func (c *Client) newAllocMigrateListener() (*allocMigrateListener, error) {
	conf := c.GetConfig()
	if conf.TLSConfig == nil || !conf.TLSConfig.EnableRPC {
		c.logger.Debug("no listener for the direct copy of allocation data: tls.rpc is off")
		return nil, nil
	}
	if conf.AllocMigrate == nil {
		return nil, nil
	}

	// The listener binds the host of the advertised HTTP address: the
	// client configuration carries no bind address of its own, and the
	// published address must be one the listener is reachable on.
	host, _, err := net.SplitHostPort(conf.Node.HTTPAddr)
	if err != nil {
		return nil, fmt.Errorf("no advertised HTTP address to publish: %w", err)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		return nil, fmt.Errorf("the advertised HTTP address %q names no host", conf.Node.HTTPAddr)
	}

	tlsConf, err := allocMigrateTLSConfig(conf.TLSConfig, conf.Region)
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(conf.AllocMigrate.Port)))
	if err != nil {
		return nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port

	return &allocMigrateListener{
		c:         c,
		snap:      &Allocations{c: c},
		logger:    c.logger.Named("alloc_migrate"),
		ln:        tls.NewListener(ln, tlsConf),
		addr:      net.JoinHostPort(host, strconv.Itoa(port)),
		transfers: newTransferSlots(allocMigrateMaxTransfers, allocMigrateSlotWait),
		conns:     make(chan struct{}, allocMigrateMaxConns),
		perIP:     connlimit.NewLimiter(connlimit.Config{MaxConnsPerClientIP: allocMigrateMaxConnsPerIP}),
		stopCh:    make(chan struct{}),
		open:      make(map[net.Conn]struct{}),
	}, nil
}

// allocMigrateTLSConfig returns the TLS configuration of the listener: the
// agent's certificate, a required client certificate of the CA, the protocol
// AllocDirectSnapshotALPN, and a peer named client.<region>.norca.
func allocMigrateTLSConfig(tc *nconfig.TLSConfig, region string) (*tls.Config, error) {
	tw, err := tlsutil.NewTLSConfiguration(tc, true, true)
	if err != nil {
		return nil, err
	}
	incoming, err := tw.IncomingTLSConfig()
	if err != nil {
		return nil, err
	}

	conf := incoming.Clone()
	conf.ClientAuth = tls.RequireAndVerifyClientCert
	conf.NextProtos = []string{cstructs.AllocDirectSnapshotALPN}
	conf.MinVersion = max(conf.MinVersion, tls.VersionTLS12)

	// In VerifyConnection, after the checks of the agent's configuration
	// (the distrusted CAs): it runs on every handshake, a resumed session
	// too, which VerifyPeerCertificate does not.
	peerName := "client." + region + ".norca"
	conf.VerifyConnection = tlsutil.ChainConnectionVerifiers(incoming.VerifyConnection, func(cs tls.ConnectionState) error {
		// A peer that offers other protocols is refused in the
		// handshake; this refuses one that offers none.
		if cs.NegotiatedProtocol != cstructs.AllocDirectSnapshotALPN {
			return errors.New("the peer did not ask for the protocol " + cstructs.AllocDirectSnapshotALPN)
		}
		return verifyAllocMigratePeer(cs.VerifiedChains, peerName)
	})
	return conf, nil
}

// verifyAllocMigratePeer accepts a verified peer certificate with the name
// of a client of the region, as a DNS name or as the common name: the name
// rule of the servers' RPC (rpcNameAndRegionValidator), for clients alone.
func verifyAllocMigratePeer(chains [][]*x509.Certificate, name string) error {
	if len(chains) > 0 && len(chains[0]) > 0 {
		cert := chains[0][0]
		for _, dnsName := range cert.DNSNames {
			if dnsName == name {
				return nil
			}
		}
		if cert.Subject.CommonName == name {
			return nil
		}
	}
	return errors.New("the peer certificate is not that of a client of the region")
}

// serve accepts connections until the listener is closed.
func (l *allocMigrateListener) serve() {
	defer l.wg.Done()

	var wait time.Duration
	for {
		conn, err := l.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || l.isClosed() {
				return
			}
			wait = min(max(2*wait, 5*time.Millisecond), allocMigrateAcceptMaxWait)
			l.logger.Warn("accepting a connection failed", "error", err, "retry_in", wait)
			select {
			case <-time.After(wait):
				continue
			case <-l.stopCh:
				return
			}
		}
		wait = 0

		// Debug: a flood of connections must not flood the log.
		free, err := l.perIP.Accept(connprefix.ForLimit(conn))
		if err != nil {
			l.logger.Debug("closing a new connection", "remote", conn.RemoteAddr(), "error", err,
				"limit", allocMigrateMaxConnsPerIP)
			conn.Close()
			continue
		}
		if !l.track(conn) {
			conn.Close()
			free()
			return
		}
		go l.handle(conn, free)
	}
}

// track records an open connection, and counts it in the wait group; it
// reports false when the listener is closed.
func (l *allocMigrateListener) track(conn net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.open[conn] = struct{}{}
	l.wg.Add(1)
	return true
}

func (l *allocMigrateListener) untrack(conn net.Conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.open, conn)
}

func (l *allocMigrateListener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// close closes the listener and its connections, which cuts the transfers
// in flight and ends the wait of the requests that wait for a transfer, and
// waits for their goroutines to end.
func (l *allocMigrateListener) close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	close(l.stopCh)
	_ = l.ln.Close()
	for conn := range l.open {
		_ = conn.Close()
	}
	l.mu.Unlock()

	l.wg.Wait()
}

// handle serves one connection: the handshake, one request, the snapshot.
// free releases its place in the per-IP limit.
func (l *allocMigrateListener) handle(conn net.Conn, free func()) {
	defer l.wg.Done()
	defer free()
	defer l.untrack(conn)
	defer conn.Close()

	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return
	}
	if err := conn.SetDeadline(time.Now().Add(allocMigrateHandshakeTimeout)); err != nil {
		return
	}
	if err := tlsConn.Handshake(); err != nil {
		l.logger.Debug("TLS handshake failed", "remote", conn.RemoteAddr(), "error", err)
		return
	}

	encoder := codec.NewEncoder(&idleDeadlineWriter{conn: conn, timeout: allocMigrateIdleTimeout}, structs.MsgpackHandle)

	// Only a peer with a client certificate of the region gets here.
	select {
	case l.conns <- struct{}{}:
		defer func() { <-l.conns }()
	default:
		l.logger.Debug("too many connections; refusing one", "remote", conn.RemoteAddr(), "limit", allocMigrateMaxConns)
		// The request is read first, so that closing with it unread does
		// not reset the connection before the peer reads the answer.
		if _, err := readMsgpackValue(conn, allocMigrateMaxRequestSize); err == nil {
			handleStreamResultError(errAllocMigrateBusy, pointer.Of(int64(503)), encoder)
		}
		return
	}

	if err := conn.SetDeadline(time.Now().Add(allocMigrateIdleTimeout)); err != nil {
		return
	}
	code, err := l.serveRequest(conn, encoder)
	if err == nil {
		return
	}
	// A refused request is the peer's fault, or an attack: Debug, so that it
	// cannot flood the log.
	if code != nil && (*code == 400 || *code == 403) {
		l.logger.Debug("refused a request for the snapshot of an allocation", "remote", conn.RemoteAddr(),
			"code", *code, "error", err)
	} else {
		l.logger.Warn("sending the snapshot of an allocation directly failed", "remote", conn.RemoteAddr(), "error", err)
	}
	if code != nil {
		handleStreamResultError(err, code, encoder)
	}
}

func (l *allocMigrateListener) serveRequest(conn net.Conn, encoder *codec.Encoder) (*int64, error) {
	raw, err := readMsgpackValue(conn, allocMigrateMaxRequestSize)
	if err != nil {
		if errors.Is(err, errAllocMigrateBadRequest) {
			return pointer.Of(int64(400)), err
		}
		// The peer went away or sent nothing in time.
		l.logger.Debug("reading the request failed", "remote", conn.RemoteAddr(), "error", err)
		return nil, nil
	}
	var req cstructs.AllocDirectSnapshotRequest
	if err := codec.NewDecoderBytes(raw, structs.MsgpackHandle).Decode(&req); err != nil {
		return pointer.Of(int64(400)), fmt.Errorf("%w: %v", errAllocMigrateBadRequest, err)
	}

	// The request is read; from here on idleDeadlineWriter bounds every
	// write, allocMigrateSlotWait the wait for a transfer, and nothing more
	// is read.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}

	if req.AllocID == "" {
		return pointer.Of(int64(400)), allocIDNotPresentErr
	}
	if !l.c.validateDirectMigrateTokens(&req) {
		return pointer.Of(int64(403)), structs.ErrPermissionDenied
	}

	// Only here, after the certificate and the tokens, may a request wait.
	if err := l.waitForTransfer(conn); err != nil {
		if errors.Is(err, errAllocMigrateBusy) {
			return pointer.Of(int64(503)), err
		}
		// The listener closed the connection, or the peer went away:
		// there is no one to answer.
		l.logger.Debug("the request ended while it waited for a transfer", "remote", conn.RemoteAddr(), "error", err)
		return nil, nil
	}
	defer l.transfers.release()

	return l.snap.sendSnapshot(encoder, req.AllocID)
}

// waitForTransfer takes a transfer for the request on conn. When all are
// taken it waits for one (transferSlots.acquire) and reads from conn
// meanwhile, so that a peer that goes away leaves the queue at once and frees
// its connection. It returns errAllocMigrateBusy when the wait ended without
// a transfer, errAllocMigratePeerGone when the peer went away, and
// net.ErrClosed when the listener closed.
func (l *allocMigrateListener) waitForTransfer(conn net.Conn) error {
	if l.transfers.tryAcquire() {
		return nil
	}

	gone, stopWatch := watchPeerGone(conn)
	ok := l.transfers.acquire(l.stopCh, gone)
	if err := stopWatch(); err != nil {
		if ok {
			l.transfers.release()
		}
		return err
	}
	switch {
	case ok:
		return nil
	case l.isClosed():
		return net.ErrClosed
	case isClosedChan(gone):
		return errAllocMigratePeerGone
	default:
		return errAllocMigrateBusy
	}
}

// watchPeerGone reads from conn in a goroutine until stop is called. The
// protocol sends nothing after the request, so a read that ends, with EOF,
// an error or a byte, means that the peer went away (or broke the
// protocol): gone is closed then. stop ends the read with a read deadline in
// the past, waits for the goroutine to end, and clears the deadline, so that
// nothing reads from conn afterwards. A read that ends with a timeout leaves
// a TLS connection usable.
func watchPeerGone(conn net.Conn) (<-chan struct{}, func() error) {
	gone := make(chan struct{})
	done := make(chan struct{})
	var stopping atomic.Bool
	go func() {
		defer close(done)
		var b [1]byte
		_, _ = conn.Read(b[:])
		if !stopping.Load() {
			close(gone)
		}
	}()

	stop := func() error {
		stopping.Store(true)
		// It fails only on a closed connection, whose read has ended
		// too.
		err := conn.SetReadDeadline(time.Unix(1, 0))
		<-done
		if err != nil {
			return err
		}
		return conn.SetReadDeadline(time.Time{})
	}
	return gone, stop
}

func isClosedChan(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// transferSlots counts the transfers of the listener. A request that finds
// them all taken waits for one, in the order the requests came: a freed
// transfer passes straight to the request that waits longest, so a later
// request cannot take it first. A waiting request holds no transfer.
type transferSlots struct {
	mu      sync.Mutex
	free    int
	wait    time.Duration
	waiters []chan struct{} // oldest first; closed when handed a transfer
}

func newTransferSlots(n int, wait time.Duration) *transferSlots {
	return &transferSlots{free: n, wait: wait}
}

// tryAcquire takes a free transfer, without waiting. It reports whether it
// took one, which the caller then releases.
func (s *transferSlots) tryAcquire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tryAcquireLocked()
}

func (s *transferSlots) tryAcquireLocked() bool {
	// A free transfer means that no one waits: release hands a transfer to
	// a waiter before it frees one.
	if s.free > 0 {
		s.free--
		return true
	}
	return false
}

// acquire takes a transfer. When none is free it waits for one, for about
// the wait of s, and gives up when stop or gone is closed (the listener
// closes, the peer went away). It reports whether it took a transfer, which
// the caller then releases. A transfer handed over just as the wait ends is
// kept, so the wait may last a little longer than the wait of s.
func (s *transferSlots) acquire(stop, gone <-chan struct{}) bool {
	s.mu.Lock()
	if s.tryAcquireLocked() {
		s.mu.Unlock()
		return true
	}
	wait := s.wait
	if wait <= 0 {
		s.mu.Unlock()
		return false
	}
	ready := make(chan struct{})
	s.waiters = append(s.waiters, ready)
	s.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	stopped := false
	select {
	case <-ready:
		return true
	case <-timer.C:
	case <-stop:
		stopped = true
	case <-gone:
		stopped = true
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.Index(s.waiters, ready); i >= 0 {
		s.waiters = slices.Delete(s.waiters, i, i+1)
		return false
	}
	// release handed this request a transfer as it gave up. It keeps it
	// when its wait ended, and passes it on when the listener closes or
	// the peer went away.
	if stopped {
		s.releaseLocked()
		return false
	}
	return true
}

// release returns a transfer: to the request that waits longest, or to the
// free ones.
func (s *transferSlots) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLocked()
}

func (s *transferSlots) releaseLocked() {
	if len(s.waiters) == 0 {
		s.free++
		return
	}
	close(s.waiters[0])
	s.waiters = slices.Delete(s.waiters, 0, 1)
}

// validateDirectMigrateTokens reports whether the request carries the migrate
// token of its allocation and the direct token of the allocation for the
// datacenter of this node. Both are checked whether or not ACLs are on.
func (c *Client) validateDirectMigrateTokens(req *cstructs.AllocDirectSnapshotRequest) bool {
	node := c.Node()
	migrateOK := structs.CompareMigrateToken(req.AllocID, node.SecretID, req.MigrateToken)
	directOK := structs.CompareDirectMigrateToken(req.AllocID, node.Datacenter, node.SecretID, req.DirectToken)
	return migrateOK && directOK
}

// idleDeadlineWriter gives every write to the connection a deadline, so that
// a peer that stops reading frees its transfer.
type idleDeadlineWriter struct {
	conn    net.Conn
	timeout time.Duration
}

func (w *idleDeadlineWriter) Write(p []byte) (int, error) {
	if err := w.conn.SetWriteDeadline(time.Now().Add(w.timeout)); err != nil {
		return 0, err
	}
	return w.conn.Write(p)
}

// readMsgpackValue reads one msgpack value of at most limit bytes from r and
// returns its encoding. It checks every length the value declares against
// the limit before it reads, so that a peer cannot make the decoder allocate
// what the length claims. Extension types are refused.
func readMsgpackValue(r io.Reader, limit int) ([]byte, error) {
	s := &msgpackScanner{r: bufio.NewReaderSize(r, 512), limit: limit}
	if err := s.value(0); err != nil {
		return nil, err
	}
	return s.buf, nil
}

type msgpackScanner struct {
	r     *bufio.Reader
	buf   []byte
	limit int
}

// msgpackMaxDepth bounds the nesting of a request.
const msgpackMaxDepth = 4

func (s *msgpackScanner) take(n uint64) ([]byte, error) {
	if n > uint64(s.limit-len(s.buf)) {
		return nil, fmt.Errorf("%w: larger than %d bytes", errAllocMigrateBadRequest, s.limit)
	}
	start := len(s.buf)
	s.buf = append(s.buf, make([]byte, n)...)
	if _, err := io.ReadFull(s.r, s.buf[start:]); err != nil {
		return nil, err
	}
	return s.buf[start:], nil
}

func (s *msgpackScanner) length(size uint64) (uint64, error) {
	b, err := s.take(size)
	if err != nil {
		return 0, err
	}
	var n uint64
	for _, c := range b {
		n = n<<8 | uint64(c)
	}
	return n, nil
}

func (s *msgpackScanner) items(n uint64, depth int) error {
	if depth >= msgpackMaxDepth {
		return fmt.Errorf("%w: nested too deep", errAllocMigrateBadRequest)
	}
	// Every item takes at least one byte.
	if n > uint64(s.limit) {
		return fmt.Errorf("%w: larger than %d bytes", errAllocMigrateBadRequest, s.limit)
	}
	for i := uint64(0); i < n; i++ {
		if err := s.value(depth + 1); err != nil {
			return err
		}
	}
	return nil
}

func (s *msgpackScanner) value(depth int) error {
	b, err := s.take(1)
	if err != nil {
		return err
	}
	t := b[0]
	switch {
	case t <= 0x7f, t >= 0xe0: // positive and negative fixint
		return nil
	case t <= 0x8f: // fixmap
		return s.items(2*uint64(t&0x0f), depth)
	case t <= 0x9f: // fixarray
		return s.items(uint64(t&0x0f), depth)
	case t <= 0xbf: // fixstr
		_, err := s.take(uint64(t & 0x1f))
		return err
	}

	var size, n uint64
	switch t {
	case 0xc0, 0xc2, 0xc3: // nil, false, true
		return nil
	case 0xcc, 0xd0: // uint8, int8
		_, err := s.take(1)
		return err
	case 0xcd, 0xd1: // uint16, int16
		_, err := s.take(2)
		return err
	case 0xca, 0xce, 0xd2: // float32, uint32, int32
		_, err := s.take(4)
		return err
	case 0xcb, 0xcf, 0xd3: // float64, uint64, int64
		_, err := s.take(8)
		return err
	case 0xc4, 0xd9: // bin8, str8
		size = 1
	case 0xc5, 0xda: // bin16, str16
		size = 2
	case 0xc6, 0xdb: // bin32, str32
		size = 4
	case 0xdc, 0xdd: // array16, array32
		if n, err = s.length(2 << (t - 0xdc)); err != nil {
			return err
		}
		return s.items(n, depth)
	case 0xde, 0xdf: // map16, map32
		if n, err = s.length(2 << (t - 0xde)); err != nil {
			return err
		}
		return s.items(2*n, depth)
	default:
		return fmt.Errorf("%w: unexpected msgpack type 0x%x", errAllocMigrateBadRequest, t)
	}
	if n, err = s.length(size); err != nil {
		return err
	}
	_, err = s.take(n)
	return err
}
