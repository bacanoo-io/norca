// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	assetfs "github.com/elazarl/go-bindata-assetfs"
	"github.com/gorilla/handlers"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/go-connlimit"
	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
	multierror "github.com/hashicorp/go-multierror"
	"github.com/rs/cors"
	"golang.org/x/time/rate"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/client"
	"github.com/bacanoo-io/norca/norca/helper/connprefix"
	"github.com/bacanoo-io/norca/norca/helper/noxssrw"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
)

const (
	// ErrInvalidMethod is used if the HTTP method is not supported
	ErrInvalidMethod = "Invalid method"

	// ErrServerOnly is the error text returned if accessing a server only
	// endpoint
	ErrServerOnly = "Server only endpoint"

	// ContextKeyReqID is a unique ID for a given request
	ContextKeyReqID = "requestID"

	// MissingRequestID is a placeholder if we cannot retrieve a request
	// UUID from context
	MissingRequestID = "<missing request id>"
)

var (
	// Set to false by stub_asset if the ui build tag isn't enabled
	uiEnabled = true

	// Displayed when ui is disabled, but overridden if the ui build
	// tag isn't enabled
	stubHTML = "<html><p>The web UI is disabled</p></html>"

	// allowCORSWithMethods sets permissive CORS headers for a handler, used by
	// wrapCORS and wrapCORSWithMethods
	allowCORSWithMethods = func(methods ...string) *cors.Cors {
		return cors.New(cors.Options{
			AllowedOrigins:   []string{"*"},
			AllowedMethods:   methods,
			AllowedHeaders:   []string{"*"},
			AllowCredentials: true,
		})
	}
)

type handlerFn func(resp http.ResponseWriter, req *http.Request) (interface{}, error)
type handlerByteFn func(resp http.ResponseWriter, req *http.Request) ([]byte, error)

type RPCer interface {
	RPC(string, any, any) error
	Server() *norca.Server
	Client() *client.Client
	Stats() map[string]map[string]string
	GetConfig() *Config
	GetMetricsSink() *metrics.InmemSink
}

// HTTPServer is used to wrap an Agent and expose it over an HTTP interface
type HTTPServer struct {
	agent RPCer

	mux        *http.ServeMux
	listener   net.Listener
	listenerCh chan struct{}
	logger     log.Logger
	Addr       string

	// The http.Servers of the listener, with what a reload of the TLS
	// configuration needs (see serve). The last one accepts; those before it
	// serve the connections that stayed open at a reload. Not used by the
	// server of the task API.
	httpServers      []*http.Server
	open             openConns
	accepting        *lentListener
	tlsSettings      *config.TLSConfig
	handler          http.Handler
	handshakeTimeout time.Duration
	maxConns         int

	wsUpgrader *websocket.Upgrader

	// rateLimiter limits the requests per ACL token on a server (limits
	// token_*); nil without limits.
	rateLimiter *tokenRateLimiter

	// execMaxFrameBytes is the largest input frame of an alloc exec session
	// that the server reads (limits exec_max_frame_bytes, Norca); 0 is no
	// limit.
	execMaxFrameBytes int64

	// specs parses the job files and the files of external services of the
	// requests (limits parse_*, Norca).
	specs *specParser
}

// NewHTTPServers starts an HTTP server for every address.http configured in
// the agent.
func NewHTTPServers(agent *Agent, config *Config) ([]*HTTPServer, error) {
	var srvs []*HTTPServer
	var serverInitializationErrors error

	// Get connection handshake timeout limit
	handshakeTimeout, err := time.ParseDuration(config.Limits.HTTPSHandshakeTimeout)
	if err != nil {
		return srvs, fmt.Errorf("error parsing https_handshake_timeout: %v", err)
	} else if handshakeTimeout < 0 {
		return srvs, fmt.Errorf("https_handshake_timeout must be >= 0")
	}

	// Get max connection limit
	maxConns := 0
	if mc := config.Limits.HTTPMaxConnsPerClient; mc != nil {
		maxConns = *mc
	}
	if maxConns < 0 {
		return srvs, fmt.Errorf("http_max_conns_per_client must be >= 0")
	}

	// The largest input frame of an exec session (Norca).
	execMaxFrameBytes, err := config.Limits.ExecMaxFrame()
	if err != nil {
		return srvs, err
	}

	// The parser of the files of the requests (Norca).
	specs, err := newSpecParser(config.Limits)
	if err != nil {
		return srvs, err
	}

	// Requests per ACL token, on servers only (Norca).
	var limiter *tokenRateLimiter
	if srv := agent.Server(); srv != nil {
		limiter, err = newTokenRateLimiter(config.Limits, func(secret string) string {
			token, err := srv.State().ACLTokenBySecretID(nil, secret)
			if err != nil || token == nil || token.IsExpired(time.Now()) {
				return anonymousBucket
			}
			return token.AccessorID
		})
		if err != nil {
			return srvs, err
		}
	}

	tlsConfig, err := httpTLSConfig(config.TLSConfig)
	if err != nil {
		return srvs, fmt.Errorf("failed to initialize HTTP server TLS configuration: %w", err)
	}

	wsUpgrader := &websocket.Upgrader{
		ReadBufferSize:  2048,
		WriteBufferSize: 2048,
	}

	// Start the listener
	for _, addr := range config.normalizedAddrs.HTTP {
		lnAddr, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			serverInitializationErrors = multierror.Append(serverInitializationErrors, err)
			continue
		}
		ln, err := config.Listener("tcp", lnAddr.IP.String(), lnAddr.Port)
		if err != nil {
			serverInitializationErrors = multierror.Append(serverInitializationErrors, fmt.Errorf("failed to start HTTP listener: %v", err))
			continue
		}

		// Create the server
		srv := &HTTPServer{
			agent:       agent,
			mux:         http.NewServeMux(),
			listener:    ln,
			listenerCh:  make(chan struct{}),
			logger:      agent.httpLogger,
			Addr:        ln.Addr().String(),
			wsUpgrader:  wsUpgrader,
			rateLimiter: limiter,

			execMaxFrameBytes: execMaxFrameBytes,
			specs:             specs,

			handshakeTimeout: handshakeTimeout,
			maxConns:         maxConns,
		}
		srv.registerHandlers(config.EnableDebug)
		srv.handler = handlers.CompressHandler(agent.tracing.HTTPHandler(srv.mux))
		srv.serve(config.TLSConfig, tlsConfig)

		srvs = append(srvs, srv)
	}

	// Return early on errors
	if serverInitializationErrors != nil {
		for _, srv := range srvs {
			srv.Shutdown()
		}

		return srvs, serverInitializationErrors
	}

	// This HTTP server is only created when running in client mode, otherwise
	// the builtinDialer and builtinListener will be nil.
	if agent.builtinDialer != nil && agent.builtinListener != nil {
		srv := &HTTPServer{
			agent:      agent,
			mux:        http.NewServeMux(),
			listener:   agent.builtinListener,
			listenerCh: make(chan struct{}),
			logger:     agent.httpLogger,
			Addr:       "builtin",
			wsUpgrader: wsUpgrader,

			execMaxFrameBytes: execMaxFrameBytes,
			specs:             specs,
		}

		srv.registerHandlers(config.EnableDebug)

		// builtinServer adds a wrapper to always authenticate requests
		httpServer := http.Server{
			Addr:     srv.Addr,
			Handler:  newAuthMiddleware(srv, agent.tracing.HTTPHandler(srv.mux)),
			ErrorLog: newHTTPServerLogger(srv.logger),
		}

		agent.taskAPIServer.SetServer(&httpServer)

		go func() {
			defer close(srv.listenerCh)
			httpServer.Serve(agent.builtinListener)
		}()

		// Don't append builtin servers to srvs as they don't need to be reloaded
		// when TLS changes. This does mean they need to be shutdown independently.
	}

	return srvs, nil
}

