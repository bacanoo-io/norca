// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/netpolicy"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

const (
	// TaskNetworkPolicyNotEnforced is the task event emitted when network
	// policies select an allocation but cannot be enforced.
	TaskNetworkPolicyNotEnforced = "Network Policy Not Enforced"

	// networkPolicyQueryWait is the maximum wait of the blocking query of
	// the effective rules.
	networkPolicyQueryWait = 5 * time.Minute

	// networkPolicyCounterInterval is the interval of the drop counter
	// metrics.
	networkPolicyCounterInterval = 10 * time.Second
)

// networkGetter returns the network of the allocation once the network hook
// has created it.
type networkGetter interface {
	networkSpec() *drivers.NetworkIsolationSpec
	networkStatus() *structs.AllocNetworkStatus
}

// taskEventEmitter emits an event on every task of the allocation.
type taskEventEmitter interface {
	EmitTaskEvents(*structs.TaskEvent)
}

// networkPolicyBackend programs the rules; it is replaced in tests.
type networkPolicyBackend interface {
	Apply(alloc netpolicy.Alloc, rs *netpolicy.Ruleset) error
	Applied(alloc netpolicy.Alloc, rs *netpolicy.Ruleset) (bool, error)
	Remove(alloc netpolicy.Alloc) error
	ReadCounters(alloc netpolicy.Alloc) (map[string]uint64, error)
	NodeAddrs(alloc netpolicy.Alloc) ([]netip.Addr, error)
}

// networkSpec returns the network isolation spec created by the network
// hook. It is set by Prerun, which runs before the Prerun of the network
// policy hook.
func (h *networkHook) networkSpec() *drivers.NetworkIsolationSpec {
	return h.spec
}

// networkStatus returns the addresses of the allocation, after a client
// restart those of the client state.
func (h *networkHook) networkStatus() *structs.AllocNetworkStatus {
	return h.networkStatusSetter.NetworkStatus()
}

// allocTaskEvents emits task events on every task of an allocation.
type allocTaskEvents struct {
	ar *allocRunner
}

func (a allocTaskEvents) EmitTaskEvents(event *structs.TaskEvent) {
	for _, tr := range a.ar.tasks {
		tr.EmitEvent(event.Copy())
	}
}

