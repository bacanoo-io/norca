// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/hashicorp/serf/serf"
)

// federationState is the server's view of the agent federation block and the
// channels that wake the loops working from it: the remote loop, which keeps
// the leaf remote of the bus in line with the block and the Serf tags, and
// the reconcile loop of the Raft leader, which keeps the streams and mirrors
// in line. Both channels hold one signal at most, so a burst of reloads makes
// one pass.
type federationState struct {
	l   sync.RWMutex
	cfg *config.FederationConfig

	reconcile chan struct{}
	remote    chan struct{}

	// warnedPointer is the revision of the last value on the key current
	// that was logged as no valid pointer (logInvalidFederationPointer).
	warnedPointer atomic.Uint64

	// oldOriginState is the last state of the new origin that this region
	// logged while it kept the copy another origin left, the sources of an
	// old origin or the mirrors of a spoke (noteOldOriginState), "" when
	// none.
	oldOriginState atomic.Pointer[string]

	// lackingObject is the object the pointer of the region's source of the
	// config names and the region does not hold, as logged last
	// (noteFederationObjectLacking), "" when none.
	lackingObject atomic.Pointer[string]

	// passes counts the passes of the reconcile loop, failed ones included.
	passes atomic.Uint64

	// pointerWatches counts the watches of the key current the leader
	// started (federationPointerWatch), restarts included.
	pointerWatches atomic.Uint64

	// health is what the reconcile learned of the health of the mirrors and
	// durables in the passes before (federationHealth).
	health *federationHealth

	// carryFailed is the stream whose carry-over from the standalone store
	// failed last. Before the next try it is deleted only when it is a failed
	// restore (bus.DeleteFailedRestore); a live stream of the name is kept
	// (carryOverFederation). Only busCarryOverLoop uses it.
	carryFailed string

	// setBusRegions applies a region list to the accounts of the bus
	// (syncFederationBusRegions); nil is bus.Server.SetFederationRegions.
	// Tests replace it, under l, to make the bus fail.
	setBusRegions func(regions []string) error

	// busRegions serialises syncFederationBusRegions: the block is read and
	// its list given to the bus under it, so a call never gives the bus the
	// list of a block that a later reload already replaced.
	busRegions sync.Mutex

	// busRegionsFailed is whether the bus refused the region list last
	// (syncFederationBusRegions), for the log of the remote loop.
	busRegionsFailed atomic.Bool
}

// newFederationState returns the state for the block of the configuration
// (nil when the federation is off).
func newFederationState(cfg *config.FederationConfig) federationState {
	return federationState{
		cfg:       cfg.Copy(),
		reconcile: make(chan struct{}, 1),
		remote:    make(chan struct{}, 1),
		health:    newFederationHealth(),
	}
}

// federationConfig returns a copy of the federation block in use, nil when
// the federation is off.
func (s *Server) federationConfig() *config.FederationConfig {
	s.federation.l.RLock()
	defer s.federation.l.RUnlock()
	return s.federation.cfg.Copy()
}

// signalFederationReconcile wakes the reconcile loop; it never blocks.
func (s *Server) signalFederationReconcile() {
	select {
	case s.federation.reconcile <- struct{}{}:
	default:
	}
}

// signalFederationRemote wakes the remote loop; it never blocks.
func (s *Server) signalFederationRemote() {
	select {
	case s.federation.remote <- struct{}{}:
	default:
	}
}