// httpTLSConfig returns the TLS configuration of the HTTP listeners, nil when
// they are without TLS.
func httpTLSConfig(conf *config.TLSConfig) (*tls.Config, error) {
	if !conf.EnableHTTP {
		return nil, nil
	}
	tlsConf, err := tlsutil.NewTLSConfiguration(conf, conf.VerifyHTTPSClient, true)
	if err != nil {
		return nil, err
	}
	tlsConfig, err := tlsConf.IncomingTLSConfig()
	if err != nil {
		return nil, err
	}
	// HTTP/2: the requests of a client share one connection. A
	// browser opens at most six HTTP/1.1 connections to a host,
	// and the blocking queries and event streams of the web UI
	// hold them for minutes, so the requests behind them waited.
	// WebSocket upgrades (exec) still come over HTTP/1.1: extended
	// CONNECT is not offered.
	if http2CipherSuites(tlsConfig.CipherSuites) {
		tlsConfig.NextProtos = []string{"h2", "http/1.1"}
	}
	return tlsConfig, nil
}

// http2CipherSuites reports whether HTTP/2 may be offered with the configured
// cipher suites: HTTP/2 refuses the TLS 1.2 suites without forward secrecy
// or AEAD (RFC 7540, appendix A), so it is offered only when every
// configured suite is an ECDHE suite with AES-GCM or ChaCha20-Poly1305, as
// the default suites of the agent are. An empty list (the defaults of Go)
// qualifies too.
func http2CipherSuites(suites []uint16) bool {
	for _, s := range suites {
		switch s {
		case tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256:
		default:
			return false
		}
	}
	return true
}

// makeConnState returns a ConnState func for use in an http.Server. If
// isTLS=true and handshakeTimeout>0 then the handshakeTimeout will be applied
// as a connection deadline to new connections and removed when the connection
// is active (meaning it has successfully completed the TLS handshake).
//
// If limit > 0, a per-address connection limit will be enabled regardless of
// TLS. If connLimit == 0 there is no connection limit.
//
// tlsConfig is the configuration of the TLS listener, nil without TLS: the
// connection limiter answers a refused TLS connection with it (Norca).
func makeConnState(isTLS bool, handshakeTimeout time.Duration, connLimit int, tlsConfig *tls.Config, logger log.Logger) func(conn net.Conn, state http.ConnState) {
	connLimiter := connLimiter(connLimit, handshakeTimeout, tlsConfig, logger)
	if !isTLS || handshakeTimeout == 0 {
		if connLimit > 0 {
			// Still return the connection limiter
			return connLimiter
		}
		return nil
	}

	if connLimit > 0 {
		// Return conn state callback with connection limiting and a
		// handshake timeout.

		return func(conn net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				// Set deadline to prevent slow send before TLS handshake or first
				// byte of request.
				conn.SetDeadline(time.Now().Add(handshakeTimeout))
			case http.StateActive:
				// Clear read deadline. We should maybe set read timeouts more
				// generally but that's a bigger task as some HTTP endpoints may
				// stream large requests and responses (e.g. snapshot) so we can't
				// set sensible blanket timeouts here.
				conn.SetDeadline(time.Time{})
			}

			// Call connection limiter
			connLimiter(conn, state)
		}
	}

	// Return conn state callback with just a handshake timeout
	// (connection limiting disabled).
	return func(conn net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			// Set deadline to prevent slow send before TLS handshake or first
			// byte of request.
			conn.SetDeadline(time.Now().Add(handshakeTimeout))
		case http.StateActive:
			// Clear read deadline. We should maybe set read timeouts more
			// generally but that's a bigger task as some HTTP endpoints may
			// stream large requests and responses (e.g. snapshot) so we can't
			// set sensible blanket timeouts here.
			conn.SetDeadline(time.Time{})
		}
	}
}

// connLimiter returns a connection-limiter function with a rate-limited 429-response error handler.
// The rate-limit prevents the TLS handshake necessary to write the HTTP response
// from consuming too many server resources.
//
// Norca: a TLS connection (tlsConfig is not nil) is answered after its
// handshake by tooManyConnsTLS, within handshakeTimeout, and not here: the
// http.Server waits for this function before it accepts the next
// connection, and the 10ms it has here were not enough for a handshake
// with any client that is not next to an idle server.
func connLimiter(connLimit int, handshakeTimeout time.Duration, tlsConfig *tls.Config, logger log.Logger) func(conn net.Conn, state http.ConnState) {
	// Global rate-limit of 10 responses per second with a 100-response burst.
	limiter := rate.NewLimiter(10, 100)

	tooManyConnsMsg := "Your IP is issuing too many concurrent connections, please rate limit your calls\n"
	tooManyRequestsResponse := []byte(fmt.Sprintf("HTTP/1.1 429 Too Many Requests\r\n"+
		"Content-Type: text/plain\r\n"+
		"Content-Length: %d\r\n"+
		"Connection: close\r\n\r\n%s", len(tooManyConnsMsg), tooManyConnsMsg))
	tlsAnswer := newTooManyConnsTLS(tlsConfig, handshakeTimeout, tooManyRequestsResponse, tooManyConnsWriters)
	// Norca: an IPv6 client is counted by its /64.
	return connprefix.HTTPConnState(connlimit.NewLimiter(connlimit.Config{
		MaxConnsPerClientIP: connLimit,
	}).HTTPConnStateFuncWithErrorHandler(func(err error, conn net.Conn) {
		conn = connprefix.Unwrap(conn)
		if err == connlimit.ErrPerClientIPLimitReached {
			metrics.IncrCounter([]string{"agent", "http", "exceeded"}, 1)
			if n := limiter.Reserve(); n.Delay() == 0 {
				logger.Warn("too many concurrent connections", "address", conn.RemoteAddr().String(), "limit", connLimit)
				// Norca: the answer to a TLS connection is written on its
				// network connection, which the server no longer has
				// then: what the server serves and closes after this is
				// a closed connection.
				var netConn net.Conn
				if tlsAnswer != nil {
					netConn = connprefix.Detach(conn)
				}
				if netConn != nil {
					tlsAnswer.answer(netConn)
				} else {
					conn.SetDeadline(time.Now().Add(10 * time.Millisecond))
					conn.Write(tooManyRequestsResponse)
				}
			} else {
				n.Cancel()
			}
		}
		conn.Close()
	}))
}

// tcpKeepAliveListener sets TCP keep-alive timeouts on accepted
// connections. It's used by NewHttpServer so
// dead TCP connections eventually go away.
type tcpKeepAliveListener struct {
	*net.TCPListener
}

func (ln tcpKeepAliveListener) Accept() (c net.Conn, err error) {
	tc, err := ln.AcceptTCP()
	if err != nil {
		return
	}
	tc.SetKeepAlive(true)
	tc.SetKeepAlivePeriod(30 * time.Second)
	return tc, nil
}

// lentListener lends the listener of an HTTPServer to an http.Server: when the
// http.Server closes it, it accepts no more connections, and the listener
// stays open for the next one.
type lentListener struct {
	net.Listener
	setDeadline func(time.Time) error
	closed      atomic.Bool
}

