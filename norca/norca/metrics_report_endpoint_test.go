// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	metrics "github.com/hashicorp/go-metrics"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/nats-io/nats.go"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// refusalSink records the labeled counters of the global metrics sink, as
// "<name>|<label>=<value>".
type refusalSink struct {
	metrics.BlackholeSink

	l      sync.Mutex
	counts map[string]float32
}

func (c *refusalSink) IncrCounterWithLabels(key []string, val float32, labels []metrics.Label) {
	c.l.Lock()
	defer c.l.Unlock()
	if c.counts == nil {
		c.counts = map[string]float32{}
	}
	for _, l := range labels {
		c.counts[strings.Join(key, ".")+"|"+l.Name+"="+l.Value] += val
	}
}

func (c *refusalSink) refused(reason string) float32 {
	c.l.Lock()
	defer c.l.Unlock()
	return c.counts["server.metrics.report.refused|reason="+reason]
}

// installRefusalSink replaces the global metrics sink; a test that calls it
// must not run in parallel.
func installRefusalSink(t *testing.T) *refusalSink {
	t.Helper()
	sink := &refusalSink{}
	conf := metrics.DefaultConfig("")
	conf.EnableHostname = false
	conf.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(conf, sink)
	must.NoError(t, err)
	t.Cleanup(metrics.Shutdown)
	return sink
}

func reportRequest(job *structs.Job, token string) *structs.MetricsReportRequest {
	return &structs.MetricsReportRequest{
		Target: structs.MetricsTarget{Job: job.ID, Group: job.TaskGroups[0].Name},
		Values: map[string]float64{"queue_depth": 1},
		WriteRequest: structs.WriteRequest{
			Region: "global", Namespace: job.Namespace, AuthToken: token,
		},
	}
}

// reportCode returns the code of a coded error.
func reportCode(t *testing.T, err error) int {
	t.Helper()
	code, _, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprintf("not a coded error: %v", err))
	return code
}

// upsertReportJobs stores n jobs, from the state index first.
func upsertReportJobs(t *testing.T, s *Server, n int, first uint64) []*structs.Job {
	t.Helper()
	jobs := make([]*structs.Job, n)
	for i := range jobs {
		jobs[i] = mock.Job()
		must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, first+uint64(i), nil, jobs[i]))
	}
	return jobs
}

func submitMetricsPolicy(namespace string) string {
	return mock.NamespacePolicy(namespace, "", []string{acl.NamespaceCapabilitySubmitMetrics})
}

func TestMetricsReport_ACL(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := installRefusalSink(t)
	s, root, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	st := s.fsm.State()

	cases := []struct {
		name    string
		token   string
		allowed bool
	}{
		{"no token", "", false},
		{"scale-job only", mock.CreatePolicyAndToken(t, st, 10, "scale-only",
			mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityScaleJob})).SecretID, false},
		{"read", mock.CreatePolicyAndToken(t, st, 12, "read-only",
			mock.NamespacePolicy(structs.DefaultNamespace, "read", nil)).SecretID, false},
		{"submit-metrics", mock.CreatePolicyAndToken(t, st, 14, "submit-metrics",
			submitMetricsPolicy(structs.DefaultNamespace)).SecretID, true},
		{"write", mock.CreatePolicyAndToken(t, st, 16, "write-all",
			mock.NamespacePolicy(structs.DefaultNamespace, "write", nil)).SecretID, true},
		{"management", root.SecretID, true},
	}
	jobs := upsertReportJobs(t, s, len(cases), 100)

	denied := 0
	for i, tc := range cases {
		var resp structs.MetricsReportResponse
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, reportRequest(jobs[i], tc.token), &resp)
		if tc.allowed {
			must.NoError(t, err, must.Sprint(tc.name))
			continue
		}
		denied++
		must.ErrorContains(t, err, "Permission denied", must.Sprint(tc.name))
	}
	must.Eq(t, float32(denied), sink.refused("acl"))
}

func TestMetricsReport_UnknownTarget(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	job := upsertReportJobs(t, s, 1, 100)[0]

	missing := reportRequest(job, "")
	missing.Target.Job = "nope"
	var resp structs.MetricsReportResponse
	err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, missing, &resp)
	must.Error(t, err)
	must.Eq(t, 404, reportCode(t, err))

	// ACLs are off: the budget is kept under the address of the connection.
	s.reportLimits.identities.l.Lock()
	_, kept := s.reportLimits.identities.byKey["ip:127.0.0.1"]
	s.reportLimits.identities.l.Unlock()
	must.True(t, kept, must.Sprint("no bucket for ip:127.0.0.1"))

	noGroup := reportRequest(job, "")
	noGroup.Target.Group = "nope"
	err = msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, noGroup, &resp)
	must.Error(t, err)
	must.Eq(t, 404, reportCode(t, err))

	// The namespace is part of the target.
	other := reportRequest(job, "")
	other.Namespace = "elsewhere"
	err = msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, other, &resp)
	must.Error(t, err)
	must.Eq(t, 404, reportCode(t, err))

	// An empty namespace is the default namespace.
	fallback := reportRequest(job, "")
	fallback.Namespace = ""
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, fallback, &resp))
}