// reloadFederation applies a changed federation block. Adding or removing the
// whole block needs a restart, since the leaf listener of the bus can't be
// started or stopped by a NATS reload: it only warns. Otherwise the new keys
// apply at once, and the remote and reconcile loops are woken.
//
// The accounts of the bus and the grants of the links follow the region list
// only:
//
//   - An origin move changes no account and no grant. The remote loop dials
//     the new origin, and the reconcile moves the packages and the config.
//   - A region-list change reloads the accounts of the bus with the pairs of
//     the new list (bus.Server.SetFederationRegions), and the clients of the
//     bus reconnect. The grant of a link names the pairs of the list, so
//     Revalidate then closes every link whose grant changed, which is all of
//     them, and the spokes dial again with the new grant. A spoke sends the
//     hub no subscription outside the grant its link was given, so a spoke
//     that takes the change before the hub keeps its link until then.
//   - No mirror is made again: a mirror follows the durable of its pair,
//     which the change keeps. The reconcile makes the durables of an added
//     region on its next pass, and deletes those of a dropped region, and the
//     mirrors of its streams.
//
// The bus gets the list on every reload, not only when the set changed: the
// same set changes nothing, and a set the bus failed to take before is taken
// now. The authorizer grants by the new block at once, so the accounts must
// not stay on the old list: when the bus refuses the list, the remote loop
// gives it again on every pass until the bus takes it
// (syncFederationBusRegions), with no further reload. The error of the bus
// is returned; the connections are validated again all the same.
func (s *Server) reloadFederation(cfg *config.FederationConfig) error {
	s.federation.l.Lock()
	old := s.federation.cfg
	if (old == nil) != (cfg == nil) {
		s.federation.l.Unlock()
		s.logger.Warn("the federation block applies only after a restart")
		return nil
	}
	if old == nil {
		s.federation.l.Unlock()
		return nil
	}
	s.federation.cfg = cfg.Copy()
	s.federation.l.Unlock()

	s.signalFederationRemote()
	s.signalFederationReconcile()
	if s.bus == nil {
		return nil
	}
	err := s.syncFederationBusRegions()
	if federationGrantChanged(old, cfg) {
		s.bus.Revalidate()
	}
	return err
}

// syncFederationBusRegions gives the bus the region list of the federation
// block in use (bus.Server.SetFederationRegions): the accounts FEDERATION and
// FEDLINK get the exports and imports of its pairs. The same set changes
// nothing in the bus and reloads nothing, so it is called on every reload of
// the block and on every pass of the remote loop: a list the bus refused, on
// a reload that failed, is given again until the bus takes it.
//
// The calls run one after the other (busRegions), each with the list of the
// block as it is when its turn comes, so the bus always ends on the list of
// the newest block. Nothing is done on a server without the bus or without
// the block.
func (s *Server) syncFederationBusRegions() error {
	if s.bus == nil {
		return nil
	}
	s.federation.busRegions.Lock()
	defer s.federation.busRegions.Unlock()

	s.federation.l.RLock()
	cfg := s.federation.cfg
	setRegions := s.federation.setBusRegions
	var regions []string
	if cfg != nil {
		regions = slices.Clone(cfg.Regions)
	}
	s.federation.l.RUnlock()
	if cfg == nil {
		return nil
	}
	if setRegions == nil {
		setRegions = s.bus.SetFederationRegions
	}
	if err := setRegions(regions); err != nil {
		s.federation.busRegionsFailed.Store(true)
		return fmt.Errorf("setting the federation regions %v of the bus: %w", regions, err)
	}
	if s.federation.busRegionsFailed.Swap(false) {
		s.logger.Info("federation: the bus took the region list it had refused", "regions", regions)
	}
	return nil
}

// federationGrantChanged reports whether the grant of the links differs: it
// depends on the set of regions, not on the origin or the order.
func federationGrantChanged(old, updated *config.FederationConfig) bool {
	var a, b []string
	if old != nil {
		a = slices.Sorted(slices.Values(old.Regions))
	}
	if updated != nil {
		b = slices.Sorted(slices.Values(updated.Regions))
	}
	return !slices.Equal(slices.Compact(a), slices.Compact(b))
}

// federationRemoteDefault is the period of the remote loop when
// Config.FederationRemoteInterval is zero.
const federationRemoteDefault = 30 * time.Second

// busFederationTrust is what the links of the federation are checked with,
// made from the agent TLS configuration: the pool of the CA, the checks of
// the incoming TLS configuration (the distrusted CAs) and the client
// certificate of the server. generation counts the TLS reloads; remote holds
// the TLS configuration of the remote of each origin (remoteTLS). It is
// replaced as a whole on a TLS reload (Server.busFedTrust).
type busFederationTrust struct {
	pool          *x509.CertPool
	checks        tlsutil.ConnectionVerifier
	getClientCert func(*tls.CertificateRequestInfo) (*tls.Certificate, error)
	generation    uint64

	// minVersion and cipherSuites are those of the agent configuration.
	minVersion   uint16
	cipherSuites []uint16

	// verified is the last hub the remote verified. The trusts of the
	// generations share it, so the next one checks the hub of the open link
	// again (recheckFederationHub).
	verified *atomic.Pointer[federationHubState]

	l      sync.Mutex
	remote map[string]*tls.Config
}