func (l *lentListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil && l.closed.Load() {
		// The deadline of Close, which an http.Server takes for a reason to
		// try again.
		return nil, net.ErrClosed
	}
	return conn, err
}

func (l *lentListener) Close() error {
	l.closed.Store(true)
	return l.setDeadline(time.Unix(1, 0)) // ends an Accept
}

// serve starts to serve the connections of the listener. tlsConfig is the TLS
// configuration that httpTLSConfig made of settings.
func (s *HTTPServer) serve(settings *config.TLSConfig, tlsConfig *tls.Config) {
	socket := s.listener.(*net.TCPListener)
	s.accepting = &lentListener{Listener: socket, setDeadline: socket.SetDeadline}
	// Tracked, a connection that a handler hijacked (an exec websocket) counts in the
	// limit of the connections, and among the open ones, until it is closed (Norca).
	ln := connprefix.TrackListener(s.accepting)
	if tlsConfig != nil {
		s.accepting.Listener = tcpKeepAliveListener{socket}
		ln = tls.NewListener(ln, tlsConfig)
	}
	ln = s.open.listener(ln)

	httpServer := &http.Server{
		Addr:      s.Addr,
		Handler:   s.handler,
		ConnState: makeConnState(tlsConfig != nil, s.handshakeTimeout, s.maxConns, tlsConfig, s.logger),
		ErrorLog:  newHTTPServerLogger(s.logger),
	}
	listenerCh := make(chan struct{})
	go func() {
		defer close(listenerCh)
		_ = httpServer.Serve(ln) // the listener was closed
	}()
	s.httpServers = append(s.httpServers, httpServer)
	s.listenerCh, s.tlsSettings = listenerCh, settings
}

// reload serves the next connections with a changed TLS configuration (see
// serve). The listener stays open: connections that come meanwhile wait, and
// none is served with something between the old and the new configuration.
//
// Connections that are open go on when only the certificates have changed.
// Otherwise they are closed, because they might not be accepted now, such as
// one with an old version of TLS; websockets (exec sessions) go on. In both
// cases those are closed, websockets too, whose client certificate would be
// refused now, when the listener asks for one.
func (s *HTTPServer) reload(settings *config.TLSConfig, tlsConfig *tls.Config) error {
	old, unequal := s.httpServers, !settings.HTTPIsEqual(s.tlsSettings)
	if err := s.accepting.Close(); err != nil {
		return fmt.Errorf("HTTP listener %s: %w", s.Addr, err)
	}
	<-s.listenerCh
	if err := s.accepting.setDeadline(time.Time{}); err != nil {
		return fmt.Errorf("HTTP listener %s: %w", s.Addr, err)
	}
	s.open.recheck(tlsConfig, s.logger)
	if unequal {
		s.httpServers = nil
	}
	s.serve(settings, tlsConfig)

	if unequal {
		for _, srv := range old {
			_ = srv.Close() // errors of connections that are gone
		}
	}
	return nil
}

// Shutdown is used to shutdown the HTTP server
func (s *HTTPServer) Shutdown() {
	if s != nil {
		s.logger.Debug("shutting down http server")
		s.listener.Close()
		<-s.listenerCh // block until http.Serve has returned.
	}
}

// ResolveToken extracts the ACL token secret ID from the request and
// translates it into an ACL object. Returns nil if ACLs are disabled.
func (s *HTTPServer) ResolveToken(req *http.Request) (*acl.ACL, error) {
	var secret string
	s.parseToken(req, &secret)

	var aclObj *acl.ACL
	var err error

	if srv := s.agent.Server(); srv != nil {
		aclObj, err = srv.ResolveToken(secret)
	} else {
		// Not a Server, so use the Client for token resolution. Note
		// this gets forwarded to a server with AllowStale = true if
		// the local ACL cache TTL has expired (30s by default)
		aclObj, err = s.agent.Client().ResolveToken(secret)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to resolve ACL token: %v", err)
	}

	return aclObj, nil
}