func TestMetricsReport_RateLimit(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	jobs := upsertReportJobs(t, s, 2, 100)
	ep := NewMetricsEndpoint(s, nil)
	now := time.Now()

	var resp structs.MetricsReportResponse
	must.NoError(t, ep.report(reportRequest(jobs[0], ""), &resp, now))
	err := ep.report(reportRequest(jobs[0], ""), &resp, now.Add(900*time.Millisecond))
	must.Error(t, err)
	must.Eq(t, 429, reportCode(t, err))

	// Another target is not limited; the first one is again after a second.
	must.NoError(t, ep.report(reportRequest(jobs[1], ""), &resp, now.Add(900*time.Millisecond)))
	must.NoError(t, ep.report(reportRequest(jobs[0], ""), &resp, now.Add(time.Second)))
}

func TestMetricsReport_IdentityRateLimit(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	st := s.fsm.State()
	first := mock.CreatePolicyAndToken(t, st, 10, "first", submitMetricsPolicy(structs.DefaultNamespace))
	second := mock.CreatePolicyAndToken(t, st, 12, "second", submitMetricsPolicy(structs.DefaultNamespace))
	jobs := upsertReportJobs(t, s, reportIdentityBurst+1, 100)
	ep := NewMetricsEndpoint(s, nil)
	now := time.Now()

	var resp structs.MetricsReportResponse
	for i := 0; i < reportIdentityBurst; i++ {
		must.NoError(t, ep.report(reportRequest(jobs[i], first.SecretID), &resp, now), must.Sprintf("report %d", i))
	}
	err := ep.report(reportRequest(jobs[reportIdentityBurst], first.SecretID), &resp, now)
	must.Error(t, err)
	must.Eq(t, 429, reportCode(t, err))

	// A second token has a budget of its own.
	must.NoError(t, ep.report(reportRequest(jobs[reportIdentityBurst], second.SecretID), &resp, now))

	// A second later the budget has grown by the rate.
	later := now.Add(time.Second)
	for i := 0; i < reportIdentityRate; i++ {
		must.NoError(t, ep.report(reportRequest(jobs[i], first.SecretID), &resp, later), must.Sprintf("later report %d", i))
	}
	err = ep.report(reportRequest(jobs[reportIdentityRate], first.SecretID), &resp, later)
	must.Error(t, err)
	must.Eq(t, 429, reportCode(t, err))
}

func TestMetricsReport_SourceAddrKeysBudget(t *testing.T) {
	ci.Parallel(t)

	// ACLs off: the callers of an in-process request are told apart by the
	// address the HTTP layer passed.
	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	jobs := upsertReportJobs(t, s, reportIdentityBurst+1, 100)
	ep := NewMetricsEndpoint(s, nil)
	now := time.Now()

	from := func(job *structs.Job, addr string) *structs.MetricsReportRequest {
		req := reportRequest(job, "")
		req.SourceAddr = addr
		return req
	}

	var resp structs.MetricsReportResponse
	for i := 0; i < reportIdentityBurst; i++ {
		must.NoError(t, ep.report(from(jobs[i], "192.0.2.1"), &resp, now), must.Sprintf("report %d", i))
	}
	err := ep.report(from(jobs[reportIdentityBurst], "192.0.2.1"), &resp, now)
	must.Error(t, err)
	must.Eq(t, 429, reportCode(t, err))

	// Another caller has a budget of its own.
	must.NoError(t, ep.report(from(jobs[reportIdentityBurst], "192.0.2.2"), &resp, now))

	// An address that is not an IP is no key: it shares the budget of the
	// callers without an address.
	must.NoError(t, ep.report(from(jobs[0], "not an address"), &resp, now.Add(time.Minute)))
	must.MapContainsKey(t, s.reportLimits.identities.byKey, "ip:unknown")
	must.MapContainsKey(t, s.reportLimits.identities.byKey, "ip:192.0.2.2")
}

// addrConn is a connection that reports a given remote address.
type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }

func TestMetricsReport_ConnectionIgnoresSourceAddr(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	jobs := upsertReportJobs(t, s, 2, 100)
	now := time.Now()

	// A caller on a connection cannot pick its key with SourceAddr: a
	// connection whose address is not TCP is keyed unknown, one with a TCP
	// address by that address.
	tests := []struct {
		name    string
		remote  net.Addr
		wantKey string
		job     *structs.Job
	}{
		{"not a TCP address", &net.UnixAddr{Name: "/run/norca.sock", Net: "unix"}, "ip:unknown", jobs[0]},
		{"TCP address", &net.TCPAddr{IP: net.ParseIP("198.51.100.4"), Port: 4647}, "ip:198.51.100.4", jobs[1]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ep := NewMetricsEndpoint(s, &RPCContext{Conn: addrConn{remote: tt.remote}})
			req := reportRequest(tt.job, "")
			req.SourceAddr = "192.0.2.99"
			var resp structs.MetricsReportResponse
			must.NoError(t, ep.report(req, &resp, now))
			must.MapContainsKey(t, s.reportLimits.identities.byKey, tt.wantKey)
		})
	}
	must.MapNotContainsKey(t, s.reportLimits.identities.byKey, "ip:192.0.2.99")
}

