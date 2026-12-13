// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/nats-io/nats.go"
	"golang.org/x/time/rate"
)

const (
	// reportIdentityRate is how many reports per second one identity may
	// send to one server, and reportIdentityBurst how many at once.
	reportIdentityRate  = 50
	reportIdentityBurst = 100

	// reportTargetIdle is how long the time of the last report of a target is
	// kept.
	reportTargetIdle = time.Minute

	// reportSweepInterval is how often the idle identity buckets are looked
	// for.
	reportSweepInterval = time.Minute

	// reportFlushTimeout is how long a report waits for the bus to take its
	// values.
	reportFlushTimeout = 5 * time.Second
)

// Reasons a report is refused for, the label of the refused counter.
const (
	reportRefusedACL     = "acl"
	reportRefusedInvalid = "invalid"
	reportRefusedTarget  = "target"
	reportRefusedRate    = "rate"
	reportRefusedBus     = "bus"
)

// Metrics is the RPC endpoint of the values an operator reports for a task
// group.
type Metrics struct {
	srv *Server
	ctx *RPCContext
}

func NewMetricsEndpoint(srv *Server, ctx *RPCContext) *Metrics {
	return &Metrics{srv: srv, ctx: ctx}
}

// refuse counts a refused report with its reason and returns err.
func (m *Metrics) refuse(reason string, err error) error {
	metrics.IncrCounterWithLabels([]string{"server", "metrics", "report", "refused"}, 1,
		[]metrics.Label{{Name: "reason", Value: reason}})
	return err
}

// Report publishes the values an operator measured for a task group or a
// custom object on the system bus, for every server of the region. Only the
// region of the request is asked for: a report is never forwarded to the
// leader, every server takes reports and publishes them.
//
// Success means published, not stored. The telemetry stream acknowledges no
// message (the nodes publish on it too and must get no answer), so the server
// can not know that the stream kept the report. It refuses a report with 503
// while it does not read the stream itself (there is none yet, or it lost
// it), which is when a report would be dropped for certain. A stream that
// loses its leader between two heartbeats of this server's consumer, or that
// refuses the message for its limits, still drops an accepted report; the
// next report of the operator makes up for it.
//
// With ACLs off, the budget of a caller is keyed by the address of its
// connection, or for a request of the HTTP layer of this server by
// SourceAddr. Callers behind a proxy, and the callers of a client agent, share
// one address and so one budget.
func (m *Metrics) Report(args *structs.MetricsReportRequest, reply *structs.MetricsReportResponse) error {
	return m.report(args, reply, time.Now())
}