// registerHandlers is used to attach our handlers to the mux
func (s *HTTPServer) registerHandlers(enableDebug bool) {
	s.mux.HandleFunc("/v1/jobs", s.wrap(s.JobsRequest))
	s.mux.HandleFunc("/v1/jobs/parse", s.wrap(s.JobsParseRequest))
	s.mux.HandleFunc("/v1/job/", s.wrap(s.JobSpecificRequest))

	s.mux.HandleFunc("/v1/nodes", s.wrap(s.NodesRequest))
	s.mux.HandleFunc("/v1/node/", s.wrap(s.NodeSpecificRequest))

	s.mux.HandleFunc("/v1/node/pools", s.wrap(s.NodePoolsRequest))
	s.mux.HandleFunc("/v1/node/pool/", s.wrap(s.NodePoolSpecificRequest))

	s.mux.HandleFunc("/v1/mtls/roots", s.wrap(s.MTLSRootsRequest))
	s.mux.HandleFunc("/v1/mtls/ca/rotate", s.wrap(s.MTLSRotateRequest))
	s.mux.HandleFunc("/v1/mtls/ca/prepare", s.wrap(s.MTLSPrepareRequest))
	s.mux.HandleFunc("/v1/mtls/ca/activate", s.wrap(s.MTLSActivateRequest))
	s.mux.HandleFunc("/v1/mtls/link-ca/request", s.wrap(s.MTLSLinkCARequestRequest))
	s.mux.HandleFunc("/v1/mtls/link-ca", s.wrap(s.MTLSLinkCAInstallRequest))
	s.mux.HandleFunc("/v1/mtls/link-ca/status", s.wrap(s.MTLSLinkCAStatusRequest))
	s.mux.HandleFunc("/v1/mtls/link-ca/trust", s.wrap(s.MTLSLinkCATrustRequest))
	s.mux.HandleFunc("/v1/certificates/roots", s.wrap(s.CertificateRootsRequest))
	s.mux.HandleFunc("/v1/certificates/crl", s.wrap(s.CertificateCRLRequest))
	s.mux.HandleFunc("/v1/certificates/ca/import", s.wrap(s.CertificateAuthorityImportRequest))
	s.mux.HandleFunc("/v1/certificates/ca/rotate", s.wrap(s.CertificateAuthorityRotateRequest))
	s.mux.HandleFunc("/v1/certificate/", s.wrap(s.CertificateSpecificRequest))
	s.mux.HandleFunc("/v1/service-intentions", s.wrap(s.ServiceIntentionsRequest))
	s.mux.HandleFunc("/v1/service-intention", s.wrap(s.ServiceIntentionRequest))

	s.mux.HandleFunc("/v1/admission-policies", s.wrap(s.AdmissionPoliciesRequest))
	s.mux.HandleFunc("/v1/admission-policy/", s.wrap(s.AdmissionPolicySpecificRequest))

	s.mux.HandleFunc("/v1/network-policies", s.wrap(s.NetworkPoliciesRequest))
	s.mux.HandleFunc("/v1/network-policy/", s.wrap(s.NetworkPolicySpecificRequest))
	s.mux.HandleFunc("/v1/admin-network-policies", s.wrap(s.AdminNetworkPoliciesRequest))
	s.mux.HandleFunc("/v1/admin-network-policy/", s.wrap(s.AdminNetworkPolicySpecificRequest))

	s.mux.HandleFunc("/v1/object-kinds", s.wrap(s.ObjectKindsRequest))
	s.mux.HandleFunc("/v1/object-kind/", s.wrap(s.ObjectKindSpecificRequest))
	s.mux.HandleFunc("/v1/objects/", s.wrap(s.ObjectsRequest))
	s.mux.HandleFunc("/v1/object/", s.wrap(s.ObjectSpecificRequest))
	s.mux.HandleFunc("/v1/releases", s.wrap(s.ReleasesRequest))
	s.mux.HandleFunc("/v1/release/", s.wrap(s.ReleaseSpecificRequest))
	s.mux.HandleFunc("/v1/rigger/registry/", s.wrap(s.RiggerRegistryRequest))
	s.mux.HandleFunc("/v1/rigger/install", s.wrap(s.RiggerInstallRequest))
	s.mux.HandleFunc("/v1/rigger/stack/", s.wrap(s.RiggerStackRequest))
	s.mux.HandleFunc("/v1/rigger/operation/", s.wrap(s.RiggerOperationRequest))
	s.mux.HandleFunc("/v1/rigger/bundles", s.wrap(s.RiggerBundlesRequest))
	s.mux.HandleFunc("/v1/rigger/bundle", s.wrap(s.RiggerBundleRequest))
	s.mux.HandleFunc("/v1/rigger/bundle/", s.wrap(s.RiggerBundleRequest))
	s.mux.HandleFunc("/v1/rigger/info", s.wrap(s.RiggerInfoRequest))

	s.mux.HandleFunc("/v1/allocations", s.wrap(s.AllocsRequest))
	s.mux.HandleFunc("/v1/allocation/", s.wrap(s.AllocSpecificRequest))

	s.mux.HandleFunc("/v1/evaluations", s.wrap(s.EvalsRequest))
	s.mux.HandleFunc("/v1/evaluations/count", s.wrap(s.EvalsCountRequest))
	s.mux.HandleFunc("/v1/evaluation/", s.wrap(s.EvalSpecificRequest))

	s.mux.HandleFunc("/v1/deployments", s.wrap(s.DeploymentsRequest))
	s.mux.HandleFunc("/v1/deployment/", s.wrap(s.DeploymentSpecificRequest))

	s.mux.HandleFunc("/v1/volumes", s.wrap(s.CSIVolumesRequest))
	s.mux.HandleFunc("/v1/volumes/external", s.wrap(s.CSIExternalVolumesRequest))
	s.mux.HandleFunc("/v1/volumes/snapshot", s.wrap(s.CSISnapshotsRequest))
	s.mux.HandleFunc("/v1/volume/csi/", s.wrap(s.CSIVolumeSpecificRequest))
	s.mux.HandleFunc("/v1/plugins", s.wrap(s.CSIPluginsRequest))
	s.mux.HandleFunc("/v1/plugin/csi/", s.wrap(s.CSIPluginSpecificRequest))

	s.mux.HandleFunc("/v1/acl/policies", s.wrap(s.ACLPoliciesRequest))
	s.mux.HandleFunc("/v1/acl/policy/", s.wrap(s.ACLPolicySpecificRequest))

	s.mux.HandleFunc("/v1/acl/token/onetime", s.wrap(s.UpsertOneTimeToken))
	s.mux.HandleFunc("/v1/acl/token/onetime/exchange", s.wrap(s.ExchangeOneTimeToken))
	s.mux.HandleFunc("/v1/acl/bootstrap", s.wrap(s.ACLTokenBootstrap))
	s.mux.HandleFunc("/v1/acl/tokens", s.wrap(s.ACLTokensRequest))
	s.mux.HandleFunc("/v1/acl/token", s.wrap(s.ACLTokenSpecificRequest))
	s.mux.HandleFunc("/v1/acl/token/", s.wrap(s.ACLTokenSpecificRequest))

	// Register our ACL role handlers.
	s.mux.HandleFunc("/v1/acl/roles", s.wrap(s.ACLRoleListRequest))
	s.mux.HandleFunc("/v1/acl/role", s.wrap(s.ACLRoleRequest))
	s.mux.HandleFunc("/v1/acl/role/", s.wrap(s.ACLRoleSpecificRequest))

	// Register our ACL auth-method handlers.
	s.mux.HandleFunc("/v1/acl/auth-methods", s.wrap(s.ACLAuthMethodListRequest))
	s.mux.HandleFunc("/v1/acl/auth-method", s.wrap(s.ACLAuthMethodRequest))
	s.mux.HandleFunc("/v1/acl/auth-method/", s.wrap(s.ACLAuthMethodSpecificRequest))

	// Register our ACL binding rule handlers.
	s.mux.HandleFunc("/v1/acl/binding-rules", s.wrap(s.ACLBindingRuleListRequest))
	s.mux.HandleFunc("/v1/acl/binding-rule", s.wrap(s.ACLBindingRuleRequest))
	s.mux.HandleFunc("/v1/acl/binding-rule/", s.wrap(s.ACLBindingRuleSpecificRequest))

	// Register out ACL OIDC SSO and auth handlers.
	s.mux.HandleFunc("/v1/acl/oidc/auth-url", s.wrap(s.ACLOIDCAuthURLRequest))
	s.mux.HandleFunc("/v1/acl/oidc/complete-auth", s.wrap(s.ACLOIDCCompleteAuthRequest))
	s.mux.HandleFunc("/v1/acl/login", s.wrap(s.ACLLoginRequest))

	s.mux.Handle("/v1/client/fs/", wrapCORS(s.wrap(s.FsRequest)))
	s.mux.HandleFunc("/v1/client/gc", s.wrap(s.ClientGCRequest))
	s.mux.Handle("/v1/client/stats", wrapCORS(s.wrap(s.ClientStatsRequest)))
	s.mux.Handle("/v1/client/allocation/", wrapCORS(s.wrap(s.ClientAllocRequest)))
	s.mux.Handle("/v1/client/metadata", wrapCORS(s.wrap(s.NodeMetaRequest)))

	s.mux.HandleFunc("/v1/agent/self", s.wrap(s.AgentSelfRequest))
	s.mux.HandleFunc("/v1/agent/join", s.wrap(s.AgentJoinRequest))
	s.mux.HandleFunc("/v1/agent/members", s.wrap(s.AgentMembersRequest))
	s.mux.HandleFunc("/v1/agent/force-leave", s.wrap(s.AgentForceLeaveRequest))
	s.mux.HandleFunc("/v1/agent/servers", s.wrap(s.AgentServersRequest))
	s.mux.HandleFunc("/v1/agent/schedulers", s.wrap(s.AgentSchedulerWorkerInfoRequest))
	s.mux.HandleFunc("/v1/agent/schedulers/config", s.wrap(s.AgentSchedulerWorkerConfigRequest))
	s.mux.HandleFunc("/v1/agent/keyring/", s.wrap(s.KeyringOperationRequest))
	s.mux.HandleFunc("/v1/agent/health", s.wrap(s.HealthRequest))
	s.mux.HandleFunc("/v1/agent/host", s.wrap(s.AgentHostRequest))

	// Register our service registration handlers.
	s.mux.HandleFunc("/v1/services", s.wrap(s.ServiceRegistrationListRequest))
	s.mux.HandleFunc("/v1/service/", s.wrap(s.ServiceRegistrationRequest))
	s.mux.HandleFunc("/v1/services/external", s.wrap(s.ExternalServiceListRequest))

	// Monitor is *not* an untrusted endpoint despite the log contents
	// potentially containing unsanitized user input. Monitor, like
	// "/v1/client/fs/logs", explicitly sets a "text/plain" or
	// "application/json" Content-Type depending on the ?plain= query
	// parameter.
	s.mux.HandleFunc("/v1/agent/monitor", s.wrap(s.AgentMonitor))

	s.mux.HandleFunc("/v1/agent/pprof/", s.wrapNonJSON(s.AgentPprofRequest))

	s.mux.HandleFunc("/v1/metrics", s.wrap(s.MetricsRequest))
	s.mux.HandleFunc("/v1/metrics/history", s.wrap(s.MetricsHistoryRequest))
	s.mux.HandleFunc("/v1/metrics/report", s.wrap(s.MetricsReportRequest))
	s.mux.HandleFunc("/v1/metrics/series", s.wrap(s.MetricsSeriesRequest))
	s.mux.HandleFunc("/v1/metrics/summary", s.wrap(s.MetricsSummaryRequest))

	s.mux.HandleFunc("/v1/validate/job", s.wrap(s.ValidateJobRequest))

	s.mux.HandleFunc("/v1/regions", s.wrap(s.RegionListRequest))

	s.mux.HandleFunc("/v1/scaling/policies", s.wrap(s.ScalingPoliciesRequest))
	s.mux.HandleFunc("/v1/scaling/policy/", s.wrap(s.ScalingPolicySpecificRequest))

	s.mux.HandleFunc("/v1/status/leader", s.wrap(s.StatusLeaderRequest))
	s.mux.HandleFunc("/v1/status/peers", s.wrap(s.StatusPeersRequest))

	s.mux.HandleFunc("/v1/search/fuzzy", s.wrap(s.FuzzySearchRequest))
	s.mux.HandleFunc("/v1/search", s.wrap(s.SearchRequest))
	s.mux.HandleFunc("/v1/operator/raft/", s.wrap(s.OperatorRequest))
	s.mux.HandleFunc("/v1/operator/keyring/", s.wrap(s.KeyringRequest))
	s.mux.HandleFunc("/v1/operator/seal", s.wrap(s.OperatorSealStatusRequest))
	s.mux.HandleFunc("/v1/operator/unseal", s.wrap(s.OperatorUnsealRequest))
	s.mux.HandleFunc("/v1/operator/seal/recover", s.wrap(s.OperatorSealRecoverRequest))
	s.mux.HandleFunc("/v1/operator/autopilot/configuration", s.wrap(s.OperatorAutopilotConfiguration))
	s.mux.HandleFunc("/v1/operator/autopilot/health", s.wrap(s.OperatorServerHealth))
	s.mux.HandleFunc("/v1/operator/bus", s.wrap(s.OperatorBusStatus))
	s.mux.HandleFunc("/v1/operator/rebalancer", s.wrap(s.OperatorRebalancerStatus))
	s.mux.HandleFunc("/v1/operator/rebalancer/move", s.wrap(s.OperatorRebalancerMove))
	s.mux.HandleFunc("/v1/cdc/consumer/", s.wrap(s.CDCConsumerRequest))
	s.mux.HandleFunc("/v1/operator/metrics-store", s.wrap(s.OperatorMetricsStoreStatus))
	s.mux.HandleFunc("/v1/operator/consul-kv/migrate", s.wrap(s.OperatorConsulKVMigrate))
	s.mux.HandleFunc("/v1/operator/consul-kv/restore", s.wrap(s.OperatorConsulKVRestore))
	// Norca: the keys of the built-in Consul KV, read-only.
	s.mux.HandleFunc("/v1/consul-kv", s.wrap(s.ConsulKVListRequest))
	s.mux.HandleFunc("/v1/operator/snapshot", s.wrap(s.SnapshotRequest))
	s.mux.HandleFunc("/v1/operator/backups", s.wrap(s.BackupsRequest))
	s.mux.HandleFunc("/v1/operator/backup/", s.wrap(s.BackupSpecificRequest))

	s.mux.HandleFunc("/v1/system/gc", s.wrap(s.GarbageCollectRequest))
	s.mux.HandleFunc("/v1/system/reconcile/summaries", s.wrap(s.ReconcileJobSummaries))

	s.mux.HandleFunc("/v1/operator/scheduler/configuration", s.wrap(s.OperatorSchedulerConfiguration))

	s.mux.HandleFunc("/v1/event/stream", s.wrap(s.EventStream))

	s.mux.HandleFunc("/v1/namespaces", s.wrap(s.NamespacesRequest))
	s.mux.HandleFunc("/v1/namespace", s.wrap(s.NamespaceCreateRequest))
	s.mux.HandleFunc("/v1/namespace/", s.wrap(s.NamespaceSpecificRequest))

	s.mux.HandleFunc("/v1/quotas", s.wrap(s.QuotasRequest))
	s.mux.HandleFunc("/v1/quota-usages", s.wrap(s.QuotaUsagesRequest))
	s.mux.HandleFunc("/v1/quota/", s.wrap(s.QuotaSpecificRequest))
	s.mux.HandleFunc("/v1/quota", s.wrap(s.QuotaCreateRequest))

	s.mux.Handle("/v1/vars", wrapCORS(s.wrap(s.VariablesListRequest)))
	s.mux.Handle("/v1/var/", wrapCORSWithAllowedMethods(s.wrap(s.VariableSpecificRequest), "HEAD", "GET", "PUT", "DELETE"))

	// Secrets of the built-in secret store (Norca)
	s.mux.HandleFunc("/v1/secrets", s.wrap(s.SecretsListRequest))
	s.mux.HandleFunc("/v1/secret/", s.wrap(s.SecretSpecificRequest))
	s.mux.HandleFunc("/v1/secret-engines", s.wrap(s.SecretEnginesListRequest))
	s.mux.HandleFunc("/v1/secret-engine/", s.wrap(s.SecretEngineSpecificRequest))
	s.mux.HandleFunc("/v1/secret-leases", s.wrap(s.SecretLeasesListRequest))
	s.mux.HandleFunc("/v1/secret-lease/", s.wrap(s.SecretLeaseSpecificRequest))

	agentConfig := s.agent.GetConfig()
	uiConfigEnabled := agentConfig.UI != nil && pointer.Eq(agentConfig.UI.Enabled, pointer.Of(true))

	if uiEnabled && uiConfigEnabled {
		s.mux.Handle("/ui/", http.StripPrefix("/ui/", s.handleUI(agentConfig.UI.ContentSecurityPolicy, http.FileServer(&UIAssetWrapper{FileSystem: assetFS()}))))
		s.logger.Debug("UI is enabled")
	} else {
		// Write the stubHTML
		s.mux.HandleFunc("/ui/", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(stubHTML))
		})
		if uiEnabled && !uiConfigEnabled {
			s.logger.Warn("UI is disabled")
		} else {
			s.logger.Debug("UI is disabled in this build")
		}
	}
	s.mux.Handle("/", s.handleRootFallthrough())

	if enableDebug {
		if !agentConfig.DevMode {
			s.logger.Warn("enable_debug is set to true. This is insecure and should not be enabled in production")
		}
		s.mux.HandleFunc("/debug/pprof/", pprof.Index)
		s.mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		s.mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		s.mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		s.mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
}