func TestMetricsReport_WorkloadIdentitySharesJobBudget(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	waitForActiveRootKey(t, s)
	st := s.fsm.State()

	// Two running allocations of one job, and a policy bound to the job.
	owner := mock.Job()
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 100, nil, owner))
	var identities []string
	var allocs []*structs.Allocation
	for i := 0; i < 2; i++ {
		alloc := mock.Alloc()
		alloc.Job, alloc.JobID, alloc.Namespace = owner, owner.ID, owner.Namespace
		alloc.TaskGroup = owner.TaskGroups[0].Name
		alloc.ClientStatus = structs.AllocClientStatusRunning
		token, _, err := s.encrypter.SignClaims(alloc.ToTaskIdentityClaims(owner, "web"))
		must.NoError(t, err)
		identities = append(identities, token)
		allocs = append(allocs, alloc)
	}
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 101, allocs))
	policy := mock.ACLPolicy()
	policy.Rules = submitMetricsPolicy(owner.Namespace)
	policy.JobACL = &structs.JobACL{Namespace: owner.Namespace, JobID: owner.ID}
	policy.SetHash()
	must.NoError(t, st.UpsertACLPolicies(structs.MsgTypeTestSetup, 102, []*structs.ACLPolicy{policy}))

	jobs := upsertReportJobs(t, s, reportIdentityBurst+1, 200)
	ep := NewMetricsEndpoint(s, nil)
	now := time.Now()

	var resp structs.MetricsReportResponse
	for i := 0; i < reportIdentityBurst; i++ {
		token := identities[i%2]
		must.NoError(t, ep.report(reportRequest(jobs[i], token), &resp, now), must.Sprintf("report %d", i))
	}
	err := ep.report(reportRequest(jobs[reportIdentityBurst], identities[0]), &resp, now)
	must.Error(t, err)
	must.Eq(t, 429, reportCode(t, err))
	err = ep.report(reportRequest(jobs[reportIdentityBurst], identities[1]), &resp, now)
	must.Error(t, err)
	must.Eq(t, 429, reportCode(t, err))

	// The workload identity of another job has a budget of its own.
	second := mock.Job()
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 103, nil, second))
	alloc := mock.Alloc()
	alloc.Job, alloc.JobID, alloc.Namespace = second, second.ID, second.Namespace
	alloc.TaskGroup = second.TaskGroups[0].Name
	alloc.ClientStatus = structs.AllocClientStatusRunning
	secondToken, _, err := s.encrypter.SignClaims(alloc.ToTaskIdentityClaims(second, "web"))
	must.NoError(t, err)
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 104, []*structs.Allocation{alloc}))
	secondPolicy := mock.ACLPolicy()
	secondPolicy.Rules = submitMetricsPolicy(second.Namespace)
	secondPolicy.JobACL = &structs.JobACL{Namespace: second.Namespace, JobID: second.ID}
	secondPolicy.SetHash()
	must.NoError(t, st.UpsertACLPolicies(structs.MsgTypeTestSetup, 105, []*structs.ACLPolicy{secondPolicy}))
	must.NoError(t, ep.report(reportRequest(jobs[reportIdentityBurst], secondToken), &resp, now))
}

// With busy buckets up to the bound, a new token or job key still gets one
// (the sweep of idle ones runs at most once per interval); a new address
// does not.
func TestReportLimiters_FullMap(t *testing.T) {
	ci.Parallel(t)

	var l reportLimiters
	now := time.Now()
	for i := 0; i < maxIdentityLimiters; i++ {
		must.Eq(t, identityAllowed, l.allow(fmt.Sprintf("token:busy-%d", i), now))
	}
	must.Eq(t, identityAllowed, l.allow("token:new", now))
	must.Eq(t, identityAllowed, l.allow("job:default/new", now))
	must.Eq(t, identityTableFull, l.allow("ip:10.0.0.1", now))

	// The idle buckets are swept at most once per interval: the sweep of
	// the first refusal found none idle, a later one finds them only after
	// the interval.
	l.l.Lock()
	for _, il := range l.byKey {
		il.lastUsed = now.Add(-time.Hour)
	}
	l.l.Unlock()
	must.Eq(t, identityTableFull, l.allow("ip:10.0.0.2", now.Add(time.Second)))
	must.Eq(t, identityAllowed, l.allow("ip:10.0.0.3", now.Add(reportSweepInterval+time.Second)))
	l.l.Lock()
	must.Less(t, maxIdentityLimiters, len(l.byKey))
	l.l.Unlock()

	// A bucket used up is a refusal of its own.
	for range reportIdentityBurst {
		l.allow("ip:10.0.0.4", now)
	}
	must.Eq(t, identityOverBudget, l.allow("ip:10.0.0.4", now))
}

