// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"runtime"
	"slices"
	"strings"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

// Grant kinds, shown in the status.
const (
	KindInternal = "internal"
	KindNode     = "node"
	KindToken    = "token"
	// KindWorkload is the workload identity of a task (Norca).
	KindWorkload = "workload"
	// KindLeaf is a NATS server attached as a leaf node with an ACL token.
	KindLeaf = "leaf"
	// KindFederation is a server of another region of the federation,
	// attached as a leaf node into the account FEDLINK
	// (FederationLinkGrant).
	KindFederation = "federation"
)

// Credentials are what a connection presented in its CONNECT message.
type Credentials struct {
	// Username and Password: a node logs in with its node ID and secret.
	Username string
	Password string

	// Token is an ACL token secret.
	Token string

	// Remote is the address of the connection.
	Remote net.Addr

	// TLS is the TLS state of the connection; nil without TLS.
	TLS *tls.ConnectionState

	// Leaf is set for a leaf node connection, which authenticates with its
	// Token only.
	Leaf bool
}

// Grant is what an authenticated connection may do.
type Grant struct {
	// Kind is KindNode, KindToken or KindWorkload, KindLeaf or
	// KindFederation for a leaf node (KindInternal for the server's own
	// connections).
	Kind string

	// Name identifies the connection in the status: the node ID, the
	// token accessor ID, <allocation ID>/<task> of a workload identity, or
	// the region of a federation link.
	Name string

	// All grants every subject of the bus.
	All bool

	// Publish and Subscribe are the subjects (NATS wildcards allowed) the
	// connection may publish and subscribe to, unless All is set.
	Publish   []string
	Subscribe []string

	// PublishDeny and SubscribeDeny are subjects the connection may not
	// publish or receive although Publish or Subscribe cover them (Norca):
	// the admin events its token may not see, and the JetStream API of the
	// admin event stream. NATS also withholds a denied subject from a wider
	// subscription that covers it.
	PublishDeny   []string
	SubscribeDeny []string

	// Inbox is the subject prefix of the replies of the connection's own
	// requests, e.g. "_INBOX.<accessor id>": the connection may subscribe
	// below it and nowhere else in the inboxes. Empty: the connection gets
	// no replies (a node only publishes). The connections of one account
	// share the subjects, so a common "_INBOX.>" would let every connection
	// read the replies of all the others.
	Inbox string

	// Account is the NATS account of the connection: a reader account
	// (ReaderAccount). Empty: the bus account (AccountName).
	Account string
}

// ReaderUser is the user name a connection logs in with, the ACL token or
// the workload identity as its password, to be the change data capture
// reader of that identity: it is put into the reader account of the
// identity and not into the bus account. An identity with a cdc rule and no
// bus rule is a reader without it.
const ReaderUser = "cdc"

// InboxPrefix is the first token of the inbox subjects, as in NATS.
const InboxPrefix = "_INBOX"

// InternalInboxPrefix is the inbox prefix of the servers' own connections
// (Connect): the replies of their JetStream requests and the deliveries of
// their consumers arrive below it. It is outside _INBOX, which a bus rule
// may let a connection publish into to answer requests, and no rule reaches
// it.
const InternalInboxPrefix = "_NORCA_INBOX"

// Equal reports whether two grants allow the same.
func (g *Grant) Equal(o *Grant) bool {
	if g == nil || o == nil {
		return g == o
	}
	return g.Kind == o.Kind && g.Name == o.Name && g.All == o.All && g.Inbox == o.Inbox && g.Account == o.Account &&
		slices.Equal(g.Publish, o.Publish) && slices.Equal(g.Subscribe, o.Subscribe) &&
		slices.Equal(g.PublishDeny, o.PublishDeny) && slices.Equal(g.SubscribeDeny, o.SubscribeDeny)
}

// Authorizer authenticates the credentials of a connection. It returns nil
// and an error, which is logged, when the connection is refused.
type Authorizer func(Credentials) (*Grant, error)

// clientAuth implements the custom client authentication of one embedded
// server: a connection is registered in an account of that server, also
// while a restarted server replaces it.
type clientAuth struct {
	s  *Server
	ns *natsserver.Server
}

