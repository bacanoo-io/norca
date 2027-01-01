// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/hashicorp/serf/serf"
)

const (
	// busTag and busClusterTag are the Serf tags with the client and cluster
	// ports of a server's system bus.
	busTag        = "bus"
	busClusterTag = "bus_cluster"

	// busRoutesInterval is how often the routes are compared with the Serf
	// members besides the member events.
	busRoutesInterval = 30 * time.Second

	// busRevalidateInterval is how often the connections are checked for
	// changed ACL objects and nodes, and busRevalidateFullInterval how
	// often they are checked anyway (expiring tokens).
	busRevalidateInterval     = 5 * time.Second
	busRevalidateFullInterval = time.Minute
)

// setupBus starts the system bus when it is enabled. The bus runs clustered
// when the region has or expects more than one server.
func (s *Server) setupBus() error {
	cfg := s.config.Bus.Copy()
	if cfg == nil || !cfg.Enabled {
		return nil
	}

	cfg.ServerName = fmt.Sprintf("%s.%s", s.config.NodeName, s.config.Region)
	cfg.Region = s.config.Region
	cfg.MaxConnectionsPerClient = s.config.RPCMaxConnsPerClient
	if s.config.RPCAddr != nil {
		cfg.BindAddr = s.config.RPCAddr.IP.String()
	}
	if cfg.StoreDir == "" {
		dir := filepath.Join(s.config.DataDir, "bus")
		if s.config.DevMode && s.config.DataDir == "" {
			tmp, err := os.MkdirTemp("", "norca-bus")
			if err != nil {
				return fmt.Errorf("failed to create the bus store directory: %w", err)
			}
			dir = tmp
		}
		cfg.StoreDir = dir
	}
	cfg.Clustered = s.config.BootstrapExpect > 1 || s.raftServers() > 1
	if err := bus.CheckSubjects(cfg.Events.SubjectPrefix, cfg.Region); err != nil {
		return fmt.Errorf("system bus: %w", err)
	}

	if s.config.TLSConfig != nil && s.config.TLSConfig.EnableRPC {
		clientTLS, clusterTLS, err := busTLS(s.config.TLSConfig, s.config.Region, s.config.ACLEnabled)
		if err != nil {
			return err
		}
		cfg.ClientTLS, cfg.ClusterTLS = clientTLS, clusterTLS
	}

	b, err := bus.New(cfg, s.logger, s.busAuthorize)
	if err != nil {
		return err
	}
	s.bus = b

	if err := s.openMetricsStore(); err != nil {
		return err
	}

	s.busRoutesCh = make(chan struct{}, 1)
	go s.busRoutesLoop()
	go s.busRevalidateLoop()
	go s.busCarryOverLoop()
	go s.busRetryLoop(s.shutdownCtx, "consuming the task group usage", s.consumeTelemetry)
	go s.busRetryLoop(s.shutdownCtx, "answering the stream information requests of the readers", s.serveReaderStreamInfo)
	return nil
}