// A report from an address refused because the server tracks too many
// callers says so, not that the address sent too many reports.
func TestMetricsReport_IdentityTableFull(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	job := upsertReportJobs(t, s, 1, 100)[0]
	ep := NewMetricsEndpoint(s, nil)
	now := time.Now()

	for i := 0; i < maxIdentityLimiters; i++ {
		s.reportLimits.identities.allow(fmt.Sprintf("token:busy-%d", i), now)
	}
	var resp structs.MetricsReportResponse
	err := ep.report(reportRequest(job, ""), &resp, now)
	must.Eq(t, 429, reportCode(t, err))
	must.ErrorContains(t, err, "too many callers")
	must.StrNotContains(t, err.Error(), "too many reports from this identity")
}

// A report refused by the bus takes no slot of its target.
func TestMetricsReport_PublishFailureFreesTargetSlot(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	job := upsertReportJobs(t, s, 1, 100)[0]
	ep := NewMetricsEndpoint(s, nil)
	now := time.Now()

	// The connection of the reports is closed: publishing fails.
	s.reportBus.close()
	var resp structs.MetricsReportResponse
	must.Eq(t, 503, reportCode(t, ep.report(reportRequest(job, ""), &resp, now)))
	// Not 429: the first attempt did not keep the slot.
	must.Eq(t, 503, reportCode(t, ep.report(reportRequest(job, ""), &resp, now)))
}

// waitReportStream waits until the server reads the telemetry stream, a little
// after it has a leader: until then it refuses a report with 503. A server
// without a bus never does.
func waitReportStream(t *testing.T, s *Server) {
	t.Helper()
	if s.bus == nil {
		return
	}
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(s.reportBus.streamRead.Load),
		wait.Timeout(30*time.Second), wait.Gap(20*time.Millisecond),
	), must.Sprint("the server does not read the telemetry stream"))
}

// reportEvery returns a function that reports for the job at a time of its
// own, two seconds after the one before: no attempt meets the limit of the
// target.
func reportEvery(s *Server, job *structs.Job) func() error {
	ep := NewMetricsEndpoint(s, nil)
	now := time.Now()
	return func() error {
		now = now.Add(2 * time.Second)
		var resp structs.MetricsReportResponse
		return ep.report(reportRequest(job, ""), &resp, now)
	}
}

// A report is answered with success only while its server reads the telemetry
// stream. The stream takes a message without an acknowledgement, so a report
// published while there is no stream would be dropped with nobody the wiser:
// it is refused with 503 instead, and its target keeps no slot.
func TestMetricsReport_StreamGone(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := installRefusalSink(t)
	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	job := upsertReportJobs(t, s, 1, 100)[0]
	report := reportEvery(s, job)
	must.NoError(t, report())
	refusedBefore := sink.refused("bus")

	must.NoError(t, busJS(t, s).DeleteStream(t.Context(), bus.TelemetryStreamName(s.Region())))
	var err error
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		err = report()
		return err != nil
	}), wait.Timeout(45*time.Second), wait.Gap(100*time.Millisecond)),
		must.Sprint("a report is still answered with success after the stream is gone"))
	must.Eq(t, 503, reportCode(t, err))
	must.ErrorContains(t, err, "telemetry stream")
	must.Eq(t, refusedBefore+1, sink.refused("bus"))

	// The refused report kept no slot: at the same time it is refused for
	// the stream again, not for the rate of its target.
	ep := NewMetricsEndpoint(s, nil)
	at := time.Now().Add(time.Hour)
	var resp structs.MetricsReportResponse
	must.Eq(t, 503, reportCode(t, ep.report(reportRequest(job, ""), &resp, at)))
	must.Eq(t, 503, reportCode(t, ep.report(reportRequest(job, ""), &resp, at)))
}

// cutBus is the in-process bus behind a switch: cut closes the connections
// made through it and lets none be made until join.
type cutBus struct {
	inner nats.InProcessConnProvider

	l     sync.Mutex
	down  bool
	conns []net.Conn
}

func (b *cutBus) InProcessConn() (net.Conn, error) {
	b.l.Lock()
	defer b.l.Unlock()
	if b.down {
		return nil, errors.New("the bus is cut")
	}
	conn, err := b.inner.InProcessConn()
	if err == nil {
		b.conns = append(b.conns, conn)
	}
	return conn, err
}

func (b *cutBus) cut() {
	b.l.Lock()
	defer b.l.Unlock()
	b.down = true
	for _, conn := range b.conns {
		_ = conn.Close()
	}
	b.conns = nil
}

func (b *cutBus) join() {
	b.l.Lock()
	defer b.l.Unlock()
	b.down = false
}