// networkPolicyHook enforces the network policies selecting the allocation
// (Kubernetes features spec, item 7, levels A and B). It writes the compiled
// rule set into the network namespace of the allocation with nftables, the
// ingress rules also into the one of the node (netpolicy.Firewall), and keeps
// it up to date with a blocking query of the effective rules. It does
// nothing for allocations without a network namespace (host mode) and
// writes no rules when no policy selects the allocation.
type networkPolicyHook struct {
	logger     hclog.Logger
	rpc        config.RPCer
	region     string
	nodeSecret string
	network    networkGetter
	events     taskEventEmitter
	backend    networkPolicyBackend

	publishMetrics bool

	mu    sync.Mutex
	alloc *structs.Allocation

	// applied is the hash of the rendered rule set in the namespace, which may
	// be large, counters its drop counters and counts their last read packet
	// counts. It is zero while there is no rule set.
	applied  [sha256.Size]byte
	counters []*netpolicy.Counter
	counts   map[string]uint64
	warned   string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newNetworkPolicyHook(logger hclog.Logger, alloc *structs.Allocation, rpc config.RPCer,
	clientConfig *config.Config, network networkGetter, events taskEventEmitter) *networkPolicyHook {
	ctx, cancel := context.WithCancel(context.Background())
	h := &networkPolicyHook{
		logger:  logger.Named("network_policy"),
		rpc:     rpc,
		network: network,
		events:  events,
		backend: &netpolicy.Firewall{},
		alloc:   alloc,
		counts:  make(map[string]uint64),
		ctx:     ctx,
		cancel:  cancel,
	}
	if clientConfig != nil {
		h.region = clientConfig.Region
		h.publishMetrics = clientConfig.PublishAllocationMetrics
		if clientConfig.Node != nil {
			h.nodeSecret = clientConfig.Node.SecretID
		}
	}
	return h
}

func (h *networkPolicyHook) Name() string {
	return "network_policy"
}

// enforceable returns whether the network mode of the group can enforce rules.
func (h *networkPolicyHook) enforceable() bool {
	h.mu.Lock()
	alloc := h.alloc
	h.mu.Unlock()
	if alloc.Job == nil {
		return false
	}
	mode := structs.NetworkPolicyGroupMode(alloc.Job.LookupTaskGroup(alloc.TaskGroup))
	return structs.NetworkPolicyModeEnforceable(mode) && structs.NetworkPolicyModeNeedsNftables(mode)
}

// target returns where the rules of the allocation go. It has no namespace if
// the allocation has none or its network mode cannot enforce rules.
func (h *networkPolicyHook) target() netpolicy.Alloc {
	target := netpolicy.Alloc{ID: h.alloc.ID}
	if !h.enforceable() || h.network == nil {
		return target
	}
	if spec := h.network.networkSpec(); spec != nil {
		target.NSPath = spec.Path
	}
	if status := h.network.networkStatus(); status != nil {
		for _, s := range []string{status.Address, status.AddressIPv4, status.AddressIPv6} {
			if addr, err := netip.ParseAddr(s); err == nil && !slices.Contains(target.Addrs, addr.Unmap()) {
				target.Addrs = append(target.Addrs, addr.Unmap())
			}
		}
	}
	return target
}

func (h *networkPolicyHook) Prerun() error {
	target := h.target()
	if target.NSPath == "" {
		return nil
	}

	rules, index, err := h.fetch(0)
	if err != nil {
		// The rules programmed before a client restart stay in the network
		// namespace; keep them and retry in the background.
		h.logger.Warn("failed to fetch network policies, retrying in the background", "error", err)
	} else if err := h.sync(target, rules); err != nil {
		if requiresEnforcement(rules) {
			return fmt.Errorf("failed to enforce network policies: %w", err)
		}
		h.logger.Warn("failed to enforce best effort network policies", "error", err)
	}

	h.wg.Add(1)
	go h.watch(target, index)
	if h.publishMetrics {
		h.wg.Add(1)
		go h.collectCounters(target)
	}
	return nil
}

// Update records allocation updates; the effective rules follow from the
// blocking query.
func (h *networkPolicyHook) Update(req *interfaces.RunnerUpdateRequest) error {
	h.mu.Lock()
	h.alloc = req.Alloc
	h.mu.Unlock()
	return nil
}

func (h *networkPolicyHook) stop() {
	h.cancel()
	h.wg.Wait()
}

// remove removes the rules from the network namespace of the node.
func (h *networkPolicyHook) remove() {
	if !h.enforceable() {
		return
	}
	if err := h.backend.Remove(netpolicy.Alloc{ID: h.alloc.ID}); err != nil {
		h.logger.Warn("failed to remove the network policy rules from the network namespace of the node", "error", err)
	}
}

// PreKill stops following rule changes before the tasks are killed. The
// rules stay in place until the tasks are gone.
func (h *networkPolicyHook) PreKill() { h.stop() }

func (h *networkPolicyHook) Postrun() error {
	h.stop()
	h.remove()
	return nil
}

// Destroy removes the rules too: an allocation that ended while the client
// was down has no Postrun.
func (h *networkPolicyHook) Destroy() error {
	h.stop()
	h.remove()
	return nil
}

// Shutdown stops the hook when the client shuts down; the allocation keeps
// running with its rules.
func (h *networkPolicyHook) Shutdown() { h.stop() }

// fetch queries the effective rules of the allocation. A server without
// network policy support returns an empty rule set.
func (h *networkPolicyHook) fetch(minIndex uint64) (*structs.NetworkPolicyAllocRules, uint64, error) {
	h.mu.Lock()
	allocID := h.alloc.ID
	h.mu.Unlock()

	req := structs.NetworkPolicyAllocRequest{
		AllocID: allocID,
		QueryOptions: structs.QueryOptions{
			Region:        h.region,
			AllowStale:    true,
			MinQueryIndex: minIndex,
			MaxQueryTime:  networkPolicyQueryWait,
			AuthToken:     h.nodeSecret,
		},
	}
	// The blocking query cannot be cancelled (the RPC has no context) and lasts
	// up to networkPolicyQueryWait. Stopping the hook is part of killing the
	// allocation: PreKill runs before the tasks are killed. So the query runs
	// on a goroutine of its own, and a stopped hook does not wait for it; the
	// goroutine ends with the query, and nobody reads its result then.
	type result struct {
		resp structs.NetworkPolicyAllocResponse
		err  error
	}
	done := make(chan *result, 1)
	go func() {
		r := &result{}
		r.err = h.rpc.RPC("NetworkPolicy.GetAllocRules", &req, &r.resp)
		done <- r
	}()
	select {
	case r := <-done:
		if r.err != nil {
			if isUnknownRPCMethod(r.err) {
				return &structs.NetworkPolicyAllocRules{}, minIndex, nil
			}
			return nil, minIndex, r.err
		}
		return r.resp.Rules, r.resp.Index, nil
	case <-h.ctx.Done():
		return nil, minIndex, h.ctx.Err()
	}
}

func isUnknownRPCMethod(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "can't find service") || strings.Contains(msg, "can't find method")
}

func requiresEnforcement(rules *structs.NetworkPolicyAllocRules) bool {
	if rules == nil {
		return false
	}
	for _, p := range rules.Policies {
		if p.Required() {
			return true
		}
	}
	for _, p := range rules.AdminPolicies {
		if p.Required() {
			return true
		}
	}
	return false
}

