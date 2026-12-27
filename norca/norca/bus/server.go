// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package bus runs the system bus of a Norca server: an embedded NATS server
// with JetStream. The servers of a region form one NATS cluster; their
// routes follow the Serf members of the region. Connections are
// authenticated by the Norca server (node secrets, ACL tokens, workload
// identities) through an Authorizer, never by NATS users or JWTs. They
// connect into the account NORCA (AccountName), where the streams live; a
// reader of the change streams may get an account of its own that imports
// from it (ReaderAccount).
//
// A clustered JetStream needs a route to another server before it runs, so
// the bus of a region with a single server runs a standalone JetStream. When
// a second server appears, the bus restarts clustered; the standalone store
// is put aside (StandaloneStoreDir) and stays until its Consul KV is carried
// over. Its streams are not carried over by NATS: the Norca server copies the
// Consul KV bucket from it (ReadStoreKV), the other streams are rebuilt.
package bus

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// Server is the embedded NATS server of a Norca server.
type Server struct {
	config *Config
	logger hclog.Logger
	authz  Authorizer

	// internalToken authenticates the in-process connections of the Norca
	// server; it is random per start and never leaves the process.
	internalToken string

	// routesLock serializes the route changes, which may restart the
	// embedded server.
	routesLock sync.Mutex
	routes     []string

	// redialledAt is when a reloaded TLS configuration refused a route this
	// server had dialled, zero before the first time. No dialled route from
	// before it may stay (routeWatchLoop). redialPending is set while the
	// routes were not all made again. Both are guarded by routesLock.
	redialledAt   time.Time
	redialPending bool

	// nsLock guards the embedded server, replaced when the bus becomes
	// clustered (launch.go). ns, opts, clustered and the TLS of config change only under
	// routesLock as well, so a holder of routesLock reads them without
	// nsLock; opts is used under routesLock only.
	nsLock    sync.RWMutex
	ns        *natsserver.Server
	opts      *natsserver.Options
	clustered bool

	// While the embedded server starts, ns is nil, launching is closed once
	// it runs (or the bus is stopped), and startErr is the failure of the
	// last try, nil during the first one. clustered is the mode it starts in.
	// Guarded as ns is.
	launching chan struct{}
	startErr  error

	// problem says which part of the store NATS gave up after a write failed
	// (healthLoop), empty for none; guarded by nsLock.
	problem string

	// reloadedClientTLS is the TLS configuration of the client listener after
	// the last reload, nil before the first one (clientAuth.authorize).
	reloadedClientTLS atomic.Pointer[tls.Config]

	// registerLock serializes the limit check and the registration of a
	// connection in its account (clientAuth.Check).
	registerLock sync.Mutex

	// apiLock guards apiServer and apiLeader: the embedded server and the
	// meta leader whose JetStream API answered (JetStreamReady).
	apiLock   sync.Mutex
	apiServer *natsserver.Server
	apiLeader string

	l sync.Mutex
	// clients are the authenticated connections by NATS client ID, with the
	// credentials and grant they were admitted with, for Revalidate.
	clients map[uint64]*client

	// readerLock guards the reader accounts made on the embedded server
	// readersOf (account.go); a restarted server starts without them.
	// readers are the live ones by name, readerKeys the live one of each
	// ReaderAccountName; readerSeq is the last generation given to a name.
	// retiredReaders counts the retired ones, which a reload of the options
	// drops. reloading is set while the options are reloaded (reload), and
	// compactedAt is when the retired ones were last dropped.
	readerLock     sync.Mutex
	readers        map[string]*reader
	readerKeys     map[string]string
	readersOf      *natsserver.Server
	readerSeq      uint64
	retiredReaders int
	reloading      bool
	compactedAt    time.Time

	// The limits of the fetches of a reader account (leafwatch.go), and
	// the retirement and compaction of the reader accounts (account.go),
	// guarded by readerLock; fields so that tests can shorten them.
	maxPendingResponses int
	responseThreshold   time.Duration
	leafBanTime         time.Duration
	retireGrace         time.Duration
	compactMin          int
	compactInterval     time.Duration

	// trust remembers the routes with their TLS state, for ReloadTLS.
	trust routeTrust

	// stopCh is closed by Shutdown.
	stopCh   chan struct{}
	stopOnce sync.Once
}