// report is Report at the time now.
func (m *Metrics) report(args *structs.MetricsReportRequest, reply *structs.MetricsReportResponse, now time.Time) error {
	authErr := m.srv.Authenticate(m.ctx, args)

	if region := args.RequestRegion(); region != "" && region != m.srv.config.Region {
		args.SetForwarded()
		return m.srv.forwardRegion(region, structs.MetricsReportRPCMethod, args, reply)
	}
	m.srv.MeasureRPCRate("metrics_report", structs.RateMetricWrite, args)
	if authErr != nil {
		return m.refuse(reportRefusedACL, structs.ErrPermissionDenied)
	}

	namespace := args.RequestNamespace()
	aclObj, err := m.srv.ResolveACL(args)
	if err != nil {
		return m.refuse(reportRefusedACL, err)
	}
	if aclObj != nil && !aclObj.AllowNsOp(namespace, acl.NamespaceCapabilitySubmitMetrics) {
		return m.refuse(reportRefusedACL, structs.ErrPermissionDenied)
	}

	// The limit of the identity comes before any state is read: a flood of
	// reports costs little.
	switch m.srv.reportLimits.identities.allow(reportIdentityKey(m.identityOf(args)), now) {
	case identityOverBudget:
		return m.refuse(reportRefusedRate, structs.NewErrRPCCodedf(http.StatusTooManyRequests,
			"too many reports from this identity, retry after %d second", structs.MetricsReportRetryAfterSeconds))
	case identityTableFull:
		return m.refuse(reportRefusedRate, structs.NewErrRPCCodedf(http.StatusTooManyRequests,
			"too many callers without a token report to this server, retry after %d second or report with an ACL token or a workload identity",
			structs.MetricsReportRetryAfterSeconds))
	}

	if err := args.Validate(); err != nil {
		return m.refuse(reportRefusedInvalid, structs.NewErrRPCCoded(http.StatusBadRequest, err.Error()))
	}
	// The namespace the values are published under: that of the request, and
	// for an object that of the object, which is empty for a cluster-scoped
	// kind.
	published := namespace
	if args.Target.Object != "" {
		objectNamespace, refusal, err := m.checkObject(aclObj, namespace, args.Target.Object)
		if err != nil {
			return m.refuse(refusal, err)
		}
		published = objectNamespace
	}
	if ttlMax := m.srv.reportedTTLMax(); args.TTL > ttlMax {
		return m.refuse(reportRefusedInvalid, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"ttl %s is longer than the %s a report may ask for", args.TTL, ttlMax))
	}

	// A group or an object that no enabled policy scales is accepted: the
	// servers drop its values on the bus.
	if args.Target.Object == "" {
		if err := m.checkTarget(namespace, args.Target); err != nil {
			return m.refuse(reportRefusedTarget, err)
		}
	}

	targetKey := reportTargetKey(published, args.Target)
	if !m.srv.reportLimits.targets.allow(targetKey, now) {
		return m.refuse(reportRefusedRate, structs.NewErrRPCCodedf(http.StatusTooManyRequests,
			"target %s was reported a moment ago, retry after %d second",
			targetKey, structs.MetricsReportRetryAfterSeconds))
	}

	// A report that is not published keeps no slot of its target.
	if m.srv.bus == nil {
		m.srv.reportLimits.targets.release(targetKey, now)
		return m.refuse(reportRefusedBus, structs.NewErrRPCCoded(http.StatusServiceUnavailable,
			"reported metrics need the system bus"))
	}
	if !m.srv.reportBus.streamRead.Load() {
		m.srv.reportLimits.targets.release(targetKey, now)
		return m.refuse(reportRefusedBus, structs.NewErrRPCCoded(http.StatusServiceUnavailable,
			"this server does not read the telemetry stream now, the reported values would be lost; retry in a moment"))
	}
	handed, err := m.srv.publishReported(&structs.ReportedMetrics{
		Namespace: published,
		Target:    args.Target,
		Values:    args.Values,
		TTL:       args.TTL,
		At:        now.UTC(),
		Server:    m.srv.config.NodeID,
	})
	if err != nil && !handed {
		m.srv.reportLimits.targets.release(targetKey, now)
		m.srv.logger.Warn("publishing reported metrics failed", "error", err)
		return m.refuse(reportRefusedBus, structs.NewErrRPCCoded(http.StatusServiceUnavailable,
			"reported metrics could not be published on the system bus"))
	}
	if err != nil {
		// The bus may have got the message although it did not confirm it:
		// the target keeps its slot, so a retry within the interval is not
		// averaged with it.
		m.srv.logger.Warn("publishing reported metrics was not confirmed", "error", err)
		return m.refuse(reportRefusedBus, structs.NewErrRPCCoded(http.StatusServiceUnavailable,
			"the system bus did not confirm the reported metrics; they may have been published"))
	}
	return nil
}

// reportedTTLMax returns the longest time to live a report may ask for: that
// of the autoscaler configuration in effect, which a reload replaces. The
// configuration the server started with is not read: it stays what it was.
func (s *Server) reportedTTLMax() time.Duration {
	if s.autoscaler == nil {
		return autoscaler.DefaultReportedTTLMax
	}
	return s.autoscaler.ReportedTTLMax()
}