// federationHubState is the TLS state of the last handshake of the remote
// whose hub certificate was verified, with the origin and the generation of
// the trust it was verified for.
type federationHubState struct {
	origin     string
	generation uint64
	cs         tls.ConnectionState
}

// newBusFederationTrust makes the trust of the links from the agent TLS
// configuration, which must have the TLS of the RPC on.
func newBusFederationTrust(conf *config.TLSConfig, generation uint64) (*busFederationTrust, error) {
	if conf == nil || !conf.EnableRPC {
		return nil, errors.New("the federation needs tls.rpc")
	}
	tlsConf, err := tlsutil.NewTLSConfiguration(conf, true, true)
	if err != nil {
		return nil, err
	}
	incoming, err := tlsConf.IncomingTLSConfig()
	if err != nil {
		return nil, err
	}
	outgoing, err := tlsConf.OutgoingTLSConfig()
	if err != nil {
		return nil, err
	}
	if outgoing == nil || outgoing.GetClientCertificate == nil {
		return nil, errors.New("the federation needs the certificate of the server")
	}
	return &busFederationTrust{
		pool:          incoming.ClientCAs,
		checks:        incoming.VerifyConnection,
		getClientCert: outgoing.GetClientCertificate,
		generation:    generation,
		minVersion:    outgoing.MinVersion,
		cipherSuites:  outgoing.CipherSuites,
		verified:      new(atomic.Pointer[federationHubState]),
		remote:        map[string]*tls.Config{},
	}, nil
}

// federationServerName is the name the certificate of a server of the region
// carries.
func federationServerName(region string) string {
	return "server." + region + ".norca"
}

// leafRegion returns the region of a leaf that dials this server: its
// certificate must chain to the pool (any key usage, as the routes) and name
// server.<r>.norca for exactly one region r of the list other than own. The
// checks of the incoming configuration (the distrusted CAs) run on the chains
// verified here, so a resumed session or a stored state (Revalidate) is
// checked against the current trust.
func (t *busFederationTrust) leafRegion(cs *tls.ConnectionState, own string, regions []string) (string, error) {
	if cs == nil || len(cs.PeerCertificates) == 0 {
		return "", errors.New("bus federation link: no certificate")
	}
	if err := verifyBusPeer(*cs, t.pool, tlsutil.ChainConnectionVerifiers(t.checks)); err != nil {
		return "", fmt.Errorf("bus federation link: %w", err)
	}
	var found string
	for _, r := range regions {
		if r == own || cs.PeerCertificates[0].VerifyHostname(federationServerName(r)) != nil {
			continue
		}
		if found != "" && found != r {
			return "", errors.New("bus federation link: the certificate names more than one region of the federation")
		}
		found = r
	}
	if found == "" {
		return "", fmt.Errorf("bus federation link: the certificate names no region of the federation other than %s", own)
	}
	return found, nil
}

// remoteTLS returns the TLS configuration of the remote to the servers of
// origin, made once per origin: the client certificate of the server, and the
// chain and the name server.<origin>.norca of the hub checked by
// VerifyConnection (the remote dials IP addresses, which the certificates
// don't name), with the checks of the incoming configuration on the chains
// it verified. The state of a handshake it verified is kept (verified). NATS
// logs its warning about an insecure leaf remote TLS for it
// (InsecureSkipVerify): the check is VerifyConnection's, as for the routes.
func (t *busFederationTrust) remoteTLS(origin string) *tls.Config {
	t.l.Lock()
	defer t.l.Unlock()
	if conf, ok := t.remote[origin]; ok {
		return conf
	}
	verify := t.hubVerifier(origin)
	verified, generation := t.verified, t.generation
	conf := &tls.Config{
		RootCAs:              t.pool,
		GetClientCertificate: t.getClientCert,
		MinVersion:           t.minVersion,
		CipherSuites:         t.cipherSuites,
		InsecureSkipVerify:   true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if err := verify(cs); err != nil {
				return err
			}
			verified.Store(&federationHubState{origin: origin, generation: generation, cs: cs})
			return nil
		},
	}
	t.remote[origin] = conf
	return conf
}

// hubVerifier checks the certificate of a hub of the origin: a chain of the
// pool naming server.<origin>.norca, with the checks of the incoming
// configuration (busPeerVerifier).
func (t *busFederationTrust) hubVerifier(origin string) tlsutil.ConnectionVerifier {
	return busPeerVerifier("bus federation link", t.pool, []string{federationServerName(origin)}, t.checks)
}