// openMetricsStore opens the metrics store when it is enabled. A store that
// cannot be opened does not stop the server, which has more to do than to keep
// metrics: the server runs without the store until its next start. Only a wrong
// configuration is an error.
func (s *Server) openMetricsStore() error {
	cfg := s.config.MetricsStore.Copy()
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	if cfg.Dir == "" && s.config.DataDir != "" {
		cfg.Dir = filepath.Join(s.config.DataDir, "tsdb")
		cfg.HostDir = filepath.Join(s.config.DataDir, "tsdb-hosts")
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	store, err := metricsstore.Open(cfg, s.logger)
	if err != nil {
		s.metricsStoreErr = err
		s.logger.Error("the metrics store could not be opened; this server runs without it until it is started again", "error", err)
		return nil
	}
	// NewServer starts the sample loop once the server is set up.
	s.metricsStore = store
	return nil
}

// raftServers returns the number of servers in the Raft configuration.
func (s *Server) raftServers() int {
	if s.raft == nil {
		return 0
	}
	future := s.raft.GetConfiguration()
	if err := future.Error(); err != nil {
		return 0
	}
	return len(future.Configuration().Servers)
}

// reloadMetricsStore applies a reloaded metrics_store block to the open
// store (see metricsstore.Store.Reload). Turning the store on or off needs a
// restart.
func (s *Server) reloadMetricsStore(cfg *metricsstore.Config) error {
	if cfg == nil {
		return nil
	}
	if s.metricsStoreErr != nil {
		if cfg.Enabled {
			s.logger.Warn("the metrics store could not be opened; its settings apply only after a restart")
		}
		return nil
	}
	if s.metricsStore == nil {
		if cfg.Enabled && s.config.MetricsStore != nil && !s.config.MetricsStore.Enabled {
			s.logger.Warn("metrics_store.enabled applies only after a restart")
		}
		return nil
	}
	if !cfg.Enabled {
		s.logger.Warn("metrics_store.enabled applies only after a restart; the store keeps running")
		return nil
	}
	return s.metricsStore.Reload(cfg)
}

// shutdownBus stops the system bus and the metrics store it feeds.
func (s *Server) shutdownBus() {
	if s.bus != nil {
		s.consulKV.close()
		s.reportBus.close()
		s.bus.Shutdown()
	}
	if s.metricsStore != nil {
		if err := s.metricsStore.Close(); err != nil {
			s.logger.Warn("closing the metrics store failed", "error", err)
		}
	}
}

// reloadBusTLS applies a reloaded agent TLS configuration to the listeners
// of the system bus, as reloadTLSConnections does to the RPC listener.
// Turning the TLS of the bus on or off applies only after a restart.
func (s *Server) reloadBusTLS(conf *config.TLSConfig) error {
	if s.bus == nil {
		return nil
	}
	var clientTLS, clusterTLS *tls.Config
	if conf != nil && conf.EnableRPC {
		var err error
		if clientTLS, clusterTLS, err = busTLS(conf, s.config.Region, s.config.ACLEnabled); err != nil {
			return err
		}
	}
	err := s.bus.ReloadTLS(clientTLS, clusterTLS)
	if errors.Is(err, bus.ErrTLSNeedsRestart) {
		s.logger.Warn("turning the TLS of the system bus on or off applies only after a restart")
		return nil
	}
	return err
}

// busTLS returns the TLS configurations of the bus listeners from the agent
// TLS configuration. With ACLs a client need not present a certificate: it
// authenticates with a node secret or an ACL token. Without ACLs everyone who
// connects has all rights, so the certificate of the CA is what is left, as for
// the RPC port. Routes require the certificate of a server of the region, in both
// directions. The distrusted CAs of the configuration hold for both.
func busTLS(conf *config.TLSConfig, region string, aclEnabled bool) (*tls.Config, *tls.Config, error) {
	tlsConf, err := tlsutil.NewTLSConfiguration(conf, true, true)
	if err != nil {
		return nil, nil, err
	}
	incoming, err := tlsConf.IncomingTLSConfig()
	if err != nil {
		return nil, nil, err
	}
	outgoing, err := tlsConf.OutgoingTLSConfig()
	if err != nil {
		return nil, nil, err
	}

	// The incoming configuration requires a certificate of the CA.
	clientTLS := incoming.Clone()
	if aclEnabled {
		clientTLS.ClientAuth = tls.VerifyClientCertIfGiven
	}

	pool := incoming.ClientCAs
	clusterTLS := incoming.Clone()
	clusterTLS.ClientAuth = tls.RequireAnyClientCert
	clusterTLS.GetClientCertificate = outgoing.GetClientCertificate
	clusterTLS.RootCAs = pool
	// The routes dial IP addresses, which the certificates don't name: the
	// chain and the server name of the region are verified here instead.
	// crypto/tls verifies nothing for this configuration and builds no
	// verified chains, so the check of the incoming configuration (the
	// distrusted CAs), which reads them, would pass everything: the route
	// check takes its place and runs it on the chains it verified.
	clusterTLS.InsecureSkipVerify = true
	clusterTLS.VerifyConnection = busRouteVerifier(pool, region, incoming.VerifyConnection)
	return clientTLS, clusterTLS, nil
}

// busRouteVerifier returns the VerifyConnection of the routes, for the side
// that accepts and the side that dials: the peer must present a certificate
// of the CA for "server.<region>.norca" (busPeerVerifier).
func busRouteVerifier(pool *x509.CertPool, region string, checks ...tlsutil.ConnectionVerifier) tlsutil.ConnectionVerifier {
	return busPeerVerifier("bus route", pool, []string{"server." + region + ".norca"}, checks...)
}

// busPeerVerifier returns a VerifyConnection for a peer server of the bus:
// the peer must present a certificate of the CA (any key usage) that names
// one of names. The checks of the incoming TLS configuration then run on the
// chains verified here. It is the VerifyConnection and not the
// VerifyPeerCertificate, which a resumed TLS session skips: every handshake
// is checked, with the certificates of the session when it is resumed.
// Errors start with label.
func busPeerVerifier(label string, pool *x509.CertPool, names []string, checks ...tlsutil.ConnectionVerifier) tlsutil.ConnectionVerifier {
	verifyChains := tlsutil.ChainConnectionVerifiers(checks...)
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return fmt.Errorf("%s: no certificate", label)
		}
		if err := verifyBusPeer(cs, pool, verifyChains); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		leaf := cs.PeerCertificates[0]
		var errs []error
		for _, name := range names {
			err := leaf.VerifyHostname(name)
			if err == nil {
				return nil
			}
			errs = append(errs, err)
		}
		return fmt.Errorf("%s: %w", label, errors.Join(errs...))
	}
}