type client struct {
	creds Credentials
	grant *Grant

	// at is when the connection was authenticated.
	at time.Time

	// acc is the account it was registered in.
	acc *natsserver.Account
}

// New starts the embedded NATS server and waits until it accepts
// connections, at most startTimeout: a server that needs longer for its store
// goes on in the background (Status, NotReady). It runs clustered when
// config.Clustered is set (the region has or expects more than one server),
// standalone otherwise.
func New(config *Config, logger hclog.Logger, authz Authorizer) (*Server, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if authz == nil {
		return nil, errors.New("bus: no authorizer")
	}

	token, err := randomToken()
	if err != nil {
		return nil, err
	}
	s := &Server{
		config:        config.Copy(),
		logger:        logger.Named("bus"),
		authz:         authz,
		internalToken: token,
		clients:       map[uint64]*client{},

		maxPendingResponses: ReaderMaxPendingResponses,
		responseThreshold:   ReaderResponseThreshold,
		leafBanTime:         ReaderBanTime,
		retireGrace:         readerRetireGrace,
		compactMin:          config.ReaderCompactThreshold,
		compactInterval:     readerCompactInterval,
		stopCh:              make(chan struct{}),
	}
	s.clustered = config.Clustered
	if err := s.awaitStart(s.launchServer()); err != nil {
		s.Shutdown()
		return nil, err
	}
	go s.leafWatchLoop()
	go s.readerSweepLoop()
	go s.healthLoop()
	return s, nil
}

// newLaunch makes an embedded server in the mode of s.clustered, with the
// routes and the TLS configuration of now. A clustered one never gets the
// store of a standalone bus: NATS would delete its streams. The caller holds
// routesLock.
func (s *Server) newLaunch() (*launch, error) {
	config, clustered := s.config, s.clustered
	if clustered {
		if err := s.putStoreAside(); err != nil {
			return nil, err
		}
	} else if config.StoreDir != "" {
		if err := writeMarker(config.StoreDir, standaloneMarker); err != nil {
			return nil, err
		}
	}
	accounts, err := newAccounts()
	if err != nil {
		return nil, err
	}
	auth := &clientAuth{s: s}
	opts := &natsserver.Options{
		ServerName: config.ServerName,
		Host:       config.BindAddr,
		Port:       config.Port,
		// The listener limits the connections from outside (listenClients).
		MaxConn:                    config.MaxConnections + ownConnections,
		MaxPayload:                 config.MaxPayload,
		JetStream:                  true,
		StoreDir:                   config.StoreDir,
		JetStreamMaxMemory:         config.MaxMemory,
		JetStreamMaxStore:          config.MaxStorage,
		NoSigs:                     true,
		Accounts:                   accounts,
		CustomClientAuthentication: auth,
	}
	if config.ClientTLS != nil {
		opts.TLS = true
		opts.TLSConfig = config.ClientTLS
		opts.TLSTimeout = 5
	}
	if clustered {
		opts.Cluster = natsserver.ClusterOpts{
			Name: config.Region,
			Host: config.BindAddr,
			Port: config.ClusterPort,
			// The servers of a region sit in different datacenters (zones):
			// compress the routes by their round-trip time.
			Compression: natsserver.CompressionOpts{Mode: natsserver.CompressionS2Auto},
		}
		if config.ClusterTLS != nil {
			opts.Cluster.TLSConfig = s.trust.wrap(config.ClusterTLS)
			opts.Cluster.TLSTimeout = 5
		}
		opts.Routes = s.routeURLs(s.routes)
	}
	if config.LeafNodes.Enabled {
		// The leaf nodes authenticate as clients do, through the custom
		// authentication (no leaf users are configured); the TLS is that of
		// the client connections.
		opts.LeafNode = natsserver.LeafNodeOpts{
			Host: config.BindAddr,
			Port: config.LeafNodes.Port,
		}
		if config.ClientTLS != nil {
			opts.LeafNode.TLSConfig = config.ClientTLS
			opts.LeafNode.TLSTimeout = 5
		}
	}

	ns, err := natsserver.NewServer(opts)
	if err != nil {
		return nil, fmt.Errorf("bus: %w", err)
	}
	// Set before the server accepts its first connection.
	auth.ns = ns
	logger := &natsLogger{logger: s.logger}
	ns.SetLoggerV2(logger, false, false, false)
	listener, err := listenClients(config, s.logger, ns)
	if err != nil {
		stop(ns)
		return nil, fmt.Errorf("bus: opening the listener for the clients: %w", err)
	}
	return &launch{
		ns: ns, listener: listener, opts: opts, logger: logger, clustered: clustered, routes: s.routes,
		clientTLS: config.ClientTLS, clusterTLS: config.ClusterTLS,
	}, nil
}