// busFederationGrant authenticates a leaf node without a token: a server of
// another region of the federation, by its certificate (leafRegion). It gets
// the link grant of the account FEDLINK (bus.FederationLinkGrant), which
// depends on the regions of the block and not on the origin. Revalidate runs
// it again with the stored TLS state, so a region dropped from the block or a
// distrusted CA closes the link.
//
// A refusal is bus.ErrFederationLinkRefused, which the bus logs at warning
// level: every refusal of a server with the block, and that of a leaf with a
// client certificate on a server without it. A leaf without a token and
// without a certificate on a server without the block is no federation link:
// it is a change data capture reader that is missing its token.
func (s *Server) busFederationGrant(c bus.Credentials) (*bus.Grant, error) {
	cfg := s.federationConfig()
	if cfg == nil {
		if c.TLS != nil && len(c.TLS.PeerCertificates) > 0 {
			return nil, fmt.Errorf("%w: a leaf node needs a token (a change data capture reader); "+
				"a federation link needs the federation block, which this server has not", bus.ErrFederationLinkRefused)
		}
		return nil, errors.New("a leaf node needs a token")
	}
	trust := s.busFedTrust.Load()
	if trust == nil {
		return nil, fmt.Errorf("%w: a federation link needs the TLS of the RPC", bus.ErrFederationLinkRefused)
	}
	region, err := trust.leafRegion(c.TLS, s.config.Region, cfg.Regions)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", bus.ErrFederationLinkRefused, err)
	}
	return bus.FederationLinkGrant(region, cfg.Regions), nil
}

// federationRemoteLoop keeps the leaf remote of the bus in line with the
// federation block, the servers of the origin in Serf and the TLS
// configuration: now, on the remote signal (a reload of the block or of the
// TLS, a Serf member event) and every FederationRemoteInterval, until stopCh
// closes. A pass that finds the remote unchanged reloads nothing
// (FederationRemote.Equal). Every pass also gives the bus the region list of
// the block (syncFederationBusRegions), which changes nothing unless a reload
// of the block failed to.
func (s *Server) federationRemoteLoop(stopCh <-chan struct{}) {
	ticker := time.NewTicker(federationInterval(s.config.FederationRemoteInterval, federationRemoteDefault))
	defer ticker.Stop()
	for {
		s.updateFederationRemote()
		select {
		case <-stopCh:
			return
		case <-s.federation.remote:
		case <-ticker.C:
		}
	}
}

// updateFederationRemote is one pass of the remote loop. It gives the bus the
// region list of the block first (syncFederationBusRegions): the accounts
// carry the subjects of the links, so they come before the remote. A list the
// bus refuses is logged at error level and tried again on the next pass; the
// remote is set all the same. It then sets the remote of the bus to the
// servers of the origin, with the TLS configuration of the current trust, or
// removes it (the origin itself, or no server of the origin known).
func (s *Server) updateFederationRemote() {
	if err := s.syncFederationBusRegions(); err != nil {
		s.logger.Error("federation: the bus did not take the region list of the block, the next pass of the remote loop tries again",
			"error", err)
	}
	cfg := s.federationConfig()
	trust := s.busFedTrust.Load()
	var remote *bus.FederationRemote
	if urls := federationRemoteURLs(cfg, s.config.Region, s.serf.Members()); len(urls) > 0 {
		if trust == nil {
			// The agent refuses the block without the TLS of the RPC.
			s.logger.Debug("federation: no remote without TLS")
		} else {
			remote = &bus.FederationRemote{
				Origin:        cfg.Origin,
				URLs:          urls,
				TLS:           trust.remoteTLS(cfg.Origin),
				TLSGeneration: trust.generation,
			}
			if err := s.recheckFederationHub(remote, trust); err != nil {
				// Not set: a remote of the new generation would keep the
				// refused link. The next pass checks the hub again.
				s.logger.Error("federation: closing the link to a refused hub failed", "error", err)
				return
			}
		}
	}
	if err := s.bus.SetFederationRemote(remote); err != nil {
		s.logger.Error("federation: setting the leaf remote of the bus failed", "error", err)
	}
}