// verifyBusPeer verifies the chain of the peer certificates of cs (at least
// one) to the pool, for any key usage, and runs checks on the chains it
// verified.
func verifyBusPeer(cs tls.ConnectionState, pool *x509.CertPool, checks tlsutil.ConnectionVerifier) error {
	certs := cs.PeerCertificates
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	chains, err := certs[0].Verify(x509.VerifyOptions{
		Roots:         pool,
		Intermediates: inter,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return err
	}
	// cs is a copy: the chains are set for the checks only.
	cs.VerifiedChains = chains
	return checks(cs)
}

// busAuthorize authenticates a bus connection: a node with its ID and
// secret, anyone else with an ACL token or a workload identity whose
// policies have a bus rule; a leaf node with an ACL token whose cdc rule
// allows a leaf (busLeafGrant).
//
// A panic refuses the connection: it runs on a goroutine of nats-server, where
// it would end the server, and it reads what anyone may send.
func (s *Server) busAuthorize(c bus.Credentials) (grant *bus.Grant, err error) {
	defer func() {
		if r := recover(); r != nil {
			panics.Log(s.logger, "recovered a panic of the authentication of a bus connection", r, "leaf", c.Leaf)
			grant, err = nil, errBusAuthorizePanic
		}
	}()
	return s.busGrant(c)
}

// errBusAuthorizePanic refuses a bus connection whose authentication panicked.
var errBusAuthorizePanic = errors.New("internal error: the authentication failed, see the log of the server")

// busGrant is busAuthorize without its recover.
func (s *Server) busGrant(c bus.Credentials) (*bus.Grant, error) {
	if c.Leaf {
		return s.busLeafGrant(c)
	}
	// Norca: a change data capture reader logs in as the user "cdc" with
	// its token or workload identity as the password.
	asReader := c.Username == bus.ReaderUser
	if asReader {
		c.Username, c.Token, c.Password = "", c.Password, ""
	}
	if c.Username != "" {
		node, err := s.fsm.State().NodeByID(nil, c.Username)
		if err != nil {
			return nil, err
		}
		if node == nil || node.SecretID == "" || !constantTimeEqual(node.SecretID, c.Password) {
			return nil, errors.New("unknown node or wrong secret")
		}
		// clean room bugfix: a node may publish its telemetry only. It has
		// no access to the bucket of the Consul KV, whose keys are ruled by
		// the Variables ACL: the clients use it through the ConsulKV RPC
		// endpoint, which applies the ACL with the token of the request.
		// It subscribes to nothing, its own replies included (no Inbox): a
		// node only publishes, and a subscription to the inboxes would show
		// it the replies of every other connection.
		return &bus.Grant{
			Kind:    bus.KindNode,
			Name:    node.ID,
			Publish: []string{structs.BusTelemetrySubject(s.config.Region, node.ID)},
		}, nil
	}

	if !s.config.ACLEnabled {
		return &bus.Grant{Kind: bus.KindToken, Name: "anonymous", All: true}, nil
	}
	aclObj, kind, name, inbox, err := s.busIdentity(c.Token)
	if err != nil {
		return nil, err
	}
	g, cdc := aclObj.BusGrant(), aclObj.CDCGrant()
	if g.Empty() && cdc.Empty() {
		return nil, errors.New("the token has no bus or cdc rights")
	}
	// Norca: a reader gets an account of its own (busReaderGrant): the
	// connection that asked for it, and any connection of an identity with
	// a cdc rule and no bus rule. An identity with both rules reads its
	// consumers over a second connection, as the reader; its connection in
	// the bus account has the bus rule and the changes live, without
	// JetStream. An identity with every right of the bus stays in the bus
	// account unless it asks.
	if asReader || g.Empty() {
		return s.busReaderGrant(aclObj, kind, name)
	}
	grant := &bus.Grant{
		Kind: kind,
		Name: name,
		All:  g.All,
		// The replies of the connection's requests: its own subjects, which
		// no other token or workload can subscribe to.
		Inbox: inbox,
	}
	if !g.All {
		// Norca: the change streams by the cdc rule, with the reader's own
		// consumers (cdc.go); the admin events the token may not see, as
		// the event stream API decides (bus_admin_events.go).
		var dropped int
		grant.Publish, grant.Subscribe, dropped = s.busGrantSubjects(g, cdc)
		grant.PublishDeny, grant.SubscribeDeny = s.busAdminDeny(aclObj)
		grant.SubscribeDeny = append(grant.SubscribeDeny, s.busNonChangeDeny()...)
		if dropped > 0 {
			s.logger.Warn("system bus: subjects of a rule are left out: a bus rule doesn't reach the change streams (that is the cdc rule), JetStream and its buckets, the telemetry of the nodes or the inboxes, and a cdc rule only the change streams",
				"identity", kind+":"+name, "subjects", dropped)
		}
	}
	return grant, nil
}

// busIdentity resolves the token of a bus connection, as the RPC
// authentication does: an ACL token secret (empty: the anonymous token),
// the secret of the leader, or the workload identity of a task. It returns
// the ACL object, the kind and name of the connection and the inbox prefix
// of its replies (none for the anonymous token).
//
// Norca: a workload identity gets the bus rules of the policies bound to its
// job, group or task. Its inbox is _INBOX.<allocation ID>.<task>: both IDs
// are made by the servers, so it can't meet the inbox of a token
// (_INBOX.<accessor ID>) or of another task (busTaskToken keeps the task
// names apart that differ only in characters a subject token can't hold). The connection lasts while the
// allocation runs: Revalidate verifies the identity again when allocations
// change.
func (s *Server) busIdentity(secret string) (aclObj *acl.ACL, kind, name, inbox string, err error) {
	token, err := s.ResolveSecretToken(secret)
	switch {
	case err == nil:
		aclObj, err = s.ResolveACLForToken(token)
		if err != nil {
			return nil, "", "", "", err
		}
		if token == structs.AnonymousACLToken {
			// Every connection without a token is the anonymous token: an
			// inbox by that name would be shared by all of them, and each
			// would read the replies of the others. They get none; a
			// connection that sends requests needs a token.
			return aclObj, bus.KindToken, "anonymous", "", nil
		}
		name = token.AccessorID
		return aclObj, bus.KindToken, name, bus.InboxPrefix + "." + structs.BusSubjectToken(name), nil

	case errors.Is(err, structs.ErrTokenInvalid):
		// Not a UUID: it may be the workload identity of a task.
		claims, err := s.VerifyClaim(secret)
		if err != nil {
			return nil, "", "", "", err
		}
		aclObj, err = s.ResolveClaims(claims)
		if err != nil {
			return nil, "", "", "", err
		}
		task := busTaskToken(claims.TaskName, structs.BusSubjectToken)
		inbox = bus.InboxPrefix + "." + structs.BusSubjectToken(claims.AllocationID) + "." + task
		return aclObj, bus.KindWorkload, claims.AllocationID + "/" + claims.TaskName, inbox, nil

	case errors.Is(err, structs.ErrTokenNotFound):
		if leader := s.getLeaderAcl(); leader != "" && constantTimeEqual(secret, leader) {
			return acl.ManagementACL, bus.KindToken, "leader", bus.InboxPrefix + ".leader", nil
		}
	}
	return nil, "", "", "", err
}

// busRuleSubjects leaves out the subjects of a bus rule that reach the
// inboxes (policies are checked when they are written; this is for those
// stored before the check).
func busRuleSubjects(subjects []string) []string {
	out := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		if !bus.CoversInbox(subject) {
			out = append(out, subject)
		}
	}
	return out
}

