// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"cmp"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
)

// An agent limits the connections of a client address (http_max_conns_per_client, 100 by
// default), and other programs of the address count too. So a restart has few connections,
// however many allocations are in a batch.
const (
	// jobRestartMaxConns is the most connections of a restart with -reschedule.
	jobRestartMaxConns = 16

	// jobRestartMaxConnsInPlace is the same for a restart in place, where a request
	// lasts until the tasks are restarted.
	jobRestartMaxConnsInPlace = 50

	// jobRestartWaits is how many requests wait at the same time for a change of an
	// allocation. The other connections are left for what is done at once.
	jobRestartWaits = 8

	// jobRestartWaitTime is how long such a request waits when each allocation has one.
	// It is short, because a server does not see that a client gave up a request that
	// waits, and its connection counts until then.
	jobRestartWaitTime = 30 * time.Second

	// jobRestartRound is the time in which each allocation of a larger batch gets its
	// turn, and jobRestartMinWaitTime the shortest wait, which makes the round longer.
	jobRestartRound       = 2 * time.Second
	jobRestartMinWaitTime = 100 * time.Millisecond
)

// newClient returns a client with few connections, which repeats a request that the agent
// refused because of its limits.
func (c *JobRestartCommand) newClient() (*api.Client, error) {
	config := c.clientConfig()
	if err := configureUnixSocket(config); err != nil {
		return nil, err
	}
	if config.HttpClient == nil {
		config.HttpClient = defaultHttpClient()
		if err := api.ConfigureTLS(config.HttpClient, config.TLSConfig); err != nil {
			return nil, err
		}
	}
	transport, ok := config.HttpClient.Transport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("unexpected HTTP transport: %T", config.HttpClient.Transport)
	}
	conns := jobRestartMaxConnsInPlace
	if c.reschedule {
		conns = jobRestartMaxConns
	}
	// One that is closed can still count at the agent, so all of them are kept
	transport.DisableKeepAlives, transport.ForceAttemptHTTP2 = false, false
	transport.MaxConnsPerHost, transport.MaxIdleConnsPerHost = conns, conns
	dial := transport.DialContext
	if dial == nil {
		dial = new(net.Dialer).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &countedConn{Conn: conn}, nil
	}
	config.HttpClient.Transport = &refusedTransport{
		next:       transport,
		pause:      cmp.Or(c.refusedPause, time.Second),
		patience:   5 * time.Minute,
		unanswered: 10 * time.Second,
		notify: func() {
			c.Ui.Warn(fmt.Sprintf(
				"    %s: The agent refuses more connections or requests of this client (429), trying again",
				formatTime(time.Now()),
			))
		},
	}
	return api.NewClient(config)
}

// refusedTransport repeats a request that the agent refused with 429, which it does before it
// looks at the request. The connections of next are countedConns.
type refusedTransport struct {
	next http.RoundTripper

	pause      time.Duration // before the request is repeated, when the agent does not say
	patience   time.Duration // how long a refused request is repeated
	unanswered time.Duration // the same while there was no answer at all

	notify   func() // tells the user, once a minute
	lock     sync.Mutex
	notified time.Time
}

func (t *refusedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start, patience := time.Now(), t.unanswered
	for {
		var sent sentRequest
		resp, err := t.next.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(),
			&httptrace.ClientTrace{GotConn: sent.gotConn})))
		pause := t.pause + rand.N(t.pause)
		switch {
		case err == nil && resp.StatusCode == http.StatusTooManyRequests:
			patience = t.patience
			if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
				pause = max(pause, min(time.Duration(seconds)*time.Second, time.Minute))
			}
		case err != nil && sent.connected && (!strings.HasSuffix(req.URL.Path, "/restart") || sent.nothing()):
			// An agent with many refused connections closes them without an answer,
			// and an answer that comes before the request is an error here too. The
			// agent could also have had the request: that is no harm, except for a
			// restart in place, which would be done twice.
		default:
			return resp, err
		}
		if time.Since(start)+pause > patience || req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
			return resp, err
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			t.tell()
		}

		timer := time.NewTimer(pause)
		select {
		case <-req.Context().Done():
			timer.Stop()
			return nil, req.Context().Err()
		case <-timer.C:
		}
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.Body = body
		}
	}
}