// identityOf returns the identity of the request. Without an ACL token or a
// workload identity (ACLs are off) it carries the address of the caller.
func (m *Metrics) identityOf(args *structs.MetricsReportRequest) *structs.AuthenticatedIdentity {
	identity := args.GetIdentity()
	if identity.GetACLToken() != nil || identity.GetClaims() != nil || (identity != nil && identity.RemoteIP != nil) {
		return identity
	}
	// The address is that of the connection the request arrived on. A request
	// forwarded from another region arrives on the connection of a server of
	// that region: with ACLs off its callers share one budget there.
	var ip net.IP
	if m.ctx == nil {
		// Only the HTTP layer of this server calls the endpoint without a
		// connection, and it sets the address of its caller.
		ip = net.ParseIP(args.SourceAddr)
	} else {
		// A request on a connection is keyed by the address of the connection,
		// never by SourceAddr, which a remote caller could set to anything. A
		// connection without an IP address (not TCP) has no key of its own.
		ip, _ = m.srv.remoteIPFromRPCContext(m.ctx)
	}
	if ip == nil {
		return identity
	}
	withIP := &structs.AuthenticatedIdentity{RemoteIP: ip}
	if identity != nil {
		withIP.ClientID, withIP.TLSName = identity.ClientID, identity.TLSName
	}
	return withIP
}

// checkTarget fails with a coded 404 unless the job exists in the namespace
// and has the task group of the target in its current version.
func (m *Metrics) checkTarget(namespace string, target structs.MetricsTarget) error {
	job, err := m.srv.State().JobByID(nil, namespace, target.Job)
	if err != nil {
		return err
	}
	if job == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "job %q not found", target.Job)
	}
	if job.LookupTaskGroup(target.Group) == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "job %q has no task group %q", target.Job, target.Group)
	}
	return nil
}

// checkObject checks the object of a report, whose shape Validate checked: the
// caller may read the objects of its kind (403), for a cluster-scoped kind may
// also submit metrics in the namespace "*" (403), and the object exists (404).
// It returns the namespace the object lives in, empty for a cluster-scoped
// kind, or the reason of the refusal and the error. A caller that may not read
// the kind learns nothing about the kind or the object, whether they exist or
// not.
func (m *Metrics) checkObject(aclObj *acl.ACL, namespace, object string) (string, string, error) {
	kindRef, name, err := structs.ParseObjectTarget(object)
	if err != nil {
		return "", reportRefusedInvalid, structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	}
	group, kindName, err := structs.ParseObjectKindRef(kindRef)
	if err != nil {
		return "", reportRefusedInvalid, structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	}
	// A release and its revisions are written by the release API alone and no
	// policy scales them; refusing them before the ACL keeps a token that may
	// read them from probing which revisions exist without read-job.
	if isReleaseObjectKind(group, kindName) {
		return "", reportRefusedInvalid, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"object kind %q cannot be a target of reported values", kindRef)
	}
	state := m.srv.State()
	kind, err := state.ObjectKindByName(nil, group, kindName)
	if err != nil {
		return "", reportRefusedTarget, err
	}
	aclNamespace := namespace
	if kind != nil {
		aclNamespace = objectACLNamespace(kind, namespace)
	}
	if aclObj != nil && !aclObj.AllowObjectOperation(aclNamespace, kindRef, acl.ObjectCapabilityRead) {
		return "", reportRefusedACL, structs.ErrPermissionDenied
	}
	// The values of a cluster-scoped object steer an object of the whole
	// cluster: submit-metrics is needed at cluster scope too, not only in the
	// namespace the caller picked for the request.
	if aclObj != nil && kind != nil && !kind.Namespaced &&
		!aclObj.AllowClusterNamespaceOperation(acl.NamespaceCapabilitySubmitMetrics) {
		return "", reportRefusedACL, structs.ErrPermissionDenied
	}
	if kind == nil {
		return "", reportRefusedTarget, structs.NewErrRPCCodedf(http.StatusNotFound, "object kind %q not found", kindRef)
	}
	objectNs := objectNamespace(kind, namespace)
	obj, err := state.CustomObjectByName(nil, group, kindName, objectNs, name)
	if err != nil {
		return "", reportRefusedTarget, err
	}
	if obj == nil || obj.Deleting() {
		return "", reportRefusedTarget, structs.NewErrRPCCodedf(http.StatusNotFound, "object %q not found", object)
	}
	return objectNs, "", nil
}

