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

	// jobRestartQuiet is the time without a change after which such a round gets longer:
	// twice as long after twice the time, and jobRestartMaxLonger times as long at most.
	// So a change is seen late only when it came late.
	jobRestartQuiet     = time.Minute
	jobRestartMaxLonger = 5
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
	config.HttpClient.Transport = newRefusedTransport(transport, cmp.Or(c.refusedPause, time.Second), func() {
		c.Ui.Warn(fmt.Sprintf(
			"    %s: The agent refuses more connections or requests of this client (429), trying again",
			formatTime(time.Now()),
		))
	})
	return api.NewClient(config)
}

// refusedTransport repeats a request that the agent refused with 429, which it does before it
// looks at the request. The connections of next are countedConns.
//
// An agent answers only 10 refused connections a second, for all its clients. It closes the others
// without an answer, and a restart in place cannot be repeated then. So the requests that are
// repeated and all restarts in place take turns, and the time between two turns grows while the
// agent refuses them.
type refusedTransport struct {
	next http.RoundTripper

	pause      time.Duration // before the request is repeated, when the agent does not say
	patience   time.Duration // how long a refused request is repeated while the agent takes no other
	total      time.Duration // the same from its first refusal, whatever the agent takes
	unanswered time.Duration // the same while the agent has not answered 429 to any request

	notify func()        // tells the user, once a minute
	turns  chan struct{} // held by the request that has the next turn

	lock     sync.Mutex
	limited  bool // the agent has answered 429
	notified time.Time
	lastTurn time.Time
	gap      time.Duration // between two turns
	refused  bool          // since the last turn
	taken    time.Time     // when the agent last answered a request that it did not refuse
	sent     map[*sentRequest]struct{}
}

func newRefusedTransport(next http.RoundTripper, pause time.Duration, notify func()) *refusedTransport {
	return &refusedTransport{
		next:       next,
		pause:      pause,
		patience:   5 * time.Minute,
		total:      30 * time.Minute,
		unanswered: 30 * time.Second,
		notify:     notify,
		turns:      make(chan struct{}, 1),
		gap:        pause / 50,
		sent:       map[*sentRequest]struct{}{},
	}
}