// leafPort is the port of the leaf node listener, 0 when it is off.
func leafPort(c *Config) int {
	if !c.LeafNodes.Enabled {
		return 0
	}
	return c.LeafNodes.Port
}

// Shutdown stops the embedded server and closes every connection. An embedded
// server that still opens its store cannot be stopped: Shutdown waits for it
// at most stopTimeout, and it stops by itself once it is done.
func (s *Server) Shutdown() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() { close(s.stopCh) })
	// A change of the routes may be stopping a server right now.
	s.routesLock.Lock()
	ns, launching := s.ns, s.launching
	s.routesLock.Unlock()
	if ns != nil {
		stop(ns)
		return
	}
	timer := time.NewTimer(stopTimeout)
	defer timer.Stop()
	select {
	case <-launching:
	case <-timer.C:
		s.logger.Warn("the system bus still opens its store; not waiting for it")
	}
}

// Clustered reports whether the bus runs, or starts, a clustered JetStream.
func (s *Server) Clustered() bool {
	s.nsLock.RLock()
	defer s.nsLock.RUnlock()
	return s.clustered
}

// SetRoutes replaces the routes to the other servers of the region
// ("host:port" of their cluster listeners). A clustered bus reloads them in
// place. A standalone bus that gets its first route restarts clustered: its
// store is put aside (StandaloneStoreDir). An unchanged list is
// ignored. The routes of a bus that still starts are applied once it runs.
func (s *Server) SetRoutes(addrs []string) error {
	addrs = slices.Clone(addrs)
	slices.Sort(addrs)
	addrs = slices.Compact(addrs)

	starting, err := s.setRoutes(addrs)
	if err != nil || starting == nil {
		return err
	}
	return s.awaitStart(starting)
}

// setRoutes sets the routes. When the bus becomes clustered for them, it
// returns the result of the start.
func (s *Server) setRoutes(addrs []string) (starting <-chan error, err error) {
	s.routesLock.Lock()
	defer s.routesLock.Unlock()
	// The routes that are gone are forgotten by the TLS checks.
	s.nsLock.RLock()
	if s.clustered && s.ns != nil {
		s.trust.prune(s.liveRoutes())
	}
	s.nsLock.RUnlock()
	if slices.Equal(addrs, s.routes) {
		return nil, nil
	}

	if !s.clustered {
		s.routes = addrs
		if len(addrs) == 0 {
			return nil, nil
		}
		return s.becomeClustered(), nil
	}
	if s.ns == nil {
		s.routes = addrs // launchServer is at work with the old ones
		return nil, nil
	}

	opts := s.opts.Clone()
	opts.Routes = s.routeURLs(addrs)
	if err := s.reload(s.ns, opts); err != nil {
		return nil, fmt.Errorf("bus: reloading the routes: %w", err)
	}
	s.opts = opts
	s.routes = addrs
	s.logger.Debug("routes updated", "routes", addrs)
	return nil, nil
}

