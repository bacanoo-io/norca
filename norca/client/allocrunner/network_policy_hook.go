// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/netpolicy"
	arstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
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

	// networkPolicyStartWait is how long a new allocation waits for its first
	// rules before it fails.
	networkPolicyStartWait = 5 * time.Minute

	// networkPolicyAskWait is how long an allocation whose last rules are known
	// waits for the servers before it goes on with those.
	networkPolicyAskWait = 5 * time.Second

	// networkPolicyKeepWait is the least time between two writes of the rules to
	// the client state for a change of the peers alone. In a deployment those
	// change with every allocation of the node that starts or stops, for all
	// the allocations of the node, and each write holds all the rules.
	networkPolicyKeepWait = time.Minute

	// networkPolicyCounterInterval is the interval of the drop counter
	// metrics.
	networkPolicyCounterInterval = 10 * time.Second

	// vmDriver is the driver of the tasks that are virtual machines.
	vmDriver = "vm"
)

// networkGetter returns the network of the allocation once the network hook
// has created it.
type networkGetter interface {
	networkSpec() *drivers.NetworkIsolationSpec
	networkStatus() *structs.AllocNetworkStatus
	networkCreated() bool
}

// networkPolicyStore keeps the last rules of the allocation in the client
// state.
type networkPolicyStore interface {
	GetNetworkPolicyRules(allocID string) (*arstate.NetworkPolicyRules, error)
	PutNetworkPolicyRules(allocID string, rules *arstate.NetworkPolicyRules, opts ...cstate.WriteOption) error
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
	Gateways(alloc netpolicy.Alloc) ([]netip.Addr, error)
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

// networkCreated reports whether the network is a new one: nothing of an
// earlier network of the allocation is in it, no rules either.
func (h *networkHook) networkCreated() bool {
	return h.networkIsNew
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
// it up to date with a blocking query of the effective rules. If a task of the
// group is a VM, the rules hold for the traffic that the namespace forwards for it
// too, and the VM does not start without them (Prerun and beforeVMStart). The hook does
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

	// restored reports whether the allocation was there before the client
	// started, running whether one of its tasks was found running then.
	restored func() bool
	running  func() bool

	store networkPolicyStore

	// gateways are those that the network namespace of an allocation with a VM
	// had before the VM started. Prerun sets them.
	gateways []netip.Addr

	publishMetrics bool

	// writeLock is held while the rules are written. latest are the newest ones that
	// are known, written or not, nil before there are any. Only an allocation with a
	// VM has them, for the next start of the VM: they may be large.
	writeLock sync.Mutex
	latest    *structs.NetworkPolicyAllocRules

	mu    sync.Mutex
	alloc *structs.Allocation

	// applied is the hash of the rendered rule set in the namespace, which may
	// be large, counters its drop counters and counts their last read packet
	// counts. The hash is zero while there is no rule set. It is not known
	// (synced is false) before the first rules are written, and after they
	// could not be written.
	synced   bool
	applied  [sha256.Size]byte
	counters []*netpolicy.Counter
	counts   map[string]uint64
	warned   string

	// What the client state has of the rules: hashes, because the rules may be
	// large. unkept are newer ones that are still to be stored, by keepTimer.
	keepLock     sync.Mutex
	isKept       bool
	keptPolicies [sha256.Size]byte
	keptPeers    [sha256.Size]byte
	keptAt       time.Time
	unkept       *arstate.NetworkPolicyRules
	keepTimer    *time.Timer

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// newNetworkPolicyHook returns the hook. ctx ends when the allocation is
// stopped or destroyed, or the client shuts down.
func newNetworkPolicyHook(ctx context.Context, logger hclog.Logger, alloc *structs.Allocation, rpc config.RPCer,
	clientConfig *config.Config, network networkGetter, events taskEventEmitter,
	store networkPolicyStore, restored, running func() bool) *networkPolicyHook {
	ctx, cancel := context.WithCancel(ctx)
	h := &networkPolicyHook{
		logger:   logger.Named("network_policy"),
		rpc:      rpc,
		network:  network,
		events:   events,
		backend:  &netpolicy.Firewall{},
		store:    store,
		restored: restored,
		running:  running,
		alloc:    alloc,
		counts:   make(map[string]uint64),
		ctx:      ctx,
		cancel:   cancel,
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

// allocation returns the allocation, which an update replaces at any time, also
// while Prerun waits for the first rules.
func (h *networkPolicyHook) allocation() *structs.Allocation {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.alloc
}

// enforceable returns whether the network mode of the group can enforce rules.
func (h *networkPolicyHook) enforceable() bool {
	alloc := h.allocation()
	if alloc.Job == nil {
		return false
	}
	mode := structs.NetworkPolicyGroupMode(alloc.Job.LookupTaskGroup(alloc.TaskGroup))
	return structs.NetworkPolicyModeEnforceable(mode) && structs.NetworkPolicyModeNeedsNftables(mode)
}

// forward returns how the network namespace of the allocation forwards the traffic
// of its VM, if it has one.
func (h *networkPolicyHook) forward() netpolicy.Forward {
	alloc := h.allocation()
	if alloc.Job == nil {
		return netpolicy.ForwardNone
	}
	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil || !slices.ContainsFunc(tg.Tasks, func(t *structs.Task) bool { return t.Driver == vmDriver }) {
		return netpolicy.ForwardNone
	}
	if structs.NetworkPolicyGroupMode(tg) == "bridge" {
		return netpolicy.ForwardRouted
	}
	return netpolicy.ForwardBridged
}

// target returns where the rules of the allocation go. It has no namespace if
// the allocation has none or its network mode cannot enforce rules.
func (h *networkPolicyHook) target() netpolicy.Alloc {
	target := netpolicy.Alloc{ID: h.allocation().ID}
	if !h.enforceable() || h.network == nil {
		return target
	}
	if spec := h.network.networkSpec(); spec != nil {
		target.NSPath = spec.Path
	}
	if status := h.network.networkStatus(); status != nil {
		target.AllocInterface = status.InterfaceName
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

	// ranOn is set if the tasks ran while the client was away.
	ranOn := h.restored() && h.running() && !h.network.networkCreated()
	// A VM without its rules is outside of every policy, so also those that are
	// best effort stop its start.
	startsVM := h.forward() != netpolicy.ForwardNone && !ranOn

	failed := false
	apply := func(rules *structs.NetworkPolicyAllocRules, index uint64) error {
		err := h.sync(target, rules, index)
		failed = err != nil
		if err != nil && (requiresEnforcement(rules) || startsVM && !rules.Empty()) {
			return fmt.Errorf("failed to enforce network policies: %w", err)
		}
		if err != nil {
			h.logger.Warn("failed to enforce best effort network policies", "error", err)
		}
		return nil
	}

	// Tasks that ran on while the client was away have their rules in the
	// network namespace, which stay until the servers answer. In all other
	// cases the kept ones hold until then.
	kept := h.keptRules()
	if h.forward() != netpolicy.ForwardNone {
		if err := h.findGateways(target, kept); err != nil {
			err = fmt.Errorf("failed to look up the gateways of the allocation network: %w", err)
			if startsVM {
				return err
			}
			h.logger.Warn("the gateways that were found before the start of the VM stay allowed", "error", err)
		}
	}
	known := ranOn
	var keptIndex uint64
	if kept != nil && !known {
		if err := apply(kept.Rules, kept.Index); err != nil {
			return err
		}
		known, keptIndex = true, kept.Index
	} else if kept != nil {
		h.setLatest(kept.Rules) // for a VM that starts before the servers answer
	}

	rules, index, err := h.firstRules(known, keptIndex)
	switch {
	case err != nil && (h.ctx.Err() != nil || !known):
		return fmt.Errorf("the network policies of the allocation are not known: %w", err)
	case err != nil:
		index = keptIndex // the next query answers with something newer
		h.logger.Warn("failed to fetch network policies, going on with the last known ones and retrying in the background", "error", err)
	default:
		if err := apply(rules, index); err != nil {
			return err
		}
	}

	h.wg.Add(1)
	go h.watch(target, index, failed)
	if h.publishMetrics {
		h.wg.Add(1)
		go h.collectCounters(target)
	}
	return nil
}

// beforeVMStart makes sure that the latest rules are there, before each start of a
// VM of the allocation. Prerun does not see a VM that starts again, or that starts
// after the client while another task ran on. Rules that could not be written, or that
// somebody removed, are written now.
func (h *networkPolicyHook) beforeVMStart() error {
	target := h.target()
	if target.NSPath == "" {
		return nil
	}
	h.writeLock.Lock()
	defer h.writeLock.Unlock()
	if h.latest == nil {
		return errors.New("the network policies of the allocation are not known yet")
	}
	if err := h.write(target, h.latest); err != nil && !h.latest.Empty() {
		return fmt.Errorf("failed to enforce network policies: %w", err)
	}
	return nil
}

// setLatest remembers the rules for the next start of a VM of the allocation.
func (h *networkPolicyHook) setLatest(rules *structs.NetworkPolicyAllocRules) {
	if h.forward() == netpolicy.ForwardNone {
		return
	}
	if rules == nil {
		rules = &structs.NetworkPolicyAllocRules{}
	}
	h.writeLock.Lock()
	defer h.writeLock.Unlock()
	h.latest = rules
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

	// Nothing is written to the client state from here on: it goes with the
	// allocation.
	h.keepLock.Lock()
	defer h.keepLock.Unlock()
	if h.keepTimer != nil {
		h.keepTimer.Stop()
	}
}

// keptRules returns the last rules of a restored allocation, nil if they are
// not known.
func (h *networkPolicyHook) keptRules() *arstate.NetworkPolicyRules {
	if !h.restored() {
		return nil
	}
	kept, err := h.store.GetNetworkPolicyRules(h.allocation().ID)
	if err != nil {
		h.logger.Warn("failed to read the last network policies of the allocation from the client state", "error", err)
		return nil
	}
	if kept != nil {
		h.keepLock.Lock()
		h.keptPolicies, h.keptPeers = hashNetworkPolicyRules(kept.Rules)
		h.isKept = true
		h.keepLock.Unlock()
	}
	return kept
}

// findGateways sets the gateways of the network namespace of a VM. The runtime can
// take the routes away when it connects the card of the VM, so those that were
// found before count as long as the network is the same. An error leaves only them:
// a VM must not start then, because the gateways could never be found again.
func (h *networkPolicyHook) findGateways(target netpolicy.Alloc, kept *arstate.NetworkPolicyRules) error {
	found, err := h.backend.Gateways(target)
	if kept != nil && !h.network.networkCreated() {
		found = mergeAddrs(kept.NodeAddrs, found)
	}
	h.gateways = found
	if kept != nil && !slices.Equal(kept.NodeAddrs, found) {
		h.keepLock.Lock()
		h.isKept = false // the same rules are stored again, with these
		h.keepLock.Unlock()
	}
	return err
}

// mergeAddrs returns the addresses of a, and those of b that are not in a.
func mergeAddrs(a, b []netip.Addr) []netip.Addr {
	out := slices.Clone(a)
	for _, addr := range b {
		if !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}
	return out
}

// keep stores the rules in the client state if they changed: those of changed
// policies at once, a change of the peers alone after networkPolicyKeepWait at
// most.
func (h *networkPolicyHook) keep(rules *structs.NetworkPolicyAllocRules, index uint64) {
	if rules == nil {
		rules = &structs.NetworkPolicyAllocRules{}
	}
	policies, peers := hashNetworkPolicyRules(rules)

	h.keepLock.Lock()
	defer h.keepLock.Unlock()
	h.unkept = nil
	samePolicies := h.isKept && policies == h.keptPolicies
	if samePolicies && peers == h.keptPeers {
		return
	}
	h.unkept = &arstate.NetworkPolicyRules{Rules: rules, Index: index, NodeAddrs: h.gateways}
	if wait := networkPolicyKeepWait - time.Since(h.keptAt); samePolicies && wait > 0 {
		if h.keepTimer == nil {
			h.keepTimer = time.AfterFunc(wait, func() {
				h.keepLock.Lock()
				defer h.keepLock.Unlock()
				h.keepTimer = nil
				if h.ctx.Err() == nil {
					h.writeUnkept()
				}
			})
		}
		return
	}
	h.writeUnkept()
}

// writeUnkept stores the rules that keep left. The caller holds keepLock.
func (h *networkPolicyHook) writeUnkept() {
	if h.unkept == nil {
		return
	}
	if err := h.store.PutNetworkPolicyRules(h.allocation().ID, h.unkept); err != nil {
		// The next answer of the servers brings them again.
		h.logger.Warn("failed to store the network policies of the allocation in the client state", "error", err)
	} else {
		h.keptPolicies, h.keptPeers = hashNetworkPolicyRules(h.unkept.Rules)
		h.isKept, h.keptAt = true, time.Now()
	}
	h.unkept = nil
}

// hashNetworkPolicyRules returns the hashes of the policies and of the peers.
// The rules themselves may be large.
func hashNetworkPolicyRules(rules *structs.NetworkPolicyAllocRules) (policies, peers [sha256.Size]byte) {
	hash := func(v any) [sha256.Size]byte {
		data, err := json.Marshal(v) // sorts the keys of maps
		if err != nil {
			return [sha256.Size]byte{} // cannot be: the types are plain data
		}
		return sha256.Sum256(data)
	}
	return hash([]any{rules.Policies, rules.AdminPolicies}), hash(rules.Peers)
}

// remove removes the rules from the network namespace of the node.
func (h *networkPolicyHook) remove() {
	if !h.enforceable() {
		return
	}
	if err := h.backend.Remove(netpolicy.Alloc{ID: h.allocation().ID}); err != nil {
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
// running with its rules. The node may go down next.
func (h *networkPolicyHook) Shutdown() {
	h.stop()
	h.keepLock.Lock()
	defer h.keepLock.Unlock()
	h.writeUnkept()
}

// firstRules returns the rules that the servers have for the allocation before
// its tasks start. If some are known, it asks once, and rules older than
// keptIndex, of a server that is behind, are an error. Otherwise it waits for
// them, or the tasks would run without the policies for a time.
//
// A new allocation fails if that takes too long, and the servers place it
// again. A restored one waits for as long as it takes: the servers, if they
// cannot be reached, would not replace it, and most of its tasks wait for them
// as well before they start again.
func (h *networkPolicyHook) firstRules(known bool, keptIndex uint64) (*structs.NetworkPolicyAllocRules, uint64, error) {
	if known {
		ctx, cancel := context.WithTimeout(h.ctx, networkPolicyAskWait)
		defer cancel()
		rules, index, err := h.fetch(ctx, 0, networkPolicyQueryWait)
		if err == nil && index < keptIndex {
			return nil, 0, errors.New("the server is behind")
		}
		return rules, index, err
	}
	// The servers have the allocation; one that is behind has it soon.
	minIndex := max(h.allocation().CreateIndex, 1) - 1
	restored, deadline := h.restored(), time.Now().Add(networkPolicyStartWait)
	for retry := 1; ; retry++ {
		rules, index, err := h.fetch(h.ctx, minIndex, networkPolicyRetryWait(retry))
		if err == nil || h.ctx.Err() != nil {
			return rules, index, err
		}
		backoff := networkPolicyRetryWait(retry)
		if !restored && time.Now().Add(backoff).After(deadline) {
			return nil, 0, err
		}
		h.logger.Warn("failed to fetch network policies, the allocation waits for them", "error", err, "retry_in", backoff)
		if retry == 1 && h.events != nil {
			h.events.EmitTaskEvents(structs.NewTaskEvent(structs.TaskSetup).
				SetDisplayMessage(fmt.Sprintf("waiting for the network policies: %v", err)))
		}
		if !h.sleep(backoff) {
			return nil, 0, h.ctx.Err()
		}
	}
}

// networkPolicyRetryWait returns the wait after a number of failures in a row.
func networkPolicyRetryWait(failures int) time.Duration {
	return min(time.Minute, time.Second<<min(failures, 6))
}

// fetch queries the effective rules of the allocation. A server that is behind
// may not have the allocation yet, and then knows of no rules for it. That is
// an error. One that has the index of the allocation also has the policies from
// before it.
func (h *networkPolicyHook) fetch(ctx context.Context, minIndex uint64, wait time.Duration) (*structs.NetworkPolicyAllocRules, uint64, error) {
	alloc := h.allocation()
	allocID, createIndex := alloc.ID, alloc.CreateIndex

	req := structs.NetworkPolicyAllocRequest{
		AllocID: allocID,
		QueryOptions: structs.QueryOptions{
			Region:        h.region,
			AllowStale:    true,
			MinQueryIndex: minIndex,
			MaxQueryTime:  wait,
			AuthToken:     h.nodeSecret,
		},
	}
	// The blocking query cannot be cancelled (the RPC has no context) and lasts
	// up to wait. Stopping the hook is part of killing the allocation: PreKill
	// runs before the tasks are killed. So the query runs on a goroutine of its
	// own, and a stopped hook does not wait for it; the goroutine ends with the
	// query, and nobody reads its result then.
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
			return nil, minIndex, r.err
		}
		if r.resp.Index < createIndex {
			return nil, minIndex, errors.New("the server does not have the allocation yet")
		}
		return r.resp.Rules, r.resp.Index, nil
	case <-ctx.Done():
		return nil, minIndex, ctx.Err()
	}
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

// sync compiles the rules and applies them if they changed. After a failure the
// caller tries again. The rules are kept first, so that the kept ones are not
// older than those in the kernel.
func (h *networkPolicyHook) sync(target netpolicy.Alloc, rules *structs.NetworkPolicyAllocRules, index uint64) error {
	h.keep(rules, index)
	h.setLatest(rules)
	h.writeLock.Lock()
	defer h.writeLock.Unlock()
	return h.write(target, rules)
}

// write writes the rules if they are not there. The caller holds writeLock.
func (h *networkPolicyHook) write(target netpolicy.Alloc, rules *structs.NetworkPolicyAllocRules) error {
	err := h.trySync(target, rules)
	h.mu.Lock()
	h.synced = err == nil
	if err == nil {
		h.warned = ""
	}
	h.mu.Unlock()
	if err != nil {
		h.warn(fmt.Sprintf("network policies could not be enforced: %v", err))
	}
	return err
}

func (h *networkPolicyHook) trySync(target netpolicy.Alloc, rules *structs.NetworkPolicyAllocRules) error {
	alloc := h.allocation()

	var ports structs.AllocatedPorts
	if alloc.AllocatedResources != nil {
		ports = alloc.AllocatedResources.Shared.Ports
	}
	var nodeAddrs []netip.Addr
	if !rules.Empty() {
		var err error
		nodeAddrs, err = h.backend.NodeAddrs(target)
		if err != nil {
			// Without them the checks of the client would be refused.
			return fmt.Errorf("failed to look up the node addresses of the allocation network: %w", err)
		}
		nodeAddrs = mergeAddrs(nodeAddrs, h.gateways)
	}
	rs, err := netpolicy.Compile(&netpolicy.Input{
		Namespace: alloc.Namespace,
		Rules:     rules,
		Ports:     ports,
		NodeAddrs: nodeAddrs,
		Forward:   h.forward(),
	})
	if err != nil {
		return err
	}

	if rs != nil && rs.Ingress != nil && len(target.Addrs) == 0 {
		h.logger.Warn("the addresses of the allocation are not known, its ingress rules do not hold for connections that the node forwards")
	}

	rendered := rs.String() + rs.ForwardString(target) + rs.NodeString(target)
	var hash [sha256.Size]byte
	if rendered != "" {
		hash = sha256.Sum256([]byte(rendered))
	}
	h.mu.Lock()
	unchanged := h.synced && hash == h.applied
	h.mu.Unlock()
	if unchanged {
		if applied, err := h.backend.Applied(target, rs); err != nil || applied {
			return err
		}
		h.logger.Warn("the network policy rules are gone from the network namespace of the node or of the VM, writing them again")
	}

	// Count the drops of the rules about to be replaced.
	h.emitCounters(target)

	if err := h.backend.Apply(target, rs); err != nil {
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

// warn emits a task event, once while the message stays the same.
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

// watch follows the effective rules with a blocking query. failed is set if
// those of the index could not be written.
func (h *networkPolicyHook) watch(target netpolicy.Alloc, index uint64, failed bool) {
	defer h.wg.Done()

	retry := 0
	failures := 0 // to write the rules, in a row
	if failed {
		failures = 1
	}
	for {
		if h.ctx.Err() != nil {
			return
		}
		// The query answers with the rules when its wait ends, also if they
		// are the same. After a failure to write them it ends sooner, and
		// they are tried again.
		wait := networkPolicyQueryWait
		if failures > 0 {
			wait = networkPolicyRetryWait(failures)
		}
		rules, next, err := h.fetch(h.ctx, index, wait)
		if h.ctx.Err() != nil {
			return
		}
		if err != nil {
			retry++
			backoff := networkPolicyRetryWait(retry)
			h.logger.Warn("failed to fetch network policies", "error", err, "retry_in", backoff)
			if !h.sleep(backoff) {
				return
			}
			continue
		}
		retry = 0
		if err := h.sync(target, rules, next); err != nil {
			failures++
			h.logger.Error("failed to apply network policies", "error", err, "retry_in", networkPolicyRetryWait(failures))
		} else {
			failures = 0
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