func (t *refusedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	inPlace := strings.HasSuffix(req.URL.Path, "/restart")
	if inPlace {
		if err := t.turn(req.Context()); err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
	}
	start, firstRefusal := time.Now(), time.Time{}
	for {
		sent, asked := &sentRequest{}, time.Now()
		resp, err := t.next.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(),
			&httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { t.gotConn(sent, info) }})))
		if sent.connected() {
			// It may have waited for one that another request of the command had
			start = start.Add(sent.at.Sub(asked))
		}
		pause := t.pause + rand.N(t.pause)
		limited := err == nil && resp.StatusCode == http.StatusTooManyRequests
		switch {
		case limited:
			if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
				pause = max(pause, min(time.Duration(seconds)*time.Second, time.Minute))
			}
		case err != nil && sent.connected() && (!inPlace || sent.nothing()):
			// An agent with many refused connections closes them without an answer,
			// and an answer that comes before the request is an error here too. The
			// agent could also have had the request: that is no harm, except for a
			// restart in place, which would be done twice.
		default:
			t.answered(sent, err == nil)
			return resp, err
		}
		if firstRefusal.IsZero() {
			firstRefusal = time.Now()
		}
		// A query that waits is nearly always taken, so that alone would have no end
		left := min(t.refuse(sent, limited, start), t.total-time.Since(firstRefusal))
		if pause > left || req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
			return resp, err
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}

		if err := sleep(req.Context(), pause); err != nil {
			return nil, err
		}
		if err := t.turn(req.Context()); err != nil {
			return nil, err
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

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// turn waits until it is the turn of a request. The time between two turns is short at first. It
// doubles after a turn that was followed by a refusal, and is halved after one that was not.
func (t *refusedTransport) turn(ctx context.Context) error {
	select {
	case t.turns <- struct{}{}:
		defer func() { <-t.turns }()
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		t.lock.Lock()
		wait := time.Until(t.lastTurn.Add(t.gap))
		if wait <= 0 {
			if !t.refused {
				t.gap = max(t.gap/2, t.pause/50)
			}
			t.refused, t.lastTurn = false, time.Now()
			t.lock.Unlock()
			return nil
		}
		t.lock.Unlock()
		if err := sleep(ctx, wait); err != nil {
			return err
		}
	}
}

func (t *refusedTransport) gotConn(sent *sentRequest, info httptrace.GotConnInfo) {
	t.lock.Lock()
	defer t.lock.Unlock()
	sent.gotConn(info)
	t.sent[sent] = struct{}{}
}

// answered is for a request that is not repeated.
func (t *refusedTransport) answered(sent *sentRequest, taken bool) {
	t.lock.Lock()
	defer t.lock.Unlock()
	delete(t.sent, sent)
	if taken {
		t.taken = time.Now()
	}
}

// refuse is for a request that was refused, with 429 (limited) or without an answer. It returns
// how much longer the request may be repeated. This time runs from the start, and again whenever
// the agent has taken a request of the command. One that was not refused for a while is taken.
func (t *refusedTransport) refuse(sent *sentRequest, limited bool, start time.Time) time.Duration {
	t.lock.Lock()
	defer t.lock.Unlock()
	delete(t.sent, sent)
	if !t.refused {
		t.refused, t.gap = true, min(max(2*t.gap, t.pause/5), 2*t.pause)
	}
	if limited {
		t.limited = true
		if t.notified.IsZero() || time.Since(t.notified) >= time.Minute {
			t.notified = time.Now()
			t.notify()
		}
	}

	for other := range t.sent {
		if time.Since(other.at) > 2*t.pause {
			t.taken = time.Now()
		}
	}
	if t.taken.After(start) {
		start = t.taken
	}
	if t.limited {
		return t.patience - time.Since(start)
	}
	return t.unanswered - time.Since(start)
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
	at     time.Time // when it got its connection
	conn   *countedConn
	before int64 // written before the request
}

func (s *sentRequest) gotConn(info httptrace.GotConnInfo) {
	conn := info.Conn
	if tlsConn, ok := conn.(*tls.Conn); ok {
		conn = tlsConn.NetConn()
	}
	s.at = time.Now()
	if s.conn, _ = conn.(*countedConn); s.conn != nil {
		s.before = s.conn.written.Load()
	}
}

func (s *sentRequest) connected() bool { return !s.at.IsZero() }

// nothing returns whether surely nothing of the request was sent. It is never sure with TLS,
// where the end of the connection is written too.
func (s *sentRequest) nothing() bool {
	return s.conn != nil && s.conn.written.Load() == s.before
}

// allocWaits lets a few requests at a time wait for changes of allocations. The zero value is
// for one allocation.
type allocWaits struct {
	slots   chan struct{}
	wait    time.Duration
	changed *atomic.Int64 // when one of the allocations last changed
}

// newAllocWaits returns the waits for so many requests that want to wait at the same time.
func newAllocWaits(requests int) allocWaits {
	w := allocWaits{slots: make(chan struct{}, jobRestartWaits), changed: new(atomic.Int64)}
	w.changed.Store(time.Now().UnixNano())
	if requests > jobRestartWaits {
		w.wait = max(jobRestartRound*jobRestartWaits/time.Duration(requests), jobRestartMinWaitTime)
	}
	return w
}

// waitTime returns how long the next request waits.
func (w allocWaits) waitTime() time.Duration {
	if w.wait == 0 {
		return jobRestartWaitTime
	}
	quiet := time.Since(time.Unix(0, w.changed.Load()))
	longer := min(max(int(quiet/jobRestartQuiet), 1), jobRestartMaxLonger)
	return time.Duration(longer) * w.wait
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
	q := &api.QueryOptions{WaitIndex: index, WaitTime: w.waitTime()}
	alloc, qm, err := client.Allocations().Info(allocID, q.WithContext(ctx))
	if err == nil && qm.LastIndex > index && w.changed != nil {
		w.changed.Store(time.Now().UnixNano())
	}
	return alloc, qm, err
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