// builtinAPI is a wrapper around serving the HTTP API to arbitrary listeners
// such as the Task API. It is necessary because the HTTP servers are created
// *after* the client has been initialized, so this wrapper blocks Serve
// requests from task api hooks until the HTTP server is setup and ready to
// accept from new listeners.
//
// bufconndialer provides similar functionality to consul-template except it
// satisfies the Dialer API as opposed to the Serve(Listener) API.
type builtinAPI struct {
	// srvReadyCh is closed when srv is ready
	srvReadyCh chan struct{}

	// srv is a builtin http server. Must lock around setting as it could happen
	// concurrently with shutting down.
	srv     *http.Server
	srvLock sync.Mutex
}

func newBuiltinAPI() *builtinAPI {
	return &builtinAPI{
		srvReadyCh: make(chan struct{}),
	}
}

// SetServer sets the API HTTP server for Serve to add listeners to.
//
// It must be called exactly once and will noop on subsequent calls.
func (b *builtinAPI) SetServer(srv *http.Server) {
	select {
	case <-b.srvReadyCh:
		return
	default:
	}

	b.srvLock.Lock()
	defer b.srvLock.Unlock()

	b.srv = srv
	close(b.srvReadyCh)
}

// Serve the HTTP API on the listener unless the context is canceled before the
// HTTP API is ready to serve listeners. A non-nil error will always be
// returned, but http.ErrServerClosed and net.ErrClosed can likely be ignored
// as they indicate the server or listener is being shutdown.
func (b *builtinAPI) Serve(ctx context.Context, l net.Listener) error {
	select {
	case <-ctx.Done():
		// Caller canceled context before server was ready.
		return ctx.Err()
	case <-b.srvReadyCh:
		// Server ready for listeners! Continue on...
	}

	return b.srv.Serve(l)
}

