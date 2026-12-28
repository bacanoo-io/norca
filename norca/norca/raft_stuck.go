// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/tls"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/raftwatch"
)

// A leader whose disk hangs in a write of Raft stays the leader for good: its
// heartbeats go on, and it can neither write nor step down (helper/raftwatch).
// The region takes no writes then, although other servers could lead it. So the
// process of such a leader ends. It cannot be shut down as usual, which waits
// for Raft and for the disk.
//
// The end of the process may not be enough. A thread in a system call that
// cannot be interrupted keeps the process, and with it all open sockets, until
// the disk answers: clients and servers would wait on connections that nobody
// serves. The connections are closed before for that reason.

// abandonLimit is how long the server waits for its connections to be closed.
// Closing a socket takes no time, unless something holds a lock that waits for
// the disk.
const abandonLimit = 2 * time.Second

// watchRaftStore ends the process when the server is the leader and a write of
// Raft hangs, and logs an error when it is not the leader. It runs until the
// Raft store is closed.
func (s *Server) watchRaftStore(watch *raftwatch.Watch) {
	ticks := s.config.raftWatchTicks
	if ticks == nil {
		ticker := time.NewTicker(raftwatch.Tick)
		defer ticker.Stop()
		ticks = ticker.C
	}
	// The log can be on the same disk, so nothing here waits for it.
	logError := func(msg string, w raftwatch.Write) {
		go s.logger.Error(msg, "write", w.What, "since", w.Since, "limit", raftwatch.Limit)
	}
	watch.Run(s.raftStoreClosed, ticks, raftwatch.Handler{
		IsLeader: s.IsLeader,
		NotLeader: func(w raftwatch.Write) {
			logError("the disk of the Raft store does not answer: a write has not returned", w)
		},
		Leader: func(w raftwatch.Write) {
			if s.config.EndProcess == nil {
				logError("the disk of the Raft store does not answer: a write of the leader has not returned", w)
				return
			}
			s.network.abandon(abandonLimit)
			s.config.EndProcess(fmt.Sprintf("the disk of the Raft store does not answer: %s has not returned since %s. "+
				"This server is the leader of the region and cannot write or step down, "+
				"so its process ends and another server can lead",
				w.What, w.Since.Format(time.RFC3339)))
		},
	})
}

// network knows how to close the listeners and connections of the server when
// its process is about to end without a shutdown.
type network struct {
	lock      sync.Mutex
	abandoned bool
	closers   []func()
}

// onAbandon adds a function that closes some of them. It must not need Raft or
// the disk for that; abandon does not wait long for it.
func (n *network) onAbandon(f func()) {
	n.lock.Lock()
	defer n.lock.Unlock()
	if n.abandoned {
		go f()
		return
	}
	n.closers = append(n.closers, f)
}

// abandon closes them all and returns when that is done, or after the limit.
func (n *network) abandon(limit time.Duration) {
	n.lock.Lock()
	n.abandoned = true
	closers := n.closers
	n.closers = nil
	n.lock.Unlock()

	var wg sync.WaitGroup
	for _, f := range closers {
		wg.Go(f)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(limit):
	}
}

// connSet are open connections, and the listener that they come from if there
// is one, which can be closed at once. Its zero value is ready.
type connSet struct {
	lock     sync.Mutex
	closed   bool
	listener net.Listener
	conns    map[*setConn]struct{}
}

// setListener sets the listener, in the place of one that is closed.
func (s *connSet) setListener(l net.Listener) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.listener = l
	if s.closed {
		_ = l.Close()
	}
}

// add returns conn as a connection of the set, which it leaves when it is
// closed. After closeAll it closes conn and returns an error.
func (s *connSet) add(conn net.Conn) (net.Conn, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.closed {
		_ = closeSocket(conn)
		return nil, net.ErrClosed
	}
	if s.conns == nil {
		s.conns = make(map[*setConn]struct{})
	}
	c := &setConn{Conn: conn, set: s}
	s.conns[c] = struct{}{}
	return c, nil
}

func (s *connSet) isClosed() bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.closed
}

// closeAll closes the listener and the connections, and those that come later.
func (s *connSet) closeAll() {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.closed = true
	if s.listener != nil {
		_ = s.listener.Close()
	}
	for c := range s.conns {
		_ = closeSocket(c.Conn)
	}
}

// closeSocket closes conn without the last message of TLS, for which the close
// could wait.
func closeSocket(conn net.Conn) error {
	if c, ok := conn.(*tls.Conn); ok {
		conn = c.NetConn()
	}
	return conn.Close()
}

type setConn struct {
	net.Conn
	set *connSet
}

func (c *setConn) Close() error {
	c.set.lock.Lock()
	delete(c.set.conns, c)
	c.set.lock.Unlock()
	return c.Conn.Close()
}