// reportIdentityKey names the budget of the identity of a report: an ACL
// token by its accessor, a workload identity by its job (every allocation of a
// job shares one budget) and anything else by the remote address, which is
// what remains when ACLs are off.
func reportIdentityKey(id *structs.AuthenticatedIdentity) string {
	if token := id.GetACLToken(); token != nil {
		return "token:" + token.AccessorID
	}
	if claims := id.GetClaims(); claims != nil {
		return "job:" + claims.Namespace + "/" + claims.JobID
	}
	if id != nil && id.RemoteIP != nil {
		return "ip:" + id.RemoteIP.String()
	}
	return "ip:unknown"
}

// reportTargetKey names a target of a namespace. The key of an object starts
// with "object:", which no namespace name can: it is never the key of a task
// group.
func reportTargetKey(namespace string, target structs.MetricsTarget) string {
	if target.Object != "" {
		return "object:" + namespace + "/" + target.Object
	}
	return namespace + "/" + target.Job + "/" + target.Group
}

// reportLimits are the limits of the reports a server takes. They belong to
// the server, not to the endpoint: an endpoint lives as long as one
// connection.
type reportLimits struct {
	targets    reportLimiter
	identities reportLimiters
}

// reportLimiter lets one report of a target through per
// structs.MetricsReportMinInterval.
type reportLimiter struct {
	l         sync.Mutex
	last      map[string]time.Time
	nextSweep time.Time
}

// allow reports whether the target key may be reported at now; it takes the
// slot when it may. The targets that were not reported for a minute are
// forgotten.
func (r *reportLimiter) allow(key string, now time.Time) bool {
	r.l.Lock()
	defer r.l.Unlock()
	if r.last == nil {
		r.last = make(map[string]time.Time)
	}
	if !now.Before(r.nextSweep) {
		for k, at := range r.last {
			if now.Sub(at) >= reportTargetIdle {
				delete(r.last, k)
			}
		}
		r.nextSweep = now.Add(reportTargetIdle)
	}
	if prev, ok := r.last[key]; ok && now.Sub(prev) < structs.MetricsReportMinInterval {
		return false
	}
	r.last[key] = now
	return true
}

// release gives back the slot allow took for key at at, unless a later
// report took it since.
func (r *reportLimiter) release(key string, at time.Time) {
	r.l.Lock()
	defer r.l.Unlock()
	if prev, ok := r.last[key]; ok && prev.Equal(at) {
		delete(r.last, key)
	}
}

// reportLimiters holds a token bucket per identity key.
type reportLimiters struct {
	l         sync.Mutex
	byKey     map[string]*identityLimiter
	nextSweep time.Time
}

// identityVerdict is the answer of reportLimiters.allow.
type identityVerdict int

const (
	// identityAllowed took a token of the bucket of the key.
	identityAllowed identityVerdict = iota
	// identityOverBudget found the bucket of the key empty.
	identityOverBudget
	// identityTableFull found no room for a bucket of a new address key.
	identityTableFull
)

