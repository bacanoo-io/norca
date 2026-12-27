// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/netpolicy"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

type fakeNetSpec struct{ path string }

func (f fakeNetSpec) networkSpec() *drivers.NetworkIsolationSpec {
	return &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup, Path: f.path}
}

func (f fakeNetSpec) networkStatus() *structs.AllocNetworkStatus {
	return &structs.AllocNetworkStatus{Address: "172.26.64.2", AddressIPv4: "172.26.64.2", AddressIPv6: "fd00::2"}
}

// fakeNetPolicyRPC answers GetAllocRules from a queue; when the queue is
// empty it blocks like a blocking query until the next push.
type fakeNetPolicyRPC struct {
	mu      sync.Mutex
	queue   []*structs.NetworkPolicyAllocResponse
	last    *structs.NetworkPolicyAllocRules
	err     error
	calls   int
	pushed  chan struct{}
	lastReq structs.NetworkPolicyAllocRequest
}

func newFakeNetPolicyRPC() *fakeNetPolicyRPC {
	return &fakeNetPolicyRPC{pushed: make(chan struct{}, 100)}
}

func (f *fakeNetPolicyRPC) push(index uint64, rules *structs.NetworkPolicyAllocRules) {
	f.mu.Lock()
	resp := &structs.NetworkPolicyAllocResponse{Rules: rules}
	resp.Index = index
	f.queue = append(f.queue, resp)
	f.mu.Unlock()
	f.pushed <- struct{}{}
}

func (f *fakeNetPolicyRPC) RPC(method string, args, reply interface{}) error {
	if method != "NetworkPolicy.GetAllocRules" {
		return errors.New("unexpected method " + method)
	}
	req := args.(*structs.NetworkPolicyAllocRequest)
	for {
		f.mu.Lock()
		f.calls++
		f.lastReq = *req
		if f.err != nil {
			err := f.err
			f.mu.Unlock()
			return err
		}
		if len(f.queue) > 0 {
			resp := f.queue[0]
			f.queue = f.queue[1:]
			f.last = resp.Rules
			f.mu.Unlock()
			*reply.(*structs.NetworkPolicyAllocResponse) = *resp
			return nil
		}
		f.mu.Unlock()
		select {
		case <-f.pushed:
		case <-time.After(200 * time.Millisecond):
			// Simulate the end of a blocking query.
			r := reply.(*structs.NetworkPolicyAllocResponse)
			f.mu.Lock()
			r.Rules = f.last
			f.mu.Unlock()
			r.Index = req.MinQueryIndex
			return nil
		}
	}
}

type fakeNetPolicyBackend struct {
	mu       sync.Mutex
	applied  []*netpolicy.Ruleset
	applyErr error
	counts   map[string]uint64

	target  netpolicy.Alloc // of the last Apply
	lost    bool            // the rules of the node are gone
	removed []string        // IDs of allocations
}

func (b *fakeNetPolicyBackend) Apply(target netpolicy.Alloc, rs *netpolicy.Ruleset) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.applyErr != nil {
		return b.applyErr
	}
	b.applied = append(b.applied, rs)
	b.target, b.lost = target, false
	return nil
}

func (b *fakeNetPolicyBackend) Applied(netpolicy.Alloc, *netpolicy.Ruleset) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.lost, nil
}

func (b *fakeNetPolicyBackend) Remove(target netpolicy.Alloc) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removed = append(b.removed, target.ID)
	return nil
}

func (b *fakeNetPolicyBackend) ReadCounters(netpolicy.Alloc) (map[string]uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counts, nil
}

func (b *fakeNetPolicyBackend) NodeAddrs(netpolicy.Alloc) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("172.26.64.1")}, nil
}

func (b *fakeNetPolicyBackend) appliedRulesets() []*netpolicy.Ruleset {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]*netpolicy.Ruleset(nil), b.applied...)
}

type fakeTaskEvents struct {
	mu     sync.Mutex
	events []*structs.TaskEvent
}

