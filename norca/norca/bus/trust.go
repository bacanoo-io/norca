// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

const (
	// routeTrustMax bounds the dialled routes routeTrust remembers.
	routeTrustMax = 256

	// routeWatchInterval is how often the routes are checked for one from
	// before the last redial (routeWatchLoop). The wait doubles, up to
	// routeWatchMaxInterval, while one is there at every check.
	routeWatchInterval    = time.Second
	routeWatchMaxInterval = time.Minute
)

// routeTrust remembers the route connections with the TLS state they were
// verified with, so that a reloaded TLS configuration checks them again
// (ReloadTLS): a route the new configuration refuses (a distrusted or
// removed CA) is closed, as a new handshake would be refused. NATS has no
// way to close a route, so the routes this server accepted are remembered
// by their connection, which is closed directly, and the routes it dialled
// by the certificate of the peer: when one of them is refused, the routes
// this server dialled are made again.
type routeTrust struct {
	mu sync.Mutex

	// accepted are the routes this server accepted.
	accepted map[net.Conn]acceptedRoute

	// dialled are the routes this server dialled, by the SHA-256 of the
	// peer's certificate; overflow is set when one was not remembered
	// because there were routeTrustMax already.
	dialled  map[[32]byte]tls.ConnectionState
	overflow bool

	// verify is the route verification of the last reload, nil before the
	// first one. A handshake that began under an older configuration may end
	// after recheck: it is checked with verify too, when it is remembered.
	verify func(tls.ConnectionState) error
}

type acceptedRoute struct {
	state tls.ConnectionState
	at    time.Time
}

// wrap returns the route TLS configuration given to NATS: base, with the
// verified routes remembered. Nil stays nil.
func (t *routeTrust) wrap(base *tls.Config) *tls.Config {
	if base == nil {
		return nil
	}
	verify := base.VerifyConnection
	check := func(cs tls.ConnectionState) error {
		if verify == nil {
			return nil
		}
		return verify(cs)
	}
	conf := base.Clone()
	// Used when this server dials: the accepting side uses the
	// configuration of the connection below.
	conf.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := check(cs); err != nil {
			return err
		}
		return t.dialledRoute(cs)
	}
	conf.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		c := base.Clone()
		conn := hello.Conn
		c.VerifyConnection = func(cs tls.ConnectionState) error {
			if err := check(cs); err != nil {
				return err
			}
			return t.acceptedRoute(conn, cs)
		}
		return c, nil
	}
	return conf
}

// dialledRoute remembers a route this server dialled, unless the last reload
// refuses it.
func (t *routeTrust) dialledRoute(cs tls.ConnectionState) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.verifyLocked(cs); err != nil {
		return err
	}
	if len(cs.PeerCertificates) == 0 {
		return nil
	}
	key := sha256.Sum256(cs.PeerCertificates[0].Raw)
	if t.dialled == nil {
		t.dialled = map[[32]byte]tls.ConnectionState{}
	}
	if _, ok := t.dialled[key]; !ok && len(t.dialled) >= routeTrustMax {
		t.overflow = true
		return nil
	}
	t.dialled[key] = cs
	return nil
}

// acceptedRoute remembers a route this server accepted, unless the last
// reload refuses it.
func (t *routeTrust) acceptedRoute(conn net.Conn, cs tls.ConnectionState) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.verifyLocked(cs); err != nil {
		return err
	}
	if conn == nil {
		return nil
	}
	if t.accepted == nil {
		t.accepted = map[net.Conn]acceptedRoute{}
	}
	t.accepted[conn] = acceptedRoute{state: cs, at: time.Now()}
	return nil
}

func (t *routeTrust) verifyLocked(cs tls.ConnectionState) error {
	if t.verify == nil {
		return nil
	}
	return t.verify(cs)
}

// prune forgets the accepted routes that are closed: not among the live
// remote addresses and older than connectGrace (a route in its handshake is
// not listed yet).
func (t *routeTrust) prune(live map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for conn, r := range t.accepted {
		if !live[conn.RemoteAddr().String()] && time.Since(r.at) > connectGrace {
			delete(t.accepted, conn)
		}
	}
}

// recheck checks the remembered routes with verify, the route verification
// of a reloaded configuration. It closes the accepted routes it refuses and
// returns them, and reports whether the dialled routes must be made again:
// one of them is refused, or not all were remembered. The dialled routes
// are forgotten then; they are remembered again when they are made. The
// handshakes that end from now on are checked with verify as well.
func (t *routeTrust) recheck(verify func(tls.ConnectionState) error) (closed []net.Conn, redial bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.verify = verify
	for conn, r := range t.accepted {
		if t.verifyLocked(r.state) != nil {
			_ = conn.Close()
			delete(t.accepted, conn)
			closed = append(closed, conn)
		}
	}
	redial = t.overflow
	for _, cs := range t.dialled {
		if t.verifyLocked(cs) != nil {
			redial = true
		}
	}
	if redial {
		t.dialled, t.overflow = nil, false
	}
	return closed, redial
}

// verifyPeerAgain checks the certificate a client or leaf node connection
// presented against conf, as its handshake would be checked now: the chain
// to the client CAs and the check of the configuration (the distrusted
// CAs). A connection that presented no certificate passes: it is
// authenticated by its credentials, not by TLS.
func verifyPeerAgain(conf *tls.Config, cs *tls.ConnectionState) error {
	if conf == nil || cs == nil || len(cs.PeerCertificates) == 0 {
		return nil
	}
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	chains, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots:         conf.ClientCAs,
		Intermediates: inter,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return err
	}
	if conf.VerifyConnection == nil {
		return nil
	}
	again := *cs
	again.VerifiedChains = chains
	return conf.VerifyConnection(again)
}