// allow takes a token of the bucket of key. When there are
// maxIdentityLimiters buckets, a key without one first sweeps those idle for
// identityLimiterIdle, at most once per reportSweepInterval. A token or job
// key gets its bucket anyway: both name an authenticated identity. An address
// key, which anyone can vary, is refused while the map is full.
func (r *reportLimiters) allow(key string, now time.Time) identityVerdict {
	r.l.Lock()
	defer r.l.Unlock()
	if r.byKey == nil {
		r.byKey = make(map[string]*identityLimiter)
	}
	il := r.byKey[key]
	if il == nil {
		if len(r.byKey) >= maxIdentityLimiters {
			if !now.Before(r.nextSweep) {
				for k, other := range r.byKey {
					if now.Sub(other.lastUsed) > identityLimiterIdle {
						delete(r.byKey, k)
					}
				}
				r.nextSweep = now.Add(reportSweepInterval)
			}
			if len(r.byKey) >= maxIdentityLimiters && strings.HasPrefix(key, "ip:") {
				return identityTableFull
			}
		}
		il = &identityLimiter{limiter: rate.NewLimiter(rate.Limit(reportIdentityRate), reportIdentityBurst)}
		r.byKey[key] = il
	}
	il.lastUsed = now
	if !il.limiter.AllowN(now, 1) {
		return identityOverBudget
	}
	return identityAllowed
}

// reportBusConn is the connection a server publishes reported values on,
// opened with the first report.
type reportBusConn struct {
	l      sync.Mutex
	nc     *nats.Conn
	closed bool

	// streamRead tells that the consumer of this server reads the telemetry
	// stream (consumeTelemetry): the stream is there to keep a report.
	streamRead atomic.Bool

	// flush waits until the bus has taken what was published on nc; nil
	// for nc.FlushTimeout(reportFlushTimeout). A test replaces it before
	// the first report.
	flush func(nc *nats.Conn) error
}

// get returns the open connection, opening it with connect when there is
// none. A failed connect leaves nothing open.
func (c *reportBusConn) get(connect func() (*nats.Conn, error)) (*nats.Conn, error) {
	c.l.Lock()
	defer c.l.Unlock()
	if c.closed {
		return nil, errors.New("the system bus is shut down")
	}
	if c.nc != nil && !c.nc.IsClosed() {
		return c.nc, nil
	}
	nc, err := connect()
	if err != nil {
		return nil, err
	}
	c.nc = nc
	return nc, nil
}

// close closes the connection, on the shutdown of the bus; there is no
// connection opened after it.
func (c *reportBusConn) close() {
	c.l.Lock()
	defer c.l.Unlock()
	c.closed = true
	if c.nc != nil {
		c.nc.Close()
		c.nc = nil
	}
}

// connectReportBus opens the connection the reports are published on. It
// keeps no message while it is being made again (nats.ReconnectBufSize(-1)):
// by default the client library takes a publish then, and sends it after the
// reconnect, when its caller was long told that the report failed.
func (s *Server) connectReportBus(options ...nats.Option) (*nats.Conn, error) {
	return s.bus.Connect(append([]nats.Option{
		nats.Name("norca-server-reported-metrics"),
		nats.ReconnectBufSize(-1),
	}, options...)...)
}

// publishReported publishes msg on the subject of this server for the reported
// values and waits until the bus has taken it. handed tells whether the
// connection took the message: with an error and handed false nothing was
// sent and nothing will be; with an error and handed true the bus did not
// confirm in time (the flush failed) and may have got the message all the
// same.
func (s *Server) publishReported(msg *structs.ReportedMetrics) (handed bool, err error) {
	if s.bus == nil {
		return false, errors.New("the servers run no system bus")
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return false, fmt.Errorf("encoding the reported values: %w", err)
	}
	nc, err := s.reportBus.get(func() (*nats.Conn, error) { return s.connectReportBus() })
	if err != nil {
		return false, err
	}
	if err := nc.Publish(structs.BusReportedSubject(s.config.Region, s.config.NodeID), data); err != nil {
		return false, fmt.Errorf("publishing the reported values: %w", err)
	}
	flush := s.reportBus.flush
	if flush == nil {
		flush = func(nc *nats.Conn) error { return nc.FlushTimeout(reportFlushTimeout) }
	}
	if err := flush(nc); err != nil {
		return true, fmt.Errorf("waiting for the bus to take the reported values: %w", err)
	}
	return true, nil
}