func (f *fakeTaskEvents) EmitTaskEvents(e *structs.TaskEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func testNetPolicyAlloc(mode string) *structs.Allocation {
	alloc := mock.Alloc()
	if mode != "" {
		alloc.Job.TaskGroups[0].Networks = structs.Networks{{Mode: mode}}
	} else {
		alloc.Job.TaskGroups[0].Networks = nil
	}
	return alloc
}

func testNetPolicyRules(enforcement string) *structs.NetworkPolicyAllocRules {
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
		Name:      "egress",
		Namespace: structs.DefaultNamespace,
		Egress: []*structs.NetworkPolicyRule{{
			Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.0.0.0/8"}}},
			Ports: []string{"443/tcp"},
		}},
		Enforcement: enforcement,
	}}}
}

func newTestNetPolicyHook(t *testing.T, alloc *structs.Allocation, rpc *fakeNetPolicyRPC) (*networkPolicyHook, *fakeNetPolicyBackend, *fakeTaskEvents) {
	cfg := &config.Config{Region: "global", Node: mock.Node(), PublishAllocationMetrics: true}
	events := &fakeTaskEvents{}
	h := newNetworkPolicyHook(testlog.HCLogger(t), alloc, rpc, cfg, fakeNetSpec{path: "/var/run/netns/test"}, events)
	backend := &fakeNetPolicyBackend{}
	h.backend = backend
	t.Cleanup(h.stop)
	return h, backend, events
}

func TestNetworkPolicyHook_HostModeIsNoop(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc(""), rpc)
	must.NoError(t, h.Prerun())
	must.NoError(t, h.Postrun())
	must.Eq(t, 0, rpc.calls)
	must.Len(t, 0, backend.appliedRulesets())
}

func TestNetworkPolicyHook_NoPoliciesNoRules(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	rpc.push(5, &structs.NetworkPolicyAllocRules{})
	h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	must.NoError(t, h.Prerun())
	time.Sleep(300 * time.Millisecond)
	must.NoError(t, h.Postrun())
	// Without policies nothing is written into the namespace.
	must.Len(t, 0, backend.appliedRulesets())
}

func TestNetworkPolicyHook_OldServers(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	rpc.err = errors.New("rpc: can't find service NetworkPolicy.GetAllocRules")
	h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	must.NoError(t, h.Prerun())
	must.NoError(t, h.Postrun())
	must.Len(t, 0, backend.appliedRulesets())
}

func TestNetworkPolicyHook_ApplyAndFollow(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	alloc := testNetPolicyAlloc("bridge")
	h, backend, _ := newTestNetPolicyHook(t, alloc, rpc)

	must.NoError(t, h.Prerun())
	applied := backend.appliedRulesets()
	must.Len(t, 1, applied)
	must.NotNil(t, applied[0].Egress)
	must.Nil(t, applied[0].Ingress)
	rpc.mu.Lock()
	must.Eq(t, alloc.ID, rpc.lastReq.AllocID)
	rpc.mu.Unlock()

	// The same rules are not applied again.
	rpc.push(11, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	// Removing the policy removes the table.
	rpc.push(12, &structs.NetworkPolicyAllocRules{})
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return len(backend.appliedRulesets()) == 2
	}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))
	must.Nil(t, backend.appliedRulesets()[1])

	// The blocking query continues from the last index.
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		rpc.mu.Lock()
		defer rpc.mu.Unlock()
		return rpc.lastReq.MinQueryIndex == 12
	}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))

	must.NoError(t, h.Postrun())
}

// The part of the rules that is in the network namespace of the node goes by
// the addresses of the allocation, comes back when it is lost, and goes with
// the allocation.
func TestNetworkPolicyHook_RulesOfTheNode(t *testing.T) {
	ci.Parallel(t)

	rules := testNetPolicyRules(structs.NetworkPolicyEnforcementRequired)
	rules.Policies[0].DefaultDeny = []string{structs.NetworkPolicyDirectionIngress}
	rpc := newFakeNetPolicyRPC()
	rpc.push(10, rules)
	alloc := testNetPolicyAlloc("bridge")
	h, backend, _ := newTestNetPolicyHook(t, alloc, rpc)
	must.NoError(t, h.Prerun())
	must.Eq(t, netpolicy.Alloc{
		ID:     alloc.ID,
		NSPath: "/var/run/netns/test",
		Addrs:  []netip.Addr{netip.MustParseAddr("172.26.64.2"), netip.MustParseAddr("fd00::2")},
	}, backend.target)

	backend.mu.Lock()
	backend.lost = true
	backend.mu.Unlock()
	rpc.push(10, rules) // the end of a blocking query without a change
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return len(backend.appliedRulesets()) == 2
	}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))

	h.Shutdown() // the client stops, the allocation runs on
	must.SliceEmpty(t, backend.removed)
	must.NoError(t, h.Destroy()) // also without Postrun
	must.Eq(t, []string{alloc.ID}, backend.removed)
}