// A report that is answered with an error is not published later. While the
// connection to the bus is being made again, the client library would keep
// the message and send it after the reconnect: the caller, told 503, reports
// again, and the two would be averaged in one bucket.
func TestMetricsReport_NotPublishedAfterRefusal(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	job := upsertReportJobs(t, s, 1, 100)[0]
	ep := NewMetricsEndpoint(s, nil)
	report := func(value float64, at time.Time) error {
		req := reportRequest(job, "")
		req.Values = map[string]float64{"queue_depth": value}
		var resp structs.MetricsReportResponse
		return ep.report(req, &resp, at)
	}

	// The connection of the reports goes through the switch.
	link := &cutBus{inner: s.bus}
	reportConn, err := s.reportBus.get(func() (*nats.Conn, error) {
		return s.connectReportBus(nats.InProcessServer(link), nats.ReconnectWait(50*time.Millisecond))
	})
	must.NoError(t, err)

	nc, err := s.bus.Connect()
	must.NoError(t, err)
	defer nc.Close()
	msgs := make(chan *nats.Msg, 4)
	sub, err := nc.ChanSubscribe(structs.BusReportedSubject(s.Region(), s.config.NodeID), msgs)
	must.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()
	must.NoError(t, nc.Flush())

	link.cut()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(reportConn.IsReconnecting),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
	now := time.Now()
	started := time.Now()
	must.Eq(t, 503, reportCode(t, report(111, now)))
	must.Less(t, reportFlushTimeout, time.Since(started), must.Sprint("the refusal does not wait for a flush"))
	// The refused report kept no slot of its target.
	must.Eq(t, 503, reportCode(t, report(111, now)))

	link.join()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(reportConn.IsConnected),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
	must.NoError(t, reportConn.FlushTimeout(5*time.Second))
	must.NoError(t, report(222, now.Add(2*time.Second)))

	// Only the report that was answered with success is on the bus.
	select {
	case m := <-msgs:
		var msg structs.ReportedMetrics
		must.NoError(t, json.Unmarshal(m.Data, &msg))
		must.Eq(t, 222.0, msg.Values["queue_depth"], must.Sprint("a report answered with 503 was published after the reconnect"))
	case <-time.After(5 * time.Second):
		t.Fatal("the report was not published")
	}
}

// A report the connection took, whose flush then failed, may be on the bus:
// it is answered with 503 that says so, and its target keeps its slot, so a
// retry within the interval is refused for the rate and not averaged with it.
func TestMetricsReport_FlushFailedKeepsSlot(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	job := upsertReportJobs(t, s, 1, 100)[0]
	ep := NewMetricsEndpoint(s, nil)

	nc, err := s.bus.Connect()
	must.NoError(t, err)
	defer nc.Close()
	msgs := make(chan *nats.Msg, 4)
	sub, err := nc.ChanSubscribe(structs.BusReportedSubject(s.Region(), s.config.NodeID), msgs)
	must.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()
	must.NoError(t, nc.Flush())

	// The bus takes the message and the confirmation does not come.
	s.reportBus.flush = func(*nats.Conn) error { return nats.ErrTimeout }

	now := time.Now()
	var resp structs.MetricsReportResponse
	err = ep.report(reportRequest(job, ""), &resp, now)
	must.Eq(t, 503, reportCode(t, err))
	must.ErrorContains(t, err, "may have been published")
	must.Eq(t, 429, reportCode(t, ep.report(reportRequest(job, ""), &resp, now)),
		must.Sprint("the target of a report that may have been published keeps its slot"))

	select {
	case <-msgs:
	case <-time.After(5 * time.Second):
		t.Fatal("the report was not published")
	}
}

func TestReportIdentityKey(t *testing.T) {
	ci.Parallel(t)

	token := &structs.ACLToken{AccessorID: "acc-1", SecretID: "never in a key"}
	must.Eq(t, "token:acc-1", reportIdentityKey(&structs.AuthenticatedIdentity{ACLToken: token}))

	claims := &structs.IdentityClaims{Namespace: "prod", JobID: "q", AllocationID: "alloc-1"}
	must.Eq(t, "job:prod/q", reportIdentityKey(&structs.AuthenticatedIdentity{Claims: claims}))

	must.Eq(t, "ip:10.0.0.1", reportIdentityKey(&structs.AuthenticatedIdentity{RemoteIP: net.ParseIP("10.0.0.1")}))

	// Without an address all such requests share one budget.
	must.Eq(t, "ip:unknown", reportIdentityKey(&structs.AuthenticatedIdentity{}))
	must.Eq(t, "ip:unknown", reportIdentityKey(nil))
}