// Check authenticates a client connection and registers its permissions
// and account.
//
// nats-server calls it on two paths. On a connection's own CONNECT it runs
// on the connection's goroutine after the options are read, and Check takes
// the credentials from them. During an options reload, nats-server's
// reloadAuthorization calls it for every connection it lists, without the
// connection's lock, and that list also holds connections whose CONNECT is
// still being read: their options may be written while Check runs. So on
// the reload path Check never reads the options (onReloadPath):
//
//   - A connection Check has authenticated is checked again with the
//     credentials it authenticated with, which it recorded, and kept only
//     with the same grant (recheck). Nothing is registered on it again: its
//     own CONNECT may still be running. (nats-server mostly closes such a
//     connection on the reload before it gets here: the user Check
//     registered is not in its configuration, so it counts as moved to
//     another account. One that registered after the reload listed the
//     connections gets here.)
//   - Any other connection has not finished its CONNECT, or was refused on
//     it. It is kept, and its own CONNECT decides: it holds no grant until
//     then, and nats-server takes nothing but a CONNECT from it.
//
// The reload path is told by the call stack, as the ClientAuthentication
// interface does not say which path calls it and has no locked accessor of
// the options. Should nats-server rename reloadAuthorization, the reload
// path falls back to reading the options, as on a CONNECT, and a reload
// refuses every connection still before its CONNECT again:
// TestBus_ReloadKeepsConnectionBeforeConnect fails then on every run.
func (a *clientAuth) Check(c natsserver.ClientAuthentication) bool {
	if onReloadPath() {
		return a.recheck(c)
	}
	creds, ok := connectCredentials(c)
	if !ok {
		return false
	}
	return a.authorize(c, creds)
}

// natsReloadAuthorization is the function of nats-server that authenticates
// every listed connection again during an options reload.
const natsReloadAuthorization = "github.com/nats-io/nats-server/v2/server.(*Server).reloadAuthorization"

// onReloadPath reports whether Check, its caller, runs below nats-server's
// reloadAuthorization.
func onReloadPath() bool {
	var pcs [16]uintptr
	// Skip runtime.Callers, onReloadPath and Check.
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if frame.Function == natsReloadAuthorization {
			return true
		}
		if !more {
			return false
		}
	}
}

// recheck is Check on the reload path: a connection it authenticated before
// is authenticated again with the credentials it recorded then; any other is
// kept for its own CONNECT to decide. The options are not read, and nothing
// is registered on the connection: its CONNECT may still be running on its
// own goroutine, which reads what a registration writes. A connection whose
// grant is not the one it holds now is refused, and so closed; it reconnects
// and gets the new grant, as Revalidate does it.
func (a *clientAuth) recheck(c natsserver.ClientAuthentication) bool {
	s := a.s
	s.l.Lock()
	known := s.clients[c.GetID()]
	s.l.Unlock()
	if known == nil {
		s.logger.Trace("bus connection kept through a reload before its CONNECT is authenticated",
			"connection_id", c.GetID())
		return true
	}
	grant, accName, ok := a.grantOf(known.creds)
	if !ok {
		return false
	}
	if !grant.Equal(known.grant) {
		s.logger.Info("closing a bus connection whose rights changed",
			"identity", known.grant.Kind+":"+known.grant.Name, "remote", addrString(known.creds.Remote))
		return false
	}
	if _, err := a.ns.LookupAccount(accName); err != nil {
		s.logger.Info("closing a bus connection whose account is gone", "account", accName,
			"identity", grant.Kind+":"+grant.Name, "remote", addrString(known.creds.Remote), "error", err)
		return false
	}
	return true
}

// connectCredentials reads the credentials of a connection from the options
// of its CONNECT: those of a client, or the token of a leaf node. It reports
// false for any other kind of connection.
func connectCredentials(c natsserver.ClientAuthentication) (Credentials, bool) {
	opts := c.GetOpts()
	creds := Credentials{
		Remote: c.RemoteAddress(),
		TLS:    c.GetTLSConnectionState(),
	}
	switch c.Kind() {
	case natsserver.CLIENT:
		creds.Username, creds.Password, creds.Token = opts.Username, opts.Password, opts.Token
	case natsserver.LEAF:
		// A leaf sends the user of its URL also as the token
		// (nats-leaf://<token>@host); it never logs in as a node or with
		// the internal token.
		creds.Token, creds.Leaf = opts.Token, true
		if creds.Token == "" {
			creds.Token = opts.Username
		}
	default:
		return Credentials{}, false
	}
	return creds, true
}