func (b *builtinAPI) Shutdown() {
	b.srvLock.Lock()
	defer b.srvLock.Unlock()

	if b.srv != nil {
		b.srv.Close()
	}

	select {
	case <-b.srvReadyCh:
	default:
		close(b.srvReadyCh)
	}
}

// HTTPCodedError is used to provide the HTTP error code
type HTTPCodedError interface {
	error
	Code() int
}

type UIAssetWrapper struct {
	FileSystem *assetfs.AssetFS
}

func (fs *UIAssetWrapper) Open(name string) (http.File, error) {
	if file, err := fs.FileSystem.Open(name); err == nil {
		return file, nil
	} else {
		// serve index.html instead of 404ing
		if err == os.ErrNotExist {
			return fs.FileSystem.Open("index.html")
		}
		return nil, err
	}
}

func CodedError(c int, s string) HTTPCodedError {
	return &codedError{s, c}
}

type codedError struct {
	s    string
	code int
}

func (e *codedError) Error() string {
	return e.s
}

func (e *codedError) Code() int {
	return e.code
}

func (s *HTTPServer) handleUI(policy *config.ContentSecurityPolicy, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		header := w.Header()
		header.Add("Content-Security-Policy", policy.String())
		h.ServeHTTP(w, req)
	})
}

func (s *HTTPServer) handleRootFallthrough() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/" {
			url := "/ui/"
			if req.URL.RawQuery != "" {
				url = url + "?" + req.URL.RawQuery
			}
			http.Redirect(w, req, url, http.StatusTemporaryRedirect)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// errCodeFromHandler returns the status code and the text that answer a request
// that failed with err. A refused caller gets 403, wherever its credential was
// looked at.
func errCodeFromHandler(err error) (int, string) {
	if err == nil {
		return 0, ""
	}

	code := 500
	errMsg := err.Error()
	if http, ok := err.(HTTPCodedError); ok {
		code = http.Code()
	} else if ecode, emsg, ok := structs.CodeFromRPCCodedErr(err); ok {
		code = ecode
		errMsg = emsg
	} else {
		// RPC errors get wrapped, so manually unwrap by only looking at their suffix
		if refusal := structs.RefusalOf(err); refusal != nil {
			errMsg = refusal.Error()
			code = 403
		} else if strings.HasSuffix(errMsg, structs.ErrJobRegistrationDisabled.Error()) {
			errMsg = structs.ErrJobRegistrationDisabled.Error()
			code = 403
		} else if strings.HasSuffix(errMsg, structs.ErrIncompatibleFiltering.Error()) {
			errMsg = structs.ErrIncompatibleFiltering.Error()
			code = 400
		} else if structs.IsErrSealed(err) {
			code = 503
		}
	}

	return code, errMsg
}

// wrap is used to wrap functions to make them more convenient
func (s *HTTPServer) wrap(handler func(resp http.ResponseWriter, req *http.Request) (interface{}, error)) func(resp http.ResponseWriter, req *http.Request) {
	f := func(resp http.ResponseWriter, req *http.Request) {
		setHeaders(resp, s.agent.GetConfig().HTTPAPIResponseHeaders)
		if s.rateLimited(resp, req) {
			return
		}
		// Invoke the handler
		reqURL := req.URL.String()
		start := time.Now()
		logger := telemetry.LogWith(s.logger, req.Context())
		defer func() {
			logger.Debug("request complete", "http_method", req.Method, "http_path", reqURL, "duration", time.Since(start))
		}()
		obj, err := handler(resp, req)

		// Check for an error
	HAS_ERR:
		if err != nil {
			code, errMsg := errCodeFromHandler(err)
			resp.WriteHeader(code)
			resp.Write([]byte(errMsg))
			if isAPIClientError(code) {
				logger.Debug("request failed", "http_method", req.Method, "http_path", reqURL, "error", err, "http_status", code)
			} else {
				logger.Error("request failed", "http_method", req.Method, "http_path", reqURL, "error", err, "http_status", code)
			}
			return
		}

		// Write out the JSON object
		if obj != nil {
			var buf []byte
			if buf, err = encodeJSON(obj, wantsPretty(req)); err != nil {
				goto HAS_ERR
			}
			resp.Header().Set("Content-Type", "application/json")
			resp.Write(buf)
		}
	}
	return f
}

// wantsPretty is whether the client asks for an indented response.
func wantsPretty(req *http.Request) bool {
	v, ok := req.URL.Query()["pretty"]
	return ok && len(v) > 0 && v[0] != "0"
}