func TestMetricsReport_RefusalReasons(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := installRefusalSink(t)
	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	jobs := upsertReportJobs(t, s, 3, 100)
	ep := NewMetricsEndpoint(s, nil)
	now := time.Now()

	var resp structs.MetricsReportResponse
	invalid := reportRequest(jobs[0], "")
	invalid.Values = nil
	must.Eq(t, 400, reportCode(t, ep.report(invalid, &resp, now)))
	must.Eq(t, float32(1), sink.refused("invalid"))

	missing := reportRequest(jobs[0], "")
	missing.Target.Group = "nope"
	must.Eq(t, 404, reportCode(t, ep.report(missing, &resp, now)))
	must.Eq(t, float32(1), sink.refused("target"))

	// The limit of a target.
	must.NoError(t, ep.report(reportRequest(jobs[0], ""), &resp, now))
	must.Eq(t, 429, reportCode(t, ep.report(reportRequest(jobs[0], ""), &resp, now)))
	must.Eq(t, float32(1), sink.refused("rate"))

	// The limit of an identity: its budget is used up.
	key := reportIdentityKey(&structs.AuthenticatedIdentity{})
	for i := 0; i < reportIdentityBurst; i++ {
		s.reportLimits.identities.allow(key, now)
	}
	must.Eq(t, 429, reportCode(t, ep.report(reportRequest(jobs[1], ""), &resp, now)))
	must.Eq(t, float32(2), sink.refused("rate"))
}

func TestMetricsReport_TTLAboveMax(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.Autoscaler.ReportedTTLMax = 5 * time.Minute
	})
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	jobs := upsertReportJobs(t, s, 2, 100)

	over := reportRequest(jobs[0], "")
	over.TTL = 10 * time.Minute
	var resp structs.MetricsReportResponse
	err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, over, &resp)
	must.Error(t, err)
	must.Eq(t, 400, reportCode(t, err))

	atMax := reportRequest(jobs[1], "")
	atMax.TTL = 5 * time.Minute
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, atMax, &resp))
}

// A reload of reported_ttl_max changes what the server takes: a ttl above the
// old maximum is accepted once the maximum is raised, and refused again when
// it is lowered.
func TestMetricsReport_TTLMaxReload(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.Autoscaler.ReportedTTLMax = 5 * time.Minute
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	jobs := upsertReportJobs(t, s, 3, 100)
	ep := NewMetricsEndpoint(s, nil)
	report := func(job *structs.Job) error {
		req := reportRequest(job, "")
		req.TTL = 10 * time.Minute
		var resp structs.MetricsReportResponse
		return ep.Report(req, &resp)
	}
	reload := func(ttlMax time.Duration) {
		cfg := s.GetConfig().Copy()
		cfg.Autoscaler = cfg.Autoscaler.Copy()
		cfg.Autoscaler.ReportedTTLMax = ttlMax
		must.NoError(t, s.Reload(cfg))
	}

	must.Eq(t, 400, reportCode(t, report(jobs[0])))

	reload(15 * time.Minute)
	must.NoError(t, report(jobs[1]))

	reload(time.Minute)
	err := report(jobs[2])
	must.Eq(t, 400, reportCode(t, err))
	must.ErrorContains(t, err, "longer than the 1m0s")
}

func TestMetricsReport_PublishesOnBus(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)

	job := mock.Job()
	job.ID, job.Namespace = "orders", "prod"
	job.TaskGroups[0].Name = "worker"
	must.NoError(t, s.fsm.State().UpsertNamespaces(90, []*structs.Namespace{{Name: "prod"}}))
	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 100, nil, job))

	nc, err := s.bus.Connect()
	must.NoError(t, err)
	defer nc.Close()
	msgs := make(chan *nats.Msg, 4)
	sub, err := nc.ChanSubscribe(bus.TelemetrySubjects("global")[1], msgs)
	must.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()
	must.NoError(t, nc.Flush())

	req := reportRequest(job, "")
	req.Values = map[string]float64{"queue_depth": 1240}
	req.TTL = time.Minute
	var resp structs.MetricsReportResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp))

	select {
	case m := <-msgs:
		must.Eq(t, structs.BusReportedSubject("global", s.config.NodeID), m.Subject)
		var msg structs.ReportedMetrics
		must.NoError(t, json.Unmarshal(m.Data, &msg))
		must.Eq(t, 1240.0, msg.Values["queue_depth"])
		must.Eq(t, structs.MetricsTarget{Job: "orders", Group: "worker"}, msg.Target)
		must.Eq(t, "prod", msg.Namespace)
		must.Eq(t, time.Minute, msg.TTL)
		must.Eq(t, s.config.NodeID, msg.Server)
		must.False(t, msg.At.IsZero())
	case <-time.After(5 * time.Second):
		t.Fatal("the reported values were not published")
	}
}

func TestMetricsReport_NoBus(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := installRefusalSink(t)
	s, cleanup := TestServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	must.Nil(t, s.bus)
	job := upsertReportJobs(t, s, 1, 100)[0]

	var resp structs.MetricsReportResponse
	err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, reportRequest(job, ""), &resp)
	must.Error(t, err)
	must.Eq(t, 503, reportCode(t, err))
	must.ErrorContains(t, err, "reported metrics need the system bus")
	must.Eq(t, float32(1), sink.refused("bus"))
}