// authorize authenticates a connection with its credentials, and registers
// its permissions and account; the second half of Check.
func (a *clientAuth) authorize(c natsserver.ClientAuthentication, creds Credentials) bool {
	s := a.s
	grant, accName, ok := a.grantOf(creds)
	if !ok {
		return false
	}
	acc, err := a.ns.LookupAccount(accName)
	if err != nil {
		s.logger.Warn("bus connection refused: unknown account", "account", accName,
			"identity", grant.Kind+":"+grant.Name, "remote", addrString(creds.Remote), "error", err)
		return false
	}
	// The limits of the account are checked here: when RegisterUser fails on
	// them it closes the connection, but the authentication would still
	// succeed and nats-server would keep a closed leaf connection in its
	// list of leaf nodes for good. The lock makes the check and the
	// registration one step for the connections authenticated here.
	s.registerLock.Lock()
	full := (creds.Leaf && acc.MaxTotalLeafNodesReached()) || (!creds.Leaf && acc.MaxTotalConnectionsReached())
	if !full {
		c.RegisterUser(&natsserver.User{
			Username:    grant.Kind + ":" + grant.Name,
			Permissions: permissions(grant),
			Account:     acc,
		})
	}
	s.registerLock.Unlock()
	if full {
		s.logger.Warn("bus connection refused: the account has its maximum of connections", "account", accName,
			"identity", grant.Kind+":"+grant.Name, "remote", addrString(creds.Remote))
		return false
	}
	s.l.Lock()
	s.clients[c.GetID()] = &client{creds: creds, grant: grant, at: time.Now(), acc: acc}
	s.l.Unlock()
	return true
}

// grantOf authenticates credentials: the grant of the server's own
// connections for an internal token, otherwise the Authorizer's. It checks
// that the grant fits the connection and that its account (accName) is not
// cut off, and logs why when it refuses (ok false).
func (a *clientAuth) grantOf(creds Credentials) (grant *Grant, accName string, ok bool) {
	s := a.s
	internal := false
	switch {
	case !creds.Leaf && creds.Token != "" && subtle.ConstantTimeCompare([]byte(creds.Token), []byte(s.internalToken)) == 1:
		grant, internal = &Grant{Kind: KindInternal, Name: "server", All: true}, true
	case !creds.Leaf && creds.Token != "" && subtle.ConstantTimeCompare([]byte(creds.Token), []byte(s.internalFedToken)) == 1:
		grant, internal = &Grant{Kind: KindInternal, Name: internalFederationName, All: true, Account: FederationAccountName}, true
	default:
		g, err := s.authz(creds)
		if err != nil || g == nil {
			s.logRefusal(creds, err)
			return nil, "", false
		}
		grant = g
	}
	if err := grantShapeError(creds.Leaf, internal, grant); err != nil {
		s.logger.Warn("bus connection refused: the grant does not fit the connection",
			"identity", grant.Kind+":"+grant.Name, "account", grant.Account, "remote", addrString(creds.Remote),
			"error", err)
		return nil, "", false
	}
	accName = grant.Account
	if accName == "" {
		accName = AccountName
	}
	if until := s.readerBanned(accName); !until.IsZero() {
		s.logger.Debug("bus connection refused: the account is cut off for its waiting fetches", "account", accName,
			"identity", grant.Kind+":"+grant.Name, "remote", addrString(creds.Remote), "until", until)
		return nil, "", false
	}
	return grant, accName, true
}

// ErrFederationLinkRefused marks the error of an Authorizer that refused a
// leaf node as a link of the federation (a wrong name in its certificate, a
// region not in the list, no certificate): Check logs it at warning level, at
// most once per federationRefusalInterval and remote host.
var ErrFederationLinkRefused = errors.New("federation link refused")

// federationRefusalInterval is how often a refused federation link of one
// remote host is logged at warning level; the others are logged at debug
// level.
const federationRefusalInterval = time.Minute

// federationRefusalHosts is how many remote hosts of refused federation links
// are recorded at most (federationRefusalWarn).
const federationRefusalHosts = 1024