// reload applies opts to the embedded server ns. The caller holds
// routesLock, and neither nsLock nor readerLock: nats-server authenticates
// connections again during a reload (clientAuth.Check), and the authorizer
// may ask for a reader account, which takes both. Such a call is refused
// while the reload runs: nats-server deletes the accounts made at runtime and
// resets the exports of the bus account to its configuration, which could
// leave an account made meanwhile half way.
//
// After the reload the retired reader accounts are gone, and so are the
// connections of the reader accounts: nats-server closes the client
// connections the custom authentication registered (it does not know their
// users) and keeps the leaf nodes in their deleted accounts, where they reach
// none of their imports; closeStaleReaders closes those.
//
// nats-server validates the options of every leaf remote on a reload and
// normalizes them in place (their compression), while the open link of a
// remote reads the ones it was dialed with; Options.Clone shares the
// remotes. So each remote of opts is replaced by a copy first, and a reload
// never writes on a remote an open link reads. The routes are sorted in
// place as well (routeURLs keeps them sorted), so they get a slice of their
// own too.
func (s *Server) reload(ns *natsserver.Server, opts *natsserver.Options) error {
	opts.Routes = slices.Clone(opts.Routes)
	if len(opts.LeafNode.Remotes) > 0 {
		remotes := make([]*natsserver.RemoteLeafOpts, len(opts.LeafNode.Remotes))
		for i, r := range opts.LeafNode.Remotes {
			c := *r
			remotes[i] = &c
		}
		opts.LeafNode.Remotes = remotes
	}
	s.readerLock.Lock()
	s.reloading = true
	s.readerLock.Unlock()
	err := ns.ReloadOptions(opts)
	s.readerLock.Lock()
	s.reloading = false
	if err == nil && s.readersOf == ns {
		s.retiredReaders = 0
	}
	s.readerLock.Unlock()
	if err != nil {
		return err
	}
	s.closeStaleReaders(ns)
	return nil
}

// ErrTLSNeedsRestart is returned by ReloadTLS for a change that turns the
// TLS of the bus on or off: that applies only after a restart.
var ErrTLSNeedsRestart = errors.New("bus: turning TLS on or off needs a restart")

// ReloadTLS replaces the TLS configurations of the listeners (a reloaded
// agent TLS configuration: a new CA, certificate or setting). The
// connections made from now on use them. The open connections are checked
// against them, and those a new handshake would refuse (a certificate of a
// distrusted or removed CA) are closed; the others keep the TLS they were
// made with. A bus that becomes clustered later starts with them, and one that
// still starts takes them once it runs.
func (s *Server) ReloadTLS(clientTLS, clusterTLS *tls.Config) error {
	s.routesLock.Lock()
	defer s.routesLock.Unlock()

	if (clientTLS == nil) != (s.config.ClientTLS == nil) || (clusterTLS == nil) != (s.config.ClusterTLS == nil) {
		return ErrTLSNeedsRestart
	}
	if clientTLS == nil {
		return nil
	}
	if s.ns != nil {
		opts := s.opts.Clone()
		s.setTLS(opts, clientTLS, clusterTLS)
		if err := s.reload(s.ns, opts); err != nil {
			return fmt.Errorf("bus: reloading the TLS configuration: %w", err)
		}
		s.opts = opts
	}
	s.nsLock.Lock()
	s.config.ClientTLS, s.config.ClusterTLS = clientTLS, clusterTLS
	s.nsLock.Unlock()
	s.reloadedClientTLS.Store(clientTLS)
	s.logger.Info("TLS configuration reloaded")
	if s.ns == nil {
		return nil
	}
	if err := s.recheckTrust(clientTLS, clusterTLS); err != nil {
		return fmt.Errorf("bus: checking the open connections against the reloaded TLS configuration: %w", err)
	}
	return nil
}