// recheckFederationHub checks the hub of the open link with the trust of the
// remote about to be set, when that hub was verified by an older generation
// of the trust or for another origin: NATS gives a remote its new TLS
// configuration for the next dial only and keeps the link. It runs on every
// pass until the hub is checked by the current trust, so a dial under the old
// configuration that ends after one pass is checked by the next one.
//
// A hub the trust takes is recorded as verified by it, and keeps its link.
// When the trust refuses it (its CA is distrusted now, say), the remote is
// removed, which closes the link, and the caller sets it again, so the link
// is dialed under the new configuration. When the removal fails, the error is
// returned and the hub stays recorded, so the caller must not set the remote
// (that would keep the link) and the next pass checks again. A remote whose
// URLs change is dialed again by NATS anyway.
func (s *Server) recheckFederationHub(remote *bus.FederationRemote, trust *busFederationTrust) error {
	hub := trust.verified.Load()
	if hub == nil || (hub.generation >= trust.generation && hub.origin == remote.Origin) {
		return nil
	}
	current := s.bus.FederationRemote()
	if current == nil || !current.SameURLs(remote) {
		return nil
	}
	err := trust.hubVerifier(remote.Origin)(hub.cs)
	if err == nil {
		trust.verified.CompareAndSwap(hub, &federationHubState{
			origin:     remote.Origin,
			generation: trust.generation,
			cs:         hub.cs,
		})
		return nil
	}
	s.logger.Warn("federation: the TLS configuration refuses the hub of the open link: dialing it again",
		"origin", remote.Origin, "tls_generation", remote.TLSGeneration, "error", err)
	if err := s.bus.SetFederationRemote(nil); err != nil {
		return fmt.Errorf("removing the leaf remote of the bus: %w", err)
	}
	trust.verified.CompareAndSwap(hub, nil)
	return nil
}

// reloadFederationTrust replaces the trust of the links after a TLS reload
// with one of the next generation, and wakes the remote loop, which gives the
// remote the new TLS configuration. The new trust keeps the last hub the
// remote verified, which the remote loop checks again.
func (s *Server) reloadFederationTrust(conf *config.TLSConfig) error {
	if s.config.Federation == nil {
		return nil
	}
	// The agent reloads one at a time; the swap still makes sure that no
	// generation is given twice.
	for {
		old := s.busFedTrust.Load()
		var generation uint64 = 1
		if old != nil {
			generation = old.generation + 1
		}
		trust, err := newBusFederationTrust(conf, generation)
		if err != nil {
			return err
		}
		if old != nil {
			trust.verified = old.verified
		}
		if s.busFedTrust.CompareAndSwap(old, trust) {
			break
		}
	}
	s.signalFederationRemote()
	return nil
}

// federationRemoteURLs returns the leaf addresses (host:port) of the servers
// of the origin region that this region's leaf remote connects to, sorted and
// each once, as the remote of the bus keeps them:
// none in the origin itself, origin_servers when set, otherwise the leaf port
// (the bus_leaf tag) at the address of every server of the origin in Serf.
// Failed members stay in the list: a server that is down for a while comes
// back to the same address, and the remote of the bus retries the addresses
// in turn; only the members that left are dropped.
func federationRemoteURLs(cfg *config.FederationConfig, own string, members []serf.Member) []string {
	if cfg == nil || own == cfg.Origin {
		return nil
	}
	if len(cfg.OriginServers) > 0 {
		// The block takes host:port and nats-leaf://host:port (no user, the
		// validation refuses one); the remote of the bus adds the scheme.
		urls := make([]string, 0, len(cfg.OriginServers))
		for _, server := range cfg.OriginServers {
			urls = append(urls, config.LeafAddress(server))
		}
		slices.Sort(urls)
		return slices.Compact(urls)
	}
	var urls []string
	for _, m := range members {
		if m.Status != serf.StatusAlive && m.Status != serf.StatusFailed {
			continue
		}
		// Not isNomadServer: it also demands the port and build tags, which
		// this list doesn't need.
		if m.Tags["role"] != "nomad" || m.Tags["region"] != cfg.Origin {
			continue
		}
		port, err := strconv.Atoi(m.Tags[busLeafTag])
		if err != nil || port < 1 || port > 65535 {
			continue
		}
		urls = append(urls, net.JoinHostPort(m.Addr.String(), strconv.Itoa(port)))
	}
	slices.Sort(urls)
	return slices.Compact(urls)
}