// busRulePublishSubjects leaves out the publish subjects of a bus rule that
// start with a wildcard. A subject below _INBOX stays: it is how a rule lets
// a connection answer requests, into the inboxes it names.
func busRulePublishSubjects(subjects []string) []string {
	out := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		if strings.HasPrefix(subject, bus.InboxPrefix+".") || !bus.CoversInbox(subject) {
			out = append(out, subject)
		}
	}
	return out
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// busRoutesLoop keeps the routes of the bus in line with the servers of the
// region in Serf.
func (s *Server) busRoutesLoop() {
	ticker := time.NewTicker(busRoutesInterval)
	defer ticker.Stop()
	for {
		s.updateBusRoutes()
		select {
		case <-s.shutdownCh:
			return
		case <-s.busRoutesCh:
		case <-ticker.C:
		}
	}
}

// notifyBusRoutes asks busRoutesLoop to compare the routes now.
func (s *Server) notifyBusRoutes() {
	if s.busRoutesCh == nil {
		return
	}
	select {
	case s.busRoutesCh <- struct{}{}:
	default:
	}
}

func (s *Server) updateBusRoutes() {
	if s.serf == nil {
		return
	}
	local := s.serf.LocalMember().Name
	var routes []string
	for _, m := range s.serf.Members() {
		if m.Name == local || m.Status != serf.StatusAlive {
			continue
		}
		if ok, parts := isNomadServer(m); !ok || parts.Region != s.config.Region {
			continue
		}
		port, err := strconv.Atoi(m.Tags[busClusterTag])
		if err != nil || port <= 0 {
			continue
		}
		routes = append(routes, net.JoinHostPort(m.Addr.String(), strconv.Itoa(port)))
	}
	if err := s.bus.SetRoutes(routes); err != nil {
		s.logger.Error("failed to update the routes of the system bus", "error", err)
	}
}