// logRefusal logs a connection the Authorizer refused: a refused federation
// link at warning level when federationRefusalWarn allows it, anything else
// at debug level.
func (s *Server) logRefusal(creds Credentials, err error) {
	if errors.Is(err, ErrFederationLinkRefused) {
		if s.federationRefusalWarn(creds.Remote, time.Now()) {
			s.logger.Warn("bus federation link refused", "remote", addrString(creds.Remote), "error", err)
		} else {
			s.logger.Debug("bus federation link refused", "remote", addrString(creds.Remote), "error", err)
		}
		return
	}
	s.logger.Debug("connection refused", "remote", addrString(creds.Remote), "error", err)
}

// federationRefusalWarn reports whether a refused federation link from the
// host of remote is logged at warning level now: the first time, and then
// once federationRefusalInterval has passed since the last warning for that
// host. The port is left out, since every dial of a leaf comes from another
// one.
//
// The record stays bounded, whatever the number of hosts that dial:
//
//   - the hosts whose interval has passed are forgotten by a sweep, which
//     runs at most once per federationRefusalInterval;
//   - at most federationRefusalHosts hosts are recorded. While the record is
//     full, the refusal of a host it does not hold is logged at debug level
//     and not recorded.
func (s *Server) federationRefusalWarn(remote net.Addr, now time.Time) bool {
	host := addrString(remote)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	s.refusalLock.Lock()
	defer s.refusalLock.Unlock()
	at, known := s.refusalWarned[host]
	if known && now.Sub(at) < federationRefusalInterval {
		return false
	}
	if s.refusalWarned == nil {
		s.refusalWarned = map[string]time.Time{}
	}
	if now.Sub(s.refusalSwept) >= federationRefusalInterval {
		for h, at := range s.refusalWarned {
			if now.Sub(at) >= federationRefusalInterval {
				delete(s.refusalWarned, h)
			}
		}
		s.refusalSwept = now
		_, known = s.refusalWarned[host]
	}
	if !known && len(s.refusalWarned) >= federationRefusalHosts {
		return false
	}
	s.refusalWarned[host] = now
	return true
}

// internalFederationName is the name of the grant of the server's own
// connections into the account FEDERATION (ConnectFederation).
const internalFederationName = "server-federation"

// grantShapeError checks that a grant fits the connection it was made for;
// internal is set for the grants of the server's own connections, which
// Check makes itself.
//   - Only the server's own connections hold a KindInternal grant.
//   - A leaf node holds a leaf grant (a change data capture reader) in a
//     reader account, or a federation link in the account FEDLINK; and only
//     a leaf node holds one of them.
//   - Nothing but a federation link gets into the account FEDLINK.
//   - No other connection gets into the account FEDERATION but the server's
//     own federation connection: no link, token, node or workload does.
func grantShapeError(leaf, internal bool, g *Grant) error {
	leafKind := g.Kind == KindLeaf || g.Kind == KindFederation
	switch {
	case internal != (g.Kind == KindInternal):
		return errors.New("only the server's own connections hold an internal grant")
	case leaf != leafKind:
		return errors.New("a leaf node connection needs a leaf or federation grant, and only a leaf node gets one")
	case g.Kind == KindFederation && g.Account != FederationLinkAccountName:
		return fmt.Errorf("a federation link must be in the account %s", FederationLinkAccountName)
	case g.Kind == KindLeaf && !strings.HasPrefix(g.Account, ReaderAccountPrefix):
		return errors.New("a leaf node reader must be in a reader account")
	case g.Account == FederationLinkAccountName && g.Kind != KindFederation:
		return fmt.Errorf("only a federation link gets into the account %s", FederationLinkAccountName)
	case g.Account == FederationAccountName && !(internal && g.Name == internalFederationName):
		return fmt.Errorf("only the server's own federation connection gets into the account %s", FederationAccountName)
	}
	return nil
}

// permissions converts a grant into NATS permissions. A connection may
// receive the replies of its own requests below its Inbox only: the
// subscribe subjects of a grant never reach into the inboxes (CoversInbox),
// the authorizer leaves such subjects out.
//
// No connection gets the response permission of NATS (allow_responses). It
// lets a connection publish to the reply subject of a message it received,
// after the allow and the deny list both refused the subject, and NATS does
// not check the reply subject of a publish: a connection that may publish
// and subscribe to one common subject sends itself a message with a reply
// subject of its choice and then publishes there, to the JetStream API, to
// a bucket, to anything in its account. A connection answers a request by
// its publish subjects like any other publish: a bus rule names the inboxes
// it may answer into (publish = ["_INBOX.>"]).
func permissions(g *Grant) *natsserver.Permissions {
	if g.All {
		return nil
	}
	subscribe := slices.Clone(g.Subscribe)
	if g.Inbox != "" {
		subscribe = append(subscribe, g.Inbox+".>")
	}
	return &natsserver.Permissions{
		Publish:   &natsserver.SubjectPermission{Allow: nonEmpty(g.Publish), Deny: slices.Clone(g.PublishDeny)},
		Subscribe: &natsserver.SubjectPermission{Allow: nonEmpty(subscribe), Deny: slices.Clone(g.SubscribeDeny)},
	}
}