func (t *refusedTransport) tell() {
	t.lock.Lock()
	defer t.lock.Unlock()
	if t.notified.IsZero() || time.Since(t.notified) >= time.Minute {
		t.notified = time.Now()
		t.notify()
	}
}

// countedConn is a connection that knows how much was written to it.
type countedConn struct {
	net.Conn
	written atomic.Int64
}

func (c *countedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.written.Add(int64(n))
	return n, err
}

// sentRequest tells how far a request has come that ended with an error.
type sentRequest struct {
	connected bool
	conn      *countedConn
	before    int64 // written before the request
}

func (s *sentRequest) gotConn(info httptrace.GotConnInfo) {
	conn := info.Conn
	if tlsConn, ok := conn.(*tls.Conn); ok {
		conn = tlsConn.NetConn()
	}
	s.connected = true
	if s.conn, _ = conn.(*countedConn); s.conn != nil {
		s.before = s.conn.written.Load()
	}
}

// nothing returns whether surely nothing of the request was sent. It is never sure with TLS,
// where the end of the connection is written too.
func (s *sentRequest) nothing() bool {
	return s.conn != nil && s.conn.written.Load() == s.before
}

// allocWaits lets a few requests at a time wait for changes of allocations. The zero value is
// for one allocation.
type allocWaits struct {
	slots chan struct{}
	wait  time.Duration
}

// newAllocWaits returns the waits for so many requests that want to wait at the same time.
func newAllocWaits(requests int) allocWaits {
	w := allocWaits{slots: make(chan struct{}, jobRestartWaits)}
	if requests > jobRestartWaits {
		w.wait = max(jobRestartRound*jobRestartWaits/time.Duration(requests), jobRestartMinWaitTime)
	}
	return w
}

// info returns the allocation when it has changed after the index, or as it is after a while.
func (w allocWaits) info(ctx context.Context, client *api.Client, allocID string, index uint64) (*api.Allocation, *api.QueryMeta, error) {
	if w.slots != nil {
		select {
		case w.slots <- struct{}{}:
			defer func() { <-w.slots }()
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	q := &api.QueryOptions{WaitIndex: index, WaitTime: jobRestartWaitTime}
	if w.wait > 0 {
		q.WaitTime = w.wait
	}
	return client.Allocations().Info(allocID, q.WithContext(ctx))
}

// evaluationWatch has one request that waits for the evaluations of the job, for all that need
// them. The evaluations are not to be changed.
type evaluationWatch struct {
	lock    sync.Mutex
	last    *evaluationQuery // the newest one with an answer
	running *evaluationQuery
}

type evaluationQuery struct {
	index uint64
	done  chan struct{} // closed when the rest is there
	evals []*api.Evaluation
	qm    *api.QueryMeta
	err   error
}

// after returns the evaluations when they have changed after the index, as a blocking query
// does. get makes such a query.
func (w *evaluationWatch) after(ctx context.Context, index uint64,
	get func(index uint64) ([]*api.Evaluation, *api.QueryMeta, error)) ([]*api.Evaluation, *api.QueryMeta, error) {
	for {
		w.lock.Lock()
		if last := w.last; last != nil && last.qm.LastIndex > index {
			w.lock.Unlock()
			return last.evals, last.qm, nil
		}
		query := w.running
		if query == nil {
			// Not from the index of the caller: another one may join that does not
			// know what came before it
			query = &evaluationQuery{index: 1, done: make(chan struct{})}
			if w.last != nil {
				query.index = max(1, w.last.qm.LastIndex)
			}
			w.running = query
			go func() {
				query.evals, query.qm, query.err = get(query.index)
				w.lock.Lock()
				w.running = nil
				if query.err == nil {
					w.last = query
				}
				w.lock.Unlock()
				close(query.done)
			}()
		}
		w.lock.Unlock()

		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-query.done:
		}
		// An index that is not higher is that of a wait that is over, or of a server
		// whose state was restored
		if query.err != nil || query.qm.LastIndex <= query.index {
			return query.evals, query.qm, query.err
		}
	}
}