// setTLS puts the TLS configurations of the listeners into opts.
func (s *Server) setTLS(opts *natsserver.Options, clientTLS, clusterTLS *tls.Config) {
	opts.TLSConfig = clientTLS
	if s.clustered {
		opts.Cluster.TLSConfig = s.trust.wrap(clusterTLS)
	}
	if s.config.LeafNodes.Enabled {
		opts.LeafNode.TLSConfig = clientTLS
	}
}

// tlsEnabled reports whether the listeners use TLS.
func (s *Server) tlsEnabled() bool {
	s.nsLock.RLock()
	defer s.nsLock.RUnlock()
	return s.config.ClientTLS != nil
}

// becomeClustered restarts the standalone server clustered. Connections are
// closed and reconnect. A server that still starts is replaced when it is done
// (handOver). The caller holds routesLock and has set the routes.
func (s *Server) becomeClustered() <-chan error {
	s.logger.Warn("another server joined the region: restarting the system bus clustered; the Consul KV of the standalone bus is carried over, its other streams are rebuilt")
	starting := s.ns == nil
	s.nsLock.Lock()
	s.clustered = true
	s.nsLock.Unlock()
	if starting {
		return nil
	}
	s.stopServer()
	return s.launchServer()
}

// routeURLs returns the route URLs of the cluster addresses of the other
// servers, plus one to the server itself: NATS refuses a clustered
// JetStream without a configured route, and a server started before its
// peers are known has none yet. NATS recognizes and drops the route to
// itself; JetStream then waits for a real peer.
//
// The URLs are sorted as a reload compares them: nats-server sorts the
// routes of the old and the new options in place, and the old ones are
// those its route goroutines read, so they must need no reordering.
func (s *Server) routeURLs(addrs []string) []*url.URL {
	self := net.JoinHostPort(s.selfIP(), strconv.Itoa(s.config.ClusterPort))
	routes := []*url.URL{{Scheme: "nats-route", Host: self}}
	for _, a := range addrs {
		if a != self {
			routes = append(routes, &url.URL{Scheme: "nats-route", Host: a})
		}
	}
	slices.SortFunc(routes, func(a, b *url.URL) int { return strings.Compare(a.String(), b.String()) })
	return routes
}

// selfIP is the IP the server's own cluster listener is reached at.
func (s *Server) selfIP() string {
	if ip := net.ParseIP(s.config.BindAddr); ip != nil && !ip.IsUnspecified() {
		return s.config.BindAddr
	}
	return "127.0.0.1"
}

// InProcessConn implements nats.InProcessConnProvider: an in-process
// connection to the current embedded server, also after it was restarted
// clustered.
func (s *Server) InProcessConn() (net.Conn, error) {
	ns, err := s.running()
	if err != nil {
		return nil, err
	}
	return ns.InProcessConn()
}

// Connect opens an in-process connection of the Norca server with full
// rights. It does not use the network and reconnects when the embedded
// server restarts.
func (s *Server) Connect(options ...nats.Option) (*nats.Conn, error) {
	options = append([]nats.Option{
		nats.InProcessServer(s),
		nats.Token(s.internalToken),
		nats.Name("norca-server"),
		nats.MaxReconnects(-1),
		nats.CustomInboxPrefix(InternalInboxPrefix),
	}, options...)
	return nats.Connect("", options...)
}

// apiCheckTimeout bounds the JetStream API request of JetStreamReady.
const apiCheckTimeout = 250 * time.Millisecond