// liveRoutes returns the remote addresses of the routes of the embedded
// server. The caller holds nsLock or routesLock.
func (s *Server) liveRoutes() map[string]bool {
	live := map[string]bool{}
	routez, err := s.ns.Routez(nil)
	if err != nil {
		return live
	}
	for _, r := range routez.Routes {
		live[net.JoinHostPort(r.IP, strconv.Itoa(r.Port))] = true
	}
	return live
}

// recheckTrust checks the open connections against the TLS configuration
// ReloadTLS just applied, and closes those a new handshake would refuse:
// clients and leaf nodes by the certificate they presented, routes as
// routeTrust says. The caller holds routesLock.
//
// NATS (v2.15) closes the client connections itself on any reload of its
// options (it reloads the authorization, and the users the custom
// authentication registers are not in its list): they reconnect under the
// new configuration. It keeps the leaf nodes, which are all in reader
// accounts: reload closes them. The check of the clients stays for a NATS
// that keeps them. The routes NATS keeps.
func (s *Server) recheckTrust(clientTLS, clusterTLS *tls.Config) error {
	s.l.Lock()
	var refused []uint64
	for id, c := range s.clients {
		if err := verifyPeerAgain(clientTLS, c.creds.TLS); err != nil {
			s.logger.Info("closing a bus connection whose certificate the reloaded TLS configuration refuses",
				"identity", c.grant.Kind+":"+c.grant.Name, "remote", addrString(c.creds.Remote), "error", err)
			refused = append(refused, id)
			delete(s.clients, id)
		}
	}
	s.l.Unlock()
	for _, id := range refused {
		if err := s.ns.DisconnectClientByID(id); err != nil {
			s.logger.Debug("failed to close a bus connection", "connection_id", id, "error", err)
		}
	}

	if clusterTLS == nil || !s.clustered {
		return nil
	}
	s.trust.prune(s.liveRoutes())
	closed, redial := s.trust.recheck(clusterTLS.VerifyConnection)
	for _, conn := range closed {
		s.logger.Info("closed a route whose certificate the reloaded TLS configuration refuses", "remote", conn.RemoteAddr().String())
	}
	if !redial {
		return nil
	}
	s.logger.Info("making the routes this server dialled again under the reloaded TLS configuration")
	if s.redialledAt.IsZero() {
		go s.routeWatchLoop()
	}
	s.redialledAt = time.Now()
	return s.redialRoutes()
}

// redialRoutes makes the routes this server dialled again: NATS closes the
// routes of the URLs a reload removes, and dials the ones it adds. A route to
// a server that this one learned of from another has a URL that is not
// configured, so it is added before it is removed. After an error
// routeWatchLoop tries again. The caller holds routesLock.
func (s *Server) redialRoutes() error {
	s.redialPending = true
	configured := s.opts.Routes
	steps := [][]*url.URL{s.routeURLs(nil), configured}
	if learned := s.learnedRoutes(); len(learned) > 0 {
		steps = slices.Insert(steps, 0, slices.Concat(configured, learned))
	}
	var opts *natsserver.Options
	for _, routes := range steps {
		opts = s.opts.Clone()
		opts.Routes = routes
		if err := s.reload(s.ns, opts); err != nil {
			return err
		}
	}
	s.opts = opts
	s.redialPending = false
	return nil
}

// learnedRoutes returns the URLs of the routes this server dialled that are
// not configured, as nats-server makes them of the address in the INFO of the
// other server. The caller holds routesLock.
func (s *Server) learnedRoutes() []*url.URL {
	var urls []*url.URL
	known := map[string]bool{}
	for _, r := range s.dialledRoutes() {
		host := net.JoinHostPort(r.IP, strconv.Itoa(r.Port))
		if !r.IsConfigured && !known[host] {
			known[host] = true
			urls = append(urls, &url.URL{Scheme: "nats-route", Host: host, Path: "/"})
		}
	}
	return urls
}

// dialledRoutes returns the routes of the embedded server that this server
// dialled. The caller holds routesLock.
func (s *Server) dialledRoutes() []*natsserver.RouteInfo {
	routez, err := s.ns.Routez(nil)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(routez.Routes, func(r *natsserver.RouteInfo) bool { return !r.DidSolicit })
}

// routeWatchLoop makes the dialled routes again whenever one from before the
// last redial is there, until the bus shuts down. nats-server lists a route,
// and closes it when its URL is removed, only once the other server has sent
// its INFO, for which it may take any time after the TLS handshake.
func (s *Server) routeWatchLoop() {
	wait := routeWatchInterval
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-timer.C:
		}
		if s.closeLateRoutes() {
			wait = min(2*wait, routeWatchMaxInterval)
		} else {
			wait = routeWatchInterval
		}
		timer.Reset(wait)
	}
}

// closeLateRoutes makes the dialled routes again when one from before the last
// redial is there, or when the last redial failed, and reports whether it did.
func (s *Server) closeLateRoutes() bool {
	s.routesLock.Lock()
	defer s.routesLock.Unlock()
	if s.ns == nil {
		return false
	}
	late := func(r *natsserver.RouteInfo) bool { return r.Start.Before(s.redialledAt) }
	if !s.redialPending && !slices.ContainsFunc(s.dialledRoutes(), late) {
		return false
	}
	s.logger.Warn("making the routes this server dialled again: one from before the TLS configuration was reloaded was still there")
	if err := s.redialRoutes(); err != nil {
		s.logger.Warn("failed to make the routes again, trying once more", "error", err)
	}
	return true
}
