// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

const (
	// startTimeout bounds how long New and SetRoutes wait for the embedded
	// server. NATS opens every stream before it listens, which takes minutes
	// with a big store after a crash: the start goes on in the background.
	startTimeout = 10 * time.Second

	// startReportInterval is how often a start that is still at work is
	// logged.
	startReportInterval = time.Minute

	// startRetryMin and startRetryMax bound the wait before a start that
	// failed is tried again.
	startRetryMin = 5 * time.Second
	startRetryMax = time.Minute

	// stopTimeout bounds how long Shutdown waits for a start at work.
	stopTimeout = 5 * time.Second
)

// ErrStarting is the error of what needs the embedded server while it opens
// its store.
var ErrStarting = errors.New("the system bus is still starting: it opens its store")

var (
	// errStopped is the end of a launch because of Shutdown.
	errStopped = errors.New("the system bus is stopped")

	// errModeChanged is the end of a launch of a standalone bus that got a
	// route meanwhile: the next one is clustered.
	errModeChanged = errors.New("the system bus became clustered during its start")
)

// launch is an embedded server on its way to run, with what it was made from.
type launch struct {
	ns        *natsserver.Server
	listener  *clientListener
	opts      *natsserver.Options
	logger    *natsLogger
	clustered bool
	routes    []string

	clientTLS, clusterTLS *tls.Config
}

// launchServer starts an embedded server in the background, in the mode of
// s.clustered, and tries again until one runs. The returned channel gets the
// result of the first try. The caller holds routesLock, or is New, and
// s.ns is nil.
func (s *Server) launchServer() <-chan error {
	first := make(chan error, 1)
	s.nsLock.Lock()
	defer s.nsLock.Unlock()
	if s.stopped() {
		first <- errStopped
		return first
	}
	s.startErr = nil
	done := make(chan struct{})
	s.launching = done
	go func() {
		defer close(done)
		s.launchLoop(first)
	}()
	return first
}

func (s *Server) launchLoop(first chan<- error) {
	wait := startRetryMin
	for {
		err := s.launchOnce()
		if errors.Is(err, errModeChanged) {
			continue
		}
		select {
		case first <- err:
		default:
		}
		if err == nil || errors.Is(err, errStopped) {
			return
		}
		s.nsLock.Lock()
		s.startErr = err
		s.nsLock.Unlock()
		s.logger.Error("the system bus did not start, trying again", "error", err, "retry_in", wait)
		select {
		case <-s.stopCh:
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, startRetryMax)
	}
}

// launchOnce makes an embedded server, starts it and hands it over. It takes
// as long as NATS works on the store.
func (s *Server) launchOnce() error {
	s.routesLock.Lock()
	l, err := s.newLaunch()
	s.routesLock.Unlock()
	if err != nil {
		return err
	}

	started := make(chan struct{})
	go s.reportStart(started)
	l.ns.Start()
	close(started)
	// Start returns once the listeners are open, or after a fatal error,
	// which NATS only logs.
	for deadline := time.Now().Add(startTimeout); !l.listener.ready(l.ns, 100*time.Millisecond); {
		fatal := l.logger.fatal.Load()
		if fatal == nil && time.Now().Before(deadline) && !s.stopped() {
			continue
		}
		l.listener.stopFailed(l.ns)
		if fatal != nil {
			return fmt.Errorf("bus: %s", *fatal)
		}
		return fmt.Errorf("bus: the NATS server does not listen on %s", s.address())
	}
	return s.handOver(l)
}

// reportStart logs that the start goes on until it is done.
func (s *Server) reportStart(started <-chan struct{}) {
	begin := time.Now()
	ticker := time.NewTicker(startReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-started:
			return
		case <-ticker.C:
			s.logger.Warn("the system bus still opens its store", "for", time.Since(begin).Round(time.Second))
		}
	}
}

// handOver makes the started server the one of the bus, and applies what
// changed while it started.
func (s *Server) handOver(l *launch) error {
	s.routesLock.Lock()
	defer s.routesLock.Unlock()
	if l.clustered != s.clustered {
		stop(l.ns)
		s.dropClients()
		return errModeChanged
	}

	tlsChanged := l.clientTLS != s.config.ClientTLS || l.clusterTLS != s.config.ClusterTLS
	if tlsChanged || !slices.Equal(l.routes, s.routes) {
		opts := l.opts.Clone()
		if s.clustered {
			opts.Routes = s.routeURLs(s.routes)
		}
		if tlsChanged {
			s.setTLS(opts, s.config.ClientTLS, s.config.ClusterTLS)
		}
		if err := s.reload(l.ns, opts); err != nil {
			stop(l.ns)
			s.dropClients()
			return fmt.Errorf("bus: applying the configuration that changed during the start: %w", err)
		}
		l.opts = opts
	}

	s.nsLock.Lock()
	if s.stopped() {
		s.nsLock.Unlock()
		stop(l.ns)
		return errStopped
	}
	s.ns, s.opts, s.startErr, s.problem = l.ns, l.opts, nil, ""
	s.nsLock.Unlock()
	s.logger.Info("system bus started", "server", s.config.ServerName, "address", s.address(),
		"clustered", l.clustered, "cluster_port", s.config.ClusterPort, "tls", s.config.ClientTLS != nil,
		"leafnode_port", leafPort(s.config))
	if tlsChanged {
		if err := s.recheckTrust(s.config.ClientTLS, s.config.ClusterTLS); err != nil {
			s.logger.Warn("failed to check the open connections against the reloaded TLS configuration", "error", err)
		}
	}
	return nil
}

// awaitStart waits for the first try of launchServer, at most startTimeout: a
// server that takes longer is at work on its store.
func (s *Server) awaitStart(first <-chan error) error {
	timer := time.NewTimer(startTimeout)
	defer timer.Stop()
	select {
	case err := <-first:
		return err
	case <-timer.C:
		s.logger.Warn("the system bus still opens its store; the server goes on without the bus until it is done")
		return nil
	}
}

// stopServer stops the running embedded server, if there is one. The caller
// holds routesLock and launches the next one.
func (s *Server) stopServer() {
	s.nsLock.Lock()
	ns := s.ns
	s.ns = nil
	s.nsLock.Unlock()
	if ns != nil {
		stop(ns)
	}
	s.dropClients()
}

func (s *Server) dropClients() {
	s.l.Lock()
	defer s.l.Unlock()
	clear(s.clients)
}

func stop(ns *natsserver.Server) {
	ns.Shutdown()
	ns.WaitForShutdown()
}

func (s *Server) stopped() bool {
	select {
	case <-s.stopCh:
		return true
	default:
		return false
	}
}

func (s *Server) address() string {
	return net.JoinHostPort(s.config.BindAddr, strconv.Itoa(s.config.Port))
}

// running returns the embedded server, or why there is none.
func (s *Server) running() (*natsserver.Server, error) {
	s.nsLock.RLock()
	defer s.nsLock.RUnlock()
	return s.ns, s.notRunning()
}

// notRunning says why there is no embedded server, nil when there is one. The
// caller holds nsLock.
func (s *Server) notRunning() error {
	switch {
	case s.ns != nil:
		return nil
	case s.startErr != nil:
		return fmt.Errorf("the system bus does not run, its start is tried again: %w", s.startErr)
	default:
		return ErrStarting
	}
}