func TestMetricsReport_OtherRegionRefused(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	job := upsertReportJobs(t, s, 1, 100)[0]

	// A report for another region is refused, not answered here.
	req := reportRequest(job, "")
	req.Region = "nowhere"
	var resp structs.MetricsReportResponse
	err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
	must.ErrorContains(t, err, structs.RegionNotServedMsg("nowhere"))
	must.Eq(t, 400, reportCode(t, err))
}

const reportedObjectKind = "db.example.com/PostgresCluster"

// upsertReportObject stores the kind db.example.com/PostgresCluster and the
// objects billing and orders of it in the default namespace (the kind has no namespace
// when namespaced is false).
func upsertReportObject(t *testing.T, s *Server, namespaced bool) {
	t.Helper()
	st := s.fsm.State()
	must.NoError(t, st.UpsertObjectKind(structs.MsgTypeTestSetup, 50, &structs.ObjectKind{
		Group: "db.example.com", Kind: "PostgresCluster", Namespaced: namespaced, Schema: `{"type":"object"}`,
	}))
	namespace := structs.DefaultNamespace
	if !namespaced {
		namespace = ""
	}
	for i, name := range []string{"billing", "orders"} {
		must.NoError(t, st.UpsertCustomObject(structs.MsgTypeTestSetup, uint64(51+i), &structs.CustomObject{
			ID: name, Group: "db.example.com", Kind: "PostgresCluster", Namespace: namespace, Name: name,
		}, 0))
	}
}

func reportObjectRequest(token string) *structs.MetricsReportRequest {
	return &structs.MetricsReportRequest{
		Target: structs.MetricsTarget{Object: reportedObjectKind + "/billing"},
		Values: map[string]float64{"replication_lag_seconds": 15},
		WriteRequest: structs.WriteRequest{
			Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token,
		},
	}
}

// A report for an object needs the capability submit-metrics and read on the
// kind of the object; the object must exist, and what is not an object is
// refused.
func TestMetricsReport_ObjectACL(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := installRefusalSink(t)
	s, root, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	st := s.fsm.State()
	upsertReportObject(t, s, true)

	const readKind = `object "` + reportedObjectKind + `" { capabilities = ["read"] }`
	tokens := map[string]string{
		"submit-metrics only": mock.CreatePolicyAndToken(t, st, 10, "submit-only",
			submitMetricsPolicy(structs.DefaultNamespace)).SecretID,
		"object read only": mock.CreatePolicyAndToken(t, st, 12, "read-kind",
			`namespace "default" { `+readKind+` }`).SecretID,
		"both": mock.CreatePolicyAndToken(t, st, 14, "both",
			`namespace "default" { capabilities = ["submit-metrics"]
`+readKind+` }`).SecretID,
		"read of another kind": mock.CreatePolicyAndToken(t, st, 16, "other-kind",
			`namespace "default" { capabilities = ["submit-metrics"]
object "db.example.com/Other" { capabilities = ["read"] } }`).SecretID,
	}

	report := func(token string) error {
		var resp structs.MetricsReportResponse
		return msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, reportObjectRequest(token), &resp)
	}
	must.ErrorContains(t, report(tokens["submit-metrics only"]), "Permission denied")
	must.ErrorContains(t, report(tokens["object read only"]), "Permission denied")
	must.ErrorContains(t, report(tokens["read of another kind"]), "Permission denied")
	must.ErrorContains(t, report(""), "Permission denied")
	must.Eq(t, float32(4), sink.refused("acl"))
	must.NoError(t, report(tokens["both"]))
	// Another object: a target is reported once per second.
	req := reportObjectRequest(root.SecretID)
	req.Target.Object = reportedObjectKind + "/orders"
	var resp structs.MetricsReportResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp))

	// A missing object is a 404, for a token that may read the kind.
	req = reportObjectRequest(tokens["both"])
	req.Target.Object = reportedObjectKind + "/missing"
	err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
	must.Eq(t, 404, reportCode(t, err))
	// An object of another namespace, which the token may not read, is refused:
	// it learns nothing about it.
	req = reportObjectRequest(tokens["both"])
	req.Namespace = "elsewhere"
	err = msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
	must.ErrorContains(t, err, "Permission denied")

	// A kind that does not exist is a 404, too, for a token that reads it.
	req = reportObjectRequest(tokens["both"])
	req.Target.Object = "db.example.com/Missing/billing"
	err = msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
	must.ErrorContains(t, err, "Permission denied")
	req = reportObjectRequest(root.SecretID)
	req.Target.Object = "db.example.com/Missing/billing"
	err = msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
	must.Eq(t, 404, reportCode(t, err))

	// A target that is not an object, or is too long, is a 400.
	for _, object := range []string{"PostgresCluster/billing", reportedObjectKind + "/" + strings.Repeat("a", 300)} {
		req = reportObjectRequest(root.SecretID)
		req.Target.Object = object
		err = msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
		must.Eq(t, 400, reportCode(t, err), must.Sprint(object))
	}
}