// NotReady returns why JetStream cannot be used, nil when it can: it runs and,
// when clustered, has a meta leader that answers the JetStream API.
//
// A meta leader shows in Jsz as soon as it is elected, but it answers API
// requests only once it has processed its first entries; a request in
// between gets no answer from any server (review finding MUK-23;
// nats-server 2.15.1 and later no longer report a smaller cluster in that
// gap). So, once per meta leader and embedded server, the readiness is
// confirmed by an API request ($JS.API.INFO) that must be answered. A later
// election of the same server is not checked again; the callers retry.
func (s *Server) NotReady() error {
	ns, err := s.running()
	if err != nil {
		return err
	}
	jsz, err := ns.Jsz(&natsserver.JSzOptions{})
	if err != nil {
		return fmt.Errorf("the JetStream state of the system bus: %w", err)
	}
	if jsz.Disabled {
		return errors.New("JetStream of the system bus stopped: a write to its store failed")
	}
	if jsz.Meta == nil {
		return nil
	}
	leader := jsz.Meta.Leader
	if leader == "" {
		return errors.New("the system bus has no JetStream meta leader")
	}

	s.apiLock.Lock()
	defer s.apiLock.Unlock()
	if s.apiServer == ns && s.apiLeader == leader {
		return nil
	}
	if !s.jetStreamAPIAnswers() {
		return errors.New("the JetStream meta leader of the system bus does not answer yet")
	}
	s.apiServer, s.apiLeader = ns, leader
	return nil
}

// JetStreamReady reports whether JetStream can be used (NotReady).
func (s *Server) JetStreamReady() bool {
	return s.NotReady() == nil
}

// jetStreamAPIAnswers sends $JS.API.INFO over an in-process connection and
// reports whether an answer came within apiCheckTimeout.
func (s *Server) jetStreamAPIAnswers() bool {
	nc, err := s.Connect(nats.Name("norca-server-jetstream-check"), nats.MaxReconnects(0))
	if err != nil {
		return false
	}
	defer nc.Close()
	_, err = nc.Request("$JS.API.INFO", nil, apiCheckTimeout)
	return err == nil
}

// ClientURL is the URL of the client listener, for tests and logs; empty while
// the embedded server does not run.
func (s *Server) ClientURL() string {
	ns, err := s.running()
	if err != nil {
		return ""
	}
	return ns.ClientURL()
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("bus: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// natsLogger sends the log of the embedded server to the agent logger. Its
// notices (startup banner, listeners, routes, JetStream leaders) are logged
// at debug level; Norca logs the essentials itself.
type natsLogger struct {
	logger hclog.Logger

	// fatal is the first fatal error: the server does not run after one, and
	// says why only here.
	fatal atomic.Pointer[string]
}

func (l *natsLogger) Noticef(format string, v ...any) { l.logger.Debug(fmt.Sprintf(format, v...)) }
func (l *natsLogger) Warnf(format string, v ...any)   { l.logger.Warn(fmt.Sprintf(format, v...)) }
func (l *natsLogger) Fatalf(format string, v ...any) {
	msg := fmt.Sprintf(format, v...)
	l.fatal.CompareAndSwap(nil, &msg)
	l.logger.Error(msg) //logcheck:ignore a message of the embedded server
}

// Errorf logs an error of the embedded server. A reader account exists only
// on the server its leaf node attached to; the other servers of the region
// get its subscriptions over their routes and report each as one of an
// unknown account. They ignore it, which is right: nothing is published in
// that account on them. Logged at debug level, or a leaf with many
// subscriptions would fill the logs of every other server with errors.
func (l *natsLogger) Errorf(format string, v ...any) {
	msg := fmt.Sprintf(format, v...)
	if strings.Contains(msg, `Unknown account "`+ReaderAccountPrefix) {
		l.logger.Debug(msg) //logcheck:ignore a message of the embedded server
		return
	}
	l.logger.Error(msg) //logcheck:ignore a message of the embedded server
}
func (l *natsLogger) Debugf(format string, v ...any) { l.logger.Debug(fmt.Sprintf(format, v...)) }
func (l *natsLogger) Tracef(format string, v ...any) { l.logger.Trace(fmt.Sprintf(format, v...)) }