func TestNetworkPolicyHook_ApplyFailure(t *testing.T) {
	ci.Parallel(t)

	// Required enforcement fails the allocation.
	rpc := newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	h, backend, events := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	backend.applyErr = errors.New("no nftables")
	must.ErrorContains(t, h.Prerun(), "no nftables")
	must.Len(t, 1, events.events)
	must.Eq(t, TaskNetworkPolicyNotEnforced, events.events[0].Type)

	// Best effort only warns.
	rpc = newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementBestEffort))
	h, backend, events = newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	backend.applyErr = errors.New("no nftables")
	must.NoError(t, h.Prerun())
	must.Len(t, 1, events.events)
	must.NoError(t, h.Postrun())
}

func TestNetworkPolicyHook_Counters(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	must.NoError(t, h.Prerun())

	backend.mu.Lock()
	backend.counts = map[string]uint64{"egress_default": 7}
	backend.mu.Unlock()
	h.emitCounters(h.target())
	h.mu.Lock()
	must.Eq(t, uint64(7), h.counts["egress_default"])
	h.mu.Unlock()
	must.NoError(t, h.Postrun())
}

// blockingNetPolicyRPC answers like a real blocking query: it only returns
// when it is released (the real wait is up to five minutes), and it cannot be
// cancelled, because the RPC interface has no context.
type blockingNetPolicyRPC struct {
	release chan struct{}
	started chan struct{}
}

func (b *blockingNetPolicyRPC) RPC(method string, args, reply interface{}) error {
	req := args.(*structs.NetworkPolicyAllocRequest)
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	r := reply.(*structs.NetworkPolicyAllocResponse)
	r.Rules = nil
	r.Index = req.MinQueryIndex
	return nil
}

// TestNetworkPolicyHook_StopDoesNotWaitForTheBlockingQuery: stopping the hook
// is part of killing the allocation (PreKill runs before the tasks are killed,
// Postrun and Destroy follow), so it must not wait for a blocking query that
// takes minutes to end. Before this was fixed, stopping a job with a
// bridge-mode allocation left its tasks running for up to five minutes.
func TestNetworkPolicyHook_StopDoesNotWaitForTheBlockingQuery(t *testing.T) {
	ci.Parallel(t)

	rpc := &blockingNetPolicyRPC{release: make(chan struct{}), started: make(chan struct{}, 1)}
	// The query is released at the end of the test, not before.
	t.Cleanup(func() { close(rpc.release) })

	cfg := &config.Config{Region: "global", Node: mock.Node()}
	h := newNetworkPolicyHook(testlog.HCLogger(t), testNetPolicyAlloc("bridge"), rpc, cfg,
		fakeNetSpec{path: "/var/run/netns/test"}, &fakeTaskEvents{})
	h.backend = &fakeNetPolicyBackend{}

	// The first fetch of Prerun blocks too in this fake: run it in the
	// background and wait for the watch to be in its blocking query.
	prerun := make(chan error, 1)
	go func() { prerun <- h.Prerun() }()
	select {
	case <-rpc.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the rules were not requested")
	}
	rpc.release <- struct{}{} // the first query of Prerun returns
	must.NoError(t, <-prerun)
	select {
	case <-rpc.started: // the watch is now blocked in its query
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not start its blocking query")
	}

	for name, stop := range map[string]func(){
		"PreKill":  h.PreKill,
		"Shutdown": h.Shutdown,
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan struct{})
			go func() { stop(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s waited for the blocking query of the rules", name)
			}
		})
	}
}