// busRevalidateLoop closes the bus connections whose token, policies or
// node changed or went away.
func (s *Server) busRevalidateLoop() {
	ticker := time.NewTicker(busRevalidateInterval)
	defer ticker.Stop()
	var last busAuth
	lastFull := time.Now()
	for {
		select {
		case <-s.shutdownCh:
			return
		case <-ticker.C:
		}
		now := busAuthOf(s.fsm.State())
		if now == last && time.Since(lastFull) < busRevalidateFullInterval {
			continue
		}
		last, lastFull = now, time.Now()
		s.bus.Revalidate()
		// Norca: the leader removes the change data capture consumers whose
		// reader lost its right (cdc.go).
		if s.IsLeader() {
			s.cdcCleanupConsumers()
		}
	}
}

// busAuth changes when something that the bus authentication depends on can have changed.
// The index alone does not say it: a restored state can have the same one.
type busAuth struct {
	store *state.StateStore
	index uint64
}

func busAuthOf(st *state.StateStore) busAuth { return busAuth{store: st, index: busAuthIndex(st)} }

// busAuthIndex is the highest index of the tables the bus authentication
// depends on. Allocations count for the workload identities: a connection
// of a task is closed when its allocation has ended.
func busAuthIndex(st *state.StateStore) uint64 {
	var max uint64
	for _, table := range []string{"acl_token", "acl_policy", state.TableACLRoles, "nodes", "allocs"} {
		if idx, err := st.Index(table); err == nil && idx > max {
			max = idx
		}
	}
	return max
}

// busStatus returns the status of the local bus.
func (s *Server) busStatus() (*structs.BusStatus, error) {
	if s.bus == nil {
		return &structs.BusStatus{Enabled: false}, nil
	}
	return s.bus.Status()
}