// encodeJSON encodes the object of a response.
func encodeJSON(obj any, pretty bool) ([]byte, error) {
	handle := structs.JsonHandleWithExtensions
	if pretty {
		handle = structs.JsonHandlePretty
	}
	var buf bytes.Buffer
	if err := codec.NewEncoder(&buf, handle).Encode(obj); err != nil {
		return nil, err
	}
	if pretty {
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// wrapNonJSON is used to wrap functions returning non JSON
// serializeable data to make them more convenient. It is primarily
// responsible for setting nomad headers and logging.
// Handler functions are responsible for setting Content-Type Header
func (s *HTTPServer) wrapNonJSON(handler func(resp http.ResponseWriter, req *http.Request) ([]byte, error)) func(resp http.ResponseWriter, req *http.Request) {
	f := func(resp http.ResponseWriter, req *http.Request) {
		setHeaders(resp, s.agent.GetConfig().HTTPAPIResponseHeaders)
		if s.rateLimited(resp, req) {
			return
		}
		// Invoke the handler
		reqURL := req.URL.String()
		start := time.Now()
		logger := telemetry.LogWith(s.logger, req.Context())
		defer func() {
			logger.Debug("request complete", "http_method", req.Method, "http_path", reqURL, "duration", time.Since(start))
		}()
		obj, err := handler(resp, req)

		// Check for an error
		if err != nil {
			code, errMsg := errCodeFromHandler(err)
			resp.WriteHeader(code)
			resp.Write([]byte(errMsg))
			if isAPIClientError(code) {
				logger.Debug("request failed", "http_method", req.Method, "http_path", reqURL, "error", err, "http_status", code)
			} else {
				logger.Error("request failed", "http_method", req.Method, "http_path", reqURL, "error", err, "http_status", code)
			}
			return
		}

		// write response
		if obj != nil {
			resp.Write(obj)
		}
	}
	return f
}

// isAPIClientError returns true if the passed http code represents a client error
func isAPIClientError(code int) bool {
	return 400 <= code && code <= 499
}

// decodeBody is used to decode a JSON request body
func decodeBody(req *http.Request, out interface{}) error {

	if req.Body == http.NoBody {
		return errors.New("Request body is empty")
	}

	dec := json.NewDecoder(req.Body)
	return dec.Decode(&out)
}

// decodeTextBody is decodeBody for values that a user stores. The JSON decoder
// replaces bytes that are not UTF-8 without an error, so a binary value would be
// stored damaged. It looks at the body before that and refuses it.
func decodeTextBody(req *http.Request, out interface{}) error {
	if req.Body == http.NoBody {
		return errors.New("Request body is empty")
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return err
	}
	if !utf8.Valid(raw) {
		return errors.New("the body is not valid UTF-8 text: encode binary data as base64 before it is stored")
	}
	return json.NewDecoder(bytes.NewReader(raw)).Decode(out)
}

// setIndex is used to set the index response header
func setIndex(resp http.ResponseWriter, index uint64) {
	resp.Header().Set("X-Nomad-Index", strconv.FormatUint(index, 10))
}

// setKnownLeader is used to set the known leader header
func setKnownLeader(resp http.ResponseWriter, known bool) {
	s := "true"
	if !known {
		s = "false"
	}
	resp.Header().Set("X-Nomad-KnownLeader", s)
}

// setLastContact is used to set the last contact header
func setLastContact(resp http.ResponseWriter, last time.Duration) {
	lastMsec := uint64(last / time.Millisecond)
	resp.Header().Set("X-Nomad-LastContact", strconv.FormatUint(lastMsec, 10))
}

// setNextToken is used to set the next token header for pagination
func setNextToken(resp http.ResponseWriter, nextToken string) {
	if nextToken != "" {
		resp.Header().Set("X-Nomad-NextToken", nextToken)
	}
}

// setMeta is used to set the query response meta data
func setMeta(resp http.ResponseWriter, m *structs.QueryMeta) {
	setIndex(resp, m.Index)
	setLastContact(resp, m.LastContact)
	setKnownLeader(resp, m.KnownLeader)
	setNextToken(resp, m.NextToken)
}

// setHeaders is used to set canonical response header fields
func setHeaders(resp http.ResponseWriter, headers map[string]string) {
	for field, value := range headers {
		resp.Header().Set(field, value)
	}
}

// parseWait is used to parse the ?wait and ?index query params
// Returns true on error
func parseWait(resp http.ResponseWriter, req *http.Request, b *structs.QueryOptions) bool {
	query := req.URL.Query()
	if wait := query.Get("wait"); wait != "" {
		dur, err := time.ParseDuration(wait)
		if err != nil {
			resp.WriteHeader(http.StatusBadRequest)
			resp.Write([]byte("Invalid wait time"))
			return true
		}
		b.MaxQueryTime = dur
	}
	if idx := query.Get("index"); idx != "" {
		index, err := strconv.ParseUint(idx, 10, 64)
		if err != nil {
			resp.WriteHeader(http.StatusBadRequest)
			resp.Write([]byte("Invalid index"))
			return true
		}
		b.MinQueryIndex = index
	}
	return false
}

// parseConsistency is used to parse the ?stale query params.
// parseConsistency parses the ?stale and ?consistent query params. It returns
// true when it wrote an error response.
func parseConsistency(resp http.ResponseWriter, req *http.Request, b *structs.QueryOptions) bool {
	query := req.URL.Query()
	parseFlag := func(name string, dst *bool) bool {
		val, ok := query[name]
		if !ok {
			return false
		}
		if len(val) == 0 || val[0] == "" {
			*dst = true
			return false
		}
		v, err := strconv.ParseBool(val[0])
		if err != nil {
			resp.WriteHeader(http.StatusBadRequest)
			_, _ = resp.Write([]byte(fmt.Sprintf("Expect `true` or `false` for `%s` query string parameter, got %s", name, val[0])))
			return true
		}
		*dst = v
		return false
	}
	if parseFlag("stale", &b.AllowStale) || parseFlag("consistent", &b.Consistent) {
		return true
	}
	if b.AllowStale && b.Consistent {
		resp.WriteHeader(http.StatusBadRequest)
		_, _ = resp.Write([]byte("Cannot specify both `stale` and `consistent` query string parameters"))
		return true
	}
	return false
}

// parsePrefix is used to parse the ?prefix query param
func parsePrefix(req *http.Request, b *structs.QueryOptions) {
	query := req.URL.Query()
	if prefix := query.Get("prefix"); prefix != "" {
		b.Prefix = prefix
	}
}

// parseRegion is used to parse the ?region query param
func (s *HTTPServer) parseRegion(req *http.Request, r *string) {
	if other := req.URL.Query().Get("region"); other != "" {
		*r = other
	} else if *r == "" {
		*r = s.agent.GetConfig().Region
	}
}

// parseNamespace is used to parse the ?namespace parameter
func parseNamespace(req *http.Request, n *string) {
	if other := req.URL.Query().Get("namespace"); other != "" {
		*n = other
	} else if *n == "" {
		*n = structs.DefaultNamespace
	}
}

// parseIdempotencyToken is used to parse the ?idempotency_token parameter
func parseIdempotencyToken(req *http.Request, n *string) {
	if idempotencyToken := req.URL.Query().Get("idempotency_token"); idempotencyToken != "" {
		*n = idempotencyToken
	}
}

// parseBool parses a query parameter to a boolean or returns (nil, nil) if the
// parameter is not present.
func parseBool(req *http.Request, field string) (*bool, error) {
	if str := req.URL.Query().Get(field); str != "" {
		param, err := strconv.ParseBool(str)
		if err != nil {
			return nil, fmt.Errorf("Failed to parse value of %q (%v) as a bool: %v", field, str, err)
		}
		return &param, nil
	}

	return nil, nil
}

// parseInt parses a query parameter to a int or returns (nil, nil) if the
// parameter is not present.
func parseInt(req *http.Request, field string) (*int, error) {
	if str := req.URL.Query().Get(field); str != "" {
		param, err := strconv.Atoi(str)
		if err != nil {
			return nil, fmt.Errorf("Failed to parse value of %q (%v) as a int: %v", field, str, err)
		}
		return &param, nil
	}
	return nil, nil
}

// parseToken is used to parse the X-Nomad-Token param
func (s *HTTPServer) parseToken(req *http.Request, token *string) {
	if other := req.Header.Get("X-Nomad-Token"); other != "" {
		*token = strings.TrimSpace(other)
		return
	}

	if other := req.Header.Get("Authorization"); other != "" {
		// HTTP Authorization headers are in the format: <Scheme>[SPACE]<Value>
		// Ref. https://tools.ietf.org/html/rfc7236#section-3
		parts := strings.Split(other, " ")

		// Authorization Header is invalid if containing 1 or 0 parts, e.g.:
		// "" || "<Scheme><Value>" || "<Scheme>" || "<Value>"
		if len(parts) > 1 {
			scheme := parts[0]
			// Everything after "<Scheme>" is "<Value>", trimmed
			value := strings.TrimSpace(strings.Join(parts[1:], " "))

			// <Scheme> must be "Bearer"
			if strings.ToLower(scheme) == "bearer" {
				// Since Bearer tokens shouldn't contain spaces (rfc6750#section-2.1)
				// "value" is tokenized, only the first item is used
				*token = strings.TrimSpace(strings.Split(value, " ")[0])
			}
		}
	}
}

// parse is a convenience method for endpoints that need to parse multiple flags
// It sets r to the region and b to the QueryOptions in req
func (s *HTTPServer) parse(resp http.ResponseWriter, req *http.Request, r *string, b *structs.QueryOptions) bool {
	s.parseRegion(req, r)
	s.parseToken(req, &b.AuthToken)
	if parseConsistency(resp, req, b) {
		return true
	}
	parsePrefix(req, b)
	parseNamespace(req, &b.Namespace)
	parsePagination(req, b)
	parseFilter(req, b)
	parseReverse(req, b)
	parseTraceParent(req, &b.InternalRpcInfo)
	return parseWait(resp, req, b)
}

// parsePagination parses the pagination fields for QueryOptions
func parsePagination(req *http.Request, b *structs.QueryOptions) {
	query := req.URL.Query()
	rawPerPage := query.Get("per_page")
	if rawPerPage != "" {
		perPage, err := strconv.ParseInt(rawPerPage, 10, 32)
		if err == nil {
			b.PerPage = int32(perPage)
		}
	}

	b.NextToken = query.Get("next_token")
}

// parseFilter parses the filter query parameter for QueryOptions
func parseFilter(req *http.Request, b *structs.QueryOptions) {
	query := req.URL.Query()
	if filter := query.Get("filter"); filter != "" {
		b.Filter = filter
	}
}

// parseReverse parses the reverse query parameter for QueryOptions
func parseReverse(req *http.Request, b *structs.QueryOptions) {
	query := req.URL.Query()
	b.Reverse = query.Get("reverse") == "true"
}

// parseNode parses the node_id query parameter for node specific requests.
func parseNode(req *http.Request, nodeID *string) {
	if n := req.URL.Query().Get("node_id"); n != "" {
		*nodeID = n
	}
}

// parseNodeListStubFields parses query parameters related to node list stubs
// fields.
func parseNodeListStubFields(req *http.Request) (*structs.NodeStubFields, error) {
	fields := &structs.NodeStubFields{}

	// Parse resources field selection.
	resources, err := parseBool(req, "resources")
	if err != nil {
		return nil, err
	}
	if resources != nil {
		fields.Resources = *resources
	}

	// Parse OS field selection.
	os, err := parseBool(req, "os")
	if err != nil {
		return nil, err
	}
	if os != nil {
		fields.OS = *os
	}

	return fields, nil
}

// parseWriteRequest is a convenience method for endpoints that need to parse a
// write request.
func (s *HTTPServer) parseWriteRequest(req *http.Request, w *structs.WriteRequest) {
	parseNamespace(req, &w.Namespace)
	s.parseToken(req, &w.AuthToken)
	s.parseRegion(req, &w.Region)
	parseIdempotencyToken(req, &w.IdempotencyToken)
	parseTraceParent(req, &w.InternalRpcInfo)
}

// wrapUntrustedContent wraps handlers in a http.ResponseWriter that prevents
// setting Content-Types that a browser may render (eg text/html). Any API that
// returns service-generated content (eg /v1/client/fs/cat) must be wrapped.
func (s *HTTPServer) wrapUntrustedContent(handler handlerFn) handlerFn {
	return func(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
		resp, closeWriter := noxssrw.NewResponseWriter(resp)
		defer func() {
			if _, err := closeWriter(); err != nil {
				// Can't write an error response at this point so just
				// log. s.wrap does not even log when resp.Write fails,
				// so log at low level.
				s.logger.Debug("error writing HTTP response", "error", err,
					"http_method", req.Method, "http_path", req.URL.Path)
			}
		}()

		// Call the wrapped handler
		return handler(resp, req)
	}
}

// wrapCORS wraps a HandlerFunc in allowCORS with read ("HEAD", "GET") methods
// and returns a http.Handler
func wrapCORS(f func(http.ResponseWriter, *http.Request)) http.Handler {
	return wrapCORSWithAllowedMethods(f, "HEAD", "GET")
}

// wrapCORSWithAllowedMethods wraps a HandlerFunc in an allowCORS with the given
// method list and returns a http.Handler
func wrapCORSWithAllowedMethods(f func(http.ResponseWriter, *http.Request), methods ...string) http.Handler {
	return allowCORSWithMethods(methods...).Handler(http.HandlerFunc(f))
}

// authMiddleware implements the http.Handler interface to enforce
// authentication for *all* requests. Even with ACLs enabled there are
// endpoints which are accessible without authenticating. This middleware is
// used for the Task API to enfoce authentication for all API access.
type authMiddleware struct {
	srv     *HTTPServer
	wrapped http.Handler
}

func newAuthMiddleware(srv *HTTPServer, h http.Handler) http.Handler {
	return &authMiddleware{
		srv:     srv,
		wrapped: h,
	}
}

func (a *authMiddleware) ServeHTTP(resp http.ResponseWriter, req *http.Request) {
	args := structs.GenericRequest{}
	reply := structs.ACLWhoAmIResponse{}
	if a.srv.parse(resp, req, &args.Region, &args.QueryOptions) {
		// Error parsing request, 400
		resp.WriteHeader(http.StatusBadRequest)
		resp.Write([]byte(http.StatusText(http.StatusBadRequest)))
		return
	}

	if args.AuthToken == "" {
		// 401 instead of 403 since no token was present.
		resp.WriteHeader(http.StatusUnauthorized)
		resp.Write([]byte(http.StatusText(http.StatusUnauthorized)))
		return
	}

	if err := a.srv.agent.RPC("ACL.WhoAmI", &args, &reply); err != nil {
		// When ACLs are enabled, WhoAmI refuses bad credentials, so convert it
		// to a Forbidden response code.
		if structs.RefusalOf(err) != nil {
			a.srv.logger.Debug("failed to authenticate Task API request", "error", err, "http_method", req.Method, "http_path", req.URL.Path)
			resp.WriteHeader(http.StatusForbidden)
			resp.Write([]byte(http.StatusText(http.StatusForbidden)))
			return
		}

		a.srv.logger.Error("error authenticating built API request", "error", err, "http_path", req.URL.Path, "http_method", req.Method)
		resp.WriteHeader(http.StatusInternalServerError)
		resp.Write([]byte("Server error authenticating request\n"))
		return
	}

	// Require an acl token or workload identity
	if reply.Identity == nil || (reply.Identity.ACLToken == nil && reply.Identity.Claims == nil) {
		a.srv.logger.Debug("failed to authenticate Task API request", "http_method", req.Method, "http_path", req.URL.Path)
		resp.WriteHeader(http.StatusForbidden)
		resp.Write([]byte(http.StatusText(http.StatusForbidden)))
		return
	}

	a.srv.logger.Trace("authenticated request", "identity", reply.Identity.String(), "http_method", req.Method, "http_path", req.URL.Path)
	a.wrapped.ServeHTTP(resp, req)
}