func TestReportTargetKey(t *testing.T) {
	ci.Parallel(t)

	group := reportTargetKey("default", structs.MetricsTarget{Job: "db.example.com", Group: "PostgresCluster/billing"})
	object := reportTargetKey("default", structs.MetricsTarget{Object: "db.example.com/PostgresCluster/billing"})
	must.NotEq(t, group, object)
	must.NotEq(t, object, reportTargetKey("prod", structs.MetricsTarget{Object: "db.example.com/PostgresCluster/billing"}))
}

// The objects of a cluster-scoped kind are authorized in the namespace "*",
// both the read of the kind and submit-metrics, and a report of one is
// published without a namespace. A write grant on the caller's own namespace
// with a read grant on the kind in "*" does not steer a cluster-scoped object.
func TestMetricsReport_ClusterScopedObjectACL(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	st := s.fsm.State()
	upsertReportObject(t, s, false)

	inDefault := mock.CreatePolicyAndToken(t, st, 10, "in-default",
		`namespace "default" { capabilities = ["submit-metrics"]
object "`+reportedObjectKind+`" { capabilities = ["read"] } }`).SecretID
	writeOwn := mock.CreatePolicyAndToken(t, st, 11, "write-own",
		`namespace "default" { policy = "write" }
namespace "*" { object "`+reportedObjectKind+`" { capabilities = ["read"] } }`).SecretID
	cluster := mock.CreatePolicyAndToken(t, st, 12, "cluster",
		`namespace "*" { capabilities = ["submit-metrics"]
object "`+reportedObjectKind+`" { capabilities = ["read"] } }`).SecretID

	var resp structs.MetricsReportResponse
	err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, reportObjectRequest(inDefault), &resp)
	must.ErrorContains(t, err, "Permission denied")
	err = msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, reportObjectRequest(writeOwn), &resp)
	must.ErrorContains(t, err, "Permission denied")

	nc, err := s.bus.Connect()
	must.NoError(t, err)
	defer nc.Close()
	msgs := make(chan *nats.Msg, 4)
	sub, err := nc.ChanSubscribe(bus.TelemetrySubjects("global")[1], msgs)
	must.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()
	must.NoError(t, nc.Flush())

	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, reportObjectRequest(cluster), &resp))
	select {
	case m := <-msgs:
		var msg structs.ReportedMetrics
		must.NoError(t, json.Unmarshal(m.Data, &msg))
		must.Eq(t, structs.MetricsTarget{Object: reportedObjectKind + "/billing"}, msg.Target)
		must.Eq(t, "", msg.Namespace)
	case <-time.After(5 * time.Second):
		t.Fatal("the reported values were not published")
	}
}

// Read on the kind is checked in the namespace of the object: a token that
// reads the kind in default only learns nothing of an object in another
// namespace, existing or not, although it may submit metrics there.
func TestMetricsReport_ObjectACLOtherNamespace(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)
	st := s.fsm.State()
	upsertReportObject(t, s, true)
	must.NoError(t, st.UpsertNamespaces(60, []*structs.Namespace{{Name: "elsewhere"}}))
	must.NoError(t, st.UpsertCustomObject(structs.MsgTypeTestSetup, 61, &structs.CustomObject{
		ID: "pg-else", Group: "db.example.com", Kind: "PostgresCluster", Namespace: "elsewhere", Name: "billing",
	}, 0))

	token := mock.CreatePolicyAndToken(t, st, 10, "wide-submit",
		`namespace "default" { capabilities = ["submit-metrics"]
object "`+reportedObjectKind+`" { capabilities = ["read"] } }
namespace "elsewhere" { capabilities = ["submit-metrics"] }`).SecretID

	var resp structs.MetricsReportResponse
	req := reportObjectRequest(token)
	req.Namespace = "elsewhere"
	err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
	must.ErrorContains(t, err, "Permission denied")

	req = reportObjectRequest(token)
	req.Namespace = "elsewhere"
	req.Target.Object = reportedObjectKind + "/missing"
	err = msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
	must.ErrorContains(t, err, "Permission denied")

	// In default the same token reports.
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, reportObjectRequest(token), &resp))
}

// The release kinds are written by the release API alone and no policy scales
// them: a report for one is refused, whatever the token may read.
func TestMetricsReport_ReleaseKindRefused(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	waitReportStream(t, s)

	token := mock.CreatePolicyAndToken(t, s.fsm.State(), 10, "reads-revisions",
		`namespace "default" { capabilities = ["submit-metrics"]
object "`+structs.ReleaseObjectGroup+`/`+structs.ReleaseRevisionKind+`" { capabilities = ["read"] } }`).SecretID
	for _, kind := range []string{structs.ReleaseKind, structs.ReleaseRevisionKind} {
		req := reportObjectRequest(token)
		req.Target.Object = structs.ReleaseObjectGroup + "/" + kind + "/web.v3"
		var resp structs.MetricsReportResponse
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp)
		must.Eq(t, 400, reportCode(t, err), must.Sprint(kind))
	}
}