// sync compiles the rules and applies them if they changed.
func (h *networkPolicyHook) sync(target netpolicy.Alloc, rules *structs.NetworkPolicyAllocRules) error {
	h.mu.Lock()
	alloc := h.alloc
	h.mu.Unlock()

	var ports structs.AllocatedPorts
	if alloc.AllocatedResources != nil {
		ports = alloc.AllocatedResources.Shared.Ports
	}
	var nodeAddrs []netip.Addr
	if !rules.Empty() {
		var err error
		nodeAddrs, err = h.backend.NodeAddrs(target)
		if err != nil {
			h.logger.Warn("failed to look up the node addresses of the allocation network", "error", err)
		}
	}
	rs, err := netpolicy.Compile(&netpolicy.Input{
		Namespace: alloc.Namespace,
		Rules:     rules,
		Ports:     ports,
		NodeAddrs: nodeAddrs,
	})
	if err != nil {
		return err
	}

	if rs != nil && rs.Ingress != nil && len(target.Addrs) == 0 {
		h.logger.Warn("the addresses of the allocation are not known, its ingress rules do not hold for connections that the node forwards")
	}

	rendered := rs.String() + rs.NodeString(target)
	var hash [sha256.Size]byte
	if rendered != "" {
		hash = sha256.Sum256([]byte(rendered))
	}
	h.mu.Lock()
	unchanged := hash == h.applied
	h.mu.Unlock()
	if unchanged {
		if applied, err := h.backend.Applied(target, rs); err != nil || applied {
			return err
		}
		h.logger.Warn("the network policy rules are gone from the network namespace of the node, writing them again")
	}

	// Count the drops of the rules about to be replaced.
	h.emitCounters(target)

	if err := h.backend.Apply(target, rs); err != nil {
		h.warn(fmt.Sprintf("network policies could not be enforced: %v", err))
		return err
	}

	h.mu.Lock()
	h.applied = hash
	h.counts = make(map[string]uint64)
	if rs != nil {
		h.counters = rs.Counters
	} else {
		h.counters = nil
	}
	h.mu.Unlock()

	if rs.Empty() {
		h.logger.Debug("no network policy restricts the allocation")
	} else {
		h.logger.Debug("network policies applied", "rules", rendered)
	}
	return nil
}

// warn emits a task event once per distinct message.
func (h *networkPolicyHook) warn(msg string) {
	h.mu.Lock()
	if h.warned == msg {
		h.mu.Unlock()
		return
	}
	h.warned = msg
	h.mu.Unlock()
	if h.events != nil {
		h.events.EmitTaskEvents(structs.NewTaskEvent(TaskNetworkPolicyNotEnforced).SetDisplayMessage(msg))
	}
}

// watch follows the effective rules with a blocking query.
func (h *networkPolicyHook) watch(target netpolicy.Alloc, index uint64) {
	defer h.wg.Done()

	retry := 0
	for {
		if h.ctx.Err() != nil {
			return
		}
		rules, next, err := h.fetch(index)
		if h.ctx.Err() != nil {
			return
		}
		if err != nil {
			retry++
			backoff := min(time.Minute, time.Second<<min(retry, 6))
			h.logger.Warn("failed to fetch network policies", "error", err, "retry_in", backoff)
			if !h.sleep(backoff) {
				return
			}
			continue
		}
		retry = 0
		if err := h.sync(target, rules); err != nil {
			h.logger.Error("failed to apply network policies", "error", err)
		}
		if next <= index {
			// The query timed out or the index went backwards (e.g. a
			// server restore); keep blocking from the reported index.
			if next < index {
				index = 0
			}
			continue
		}
		index = next
	}
}

func (h *networkPolicyHook) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-h.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// collectCounters periodically publishes the drop counters.
func (h *networkPolicyHook) collectCounters(target netpolicy.Alloc) {
	defer h.wg.Done()
	ticker := time.NewTicker(networkPolicyCounterInterval)
	defer ticker.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
			h.emitCounters(target)
		}
	}
}

// emitCounters reads the drop counters and publishes their increase since
// the last read as the client.allocs.network_policy.dropped metric.
func (h *networkPolicyHook) emitCounters(target netpolicy.Alloc) {
	h.mu.Lock()
	counters := h.counters
	alloc := h.alloc
	h.mu.Unlock()
	if !h.publishMetrics || len(counters) == 0 {
		return
	}

	counts, err := h.backend.ReadCounters(target)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			h.logger.Debug("failed to read network policy counters", "error", err)
		}
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range counters {
		packets, ok := counts[c.Name]
		if !ok {
			continue
		}
		delta := packets - h.counts[c.Name]
		if packets < h.counts[c.Name] {
			delta = packets
		}
		h.counts[c.Name] = packets
		if delta == 0 {
			continue
		}
		labels := []metrics.Label{
			{Name: "alloc_id", Value: alloc.ID},
			{Name: "namespace", Value: alloc.Namespace},
			{Name: "job", Value: alloc.JobID},
			{Name: "task_group", Value: alloc.TaskGroup},
			{Name: "direction", Value: c.Direction},
			{Name: "kind", Value: c.Kind},
			{Name: "policy", Value: c.Policy},
			{Name: "rule", Value: c.Rule},
		}
		metrics.IncrCounterWithLabels([]string{"client", "allocs", "network_policy", "dropped"}, float32(delta), labels)
	}
}