// CoversInbox reports whether a subject of a rule reaches the inbox
// subjects: its first token is "_INBOX" or a wildcard. Such a rule would let
// a connection read, or write, the replies of other connections.
func CoversInbox(subject string) bool {
	first, _, _ := strings.Cut(subject, ".")
	return first == InboxPrefix || first == "*" || first == ">"
}

// nonEmpty returns a list that allows nothing for an empty one: NATS treats
// an empty allow list as "everything".
func nonEmpty(subjects []string) []string {
	if len(subjects) == 0 {
		return []string{"_NORCA.DENY.NOTHING"}
	}
	return slices.Clone(subjects)
}

// Revalidate authenticates the connections again, with the current tokens,
// policies and nodes, and closes those that are refused now or whose grant
// changed (a client reconnects and gets the new grant). The Norca server
// calls it when ACL objects or nodes change.
func (s *Server) Revalidate() {
	type entry struct {
		id uint64
		c  *client
	}
	s.l.Lock()
	entries := make([]entry, 0, len(s.clients))
	for id, c := range s.clients {
		entries = append(entries, entry{id, c})
	}
	s.l.Unlock()

	// A connection is forgotten only when it is known to be gone: it is
	// not listed as open, the listing is complete, and it is not so new
	// that the server may not list it yet (a connection is recorded here
	// during its CONNECT, a leaf node gets into the list of the server only
	// after it). A connection forgotten while it is open would never be
	// checked again.
	open, listed := s.openClients()
	retry := false
	for _, e := range entries {
		present := open[e.id]
		recent := time.Since(e.c.at) < connectGrace
		if listed && !present && !recent {
			s.l.Lock()
			delete(s.clients, e.id)
			s.l.Unlock()
			continue
		}
		if e.c.grant.Kind == KindInternal {
			continue
		}
		grant, err := s.authz(e.c.creds)
		if err == nil && grant.Equal(e.c.grant) {
			continue
		}
		s.logger.Info("closing a bus connection whose rights changed",
			"identity", e.c.grant.Kind+":"+e.c.grant.Name, "remote", addrString(e.c.creds.Remote), "error", err)
		if err := s.server().DisconnectClientByID(e.id); err != nil {
			s.logger.Debug("failed to close a bus connection", "connection_id", e.id, "error", err)
			if !present && recent {
				// Not known to the server yet (or closed a moment ago):
				// kept, and looked at again when it must be listed.
				retry = true
				continue
			}
		}
		s.l.Lock()
		delete(s.clients, e.id)
		s.l.Unlock()
	}
	if retry {
		time.AfterFunc(connectGrace, func() {
			select {
			case <-s.stopCh:
			default:
				s.Revalidate()
			}
		})
	}
}

// connectGrace is how long after its authentication a connection may be
// missing from the lists of the server without being taken for closed.
const connectGrace = time.Minute

// openClients returns the IDs of the open client and leaf node connections,
// and whether the list is complete.
func (s *Server) openClients() (map[uint64]bool, bool) {
	open := map[uint64]bool{}
	ns := s.server()
	// One call without a real limit: pages could skip a connection when
	// another one closes between them. The server cuts the limit to the
	// number of connections.
	connz, err := ns.Connz(&natsserver.ConnzOptions{Limit: math.MaxInt32})
	if err != nil {
		return open, false
	}
	for _, c := range connz.Conns {
		open[c.Cid] = true
	}
	leafz, err := ns.Leafz(nil)
	if err != nil {
		return open, false
	}
	for _, l := range leafz.Leafs {
		open[l.ID] = true
	}
	return open, true
}

func addrString(a net.Addr) string {
	if a == nil {
		return ""
	}
	return a.String()
}
